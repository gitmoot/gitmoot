package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// diskGuardContainedEventKind records a disk-guard-routed review that failed
// before its remote run started and was failed instead of waiting locally,
// because local disk can never qualify (#3135).
const diskGuardContainedEventKind = "disk_guard_route_contained"

// requeueDiskGuardReviewOnE2B is the pre-run counterpart of
// requeueRemoteReviewOnE2B (#3135): a review the disk guard moved to
// AnySandbox, admitted (running), whose sandbox setup the provider failed
// before the reviewer started, is requeued once as a new lifecycle generation
// pinned to E2B instead of being undone to wait for local disk. Nothing of the
// review ran, so the retry repeats no work; the fallback is recorded, so a
// second failure, on E2B, takes the ordinary undo. It reports whether it
// requeued the job.
func (w jobWorker) requeueDiskGuardReviewOnE2B(ctx context.Context, job db.Job, cause error) bool {
	payload, err := daemonJobPayload(job)
	if err != nil || !payload.DiskGuardRouted || strings.TrimSpace(payload.ExecProvider) != config.RemoteExecProviderAnySandbox {
		return false
	}
	if backend, _ := payload.ExecBackendOverride(); strings.TrimSpace(backend) != string(execbackend.Remote) {
		return false
	}
	reason, ok := remoteProviderFailedBeforeRun(cause)
	if !ok {
		return false
	}
	lost := pinProviderFallback(&payload)
	// The prompt was never delivered: the retry is a plain first run.
	payload.BlockerPreDelivery = true
	encoded, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	message := providerFallbackMessage(job, lost, reason, cause.Error())
	moved, err := w.Store.TransitionJobStatePayloadWithEventAtGeneration(ctx, job.ID, string(workflow.JobRunning),
		job.LifecycleGeneration, string(workflow.JobQueued), string(encoded),
		db.JobEvent{JobID: job.ID, Kind: remoteReviewProviderFallbackEventKind, Message: message})
	if err != nil || !moved {
		return false
	}
	writeLine(w.Stdout, "job %s: %s", job.ID, message)
	emitDaemonTerminalEvent(ctx, w.eventSink(), w.Store, job.ID, daemonTerminalDeferred, string(workflow.JobQueued), message)
	return true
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

// diskGuardLocalReviewsNeverQualify reports whether the configured review
// threshold exceeds the size of the filesystem it measures, so free space can
// never reach it and a review left waiting for local disk would wait forever
// (#3135: review containment sets remote_reviews_below_bytes = 1e18). It also
// returns the reason, for the failure the review gets instead.
func (w jobWorker) diskGuardLocalReviewsNeverQualify() (string, bool) {
	paths, err := diskGuardPaths(w)
	if err != nil {
		return "", false
	}
	evaluation := evaluateConfiguredDiskGuard(paths)
	if !evaluation.Policy.Enabled || evaluation.Err != nil || !evaluation.Policy.RemoteReviews ||
		evaluation.Usage.TotalBytes == 0 || evaluation.Policy.RemoteReviewsBelowBytes <= evaluation.Usage.TotalBytes {
		return "", false
	}
	return fmt.Sprintf("local disk can never run it: [disk_guard] remote_reviews_below_bytes=%d exceeds the %d-byte filesystem at %s",
		evaluation.Policy.RemoteReviewsBelowBytes, evaluation.Usage.TotalBytes, evaluation.Path), true
}

// recordDiskGuardContained records why a disk-guard-routed review is failed
// rather than left waiting for local disk, and alerts its requester once.
func (w jobWorker) recordDiskGuardContained(ctx context.Context, job db.Job, reason string, cause error) {
	payload, err := daemonJobPayload(job)
	if err != nil {
		return
	}
	diskGuardAlert(ctx, w, job, payload, diskGuardContainedEventKind,
		fmt.Sprintf("The remote run of this review did not start, and it fails instead of waiting because %s. Cause: %s", reason, cause.Error()))
}
