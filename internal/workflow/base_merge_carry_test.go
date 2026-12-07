package workflow

import (
	"context"
	"strings"
	"testing"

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
	engine.CarryApprovalAllowed = func(repo string) bool { return repo == "gitmoot/gitmoot" }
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
			engine.CarryApprovalAllowed = func(string) bool { return true }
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

// #2977 r3: the native merge gate never accepts a carried approval, on its own
// poll or on a human merge request: a carried head with green CI is still
// refused as head-bound, so it lands only through a path that tests it.
func TestPolicyMergeGateRefusesACarriedHead(t *testing.T) {
	for _, human := range []bool{false, true} {
		t.Run(map[bool]string{false: "native", true: "human merge request"}[human], func(t *testing.T) {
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
			if err := recordCarriedApproval(ctx, store, CarriedApproval{
				Head: "head-two", PriorHead: "head-one", MergeBase: "mb-two",
				Approval: HeadApproval{Approved: true, JobID: "review-job"},
			}); err != nil {
				t.Fatal(err)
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
			gate := PolicyMergeGate{AutoMerge: true, Store: store, GitHub: gh, Git: &fakeMergeGateGit{clean: true}}
			decision, err := gate.Evaluate(ctx, MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 9, TaskID: "task-9", HumanMergeRequested: human})
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if decision.Merged || decision.Ready || len(gh.merges) != 0 {
				t.Fatalf("decision = %+v merges = %v; the gate must not merge a carried head", decision, gh.merges)
			}
			if !decision.LeaveOpen || !strings.Contains(decision.Reason.Render(), "bound to") {
				t.Fatalf("decision = %+v (%s), want the head-bound refusal", decision, decision.Reason.Render())
			}
		})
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

// The proof re-reads the approved head's own diff itself: the head native
// follow-up last scoped from need not be the approved head, so an own patch
// that moved since the approval refuses the carry however the caller got here.
func TestResolveCarriedApprovalRefusesWhenTheOwnPatchMoved(t *testing.T) {
	ctx := context.Background()
	store, _ := reviewRefanoutFixture(t)
	insertPriorReviewResult(t, store, "prior-review", "head-one", AgentResult{
		Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
	})
	isAncestor := func(_ context.Context, ancestor, descendant string) (bool, error) {
		return ancestor == "head-one" && descendant == "head-two", nil
	}
	jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		changed []string
		want    bool
	}{{want: true}, {changed: []string{"own/y.go"}}} {
		scope := baseMergeOnlyScope(tc.changed...)
		scopeDiff := func(ctx context.Context, prev, head string) (ReviewScopeDiff, error) {
			return scope(ctx, "", 0, "", prev, head)
		}
		if _, ok := ResolveCarriedApproval(ctx, jobs, "gitmoot/gitmoot", 1678, "head-two", "", isAncestor, scopeDiff); ok != tc.want {
			t.Fatalf("own files changed since the approval %v: carried = %v, want %v", tc.changed, ok, tc.want)
		}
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
	engine.CarryApprovalAllowed = func(string) bool { return true }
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
	engine.CarryApprovalAllowed = func(string) bool { return true }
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

// #2977 r3: carries happen only where the native gate never auto-merges. With
// no hook, or a hook that refuses the repository, a base-merge-only head gets
// its own review exactly as before, and no carry is recorded.
func TestNativeFollowUpReviewsWhenCarryIsNotAllowed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		allow func(string) bool
	}{
		{name: "no hook"},
		{name: "auto-merge repository", allow: func(string) bool { return false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, engine := reviewRefanoutFixture(t)
			insertPriorReviewResult(t, store, "prior-review", "head-one", AgentResult{
				Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
			})
			engine.ReviewChangedFiles = baseMergeOnlyScope()
			engine.CarryApprovalAllowed = tc.allow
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

// #2977 r3: one approval can carry to several successive base-merge heads.
// Each head gets its own record, and a replay for a recorded head adds none.
func TestRecordCarriedApprovalKeepsOneRecordPerHead(t *testing.T) {
	ctx := context.Background()
	store, _ := reviewRefanoutFixture(t)
	insertPriorReviewResult(t, store, "prior-review", "head-one", AgentResult{
		Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."},
	})
	carry := func(head string) {
		t.Helper()
		if err := recordCarriedApproval(ctx, store, CarriedApproval{
			Head: head, PriorHead: "head-one", MergeBase: "mb-" + head,
			Approval: HeadApproval{Approved: true, JobID: "prior-review"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	carry("head-two")
	carry("head-three")
	carry("head-two")
	if heads := carriedEventHeads(t, store, "prior-review"); len(heads) != 2 || heads[0] != "head-two" || heads[1] != "head-three" {
		t.Fatalf("carried events = %v, want one each for head-two and head-three", heads)
	}
}
