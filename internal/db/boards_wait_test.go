package db

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	be "github.com/gitmoot/gitmoot/internal/boardevidence"
)

var (
	boardWaitNow = boardTestNow.Add(time.Hour)
	// boardInstallCut proves both.
	boardInstalled = BoardCondition{SourceKind: "install", Subject: "deploy:web@test", Outcome: "installed"}
	boardVerified  = BoardCondition{SourceKind: "verification", Subject: "verify:web@test", Outcome: "verified"}
)

// boardWaitFixture is an open board with an evidence source the test controls.
type boardWaitFixture struct {
	*boardFixture
	path string
	ref  BoardRef
	cut  be.Snapshot
}

func newBoardWaitFixture(t *testing.T) *boardWaitFixture {
	t.Helper()
	f := &boardWaitFixture{path: filepath.Join(t.TempDir(), "boards.db")}
	f.boardFixture = openBoardFixture(t, f.path)
	f.ref = f.open(0).Ref
	f.cut = boardInstallCut(f.ref)
	f.connect()
	return f
}

func (f *boardWaitFixture) connect() {
	f.s.SetBoardEvidenceReader(func(context.Context, *sql.Tx, be.Target, int64) (be.Snapshot, error) {
		return f.cut, nil
	}, nil)
}

// evidence sets what the source says next, without reading it.
func (f *boardWaitFixture) evidence(what string) {
	f.t.Helper()
	position := f.cut.Position + 1
	f.cut = boardInstallCut(f.ref)
	f.cut.Position = position
	switch what {
	case "installed":
		f.cut.Install.Verifications = nil
	case "gap":
		f.cut.Complete = false
	case "all":
	default:
		f.t.Fatalf("unknown evidence %q", what)
	}
}

func (f *boardWaitFixture) reconcile(what string, at time.Time) {
	f.t.Helper()
	f.evidence(what)
	f.maintain(at)
}

func (f *boardWaitFixture) request(unblocker, scope string, conditions ...BoardCondition) BoardWaitRequest {
	return BoardWaitRequest{OperationID: f.op(), Ref: f.ref, Conditions: conditions, Scope: []string{scope},
		NextAction: "verify", Unblocker: unblocker, TTL: 2 * time.Hour}
}

func (f *boardWaitFixture) wait(role string, in BoardWaitRequest) BoardWait {
	f.t.Helper()
	w, err := f.s.WaitBoard(context.Background(), f.as(role), in, boardWaitNow)
	if err != nil {
		f.t.Fatalf("wait of %s: %v", role, err)
	}
	return w
}

func (f *boardWaitFixture) cancel(role string, id int64) error {
	_, err := f.s.CancelBoardWait(context.Background(), f.as(role), BoardWaitCancel{OperationID: f.op(), Ref: f.ref, WaitID: id}, boardWaitNow)
	return err
}

// wantWait compares what the owner sees of a wait.
func (f *boardWaitFixture) wantWait(what string, id int64, state, delivery string) {
	f.t.Helper()
	waits, err := f.s.BoardWaits(context.Background(), f.as("lead"), f.ref, boardWaitNow)
	if err != nil {
		f.t.Fatalf("%s: %v", what, err)
	}
	i := slices.IndexFunc(waits, func(w BoardWait) bool { return w.WaitID == id })
	if i < 0 {
		f.t.Fatalf("%s: wait %d is not listed", what, id)
	}
	if waits[i].State != state || waits[i].Delivery != delivery {
		f.t.Fatalf("%s: wait is %q with delivery %q, want %q and %q", what, waits[i].State, waits[i].Delivery, state, delivery)
	}
}

// wantWakes compares every board wake ever queued, as "role:state".
func (f *boardWaitFixture) wantWakes(what string, want ...string) {
	f.t.Helper()
	got := strings.Fields(f.text(`SELECT COALESCE(group_concat(wake, ' '), '') FROM (SELECT target_role || ':' || state AS wake
		FROM wake_outbox WHERE source_kind = ? ORDER BY id)`, WakeOutboxSourceBoard))
	if !slices.Equal(got, want) {
		f.t.Fatalf("%s: board wakes %v, want %v", what, got, want)
	}
}

