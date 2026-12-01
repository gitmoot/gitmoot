package workflow

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/reviewseverity"
)

// THE REVIEW ROUND CAP (#2799, owner decision relayed in gitmoot message
// 592010). Pull requests were running 5-7 review rounds, each finding a new P1
// an earlier round had missed. From a pull request's Nth review round on, a
// finding blocks only if it is P0, continues a finding an earlier round raised,
// or was introduced by the delta since the previously reviewed head. Every other
// open finding is deferred: it stays in the stored verdict, is left out of the
// findings ledger so it cannot hold the merge, and is filed as a follow-up issue.
//
// A round is a review at a new head of the same pull request, so split parts,
// several reviewers and re-runs at one head all count as one round.

const (
	// ReviewRoundCapAppliedEventKind records that the cap deferred findings.
	ReviewRoundCapAppliedEventKind = "review_round_cap_applied"
	roundCapFollowupsDoneEvent     = "review_round_cap_followups_done"
	roundCapFollowupErrorEvent     = "review_round_cap_followup_error"
	roundCapIssueLabel             = "review-deferred"
)

// ReviewRoundCap is the engine-owned stamp on a capped review verdict.
type ReviewRoundCap struct {
	// Round is this review's round on the pull request; Cap the configured
	// round from which the cap applies.
	Round int `json:"round"`
	Cap   int `json:"cap"`
	// Severity is the highest severity among the open findings that still
	// block. Empty means none does, and it is deliberately not omitempty: an
	// empty value is the decision, not a missing one.
	Severity string `json:"severity"`
	// Deferred lists the indices into Findings that no longer block.
	Deferred []int `json:"deferred"`
}

// Defers reports whether the stamp deferred the finding at index.
func (c *ReviewRoundCap) Defers(index int) bool {
	if c == nil {
		return false
	}
	for _, deferred := range c.Deferred {
		if deferred == index {
			return true
		}
	}
	return false
}

// stampReviewRoundCap sets payload.Result.RoundCap when the review is at or past
// its repository's round cap and at least one open finding is deferred. Any
// failure to establish the round leaves the verdict unstamped, which keeps
// every finding blocking.
func (m Mailbox) stampReviewRoundCap(ctx context.Context, job db.Job, payload *JobPayload) {
	if payload == nil || payload.Result == nil {
		return
	}
	payload.Result.RoundCap = nil
	if m.reviewRoundCap == nil || m.store == nil || !strings.EqualFold(strings.TrimSpace(job.Type), "review") ||
		payload.PostMergeReview || payload.PullRequest <= 0 || strings.TrimSpace(payload.HeadSHA) == "" {
		return
	}
	limit := m.reviewRoundCap(payload.Repo)
	if limit <= 0 {
		return
	}
	round, err := reviewRoundAtHead(ctx, m.store, job.ID, payload.Repo, payload.PullRequest, payload.HeadSHA)
	if err != nil || round < limit {
		return
	}
	stamp, ok := classifyRoundCapFindings(payload.Result, payload.ReviewScope)
	if !ok {
		return
	}
	stamp.Round = round
	stamp.Cap = limit
	payload.Result.RoundCap = stamp
	blocking := stamp.Severity
	if blocking == "" {
		blocking = "none"
	}
	_ = m.addEvent(ctx, job.ID, ReviewRoundCapAppliedEventKind, fmt.Sprintf(
		"review round %d reached the round cap %d: %d finding(s) deferred to follow-up issues; highest still-blocking severity %s",
		round, limit, len(stamp.Deferred), blocking))
}

// reviewRoundAtHead returns the review round of head on the pull request: one
// more than the number of OTHER heads that already received a verdict.
func reviewRoundAtHead(ctx context.Context, store *db.Store, jobID, repo string, pullRequest int, head string) (int, error) {
	jobs, err := store.ListReviewJobsForPullRequest(ctx, repo, pullRequest)
	if err != nil {
		return 0, err
	}
	head = strings.ToLower(strings.TrimSpace(head))
	heads := map[string]bool{}
	for _, job := range jobs {
		if job.ID == jobID {
			continue
		}
		prior, err := DecodeJobPayload(job)
		if err != nil || prior.Result == nil || prior.PostMergeReview {
			continue
		}
		switch strings.TrimSpace(prior.Result.Decision) {
		case "approved", "changes_requested":
		default:
			continue
		}
		priorHead := strings.ToLower(strings.TrimSpace(prior.HeadSHA))
		if priorHead == "" || priorHead == head {
			continue
		}
		heads[priorHead] = true
	}
	return len(heads) + 1, nil
}

