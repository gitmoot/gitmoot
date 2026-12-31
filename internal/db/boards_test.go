package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	boardTestProject  = "example/widget"
	boardTestRevision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

var boardTestNow = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// boardFixture is one process: a store with the policy its config would give.
// Changing policy or LocalRole changes what the next operation is proven to be.
type boardFixture struct {
	t      *testing.T
	s      *Store
	policy BoardPolicy
	err    error
	ops    int
}

func openBoardFixture(t *testing.T, path string) *boardFixture {
	t.Helper()
	store, err := openCachedTestStore(t, path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f := &boardFixture{t: t, s: store, policy: BoardPolicy{
		Mode: BoardModeSelective, Activation: 1, Attempt: "r1", Owner: "lead",
		Members: []string{"lead", "ann", "bob"}, RosterSource: "config",
		InScope: func(role string) bool { return role == "lead" || role == "ann" || role == "bob" },
		IsBound: func(string) bool { return true },
	}}
	store.SetBoardPolicy(func(_ context.Context, project string) (BoardPolicy, error) {
		if project != boardTestProject {
			return BoardPolicy{Mode: BoardModeOff}, nil
		}
		return f.policy, f.err
	})
	return f
}

func newBoardFixture(t *testing.T) *boardFixture {
	return openBoardFixture(t, filepath.Join(t.TempDir(), "boards.db"))
}

// as makes role the proven caller and returns its principal.
func (f *boardFixture) as(role string) BoardPrincipal {
	f.t.Helper()
	f.policy.LocalRole = role
	p, err := f.s.AuthenticateLocalBoard(context.Background(), boardTestProject)
	if err != nil {
		f.t.Fatalf("authenticate %s: %v", role, err)
	}
	return p
}

func (f *boardFixture) op() string {
	f.ops++
	return fmt.Sprintf("op-%d", f.ops)
}

func (f *boardFixture) openInput(expected int64) BoardOpen {
	return BoardOpen{OperationID: f.op(), Project: boardTestProject, Attempt: f.policy.Attempt, ExpectedEpoch: expected,
		Revision: boardTestRevision, AssignmentBlock: "block-1", Scopes: []string{"api", "ui"},
		Members: []BoardMemberInput{{Role: "lead", Scopes: []string{"api", "ui"}},
			{Role: "ann", Scopes: []string{"api", "ui"}}, {Role: "bob", Scopes: []string{"api"}}},
		ExpiresAt: boardTestNow.Add(24 * time.Hour)}
}

func (f *boardFixture) open(expected int64) BoardOpened {
	f.t.Helper()
	opened, err := f.s.OpenBoard(context.Background(), f.as(f.policy.Owner), f.openInput(expected), boardTestNow)
	if err != nil {
		f.t.Fatalf("open board: %v", err)
	}
	return opened
}

func (f *boardFixture) reserve(role string, ref BoardRef, mode string, scopes ...string) BoardClaimed {
	f.t.Helper()
	claimed, err := f.s.ClaimBoardWork(context.Background(), f.as(role), BoardClaim{OperationID: f.op(), Ref: ref,
		Action: BoardClaimReserve, Mode: mode, Scopes: scopes}, boardTestNow)
	if err != nil {
		f.t.Fatalf("reserve %v by %s: %v", scopes, role, err)
	}
	return claimed
}

func (f *boardFixture) question(from, to string, ref BoardRef) BoardChange {
	f.t.Helper()
	posted, err := f.s.PostBoardChange(context.Background(), f.as(from), f.questionInput(to, ref), boardTestNow)
	if err != nil {
		f.t.Fatalf("post question: %v", err)
	}
	return posted
}

func (f *boardFixture) questionInput(to string, ref BoardRef) BoardPost {
	return BoardPost{OperationID: f.op(), Ref: ref, Kind: BoardKindQuestion, Basis: BoardBasisObserved,
		Scope: []string{"api"}, Recipient: to, NextAction: "answer"}
}

func (f *boardFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.s.db.Exec(query, args...); err != nil {
		f.t.Fatalf("exec: %v\n%s", err, query)
	}
}

func (f *boardFixture) text(query string, args ...any) string {
	f.t.Helper()
	var out string
	if err := f.s.db.QueryRow(query, args...).Scan(&out); err != nil {
		f.t.Fatalf("query: %v\n%s", err, query)
	}
	return out
}

func (f *boardFixture) maintain(at time.Time) BoardMaintenance {
	f.t.Helper()
	out, err := f.s.MaintainBoards(context.Background(), at)
	if err != nil {
		f.t.Fatalf("maintain: %v", err)
	}
	return out
}

func wantBoardErr(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

func TestBoardsOffOrBrokenDenyAndWriteNothing(t *testing.T) {
	ctx := context.Background()
	for name, breakPolicy := range map[string]func(*boardFixture){
		"no resolver":    func(f *boardFixture) { f.s.SetBoardPolicy(nil) },
		"resolver error": func(f *boardFixture) { f.err = errors.New("unreadable") },
		"zero policy":    func(f *boardFixture) { f.policy = BoardPolicy{LocalRole: "lead"} },
		"off":            func(f *boardFixture) { f.policy.Mode = BoardModeOff },
		"unknown mode":   func(f *boardFixture) { f.policy.Mode = "on" },
		"no activation":  func(f *boardFixture) { f.policy.Activation = 0 },
		"no attempt":     func(f *boardFixture) { f.policy.Attempt = "" },
		"no roster":      func(f *boardFixture) { f.policy.Members = nil },
		"no scope":       func(f *boardFixture) { f.policy.InScope = nil },
		"reviewer":       func(f *boardFixture) { f.policy.Reviewers = []string{"Lead"} },
		"no local proof": func(f *boardFixture) { f.policy.LocalRole = "" },
		"other proof":    func(f *boardFixture) { f.policy.LocalRole = "ann" },
		"new activation": func(f *boardFixture) { f.policy.Activation++ },
		"new attempt":    func(f *boardFixture) { f.policy.Attempt = "r2" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			in := f.openInput(0)
			lead := f.as("lead")
			breakPolicy(f)
			_, err := f.s.OpenBoard(ctx, lead, in, boardTestNow)
			wantBoardErr(t, "open", err, ErrBoardUnavailable)
			// The new attempt itself is no way in for the old principal either.
			in.Attempt = "r2"
			_, err = f.s.OpenBoard(ctx, lead, in, boardTestNow)
			wantBoardErr(t, "open r2", err, ErrBoardUnavailable)
			if n := f.text(`SELECT (SELECT COUNT(*) FROM boards) + (SELECT COUNT(*) FROM board_operations)`); n != "0" {
				t.Fatalf("%s rows after a denied open, want 0", n)
			}
		})
	}
}

func TestBoardAbsentAndUnauthorizedLookTheSame(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	read := func(role string) error {
		_, err := f.s.BoardCurrent(ctx, f.as(role), BoardRead{Ref: BoardRef{Project: boardTestProject, Attempt: "r1"}}, boardTestNow)
		return err
	}
	absent := read("ann")
	in := f.openInput(0)
	in.Members = in.Members[:1] // lead only
	if _, err := f.s.OpenBoard(ctx, f.as("lead"), in, boardTestNow); err != nil {
		t.Fatal(err)
	}
	unauthorized := read("ann")
	if absent != ErrBoardUnavailable || unauthorized != ErrBoardUnavailable {
		t.Fatalf("absent = %v, unauthorized = %v, want the bare ErrBoardUnavailable for both", absent, unauthorized)
	}
	if err := read("lead"); err != nil {
		t.Fatalf("the member's read: %v", err)
	}
}

func TestBoardDeniesReviewersAndArchivedRoles(t *testing.T) {
	ctx := context.Background()
	job := `INSERT INTO jobs(id, agent, type, state, repo, payload, created_at) VALUES ('j', ?, ?, ?, 'Example/Widget', ?, ?)`
	before, after := "2026-02-01 00:00:00", "2026-03-01 12:30:00"
	onRevision := `{"head_sha":"` + boardTestRevision + `"}`
	for name, tc := range map[string]struct {
		sql    string
		args   []any
		denied bool
	}{
		"archived":               {`INSERT INTO org_role_archived(role, archived_at, observed_at) VALUES ('ann', 'x', 'x')`, nil, true},
		"archive pending":        {`INSERT INTO org_archive_pending(role, archived_at, observed_at) VALUES ('ann', 'x', 'x')`, nil, true},
		"active review":          {job, []any{"ann", "review", "running", `{}`, before}, true},
		"review since opening":   {job, []any{"ann", "review", "succeeded", `{}`, after}, true},
		"review of the revision": {job, []any{"ann", "review", "succeeded", onRevision, before}, true},
		"review by seat agent":   {job, []any{"ann-agent", "review", "running", `{}`, before}, true},
		// ReviewerIdentity: the role is the reviewer only without an agent.
		"whitespace agent":      {job, []any{"\t", "review", "running", `{"acting_org_role":" Ann "}`, before}, true},
		"review by role alone":  {job, []any{"", "review", "running", `{"acting_org_role":"Ann"}`, before}, true},
		"review she requested":  {job, []any{"other", "review", "running", `{"acting_org_role":"ann"}`, after}, false},
		"old unrelated review":  {job, []any{"ann", "review", "succeeded", `{}`, before}, false},
		"her implementation":    {job, []any{"ann", "implement", "running", onRevision, after}, false},
		"somebody else reviews": {job, []any{"other", "review", "running", onRevision, after}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			f.exec(`INSERT INTO org_seat_agent_identity(role, agent_name, pane_id, session, observed_at) VALUES ('ann', 'ann-agent', 'p', 's', 'x')`)
			f.exec(tc.sql, tc.args...)
			_, readErr := f.s.BoardCurrent(ctx, f.as("ann"), BoardRead{Ref: ref}, boardTestNow)
			in := f.openInput(ref.Epoch)
			_, openErr := f.s.OpenBoard(ctx, f.as("lead"), in, boardTestNow)
			if tc.denied {
				wantBoardErr(t, "read", readErr, ErrBoardUnavailable)
				wantBoardErr(t, "enrolling her again", openErr, ErrBoardInvalid)
			} else if readErr != nil || openErr != nil {
				t.Fatalf("read = %v, open = %v, want both allowed", readErr, openErr)
			}
		})
	}
}

