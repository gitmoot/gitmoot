package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// A full provider cap is a transient capacity condition, not a verdict on the
// review: a remote review that hits it WAITS instead of failing (#2316 for
// checks-routed reviews, sandboxd #30, and #2439 for every other admitted remote
// review, e.g. a repository whose reviews must not run on the host). Failing it
// posted a PR comment for a review that never ran and left the requester to
// re-dispatch by hand. The wait reuses the scheduler: the job goes
// back to queued with payload.blocker_retry_at set, which listPendingQueuedJobs
// already skips until it passes, and the next tick after that retries the
// reservation. Nothing polls in between.
const (
	remoteReviewCapWaitingEventKind  = "remote_review_cap_waiting"
	remoteReviewCapAdmittedEventKind = "remote_review_cap_admitted"
)

// remoteReviewCapWaitRetryInterval is how long a waiting review stays held
// before its next reservation attempt. It is a variable for tests.
var remoteReviewCapWaitRetryInterval = 30 * time.Second

// remoteReviewCapWaitLiveWindow is how long after its last cap refusal an
// idle waiter keeps its place in line (#3079). A waiter refused again renews
// it every retry interval, so four intervals tolerate a slow scheduler tick,
// while a waiter that stopped retrying (rerouted, cancelled, failed) drops out
// within about two minutes instead of holding later reviews back.
func remoteReviewCapWaitLiveWindow() time.Duration {
	return 4 * remoteReviewCapWaitRetryInterval
}

// remoteReviewCapWaitDefaultBound bounds the wait when the job has no
// resolved timeout.
const remoteReviewCapWaitDefaultBound = time.Hour

var remoteReviewCapWaitNow = func() time.Time { return time.Now().UTC() }

// waitForRemoteReviewCapacity is called when provisioning an admitted remote
// review failed. If the cause is a full provider cap (or, for sandboxd, no
// reported capacity or a create refused with 409), it returns the admitted
// (running) job to the queue held until the next retry and reports
// requeued=true. The wait is bounded by bound, measured from the
// first refusal: past it, expired carries the failure the caller records
// instead of cause. Any other cause, or a lost compare-and-set, returns
// neither, and the caller fails the job as before.
func (w jobWorker) waitForRemoteReviewCapacity(ctx context.Context, job db.Job, provider string, bound time.Duration, cause error) (requeued bool, expired error) {
	sandboxd := config.IsSandboxdProvider(provider)
	if !remoteReviewCapacityWaitCause(cause, sandboxd) {
		return false, nil
	}
	latest, err := w.Store.GetJob(ctx, job.ID)
	if err != nil || latest.LifecycleGeneration != job.LifecycleGeneration || latest.State != string(workflow.JobRunning) {
		return false, nil
	}
	payload, err := daemonJobPayload(latest)
	if err != nil {
		return false, nil
	}
	if bound <= 0 {
		bound = remoteReviewCapWaitDefaultBound
	}
	now := remoteReviewCapWaitNow()
	since := now
	if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(payload.RemoteCapWaitSince)); err == nil {
		since = parsed
	}
	waited := now.Sub(since)
	if waited >= bound {
		remoteCapWaiters.leaveAll(job.ID)
		return false, fmt.Errorf("remote review waited %s for %s capacity, its bound (the job timeout %s), and the provider cap is still full: %w",
			waited.Round(time.Second), provider, bound, cause)
	}
	retryAt := now.Add(remoteReviewCapWaitRetryInterval)
	if deadline := since.Add(bound); deadline.Before(retryAt) {
		retryAt = deadline
	}
	payload.RemoteCapWaitSince = since.Format(time.RFC3339Nano)
	payload.BlockerRetryAt = retryAt.Format(time.RFC3339Nano)
	encoded, err := json.Marshal(payload)
	if err != nil {
		return false, nil
	}
	// The marker grants the next lifecycle its cloud attempt in
	// remoteReviewRetryAdmission: a refused reservation allocated nothing.
	event := db.JobEvent{JobID: job.ID, Kind: remoteReviewCapWaitingEventKind, Message: fmt.Sprintf(
		"waiting for %s capacity: retry at %s, waited %s of at most %s; %s %v",
		provider, retryAt.Format(time.RFC3339), waited.Round(time.Second), bound, remoteReviewCapWaitPermit(job.LifecycleGeneration+1), cause)}
	moved, err := w.Store.TransitionJobStatePayloadWithEventAtGeneration(ctx, job.ID, string(workflow.JobRunning),
		job.LifecycleGeneration, string(workflow.JobQueued), string(encoded), event)
	if err != nil || !moved {
		return false, nil
	}
	// A review can wait for hours, refused every 30 seconds. When the previous
	// refusal permitted this try, that refusal and the rows of its try say
	// nothing the new ones do not. Leaving them costs only space, so a failure
	// is ignored.
	_ = w.Store.DropRepeatedWaitEvents(ctx, job.ID, remoteReviewCapWaitingEventKind, remoteReviewCapWaitPermit(job.LifecycleGeneration),
		string(workflow.JobRunning), effectiveRuntimeEventKind, runtimeOverrideEventKind)
	// Its place in line lives in this process only: it dates from the
	// review's first refusal on this provider here, and a restart starts the
	// line afresh, as before the queue existed (#3079 r4 cut the restore).
	// Sandboxd reservations do not consume cloud places, so their waits stay
	// out of the queue.
	if !sandboxd {
		// time.Now, not UTC(): the monotonic reading keeps a wall-clock step
		// from reviving a stale place (#3079 r6).
		remoteCapWaiters.wait(provider, job.ID, time.Now())
	} else {
		remoteCapWaiters.leaveAll(job.ID)
	}
	writeLine(w.Stdout, "job %s: %s capacity full, review queued until %s: %v", job.ID, provider, retryAt.Format(time.RFC3339), cause)
	return true, nil
}

