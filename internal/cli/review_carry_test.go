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

// #2854: a plain post-merge request at a head whose pre-merge verdict is a
// clean executed approval attaches to it. No job, no claim and no runtime
// exist for it, so it cannot reach org, campaign, quota or ledger paths, and
// the requester's wait is answered at once by the saved verdict. Once a
// post-merge review of the question exists, that review answers instead.
func TestReviewRequestPostMergeAttachesToTheExecutedPreMergeVerdict(t *testing.T) {
	home, store, head := reviewRouterHome(t)
	ctx := context.Background()
	base := []string{"--repo", "owner/repo", "--pr", "12", "--head", head, "--branch", "feature/review", "--home", home, "--json", "--role", "joltra"}
	preMerge, failure := runReviewRequestJSON(t, base...)
	if failure != "" {
		t.Fatal(failure)
	}
	saveReviewRouterVerdictWith(t, store, preMerge.JobID, "approved", []string{"rename helper"})
	jobsBefore := countReviewJobs(t, store)

	postMerge, failure := runReviewRequestJSON(t, append(append([]string{}, base...), "--post-merge")...)
	if failure != "" {
		t.Fatal(failure)
	}
	if postMerge.State != reviewRequestVerdictExists || postMerge.JobID != preMerge.JobID || postMerge.PreMergeReview != preMerge.JobID || postMerge.Verdict != "approved" {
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
	explicit, failure := runReviewRequestJSON(t, append(append([]string{}, base...), "--post-merge", "--message", "exercise the migration")...)
	if failure != "" || explicit.PreMergeReview != "" {
		t.Fatalf("explicit post-merge request = %+v (%s), want its own review", explicit, failure)
	}
	saveReviewRouterVerdictWith(t, store, explicit.JobID, "changes_requested", []string{"migration drops rows"})
	after, failure := runReviewRequestJSON(t, append(append([]string{}, base...), "--post-merge")...)
	if failure != "" || after.PreMergeReview != "" || after.JobID != explicit.JobID || after.Verdict != "changes_requested" {
		t.Fatalf("plain post-merge request after a post-merge verdict = %+v (%s), want that verdict of %s", after, failure, explicit.JobID)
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
		{"--campaign", "test/review-followups"},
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

// A post-merge request attaches only to the verdict its wake resolves, and
// only when that verdict is a clean executed approval.
func TestPreMergeVerdictAtHeadAttachesOnlyToAgreedCleanApprovals(t *testing.T) {
	approved := func() *workflow.AgentResult {
		return &workflow.AgentResult{Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."}, Evidence: "executed"}
	}
	type seedJob struct {
		id          string
		state       workflow.JobState
		postMerge   bool
		noExecution bool
		result      *workflow.AgentResult
	}
	blocking := approved()
	blocking.Decision, blocking.Severity = "changes_requested", "P2"
	urgent := approved()
	urgent.Severity = "P1"
	static := approved()
	static.Evidence, static.TestsRun = "static_only", nil
	// #2873 round 4: a P3 approval still holding an open P1 finding owes the
	// post-merge fix-or-revert action.
	openP1 := approved()
	openP1.Severity, openP1.Findings = "P3", []json.RawMessage{json.RawMessage(`{"severity":"P1","title":"nil map write"}`)}
	skipped := approved()
	skipped.Decision = "skipped"
	for _, tc := range []struct {
		name  string
		older *workflow.AgentResult
		newer seedJob
		want  string
	}{
		{"newer approval is named", nil, seedJob{id: "b", state: workflow.JobSucceeded, result: approved()}, "b"},
		{"failed run is skipped", nil, seedJob{id: "b", state: workflow.JobFailed}, "a"},
		{"changes requested", nil, seedJob{id: "b", state: workflow.JobSucceeded, result: blocking}, ""},
		{"approval with P1 severity", nil, seedJob{id: "b", state: workflow.JobSucceeded, result: urgent}, ""},
		{"static-only approval", nil, seedJob{id: "b", state: workflow.JobSucceeded, result: static}, ""},
		{"no-execution seat", nil, seedJob{id: "b", state: workflow.JobSucceeded, noExecution: true, result: approved()}, ""},
		{"review still running", nil, seedJob{id: "b", state: workflow.JobRunning}, ""},
		{"post-merge review exists", nil, seedJob{id: "b", state: workflow.JobSucceeded, postMerge: true, result: blocking}, ""},
		{"approval with an open P1 finding", nil, seedJob{id: "b", state: workflow.JobSucceeded, result: openP1}, ""},
		{"newest verdict is a skip", nil, seedJob{id: "b", state: workflow.JobSucceeded, result: skipped}, ""},
		// #2873 round 5: a newer clean approval does not outvote another
		// reviewer's open P1 at the same head.
		{"older open P1 under a newer approval", openP1, seedJob{id: "b", state: workflow.JobSucceeded, result: approved()}, ""},
		{"older changes requested under a newer approval", blocking, seedJob{id: "b", state: workflow.JobSucceeded, result: approved()}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, store, head := reviewRouterHome(t)
			ctx := context.Background()
			older := approved()
			if tc.older != nil {
				older = tc.older
			}
			for _, job := range []seedJob{{id: "a", state: workflow.JobSucceeded, result: older}, tc.newer} {
				payload := workflow.JobPayload{Repo: "owner/repo", PullRequest: 12, HeadSHA: head, ReviewPurpose: "code", PostMergeReview: job.postMerge, ReviewNoExecution: job.noExecution, Result: job.result}
				encoded, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.CreateJob(ctx, db.Job{ID: job.id, Agent: "reviewer", Type: "review", Repo: "owner/repo", PullRequest: 12, State: string(job.state), Payload: string(encoded)}); err != nil {
					t.Fatal(err)
				}
			}
			source, err := preMergeVerdictAtHead(ctx, store, "owner/repo", 12, head, "code", "")
			if err != nil {
				t.Fatal(err)
			}
			if source.ID != tc.want {
				t.Fatalf("source = %q, want %q", source.ID, tc.want)
			}
		})
	}
}
