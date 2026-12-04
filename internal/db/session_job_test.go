package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// TestExternallyDrivenDefaultsFalse proves the #657 column is additive: a job
// created via the normal CreateJob path (which never sets externally_driven) reads
// back false through both GetJob and ListJobs, so every engine-driven job is
// byte-identical.
func TestExternallyDrivenDefaultsFalse(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer store.Close()

	if err := store.CreateJob(ctx, Job{ID: "j1", Agent: "a", Type: "ask", State: "queued"}); err != nil {
		t.Fatalf("CreateJob returned error: %v", err)
	}
	got, err := store.GetJob(ctx, "j1")
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if got.ExternallyDriven {
		t.Fatalf("GetJob ExternallyDriven = true, want false")
	}
	jobs, err := store.ListJobs(ctx)
	if err != nil {
		t.Fatalf("ListJobs returned error: %v", err)
	}
	if len(jobs) != 1 || jobs[0].ExternallyDriven {
		t.Fatalf("ListJobs = %+v, want one job with ExternallyDriven=false", jobs)
	}
}

// TestCreateExternallyDrivenJobWithEvent proves the session insert path stamps the
// flag and creates the job directly running with its clock-in event.
func TestCreateExternallyDrivenJobWithEvent(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer store.Close()

	if err := store.CreateExternallyDrivenJobWithEvent(ctx, Job{
		ID:    "s1",
		Agent: "lead",
		Type:  "ask",
		State: "running",
	}, JobEvent{Kind: "running", Message: "job started"}); err != nil {
		t.Fatalf("CreateExternallyDrivenJobWithEvent returned error: %v", err)
	}
	got, err := store.GetJob(ctx, "s1")
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if !got.ExternallyDriven || got.State != "running" {
		t.Fatalf("job = %+v, want running externally_driven", got)
	}
	evs, err := store.ListJobEvents(ctx, "s1")
	if err != nil {
		t.Fatalf("ListJobEvents returned error: %v", err)
	}
	if len(evs) != 1 || evs[0].Kind != "running" {
		t.Fatalf("events = %+v, want a single running event", evs)
	}
}

