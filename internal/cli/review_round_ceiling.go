package cli

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// attachOnlyPastRoundCeiling serves a request the round ceiling refused
// (#3086) without publishing or replacing a claim: it attaches to a review
// another request already holds for this subject, as a losing requester
// would, and is refused when there is none to attach to or the holder is
// gone. A superseding request always creates a review, so it is refused.
func attachOnlyPastRoundCeiling(ctx context.Context, store *db.Store, output reviewRequestOutput, subjectKey string, opts reviewRequestOptions, refusal error) (reviewRequestOutput, error) {
	if opts.supersede != "" {
		return reviewRequestOutput{}, refusal
	}
	claim, err := store.GetReviewRequest(ctx, subjectKey)
	if errors.Is(err, sql.ErrNoRows) {
		return reviewRequestOutput{}, refusal
	}
	if err != nil {
		return reviewRequestOutput{}, err
	}
	attach, takeover, err := resolveLostReviewClaim(ctx, store, claim, time.Now().UTC())
	if err != nil {
		return reviewRequestOutput{}, err
	}
	if takeover {
		return reviewRequestOutput{}, refusal
	}
	return finishReviewAttach(ctx, store, output, attach, claim, opts)
}

// reviewRoundCeilingCheck refuses a pre-merge review request whose round is
// past the repository's review round ceiling, stop_round + 2 (#3086), unless
// the request carries --beyond-round-ceiling. It returns the round when such
// a request goes ahead on that reason, and 0 when the ceiling does not apply.
// A post-merge review is not a review round. The stop round is the one the
// engine applies (loadReviewConfigFile): a policy that cannot be read turns
// it off, and the ceiling with it.
func reviewRoundCeilingCheck(ctx context.Context, store *db.Store, paths config.Paths, repo string, opts reviewRequestOptions, head string) (int, error) {
	if opts.postMerge {
		return 0, nil
	}
	stopRound := loadReviewConfigFile(paths.ConfigFile).For(repo).StopRound
	ceiling := workflow.ReviewRoundCeiling(stopRound)
	if ceiling == 0 {
		return 0, nil
	}
	round, err := workflow.ReviewRoundAtHead(ctx, store, repo, opts.pr, head)
	if err != nil {
		return 0, err
	}
	if round <= ceiling {
		return 0, nil
	}
	if strings.TrimSpace(opts.beyondRoundCeiling) == "" {
		return 0, errors.New(workflow.ReviewRoundCeilingRefusal(repo, opts.pr, round, stopRound) +
			`; to review it anyway, re-run with --beyond-round-ceiling "<why>" on the host that runs the daemon (a hub client cannot pass it)`)
	}
	return round, nil
}
