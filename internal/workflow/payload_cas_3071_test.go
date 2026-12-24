package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/runtime"
)

type stubDeliverAdapter3071 struct {
	deliver func(ctx context.Context, agent runtime.Agent, job runtime.Job) (runtime.Result, error)
}

func (a stubDeliverAdapter3071) Deliver(ctx context.Context, agent runtime.Agent, job runtime.Job) (runtime.Result, error) {
	return a.deliver(ctx, agent, job)
}

func injectConcurrentSender3071(t *testing.T, store *db.Store, targetJobID, senderValue string) func() {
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
		p, err := DecodeJobPayload(current)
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

func TestFinalizeTimedOutJobPreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	mailbox := Mailbox{store: store}
	if _, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-timeout-cas", Agent: "worker", Action: "ask", Repo: "acme/widget", Branch: "main",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.TransitionJobState(ctx, "job-timeout-cas", string(JobQueued), string(JobFailed)); err != nil {
		t.Fatal(err)
	}

	cleanup := injectConcurrentSender3071(t, store, "job-timeout-cas", "concurrent-timeout")
	defer cleanup()

	engine := Engine{Store: store}
	finalized, err := engine.FinalizeTimedOutJob(ctx, "job-timeout-cas", "timed out", "deadline exceeded")
	if err != nil || !finalized {
		t.Fatalf("FinalizeTimedOutJob = (%v, %v), want (true, nil)", finalized, err)
	}

	job, err := store.GetJob(ctx, "job-timeout-cas")
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}
	if got.Result == nil || got.Result.Decision != "failed" {
		t.Fatalf("Result = %+v, want failed result", got.Result)
	}
	if got.Sender != "concurrent-timeout" {
		t.Fatalf("Sender = %q, want concurrent-timeout (lost update!)", got.Sender)
	}
}

func TestSalvagePartialReviewFindingsPreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	mailbox := Mailbox{store: store}
	worktreeDir := t.TempDir()
	logPath := FindingsLogPath(worktreeDir)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"severity":"P1","title":"null deref","file":"a.go","line":10,"body":"dereferences nil"}` + "\n"
	if err := os.WriteFile(logPath, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-salvage-cas", Agent: "reviewer", Action: "review", Repo: "acme/widget", PullRequest: 5,
		WorktreePath: worktreeDir,
	}); err != nil {
		t.Fatal(err)
	}

	job, err := store.GetJob(ctx, "job-salvage-cas")
	if err != nil {
		t.Fatal(err)
	}
	payload, err := DecodeJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}

	cleanup := injectConcurrentSender3071(t, store, "job-salvage-cas", "concurrent-salvage")
	defer cleanup()

	if ok := mailbox.salvagePartialReviewFindings(ctx, job, &payload); !ok {
		t.Fatal("salvagePartialReviewFindings returned false, want true")
	}

	after, err := store.GetJob(ctx, "job-salvage-cas")
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.Result == nil || len(got.Result.Findings) != 1 {
		t.Fatalf("Result = %+v, want 1 salvaged finding", got.Result)
	}
	if got.Sender != "concurrent-salvage" {
		t.Fatalf("Sender = %q, want concurrent-salvage (lost update!)", got.Sender)
	}
}

func TestMailboxStoreFailureDiagnosticsPreservesConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	mailbox := Mailbox{store: store}
	if _, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-diag-cas", Agent: "worker", Action: "ask", Repo: "acme/widget",
	}); err != nil {
		t.Fatal(err)
	}
	job, err := store.GetJob(ctx, "job-diag-cas")
	if err != nil {
		t.Fatal(err)
	}
	payload, err := DecodeJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}

	cleanup := injectConcurrentSender3071(t, store, "job-diag-cas", "concurrent-diag")
	defer cleanup()

	mailbox.storeFailureDiagnostics(ctx, job.ID, &payload, &FailureDiagnostics{Phase: FailurePhaseLaunched, StderrTail: "boom"})

	after, err := store.GetJob(ctx, "job-diag-cas")
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.FailureDiagnostics == nil || got.FailureDiagnostics.StderrTail != "boom" {
		t.Fatalf("FailureDiagnostics = %+v, want stderr tail boom", got.FailureDiagnostics)
	}
	if got.Sender != "concurrent-diag" {
		t.Fatalf("Sender = %q, want concurrent-diag (lost update!)", got.Sender)
	}
}

func TestMailboxOnPIDAndClearRuntimeIdentityPreserveConcurrentField3071(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	mailbox := Mailbox{store: store}
	if _, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-pid-cas", Agent: "worker", Action: "ask", Repo: "acme/widget",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.TransitionJobState(ctx, "job-pid-cas", string(JobQueued), string(JobRunning)); err != nil {
		t.Fatal(err)
	}
	job, err := store.GetJob(ctx, "job-pid-cas")
	if err != nil {
		t.Fatal(err)
	}
	payload, err := DecodeJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}

	// Inject a concurrent write on BOTH writes: OnPID (write 1) and clear-PID (write 2).
	writeNum := 0
	inHook := false
	store.SetBeforeJobPayloadWriteForTest(func(jobID string) {
		if inHook || jobID != "job-pid-cas" {
			return
		}
		inHook = true
		defer func() { inHook = false }()
		writeNum++
		// Only inject on the first attempt of OnPID (1) and first attempt of clear (3).
		if writeNum != 1 && writeNum != 3 {
			return
		}
		current, err := store.GetJob(ctx, jobID)
		if err != nil {
			t.Errorf("GetJob: %v", err)
			return
		}
		p, err := DecodeJobPayload(current)
		if err != nil {
			t.Errorf("DecodeJobPayload: %v", err)
			return
		}
		if writeNum == 1 {
			p.Sender = "concurrent-onpid"
		} else {
			p.Branch = "concurrent-clearpid"
		}
		encoded, _ := json.Marshal(p)
		if err := store.UpdateJobPayload(ctx, jobID, string(encoded)); err != nil {
			t.Errorf("concurrent UpdateJobPayload: %v", err)
		}
	})
	defer store.SetBeforeJobPayloadWriteForTest(nil)

	adapter := stubDeliverAdapter3071{
		deliver: func(ctx context.Context, agent runtime.Agent, j runtime.Job) (runtime.Result, error) {
			if j.OnPID != nil {
				j.OnPID(os.Getpid())
			}
			// Verify concurrent field from OnPID survived in DB immediately after OnPID.
			mid, err := store.GetJob(ctx, "job-pid-cas")
			if err != nil {
				t.Errorf("mid GetJob: %v", err)
			} else if mp, err := DecodeJobPayload(mid); err != nil {
				t.Errorf("mid DecodeJobPayload: %v", err)
			} else if mp.Sender != "concurrent-onpid" || mp.RuntimePID != os.Getpid() {
				t.Errorf("after OnPID: Sender=%q RuntimePID=%d, want concurrent-onpid and %d", mp.Sender, mp.RuntimePID, os.Getpid())
			}
			return runtime.Result{Raw: "ok", ExecutedModel: "m1"}, nil
		},
	}

	agent := runtime.Agent{Name: "worker", Role: "worker", Runtime: runtime.ShellRuntime}
	if _, _, _, _, err := mailbox.deliver(ctx, adapter, agent, job, &payload, "prompt"); err != nil {
		t.Fatalf("deliver returned error: %v", err)
	}

	after, err := store.GetJob(ctx, "job-pid-cas")
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeJobPayload(after)
	if err != nil {
		t.Fatal(err)
	}
	if got.RuntimePID != 0 || got.ExecutedModel != "m1" {
		t.Fatalf("after clear: RuntimePID=%d ExecutedModel=%q, want 0 and m1", got.RuntimePID, got.ExecutedModel)
	}
	if got.Sender != "concurrent-onpid" {
		t.Fatalf("Sender = %q, want concurrent-onpid (lost update!)", got.Sender)
	}
	if got.Branch != "concurrent-clearpid" {
		t.Fatalf("Branch = %q, want concurrent-clearpid (lost update!)", got.Branch)
	}
}

func TestMailboxMalformedAndResultCheckWritesPreserveConcurrentField3071(t *testing.T) {
	t.Run("malformed output raw_outputs write", func(t *testing.T) {
		ctx := context.Background()
		store := openTestStore(t)
		mailbox := Mailbox{store: store}
		if _, err := mailbox.Enqueue(ctx, JobRequest{
			ID: "job-malformed-cas", Agent: "worker", Action: "ask", Repo: "acme/widget",
		}); err != nil {
			t.Fatal(err)
		}
		cleanup := injectConcurrentSender3071(t, store, "job-malformed-cas", "concurrent-malformed")
		defer cleanup()

		adapter := stubDeliverAdapter3071{
			deliver: func(ctx context.Context, agent runtime.Agent, j runtime.Job) (runtime.Result, error) {
				return runtime.Result{Raw: "no envelope here"}, nil
			},
		}
		agent := runtime.Agent{Name: "worker", Role: "worker", Runtime: runtime.ShellRuntime}
		if _, err := mailbox.Run(ctx, "job-malformed-cas", agent, adapter); err == nil {
			t.Fatal("Run succeeded on malformed output, want error")
		}
		after, err := store.GetJob(ctx, "job-malformed-cas")
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeJobPayload(after)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.RawOutputs) == 0 {
			t.Fatal("RawOutputs empty, want persisted malformed output")
		}
		if got.Sender != "concurrent-malformed" {
			t.Fatalf("Sender = %q, want concurrent-malformed (lost update!)", got.Sender)
		}
	})

	t.Run("result checks block write", func(t *testing.T) {
		ctx := context.Background()
		store := openTestStore(t)
		mailbox := Mailbox{store: store, resultCheckMode: ResultChecksBlock}
		if _, err := mailbox.Enqueue(ctx, JobRequest{
			ID: "job-rchecks-cas", Agent: "reviewer", Action: "review", Repo: "acme/widget", PullRequest: 3,
			ReviewNoExecution: true,
		}); err != nil {
			t.Fatal(err)
		}
		cleanup := injectConcurrentSender3071(t, store, "job-rchecks-cas", "concurrent-rchecks")
		defer cleanup()

		// A no-execution review that falsely claims executed checks trips mandatory review checks.
		raw := `{"gitmoot_result":{"decision":"approved","summary":"ok","evidence":"executed","findings":[],"changes_made":[],"tests_run":["go test ./..."],"needs":[]}}`
		adapter := stubDeliverAdapter3071{
			deliver: func(ctx context.Context, agent runtime.Agent, j runtime.Job) (runtime.Result, error) {
				return runtime.Result{Raw: raw}, nil
			},
		}
		agent := runtime.Agent{Name: "reviewer", Role: "reviewer", Runtime: runtime.ShellRuntime}
		if _, err := mailbox.Run(ctx, "job-rchecks-cas", agent, adapter); err == nil {
			t.Fatal("Run succeeded on mandatory review check violation, want error")
		}
		after, err := store.GetJob(ctx, "job-rchecks-cas")
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeJobPayload(after)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.ResultChecks) == 0 {
			t.Fatal("ResultChecks empty, want persisted failed checks")
		}
		if got.Sender != "concurrent-rchecks" {
			t.Fatalf("Sender = %q, want concurrent-rchecks (lost update!)", got.Sender)
		}
	})
}

// A runner that loses the queued job to another one must not wipe the crash
// report the winner stored (#3192), whether it lost the job during its own
// reset (the first run here) or before it read the job (the second).
func TestLosingRunKeepsTheWinnersFailureDiagnostics3192(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	mailbox := Mailbox{store: store}
	const jobID = "job-lost-claim"
	if _, err := mailbox.Enqueue(ctx, JobRequest{ID: jobID, Agent: "worker", Action: "ask", Repo: "acme/widget"}); err != nil {
		t.Fatal(err)
	}
	storeDiagnostics := func(tail string) {
		if err := mailbox.modifyPayload(ctx, jobID, func(p *JobPayload) {
			p.FailureDiagnostics = &FailureDiagnostics{Phase: "delivery", StderrTail: tail}
		}); err != nil {
			t.Error(err)
		}
	}
	storeDiagnostics("PREVIOUS-RUN")

	var fired atomic.Bool
	store.SetBeforeJobPayloadWriteForTest(func(string) {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		if _, err := store.TransitionJobState(ctx, jobID, string(JobQueued), string(JobRunning)); err != nil {
			t.Error(err)
		}
		storeDiagnostics("WINNER")
	})
	defer store.SetBeforeJobPayloadWriteForTest(nil)

	agent := runtime.Agent{Name: "worker", Role: "worker", Runtime: runtime.ShellRuntime}
	for _, lost := range []string{"during the reset", "before the read"} {
		if _, err := mailbox.Run(ctx, jobID, agent, stubDeliverAdapter3071{}); err == nil || !strings.Contains(err.Error(), "not queued") {
			t.Fatalf("lost %s: Run = %v, want the lost claim refused", lost, err)
		}
		after, err := store.GetJob(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(after.Payload, "WINNER") {
			t.Fatalf("lost %s: the losing run wiped the winner's crash report: %s", lost, after.Payload)
		}
	}
}

// A retried job's terminal failure must not carry the previous run's crash
// report (#806). The run saves re-apply only their own fields (#3071), so the
// per-run reset has to reach the store on its own.
func TestRetriedRunDoesNotCarryStaleFailureDiagnostics3071(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	mailbox := Mailbox{store: store}
	if _, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-stale-diag", Agent: "worker", Action: "ask", Repo: "acme/widget",
	}); err != nil {
		t.Fatal(err)
	}
	job, err := store.GetJob(ctx, "job-stale-diag")
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodeJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}
	p.FailureDiagnostics = &FailureDiagnostics{Phase: "delivery", StderrTail: "STALE-PREVIOUS-RUN-CRASH"}
	encoded, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateJobPayload(ctx, job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}

	// A delivery failure with no diagnostics of its own: the terminal message
	// is built from whatever diagnostics the stored payload holds.
	adapter := stubDeliverAdapter3071{
		deliver: func(ctx context.Context, agent runtime.Agent, j runtime.Job) (runtime.Result, error) {
			return runtime.Result{}, errors.New("runtime refused to start")
		},
	}
	agent := runtime.Agent{Name: "worker", Role: "worker", Runtime: runtime.ShellRuntime}
	if _, err := mailbox.Run(ctx, job.ID, agent, adapter); err == nil {
		t.Fatal("Run succeeded on a delivery error, want error")
	}
	after, err := store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != string(JobFailed) {
		t.Fatalf("state = %s, want failed", after.State)
	}
	if strings.Contains(after.Payload, "STALE-PREVIOUS-RUN-CRASH") {
		t.Fatalf("payload still carries the previous run's diagnostics: %s", after.Payload)
	}
	events, err := store.ListJobEvents(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.Contains(event.Message, "STALE-PREVIOUS-RUN-CRASH") {
			t.Fatalf("event %s carries the previous run's diagnostics: %s", event.Kind, event.Message)
		}
	}
}
