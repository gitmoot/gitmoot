package cli

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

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
	if _, err := drainReplyWakeOutboxWithHealth(ctx, store, time.Now().Add(time.Hour), time.Second, resolve, nil); err == nil {
		t.Fatal("deferred lane wakes disappeared from health")
	}
	for _, row := range pendingRowsFor(t, store, "lane") {
		if row.LastError == "" {
			t.Fatalf("lane row %d was not held back with a reason: %+v", row.ID, row)
		}
	}

	insertFreshOwnerFact(t, store)
	order = nil
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, time.Now().Add(time.Hour), time.Second, resolve, nil)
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

// TestReplyWakeDrainDeliversAWakeQueuedMidPass pins the other half of #2830:
// a live pass took about a minute, and a wake queued during it waited for the
// pass to end and then for its turn in the next. The pass now looks for new
// rows between groups, at most every fresh interval, and drains their groups
// at once.
func TestReplyWakeDrainDeliversAWakeQueuedMidPass(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"lane", "w1:p1"}})
	ctx := context.Background()
	insertLaneFacts(t, store, 3)
	clock := time.Now().Add(time.Hour)
	watch := newReplyWakeFreshWatch(time.Second, func() time.Time { return clock })
	var order []string
	resolve := orderedProbeResolver(sink, &order, func(role string) messageRecipientStatus {
		if role != "lane" {
			return messageRecipientStatus{state: org.StateIdle}
		}
		if len(order) == 1 {
			// The owner's wake is queued while the pass works through the
			// lane backlog, and the fresh interval passes.
			insertFreshOwnerFact(t, store)
			clock = clock.Add(time.Second)
		}
		// Transient: probed again at each lane group, as on the live fleet.
		return messageRecipientStatus{state: org.StateWorking, reason: "recipient is offline or its binding is unresolved"}
	})
	watch.start(ctx, store)
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, clock, time.Second, resolve, &watch)
	if len(order) < 2 || order[0] != "lane" || order[1] != "owner" {
		t.Fatalf("probe order = %v, want the owner wake queued mid-pass tried right after the lane group in progress", order)
	}
	if wake.promptCalls != 1 || len(pendingRowsFor(t, store, "owner")) != 0 {
		t.Fatalf("owner wake: prompts=%d pending=%d, want it delivered by the pass it was queued in", wake.promptCalls, len(pendingRowsFor(t, store, "owner")))
	}
	if pending := pendingRowsFor(t, store, "lane"); len(pending) != 3 {
		t.Fatalf("lane rows pending = %d, want the backlog still held", len(pending))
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
