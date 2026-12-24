package cli

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #2974: a post-delivery advancement that keeps failing is retried on a
// doubling schedule capped at advanceRetryBackoffCap, not on every tick, and
// one whose blocker clears still advances once its wait ends.
func TestFailingAdvancementRetriesBackOff2974(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerRepo(t, store, "owner/repo", t.TempDir())
	seedDaemonWorkerAgent(t, store, "reviewer", runtime.ShellRuntime, "unused", []string{"review"}, "owner/repo")
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID:          "job-review",
		Agent:       "reviewer",
		Action:      "review",
		Repo:        "owner/repo",
		Branch:      "task-1",
		PullRequest: 1,
		TaskID:      "task-1",
		HeadSHA:     strings.Repeat("a", 40),
	})
	gate := &cliWorkerFakeMergeGate{err: errors.New("github unavailable")}
	adapter := &cliWorkerFakeAdapter{
		output: `{"gitmoot_result":{"decision":"approved","summary":"approved","findings":[],"changes_made":[],"tests_run":[],"needs":[]}}`,
	}
	worker := defaultJobWorker(store, io.Discard)
	worker.CheckoutValidator = func(context.Context, db.Job, workflow.JobPayload, runtime.Agent) (string, error) {
		return t.TempDir(), nil
	}
	worker.AdapterFactory = func(runtime.Agent, string) (workflow.DeliveryAdapter, error) {
		return adapter, nil
	}
	worker.WorkflowFactory = func(string) workflow.Engine {
		return workflow.Engine{Store: store, MergeGate: gate}
	}
	if err := runQueuedJobsForRepo(ctx, worker, 1, "", ""); err != nil {
		t.Fatalf("runQueuedJobs returned error: %v", err)
	}
	delivered := gate.calls

	clock := time.Date(2026, 12, 6, 21, 0, 0, 0, time.UTC)
	backoff := &advanceRetryBackoff{now: func() time.Time { return clock }}
	tick := func() int {
		t.Helper()
		before := gate.calls
		cand := newTickCandidates(worker.Store)
		cand.advanceBackoff = backoff
		if err := retryPendingJobAdvancements(ctx, worker, "", "", nil, cand); err != nil {
			t.Fatalf("retryPendingJobAdvancements returned error: %v", err)
		}
		return gate.calls - before
	}

	// The first tick after delivery attempts at once, as before.
	if n := tick(); n != 1 {
		t.Fatalf("first retry tick evaluated the gate %d times, want 1", n)
	}
	// Ticks inside the wait do no work; the wait doubles after each failure
	// up to the cap.
	attempts := 0
	for second := 1; second <= 600; second++ {
		clock = clock.Add(time.Second)
		attempts += tick()
	}
	// Failure waits 2,4,8,16,32,64,128,256 then the 300s cap: retries at
	// t=2,6,14,30,62,126,254,510 within 600 ticks.
	if attempts != 8 {
		t.Fatalf("600 one-second ticks retried a failing advancement %d times, want 8", attempts)
	}

	// The blocker clears: the 8th retry failed at t=510 and scheduled the first
	// capped wait of 300s (5m), so the cleared retry must fire at exactly t=810
	// (second 210 after t=600) and not before.
	gate.err = nil
	gate.decision = workflow.MergeDecision{Ready: true}
	advancedAt := 0
	for second := 1; second <= 300; second++ {
		clock = clock.Add(time.Second)
		if tick() > 0 {
			advancedAt = 600 + second
			break
		}
	}
	if advancedAt != 810 {
		t.Fatalf("cleared blocker retried at t=%d, want t=810 (5m cap after t=510)", advancedAt)
	}
	if pending, err := worker.jobNeedsAdvanceRetry(ctx, "job-review"); err != nil || pending {
		t.Fatalf("after the cleared retry: pending=%v err=%v, want settled", pending, err)
	}
	if len(backoff.jobs) != 0 {
		t.Fatalf("settled job still scheduled: %+v", backoff.jobs)
	}
	if gate.calls-delivered != 1+8+1 {
		t.Fatalf("gate evaluated %d times after delivery, want 10", gate.calls-delivered)
	}
}

// #2974: the schedule forgets jobs that leave the candidate set.
func TestAdvanceRetryBackoffForgetsNonCandidates2974(t *testing.T) {
	clock := time.Date(2026, 12, 6, 21, 0, 0, 0, time.UTC)
	b := &advanceRetryBackoff{now: func() time.Time { return clock }}
	b.failed("a")
	b.failed("b")
	if b.due("a") || b.due("b") {
		t.Fatal("a job just failed is due")
	}
	b.retain([]string{"b"})
	if !b.due("a") {
		t.Fatal("a job outside the candidate set kept its wait")
	}
	if b.due("b") {
		t.Fatal("a candidate lost its wait")
	}
}
