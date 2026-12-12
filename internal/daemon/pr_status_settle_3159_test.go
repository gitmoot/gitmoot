package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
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

// settleClosedAt is a closure an hour old, past settleQuietPeriod.
var settleClosedAt = time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)

// leave takes pull request 80 out of the open listing, merged or closed, an
// hour ago.
func (f settleFixture) leave(merged bool) {
	pull := f.client.pulls[0]
	pull.State = "closed"
	pull.Merged = merged
	pull.ClosedAt = settleClosedAt
	if merged {
		pull.MergedAt = settleClosedAt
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
// daemon sees it leave the open listing it posts error (never success) on
// every gitmoot context still pending at the final head, leaves a settled one
// alone, and never reads the pull request again.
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
	if len(posted) != 1 || posted[0].Context != workflow.GitmootMergeGateContext || posted[0].State != "error" ||
		posted[0].SHA != "h80" || posted[0].Description != settledMergedDescription {
		t.Fatalf("posted %+v; want one merge-gate error %q at h80, nothing for review-level or external CI", posted, settledMergedDescription)
	}

	reads, combined := len(f.client.getPullRequestCalls), f.client.combinedStatusCalls
	f.poll()
	f.poll()
	if len(f.postedAfter(seeded)) != 1 || len(f.client.getPullRequestCalls) != reads || f.client.combinedStatusCalls != combined {
		t.Fatalf("later polls posted %+v with %d pull and %d status reads; want nothing more and no reads",
			f.postedAfter(seeded), len(f.client.getPullRequestCalls)-reads, f.client.combinedStatusCalls-combined)
	}
}

// #3159 review P1 (round 4): statuses belong to the commit, so a settlement
// must not leave a passing gate or review level for a later pull request that
// reuses the head and was never reviewed.
func TestPollOnceSettlementNeverPassesALaterPullRequestAtTheSameHead3159(t *testing.T) {
	f := newSettleFixture(t)
	f.poll()
	f.status(workflow.GitmootMergeGateContext, "pending")
	f.status(workflow.GitmootReviewLevelContext, "pending")
	f.leave(true)
	f.poll()
	f.client.pulls = []github.PullRequest{{Number: 82, State: "open", HeadRef: "feature", BaseRef: "release", HeadSHA: "h80"}}
	f.poll()
	for _, context := range settledStatusContexts {
		if got := f.latest(context); got.State == "success" || got.State == "pending" {
			t.Fatalf("%s is %+v for open #82 at the merged head; want a non-passing terminal state", context, got)
		}
	}
}

// #3159: a merged pull request gets error on every gitmoot context still
// pending, never on one already settled.
func TestPollOnceSettlesOnlyPendingGitmootStatuses3159(t *testing.T) {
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
			f.leave(true)
			f.poll()
			f.poll()
			posted := f.postedAfter(seeded)
			if len(posted) != len(test.want) {
				t.Fatalf("posted %+v; want terminal states on %v", posted, test.want)
			}
			for i, status := range posted {
				if status.Context != test.want[i] || status.State != "error" || status.Description != settledMergedDescription {
					t.Fatalf("posted %+v; want error %q on %v", posted, settledMergedDescription, test.want)
				}
			}
		})
	}
}

