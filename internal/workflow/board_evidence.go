package workflow

import (
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
)

// BoardApproval returns an exact, pre-merge, whole-head approval. This is a
// read of review evidence, not a second merge gate. An in-session change
// without recorded authorship cannot prove an independent review.
func BoardApproval(jobs []db.Job, repo string, pr int, head, severity string) string {
	current := JobPayload{Repo: repo, PullRequest: pr}
	impl := collectGateImplementerAttribution(jobs, current, nil)
	if len(impl.agents) == 0 || impl.sawMalformedPayload || impl.sawEmptyAgent {
		return ""
	}
	var reviews []db.Job
	implemented := false
	for _, job := range jobs {
		p, err := DecodeJobPayload(job)
		if err != nil || p.Repo != repo || p.PullRequest != pr {
			return ""
		}
		if job.Type == "implement" {
			if p.HeadSHA == head && job.State == string(JobSucceeded) && !job.RootKilled {
				implemented = true
			}
			continue
		}
		if p.PostMergeReview || db.ReviewRequestPurpose(p.ReviewPurpose, false, "") != db.DefaultReviewPurpose {
			continue
		}
		// An outside request is neither a daemon verdict nor a veto.
		if job.ExternallyDriven {
			continue
		}
		if strings.TrimSpace(p.HeadSHA) == "" {
			return ""
		}
		if p.HeadSHA == head {
			reviews = append(reviews, job)
		}
	}
	if !implemented {
		return ""
	}
	independent := func(review taskReview) bool {
		job, p := review.job, review.payload
		if job.RootKilled || !reviewRowCanRetireAnObjection(job, p, head) {
			return false
		}
		if job.Repo != "" && !strings.EqualFold(job.Repo, repo) || job.PullRequest > 0 && job.PullRequest != pr {
			return false
		}
		author := effectiveReviewerIdentityName(job, p)
		if author == "" {
			return false
		}
		for name := range impl.agents {
			if strings.EqualFold(name, author) {
				return false
			}
		}
		return true
	}
	approval, err := reviewApprovalAtHead(reviews, repo, pr, head, severity, independent)
	if err != nil || !approval.Approved {
		return ""
	}
	return approval.JobID
}
