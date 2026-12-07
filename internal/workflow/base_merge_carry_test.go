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
				ModesProven:  true,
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
	var carriedHooks []CarriedApproval
	engine.ApprovalCarried = func(_ context.Context, repo string, pullRequest int, carried CarriedApproval) {
		if repo != "gitmoot/gitmoot" || pullRequest != 1678 {
			t.Errorf("ApprovalCarried(%s#%d), want gitmoot/gitmoot#1678", repo, pullRequest)
		}
		carriedHooks = append(carriedHooks, carried)
	}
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
	// No review settles at head-two, so the carry itself must refresh its
	// gitmoot/review-level status.
	if len(carriedHooks) == 0 {
		t.Fatal("ApprovalCarried was never called; head-two's review-level status would stay stale")
	}
	for _, hook := range carriedHooks {
		if hook.Head != "head-two" || hook.Approval.JobID != "prior-review" {
			t.Fatalf("ApprovalCarried got %+v, want head-two carried by prior-review", hook)
		}
	}
}

// #2977 fail-closed controls: whenever the carry is not proven, the head gets
// a review of its own exactly as before.
func TestNativeFollowUpReviewsWhenApprovalCannotCarry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  AgentResult
		changed []string
		apiOnly bool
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
		{
			// The compare API omits file modes, so it cannot prove an
			// executable-bit change did not ride in with the base merge.
			name:    "own patch compared without file modes",
			result:  AgentResult{Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."}},
			apiOnly: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, engine := reviewRefanoutFixture(t)
			insertPriorReviewResult(t, store, "prior-review", "head-one", tc.result)
			scope := baseMergeOnlyScope(tc.changed...)
			engine.ReviewChangedFiles = scope
			if tc.apiOnly {
				engine.ReviewChangedFiles = func(ctx context.Context, repo string, pr int, base, prev, head string) (ReviewScopeDiff, error) {
					diff, err := scope(ctx, repo, pr, base, prev, head)
					diff.ModesProven = false
					return diff, err
				}
			}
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

// #2977 r1: the base merge can touch an answered finding's relevance key
// without moving the pull request's own patch, and only a review at the new
// head discharges a ledger obligation there, so an open blocking finding
// stops the carry and the head is reviewed.
func TestNativeFollowUpReviewsWhenTheLedgerHoldsTheHead(t *testing.T) {
	ctx := context.Background()
	store, engine := reviewRefanoutFixture(t)
	insertPriorReviewResult(t, store, "prior-review", "head-one", AgentResult{
		Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
	})
	// An open P1 from an earlier round (the store requires a full hex head).
	if _, err := store.RecordReviewFindingObservation(ctx, db.ReviewFindingObservation{
		Repo: "gitmoot/gitmoot", PullRequest: 1678, HeadSHA: strings.Repeat("a", 40), ObserverJob: "earlier-review",
		State: db.FindingOpen, Severity: "P1", RoundLabel: "F-1", Title: "unfixed defect",
		File: "own/y.go", EvidenceKind: db.EvidenceExecuted,
		ExecutedCommands: []string{"go test ./own/ -> FAIL"}, ExecutedCount: 1,
	}); err != nil {
		t.Fatalf("seed observation: %v", err)
	}
	engine.ReviewChangedFiles = baseMergeOnlyScope()
	engine.MergeGate = &fakeMergeGate{decision: MergeDecision{Deferred: true}}

	if err := engine.HandlePullRequestOpened(ctx, reviewRefanoutEvent("head-two")); err != nil {
		t.Fatalf("HandlePullRequestOpened: %v", err)
	}
	jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 {
		t.Fatalf("review jobs = %d, want prior-review plus a review at head-two for the ledger obligation", len(jobs))
	}
	if heads := carriedEventHeads(t, store, "prior-review"); len(heads) != 0 {
		t.Fatalf("carried events = %v, want none while the ledger holds head-two", heads)
	}
}

// #2977 r1: a review at the head decides it in any state. A cancelled review
// there is a refusal the merge gate keeps, so a recorded carry must not hide it.
func TestReviewApprovalAtHeadOrCarriedDefersToACancelledReviewAtTheHead(t *testing.T) {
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
	encoded, err := marshalPayload(JobPayload{
		Repo: "gitmoot/gitmoot", Branch: "task-1678", PullRequest: 1678, HeadSHA: "head-two", TaskID: "task-1678",
		ReviewRound: "review-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	seedMergeGateFixtureAgent(t, store, "audit")
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID: "cancelled-at-two", Agent: "audit", Type: "review", State: string(JobCancelled), Payload: encoded,
	}, db.JobEvent{Kind: string(JobCancelled), Message: "cancelled"}); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
	if err != nil {
		t.Fatal(err)
	}
	approval, err := ReviewApprovalAtHeadOrCarried(ctx, jobs, "gitmoot/gitmoot", 1678, "head-two", "", store.ListJobEvents)
	if err != nil {
		t.Fatal(err)
	}
	if approval.Approved || approval.CarriedFrom != "" {
		t.Fatalf("head-two = %+v, want unapproved: its own cancelled review decides it", approval)
	}
}

// carriedGateFixture is a pull request whose head-two is a base-merge-only
// descendant of head-one, implemented by "implementer", with reviews at
// head-one and green CI unless the caller changes gh.
func carriedGateFixture(t *testing.T, reviews ...db.Job) (*db.Store, *fakeMergeGateGitHub, PolicyMergeGate) {
	t.Helper()
	store := openEngineStore(t)
	base := JobPayload{Repo: "gitmoot/gitmoot", Branch: "task-9", PullRequest: 9, TaskID: "task-9"}
	implement := base
	implement.Result = &AgentResult{Decision: "implemented", Summary: "implemented"}
	insertCompletedJob(t, store, db.Job{ID: "implement-job", Agent: "implementer", Type: "implement"}, implement)
	for _, review := range reviews {
		payload, err := DecodeJobPayload(review)
		if err != nil {
			t.Fatal(err)
		}
		review.Payload = ""
		insertCompletedJob(t, store, review, payload)
	}
	mergeable := true
	gh := &fakeMergeGateGitHub{
		pr: github.PullRequest{
			Number: 9, State: "open", HeadRef: "task-9", BaseRef: "main",
			HeadSHA: "head-two", Mergeable: &mergeable,
		},
		status:      github.CombinedStatus{State: "success", Statuses: []github.CommitStatus{{Context: "ci", State: "success"}}},
		checks:      []github.PullRequestCheck{{Name: "ci", Bucket: "pass", State: "SUCCESS"}},
		mergeResult: github.MergeResult{Merged: true, SHA: "merge123"},
	}
	gate := PolicyMergeGate{
		AutoMerge: true, Store: store, GitHub: gh, Git: &fakeMergeGateGit{clean: true},
		ReviewChangedFiles: baseMergeOnlyScope(),
	}
	return store, gh, gate
}

// carriedGateReview is a succeeded review job at head-one for carriedGateFixture.
func carriedGateReview(t *testing.T, id, agent, round string, result AgentResult) db.Job {
	t.Helper()
	encoded, err := marshalPayload(JobPayload{
		Repo: "gitmoot/gitmoot", Branch: "task-9", PullRequest: 9, TaskID: "task-9",
		HeadSHA: "head-one", ReviewRound: round, Result: &result,
	})
	if err != nil {
		t.Fatal(err)
	}
	return db.Job{ID: id, Agent: agent, Type: "review", Payload: encoded}
}

// #2977 r1: a skipped or neutral check counts as reported CI, but it built and
// tested nothing, and nobody reviewed the tree the base merge produced. A
// carried approval needs at least one check that actually ran and passed.
func TestPolicyMergeGateCarriedApprovalNeedsASucceededCheck(t *testing.T) {
	ctx := context.Background()
	_, gh, gate := carriedGateFixture(t, carriedGateReview(t, "review-job", "alpha-reviewer", "review-1", AgentResult{
		Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
	}))
	gh.status = github.CombinedStatus{}
	gh.checks = []github.PullRequestCheck{{Name: "ci", Bucket: "skipping", State: "SKIPPED"}}
	decision, err := gate.Evaluate(ctx, MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 9, TaskID: "task-9"})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if decision.Merged || len(gh.merges) != 0 {
		t.Fatalf("decision = %+v merges = %+v; a carried approval merged on a skipped check alone", decision, gh.merges)
	}
	if !strings.Contains(decision.Reason.Render(), "no successful external CI result") {
		t.Fatalf("reason = %q, want the missing successful CI named", decision.Reason.Render())
	}
}

// #2977 r1: CI ran on head-two, so head-two is the tree that must land. The
// #1865 behind-base exemption would merge it onto a base that moved again,
// producing a tree neither CI nor a review saw.
func TestPolicyMergeGateCarriedApprovalDoesNotMergeBehindBase(t *testing.T) {
	ctx := context.Background()
	_, gh, gate := carriedGateFixture(t, carriedGateReview(t, "review-job", "alpha-reviewer", "review-1", AgentResult{
		Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
	}))
	gh.compare = github.CompareResult{Status: "diverged", BehindBy: 4, AheadBy: 2}
	gh.strictKnown = true
	gh.strictBase = false
	decision, err := gate.Evaluate(ctx, MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 9, TaskID: "task-9"})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if decision.Merged || len(gh.merges) != 0 {
		t.Fatalf("decision = %+v merges = %+v; a carried head behind its base merged", decision, gh.merges)
	}
}

