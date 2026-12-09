package cli

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
)

// #3079: a freed cap slot goes to the oldest waiter still in line.
func TestRemoteCapQueueServesTheOldestLiveWaiterFirst(t *testing.T) {
	const window = 2 * time.Minute
	t0 := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	headroomFor := func(q *remoteCapQueue, provider, jobID string, now time.Time) int {
		t.Helper()
		got := -1
		stop := errors.New("probe")
		if err := q.reserve(provider, jobID, now, window, func(headroom int) error { got = headroom; return stop }); !errors.Is(err, stop) {
			t.Fatalf("reserve returned %v", err)
		}
		return got
	}

	q := newRemoteCapQueue()
	q.wait("anysandbox", "old", t0)
	q.wait("anysandbox", "young", t0.Add(20*time.Minute))
	q.wait("e2b", "other-provider", t0.Add(20*time.Minute))
	now := t0.Add(20*time.Minute + 10*time.Second)
	q.wait("anysandbox", "old", now) // a renewal keeps the first place
	if got := headroomFor(q, "anysandbox", "old", now); got != 0 {
		t.Fatalf("oldest waiter must leave room for %d, want 0", got)
	}
	if got := headroomFor(q, "anysandbox", "young", now); got != 1 {
		t.Fatalf("younger waiter must leave room for %d, want 1 (the older waiter)", got)
	}
	if got := headroomFor(q, "anysandbox", "newcomer", now); got != 2 {
		t.Fatalf("a review that never waited must leave room for %d, want every live waiter (2)", got)
	}

	// A failed reservation keeps the place; a successful one consumes it.
	if err := q.reserve("anysandbox", "old", now, window, func(int) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := headroomFor(q, "anysandbox", "young", now); got != 0 {
		t.Fatalf("after the oldest reserved, the next waiter must leave room for %d, want 0", got)
	}

	// A claimed waiter keeps its place through a long preparation, up to the
	// claim bound; an idle one that stopped being refused drops out.
	release := q.claim("anysandbox", "young", now, window)
	late := now.Add(remoteCapClaimHoldBound - time.Minute)
	if got := headroomFor(q, "anysandbox", "newcomer", late); got != 1 {
		t.Fatalf("claimed waiter held %d places for a newcomer, want 1", got)
	}
	stalled := now.Add(remoteCapClaimHoldBound + time.Minute)
	if got := headroomFor(q, "anysandbox", "newcomer", stalled); got != 0 {
		t.Fatalf("a claim stalled past its bound still held %d places, want 0", got)
	}
	release()

	// An expired place is not revived by a claim.
	q.wait("anysandbox", "lapsed", t0)
	q.claim("anysandbox", "lapsed", t0.Add(window+time.Second), window)
	if got := headroomFor(q, "anysandbox", "newcomer", t0.Add(window+2*time.Second)); got != 0 {
		t.Fatalf("a claim revived an expired place: newcomer leaves %d, want 0", got)
	}

	// A worker whose own place expired while it stalled does not reserve
	// ahead of a live waiter that refused after it.
	q.wait("anysandbox", "stalled", t0)
	q.claim("anysandbox", "stalled", t0, window)
	resumed := t0.Add(remoteCapClaimHoldBound + 5*time.Minute)
	q.wait("anysandbox", "live", resumed)
	if got := headroomFor(q, "anysandbox", "stalled", resumed); got != 1 {
		t.Fatalf("a stalled worker's expired place left room for %d, want 1 (the live waiter)", got)
	}
}

// #3079 r3/r5: a review that moves to another provider waits only in that
// provider's line; its old place no longer holds back the old provider, from
// its first refusal there or, earlier, from the worker's claim on the new
// route.
func TestRemoteCapQueueDropsAPlaceOnAProviderItLeft(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	moved := t0.Add(time.Minute)
	headroomOnAnysandbox := func(q *remoteCapQueue) int {
		t.Helper()
		headroom := -1
		stop := errors.New("probe")
		_ = q.reserve("anysandbox", "newcomer", moved, 2*time.Minute, func(h int) error { headroom = h; return stop })
		return headroom
	}
	refused := newRemoteCapQueue()
	refused.wait("anysandbox", "mover", t0)
	refused.wait("e2b", "mover", moved)
	if got := headroomOnAnysandbox(refused); got != 0 {
		t.Fatalf("a review refused on e2b still holds %d anysandbox places, want 0", got)
	}
	claimed := newRemoteCapQueue()
	claimed.wait("anysandbox", "mover", t0)
	release := claimed.claim("e2b", "mover", moved, 2*time.Minute)
	defer release()
	if got := headroomOnAnysandbox(claimed); got != 0 {
		t.Fatalf("a review claimed on e2b still holds %d anysandbox places, want 0", got)
	}
}

// #3079 r4: a review whose route moved provisions on its new provider while
// it still held a place on the old one; provisioning drops that place, so it
// no longer holds a slot back from the old provider's newcomers.
func TestProvisionedReviewLeavesItsOldProvidersLine(t *testing.T) {
	const old, jobID = "reroute-old-cloud", "rerouted-review"
	ctx, worker := queuedListingFixture(t, 0, 0)
	now := time.Now()
	remoteCapWaiters.wait(old, jobID, now)
	t.Cleanup(func() { remoteCapWaiters.leaveAll(jobID) })
	worker.clearRemoteReviewCapWait(ctx, db.Job{ID: jobID}, "reroute-new-cloud")
	headroom := -1
	stop := errors.New("probe")
	_ = remoteCapWaiters.reserve(old, "newcomer", now, remoteReviewCapWaitLiveWindow(), func(h int) error { headroom = h; return stop })
	if headroom != 0 {
		t.Fatalf("after provisioning elsewhere the review still holds %d place(s) on its old provider", headroom)
	}
}

// The ledger reserves every dollar-capped provision through its queue.
func TestLedgerProvisionLeavesTheLastSlotToAnOlderWaiter(t *testing.T) {
	ctx := context.Background()
	store := openExecBackendLedgerTestStore(t)
	backend, err := newLedgeredExecutionBackend(store, &ledgerTestBackend{}, e2bAttemptProvider, "fence", "boot", &bytes.Buffer{},
		db.ExecBackendCostCap{Configured: true, MaxReservedUSD: 1, PerAttemptUSD: 1})
	if err != nil {
		t.Fatal(err)
	}
	backend.capQueue = newRemoteCapQueue()
	now := time.Now()
	backend.capQueue.wait(e2bAttemptProvider, "job-waiting", now)
	if _, err := backend.Provision(ctx, execbackend.JobScope{JobID: "job-new", TTL: time.Hour}); !db.IsExecBackendCapRefusal(err) {
		t.Fatalf("newcomer provision err = %v, want a cap refusal leaving the slot to the waiter", err)
	}
	if _, err := backend.Provision(ctx, execbackend.JobScope{JobID: "job-waiting", TTL: time.Hour}); err != nil {
		t.Fatalf("oldest waiter refused the free slot: %v", err)
	}
}