// TestListRunningJobsUpdatedBeforeSkipsExternallyDriven is the highest-risk
// correctness point (#657): the engine lease-recovery reaper MUST NOT reclaim a
// session job even when it is stale, because the calling session may hold it open
// for minutes. Session lifecycle cleanup uses separate workflow/age signals.
func TestListRunningJobsUpdatedBeforeSkipsExternallyDriven(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer store.Close()

	// A normal running job (engine-driven) and a session running job, both stale.
	if err := store.CreateJob(ctx, Job{ID: "engine-run", Agent: "a", Type: "implement", State: "running"}); err != nil {
		t.Fatalf("CreateJob returned error: %v", err)
	}
	if err := store.CreateExternallyDrivenJobWithEvent(ctx, Job{ID: "session-run", Agent: "lead", Type: "ask", State: "running"}, JobEvent{Kind: "running", Message: "job started"}); err != nil {
		t.Fatalf("CreateExternallyDrivenJobWithEvent returned error: %v", err)
	}
	// Backdate both so they predate the reaper threshold.
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET updated_at = '2026-01-01 00:00:00'`); err != nil {
		t.Fatalf("backdate returned error: %v", err)
	}

	before := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	got, err := store.ListRunningJobsUpdatedBefore(ctx, before)
	if err != nil {
		t.Fatalf("ListRunningJobsUpdatedBefore returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID != "engine-run" {
		t.Fatalf("reaper candidates = %+v, want only engine-run (session job must be exempt)", got)
	}
}

// TestListQueuedJobsSkipsExternallyDriven is the belt-and-suspenders dispatch guard
// (#657): even if some path forces an externally_driven row to state='queued', the
// daemon's queued selector must never return it, so it can never be claimed and
// Delivered to a runtime with an empty session payload. A normal queued job on the
// same DB is still returned.
func TestListQueuedJobsSkipsExternallyDriven(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer store.Close()

	if err := store.CreateJob(ctx, Job{ID: "engine-queued", Agent: "a", Type: "implement", State: "queued"}); err != nil {
		t.Fatalf("CreateJob returned error: %v", err)
	}
	// A session job is created directly running; force it to 'queued' to simulate a
	// hypothetical path that put it on the queue, and assert the selector still skips it.
	if err := store.CreateExternallyDrivenJobWithEvent(ctx, Job{ID: "session-forced-queued", Agent: "lead", Type: "implement", State: "running"}, JobEvent{Kind: "running", Message: "job started"}); err != nil {
		t.Fatalf("CreateExternallyDrivenJobWithEvent returned error: %v", err)
	}
	// Routed through UpdateJobState rather than a raw UPDATE. The raw write bypassed
	// bumpLifecycleGenerationSQL, moving a job running -> queued while leaving its
	// lifecycle generation at 0 (#1407) -- a row the store's own writers cannot produce,
	// and a direct counter-example to the claim that every entry into queued advances the
	// generation. The selector assertion below passes either way, which is exactly why it
	// went unnoticed: the fixture proved its own point while quietly violating a different
	// invariant.
	if err := store.UpdateJobState(ctx, "session-forced-queued", "queued"); err != nil {
		t.Fatalf("force queued returned error: %v", err)
	}
	// And the fixture now demonstrably obeys the invariant it used to break, so this stops
	// being an assertion about tidiness and becomes one about the seam.
	forced, err := store.GetJob(ctx, "session-forced-queued")
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if forced.LifecycleGeneration != 1 {
		t.Fatalf("forced-queued job generation = %d, want 1: this fixture reached queued without advancing the lifecycle, which no store writer can do", forced.LifecycleGeneration)
	}

	got, err := store.ListQueuedJobs(ctx)
	if err != nil {
		t.Fatalf("ListQueuedJobs returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID != "engine-queued" {
		t.Fatalf("queued candidates = %+v, want only engine-queued (session job must be exempt)", got)
	}
}

// TestListQueuedJobsCarriesQueueOrder pins the queue order key (#2827): jobs
// queued in the same second come back in insertion (rowid) order, not id
// order, and each carries its rowid as QueueSeq, so a scheduler comparing
// queued jobs can follow the queue's own order.
func TestListQueuedJobsCarriesQueueOrder(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer store.Close()
	want := []string{"queued-z", "queued-m", "queued-a"}
	for _, id := range want {
		if err := store.CreateJob(ctx, Job{ID: id, Agent: "a", Type: "ask", State: "queued"}); err != nil {
			t.Fatalf("CreateJob %s returned error: %v", id, err)
		}
	}
	if err := store.ExecForTest(ctx, "UPDATE jobs SET created_at = '2026-01-02 03:04:05'"); err != nil {
		t.Fatalf("stamp created_at: %v", err)
	}
	got, err := store.ListQueuedJobs(ctx)
	if err != nil {
		t.Fatalf("ListQueuedJobs returned error: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("queued = %+v, want %v", got, want)
	}
	for i, job := range got {
		if job.ID != want[i] {
			t.Fatalf("queued[%d] = %s, want %s (insertion order within the second)", i, job.ID, want[i])
		}
		if job.QueueSeq <= 0 || (i > 0 && job.QueueSeq <= got[i-1].QueueSeq) {
			t.Fatalf("queued[%d] %s QueueSeq = %d after %d, want the increasing rowid", i, job.ID, job.QueueSeq, got[max(i-1, 0)].QueueSeq)
		}
	}
}

// TestExternallyDrivenColumnMigratesOnPreExistingDB proves the migration is correct
// on a pre-existing DB: a job written on a first Open reads externally_driven=0 and
// a re-open (idempotent re-migration) neither errors nor changes it.
func TestExternallyDrivenColumnMigratesOnPreExistingDB(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gitmoot.db")

	store, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	if err := store.CreateJob(ctx, Job{ID: "old", Agent: "a", Type: "ask", State: "queued"}); err != nil {
		t.Fatalf("CreateJob returned error: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}

	reopened, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatalf("re-Open returned error: %v", err)
	}
	defer reopened.Close()
	got, err := reopened.GetJob(ctx, "old")
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if got.ExternallyDriven {
		t.Fatalf("pre-existing row ExternallyDriven = true, want false (default 0)")
	}
}
