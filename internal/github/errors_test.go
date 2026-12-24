package github

import (
	"errors"
	"testing"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

func TestIsIssuesDisabled(t *testing.T) {
	if !IsIssuesDisabled(errors.New("gh: Issues has been disabled in this repository. (HTTP 410): exit status 1")) {
		t.Error("gh's disabled-Issues refusal is not recognised")
	}
	for _, s := range []string{
		"HTTP 410: Gone",
		"gh: Issues has been disabled in this repository. (HTTP 403)\nretry: HTTP 410",
		"gh: Not Found (HTTP 404)",
	} {
		if IsIssuesDisabled(errors.New(s)) {
			t.Errorf("IsIssuesDisabled(%q) = true, want false", s)
		}
	}
	if IsIssuesDisabled(nil) {
		t.Error("IsIssuesDisabled(nil) = true")
	}
}

func TestIsRateLimit(t *testing.T) {
	for _, err := range []error{
		errors.New("gh: API rate limit exceeded for user ID 38183696. (HTTP 403): exit status 1"),
		TransientError{Err: errors.New("gh: HTTP 429: Too Many Requests")},
		&RateLimitError{Err: errors.New("gh: HTTP 403: Forbidden")},
		// A secondary limit without Retry-After: the limiter backs off on it,
		// though the primary-limit text check alone does not match it.
		errors.New("gh: You have triggered an abuse detection mechanism. Please wait a few minutes before you try again. (HTTP 403): exit status 1"),
	} {
		if !IsRateLimit(err) {
			t.Errorf("IsRateLimit(%q) = false, want true", err)
		}
	}
	for _, err := range []error{
		nil,
		TransientError{Err: errors.New("gh: HTTP 502: Bad Gateway")},
		errors.New("gh: Not Found (HTTP 404)"),
	} {
		if IsRateLimit(err) {
			t.Errorf("IsRateLimit(%v) = true, want false", err)
		}
	}
}

func TestIsTransientMessage(t *testing.T) {
	transient := []string{
		"dial tcp: connection refused",
		"read: connection reset by peer",
		"could not resolve host: github.com",
		"dial tcp: lookup api.github.com: no such host",
		"error connecting to api.github.com\ncheck your internet connection or https://githubstatus.com: exit status 1",
		"net/http: TLS handshake timeout",
		"Post \"https://api.github.com\": read tcp: i/o timeout",
		"HTTP 502 Bad Gateway",
		"HTTP 503 Service Unavailable",
		"unexpected EOF",
	}
	for _, s := range transient {
		if !IsTransientMessage(s) {
			t.Errorf("IsTransientMessage(%q) = false, want true", s)
		}
	}
	deterministic := []string{
		"HTTP 404 Not Found",
		"HTTP 403 Forbidden: resource not accessible",
		"HTTP 422 Unprocessable Entity: a pull request already exists",
		"gh: authentication required",
		"nothing to commit",
	}
	for _, s := range deterministic {
		if IsTransientMessage(s) {
			t.Errorf("IsTransientMessage(%q) = true, want false", s)
		}
	}
}

func TestIsDefinitiveRejectionMessage(t *testing.T) {
	definitive := []string{
		"gh: Validation Failed (HTTP 422)",
		"HTTP 422: Validation Failed",
		"HTTP 404: Not Found",
		"HTTP 403: Resource not accessible by integration",
		"body is too long (maximum is 65536 characters) validation failed",
	}
	for _, s := range definitive {
		if !IsDefinitiveRejectionMessage(s) {
			t.Errorf("IsDefinitiveRejectionMessage(%q) = false, want true", s)
		}
	}
	ambiguous := []string{
		"dial tcp 140.82.121.3:443: connect: connection refused",
		"HTTP 502 Bad Gateway",
		"HTTP 503 Service Unavailable",
		"HTTP 504 Gateway Timeout",
		"context deadline exceeded",
		"signal: killed",
		"unexpected EOF",
		"gh: authentication required",
		"nothing to commit",
		"",
	}
	for _, s := range ambiguous {
		if IsDefinitiveRejectionMessage(s) {
			t.Errorf("IsDefinitiveRejectionMessage(%q) = true, want false", s)
		}
	}
}

func TestClassifyTransientError(t *testing.T) {
	base := errors.New("boom: exit status 1")
	t.Run("network signature is tagged transient and stays transparent", func(t *testing.T) {
		result := subprocess.Result{Stderr: "dial tcp 140.82.121.3:443: connect: connection refused"}
		err := classifyTransientError(result, base)
		if !AsTransient(err) {
			t.Fatal("network failure was not tagged TransientError")
		}
		if err.Error() != base.Error() {
			t.Fatalf("TransientError changed the message: %q, want %q", err.Error(), base.Error())
		}
		if !errors.Is(err, base) {
			t.Fatal("wrapped base error is no longer reachable via errors.Is")
		}
	})
	t.Run("deterministic failure is left untouched", func(t *testing.T) {
		result := subprocess.Result{Stderr: "HTTP 404: Not Found"}
		err := classifyTransientError(result, base)
		if AsTransient(err) {
			t.Fatal("a 404 was tagged transient")
		}
		if err != base {
			t.Fatal("deterministic failure was rewrapped")
		}
	})
	t.Run("nil stays nil", func(t *testing.T) {
		if err := classifyTransientError(subprocess.Result{}, nil); err != nil {
			t.Fatalf("classifyTransientError(nil) = %v, want nil", err)
		}
	})
}
