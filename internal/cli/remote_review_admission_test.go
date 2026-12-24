//go:build e2e

package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

type remoteReviewAdmissionGitHubStub struct {
	pull      github.PullRequest
	pullErr   error
	checks    []github.PullRequestCheck
	checksErr error
	// required and requiredKnown are the base branch's protection; unknown
	// unless a test sets it.
	required      []string
	requiredKnown bool
	// onPull, when set, runs while admission reads the pull request.
	onPull func()
}

func (s remoteReviewAdmissionGitHubStub) RequiredStatusCheckContexts(context.Context, github.Repository, string) ([]string, bool, error) {
	return s.required, s.requiredKnown, nil
}

func (s remoteReviewAdmissionGitHubStub) GetPullRequest(context.Context, github.Repository, int64) (github.PullRequest, error) {
	if s.onPull != nil {
		s.onPull()
	}
	return s.pull, s.pullErr
}

// ListCheckRunsForRef answers for the head the stub's pull reports; the stub
// is one commit.
func (s remoteReviewAdmissionGitHubStub) ListCheckRunsForRef(context.Context, github.Repository, string) ([]github.PullRequestCheck, error) {
	return s.checks, s.checksErr
}

func (s remoteReviewAdmissionGitHubStub) GetCombinedStatus(context.Context, github.Repository, string) (github.CombinedStatus, error) {
	return github.CombinedStatus{}, nil
}

type remoteReviewProbeBackend struct {
	provisionCalls int
	provisionErr   error
	// reserve, when set, writes the attempt row the ledger backend writes
	// before it asks the provider for a sandbox.
	reserve func(execbackend.JobScope) error
}

func (b *remoteReviewProbeBackend) Name() execbackend.Backend { return execbackend.Remote }
func (b *remoteReviewProbeBackend) Provision(_ context.Context, scope execbackend.JobScope) (*execbackend.Instance, error) {
	b.provisionCalls++
	if b.reserve != nil {
		if err := b.reserve(scope); err != nil {
			return nil, err
		}
	}
	return nil, b.provisionErr
}
func (*remoteReviewProbeBackend) Attach(context.Context, string) (*execbackend.Instance, error) {
	return nil, errors.New("unexpected Attach")
}
func (*remoteReviewProbeBackend) SyncIn(context.Context, *execbackend.Instance, execbackend.Materials) error {
	return errors.New("unexpected SyncIn")
}
func (*remoteReviewProbeBackend) Exec(context.Context, *execbackend.Instance, execbackend.Command) (execbackend.Stream, error) {
	return nil, errors.New("unexpected Exec")
}
func (*remoteReviewProbeBackend) Cancel(context.Context, *execbackend.Instance) error  { return nil }
func (*remoteReviewProbeBackend) Destroy(context.Context, *execbackend.Instance) error { return nil }

type remoteReviewAdmissionFixture struct {
	ctx                        context.Context
	home                       string
	paths                      config.Paths
	store                      *db.Store
	job                        db.Job
	head                       string
	worker                     jobWorker
	github                     *remoteReviewAdmissionGitHubStub
	backend                    *remoteReviewProbeBackend
	factoryCalls               int
	commentCalls               int
	beforeBackendFactoryReturn func()
}

