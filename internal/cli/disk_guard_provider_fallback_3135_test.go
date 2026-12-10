//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// lizardUploadFailure is the setup failure observed on #3135: AnySandbox's
// envd answered a runtime upload with a 500 because Lizard lost the sandbox.
func lizardUploadFailure() error {
	return fmt.Errorf("install omp runtime in remote execution backend: upload remote runtime file omp: upload part 2: %w",
		&e2b.HTTPStatusError{StatusCode: 500, Operation: e2b.OperationEnvdUpload,
			Err: errors.New(`envd upload returned HTTP 500: {"code":500,"message":"lizard: unavailable: write /tmp/.asb-up: HTTP 502 fetch failed"}`)})
}

// diskRoutedAnySandboxFixture is diskRoutedAdmissionFixture moved to
// AnySandbox (preferring Lizard) by the [review] remote_provider default, as
// the disk guard routed the #3135 review, with a provider that fails its
// setup with provisionErr. It records the provider each run used.
func diskRoutedAnySandboxFixture(t *testing.T, provisionErr error) (*remoteReviewAdmissionFixture, *[]string) {
	t.Helper()
	f := diskRoutedAdmissionFixture(t)
	configureRemoteReviewDefault(t, f.paths, "")
	// The disk guard stamps the default when it routes the review.
	payload, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	payload.ExecProvider, payload.ExecRouterPrefer, payload.ExecProviderDefaulted = config.RemoteExecProviderAnySandbox, "lizard", true
	payload.ExecProviderIntent = workflow.ExecProviderIntentOpen
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}
	f.job.Payload = string(encoded)
	f.backend.provisionErr = provisionErr
	var providers []string
	f.worker.ExecutionBackendFactory = func(_ execbackend.Backend, cfg config.RemoteExecConfig) (execbackend.ExecutionBackend, error) {
		providers = append(providers, cfg.Provider)
		return f.backend, nil
	}
	return f, &providers
}

func (f *remoteReviewAdmissionFixture) reload(t *testing.T) (db.Job, workflow.JobPayload, []db.JobEvent) {
	t.Helper()
	job, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.job = job
	payload, err := daemonJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}
	events, err := f.store.ListJobEvents(f.ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	return job, payload, events
}

// #3135 acceptance: a disk-guard-routed AnySandbox review whose sandbox setup
// the provider fails is requeued once, still remote, pinned to E2B, and remote
// admission grants that generation its cloud attempt. When E2B fails the same
// way, it goes back to wait for local disk as before.
func TestADiskRoutedAnySandboxReviewWhoseSetupFailsIsRetriedOnceOnE2B3135(t *testing.T) {
	f, providers := diskRoutedAnySandboxFixture(t, lizardUploadFailure())
	f.run(t)
	job, payload, events := f.reload(t)
	if job.State != string(workflow.JobQueued) || job.LifecycleGeneration != 1 {
		t.Fatalf("after the AnySandbox setup failure: state=%s generation=%d; want queued at generation 1", job.State, job.LifecycleGeneration)
	}
	backend, _ := payload.ExecBackendOverride()
	if backend != string(execbackend.Remote) || !payload.DiskGuardRouted || payload.DiskGuardRouteDeclined ||
		payload.ExecProviderFallback != config.RemoteExecProviderE2B || payload.ExecProvider != "" || payload.ExecRouterPrefer != "" {
		t.Fatalf("requeued payload backend=%q disk_guard_routed=%v declined=%v fallback=%q provider=%q prefer=%q; want remote, routed, pinned to e2b",
			backend, payload.DiskGuardRouted, payload.DiskGuardRouteDeclined, payload.ExecProviderFallback, payload.ExecProvider, payload.ExecRouterPrefer)
	}
	if fallbacks := eventsOfKind(events, remoteReviewProviderFallbackEventKind); len(fallbacks) != 1 ||
		!strings.HasPrefix(fallbacks[0].Message, "lifecycle_generation=1; ") {
		t.Fatalf("%s events = %+v; want one granting lifecycle_generation=1", remoteReviewProviderFallbackEventKind, fallbacks)
	}
	if hasEventKind(events, diskGuardRouteUndoneEventKind) {
		t.Fatalf("the provider failure undid the route to local disk: %+v", events)
	}
	// The probe bypasses the cost ledger; record the attempt the first
	// lifecycle consumed, so admission must grant generation 1 from the event.
	if err := f.store.ReserveExecBackendAttempt(f.ctx, db.ExecBackendAttemptReservation{
		ExecBackendAttemptKey: db.ExecBackendAttemptKey{JobID: f.job.ID, Attempt: 1, LifecycleGeneration: 0},
		Provider:              config.RemoteExecProviderAnySandbox, DaemonFencingToken: "test-fence", BootID: "test-boot",
		TTLExpiresAt: time.Now().UTC().Add(time.Minute), CostReservedUSD: 1,
	}, db.ExecBackendCostCap{Configured: true, MaxReservedUSD: 25, PerAttemptUSD: 1}); err != nil {
		t.Fatal(err)
	}

	f.run(t)
	if f.backend.provisionCalls != 2 {
		t.Fatalf("provision calls = %d; want 2 (the E2B retry was admitted)", f.backend.provisionCalls)
	}
	if len(*providers) != 2 || (*providers)[0] != config.RemoteExecProviderAnySandbox || (*providers)[1] != config.RemoteExecProviderE2B {
		t.Fatalf("providers = %q; want anysandbox then e2b", *providers)
	}
	f.assertWaitingLocallyAgain(t)
	_, _, events = f.reload(t)
	if fallbacks := eventsOfKind(events, remoteReviewProviderFallbackEventKind); len(fallbacks) != 1 {
		t.Fatalf("%s events after the E2B failure = %+v; want still exactly one", remoteReviewProviderFallbackEventKind, fallbacks)
	}
}

