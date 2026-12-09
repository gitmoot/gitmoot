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

	// Nothing tells "checks not registered yet" from "no CI": an empty rollup
	// holds the review, however long it has been queued and whether or not the
	// repository requires green CI, and never fails or provisions it.
	for name, lines := range map[string]string{
		"no checks yet holds the review":             "",
		"no checks yet holds a require-green review": "remote_require_ci_green = true\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := checksRoutedAdmissionFixture(t, lines)
			f.run(t)
			f.assertRefusedBeforeProvision(t, remoteReviewAvoidedCIPending, 0)
			f.requireJobState(t, string(workflow.JobQueued))
		})
	}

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

	// The checks admitted are the reviewed commit's own, whatever the pull
	// request's rollup shows meanwhile (a push, or a force-push back to it).
	t.Run("checks are read for the reviewed head", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		forge := &checksByRef3048{stub: f.github, checks: map[string][]github.PullRequestCheck{
			f.head:                  {{Name: "build", State: "failure"}},
			strings.Repeat("b", 40): {{Name: "build", State: "success"}},
		}}
		f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return forge }
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedRedCI, 0)
		if len(forge.refs) == 0 || forge.refs[0] != f.head {
			t.Fatalf("checks read for refs %v; want the reviewed head %s", forge.refs, f.head)
		}
	})

	t.Run("a pending commit status holds the review", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		forge := &checksByRef3048{stub: f.github,
			checks:   map[string][]github.PullRequestCheck{f.head: {{Name: "build", State: "success"}}},
			statuses: []github.CommitStatus{{Context: "ci/external", State: "pending"}}}
		f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return forge }
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedCIPending, 0)
	})
	// gitmoot posts its own statuses (gitmoot/review-level, gitmoot/ci) on a
	// head; they are not CI, so a head carrying only them still waits.
	t.Run("gitmoot's own statuses are not CI", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		forge := &checksByRef3048{stub: f.github,
			checks: map[string][]github.PullRequestCheck{},
			statuses: []github.CommitStatus{
				{Context: "gitmoot/review-level", State: "success"},
				{Context: "gitmoot/ci", State: "success"},
			}}
		f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return forge }
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedCIPending, 0)
	})
}

// checksByRef3048 serves each commit's own check runs and, for every commit,
// statuses; it records the refs whose checks were read.
type checksByRef3048 struct {
	stub     *remoteReviewAdmissionGitHubStub
	checks   map[string][]github.PullRequestCheck
	statuses []github.CommitStatus
	refs     []string
}

func (f *checksByRef3048) GetPullRequest(ctx context.Context, repo github.Repository, number int64) (github.PullRequest, error) {
	return f.stub.GetPullRequest(ctx, repo, number)
}

func (f *checksByRef3048) ListCheckRunsForRef(_ context.Context, _ github.Repository, ref string) ([]github.PullRequestCheck, error) {
	f.refs = append(f.refs, ref)
	return f.checks[ref], nil
}

func (f *checksByRef3048) GetCombinedStatus(context.Context, github.Repository, string) (github.CombinedStatus, error) {
	return github.CombinedStatus{Statuses: f.statuses}, nil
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

// #3048 review round 2: a route the scan derived for a review enqueued
// without selectors is not a pin. While the review waits it follows a
// changed checks_provider instead of being refused as a contradicting
// request.
func TestDispatchScanReroutesADerivedRouteWhenTheProviderChanges(t *testing.T) {
	f := newRouterPreferFixture(t)
	scanLane := func() string {
		t.Helper()
		if _, err := listPendingQueuedJobs(f.ctx, f.worker, "owner/repo", "", true); err != nil {
			t.Fatal(err)
		}
		stored, err := f.store.GetJob(f.ctx, f.job.ID)
		if err != nil {
			t.Fatal(err)
		}
		return queuedJobRemoteLane(stored)
	}
	if lane := scanLane(); lane != config.RemoteExecProviderAnySandbox {
		t.Fatalf("first scan lane = %q; want anysandbox", lane)
	}
	rewriteRouterPreferConfig(t, f, "checks_provider = \"anysandbox\"\n"+routerPreferLine, "checks_provider = \"e2b\"\nchecks_template = \"swift-tmpl\"\n")
	if lane := scanLane(); lane != config.RemoteExecProviderE2B {
		t.Fatalf("lane after checks_provider moved to e2b = %q; want the derived route to follow it", lane)
	}
	stored, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := daemonJobPayload(stored)
	if err != nil {
		t.Fatal(err)
	}
	if !payload.ReviewChecksRouteDerived || payload.ExecRouterPrefer != "" {
		t.Fatalf("derived=%v router_prefer=%q; want a derived e2b route without the anysandbox preference", payload.ReviewChecksRouteDerived, payload.ExecRouterPrefer)
	}
	if _, _, _, err := f.worker.routeReviewChecks(f.ctx, stored, payload); err != nil {
		t.Fatalf("worker refused the re-routed review: %v", err)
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
