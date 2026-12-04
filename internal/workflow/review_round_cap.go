package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/reviewseverity"
)

// THE REVIEW ROUND CAP (#2799, owner decision relayed in gitmoot message
// 592010). Pull requests were running 5-7 review rounds, each finding a new P1
// an earlier round had missed. From a pull request's Nth review round on, a
// finding blocks only if it is P0, continues a finding an earlier round raised,
// or was introduced by the delta since the previously reviewed head. Every other
// open finding is deferred: it stays in the stored verdict, is left out of the
// findings ledger and of later rounds' named findings so it cannot hold the
// merge, and is filed as a follow-up issue. A stop-round deferral that continues
// a prior ledger finding discharges that uid at the deferring head only, through
// the merge gate's own verdict selection (stopRoundDischarges).
//
// DEFERRED MEANS FILED. The issue is filed BEFORE the verdict's terminal write,
// and a finding whose issue could not be filed is not deferred: it keeps
// blocking. So no finding can be dropped from the merge gate without landing in
// GitHub, and nothing has to be retried after the review settles.
//
// A round is a review at a new head of the same pull request, so split parts,
// several reviewers and re-runs at one head all count as one round.

const (
	// ReviewRoundCapAppliedEventKind records that the cap deferred findings.
	ReviewRoundCapAppliedEventKind = "review_round_cap_applied"
	// ReviewRoundCapFilingFailedEventKind records a deferral candidate whose
	// issue could not be filed, which therefore kept blocking.
	ReviewRoundCapFilingFailedEventKind = "review_round_cap_filing_failed"
	// ReviewDeferredIssueLabel labels a deferred finding's follow-up issue.
	ReviewDeferredIssueLabel = "review-deferred"
)

// ReviewRoundCap is the engine-owned stamp on a capped or stopped review verdict.
type ReviewRoundCap struct {
	// Round is this review's round on the pull request; Cap the configured
	// round from which the cap applies; Stop the configured stop round when
	// the stop stage applied.
	Round int `json:"round"`
	Cap   int `json:"cap"`
	Stop  int `json:"stop,omitempty"`
	// Severity is the highest severity among the open findings that still
	// block. Empty means none does, and it is deliberately not omitempty: an
	// empty value is the decision, not a missing one.
	Severity string `json:"severity"`
	// Deferred lists the indices into Findings that no longer block, and
	// Issues the follow-up issue filed for each, in the same order.
	Deferred []int    `json:"deferred"`
	Issues   []string `json:"issues"`
}

// FiledIssues is the stamp's one reading of its Deferred/Issues pairs: finding
// index to filed issue URL. The FIRST pair naming an index decides it, and a
// blank or missing URL means not filed: a deferral without its issue is not a
// deferral, so every reader that relaxes a finding on the stamp's word reads
// this map. A nil or empty stamp gives an empty map.
func (c *ReviewRoundCap) FiledIssues() map[int]string {
	filed := map[int]string{}
	if c == nil {
		return filed
	}
	seen := make(map[int]bool, len(c.Deferred))
	for i, index := range c.Deferred {
		if seen[index] {
			continue
		}
		seen[index] = true
		url := ""
		if i < len(c.Issues) {
			url = strings.TrimSpace(c.Issues[i])
		}
		if url != "" {
			filed[index] = url
		}
	}
	return filed
}

// errFollowUpIssueNoURL is a filing that reported success without the issue's
// URL: nothing would link the deferred finding to where it is still owed.
var errFollowUpIssueNoURL = errors.New("the issue hook returned no issue URL")

// stage names the stage that applied, with its configured round: "stop round
// 6" or "round cap 4".
func (c *ReviewRoundCap) stage() string {
	if c.Stop > 0 {
		return fmt.Sprintf("stop round %d", c.Stop)
	}
	return fmt.Sprintf("round cap %d", c.Cap)
}