// #3135: a setup failure that is not the provider's sandbox failing keeps
// today's undo, so the review waits for local disk.
func TestADiskRoutedAnySandboxReviewWhoseSetupFailsLocallyStillWaits3135(t *testing.T) {
	for name, cause := range map[string]error{
		"local error": errors.New("resolve remote source worktree: exit status 128"),
		"envd 404":    &e2b.HTTPStatusError{StatusCode: 404, Operation: e2b.OperationEnvdUpload, Err: errors.New("envd upload returned HTTP 404")},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := diskRoutedAnySandboxFixture(t, cause)
			f.run(t)
			f.assertWaitingLocallyAgain(t)
			_, _, events := f.reload(t)
			if fallbacks := eventsOfKind(events, remoteReviewProviderFallbackEventKind); len(fallbacks) != 0 {
				t.Fatalf("%s events = %+v; want none", remoteReviewProviderFallbackEventKind, fallbacks)
			}
		})
	}
}

// #3135: under review containment local disk can never run a review, so one
// whose remote run could not start fails with the reason instead of waiting
// forever.
func TestADiskRoutedReviewUnderContainmentFailsInsteadOfWaitingForever3135(t *testing.T) {
	f, _ := diskRoutedAnySandboxFixture(t, errors.New("resolve remote source worktree: exit status 128"))
	contents, err := os.ReadFile(f.paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	contained := strings.Replace(string(contents), "remote_reviews_below_bytes = 20000000000", "remote_reviews_below_bytes = 1000000000000000000", 1)
	if contained == string(contents) {
		t.Fatal("fixture config lacks the review threshold")
	}
	if err := os.WriteFile(f.paths.ConfigFile, []byte(contained), 0o600); err != nil {
		t.Fatal(err)
	}
	f.run(t)
	job, payload, events := f.reload(t)
	if job.State != string(workflow.JobFailed) {
		t.Fatalf("state = %s; want failed, not queued waiting for local disk that never qualifies", job.State)
	}
	if payload.DiskGuardRouteDeclined {
		t.Fatal("the contained review was also declined to local")
	}
	if contained := eventsOfKind(events, diskGuardContainedEventKind); len(contained) != 1 ||
		!strings.Contains(contained[0].Message, "remote_reviews_below_bytes=1000000000000000000") {
		t.Fatalf("%s events = %+v; want one naming the threshold", diskGuardContainedEventKind, contained)
	}
}

// #3135: only the provider's sandbox failing setup qualifies.
func TestRemoteProviderFailedBeforeRun3135(t *testing.T) {
	envd := func(status int) error {
		return &e2b.HTTPStatusError{StatusCode: status, Operation: e2b.OperationEnvdUpload, Err: errors.New("envd upload failed")}
	}
	for _, test := range []struct {
		name  string
		cause error
		want  bool
	}{
		{name: "envd upload 500", cause: lizardUploadFailure(), want: true},
		{name: "envd start 503", cause: &e2b.HTTPStatusError{StatusCode: 503, Operation: e2b.OperationEnvdStart, Err: errors.New("envd Start returned HTTP 503")}, want: true},
		{name: "lost setup stream", cause: fmt.Errorf("sync: %w", &e2b.ProviderLostError{Reason: e2b.ProviderLostStreamDropped, Err: errors.New("read envd Start stream")}), want: true},
		{name: "envd 404", cause: envd(404)},
		{name: "control plane 500", cause: &e2b.HTTPStatusError{StatusCode: 500, Operation: e2b.OperationCreate, Err: errors.New("create sandbox: HTTP 500")}},
		{name: "local error", cause: errors.New("git fetch failed")},
		{name: "cancelled", cause: fmt.Errorf("%w: %w", context.Canceled, envd(500))},
		{name: "deadline", cause: fmt.Errorf("%w: %w", context.DeadlineExceeded, envd(500))},
		{name: "sandbox lifetime", cause: &execbackend.SandboxLifetimeExceededError{InstanceID: "sbx", Lifetime: time.Hour, Ran: time.Hour, Err: envd(502)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, got := remoteProviderFailedBeforeRun(test.cause); got != test.want {
				t.Fatalf("remoteProviderFailedBeforeRun(%v) = %v, want %v", test.cause, got, test.want)
			}
		})
	}
}
