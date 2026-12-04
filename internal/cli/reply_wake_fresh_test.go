package cli

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// orderedProbeResolver wraps the harness resolver with a readiness probe that
// records every probed role in order and answers from status.
func orderedProbeResolver(sink synchronousEventRuleTestSink, order *[]string, status func(role string) messageRecipientStatus) replyWakeDeliveryResolver {
	base := replyWakeTestDeliveryResolver(sink)
	return func(ctx context.Context) (replyWakeDelivery, error) {
		delivery, err := base(ctx)
		delivery.ready = func(_ context.Context, role string) (messageRecipientStatus, error) {
			*order = append(*order, role)
			return status(role), nil
		}
		return delivery, err
	}
}

func insertFreshOwnerFact(t *testing.T, store *db.Store) {
	t.Helper()
	insertAwaitedFactWakeForTest(t, store, db.AwaitedFactWakePayload{
		ID: 100, WaiterRole: "owner", SubjectKind: db.AwaitedFactSubjectReviewVerdict,
		SubjectKey: "acme/widget#47@head", State: db.AwaitedFactStateSatisfied,
	})
}

func insertLaneFacts(t *testing.T, store *db.Store, count int64) {
	t.Helper()
	for id := int64(1); id <= count; id++ {
		insertAwaitedFactWakeForTest(t, store, db.AwaitedFactWakePayload{
			ID: id, WaiterRole: "lane", SubjectKind: db.AwaitedFactSubjectReviewVerdict,
			SubjectKey: "acme/widget#46@head", State: db.AwaitedFactStateSatisfied,
		})
	}
}

// TestReplyWakeDrainTriesANewWakeBeforeTheTriedBacklog pins #2830: the live
// backlog was hundreds of rows for recipients that cannot take a wake, and
// sorting groups by key alone made a live seat's new wake wait for every one of
// them to be probed again. Groups some pass already held back now go after
// every group holding an untried row, whatever their keys.
func TestReplyWakeDrainTriesANewWakeBeforeTheTriedBacklog(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"lane", "w1:p1"}})
	ctx := context.Background()
	insertLaneFacts(t, store, 3)
	var order []string
	resolve := orderedProbeResolver(sink, &order, func(role string) messageRecipientStatus {
		if role == "lane" {
			return awaitingNextTurn
		}
		return messageRecipientStatus{state: org.StateIdle}
	})
	if _, err := drainReplyWakeOutboxWithHealth(ctx, store, time.Now().Add(time.Hour), time.Second, resolve); err == nil {
		t.Fatal("deferred lane wakes disappeared from health")
	}
	for _, row := range pendingRowsFor(t, store, "lane") {
		if row.LastError == "" {
			t.Fatalf("lane row %d was not held back with a reason: %+v", row.ID, row)
		}
	}

	insertFreshOwnerFact(t, store)
	order = nil
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, time.Now().Add(time.Hour), time.Second, resolve)
	if len(order) == 0 || order[0] != "owner" {
		t.Fatalf("probe order = %v, want the new owner wake tried before the deferred lane backlog", order)
	}
	if wake.promptCalls != 1 || len(pendingRowsFor(t, store, "owner")) != 0 {
		t.Fatalf("owner wake: prompts=%d pending=%d, want it delivered", wake.promptCalls, len(pendingRowsFor(t, store, "owner")))
	}
	if pending := pendingRowsFor(t, store, "lane"); len(pending) != 3 {
		t.Fatalf("lane rows pending = %d, want the backlog still held", len(pending))
	}
}

func insertFactFor(t *testing.T, store *db.Store, role string, id int64) {
	t.Helper()
	insertAwaitedFactWakeForTest(t, store, db.AwaitedFactWakePayload{
		ID: id, WaiterRole: role, SubjectKind: db.AwaitedFactSubjectReviewVerdict,
		SubjectKey: "acme/widget#48@head", State: db.AwaitedFactStateSatisfied,
	})
}

// markedWatch is a fresh watch past every row the store holds now, as after a
// full pass.
func markedWatch(t *testing.T, store *db.Store) *replyWakeFreshWatch {
	t.Helper()
	watch := &replyWakeFreshWatch{interval: time.Second}
	watch.mark(context.Background(), store)
	return watch
}

