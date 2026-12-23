//go:build e2e

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #3044: a disk-routed review whose remote run did not start because the
// forge failed transiently retries the remote route after 2, 4 and 8 minutes
// instead of being declined at once (which fails it under containment, or
// parks it forever without). The failure after the third retry declines.
func TestADiskRoutedReviewRetriesATransientForgeFailureABoundedNumberOfTimes3044(t *testing.T) {
	routed := func(retries int) db.Job {
		encoded, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", PullRequest: 7, HeadSHA: strings.Repeat("a", 40),
			DiskGuardRouted: true, DiskGuardTransientRetries: retries})
		if err != nil {
			t.Fatal(err)
		}
		return db.Job{ID: "review-3044", Type: "review", Payload: string(encoded)}
	}
	transient := fmt.Errorf("prepare E2B review source: read remote source subject: %w", github.TransientError{Err: errors.New("gh: HTTP 503")})

	retries := 0
	for i, wait := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute} {
		before := time.Now().UTC()
		payload, _, _, waitFor, ok := diskGuardUndoneRoute(routed(retries), transient, time.Time{}, "")
		if !ok || payload.DiskGuardRouteDeclined {
			t.Fatalf("retry %d: undone %v, declined %v: %s", i+1, ok, payload.DiskGuardRouteDeclined, waitFor)
		}
		if payload.DiskGuardTransientRetries != i+1 {
			t.Fatalf("retry %d: counted %d retries", i+1, payload.DiskGuardTransientRetries)
		}
		retryAt, err := time.Parse(time.RFC3339Nano, payload.BlockerRetryAt)
		if err != nil {
			t.Fatalf("retry %d: retry time %q: %v", i+1, payload.BlockerRetryAt, err)
		}
		if retryAt.Before(before.Add(wait)) || retryAt.After(time.Now().UTC().Add(wait)) {
			t.Fatalf("retry %d: retries at %s, want %s after %s", i+1, retryAt, wait, before)
		}
		if !strings.Contains(waitFor, fmt.Sprintf("retry %d of 3", i+1)) {
			t.Fatalf("retry %d: waitFor %q does not name the retry", i+1, waitFor)
		}
		retries = payload.DiskGuardTransientRetries
	}
	if payload, _, _, _, _ := diskGuardUndoneRoute(routed(retries), transient, time.Time{}, ""); !payload.DiskGuardRouteDeclined {
		t.Fatalf("the failure after the last retry did not decline the review (retries %d)", payload.DiskGuardTransientRetries)
	}

	for name, cause := range map[string]error{
		"primary rate limit":   &github.RateLimitError{},
		"secondary rate limit": &github.SecondaryRateLimitError{Err: errors.New("gh: HTTP 403")},
		"refusal over outage": &remoteReviewAdmissionRefusal{reason: remoteReviewAvoidedStale, message: "re-read pull request head",
			forgeErr: github.TransientError{Err: errors.New("dial tcp: connection reset by peer")}},
		// The GitHub client leaves a rate limit untyped when it cannot probe
		// the reset; on a known GitHub read its signature still counts.
		"refusal over reset-less rate limit": &remoteReviewAdmissionRefusal{reason: remoteReviewAvoidedStale, message: "re-read pull request head",
			forgeErr: errors.New(resetlessRateLimit)},
		"source read rate limited": fmt.Errorf("prepare E2B review source: read remote source subject: %w", forgeReadError{err: errors.New(resetlessRateLimit)}),
	} {
		if payload, _, _, _, _ := diskGuardUndoneRoute(routed(0), cause, time.Time{}, ""); payload.DiskGuardRouteDeclined || payload.DiskGuardTransientRetries != 1 {
			t.Fatalf("%s: declined %v, retries %d; want one retry", name, payload.DiskGuardRouteDeclined, payload.DiskGuardTransientRetries)
		}
	}
	for name, cause := range map[string]error{
		"untyped 503":  errors.New("upload refused: HTTP 503 service unavailable"),
		"provider 429": &e2b.HTTPStatusError{StatusCode: 429, Operation: e2b.OperationEnvdUpload, Err: errors.New("envd upload returned HTTP 429: rate limit exceeded")},
		"provider 502": &e2b.HTTPStatusError{StatusCode: 502, Operation: e2b.OperationEnvdUpload, Err: errors.New("envd upload returned HTTP 502")},
		"not found":    errors.New("gh: Not Found (HTTP 404)"),
		"red CI":       newRemoteReviewRefusal(remoteReviewAvoidedRedCI, `"build" is fail`),
		"refusal over 4xx": &remoteReviewAdmissionRefusal{reason: remoteReviewAvoidedStale, message: "re-read pull request head",
			forgeErr: errors.New("gh: Not Found (HTTP 404)")},
	} {
		if payload, _, _, _, _ := diskGuardUndoneRoute(routed(0), cause, time.Time{}, ""); !payload.DiskGuardRouteDeclined || payload.DiskGuardTransientRetries != 0 || payload.BlockerRetryAt != "" {
			t.Fatalf("%s: a deterministic failure was retried (declined %v, retries %d, retry at %q)", name, payload.DiskGuardRouteDeclined, payload.DiskGuardTransientRetries, payload.BlockerRetryAt)
		}
	}
}

