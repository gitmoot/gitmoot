package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// diskGuardContainedEventKind claims the one alert to the requester of a
// disk-guard-routed review that failed rather than waiting for local disk that
// can never run it (#3135).
const diskGuardContainedEventKind = "disk_guard_route_contained"

// requeueDiskGuardReviewOnE2B is the pre-run counterpart of
// requeueRemoteReviewOnE2B (#3135): a review the disk guard moved to
// AnySandbox, admitted, whose sandbox setup the provider failed before the
// reviewer started, is requeued once as a new lifecycle generation pinned to
// E2B instead of being undone to wait for local disk. Nothing of the review
// ran, so the retry repeats no work; the fallback is recorded, so a second
// failure, on E2B, takes the ordinary undo.
//
// The admitted pre-delivery path calls it before it settles the failure, so a
// requeue publishes no result for this lifecycle. teardown destroys the failed
// sandbox first: the retry is authorised only once teardown succeeded and the
// cost ledger holds no billing attempt of this generation and no known sandbox
// of an earlier one (a failed destroy can outlive its generation through a
// capacity wait, #3264), so E2B capacity is never allocated while an
// AnySandbox sandbox may still be live. An earlier create that got no response
// names no sandbox and does not hold the review (#3249). It reports whether it
// requeued the job.
func (w jobWorker) requeueDiskGuardReviewOnE2B(ctx context.Context, job db.Job, cause error, teardown func() error) (bool, error) {
	// The stored row, not the caller's snapshot: pre-delivery steps persist
	// fields the requeued payload must keep.
	latest, err := w.Store.GetJob(ctx, job.ID)
	if err != nil {
		return false, err
	}
	if latest.State != string(workflow.JobRunning) || latest.LifecycleGeneration != job.LifecycleGeneration {
		return false, nil
	}
	job = latest
	payload, err := daemonJobPayload(job)
	if err != nil {
		return false, err
	}
	if !payload.DiskGuardRouted || payload.ExecProviderFallback != "" ||
		strings.TrimSpace(payload.ExecProvider) != config.RemoteExecProviderAnySandbox {
		return false, nil
	}
	if backend, _ := payload.ExecBackendOverride(); strings.TrimSpace(backend) != string(execbackend.Remote) {
		return false, nil
	}
	reason, ok := remoteProviderFailedBeforeRun(cause)
	if !ok || teardown() != nil {
		return false, nil
	}
	attempts, err := w.Store.ListExecBackendAttemptsForJob(ctx, job.ID)
	if err != nil {
		return false, err
	}
	for _, attempt := range attempts {
		if (attempt.LifecycleGeneration == job.LifecycleGeneration || attempt.SandboxID != nil) &&
			slices.Contains(db.ExecBackendBillingStates, attempt.State) {
			return false, nil
		}
	}
	// The prompt was never delivered: the retry is a plain first run.
	return w.requeueOnE2B(ctx, job, payload, reason, cause.Error(), true)
}

// remoteProviderFailedBeforeRun reports the provider's classification when a
// remote sandbox's data plane, not the review, failed setup (#3135): a process
// stream the envd client typed as lost (e2b.ProviderLostError), or an envd
// request (an upload, a Start) the provider answered with a 5xx. A local
// error, a 4xx, the caller's cancellation or deadline, and a sandbox that
// outlived its fixed lifetime never match.
func remoteProviderFailedBeforeRun(cause error) (string, bool) {
	if cause == nil || errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return "", false
	}
	var lifetime *execbackend.SandboxLifetimeExceededError
	if errors.As(cause, &lifetime) {
		return "", false
	}
	var lost *e2b.ProviderLostError
	if errors.As(cause, &lost) {
		return lost.Reason, true
	}
	var status *e2b.HTTPStatusError
	if errors.As(cause, &status) && status.Envd() && status.StatusCode >= 500 {
		return fmt.Sprintf("%s_http_%d", status.Operation, status.StatusCode), true
	}
	return "", false
}

// diskGuardContainedError is the cause a disk-guard-routed review fails with
// when undoing its route would leave it waiting for local disk that can never
// run it (#3135). The reason rides in the failure's own fenced event, and the
// requester is alerted only after that transition commits.
type diskGuardContainedError struct {
	reason string
	err    error
}

func (e *diskGuardContainedError) Error() string {
	return "the review fails instead of waiting: " + e.reason + ": " + e.err.Error()
}

func (e *diskGuardContainedError) Unwrap() error { return e.err }

// diskGuardContainedCause returns cause wrapped in a diskGuardContainedError
// when undone, the payload undoing the route would store, declines the review
// to local disk while the configured review threshold exceeds the size of the
// filesystem it measures: free space can never reach it, so the review would
// wait forever (review containment sets remote_reviews_below_bytes = 1e18).
// A review whose head was replaced fails with that plain cause. Otherwise it
// returns nil.
func (w jobWorker) diskGuardContainedCause(undone workflow.JobPayload, cause error) error {
	if !undone.DiskGuardRouteDeclined {
		return nil
	}
	paths, err := diskGuardPaths(w)
	if err != nil {
		return nil
	}
	evaluation := evaluateConfiguredDiskGuard(paths)
	if !evaluation.Policy.Enabled || evaluation.Err != nil || !evaluation.Policy.RemoteReviews ||
		evaluation.Usage.TotalBytes == 0 || evaluation.Policy.RemoteReviewsBelowBytes <= evaluation.Usage.TotalBytes {
		return nil
	}
	// Nothing about this host stops a review whose head was replaced: it is
	// over, and naming the disk would mislead.
	var refusal *remoteReviewAdmissionRefusal
	if errors.As(cause, &refusal) && refusal.reason == remoteReviewAvoidedStale && refusal.forgeErr == nil {
		return cause
	}
	return &diskGuardContainedError{
		reason: fmt.Sprintf("local disk can never run it, because [disk_guard] remote_reviews_below_bytes=%d exceeds the %d-byte filesystem at %s",
			evaluation.Policy.RemoteReviewsBelowBytes, evaluation.Usage.TotalBytes, evaluation.Path),
		err: cause,
	}
}

// alertDiskGuardContained tells the requester, once, why a review whose
// failure has committed with a diskGuardContainedError failed.
func (w jobWorker) alertDiskGuardContained(ctx context.Context, jobID string, cause error) {
	var contained *diskGuardContainedError
	if !errors.As(cause, &contained) {
		return
	}
	job, err := w.Store.GetJob(ctx, jobID)
	if err != nil {
		return
	}
	payload, err := daemonJobPayload(job)
	if err != nil {
		return
	}
	diskGuardAlert(ctx, w, job, payload, diskGuardContainedEventKind,
		fmt.Sprintf("The remote run of this review did not start, and it fails instead of waiting because %s. Cause: %s", contained.reason, contained.err.Error()))
}