// #2977 r1: the carry must rest on ONE review that is both tested and
// independent. Here the tested approval is the implementer's own (round 1)
// and the later independent approval (round 2, same head) ran no tests, so
// nothing carries and head-two stays bound to a review of its own.
func TestPolicyMergeGateCarryNeedsOneTestedIndependentApproval(t *testing.T) {
	ctx := context.Background()
	store, gh, gate := carriedGateFixture(t,
		carriedGateReview(t, "self-review", "implementer", "review-1", AgentResult{
			Decision: "approved", Summary: "mine", TestsRun: []string{"go test ./..."},
		}),
		carriedGateReview(t, "independent-review", "alpha-reviewer", "review-2", AgentResult{
			Decision: "approved", Summary: "ok",
		}),
	)
	setMergeGateJobTimestamps(t, store, "self-review", "2026-12-07 10:00:00")
	setMergeGateJobTimestamps(t, store, "independent-review", "2026-12-07 11:00:00")
	decision, err := gate.Evaluate(ctx, MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 9, TaskID: "task-9"})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if decision.Merged || len(gh.merges) != 0 {
		t.Fatalf("decision = %+v merges = %+v; tests from a self-review and independence from an untested one merged", decision, gh.merges)
	}
	for _, id := range []string{"self-review", "independent-review"} {
		if heads := carriedEventHeads(t, store, id); len(heads) != 0 {
			t.Fatalf("carried events on %s = %v, want none", id, heads)
		}
	}
}