func (f *boardWaitFixture) lastWake(role string) int64 {
	f.t.Helper()
	id, err := strconv.ParseInt(f.text(`SELECT COALESCE(MAX(id), 0) FROM wake_outbox WHERE source_kind = ? AND target_role = ?`,
		WakeOutboxSourceBoard, role), 10, 64)
	if err != nil || id == 0 {
		f.t.Fatalf("no board wake for %s: %v", role, err)
	}
	return id
}

func (f *boardWaitFixture) claimWake(id int64) {
	f.t.Helper()
	if ok, err := f.s.ClaimWakeOutbox(context.Background(), id, nil, boardWaitNow); err != nil || !ok {
		f.t.Fatalf("claim wake %d: %t, %v", id, ok, err)
	}
}

func (f *boardWaitFixture) returnWake(id int64) {
	f.t.Helper()
	retried, _, err := f.s.FinishOrRetryWakeOutbox(context.Background(), []int64{id}, WakeOutboxStateFailed, "refused", 3, boardWaitNow)
	if err != nil || !retried {
		f.t.Fatalf("return wake %d: %t, %v", id, retried, err)
	}
}

func (f *boardWaitFixture) ordinaryWake(role string) (id string) {
	f.t.Helper()
	f.exec(`INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key) VALUES (?, '7001', ?, ?)`,
		WakeOutboxSourceWorkflowNote, role, WakeOutboxKindReply+":"+role)
	return f.text(`SELECT MAX(id) FROM wake_outbox`)
}

func TestBoardWaitWakesOnceWhenTheLastConditionClears(t *testing.T) {
	ctx := context.Background()
	f := newBoardWaitFixture(t)
	w := f.wait("ann", f.request("bob", "api", boardInstalled, boardVerified))
	f.reconcile("installed", boardWaitNow)
	f.wantWakes("one of two conditions")
	f.wantWait("one of two conditions", w.WaitID, AwaitedFactStateWaiting, "")

	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openBoardFixture(t, f.path)
	reopened.ops = f.ops
	f.boardFixture = reopened
	f.connect()
	f.reconcile("all", boardWaitNow)
	f.maintain(boardWaitNow)
	f.wantWakes("both conditions after a restart", "ann:pending")

	wake := f.lastWake("ann")
	for _, when := range []string{"before the claim", "after the claim"} {
		item, err := f.s.AuthorizeBoardWake(ctx, wake, boardWaitNow)
		if err != nil {
			t.Fatalf("authorize %s: %v", when, err)
		}
		if item.Kind != BoardKindReady || item.Recipient != "ann" || item.Responsible != "ann" || item.NextAction != "verify" ||
			item.Revision != boardTestRevision || item.BoardRef != f.ref || len(item.DependsOn) != 2 {
			t.Fatalf("authorized item %s = %+v", when, item)
		}
		if when == "before the claim" {
			f.claimWake(wake)
		}
	}
	if err := f.s.FinishWakeOutbox(ctx, []int64{wake}, WakeOutboxStateDelivered, "", boardWaitNow); err != nil {
		t.Fatal(err)
	}
	f.reconcile("gap", boardWaitNow)
	f.reconcile("all", boardWaitNow)
	f.wantWakes("evidence that flapped after delivery", "ann:delivered")
	f.wantWait("delivered", w.WaitID, AwaitedFactStateSatisfied, WakeOutboxStateDelivered)

	if waits, err := f.s.BoardWaits(ctx, f.as("bob"), f.ref, boardWaitNow); err != nil || len(waits) != 0 {
		t.Fatalf("bob sees %+v, %v; want none of ann's waits", waits, err)
	}
}