func TestBoardExportNeedsApprovalAndHidesIdentities(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	f.question("ann", "bob", ref)
	f.reserve("ann", ref, BoardClaimExclusive, "api")
	_, err := f.s.ExportBoard(ctx, f.as("lead"), ref, boardTestNow)
	wantBoardErr(t, "export without approval", err, ErrBoardUnavailable)
	f.policy.AllowExport = true
	_, err = f.s.ExportBoard(ctx, f.as("ann"), ref, boardTestNow)
	wantBoardErr(t, "export by a member", err, ErrBoardUnavailable)
	_, err = f.s.ExportBoard(ctx, f.as("lead"), ref, boardTestNow)
	wantBoardErr(t, "live export", err, ErrBoardUnavailable)
	if _, err := f.s.CloseBoard(ctx, f.as("lead"), BoardClose{Ref: ref, OperationID: f.op()}, boardTestNow); err != nil {
		t.Fatal(err)
	}
	checkExport := func(want string) {
		t.Helper()
		out, err := f.s.ExportBoard(ctx, f.as("lead"), ref, boardTestNow)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(out)
		if err != nil || string(data) != want {
			t.Fatalf("unexpected disclosure: %s, %v; want %s", data, err, want)
		}
	}
	checkExport(`{"suppressed":true}`)
	ref = f.open(ref.Epoch).Ref
	f.question("ann", "bob", ref)
	f.question("lead", "bob", ref)
	f.question("bob", "ann", ref)
	f.question("bob", "lead", ref)
	if _, err := f.s.CloseBoard(ctx, f.as("lead"), BoardClose{Ref: ref, OperationID: f.op()}, boardTestNow); err != nil {
		t.Fatal(err)
	}
	checkExport(`{"suppressed":false,"contributions":4}`)
	f.policy.Reviewers = []string{"lead"}
	_, err = f.s.ExportBoard(ctx, f.as("lead"), ref, boardTestNow)
	wantBoardErr(t, "export by a reviewing owner", err, ErrBoardUnavailable)
}

