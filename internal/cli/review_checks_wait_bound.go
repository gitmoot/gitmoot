package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// A routed remote review whose head's checks are not green stays queued, holding
// no worker slot and no sandbox, and is admitted once they are (jarvis message
// 695108). Pending checks waited before; red checks now wait too, because a
// re-run of a flaky check turns the same head green: 5 of the 14 reviews that
// failed on red CI from 2026-12-11 to 12-18 later passed review at that head
// after a hand re-request. The wait is bounded by [review] checks_wait_max: a
// review still waiting past it fails as before. A new push ends the wait under
// the normal head rules (the stale-head gate), not this bound.

// Reasons a review waits for its checks, as review status shows them.
const (
	reviewChecksWaitPending    = "pending"
	reviewChecksWaitRed        = "red"
	reviewChecksWaitUnreadable = "unreadable"
)

// The disk guard's CI waits are their own event kinds: its other route undos
// are not CI waits and must not start or extend the bound. A decline ends the
// wait; a transient failure (diskGuardRouteTransientEventKind) leaves it be.
const (
	diskGuardChecksPendingEventKind = "disk_guard_checks_wait_pending"
	diskGuardChecksRedEventKind     = "disk_guard_checks_wait_red"
)

// reviewChecksWaitEventKinds maps every event a review records each time it
// waits for its checks to the reason it waited.
var reviewChecksWaitEventKinds = map[string]string{
	remoteReviewAvoidedEventPrefix + remoteReviewAvoidedCIPending:       reviewChecksWaitPending,
	remoteReviewAvoidedEventPrefix + remoteReviewAvoidedRedCI:           reviewChecksWaitRed,
	remoteReviewAvoidedEventPrefix + remoteReviewAvoidedForgeUnreadable: reviewChecksWaitUnreadable,
	diskGuardChecksPendingEventKind:                                     reviewChecksWaitPending,
	diskGuardChecksRedEventKind:                                         reviewChecksWaitRed,
}

// checksWait reports why a refusal is one a routed review waits out: CI that
// is pending, CI that is red by its own checks (not a GitHub read standing in
// for them), or, for a checks-routed review, checks GitHub could not report.
func (e *remoteReviewAdmissionRefusal) checksWait() (string, bool) {
	switch {
	case e.reason == remoteReviewAvoidedCIPending:
		return reviewChecksWaitPending, true
	case e.reason == remoteReviewAvoidedRedCI && e.forgeErr == nil:
		return reviewChecksWaitRed, true
	case e.reason == remoteReviewAvoidedForgeUnreadable:
		return reviewChecksWaitUnreadable, true
	}
	return "", false
}

// reviewChecksWaitWindow is a review's current wait for its checks: since its
// first wait event after it last started running, and the latest one's reason
// and detail.
type reviewChecksWaitWindow struct {
	since  time.Time
	reason string
	detail string
}

// reviewChecksWaitFromEvents reads the current wait from a job's events in id
// order. A running or terminal event ends a wait: a review requeued after it
// ran (a model or provider fallback) or retried after it failed starts a new
// one.
func reviewChecksWaitFromEvents(events []db.JobEvent) (reviewChecksWaitWindow, bool) {
	var window reviewChecksWaitWindow
	waiting := false
	// offRemote is a disk-guard review whose route was undone for another
	// reason (a decline, a transient failure) and not yet switched back:
	// the admission counter event recorded after such an undo is not a wait.
	offRemote := false
	for _, event := range events {
		switch workflow.JobState(event.Kind) {
		case workflow.JobRunning, workflow.JobFailed, workflow.JobSucceeded, workflow.JobCancelled, workflow.JobBlocked:
			waiting = false
			continue
		}
		switch event.Kind {
		case diskGuardRouteUndoneEventKind:
			waiting, offRemote = false, true
			continue
		case diskGuardRouteTransientEventKind:
			offRemote = true
			continue
		case diskGuardRoutedRemoteEventKind:
			offRemote = false
			continue
		}
		reason, ok := reviewChecksWaitEventKinds[event.Kind]
		if !ok || (offRemote && strings.HasPrefix(event.Kind, remoteReviewAvoidedEventPrefix)) {
			continue
		}
		if !waiting {
			at, err := time.ParseInLocation(time.DateTime, strings.TrimSpace(event.CreatedAt), time.UTC)
			if err != nil {
				continue
			}
			window.since, waiting = at, true
		}
		window.reason, window.detail = reason, event.Message
	}
	return window, waiting
}