// classifyRoundCapFindings splits a capped review's open findings into those
// that still block and those deferred. It returns ok=false, leaving the verdict
// unstamped, when nothing is deferred or when any finding cannot be classified
// (undecodable, or open without a canonical severity): the cap only relaxes a
// verdict it can read in full.
func classifyRoundCapFindings(result *AgentResult, scope *ReviewScope) (*ReviewRoundCap, bool) {
	stamp := &ReviewRoundCap{}
	bestRank := len(reviewseverity.Values)
	for index, raw := range result.Findings {
		wire, err := decodeReviewFinding(raw)
		if err != nil {
			return nil, false
		}
		if effectiveFindingState(wire, findingEvidenceKind(wire, ledgerFindingFile(wire), *result)) != db.FindingOpen {
			continue
		}
		severity := strings.ToUpper(strings.TrimSpace(wire.Severity))
		rank, ok := reviewseverity.Rank(severity)
		if !ok {
			return nil, false
		}
		if severity != reviewseverity.P0 && strings.TrimSpace(wire.ContinuesUID) == "" && !findingInDelta(wire, scope) {
			stamp.Deferred = append(stamp.Deferred, index)
			continue
		}
		if rank < bestRank {
			bestRank = rank
			stamp.Severity = severity
		}
	}
	if len(stamp.Deferred) == 0 {
		return nil, false
	}
	return stamp, true
}

// findingInDelta reports whether a finding counts as introduced by the delta
// since the previously reviewed head. Only an explicit in_delta:false on a
// scoped review moves a finding out of the delta: a review without a scope was
// never told what the delta is, and a finding that does not say is treated as
// in the delta, so silence keeps it blocking.
func findingInDelta(wire reviewFindingWire, scope *ReviewScope) bool {
	if scope == nil || strings.TrimSpace(scope.PreviousHeadSHA) == "" {
		return true
	}
	return wire.InDelta == nil || *wire.InDelta
}

// fileRoundCapFollowUps files one follow-up issue per finding the round cap
// deferred, labelled review-deferred and agent:<role>. It never fails the
// review: a follow-up that cannot be filed is recorded as a job event. The
// issue hook dedupes on the finding-uid line, so a retried advance returns the
// issue it already filed.
func (e Engine) fileRoundCapFollowUps(ctx context.Context, job db.Job, payload JobPayload) {
	if e.Store == nil || payload.Result == nil || payload.Result.RoundCap == nil || len(payload.Result.RoundCap.Deferred) == 0 {
		return
	}
	done, err := e.Store.JobHasEventWithPrefix(ctx, job.ID, roundCapFollowupsDoneEvent, "")
	if err != nil || done {
		return
	}
	stamp := payload.Result.RoundCap
	role := strings.TrimSpace(payload.ReviewRequester)
	if role == "" {
		role = strings.TrimSpace(payload.ActingOrgRole)
	}
	labels := []string{roundCapIssueLabel, PostMergeReviewP2IssueLabels(role)[1]}
	var urls []string
	failed := false
	for _, index := range stamp.Deferred {
		if index < 0 || index >= len(payload.Result.Findings) {
			continue
		}
		if e.PostMergeFollowUpIssue == nil {
			e.addPostMergeEvent(ctx, job.ID, roundCapFollowupErrorEvent, "issue hook not wired")
			failed = true
			break
		}
		wire, err := decodeReviewFinding(payload.Result.Findings[index])
		if err != nil {
			continue
		}
		finding := followUpFindingFrom(job.ID, index, wire)
		title := "[review-deferred] " + finding.severity + ": " + finding.title
		if len(title) > postMergeIssueTitleMax {
			title = strings.ToValidUTF8(title[:postMergeIssueTitleMax], "")
		}
		body := fmt.Sprintf("Review round %d of pull request #%d in %s reached the round cap (%d), so this %s finding did not block the merge: it is not P0 and the reviewer did not attribute it to the change since the previously reviewed head.\n\n- Pull request: #%d\n- Reviewed head: `%s`\n- Review job: `%s`\n- Severity: %s\n- Location: %s\n\n%s\n\nfinding-uid: %s\n",
			stamp.Round, payload.PullRequest, payload.Repo, stamp.Cap, finding.severity,
			payload.PullRequest, payload.HeadSHA, job.ID, finding.severity, finding.location, finding.detail, finding.uid)
		url, err := e.PostMergeFollowUpIssue(ctx, payload.Repo, title, body, labels)
		if err != nil {
			e.addPostMergeEvent(ctx, job.ID, roundCapFollowupErrorEvent, "issue "+finding.uid+": "+err.Error())
			failed = true
			continue
		}
		urls = append(urls, url)
	}
	if len(urls) > 0 && role != "" && strings.TrimSpace(payload.WorkflowID) != "" {
		body := fmt.Sprintf("Review round %d of %s#%d at %s reached the round cap: %d finding(s) did not block and were filed as follow-up issues: %s. Review job %s.",
			stamp.Round, payload.Repo, payload.PullRequest, payload.HeadSHA, len(urls), strings.Join(urls, " "), job.ID)
		if err := e.addressPostMergeRole(ctx, payload, role, body); err != nil {
			e.addPostMergeEvent(ctx, job.ID, roundCapFollowupErrorEvent, "note: "+err.Error())
		}
	}
	if failed {
		// No done marker: the next advance retries, and the hook's finding-uid
		// dedupe keeps the issues already filed from being filed twice.
		return
	}
	e.addPostMergeEvent(ctx, job.ID, roundCapFollowupsDoneEvent,
		"deferred="+strconv.Itoa(len(stamp.Deferred))+" issues="+strings.Join(urls, ","))
}