func TestBoardWaitAlreadyClearedAtRegistration(t *testing.T) {
	f := newBoardWaitFixture(t)
	f.reconcile("all", boardWaitNow)
	in := f.request("bob", "api", boardVerified, boardInstalled)
	first := f.wait("ann", in)
	if first.State != AwaitedFactStateSatisfied || first.Delivery != WakeOutboxStatePending {
		t.Fatalf("wait = %+v, want it satisfied with a pending wake", first)
	}
	replayed := f.wait("ann", in)
	again := f.wait("ann", f.request("bob", "api", boardInstalled, boardVerified, boardInstalled))
	if replayed.WaitID != first.WaitID || again.WaitID != first.WaitID {
		t.Fatalf("wait IDs %d, %d, %d; want one wait", first.WaitID, replayed.WaitID, again.WaitID)
	}
	f.wantWakes("the same wait three times", "ann:pending")
}

func TestBoardWakeFollowsItsEvidenceUntilItIsSent(t *testing.T) {
	ctx := context.Background()
	f := newBoardWaitFixture(t)
	f.reconcile("all", boardWaitNow)
	w := f.wait("ann", f.request("bob", "api", boardVerified))
	ordinary := f.ordinaryWake("ann")

	// The evidence goes away after the wake was queued, and nothing but the
	// check before delivery has read it since.
	f.evidence("gap")
	_, err := f.s.AuthorizeBoardWake(ctx, f.lastWake("ann"), boardWaitNow)
	wantBoardErr(t, "wake on withdrawn evidence", err, ErrBoardConflict)
	f.wantWakes("withdrawn", "ann:superseded")
	f.wantWait("withdrawn", w.WaitID, AwaitedFactStateWaiting, "")

	// Now it goes away between the claim and the send.
	f.reconcile("all", boardWaitNow)
	second := f.lastWake("ann")
	f.claimWake(second)
	f.evidence("gap")
	_, err = f.s.AuthorizeBoardWake(ctx, second, boardWaitNow)
	wantBoardErr(t, "claimed wake on withdrawn evidence", err, ErrBoardConflict)
	f.returnWake(second)
	f.maintain(boardWaitNow)
	f.wantWakes("claimed, refused and returned", "ann:superseded", "ann:superseded")
	f.wantWait("claimed, refused and returned", w.WaitID, AwaitedFactStateWaiting, "")

	f.reconcile("all", boardWaitNow)
	f.wantWakes("restored", "ann:superseded", "ann:superseded", "ann:pending")
	if _, err := f.s.AuthorizeBoardWake(ctx, f.lastWake("ann"), boardWaitNow); err != nil {
		t.Fatalf("wake on restored evidence: %v", err)
	}
	if state := f.text(`SELECT state FROM wake_outbox WHERE id = ?`, ordinary); state != WakeOutboxStatePending {
		t.Fatalf("ann's ordinary wake is %s, want it untouched", state)
	}
}

func TestBoardWakeStaysPendingWhileItsRoleHasNoProcess(t *testing.T) {
	ctx := context.Background()
	f := newBoardWaitFixture(t)
	f.reconcile("all", boardWaitNow)
	w := f.wait("ann", f.request("bob", "api", boardVerified))
	f.policy.IsBound = func(role string) bool { return role != "ann" }
	_, err := f.s.AuthorizeBoardWake(ctx, f.lastWake("ann"), boardWaitNow)
	wantBoardErr(t, "wake for an unbound role", err, ErrBoardUnavailable)
	f.wantWait("unbound", w.WaitID, AwaitedFactStateSatisfied, WakeOutboxStatePending)
	f.policy.IsBound = func(string) bool { return true }
	if _, err := f.s.AuthorizeBoardWake(ctx, f.lastWake("ann"), boardWaitNow); err != nil {
		t.Fatalf("wake once the role is bound: %v", err)
	}
	f.wantWakes("bound again", "ann:pending")
}

