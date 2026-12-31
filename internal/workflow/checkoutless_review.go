package workflow

import (
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
)

// CheckoutlessReviewSettlement consumes a fresh forge observation, not the
// branch mirror. It cannot run a merge gate or authorize an automatic merge.
func CheckoutlessReviewSettlement(task db.Task, pr github.PullRequest, obs db.ReviewObservation, emptyCheckoutRetry string) (db.ReviewSettlement, error) {
	var hold db.ReviewSettlement
	var decision db.ReviewSettlement
	var approval HeadApproval
	block := obs.LastTransition
	var blockedAt time.Time
	switch pr.State {
	case "merged":
		decision.To, decision.Kind = string(TaskMerged), "pull_request_merged"
	case "closed":
		decision.To, decision.Kind = string(TaskDismissed), TaskEventReviewRetiredPullRequestClosed
	case "open":
		if block.Kind != "workflow_blocked" || block.FromState != string(TaskReviewing) || block.ToState != string(TaskBlocked) || block.Reason == "" {
			return hold, nil
		}
		var err error
		blockedAt, err = time.Parse(time.DateTime, block.CreatedAt)
		if err != nil {
			return hold, nil
		}
		approval, err = ReviewApprovalAtHead(obs.Jobs, task.RepoFullName, int(pr.Number), pr.HeadSHA, obs.BlockingSeverity)
		if err != nil || !approval.Approved {
			return hold, err
		}
		decision.To, decision.Kind = string(TaskAwaitingHumanMerge), "task_awaiting_human_merge"
	default:
		return hold, nil
	}
	owned, reviewBlock, newer := false, false, false
	for _, job := range obs.Jobs {
		p, err := DecodeJobPayload(job)
		if err != nil {
			return hold, err
		}
		if p.Repo != task.RepoFullName || int64(p.PullRequest) != pr.Number || job.State == string(JobQueued) || job.State == string(JobRunning) {
			return hold, nil
		}
		if p.TaskID != task.ID {
			continue
		}
		if p.Branch != "" && p.Branch != pr.HeadRef || p.WorktreePath != "" || p.ParentJobID != "" || p.DelegationID != "" || job.ParentJobID != "" || job.DelegationID != "" {
			return hold, nil
		}
		owned = true
		events := obs.Events[job.ID]
		ordinary := !job.RootKilled && !job.ExternallyDriven && strings.TrimSpace(job.Agent) != "" && p.Result != nil && !p.PullRequestMerged && len(p.Reviewers) == 0 && db.ReviewRequestPurpose(p.ReviewPurpose, p.PostMergeReview, p.ReviewPart) == db.DefaultReviewPurpose
		if jobKeepsTaskLive(job, events) {
			// Once the PR is terminal, a completed top-level review cannot
			// advance a merge gate again. Never consume a pending delivery,
			// delegation, ledger write, or any other retry on this evidence.
			if pr.State == "open" || !ordinary || job.State != string(JobSucceeded) || effectiveReviewDecision(p.Result, obs.BlockingSeverity) != "approved" || !checkoutOnlyRetry(events, emptyCheckoutRetry) {
				return hold, nil
			}
			decision.ObsoleteRetries = append(decision.ObsoleteRetries, job.ID)
		}
		if pr.State != "open" || !ordinary {
			continue
		}
		// A generic workflow block alone is not reviewer attribution. Match
		// both the stored verdict and its advancement at the block boundary.
		for i := len(events) - 1; i >= 0; i-- {
			e := events[i]
			switch e.Kind {
			case "advance_blocked":
				if e.CreatedAt == block.CreatedAt && p.Result.Decision == "blocked" && strings.TrimSpace(p.Result.Summary) == block.Reason && (job.State == string(JobCancelled) || job.State == string(JobBlocked)) {
					reviewBlock = true
				}
			case "advance_completed", "advance_retried":
				if job.ID == approval.JobID && p.HeadSHA == pr.HeadSHA {
					created, err := time.Parse(time.DateTime, job.CreatedAt)
					newer = err == nil && created.After(blockedAt)
				}
			case "advance_retry_skipped", "retry_queued", ReviewLoopDetectedEventKind:
			default:
				continue
			}
			break
		}
	}
	if !owned || pr.State == "open" && !(reviewBlock && newer) {
		return hold, nil
	}
	decision.Reason = fmt.Sprintf("review record: %s#%d %s at %s", task.RepoFullName, pr.Number, pr.State, pr.HeadSHA)
	if approval.Approved {
		decision.Reason += "; tested approval " + approval.JobID + " supersedes reviewer block; human action required"
	}
	return decision, nil
}

func checkoutOnlyRetry(events []db.JobEvent, message string) bool {
	var started, recorded, retry int64
	for _, e := range events {
		switch e.Kind {
		case "advance_started":
			started = e.ID
		case "findings_ledger_done":
			recorded = e.ID
		case "advance_retry":
			if e.Message == message {
				retry = e.ID
			} else {
				return false
			}
		case "retry_queued", "advance_completed", "advance_retried", "advance_blocked", "advance_retry_skipped", ReviewLoopDetectedEventKind:
			started, recorded, retry = 0, 0, 0
		case JobEventSupersedeFinalizePending:
			return false
		}
	}
	return started > 0 && recorded > started && retry > recorded
}