func newRemoteReviewAdmissionFixture(t *testing.T, runtimeName string) *remoteReviewAdmissionFixture {
	t.Helper()
	ctx := context.Background()
	remoteBackend := string(execbackend.Remote)
	home, paths, store := daemonE2EHome(t)
	writeRemoteLifecycleConfig(t, paths, "")
	enableReviewSourceGatewayFixture(t, paths)
	checkout := createDaemonWorkerGitCheckout(t, "remote-review-admission")
	head := daemonWorkerHeadSHA(t, checkout)
	makeReviewFixOriginFetchable(t, checkout, "remote-review-admission")
	seedDaemonWorkerRepo(t, store, "owner/repo", checkout)
	seedDaemonWorkerAgent(t, store, "remote-review-agent", runtimeName, shellApprovedResultScript, []string{"review"}, "owner/repo")
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: "owner/repo", Number: 2238, URL: "https://example.invalid/owner/repo/pull/2238",
		HeadBranch: "remote-review-admission", BaseBranch: "remote-review-admission", HeadSHA: head, State: "open",
	}); err != nil {
		t.Fatal(err)
	}
	job, err := workflow.NewMailbox(store).Enqueue(ctx, workflow.JobRequest{
		ID: "remote-review-admission", Agent: "remote-review-agent", Action: "review",
		Repo: "owner/repo", PullRequest: 2238, HeadSHA: head, Branch: "remote-review-admission",
		ReviewPurpose: db.DefaultReviewPurpose, Instructions: "review the exact head",
		ExecBackend: &remoteBackend,
	})
	if err != nil {
		t.Fatal(err)
	}
	stub := &remoteReviewAdmissionGitHubStub{pull: github.PullRequest{Number: 2238, HeadSHA: head, BaseRef: "remote-review-admission"}}
	probe := &remoteReviewProbeBackend{provisionErr: errors.New("provider probe stops after Provision")}
	fixture := &remoteReviewAdmissionFixture{ctx: ctx, home: home, paths: paths, store: store, job: job, head: head, github: stub, backend: probe}
	fixture.worker = defaultJobWorker(store, io.Discard, home)
	fixture.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return fixture.github }
	fixture.worker.ExecutionBackendFactory = func(_ execbackend.Backend, _ config.RemoteExecConfig) (execbackend.ExecutionBackend, error) {
		fixture.factoryCalls++
		if fixture.beforeBackendFactoryReturn != nil {
			fixture.beforeBackendFactoryReturn()
		}
		return fixture.backend, nil
	}
	fixture.worker.CommenterFactory = func(string) github.Client {
		fixture.commentCalls++
		return &cliPollFakeGitHub{}
	}
	// A cap refusal takes a place in the process-wide line (#3079); give it
	// back so it cannot hold the slots of a later test's reservations.
	t.Cleanup(func() {
		remoteCapWaiters.mu.Lock()
		defer remoteCapWaiters.mu.Unlock()
		for _, byJob := range remoteCapWaiters.waiters {
			delete(byJob, fixture.job.ID)
		}
	})
	return fixture
}

// run hands the job to the worker the way dispatch does: after the scan that
// routes a queued review onto its lane (#3048).
func (f *remoteReviewAdmissionFixture) run(t *testing.T) {
	t.Helper()
	job := f.job
	if scanned := routeQueuedReviewChecks(f.ctx, f.worker, []db.Job{job}, nil); len(scanned) == 1 {
		job = scanned[0]
	}
	if err := f.worker.run(f.ctx, job); err != nil {
		t.Fatalf("worker.run returned error: %v", err)
	}
}

func (f *remoteReviewAdmissionFixture) assertRefusedBeforeProvision(t *testing.T, reason string, preexistingAttempts int) {
	t.Helper()
	if f.factoryCalls != 0 || f.backend.provisionCalls != 0 {
		t.Fatalf("backend factory/provider calls = %d/%d, want 0/0", f.factoryCalls, f.backend.provisionCalls)
	}
	if f.commentCalls != 0 {
		t.Fatalf("commenter factory calls = %d, want 0", f.commentCalls)
	}
	attempts, err := f.store.ListExecBackendAttemptsForJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != preexistingAttempts {
		t.Fatalf("attempt ledger rows = %d, want %d", len(attempts), preexistingAttempts)
	}
	events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantKind := "remote_review_admission_avoided_" + reason
	for _, event := range events {
		if event.Kind == wantKind {
			return
		}
	}
	t.Fatalf("events = %+v, want durable counter %q", events, wantKind)
}

