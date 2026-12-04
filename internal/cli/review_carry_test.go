package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// setReviewVerdictEvidence rewrites a saved verdict's evidence mode, the
// field that decides whether a post-merge request may attach to it.
func setReviewVerdictEvidence(t *testing.T, store *db.Store, jobID, evidence string) {
	t.Helper()
	payload, err := workflow.ParseJobPayload(mustGetJob(t, store, jobID).Payload)
	if err != nil {
		t.Fatal(err)
	}
	payload.Result.Evidence = evidence
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateJobPayload(context.Background(), jobID, string(encoded)); err != nil {
		t.Fatal(err)
	}
}

func countReviewJobs(t *testing.T, store *db.Store) int {
	t.Helper()
	jobs, err := store.ListReviewJobsForPullRequest(context.Background(), "owner/repo", 12)
	if err != nil {
		t.Fatal(err)
	}
	return len(jobs)
}

// #2854: a plain post-merge request at a head that holds an executed
// pre-merge verdict attaches to that verdict. No job, no claim and no runtime
// exist for it, so it cannot reach org, campaign, quota or ledger paths, and
// the requester's wait is answered at once by the saved verdict.
func TestReviewRequestPostMergeAttachesToTheExecutedPreMergeVerdict(t *testing.T) {
	home, store, head := reviewRouterHome(t)
	ctx := context.Background()
	base := []string{"--repo", "owner/repo", "--pr", "12", "--head", head, "--branch", "feature/review", "--home", home, "--json", "--role", "joltra"}
	preMerge, failure := runReviewRequestJSON(t, base...)
	if failure != "" {
		t.Fatal(failure)
	}
	saveReviewRouterVerdictWith(t, store, preMerge.JobID, "changes_requested", []string{"nil map write"})
	jobsBefore := countReviewJobs(t, store)

	postMerge, failure := runReviewRequestJSON(t, append(append([]string{}, base...), "--post-merge")...)
	if failure != "" {
		t.Fatal(failure)
	}
	if postMerge.State != reviewRequestVerdictExists || postMerge.JobID != preMerge.JobID || postMerge.PreMergeReview != preMerge.JobID || postMerge.Verdict != "changes_requested" {
		t.Fatalf("post-merge request = %+v, want the saved verdict of %s", postMerge, preMerge.JobID)
	}
	if got := countReviewJobs(t, store); got != jobsBefore {
		t.Fatalf("review jobs = %d after the attach, want %d: an attach enqueues nothing", got, jobsBefore)
	}
	fact, err := store.GetAwaitedFact(ctx, postMerge.AwaitedFactID)
	if err != nil {
		t.Fatal(err)
	}
	if fact.State == db.AwaitedFactStateWaiting {
		t.Fatalf("requester wait = %s, want it answered by the saved verdict", fact.State)
	}
	// No claim was taken, so a repeated request attaches again rather than
	// finding a holder.
	again, failure := runReviewRequestJSON(t, append(append([]string{}, base...), "--post-merge")...)
	if failure != "" || again.PreMergeReview != preMerge.JobID {
		t.Fatalf("repeated post-merge request = %+v (%s), want the same attach", again, failure)
	}
}

// #2854 review: any request that asks something the pre-merge verdict did not
// answer dispatches its own post-merge review instead of attaching.
func TestReviewRequestPostMergeWithExplicitChoicesDoesNotAttach(t *testing.T) {
	for _, extra := range [][]string{
		{"--message", "exercise the migration on a populated database"},
		{"--full"},
		{"--effort", "high"},
		{"--exec-backend", "local"},
		{"--session", "fresh:post-merge"},
	} {
		t.Run(strings.TrimPrefix(extra[0], "--"), func(t *testing.T) {
			home, store, head := reviewRouterHome(t)
			seedDaemonWorkerAgentWithPolicy(t, store, "opus-reviewer", runtime.ShellRuntime, "true", []string{"review", "ask"}, "owner/repo", runtime.AutonomyPolicyReadOnly)
			base := []string{"--repo", "owner/repo", "--pr", "12", "--head", head, "--branch", "feature/review", "--home", home, "--json", "--role", "joltra"}
			preMerge, failure := runReviewRequestJSON(t, base...)
			if failure != "" {
				t.Fatal(failure)
			}
			saveReviewRouterVerdict(t, store, preMerge.JobID)
			postMerge, failure := runReviewRequestJSON(t, append(append(append([]string{}, base...), "--post-merge"), extra...)...)
			if failure != "" {
				t.Fatal(failure)
			}
			if postMerge.PreMergeReview != "" || postMerge.JobID == preMerge.JobID {
				t.Fatalf("post-merge request with %v = %+v, want its own review", extra, postMerge)
			}
		})
	}
}

// The newest pre-merge review of the purpose and part at the head decides;
// only an executed verdict from an executing seat answers a post-merge review.
func TestPreMergeVerdictAtHeadPicksOnlyAnExecutedVerdict(t *testing.T) {
	_, store, head := reviewRouterHome(t)
	ctx := context.Background()
	seed := func(id, state string, postMerge, noExecution bool, result *workflow.AgentResult) {
		t.Helper()
		payload := workflow.JobPayload{Repo: "owner/repo", PullRequest: 12, HeadSHA: head, ReviewPurpose: "code", PostMergeReview: postMerge, ReviewNoExecution: noExecution, Result: result}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateJob(ctx, db.Job{ID: id, Agent: "reviewer", Type: "review", Repo: "owner/repo", PullRequest: 12, State: state, Payload: string(encoded)}); err != nil {
			t.Fatal(err)
		}
	}
	executed := &workflow.AgentResult{Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."}, Evidence: "executed"}
	pick := func() string {
		t.Helper()
		job, err := preMergeVerdictAtHead(ctx, store, "owner/repo", 12, head, "code", "")
		if err != nil {
			t.Fatal(err)
		}
		return job.ID
	}
	seed("a-executed", string(workflow.JobSucceeded), false, false, executed)
	if got := pick(); got != "a-executed" {
		t.Fatalf("source = %q, want a-executed", got)
	}
	seed("b-post-merge", string(workflow.JobSucceeded), true, false, executed)
	seed("c-failed", string(workflow.JobFailed), false, false, nil)
	if got := pick(); got != "a-executed" {
		t.Fatalf("source = %q, want a-executed past a post-merge job and a failed run", got)
	}
	seed("d-no-execution", string(workflow.JobSucceeded), false, true, executed)
	if got := pick(); got != "" {
		t.Fatalf("source = %q, want none: the newest verdict comes from a no-execution seat", got)
	}
	seed("e-static", string(workflow.JobSucceeded), false, false, &workflow.AgentResult{Decision: "approved", Summary: "ok", Evidence: "static_only"})
	if got := pick(); got != "" {
		t.Fatalf("source = %q, want none: the newest verdict ran no checks", got)
	}
	seed("f-executed", string(workflow.JobSucceeded), false, false, executed)
	seed("g-running", string(workflow.JobRunning), false, false, nil)
	if got := pick(); got != "" {
		t.Fatalf("source = %q, want none: a running review may replace the verdict", got)
	}
}
