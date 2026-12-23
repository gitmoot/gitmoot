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

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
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
	return len(f.worker.filterChecksGateWaits([]db.Job{job}, nil)) == 0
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
	// jarvis 695108: red CI no longer fails the review at once. A re-run can
	// turn the same head green, so it waits like pending CI, up to
	// checks_wait_max (review_checks_wait_bound_test.go covers the bound).
	t.Run("red CI keeps the review queued and waiting, before the provider", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "failure", Bucket: "fail"}}
		before := f.job.Payload
		f.run(t)
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedRedCI, 0)
		f.requireUnchangedWait(t, before)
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
	// protection that cannot be read, still fails the review. r2: once one
	// is ignored, every required check must have reported; the optional one
	// cannot stand in for a required check GitHub has not registered yet.
	optionalPreview := github.PullRequestCheck{Name: "deploy-preview", State: "action_required"}
	for name, tc := range map[string]struct {
		required []string
		known    bool
		checks   []github.PullRequestCheck
		reason   string // "" admits the review
		state    workflow.JobState
	}{
		"a non-required action_required check is not CI": {required: []string{"build"}, known: true,
			checks: []github.PullRequestCheck{{Name: "build", State: "success"}, optionalPreview}},
		"a required action_required check holds the review": {required: []string{"build", "deploy-preview"}, known: true,
			checks: []github.PullRequestCheck{{Name: "build", State: "success"}, optionalPreview}, reason: remoteReviewAvoidedRedCI, state: workflow.JobQueued},
		"an unknown protection keeps action_required blocking": {
			checks: []github.PullRequestCheck{{Name: "build", State: "success"}, optionalPreview}, reason: remoteReviewAvoidedRedCI, state: workflow.JobQueued},
		"an ignored check waits for an unreported required one": {required: []string{"required-build"}, known: true,
			checks: []github.PullRequestCheck{{Name: "lint", State: "success"}, optionalPreview}, reason: remoteReviewAvoidedCIPending, state: workflow.JobQueued},
		"an ignored check alone is no CI yet": {required: []string{"required-build"}, known: true,
			checks: []github.PullRequestCheck{optionalPreview}, reason: remoteReviewAvoidedCIPending, state: workflow.JobQueued},
	} {
		t.Run(name, func(t *testing.T) {
			f := checksRoutedAdmissionFixture(t, "")
			f.github.pull.BaseRef = "main"
			f.github.required, f.github.requiredKnown = tc.required, tc.known
			f.github.checks = tc.checks
			f.run(t)
			if tc.reason == "" {
				if f.backend.provisionCalls != 1 {
					t.Fatalf("provider calls = %d; want the review admitted past an optional on-demand check", f.backend.provisionCalls)
				}
				return
			}
			f.assertRefusedBeforeProvision(t, tc.reason, 0)
			f.requireJobState(t, string(tc.state))
		})
	}

	// #3133 r2: classifying reads the base branch's protection, so a push
	// during that read leaves green checks on a head the pull request no
	// longer has: the review is refused as stale, never provisioned.
	t.Run("a push during the protection read is caught", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.github.pull.BaseRef = "main"
		f.github.required, f.github.requiredKnown = []string{"build"}, true
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "success"}, optionalPreview}
		forge := &protectionMovesHead3133{stub: f.github, moveHeadTo: strings.Repeat("d", 40)}
		f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return forge }
		f.run(t)
		if !forge.read {
			t.Fatal("the base branch's protection was never read; the test needs the head to move during that read")
		}
		f.assertRefusedBeforeProvision(t, remoteReviewAvoidedStale, 0)
	})

	// #3133 r3-r5: only the protection of the branch the pull request
	// targets can say a check is optional. A retarget while the head is read
	// makes admission classify again against the new target, even when the
	// old target's protection could not be read; a verdict that never asked
	// for a protection is unaffected by one; and a retarget after admission
	// stops either source builder before the provider is called.
	releaseRequiresPreview := map[string][]string{"main": {"build"}, "release": {"build", "deploy-preview"}}
	for name, tc := range map[string]struct {
		base           string // the target before the retarget; "" is main
		required       map[string][]string
		checks         []github.PullRequestCheck
		retargetAtRead int
		reason         string // "" admits the review
		state          workflow.JobState
		provisions     int
	}{
		"a retarget during admission classifies against the new target": {
			checks: []github.PullRequestCheck{{Name: "build", State: "success"}, optionalPreview}, retargetAtRead: 2,
			reason: remoteReviewAvoidedRedCI, state: workflow.JobQueued},
		"a retarget from a target whose protection is unreadable classifies again": {
			base: "stack", required: map[string][]string{"release": {"build"}},
			checks: []github.PullRequestCheck{{Name: "build", State: "success"}, optionalPreview}, retargetAtRead: 2, provisions: 1},
		"a retarget leaves a verdict that read no protection standing": {
			checks: []github.PullRequestCheck{{Name: "build", State: "success"}}, retargetAtRead: 2, provisions: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := checksRoutedAdmissionFixture(t, "")
			base, required := tc.base, tc.required
			if base == "" {
				base = "main"
			}
			if required == nil {
				required = releaseRequiresPreview
			}
			f.github.pull.BaseRef = base
			f.github.requiredKnown = true
			f.github.checks = tc.checks
			forge := &protectionMovesHead3133{stub: f.github, retargetTo: "release", retargetAtRead: tc.retargetAtRead, requiredByBranch: required}
			f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return forge }
			f.run(t)
			if forge.pullReads < tc.retargetAtRead {
				t.Fatalf("pull request read %d times; the test needs the move at read %d", forge.pullReads, tc.retargetAtRead)
			}
			if tc.reason != "" {
				f.assertRefusedBeforeProvision(t, tc.reason, 0)
				f.requireJobState(t, string(tc.state))
				return
			}
			if f.backend.provisionCalls != tc.provisions {
				t.Fatalf("provider calls = %d, want %d", f.backend.provisionCalls, tc.provisions)
			}
		})
	}

	// #3148: drive source preparation directly with an already-admitted
	// payload and a forge stub that reports the moved head or retargeted base
	// from its first read, independent of how many reads admission makes.
	for name, tc := range map[string]struct {
		mergedTree bool
		retarget   bool
		moveHead   bool
		wantErr    string
	}{
		"a retarget after admission stops source preparation": {
			retarget: true, wantErr: "retargeted from main to release"},
		"a retarget after admission stops a merged-tree upload": {
			mergedTree: true, retarget: true, wantErr: "merged-tree upload: remote source pull request was retargeted from main to release"},
		// #3145: the merged-tree upload checks the head it reads, as the
		// GitHub-fetching source does.
		"a push after admission stops a merged-tree upload": {
			mergedTree: true, moveHead: true, wantErr: "merged-tree upload: remote source pull request head moved"},
	} {
		t.Run(name, func(t *testing.T) {
			routeLines := ""
			if tc.mergedTree {
				routeLines = "checks_upload = \"merged-tree\"\n"
			}
			f := checksRoutedAdmissionFixture(t, routeLines)
			f.github.pull.BaseRef = "main"
			forge := &protectionMovesHead3133{stub: f.github, retargetTo: "release"}
			if tc.retarget {
				forge.retargetAtRead = 1
			}
			if tc.moveHead {
				forge.moveHeadAtRead = 1
			}
			f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return forge }
			admittedCtx := withRemoteReviewAdmittedBase(f.ctx, "main")
			var err error
			if tc.mergedTree {
				_, _, err = f.worker.prepareMergedTreeReviewSource(admittedCtx, f.job, config.ReviewChecksRoute{Upload: config.ReviewChecksUploadMergedTree})
			} else {
				_, err = f.worker.prepareRemoteReviewSource(admittedCtx, f.job, config.RemoteExecConfig{}, time.Minute)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("source preparation err = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}

	// #3145: a skip bypasses the staleness gate, not the job's exact-head
	// identity. With the pull request moved on, the upload still builds its
	// export from the queued head, fetched from a local remote standing in
	// for GitHub. The queued head and the target tip diverge, so the export
	// is a real merge, and the backend records the source it is handed.
	t.Run("a merged-tree upload that skips the gates exports the queued head", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "checks_upload = \"merged-tree\"\nchecks_remote_gates = \"skip\"\n")
		remote := os.Getenv("GITMOOT_TEST_FIX_REMOTE")
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "url."+remote+".insteadOf")
		t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/owner/repo.git")
		clone := t.TempDir()
		runDaemonWorkerGit(t, clone, "clone", "--quiet", remote, clone)
		runDaemonWorkerGit(t, clone, "config", "user.email", "gitmoot@example.com")
		runDaemonWorkerGit(t, clone, "config", "user.name", "Gitmoot")
		commit := func(branch, file string) string {
			runDaemonWorkerGit(t, clone, "checkout", "--quiet", "-b", branch, f.head)
			writeReviewBaseFile(t, clone, file, branch+"\n")
			runDaemonWorkerGit(t, clone, "add", file)
			runDaemonWorkerGit(t, clone, "commit", "--quiet", "-m", branch)
			runDaemonWorkerGit(t, clone, "push", "--quiet", "origin", branch)
			return gitOutputForTest(t, clone, "rev-parse", "HEAD")
		}
		queued, target := commit("pr-head", "pr.txt"), commit("target", "target.txt")
		payload, err := daemonJobPayload(f.job)
		if err != nil {
			t.Fatal(err)
		}
		payload.HeadSHA = queued
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := f.store.RerouteQueuedJobPayload(f.ctx, f.job.ID, string(encoded), f.job.LifecycleGeneration, db.JobEvent{JobID: f.job.ID, Kind: "test_head", Message: "test"}); err != nil || !ok {
			t.Fatalf("queue the diverged head: ok=%v err=%v", ok, err)
		}
		if f.job, err = f.store.GetJob(f.ctx, f.job.ID); err != nil {
			t.Fatal(err)
		}
		f.head = queued
		f.github.pull.HeadSHA, f.github.pull.BaseRef = queued, "target"
		forge := &protectionMovesHead3133{stub: f.github, moveHeadAtRead: 1}
		f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub { return forge }
		backend := &mergedTreeRecordingBackend3145{remoteReviewProbeBackend: f.backend}
		f.worker.ExecutionBackendFactory = func(execbackend.Backend, config.RemoteExecConfig) (execbackend.ExecutionBackend, error) {
			return backend, nil
		}
		f.run(t)
		if forge.pullReads == 0 {
			t.Fatal("the pull request was never read; the test needs the source builder to see the moved head")
		}
		if backend.source == nil {
			events, _ := f.store.ListJobEvents(f.ctx, f.job.ID)
			t.Fatalf("no merged-tree source reached the backend; events: %+v", events)
		}
		if backend.source.PullHead != queued || backend.source.MainSHA != target {
			t.Fatalf("exported %s into %s; want the queued head %s into the target tip %s", backend.source.PullHead, backend.source.MainSHA, queued, target)
		}
	})

	// #3145: when the config file is not valid TOML no skip applies, and
	// every gate refusal of a checks-routed review says so, a wait on
	// checks GitHub could not report included.
	t.Run("an unreadable CI wait names the config file no skip can come from", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "checks_remote_gates = \"skip\"\nremote_require_ci_green = true\nremote_require_ci_green = true\n")
		f.github.checksErr = errors.New("HTTP 502")
		f.run(t)
		if f.backend.provisionCalls != 0 {
			t.Fatalf("provider calls = %d; an invalid file must keep the gates on", f.backend.provisionCalls)
		}
		events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if strings.Contains(event.Message, "HTTP 502") && strings.Contains(event.Message, "not valid TOML") {
				return
			}
		}
		t.Fatalf("no job event names both the unreadable checks and the invalid config file; events: %+v", events)
	})

	// #3145: a readable skip would have turned the stale-head gate off too.
	t.Run("a stale head refusal names the config file no skip can come from", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "checks_remote_gates = \"skip\"\nremote_require_ci_green = true\nremote_require_ci_green = true\n")
		f.github.pull.HeadSHA = strings.Repeat("b", 40)
		f.run(t)
		events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
		if err != nil {
			t.Fatal(err)
		}
		stale := false
		for _, event := range events {
			if strings.Contains(event.Message, "is stale") {
				stale = true
				if !strings.Contains(event.Message, "not valid TOML") {
					t.Errorf("the refusal does not name the invalid config file: %s", event.Message)
				}
			}
		}
		if !stale {
			t.Fatalf("no event names the stale head; events: %+v", events)
		}
	})

	// #3133 r3: a capacity-moved review may admit a repository with no CI,
	// read as no check present. A required context the protection names
	// that has not reported is CI the repository has, so a head whose only
	// reported check was ignored as optional must read as pending CI, never
	// as a repository without CI.
	t.Run("an ignored check with a required one unreported is pending CI, not no CI", func(t *testing.T) {
		protection := &remoteReviewBaseProtection{read: func() ([]string, bool, error) { return []string{"required-build"}, true, nil }}
		ci := classifyRemoteReviewChecks([]github.PullRequestCheck{optionalPreview}, protection)
		if !ci.present || ci.green || !ci.pendingOnly {
			t.Fatalf("classified %+v; want present, not green, pending only", ci)
		}
	})

	// A pending check listed before a failed one: the refusal is red CI,
	// and its detail names the failed check, not the pending one.
	t.Run("red CI names the failed check, not an earlier pending one", func(t *testing.T) {
		ci := classifyRemoteReviewChecks([]github.PullRequestCheck{
			{Name: "e2e (tagged)", State: "in_progress", Bucket: "pending"},
			{Name: "build / vet / test", State: "failure", Bucket: "fail"},
		}, nil)
		if ci.green || ci.pendingOnly {
			t.Fatalf("classified %+v; want red CI, not pending only", ci)
		}
		if !strings.Contains(ci.detail, `"build / vet / test" is fail`) || strings.Contains(ci.detail, "e2e") {
			t.Fatalf("detail = %q; want it to name the failed check only", ci.detail)
		}
	})

	// #3133 r3: a route that no longer resolves ends the wait, so the next
	// delivery reaches the worker, which refuses it with the route's error.
	t.Run("a wait ends when its route stops resolving", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "pending", Bucket: "pending"}}
		f.run(t)
		if !f.waiting(t) {
			t.Fatal("pending review is selectable; want it waiting before its route breaks")
		}
		appendConfig(t, f.paths, "checks_remote_gates = \"typo\"\n")
		if _, _, err := loadReviewChecksRoute(f.paths, "owner/repo"); err == nil {
			t.Fatal("route resolved; the test needs checks_remote_gates = \"typo\" to break it")
		}
		if f.waiting(t) {
			t.Fatal("review still waits; want the wait ended so the worker surfaces the route error")
		}
	})

	// #3133 r1: a scheduler delivery that waits for its checks gives back a
	// capacity place an earlier attempt took (#3079), so it holds no slot
	// while it waits, and it does not count as a route that keeps moving.
	t.Run("a scheduler wait leaves its capacity place and is no reselect", func(t *testing.T) {
		f := checksRoutedAdmissionFixture(t, "")
		f.github.checks = []github.PullRequestCheck{{Name: "build", State: "pending", Bucket: "pending"}}
		remoteCapWaiters.wait("e2b", f.job.ID, time.Now())
		job := f.job
		if scanned := routeQueuedReviewChecks(f.ctx, f.worker, []db.Job{job}, nil); len(scanned) == 1 {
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

	// #3133 r1, r2: a route fixed at dispatch is rewritten to the current
	// route, or refused, on its next delivery, so a configuration that now
	// routes it elsewhere (another provider, or another template on the same
	// one) ends its wait at once instead of delaying that delivery.
	for name, routeLines := range map[string]func(t *testing.T) string{
		"a pinned route's wait ends when its provider moves": func(t *testing.T) string {
			key := filepath.Join(t.TempDir(), "anysandbox.key")
			if err := os.WriteFile(key, []byte("test-key\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return "checks_provider = \"anysandbox\"\n\n[remote_exec.anysandbox]\napi_key_file = \"" + key + "\"\ntemplate = \"omp-review-v2\"\nomp_template = \"omp-review-v2\"\n" +
				"base_url = \"https://anysandbox.example/e2b\"\ndomain = \"anysandbox.example\"\n"
		},
		"a pinned route's wait ends when its template changes": func(*testing.T) string {
			return "checks_template = \"review-v9\"\n"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := checksRoutedAdmissionFixture(t, "")
			f.github.checks = []github.PullRequestCheck{{Name: "build", State: "pending", Bucket: "pending"}}
			f.run(t)
			if !f.waiting(t) {
				t.Fatal("pending review is selectable; want it waiting before its route changes")
			}
			appendConfig(t, f.paths, routeLines(t))
			if _, enabled, err := loadReviewChecksRoute(f.paths, "owner/repo"); err != nil || !enabled {
				t.Fatalf("route enabled=%v err=%v; want the changed route valid", enabled, err)
			}
			if f.waiting(t) {
				t.Fatal("review still waits; want its wait ended now that its pinned route is no longer the configured one")
			}
		})
	}
}

// protectionMovesHead3133 moves the pull request's head while the base
// branch's protection is read, or retargets it to retargetTo on its
// retargetAtRead-th read; requiredByBranch, when set, is each branch's
// required checks.
type protectionMovesHead3133 struct {
	stub             *remoteReviewAdmissionGitHubStub
	moveHeadTo       string
	retargetTo       string
	retargetAtRead   int
	moveHeadAtRead   int
	requiredByBranch map[string][]string
	read             bool
	pullReads        int
}

func (f *protectionMovesHead3133) GetPullRequest(ctx context.Context, repo github.Repository, number int64) (github.PullRequest, error) {
	f.pullReads++
	if f.retargetAtRead > 0 && f.pullReads == f.retargetAtRead {
		f.stub.pull.BaseRef = f.retargetTo
	}
	if f.moveHeadAtRead > 0 && f.pullReads == f.moveHeadAtRead {
		f.stub.pull.HeadSHA = strings.Repeat("e", 40)
	}
	return f.stub.GetPullRequest(ctx, repo, number)
}

func (f *protectionMovesHead3133) ListCheckRunsForRef(ctx context.Context, repo github.Repository, ref string) ([]github.PullRequestCheck, error) {
	return f.stub.ListCheckRunsForRef(ctx, repo, ref)
}

func (f *protectionMovesHead3133) GetCombinedStatus(ctx context.Context, repo github.Repository, ref string) (github.CombinedStatus, error) {
	return f.stub.GetCombinedStatus(ctx, repo, ref)
}

func (f *protectionMovesHead3133) RequiredStatusCheckContexts(ctx context.Context, repo github.Repository, branch string) ([]string, bool, error) {
	f.read = true
	if f.moveHeadTo != "" {
		f.stub.pull.HeadSHA = f.moveHeadTo
	}
	if f.requiredByBranch != nil {
		// A branch the map does not list has a protection GitHub cannot
		// report.
		required, known := f.requiredByBranch[branch]
		return required, known, nil
	}
	return f.stub.RequiredStatusCheckContexts(ctx, repo, branch)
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

// mergedTreeRecordingBackend3145 provisions an instance and records the
// merged-tree source SyncIn is handed, then stops the run.
type mergedTreeRecordingBackend3145 struct {
	*remoteReviewProbeBackend
	source *execbackend.MergedTreeSource
}

func (b *mergedTreeRecordingBackend3145) Provision(_ context.Context, scope execbackend.JobScope) (*execbackend.Instance, error) {
	b.provisionCalls++
	return &execbackend.Instance{ID: "probe", JobID: scope.JobID, LifecycleGeneration: scope.LifecycleGeneration}, nil
}

func (b *mergedTreeRecordingBackend3145) SyncIn(_ context.Context, _ *execbackend.Instance, materials execbackend.Materials) error {
	if materials.MergedTree != nil {
		source := *materials.MergedTree
		b.source = &source
	}
	return errors.New("probe stops after SyncIn")
}
