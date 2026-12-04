package workflow

import (
	"context"
	"fmt"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
)

// SettleCarriedReview completes a queued post-merge review with the verdict of
// the pre-merge review it carries (#2854). The result is the engine's own
// stored record, so it is written as-is: it never passes through the
// agent-output parser, which refuses engine-owned fields, and no runtime,
// executor check or delivery is involved. The job is claimed, finished by the
// result's decision and advanced, so post-merge follow-ups, verdict facts and
// terminal events happen exactly as for a review that ran.
func (e Engine) SettleCarriedReview(ctx context.Context, jobID string, result AgentResult) error {
	if err := e.validate(); err != nil {
		return err
	}
	job, payload, err := e.jobPayload(ctx, jobID)
	if err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(job.Type), "review") || !payload.PostMergeReview || strings.TrimSpace(payload.ReviewCarriedFrom) == "" {
		return fmt.Errorf("job %q is not a post-merge review carrying a verdict", jobID)
	}
	if _, ok := allowedSet(ResultDecisions)[result.Decision]; !ok {
		return fmt.Errorf("carried decision %q is not a result decision", result.Decision)
	}
	m := e.mailbox()
	if err := m.claim(ctx, job); err != nil {
		return err
	}
	payload.Result = &result
	state := stateForDecision(result.Decision)
	message := fmt.Sprintf("job %s (carried from %s)", state, payload.ReviewCarriedFrom)
	if err := m.finishWithPayload(ctx, job.ID, state, message, payload); err != nil {
		return &ResultNotRecordedError{
			JobID: job.ID, Generation: job.LifecycleGeneration, State: state, Message: message, Payload: payload, Err: err,
		}
	}
	if err := e.AdvanceJob(ctx, jobID); err != nil {
		return AdvanceError{Err: err}
	}
	return e.Store.AddJobEvent(ctx, db.JobEvent{JobID: jobID, Kind: "advance_completed", Message: "workflow advancement completed"})
}