// roundCapSplit is a capped review's classification before filing.
type roundCapSplit struct {
	// severity and rank describe the highest open finding that still blocks;
	// rank is len(reviewseverity.Values) when none does.
	severity   string
	rank       int
	candidates []roundCapCandidate
}

type roundCapCandidate struct {
	index    int
	severity string
	rank     int
	wire     reviewFindingWire
}

// keepBlocking folds a candidate back into the blocking set.
func (s *roundCapSplit) keepBlocking(severity string, rank int) {
	if rank < s.rank {
		s.rank = rank
		s.severity = severity
	}
}

// stampReviewRoundCap files the follow-up issues and sets
// payload.Result.RoundCap when the review is at or past its repository's round
// cap or stop round and at least one open finding was deferred. Any failure to
// establish the round, classify the findings or file an issue leaves the
// affected findings blocking.
func (m Mailbox) stampReviewRoundCap(ctx context.Context, job db.Job, payload *JobPayload) {
	if payload == nil || payload.Result == nil {
		return
	}
	payload.Result.RoundCap = nil
	if m.reviewRoundLimits == nil || m.reviewFollowUpIssue == nil || m.store == nil ||
		!strings.EqualFold(strings.TrimSpace(job.Type), "review") ||
		payload.PostMergeReview || payload.PullRequest <= 0 || strings.TrimSpace(payload.HeadSHA) == "" {
		return
	}
	switch strings.TrimSpace(payload.Result.Decision) {
	case "approved", "changes_requested":
	default:
		return
	}
	capLimit, stopLimit := m.reviewRoundLimits(payload.Repo)
	if capLimit <= 0 && stopLimit <= 0 {
		return
	}
	round, err := reviewRoundAtHead(ctx, m.store, job.ID, payload.Repo, payload.PullRequest, payload.HeadSHA)
	if err != nil {
		return
	}
	stopActive := stopLimit > 0 && round >= stopLimit
	capActive := capLimit > 0 && round >= capLimit
	if !stopActive && !capActive {
		return
	}
	role := reviewFollowUpRole(*payload)
	labels := []string{ReviewDeferredIssueLabel, AgentIssueLabel(role)}
	// The generation keeps a retried job's findings, which may differ at the
	// same index, from deduplicating onto the previous run's issues.
	uidPrefix := fmt.Sprintf("%s@%d", job.ID, job.LifecycleGeneration)
	if stopActive {
		m.stampReviewStopRound(ctx, job, payload, round, capLimit, stopLimit, role, labels, uidPrefix)
		return
	}
	split, ok := classifyRoundCapFindings(payload.Result, payload.ReviewScope)
	if !ok {
		return
	}
	stamp := &ReviewRoundCap{Round: round, Cap: capLimit}
	unfiled := roundCapSplit{rank: len(reviewseverity.Values)}
	for _, candidate := range split.candidates {
		finding := renderFollowUpFinding(candidate.wire)
		title := "[review-deferred] " + finding.severity + ": " + finding.title
		if len(title) > postMergeIssueTitleMax {
			title = strings.ToValidUTF8(title[:postMergeIssueTitleMax], "")
		}
		body := fmt.Sprintf("Review round %d of pull request #%d in %s reached the round cap (%d), so this %s finding did not block the merge: it is not P0, does not continue an earlier finding, and the reviewer marked it as already present before the change since the previously reviewed head.\n\n- Pull request: #%d\n- Reviewed head: `%s`\n- Review job: `%s`\n- Severity: %s\n- Location: %s\n\n%s\n",
			round, payload.PullRequest, payload.Repo, capLimit, finding.severity,
			payload.PullRequest, payload.HeadSHA, job.ID, finding.severity, finding.location, finding.detail)
		url, err := m.reviewFollowUpIssue(ctx, FollowUpIssue{Repo: payload.Repo, UID: followUpIssueUID(uidPrefix, candidate.index),
			Title: title, Body: body, Labels: labels, RequireLabels: true})
		if err == nil && strings.TrimSpace(url) == "" {
			err = errFollowUpIssueNoURL
		}
		if err != nil {
			split.keepBlocking(candidate.severity, candidate.rank)
			unfiled.keepBlocking(candidate.severity, candidate.rank)
			_ = m.addEvent(ctx, job.ID, ReviewRoundCapFilingFailedEventKind, fmt.Sprintf(
				"finding[%d] keeps blocking: its follow-up issue could not be filed: %v", candidate.index, err))
			continue
		}
		stamp.Deferred = append(stamp.Deferred, candidate.index)
		stamp.Issues = append(stamp.Issues, url)
	}
	requireBlockingVerdict(ctx, m, job.ID, payload.Result, unfiled)
	if len(stamp.Deferred) == 0 {
		return
	}
	stamp.Severity = split.severity
	payload.Result.RoundCap = stamp
	blocking := stamp.Severity
	if blocking == "" {
		blocking = "none"
	}
	_ = m.addEvent(ctx, job.ID, ReviewRoundCapAppliedEventKind, fmt.Sprintf(
		"review round %d reached the round cap %d: %d finding(s) deferred to follow-up issues %s; highest still-blocking severity %s",
		round, capLimit, len(stamp.Deferred), strings.Join(stamp.Issues, " "), blocking))
	if role != "" && strings.TrimSpace(payload.WorkflowID) != "" {
		_, _ = m.store.InsertWorkflowNote(ctx, db.WorkflowNote{
			WorkflowID: payload.WorkflowID,
			Author:     "gitmoot",
			Body: fmt.Sprintf("Review round %d of %s#%d at %s reached the round cap: %d finding(s) did not block and were filed as follow-up issues: %s. Review job %s.",
				round, payload.Repo, payload.PullRequest, payload.HeadSHA, len(stamp.Issues), strings.Join(stamp.Issues, " "), job.ID),
			Repo:            payload.Repo,
			AddressedTarget: role,
		})
	}
}