// #2977 r2: a review at the new head of ANY purpose, a split-review part
// included, decides that head, so the carry is not recorded over it and the
// normal review path stays in charge.
func TestNativeFollowUpDoesNotCarryOverAPartReviewAtTheHead(t *testing.T) {
	ctx := context.Background()
	store, engine := reviewRefanoutFixture(t)
	insertPriorReviewResult(t, store, "prior-review", "head-one", AgentResult{
		Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
	})
	insertCompletedJob(t, store, db.Job{ID: "part-at-two", Agent: "audit", Type: "review"}, JobPayload{
		Repo: "gitmoot/gitmoot", Branch: "task-1678", PullRequest: 1678, HeadSHA: "head-two", TaskID: "task-1678",
		ReviewRound: "review-2", ReviewPart: "api",
		Result: &AgentResult{Decision: "approved", Summary: "part ok", TestsRun: []string{"go test ./api/"}},
	})
	engine.ReviewChangedFiles = baseMergeOnlyScope()
	engine.MergeGate = &fakeMergeGate{decision: MergeDecision{Deferred: true}}
	if err := engine.HandlePullRequestOpened(ctx, reviewRefanoutEvent("head-two")); err != nil {
		t.Fatalf("HandlePullRequestOpened: %v", err)
	}
	if heads := carriedEventHeads(t, store, "prior-review"); len(heads) != 0 {
		t.Fatalf("carried events = %v, want none over a review at head-two", heads)
	}
}