func TestRemoteReviewCapacityRefusesBeforeControllerPreparation(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	appendConfig(t, f.paths, "\n[disk_guard]\nmin_free_bytes = 10000000000\nmin_free_percent = 0\nremote_reviews = true\nremote_reviews_below_bytes = 20000000000\n")
	replaceDiskGuardMeasurement(t, func(string) (diskFilesystemUsage, error) {
		return diskFilesystemUsage{TotalBytes: 500_000_000_000, FreeBytes: 9_999_999_999}, nil
	})
	f.run(t)
	if f.factoryCalls != 0 || f.backend.provisionCalls != 0 {
		t.Fatalf("below-floor review reached backend factory/provider: %d/%d", f.factoryCalls, f.backend.provisionCalls)
	}
	attempts, err := f.store.ListExecBackendAttemptsForJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 0 {
		t.Fatalf("below-floor review wrote remote attempt reservations: %+v", attempts)
	}
	job, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := workflow.ParseJobPayload(job.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != string(workflow.JobQueued) || payload.WorktreePath != "" {
		t.Fatalf("below-floor review executed or materialized a controller worktree: %+v", job)
	}
}

func TestRemoteReviewUncachedPRReachesProvider(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	if err := f.store.ExecForTest(f.ctx, `DELETE FROM pull_requests WHERE repo_full_name = ? AND number = ?`, "owner/repo", 2238); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.GetPullRequest(f.ctx, "owner/repo", 2238); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("pull request cache state = %v, want sql.ErrNoRows", err)
	}
	f.github.pull.BaseRef = "remote-review-admission"
	f.run(t)
	if f.factoryCalls != 1 || f.backend.provisionCalls != 1 {
		t.Fatalf("uncached PR provider calls = factory %d, provision %d; want 1 each", f.factoryCalls, f.backend.provisionCalls)
	}
}

// This exercises the production dispatch payload through jobWorker.run and the
// exact boundary immediately before the ledger reservation/provider factory.
// Each refused case must leave both observable side-effect counts at zero.
func TestRemoteReviewAdmissionRefusesBeforeReservationAndProvider(t *testing.T) {
	t.Run("stale", func(t *testing.T) {
		f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
		f.github.pull.HeadSHA = strings.Repeat("a", 40)
		// An earlier attempt hit a full cap and took a place in line (#3079 r7).
		remoteCapWaiters.wait("e2b", f.job.ID, time.Now())
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedStale, 0)
		remoteCapWaiters.mu.Lock()
		defer remoteCapWaiters.mu.Unlock()
		for provider, byJob := range remoteCapWaiters.waiters {
			if _, ok := byJob[f.job.ID]; ok {
				t.Fatalf("refused review still holds its %s place", provider)
			}
		}
	})

	t.Run("duplicate", func(t *testing.T) {
		f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
		owner, err := workflow.NewMailbox(f.store).Enqueue(f.ctx, workflow.JobRequest{
			ID: "remote-review-owner", Agent: "remote-review-agent", Action: "review",
			Repo: "owner/repo", PullRequest: 2238, HeadSHA: f.head, Branch: "remote-review-admission",
			ReviewPurpose: db.DefaultReviewPurpose, Instructions: "owns the subject",
		})
		if err != nil {
			t.Fatal(err)
		}
		key, err := db.ReviewRequestSubjectKey("owner/repo", 2238, f.head, db.DefaultReviewPurpose)
		if err != nil {
			t.Fatal(err)
		}
		if _, won, err := f.store.ClaimReviewRequest(f.ctx, key, owner.ID, db.DefaultReviewPurpose, "test", reviewRequestOwner()); err != nil || !won {
			t.Fatalf("seed subject claim: won=%v err=%v", won, err)
		}
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedDuplicate, 0)
	})

	t.Run("unsupported", func(t *testing.T) {
		f := newRemoteReviewAdmissionFixture(t, "claude")
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedUnsupported, 0)
	})

	t.Run("red CI", func(t *testing.T) {
		f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
		file, err := os.OpenFile(f.paths.ConfigFile, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := io.WriteString(file, "\n[review]\nremote_require_ci_green = true\n")
		if err := errors.Join(writeErr, file.Close()); err != nil {
			t.Fatal(err)
		}
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "failure", Bucket: "fail"}}
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedRedCI, 0)
	})

	t.Run("unclassified retry", func(t *testing.T) {
		f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
		if err := f.store.ReserveExecBackendAttempt(f.ctx, db.ExecBackendAttemptReservation{
			ExecBackendAttemptKey: db.ExecBackendAttemptKey{JobID: f.job.ID, Attempt: 1, LifecycleGeneration: f.job.LifecycleGeneration},
			Provider:              "e2b", DaemonFencingToken: "test-fence", BootID: "test-boot",
			TTLExpiresAt: time.Now().UTC().Add(time.Minute), CostReservedUSD: 0.5,
		}, db.ExecBackendCostCap{Configured: true, MaxReservedUSD: 25, PerAttemptUSD: 0.5}); err != nil {
			t.Fatal(err)
		}
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedRetry, 1)
	})
}

