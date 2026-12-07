package workflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
)

// baseMergeOnlyScope answers head-one..head-two as a base merge that left
// the pull request's own change patch-identical, and refuses any other range.
func baseMergeOnlyScope(changed ...string) func(context.Context, string, int, string, string, string) (ReviewScopeDiff, error) {
	return func(_ context.Context, _ string, _ int, _ string, prev, head string) (ReviewScopeDiff, error) {
		if prev == "head-one" && head == "head-two" {
			return ReviewScopeDiff{
				ChangedFiles: changed,
				MergeBase:    "mb-two",
				BaseMoved:    true,
				OwnFiles:     []string{"own/y.go"},
			}, nil
		}
		return ReviewScopeDiff{}, ReviewScopeUnavailableError{Reason: "not ancestor"}
	}
}

func carriedEventHeads(t *testing.T, store *db.Store, jobID string) []string {
	t.Helper()
	events, err := store.ListJobEvents(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	var heads []string
	for _, event := range events {
		if event.Kind == ApprovalCarriedEventKind {
			heads = append(heads, carriedApprovalEventHead(event.Message))
		}
	}
	return heads
}

// #2977: a head that only merged the base branch into an approved head, with
// the pull request's own patches unchanged, keeps the approval: no review is
// dispatched, the carry is recorded once on the approving review and on the
// task, and the merge gate runs for the new head (which checks its CI).
func TestNativeFollowUpCarriesApprovalAcrossBaseMergeOnlyHead(t *testing.T) {
	ctx := context.Background()
	store, engine := reviewRefanoutFixture(t)
	insertPriorReviewResult(t, store, "prior-review", "head-one", AgentResult{
		Decision: "approved",
		Summary:  "looks right",
		Evidence: EvidenceExecuted,
		TestsRun: []string{"go test ./..."},
	})
	engine.ReviewChangedFiles = baseMergeOnlyScope()
	gate := &fakeMergeGate{decision: MergeDecision{Deferred: true}}
	engine.MergeGate = gate

	for poll := 0; poll < 2; poll++ {
		if err := engine.HandlePullRequestOpened(ctx, reviewRefanoutEvent("head-two")); err != nil {
			t.Fatalf("HandlePullRequestOpened poll %d: %v", poll, err)
		}
	}
	jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != "prior-review" {
		t.Fatalf("review jobs = %+v, want only prior-review (the approval carries)", jobs)
	}
	if heads := carriedEventHeads(t, store, "prior-review"); len(heads) != 1 || heads[0] != "head-two" {
		t.Fatalf("carried events = %v, want one for head-two", heads)
	}
	events, err := store.ListTaskEvents(ctx, "task-1678")
	if err != nil {
		t.Fatal(err)
	}
	skipped := 0
	for _, event := range events {
		if event.Kind == ReviewSkippedCarriedApprovalEventKind {
			skipped++
			if !strings.Contains(event.Reason, "approved head head-one (merge base mb-two)") {
				t.Fatalf("task event reason = %q, want the approved head and merge base", event.Reason)
			}
		}
	}
	if skipped != 1 {
		t.Fatalf("%s task events = %d, want 1 across two polls", ReviewSkippedCarriedApprovalEventKind, skipped)
	}
	if len(gate.requests) != 2 || gate.requests[0].HeadSHA != "head-two" {
		t.Fatalf("merge gate requests = %+v, want the carried head evaluated on each poll", gate.requests)
	}
	approval, err := ReviewApprovalAtHeadOrCarried(ctx, jobs, "gitmoot/gitmoot", 1678, "head-two", "", store.ListJobEvents)
	if err != nil {
		t.Fatal(err)
	}
	if !approval.Approved || approval.JobID != "prior-review" || approval.CarriedFrom != "head-one" {
		t.Fatalf("approval at head-two = %+v, want carried from head-one by prior-review", approval)
	}
}

// #2977 fail-closed controls: whenever the carry is not proven, the head gets
// a review of its own exactly as before.
func TestNativeFollowUpReviewsWhenApprovalCannotCarry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  AgentResult
		changed []string
	}{
		{
			name:    "own patch changed",
			result:  AgentResult{Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."}},
			changed: []string{"own/y.go"},
		},
		{
			name:   "approval ran no tests",
			result: AgentResult{Decision: "approved", Summary: "ok"},
		},
		{
			name:   "prior verdict is not an approval",
			result: AgentResult{Decision: "changes_requested", Summary: "fix it", TestsRun: []string{"go test ./..."}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, engine := reviewRefanoutFixture(t)
			insertPriorReviewResult(t, store, "prior-review", "head-one", tc.result)
			engine.ReviewChangedFiles = baseMergeOnlyScope(tc.changed...)
			engine.MergeGate = &fakeMergeGate{decision: MergeDecision{Deferred: true}}

			if err := engine.HandlePullRequestOpened(ctx, reviewRefanoutEvent("head-two")); err != nil {
				t.Fatalf("HandlePullRequestOpened: %v", err)
			}
			jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
			if err != nil {
				t.Fatal(err)
			}
			if len(jobs) != 2 {
				t.Fatalf("review jobs = %d, want prior-review plus a new review at head-two", len(jobs))
			}
			if heads := carriedEventHeads(t, store, "prior-review"); len(heads) != 0 {
				t.Fatalf("carried events = %v, want none", heads)
			}
		})
	}
}

