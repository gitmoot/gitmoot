package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func injectConcurrentSenderCLI3071(t *testing.T, store *db.Store, targetJobID, senderValue string) func() {
	t.Helper()
	var fired atomic.Bool
	store.SetBeforeJobPayloadWriteForTest(func(jobID string) {
		if jobID != targetJobID || !fired.CompareAndSwap(false, true) {
			return
		}
		current, err := store.GetJob(context.Background(), jobID)
		if err != nil {
			t.Errorf("GetJob(%s): %v", jobID, err)
			return
		}
		p, err := workflow.DecodeJobPayload(current)
		if err != nil {
			t.Errorf("DecodeJobPayload(%s): %v", jobID, err)
			return
		}
		p.Sender = senderValue
		encoded, err := json.Marshal(p)
		if err != nil {
			t.Errorf("Marshal(%s): %v", jobID, err)
			return
		}
		if err := store.UpdateJobPayload(context.Background(), jobID, string(encoded)); err != nil {
			t.Errorf("concurrent UpdateJobPayload(%s): %v", jobID, err)
		}
	})
	return func() { store.SetBeforeJobPayloadWriteForTest(nil) }
}

func TestAllocateNativeReviewWorktreePreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store, home := blockerE2EHome(t)
	shared, head, _ := readonlyReviewWorktreeGitCheckout(t)
	seedDaemonWorkerRepo(t, store, "owner/repo", shared)

	const jobID = "job-native-wt-cas-3071"
	payload := `{"repo":"owner/repo","branch":"feature/review","pull_request":42,"read_only_worktree":true,"head_sha":"` + head + `"}`
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID: jobID, Agent: "reviewer", Type: "review", State: string(workflow.JobQueued), Payload: payload,
	}, db.JobEvent{Kind: string(workflow.JobQueued), Message: "queued"}); err != nil {
		t.Fatal(err)
	}
	job := mustWorkerJob(t, store, jobID)
	parsed, err := daemonJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}

	cleanup := injectConcurrentSenderCLI3071(t, store, jobID, "concurrent-native-wt")
	defer cleanup()

	worker := defaultJobWorker(store, io.Discard, home)
	prepared, err := worker.prepareNativeReviewWorktreeForRunner(ctx, job, parsed, subprocess.ExecRunner{})
	if err != nil {
		t.Fatalf("prepareNativeReviewWorktreeForRunner: %v", err)
	}
	if prepared.WorktreePath == "" || !prepared.ReadOnlySeat {
		t.Fatalf("prepared = %+v, want WorktreePath and ReadOnlySeat", prepared)
	}
	after := mustWorkerJob(t, store, jobID)
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorktreePath != prepared.WorktreePath || !got.ReadOnlySeat {
		t.Fatalf("stored payload = %+v, want WorktreePath=%q and ReadOnlySeat=true", got, prepared.WorktreePath)
	}
	if got.Sender != "concurrent-native-wt" {
		t.Fatalf("Sender = %q, want concurrent-native-wt (lost update!)", got.Sender)
	}
}

func TestPersistReviewHeadPreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	const jobID = "job-review-head-cas-3071"
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: jobID, Agent: "reviewer", Action: "review", Repo: "owner/repo", PullRequest: 12, HeadSHA: "aaa111",
	})
	job := mustWorkerJob(t, store, jobID)
	parsed, err := daemonJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}

	cleanup := injectConcurrentSenderCLI3071(t, store, jobID, "concurrent-head")
	defer cleanup()

	worker := defaultJobWorker(store, io.Discard, t.TempDir())
	if err := worker.persistReviewHead(ctx, job, parsed, "bbb222"); err != nil {
		t.Fatalf("persistReviewHead: %v", err)
	}
	after := mustWorkerJob(t, store, jobID)
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.HeadSHA != "bbb222" {
		t.Fatalf("HeadSHA = %q, want bbb222", got.HeadSHA)
	}
	if got.Sender != "concurrent-head" {
		t.Fatalf("Sender = %q, want concurrent-head (lost update!)", got.Sender)
	}
}

func TestRecordDeliveryFailureDiagnosticsPreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	const jobID = "job-delivery-diag-cas-3071"
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: jobID, Agent: "worker", Action: "ask", Repo: "owner/repo", Branch: "main",
	})
	job := mustWorkerJob(t, store, jobID)

	cleanup := injectConcurrentSenderCLI3071(t, store, jobID, "concurrent-diag")
	defer cleanup()

	worker := defaultJobWorker(store, io.Discard, t.TempDir())
	worker.recordDeliveryFailureDiagnostics(ctx, job.ID, job.LifecycleGeneration, errors.New("delivery boom"))

	after := mustWorkerJob(t, store, jobID)
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.FailureDiagnostics == nil || !strings.Contains(got.FailureDiagnostics.DeliveryError, "delivery boom") {
		t.Fatalf("FailureDiagnostics = %+v, want delivery boom", got.FailureDiagnostics)
	}
	if got.Sender != "concurrent-diag" {
		t.Fatalf("Sender = %q, want concurrent-diag (lost update!)", got.Sender)
	}
}

func TestRestoreQueuedPoolIsolationPreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	const jobID = "job-iso-restore-cas-3071"
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: jobID, Agent: "worker", Action: "ask", Repo: "owner/repo", Branch: "main", Instructions: "check code",
	})
	beforeJob := mustWorkerJob(t, store, jobID)
	beforePayload := beforeJob.Payload

	isoPath := "/tmp/iso-worktree-3071"
	repoCheckout := "/tmp/repo-checkout-3071"
	p, err := daemonJobPayload(beforeJob)
	if err != nil {
		t.Fatal(err)
	}
	p.WorktreePath = isoPath
	p.ReadOnlySeat = true
	p.Instructions += workflow.ReadOnlyWorktreeContextNote(repoCheckout)
	encoded, _ := json.Marshal(p)
	if err := store.UpdateJobPayload(ctx, jobID, string(encoded)); err != nil {
		t.Fatal(err)
	}

	cleanup := injectConcurrentSenderCLI3071(t, store, jobID, "concurrent-iso-restore")
	defer cleanup()

	removable, err := restoreQueuedPoolIsolation(ctx, store, jobID, isoPath, repoCheckout, beforePayload)
	if err != nil || !removable {
		t.Fatalf("restoreQueuedPoolIsolation = (%v, %v), want (true, nil)", removable, err)
	}
	after := mustWorkerJob(t, store, jobID)
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorktreePath != "" || got.ReadOnlySeat {
		t.Fatalf("pool isolation fields not restored: %+v", got)
	}
	if got.Sender != "concurrent-iso-restore" {
		t.Fatalf("Sender = %q, want concurrent-iso-restore (lost update!)", got.Sender)
	}
}

func TestAllocatePoolIsolationWorktreePreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store, home := blockerE2EHome(t)
	shared, _, _ := readonlyReviewWorktreeGitCheckout(t)
	seedDaemonWorkerRepo(t, store, "owner/repo", shared)

	const jobID = "job-iso-alloc-cas-3071"
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: jobID, Agent: "worker", Action: "ask", Repo: "owner/repo", Branch: "main",
	})
	job := mustWorkerJob(t, store, jobID)
	parsed, err := daemonJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}

	cleanup := injectConcurrentSenderCLI3071(t, store, jobID, "concurrent-iso-alloc")
	defer cleanup()

	worker := defaultJobWorker(store, io.Discard, home)
	iso, ok, err := worker.allocatePoolIsolationWorktree(ctx, job, parsed)
	if err != nil || !ok {
		t.Fatalf("allocatePoolIsolationWorktree = (%v, %v), want (true, nil)", ok, err)
	}
	after := mustWorkerJob(t, store, jobID)
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorktreePath != iso.worktreePath || !got.ReadOnlySeat {
		t.Fatalf("stored payload = %+v, want WorktreePath=%q and ReadOnlySeat=true", got, iso.worktreePath)
	}
	if got.Sender != "concurrent-iso-alloc" {
		t.Fatalf("Sender = %q, want concurrent-iso-alloc (lost update!)", got.Sender)
	}
}

func TestReadOnlySeatWritePreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store, home := blockerE2EHome(t)
	const jobID = "job-ro-seat-cas-3071"
	// Remote non-sandboxd review without ReadOnlySeat hits daemon_worker.go:589.
	// Using an unregistered agent fails right after line 597 without touching payload.
	payload := `{"repo":"owner/repo","branch":"main","pull_request":5,"head_sha":"abc123","exec_backend":"` + string(execbackend.Remote) + `","exec_provider":"e2b","read_only_seat":false}`
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID: jobID, Agent: "unregistered-agent-3071", Type: "review", State: string(workflow.JobQueued), Payload: payload,
	}, db.JobEvent{Kind: string(workflow.JobQueued), Message: "queued"}); err != nil {
		t.Fatal(err)
	}
	job := mustWorkerJob(t, store, jobID)

	cleanup := injectConcurrentSenderCLI3071(t, store, jobID, "concurrent-ro-seat")
	defer cleanup()

	worker := defaultJobWorker(store, io.Discard, home)
	_ = worker.run(ctx, job)

	after := mustWorkerJob(t, store, jobID)
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ReadOnlySeat {
		t.Fatalf("ReadOnlySeat = false, want true")
	}
	if got.Sender != "concurrent-ro-seat" {
		t.Fatalf("Sender = %q, want concurrent-ro-seat (lost update!)", got.Sender)
	}
}

func TestDeferOperationalBlockerPreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerAgent(t, store, "worker", runtime.ShellRuntime, "", []string{"ask"}, "owner/repo")
	const jobID = "job-blocker-defer-cas-3071"
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: jobID, Agent: "worker", Action: "ask", Repo: "owner/repo", Branch: "main",
	})
	if _, err := store.TransitionJobState(ctx, jobID, string(workflow.JobQueued), string(workflow.JobRunning)); err != nil {
		t.Fatal(err)
	}

	cleanup := injectConcurrentSenderCLI3071(t, store, jobID, "concurrent-blocker-defer")
	defer cleanup()

	worker := defaultJobWorker(store, io.Discard, t.TempDir())
	deferred, err := worker.deferOperationalBlockerPreTerminal(ctx, jobID, workflow.DeliveryError{Err: errors.New("429 Too Many Requests: rate limit exceeded")})
	if err != nil || !deferred {
		t.Fatalf("deferOperationalBlockerPreTerminal = (%v, %v), want (true, nil)", deferred, err)
	}
	after := mustWorkerJob(t, store, jobID)
	if after.State != string(workflow.JobQueued) {
		t.Fatalf("state = %q, want queued", after.State)
	}
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.BlockerClass == "" || got.BlockerRetryAt == "" {
		t.Fatalf("blocker fields not written: %+v", got)
	}
	if got.Sender != "concurrent-blocker-defer" {
		t.Fatalf("Sender = %q, want concurrent-blocker-defer (lost update!)", got.Sender)
	}
}

func TestRestorePreIsolationPayloadForDeferredJobPreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	const jobID = "job-restore-deferred-cas-3071"
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: jobID, Agent: "worker", Action: "ask", Repo: "owner/repo", Branch: "main",
	})
	beforeJob := mustWorkerJob(t, store, jobID)
	beforePayload := beforeJob.Payload

	hold := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
	p, err := daemonJobPayload(beforeJob)
	if err != nil {
		t.Fatal(err)
	}
	p.WorktreePath = "/reaped/iso/3071"
	p.BlockerClass = string(blockerClassRuntimeQuota)
	p.BlockerAttempts = 1
	p.BlockerRetryAt = hold
	encoded, _ := json.Marshal(p)
	if err := store.UpdateJobPayload(ctx, jobID, string(encoded)); err != nil {
		t.Fatal(err)
	}

	cleanup := injectConcurrentSenderCLI3071(t, store, jobID, "concurrent-restore-deferred")
	defer cleanup()

	restorePreIsolationPayloadForDeferredJob(ctx, store, jobID, "/repo", beforePayload)

	after := mustWorkerJob(t, store, jobID)
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorktreePath != "" {
		t.Fatalf("WorktreePath = %q, want empty", got.WorktreePath)
	}
	if got.BlockerRetryAt != hold {
		t.Fatalf("BlockerRetryAt = %q, want %q", got.BlockerRetryAt, hold)
	}
	if got.Sender != "concurrent-restore-deferred" {
		t.Fatalf("Sender = %q, want concurrent-restore-deferred (lost update!)", got.Sender)
	}
}

func TestHoldCheckoutContentionPreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	const jobID = "job-checkout-hold-cas-3071"
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: jobID, Agent: "worker", Action: "ask", Repo: "owner/repo", Branch: "main",
	})
	job := mustWorkerJob(t, store, jobID)
	parsed, err := daemonJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}

	cleanup := injectConcurrentSenderCLI3071(t, store, jobID, "concurrent-checkout-hold")
	defer cleanup()

	worker := defaultJobWorker(store, io.Discard, t.TempDir())
	held, err := worker.holdCheckoutContention(ctx, job, parsed, errors.New("registered checkout has uncommitted changes"), false)
	if err != nil || !held {
		t.Fatalf("holdCheckoutContention = (%v, %v), want (true, nil)", held, err)
	}
	after := mustWorkerJob(t, store, jobID)
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.BlockerClass != string(blockerClassCheckoutContention) || !got.BlockerPreDelivery {
		t.Fatalf("blocker fields not written: %+v", got)
	}
	if got.Sender != "concurrent-checkout-hold" {
		t.Fatalf("Sender = %q, want concurrent-checkout-hold (lost update!)", got.Sender)
	}
}

func TestClearRemoteReviewCapWaitPreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	const jobID = "job-cap-wait-cas-3071"
	since := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	retryAt := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
	payload := `{"repo":"owner/repo","pull_request":9,"remote_cap_wait_since":"` + since + `","blocker_retry_at":"` + retryAt + `"}`
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID: jobID, Agent: "reviewer", Type: "review", State: string(workflow.JobRunning), Payload: payload,
	}, db.JobEvent{Kind: string(workflow.JobRunning), Message: "running"}); err != nil {
		t.Fatal(err)
	}
	job := mustWorkerJob(t, store, jobID)

	cleanup := injectConcurrentSenderCLI3071(t, store, jobID, "concurrent-cap-wait")
	defer cleanup()

	worker := defaultJobWorker(store, io.Discard, t.TempDir())
	worker.clearRemoteReviewCapWait(ctx, job, "e2b")

	after := mustWorkerJob(t, store, jobID)
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.RemoteCapWaitSince != "" || got.BlockerRetryAt != "" {
		t.Fatalf("cap wait fields not cleared: %+v", got)
	}
	if got.Sender != "concurrent-cap-wait" {
		t.Fatalf("Sender = %q, want concurrent-cap-wait (lost update!)", got.Sender)
	}
}

func TestPersistJobEffectiveRuntimePreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	const jobID = "job-eff-runtime-cas-3071"
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: jobID, Agent: "worker", Action: "ask", Repo: "owner/repo", Branch: "main",
	})

	cleanup := injectConcurrentSenderCLI3071(t, store, jobID, "concurrent-eff-runtime")
	defer cleanup()

	if err := persistJobEffectiveRuntime(ctx, store, jobID, runtime.OmpRuntime); err != nil {
		t.Fatalf("persistJobEffectiveRuntime: %v", err)
	}
	after := mustWorkerJob(t, store, jobID)
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(after.Payload), &envelope); err != nil {
		t.Fatal(err)
	}
	eff, _, err := effectiveRuntimeFromEnvelope(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if eff != runtime.OmpRuntime {
		t.Fatalf("effective_runtime = %q, want %q", eff, runtime.OmpRuntime)
	}
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.Sender != "concurrent-eff-runtime" {
		t.Fatalf("Sender = %q, want concurrent-eff-runtime (lost update!)", got.Sender)
	}
}

// #3192: restorePreIsolationPayloadForDeferredJob shares removeAppendedNote
// with restoreQueuedPoolIsolation so it strips only the appended checkout note
// and keeps concurrent instruction updates instead of overwriting Instructions.
func TestRestorePreIsolationPayloadForDeferredJobRemovesOnlyAppendedNote3192(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	const (
		jobID        = "job-restore-deferred-note-3192"
		repoCheckout = "/srv/checkout-3192"
	)
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: jobID, Agent: "worker", Action: "ask", Repo: "owner/repo", Branch: "main",
		Instructions: "base instructions",
	})
	beforeJob := mustWorkerJob(t, store, jobID)
	beforePayload := beforeJob.Payload

	hold := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
	p, err := daemonJobPayload(beforeJob)
	if err != nil {
		t.Fatal(err)
	}
	p.WorktreePath = "/reaped/iso/3192"
	p.ReadOnlySeat = true
	p.Instructions = p.Instructions + workflow.ReadOnlyWorktreeContextNote(repoCheckout) + "\nconcurrent-note"
	p.BlockerClass = string(blockerClassRuntimeQuota)
	p.BlockerAttempts = 1
	p.BlockerRetryAt = hold
	encoded, _ := json.Marshal(p)
	if err := store.UpdateJobPayload(ctx, jobID, string(encoded)); err != nil {
		t.Fatal(err)
	}

	restorePreIsolationPayloadForDeferredJob(ctx, store, jobID, repoCheckout, beforePayload)

	after := mustWorkerJob(t, store, jobID)
	got, err := daemonJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorktreePath != "" || got.ReadOnlySeat {
		t.Fatalf("isolation fields not restored: worktree=%q read_only=%v", got.WorktreePath, got.ReadOnlySeat)
	}
	wantInstructions := "base instructions\nconcurrent-note"
	if got.Instructions != wantInstructions {
		t.Fatalf("Instructions = %q, want %q", got.Instructions, wantInstructions)
	}
}