// A process dies inside a write, after answers nobody received. What it had
// committed is still there and is replayed once; the unfinished write is gone.
func TestBoardOperationsReplayOnceAfterCrash(t *testing.T) {
	const helperPathEnv = "GITMOOT_BOARD_CRASH_HELPER_PATH"
	type written struct {
		Opened  BoardOpened
		Posted  BoardChange
		Claimed BoardClaimed
	}
	ctx := context.Background()
	path := os.Getenv(helperPathEnv)
	crash := path != ""
	if !crash {
		path = filepath.Join(t.TempDir(), "boards.db")
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBoardOperationsReplayOnceAfterCrash$")
		cmd.Env = append(os.Environ(), helperPathEnv+"="+path)
		output, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 42 {
			t.Fatalf("helper ended with %v, want its crash\n%s", err, output)
		}
		// The unfinished write reached the file, so there is something to recover.
		if info, err := os.Stat(path + "-wal"); err != nil || info.Size() < 1<<20 {
			t.Fatalf("WAL after the crash = %+v, %v, want the unfinished write in it", info, err)
		}
	}
	f := openBoardFixture(t, path)
	in := f.openInput(0)
	if crash {
		var out written
		var err error
		if out.Opened, err = f.s.OpenBoard(ctx, f.as("lead"), in, boardTestNow); err != nil {
			t.Fatal(err)
		}
		if out.Posted, err = f.s.PostBoardChange(ctx, f.as("ann"), f.questionInput("bob", out.Opened.Ref), boardTestNow); err != nil {
			t.Fatal(err)
		}
		out.Claimed = f.reserve("ann", out.Opened.Ref, BoardClaimExclusive, "api")
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".json", raw, 0o600); err != nil {
			t.Fatal(err)
		}
		f.exec(`PRAGMA cache_size = 5`) // a large write goes to the WAL before its commit
		err = f.s.withBoard(ctx, f.as("ann"), out.Opened.Ref, true, boardTestNow, func(a *boardAccess) error {
			for _, unfinished := range []string{
				`UPDATE board_changes SET retired_seq = 99`,
				`UPDATE boards SET scopes = hex(zeroblob(1048576))`,
			} {
				if _, err := a.tx.ExecContext(ctx, unfinished); err != nil {
					return err
				}
			}
			os.Exit(42)
			return nil
		})
		t.Fatalf("still running: %v", err)
	}

	var before written
	raw, err := os.ReadFile(path + ".json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &before); err != nil {
		t.Fatal(err)
	}
	first, posted, claimed := before.Opened, before.Posted, before.Claimed
	if check := f.text(`PRAGMA integrity_check`); check != "ok" {
		t.Fatalf("integrity check: %s", check)
	}
	page, err := f.s.BoardCurrent(ctx, f.as("ann"), BoardRead{Ref: first.Ref}, boardTestNow)
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("current items after the crash = %+v, %v, want the question and the claim", page.Items, err)
	}
	_, err = f.s.ClaimBoardWork(ctx, f.as("bob"), BoardClaim{OperationID: "bob-1", Ref: first.Ref, Action: BoardClaimReserve,
		Mode: BoardClaimExclusive, Scopes: []string{"api"}}, boardTestNow)
	wantBoardErr(t, "claim over the one made before the crash", err, ErrBoardConflict)
	// The callers never saw the answers and retry with the same operation IDs.
	post := f.questionInput("bob", first.Ref)
	if again := f.reserve("ann", first.Ref, BoardClaimExclusive, "api"); again.Claim.ClaimID != claimed.Claim.ClaimID {
		t.Fatalf("replayed claim = %+v, want %+v", again, claimed)
	}
	later := boardTestNow.Add(time.Hour)
	again, err := f.s.OpenBoard(ctx, f.as("lead"), in, later)
	if err != nil || again.Ref != first.Ref {
		t.Fatalf("replayed open = %+v, %v, want %+v", again, err, first)
	}
	repost, err := f.s.PostBoardChange(ctx, f.as("ann"), post, later)
	if err != nil || repost.EventID != posted.EventID || !repost.ObservedAt.Equal(posted.ObservedAt) {
		t.Fatalf("replayed post = %+v, %v, want %+v", repost, err, posted)
	}
	post.NextAction = "fix"
	_, err = f.s.PostBoardChange(ctx, f.as("ann"), post, later)
	wantBoardErr(t, "same operation ID, other input", err, ErrBoardConflict)
	if n := f.text(`SELECT (SELECT COUNT(*) FROM boards) || '/' || (SELECT COUNT(*) FROM board_changes)`); n != "1/2" {
		t.Fatalf("boards/changes = %s, want 1/2", n)
	}
}

