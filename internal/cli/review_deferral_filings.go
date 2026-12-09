package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	// reviewDeferralSweepInterval: receipts are retried at most every five
	// minutes; each receipt also waits out its own backoff.
	reviewDeferralSweepInterval = 5 * time.Minute
	// reviewDeferralSweepTimeout bounds one sweep's GitHub work, so the
	// supervisor tick it runs in moves on.
	reviewDeferralSweepTimeout = 60 * time.Second
	// reviewDeferralSweepLimit is the most receipts one sweep attempts.
	reviewDeferralSweepLimit = 20
)

var newReviewDeferralGitHubClient = func() github.Client {
	return github.NewClient("")
}

// runReviewDeferralFilingsOnce retries the follow-up issues of review-round
// deferrals held by local receipts (#3085), of repo only when it is set (a
// single-repository daemon). The cadence advances on every attempt, so a
// failing GitHub is not retried every tick.
func runReviewDeferralFilingsOnce(ctx context.Context, store *db.Store, repo string, now time.Time, lastRun *time.Time, stdout io.Writer) error {
	if store == nil || lastRun == nil {
		return fmt.Errorf("review deferral sweep requires a store and state")
	}
	if !maintenancePassDue(*lastRun, now, reviewDeferralSweepInterval) {
		return nil
	}
	*lastRun = now
	sweepCtx, cancel := context.WithTimeout(ctx, reviewDeferralSweepTimeout)
	defer cancel()
	engine := workflow.Engine{Store: store, Now: time.Now}
	wireReviewPostMergeIssues(&engine, newReviewDeferralGitHubClient())
	result, err := engine.RetryReviewDeferralFilings(sweepCtx, repo, reviewDeferralSweepLimit)
	for _, url := range result.Filed {
		writeLine(stdout, "review deferral: filed %s", url)
	}
	for _, receipt := range result.LocalOnly {
		writeLine(stdout, "review deferral: %s stays local (Issues disabled)", receipt)
	}
	return err
}