// #3159 round 6: a pull request closed without merging can be reopened at the
// same head, where every gitmoot reader would see a settled status, so its
// statuses are left as they are and it is not read again while closed.
func TestPollOnceLeavesAPullRequestClosedWithoutMergingAlone3159(t *testing.T) {
	f := newSettleFixture(t)
	f.poll()
	f.status(workflow.GitmootMergeGateContext, "pending")
	f.status(workflow.GitmootReviewLevelContext, "pending")
	seeded := len(f.client.statuses)
	f.leave(false)
	f.poll()
	reads := len(f.client.getPullRequestCalls)
	f.poll()
	if posted := f.postedAfter(seeded); len(posted) != 0 {
		t.Fatalf("posted %+v for a pull request closed without merging; want nothing", posted)
	}
	if len(f.client.getPullRequestCalls) != reads {
		t.Fatalf("read the closed pull request again; want its watch dropped")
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
	f.client.pullsByNumber[80] = github.PullRequest{Number: 80, State: "closed", HeadSHA: "h80", MergedAt: settleClosedAt}
	f.poll()
	if posted := f.postedAfter(seeded); len(posted) != 0 {
		t.Fatalf("posted %+v while the pull request read as open or failed; want nothing yet", posted)
	}
	f.client.getPullRequestErr = nil
	f.poll()
	posted := f.postedAfter(seeded)
	if len(posted) != 1 || posted[0].Context != workflow.GitmootReviewLevelContext || posted[0].State != "error" ||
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
	if _, err := client.CreateCommitStatus(ctx, github.CommitStatusInput{Repo: daemon.Repo, SHA: "abc123", State: "success", Context: workflow.GitmootReviewLevelContext}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.merges) != 1 {
		t.Fatalf("merges = %+v; want the next poll to merge once review-level is green", client.merges)
	}
}

// latest returns the latest status of name at h80, as GitHub shows it.
func (f settleFixture) latest(name string) github.CommitStatus {
	f.t.Helper()
	combined, err := f.client.GetCombinedStatus(context.Background(), f.daemon.Repo, "h80")
	if err != nil {
		f.t.Fatal(err)
	}
	status, _ := latestStatusForContext(combined.Statuses, name)
	return status
}

// #3159 review P1: statuses belong to a commit. While another open pull
// request has the closed one's head, settling it would turn that open pull
// request's required check green or red; it waits until none does.
func TestPollOnceDefersSettlingAHeadAnOpenPullRequestShares3159(t *testing.T) {
	f := newSettleFixture(t)
	f.client.pulls = append(f.client.pulls, github.PullRequest{Number: 81, State: "open", HeadRef: "feature", BaseRef: "release", HeadSHA: "h80"})
	f.poll()
	f.status(workflow.GitmootReviewLevelContext, "pending")
	seeded := len(f.client.statuses)

	f.client.pullsByNumber[80] = github.PullRequest{Number: 80, State: "closed", HeadSHA: "h80", Merged: true, MergedAt: settleClosedAt, ClosedAt: settleClosedAt}
	f.client.pulls = f.client.pulls[1:]
	f.poll()
	if posted := f.postedAfter(seeded); len(posted) != 0 {
		t.Fatalf("posted %+v while open #81 shares the head; want nothing", posted)
	}

	f.client.pullsByNumber[81] = github.PullRequest{Number: 81, State: "closed", HeadSHA: "h80", ClosedAt: settleClosedAt}
	f.client.pulls = nil
	f.poll()
	if got := f.latest(workflow.GitmootReviewLevelContext); got.State == "pending" {
		t.Fatalf("review-level still %+v once no open pull request has the head", got)
	}
}

// #3159 review P1 (rounds 1-3): a job working on the pull request posts its
// own verdict, and may post it after the job turned terminal; GitHub has no
// conditional status write. Settlement waits while the job is queued or
// running and for settleQuietPeriod after it ends, and the verdict stands.
func TestPollOnceDefersSettlingWhileAJobWorksOnThePullRequest3159(t *testing.T) {
	ctx := context.Background()
	f := newSettleFixture(t)
	f.poll()
	f.status(workflow.GitmootReviewLevelContext, "pending")
	seeded := len(f.client.statuses)
	payload := `{"repo":"jerryfane/local-image-studio","pull_request":80,"head_sha":"h80"}`
	if err := f.daemon.Store.CreateJob(ctx, db.Job{ID: "review-80", Agent: "reviewer", Type: "review", State: string(workflow.JobRunning), Payload: payload}); err != nil {
		t.Fatal(err)
	}
	f.leave(true)
	f.poll()
	if posted := f.postedAfter(seeded); len(posted) != 0 {
		t.Fatalf("posted %+v while a job works on the pull request; want nothing", posted)
	}

	// The job ends before its verdict is posted: settlement still waits.
	if err := f.daemon.Store.UpdateJobState(ctx, "review-80", string(workflow.JobSucceeded)); err != nil {
		t.Fatal(err)
	}
	f.poll()
	if posted := f.postedAfter(seeded); len(posted) != 0 {
		t.Fatalf("posted %+v right after the job ended; want nothing while its verdict may be in flight", posted)
	}
	f.status(workflow.GitmootReviewLevelContext, "success")
	f.daemon.Now = func() time.Time { return time.Now().Add(settleQuietPeriod + time.Minute) }
	f.poll()
	if got := f.latest(workflow.GitmootReviewLevelContext); got.State != "success" || got.Description != "seeded" {
		t.Fatalf("review-level is %+v; want the job's verdict to stand", got)
	}
}

// #3159 review P2 (round 3): statuses belong to a commit, so a job on another
// closed pull request with the same head holds the settlement too.
func TestPollOnceDefersSettlingAHeadAJobOnAnotherPullRequestNames3159(t *testing.T) {
	ctx := context.Background()
	f := newSettleFixture(t)
	f.client.pulls = append(f.client.pulls, github.PullRequest{Number: 81, State: "open", HeadRef: "feature", BaseRef: "release", HeadSHA: "h80"})
	f.poll()
	f.status(workflow.GitmootReviewLevelContext, "pending")
	seeded := len(f.client.statuses)
	payload := `{"repo":"jerryfane/local-image-studio","pull_request":81,"head_sha":"h80"}`
	if err := f.daemon.Store.CreateJob(ctx, db.Job{ID: "review-81", Agent: "reviewer", Type: "review", State: string(workflow.JobRunning), Payload: payload}); err != nil {
		t.Fatal(err)
	}
	f.client.pullsByNumber[80] = github.PullRequest{Number: 80, State: "closed", HeadSHA: "h80", Merged: true, MergedAt: settleClosedAt}
	f.client.pullsByNumber[81] = github.PullRequest{Number: 81, State: "closed", HeadSHA: "h80", Merged: true, MergedAt: settleClosedAt}
	f.client.pulls = nil
	f.poll()
	if posted := f.postedAfter(seeded); len(posted) != 0 {
		t.Fatalf("posted %+v while a job on #81 names the head; want nothing", posted)
	}
}

// #3159 review P2 (round 4): a review that just turned blocked still posts its
// pending result, and a job naming the repository in another case is the same
// repository's; both hold the settlement.
func TestPollOnceDefersSettlingForBlockedAndDifferentlyCasedJobs3159(t *testing.T) {
	for name, job := range map[string]struct{ repo, state string }{
		"freshly blocked":      {repo: "jerryfane/local-image-studio", state: string(workflow.JobBlocked)},
		"repo in another case": {repo: "JerryFane/Local-Image-Studio", state: string(workflow.JobRunning)},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newSettleFixture(t)
			f.poll()
			f.status(workflow.GitmootReviewLevelContext, "pending")
			seeded := len(f.client.statuses)
			payload := fmt.Sprintf(`{"repo":%q,"pull_request":80,"head_sha":"h80"}`, job.repo)
			if err := f.daemon.Store.CreateJob(ctx, db.Job{ID: "review-80", Agent: "reviewer", Type: "review", State: string(workflow.JobRunning), Payload: payload}); err != nil {
				t.Fatal(err)
			}
			if err := f.daemon.Store.UpdateJobState(ctx, "review-80", job.state); err != nil {
				t.Fatal(err)
			}
			f.leave(true)
			f.poll()
			if posted := f.postedAfter(seeded); len(posted) != 0 {
				t.Fatalf("posted %+v while a %s job names the pull request; want nothing", posted, name)
			}
		})
	}
}

