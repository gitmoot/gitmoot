package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/reviewseverity"
)

const (
	postMergeFollowupsDoneEvent       = "post_merge_followups_done"
	postMergeFollowupErrorEvent       = "post_merge_followup_error"
	postMergeFollowupUnaddressedEvent = "post_merge_followup_unaddressed"
	postMergeIssueLabel               = "review-p2"
	postMergeUnassignedAgentLabel     = "agent:unassigned"
	postMergeIssueTitleMax            = 200
)

// PostMergeReviewP2IssueLabels returns the canonical GitHub issue labels used
// when filing and querying post-merge P2 follow-up issues for an org role.
func PostMergeReviewP2IssueLabels(role string) []string {
	return []string{postMergeIssueLabel, AgentIssueLabel(role)}
}

// AgentIssueLabel is the agent:<role> label a review follow-up issue is
// addressed with, or agent:unassigned when no role is known.
func AgentIssueLabel(role string) string {
	if role = strings.TrimSpace(role); role != "" {
		return "agent:" + role
	}
	return postMergeUnassignedAgentLabel
}

// followUpFinding is one decoded finding rendered for a follow-up issue or
// note. It carries no identity: an issue's dedupe uid belongs to the filing
// site (followUpIssueUID), because the stop round renders many findings into
// one issue.
type followUpFinding struct {
	severity string
	title    string
	detail   string
	location string
}

// postMergeFinding is a rendered finding that is filed as its own issue.
type postMergeFinding struct {
	followUpFinding
	uid string
}

// handlePostMergeReview turns a review of an already-merged head (#2265 level
// 2) into follow-ups. The head has shipped, so no verdict here can block or
// merge anything: P0/P1 findings message the requesting role to fix or revert
// today, P2 findings each become a labelled issue, and P3 is left to the
// verdict itself. It never fails the review: a follow-up that cannot be filed
// is recorded as a job event, and the requester still receives the verdict.
func (e Engine) handlePostMergeReview(ctx context.Context, job db.Job, payload JobPayload) error {
	events, err := e.Store.ListJobEvents(ctx, job.ID)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event.Kind == postMergeFollowupsDoneEvent {
			return nil
		}
	}
	var findings []json.RawMessage
	if payload.Result != nil {
		findings = payload.Result.Findings
	}
	urgent, followups := classifyPostMergeFindings(job.ID, findings)
	role := strings.TrimSpace(payload.ReviewRequester)
	if role == "" {
		role = strings.TrimSpace(payload.ActingOrgRole)
	}
	subject := fmt.Sprintf("%s#%d at %s", payload.Repo, payload.PullRequest, payload.HeadSHA)
	addressed := role != "" && strings.TrimSpace(payload.WorkflowID) != ""
	if !addressed && len(urgent)+len(followups) > 0 {
		e.addPostMergeEvent(ctx, job.ID, postMergeFollowupUnaddressedEvent,
			fmt.Sprintf("no role or workflow to message (role=%q workflow=%q); issues are still filed", role, payload.WorkflowID))
	}

	if len(urgent) > 0 && addressed {
		titles := make([]string, 0, len(urgent))
		for _, finding := range urgent {
			titles = append(titles, finding.severity+": "+finding.title)
		}
		body := fmt.Sprintf("Post-merge review of %s found %d P0/P1 finding(s): %s. Fix or revert today, and pause further deploys of this area until it is handled. Review job %s.",
			subject, len(urgent), strings.Join(titles, "; "), job.ID)
		if err := e.addressPostMergeRole(ctx, payload, role, body); err != nil {
			e.addPostMergeEvent(ctx, job.ID, postMergeFollowupErrorEvent, "P1 note: "+err.Error())
		}
	}

	var urls []string
	issueLabels := PostMergeReviewP2IssueLabels(role)
	for _, finding := range followups {
		if e.PostMergeFollowUpIssue == nil {
			e.addPostMergeEvent(ctx, job.ID, postMergeFollowupErrorEvent, "issue hook not wired")
			break
		}
		title := "[review-p2] " + finding.title
		if len(title) > postMergeIssueTitleMax {
			title = strings.ToValidUTF8(title[:postMergeIssueTitleMax], "")
		}
		body := fmt.Sprintf("Post-merge review found a P2 finding in %s.\n\n- Pull request: #%d\n- Merged head: `%s`\n- Review job: `%s`\n- Severity: %s\n- Location: %s\n\n%s\n\nFix within a few days.\n",
			payload.Repo, payload.PullRequest, payload.HeadSHA, job.ID, finding.severity, finding.location, finding.detail)
		url, err := e.PostMergeFollowUpIssue(ctx, FollowUpIssue{Repo: payload.Repo, UID: finding.uid,
			Title: title, Body: body, Labels: issueLabels})
		if err != nil {
			e.addPostMergeEvent(ctx, job.ID, postMergeFollowupErrorEvent, "P2 issue "+finding.uid+": "+err.Error())
			continue
		}
		urls = append(urls, url)
	}
	if len(urls) > 0 && addressed {
		body := fmt.Sprintf("Post-merge review of %s filed %d P2 issue(s): %s. Fix within a few days. Review job %s.",
			subject, len(urls), strings.Join(urls, " "), job.ID)
		if err := e.addressPostMergeRole(ctx, payload, role, body); err != nil {
			e.addPostMergeEvent(ctx, job.ID, postMergeFollowupErrorEvent, "P2 note: "+err.Error())
		}
	}
	e.addPostMergeEvent(ctx, job.ID, postMergeFollowupsDoneEvent,
		fmt.Sprintf("p1=%d p2=%d issues=%s", len(urgent), len(followups), strings.Join(urls, ",")))
	return nil
}

