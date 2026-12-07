package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// #2904: when native review fan-out sees a base-merge-only head whose latest
// effective verdict is a blocking changes_requested with open blocking findings
// in the PR's own untouched diff, it skips starting a new review, keeps the PR
// in TaskChangesRequested, records a deduped task event, and updates the PR
// baseline so subsequent polls do not re-fire.
func TestNativeFollowUpSkipsReviewWhenBlockingChangesRequestedStandsAtBaseMergeHead(t *testing.T) {
	ctx := context.Background()
	store, engine := reviewRefanoutFixture(t)
	insertPriorReviewResult(t, store, "prior-review", "head-one", AgentResult{
		Decision: "changes_requested",
		Severity: "P1",
		Summary:  "blocking nil deref",
		Findings: []json.RawMessage{json.RawMessage(`{"severity":"P1","state":"open","file":"own/y.go","line":2,"title":"nil deref on empty input"}`)},
		Evidence: EvidenceExecuted,
		TestsRun: []string{"go test ./..."},
	})
	engine.ReviewChangedFiles = func(_ context.Context, _ string, _ int, _ string, prev, head string) (ReviewScopeDiff, error) {
		if prev == "head-one" && head == "head-two" {
			return ReviewScopeDiff{
				MergeBase:     "mb-two",
				BaseMoved:     true,
				OwnFiles:      []string{"own/y.go"},
				PriorOwnLines: map[string][]ReviewLineRange{"own/y.go": {{Start: 1, End: 5}}},
			}, nil
		}
		return ReviewScopeDiff{}, ReviewScopeUnavailableError{Reason: "not ancestor"}
	}

	if err := engine.HandlePullRequestOpened(ctx, reviewRefanoutEvent("head-two")); err != nil {
		t.Fatalf("HandlePullRequestOpened: %v", err)
	}
	jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != "prior-review" {
		t.Fatalf("review jobs = %d (%+v), want only prior-review (no new review enqueued)", len(jobs), jobs)
	}
	task, err := store.GetTask(ctx, "task-1678")
	if err != nil {
		t.Fatal(err)
	}
	if task.State != string(TaskChangesRequested) {
		t.Fatalf("task state = %q, want %q so the PR stays blocked", task.State, TaskChangesRequested)
	}
	pr, err := store.GetPullRequest(ctx, "gitmoot/gitmoot", 1678)
	if err != nil {
		t.Fatal(err)
	}
	if pr.HeadSHA != "head-two" {
		t.Fatalf("PR baseline head = %q, want head-two", pr.HeadSHA)
	}
	events, err := store.ListTaskEvents(ctx, "task-1678")
	if err != nil {
		t.Fatal(err)
	}
	skippedCount := 0
	for _, ev := range events {
		if ev.Kind == "review_skipped_standing_objection" {
			skippedCount++
			if !strings.Contains(ev.Reason, "prior-review") || !strings.Contains(ev.Reason, "nil deref on empty input") {
				t.Fatalf("skip event reason = %q, want prior-review and open finding named", ev.Reason)
			}
		}
	}
	if skippedCount != 1 {
		t.Fatalf("review_skipped_standing_objection events = %d, want 1", skippedCount)
	}
	// A second poll for the same head stays idempotent and does not duplicate the event.
	if err := engine.HandlePullRequestOpened(ctx, reviewRefanoutEvent("head-two")); err != nil {
		t.Fatalf("second HandlePullRequestOpened: %v", err)
	}
	events, err = store.ListTaskEvents(ctx, "task-1678")
	if err != nil {
		t.Fatal(err)
	}
	skippedCount = 0
	for _, ev := range events {
		if ev.Kind == "review_skipped_standing_objection" {
			skippedCount++
		}
	}
	if skippedCount != 1 {
		t.Fatalf("review_skipped_standing_objection events after replay = %d, want 1", skippedCount)
	}
}

