//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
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

	t.Run("no checks yet holds the review while they may still register", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedCIPending, 0)
		f.requireJobState(t, string(workflow.JobQueued))
	})

	t.Run("a repository with no CI is admitted once the grace has passed", func(t *testing.T) {
		restore := reviewChecksNoCIGrace
		reviewChecksNoCIGrace = 0
		t.Cleanup(func() { reviewChecksNoCIGrace = restore })
		f := checksRoutedAdmissionFixture(t, "")
		f.run(t)
		if f.backend.provisionCalls != 1 {
			t.Fatalf("provider calls = %d, want 1: a repository with no CI can never turn green", f.backend.provisionCalls)
		}
	})

	// A GitHub outage says nothing about the head or its CI: the review waits
	// and reads again rather than failing for good.
	for name, broken := range map[string]func(*remoteReviewAdmissionGitHubStub){
		"an unreadable head": func(s *remoteReviewAdmissionGitHubStub) { s.pullErr = errors.New("HTTP 502") },
		"unreadable checks":  func(s *remoteReviewAdmissionGitHubStub) { s.checksErr = errors.New("rate limited") },
	} {
		t.Run(name+" holds the review queued", func(t *testing.T) {
			f := checksRoutedAdmissionFixture(t, "")
			broken(f.github)
			f.run(t)
			f.assertRefusedBeforeProvision(t, remoteReviewAvoidedForgeUnreadable, 0)
			payload, err := daemonJobPayload(f.requireJobState(t, string(workflow.JobQueued)))
			if err != nil || payload.BlockerRetryAt == "" {
				t.Fatalf("held payload blocker_retry_at = %q (%v); want a retry time", payload.BlockerRetryAt, err)
			}
		})
	}

	t.Run("a push between the head and checks reads fails the review as stale", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		moved := &headMovesAfterChecks3048{stub: f.github, checks: []github.PullRequestCheck{{Name: "build", State: "success", Bucket: "pass"}}}
		f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return moved }
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedStale, 0)
		f.requireJobState(t, string(workflow.JobFailed))
	})
}

// headMovesAfterChecks3048 reports the dispatched head until the checks are
// read, then green checks that belong to a push landing between the reads,
// and the new head from then on.
type headMovesAfterChecks3048 struct {
	stub    *remoteReviewAdmissionGitHubStub
	checks  []github.PullRequestCheck
	checked bool
}

func (m *headMovesAfterChecks3048) GetPullRequest(ctx context.Context, repo github.Repository, number int64) (github.PullRequest, error) {
	pull, err := m.stub.GetPullRequest(ctx, repo, number)
	if m.checked {
		pull.HeadSHA = strings.Repeat("b", 40)
	}
	return pull, err
}

func (m *headMovesAfterChecks3048) ListPullRequestChecks(context.Context, github.Repository, int64) ([]github.PullRequestCheck, error) {
	m.checked = true
	return m.checks, nil
}

// #3048 review: native fan-out enqueues a review with no backend; its
// repository's checks route must put it on its provider's lane before lanes
// are chosen, not only once a worker (and a host slot) already took it.
func TestDispatchScanRoutesChecksReviewsOntoTheirLane(t *testing.T) {
	f := newRouterPreferFixture(t)
	if lane := queuedJobRemoteLane(f.job); lane != "" {
		t.Fatalf("enqueued lane = %q; the fixture must start unrouted", lane)
	}
	pending, err := listPendingQueuedJobs(f.ctx, f.worker, "owner/repo", "", true)
	if err != nil {
		t.Fatal(err)
	}
	var scanned *db.Job
	for i := range pending {
		if pending[i].ID == f.job.ID {
			scanned = &pending[i]
		}
	}
	if scanned == nil {
		t.Fatalf("dispatch scan of %d jobs lacks the queued review %s", len(pending), f.job.ID)
	}
	if lane := queuedJobRemoteLane(*scanned); lane != config.RemoteExecProviderAnySandbox {
		t.Fatalf("scanned lane = %q; want anysandbox before lane selection", lane)
	}
	stored, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil || queuedJobRemoteLane(stored) != config.RemoteExecProviderAnySandbox {
		t.Fatalf("stored lane = %q (%v); want the route persisted", queuedJobRemoteLane(stored), err)
	}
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