// Two projects use the same attempt, roles, scopes and operation IDs. Nothing
// of one is visible, usable or in the way in the other.
func TestBoardProjectsWithEqualNamesStayApart(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	projects := []string{"example/one", "example/two"}
	f.s.SetBoardPolicy(func(_ context.Context, project string) (BoardPolicy, error) {
		if !slices.Contains(projects, project) {
			return BoardPolicy{Mode: BoardModeOff}, nil
		}
		return f.policy, nil
	})
	as := func(role string, i int) BoardPrincipal {
		t.Helper()
		f.policy.LocalRole = role
		p, err := f.s.AuthenticateLocalBoard(ctx, projects[i])
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	var refs [2]BoardRef
	var asked, claims [2]BoardChange
	var cursors [2]string
	open, question := f.openInput(0), f.questionInput("bob", BoardRef{})
	reserve := BoardClaim{OperationID: "claim-1", Action: BoardClaimReserve, Mode: BoardClaimExclusive, Scopes: []string{"api"}}
	for i, project := range projects {
		open.Project = project
		opened, err := f.s.OpenBoard(ctx, as("lead", i), open, boardTestNow)
		if err != nil {
			t.Fatalf("open %s: %v", project, err)
		}
		refs[i] = opened.Ref
		question.Ref, reserve.Ref = opened.Ref, opened.Ref
		if asked[i], err = f.s.PostBoardChange(ctx, as("ann", i), question, boardTestNow); err != nil {
			t.Fatalf("post in %s: %v", project, err)
		}
		claimed, err := f.s.ClaimBoardWork(ctx, as("ann", i), reserve, boardTestNow)
		if err != nil {
			t.Fatalf("claim in %s: %v", project, err)
		}
		claims[i] = claimed.Claim
		page, err := f.s.BoardChanges(ctx, as("ann", i), BoardRead{Ref: opened.Ref, Limit: 1}, boardTestNow)
		if err != nil || len(page.Items) != 1 || page.Items[0].EventID != asked[i].EventID {
			t.Fatalf("changes of %s = %+v, %v, want only its own", project, page.Items, err)
		}
		cursors[i] = page.Cursor
	}
	if refs[0].Epoch == refs[1].Epoch || asked[0].EventID == asked[1].EventID || claims[0].ClaimID == claims[1].ClaimID {
		t.Fatalf("projects share an identity: %+v %+v %+v", refs, asked, claims)
	}

	count := `SELECT (SELECT COUNT(*) FROM board_changes) || '/' || (SELECT COUNT(*) FROM board_operations) || '/' || (SELECT COUNT(*) FROM board_receipts)`
	before := f.text(count)
	mixed := refs[1]
	mixed.Epoch = refs[0].Epoch // the first project's generation under the second's name
	for name, tc := range map[string]struct {
		principal int
		ref       BoardRef
		want      error
	}{
		"principal of the other project":  {0, refs[1], ErrBoardUnavailable},
		"generation of the other project": {1, mixed, ErrBoardStale},
	} {
		lead, ann := as("lead", tc.principal), as("ann", tc.principal)
		f.policy.LocalRole = "ann"
		question.OperationID, question.Ref = "cross-post", tc.ref
		reserve.OperationID, reserve.Ref = "cross-claim", tc.ref
		_, err := f.s.BoardCurrent(ctx, ann, BoardRead{Ref: tc.ref}, boardTestNow)
		wantBoardErr(t, name+": current", err, tc.want)
		_, err = f.s.BoardChanges(ctx, ann, BoardRead{Ref: tc.ref}, boardTestNow)
		wantBoardErr(t, name+": changes", err, tc.want)
		_, err = f.s.PostBoardChange(ctx, ann, question, boardTestNow)
		wantBoardErr(t, name+": post", err, tc.want)
		_, err = f.s.ClaimBoardWork(ctx, ann, reserve, boardTestNow)
		wantBoardErr(t, name+": claim", err, tc.want)
		f.policy.LocalRole = "lead"
		_, err = f.s.CloseBoard(ctx, lead, BoardClose{OperationID: "cross-close", Ref: tc.ref}, boardTestNow)
		wantBoardErr(t, name+": close", err, tc.want)
	}

	// Identifiers copied from the first project into valid calls for the second.
	_, err := f.s.BoardChanges(ctx, as("ann", 1), BoardRead{Ref: refs[1], Cursor: cursors[0]}, boardTestNow)
	wantBoardErr(t, "copied cursor", err, ErrBoardStale)
	_, err = f.s.ClaimBoardWork(ctx, as("ann", 1), BoardClaim{OperationID: "copied-claim", Ref: refs[1],
		Action: BoardClaimRelease, ClaimID: claims[0].ClaimID}, boardTestNow)
	wantBoardErr(t, "copied claim", err, ErrBoardConflict)
	err = f.s.ConfirmBoardChanges(ctx, as("bob", 1), BoardConfirm{Ref: refs[1], EventIDs: []string{asked[0].EventID}, Stage: BoardStageSeen}, boardTestNow)
	wantBoardErr(t, "copied event in a receipt", err, ErrBoardInvalid)
	err = f.s.AuthorizeBoardDelivery(ctx, BoardDelivery{Ref: refs[1], EventID: asked[0].EventID, Role: "bob"}, boardTestNow)
	wantBoardErr(t, "copied event in a delivery", err, ErrBoardInvalid)
	if after := f.text(count); after != before {
		t.Fatalf("changes/operations/receipts went from %s to %s", before, after)
	}

	if _, err := f.s.CloseBoard(ctx, as("lead", 0), BoardClose{OperationID: "close-1", Ref: refs[0]}, boardTestNow); err != nil {
		t.Fatal(err)
	}
	page, err := f.s.BoardCurrent(ctx, as("ann", 1), BoardRead{Ref: refs[1]}, boardTestNow)
	if err != nil || page.State != BoardStateOpen || len(page.Items) != 2 {
		t.Fatalf("second project after closing the first = %+v, %v, want it untouched", page, err)
	}
}

// Two processes race for the same scope: exactly one exclusive claim wins, and
// the loser learns who holds it.
func TestBoardExclusiveClaimRace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "boards.db")
	a, b := openBoardFixture(t, path), openBoardFixture(t, path)
	ref := a.open(0).Ref
	for round := range 10 {
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		claims := make([]BoardClaimed, 2)
		for i, side := range []struct {
			f    *boardFixture
			role string
		}{{a, "ann"}, {b, "bob"}} {
			p := side.f.as(side.role)
			in := BoardClaim{OperationID: fmt.Sprintf("race-%d", round), Ref: ref, Action: BoardClaimReserve,
				Mode: BoardClaimExclusive, Scopes: []string{"api"}}
			wg.Go(func() {
				<-start
				claims[i], errs[i] = side.f.s.ClaimBoardWork(ctx, p, in, boardTestNow)
			})
		}
		close(start)
		wg.Wait()
		won := slices.Index(errs, nil)
		if won == -1 || errs[1-won] == nil {
			t.Fatalf("round %d: errors = %v, want exactly one winner", round, errs)
		}
		var conflict *BoardClaimConflict
		if !errors.As(errs[1-won], &conflict) || !errors.Is(errs[1-won], ErrBoardConflict) ||
			conflict.Claims[0].Holder != claims[won].Claim.Holder {
			t.Fatalf("round %d: loser got %v, want the winner's claim", round, errs[1-won])
		}
		winner := []*boardFixture{a, b}[won]
		if _, err := winner.s.ClaimBoardWork(ctx, winner.as(claims[won].Claim.Holder), BoardClaim{OperationID: fmt.Sprintf("free-%d", round),
			Ref: ref, Action: BoardClaimRelease, ClaimID: claims[won].Claim.ClaimID}, boardTestNow); err != nil {
			t.Fatalf("release: %v", err)
		}
	}
}

func TestBoardClaimLifecycle(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	claim := func(role, action, id string, at time.Time) (BoardClaimed, error) {
		return f.s.ClaimBoardWork(ctx, f.as(role), BoardClaim{OperationID: f.op(), Ref: ref, Action: action, ClaimID: id}, at)
	}

	held := f.reserve("ann", ref, BoardClaimExclusive, "api")
	if got := f.reserve("lead", ref, BoardClaimExclusive, "ui"); len(got.Overlaps) != 0 {
		t.Fatalf("disjoint claim reports overlaps: %+v", got.Overlaps)
	}
	advisory := f.reserve("bob", ref, BoardClaimAdvisory, "api")
	if len(advisory.Overlaps) != 1 || advisory.Overlaps[0].ClaimID != held.Claim.ClaimID {
		t.Fatalf("advisory claim overlaps = %+v, want ann's", advisory.Overlaps)
	}
	_, err := f.s.ClaimBoardWork(ctx, f.as("bob"), BoardClaim{OperationID: f.op(), Ref: ref, Action: BoardClaimReserve,
		Mode: BoardClaimAdvisory, Scopes: []string{"ui"}}, boardTestNow)
	wantBoardErr(t, "claim outside bob's assignment", err, ErrBoardInvalid)

	_, err = claim("bob", BoardClaimTransfer, held.Claim.ClaimID, boardTestNow)
	wantBoardErr(t, "takeover without an offer", err, ErrBoardConflict)
	_, err = claim("bob", BoardClaimRelease, held.Claim.ClaimID, boardTestNow)
	wantBoardErr(t, "release by another role", err, ErrBoardConflict)
	offer := BoardPost{OperationID: f.op(), Ref: ref, Kind: BoardKindReady, Basis: BoardBasisObserved, Scope: []string{"api"},
		Recipient: "bob", NextAction: BoardActionAcceptTransfer, ClaimID: held.Claim.ClaimID}
	if _, err := f.s.PostBoardChange(ctx, f.as("ann"), offer, boardTestNow); err != nil {
		t.Fatalf("offer: %v", err)
	}
	moved, err := claim("bob", BoardClaimTransfer, held.Claim.ClaimID, boardTestNow)
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if c := moved.Claim; c.ClaimID != held.Claim.ClaimID || c.Holder != "bob" || c.ClaimFrom != "ann" || c.Successor != "bob" {
		t.Fatalf("transferred claim = %+v", c)
	}

	left, err := claim("bob", BoardClaimAbandon, held.Claim.ClaimID, boardTestNow)
	if err != nil || left.Claim.Holder != "" {
		t.Fatalf("abandon = %+v, %v", left, err)
	}
	page, err := f.s.BoardCurrent(ctx, f.as("ann"), BoardRead{Ref: ref}, boardTestNow)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(page.Items, func(c BoardChange) bool { return c.EventID == left.Claim.EventID && c.Holder == "" }) {
		t.Fatalf("the abandoned claim is not visibly unowned: %+v", page.Items)
	}
	if slices.ContainsFunc(page.Items, func(c BoardChange) bool { return c.Kind == BoardKindReady }) {
		t.Fatalf("the accepted offer is still current: %+v", page.Items)
	}
	taken := f.reserve("ann", ref, BoardClaimExclusive, "api")
	page, err = f.s.BoardCurrent(ctx, f.as("ann"), BoardRead{Ref: ref}, boardTestNow)
	if err != nil || slices.ContainsFunc(page.Items, func(c BoardChange) bool { return c.ClaimID == held.Claim.ClaimID }) {
		t.Fatalf("the abandoned claim is still current after %s: %+v, %v", taken.Claim.ClaimID, page.Items, err)
	}
}