// #2977 r2: a recorded carry is read without git, so it must not outlive a
// newer externally driven headless objection that a fresh proof would honor.
func TestReviewApprovalAtHeadOrCarriedDropsACarryANewerHeadlessObjectionVoids(t *testing.T) {
	ctx := context.Background()
	store, _ := reviewRefanoutFixture(t)
	insertPriorReviewResult(t, store, "prior-review", "head-one", AgentResult{
		Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
	})
	setMergeGateJobTimestamps(t, store, "prior-review", "2026-12-07 10:00:00")
	if err := recordCarriedApproval(ctx, store, CarriedApproval{
		Head: "head-two", PriorHead: "head-one", MergeBase: "mb-two",
		Approval: HeadApproval{Approved: true, JobID: "prior-review"},
	}); err != nil {
		t.Fatal(err)
	}
	read := func() HeadApproval {
		t.Helper()
		jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
		if err != nil {
			t.Fatal(err)
		}
		approval, err := ReviewApprovalAtHeadOrCarried(ctx, jobs, "gitmoot/gitmoot", 1678, "head-two", "", store.ListJobEvents)
		if err != nil {
			t.Fatal(err)
		}
		return approval
	}
	if got := read(); !got.Approved {
		t.Fatalf("control: head-two = %+v, want the recorded carry", got)
	}
	encoded, err := marshalPayload(JobPayload{
		Repo: "gitmoot/gitmoot", PullRequest: 1678, TaskID: "task-1678",
		Result: &AgentResult{Decision: "changes_requested", Summary: "broken", Severity: "P1", TestsRun: []string{"go test ./..."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	seedMergeGateFixtureAgent(t, store, "outside")
	if err := store.CreateExternallyDrivenJobWithEvent(ctx, db.Job{
		ID: "headless-objection", Agent: "outside", Type: "review", State: string(JobSucceeded), Payload: encoded,
	}, db.JobEvent{Kind: string(JobSucceeded), Message: "done"}); err != nil {
		t.Fatal(err)
	}
	setMergeGateJobTimestamps(t, store, "headless-objection", "2026-12-07 11:00:00")
	if got := read(); got.Approved {
		t.Fatalf("head-two = %+v, want unapproved after a newer headless objection", got)
	}
}

// #2977 r2: when several tested approvals sit at the proven head, the gate
// accepts the carry on any eligible (latest-round, independent) one, not only
// on whichever the proof happened to name.
func TestPolicyMergeGateCarryUsesAnEligibleTestedApproval(t *testing.T) {
	ctx := context.Background()
	store, _, gate := carriedGateFixture(t,
		carriedGateReview(t, "a-older-review", "alpha-reviewer", "review-1", AgentResult{
			Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
		}),
		carriedGateReview(t, "b-newer-review", "beta-reviewer", "review-2", AgentResult{
			Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
		}),
	)
	setMergeGateJobTimestamps(t, store, "a-older-review", "2026-12-07 10:00:00")
	setMergeGateJobTimestamps(t, store, "b-newer-review", "2026-12-07 11:00:00")
	decision, err := gate.Evaluate(ctx, MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 9, TaskID: "task-9"})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if decision.LeaveOpen || !(decision.Ready || decision.Merged) {
		t.Fatalf("decision = %+v (%s), want the carry accepted on the eligible newer approval", decision, decision.Reason.Render())
	}
}

// #2977 r2: a carry the gate proves, or a native status post that failed,
// must not leave the head waiting on a stale pending gitmoot/review-level:
// the gate re-posts it before reading CI, and only while it is not success.
func TestPolicyMergeGateReconcilesAStaleCarriedReviewLevel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		calls int
	}{
		{name: "pending status is re-posted", state: "pending", calls: 1},
		{name: "success status is left alone", state: "success", calls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			_, gh, gate := carriedGateFixture(t, carriedGateReview(t, "review-job", "alpha-reviewer", "review-1", AgentResult{
				Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
			}))
			gh.status = github.CombinedStatus{State: tc.state, Statuses: []github.CommitStatus{
				{Context: "ci", State: "success"},
				{Context: ReviewLevelStatusContext, State: tc.state},
			}}
			var calls []CarriedApproval
			gate.ApprovalCarried = func(_ context.Context, repo string, pullRequest int, carried CarriedApproval) {
				if repo != "gitmoot/gitmoot" || pullRequest != 9 {
					t.Errorf("ApprovalCarried(%s#%d), want gitmoot/gitmoot#9", repo, pullRequest)
				}
				calls = append(calls, carried)
			}
			if _, err := gate.Evaluate(ctx, MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 9, TaskID: "task-9"}); err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if len(calls) != tc.calls {
				t.Fatalf("ApprovalCarried calls = %d, want %d", len(calls), tc.calls)
			}
			if tc.calls > 0 && (calls[0].Head != "head-two" || calls[0].Approval.JobID != "review-job") {
				t.Fatalf("ApprovalCarried got %+v, want head-two carried by review-job", calls[0])
			}
		})
	}
}