func TestBoardWaitThatCannotClearGoesToItsEscalation(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		end   func(f *boardWaitFixture)
		state string
	}{
		"deadline": {func(f *boardWaitFixture) { f.maintain(boardWaitNow.Add(2 * time.Hour)) }, AwaitedFactStateExpired},
		"role lost its scope": {func(f *boardWaitFixture) {
			f.policy.InScope = func(role string) bool { return role != "ann" }
			f.maintain(boardWaitNow)
		}, AwaitedFactStateSuperseded},
		"role left the board": {func(f *boardWaitFixture) {
			if _, err := f.s.RevokeBoardMember(ctx, f.as("ann"), BoardRevoke{OperationID: f.op(), Ref: f.ref, Role: "ann"}, boardWaitNow); err != nil {
				f.t.Fatal(err)
			}
		}, AwaitedFactStateSuperseded},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardWaitFixture(t)
			f.reconcile("installed", boardWaitNow)
			w := f.wait("ann", f.request("bob", "api", boardInstalled, boardVerified))
			tc.end(f)
			f.wantWakes("ended", "lead:pending")
			f.wantWait("ended", w.WaitID, tc.state, WakeOutboxStatePending)
			later := boardWaitNow.Add(3 * time.Hour)
			f.reconcile("all", later)
			f.wantWakes("evidence after the end", "lead:pending")
			item, err := f.s.AuthorizeBoardWake(ctx, f.lastWake("lead"), later)
			if err != nil {
				t.Fatalf("authorize the escalation: %v", err)
			}
			if item.Kind != BoardKindBlocked || item.Recipient != "lead" || item.Responsible != "ann" || item.NextAction != "unblock" {
				t.Fatalf("escalation = %+v", item)
			}
		})
	}
}

// The verification happened two minutes after boardTestNow, and is first read
// when both deadlines are over.
func TestBoardWaitDeadlineIsJudgedByWhenTheEvidenceHappened(t *testing.T) {
	for name, tc := range map[string]struct {
		deadline time.Duration
		wake     string
	}{
		"in time":  {3 * time.Minute, "ann:pending"},
		"too late": {90 * time.Second, "lead:pending"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardWaitFixture(t)
			in := f.request("bob", "api", boardVerified)
			in.TTL, in.ExpiresAt = 0, boardTestNow.Add(tc.deadline)
			if _, err := f.s.WaitBoard(context.Background(), f.as("ann"), in, boardTestNow); err != nil {
				t.Fatal(err)
			}
			f.reconcile("all", boardWaitNow)
			f.wantWakes("first pass after the deadline", tc.wake)
		})
	}
}

func TestBoardWaitRefusesACycle(t *testing.T) {
	ctx := context.Background()
	f := newBoardWaitFixture(t)
	refused := func(what, role string, in BoardWaitRequest) {
		t.Helper()
		_, err := f.s.WaitBoard(ctx, f.as(role), in, boardWaitNow)
		wantBoardErr(t, what, err, ErrBoardConflict)
	}
	refused("a wait for oneself", "ann", f.request("ann", "api", boardVerified))
	ann := f.wait("ann", f.request("bob", "api", boardVerified))
	refused("two roles", "bob", f.request("ann", "api", boardInstalled))
	f.wait("bob", f.request("ann", "ui", boardInstalled)) // other work is not held up
	f.wait("bob", f.request("lead", "api", boardInstalled))
	refused("three roles", "lead", f.request("ann", "api", boardInstalled))
	if err := f.cancel("ann", ann.WaitID); err != nil {
		t.Fatal(err)
	}
	f.wait("lead", f.request("ann", "api", boardInstalled))
}

