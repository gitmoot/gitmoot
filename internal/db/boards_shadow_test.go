package db

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	br "github.com/gitmoot/gitmoot/internal/boardreplay"
)

// Exercise the real selectors in separate, invented stores. Only a string
// builder sees the proposed text. There is no daemon, seat or model here.
func TestBoardShadowHandoffs(t *testing.T) {
	for _, mode := range []string{BoardModeShadow, BoardModeShared, BoardModeSelective} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newBoardFixture(t)
			f.policy.Mode = mode
			ref := f.open(0).Ref
			// The same two mandatory handoffs are sent directly in every run.
			var links []BoardFallback
			var direct []int64
			for _, role := range []string{"ann", "bob"} {
				m, err := f.s.CreateMessage(ctx, Message{Sender: "lead", Recipient: role, Body: "answer the release question"})
				if err != nil || m.Status != "queued" {
					t.Fatalf("direct handoff for %s: %s %v", role, m.Status, err)
				}
				q := f.question("lead", role, ref)
				links = append(links, BoardFallback{EventID: q.EventID, SourceKind: "message", SourceID: fmt.Sprint(m.ID)})
				direct = append(direct, m.ID)
			}
			var total int64
			for i, role := range []string{"ann", "bob"} {
				p := f.as(role)
				if err := f.s.SubscribeBoard(ctx, p, BoardSubscribe{OperationID: f.op(), Ref: ref, Subscribed: true}, boardTestNow); err != nil {
					t.Fatal(err)
				}
				var out strings.Builder
				f.policy.Reviewers = []string{role}
				err := f.s.AttachBoardTurn(ctx, p, &out, attachNow)
				if !errors.Is(err, ErrBoardUnavailable) || out.Len() != 0 {
					t.Fatalf("review received %d bytes: %v", out.Len(), err)
				}
				f.policy.Reviewers = nil
				err = f.s.AttachBoardTurn(ctx, p, &out, attachNow)
				if mode == BoardModeShadow {
					if !errors.Is(err, ErrBoardUnavailable) || out.Len() != 0 {
						t.Fatalf("shadow wrote %d bytes: %v", out.Len(), err)
					}
					continue
				}
				if err != nil || out.Len() > boardTurnBytes {
					t.Fatalf("candidate bytes=%d: %v", out.Len(), err)
				}
				for j, link := range links {
					want := 0
					if i == j || mode == BoardModeShared {
						want = 1
					}
					if strings.Count(out.String(), "\n"+link.EventID+" ") != want {
						t.Fatalf("wrong recipients for %s: %q", link.EventID, out.String())
					}
				}
				total += int64(out.Len())
				t.Logf("%s recipient=%s at=%s addressed=%s context_only=%t candidate_bytes=%d", mode, role, boardTestNow, links[i].EventID, mode == BoardModeShared, out.Len())
				out.Reset()
				if err := f.s.AttachBoardTurn(ctx, p, &out, attachNow); err != nil || out.Len() != 0 {
					t.Fatalf("repeat candidate for %s: %d bytes %v", role, out.Len(), err)
				}
			}
			if mode == BoardModeShadow {
				if n := f.text(`SELECT (SELECT count(*) FROM board_receipts) + (SELECT count(*) FROM board_operations WHERE operation_id LIKE '@attach:%')`); n != "0" {
					t.Fatalf("shadow consumed %s receipts or claims", n)
				}
			} else {
				checkShadowCosts(t, f, ref, total)
			}
			f.policy.Mode = BoardModeOff
			if got := f.maintain(boardTestNow); got.RolledBack != 1 {
				t.Fatalf("rollback: %+v", got)
			}
			r := f.reconciler("lead")
			owed, err := f.s.UnresolvedBoard(ctx, r, ref, boardTestNow)
			if err != nil || owed.Remaining != 2 {
				t.Fatalf("expected both handoffs still owed: %+v %v", owed, err)
			}
			in := BoardReconcile{OperationID: f.op(), Ref: ref, Fallbacks: links}
			for range 2 {
				if got, err := f.s.ReconcileBoard(ctx, r, in, boardTestNow); err != nil || got.Remaining != 0 {
					t.Fatalf("direct recovery: %+v %v", got, err)
				}
			}
			f.policy.Mode, f.policy.Activation = BoardModeSelective, 2
			next := f.open(ref.Epoch).Ref
			p := subscribeBoardTurn(t, f, next)
			var out strings.Builder
			if err := f.s.AttachBoardTurn(ctx, p, &out, attachNow); err != nil || out.Len() != 0 {
				t.Fatalf("reactivation replayed retired work: %d bytes %v", out.Len(), err)
			}
			if got := f.maintain(boardTestNow.Add(BoardRetention)); got.Purged != 1 {
				t.Fatalf("retention: %+v", got)
			}
			if n := f.text(`SELECT count(*) FROM wake_outbox`); n != "2" {
				t.Fatalf("want exactly two direct notifications, got %s", n)
			}
			for i, id := range direct {
				role := []string{"ann", "bob"}[i]
				wake, err := strconv.ParseInt(f.text(`SELECT id FROM wake_outbox WHERE source_kind=? AND source_id=? AND target_role=? AND state='pending'`, WakeOutboxSourceWorkflowNote, fmt.Sprint(id), role), 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				if ok, err := f.s.ClaimWakeOutbox(ctx, wake, nil, boardTestNow); err != nil || !ok {
					t.Fatalf("claim direct wake: %t %v", ok, err)
				}
				if err := f.s.FinishWakeOutbox(ctx, []int64{wake}, WakeOutboxStateDelivered, "", boardTestNow); err != nil {
					t.Fatal(err)
				}
				if m, err := f.s.GetMessage(ctx, id, role); err != nil || m.Status != "submitted" {
					t.Fatalf("direct after rollback: %s %v", m.Status, err)
				}
			}
		})
	}
}