// reviewChecksWaitMax is repo's checks_wait_max. Configuration that cannot be
// read keeps the default: the bound must hold whatever the file says.
func (w jobWorker) reviewChecksWaitMax(repo string) time.Duration {
	if paths, err := w.configPaths(); err == nil {
		if reviewConfig, err := config.LoadReviewConfig(paths); err == nil {
			return reviewConfig.For(strings.TrimSpace(repo)).ChecksWaitMax
		}
	}
	return config.DefaultReviewChecksWaitMax
}

// reviewChecksWaitUntil is when job's current wait for its checks ends: its
// first wait plus checks_wait_max, or now plus checks_wait_max for a review
// not waiting yet. An unreadable history starts the wait now, so a read error
// never fails a review.
func (w jobWorker) reviewChecksWaitUntil(ctx context.Context, job db.Job, repo string) (until time.Time, since time.Time, max time.Duration) {
	max = w.reviewChecksWaitMax(repo)
	since = time.Now().UTC()
	if events, err := w.Store.ListJobEvents(ctx, job.ID); err == nil {
		if window, ok := reviewChecksWaitFromEvents(events); ok {
			since = window.since
		}
	}
	return since.Add(max), since, max
}

// reviewChecksWaitExpiredError is the cause a routed review fails with once
// its checks stayed non-green past checks_wait_max. It wraps the refusal, so
// every caller that classifies by the refusal still can.
type reviewChecksWaitExpiredError struct {
	max   time.Duration
	since time.Time
	err   error
}

func (e *reviewChecksWaitExpiredError) Error() string {
	return fmt.Sprintf("the head's checks did not turn green within the %s [review] checks_wait_max (waiting since %s): %s",
		e.max, e.since.Format(time.RFC3339), e.err.Error())
}

func (e *reviewChecksWaitExpiredError) Unwrap() error { return e.err }

// diskGuardChecksWait decides whether a disk-guard-routed review refused for
// its checks waits: until is when its wait ends, zero when the refusal is not
// a checks wait or the wait expired, in which case cause comes back wrapped in
// a reviewChecksWaitExpiredError.
func (w jobWorker) diskGuardChecksWait(ctx context.Context, job db.Job, cause error) (until time.Time, reason string, failWith error) {
	var refusal *remoteReviewAdmissionRefusal
	if !errors.As(cause, &refusal) {
		return time.Time{}, "", cause
	}
	reason, ok := refusal.checksWait()
	if !ok || reason == reviewChecksWaitUnreadable {
		return time.Time{}, "", cause
	}
	payload, err := daemonJobPayload(job)
	if err != nil || !payload.DiskGuardRouted {
		return time.Time{}, "", cause
	}
	until, since, max := w.reviewChecksWaitUntil(ctx, job, payload.Repo)
	if !time.Now().Before(until) {
		return time.Time{}, "", &reviewChecksWaitExpiredError{max: max, since: since, err: cause}
	}
	return until, reason, cause
}

// reviewChecksWaitRetryAt is the next read of a waiting review's checks: the
// usual retry interval, but never past the end of its wait.
func reviewChecksWaitRetryAt(now, until time.Time) time.Time {
	retryAt := now.Add(diskGuardCIPendingRetryInterval)
	if !until.IsZero() && until.Before(retryAt) {
		return until
	}
	return retryAt
}

// reviewStatusChecksWait is a queued review's wait for its checks in review
// status, so a seat sees it parked rather than re-requesting by hand.
type reviewStatusChecksWait struct {
	Reason      string `json:"reason"`
	Since       string `json:"since"`
	Until       string `json:"until"`
	MinutesLeft int    `json:"minutes_left"`
	Detail      string `json:"detail,omitempty"`
}

func newReviewStatusChecksWait(window reviewChecksWaitWindow, max time.Duration, now time.Time) *reviewStatusChecksWait {
	until := window.since.Add(max)
	left := 0
	if remaining := until.Sub(now); remaining > 0 {
		left = int((remaining + time.Minute - 1) / time.Minute)
	}
	return &reviewStatusChecksWait{
		Reason:      window.reason,
		Since:       window.since.Format(time.RFC3339),
		Until:       until.Format(time.RFC3339),
		MinutesLeft: left,
		Detail:      window.detail,
	}
}
