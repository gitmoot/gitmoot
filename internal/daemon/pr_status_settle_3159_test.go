package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// settleFixture is a daemon watching one repository with pull request 80 open
// at head h80; close or merge it by moving it out of the open listing.
type settleFixture struct {
	t      *testing.T
	client *mergeGateRaceGitHub
	daemon Daemon
}

func newSettleFixture(t *testing.T) settleFixture {
	t.Helper()
	repo := github.Repository{Owner: "jerryfane", Name: "local-image-studio"}
	client := &mergeGateRaceGitHub{fakeGitHub: &fakeGitHub{
		pulls:         []github.PullRequest{{Number: 80, State: "open", HeadRef: "feature", BaseRef: "main", HeadSHA: "h80"}},
		pullsByNumber: map[int64]github.PullRequest{},
	}}
	return settleFixture{t: t, client: client, daemon: Daemon{Repo: repo, Store: testStore(t), GitHub: client}}
}

func (f settleFixture) poll() {
	f.t.Helper()
	if err := f.daemon.PollOnce(context.Background()); err != nil {
		f.t.Fatalf("PollOnce returned error: %v", err)
	}
}

func (f settleFixture) status(name, state string) {
	f.t.Helper()
	if _, err := f.client.CreateCommitStatus(context.Background(), github.CommitStatusInput{Repo: f.daemon.Repo, SHA: "h80", State: state, Context: name, Description: "seeded"}); err != nil {
		f.t.Fatal(err)
	}
}

// leave takes pull request 80 out of the open listing, merged or closed.
func (f settleFixture) leave(merged bool) {
	pull := f.client.pulls[0]
	pull.State = "closed"
	pull.Merged = merged
	if merged {
		pull.MergedAt = "2026-12-09T06:17:16Z"
	}
	f.client.pulls = nil
	f.client.pullsByNumber[80] = pull
}

// posted returns the statuses written after the first n.
func (f settleFixture) postedAfter(n int) []github.CommitStatusInput {
	return append([]github.CommitStatusInput(nil), f.client.statuses[n:]...)
}

// #3159: local-image-studio#80. The gate went pending on review-level, the
// pull request merged outside gitmoot, and nothing settled the gate. Once the
// daemon sees it leave the open listing it posts success on every gitmoot
// context still pending at the final head, leaves a settled one alone, and
// never reads the pull request again.
func TestPollOnceSettlesPendingGitmootStatusesWhenAPullRequestMerges3159(t *testing.T) {
	f := newSettleFixture(t)
	f.poll()
	f.status(workflow.GitmootMergeGateContext, "pending")
	f.status(workflow.GitmootReviewLevelContext, "success")
	f.status("ci/external", "pending")
	seeded := len(f.client.statuses)

	f.leave(true)
	f.poll()
	posted := f.postedAfter(seeded)
	if len(posted) != 1 || posted[0].Context != workflow.GitmootMergeGateContext || posted[0].State != "success" ||
		posted[0].SHA != "h80" || posted[0].Description != settledMergedDescription {
		t.Fatalf("posted %+v; want one merge-gate success %q at h80, nothing for review-level or external CI", posted, settledMergedDescription)
	}

	reads, combined := len(f.client.getPullRequestCalls), f.client.combinedStatusCalls
	f.poll()
	f.poll()
	if len(f.postedAfter(seeded)) != 1 || len(f.client.getPullRequestCalls) != reads || f.client.combinedStatusCalls != combined {
		t.Fatalf("later polls posted %+v with %d pull and %d status reads; want nothing more and no reads",
			f.postedAfter(seeded), len(f.client.getPullRequestCalls)-reads, f.client.combinedStatusCalls-combined)
	}
}