func TestBoardWaitEndsOnlyByItsWaiterOrTheOwner(t *testing.T) {
	f := newBoardWaitFixture(t)
	w := f.wait("ann", f.request("bob", "api", boardVerified))
	_, err := f.s.PostBoardChange(context.Background(), f.as("bob"), BoardPost{OperationID: f.op(), Ref: f.ref, Kind: BoardKindFinding,
		Basis: BoardBasisObserved, Scope: []string{"api"}, Replaces: w.EventID}, boardWaitNow)
	wantBoardErr(t, "a post in place of the evidence", err, ErrBoardConflict)
	wantBoardErr(t, "cancelled by the unblocker", f.cancel("bob", w.WaitID), ErrBoardConflict)
	f.wantWait("after both", w.WaitID, AwaitedFactStateWaiting, "")
	if err := f.cancel("ann", w.WaitID); err != nil {
		t.Fatal(err)
	}
	f.reconcile("all", boardWaitNow)
	f.wantWakes("evidence after the cancellation")
	f.wantWait("cancelled", w.WaitID, AwaitedFactStateSuperseded, "")
	wantBoardErr(t, "cancelled twice", f.cancel("ann", w.WaitID), ErrBoardConflict)

	// A wake that is queued but not sent can still be called back.
	queued := f.wait("ann", f.request("bob", "api", boardInstalled))
	if err := f.cancel("lead", queued.WaitID); err != nil {
		t.Fatal(err)
	}
	f.wantWakes("cancelled by the owner while queued", "ann:superseded")
}

func TestBoardRollbackRetiresWaitsAndWakesOnly(t *testing.T) {
	f := newBoardWaitFixture(t)
	f.reconcile("installed", boardWaitNow)
	f.wait("ann", f.request("bob", "api", boardInstalled))
	f.wait("lead", f.request("bob", "api", boardInstalled))
	waiting := f.wait("bob", f.request("ann", "ui", boardVerified))
	claimed := f.lastWake("lead")
	f.claimWake(claimed)
	ordinary := f.ordinaryWake("ann")
	f.exec(`INSERT INTO awaited_facts(waiter_role, subject_kind, subject_key, deadline) VALUES ('ann', ?, 'example/widget#7', '2099-01-01T00:00:00Z')`,
		AwaitedFactSubjectReviewVerdict)

	f.policy.Mode = BoardModeOff
	f.maintain(boardWaitNow)
	f.wantWakes("rolled back", "ann:superseded", "lead:attempted")
	f.returnWake(claimed)
	f.maintain(boardWaitNow)
	f.wantWakes("returned after the rollback", "ann:superseded", "lead:superseded")
	if state := f.text(`SELECT state FROM awaited_facts WHERE id = ?`, waiting.WaitID); state != AwaitedFactStateSuperseded {
		t.Fatalf("open wait is %s after the rollback, want superseded", state)
	}
	if state := f.text(`SELECT state FROM wake_outbox WHERE id = ?`, ordinary); state != WakeOutboxStatePending {
		t.Fatalf("ordinary wake is %s, want it untouched", state)
	}
	if state := f.text(`SELECT state FROM awaited_facts WHERE subject_kind = ?`, AwaitedFactSubjectReviewVerdict); state != AwaitedFactStateWaiting {
		t.Fatalf("ordinary review wait is %s, want it untouched", state)
	}

	f.policy.Mode, f.policy.Activation = BoardModeSelective, 2
	f.ref = f.open(f.ref.Epoch).Ref
	f.reconcile("all", boardWaitNow)
	f.wantWakes("evidence of the next generation", "ann:superseded", "lead:superseded")
}