func TestRemoteReviewCancellationPreventsLaterProvision(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	key, err := db.ReviewRequestSubjectKey("owner/repo", 2238, f.head, db.DefaultReviewPurpose)
	if err != nil {
		t.Fatal(err)
	}
	if _, won, err := f.store.ClaimReviewRequest(f.ctx, key, f.job.ID, db.DefaultReviewPurpose, "test", reviewRequestOwner()); err != nil || !won {
		t.Fatalf("seed subject claim: won=%v err=%v", won, err)
	}
	if _, err := workflow.CancelJob(f.ctx, f.store, f.job.ID); err != nil {
		t.Fatal(err)
	}

	// Run with the worker's stale queued snapshot: the atomic queued->running
	// admission claim must lose to cancellation and stop before backend setup.
	f.run(t)
	if f.factoryCalls != 0 || f.backend.provisionCalls != 0 {
		t.Fatalf("backend factory/provider calls after cancellation = %d/%d, want 0/0", f.factoryCalls, f.backend.provisionCalls)
	}
	attempts, err := f.store.ListExecBackendAttemptsForJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 0 {
		t.Fatalf("attempt ledger rows after cancellation = %d, want 0", len(attempts))
	}
	if _, err := f.store.GetReviewRequest(f.ctx, key); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("review subject claim after cancellation race: %v, want sql.ErrNoRows", err)
	}
}

// A cancel that lands while admission reads GitHub releases the subject claim
// before admission takes it, so admission must give it back itself (#3238).
func TestRemoteReviewCancelledDuringAdmissionLeavesNoClaim3238(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	key, err := db.ReviewRequestSubjectKey("owner/repo", 2238, f.head, db.DefaultReviewPurpose)
	if err != nil {
		t.Fatal(err)
	}
	cancelled := false
	f.github.onPull = func() {
		if cancelled {
			return
		}
		cancelled = true
		if _, err := workflow.CancelJob(f.ctx, f.store, f.job.ID); err != nil {
			t.Error(err)
		}
	}
	f.run(t)
	if !cancelled || f.backend.provisionCalls != 0 {
		t.Fatalf("cancelled during admission = %v, provider calls = %d, want true and 0", cancelled, f.backend.provisionCalls)
	}
	if claim, err := f.store.GetReviewRequest(f.ctx, key); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("review claim after the cancelled admission = %+v (%v), want none", claim, err)
	}
}

