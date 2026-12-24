package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	gitutil "github.com/gitmoot/gitmoot/internal/git"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// ---- Slice C: checkout-contention classifier + child exclusion.

func TestClassifyCheckoutContention(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantKind   checkoutContentionKind
		wantAction bool
	}{
		{"branch lock self-heals", errors.New("branch main is locked by other-worker, not me"), checkoutContentionLock, false},
		{"dirty checkout needs a human", errors.New("checkout /x has uncommitted changes"), checkoutContentionDirty, true},
		{"wrong head (review) needs a human", errors.New("checkout head is abc, not review job head def"), checkoutContentionDirty, true},
		{"wrong head (job) needs a human", errors.New("checkout head is abc, not job head def"), checkoutContentionDirty, true},
		// The branch-identity guard is a routing/config mismatch, NOT contention.
		{"wrong branch is not contention", errors.New("checkout branch is main, not job branch feat/x"), checkoutContentionNone, false},
		{"unrelated error is not contention", errors.New("adapter factory failed"), checkoutContentionNone, false},
		{"nil error", nil, checkoutContentionNone, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kind, action := classifyCheckoutContention(tc.err)
			if kind != tc.wantKind {
				t.Fatalf("kind = %d, want %d", kind, tc.wantKind)
			}
			if (action != "") != tc.wantAction {
				t.Fatalf("action = %q, wantNonEmpty=%v", action, tc.wantAction)
			}
		})
	}
}

func TestCheckoutLockBackoffIsShortExponential(t *testing.T) {
	if got := checkoutLockBackoff(1); got != checkoutLockBaseBackoff {
		t.Fatalf("attempt 1 backoff = %s, want %s", got, checkoutLockBaseBackoff)
	}
	if got := checkoutLockBackoff(2); got != 2*checkoutLockBaseBackoff {
		t.Fatalf("attempt 2 backoff = %s, want %s", got, 2*checkoutLockBaseBackoff)
	}
	if got := checkoutLockBackoff(3); got != 4*checkoutLockBaseBackoff {
		t.Fatalf("attempt 3 backoff = %s, want %s", got, 4*checkoutLockBaseBackoff)
	}
	// Always short — never near the dirty (minutes) backoff.
	if checkoutLockBackoff(3) >= checkoutDirtyBackoff {
		t.Fatal("lock backoff grew into the dirty-checkout range")
	}
	if got := checkoutLockBackoff(20); got != checkoutLockMaxBackoff {
		t.Fatalf("large attempt backoff = %s, want clamp %s", got, checkoutLockMaxBackoff)
	}
}

// A delegation child must never be diverted by slice C: deferCheckoutContention
// returns false so the caller's existing DAG routing (finishQueuedJob) runs.
func TestDeferCheckoutContentionExcludesDelegationChild(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerAgent(t, store, "childbot", runtime.ShellRuntime, "true", []string{"ask"}, "owner/repo")
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: "child-job", Agent: "childbot", Action: "ask", Repo: "owner/repo", Branch: "main", PullRequest: 1,
		ParentJobID: "parent-1", DelegationID: "deleg-1",
	})
	job, err := store.GetJob(ctx, "child-job")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	payload, err := daemonJobPayload(job)
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	worker := defaultJobWorker(store, io.Discard, t.TempDir())
	deferred, err := worker.deferCheckoutContention(ctx, job, payload, errors.New("checkout /x has uncommitted changes"))
	if err != nil {
		t.Fatalf("deferCheckoutContention: %v", err)
	}
	if deferred {
		t.Fatal("slice C deferred a delegation child; it must keep DAG routing")
	}
	reloaded, _ := store.GetJob(ctx, "child-job")
	p, _ := daemonJobPayload(reloaded)
	if p.BlockerClass != "" {
		t.Fatalf("delegation child acquired a blocker class: %+v", p)
	}
}

// The shared 3-attempt budget bounds checkout contention too: a job already at the
// cap is not deferred again (it records the exhausted event and falls through).
func TestDeferCheckoutContentionRespectsBudget(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerAgent(t, store, "capbot", runtime.ShellRuntime, "true", []string{"ask"}, "owner/repo")
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: "cap-job", Agent: "capbot", Action: "ask", Repo: "owner/repo", Branch: "main", PullRequest: 1,
	})
	job, _ := store.GetJob(ctx, "cap-job")
	payload, _ := daemonJobPayload(job)
	payload.BlockerAttempts = maxOperationalBlockerRetries
	encoded, _ := json.Marshal(payload)
	if err := store.UpdateJobPayload(ctx, "cap-job", string(encoded)); err != nil {
		t.Fatalf("UpdateJobPayload: %v", err)
	}
	job, _ = store.GetJob(ctx, "cap-job")
	payload, _ = daemonJobPayload(job)
	worker := defaultJobWorker(store, io.Discard, t.TempDir())
	deferred, err := worker.deferCheckoutContention(ctx, job, payload, errors.New("branch main is locked by other"))
	if err != nil {
		t.Fatalf("deferCheckoutContention: %v", err)
	}
	if deferred {
		t.Fatal("checkout contention deferred past the retry budget")
	}
	if !blockerE2EHasEventKind(t, store, "cap-job", blockerExhaustedEventKind) {
		t.Fatal("budget-exhausted checkout contention did not record the exhausted event")
	}
}