// #3159 round 3: a closure younger than settleQuietPeriod is not settled yet,
// so a verdict posted around the merge lands first.
func TestPollOnceWaitsOutTheQuietPeriodAfterAClosure3159(t *testing.T) {
	f := newSettleFixture(t)
	f.poll()
	f.status(workflow.GitmootReviewLevelContext, "pending")
	seeded := len(f.client.statuses)
	f.leave(true)
	closed, _ := time.Parse(time.RFC3339, settleClosedAt)
	f.daemon.Now = func() time.Time { return closed.Add(settleQuietPeriod - time.Minute) }
	f.poll()
	if posted := f.postedAfter(seeded); len(posted) != 0 {
		t.Fatalf("posted %+v %s after the merge; want nothing inside the quiet period", posted, settleQuietPeriod-time.Minute)
	}
	f.daemon.Now = nil
	f.poll()
	if got := f.latest(workflow.GitmootReviewLevelContext); got.State != "error" {
		t.Fatalf("review-level is %+v once the quiet period passed; want it settled", got)
	}
}

// #3159 review P1: a pull request is watched from the poll that lists it open,
// even when that poll ends early, so a merge before the next full poll is
// still settled.
func TestPollOnceSettlesAPullRequestWhoseListingPollEndedEarly3159(t *testing.T) {
	f := newSettleFixture(t)
	f.status(workflow.GitmootReviewLevelContext, "pending")
	seeded := len(f.client.statuses)
	f.client.issueCommentsErr = errors.New("HTTP 502")
	if err := f.daemon.PollOnce(context.Background()); err == nil {
		t.Fatal("PollOnce succeeded; want the comment read error")
	}
	f.client.issueCommentsErr = nil
	f.leave(true)
	f.poll()
	posted := f.postedAfter(seeded)
	if len(posted) != 1 || posted[0].Context != workflow.GitmootReviewLevelContext || posted[0].State != "error" {
		t.Fatalf("posted %+v; want review-level settled as merged", posted)
	}
}

