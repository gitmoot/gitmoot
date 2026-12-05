package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/github/githubtest"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #2884 r3: review admission is serialized with a merge on a carried verdict.
// A request that claims the head while the merge gate holds the head's carry
// fence may be invisible to that gate, so it does not dispatch and gives its
// claim back; a fence whose holder is gone (another boot) does not refuse.
func TestReviewRequestDoesNotDispatchUnderALiveCarryFence(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		owner    db.ReviewRequestOwner
		dispatch bool
	}{
		{"a live gate holds the fence", db.ReviewRequestOwner{PID: 1, BootID: db.BootID(), PIDStartTime: workflow.RuntimeProcessIdentity(1)}, false},
		{"the holder is on another boot", db.ReviewRequestOwner{PID: 1, BootID: "another-boot"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, store, head := reviewRouterHome(t)
			fenceKey, err := db.ReviewVerdictSubjectKey("owner/repo", 12, head)
			if err != nil {
				t.Fatal(err)
			}
			if _, won, err := store.TakeReviewCarryFence(ctx, fenceKey, "gate", tc.owner); err != nil || !won {
				t.Fatalf("fence: won=%v err=%v", won, err)
			}
			if !tc.dispatch && !workflow.ReviewCarryFenceLive(db.ReviewCarryFence{Owner: tc.owner, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}, time.Now().UTC()) {
				t.Fatal("fixture: pid 1's fence must read as live")
			}
			output, failure := runReviewRequestJSON(t, "--repo", "owner/repo", "--pr", "12", "--head", head, "--branch", "feature/review", "--home", home, "--json", "--role", "joltra")
			claimKey, err := db.ReviewRequestSubjectKey("owner/repo", 12, head, db.ReviewRequestPurpose("", false, ""))
			if err != nil {
				t.Fatal(err)
			}
			_, claimErr := store.GetReviewRequest(ctx, claimKey)
			if !tc.dispatch {
				if !strings.Contains(failure, "was not dispatched") {
					t.Fatalf("request under a live carry fence = %+v (%s), want it refused", output, failure)
				}
				if !errors.Is(claimErr, sql.ErrNoRows) {
					t.Fatalf("claim after the refusal: err = %v, want it released", claimErr)
				}
				return
			}
			if failure != "" || output.JobID == "" || claimErr != nil {
				t.Fatalf("request past a dead fence: output=%+v failure=%q claim err=%v, want a dispatched review", output, failure, claimErr)
			}
		})
	}
}

// carryFixtureClient reports the pull request at head over base. Its checks
// are the pull request's (by number) and, unless ciAtAnotherHead, also the
// check runs at head (by SHA): a push lands the PR-level checks on a newer
// head the request did not name.
type carryFixtureClient struct {
	githubtest.NoopClient
	head, base      string
	checks          []github.PullRequestCheck
	ciAtAnotherHead bool
}

func (c *carryFixtureClient) GetPullRequest(_ context.Context, _ github.Repository, number int64) (github.PullRequest, error) {
	return github.PullRequest{Number: number, State: "open", HeadSHA: c.head, BaseSHA: c.base, HeadRef: "feature/review", BaseRef: "main"}, nil
}

func (c *carryFixtureClient) ListPullRequestChecks(context.Context, github.Repository, int64) ([]github.PullRequestCheck, error) {
	return c.checks, nil
}

func (c *carryFixtureClient) ListCheckRunsForRef(_ context.Context, _ github.Repository, ref string) ([]github.PullRequestCheck, error) {
	if c.ciAtAnotherHead || !strings.EqualFold(ref, c.head) {
		return nil, nil
	}
	return c.checks, nil
}

func (c *carryFixtureClient) GetCombinedStatus(context.Context, github.Repository, string) (github.CombinedStatus, error) {
	return github.CombinedStatus{}, nil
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
		{"neutral only", []github.PullRequestCheck{{Name: "ci", Bucket: "pass", State: "NEUTRAL"}}},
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

// CI is read by the head's SHA: checks the pull request reports for another
// head, such as a newer push, never let the requested head carry.
func TestReviewRequestReadsCarryCIAtTheRequestedHead(t *testing.T) {
	s := newCarryScenario(t, "approved")
	s.client.ciAtAnotherHead = true
	s.requireReviewOfItsOwn(t, s.request(s.merged), "with CI only at another head")
}

// #2884 r2: the carry is never more permissive than the merge gate. Every
// review at the reviewed head must have settled as an executed clean
// approval; a failed or cancelled slot with no verdict, which a post-merge
// attach would skip, means the head is reviewed instead.
func TestCarryAttachVerdictNeedsEverySlotAtTheReviewedHeadApproved(t *testing.T) {
	const prev = "1111111111111111111111111111111111111111"
	job := func(t *testing.T, id, state, part string, result *workflow.AgentResult) db.Job {
		t.Helper()
		encoded, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", PullRequest: 12, HeadSHA: prev, ReviewPurpose: "code", ReviewPart: part, Result: result})
		if err != nil {
			t.Fatal(err)
		}
		return db.Job{ID: id, Agent: "reviewer", Type: "review", State: state, Payload: string(encoded)}
	}
	approved := &workflow.AgentResult{Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."}, Evidence: "executed"}
	for _, tc := range []struct {
		name  string
		other func(t *testing.T) db.Job
		want  bool
	}{
		{"another part approved", func(t *testing.T) db.Job { return job(t, "b", string(workflow.JobSucceeded), "parser", approved) }, true},
		{"a failed slot with no verdict", func(t *testing.T) db.Job { return job(t, "b", string(workflow.JobFailed), "parser", nil) }, false},
		{"a cancelled slot with no verdict", func(t *testing.T) db.Job { return job(t, "b", string(workflow.JobCancelled), "parser", nil) }, false},
		{"a queued slot", func(t *testing.T) db.Job { return job(t, "b", string(workflow.JobQueued), "parser", nil) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobs := []db.Job{tc.other(t), job(t, "a", string(workflow.JobSucceeded), "", approved)}
			source, ok := carryAttachVerdict(jobs, "a", prev)
			if ok != tc.want || (ok && source.ID != "a") {
				t.Fatalf("carry = %v (%q), want %v", ok, source.ID, tc.want)
			}
		})
	}
}