// #3044 through the worker: a disk-routed review whose admission could not
// read the pull request or its checks during a GitHub outage waits for a
// remote retry, posts no result comment for the attempt, and is not failed
// under review containment. A review the #3135 fallback pinned to E2B keeps
// declining, so its one-lifecycle E2B grant is never abandoned for a retry.
func TestADiskRoutedReviewWaitsForARetryWhenAdmissionHitsAForgeOutage3044(t *testing.T) {
	outage := github.TransientError{Err: errors.New("gh: HTTP 503: service unavailable")}
	for name, setup := range map[string]func(*remoteReviewAdmissionFixture){
		"pull request read":              func(f *remoteReviewAdmissionFixture) { f.github.pullErr = outage },
		"checks read":                    func(f *remoteReviewAdmissionFixture) { f.github.checksErr = outage },
		"pull request read rate limited": func(f *remoteReviewAdmissionFixture) { f.github.pullErr = errors.New(resetlessRateLimit) },
		// After admission claimed the run: the source preparation's own
		// pull request read fails, and the worker reaches its result comment.
		"sandbox setup": func(f *remoteReviewAdmissionFixture) {
			f.backend.provisionErr = fmt.Errorf("prepare E2B review source: read remote source subject: %w", forgeReadError{err: outage})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := diskRoutedAdmissionFixture(t)
			containReviews(t, f)
			setup(f)
			f.run(t)
			job, payload, events := f.reload(t)
			if job.State != string(workflow.JobQueued) || payload.DiskGuardRouteDeclined || payload.DiskGuardTransientRetries != 1 || payload.BlockerRetryAt == "" {
				t.Fatalf("state=%s declined=%v retries=%d retry_at=%q; want queued with retry 1 scheduled",
					job.State, payload.DiskGuardRouteDeclined, payload.DiskGuardTransientRetries, payload.BlockerRetryAt)
			}
			if hasEventKind(events, diskGuardContainedEventKind) || hasEventKind(events, string(workflow.JobFailed)) {
				t.Fatalf("events=%+v; a transient outage failed the review under containment", events)
			}
			if f.commentCalls != 0 || hasEventKind(events, "comment_posted") {
				t.Fatalf("posted a result comment (%d calls) for a review that only waits for a retry", f.commentCalls)
			}
		})
	}

	t.Run("pinned to E2B", func(t *testing.T) {
		f := diskRoutedAdmissionFixture(t)
		payload, err := daemonJobPayload(f.job)
		if err != nil {
			t.Fatal(err)
		}
		payload.ExecProviderFallback = config.RemoteExecProviderE2B
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
			t.Fatal(err)
		}
		f.job.Payload = string(encoded)
		f.github.pullErr = outage
		f.run(t)
		if _, after, _ := f.reload(t); !after.DiskGuardRouteDeclined || after.DiskGuardTransientRetries != 0 {
			t.Fatalf("declined=%v retries=%d; an E2B-pinned review must decline as before #3044", after.DiskGuardRouteDeclined, after.DiskGuardTransientRetries)
		}
	})
}