// TestReplyWakeFreshStepDeliversAWakeQueuedAfterAPass pins the other half of
// #2830: a live pass took about a minute, and a wake queued after it waited for
// the next one. Between passes, the fresh step drains only the groups of rows
// queued since, without probing the deferred backlog again.
func TestReplyWakeFreshStepDeliversAWakeQueuedAfterAPass(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"lane", "w1:p1"}, {"dev", "w1:p2"}})
	ctx := context.Background()
	insertLaneFacts(t, store, 3)
	var order []string
	resolve := orderedProbeResolver(sink, &order, func(role string) messageRecipientStatus {
		if role == "lane" {
			return awaitingNextTurn
		}
		return messageRecipientStatus{state: org.StateIdle}
	})
	watch := markedWatch(t, store)
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, time.Now().Add(time.Hour), time.Second, resolve)
	insertFactFor(t, store, "dev", 200)
	order = nil
	if err := drainFreshReplyWakeOutbox(ctx, store, time.Nanosecond, resolve, watch); err != nil {
		t.Fatal(err)
	}
	if len(order) != 1 || order[0] != "dev" {
		t.Fatalf("probe order = %v, want only the new dev wake", order)
	}
	if wake.promptCalls != 1 || len(pendingRowsFor(t, store, "dev")) != 0 {
		t.Fatalf("dev wake: prompts=%d pending=%d, want it delivered", wake.promptCalls, len(pendingRowsFor(t, store, "dev")))
	}
	if pending := pendingRowsFor(t, store, "lane"); len(pending) != 3 {
		t.Fatalf("lane rows pending = %d, want the backlog still held", len(pending))
	}
}

// Round-1 finding 1: a group the fresh step held back must not be skipped by
// the next full pass once its recipient can take the wake.
func TestReplyWakeFreshHoldLeavesTheGroupToTheNextFullPass(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"dev", "w1:p2"}})
	ctx := context.Background()
	state := org.StateWorking
	var order []string
	resolve := orderedProbeResolver(sink, &order, func(string) messageRecipientStatus {
		return messageRecipientStatus{state: state}
	})
	watch := markedWatch(t, store)
	insertFactFor(t, store, "dev", 200)
	if err := drainFreshReplyWakeOutbox(ctx, store, time.Hour, resolve, watch); err != nil {
		t.Fatal(err)
	}
	if wake.promptCalls != 0 || len(pendingRowsFor(t, store, "dev")) != 1 {
		t.Fatalf("fresh step: prompts=%d, want the working dev's wake held", wake.promptCalls)
	}
	state = org.StateIdle
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, time.Now(), time.Hour, resolve)
	if wake.promptCalls != 1 || len(pendingRowsFor(t, store, "dev")) != 0 {
		t.Fatalf("full pass: prompts=%d pending=%d, want the now idle dev's wake delivered", wake.promptCalls, len(pendingRowsFor(t, store, "dev")))
	}
}

// Round-1 finding 2: a fresh delivery error is the fresh step's own; the next
// full pass still delivers every other wake.
func TestReplyWakeFreshTransportErrorLeavesTheFullPassWhole(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"dev", "w1:p2"}, {"zed", "w1:p3"}})
	ctx := context.Background()
	var order []string
	resolve := orderedProbeResolver(sink, &order, func(string) messageRecipientStatus {
		return messageRecipientStatus{state: org.StateIdle}
	})
	insertFactFor(t, store, "zed", 300)
	watch := markedWatch(t, store)
	insertFactFor(t, store, "dev", 200)
	wake.onPrompt = func() error {
		if wake.pane == "w1:p2" {
			return errors.New("herdr transport closed")
		}
		return nil
	}
	if err := drainFreshReplyWakeOutbox(ctx, store, time.Nanosecond, resolve, watch); err == nil {
		t.Fatal("fresh step hid the dev transport error")
	}
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, time.Now().Add(time.Hour), time.Second, resolve)
	if len(pendingRowsFor(t, store, "zed")) != 0 || !slices.Contains(wake.panes, "w1:p3") {
		t.Fatalf("zed wake not delivered after the fresh error: panes=%v", wake.panes)
	}
}

// Round-2 finding: untried-first ordering runs a new wake before the tried
// backlog, so a delivery failure on the new wake must not end the full pass
// before an unrelated, now-deliverable wake. The failure is still returned.
func TestReplyWakeFullPassDeliversPastAnotherRecipientsTransportError(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"dev", "w1:p2"}, {"zed", "w1:p3"}})
	ctx := context.Background()
	devStatus := awaitingNextTurn
	var order []string
	resolve := orderedProbeResolver(sink, &order, func(role string) messageRecipientStatus {
		if role == "dev" {
			return devStatus
		}
		return messageRecipientStatus{state: org.StateIdle}
	})
	insertFactFor(t, store, "dev", 200)
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, time.Now().Add(time.Hour), time.Second, resolve)
	if len(pendingRowsFor(t, store, "dev")) != 1 || wake.promptCalls != 0 {
		t.Fatalf("dev wake was not held back by the first pass: prompts=%d", wake.promptCalls)
	}

	devStatus = messageRecipientStatus{state: org.StateIdle}
	insertFactFor(t, store, "zed", 300)
	wake.onPrompt = func() error {
		if wake.pane == "w1:p3" {
			return errors.New("herdr transport closed")
		}
		return nil
	}
	_, err := drainReplyWakeOutboxWithHealth(ctx, store, time.Now().Add(time.Hour), time.Second, resolve)
	if err == nil || !strings.Contains(err.Error(), "herdr transport closed") {
		t.Fatalf("full pass err = %v, want zed's transport error reported", err)
	}
	if len(pendingRowsFor(t, store, "dev")) != 0 || !slices.Contains(wake.panes, "w1:p2") {
		t.Fatalf("dev wake not delivered past zed's transport error: order=%v panes=%v", order, wake.panes)
	}
}