// stampReviewStopRound applies the stop-round stage: every open finding that is
// neither P0 nor marked regression_vs_base: true is deferred into ONE follow-up
// issue linked from the PR. If that issue cannot be filed, every candidate
// keeps blocking.
func (m Mailbox) stampReviewStopRound(ctx context.Context, job db.Job, payload *JobPayload, round, capLimit, stopLimit int, role string, labels []string, uidPrefix string) {
	split, ok := classifyStopRoundFindings(payload.Result)
	if !ok {
		return
	}
	title := fmt.Sprintf("[review-deferred] PR #%d: %d finding(s) deferred at review round %d",
		payload.PullRequest, len(split.candidates), round)
	var body strings.Builder
	fmt.Fprintf(&body, "Review round %d of pull request #%d in %s reached the stop round (%d), so these %d finding(s) did not block the merge: none is P0 and none was marked a regression against the base branch.\n\n- Pull request: #%d\n- Reviewed head: `%s`\n- Review job: `%s`\n",
		round, payload.PullRequest, payload.Repo, stopLimit, len(split.candidates),
		payload.PullRequest, payload.HeadSHA, job.ID)
	for _, candidate := range split.candidates {
		finding := renderFollowUpFinding(candidate.wire)
		fmt.Fprintf(&body, "\n### [%s] %s\n- Location: %s\n", finding.severity, finding.title, finding.location)
		if strings.TrimSpace(finding.detail) != "" {
			fmt.Fprintf(&body, "\n%s\n", finding.detail)
		}
	}
	url, err := m.reviewFollowUpIssue(ctx, FollowUpIssue{
		Repo:   payload.Repo,
		UID:    uidPrefix + ":stop",
		Title:  title,
		Body:   body.String(),
		Labels: labels,
		// A receipt requires the labels (#2821): a reused issue without them,
		// or a creation whose labelling failed, is a failed filing.
		RequireLabels: true,
	})
	if err == nil && strings.TrimSpace(url) == "" {
		err = errFollowUpIssueNoURL
	}
	if err != nil {
		unfiled := roundCapSplit{rank: len(reviewseverity.Values)}
		for _, candidate := range split.candidates {
			unfiled.keepBlocking(candidate.severity, candidate.rank)
		}
		_ = m.addEvent(ctx, job.ID, ReviewRoundCapFilingFailedEventKind, fmt.Sprintf(
			"%d finding(s) keep blocking: stop-round follow-up issue could not be filed: %v", len(split.candidates), err))
		requireBlockingVerdict(ctx, m, job.ID, payload.Result, unfiled)
		return
	}
	stamp := &ReviewRoundCap{Round: round, Cap: capLimit, Stop: stopLimit, Severity: split.severity}
	for _, candidate := range split.candidates {
		stamp.Deferred = append(stamp.Deferred, candidate.index)
		stamp.Issues = append(stamp.Issues, url)
	}
	payload.Result.RoundCap = stamp
	blocking := stamp.Severity
	if blocking == "" {
		blocking = "none"
	}
	_ = m.addEvent(ctx, job.ID, ReviewRoundCapAppliedEventKind, fmt.Sprintf(
		"review round %d reached the stop round %d: %d finding(s) deferred to follow-up issue %s; highest still-blocking severity %s",
		round, stopLimit, len(stamp.Deferred), url, blocking))
	if role != "" && strings.TrimSpace(payload.WorkflowID) != "" {
		_, _ = m.store.InsertWorkflowNote(ctx, db.WorkflowNote{
			WorkflowID: payload.WorkflowID,
			Author:     "gitmoot",
			Body: fmt.Sprintf("Review round %d of %s#%d at %s reached the stop round: %d finding(s) did not block and were filed as follow-up issue %s. Review job %s.",
				round, payload.Repo, payload.PullRequest, payload.HeadSHA, len(stamp.Deferred), url, job.ID),
			Repo:            payload.Repo,
			AddressedTarget: role,
		})
	}
}