// A claim whose job ended without a verdict answers nobody, so the next remote
// review takes it over instead of failing as its duplicate (#3238).
func TestRemoteReviewTakesOverADeadHoldersClaim3238(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	owner, err := workflow.NewMailbox(f.store).Enqueue(f.ctx, workflow.JobRequest{
		ID: "remote-review-dead-owner", Agent: "remote-review-agent", Action: "review",
		Repo: "owner/repo", PullRequest: 2238, HeadSHA: f.head, Branch: "remote-review-admission",
		ReviewPurpose: db.DefaultReviewPurpose, Instructions: "owns the subject",
	})
	if err != nil {
		t.Fatal(err)
	}
	key, err := db.ReviewRequestSubjectKey("owner/repo", 2238, f.head, db.DefaultReviewPurpose)
	if err != nil {
		t.Fatal(err)
	}
	if _, won, err := f.store.ClaimReviewRequest(f.ctx, key, owner.ID, db.DefaultReviewPurpose, "test", reviewRequestOwner()); err != nil || !won {
		t.Fatalf("seed subject claim: won=%v err=%v", won, err)
	}
	if moved, err := f.store.TransitionJobState(f.ctx, owner.ID, string(workflow.JobQueued), string(workflow.JobFailed)); err != nil || !moved {
		t.Fatalf("end the holder: %v %v", moved, err)
	}
	f.run(t)
	if f.backend.provisionCalls != 1 {
		t.Fatalf("provider calls = %d, want 1", f.backend.provisionCalls)
	}
	if claim, err := f.store.GetReviewRequest(f.ctx, key); err != nil || claim.JobID != f.job.ID {
		t.Fatalf("review claim = %+v (%v), want it held by %s", claim, err, f.job.ID)
	}
}

func TestRemoteReviewAdmissionAllowsValidExactHeadToProvider(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	key, err := db.ReviewRequestSubjectKey("owner/repo", 2238, f.head, db.DefaultReviewPurpose)
	if err != nil {
		t.Fatal(err)
	}
	if _, won, err := f.store.ClaimReviewRequest(f.ctx, key, f.job.ID, db.DefaultReviewPurpose, "routed-review", reviewRequestOwner()); err != nil || !won {
		t.Fatalf("seed same-job subject claim: won=%v err=%v", won, err)
	}
	tracker := newInflightJobTracker(f.ctx)
	if err := dispatchQueuedJobsTracked(f.ctx, f.worker, 1, 1, "owner/repo", "", tracker); err != nil {
		t.Fatal(err)
	}
	tracker.drain(io.Discard, 5*time.Second)
	if err := tracker.takeErr("owner/repo"); err != nil {
		t.Fatal(err)
	}
	if f.factoryCalls != 1 || f.backend.provisionCalls != 1 {
		t.Fatalf("backend factory/provider calls = %d/%d, want 1/1", f.factoryCalls, f.backend.provisionCalls)
	}
}