// Round-3 finding: only a failure whose outcome was recorded lets the pass go
// on. When the sink cannot record a claimed wake's outcome, the pass stops
// taking new claims, as on base.
func TestReplyWakeFullPassStopsWhenAnOutcomeWriteFails(t *testing.T) {
	store, sink, wake, home := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"dev", "w1:p2"}, {"zed", "w1:p3"}})
	ctx := context.Background()
	devStatus := awaitingNextTurn
	var order []string
	resolve := orderedProbeResolver(sink, &order, func(role string) messageRecipientStatus {
		if role == "dev" {
			return devStatus
		}
		return messageRecipientStatus{state: org.StateIdle}
	})
	insertFactFor(t, store, "dev", 200)
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, time.Now().Add(time.Hour), time.Second, resolve)
	if len(pendingRowsFor(t, store, "dev")) != 1 {
		t.Fatal("dev wake was not held back by the first pass")
	}

	raw, err := sql.Open("sqlite", config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TRIGGER reject_failed_wake_outcome BEFORE UPDATE OF state ON wake_outbox
		WHEN NEW.state = 'failed' BEGIN SELECT RAISE(ABORT, 'forced outcome write failure'); END;`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	devStatus = messageRecipientStatus{state: org.StateIdle}
	insertFactFor(t, store, "zed", 300)
	wake.onPrompt = func() error {
		if wake.pane == "w1:p3" {
			return errors.New("herdr transport closed")
		}
		return nil
	}
	_, err = drainReplyWakeOutboxWithHealth(ctx, store, time.Now().Add(time.Hour), time.Second, resolve)
	if err == nil || !strings.Contains(err.Error(), "forced outcome write failure") {
		t.Fatalf("full pass err = %v, want the lost outcome write reported", err)
	}
	if slices.Contains(wake.panes, "w1:p2") || len(pendingRowsFor(t, store, "dev")) != 1 {
		t.Fatalf("pass kept claiming after a lost outcome write: panes=%v order=%v", wake.panes, order)
	}
}

// failOutcomeWrite makes every terminal 'failed' outcome write rejected.
func failOutcomeWrite(t *testing.T, home string) {
	t.Helper()
	raw, err := sql.Open("sqlite", config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER reject_failed_wake_outcome_fresh BEFORE UPDATE OF state ON wake_outbox
		WHEN NEW.state = 'failed' BEGIN SELECT RAISE(ABORT, 'forced outcome write failure'); END;`); err != nil {
		t.Fatal(err)
	}
}

// Round-4 finding 1: the fresh step stops claiming after a lost outcome write,
// leaving later groups pending for the full pass.
func TestReplyWakeFreshStepStopsWhenAnOutcomeWriteFails(t *testing.T) {
	store, sink, wake, home := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"dev", "w1:p2"}, {"zed", "w1:p3"}})
	ctx := context.Background()
	var order []string
	resolve := orderedProbeResolver(sink, &order, func(string) messageRecipientStatus {
		return messageRecipientStatus{state: org.StateIdle}
	})
	watch := markedWatch(t, store)
	insertFactFor(t, store, "dev", 200)
	insertFactFor(t, store, "zed", 300)
	failOutcomeWrite(t, home)
	wake.onPrompt = func() error {
		if wake.pane == "w1:p2" {
			return errors.New("herdr transport closed")
		}
		return nil
	}
	err := drainFreshReplyWakeOutbox(ctx, store, time.Nanosecond, resolve, watch)
	if err == nil || !strings.Contains(err.Error(), "forced outcome write failure") {
		t.Fatalf("fresh step err = %v, want the lost outcome write reported", err)
	}
	if slices.Contains(wake.panes, "w1:p3") || len(pendingRowsFor(t, store, "zed")) != 1 {
		t.Fatalf("fresh step kept claiming after a lost outcome write: panes=%v order=%v", wake.panes, order)
	}
}

