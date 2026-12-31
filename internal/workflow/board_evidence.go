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
	var implementations, reviews []db.Job
	implemented := false
	for _, job := range jobs {
		p, err := DecodeJobPayload(job)
		if err != nil || !strings.EqualFold(p.Repo, repo) || p.PullRequest != pr {
			return ""
		}
		implementation := job.Type == "implement"
		if !implementation {
			// An outside request is neither a daemon verdict nor a veto.
			if job.ExternallyDriven || p.PostMergeReview ||
				db.ReviewRequestPurpose(p.ReviewPurpose, false, "") != db.DefaultReviewPurpose {
				continue
			}
			if strings.TrimSpace(p.HeadSHA) == "" {
				return ""
			}
			if p.HeadSHA != head {
				continue
			}
		}
		// The gate correlates literal names. Canonicalize only the private
		// projection, never the recorded payload or the gate's own inputs.
		if p.Repo != repo {
			p.Repo = repo
			job.Payload, err = marshalPayload(p)
			if err != nil {
				return ""
			}
		}
		if !implementation {
			reviews = append(reviews, job)
			continue
		}
		implementations = append(implementations, job)
		// A skipped implementation also succeeds, but wrote nothing.
		if p.HeadSHA == head && job.State == string(JobSucceeded) && !job.RootKilled &&
			p.Result != nil && p.Result.Decision == "implemented" {
			implemented = true
		}
	}
	if !implemented {
		return ""
	}
	impl := collectGateImplementerAttribution(implementations, current, nil)
	if len(impl.agents) == 0 || impl.sawMalformedPayload || impl.sawEmptyAgent {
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