func TestRemoteReviewAdmissionAllowsExplicitOperatorRetry(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	if err := f.store.ReserveExecBackendAttempt(f.ctx, db.ExecBackendAttemptReservation{
		ExecBackendAttemptKey: db.ExecBackendAttemptKey{JobID: f.job.ID, Attempt: 1, LifecycleGeneration: f.job.LifecycleGeneration},
		Provider:              "e2b", DaemonFencingToken: "test-fence", BootID: "test-boot",
		TTLExpiresAt: time.Now().UTC().Add(time.Minute), CostReservedUSD: 0.5,
	}, db.ExecBackendCostCap{Configured: true, MaxReservedUSD: 25, PerAttemptUSD: 0.5}); err != nil {
		t.Fatal(err)
	}
	// The old readonly seat has been reclaimed. Retry must clear its path, and
	// the global dispatcher must carry the new generation into admission.
	payload, err := workflow.ParseJobPayload(f.job.Payload)
	if err != nil {
		t.Fatal(err)
	}
	payload.WorktreePath = t.TempDir() + "/removed-seat"
	payload.ReadOnlyWorktree = true
	payload.ReadOnlySeat = true
	payload.DelegationID = "review-1"
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.TransitionJobStateWithEventAtGeneration(
		f.ctx, f.job.ID, string(workflow.JobQueued), f.job.LifecycleGeneration, string(workflow.JobFailed),
		db.JobEvent{JobID: f.job.ID, Kind: string(workflow.JobFailed), Message: "seed prior failure"},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := workflow.RetryJob(f.ctx, f.store, f.job.ID); err != nil {
		t.Fatal(err)
	}
	retried, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	retriedPayload, err := workflow.ParseJobPayload(retried.Payload)
	if err != nil || retried.LifecycleGeneration != 1 || retriedPayload.WorktreePath != "" {
		t.Fatalf("retry did not advance generation and clear the reclaimed seat: job=%+v payload=%+v err=%v", retried, retriedPayload, err)
	}
	tracker := newInflightJobTracker(f.ctx)
	if err := dispatchQueuedJobsTracked(f.ctx, f.worker, 1, 1, "owner/repo", "", tracker); err != nil {
		t.Fatal(err)
	}
	tracker.drain(io.Discard, 5*time.Second)
	if err := tracker.takeErr("owner/repo"); err != nil {
		t.Fatal(err)
	}
	events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	admitted := false
	for _, event := range events {
		if event.Kind == "running" && event.Message == "remote review admitted before execution-backend reservation" {
			admitted = true
		}
	}
	if !admitted {
		t.Fatalf("retried review did not reach running admission through the global queue: events=%+v", events)
	}
	if f.factoryCalls != 1 || f.backend.provisionCalls != 1 {
		t.Fatalf("backend factory/provider calls = %d/%d, want 1/1 after explicit retry", f.factoryCalls, f.backend.provisionCalls)
	}
}

func TestRemoteReviewProviderRetryClassificationUsesRealClientSignal(t *testing.T) {
	for _, test := range []struct {
		name      string
		status    int
		retryable bool
	}{
		{name: "conflict proves no allocation", status: http.StatusConflict, retryable: true},
		{name: "rate limit remains ambiguous", status: http.StatusTooManyRequests, retryable: false},
		{name: "server error remains ambiguous", status: http.StatusServiceUnavailable, retryable: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, `{"message":"provider response"}`)
			}))
			t.Cleanup(server.Close)
			client, err := e2b.NewClient("test-api-key", e2b.Options{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			_, _, providerErr := client.Create(context.Background(), "review-template", time.Minute, e2b.CreateOptions{})
			if providerErr == nil {
				t.Fatal("Create returned nil error")
			}

			f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
			f.worker.recordRetryableRemoteProviderFailure(f.ctx, f.job, providerErr)
			events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, event := range events {
				found = found || event.Kind == "remote_review_provider_retryable"
			}
			if found != test.retryable {
				t.Fatalf("retryable provider event present = %v, want %v; provider error=%T %v; events=%+v", found, test.retryable, providerErr, providerErr, events)
			}
		})
	}
}

func TestRemoteReviewAdmissionAllowsSuccessfulExplicitCIPolicy(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	file, err := os.OpenFile(f.paths.ConfigFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := io.WriteString(file, "\n[review]\nremote_require_ci_green = true\n")
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	f.github.checks = []github.PullRequestCheck{
		{Name: "build", State: "SUCCESS", Bucket: "pass"},
		{Name: "optional", State: "SKIPPED", Bucket: "skipping"},
	}
	f.run(t)
	if f.factoryCalls != 1 || f.backend.provisionCalls != 1 {
		t.Fatalf("backend factory/provider calls = %d/%d, want 1/1", f.factoryCalls, f.backend.provisionCalls)
	}
}

func TestPolicyRoutedReviewRechecksCIImmediatelyBeforeProvision(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	payload, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	payload.PolicyRoutedReview = true
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}
	f.job.Payload = string(encoded)
	// The dispatch-time green result has since changed. Even with the
	// repository's optional CI policy disabled, policy-selected cloud work
	// cannot reserve or provision against a now-red head.
	f.github.checks = []github.PullRequestCheck{{Name: "build", Bucket: "fail"}}
	f.run(t)
	f.assertRefusedBeforeProvision(t, remoteReviewAvoidedRedCI, 0)
}

