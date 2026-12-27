package cli

import (
	"context"
	"io"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

// A campaign whose settle fails is retried with growing pauses for about half a
// day, long enough to outlast a passing fault, and is then parked (#1377).
const (
	workflowAutoSettleMaxAttempts = 5
	workflowAutoSettleBasePause   = time.Hour
	workflowAutoSettleMaxPause    = 6 * time.Hour
)

type workflowAutoSettleState struct {
	retries *sweepRowRetryTracker
}

func (s *workflowAutoSettleState) tracker() *sweepRowRetryTracker {
	if s.retries == nil {
		s.retries = newSweepRowRetryTracker(workflowAutoSettleMaxAttempts, workflowAutoSettleBasePause, workflowAutoSettleMaxPause)
	}
	return s.retries
}

// runWorkflowAutoSettleOnce performs one home-scoped lifecycle sweep. Candidate
// failures are isolated so one malformed workflow cannot abort daemon
// maintenance or prevent other eligible workflows from settling.
func runWorkflowAutoSettleOnce(ctx context.Context, paths config.Paths, store *db.Store, now time.Time, state *workflowAutoSettleState, stdout io.Writer) error {
	policy, err := config.LoadWorkflowLifecycle(paths)
	if err != nil {
		return err
	}
	if policy.AutoSettleAfter <= 0 {
		return nil
	}
	candidates, err := store.ListWorkflowAutoSettleCandidates(ctx)
	if err != nil {
		return err
	}
	retries := state.tracker()
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i] = c.WorkflowID
	}
	retries.retain(ids)
	for _, candidate := range candidates {
		// Cheap pre-filter using the anchor the candidate query already computed:
		// skip workflows that are not yet quiet so the common (recently active)
		// case never opens a transaction. The authoritative in-tx recheck still
		// recomputes the anchor, so a stale skip only defers a settle by one tick.
		if candidate.QuietAnchor.IsZero() || now.Before(candidate.QuietAnchor) ||
			now.Sub(candidate.QuietAnchor) < policy.AutoSettleAfter {
			continue
		}
		if !retries.due(candidate.WorkflowID, now) {
			continue
		}
		settled, err := store.SettleWorkflowIfEligible(ctx, candidate.WorkflowID, now, policy.AutoSettleAfter)
		if err != nil {
			if isStoreWideSweepError(err) {
				return err
			}
			attempts, exhausted, nextAt := retries.recordFailure(candidate.WorkflowID, now)
			if !exhausted {
				writeLine(stdout, "campaign auto-settle %s error (attempt %d/%d, retry after %s): %s",
					candidate.WorkflowID, attempts, workflowAutoSettleMaxAttempts, nextAt.Sub(now).Round(time.Second), err)
				continue
			}
			parked, parkErr := store.ParkWorkflowAutoSettleFailure(ctx, candidate.WorkflowID, attempts, err.Error())
			if parkErr != nil {
				if isStoreWideSweepError(parkErr) {
					return parkErr
				}
				writeLine(stdout, "campaign auto-settle %s park failed after %d attempts: %s (last settle error: %s)",
					candidate.WorkflowID, attempts, parkErr, err)
				continue
			}
			if parked {
				writeLine(stdout, "campaign auto-settle %s parked after %d failed attempts: %s",
					candidate.WorkflowID, attempts, err)
			}
			continue
		}
		retries.forget(candidate.WorkflowID)
		if settled {
			writeLine(stdout, "auto-settled campaign %s", candidate.WorkflowID)
		}
	}
	return nil
}

// runGhostSessionJobReaperOnce performs one home-scoped orphan sweep. Unlike
// workflow auto-settle, a disabled age threshold still leaves the independent
// terminal-workflow signal enabled.
func runGhostSessionJobReaperOnce(ctx context.Context, paths config.Paths, store *db.Store, now time.Time, stdout io.Writer) error {
	policy, err := config.LoadWorkflowLifecycle(paths)
	after := time.Duration(0)
	if err != nil {
		writeLine(stdout, "ghost session-job reaper config error: %s; age-based reaping disabled for this sweep", err)
	} else {
		after = policy.AutoSettleAfter
	}
	reaped, err := store.ReapGhostSessionJobs(ctx, now, after)
	if err != nil {
		return err
	}
	for _, jobID := range reaped {
		writeLine(stdout, "reaped ghost session job %s", jobID)
	}
	return nil
}