// #2904 fail-closed controls: whenever the earlier verdict is not a standing
// blocking changes_requested with open blocking findings in the PR's untouched
// diff, native follow-up does not report a standing objection. An effective
// approval (a folded one included) carries to the base-merge-only head
// instead (#2977); every other case dispatches a normal review.
func TestNativeFollowUpRunsNormalReviewWhenStandingObjectionDoesNotApply(t *testing.T) {
	openP1InOwn := json.RawMessage(`{"severity":"P1","state":"open","file":"own/y.go","line":2,"title":"nil deref"}`)
	openP2InOwn := json.RawMessage(`{"severity":"P2","state":"open","file":"own/y.go","line":2,"title":"minor nit"}`)
	answeredP1 := json.RawMessage(`{"severity":"P1","state":"answered","file":"own/y.go","line":2,"title":"fixed"}`)
	outsideP1 := json.RawMessage(`{"severity":"P1","state":"open","file":"other/x.go","line":9,"title":"unrelated"}`)

	baseDiff := ReviewScopeDiff{
		MergeBase:     "mb-two",
		BaseMoved:     true,
		OwnFiles:      []string{"own/y.go"},
		PriorOwnLines: map[string][]ReviewLineRange{"own/y.go": {{Start: 1, End: 5}}},
		ModesProven:   true,
	}

	cases := []struct {
		name             string
		blockingSeverity string
		result           AgentResult
		extraSetup       func(t *testing.T, eng *Engine)
		diff             ReviewScopeDiff
		// carries: the verdict is an effective, tested approval, so it carries
		// to head-two (#2977) and no review is dispatched.
		carries bool
	}{
		{
			name:             "folded approved with notes (P2 below blocking P1)",
			blockingSeverity: "P1",
			result: AgentResult{
				Decision: "changes_requested", Severity: "P2", Summary: "only P2",
				Findings: []json.RawMessage{openP2InOwn}, Evidence: EvidenceExecuted, TestsRun: []string{"go test ./..."},
			},
			diff:    baseDiff,
			carries: true,
		},
		{
			name: "round cap deferred all blocking findings",
			result: AgentResult{
				Decision: "changes_requested", Severity: "P1", Summary: "deferred",
				Findings: []json.RawMessage{openP1InOwn},
				RoundCap: &ReviewRoundCap{Round: 4, Cap: 4, Severity: "", Deferred: []int{0}, Issues: []string{"https://github.com/owner/repo/issues/99"}},
				Evidence: EvidenceExecuted, TestsRun: []string{"go test ./..."},
			},
			diff:    baseDiff,
			carries: true,
		},
		{
			name: "no open findings (all answered)",
			result: AgentResult{
				Decision: "changes_requested", Severity: "P1", Summary: "all answered",
				Findings: []json.RawMessage{answeredP1}, Evidence: EvidenceExecuted, TestsRun: []string{"go test ./..."},
			},
			diff: baseDiff,
		},
		{
			name: "open finding outside PR own diff",
			result: AgentResult{
				Decision: "changes_requested", Severity: "P1", Summary: "outside PR",
				Findings: []json.RawMessage{outsideP1}, Evidence: EvidenceExecuted, TestsRun: []string{"go test ./..."},
			},
			diff: baseDiff,
		},
		{
			name: "same reviewer superseded objection with approval at prior head",
			result: AgentResult{
				Decision: "changes_requested", Severity: "P1", Summary: "objection",
				Findings: []json.RawMessage{openP1InOwn}, Evidence: EvidenceExecuted, TestsRun: []string{"go test ./..."},
			},
			extraSetup: func(t *testing.T, eng *Engine) {
				insertPriorReviewResult(t, eng.Store, "prior-review-2-approved", "head-one", AgentResult{
					Decision: "approved", Summary: "now approved", Evidence: EvidenceExecuted, TestsRun: []string{"go test ./..."},
				})
			},
			diff: baseDiff,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, engine := reviewRefanoutFixture(t)
			if tc.blockingSeverity != "" {
				sev := tc.blockingSeverity
				engine.ReviewBlockingSeverity = func(string) string { return sev }
			}
			insertPriorReviewResult(t, store, "prior-review-1", "head-one", tc.result)
			if tc.extraSetup != nil {
				tc.extraSetup(t, &engine)
			}
			engine.ReviewChangedFiles = func(_ context.Context, _ string, _ int, _ string, prev, head string) (ReviewScopeDiff, error) {
				if prev == "head-one" && head == "head-two" {
					return tc.diff, nil
				}
				return ReviewScopeDiff{}, ReviewScopeUnavailableError{Reason: "not ancestor"}
			}
			engine.CarryApprovalAllowed = func(string) bool { return true }
			if err := engine.HandlePullRequestOpened(ctx, reviewRefanoutEvent("head-two")); err != nil {
				t.Fatalf("HandlePullRequestOpened: %v", err)
			}
			_, err := store.GetJob(ctx, "review-audit-task-1678-review-2")
			if tc.carries {
				if err == nil {
					t.Fatal("a review was enqueued, want the effective approval carried")
				}
				if heads := carriedEventHeads(t, store, "prior-review-1"); len(heads) != 1 || heads[0] != "head-two" {
					t.Fatalf("carried events = %v, want one for head-two", heads)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected normal review job to be enqueued, got error: %v", err)
			}
		})
	}
}