// remoteReviewCapWaitPermit is the part of a waiting event that names the
// lifecycle it permits. The closing semicolon keeps 4 from matching 48.
func remoteReviewCapWaitPermit(generation int64) string {
	return fmt.Sprintf("permits lifecycle_generation=%d;", generation)
}

// remoteReviewCapacityWaitCause reports whether cause can clear by waiting. A
// cap refusal can, except "unconfigured", which never frees: waiting on it
// would only delay the operator's fix. On sandboxd a create refused with 409
// is its capacity answer (the report raced another client), and it allocated
// nothing; cloud E2B's 409 keeps its existing handling.
func remoteReviewCapacityWaitCause(cause error, sandboxd bool) bool {
	var refusal *db.ExecBackendCapRefusal
	if errors.As(cause, &refusal) {
		return refusal.Clause != "unconfigured"
	}
	var refused *e2b.RequestRefusedError
	return sandboxd && errors.As(cause, &refused) && refused.Operation == e2b.OperationCreate && refused.StatusCode == http.StatusConflict
}

// clearRemoteReviewCapWait ends a finished wait once the review provisioned:
// it removes the hold and the wait start, so a later retry of this job waits
// against a fresh bound, and records how long the review waited.
func (w jobWorker) clearRemoteReviewCapWait(ctx context.Context, job db.Job, provider string) {
	gen := job.LifecycleGeneration
	waited := ""
	updated, err := w.Store.ModifyJobPayload(ctx, job.ID, db.ModifyJobPayloadOptions{AtGeneration: &gen}, func(latest db.Job) (string, bool, error) {
		payload, err := workflow.DecodeJobPayload(latest)
		if err != nil || strings.TrimSpace(payload.RemoteCapWaitSince) == "" {
			return "", false, nil
		}
		waited = ""
		if since, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(payload.RemoteCapWaitSince)); err == nil {
			waited = " after waiting " + remoteReviewCapWaitNow().Sub(since).Round(time.Second).String()
		}
		payload.RemoteCapWaitSince = ""
		payload.BlockerRetryAt = ""
		encoded, err := json.Marshal(payload)
		if err != nil {
			return "", false, err
		}
		return string(encoded), true, nil
	})
	if err != nil || !updated {
		return
	}
	// Not AddJobEventAtGeneration: that one writes only on a failed or
	// cancelled job, and this review is running.
	_ = w.Store.AddJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: remoteReviewCapAdmittedEventKind,
		Message: fmt.Sprintf("%s capacity freed; review provisioned%s", provider, waited)})
}
