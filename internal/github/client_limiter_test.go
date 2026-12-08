package github

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

// A gh call that ULTIMATELY fails with a secondary rate limit must engage the
// shared limiter's process-wide backoff so subsequent calls pause (#683).
func TestRunSecondaryFailureEngagesBackoff(t *testing.T) {
	clock := newFakeClock()
	limiter := NewRateLimiter(RateLimiterConfig{
		BackoffEnabled: true,
		BaseBackoff:    60 * time.Second,
		MaxBackoff:     5 * time.Minute,
		Now:            clock.Now,
		Sleep:          clock.Sleep,
	})
	// Both attempts return the secondary limit + Retry-After, so the call exhausts
	// its retries and finally fails secondary.
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stderr: "HTTP 403: secondary rate limit\nRetry-After: 30"},
			{Stderr: "HTTP 403: secondary rate limit\nRetry-After: 30"},
		},
		errs: []error{errors.New("exit 1"), errors.New("exit 1")},
	}
	client := GhClient{
		Runner:     runner,
		Limiter:    limiter,
		MaxRetries: 1,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	}
	_, err := client.GetCombinedStatus(context.Background(), Repository{Owner: "o", Name: "r"}, "sha")
	if err == nil {
		t.Fatalf("expected error on persistent secondary limit")
	}
	state := limiter.Snapshot()
	if !state.InBackoff {
		t.Fatalf("expected limiter in backoff after final secondary failure")
	}
	if state.BackoffRemaining != 30*time.Second {
		t.Fatalf("BackoffRemaining = %s, want 30s (Retry-After honored)", state.BackoffRemaining)
	}
	if state.SecondaryHits != 1 {
		t.Fatalf("SecondaryHits = %d, want 1 (one final failure, not one per attempt)", state.SecondaryHits)
	}
}

// The error a call returns after the limiter backed off on an abuse-detection
// refusal (403, no Retry-After, no "rate limit" wording) must read as a rate
// limit to IsRateLimit too, so a caller that stops on rate limits does not fan
// out into further requests the limiter would only hold up (#2819).
func TestRunAbuseDetectionFailureIsRateLimit(t *testing.T) {
	clock := newFakeClock()
	limiter := NewRateLimiter(RateLimiterConfig{
		BackoffEnabled: true,
		BaseBackoff:    60 * time.Second,
		MaxBackoff:     5 * time.Minute,
		Now:            clock.Now,
		Sleep:          clock.Sleep,
	})
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stderr: "gh: You have triggered an abuse detection mechanism. Please wait a few minutes before you try again. (HTTP 403)"},
		},
		errs: []error{errors.New("exit status 1")},
	}
	client := GhClient{
		Runner:     runner,
		Limiter:    limiter,
		MaxRetries: 1,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	}
	_, err := client.GetCombinedStatus(context.Background(), Repository{Owner: "o", Name: "r"}, "sha")
	if err == nil {
		t.Fatal("expected error on abuse-detection refusal")
	}
	if !limiter.Snapshot().InBackoff {
		t.Fatal("limiter not in backoff: the client did not classify the refusal as a secondary limit")
	}
	if !IsRateLimit(err) {
		t.Fatalf("IsRateLimit(%q) = false, want true: the limiter backed off on it", err)
	}
}

// An abuse refusal whose retry then fails differently (a 502) still leaves the
// process-wide backoff active, so the returned error must still read as a rate
// limit; otherwise a caller falls back to more requests that only queue behind
// the pause (#2819).
func TestRunSecondaryThenOtherFailureIsRateLimit(t *testing.T) {
	clock := newFakeClock()
	limiter := NewRateLimiter(RateLimiterConfig{
		BackoffEnabled: true,
		BaseBackoff:    60 * time.Second,
		MaxBackoff:     5 * time.Minute,
		Now:            clock.Now,
		Sleep:          clock.Sleep,
	})
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stderr: "gh: You have exceeded a secondary rate limit. Please wait a few minutes before you try again. (HTTP 403)"},
			{Stderr: "gh: HTTP 502: Bad Gateway"},
		},
		errs: []error{errors.New("exit status 1"), errors.New("exit status 1")},
	}
	client := GhClient{
		Runner:     runner,
		Limiter:    limiter,
		MaxRetries: 1,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	}
	_, err := client.GetCombinedStatus(context.Background(), Repository{Owner: "o", Name: "r"}, "sha")
	if err == nil {
		t.Fatal("expected error")
	}
	if !limiter.Snapshot().InBackoff {
		t.Fatal("limiter not in backoff after a secondary refusal")
	}
	if !IsRateLimit(err) {
		t.Fatalf("IsRateLimit(%q) = false, want true: the limiter is backing off", err)
	}
	if !strings.Contains(err.Error(), "502") {
		t.Fatalf("error %q lost the final failure's text", err)
	}
}

// A secondary hit that a retry RECOVERS from must NOT pause the whole process:
// the call succeeds, so the limiter stays clear (byte-identical to today).
func TestRunRecoveredSecondaryDoesNotBackoff(t *testing.T) {
	conditionalOff(t)
	clock := newFakeClock()
	limiter := NewRateLimiter(RateLimiterConfig{
		BackoffEnabled: true,
		BaseBackoff:    60 * time.Second,
		MaxBackoff:     5 * time.Minute,
		Now:            clock.Now,
		Sleep:          clock.Sleep,
	})
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stderr: "HTTP 429: secondary rate limit"},
			{Stdout: `{"id": 42, "state": "pending", "context": "gitmoot/task"}`},
		},
		errs: []error{errors.New("exit 1"), nil},
	}
	client := GhClient{
		Runner:     runner,
		Limiter:    limiter,
		MaxRetries: 1,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	}
	status, err := client.CreateCommitStatus(context.Background(), CommitStatusInput{
		Repo:    Repository{Owner: "o", Name: "r"},
		SHA:     "sha",
		State:   "pending",
		Context: "gitmoot/task",
	})
	if err != nil {
		t.Fatalf("CreateCommitStatus: %v", err)
	}
	if status.ID != 42 {
		t.Fatalf("status = %+v", status)
	}
	if state := limiter.Snapshot(); state.InBackoff {
		t.Fatalf("recovered retry should not engage process-wide backoff: %+v", state)
	}
}

// With an inert (default) limiter, a single gh call adds no scheduling latency —
// no concurrency slot, no spacing, no backoff wait.
func TestRunInertLimiterNoExtraLatency(t *testing.T) {
	clock := newFakeClock()
	limiter := NewRateLimiter(RateLimiterConfig{Now: clock.Now, Sleep: clock.Sleep})
	runner := &fakeRunner{results: []subprocess.Result{{Stdout: `{"nameWithOwner":"o/r"}`}}}
	client := GhClient{Runner: runner, Limiter: limiter}
	if err := client.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if got := clock.totalSlept(); got != 0 {
		t.Fatalf("inert limiter added %s latency, want 0", got)
	}
}
