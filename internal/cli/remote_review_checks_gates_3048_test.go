//go:build e2e

package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// checksRoutedAdmissionFixture is a remote review routed by its repository's
// checks_backend (#2316), with extra lines in that repository's review table.
func checksRoutedAdmissionFixture(t *testing.T, routeLines string) *remoteReviewAdmissionFixture {
	t.Helper()
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	file, err := os.OpenFile(f.paths.ConfigFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := io.WriteString(file, "\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\n"+routeLines)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	payload, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	payload.ReviewChecksRouted = true
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.store.RerouteQueuedJobPayload(f.ctx, f.job.ID, string(encoded), f.job.LifecycleGeneration, db.JobEvent{JobID: f.job.ID, Kind: "test_checks_routed", Message: "test"}); err != nil || !ok {
		t.Fatalf("mark job checks-routed: ok=%v err=%v", ok, err)
	}
	if f.job, err = f.store.GetJob(f.ctx, f.job.ID); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *remoteReviewAdmissionFixture) requireJobState(t *testing.T, want string) db.Job {
	t.Helper()
	job, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != want {
		t.Fatalf("job state = %q, want %q", job.State, want)
	}
	return job
}

// #3048: choosing a provider for a repository's reviews no longer also turns
// off the gates that keep cloud capacity off stale and red heads.
func TestChecksRoutedReviewKeepsTheRemoteGates(t *testing.T) {
	t.Run("red CI fails the review before the provider", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "failure", Bucket: "fail"}}
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedRedCI, 0)
		f.requireJobState(t, string(workflow.JobFailed))
	})

	t.Run("a stale head fails the review before the provider", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.github.pull.HeadSHA = strings.Repeat("a", 40)
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedStale, 0)
		f.requireJobState(t, string(workflow.JobFailed))
	})

	t.Run("pending CI holds the review queued and retries", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "pending", Bucket: "pending"}}
		began := time.Now().UTC()
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedCIPending, 0)
		job := f.requireJobState(t, string(workflow.JobQueued))
		payload, err := daemonJobPayload(job)
		if err != nil {
			t.Fatal(err)
		}
		retryAt, err := time.Parse(time.RFC3339Nano, payload.BlockerRetryAt)
		if err != nil || retryAt.Before(began.Add(diskGuardCIPendingRetryInterval)) {
			t.Fatalf("blocker retry at = %q (%v); want at least %s from now", payload.BlockerRetryAt, err, diskGuardCIPendingRetryInterval)
		}
		if !payload.ReviewChecksRouted {
			t.Fatal("held review lost its checks routing")
		}
	})

	t.Run("a repository with no CI is admitted", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.run(t)
		if f.backend.provisionCalls != 1 {
			t.Fatalf("provider calls = %d, want 1: a repository with no CI can never turn green", f.backend.provisionCalls)
		}
	})
}

func TestChecksRoutedReviewSkipsTheGatesOnlyWhenTheRepositorySaysSo(t *testing.T) {
	f := checksRoutedAdmissionFixture(t, "checks_remote_gates = \"skip\"\n")
	f.github.pull.HeadSHA = strings.Repeat("a", 40)
	f.github.checks = []github.PullRequestCheck{{Name: "build", State: "failure", Bucket: "fail"}}
	f.run(t)
	if f.backend.provisionCalls != 1 {
		t.Fatalf("provider calls = %d, want 1: checks_remote_gates = \"skip\" admits a red, moved head", f.backend.provisionCalls)
	}
}