// #3269: an outage between two reads of pending checks does not start the
// review's bounded wait for them again.
func TestAForgeOutageKeepsTheChecksWaitOfADiskRoutedReview3269(t *testing.T) {
	f := diskRoutedAdmissionFixture(t)
	containReviews(t, f)
	pending := []github.PullRequestCheck{{Name: "build", Bucket: "pending"}}
	for step, checksErr := range []error{nil, github.TransientError{Err: errors.New("gh: HTTP 503")}, nil} {
		f.github.checks, f.github.checksErr = pending, checksErr
		f.run(t)
		job, payload, events := f.reload(t)
		if job.State != string(workflow.JobQueued) || payload.BlockerRetryAt == "" {
			t.Fatalf("step %d: state=%s retry_at=%q events=%+v; want queued with a retry", step, job.State, payload.BlockerRetryAt, events)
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
		if step < 2 && len(diskGuardRemoteReviews(f.ctx, f.worker, []db.Job{job}, "low disk", nil)) != 1 {
			t.Fatalf("step %d: the expired hold was not switched remote again", step)
		}
		if f.job, err = f.store.GetJob(f.ctx, job.ID); err != nil {
			t.Fatal(err)
		}
	}
	_, _, events := f.reload(t)
	// One minute per event, so the start of the wait names the event it is.
	base, first := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC), time.Time{}
	for i := range events {
		at := base.Add(time.Duration(i) * time.Minute)
		events[i].CreatedAt = at.Format(time.DateTime)
		if first.IsZero() && events[i].Kind == diskGuardChecksPendingEventKind {
			first = at
		}
	}
	window, waiting := reviewChecksWaitFromEvents(events)
	if !waiting || first.IsZero() || !window.since.Equal(first) || window.reason != reviewChecksWaitPending {
		t.Fatalf("wait %+v (waiting %v), want pending since %s; events %+v", window, waiting, first, events)
	}
}

// resetlessRateLimit is gh's primary rate-limit failure, which the GitHub
// client returns untyped when its reset probe finds no window.
const resetlessRateLimit = "gh: API rate limit exceeded for user ID 1. (HTTP 403)"

// #3044 end to end: each expired hold is switched remote again by the real
// disk-guard scan, the retry count survives the reroute, and the failure
// after the third retry settles the review under containment.
func TestADiskRoutedReviewRetriesAnOutageThreeTimesThenFailsUnderContainment3044(t *testing.T) {
	f := diskRoutedAdmissionFixture(t)
	containReviews(t, f)
	f.github.pullErr = github.TransientError{Err: errors.New("gh: HTTP 503: service unavailable")}
	for retry := 1; retry <= 3; retry++ {
		f.run(t)
		job, payload, events := f.reload(t)
		if job.State != string(workflow.JobQueued) || payload.DiskGuardTransientRetries != retry || payload.DiskGuardRouteDeclined {
			t.Fatalf("attempt %d: state=%s retries=%d declined=%v events=%+v; want queued with retry %d",
				retry, job.State, payload.DiskGuardTransientRetries, payload.DiskGuardRouteDeclined, events, retry)
		}
		if routed := diskGuardRemoteReviews(f.ctx, f.worker, []db.Job{job}, "low disk", nil); len(routed) != 0 {
			t.Fatalf("attempt %d: switched again inside its hold", retry)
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
		routed := diskGuardRemoteReviews(f.ctx, f.worker, []db.Job{job}, "low disk", nil)
		if len(routed) != 1 {
			t.Fatalf("attempt %d: the expired hold was not switched remote again", retry)
		}
		if rerouted, err := daemonJobPayload(routed[0]); err != nil || !rerouted.DiskGuardRouted || rerouted.DiskGuardTransientRetries != retry {
			t.Fatalf("attempt %d: rerouted payload routed=%v retries=%d (%v); want the count kept", retry, rerouted.DiskGuardRouted, rerouted.DiskGuardTransientRetries, err)
		}
		if f.job, err = f.store.GetJob(f.ctx, job.ID); err != nil {
			t.Fatal(err)
		}
	}
	f.run(t)
	job, _, events := f.reload(t)
	if job.State != string(workflow.JobFailed) || !hasEventKind(events, diskGuardContainedEventKind) {
		t.Fatalf("after the third retry: state=%s events=%+v; want failed with the containment alert", job.State, events)
	}
}
