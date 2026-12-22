//go:build e2e

package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// jarvis 695108: a routed review's wait for green checks is bounded by
// checks_wait_max. Past it the review fails with the bound named, instead of
// waiting forever (pending) or, now that red CI waits too, never failing.
func TestChecksRoutedReviewFailsOnceItsChecksWaitExpires(t *testing.T) {
	for name, checks := range map[string][]github.PullRequestCheck{
		"pending": {{Name: "build", State: "pending", Bucket: "pending"}},
		"red":     {{Name: "build", State: "failure", Bucket: "fail"}},
	} {
		t.Run(name, func(t *testing.T) {
			// The repository override is the one read: a 1ns bound has always
			// expired by the time admission compares it.
			f := checksRoutedAdmissionFixture(t, "checks_wait_max = \"1ns\"\n")
			f.github.checks = checks
			f.run(t)
			if f.backend.provisionCalls != 0 {
				t.Fatal("a review whose checks are not green reached the provider")
			}
			f.requireJobState(t, string(workflow.JobFailed))
			events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !eventMessageContains(events, string(workflow.JobFailed), "checks_wait_max") {
				t.Fatalf("events %+v: the failure must name checks_wait_max", events)
			}
		})
	}
}

// Under review containment local disk can never run a disk-routed review, so
// a review whose checks stay red past the bound fails, naming both reasons;
// inside the bound it waits (TestADiskRoutedReviewRefusedForRedCIWaitsForA
// RerunThenRuns).
func TestADiskRoutedReviewUnderContainmentFailsOnceItsChecksWaitExpires(t *testing.T) {
	f := diskRoutedAdmissionFixture(t)
	contents, err := os.ReadFile(f.paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	contained := strings.Replace(string(contents), "remote_reviews_below_bytes = 20000000000", "remote_reviews_below_bytes = 1000000000000000000", 1)
	if contained == string(contents) {
		t.Fatal("fixture config no longer carries the disk guard threshold this test raises")
	}
	if err := os.WriteFile(f.paths.ConfigFile, []byte(contained), 0o600); err != nil {
		t.Fatal(err)
	}
	appendConfig(t, f.paths, "\n[review]\nchecks_wait_max = \"1ns\"\n")
	f.github.checks = []github.PullRequestCheck{{Name: "build", Bucket: "fail"}}
	f.run(t)
	if f.backend.provisionCalls != 0 {
		t.Fatal("a red-CI review reached the provider")
	}
	job, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != string(workflow.JobFailed) {
		t.Fatalf("job state %s, want failed: past checks_wait_max a contained review fails", job.State)
	}
	events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !eventMessageContains(events, string(workflow.JobFailed), "checks_wait_max") ||
		!eventMessageContains(events, string(workflow.JobFailed), "local disk can never run it") {
		t.Fatalf("events %+v: the failure must name the expired checks wait and the containment", events)
	}
}

// The bound runs from the first wait since the review last ran: a requeue
// after a run, a retry after a failure, or a disk-guard decline ends a wait,
// and an admission counter recorded after a decline does not start one.
func TestReviewChecksWaitWindowStartsAtTheFirstWaitSinceTheReviewLastRan(t *testing.T) {
	at := func(minute int) string {
		return time.Date(2026, 12, 18, 10, minute, 0, 0, time.UTC).Format(time.DateTime)
	}
	pending := "remote_review_admission_avoided_" + remoteReviewAvoidedCIPending
	red := "remote_review_admission_avoided_" + remoteReviewAvoidedRedCI
	for name, tc := range map[string]struct {
		events  []db.JobEvent
		waiting bool
		since   int
		reason  string
	}{
		"no wait": {events: []db.JobEvent{{Kind: "queued", CreatedAt: at(0)}}},
		"first wait starts it and the latest names it": {events: []db.JobEvent{
			{Kind: "queued", CreatedAt: at(0)}, {Kind: pending, CreatedAt: at(1)}, {Kind: red, CreatedAt: at(3), Message: "build is failure"},
		}, waiting: true, since: 1, reason: reviewChecksWaitRed},
		"a run ends it": {events: []db.JobEvent{
			{Kind: pending, CreatedAt: at(1)}, {Kind: "running", CreatedAt: at(2)}, {Kind: diskGuardChecksPendingEventKind, CreatedAt: at(5)},
		}, waiting: true, since: 5, reason: reviewChecksWaitPending},
		"a failure ends it": {events: []db.JobEvent{
			{Kind: red, CreatedAt: at(1)}, {Kind: "failed", CreatedAt: at(2)},
		}},
		"a decline ends it and its counter is not a wait": {events: []db.JobEvent{
			{Kind: diskGuardChecksRedEventKind, CreatedAt: at(1)}, {Kind: diskGuardRouteUndoneEventKind, CreatedAt: at(2)}, {Kind: red, CreatedAt: at(2)},
		}},
		"a transient undo and its counter leave it running": {events: []db.JobEvent{
			{Kind: diskGuardChecksPendingEventKind, CreatedAt: at(1)}, {Kind: diskGuardRoutedRemoteEventKind, CreatedAt: at(2)},
			{Kind: diskGuardRouteTransientEventKind, CreatedAt: at(3)}, {Kind: red, CreatedAt: at(3)},
			{Kind: diskGuardRoutedRemoteEventKind, CreatedAt: at(4)}, {Kind: diskGuardChecksPendingEventKind, CreatedAt: at(5)},
		}, waiting: true, since: 1, reason: reviewChecksWaitPending},
		"a transient undo alone starts none": {events: []db.JobEvent{
			{Kind: diskGuardRouteTransientEventKind, CreatedAt: at(3)}, {Kind: red, CreatedAt: at(3)},
		}},
		"a switch back after a decline waits again": {events: []db.JobEvent{
			{Kind: diskGuardRouteUndoneEventKind, CreatedAt: at(2)}, {Kind: diskGuardRoutedRemoteEventKind, CreatedAt: at(4)}, {Kind: red, CreatedAt: at(6)},
		}, waiting: true, since: 6, reason: reviewChecksWaitRed},
	} {
		t.Run(name, func(t *testing.T) {
			window, waiting := reviewChecksWaitFromEvents(tc.events)
			if waiting != tc.waiting {
				t.Fatalf("waiting = %v, want %v (%+v)", waiting, tc.waiting, window)
			}
			if !waiting {
				return
			}
			if want := time.Date(2026, 12, 18, 10, tc.since, 0, 0, time.UTC); !window.since.Equal(want) || window.reason != tc.reason {
				t.Fatalf("window = %+v, want since %s reason %s", window, want, tc.reason)
			}
		})
	}
}

// jarvis 695108: a parked review shows in review status as waiting, with why
// and how long it still waits, so a seat does not re-request it by hand.
func TestReviewStatusShowsAReviewWaitingForItsChecks(t *testing.T) {
	f := checksRoutedAdmissionFixture(t, "")
	f.github.checks = []github.PullRequestCheck{{Name: "build", State: "failure", Bucket: "fail"}}
	f.run(t)
	f.requireJobState(t, string(workflow.JobQueued))

	var stdout, stderr bytes.Buffer
	if code := runReviewStatus([]string{"--home", f.home, "--repo", "owner/repo", "--pr", "2238", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("review status exit %d: %s", code, stderr.String())
	}
	var output reviewStatusOutput
	if err := json.Unmarshal(stdout.Bytes(), &output); err != nil {
		t.Fatalf("decode %s: %v", stdout.String(), err)
	}
	if len(output.Requests) != 1 || output.Requests[0].ChecksWait == nil {
		t.Fatalf("status %s: want the queued review shown waiting for its checks", stdout.String())
	}
	wait := output.Requests[0].ChecksWait
	if wait.Reason != reviewChecksWaitRed || wait.MinutesLeft < 59 || wait.MinutesLeft > 60 {
		t.Fatalf("checks wait %+v: want red with about 60 minutes left", wait)
	}

	stdout.Reset()
	if code := runReviewStatus([]string{"--home", f.home, "--repo", "owner/repo", "--pr", "2238"}, &stdout, io.Discard); code != 0 {
		t.Fatalf("review status exit %d", code)
	}
	if !strings.Contains(stdout.String(), "waiting=checks-red") {
		t.Fatalf("status text %q: want waiting=checks-red", stdout.String())
	}
}

func eventMessageContains(events []db.JobEvent, kind, text string) bool {
	for _, event := range events {
		if event.Kind == kind && strings.Contains(event.Message, text) {
			return true
		}
	}
	return false
}
