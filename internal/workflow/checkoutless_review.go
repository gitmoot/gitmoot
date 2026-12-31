package workflow

import (
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
)

// EmptyCheckoutRetryPrefix identifies the retry cause independently of the
// diagnostic that follows it. A refreshed retry replaces both together.
const EmptyCheckoutRetryPrefix = "[empty_registered_checkout] "

// ReviewSettlementEvents supplements the store's retry markers with the
// evidence required for cancellation, supersession and ledger completion.
func ReviewSettlementEvents() []string {
	return []string{ledgerDoneEventKind, string(JobCancelled), "cancel_settled", JobEventSupersededStaleHead,
		JobEventSupersedeFinalizePending, JobEventSupersedeFinalizeCompleted}
}

// CheckoutlessReviewSettlement consumes a fresh forge observation, not the
// branch mirror. It cannot run a merge gate or authorize an automatic merge.
func CheckoutlessReviewSettlement(task db.Task, pr github.PullRequest, obs db.ReviewObservation) (db.ReviewSettlement, error) {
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
			if pr.State == "open" || !ordinary || job.State != string(JobSucceeded) || effectiveReviewDecision(p.Result, obs.BlockingSeverity) != "approved" || !checkoutOnlyRetry(events, p) {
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
				// Worker cleanup happens between the task and job commits.
				// The job must already exist when the task blocks, and its
				// advancement must not predate that block.
				created, createErr := time.Parse(time.DateTime, job.CreatedAt)
				advanced, advanceErr := time.Parse(time.DateTime, e.CreatedAt)
				if createErr == nil && advanceErr == nil && !created.After(blockedAt) && !advanced.Before(blockedAt) &&
					p.Result.Decision == "blocked" && p.Result.Summary == block.Reason && (job.State == string(JobCancelled) || job.State == string(JobBlocked)) {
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

func checkoutOnlyRetry(events []db.JobEvent, p JobPayload) bool {
	// The ledger writer skips empty findings and reuses an existing pass
	// for identical findings at the same head, including across job retries.
	ledgerComplete := len(p.Result.Findings) == 0
	var retry, started, otherCause bool
	for _, e := range events {
		if e.Kind == ledgerDoneEventKind && !ledgerComplete {
			ledgerComplete = e.Message == ledgerPassKey(strings.TrimSpace(p.HeadSHA), p.Result.Findings)
			continue
		}
		pending, marker := advancementMarker(e.Kind)
		if !marker {
			continue
		}
		if !pending {
			// A terminal marker or requeue ends the previous run's debt.
			started, retry, otherCause = false, false, false
			continue
		}
		switch e.Kind {
		case "advance_started":
			started, retry = true, false
		case "advance_retry":
			// The worker refreshes old diagnostics on the next retry.
			if !strings.HasPrefix(e.Message, EmptyCheckoutRetryPrefix) {
				otherCause = true
			}
			retry = true
		default:
			otherCause = true
		}
	}
	return started && retry && !otherCause && ledgerComplete
}