// #3159 review P2: one context GitHub refuses does not keep the other pending,
// and the refused one is retried on a later poll.
func TestPollOnceSettlesEveryContextItCanWrite3159(t *testing.T) {
	f := newSettleFixture(t)
	f.poll()
	f.status(workflow.GitmootMergeGateContext, "pending")
	f.status(workflow.GitmootReviewLevelContext, "pending")
	f.client.statusErrs = []error{errors.New("HTTP 422: too many statuses")}
	f.leave(true)
	f.poll()
	if got := f.latest(workflow.GitmootReviewLevelContext); got.State != "error" {
		t.Fatalf("review-level is %+v after the merge-gate write was refused; want it settled", got)
	}
	if got := f.latest(workflow.GitmootMergeGateContext); got.State != "pending" {
		t.Fatalf("merge-gate is %+v; want it still pending after the refused write", got)
	}
	f.poll()
	if got := f.latest(workflow.GitmootMergeGateContext); got.State != "error" {
		t.Fatalf("merge-gate is %+v; want it settled on the next poll", got)
	}
}

// #3159 review P2: a backlog larger than one poll's limit drains even when the
// first limit's worth keep failing: each attempt moves a pull request behind
// the rest, whatever the clock says.
func TestPollOnceReachesEveryClosedPullRequestPastOnesThatKeepFailing3159(t *testing.T) {
	f := newSettleFixture(t)
	f.client.pulls = nil
	for number := int64(1); number <= 30; number++ {
		f.client.pulls = append(f.client.pulls, github.PullRequest{Number: number, State: "open", HeadRef: fmt.Sprintf("b%d", number), BaseRef: "main", HeadSHA: fmt.Sprintf("h%d", number)})
	}
	f.poll()
	for number := int64(21); number <= 30; number++ {
		head := fmt.Sprintf("h%d", number)
		if _, err := f.client.CreateCommitStatus(context.Background(), github.CommitStatusInput{SHA: head, State: "pending", Context: workflow.GitmootReviewLevelContext}); err != nil {
			t.Fatal(err)
		}
		// #1-#20 cannot be read; #21-#30 merged.
		f.client.pullsByNumber[number] = github.PullRequest{Number: number, State: "closed", HeadSHA: head, Merged: true, MergedAt: settleClosedAt}
	}
	f.client.pulls = nil
	f.poll()
	f.poll()
	for number := 21; number <= 30; number++ {
		combined, _ := f.client.GetCombinedStatus(context.Background(), f.daemon.Repo, fmt.Sprintf("h%d", number))
		if status, _ := latestStatusForContext(combined.Statuses, workflow.GitmootReviewLevelContext); status.State != "error" {
			t.Fatalf("#%d review-level is %+v after two polls; want it settled past the failing backlog", number, status)
		}
	}
}