// ---- Slice D: network_outage classification (typed marker + delivery signature).

func TestClassifyOperationalBlockerNetworkOutage(t *testing.T) {
	now := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	t.Run("typed github TransientError classifies without the delivery marker", func(t *testing.T) {
		cause := github.TransientError{Err: errors.New("connection refused")}
		got, ok := classifyOperationalBlocker(cause, now)
		if !ok || got.Class != blockerClassNetworkOutage {
			t.Fatalf("classify = (%+v, %v), want network_outage", got, ok)
		}
	})
	t.Run("delivery-seam outage signature classifies", func(t *testing.T) {
		cause := workflow.DeliveryError{Err: errors.New("fatal: unable to access: Could not resolve host: github.com: exit status 128")}
		got, ok := classifyOperationalBlocker(cause, now)
		if !ok || got.Class != blockerClassNetworkOutage {
			t.Fatalf("classify = (%+v, %v), want network_outage", got, ok)
		}
	})
	t.Run("bare outage text WITHOUT the delivery marker never classifies", func(t *testing.T) {
		// Agent-authored text mentioning a network problem is a product failure.
		if _, ok := classifyOperationalBlocker(errors.New("summary: the service was unavailable"), now); ok {
			t.Fatal("agent-authored network text classified without the DeliveryError marker")
		}
	})
	t.Run("auth/quota still win over network on the same text", func(t *testing.T) {
		cause := workflow.DeliveryError{Err: errors.New("HTTP 503 while checking usage limit; rate limit reached")}
		got, ok := classifyOperationalBlocker(cause, now)
		if !ok || got.Class != blockerClassRuntimeQuota {
			t.Fatalf("classify = (%+v, %v), want runtime_quota (more specific than network)", got, ok)
		}
	})
	t.Run("a sandbox retired at its fixed lifetime is never an outage", func(t *testing.T) {
		// A killed sandbox drops the stream mid-read, which Go renders as an
		// outage signature; re-running would die at the same limit (#2331).
		cause := workflow.DeliveryError{Err: fmt.Errorf("omp stream ended without an agent_end event: %w", &execbackend.SandboxLifetimeExceededError{
			InstanceID: "sandbox-1", Lifetime: time.Hour, Ran: time.Hour + 2*time.Second,
			Err: errors.New("decode envd Start event: unexpected EOF"),
		})}
		if got, ok := classifyOperationalBlocker(cause, now); ok {
			t.Fatalf("classify = %+v, want no retryable class for sandbox lifetime expiry", got)
		}
	})
}

func TestDirtyCheckoutNamesFilesAndSuggestsStashing1238(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	runGit(t, repoDir, "init")
	runGit(t, repoDir, "config", "user.email", "gitmoot@example.com")
	runGit(t, repoDir, "config", "user.name", "Gitmoot")
	writeFile(t, filepath.Join(repoDir, "README.md"), "base\n")
	runGit(t, repoDir, "add", "README.md")
	runGit(t, repoDir, "commit", "-m", "init")
	head, err := (gitutil.NewHostClient(repoDir)).HeadSHA(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 12; i++ {
		writeFile(t, filepath.Join(repoDir, fmt.Sprintf("dirty-%02d(a).txt", i)), "uncommitted\n")
	}

	worker := defaultJobWorker(daemonWorkerStore(t), io.Discard, t.TempDir())
	err = worker.validateReviewCheckoutForRunner(ctx, workflow.JobPayload{
		PullRequest: 1238,
		HeadSHA:     head,
	}, repoDir, subprocess.ExecRunner{})
	if err == nil {
		t.Fatal("validateReviewCheckoutForRunner accepted dirty checkout")
	}
	for _, want := range []string{"has uncommitted changes", "dirty-01(a).txt", "dirty-10(a).txt", "and 2 more"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("dirty checkout error = %q, want %q", err.Error(), want)
		}
	}
	if strings.Contains(err.Error(), "dirty-11(a).txt") || strings.Contains(err.Error(), "dirty-12(a).txt") {
		t.Fatalf("dirty checkout error = %q, must cap file list at 10", err.Error())
	}

	kind, action := classifyCheckoutContention(err)
	if kind != checkoutContentionDirty {
		t.Fatalf("kind = %v, want checkoutContentionDirty", kind)
	}
	if strings.Contains(action, "git checkout -- .") {
		t.Fatalf("suggested_action must not recommend destructive discard: %q", action)
	}
	for _, want := range []string{"dirty-01(a).txt", "dirty-10(a).txt", "and 2 more", "inspect", "stash"} {
		if !strings.Contains(action, want) {
			t.Fatalf("suggested_action = %q, want %q", action, want)
		}
	}
}