func TestOrdinaryAwaitedFactsLeaveBoardWaitsAlone(t *testing.T) {
	ctx := context.Background()
	f := newBoardWaitFixture(t)
	w := f.wait("ann", f.request("bob", "api", boardVerified))
	if facts, err := f.s.ListAwaitedFacts(ctx, "ann", ""); err != nil || len(facts) != 0 {
		t.Fatalf("listed %+v, %v; want no board wait", facts, err)
	}
	if facts, err := f.s.ListDueAwaitedFacts(ctx, boardWaitNow.AddDate(1, 0, 0)); err != nil || len(facts) != 0 {
		t.Fatalf("due %+v, %v; want no board wait", facts, err)
	}
	if _, err := f.s.WithdrawAwaitedFact(ctx, w.WaitID, "ann", "done", boardWaitNow); err == nil {
		t.Fatal("withdrew a board wait past its board")
	}
	f.wantWait("untouched", w.WaitID, AwaitedFactStateWaiting, "")

	if err := f.cancel("ann", w.WaitID); err != nil {
		t.Fatal(err)
	}
	f.policy.Mode = BoardModeOff
	f.maintain(boardWaitNow)
	if out := f.maintain(boardWaitNow.Add(BoardRetention)); out.Purged != 1 {
		t.Fatalf("maintain = %+v, want the board purged", out)
	}
	if n := f.text(`SELECT COUNT(*) FROM awaited_facts`); n != "0" {
		t.Fatalf("%s waits outlived their purged board", n)
	}
}

func TestBoardWaitDoesNotRepeatAnOrdinaryReviewWake(t *testing.T) {
	ctx := context.Background()
	head := strings.Repeat("a", 40)
	approved := BoardCondition{SourceKind: "review", Subject: "pr:7:" + head + ":review:code", Outcome: "approved"}
	for name, tc := range map[string]struct {
		job      string
		delivery string
	}{
		"same verdict":  {"job-7", ""},
		"other verdict": {"job-70", WakeOutboxStatePending},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			if err := f.s.withBoardTx(ctx, ref, true, boardWaitNow, func(a *boardAccess) error {
				_, err := appendBoardChangeTx(ctx, a, BoardChange{Kind: BoardKindDone, Basis: BoardBasisVerified, SourceKind: approved.SourceKind,
					SourceID: "job-7", Subject: approved.Subject, Outcome: approved.Outcome, OccurredAt: boardTestNow})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			f.exec(`INSERT INTO awaited_facts(waiter_role, subject_kind, subject_key, deadline, state, resolution_detail)
				VALUES ('ann', ?, 'example/widget#7', '2099-01-01T00:00:00Z', 'satisfied', ?)`, AwaitedFactSubjectReviewVerdict,
				fmt.Sprintf("review verdict approved from reviewer job %s at head %s; findings=0", tc.job, head))
			w, err := f.s.WaitBoard(ctx, f.as("ann"), BoardWaitRequest{OperationID: f.op(), Ref: ref, Conditions: []BoardCondition{approved},
				Scope: []string{"api"}, NextAction: "merge", Unblocker: "bob", TTL: time.Hour}, boardWaitNow)
			if err != nil {
				t.Fatal(err)
			}
			if w.State != AwaitedFactStateSatisfied || w.Delivery != tc.delivery {
				t.Fatalf("wait is %q with delivery %q, want satisfied and %q", w.State, w.Delivery, tc.delivery)
			}
		})
	}
}

func TestBoardWaitRacesItsEvidence(t *testing.T) {
	ctx := context.Background()
	for range 5 {
		f := newBoardWaitFixture(t)
		other := openBoardFixture(t, f.path)
		f.evidence("all")
		cut := f.cut
		other.s.SetBoardEvidenceReader(func(context.Context, *sql.Tx, be.Target, int64) (be.Snapshot, error) {
			return cut, nil
		}, nil)
		ann, in := f.as("ann"), f.request("bob", "api", boardInstalled, boardVerified)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var waitErr, evidenceErr error
		wg.Go(func() {
			<-start
			_, waitErr = f.s.WaitBoard(ctx, ann, in, boardWaitNow)
		})
		wg.Go(func() {
			<-start
			_, evidenceErr = other.s.ReconcileBoardEvidence(ctx, f.ref, boardWaitNow)
		})
		close(start)
		wg.Wait()
		if waitErr != nil || evidenceErr != nil {
			t.Fatalf("wait: %v; evidence: %v", waitErr, evidenceErr)
		}
		f.wantWakes("whichever came first", "ann:pending")
	}
}