func TestBoardExpiredClaimIsUnownedNotTakenOver(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	in := BoardClaim{OperationID: f.op(), Ref: ref, Action: BoardClaimReserve, Mode: BoardClaimExclusive,
		Scopes: []string{"api"}, ExpiresAt: boardTestNow.Add(time.Hour)}
	if _, err := f.s.ClaimBoardWork(ctx, f.as("ann"), in, boardTestNow); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		at     time.Time
		holder string
	}{{boardTestNow.Add(time.Hour - time.Second), "ann"}, {boardTestNow.Add(time.Hour), ""}} {
		page, err := f.s.BoardCurrent(ctx, f.as("bob"), BoardRead{Ref: ref}, tc.at)
		if err != nil || len(page.Items) != 1 || page.Items[0].Holder != tc.holder {
			t.Fatalf("at %s: %+v, %v, want one claim held by %q", tc.at, page.Items, err, tc.holder)
		}
	}
}

func TestBoardEndStopsEveryAction(t *testing.T) {
	ctx := context.Background()
	later := boardTestNow.Add(48 * time.Hour)
	for name, tc := range map[string]struct {
		end   func(f *boardFixture, ref BoardRef)
		at    time.Time
		want  error
		state string
	}{
		"closed": {func(f *boardFixture, ref BoardRef) {
			if _, err := f.s.CloseBoard(ctx, f.as("lead"), BoardClose{OperationID: f.op(), Ref: ref}, boardTestNow); err != nil {
				f.t.Fatal(err)
			}
		}, boardTestNow, ErrBoardClosed, BoardStateClosed},
		"expired":  {func(f *boardFixture, ref BoardRef) {}, later, ErrBoardClosed, BoardStateExpired},
		"replaced": {func(f *boardFixture, ref BoardRef) { f.open(ref.Epoch) }, boardTestNow, ErrBoardStale, BoardStateSuperseded},
		"mode changed": {func(f *boardFixture, ref BoardRef) { f.policy.Mode = BoardModeShared }, boardTestNow,
			ErrBoardClosed, BoardStateRolledBack},
		"switched off and on": {func(f *boardFixture, ref BoardRef) { f.policy.Activation++ }, boardTestNow,
			ErrBoardClosed, BoardStateRolledBack},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			claim := BoardClaim{OperationID: f.op(), Ref: ref, Action: BoardClaimReserve, Mode: BoardClaimExclusive, Scopes: []string{"api"}}
			claimed, err := f.s.ClaimBoardWork(ctx, f.as("ann"), claim, boardTestNow)
			if err != nil {
				t.Fatal(err)
			}
			page, err := f.s.BoardChanges(ctx, f.as("ann"), BoardRead{Ref: ref}, boardTestNow)
			if err != nil {
				t.Fatal(err)
			}
			f.exec(`INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key, state)
				VALUES (?, ?, 'bob', 'k', 'pending'), (?, ?, 'lead', 'k', 'attempted'), ('directive', '1', 'bob', 'k', 'pending')`,
				WakeOutboxSourceBoard, fmt.Sprintf("%d:1", ref.Epoch), WakeOutboxSourceBoard, fmt.Sprintf("%d:1", ref.Epoch))
			tc.end(f, ref)

			_, err = f.s.ClaimBoardWork(ctx, f.as("ann"), claim, tc.at)
			wantBoardErr(t, "retry of the granted claim", err, tc.want)
			_, err = f.s.PostBoardChange(ctx, f.as("ann"), f.questionInput("bob", ref), tc.at)
			wantBoardErr(t, "new post", err, tc.want)
			_, err = f.s.BoardChanges(ctx, f.as("ann"), BoardRead{Ref: ref, Cursor: page.Cursor}, tc.at)
			wantBoardErr(t, "read with the old cursor", err, tc.want)
			err = f.s.ConfirmBoardChanges(ctx, f.as("ann"), BoardConfirm{Ref: ref, EventIDs: []string{claimed.Claim.EventID}, Stage: BoardStageActed}, tc.at)
			wantBoardErr(t, "receipt", err, tc.want)
			err = f.s.AuthorizeBoardDelivery(ctx, BoardDelivery{Ref: ref, EventID: claimed.Claim.EventID, Role: "bob"}, tc.at)
			wantBoardErr(t, "delivery", err, tc.want)

			f.maintain(tc.at)
			if state := f.text(`SELECT state FROM boards WHERE epoch = ?`, ref.Epoch); state != tc.state {
				t.Fatalf("recorded state = %s, want %s", state, tc.state)
			}
			if wakes := f.text(`SELECT group_concat(state) FROM (SELECT state FROM wake_outbox ORDER BY id)`); wakes != "superseded,attempted,pending" {
				t.Fatalf("wakes = %s, want only the unsent board wake retired", wakes)
			}
			owned, err := f.s.BoardCurrent(ctx, f.as("lead"), BoardRead{Ref: ref}, tc.at)
			if err != nil || len(owned.Items) != 1 || owned.Items[0].Holder != "" || owned.State != tc.state {
				t.Fatalf("the owner sees %+v, %v, want one unowned claim", owned, err)
			}
		})
	}
}

