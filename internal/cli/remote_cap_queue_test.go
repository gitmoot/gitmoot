package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/workflow"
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
	q.wait("anysandbox", "lapsed", t0, t0)
	q.claim("anysandbox", "lapsed", t0.Add(window+time.Second), window)
	if got := headroomFor(q, "anysandbox", "newcomer", t0.Add(window+2*time.Second)); got != 0 {
		t.Fatalf("a claim revived an expired place: newcomer leaves %d, want 0", got)
	}

	// A worker whose own place expired while it stalled does not reserve
	// ahead of a live waiter that refused after it.
	q.wait("anysandbox", "stalled", t0, t0)
	q.claim("anysandbox", "stalled", t0, window)
	resumed := t0.Add(remoteCapClaimHoldBound + 5*time.Minute)
	q.wait("anysandbox", "live", t0.Add(5*time.Minute), resumed)
	if got := headroomFor(q, "anysandbox", "stalled", resumed); got != 1 {
		t.Fatalf("a stalled worker's expired place left room for %d, want 1 (the live waiter)", got)
	}
}

// #3079 r3: a review that moves to another provider waits only in that
// provider's line; its old place no longer holds back the old provider.
func TestRemoteCapQueueDropsAPlaceOnAProviderItLeft(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	q := newRemoteCapQueue()
	q.wait("anysandbox", "mover", t0, t0)
	moved := t0.Add(time.Minute)
	q.wait("e2b", "mover", moved, moved)
	headroom := -1
	stop := errors.New("probe")
	_ = q.reserve("anysandbox", "newcomer", moved, 2*time.Minute, func(h int) error { headroom = h; return stop })
	if headroom != 0 {
		t.Fatalf("a review that moved to e2b still holds %d anysandbox places, want 0", headroom)
	}
}

// #3079 r2/r3: the first dispatch scan of a scope restores the cloud waiters
// a previous process left among exactly that scope's queued jobs, so a
// newcomer cannot take the slot an older review is waiting for. Sandboxd
// waits are not restored, and a later scan restores nothing again.
func TestRestoreScopeKeepsCloudWaitersTheirPlaceAcrossARestart(t *testing.T) {
	since := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	job := func(id string, payload workflow.JobPayload) db.Job {
		t.Helper()
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return db.Job{ID: id, Type: "review", State: string(workflow.JobQueued), Payload: string(encoded)}
	}
	jobs := []db.Job{
		job("cloud-waiter", workflow.JobPayload{Repo: "owner/repo", RemoteCapWaitSince: since, RemoteCapWaitProvider: e2bAttemptProvider, RemoteCapQueueSince: since}),
		job("sandboxd-waiter", workflow.JobPayload{Repo: "owner/repo", RemoteCapWaitSince: since, RemoteCapWaitProvider: config.RemoteExecProviderSandboxd, RemoteCapQueueSince: since}),
		job("not-waiting", workflow.JobPayload{Repo: "owner/repo"}),
	}
	q := newRemoteCapQueue()
	now := time.Now()
	if n := q.restoreScope("owner/repo\x00", jobs, now); n != 1 {
		t.Fatalf("restored %d, want only the cloud waiter", n)
	}
	headroom := -1
	stop := errors.New("probe")
	_ = q.reserve(e2bAttemptProvider, "newcomer", now, remoteReviewCapWaitLiveWindow(), func(h int) error { headroom = h; return stop })
	if headroom != 1 {
		t.Fatalf("newcomer after restart leaves %d places, want 1 for the restored waiter", headroom)
	}
	q.leaveAll("cloud-waiter")
	if n := q.restoreScope("owner/repo\x00", jobs, now); n != 0 {
		t.Fatalf("a second scan of the scope restored %d, want 0", n)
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

// #3079 r3: the dispatch scan restores waiters from exactly its scope: a
// review of a repository this pass does not dispatch holds no place.
func TestDispatchScanRestoresOnlyItsScopesCapWaiters(t *testing.T) {
	const provider = "restore-scope-test-cloud"
	ctx, worker := queuedListingFixture(t, 0, 0)
	since := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	for _, repo := range []string{"owner/cap-restore-in", "owner/cap-restore-out"} {
		payload, err := json.Marshal(workflow.JobPayload{Repo: repo, RemoteCapWaitSince: since, RemoteCapWaitProvider: provider, RemoteCapQueueSince: since})
		if err != nil {
			t.Fatal(err)
		}
		if err := worker.Store.CreateJobWithEvent(ctx, db.Job{ID: repo + "-waiter", Agent: "worker", Type: "ask", State: string(workflow.JobQueued), Payload: string(payload)},
			db.JobEvent{Kind: string(workflow.JobQueued), Message: "seed"}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { remoteCapWaiters.leaveAll(repo + "-waiter") })
	}
	if _, err := listPendingQueuedJobs(ctx, worker, "owner/cap-restore-in", "", true); err != nil {
		t.Fatal(err)
	}
	headroom := -1
	stop := errors.New("probe")
	_ = remoteCapWaiters.reserve(provider, "newcomer", time.Now(), remoteReviewCapWaitLiveWindow(), func(h int) error { headroom = h; return stop })
	if headroom != 1 {
		t.Fatalf("after one in-scope scan a newcomer leaves %d places, want 1: the in-scope waiter only", headroom)
	}
}
