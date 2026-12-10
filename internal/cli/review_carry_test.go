package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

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
	openP1.Severity, openP1.Findings = "P3", []json.RawMessage{json.RawMessage(`{"severity":"P1","title":"nil map write","trigger":"POST /sync on cold start"}`)}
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

// #2873 round 6: the attach decision reads every review at the head, whatever
// its purpose or part, so a whole-head request cannot hide a split review's
// objection, and anything it cannot place refuses.
func TestPostMergeAttachVerdictCountsEveryReviewAtTheHead(t *testing.T) {
	const head = "1111111111111111111111111111111111111111"
	job := func(t *testing.T, id, state, jobHead, purpose, part string, result *workflow.AgentResult) db.Job {
		t.Helper()
		encoded, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", PullRequest: 12, HeadSHA: jobHead, ReviewPurpose: purpose, ReviewPart: part, Result: result})
		if err != nil {
			t.Fatal(err)
		}
		return db.Job{ID: id, Agent: "reviewer", Type: "review", State: state, Payload: string(encoded)}
	}
	approved := &workflow.AgentResult{Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."}, Evidence: "executed"}
	openP1 := &workflow.AgentResult{Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."}, Evidence: "executed",
		Severity: "P3", Findings: []json.RawMessage{json.RawMessage(`{"severity":"P1","title":"nil map write","trigger":"POST /sync on cold start"}`)}}
	blocking := &workflow.AgentResult{Decision: "changes_requested", Severity: "P2", Summary: "no", TestsRun: []string{"go test ./..."}, Evidence: "executed"}
	succeeded, running, failed := string(workflow.JobSucceeded), string(workflow.JobRunning), string(workflow.JobFailed)
	for _, tc := range []struct {
		name  string
		other func(t *testing.T) db.Job
		want  bool
	}{
		{"split part with an open P1", func(t *testing.T) db.Job { return job(t, "b", succeeded, head, "code", "parser", openP1) }, false},
		{"another purpose requesting changes", func(t *testing.T) db.Job { return job(t, "b", succeeded, head, "security", "", blocking) }, false},
		{"split part still running", func(t *testing.T) db.Job { return job(t, "b", running, head, "code", "parser", nil) }, false},
		{"payload that does not decode", func(t *testing.T) db.Job {
			return db.Job{ID: "b", Agent: "reviewer", Type: "review", State: succeeded, Payload: "{not json"}
		}, false},
		{"objection at another head", func(t *testing.T) db.Job {
			return job(t, "b", succeeded, "2222222222222222222222222222222222222222", "code", "", blocking)
		}, true},
		{"clean split part", func(t *testing.T) db.Job { return job(t, "b", succeeded, head, "code", "parser", approved) }, true},
		// #2873 round 7: a review that failed after finding a defect still
		// reports it; one that failed with nothing to say is ignored.
		{"failed review with an open P1", func(t *testing.T) db.Job { return job(t, "b", failed, head, "code", "parser", openP1) }, false},
		{"failed review with no findings", func(t *testing.T) db.Job { return job(t, "b", failed, head, "code", "parser", nil) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobs := []db.Job{tc.other(t), job(t, "a", succeeded, head, "code", "", approved)}
			source, ok := postMergeAttachVerdict(jobs, "a", head)
			if ok != tc.want || (ok && source.ID != "a") {
				t.Fatalf("attach = %v (%q), want %v", ok, source.ID, tc.want)
			}
		})
	}
}

// #2873 rounds 6 and 7: the attach decision is re-made under the
// subscription's write lock, so a review that starts, or a post-merge claim
// taken before its job exists, after the selection stops the attach and
// nothing is committed.
func TestFinishPostMergeAttachRechecksEligibilityAtCommit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after func(t *testing.T, store *db.Store, head string)
	}{
		{"a review starts", func(t *testing.T, store *db.Store, head string) {
			encoded, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", PullRequest: 12, HeadSHA: head, ReviewPurpose: "code", ReviewPart: "parser"})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateJob(context.Background(), db.Job{ID: "b", Agent: "reviewer", Type: "review", Repo: "owner/repo", PullRequest: 12, State: string(workflow.JobRunning), Payload: string(encoded)}); err != nil {
				t.Fatal(err)
			}
		}},
		{"a post-merge claim is taken", func(t *testing.T, store *db.Store, head string) {
			key, err := db.ReviewRequestSubjectKey("owner/repo", 12, head, db.ReviewRequestPurpose("code", true, ""))
			if err != nil {
				t.Fatal(err)
			}
			if _, claimed, err := store.ClaimReviewRequest(context.Background(), key, "post-merge-job", db.ReviewRequestPurpose("code", true, ""), "other", db.ReviewRequestOwner{}); err != nil || !claimed {
				t.Fatalf("claim = %v (%v)", claimed, err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, store, head := reviewRouterHome(t)
			ctx := context.Background()
			encoded, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", PullRequest: 12, HeadSHA: head, ReviewPurpose: "code",
				Result: &workflow.AgentResult{Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."}, Evidence: "executed"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateJob(ctx, db.Job{ID: "a", Agent: "reviewer", Type: "review", Repo: "owner/repo", PullRequest: 12, State: string(workflow.JobSucceeded), Payload: string(encoded)}); err != nil {
				t.Fatal(err)
			}
			source, err := preMergeVerdictAtHead(ctx, store, "owner/repo", 12, head, "code", "")
			if err != nil || source.ID != "a" {
				t.Fatalf("selection = %q (%v), want a", source.ID, err)
			}
			tc.after(t, store, head)
			opts := reviewRequestOptions{role: "joltra", purpose: "code", ttl: time.Hour}
			_, attached, err := finishPostMergeAttach(ctx, store, reviewRequestOutput{Repo: "owner/repo", PullRequest: 12, HeadSHA: head}, source, opts)
			if err != nil || attached {
				t.Fatalf("attach = %v (%v), want not attached", attached, err)
			}
			for _, state := range []string{db.AwaitedFactStateWaiting, db.AwaitedFactStateSatisfied} {
				facts, err := store.ListAwaitedFacts(ctx, "joltra", state)
				if err != nil {
					t.Fatal(err)
				}
				if len(facts) != 0 {
					t.Fatalf("%s facts = %+v, want none committed", state, facts)
				}
			}
		})
	}
}

