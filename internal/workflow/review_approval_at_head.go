package workflow

import (
	"fmt"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
)

// HeadApproval is whether a pull request head carries an approved, tested
// review (#2908), the condition the gitmoot/review-level status reports for a
// level-3 head.
type HeadApproval struct {
	Approved bool
	// JobID names the approving review when Approved, else the review that
	// keeps the head unapproved (empty when no review is at the head).
	JobID string
	// Reason says why the head is not approved; empty when it is.
	Reason string
	// Folded is true when the approving review's stored decision is
	// changes_requested and only the severity/round-cap fold makes it an
	// approval (#2925). A raw approval at the head is named in preference.
	Folded bool
	// CarriedFrom is the earlier head whose approval was carried to this head
	// across a base-branch merge (#2977); empty for an approval at the head.
	CarriedFrom string
	// ModelFallbacks are the approving review's content-refusal model switches
	// (#3253), which the gitmoot/review-level status must name.
	ModelFallbacks []string
}

// ReviewApprovalAtHead reads the merge gate's own selection of reviews at
// headSHA (selectReviewsAtHead, correlated by repo and pull request only) and
// reports the head approved only when:
//   - no active review at the head is queued, running, blocked or failed;
//   - every succeeded active verdict is effectively approved at
//     blockingSeverity;
//   - at least one of them is a whole-head approval (no --part) whose
//     tests_run names a check that ran (RanACheck).
//
// Reviewer independence is not judged here: an in-session change has no
// implement job to attribute, so that check stays with whoever merges.
func ReviewApprovalAtHead(jobs []db.Job, repo string, pullRequest int, headSHA, blockingSeverity string) (HeadApproval, error) {
	return reviewApprovalAtHead(jobs, repo, pullRequest, headSHA, blockingSeverity, nil)
}

// eligible can narrow which tested approval is cited, never which objections
// or unfinished reviews count. The merge gate uses every tested approval.
func reviewApprovalAtHead(jobs []db.Job, repo string, pullRequest int, headSHA, blockingSeverity string, eligible func(taskReview) bool) (HeadApproval, error) {
	headSHA = strings.TrimSpace(headSHA)
	selection, err := selectReviewsAtHead(jobs, JobPayload{Repo: repo, PullRequest: pullRequest}, headSHA)
	if err != nil {
		return HeadApproval{}, err
	}
	var approval *taskReview
	approvalFolded := false
	untested, untestedWhy := "", ""
	for i := range selection.active {
		review := &selection.active[i]
		switch JobState(review.job.State) {
		case JobCancelled:
			continue
		case JobSucceeded:
		default:
			state := review.job.State
			if JobState(state) == JobFailed && review.payload.Result == nil && review.payload.ReviewPolicyRefusal != nil {
				// #3253: distinct from an availability failure.
				state = "a " + ReviewPolicyRefusalLabel
			}
			return HeadApproval{JobID: review.job.ID, Reason: fmt.Sprintf("review %s at %s is %s", review.job.ID, shortHead(headSHA), state)}, nil
		}
		decision := effectiveReviewDecision(review.payload.Result, blockingSeverity)
		if decision != "approved" {
			if decision == "" {
				decision = "no decision"
			}
			return HeadApproval{JobID: review.job.ID, Reason: fmt.Sprintf("review %s at %s: %s", review.job.ID, shortHead(headSHA), decision)}, nil
		}
		if reviewPartOf(review.payload) != "" {
			continue
		}
		if !RanACheck(*review.payload.Result) {
			untested, untestedWhy = review.job.ID, "tests_run names no check that ran"
			if len(review.payload.Result.TestsRun) == 0 {
				untestedWhy = "tests_run is empty"
			}
			continue
		}
		if eligible != nil && !eligible(*review) {
			continue
		}
		folded := strings.TrimSpace(review.payload.Result.Decision) != "approved"
		if approval == nil || (approvalFolded && !folded) {
			approval, approvalFolded = review, folded
		}
	}
	if approval != nil {
		return HeadApproval{Approved: true, JobID: approval.job.ID, Folded: approvalFolded, ModelFallbacks: approval.payload.ReviewRefusalFallbacks}, nil
	}
	if untested != "" {
		return HeadApproval{JobID: untested, Reason: fmt.Sprintf("approval %s at %s ran no tests (%s)", untested, shortHead(headSHA), untestedWhy)}, nil
	}
	return HeadApproval{Reason: fmt.Sprintf("no approved whole-head review at %s", shortHead(headSHA))}, nil
}
