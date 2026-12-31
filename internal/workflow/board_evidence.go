package workflow

import (
	"slices"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
)

// BoardApproval returns an exact, pre-merge, whole-head approval. This is a
// read of review evidence, not a second merge gate. An in-session change
// without recorded authorship cannot prove an independent review.
func BoardApproval(jobs []db.Job, repo string, pr int, head, severity string, verdicts ...db.BoardVerdict) string {
	var authors []string
	var reviews []taskReview
	implemented := false
	for _, job := range jobs {
		p, err := DecodeJobPayload(job)
		if err != nil || !strings.EqualFold(p.Repo, repo) || p.PullRequest != pr {
			return ""
		}
		if job.Type == "implement" {
			decision := ""
			if job.State == string(JobSucceeded) && !job.RootKilled && p.Result != nil {
				decision = p.Result.Decision
			}
			// A skipped implementation also succeeds, but wrote nothing. Every
			// other one may have, even if it was cancelled.
			if decision == "skipped" {
				continue
			}
			author := effectiveReviewerIdentityName(job, p)
			if author == "" {
				return ""
			}
			authors = append(authors, author)
			implemented = implemented || decision == "implemented" && p.HeadSHA == head
			continue
		}
		// An outside request is neither a daemon verdict nor a veto.
		if job.Type != "review" || job.ExternallyDriven || p.PostMergeReview ||
			db.ReviewRequestPurpose(p.ReviewPurpose, false, "") != db.DefaultReviewPurpose {
			continue
		}
		if strings.TrimSpace(p.HeadSHA) == "" {
			return ""
		}
		if p.HeadSHA == head {
			reviews = append(reviews, taskReview{job: job, payload: p})
		}
	}
	if !implemented {
		return ""
	}
	proof := make(map[string]db.BoardVerdict, len(verdicts))
	for _, v := range verdicts {
		proof[v.JobID] = v
	}
	active := make([]taskReview, 0, len(reviews))
	for _, review := range reviews {
		if !slices.ContainsFunc(reviews, func(later taskReview) bool {
			return boardVerdictReplaces(later, review, head, proof)
		}) {
			active = append(active, review)
		}
	}
	approval := approvalAmongActive(active, head, severity, func(review taskReview) bool {
		job, p := review.job, review.payload
		if proof[job.ID].Uncertain || job.RootKilled || !reviewRowCanRetireAnObjection(job, p, head) {
			return false
		}
		if job.Repo != "" && !strings.EqualFold(job.Repo, repo) || job.PullRequest > 0 && job.PullRequest != pr {
			return false
		}
		reviewer := effectiveReviewerIdentityName(job, p)
		return reviewer != "" && !slices.ContainsFunc(authors, func(author string) bool {
			return strings.EqualFold(author, reviewer)
		})
	})
	if !approval.Approved {
		return ""
	}
	return approval.JobID
}

// boardVerdictReplaces is the merge gate's supersession rule with proven order
// in place of job times. Those can tie within a second and change after the
// verdict. Without an explicit round order or two terminal events, both
// reviews stay active, so an objection or unfinished request is never hidden.
func boardVerdictReplaces(later, earlier taskReview, head string, proof map[string]db.BoardVerdict) bool {
	reviewer := effectiveReviewerIdentityName(later.job, later.payload)
	if reviewer == "" || reviewer != effectiveReviewerIdentityName(earlier.job, earlier.payload) ||
		reviewPartOf(later.payload) != reviewPartOf(earlier.payload) ||
		proof[later.job.ID].Uncertain || !reviewRowCanRetireAnObjection(later.job, later.payload, head) ||
		!isReviewReplacementDecision(later.payload.Result.Decision) {
		return false
	}
	before := proof[earlier.job.ID].Event
	recordedAfter := before != 0 && proof[later.job.ID].Event > before
	laterRound, earlierRound := strings.TrimSpace(later.payload.ReviewRound), strings.TrimSpace(earlier.payload.ReviewRound)
	switch {
	case laterRound == earlierRound:
		return recordedAfter
	case laterRound == "" || earlierRound == "":
		return recordedAfter && isSettledNonVerdictReview(earlier.job, earlier.payload)
	}
	return reviewRoundAfter(laterRound, earlierRound)
}
