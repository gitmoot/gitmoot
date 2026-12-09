package cli

import (
	"context"
	"errors"
	"strings"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// reviewRoundCeilingCheck refuses a pre-merge review request whose round is
// past the repository's review round ceiling, stop_round + 2 (#3086), unless
// the request carries --beyond-round-ceiling. It returns the round when such
// a request goes ahead on that reason, and 0 when the ceiling does not apply.
// A post-merge review is not a review round. A review policy that cannot be
// read leaves the default stop round in place, as the round stamp does.
func reviewRoundCeilingCheck(ctx context.Context, store *db.Store, paths config.Paths, repo string, opts reviewRequestOptions, head string) (int, error) {
	if opts.postMerge {
		return 0, nil
	}
	reviewConfig, _ := config.LoadReviewConfig(paths)
	stopRound := reviewConfig.For(repo).StopRound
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
			`; to review it anyway, re-run with --beyond-round-ceiling "<why>"`)
	}
	return round, nil
}
