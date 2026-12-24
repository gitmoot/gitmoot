//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	// The requeued lifecycle publishes no result: a comment now would claim
	// the job's one result comment before the E2B run has a verdict.
	if f.commentCalls != 0 || hasEventKind(events, "comment_posted") || hasEventKind(events, string(workflow.JobFailed)) {
		t.Fatalf("the requeued review settled or published a result: commenter calls=%d events=%+v", f.commentCalls, events)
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

// #3135 review round 2: the E2B retry starts its own capacity wait, so a
// first E2B cap refusal waits rather than ending on the clock AnySandbox's
// cap started; and a lifecycle delivered before (a model fallback after a
// mid-delivery blocker) keeps its reconciliation notice.
func TestTheE2BSetupRetryStartsFreshAndKeepsAnEarlierDelivery3135(t *testing.T) {
	f, _ := diskRoutedAnySandboxFixture(t, lizardUploadFailure())
	payload, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	payload.RemoteCapWaitSince = time.Now().UTC().Add(-72 * time.Hour).Format(time.RFC3339Nano)
	payload.BlockerClass, payload.BlockerAttempts, payload.BlockerPreDelivery = "quota", 1, false
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}
	f.job.Payload = string(encoded)
	f.run(t)
	_, payload, _ = f.reload(t)
	if payload.ExecProviderFallback != config.RemoteExecProviderE2B {
		t.Fatalf("fallback = %q; want the E2B retry", payload.ExecProviderFallback)
	}
	if payload.BlockerPreDelivery {
		t.Fatal("the E2B retry dropped the reconciliation notice an earlier delivered lifecycle requires")
	}
	if err := f.store.ReserveExecBackendAttempt(f.ctx, db.ExecBackendAttemptReservation{
		ExecBackendAttemptKey: db.ExecBackendAttemptKey{JobID: f.job.ID, Attempt: 1, LifecycleGeneration: 0},
		Provider:              config.RemoteExecProviderAnySandbox, DaemonFencingToken: "test-fence", BootID: "test-boot",
		TTLExpiresAt: time.Now().UTC().Add(time.Minute), CostReservedUSD: 1,
	}, db.ExecBackendCostCap{Configured: true, MaxReservedUSD: 25, PerAttemptUSD: 1}); err != nil {
		t.Fatal(err)
	}
	f.backend.provisionErr = &db.ExecBackendCapRefusal{Clause: "concurrency", LiveCount: 2, MaxConcurrent: 2}
	f.run(t)
	job, payload, events := f.reload(t)
	if job.State != string(workflow.JobQueued) || !hasEventKind(events, remoteReviewCapWaitingEventKind) {
		t.Fatalf("after the first E2B cap refusal: state=%s events=%+v; want queued waiting for E2B capacity", job.State, events)
	}
	if since, err := time.Parse(time.RFC3339Nano, payload.RemoteCapWaitSince); err != nil || time.Since(since) > time.Hour {
		t.Fatalf("E2B wait since %q; want a fresh wait", payload.RemoteCapWaitSince)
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
	containReviews(t, f)
	f.run(t)
	job, payload, events := f.reload(t)
	if job.State != string(workflow.JobFailed) {
		t.Fatalf("state = %s; want failed, not queued waiting for local disk that never qualifies", job.State)
	}
	if payload.DiskGuardRouteDeclined {
		t.Fatal("the contained review was also declined to local")
	}
	// The reason is in the failure's own event, written by the fenced
	// transition, and the requester is alerted once.
	if failures := eventsOfKind(events, string(workflow.JobFailed)); len(failures) != 1 ||
		!strings.Contains(failures[0].Message, "remote_reviews_below_bytes=1000000000000000000") ||
		!strings.Contains(failures[0].Message, "exit status 128") {
		t.Fatalf("failed events = %+v; want one naming the threshold and the cause", failures)
	}
	if alerts := eventsOfKind(events, diskGuardContainedEventKind); len(alerts) != 1 {
		t.Fatalf("%s events = %+v; want one alert", diskGuardContainedEventKind, alerts)
	}
}

// A review whose head was replaced is over; its failure names the new head and
// not the disk (17 reviews in the week to 2026-12-24).
func TestAContainedReviewOfAReplacedHeadNamesOnlyTheNewHead(t *testing.T) {
	f, _ := diskRoutedAnySandboxFixture(t, nil)
	containReviews(t, f)
	f.github.pull.HeadSHA = strings.Repeat("a", 40)
	f.run(t)
	job, _, events := f.reload(t)
	failures := eventsOfKind(events, string(workflow.JobFailed))
	if job.State != string(workflow.JobFailed) || len(failures) != 1 {
		t.Fatalf("state = %s, failed events = %+v; want one failure", job.State, failures)
	}
	if msg := failures[0].Message; !strings.Contains(msg, "is now at "+f.github.pull.HeadSHA) || strings.Contains(msg, "disk") {
		t.Fatalf("failure = %q; want the new head and nothing about the disk", msg)
	}
	// Another refusal with the same reason, such as a target that kept
	// changing, leaves the head current: it still names the containment.
	var contained *diskGuardContainedError
	other := newRemoteReviewRefusal(remoteReviewAvoidedStale, "the target branch kept changing")
	if got := f.worker.diskGuardContainedCause(workflow.JobPayload{DiskGuardRouteDeclined: true}, other); !errors.As(got, &contained) {
		t.Fatalf("cause = %v; want the containment named", got)
	}
}

// #3249: under containment, a review whose sandbox provisioning got no
// response from the provider (13 reviews in one AnySandbox outage on
// 2026-12-14) waits for a remote retry instead of failing for good. The
// cause is the real e2b client's error for a refused connection.
func TestAContainedReviewRetriesAProviderTransportFailure3249(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	baseURL := closed.URL
	closed.Close()
	client, err := e2b.NewClient("e2b-test-key-for-a-closed-port", e2b.Options{BaseURL: baseURL, RequestTimeout: time.Second, CreateTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, _, cause := client.Create(context.Background(), "base", time.Minute, e2b.CreateOptions{})
	if cause == nil {
		t.Fatal("Create against a closed port succeeded")
	}
	f, _ := diskRoutedAnySandboxFixture(t, fmt.Errorf("provision remote execution sandbox: %w", cause))
	containReviews(t, f)
	f.run(t)
	job, payload, events := f.reload(t)
	if job.State != string(workflow.JobQueued) || payload.DiskGuardTransientRetries != 1 || payload.DiskGuardRouteDeclined {
		t.Fatalf("state=%s retries=%d declined=%v events=%+v; want queued for retry 1", job.State, payload.DiskGuardTransientRetries, payload.DiskGuardRouteDeclined, events)
	}
	if hasEventKind(events, diskGuardContainedEventKind) {
		t.Fatal("a transient provider failure was reported as contained")
	}
}

// #3259: a sandbox request that got no response leaves its attempt row, and
// each promised retry must still reach the provider through the real dispatch
// scan and remote admission. The failure after the third retry fails the
// contained review rather than holding it.
func TestARetryAfterAnUnansweredSandboxRequestReachesTheProvider3259(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	baseURL := closed.URL
	closed.Close()
	client, err := e2b.NewClient("e2b-test-key-for-a-closed-port", e2b.Options{BaseURL: baseURL, RequestTimeout: time.Second, CreateTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, _, cause := client.Create(context.Background(), "base", time.Minute, e2b.CreateOptions{})
	if cause == nil {
		t.Fatal("Create against a closed port succeeded")
	}
	f, _ := diskRoutedAnySandboxFixture(t, fmt.Errorf("provision remote execution sandbox: %w", cause))
	containReviews(t, f)
	f.backend.reserve = func(scope execbackend.JobScope) error {
		return f.store.ReserveExecBackendAttempt(f.ctx, db.ExecBackendAttemptReservation{
			ExecBackendAttemptKey: db.ExecBackendAttemptKey{JobID: scope.JobID, Attempt: scope.Attempt, LifecycleGeneration: scope.LifecycleGeneration},
			Provider:              config.RemoteExecProviderAnySandbox, DaemonFencingToken: "test-fence", BootID: "test-boot",
			TTLExpiresAt: time.Now().UTC().Add(time.Hour), CostReservedUSD: 1,
		}, db.ExecBackendCostCap{Configured: true, MaxReservedUSD: 25, PerAttemptUSD: 1})
	}
	for retry := 1; retry <= 3; retry++ {
		f.run(t)
		job, payload, events := f.reload(t)
		if job.State != string(workflow.JobQueued) || payload.DiskGuardTransientRetries != retry || f.backend.provisionCalls != retry {
			t.Fatalf("failure %d: state=%s retries=%d provision calls=%d events=%+v; want queued for retry %d",
				retry, job.State, payload.DiskGuardTransientRetries, f.backend.provisionCalls, events, retry)
		}
		if got := diskGuardQueuedDispatch(f.ctx, f.worker, []db.Job{job}, nil); len(got) != 0 {
			t.Fatalf("failure %d: dispatched inside its retry hold", retry)
		}
		payload.BlockerRetryAt = time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano)
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.UpdateJobPayload(f.ctx, job.ID, string(encoded)); err != nil {
			t.Fatal(err)
		}
		if job, err = f.store.GetJob(f.ctx, job.ID); err != nil {
			t.Fatal(err)
		}
		dispatched := diskGuardQueuedDispatch(f.ctx, f.worker, []db.Job{job}, nil)
		_, _, events = f.reload(t)
		if len(dispatched) != 1 {
			t.Fatalf("failure %d: the due retry was not dispatched; events=%+v", retry, events)
		}
		// The held alert is claimed once per job, so a retry wait must not
		// spend it on a hold that ends by itself.
		if hasEventKind(events, diskGuardReviewHeldEventKind) {
			t.Fatalf("failure %d: the retry wait claimed the held alert: %+v", retry, events)
		}
	}
	f.run(t)
	job, _, events := f.reload(t)
	if job.State != string(workflow.JobFailed) || f.backend.provisionCalls != 4 || !hasEventKind(events, diskGuardContainedEventKind) {
		t.Fatalf("after the third retry: state=%s provision calls=%d events=%+v; want failed after 4 calls with the containment alert",
			job.State, f.backend.provisionCalls, events)
	}
}

// #3259: the grant covers only the generation it names. A review whose earlier
// cloud attempt has no grant is held, and its one alert names that reason.
func TestAnUngrantedSecondCloudAttemptIsHeldWithItsReason3259(t *testing.T) {
	f, _ := diskRoutedAnySandboxFixture(t, nil)
	containReviews(t, f)
	job, payload, _ := f.reload(t)
	payload.ClearExecBackendOverride()
	payload.PolicyRoutedReview, payload.DiskGuardRouted = false, false
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateJobPayload(f.ctx, job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ReserveExecBackendAttempt(f.ctx, db.ExecBackendAttemptReservation{
		ExecBackendAttemptKey: db.ExecBackendAttemptKey{JobID: job.ID, Attempt: 1, LifecycleGeneration: job.LifecycleGeneration},
		Provider:              config.RemoteExecProviderAnySandbox, DaemonFencingToken: "test-fence", BootID: "test-boot",
		TTLExpiresAt: time.Now().UTC().Add(time.Hour), CostReservedUSD: 1,
	}, db.ExecBackendCostCap{Configured: true, MaxReservedUSD: 25, PerAttemptUSD: 1}); err != nil {
		t.Fatal(err)
	}
	// Requeued without a grant for the generation it now has.
	for _, step := range [][2]workflow.JobState{{workflow.JobQueued, workflow.JobRunning}, {workflow.JobRunning, workflow.JobQueued}} {
		moved, err := f.store.TransitionJobStatePayloadWithEventAtGeneration(f.ctx, job.ID, string(step[0]), job.LifecycleGeneration,
			string(step[1]), string(encoded), db.JobEvent{JobID: job.ID, Kind: string(step[1]), Message: "test requeue"})
		if err != nil || !moved {
			t.Fatalf("move %s to %s: moved=%v err=%v", step[0], step[1], moved, err)
		}
	}
	if err := f.store.AddJobEvent(f.ctx, diskGuardRetryAttemptGrant(job.ID, job.LifecycleGeneration+2)); err != nil {
		t.Fatal(err)
	}
	job, _, _ = f.reload(t)
	if job.LifecycleGeneration != 1 {
		t.Fatalf("lifecycle generation = %d, want 1", job.LifecycleGeneration)
	}
	if got := diskGuardQueuedDispatch(f.ctx, f.worker, []db.Job{job}, nil); len(got) != 0 {
		t.Fatal("a review without a granted attempt was dispatched")
	}
	_, _, events := f.reload(t)
	held := eventsOfKind(events, diskGuardReviewHeldEventKind)
	if len(held) != 1 || !strings.Contains(held[0].Message, "already used its one cloud attempt") {
		t.Fatalf("held events = %+v; want one naming the used attempt", held)
	}
}

// #3135 review: a containment failure whose fenced transition loses (the row
// is no longer the running lifecycle the caller settles) alerts nobody: the
// review is not failed.
func TestAContainmentFailureThatLosesItsTransitionAlertsNobody3135(t *testing.T) {
	f, _ := diskRoutedAnySandboxFixture(t, nil)
	containReviews(t, f)
	// The row is queued, so the running -> failed transition matches nothing.
	if err := f.worker.finishAdmittedReviewJob(f.ctx, f.job, workflow.JobFailed, errors.New("resolve remote source worktree: exit status 128")); err != nil {
		t.Fatal(err)
	}
	job, _, events := f.reload(t)
	if job.State != string(workflow.JobQueued) || hasEventKind(events, diskGuardContainedEventKind) || hasEventKind(events, string(workflow.JobFailed)) {
		t.Fatalf("state=%s events=%+v; want still queued with no failure and no containment alert", job.State, events)
	}
}

// #3135 review: the E2B retry is authorised only once the AnySandbox
// sandbox is gone. A failed teardown, or a ledger still holding a billing
// attempt of the generation, keeps the ordinary undo and allocates nothing on
// E2B.
func TestADiskRoutedSetupFailureIsNotRetriedOnE2BWhileTheSandboxMayLive3135(t *testing.T) {
	t.Run("teardown fails", func(t *testing.T) {
		f, providers := diskRoutedAnySandboxFixture(t, lizardUploadFailure())
		leaky := &leakySandboxBackend{remoteReviewProbeBackend: f.backend}
		f.worker.ExecutionBackendFactory = func(_ execbackend.Backend, cfg config.RemoteExecConfig) (execbackend.ExecutionBackend, error) {
			*providers = append(*providers, cfg.Provider)
			return leaky, nil
		}
		f.run(t)
		// One DELETE: a failed one is left to the ledger reconciler.
		if leaky.destroyCalls != 1 {
			t.Fatalf("destroy calls = %d; want exactly one teardown", leaky.destroyCalls)
		}
		assertNotRetriedOnE2B(t, f)
	})
	t.Run("ledger holds the attempt", func(t *testing.T) {
		f, providers := diskRoutedAnySandboxFixture(t, lizardUploadFailure())
		// A ledger reserves the attempt at Provision; this one is never
		// settled, as when teardown left the sandbox's row held.
		held := &heldAttemptBackend{remoteReviewProbeBackend: f.backend, store: f.store}
		f.worker.ExecutionBackendFactory = func(_ execbackend.Backend, cfg config.RemoteExecConfig) (execbackend.ExecutionBackend, error) {
			*providers = append(*providers, cfg.Provider)
			return held, nil
		}
		f.run(t)
		if f.backend.provisionCalls != 1 {
			t.Fatalf("provision calls = %d; want 1", f.backend.provisionCalls)
		}
		assertNotRetriedOnE2B(t, f)
	})
}

// #3268 review: a sandbox whose destroy failed keeps its row through a capacity
// wait, which starts a new generation. It still holds back the E2B retry; an
// earlier create that named no sandbox does not.
func TestAnEarlierGenerationsLiveSandboxHoldsBackTheE2BRetry3264(t *testing.T) {
	for _, test := range []struct {
		name        string
		destroying  bool
		wantE2BNext bool
	}{
		{name: "known sandbox still being destroyed", destroying: true},
		{name: "create without a sandbox id", wantE2BNext: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, _ := diskRoutedAnySandboxFixture(t, lizardUploadFailure())
			key := db.ExecBackendAttemptKey{JobID: f.job.ID, Attempt: 1, LifecycleGeneration: f.job.LifecycleGeneration}
			if err := f.store.ReserveExecBackendAttempt(f.ctx, db.ExecBackendAttemptReservation{
				ExecBackendAttemptKey: key,
				Provider:              config.RemoteExecProviderAnySandbox, DaemonFencingToken: "test-fence", BootID: "test-boot",
				TTLExpiresAt: time.Now().UTC().Add(time.Hour), CostReservedUSD: 1,
			}, db.ExecBackendCostCap{Configured: true, MaxReservedUSD: 25, PerAttemptUSD: 1}); err != nil {
				t.Fatal(err)
			}
			if test.destroying {
				for step, mark := range []func() (bool, error){
					func() (bool, error) { return f.store.MarkExecBackendAttemptProvisioning(f.ctx, key) },
					func() (bool, error) { return f.store.MarkExecBackendAttemptRunning(f.ctx, key, "sbx-old") },
					func() (bool, error) { return f.store.MarkExecBackendAttemptCollecting(f.ctx, key) },
					func() (bool, error) { return f.store.MarkExecBackendAttemptDestroying(f.ctx, key) },
				} {
					if moved, err := mark(); err != nil || !moved {
						t.Fatalf("ledger step %d: moved=%v err=%v", step, moved, err)
					}
				}
			}
			for _, step := range [][2]workflow.JobState{{workflow.JobQueued, workflow.JobRunning}, {workflow.JobRunning, workflow.JobQueued}} {
				moved, err := f.store.TransitionJobStatePayloadWithEventAtGeneration(f.ctx, f.job.ID, string(step[0]), f.job.LifecycleGeneration,
					string(step[1]), f.job.Payload, db.JobEvent{JobID: f.job.ID, Kind: string(step[1]), Message: "test requeue"})
				if err != nil || !moved {
					t.Fatalf("move %s to %s: moved=%v err=%v", step[0], step[1], moved, err)
				}
			}
			if err := f.store.AddJobEvent(f.ctx, diskGuardRetryAttemptGrant(f.job.ID, f.job.LifecycleGeneration+1)); err != nil {
				t.Fatal(err)
			}
			f.job, _, _ = f.reload(t)
			f.run(t)
			if f.backend.provisionCalls != 1 {
				t.Fatalf("provision calls = %d; want the new generation's one attempt", f.backend.provisionCalls)
			}
			if !test.wantE2BNext {
				assertNotRetriedOnE2B(t, f)
				return
			}
			if _, payload, _ := f.reload(t); payload.ExecProviderFallback != config.RemoteExecProviderE2B {
				t.Fatalf("fallback = %q; want the E2B retry", payload.ExecProviderFallback)
			}
		})
	}
}

// heldAttemptBackend reserves its attempt in the cost ledger when it
// provisions, then fails setup and never settles the row.
type heldAttemptBackend struct {
	*remoteReviewProbeBackend
	store *db.Store
}

func (b *heldAttemptBackend) Provision(ctx context.Context, scope execbackend.JobScope) (*execbackend.Instance, error) {
	if err := b.store.ReserveExecBackendAttempt(ctx, db.ExecBackendAttemptReservation{
		ExecBackendAttemptKey: db.ExecBackendAttemptKey{JobID: scope.JobID, Attempt: scope.Attempt, LifecycleGeneration: scope.LifecycleGeneration},
		Provider:              config.RemoteExecProviderAnySandbox, DaemonFencingToken: "test-fence", BootID: "test-boot",
		TTLExpiresAt: time.Now().UTC().Add(time.Minute), CostReservedUSD: 1,
	}, db.ExecBackendCostCap{Configured: true, MaxReservedUSD: 25, PerAttemptUSD: 1}); err != nil {
		return nil, err
	}
	return b.remoteReviewProbeBackend.Provision(ctx, scope)
}

func assertNotRetriedOnE2B(t *testing.T, f *remoteReviewAdmissionFixture) {
	t.Helper()
	f.assertWaitingLocallyAgain(t)
	_, payload, events := f.reload(t)
	if payload.ExecProviderFallback != "" || hasEventKind(events, remoteReviewProviderFallbackEventKind) {
		t.Fatalf("fallback=%q events=%+v; want no E2B retry", payload.ExecProviderFallback, events)
	}
}

// leakySandboxBackend provisions a sandbox whose setup then fails, and whose
// teardown the provider refuses.
type leakySandboxBackend struct {
	*remoteReviewProbeBackend
	destroyCalls int
}

func (b *leakySandboxBackend) Provision(ctx context.Context, scope execbackend.JobScope) (*execbackend.Instance, error) {
	_, err := b.remoteReviewProbeBackend.Provision(ctx, scope)
	return &execbackend.Instance{ID: "sbx-leaky"}, err
}

func (b *leakySandboxBackend) Destroy(context.Context, *execbackend.Instance) error {
	b.destroyCalls++
	return errors.New("DELETE sandbox: context deadline exceeded")
}

// containReviews sets review containment: a threshold larger than the
// fixture's 500 GB filesystem.
func containReviews(t *testing.T, f *remoteReviewAdmissionFixture) {
	t.Helper()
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
