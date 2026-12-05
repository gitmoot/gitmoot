package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/github/githubtest"
)

// carryFixtureClient reports the pull request at head over base, with checks.
type carryFixtureClient struct {
	githubtest.NoopClient
	head, base string
	checks     []github.PullRequestCheck
}

func (c *carryFixtureClient) GetPullRequest(_ context.Context, _ github.Repository, number int64) (github.PullRequest, error) {
	return github.PullRequest{Number: number, State: "open", HeadSHA: c.head, BaseSHA: c.base, HeadRef: "feature/review", BaseRef: "main"}, nil
}

func (c *carryFixtureClient) ListPullRequestChecks(context.Context, github.Repository, int64) ([]github.PullRequestCheck, error) {
	return c.checks, nil
}

// carryScenario is a pull request reviewed at reviewedHead with decision,
// whose branch then merged main with git's own clean merge into merged, with
// external CI passing at merged. request runs a plain `review request`.
type carryScenario struct {
	store        *db.Store
	checkout     string
	client       *carryFixtureClient
	reviewed     reviewRequestOutput
	merged       string
	request      func(head string, extra ...string) reviewRequestOutput
	jobsReviewed int
}

func newCarryScenario(t *testing.T, decision string) carryScenario {
	t.Helper()
	home, store, checkout, _, reviewedHead := reviewRouterHomeWithHistory(t)
	client := &carryFixtureClient{head: reviewedHead, checks: []github.PullRequestCheck{{Name: "ci", Bucket: "pass", State: "SUCCESS"}}}
	previous := newAgentDispatchGitHubClient
	newAgentDispatchGitHubClient = func(string) github.Client { return client }
	t.Cleanup(func() { newAgentDispatchGitHubClient = previous })
	request := func(head string, extra ...string) reviewRequestOutput {
		t.Helper()
		args := append([]string{"--repo", "owner/repo", "--pr", "12", "--head", head, "--branch", "feature/review", "--home", home, "--json", "--role", "joltra"}, extra...)
		output, failure := runReviewRequestJSON(t, args...)
		if failure != "" {
			t.Fatal(failure)
		}
		return output
	}

	reviewed := request(reviewedHead)
	saveReviewRouterVerdictWith(t, store, reviewed.JobID, decision, []string{"rename helper"})

	// main moves, and the branch merges it with git's own clean merge.
	writeFile(t, filepath.Join(checkout, "other.txt"), "main moves\n")
	runGit(t, checkout, "add", "other.txt")
	runGit(t, checkout, "commit", "-m", "main moves")
	client.base = readonlyWorktreeHead(t, checkout)
	runGit(t, checkout, "update-ref", "refs/remotes/origin/main", "main")
	runGit(t, checkout, "switch", "feature/review")
	runGit(t, checkout, "merge", "--no-ff", "-m", "merge main", "main")
	merged := readonlyWorktreeHead(t, checkout)
	runGit(t, checkout, "switch", "main")
	client.head = merged
	return carryScenario{store: store, checkout: checkout, client: client, reviewed: reviewed, merged: merged, request: request, jobsReviewed: countReviewJobs(t, store)}
}

// requireReviewOfItsOwn fails unless output dispatched a review of the head
// instead of carrying the earlier verdict.
func (s carryScenario) requireReviewOfItsOwn(t *testing.T, output reviewRequestOutput, why string) {
	t.Helper()
	if output.JobID == s.reviewed.JobID || output.CarriedFrom != "" || output.State == reviewRequestVerdictExists {
		t.Fatalf("request %s = %+v, want a review of its own", why, output)
	}
}

// #2853 (owner decision 610440): a plain request at a head that only merged
// the target branch into the last reviewed head is answered by that head's
// verdict, with no new review; a head with a change of its own is reviewed.
// The checkout is a real repository, so the carry is decided by git.
func TestReviewRequestCarriesTheVerdictAcrossACleanMergeOfMain(t *testing.T) {
	s := newCarryScenario(t, "approved")
	ctx := context.Background()

	carried := s.request(s.merged)
	if carried.State != reviewRequestVerdictExists || carried.JobID != s.reviewed.JobID || carried.Verdict != "approved" {
		t.Fatalf("request at the merged head = %+v, want the saved verdict of %s", carried, s.reviewed.JobID)
	}
	if !strings.Contains(carried.CarriedFrom, "carried from "+s.reviewed.JobID) {
		t.Fatalf("carried_from = %q, want the carry from %s", carried.CarriedFrom, s.reviewed.JobID)
	}
	if got := countReviewJobs(t, s.store); got != s.jobsReviewed {
		t.Fatalf("review jobs = %d after the carry, want %d: a carry enqueues nothing", got, s.jobsReviewed)
	}
	fact, err := s.store.GetAwaitedFact(ctx, carried.AwaitedFactID)
	if err != nil {
		t.Fatal(err)
	}
	if fact.State == db.AwaitedFactStateWaiting {
		t.Fatalf("requester wait = %s, want it answered by the carried verdict", fact.State)
	}
	s.requireReviewOfItsOwn(t, s.request(s.merged, "--message", "look at the merge"), "with instructions")

	// A change of the branch's own is reviewed, whatever came before it.
	runGit(t, s.checkout, "switch", "feature/review")
	writeFile(t, filepath.Join(s.checkout, "review.txt"), "round three\n")
	runGit(t, s.checkout, "add", "review.txt")
	runGit(t, s.checkout, "commit", "-m", "review round three")
	own := readonlyWorktreeHead(t, s.checkout)
	runGit(t, s.checkout, "switch", "main")
	s.client.head = own
	s.requireReviewOfItsOwn(t, s.request(own), "at an own change")
}

// Only an executed clean approval carries: an objection at the reviewed head
// is not answered at the merged head by attaching to it.
func TestReviewRequestDoesNotCarryAnObjection(t *testing.T) {
	s := newCarryScenario(t, "changes_requested")
	s.requireReviewOfItsOwn(t, s.request(s.merged), "after an objection")
}

// A carry needs external CI at the head that is running or passed, with
// nothing failed: no checks, skipped checks only, gitmoot's own status only
// or a failure each send the request to a review of its own.
func TestReviewRequestDoesNotCarryWithoutHealthyCI(t *testing.T) {
	for _, tc := range []struct {
		name   string
		checks []github.PullRequestCheck
	}{
		{"no checks", nil},
		{"skipped only", []github.PullRequestCheck{{Name: "ci", Bucket: "skipping"}}},
		{"gitmoot status only", []github.PullRequestCheck{{Name: "gitmoot/ci", Bucket: "pass"}}},
		{"a failure", []github.PullRequestCheck{{Name: "ci", Bucket: "pass"}, {Name: "lint", Bucket: "fail"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCarryScenario(t, "approved")
			s.client.checks = tc.checks
			s.requireReviewOfItsOwn(t, s.request(s.merged), "with "+tc.name)
		})
	}
}