// #2873 round 6 P1, through the command: a whole-head post-merge request does
// not attach to a clean approval while a split review of the same head holds
// an open P1.
func TestReviewRequestPostMergeDoesNotHideASplitReviewObjection(t *testing.T) {
	home, store, head := reviewRouterHome(t)
	ctx := context.Background()
	base := []string{"--repo", "owner/repo", "--pr", "12", "--head", head, "--branch", "feature/review", "--home", home, "--json", "--role", "joltra"}
	preMerge, failure := runReviewRequestJSON(t, base...)
	if failure != "" {
		t.Fatal(failure)
	}
	saveReviewRouterVerdictWith(t, store, preMerge.JobID, "approved", []string{"rename helper"})
	encoded, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", PullRequest: 12, HeadSHA: head, ReviewPurpose: "code", ReviewPart: "parser",
		Result: &workflow.AgentResult{Decision: "approved", Severity: "P3", Summary: "ok", TestsRun: []string{"go test ./..."}, Evidence: "executed",
			Findings: []json.RawMessage{json.RawMessage(`{"severity":"P1","title":"nil map write","trigger":"POST /sync on cold start"}`)}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateJob(ctx, db.Job{ID: "split-parser", Agent: "reviewer", Type: "review", Repo: "owner/repo", PullRequest: 12, State: string(workflow.JobSucceeded), Payload: string(encoded)}); err != nil {
		t.Fatal(err)
	}
	postMerge, failure := runReviewRequestJSON(t, append(append([]string{}, base...), "--post-merge")...)
	if failure != "" {
		t.Fatal(failure)
	}
	if postMerge.PreMergeReview != "" || postMerge.State == reviewRequestVerdictExists {
		t.Fatalf("post-merge request = %+v, want its own review while the split review's P1 is open", postMerge)
	}
}