// A role that is enrolled again gets nothing from before: neither the replaced
// generation nor results of its own old operations.
func TestBoardReplacementStartsFresh(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	firstOpen := f.openInput(0)
	first, err := f.s.OpenBoard(ctx, f.as("lead"), firstOpen, boardTestNow)
	if err != nil {
		t.Fatal(err)
	}
	asked := f.questionInput("bob", first.Ref)
	if _, err := f.s.PostBoardChange(ctx, f.as("lead"), asked, boardTestNow); err != nil {
		t.Fatal(err)
	}

	f.policy.Owner = "ann"
	in := f.openInput(first.Ref.Epoch)
	in.Members = in.Members[:2]
	second, err := f.s.OpenBoard(ctx, f.as("ann"), in, boardTestNow)
	if err != nil {
		t.Fatal(err)
	}
	if second.ReplacedEpoch != first.Ref.Epoch || second.Ref.Epoch <= first.Ref.Epoch || second.ReplacedUnresolved != 1 {
		t.Fatalf("replacement = %+v, want a higher epoch and the open question", second)
	}
	page, err := f.s.BoardCurrent(ctx, f.as("ann"), BoardRead{Ref: second.Ref}, boardTestNow)
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("new generation = %+v, %v, want empty", page.Items, err)
	}
	for name, op := range map[string]func() error{
		"old post": func() error { _, err := f.s.PostBoardChange(ctx, f.as("lead"), asked, boardTestNow); return err },
		"old generation": func() error {
			_, err := f.s.BoardChanges(ctx, f.as("lead"), BoardRead{Ref: first.Ref}, boardTestNow)
			return err
		},
	} {
		wantBoardErr(t, name+" by the former owner", op(), ErrBoardStale)
	}
	_, err = f.s.OpenBoard(ctx, f.as("lead"), firstOpen, boardTestNow)
	wantBoardErr(t, "old open by the former owner", err, ErrBoardUnavailable)
	f.policy.Owner = "lead"
	_, err = f.s.OpenBoard(ctx, f.as("lead"), firstOpen, boardTestNow)
	wantBoardErr(t, "old open after becoming owner again", err, ErrBoardStale)
	stale := f.openInput(first.Ref.Epoch)
	_, err = f.s.OpenBoard(ctx, f.as("lead"), stale, boardTestNow)
	wantBoardErr(t, "replacing a generation that is not the newest", err, ErrBoardStale)
}

func TestBoardNewOwnerSeesOnlyUnresolvedOldWork(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	in := f.openInput(0)
	in.Members = []BoardMemberInput{in.Members[0], in.Members[2]}
	first, err := f.s.OpenBoard(ctx, f.as("lead"), in, boardTestNow)
	if err != nil {
		t.Fatal(err)
	}
	finding := f.questionInput("", first.Ref)
	finding.Kind, finding.NextAction = BoardKindFinding, ""
	if _, err := f.s.PostBoardChange(ctx, f.as("bob"), finding, boardTestNow); err != nil {
		t.Fatal(err)
	}
	open := f.question("bob", "lead", first.Ref)
	f.policy.Owner, f.policy.AllowExport = "ann", true
	f.open(first.Ref.Epoch)

	owed, err := f.s.UnresolvedBoard(ctx, f.reconciler("ann"), first.Ref, boardTestNow)
	if err != nil || len(owed.Items) != 1 || owed.Items[0].EventID != open.EventID {
		t.Fatalf("old generation = %+v, %v, want only the open question", owed.Items, err)
	}
	_, err = f.s.BoardChanges(ctx, f.as("ann"), BoardRead{Ref: first.Ref}, boardTestNow)
	wantBoardErr(t, "old history", err, ErrBoardUnavailable)
	_, err = f.s.ExportBoard(ctx, f.as("ann"), first.Ref, boardTestNow)
	wantBoardErr(t, "old export", err, ErrBoardUnavailable)
}