// #3166 P2: a later pull request at a head whose gitmoot/review-level was
// settled as merged must stay non-passing while settled, keep its task in
// ready_to_merge (not awaiting_human_merge), and merge once a fresh
// gitmoot/review-level success arrives.
func TestPollOnceRetriesSameHeadPRAfterSettledReviewLevelTurnsGreen3166(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskReadyToMerge)
	client.checks[0].Bucket = "pass"
	client.checks[0].State = "COMPLETED"
	client.checks[0].CompletedAt = "2026-08-31T03:20:15Z"
	if _, err := client.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        daemon.Repo,
		SHA:         "abc123",
		State:       "error",
		Context:     workflow.GitmootReviewLevelContext,
		Description: settledMergedDescription,
	}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.merges) != 0 {
		t.Fatalf("merged %+v while review-level is settled error", client.merges)
	}
	tasks, err := store.ListTasks(ctx)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ListTasks: %+v, err=%v", tasks, err)
	}
	if tasks[0].State != string(workflow.TaskReadyToMerge) {
		t.Fatalf("task state = %q, want %q (must stay retryable, not parked)", tasks[0].State, workflow.TaskReadyToMerge)
	}
	if _, err := client.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:    daemon.Repo,
		SHA:     "abc123",
		State:   "success",
		Context: workflow.GitmootReviewLevelContext,
	}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce returned error: %v", err)
	}
	if len(client.merges) != 1 {
		t.Fatalf("merges = %+v; want the next poll to merge after fresh review-level success", client.merges)
	}
}

// #3166 P3: a running job naming a closed-unmerged PR must not keep its
// status watch alive: closure classification discards unmerged watches before
// the writer guard applies to merged PRs.
func TestPollOnceDiscardsClosedUnmergedWatchEvenWithRunningJob3166(t *testing.T) {
	f := newSettleFixture(t)
	f.poll()
	f.status(workflow.GitmootReviewLevelContext, "pending")
	if err := f.daemon.Store.CreateJob(context.Background(), db.Job{
		ID:      "running-unmerged-80",
		Agent:   "reviewer-a",
		Type:    "review",
		State:   "running",
		Payload: `{"repo":"jerryfane/local-image-studio","pull_request":80,"head_sha":"h80"}`,
	}); err != nil {
		t.Fatal(err)
	}
	f.client.pulls = nil
	f.client.pullsByNumber[80] = github.PullRequest{Number: 80, State: "closed", HeadSHA: "h80", Merged: false, ClosedAt: settleClosedAt}
	f.poll()
	watched, err := f.daemon.Store.ListStatusWatchedPullRequests(context.Background(), f.daemon.Repo.FullName())
	if err != nil {
		t.Fatal(err)
	}
	if len(watched) != 0 {
		t.Fatalf("watched = %v; want closed-unmerged watch discarded despite running job", watched)
	}
}