// The recorded carry approves only the head it names, and a review at the
// head itself always decides that head.
func TestReviewApprovalAtHeadOrCarriedReadsOnlyTheRecordedHead(t *testing.T) {
	ctx := context.Background()
	store, _ := reviewRefanoutFixture(t)
	insertPriorReviewResult(t, store, "prior-review", "head-one", AgentResult{
		Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
	})
	if err := recordCarriedApproval(ctx, store, CarriedApproval{
		Head: "head-two", PriorHead: "head-one", MergeBase: "mb-two",
		Approval: HeadApproval{Approved: true, JobID: "prior-review"},
	}); err != nil {
		t.Fatal(err)
	}
	read := func(head string) HeadApproval {
		t.Helper()
		jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
		if err != nil {
			t.Fatal(err)
		}
		approval, err := ReviewApprovalAtHeadOrCarried(ctx, jobs, "gitmoot/gitmoot", 1678, head, "", store.ListJobEvents)
		if err != nil {
			t.Fatal(err)
		}
		return approval
	}
	if got := read("head-two"); !got.Approved || got.CarriedFrom != "head-one" {
		t.Fatalf("head-two = %+v, want carried approval", got)
	}
	if got := read("head-three"); got.Approved {
		t.Fatalf("head-three = %+v, want unapproved: no carry names it", got)
	}
	insertCompletedJob(t, store, db.Job{ID: "review-at-two", Agent: "audit", Type: "review"}, JobPayload{
		Repo: "gitmoot/gitmoot", Branch: "task-1678", PullRequest: 1678, HeadSHA: "head-two", TaskID: "task-1678",
		ReviewRound: "review-2",
		Result:      &AgentResult{Decision: "changes_requested", Summary: "base merge broke it", Severity: "P1"},
	})
	if got := read("head-two"); got.Approved {
		t.Fatalf("head-two after its own objection = %+v, want unapproved", got)
	}
}

// The native merge gate accepts an approval carried across a base merge at a
// head with real green CI, and still refuses it when the own patch moved.
func TestPolicyMergeGateAcceptsApprovalCarriedAcrossBaseMerge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed []string
		carried bool
	}{
		{name: "patch-identical", carried: true},
		{name: "own patch moved", changed: []string{"own/y.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := openEngineStore(t)
			base := JobPayload{Repo: "gitmoot/gitmoot", Branch: "task-9", PullRequest: 9, TaskID: "task-9"}
			implement := base
			implement.Result = &AgentResult{Decision: "implemented", Summary: "implemented"}
			insertCompletedJob(t, store, db.Job{ID: "implement-job", Agent: "implementer", Type: "implement"}, implement)
			review := base
			review.HeadSHA = "head-one"
			review.Result = &AgentResult{Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."}}
			insertCompletedJob(t, store, db.Job{ID: "review-job", Agent: "alpha-reviewer", Type: "review"}, review)

			mergeable := true
			gh := &fakeMergeGateGitHub{
				pr: github.PullRequest{
					Number: 9, State: "open", HeadRef: "task-9", BaseRef: "main",
					HeadSHA: "head-two", Mergeable: &mergeable,
				},
				status: github.CombinedStatus{State: "success", Statuses: []github.CommitStatus{{Context: "ci", State: "success"}}},
				checks: []github.PullRequestCheck{{Name: "ci", Bucket: "pass", State: "SUCCESS"}},
			}
			gate := PolicyMergeGate{
				AutoMerge: true, Store: store, GitHub: gh, Git: &fakeMergeGateGit{clean: true},
				ReviewChangedFiles: baseMergeOnlyScope(tc.changed...),
			}
			decision, err := gate.Evaluate(ctx, MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 9, TaskID: "task-9"})
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			heads := carriedEventHeads(t, store, "review-job")
			if tc.carried {
				if decision.LeaveOpen || !(decision.Ready || decision.Merged) {
					t.Fatalf("decision = %+v (%s), want the carried approval to pass", decision, decision.Reason.Render())
				}
				if len(heads) != 1 || heads[0] != "head-two" {
					t.Fatalf("carried events = %v, want one for head-two", heads)
				}
				return
			}
			if !decision.LeaveOpen || !strings.Contains(decision.Reason.Render(), "bound to") {
				t.Fatalf("decision = %+v (%s), want the head-bound refusal", decision, decision.Reason.Render())
			}
			if len(heads) != 0 {
				t.Fatalf("carried events = %v, want none", heads)
			}
		})
	}
}

