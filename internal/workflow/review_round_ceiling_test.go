package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
)

// #3086: with stop_round 1 the ceiling is round 3. The native fan-out starts
// round 3 and refuses round 4, recording why on the branch's task, also when
// a retry arrives with a fresh task id for that branch.
func TestFanoutStopsPastTheReviewRoundCeiling(t *testing.T) {
	for _, tc := range []struct {
		priorHeads int
		eventTask  string
		wantReview bool
	}{
		{priorHeads: 2, eventTask: "task-137", wantReview: true},
		{priorHeads: 3, eventTask: "task-137", wantReview: false},
		{priorHeads: 3, eventTask: "task-retry", wantReview: false},
	} {
		t.Run(fmt.Sprintf("%d prior rounds via %s", tc.priorHeads, tc.eventTask), func(t *testing.T) {
			ctx := context.Background()
			store := openEngineStore(t)
			seedAgent(t, store, "impl", []string{"implement"}, "gitmoot/gitmoot-dashboard")
			seedAgent(t, store, "dash-reviewer", []string{"review"}, "gitmoot/gitmoot-dashboard")
			if err := store.UpsertTask(ctx, db.Task{ID: "task-137", RepoFullName: "gitmoot/gitmoot-dashboard", Title: "impl",
				State: string(TaskImplementing), Branch: "task-137"}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < tc.priorHeads; i++ {
				insertCompletedJob(t, store, db.Job{ID: fmt.Sprintf("prior-%d", i), Agent: "dash-reviewer", Type: "review"}, JobPayload{
					Repo: "gitmoot/gitmoot-dashboard", PullRequest: 137, HeadSHA: fmt.Sprintf("%040d", i+1),
					Result: &AgentResult{Decision: "changes_requested", Severity: "P1", Summary: "prior round"},
				})
			}
			engine := testEngine(store)
			engine.ReviewRoundLimits = func(string) (int, int) { return 0, 1 }
			if err := engine.HandlePullRequestOpened(ctx, PullRequestEvent{
				Repo: "gitmoot/gitmoot-dashboard", Branch: "task-137", PullRequest: 137, HeadSHA: strings.Repeat("e", 40),
				TaskID: tc.eventTask, LeadAgent: "impl", Sender: "impl", ActingOrgRole: "dash", RequiredReviewers: []string{"dash-reviewer"},
			}); err != nil {
				t.Fatal(err)
			}
			jobs, err := store.ListJobs(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(jobs) - tc.priorHeads; (got == 1) != tc.wantReview || got > 1 {
				t.Fatalf("new review jobs = %d, want review started %v", got, tc.wantReview)
			}
			events, err := store.ListTaskEvents(ctx, "task-137")
			if err != nil {
				t.Fatal(err)
			}
			refused := false
			for _, event := range events {
				refused = refused || (event.Kind == ReviewRoundCeilingEventKind && strings.Contains(event.Reason, "round 4") && strings.Contains(event.Reason, "dash"))
			}
			if refused == tc.wantReview {
				t.Fatalf("ceiling event on the branch's task = %v, want %v (events %+v)", refused, !tc.wantReview, events)
			}
		})
	}
}

// A valid stop round near the largest int must not wrap the ceiling negative
// and refuse round 1.
func TestTheReviewRoundCeilingSaturates(t *testing.T) {
	if ceiling := ReviewRoundCeiling(math.MaxInt); ceiling != math.MaxInt {
		t.Fatalf("ceiling for stop_round MaxInt = %d, want MaxInt", ceiling)
	}
	if ceiling := ReviewRoundCeiling(6); ceiling != 8 {
		t.Fatalf("ceiling for stop_round 6 = %d, want 8", ceiling)
	}
}

// A refused fan-out still keeps a standing objection standing: past the
// ceiling, a base-merge-only head whose latest verdict holds an untouched
// blocking P1 stays changes_requested, with the skip recorded, and no review
// is queued. A comparison that fails first returns its error with the
// baseline unmoved, so the next poll proves it.
func TestTheRoundCeilingKeepsAStandingObjectionOnABaseOnlyUpdate(t *testing.T) {
	// failPrev names the comparison that fails once with a transient error:
	// none, the head-one scope compare, or (#3108) the ancestry lookup for an
	// older reviewed head that the standing-objection proof runs after it.
	for _, failPrev := range []string{"", "head-one", "head-a"} {
		t.Run("transient failure on "+failPrev, func(t *testing.T) {
			testRoundCeilingKeepsAStandingObjection(t, failPrev)
		})
	}
}

func testRoundCeilingKeepsAStandingObjection(t *testing.T, failPrev string) {
	ctx := context.Background()
	store, engine := reviewRefanoutFixture(t)
	for _, head := range []string{"head-a", "head-b"} {
		insertPriorReviewResult(t, store, "prior-"+head, head, AgentResult{Decision: "changes_requested", Severity: "P2", Summary: "earlier round"})
	}
	insertPriorReviewResult(t, store, "prior-review", "head-one", AgentResult{
		Decision: "changes_requested",
		Severity: "P1",
		Summary:  "blocking nil deref",
		Findings: []json.RawMessage{json.RawMessage(`{"severity":"P1","state":"open","file":"own/y.go","line":2,"title":"nil deref on empty input"}`)},
		Evidence: EvidenceExecuted,
		TestsRun: []string{"go test ./..."},
	})
	failing := failPrev
	engine.ReviewChangedFiles = func(_ context.Context, _ string, _ int, _ string, prev, head string) (ReviewScopeDiff, error) {
		if failing != "" && prev == failing && head == "head-two" {
			failing = ""
			return ReviewScopeDiff{}, errors.New("compare: HTTP 502")
		}
		if prev == "head-one" && head == "head-two" {
			return ReviewScopeDiff{MergeBase: "mb-two", BaseMoved: true, OwnFiles: []string{"own/y.go"},
				PriorOwnLines: map[string][]ReviewLineRange{"own/y.go": {{Start: 1, End: 5}}}}, nil
		}
		return ReviewScopeDiff{}, ReviewScopeUnavailableError{Reason: "not ancestor"}
	}
	engine.ReviewRoundLimits = func(string) (int, int) { return 0, 1 }
	if failPrev != "" {
		if err := engine.HandlePullRequestOpened(ctx, reviewRefanoutEvent("head-two")); err == nil {
			t.Fatal("a failed comparison past the ceiling returned success")
		}
		if failing != "" {
			t.Fatalf("the %s comparison was never made", failPrev)
		}
		if pr, err := store.GetPullRequest(ctx, "gitmoot/gitmoot", 1678); err == nil && pr.HeadSHA == "head-two" {
			t.Fatal("the baseline moved to head-two on a failed comparison")
		}
	}
	if err := engine.HandlePullRequestOpened(ctx, reviewRefanoutEvent("head-two")); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.ListReviewJobsForPullRequest(ctx, "gitmoot/gitmoot", 1678)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 3 {
		t.Fatalf("review jobs = %d, want the 3 prior ones only", len(jobs))
	}
	task, err := store.GetTask(ctx, "task-1678")
	if err != nil {
		t.Fatal(err)
	}
	if task.State != string(TaskChangesRequested) {
		t.Fatalf("task state = %q, want %q: the P1 on head-one still stands", task.State, TaskChangesRequested)
	}
	events, err := store.ListTaskEvents(ctx, "task-1678")
	if err != nil {
		t.Fatal(err)
	}
	var skipped, refused bool
	for _, event := range events {
		skipped = skipped || event.Kind == ReviewSkippedStandingObjectionEventKind
		refused = refused || event.Kind == ReviewRoundCeilingEventKind
	}
	if !skipped || !refused {
		t.Fatalf("standing-objection event %v, ceiling event %v; want both (events %+v)", skipped, refused, events)
	}
}
