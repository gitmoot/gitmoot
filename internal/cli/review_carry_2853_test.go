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

// carryFixtureClient reports the pull request at head over base.
type carryFixtureClient struct {
	githubtest.NoopClient
	head, base string
}

func (c *carryFixtureClient) GetPullRequest(_ context.Context, _ github.Repository, number int64) (github.PullRequest, error) {
	return github.PullRequest{Number: number, State: "open", HeadSHA: c.head, BaseSHA: c.base, HeadRef: "feature/review", BaseRef: "main"}, nil
}

// #2853 (owner decision 610440): a plain request at a head that only merged
// the target branch into the last reviewed head is answered by that head's
// verdict, with no new review; a head with a change of its own is reviewed.
// The checkout is a real repository, so the carry is decided by git.
func TestReviewRequestCarriesTheVerdictAcrossACleanMergeOfMain(t *testing.T) {
	home, store, checkout, _, reviewedHead := reviewRouterHomeWithHistory(t)
	ctx := context.Background()
	client := &carryFixtureClient{head: reviewedHead}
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
	saveReviewRouterVerdictWith(t, store, reviewed.JobID, "approved", []string{"rename helper"})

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

	jobsBefore := countReviewJobs(t, store)
	carried := request(merged)
	if carried.State != reviewRequestVerdictExists || carried.JobID != reviewed.JobID || carried.Verdict != "approved" {
		t.Fatalf("request at the merged head = %+v, want the saved verdict of %s", carried, reviewed.JobID)
	}
	if !strings.Contains(carried.CarriedFrom, "carried from "+reviewed.JobID) {
		t.Fatalf("carried_from = %q, want the carry from %s", carried.CarriedFrom, reviewed.JobID)
	}
	if got := countReviewJobs(t, store); got != jobsBefore {
		t.Fatalf("review jobs = %d after the carry, want %d: a carry enqueues nothing", got, jobsBefore)
	}
	fact, err := store.GetAwaitedFact(ctx, carried.AwaitedFactID)
	if err != nil {
		t.Fatal(err)
	}
	if fact.State == db.AwaitedFactStateWaiting {
		t.Fatalf("requester wait = %s, want it answered by the carried verdict", fact.State)
	}
	if explicit := request(merged, "--message", "look at the merge"); explicit.JobID == reviewed.JobID || explicit.CarriedFrom != "" {
		t.Fatalf("request with instructions = %+v, want a review of its own", explicit)
	}

	// A change of the branch's own is reviewed, whatever came before it.
	runGit(t, checkout, "switch", "feature/review")
	writeFile(t, filepath.Join(checkout, "review.txt"), "round three\n")
	runGit(t, checkout, "add", "review.txt")
	runGit(t, checkout, "commit", "-m", "review round three")
	own := readonlyWorktreeHead(t, checkout)
	runGit(t, checkout, "switch", "main")
	client.head = own
	if fresh := request(own); fresh.JobID == reviewed.JobID || fresh.CarriedFrom != "" {
		t.Fatalf("request at an own change = %+v, want a review of its own", fresh)
	}
}
