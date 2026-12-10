package workflow

import (
	"context"
	"testing"

	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
)

// #3159 review P1 (round 5): the daemon leaves a closure marker on a closed
// pull request's head. A later open pull request at that head has no verdict
// of its own yet, so the gate waits for a fresh one instead of leaving it open
// for a human merge (which parks the task in awaiting_human_merge), and merges
// once a fresh review-level success lands. Any other gitmoot error still
// blocks.
func TestPolicyMergeGateWaitsOnAClosureMarkerThenMergesOnAFreshResult3159(t *testing.T) {
	ctx := context.Background()
	gate, gh := lowRiskGateFixture(t, lowRiskTestRepo)
	gate.LowRiskOnly = false
	gh.status.Statuses = []github.CommitStatus{{Context: GitmootReviewLevelContext, State: "error", Description: GitmootClosureDescription}}
	decision, err := gate.Evaluate(ctx, lowRiskRequest(lowRiskTestRepo))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if decision.LeaveOpen || decision.Merged || len(gh.merges) != 0 {
		t.Fatalf("decision = %+v merges %+v; want waiting, neither parked nor merged", decision, gh.merges)
	}

	gh.status.Statuses = []github.CommitStatus{{Context: GitmootReviewLevelContext, State: "success", Description: "level 1"}}
	decision, err = gate.Evaluate(ctx, lowRiskRequest(lowRiskTestRepo))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !decision.Merged || len(gh.merges) != 1 {
		t.Fatalf("decision = %+v merges %+v; want the merge once review-level is freshly green", decision, gh.merges)
	}
}

// #3159: only the closure marker waits; any other gitmoot error is a verdict
// and still leaves the pull request open.
func TestPolicyMergeGateStillBlocksOnAnyOtherGitmootError3159(t *testing.T) {
	gate, gh := lowRiskGateFixture(t, lowRiskTestRepo)
	gate.LowRiskOnly = false
	gh.status.Statuses = []github.CommitStatus{{Context: GitmootReviewLevelContext, State: "error", Description: "review level unavailable"}}
	decision, err := gate.Evaluate(context.Background(), lowRiskRequest(lowRiskTestRepo))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !decision.LeaveOpen || decision.Merged || len(gh.merges) != 0 {
		t.Fatalf("decision = %+v merges %+v; want left open", decision, gh.merges)
	}
}

// #3159: the low-risk gate classifies the head itself and republishes
// review-level, so a closure marker does not hold it.
func TestLowRiskAutoMergeIgnoresAClosureMarker3159(t *testing.T) {
	gate, gh := lowRiskGateFixture(t, lowRiskTestRepo)
	gate.ReviewLevel = lowRiskLevelAt(reviewlevel.LevelNoReview, "head123", nil)
	gh.status.Statuses = []github.CommitStatus{{Context: GitmootReviewLevelContext, State: "error", Description: GitmootClosureDescription}}
	decision, err := gate.Evaluate(context.Background(), lowRiskRequest(lowRiskTestRepo))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !decision.Merged || len(gh.merges) != 1 {
		t.Fatalf("decision = %+v merges %+v; want the level-1 head merged past the marker", decision, gh.merges)
	}
}
