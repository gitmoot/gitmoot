//go:build linux

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

func TestBoardCLIWaitStatusAndCancel(t *testing.T) {
	home, paths, pid, start := setupBoardCLIHome(t)
	writeBoardCLIConfig(t, paths, boardCLIConfig(db.BoardModeSelective, 1, "r9", "owner", []string{"owner", "build"}, nil, map[string]config.BoardSeatPin{"owner": {BootID: db.BootID(), PID: pid, Start: start}}))
	run := func(command string, args ...string) string {
		t.Helper()
		base := []string{"board", command, "--home", home, "--project", "example/widget", "--attempt", "r9", "--json"}
		code, out, detail := runBoardCLI(append(base, args...)...)
		if code != 0 {
			t.Fatalf("%s: %s %s", command, out, detail)
		}
		return out
	}
	var opened db.BoardOpened
	if err := json.Unmarshal([]byte(run("open", "--revision", strings.Repeat("a", 40), "--assignment-block", "triple-9", "--scope", "api", "--member", "owner=api", "--member", "build=api", "--ttl", "4h", "--op", "open")), &opened); err != nil {
		t.Fatal(err)
	}
	epoch := fmt.Sprint(opened.Ref.Epoch)
	var wait db.BoardWait
	if err := json.Unmarshal([]byte(run("wait", "--epoch", epoch, "--scope", "api", "--next-action", "verify", "--unblocker", "build", "--condition", "check:check_passed:build:api", "--condition", "install:installed:deploy:web@test", "--ttl", "1h", "--op", "wait-1")), &wait); err != nil {
		t.Fatal(err)
	}
	if wait.Role != "owner" || wait.WaitID == 0 || wait.State != "waiting" || len(wait.Conditions) != 2 || wait.Conditions[0].Subject != "build:api" || wait.Conditions[1].Subject != "deploy:web@test" {
		t.Fatalf("wrong wait: %+v", wait)
	}
	run("cancel", "--epoch", epoch, "--wait-id", fmt.Sprint(wait.WaitID), "--op", "cancel-1")
	var waits []db.BoardWait
	if err := json.Unmarshal([]byte(run("waits", "--epoch", epoch)), &waits); err != nil || len(waits) != 1 || waits[0].WaitID != wait.WaitID || waits[0].State != db.AwaitedFactStateSuperseded || waits[0].Delivery != "" {
		t.Fatalf("status after cancel: %+v, %v", waits, err)
	}
}

func TestBoardWakeBatchRechecksPeerAndPersistsOutcome(t *testing.T) {
	for _, outcome := range []string{"revoked", "wrong peer", "unknown", "delivered"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			_, paths, pid, start := setupBoardCLIHome(t)
			pin := config.BoardSeatPin{BootID: db.BootID(), PID: pid, Start: start}
			set := func(reviewers []string) {
				writeBoardCLIConfig(t, paths, boardCLIConfig(db.BoardModeSelective, 1, "r9", "owner", []string{"owner", "build"}, reviewers, map[string]config.BoardSeatPin{"owner": pin}))
			}
			set(nil)
			s, err := openOrgDatabase(paths)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			now := time.Now().UTC().Add(-time.Hour)
			const project = "example/widget"
			p, err := s.AuthenticateLocalBoard(ctx, project)
			if err != nil {
				t.Fatal(err)
			}
			opened, err := s.OpenBoard(ctx, p, db.BoardOpen{OperationID: "open", Project: project, Attempt: "r9", Revision: strings.Repeat("a", 40), AssignmentBlock: "triple-9", Scopes: []string{"api"}, Members: []db.BoardMemberInput{{Role: "owner", Scopes: []string{"api"}}, {Role: "build", Scopes: []string{"api"}}}, ExpiresAt: now.Add(4 * time.Hour)}, now)
			if err != nil {
				t.Fatal(err)
			}
			for _, sub := range []string{"build:api", "check:ui"} {
				_, err := s.WaitBoard(ctx, p, db.BoardWaitRequest{OperationID: sub, Ref: opened.Ref, Conditions: []db.BoardCondition{{SourceKind: "check", Outcome: "check_passed", Subject: sub}}, Scope: []string{"api"}, NextAction: "verify", Unblocker: "build", TTL: time.Minute}, now)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.MaintainBoards(ctx, boardNow()); err != nil {
				t.Fatal(err)
			}
			projection, err := s.ListWakeOutboxObligations(ctx, boardNow())
			if err != nil || len(projection.Pending) != 2 {
				t.Fatalf("expiry: %+v %v", projection, err)
			}
			admitted := 0
			send := func(ctx context.Context, _ cockpit.NotificationTarget, body string, authorize func(context.Context, cockpit.OMPPeer) error) (bool, bool, error) {
				if strings.Count(body, " blocked next=unblock") != 2 || !strings.Contains(body, opened.Ref.Project) {
					t.Fatalf("lost wait: %q", body)
				}
				if outcome == "revoked" {
					set([]string{"owner"})
				}
				peer := cockpit.OMPPeer{PID: pid}
				if outcome == "wrong peer" {
					peer.PID++
				}
				if err := authorize(ctx, peer); err != nil {
					return false, false, err
				}
				admitted++
				if outcome == "unknown" {
					return false, true, errors.New("receipt lost")
				}
				return true, false, nil
			}
			if err := sendBoardBatch(ctx, s, paths, projection.Pending, cockpit.NotificationTarget{}, send); err != nil {
				t.Fatal(err)
			}
			if outcome == "revoked" {
				set(nil)
			}
			waits, err := s.BoardWaits(ctx, p, opened.Ref, boardNow())
			if err != nil || len(waits) != 2 {
				t.Fatalf("outcome %+v %v", waits, err)
			}
			expected := db.WakeOutboxStatePending
			count := 0
			switch outcome {
			case "delivered":
				expected = db.WakeOutboxStateDelivered
				count = 1
			case "unknown":
				expected = db.WakeOutboxStateDeliveryUnknown
				count = 1
			}
			for _, w := range waits {
				if w.Delivery != expected || admitted != count {
					t.Fatalf("admitted %d, wait %+v", admitted, w)
				}
			}
			if count == 1 {
				if err := sendBoardBatch(ctx, s, paths, projection.Pending, cockpit.NotificationTarget{}, send); err != nil || admitted != 1 {
					t.Fatalf("stale snapshot resent: %d %v", admitted, err)
				}
			}
		})
	}
}