func TestPolicyRoutedReviewUsesOnlyPrerequisiteCI(t *testing.T) {
	for _, test := range []struct {
		name        string
		gateBucket  string
		external    *github.PullRequestCheck
		reviewLevel string
		diskGuard   bool
		requireCI   bool
		refusal     string
	}{
		{name: "green CI does not wait for review gate", gateBucket: "pending", external: &github.PullRequestCheck{Name: "build", Bucket: "pass"}},
		{name: "capacity route with no external CI", gateBucket: "pending", diskGuard: true},
		{name: "successful gate is not required CI", gateBucket: "pass", diskGuard: true, requireCI: true, refusal: remoteReviewAvoidedRedCI},
		{name: "normal policy still requires real CI", gateBucket: "pending", refusal: remoteReviewAvoidedRedCI},
		{name: "pending security still waits", gateBucket: "pending", external: &github.PullRequestCheck{Name: "gitmoot/security", Bucket: "pending"}, refusal: remoteReviewAvoidedCIPending},
		{name: "failed security still blocks", gateBucket: "pending", external: &github.PullRequestCheck{Name: "gitmoot/security", Bucket: "fail"}, refusal: remoteReviewAvoidedRedCI},
		{name: "unknown external result still blocks", gateBucket: "pending", external: &github.PullRequestCheck{Name: "build"}, refusal: remoteReviewAvoidedRedCI},
		{name: "pending bucket overrides successful state", gateBucket: "pending", external: &github.PullRequestCheck{Name: "build", Bucket: "pending", State: "SUCCESS"}, refusal: remoteReviewAvoidedCIPending},
		{name: "bare pending state still waits", gateBucket: "pending", external: &github.PullRequestCheck{Name: "build", State: "IN_PROGRESS"}, refusal: remoteReviewAvoidedCIPending},
		{name: "pending review-level status does not wait", gateBucket: "pending", reviewLevel: "pending", external: &github.PullRequestCheck{Name: "build", Bucket: "pass"}},
		{name: "pending review-level status is not CI", gateBucket: "pending", reviewLevel: "pending", refusal: remoteReviewAvoidedRedCI},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
			payload, err := daemonJobPayload(f.job)
			if err != nil {
				t.Fatal(err)
			}
			payload.PolicyRoutedReview = true
			payload.DiskGuardRouted = test.diskGuard
			payload.PostMergeReview = true
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
				t.Fatal(err)
			}
			f.job.Payload = string(encoded)
			f.github.pull.Merged = true
			f.github.pull.State = "closed"
			if test.requireCI {
				file, err := os.OpenFile(f.paths.ConfigFile, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, writeErr := io.WriteString(file, "\n[review]\nremote_require_ci_green = true\n")
				if err := errors.Join(writeErr, file.Close()); err != nil {
					t.Fatal(err)
				}
			}
			f.github.checks = []github.PullRequestCheck{
				{Name: workflow.GitmootMergeGateContext, Bucket: test.gateBucket},
			}
			if test.reviewLevel != "" {
				f.github.checks = append(f.github.checks, github.PullRequestCheck{Name: workflow.GitmootReviewLevelContext, Bucket: test.reviewLevel})
			}
			if test.external != nil {
				f.github.checks = append(f.github.checks, *test.external)
			}
			f.run(t)
			if test.refusal != "" {
				f.assertRefusedBeforeProvision(t, test.refusal, 0)
				return
			}
			if f.factoryCalls != 1 || f.backend.provisionCalls != 1 {
				t.Fatalf("admitted review provider calls = %d/%d, want 1/1", f.factoryCalls, f.backend.provisionCalls)
			}
		})
	}
}

