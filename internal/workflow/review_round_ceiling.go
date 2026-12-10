package workflow

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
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

// ReviewLaterRoundsWarningEventKind records a non-fatal degradation while
// resolving a repository's later_rounds_model override at enqueue time (#3089).
const ReviewLaterRoundsWarningEventKind = "review_later_rounds_model_warning"

// ReviewRoundModelDecision is the shared outcome of computing a pre-merge PR
// review's routing round and optional later_rounds_model pool override (#3089).
// Both CLI dispatch and Mailbox.prepareEnqueue consume this single decision so
// they agree on eligibility, round numbering, and failure diagnostics.
type ReviewRoundModelDecision struct {
	// Pool is the effective model fallback pool.
	Pool []string
	// Round is the pre-merge review round computed via ReviewRoundAtHead (0 when
	// ineligible or when reading round history failed).
	Round int
	// Applied reports whether later_rounds_model was prepended to Pool.
	Applied bool
	// Diagnostic is non-empty when round-history lookup or later_rounds_model
	// config resolution failed; callers render it at their boundary instead of
	// silently dropping it.
	Diagnostic string
	// RoundErr is non-nil when reading review round history from the store
	// failed. Callers that can refuse dispatch (CLI) return it; fail-open
	// enqueue paths (Mailbox) record Diagnostic on the job.
	RoundErr error
}

// ResolveLaterRoundsReviewPool computes the pre-merge review round at head and,
// for rounds >= 2, prepends the repository's configured later_rounds_model to
// pool. It never silently discards errors: store failures populate RoundErr and
// Diagnostic, and invalid settings leave pool unchanged with Diagnostic set.
func ResolveLaterRoundsReviewPool(
	ctx context.Context,
	store *db.Store,
	repo string,
	pullRequest int,
	head string,
	postMerge bool,
	pool []string,
	now time.Time,
	resolveLaterModel func(repo string, now time.Time) (string, error),
) ReviewRoundModelDecision {
	if postMerge || pullRequest <= 0 || strings.TrimSpace(repo) == "" || strings.TrimSpace(head) == "" {
		return ReviewRoundModelDecision{Pool: pool}
	}
	round, err := ReviewRoundAtHead(ctx, store, repo, pullRequest, head)
	if err != nil {
		return ReviewRoundModelDecision{
			Pool:       pool,
			RoundErr:   err,
			Diagnostic: fmt.Sprintf("resolve review round for %s#%d: %v; keeping default review model pool", strings.TrimSpace(repo), pullRequest, err),
		}
	}
	if len(pool) == 0 || round < 2 || resolveLaterModel == nil {
		return ReviewRoundModelDecision{Pool: pool, Round: round}
	}
	laterModel, err := resolveLaterModel(repo, now)
	if err != nil {
		return ReviewRoundModelDecision{
			Pool:       pool,
			Round:      round,
			Diagnostic: fmt.Sprintf("%v; keeping default review model pool", err),
		}
	}
	if strings.TrimSpace(laterModel) == "" {
		return ReviewRoundModelDecision{Pool: pool, Round: round}
	}
	return ReviewRoundModelDecision{
		Pool:    config.PrependReviewModel(pool, laterModel),
		Round:   round,
		Applied: true,
	}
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
