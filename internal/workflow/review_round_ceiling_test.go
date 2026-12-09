package workflow

import (
	"context"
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
