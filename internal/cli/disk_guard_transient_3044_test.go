package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/github"
)

// #3044: a disk-routed review whose remote run did not start because the
// forge failed transiently retries the remote route a bounded number of times
// with growing waits, instead of being declined at once (which fails it under
// containment, or parks it forever without). A deterministic failure, and the
// failure after the last retry, still decline.
func TestADiskRoutedReviewRetriesATransientForgeFailureABoundedNumberOfTimes(t *testing.T) {
	job := db.Job{ID: "review-3044", Type: "review",
		Payload: `{"repo":"owner/repo","pull_request":7,"head_sha":"` + strings.Repeat("a", 40) + `","disk_guard_routed":true,"exec_backend":"remote"}`}
	transient := fmt.Errorf("prepare E2B review source: read remote source subject: %w", github.TransientError{Err: errors.New("gh: HTTP 503")})

	for retry := 1; retry <= diskGuardTransientRetryLimit; retry++ {
		before := time.Now().UTC()
		payload, encoded, _, waitFor, ok := diskGuardUndoneRoute(job, transient)
		if !ok {
			t.Fatalf("retry %d: route not undone", retry)
		}
		if payload.DiskGuardRouteDeclined {
			t.Fatalf("retry %d: a transient forge failure declined the review: %s", retry, waitFor)
		}
		if payload.DiskGuardTransientRetries != retry {
			t.Fatalf("retry %d: counted %d retries", retry, payload.DiskGuardTransientRetries)
		}
		retryAt, err := time.Parse(time.RFC3339Nano, payload.BlockerRetryAt)
		if err != nil {
			t.Fatalf("retry %d: retry time %q: %v", retry, payload.BlockerRetryAt, err)
		}
		if wait := diskGuardCIPendingRetryInterval << (retry - 1); retryAt.Before(before.Add(wait)) {
			t.Fatalf("retry %d: retries at %s, want at least %s after %s", retry, retryAt, wait, before)
		}
		if !strings.Contains(waitFor, fmt.Sprintf("retry %d of %d", retry, diskGuardTransientRetryLimit)) {
			t.Fatalf("retry %d: waitFor %q does not name the retry", retry, waitFor)
		}
		// The next attempt runs the review routed remote again.
		job.Payload = strings.Replace(encoded, `"disk_guard_transient_retries"`, `"disk_guard_routed":true,"disk_guard_transient_retries"`, 1)
	}
	if payload, _, _, _, _ := diskGuardUndoneRoute(job, transient); !payload.DiskGuardRouteDeclined {
		t.Fatalf("the failure after the last retry did not decline the review (retries %d)", payload.DiskGuardTransientRetries)
	}

	fresh := db.Job{ID: "review-3044b", Type: "review", Payload: `{"repo":"owner/repo","pull_request":7,"disk_guard_routed":true}`}
	for name, cause := range map[string]error{
		"rate limited":     &github.SecondaryRateLimitError{Err: errors.New("gh: HTTP 403")},
		"typed transient":  github.TransientError{Err: errors.New("dial tcp: connection reset by peer")},
		"forge unreadable": newRemoteReviewRefusal(remoteReviewAvoidedForgeUnreadable, "could not read the pull request"),
	} {
		if payload, _, _, _, _ := diskGuardUndoneRoute(fresh, cause); payload.DiskGuardRouteDeclined || payload.DiskGuardTransientRetries != 1 {
			t.Fatalf("%s: declined %v, retries %d; want one retry", name, payload.DiskGuardRouteDeclined, payload.DiskGuardTransientRetries)
		}
	}
	for name, cause := range map[string]error{
		"untyped 503":  errors.New("upload refused: HTTP 503 service unavailable"),
		"provider 502": &e2b.HTTPStatusError{StatusCode: 502, Operation: e2b.OperationEnvdUpload, Err: errors.New("envd upload returned HTTP 502")},
		"not found":    errors.New("gh: Not Found (HTTP 404)"),
		"red CI":       newRemoteReviewRefusal(remoteReviewAvoidedRedCI, `"build" is fail`),
	} {
		if payload, _, _, _, _ := diskGuardUndoneRoute(fresh, cause); !payload.DiskGuardRouteDeclined || payload.DiskGuardTransientRetries != 0 || payload.BlockerRetryAt != "" {
			t.Fatalf("%s: a deterministic failure was retried (declined %v, retries %d, retry at %q)", name, payload.DiskGuardRouteDeclined, payload.DiskGuardTransientRetries, payload.BlockerRetryAt)
		}
	}
}
