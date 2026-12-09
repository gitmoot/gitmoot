package workflow

import (
	"context"
	"fmt"
	"math"

	"github.com/gitmoot/gitmoot/internal/db"
)

// A pull request gets at most stop_round + 2 automatic review rounds (#3086,
// owner decision 645756). Past that a review loop is not converging: the PR
// goes back to its owning seat, which either ships with a follow-up issue for
// what is still open or redesigns and asks for a review deliberately.
const (
	// ReviewRoundCeilingEventKind records an automatic review the ceiling
	// refused.
	ReviewRoundCeilingEventKind = "review_round_ceiling_reached"
	// ReviewRoundCeilingOverriddenEventKind records a review a seat requested
	// past the ceiling, with its reason.
	ReviewRoundCeilingOverriddenEventKind = "review_round_ceiling_overridden"
)

// ReviewRoundCeiling is the last review round that runs automatically for a
// stop round, or 0 when the stop round is off and so is the ceiling. A stop
// round within two of the largest int saturates instead of wrapping negative.
func ReviewRoundCeiling(stopRound int) int {
	if stopRound <= 0 {
		return 0
	}
	if stopRound > math.MaxInt-2 {
		return math.MaxInt
	}
	return stopRound + 2
}

// ReviewRoundAtHead is the review round a pre-merge review of head on the
// pull request is: the round the cap and stop round stamp its verdict with.
func ReviewRoundAtHead(ctx context.Context, store *db.Store, repo string, pullRequest int, head string) (int, error) {
	return reviewRoundAtHead(ctx, store, "", repo, pullRequest, head)
}

// ReviewRoundCeilingRefusal is the message for a review whose round is past
// the ceiling.
func ReviewRoundCeilingRefusal(repo string, pullRequest, round, stopRound int) string {
	return fmt.Sprintf("%s#%d is at review round %d, past the ceiling of stop_round %d + 2 = %d: no more automatic review rounds. "+
		"The owning seat decides: ship with a follow-up issue for what is still open, or redesign and request a review deliberately",
		repo, pullRequest, round, stopRound, ReviewRoundCeiling(stopRound))
}

// fanoutPastRoundCeiling reports whether the native fan-out must not start
// another round for event, recording why on taskID, the task row the event's
// branch actually advanced, when it must not.
func (e Engine) fanoutPastRoundCeiling(ctx context.Context, event PullRequestEvent, taskID string) (bool, error) {
	if e.ReviewRoundLimits == nil {
		return false, nil
	}
	_, stopRound := e.ReviewRoundLimits(event.Repo)
	ceiling := ReviewRoundCeiling(stopRound)
	if ceiling == 0 {
		return false, nil
	}
	round, err := ReviewRoundAtHead(ctx, e.Store, event.Repo, event.PullRequest, event.HeadSHA)
	if err != nil {
		return false, err
	}
	if round <= ceiling {
		return false, nil
	}
	reason := ReviewRoundCeilingRefusal(event.Repo, event.PullRequest, round, stopRound)
	if event.ActingOrgRole != "" {
		reason += " (owning role " + event.ActingOrgRole + ")"
	}
	return true, e.Store.AddTaskEvent(ctx, db.TaskEvent{TaskID: taskID, Kind: ReviewRoundCeilingEventKind, Reason: reason})
}