// Nobody reviewed the tree a base merge produced, so a carried approval needs
// real CI on it: a head that reports none past the grace window stays open
// and gets no synthetic gitmoot/ci success.
func TestPolicyMergeGateCarriedApprovalNeedsRealCI(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)
	base := JobPayload{Repo: "gitmoot/gitmoot", Branch: "task-9", PullRequest: 9, TaskID: "task-9"}
	implement := base
	implement.Result = &AgentResult{Decision: "implemented", Summary: "implemented"}
	insertCompletedJob(t, store, db.Job{ID: "implement-job", Agent: "implementer", Type: "implement"}, implement)
	review := base
	review.HeadSHA = "head-one"
	review.Result = &AgentResult{Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."}}
	insertCompletedJob(t, store, db.Job{ID: "review-job", Agent: "alpha-reviewer", Type: "review"}, review)

	mergeable := true
	gh := &fakeMergeGateGitHub{
		pr: github.PullRequest{
			Number: 9, State: "open", HeadRef: "task-9", BaseRef: "main",
			HeadSHA: "head-two", Mergeable: &mergeable,
		},
		noChecks: true,
	}
	start := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	now := start
	gate := PolicyMergeGate{
		AutoMerge: true, Store: store, GitHub: gh, Git: &fakeMergeGateGit{clean: true},
		ReviewChangedFiles: baseMergeOnlyScope(),
		Clock:              func() time.Time { return now },
	}
	request := MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 9, TaskID: "task-9"}
	if _, err := gate.Evaluate(ctx, request); err != nil {
		t.Fatalf("Evaluate first zero observation: %v", err)
	}
	now = start.Add(time.Hour)
	decision, err := gate.Evaluate(ctx, request)
	if err != nil {
		t.Fatalf("Evaluate after grace: %v", err)
	}
	if decision.Merged || len(gh.merges) != 0 || hasStatus(gh.statuses, gitmootNoCIContext, "success") {
		t.Fatalf("decision = %+v statuses = %+v; a carried approval must not merge a head with no CI", decision, gh.statuses)
	}
	if !strings.Contains(decision.Reason.Render(), "carried across a base-branch merge") {
		t.Fatalf("reason = %q, want the carried no-CI condition named", decision.Reason.Render())
	}
}

// A newer verdict on a head the new head does not descend from (the branch
// was force-pushed back past it) is still the pull request's latest word, so
// an older approval on the new head's line does not carry over it.
func TestResolveCarriedApprovalRefusesWhenANewerVerdictIsOffTheLine(t *testing.T) {
	ctx := context.Background()
	store, _ := reviewRefanoutFixture(t)
	insertPriorReviewResult(t, store, "prior-review", "head-one", AgentResult{
		Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
	})
	setMergeGateJobTimestamps(t, store, "prior-review", "2026-12-07 10:00:00")
	isAncestor := func(_ context.Context, ancestor, descendant string) (bool, error) {
		return ancestor == "head-one" && descendant == "head-two", nil
	}
	scope := baseMergeOnlyScope()
	scopeDiff := func(ctx context.Context, prev, head string) (ReviewScopeDiff, error) {
		return scope(ctx, "", 0, "", prev, head)
	}
	resolve := func() bool {
		t.Helper()
		jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
		if err != nil {
			t.Fatal(err)
		}
		_, ok := ResolveCarriedApproval(ctx, jobs, "gitmoot/gitmoot", 1678, "head-two", "", isAncestor, scopeDiff)
		return ok
	}
	if !resolve() {
		t.Fatal("control: the approval at head-one should carry to head-two")
	}
	insertPriorReviewResult(t, store, "off-line-review", "head-x", AgentResult{
		Decision: "changes_requested", Summary: "broken", Severity: "P1", TestsRun: []string{"go test ./..."},
	})
	setMergeGateJobTimestamps(t, store, "off-line-review", "2026-12-07 11:00:00")
	if resolve() {
		t.Fatal("carried over a newer verdict at a head off the new head's line")
	}
}