// #3159: a pull request closed without merging gets a terminal non-success on
// every gitmoot context still pending, never one it already settled.
func TestPollOnceSettlesPendingGitmootStatusesWhenAPullRequestCloses3159(t *testing.T) {
	for name, test := range map[string]struct {
		gate, level string
		want        []string
	}{
		"both pending":        {gate: "pending", level: "pending", want: []string{workflow.GitmootMergeGateContext, workflow.GitmootReviewLevelContext}},
		"gate already failed": {gate: "failure", level: "pending", want: []string{workflow.GitmootReviewLevelContext}},
		"none pending":        {gate: "success", level: "success"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSettleFixture(t)
			f.poll()
			f.status(workflow.GitmootMergeGateContext, test.gate)
			f.status(workflow.GitmootReviewLevelContext, test.level)
			seeded := len(f.client.statuses)
			f.leave(false)
			f.poll()
			f.poll()
			posted := f.postedAfter(seeded)
			if len(posted) != len(test.want) {
				t.Fatalf("posted %+v; want terminal states on %v", posted, test.want)
			}
			for i, status := range posted {
				if status.Context != test.want[i] || status.State != "failure" || status.Description != settledClosedDescription {
					t.Fatalf("posted %+v; want failure %q on %v", posted, settledClosedDescription, test.want)
				}
			}
		})
	}
}

// #3159: a pull request GitHub still reports open (the listing missed it) and
// one whose read failed stay watched, and settle on a later poll.
func TestPollOnceKeepsWatchingAPullRequestItCouldNotSettle3159(t *testing.T) {
	f := newSettleFixture(t)
	f.poll()
	f.status(workflow.GitmootReviewLevelContext, "pending")
	seeded := len(f.client.statuses)

	f.client.pullsByNumber[80] = f.client.pulls[0]
	f.client.pulls = nil
	f.poll()
	f.client.getPullRequestErr = errors.New("HTTP 502")
	f.client.pullsByNumber[80] = github.PullRequest{Number: 80, State: "closed", HeadSHA: "h80", MergedAt: "2026-12-09T06:17:16Z"}
	f.poll()
	if posted := f.postedAfter(seeded); len(posted) != 0 {
		t.Fatalf("posted %+v while the pull request read as open or failed; want nothing yet", posted)
	}
	f.client.getPullRequestErr = nil
	f.poll()
	posted := f.postedAfter(seeded)
	if len(posted) != 1 || posted[0].Context != workflow.GitmootReviewLevelContext || posted[0].State != "success" ||
		!strings.Contains(posted[0].Description, "merged") {
		t.Fatalf("posted %+v; want the review-level settled as merged once the read succeeds", posted)
	}
}

// #3159 part 2: a ready pull request whose gate is pending only on
// gitmoot/review-level is evaluated again on the next poll, and merges once
// review-level turns green; no extra trigger is needed while it stays open.
func TestPollOnceReevaluatesAGatePendingOnReviewLevel3159(t *testing.T) {
	ctx := context.Background()
	_, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskReadyToMerge)
	client.checks[0].Bucket = "pass"
	client.checks[0].State = "COMPLETED"
	client.checks[0].CompletedAt = "2026-08-31T03:20:15Z"
	if _, err := client.CreateCommitStatus(ctx, github.CommitStatusInput{Repo: daemon.Repo, SHA: "abc123", State: "pending", Context: workflow.GitmootReviewLevelContext}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.merges) != 0 {
		t.Fatalf("merged %+v while review-level is pending", client.merges)
	}
	gate := client.statuses[len(client.statuses)-1]
	if gate.Context != workflow.GitmootMergeGateContext || gate.State != "pending" || !strings.Contains(gate.Description, workflow.GitmootReviewLevelContext) {
		t.Fatalf("gate status = %+v; want pending on review-level", gate)
	}
	// GitHub's combined status carries only the latest status per context;
	// this fake returns every one it was given, so the pending one is replaced.
	client.statuses[0].State = "success"
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.merges) != 1 {
		t.Fatalf("merges = %+v; want the next poll to merge once review-level is green", client.merges)
	}
}