func TestBoardRevokedMemberLosesEverything(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	f.reserve("bob", ref, BoardClaimExclusive, "api")
	ask := f.question("ann", "bob", ref)
	page, err := f.s.BoardChanges(ctx, f.as("bob"), BoardRead{Ref: ref}, boardTestNow)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key, state) VALUES (?, ?, 'bob', 'k', 'pending')`,
		WakeOutboxSourceBoard, fmt.Sprintf("%d:%d", ref.Epoch, ask.Seq))
	delivery := BoardDelivery{Ref: ref, EventID: ask.EventID, Role: "bob", Wake: true}
	if err := f.s.AuthorizeBoardDelivery(ctx, delivery, boardTestNow); err != nil {
		t.Fatalf("delivery before the revocation: %v", err)
	}

	_, err = f.s.RevokeBoardMember(ctx, f.as("ann"), BoardRevoke{OperationID: f.op(), Ref: ref, Role: "bob"}, boardTestNow)
	wantBoardErr(t, "revocation by another member", err, ErrBoardUnavailable)
	out, err := f.s.RevokeBoardMember(ctx, f.as("lead"), BoardRevoke{OperationID: f.op(), Ref: ref, Role: "bob"}, boardTestNow)
	if err != nil || len(out.Abandoned) != 1 || out.Abandoned[0].Holder != "" {
		t.Fatalf("revoke = %+v, %v, want one abandoned claim", out, err)
	}
	_, err = f.s.BoardChanges(ctx, f.as("bob"), BoardRead{Ref: ref, Cursor: page.Cursor}, boardTestNow)
	wantBoardErr(t, "old page", err, ErrBoardUnavailable)
	wantBoardErr(t, "queued delivery", f.s.AuthorizeBoardDelivery(ctx, delivery, boardTestNow), ErrBoardUnavailable)
	if state := f.text(`SELECT state FROM wake_outbox`); state != "superseded" {
		t.Fatalf("bob's wake is %s, want superseded", state)
	}
}

func TestBoardDeliveryGate(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		mode, role string
		subscribe  bool
		wake       bool
		want       error
	}{
		"wake the recipient":              {BoardModeSelective, "bob", false, true, nil},
		"wake a bystander":                {BoardModeSelective, "lead", true, true, ErrBoardConflict},
		"attach for a subscriber":         {BoardModeShared, "lead", true, false, nil},
		"attach without subscription":     {BoardModeShared, "lead", false, false, ErrBoardConflict},
		"echo to the author":              {BoardModeSelective, "ann", true, false, ErrBoardConflict},
		"shared never wakes":              {BoardModeShared, "bob", false, true, ErrBoardUnavailable},
		"shadow delivers nothing":         {BoardModeShadow, "bob", true, false, ErrBoardUnavailable},
		"nobody outside the board at all": {BoardModeSelective, "eve", false, true, ErrBoardUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			f.policy.Mode = tc.mode
			ref := f.open(0).Ref
			ask := f.question("ann", "bob", ref)
			if tc.subscribe {
				if err := f.s.SubscribeBoard(ctx, f.as(tc.role), BoardSubscribe{OperationID: f.op(), Ref: ref, Subscribed: true}, boardTestNow); err != nil {
					t.Fatal(err)
				}
			}
			f.policy.LocalRole = "" // the daemon proves no role
			delivery := BoardDelivery{Ref: ref, EventID: ask.EventID, Role: tc.role, Wake: tc.wake}
			err := f.s.AuthorizeBoardDelivery(ctx, delivery, boardTestNow)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			// The same delivery once the recipient's process is gone.
			for name, isBound := range map[string]func(string) bool{
				"no binding check": nil, "binding revoked": func(role string) bool { return role != tc.role },
			} {
				f.policy.IsBound = isBound
				wantBoardErr(t, name, f.s.AuthorizeBoardDelivery(ctx, delivery, boardTestNow), ErrBoardUnavailable)
			}
		})
	}
}

func TestBoardAnswerRetiresQuestionAndItsWake(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	ask := f.question("ann", "lead", ref)
	f.exec(`INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key, state) VALUES (?, ?, 'lead', 'k', 'pending')`,
		WakeOutboxSourceBoard, fmt.Sprintf("%d:%d", ref.Epoch, ask.Seq))
	answer := BoardPost{OperationID: f.op(), Ref: ref, Kind: BoardKindFinding, Basis: BoardBasisObserved, Scope: []string{"api"}, Replaces: ask.EventID}
	_, err := f.s.PostBoardChange(ctx, f.as("bob"), answer, boardTestNow)
	wantBoardErr(t, "answer by a role that was not asked", err, ErrBoardConflict)
	if _, err := f.s.PostBoardChange(ctx, f.as("lead"), answer, boardTestNow); err != nil {
		t.Fatal(err)
	}
	if state := f.text(`SELECT state FROM wake_outbox`); state != "superseded" {
		t.Fatalf("wake for the answered question is %s, want superseded", state)
	}
	err = f.s.AuthorizeBoardDelivery(ctx, BoardDelivery{Ref: ref, EventID: ask.EventID, Role: "lead", Wake: true}, boardTestNow)
	wantBoardErr(t, "delivery of the answered question", err, ErrBoardConflict)
}

func TestBoardReadsPageRepeatablyAndTrackReceipts(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	var asked []string
	for range 5 {
		asked = append(asked, f.question("ann", "bob", ref).EventID)
	}
	if err := f.s.SubscribeBoard(ctx, f.as("bob"), BoardSubscribe{OperationID: f.op(), Ref: ref, Subscribed: true}, boardTestNow); err != nil {
		t.Fatal(err)
	}
	ids := func(items []BoardChange) []string {
		var out []string
		for _, item := range items {
			out = append(out, item.EventID)
		}
		return out
	}
	var got []string
	in := BoardRead{Ref: ref, Limit: 2}
	for more := true; more; {
		page, err := f.s.BoardChanges(ctx, f.as("bob"), in, boardTestNow)
		if err != nil {
			t.Fatal(err)
		}
		same, err := f.s.BoardChanges(ctx, f.as("bob"), in, boardTestNow)
		if err != nil || !slices.Equal(ids(same.Items), ids(page.Items)) {
			t.Fatalf("repeated page = %v, %v, want %v", ids(same.Items), err, ids(page.Items))
		}
		got, in.Cursor, more = append(got, ids(page.Items)...), page.Cursor, page.More
	}
	if !slices.Equal(got, asked) {
		t.Fatalf("pages = %v, want %v", got, asked)
	}
	_, err := f.s.BoardChanges(ctx, f.as("ann"), in, boardTestNow)
	wantBoardErr(t, "another role's cursor", err, ErrBoardStale)

	// Only the confirmed item leaves the unread feed, not those before it.
	unread := func() []string {
		page, err := f.s.BoardChanges(ctx, f.as("bob"), BoardRead{Ref: ref, Unread: true}, boardTestNow)
		if err != nil {
			t.Fatal(err)
		}
		return ids(page.Items)
	}
	confirm := func(stage string) {
		if err := f.s.ConfirmBoardChanges(ctx, f.as("bob"), BoardConfirm{Ref: ref, EventIDs: asked[2:3], Stage: stage}, boardTestNow); err != nil {
			t.Fatal(err)
		}
	}
	confirm(BoardStageDelivered)
	if got := unread(); !slices.Equal(got, asked) {
		t.Fatalf("unread after delivery = %v, want all: delivered is not seen", got)
	}
	confirm(BoardStageSeen)
	if got, want := unread(), slices.Concat(asked[:2], asked[3:]); !slices.Equal(got, want) {
		t.Fatalf("unread = %v, want %v", got, want)
	}
	page, err := f.s.BoardCurrent(ctx, f.as("ann"), BoardRead{Ref: ref}, boardTestNow)
	if err != nil || len(page.Items[2].Receipts) != 2 || len(page.Items[1].Receipts) != 0 {
		t.Fatalf("receipts = %+v, %v, want two on the third item only", page.Items, err)
	}
}

func TestBoardEvidenceComesOnlyFromTheVerifier(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	post := f.questionInput("bob", ref)
	post.Basis = BoardBasisVerified
	_, err := f.s.PostBoardChange(ctx, f.as("ann"), post, boardTestNow)
	wantBoardErr(t, "a member asserting verified", err, ErrBoardInvalid)

	evidence := func(version int64, outcome string) BoardEvidence {
		return BoardEvidence{Ref: ref, Revision: boardTestRevision, SourceKind: "check", SourceID: "run-7", SourceVersion: version,
			Subject: "unit", Outcome: outcome, Scope: []string{"api"}, OccurredAt: boardTestNow}
	}
	_, err = f.s.RecordBoardEvidence(ctx, evidence(1, "check_passed"), boardTestNow)
	wantBoardErr(t, "without a verifier", err, ErrBoardUnavailable)
	proven := false
	f.s.SetBoardEvidenceVerifier(func(ctx context.Context, tx *sql.Tx, e BoardEvidence) error {
		if !proven {
			return errors.New("no such run")
		}
		return nil
	})
	_, err = f.s.RecordBoardEvidence(ctx, evidence(1, "check_passed"), boardTestNow)
	wantBoardErr(t, "unproven", err, ErrBoardInvalid)
	proven = true
	other := evidence(1, "check_passed")
	other.Revision = strings.Repeat("b", 40)
	_, err = f.s.RecordBoardEvidence(ctx, other, boardTestNow)
	wantBoardErr(t, "another revision", err, ErrBoardInvalid)

	current := func() string {
		return f.text(`SELECT COALESCE(group_concat(source_version || outcome), '') FROM
			(SELECT * FROM board_changes WHERE basis = 'verified' AND retired_seq = 0 ORDER BY seq)`)
	}
	record := func(version int64, outcome string) BoardChange {
		change, err := f.s.RecordBoardEvidence(ctx, evidence(version, outcome), boardTestNow)
		if err != nil {
			t.Fatal(err)
		}
		return change
	}
	first := record(2, "check_failed")
	if again := record(2, "check_failed"); again.EventID != first.EventID {
		t.Fatalf("repeated evidence got %s, want %s", again.EventID, first.EventID)
	}
	changed := evidence(2, "check_failed")
	changed.Scope = []string{"api", "ui"}
	_, err = f.s.RecordBoardEvidence(ctx, changed, boardTestNow)
	wantBoardErr(t, "same version with another scope", err, ErrBoardConflict)
	proven = false
	withdrawn, err := f.s.RecordBoardEvidence(ctx, evidence(2, "check_failed"), boardTestNow)
	wantBoardErr(t, "repeated evidence that was withdrawn", err, ErrBoardInvalid)
	if withdrawn.EventID != "" || strings.Contains(err.Error(), "no such run") {
		t.Fatalf("the refusal returns %+v and says %q, want neither the record nor the verifier's reason", withdrawn, err)
	}
	proven = true
	record(3, "check_passed")
	record(1, "check_failed") // arrives late
	if got := current(); got != "3check_passed" {
		t.Fatalf("current evidence = %s, want the newest version only", got)
	}
	record(3, "check_failed")
	if got := current(); got != "3check_passed,3check_failed" {
		t.Fatalf("current evidence = %s, want both contradicting outcomes", got)
	}
}

func TestBoardMaintenanceDecidesWhatMayGo(t *testing.T) {
	ctx := context.Background()
	muchLater := boardTestNow.Add(BoardRetention + 24*time.Hour)
	for name, tc := range map[string]struct {
		setup        func(f *boardFixture, ref BoardRef)
		purged       int
		unreconciled int
		state        string
	}{
		"ended long ago": {func(f *boardFixture, ref BoardRef) { f.policy.Mode = BoardModeOff }, 1, 0, ""},
		"unresolved question": {func(f *boardFixture, ref BoardRef) {
			f.question("ann", "bob", ref)
			f.policy.Mode = BoardModeOff
		}, 0, 1, BoardStateRolledBack},
		"uncertain wake": {func(f *boardFixture, ref BoardRef) {
			f.exec(`INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key, state) VALUES (?, ?, 'bob', 'k', 'attempted')`,
				WakeOutboxSourceBoard, fmt.Sprintf("%d:1", ref.Epoch))
			f.policy.Mode = BoardModeOff
		}, 0, 1, BoardStateRolledBack},
		"held": {func(f *boardFixture, ref BoardRef) {
			f.policy.Mode, f.policy.Preserve = BoardModeOff, []string{"r1"}
		}, 0, 0, BoardStateRolledBack},
		"unconfigured, holds unknown": {func(f *boardFixture, ref BoardRef) {
			f.policy = BoardPolicy{Mode: BoardModeOff}
		}, 0, 0, BoardStateRolledBack},
		"another attempt": {func(f *boardFixture, ref BoardRef) { f.policy.Attempt = "r2" }, 1, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			tc.setup(f, ref)
			if out := f.maintain(boardTestNow); out.RolledBack != 1 || out.Purged != 0 {
				t.Fatalf("first run = %+v, want one rollback", out)
			}
			if out := f.maintain(boardTestNow.Add(BoardRetention - time.Second)); out.Purged != 0 || len(out.Unreconciled) != 0 {
				t.Fatalf("run within retention = %+v, want nothing", out)
			}
			if out := f.maintain(muchLater); out.Purged != tc.purged || len(out.Unreconciled) != tc.unreconciled {
				t.Fatalf("run after retention = %+v, want %d purged and %d unreconciled", out, tc.purged, tc.unreconciled)
			}
			if tc.state != "" {
				if state := f.text(`SELECT state FROM boards WHERE epoch = ?`, ref.Epoch); state != tc.state {
					t.Fatalf("state = %s, want %s", state, tc.state)
				}
				return
			}
			for _, table := range []string{"boards", "board_members", "board_changes", "board_receipts", "board_operations"} {
				if n := f.text(`SELECT COUNT(*) FROM ` + table); n != "0" {
					t.Fatalf("%s keeps %s rows after the purge", table, n)
				}
			}
			f.policy.Mode, f.policy.Attempt, f.policy.Activation = BoardModeSelective, "r1", 2
			in := f.openInput(0)
			in.ExpiresAt = muchLater.Add(time.Hour)
			again, err := f.s.OpenBoard(ctx, f.as("lead"), in, muchLater)
			if err != nil || again.Ref.Epoch <= ref.Epoch {
				t.Fatalf("epoch after the purge = %+v, %v, want above %d", again, err, ref.Epoch)
			}
		})
	}
}

// Broken configuration denies, but must not end or purge a board that a fixed
// configuration still wants.
func TestBoardMaintenanceLeavesUnreadableProjectsAlone(t *testing.T) {
	ctx := context.Background()
	for name, breakPolicy := range map[string]func(*boardFixture){
		"error":        func(f *boardFixture) { f.err = errors.New("unreadable") },
		"empty mode":   func(f *boardFixture) { f.policy.Mode = "" },
		"unknown mode": func(f *boardFixture) { f.policy.Mode = "selectve" },
		"no attempt":   func(f *boardFixture) { f.policy.Attempt = "" },
		"no resolver":  func(f *boardFixture) { f.s.SetBoardPolicy(nil) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			open := f.open(0).Ref
			f.exec(`INSERT INTO boards(project, attempt, revision, owner_role, roster_source, assignment_block, mode, activation,
				scopes, state, opened_at, expires_at, ended_at) SELECT project, 'r0', revision, owner_role, roster_source,
				assignment_block, mode, activation, scopes, 'closed', opened_at, expires_at, ? FROM boards`,
				formatWorkspaceTime(boardTestNow.Add(-2*BoardRetention)))
			breakPolicy(f)
			out, err := f.s.MaintainBoards(ctx, boardTestNow.Add(48*time.Hour))
			if err == nil || out.RolledBack+out.Expired+out.Purged != 0 {
				t.Fatalf("maintain = %+v, %v, want an error and no change", out, err)
			}
			if got := f.text(`SELECT group_concat(attempt || state) FROM (SELECT * FROM boards ORDER BY epoch)`); got != "r1open,r0closed" {
				t.Fatalf("boards = %s after maintenance of epoch %d", got, open.Epoch)
			}
		})
	}
}

func TestBoardReconcileReleasesRetention(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	ask := f.question("ann", "bob", ref)
	in := BoardReconcile{OperationID: f.op(), Ref: ref, Fallbacks: []BoardFallback{{EventID: ask.EventID, SourceKind: "note", SourceID: "7"}}}
	_, err := f.s.ReconcileBoard(ctx, f.reconciler("lead"), in, boardTestNow)
	wantBoardErr(t, "reconciling an open board", err, ErrBoardConflict)
	closed, err := f.s.CloseBoard(ctx, f.as("lead"), BoardClose{OperationID: f.op(), Ref: ref}, boardTestNow)
	if err != nil || len(closed.Unresolved) != 1 || closed.Unresolved[0].EventID != ask.EventID {
		t.Fatalf("close = %+v, %v, want the open question reported", closed, err)
	}
	_, err = f.s.ReconcileBoard(ctx, f.reconciler("lead"), in, boardTestNow)
	wantBoardErr(t, "a fallback that does not exist", err, ErrBoardInvalid)
	f.exec(`INSERT INTO workflow_notes(id, workflow_id, body, repo) VALUES (7, 'w', 'direct follow-up', ?)`, boardTestProject)
	out, err := f.s.ReconcileBoard(ctx, f.reconciler("lead"), in, boardTestNow)
	if err != nil || out.Remaining != 0 {
		t.Fatalf("reconcile = %+v, %v", out, err)
	}
	if got := f.maintain(boardTestNow.Add(BoardRetention)); got.Purged != 1 {
		t.Fatalf("maintain = %+v, want the reconciled board purged", got)
	}
	if body := f.text(`SELECT body FROM workflow_notes WHERE id = 7`); body != "direct follow-up" {
		t.Fatalf("the fallback record changed: %q", body)
	}
}