// Round-4 finding 2: herdr being unavailable is sink-wide, not the recipient's,
// so the full pass stops at the first group instead of failing every group.
func TestReplyWakeFullPassStopsWhenHerdrIsUnavailable(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"dev", "w1:p2"}, {"zed", "w1:p3"}})
	ctx := context.Background()
	var order []string
	resolve := orderedProbeResolver(sink, &order, func(string) messageRecipientStatus {
		return messageRecipientStatus{state: org.StateIdle}
	})
	insertFactFor(t, store, "dev", 200)
	insertFactFor(t, store, "zed", 300)
	wake.unavailable = true
	_, err := drainReplyWakeOutboxWithHealth(ctx, store, time.Now().Add(time.Hour), time.Second, resolve)
	if err == nil || !strings.Contains(err.Error(), "herdr unavailable") {
		t.Fatalf("full pass err = %v, want herdr unavailable", err)
	}
	if pending := len(pendingRowsFor(t, store, "dev")) + len(pendingRowsFor(t, store, "zed")); pending != 1 {
		t.Fatalf("pending rows = %d after a herdr outage, want the second group left pending (order=%v)", pending, order)
	}
}

// Round-1 finding 3: the fresh step never delivers an owner row, even when it
// cannot read the Owner Gram sender: owner wakes stay on the full Gram path.
func TestReplyWakeFreshStepNeverDeliversAnOwnerWakeToAPane(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}})
	ctx := context.Background()
	gram := &fakeOwnerGram{}
	base := ownerGramResolver(store, sink, gram)
	calls := 0
	resolve := func(ctx context.Context) (replyWakeDelivery, error) {
		calls++
		if calls == 1 {
			return replyWakeDelivery{}, errors.New("routing store unreadable")
		}
		return base(ctx)
	}
	watch := markedWatch(t, store)
	insertFreshOwnerFact(t, store)
	_ = drainFreshReplyWakeOutbox(ctx, store, time.Nanosecond, resolve, watch)
	if wake.promptCalls != 0 {
		t.Fatalf("owner wake went to pane %v, want it left for Owner Gram", wake.panes)
	}
	if len(pendingRowsFor(t, store, "owner")) != 1 {
		t.Fatal("owner wake not left pending for the full pass's Gram")
	}
}

// TestReplyWakeDrainLoopDeliversANewWakeWithinTheFreshInterval: between full
// passes the loop checks for new rows every fresh interval, so a new wake does
// not wait for the next full pass (#2830).
func TestReplyWakeDrainLoopDeliversANewWakeWithinTheFreshInterval(t *testing.T) {
	store, sink, _, home := reviewResultWakeHarness(t)
	ctx := context.Background()
	worker := defaultJobWorker(store, io.Discard, home)
	installReplyWakeProductionSink(t, worker, sink.sink)
	stdout := &syncBuffer{}
	loop := newReplyWakeDrainLoop(store, worker, nil, stdout)
	loop.fresh.interval = 20 * time.Millisecond
	// Full passes only at start: every later delivery is a fresh check's.
	stop := loop.start(ctx, time.Hour)
	defer stop()
	waitForDelivered := func(want int) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for {
			delivered, err := store.ListWakeOutbox(ctx, db.WakeOutboxStateDelivered)
			if err != nil {
				t.Fatal(err)
			}
			if len(delivered) >= want {
				return
			}
			if time.Now().After(deadline) {
				pending, _ := store.ListWakeOutbox(ctx, db.WakeOutboxStatePending)
				t.Fatalf("delivered = %d rows after 1s, want %d without waiting for the next full pass; pending=%+v log=%q", len(delivered), want, pending, stdout.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	insertReviewResultWake(t, store)
	waitForDelivered(1)
	insertAwaitedFactWakeForTest(t, store, db.AwaitedFactWakePayload{
		ID: 47, WaiterRole: "lane", SubjectKind: db.AwaitedFactSubjectReviewVerdict,
		SubjectKey: "acme/widget#47@head", State: db.AwaitedFactStateSatisfied, JobID: "review-47",
	})
	waitForDelivered(2)
}

// A fresh check reads only new rows, so it must not grade the outbox: only a
// full pass logs or remembers health.
func TestReplyWakeFreshCheckRecordsNoHealth(t *testing.T) {
	store := daemonWorkerStore(t)
	insertOptionalBlockedWake(t, store, "owner")
	ctx := context.Background()
	stdout := &syncBuffer{}
	loop := newReplyWakeDrainLoop(store, defaultJobWorker(store, io.Discard, t.TempDir()), newInflightJobTracker(ctx), stdout)
	loop.freshTick(ctx)
	if stdout.String() != "" {
		t.Fatalf("fresh check log = %q, want nothing", stdout.String())
	}
	loop.tick(ctx, time.Now().UTC())
	if !strings.Contains(stdout.String(), "reply wake outbox drain health:") {
		t.Fatalf("full pass log = %q, want the inert health it alone records", stdout.String())
	}
}