// Bridge the actual durable attachment claims, not a reconstruction of the
// rendered text, into the offline accounting path. No simulated arm is live.
func checkShadowCosts(t *testing.T, f *boardFixture, ref BoardRef, total int64) {
	t.Helper()
	start, end := boardTestNow, boardTestNow.Add(time.Hour)
	seen := true
	window := br.TimeWindow{Start: &start, End: &end}
	u := br.UnitInput{UnitID: "shadow", Project: ref.Project, Attempt: ref.Attempt, Owner: "lead", Roster: []string{"lead", "ann", "bob"},
		RosterSource: "invented", Arm: br.ArmShadow, Window: window, Coverage: &br.SourceCoverage{Wakes: &seen},
		Stratum: br.Stratum{ChangeSize: br.ChangeSizeSingle, QueueState: br.QueueEmpty}}
	base := br.Event{Project: ref.Project, Attempt: ref.Attempt, Revision: boardTestRevision, Epoch: int(ref.Epoch),
		EventID: "open", Sequence: 1, Actor: "lead", Kind: br.KindScopeAccepted, Basis: br.BasisObserved, OccurredAt: &start, ObservedAt: &start}
	u.Events = append(u.Events, base)
	rows, err := f.s.db.Query(`SELECT actor, operation_id, json_extract(result, '$.bytes') FROM board_operations WHERE operation_id LIKE '@attach:%' ORDER BY actor,operation_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var op string
		var size int64
		e := base
		if err := rows.Scan(&e.Recipient, &op, &size); err != nil {
			t.Fatal(err)
		}
		e.Sequence = int64(len(u.Events) + 1)
		e.Kind, e.WakeCause, e.DeliveryState = br.KindWake, "turn_attachment", "delivered"
		e.EventID = e.Recipient + "-" + strings.TrimPrefix(op, boardAttachmentPrefix)
		e.WakeID, e.DeliveryBytes = e.EventID, &size
		u.Events = append(u.Events, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	report, err := br.Replay(br.Dataset{ContractVersion: br.ContractVersion, ClassificationSource: "invented_fixture_v1", ObservationWindow: window, Units: []br.UnitInput{u}})
	if err != nil || len(report.UnitMeasurements) != 1 || report.UnitMeasurements[0].Arm != br.ArmShadow {
		t.Fatalf("missing shadow result: %+v %v", report, err)
	}
	m := report.UnitMeasurements[0].Measures
	if m.WakesTotal.Value == nil || *m.WakesTotal.Value != 0 || m.DeliveryBytes.Total == nil || *m.DeliveryBytes.Total != total || m.InputTokens.Total != nil {
		t.Fatalf("attachment charged as wake, lost bytes or invented tokens: %+v", m)
	}
}

func TestBoardShadowRestartWhileQueued(t *testing.T) {
	ctx := t.Context()
	f := newBoardWaitFixture(t)
	f.reconcile("installed", boardWaitNow)
	w := f.wait("ann", f.request("bob", "api", boardVerified))
	f.reconcile("gap", boardWaitNow)
	f.wantWakes("missing evidence")
	f.wantWait("gap", w.WaitID, AwaitedFactStateWaiting, "")
	f.reconcile("all", boardWaitNow)
	f.wantWakes("verified", "ann:pending")
	id := f.lastWake("ann")
	item, err := f.s.AuthorizeBoardWake(ctx, id, boardWaitNow)
	if err != nil || item.Recipient != "ann" || !slices.Contains(item.Scope, "api") {
		t.Fatalf("verified candidate: %+v %v", item, err)
	}
	t.Logf("selective recipient=%s cause=verified_dependency event=%s at=%s state=pending", item.Recipient, item.EventID, boardWaitNow)
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openBoardFixture(t, f.path)
	reopened.ops = f.ops
	f.boardFixture = reopened
	f.connect()
	f.policy.Mode = BoardModeOff
	if _, err := f.s.AuthorizeBoardWake(ctx, id, boardWaitNow); err == nil {
		t.Fatal("off allowed queued wake before maintenance")
	}
	f.maintain(boardWaitNow)
	f.wantWakes("restart off", "ann:superseded")
	f.policy.Mode, f.policy.Activation = BoardModeShadow, 2
	in := f.openInput(f.ref.Epoch)
	in.Revision = strings.Repeat("b", 40)
	next, err := f.s.OpenBoard(ctx, f.as("lead"), in, boardWaitNow)
	if err != nil {
		t.Fatal(err)
	}
	f.ref = next.Ref
	_, err = f.s.WaitBoard(ctx, f.as("ann"), f.request("bob", "api", boardVerified), boardWaitNow)
	wantBoardErr(t, "shadow registration", err, ErrBoardUnavailable)
	if _, err := f.s.AuthorizeBoardWake(ctx, id, boardWaitNow); err == nil {
		t.Fatal("replacement accepted a queued wake of the old head")
	}
	f.wantWakes("re-enabled on a replacement", "ann:superseded")
}
