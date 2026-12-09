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
	q.wait("anysandbox", "old", t0, t0)
	q.wait("anysandbox", "young", t0.Add(20*time.Minute), t0.Add(20*time.Minute))
	q.wait("e2b", "other-provider", t0.Add(-time.Hour), t0.Add(20*time.Minute))
	now := t0.Add(20*time.Minute + 10*time.Second)
	q.wait("anysandbox", "old", t0.Add(19*time.Minute), now) // a renewal keeps the first place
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

	// A claimed waiter keeps its place through a long preparation; an idle
	// one that stopped being refused drops out.
	release := q.claim("anysandbox", "young")
	late := now.Add(10 * time.Minute)
	if got := headroomFor(q, "anysandbox", "newcomer", late); got != 1 {
		t.Fatalf("claimed waiter held %d places for a newcomer, want 1", got)
	}
	release()
	if got := headroomFor(q, "anysandbox", "newcomer", late); got != 0 {
		t.Fatalf("idle waiter past the window still held %d places, want 0", got)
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
	backend.capQueue.wait(e2bAttemptProvider, "job-waiting", now.Add(-time.Hour), now)
	if _, err := backend.Provision(ctx, execbackend.JobScope{JobID: "job-new", TTL: time.Hour}); !db.IsExecBackendCapRefusal(err) {
		t.Fatalf("newcomer provision err = %v, want a cap refusal leaving the slot to the waiter", err)
	}
	if _, err := backend.Provision(ctx, execbackend.JobScope{JobID: "job-waiting", TTL: time.Hour}); err != nil {
		t.Fatalf("oldest waiter refused the free slot: %v", err)
	}
}