// requireBlockingVerdict makes sure a candidate whose follow-up issue could not
// be filed still blocks. A reviewer told about the cap may already have
// returned approved, or a severity below the finding's, on the expectation
// that the finding would be filed; without its issue the verdict must say
// changes_requested at least at the finding's severity, which every consumer
// of the stored verdict honors.
func requireBlockingVerdict(ctx context.Context, m Mailbox, jobID string, result *AgentResult, unfiled roundCapSplit) {
	if unfiled.severity == "" {
		return
	}
	changed := false
	if strings.TrimSpace(result.Decision) != "changes_requested" {
		result.Decision = "changes_requested"
		changed = true
	}
	if rank, ok := reviewseverity.Rank(strings.ToUpper(strings.TrimSpace(result.Severity))); !ok || unfiled.rank < rank {
		result.Severity = unfiled.severity
		changed = true
	}
	if changed {
		_ = m.addEvent(ctx, jobID, ReviewRoundCapFilingFailedEventKind, fmt.Sprintf(
			"verdict raised to changes_requested %s: a finding the cap would have deferred has no follow-up issue", result.Severity))
	}
}

// reviewFollowUpRole is the org role a review's follow-ups are addressed to.
func reviewFollowUpRole(payload JobPayload) string {
	if role := strings.TrimSpace(payload.ReviewRequester); role != "" {
		return role
	}
	return strings.TrimSpace(payload.ActingOrgRole)
}