func (e Engine) addressPostMergeRole(ctx context.Context, payload JobPayload, role, body string) error {
	_, err := e.Store.InsertWorkflowNote(ctx, db.WorkflowNote{
		WorkflowID:      payload.WorkflowID,
		Author:          "gitmoot",
		Body:            body,
		Repo:            payload.Repo,
		AddressedTarget: role,
	})
	return err
}

func (e Engine) addPostMergeEvent(ctx context.Context, jobID, kind, message string) {
	_ = e.Store.AddJobEvent(ctx, db.JobEvent{JobID: jobID, Kind: kind, Message: message})
}

// classifyPostMergeFindings splits open findings into P0/P1 (fix or revert now)
// and P2 (file an issue). Answered and withdrawn findings, P3, and anything
// without a canonical severity are dropped: the verdict still carries them.
func classifyPostMergeFindings(jobID string, findings []json.RawMessage) (urgent, followups []postMergeFinding) {
	for index, raw := range findings {
		// The same field-by-field decode as the ledger writer, so a P0-P2 whose
		// evidence is an array still raises its follow-up.
		wire, err := decodeReviewFinding(raw)
		if err != nil {
			continue
		}
		state := strings.ToLower(firstNonEmptyLedgerText(strings.TrimSpace(wire.State), strings.TrimSpace(wire.Disposition)))
		if state == string(db.FindingAnswered) || state == string(db.FindingWithdrawn) {
			continue
		}
		severity := strings.ToUpper(strings.TrimSpace(wire.Severity))
		rank, ok := reviewseverity.Rank(severity)
		if !ok || rank > 2 {
			continue
		}
		finding := postMergeFinding{followUpFinding: renderFollowUpFinding(wire), uid: followUpIssueUID(jobID, index)}
		if rank <= 1 {
			urgent = append(urgent, finding)
		} else {
			followups = append(followups, finding)
		}
	}
	return urgent, followups
}

// PostMergeFindingsNeedUrgentAction reports whether a post-merge review with
// these findings would message the fix-or-revert action: an open P0 or P1, by
// the same classifier handlePostMergeReview uses (#2854).
func PostMergeFindingsNeedUrgentAction(findings []json.RawMessage) bool {
	urgent, _ := classifyPostMergeFindings("", findings)
	return len(urgent) > 0
}

// followUpIssueUID is the dedupe uid of the issue filed for ONE finding: the
// finding's index under the filing job's prefix.
func followUpIssueUID(prefix string, index int) string {
	return fmt.Sprintf("%s/%d", prefix, index)
}

// renderFollowUpFinding renders one decoded finding for a follow-up issue or
// note: the post-merge P2 issues and the round cap's and stop round's deferred
// findings (#2799). A finding whose only concern text is its rationale is a
// supported shape, so the rationale is the last detail fallback and, through
// it, the title fallback.
func renderFollowUpFinding(wire reviewFindingWire) followUpFinding {
	detail := firstNonEmptyLedgerText(strings.TrimSpace(wire.Detail), strings.TrimSpace(wire.Body),
		strings.TrimSpace(wire.Evidence), strings.TrimSpace(wire.Details), strings.TrimSpace(wire.Finding),
		strings.TrimSpace(wire.Message), strings.TrimSpace(wire.Description), strings.TrimSpace(wire.Rationale))
	title := firstNonEmptyLedgerText(strings.TrimSpace(wire.Title), strings.TrimSpace(wire.Summary))
	if title == "" {
		title = detail
		if len(title) > 120 {
			title = title[:120]
		}
	}
	location := strings.TrimSpace(wire.File)
	if location != "" && wire.Line > 0 {
		location = location + ":" + strconv.Itoa(wire.Line)
	}
	if location == "" {
		location = firstNonEmptyLedgerText(strings.TrimSpace(wire.Location), wire.locator(), "not stated")
	}
	return followUpFinding{
		severity: strings.ToUpper(strings.TrimSpace(wire.Severity)),
		title:    title,
		detail:   detail,
		location: location,
	}
}
