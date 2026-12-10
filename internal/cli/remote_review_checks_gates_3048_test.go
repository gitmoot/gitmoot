//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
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
	f.worker.checksGateWaits = newChecksGateWaits()
	return f
}

// waiting reports whether the stored review is out of selection behind a
// checks wait.
func (f *remoteReviewAdmissionFixture) waiting(t *testing.T) bool {
	t.Helper()
	job, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	return len(f.worker.filterChecksGateWaits([]db.Job{job})) == 0
}

// requireQueuedOnRoute asserts the review is queued on the route it was
// refused on, with no blocker hold written into its row, and returns it.
func (f *remoteReviewAdmissionFixture) requireQueuedOnRoute(t *testing.T, before string) db.Job {
	t.Helper()
	job := f.requireJobState(t, string(workflow.JobQueued))
	was, err := daemonJobPayload(db.Job{Payload: before})
	if err != nil {
		t.Fatal(err)
	}
	now, err := daemonJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}
	if now.BlockerRetryAt != "" || !sameChecksHoldRoute(was, now) {
		t.Fatalf("queued review's row changed route or gained a hold:\nbefore %s\nafter  %s", before, job.Payload)
	}
	return job
}

// requireUnchangedWait asserts the review is queued on the route it was
// refused on and waits in memory rather than in its row.
func (f *remoteReviewAdmissionFixture) requireUnchangedWait(t *testing.T, before string) {
	t.Helper()
	f.requireQueuedOnRoute(t, before)
	if !f.waiting(t) {
		t.Fatal("review is selectable again; want it waiting for its checks")
	}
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

	t.Run("pending CI keeps the review queued and waiting", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "pending", Bucket: "pending"}}
		before := f.job.Payload
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedCIPending, 0)
		f.requireUnchangedWait(t, before)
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
		t.Run(name+" keeps the review queued and waiting", func(t *testing.T) {
			f := checksRoutedAdmissionFixture(t, "")
			broken(f.github)
			before := f.job.Payload
			f.run(t)
			f.assertRefusedBeforeProvision(t, remoteReviewAvoidedForgeUnreadable, 0)
			f.requireUnchangedWait(t, before)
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
	// A push while the reviewed head's checks are read leaves them green on a
	// head the pull request no longer has: the review is refused as stale.
	t.Run("a push during the checks read is caught", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		forge := &checksByRef3048{stub: f.github,
			checks:     map[string][]github.PullRequestCheck{f.head: {{Name: "build", State: "success"}}},
			moveHeadTo: strings.Repeat("c", 40)}
		f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return forge }
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedStale, 0)
	})

	// #3048 review round 12: a dispatch scan that removes the route while the
	// checks are read makes every verdict on the read payload stale. Red CI
	// does not fail the now-local review, green CI does not provision the old
	// route's provider, and pending CI records no wait about the removed
	// route (r1 of #3133); the review stays queued for selection.
	for name, checks := range map[string][]github.PullRequestCheck{
		"red CI after the route is removed leaves the review queued":     {{Name: "build", State: "failure", Bucket: "fail"}},
		"green CI after the route is removed leaves the review queued":   {{Name: "build", State: "success"}},
		"pending CI after the route is removed leaves the review queued": {{Name: "build", State: "pending", Bucket: "pending"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := checksRoutedAdmissionFixture(t, "")
			forge := &checksByRef3048{stub: f.github, checks: map[string][]github.PullRequestCheck{f.head: checks}}
			forge.duringChecks = func() {
				job, err := f.store.GetJob(f.ctx, f.job.ID)
				if err != nil {
					t.Fatal(err)
				}
				payload, err := daemonJobPayload(job)
				if err != nil {
					t.Fatal(err)
				}
				clearDerivedReviewChecksRoute(&payload)
				payload.ReviewChecksRouted = false
				encoded, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
					t.Fatal(err)
				}
			}
			f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return forge }
			f.run(t)
			if f.factoryCalls != 0 || f.backend.provisionCalls != 0 {
				t.Fatalf("backend factory/provider calls = %d/%d, want 0/0", f.factoryCalls, f.backend.provisionCalls)
			}
			job := f.requireJobState(t, string(workflow.JobQueued))
			if payload, err := daemonJobPayload(job); err != nil || payload.ReviewChecksRouted {
				t.Fatalf("payload = %+v, %v; want the local route kept", payload, err)
			}
			events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if strings.HasPrefix(event.Kind, "remote_review_admission_avoided_") {
					t.Fatalf("event %q recorded a refusal about the removed route", event.Kind)
				}
			}
		})
	}

	// #3048 review rounds 13-14: a typo in a review-policy field admission
	// does not read, in this repository's section or globally, leaves the
	// review admitted on green CI; main never read the config for it.
	t.Run("a merge-policy typo does not fail the review", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "blocking_severity = \"critical\"\n")
		appendConfig(t, f.paths, "\n[review]\nblocking_severity = \"critical\"\n")
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "success"}}
		f.run(t)
		if f.backend.provisionCalls != 1 {
			t.Fatalf("provider calls = %d; want the green review admitted to its provider", f.backend.provisionCalls)
		}
	})

	// #3048 review rounds 14-15: the gate policy is configuration, not
	// payload, so a skip set while the checks were read makes the refusal
	// obsolete whatever the CI said. Neither a pending nor a red verdict
	// waits or fails; the review stays queued and selectable, and the next
	// delivery admits it past the gates.
	for name, checks := range map[string][]github.PullRequestCheck{
		"a skip set during a pending read leaves the review selectable": {{Name: "build", State: "pending", Bucket: "pending"}},
		"a skip set during a red read leaves the review selectable":     {{Name: "build", State: "failure", Bucket: "fail"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := checksRoutedAdmissionFixture(t, "")
			forge := &checksByRef3048{stub: f.github, checks: map[string][]github.PullRequestCheck{f.head: checks}}
			forge.duringChecks = func() { appendConfig(t, f.paths, "checks_remote_gates = \"skip\"\n") }
			f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return forge }
			before := f.job.Payload
			f.run(t)
			if f.factoryCalls != 0 || f.backend.provisionCalls != 0 {
				t.Fatalf("backend factory/provider calls = %d/%d, want 0/0", f.factoryCalls, f.backend.provisionCalls)
			}
			f.requireQueuedOnRoute(t, before)
			if f.waiting(t) {
				t.Fatal("review waits; want it selectable now that its repository skips the gates")
			}
		})
	}

	// #3048 review round 15: a wait committed on a derived route ends when a
	// later dispatch scan removes that route; the now-local review is
	// selected on that same scan, not held until the remote CI deadline.
	t.Run("a committed wait ends when the route is removed", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		payload, err := daemonJobPayload(f.job)
		if err != nil {
			t.Fatal(err)
		}
		payload.ReviewChecksRouteDerived = true
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
			t.Fatal(err)
		}
		if f.job, err = f.store.GetJob(f.ctx, f.job.ID); err != nil {
			t.Fatal(err)
		}
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "pending", Bucket: "pending"}}
		f.run(t)
		if !f.waiting(t) {
			t.Fatal("pending review is selectable; want it waiting before the route is removed")
		}
		raw, err := os.ReadFile(f.paths.ConfigFile)
		if err != nil {
			t.Fatal(err)
		}
		removed := strings.Replace(string(raw), "checks_backend = \"remote\"\n", "", 1)
		if removed == string(raw) {
			t.Fatal("fixture config has no checks_backend line to remove")
		}
		if err := os.WriteFile(f.paths.ConfigFile, []byte(removed), 0o600); err != nil {
			t.Fatal(err)
		}
		pending, err := listPendingQueuedJobs(f.ctx, f.worker, "owner/repo", "", true)
		if err != nil {
			t.Fatal(err)
		}
		var listed *db.Job
		for i := range pending {
			if pending[i].ID == f.job.ID {
				listed = &pending[i]
			}
		}
		if listed == nil {
			t.Fatalf("dispatch scan of %d jobs left out the review whose route was removed", len(pending))
		}
		if got, err := daemonJobPayload(*listed); err != nil || got.ReviewChecksRouted {
			t.Fatalf("listed payload = %+v, %v; want the derived route cleared", got, err)
		}
	})

	// #3133 r1: an on-demand check run (action_required) that branch
	// protection does not require waits on a person, not on CI, and decides
	// nothing, as in the merge gate (#2605). A required one, or one under a
	// protection that cannot be read, still fails the review.
	for name, tc := range map[string]struct {
		required []string
		known    bool
		admitted bool
	}{
		"a non-required action_required check is not CI":       {required: []string{"build"}, known: true, admitted: true},
		"a required action_required check fails the review":    {required: []string{"build", "deploy-preview"}, known: true},
		"an unknown protection keeps action_required blocking": {},
	} {
		t.Run(name, func(t *testing.T) {
			f := checksRoutedAdmissionFixture(t, "")
			f.github.pull.BaseRef = "main"
			f.github.required, f.github.requiredKnown = tc.required, tc.known
			f.github.checks = []github.PullRequestCheck{{Name: "build", State: "success"}, {Name: "deploy-preview", State: "action_required"}}
			f.run(t)
			if tc.admitted {
				if f.backend.provisionCalls != 1 {
					t.Fatalf("provider calls = %d; want the review admitted past an optional on-demand check", f.backend.provisionCalls)
				}
				return
			}
			f.assertRefusedBeforeProvision(t, remoteReviewAvoidedRedCI, 0)
			f.requireJobState(t, string(workflow.JobFailed))
		})
	}

	// #3133 r1: a scheduler delivery that waits for its checks gives back a
	// capacity place an earlier attempt took (#3079), so it holds no slot
	// while it waits, and it does not count as a route that keeps moving.
	t.Run("a scheduler wait leaves its capacity place and is no reselect", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "pending", Bucket: "pending"}}
		remoteCapWaiters.wait("e2b", f.job.ID, time.Now())
		job := f.job
		if scanned := routeQueuedReviewChecks(f.ctx, f.worker, []db.Job{job}); len(scanned) == 1 {
			job = scanned[0]
		}
		err := f.worker.run(withSchedulerLaneAdmission(f.ctx), job)
		if !errors.Is(err, errReviewLaneReselect) {
			t.Fatalf("worker.run = %v; want a lane return so the pool restores isolation", err)
		}
		if countsAsLaneReselect(err) {
			t.Fatalf("worker.run = %v counts toward the lane reselect cooldown; a checks wait did not move", err)
		}
		if !f.waiting(t) {
			t.Fatal("review is selectable; want it waiting for its checks")
		}
		remoteCapWaiters.mu.Lock()
		defer remoteCapWaiters.mu.Unlock()
		for provider, byJob := range remoteCapWaiters.waiters {
			if _, ok := byJob[f.job.ID]; ok {
				t.Fatalf("waiting review still holds its %s capacity place", provider)
			}
		}
	})

	// #3133 r1: a route fixed at dispatch keeps its provider, so a
	// configuration that now routes elsewhere refuses its next delivery; its
	// wait ends at once instead of delaying that refusal.
	t.Run("a pinned route's wait ends when its provider moves", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "pending", Bucket: "pending"}}
		f.run(t)
		if !f.waiting(t) {
			t.Fatal("pending review is selectable; want it waiting before its provider moves")
		}
		key := filepath.Join(t.TempDir(), "anysandbox.key")
		if err := os.WriteFile(key, []byte("test-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		appendConfig(t, f.paths, "checks_provider = \"anysandbox\"\n\n[remote_exec.anysandbox]\napi_key_file = \""+key+"\"\ntemplate = \"omp-review-v2\"\nomp_template = \"omp-review-v2\"\n"+
			"base_url = \"https://anysandbox.example/e2b\"\ndomain = \"anysandbox.example\"\n")
		if route, enabled, err := loadReviewChecksRoute(f.paths, "owner/repo"); err != nil || !enabled || route.provider != "anysandbox" {
			t.Fatalf("route = %+v, %v, %v; want the repository routed to anysandbox", route, enabled, err)
		}
		if f.waiting(t) {
			t.Fatal("review still waits; want its wait ended now that its pinned provider is no longer routed")
		}
	})
}

// checksByRef3048 serves each commit's own check runs and, for every commit,
// statuses; it records the refs whose checks were read. moveHeadTo, when set,
// moves the pull request's head while its checks are being read.
type checksByRef3048 struct {
	stub         *remoteReviewAdmissionGitHubStub
	checks       map[string][]github.PullRequestCheck
	statuses     []github.CommitStatus
	refs         []string
	moveHeadTo   string
	duringChecks func()
}

func (f *checksByRef3048) GetPullRequest(ctx context.Context, repo github.Repository, number int64) (github.PullRequest, error) {
	return f.stub.GetPullRequest(ctx, repo, number)
}

func (f *checksByRef3048) ListCheckRunsForRef(_ context.Context, _ github.Repository, ref string) ([]github.PullRequestCheck, error) {
	f.refs = append(f.refs, ref)
	if f.moveHeadTo != "" {
		f.stub.pull.HeadSHA = f.moveHeadTo
	}
	if f.duringChecks != nil {
		f.duringChecks()
	}
	return f.checks[ref], nil
}

func (f *checksByRef3048) GetCombinedStatus(context.Context, github.Repository, string) (github.CombinedStatus, error) {
	return github.CombinedStatus{Statuses: f.statuses}, nil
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