func TestRemoteReviewCancellationAfterAdmissionStopsBeforeProvider(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	f.beforeBackendFactoryReturn = func() {
		if _, err := workflow.CancelJob(f.ctx, f.store, f.job.ID); err != nil {
			t.Fatalf("CancelJob after admission: %v", err)
		}
	}
	f.run(t)
	if f.factoryCalls != 1 || f.backend.provisionCalls != 0 {
		t.Fatalf("backend factory/provider calls after admitted cancellation = %d/%d, want 1/0", f.factoryCalls, f.backend.provisionCalls)
	}
	attempts, err := f.store.ListExecBackendAttemptsForJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 0 {
		t.Fatalf("attempt ledger rows after admitted cancellation = %d, want 0", len(attempts))
	}
	if _, err := workflow.RetryJob(f.ctx, f.store, f.job.ID); err != nil {
		t.Fatalf("cancelled admitted review was not settled for retry: %v", err)
	}
}

func TestRemoteReviewConcurrentDeadHolderTakeoverNeverSelfDuplicates(t *testing.T) {
	for round := 0; round < 5; round++ {
		f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
		owner, err := workflow.NewMailbox(f.store).Enqueue(f.ctx, workflow.JobRequest{
			ID: "remote-review-dead-owner-concurrent", Agent: "remote-review-agent", Action: "review",
			Repo: "owner/repo", PullRequest: 2238, HeadSHA: f.head, Branch: "remote-review-admission",
			ReviewPurpose: db.DefaultReviewPurpose, Instructions: "owns the subject",
		})
		if err != nil {
			t.Fatal(err)
		}
		key, err := db.ReviewRequestSubjectKey("owner/repo", 2238, f.head, db.DefaultReviewPurpose)
		if err != nil {
			t.Fatal(err)
		}
		if _, won, err := f.store.ClaimReviewRequest(f.ctx, key, owner.ID, db.DefaultReviewPurpose, "test", reviewRequestOwner()); err != nil || !won {
			t.Fatalf("seed subject claim: won=%v err=%v", won, err)
		}
		if moved, err := f.store.TransitionJobState(f.ctx, owner.ID, string(workflow.JobQueued), string(workflow.JobFailed)); err != nil || !moved {
			t.Fatalf("end the holder: %v %v", moved, err)
		}
		payload, err := workflow.DecodeJobPayload(f.job)
		if err != nil {
			t.Fatal(err)
		}
		repoRecord, err := f.store.GetRepo(f.ctx, "owner/repo")
		if err != nil {
			t.Fatal(err)
		}
		agent := runtime.Agent{Name: "remote-review-agent", Runtime: runtime.ShellRuntime}

		const workers = 6
		start := make(chan struct{})
		type outcome struct {
			admitted bool
			err      error
		}
		results := make([]outcome, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				admitted, err := f.worker.admitRemoteReview(f.ctx, f.job, payload, agent, execbackend.Remote, repoRecord.CheckoutPath, subprocess.ExecRunner{}, nil)
				results[idx] = outcome{admitted: admitted, err: err}
			}(i)
		}
		close(start)
		wg.Wait()

		admittedCount := 0
		for i, res := range results {
			if res.admitted {
				admittedCount++
				if res.err != nil {
					t.Fatalf("round %d worker %d admitted with error: %v", round, i, res.err)
				}
				continue
			}
			var refusal *remoteReviewAdmissionRefusal
			if errors.As(res.err, &refusal) && refusal.reason == remoteReviewAvoidedDuplicate {
				t.Fatalf("round %d worker %d failed as a duplicate of itself: %v", round, i, res.err)
			}
		}
		if admittedCount != 1 {
			t.Fatalf("round %d admittedCount = %d, want 1 (results=%+v)", round, admittedCount, results)
		}
		if claim, err := f.store.GetReviewRequest(f.ctx, key); err != nil || claim.JobID != f.job.ID {
			t.Fatalf("round %d review claim = %+v (%v), want it held by %s", round, claim, err, f.job.ID)
		}
	}
}
