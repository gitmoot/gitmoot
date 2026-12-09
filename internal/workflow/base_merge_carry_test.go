package workflow

import (
	"context"
	"errors"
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

// testedApproval is an approved, tested whole-head review result.
var testedApproval = AgentResult{Decision: "approved", Summary: "looks right", Evidence: EvidenceExecuted, TestsRun: []string{"go test ./..."}}

// carryPosts records PostReviewLevel calls; fail makes the next post fail.
// retargeted and retargetErr answer PullRequestRetargeted.
type carryPosts struct {
	heads       []string
	fail        bool
	retargeted  bool
	retargetErr error
}

// carryFixture is a pull request (gitmoot/gitmoot#1678) whose head-one holds
// prior-review with result, whose head-two only merged the base branch in,
// and whose repository opted into the carry. posts collects review-level
// posts, and the merge gate records any evaluation.
func carryFixture(t *testing.T, result AgentResult) (*db.Store, Engine, *carryPosts, *fakeMergeGate) {
	t.Helper()
	store, engine := reviewRefanoutFixture(t)
	insertPriorReviewResult(t, store, "prior-review", "head-one", result)
	engine.ReviewChangedFiles = baseMergeOnlyScope()
	engine.CarryApprovalAllowed = func(repo string) bool { return repo == "gitmoot/gitmoot" }
	posts := &carryPosts{}
	engine.PullRequestRetargeted = func(context.Context, string, int) (bool, error) {
		return posts.retargeted, posts.retargetErr
	}
	engine.CarriedStatus = NewCarriedStatusMemo()
	engine.PostReviewLevel = func(_ context.Context, repo string, pullRequest int, head string, jobID string) bool {
		if repo != "gitmoot/gitmoot" || pullRequest != 1678 || jobID != "prior-review" {
			t.Errorf("PostReviewLevel(%s#%d, job %s), want gitmoot/gitmoot#1678 on prior-review", repo, pullRequest, jobID)
		}
		if posts.fail {
			posts.fail = false
			return false
		}
		posts.heads = append(posts.heads, head)
		return true
	}
	gate := &fakeMergeGate{decision: MergeDecision{Deferred: true}}
	engine.MergeGate = gate
	return store, engine, posts, gate
}

// observeHeadTwo is the daemon observing head-two on the pull request.
func observeHeadTwo(t *testing.T, engine Engine) {
	t.Helper()
	if err := engine.CarryApprovalOnObservedHead(context.Background(), "gitmoot/gitmoot", 1678, "main", "head-two"); err != nil {
		t.Fatalf("CarryApprovalOnObservedHead: %v", err)
	}
}

// reconcileHeadTwo is one poll's status reconcile at head-two.
func reconcileHeadTwo(t *testing.T, engine Engine) {
	t.Helper()
	reconcileHeadTwoOn(t, engine, "main")
}

// reconcileHeadTwoOn is one poll's status reconcile at head-two while the
// pull request targets base.
func reconcileHeadTwoOn(t *testing.T, engine Engine, base string) {
	t.Helper()
	if err := engine.ReconcileCarriedApprovalStatus(context.Background(), "gitmoot/gitmoot", 1678, base, "head-two"); err != nil {
		t.Fatalf("ReconcileCarriedApprovalStatus: %v", err)
	}
}

// #2977: the daemon observes a head that only merged the base branch into an
// approved head, with the pull request's own patches unchanged. The approval
// carries: one record on the approving review across repeated observations,
// review-level posted once across repeated polls (GitHub keeps 1,000 statuses
// per SHA and context), and nothing dispatched or merged (the native gate
// never accepts a carried approval).
func TestCarryApprovalOnObservedHeadRecordsTheCarry(t *testing.T) {
	ctx := context.Background()
	store, engine, posts, gate := carryFixture(t, testedApproval)
	for poll := 0; poll < 3; poll++ {
		observeHeadTwo(t, engine)
		reconcileHeadTwo(t, engine)
	}

	jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != "prior-review" {
		t.Fatalf("review jobs = %+v, want only prior-review", jobs)
	}
	if heads := carriedEventHeads(t, store, "prior-review"); len(heads) != 1 || heads[0] != "head-two" {
		t.Fatalf("carried events = %v, want one for head-two", heads)
	}
	if len(gate.requests) != 0 {
		t.Fatalf("merge gate requests = %+v, want none: the carry merges nothing", gate.requests)
	}
	approval, err := ReviewApprovalAtHeadOrCarried(ctx, jobs, "gitmoot/gitmoot", 1678, "head-two", "", store.ListJobEvents)
	if err != nil {
		t.Fatal(err)
	}
	if !approval.Approved || approval.JobID != "prior-review" || approval.CarriedFrom != "head-one" {
		t.Fatalf("approval at head-two = %+v, want carried from head-one by prior-review", approval)
	}
	if len(posts.heads) != 1 || posts.heads[0] != "head-two" {
		t.Fatalf("review-level posts = %v, want exactly one at head-two across three polls", posts.heads)
	}
}

// #2977 r5: a published carry is reconciled on every poll, so whatever voids
// it while the head stands still posts the status again once, without waiting
// for a review to settle; a failed post is retried; and a restarted daemon
// (an empty memo) posts a recorded head once more, then only on change.
func TestReconcileCarriedApprovalStatusPostsOnlyOnChange(t *testing.T) {
	for _, tc := range []struct {
		name string
		void func(t *testing.T, store *db.Store, engine *Engine)
		base string
	}{
		{name: "exact-head review requested", void: func(t *testing.T, store *db.Store, _ *Engine) {
			encoded, err := marshalPayload(JobPayload{
				Repo: "gitmoot/gitmoot", Branch: "task-1678", PullRequest: 1678, HeadSHA: "head-two", TaskID: "task-1678", ReviewRound: "review-2",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateJob(context.Background(), db.Job{ID: "review-at-two", Agent: "audit", Type: "review", State: string(JobQueued), Payload: encoded}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "repository opted out", void: func(_ *testing.T, _ *db.Store, engine *Engine) {
			engine.CarryApprovalAllowed = func(string) bool { return false }
		}},
		// #2979: a retarget after the carry voids it; comparing both heads
		// against the new base cannot see what changed in the reviewed diff.
		{name: "pull request retargeted", void: func(*testing.T, *db.Store, *Engine) {}, base: "release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, engine, posts, _ := carryFixture(t, testedApproval)
			observeHeadTwo(t, engine)
			reconcileHeadTwo(t, engine)
			tc.void(t, store, &engine)
			base := tc.base
			if base == "" {
				base = "main"
			}
			reconcileHeadTwoOn(t, engine, base)
			reconcileHeadTwoOn(t, engine, base)
			if len(posts.heads) != 2 {
				t.Fatalf("review-level posts = %v, want the carry, then one re-post once voided", posts.heads)
			}
		})
	}
	t.Run("failed post is retried", func(t *testing.T) {
		_, engine, posts, _ := carryFixture(t, testedApproval)
		observeHeadTwo(t, engine)
		posts.fail = true
		reconcileHeadTwo(t, engine)
		reconcileHeadTwo(t, engine)
		reconcileHeadTwo(t, engine)
		if len(posts.heads) != 1 {
			t.Fatalf("review-level posts = %v, want one success after the failed try", posts.heads)
		}
	})
	t.Run("restart posts a recorded head once", func(t *testing.T) {
		_, engine, posts, _ := carryFixture(t, testedApproval)
		observeHeadTwo(t, engine)
		reconcileHeadTwo(t, engine)
		engine.CarriedStatus = NewCarriedStatusMemo()
		reconcileHeadTwo(t, engine)
		reconcileHeadTwo(t, engine)
		if len(posts.heads) != 2 {
			t.Fatalf("review-level posts = %v, want one before and one after the restart", posts.heads)
		}
	})
	t.Run("head without a record", func(t *testing.T) {
		_, engine, posts, _ := carryFixture(t, testedApproval)
		engine.CarryApprovalAllowed = func(string) bool { return false }
		observeHeadTwo(t, engine)
		reconcileHeadTwo(t, engine)
		if len(posts.heads) != 0 {
			t.Fatalf("review-level posts = %v, want none", posts.heads)
		}
	})
}

// #2977 fail-closed controls: whenever the repository did not opt in or the
// carry is not proven, nothing is recorded and review-level is not touched.
func TestCarryApprovalOnObservedHeadRefusesUnlessProven(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result AgentResult
		setup  func(t *testing.T, store *db.Store, engine *Engine)
	}{
		{name: "no opt-in hook", setup: func(_ *testing.T, _ *db.Store, engine *Engine) { engine.CarryApprovalAllowed = nil }},
		{name: "repository not opted in", setup: func(_ *testing.T, _ *db.Store, engine *Engine) {
			engine.CarryApprovalAllowed = func(string) bool { return false }
		}},
		{name: "own patch changed", setup: func(_ *testing.T, _ *db.Store, engine *Engine) {
			engine.ReviewChangedFiles = baseMergeOnlyScope("own/y.go")
		}},
		{name: "approval ran no tests", result: AgentResult{Decision: "approved", Summary: "ok"}},
		{name: "prior verdict is not an approval", result: AgentResult{Decision: "changes_requested", Summary: "fix it", TestsRun: []string{"go test ./..."}}},
		{
			// The compare API omits file modes, so it cannot prove an
			// executable-bit change did not ride in with the base merge.
			name: "own patch compared without file modes",
			setup: func(_ *testing.T, _ *db.Store, engine *Engine) {
				scope := baseMergeOnlyScope()
				engine.ReviewChangedFiles = func(ctx context.Context, repo string, pr int, base, prev, head string) (ReviewScopeDiff, error) {
					diff, err := scope(ctx, repo, pr, base, prev, head)
					diff.ModesProven = false
					return diff, err
				}
			},
		},
		{
			// A review at the new head of any purpose, a split-review part
			// included, decides that head.
			name: "part review at the head",
			setup: func(t *testing.T, store *db.Store, _ *Engine) {
				insertCompletedJob(t, store, db.Job{ID: "part-at-two", Agent: "audit", Type: "review"}, JobPayload{
					Repo: "gitmoot/gitmoot", Branch: "task-1678", PullRequest: 1678, HeadSHA: "head-two", TaskID: "task-1678",
					ReviewRound: "review-2", ReviewPart: "api",
					Result: &AgentResult{Decision: "approved", Summary: "part ok", TestsRun: []string{"go test ./api/"}},
				})
			},
		},
		{
			// The base merge can touch an answered finding's relevance key
			// without moving the own patch, and only a review at the new head
			// discharges a ledger obligation there.
			name: "ledger holds the head",
			setup: func(t *testing.T, store *db.Store, _ *Engine) {
				if _, err := store.RecordReviewFindingObservation(context.Background(), db.ReviewFindingObservation{
					Repo: "gitmoot/gitmoot", PullRequest: 1678, HeadSHA: strings.Repeat("a", 40), ObserverJob: "earlier-review",
					State: db.FindingOpen, Severity: "P1", RoundLabel: "F-1", Title: "unfixed defect",
					File: "own/y.go", EvidenceKind: db.EvidenceExecuted,
					ExecutedCommands: []string{"go test ./own/ -> FAIL"}, ExecutedCount: 1,
				}); err != nil {
					t.Fatalf("seed observation: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := tc.result
			if result.Decision == "" {
				result = testedApproval
			}
			store, engine, posts, _ := carryFixture(t, result)
			if tc.setup != nil {
				tc.setup(t, store, &engine)
			}
			observeHeadTwo(t, engine)
			reconcileHeadTwo(t, engine)
			if heads := carriedEventHeads(t, store, "prior-review"); len(heads) != 0 {
				t.Fatalf("carried events = %v, want none", heads)
			}
			if len(posts.heads) != 0 {
				t.Fatalf("review-level posts = %v, want none", posts.heads)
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

// #2979: a pull request that was ever retargeted never carries, and an
// unreadable event log or a missing check reads as retargeted. A retarget
// after a carry revokes it for good: retargeting back does not restore it, a
// later observation does not record it again, and a restarted daemon finds
// it from the event log.
func TestCarryRefusesARetargetedPullRequest(t *testing.T) {
	ctx := context.Background()
	approvedAtHeadTwo := func(t *testing.T, store *db.Store) HeadApproval {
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
	for name, setup := range map[string]func(*Engine, *carryPosts){
		"retargeted before":    func(_ *Engine, posts *carryPosts) { posts.retargeted = true },
		"event log unreadable": func(_ *Engine, posts *carryPosts) { posts.retargetErr = errors.New("HTTP 502") },
		"no retarget check":    func(engine *Engine, _ *carryPosts) { engine.PullRequestRetargeted = nil },
	} {
		t.Run(name, func(t *testing.T) {
			store, engine, posts, _ := carryFixture(t, testedApproval)
			setup(&engine, posts)
			observeHeadTwo(t, engine)
			if heads := carriedEventHeads(t, store, "prior-review"); len(heads) != 0 {
				t.Fatalf("carried events = %v, want none", heads)
			}
		})
	}
	t.Run("retargeted after the carry", func(t *testing.T) {
		store, engine, _, _ := carryFixture(t, testedApproval)
		observeHeadTwo(t, engine)
		reconcileHeadTwo(t, engine)
		if approval := approvedAtHeadTwo(t, store); approval.CarriedFrom != "head-one" {
			t.Fatalf("approval at head-two = %+v, want carried before the retarget", approval)
		}
		reconcileHeadTwoOn(t, engine, "release")
		reconcileHeadTwoOn(t, engine, "main")
		observeHeadTwo(t, engineWithFreshMemo(engine))
		if approval := approvedAtHeadTwo(t, store); approval.Approved {
			t.Fatalf("approval at head-two = %+v, want none once retargeted, even back to main", approval)
		}
	})
	t.Run("retargeted while the daemon was down", func(t *testing.T) {
		store, engine, posts, _ := carryFixture(t, testedApproval)
		observeHeadTwo(t, engine)
		reconcileHeadTwo(t, engine)
		posts.retargeted = true
		reconcileHeadTwo(t, engineWithFreshMemo(engine))
		if approval := approvedAtHeadTwo(t, store); approval.Approved {
			t.Fatalf("approval at head-two = %+v, want none: the event log shows a retarget", approval)
		}
	})
	t.Run("event log unreadable after a restart", func(t *testing.T) {
		store, engine, posts, _ := carryFixture(t, testedApproval)
		observeHeadTwo(t, engine)
		reconcileHeadTwo(t, engine)
		posts.retargetErr = errors.New("HTTP 502")
		restarted := engineWithFreshMemo(engine)
		reconcileHeadTwo(t, restarted)
		if approval := approvedAtHeadTwo(t, store); approval.Approved {
			t.Fatalf("approval at head-two = %+v, want none while the event log is unreadable", approval)
		}
		posts.retargetErr = nil
		reconcileHeadTwo(t, restarted)
		if approval := approvedAtHeadTwo(t, store); approval.CarriedFrom != "head-one" {
			t.Fatalf("approval at head-two = %+v, want the carry back once the log shows no retarget", approval)
		}
	})
	t.Run("suspended, then restarted again before a readable poll", func(t *testing.T) {
		store, engine, posts, _ := carryFixture(t, testedApproval)
		observeHeadTwo(t, engine)
		reconcileHeadTwo(t, engine)
		posts.retargetErr = errors.New("HTTP 502")
		reconcileHeadTwo(t, engineWithFreshMemo(engine))
		posts.retargetErr = nil
		again := engineWithFreshMemo(engine)
		observeHeadTwo(t, again)
		reconcileHeadTwo(t, again)
		if approval := approvedAtHeadTwo(t, store); approval.CarriedFrom != "head-one" {
			t.Fatalf("approval at head-two = %+v, want the carry back once the log shows no retarget", approval)
		}
	})
}

// #3084 r1: a carry recorded while an open P2 sat below a P1 threshold is
// revoked when the threshold is raised to P2 with the head unchanged: the P2
// now holds the head, which only a review there can discharge, so no reader
// may keep counting the carry and the status is posted again.
func TestCarryIsRevokedWhenARaisedThresholdMakesAnOpenFindingHold(t *testing.T) {
	ctx := context.Background()
	// The ledger keys on real head SHAs, so this builds carryFixture's pull
	// request with hexadecimal heads.
	headOne, headTwo := strings.Repeat("1", 40), strings.Repeat("2", 40)
	store, engine := reviewRefanoutFixture(t)
	insertPriorReviewResult(t, store, "prior-review", headOne, testedApproval)
	engine.ReviewChangedFiles = func(_ context.Context, _ string, _ int, _ string, prev, head string) (ReviewScopeDiff, error) {
		if prev == headOne && head == headTwo {
			return ReviewScopeDiff{MergeBase: "mb-two", BaseMoved: true, OwnFiles: []string{"own/y.go"}, ModesProven: true}, nil
		}
		return ReviewScopeDiff{}, ReviewScopeUnavailableError{Reason: "not ancestor"}
	}
	engine.CarryApprovalAllowed = func(string) bool { return true }
	engine.PullRequestRetargeted = func(context.Context, string, int) (bool, error) { return false, nil }
	engine.CarriedStatus = NewCarriedStatusMemo()
	var posts []string
	engine.PostReviewLevel = func(_ context.Context, _ string, _ int, head string, _ string) bool {
		posts = append(posts, head)
		return true
	}
	engine.MergeGate = &fakeMergeGate{decision: MergeDecision{Deferred: true}}
	threshold := "P1"
	engine.ReviewBlockingSeverity = func(string) string { return threshold }
	seedFinding(t, store, 1678, headOne, "F-1", "P2")
	atHeadTwo := func() HeadApproval {
		t.Helper()
		jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
		if err != nil {
			t.Fatal(err)
		}
		approval, err := ReviewApprovalAtHeadOrCarried(ctx, jobs, "gitmoot/gitmoot", 1678, headTwo, "", store.ListJobEvents)
		if err != nil {
			t.Fatal(err)
		}
		return approval
	}
	reconcile := func() {
		t.Helper()
		if err := engine.ReconcileCarriedApprovalStatus(ctx, "gitmoot/gitmoot", 1678, "main", headTwo); err != nil {
			t.Fatal(err)
		}
	}

	if err := engine.CarryApprovalOnObservedHead(ctx, "gitmoot/gitmoot", 1678, "main", headTwo); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if approval := atHeadTwo(); approval.CarriedFrom != headOne {
		t.Fatalf("approval at head two = %+v, want the carry: a P2 does not hold under P1", approval)
	}
	threshold = "P2"
	reconcile()
	if approval := atHeadTwo(); approval.Approved {
		t.Fatalf("approval at head two = %+v, want none: the open P2 holds the head under P2", approval)
	}
	if len(posts) != 2 {
		t.Fatalf("review-level posts = %v, want a second post withdrawing the carried success", posts)
	}
}

// engineWithFreshMemo is engine with a fresh carried-status memo, as after a
// daemon restart.
func engineWithFreshMemo(engine Engine) Engine {
	engine.CarriedStatus = NewCarriedStatusMemo()
	return engine
}