// reviewRoundAtHead returns the review round of head on the pull request: one
// more than the number of OTHER heads that already received a succeeded
// pre-merge verdict. A verdict saved on a job that then failed its result
// checks is not a review round.
func reviewRoundAtHead(ctx context.Context, store *db.Store, jobID, repo string, pullRequest int, head string) (int, error) {
	jobs, err := store.ListReviewJobsForPullRequest(ctx, repo, pullRequest)
	if err != nil {
		return 0, err
	}
	head = strings.ToLower(strings.TrimSpace(head))
	heads := map[string]bool{}
	for _, job := range jobs {
		if job.ID == jobID || job.State != string(JobSucceeded) {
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
// that still block and deferral candidates. It returns ok=false, leaving the
// verdict unstamped, when nothing is a candidate or when any finding cannot be
// classified (undecodable, or open without a canonical severity): the cap only
// relaxes a verdict it can read in full.
func classifyRoundCapFindings(result *AgentResult, scope *ReviewScope) (roundCapSplit, bool) {
	return classifyReviewDeferral(result, func(severity string, wire reviewFindingWire) bool {
		return severity != reviewseverity.P0 && strings.TrimSpace(wire.ContinuesUID) == "" && !findingInDelta(wire, scope)
	})
}

// classifyStopRoundFindings splits a stop-round review's open findings: only
// P0 findings and findings explicitly marked regression_vs_base: true keep
// blocking; every other open finding is a deferral candidate.
func classifyStopRoundFindings(result *AgentResult) (roundCapSplit, bool) {
	return classifyReviewDeferral(result, func(severity string, wire reviewFindingWire) bool {
		return severity != reviewseverity.P0 && !bool(wire.RegressionVsBase)
	})
}

func classifyReviewDeferral(result *AgentResult, deferFinding func(severity string, wire reviewFindingWire) bool) (roundCapSplit, bool) {
	split := roundCapSplit{rank: len(reviewseverity.Values)}
	for index, raw := range result.Findings {
		wire, err := decodeReviewFinding(raw)
		if err != nil {
			return roundCapSplit{}, false
		}
		if effectiveFindingState(wire, findingEvidenceKind(wire, ledgerFindingFile(wire), *result)) != db.FindingOpen {
			continue
		}
		severity := strings.ToUpper(strings.TrimSpace(wire.Severity))
		rank, ok := reviewseverity.Rank(severity)
		if !ok {
			return roundCapSplit{}, false
		}
		if deferFinding(severity, wire) {
			split.candidates = append(split.candidates, roundCapCandidate{index: index, severity: severity, rank: rank, wire: wire})
			continue
		}
		split.keepBlocking(severity, rank)
	}
	if len(split.candidates) == 0 {
		return roundCapSplit{}, false
	}
	return split, true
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

// stopRoundDischarges adds to discharged every prior ledger uid that this
// verdict's stop round deferred into a filed follow-up issue: a finding the
// stamp filed (FiledIssues) whose continues_uid names that uid, qualified by
// the store's own spelling rule (db.QualifyFindingUID). The writer leaves a
// deferred finding out of the ledger, so without this a deferral continuing a
// prior uid would leave that uid holding the merge.
//
// It reads ONE verdict and decides nothing about order: the merge gate calls it
// only for the active (unsuperseded) succeeded pre-merge reviews at the head it
// evaluates, so which verdicts count is the gate's own verdict selection.
func stopRoundDischarges(discharged map[string]bool, repo string, payload JobPayload) {
	if payload.Result == nil || payload.PostMergeReview {
		return
	}
	stamp := payload.Result.RoundCap
	if stamp == nil || stamp.Stop <= 0 {
		return
	}
	for index := range stamp.FiledIssues() {
		if index < 0 || index >= len(payload.Result.Findings) {
			continue
		}
		wire, err := decodeReviewFinding(payload.Result.Findings[index])
		if err != nil {
			continue
		}
		if uid, _ := stopRoundFindingIdentity(wire, *payload.Result); uid != "" {
			discharged[db.QualifyFindingUID(repo, uid)] = true
		}
	}
}

// stopRoundFindingIdentity is the prior uid a finding continues and the state
// the ledger would record for it, by the ledger writer's own rules
// (classifyLedgerFinding, continuationUID), so the `uid` alias and evidence
// downgrades read here exactly as the ledger reads them.
func stopRoundFindingIdentity(wire reviewFindingWire, result AgentResult) (string, db.FindingState) {
	classified := classifyLedgerFinding(wire, result)
	return strings.TrimSpace(continuationUID(wire, classified.declaredState)), classified.state
}

// stopRoundDischargedAtHead is the set of ledger uids that filers, the active
// succeeded reviews at a head, discharge through their stop-round filings
// (stopRoundDischarges), minus every uid that any active review at that head
// (verdicts) still holds open in its current verdict (stopRoundObjections). A
// filing is one verdict; it cannot answer for a concurrent verdict that
// reports the same uid open, whether as a regression, at a severity below the
// blocking threshold, or because that verdict's own filing failed, and whether
// that verdict succeeded or failed. Without this, the filer's receipt would
// drop the uid from the ledger check while the other verdict folds to
// approval, and the merge would pass on a finding an active reviewer holds open.
//
// It reads only those current verdicts, never ledger observation rows, so it
// cannot depend on when an objection's rows are written or be vetoed by the
// stale rows a job retried in place leaves under its own id.
func stopRoundDischargedAtHead(repo string, filers, verdicts []JobPayload) map[string]bool {
	discharged := map[string]bool{}
	for _, payload := range filers {
		stopRoundDischarges(discharged, repo, payload)
	}
	if len(discharged) == 0 {
		return discharged
	}
	for _, payload := range verdicts {
		for uid := range stopRoundObjections(repo, payload) {
			delete(discharged, uid)
		}
	}
	return discharged
}

// StopRoundDischargedAtMerge is the set of ledger uids the merge gate's
// stop-round discharge removed at a merged pull request's head, as of its merge
// time: the gate's own review correlation and verdict selection
// (activeTaskReviews, stopRoundDischargedByReviews), with a filing counted only
// when its review's last write, which carries the receipt, is known and not
// after mergedAt. Every active review at the head still counts as a verdict that
// can hold a uid open, so a later review can only keep a uid, never drop one.
// `gitmoot findings --merged-unresolved` applies it so the report and the gate
// agree on what a pre-merge filing discharged.
func StopRoundDischargedAtMerge(jobs []db.Job, repo string, pullRequest int64, headSHA string, mergedAt time.Time) (map[string]bool, error) {
	headSHA = strings.TrimSpace(headSHA)
	current := JobPayload{Repo: repo, PullRequest: int(pullRequest)}
	var reviewsAtHead []taskReview
	for _, job := range jobs {
		if job.Type != "review" {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil {
			return nil, err
		}
		if !sameCorrelatedTask(current, payload) {
			continue
		}
		if reviewHead := strings.TrimSpace(payload.HeadSHA); reviewHead == "" || reviewHead != headSHA {
			continue
		}
		reviewsAtHead = append(reviewsAtHead, taskReview{job: job, payload: payload})
	}
	activeAtHead, _ := activeTaskReviews(reviewsAtHead, headSHA)
	return stopRoundDischargedByReviews(repo, activeAtHead, func(job db.Job) bool {
		recordedAt, known := parseStoredJobTime(job.UpdatedAt)
		return known && !recordedAt.After(mergedAt)
	}), nil
}

// stopRoundObjections is the set of qualified prior uids that one verdict
// holds open without filing them in its own stamp (FiledIssues). Identity and
// state come from the ledger writer's own classifier (stopRoundFindingIdentity),
// so a `uid`-alias answer the ledger downgrades to OPEN objects, and an answer
// the ledger records as ANSWERED does not. A finding its own stamp filed is the
// disposition that verdict chose for the uid, not an objection.
func stopRoundObjections(repo string, payload JobPayload) map[string]bool {
	objections := map[string]bool{}
	if payload.Result == nil {
		return objections
	}
	filed := payload.Result.RoundCap.FiledIssues()
	for index, raw := range payload.Result.Findings {
		if _, ok := filed[index]; ok {
			continue
		}
		wire, err := decodeReviewFinding(raw)
		if err != nil {
			continue
		}
		if uid, state := stopRoundFindingIdentity(wire, *payload.Result); uid != "" && state == db.FindingOpen {
			objections[db.QualifyFindingUID(repo, uid)] = true
		}
	}
	return objections
}
