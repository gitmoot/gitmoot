package workflow

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
)

// ReviewLoopDetectedEventKind marks a refused review dispatch whose verdict is
// already stable at the requested PR head.
const ReviewLoopDetectedEventKind = "review_loop_detected"

// ReviewScopeUnavailableMarker tags the task event recorded when a follow-up
// review range cannot be scoped from the exact head a reviewer last saw (a
// force-push makes that head DIVERGED, or the compare is truncated). It marks an
// audit record, never a block: blocking wedged the loop permanently, because the
// prior head a scope is derived from only advances when a new review job runs.
const ReviewScopeUnavailableMarker = "cannot safely scope follow-up review"

// ReviewLoopMatch identifies the succeeded review used only as escalation
// evidence. It is intentionally not an AgentResult and cannot be served as a
// cached verdict.
type ReviewLoopMatch struct {
	JobID       string
	Agent       string
	Repo        string
	PullRequest int
	HeadSHA     string
	Decision    string
	EmptyHead   bool
}

// Reason is the actionable refusal shown by both dispatch paths. It names the
// purpose scope (#2171) because the commonest way to hit this is asking the
// same question twice, and the commonest way out is asking a different one.
func (m ReviewLoopMatch) Reason() string {
	if m.EmptyHead {
		return fmt.Sprintf("review loop detected for %s pull request #%d: requested head SHA is empty after succeeded review job %s (%s); supply the current head SHA before retrying",
			m.Repo, m.PullRequest, m.JobID, m.Decision)
	}
	return fmt.Sprintf("review loop detected for %s pull request #%d at head %s: reviewer %s already holds the stable %s decision at this head for this purpose (succeeded review job %s); dispatch a different reviewer, ask a different purpose, or push a new head before retrying",
		m.Repo, m.PullRequest, m.HeadSHA, m.Agent, m.Decision, m.JobID)
}

// DetectReviewLoop refuses a dispatch when any requested agent already produced
// a succeeded verdict at the exact requested head FOR THE SAME PURPOSE (#2171).
// A loop is a repeated answer to the same question, and the question includes
// the purpose: a security review at a head that already carries a code verdict
// is a different question and must not be refused. An empty purpose on either
// side means the default, so every pre-router caller compares as before. Agent identity is the
// boundary: a different agent from the same runtime family is independent for
// merge-gate purposes and remains eligible. An empty requested head proceeds
// only before any succeeded history exists; afterward it fails closed because it
// cannot prove a new commit.
//
// On a match, the event is claimed against the matched succeeded job. No new
// review job is created, and no prior result is returned to the caller.
func DetectReviewLoop(ctx context.Context, store *db.Store, repo string, pullRequest int, headSHA string, requestingAgents []string, purpose string) (ReviewLoopMatch, bool, error) {
	return DetectReviewLoopSuperseding(ctx, store, repo, pullRequest, headSHA, requestingAgents, purpose, "")
}

// DetectReviewLoopSuperseding is DetectReviewLoop for a `review request
// --supersede` re-review (#2405): the verdict of the ONE named superseded job is
// the reason for the request, not loop evidence, so it alone is exempt. Any
// other repeated verdict still refuses, and an empty supersededJobID is exactly
// DetectReviewLoop.
func DetectReviewLoopSuperseding(ctx context.Context, store *db.Store, repo string, pullRequest int, headSHA string, requestingAgents []string, purpose, supersededJobID string) (ReviewLoopMatch, bool, error) {
	matches, err := findRepeatedReviewers(ctx, store, repo, pullRequest, headSHA, requestingAgents, purpose, supersededJobID)
	if err != nil || len(matches) == 0 {
		return ReviewLoopMatch{}, false, err
	}
	return matches[0], true, nil
}

// FindRepeatedReviewers returns exact-head verdict evidence for each requesting
// agent that has already reviewed the head FOR THE REQUESTED PURPOSE (#2171).
// A verdict answering a different purpose is a different question and is not
// loop evidence; an empty purpose on either side means DefaultReviewPurpose, so
// every pre-router caller compares exactly as it did before. The result preserves requester
// order and performs one verdict query for the whole native roster.
func FindRepeatedReviewers(ctx context.Context, store *db.Store, repo string, pullRequest int, headSHA string, requestingAgents []string, purpose string) ([]ReviewLoopMatch, error) {
	return findRepeatedReviewers(ctx, store, repo, pullRequest, headSHA, requestingAgents, purpose, "")
}

// findRepeatedReviewers is FindRepeatedReviewers with the exempt superseded
// job. The exemption is applied BEFORE the review_loop_detected claim (#2406):
// applied after it, every --supersede dispatch stamped the event on the very
// job it re-reviews, reading as if that re-review had been refused.
func findRepeatedReviewers(ctx context.Context, store *db.Store, repo string, pullRequest int, headSHA string, requestingAgents []string, purpose, supersededJobID string) ([]ReviewLoopMatch, error) {
	supersededJobID = strings.TrimSpace(supersededJobID)
	repo = strings.ToLower(strings.TrimSpace(repo))
	headSHA = strings.ToLower(strings.TrimSpace(headSHA))
	verdicts, err := store.SucceededReviewVerdicts(ctx, repo, pullRequest)
	if err != nil {
		return nil, err
	}
	if len(verdicts) == 0 || len(requestingAgents) == 0 {
		return nil, nil
	}

	// A LOOP IS A REPEATED ANSWER TO THE SAME QUESTION (#2172 review round 2).
	// Keyed on agent and head alone, a security request was refused because a
	// code review had already happened at that head - flatly contradicting the
	// documented parallel-purposes contract, and unavoidable by substituting a
	// different agent when the pool holds one or --reviewer names it. Verdicts
	// answering a DIFFERENT purpose are therefore not loop evidence. Everything
	// outside the router carries no purpose on either side, so both default and
	// the comparison is the historical one.
	wantPurpose := strings.ToLower(strings.TrimSpace(purpose))
	if wantPurpose == "" {
		wantPurpose = db.DefaultReviewPurpose
	}
	filtered := verdicts[:0:0]
	for _, verdict := range verdicts {
		got := strings.ToLower(strings.TrimSpace(verdict.ReviewPurpose))
		if got == "" {
			got = db.DefaultReviewPurpose
		}
		if got == wantPurpose {
			filtered = append(filtered, verdict)
		}
	}
	verdicts = filtered
	if len(verdicts) == 0 {
		return nil, nil
	}

	requesters := compactStrings(requestingAgents)
	evidenceByAgent := make(map[string]db.SucceededReviewVerdict, len(verdicts))
	if headSHA != "" {
		for _, verdict := range verdicts {
			if verdict.HeadSHA != headSHA {
				// BEHAVIOUR IS UNCHANGED: the row is still excluded, and no head is
				// written to it. Only the SILENCE changes. A headless verdict
				// vanished from this index with no trace, so a reader counting
				// at-head verdicts could not tell an absent row from an excluded
				// one (#2008). A row at a DIFFERENT head is not this class - it has
				// an engine-observed head and simply is not this one - so only the
				// headless case is recorded.
				if reason, excluded := HeadBoundExclusion(verdict.ExternallyDriven, verdict.HeadSHA); excluded {
					if err := RecordHeadBoundExclusion(ctx, store, verdict.JobID, "review_loop.FindRepeatedReviewers", reason); err != nil {
						return nil, err
					}
				}
				continue
			}
			// A session review persists ActingOrgRole IN PLACE OF an agent, so the
			// bare Agent column indexed it under "" and this check then dropped it.
			// That made a role's own verdict unmatchable by a requester named for
			// that same role (#1950 F2, #2008). The verdict carries the role RAW and
			// the fold stays in one place.
			name, _ := db.ReviewerIdentity(verdict.Agent, verdict.ActingOrgRole)
			agent := strings.ToLower(name)
			if agent == "" {
				continue
			}
			if _, exists := evidenceByAgent[agent]; !exists {
				evidenceByAgent[agent] = verdict
			}
		}
		if len(evidenceByAgent) == 0 {
			return nil, nil
		}
	}

	matches := make([]ReviewLoopMatch, 0, len(requesters))
	seenRequesters := make(map[string]struct{}, len(requesters))
	for _, requester := range requesters {
		key := strings.ToLower(strings.TrimSpace(requester))
		if key == "" {
			continue
		}
		if _, seen := seenRequesters[key]; seen {
			continue
		}
		seenRequesters[key] = struct{}{}

		evidence := verdicts[0]
		if headSHA != "" {
			var ok bool
			evidence, ok = evidenceByAgent[key]
			if !ok {
				continue
			}
		}
		if supersededJobID != "" && evidence.JobID == supersededJobID {
			continue
		}
		// Reported as the RESOLVED identity for the same reason it is indexed as
		// one: a match whose author renders empty names nobody.
		evidenceAgent, _ := db.ReviewerIdentity(evidence.Agent, evidence.ActingOrgRole)
		match := ReviewLoopMatch{
			JobID:       evidence.JobID,
			Agent:       evidenceAgent,
			Repo:        repo,
			PullRequest: pullRequest,
			HeadSHA:     headSHA,
			Decision:    evidence.Decision,
			EmptyHead:   headSHA == "",
		}
		eventHead := headSHA
		if eventHead == "" {
			eventHead = "<empty>"
		}
		message := fmt.Sprintf("repo=%s pull_request=%d head_sha=%s decision=%s matched_job=%s: %s",
			repo, pullRequest, eventHead, evidence.Decision, evidence.JobID, match.Reason())
		if _, err := store.ClaimJobEvent(ctx, db.JobEvent{
			JobID:   evidence.JobID,
			Kind:    ReviewLoopDetectedEventKind,
			Message: message,
		}); err != nil {
			return nil, err
		}
		matches = append(matches, match)
	}
	return matches, nil
}

type reviewScopeCandidate struct {
	job      db.Job
	payload  JobPayload
	round    int
	findings []string
}

// ReviewScopeUnavailableError marks a follow-up RANGE that cannot be scoped from
// the exact head a reviewer last saw (a force-push left it diverged, the compare
// is truncated). HandlePullRequestOpened records it and re-reviews the full PR at
// that head, which re-anchors the prior head for the next round; blocking instead
// wedged the loop for good. A MISSING resolver is a wiring fault rather than an
// unscopable range, so it returns a plain error: the misconfiguration keeps
// surfacing instead of silently degrading every round to a full review.
type ReviewScopeUnavailableError struct {
	Reason string
}

func (e ReviewScopeUnavailableError) Error() string {
	return strings.TrimSpace(e.Reason)
}

// reviewScopeKey identifies one reviewer's follow-up scope. A high-risk round runs a
// single reviewer across several lenses (risk.go maps reviewers round-robin), so the
// lens id is part of the identity, and a ROUTINE round reads a separate aggregate.
// It is a struct, not a concatenated string: nothing validates delegation ids against
// control bytes, so a lens id carrying the reserved separator could otherwise collide
// with another key and overwrite that child's scope.
type reviewScopeKey struct {
	reviewer string
	lens     string
	// routine marks the aggregate a non-lens round reads. It is a distinct field
	// rather than a reserved lens value so no delegation id can name it.
	routine bool
}

func lensScopeKey(reviewer, delegationID string) reviewScopeKey {
	return reviewScopeKey{
		reviewer: strings.ToLower(strings.TrimSpace(reviewer)),
		lens:     strings.ToLower(strings.TrimSpace(delegationID)),
	}
}

// routineScopeKey names the union scope a ROUTINE (non-lens) round reads.
func routineScopeKey(reviewer string) reviewScopeKey {
	return reviewScopeKey{reviewer: strings.ToLower(strings.TrimSpace(reviewer)), routine: true}
}

func reviewScopeFor(scopes map[reviewScopeKey]*ReviewScope, reviewer, delegationID string) *ReviewScope {
	if scope := scopes[lensScopeKey(reviewer, delegationID)]; scope != nil {
		return scope
	}
	// A lens with no prior verdict of its own falls back to this reviewer's prior
	// ROUTINE verdict, never to the routine union: a lens must not inherit findings
	// raised by a sibling lens.
	return scopes[lensScopeKey(reviewer, "")]
}

// reviewScopeUnavailableRecorded reports whether this task already carries a
// review_scope_unavailable record for this PR at this exact head. It matches on that
// IDENTITY, not on the whole reason: the reason embeds the resolver's error text, so a
// second observation of the same unscopable head with a differently-worded transport
// error would otherwise add a duplicate audit row for one head.
//
// This is a read-then-write, so two lifecycle calls racing on the same head can both
// insert. There is no unique key on task_events to claim against, and the cost of the
// race is bounded to a duplicate AUDIT ROW: the dispatch itself is idempotent, and
// duplicate review legs are prevented separately by the exact-head/round guard in
// HandlePullRequestOpened.
func (e Engine) reviewScopeUnavailableRecorded(ctx context.Context, taskID string, pullRequest int, headSHA string) (bool, error) {
	return e.taskHeadEventRecorded(ctx, taskID, "review_scope_unavailable", pullRequest, headSHA)
}

func (e Engine) reviewSkippedStandingObjectionRecorded(ctx context.Context, taskID string, pullRequest int, headSHA string) (bool, error) {
	return e.taskHeadEventRecorded(ctx, taskID, ReviewSkippedStandingObjectionEventKind, pullRequest, headSHA)
}

func (e Engine) taskHeadEventRecorded(ctx context.Context, taskID, kind string, pullRequest int, headSHA string) (bool, error) {
	events, err := e.Store.ListTaskEvents(ctx, taskID)
	if err != nil {
		return false, err
	}
	identity := fmt.Sprintf("pull_request=%d head_sha=%s:", pullRequest, strings.TrimSpace(headSHA))
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == kind && strings.Contains(events[i].Reason, identity) {
			return true, nil
		}
	}
	return false, nil
}

// reviewLegsAtHead returns the reviewers that already have a review job for this task
// at this exact head and round, keyed lowercase, mapped to that job's state.
//
// Two distinct cases, one answer. A QUEUED or RUNNING leg is work in flight, so a
// second leg is a duplicate. A TERMINAL leg cannot be revived by re-enqueue either:
// Enqueue fails on the existing id and the collision check compares derived content
// (payloadMatchesRequest compares Instructions and WorktreePath), so a re-derivation
// whose scope resolved differently — scoped on one poll, degraded to unscoped on the
// next — surfaced a raw `UNIQUE constraint failed: jobs.id` out of the lifecycle and
// re-fired it every poll. Identity is reviewer + head + round, and the deterministic
// id encodes exactly that, so skipping on identity is the idempotent answer to both.
// Re-attempting a HELD leg is the worker's path — the row stays queued and is
// re-dispatched — and nothing here silently retries a terminal verdict, which is the
// pre-existing contract.
//
// IT IS AN ENGINE METHOD RATHER THAN A PURE FUNCTION so it can record why it
// dropped a row (#2008). The alternative was to re-derive the dropped set in the
// caller, which would be a second copy of this filter and would drift from it.
func (e Engine) reviewLegsAtHead(ctx context.Context, jobs []db.Job, event PullRequestEvent, round string) (map[string]string, error) {
	current := JobPayload{Repo: event.Repo, PullRequest: event.PullRequest, TaskID: event.TaskID}
	head := strings.TrimSpace(event.HeadSHA)
	round = strings.TrimSpace(round)
	legs := map[string]string{}
	for _, job := range jobs {
		if job.Type != "review" {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil {
			// An unparseable payload cannot prove a leg exists; the enqueue path stays
			// authoritative for it.
			continue
		}
		if !sameTask(current, payload) {
			continue
		}
		if strings.TrimSpace(payload.HeadSHA) != head || strings.TrimSpace(payload.ReviewRound) != round {
			// BEHAVIOUR UNCHANGED, and no head is written. Only the head-keyed
			// reason is recorded: a row at a DIFFERENT head has an engine-observed
			// head and is simply not this one. A row that is also roundless stays a
			// round-keyed matter, which is a separate slice.
			if reason, excluded := HeadBoundExclusion(job.ExternallyDriven, payload.HeadSHA); excluded {
				if err := RecordHeadBoundExclusion(ctx, e.Store, job.ID, "review_loop.reviewLegsAtHead", reason); err != nil {
					return nil, err
				}
			}
			continue
		}
		if agent := strings.ToLower(strings.TrimSpace(reviewDecisionAgent(job, payload))); agent != "" {
			legs[agent] = job.State
		}
	}
	return legs, nil
}

// reviewScopeForRoutine resolves the scope for a ROUTINE (non-lens) round. It reads
// one key: the union routineScopeAggregates builds from EVERY candidate that reviewer
// has, lens or not. Reading the bare-reviewer key instead lost a preceding high-risk
// round's lens findings entirely (routine -> lens -> routine dropped the lens round),
// and choosing between bare and lens by recency would have dropped whichever side lost.
func reviewScopeForRoutine(scopes map[reviewScopeKey]*ReviewScope, reviewer string) *ReviewScope {
	return scopes[routineScopeKey(reviewer)]
}

// routineScopeAggregates unions ALL of a reviewer's scopes — its bare routine verdict
// and every lens verdict, whatever round each came from — into the one scope a routine
// round reads. Findings and changed files are merged, so no round's live findings are
// dropped, and the OLDEST baseline head is named because its changed-file range is the
// superset that covers every merged baseline. A reviewer with a single bare candidate
// aggregates to a copy of it, so the no-lens path is unchanged.
//
// Candidates are visited in a SORTED order rather than in map order. The merged finding
// list keeps first-seen order, so map-order iteration made the union's finding order —
// and therefore the reviewer's prompt, and therefore Engine.jobID, which hashes
// Instructions — differ between runs on identical inputs.
func routineScopeAggregates(candidates map[reviewScopeKey]reviewScopeCandidate, scopes map[reviewScopeKey]*ReviewScope) map[reviewScopeKey]*ReviewScope {
	merged := make(map[reviewScopeKey]*ReviewScope, len(candidates))
	rounds := make(map[reviewScopeKey]int, len(candidates))
	for _, key := range sortedReviewScopeKeys(candidates) {
		candidate := candidates[key]
		scope := scopes[key]
		if scope == nil {
			continue
		}
		routineKey := routineScopeKey(key.reviewer)
		prior, ok := merged[routineKey]
		if !ok {
			merged[routineKey] = &ReviewScope{
				PreviousHeadSHA:   scope.PreviousHeadSHA,
				MergeBase:         scope.MergeBase,
				Findings:          append([]string(nil), scope.Findings...),
				OutsidePRFindings: append([]string(nil), scope.OutsidePRFindings...),
				ChangedFiles:      append([]string(nil), scope.ChangedFiles...),
			}
			rounds[routineKey] = candidate.round
			continue
		}
		if olderRoutineBaseline(candidate.round, scope.PreviousHeadSHA, rounds[routineKey], prior.PreviousHeadSHA) {
			prior.PreviousHeadSHA = scope.PreviousHeadSHA
			rounds[routineKey] = candidate.round
		}
		prior.Findings = append(prior.Findings, scope.Findings...)
		prior.OutsidePRFindings = append(prior.OutsidePRFindings, scope.OutsidePRFindings...)
		prior.ChangedFiles = append(prior.ChangedFiles, scope.ChangedFiles...)
	}
	for _, scope := range merged {
		scope.Findings = stableUniqueStrings(scope.Findings)
		scope.OutsidePRFindings = stableUniqueStrings(scope.OutsidePRFindings)
		scope.ChangedFiles = sortedUniqueStrings(scope.ChangedFiles)
	}
	return merged
}

// sortedReviewScopeKeys orders a candidate set so every derived union is byte-identical
// across runs. The order groups by reviewer, then that reviewer's own bare routine
// verdict (its lens id is empty, which sorts first), then each lens id: sorting the
// CANDIDATES rather than the merged finding text keeps the grouping the reviewer reads
// in its prompt — its own routine findings, then one stable block per lens.
func sortedReviewScopeKeys(candidates map[reviewScopeKey]reviewScopeCandidate) []reviewScopeKey {
	keys := make([]reviewScopeKey, 0, len(candidates))
	for key := range candidates {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].reviewer != keys[j].reviewer {
			return keys[i].reviewer < keys[j].reviewer
		}
		if keys[i].routine != keys[j].routine {
			return !keys[i].routine
		}
		return keys[i].lens < keys[j].lens
	})
	return keys
}

// olderRoutineBaseline reports whether a candidate scope is the older baseline: the
// earlier round wins, then the lexicographically smaller head so map iteration order
// cannot change which head the aggregate names.
func olderRoutineBaseline(round int, head string, priorRound int, priorHead string) bool {
	if round != priorRound {
		return round < priorRound
	}
	return head < priorHead
}

func (e Engine) followUpReviewScopes(ctx context.Context, event PullRequestEvent, reviewers []string, jobs []db.Job) (map[reviewScopeKey]*ReviewScope, error) {
	wanted := make(map[string]struct{}, len(reviewers))
	for _, reviewer := range reviewers {
		wanted[strings.ToLower(strings.TrimSpace(reviewer))] = struct{}{}
	}
	current := JobPayload{Repo: event.Repo, PullRequest: event.PullRequest, TaskID: event.TaskID}
	candidates := make(map[reviewScopeKey]reviewScopeCandidate, len(wanted))
	for _, job := range jobs {
		if job.Type != "review" {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil {
			return nil, err
		}
		if !sameTask(current, payload) || payload.Result == nil {
			continue
		}
		previousHead := strings.TrimSpace(payload.HeadSHA)
		if previousHead == "" || previousHead == strings.TrimSpace(event.HeadSHA) {
			// Same split as reviewLegsAtHead, and the split is enforced by the
			// SHARED PREDICATE rather than by a local guard here. An earlier
			// version wrapped this in `if previousHead == ""`, which was dead
			// code: HeadBoundExclusion already refuses a non-empty head. It was
			// found by its own test having no mutant that could kill it, and it
			// is worth removing rather than keeping, because a second copy of a
			// rule that currently agrees is what this whole campaign is about.
			if reason, excluded := HeadBoundExclusion(job.ExternallyDriven, previousHead); excluded {
				if err := RecordHeadBoundExclusion(ctx, e.Store, job.ID, "review_loop.followUpReviewScopes", reason); err != nil {
					return nil, err
				}
			}
			continue
		}
		findings := NamedReviewFindings(*payload.Result)
		switch strings.TrimSpace(payload.Result.Decision) {
		case "approved", "changes_requested":
			if job.State != string(JobSucceeded) {
				continue
			}
		case "blocked":
			if job.State != string(JobBlocked) || len(findings) == 0 {
				continue
			}
		default:
			continue
		}
		reviewerKey := strings.ToLower(strings.TrimSpace(reviewDecisionAgent(job, payload)))
		if _, ok := wanted[reviewerKey]; !ok {
			continue
		}
		candidate := reviewScopeCandidate{
			job:      job,
			payload:  payload,
			round:    reviewRoundCount(payload.ReviewRound),
			findings: findings,
		}
		scopeKey := lensScopeKey(reviewerKey, payload.DelegationID)
		if prior, ok := candidates[scopeKey]; !ok || laterReviewScopeCandidate(candidate, prior) {
			candidates[scopeKey] = candidate
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if e.ReviewChangedFiles == nil {
		return nil, fmt.Errorf("scoped follow-up review requires a changed-files resolver")
	}
	baseBranch := ""
	if pull, err := e.Store.GetPullRequest(ctx, event.Repo, int64(event.PullRequest)); err == nil {
		baseBranch = strings.TrimSpace(pull.BaseBranch)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	diffByHead := make(map[string]ReviewScopeDiff, len(candidates))
	scopes := make(map[reviewScopeKey]*ReviewScope, len(candidates))
	for scopeKey, candidate := range candidates {
		previousHead := strings.TrimSpace(candidate.payload.HeadSHA)
		diff, ok := diffByHead[previousHead]
		if !ok {
			var err error
			diff, err = e.ReviewChangedFiles(ctx, event.Repo, event.PullRequest, baseBranch, previousHead, event.HeadSHA)
			if err != nil {
				return nil, fmt.Errorf("resolve review scope from %s to %s: %w", previousHead, event.HeadSHA, err)
			}
			if strings.TrimSpace(diff.MergeBase) == "" {
				return nil, ReviewScopeUnavailableError{Reason: fmt.Sprintf("review scope from %s to %s named no merge base to read the pull request's own change from", previousHead, event.HeadSHA)}
			}
			if diff.EmptyAfterBaseMerge() {
				return nil, baseMergeEmptyScopeError{
					previousHead: previousHead,
					diff:         diff,
					unavailable: ReviewScopeUnavailableError{
						Reason: fmt.Sprintf("review scope from %s to %s: the base was merged in and no own change is proven to have moved, so the pull request is re-read against its merge base", previousHead, event.HeadSHA),
					},
				}
			}
			diff.ChangedFiles = sortedUniqueStrings(diff.ChangedFiles)
			diffByHead[previousHead] = diff
		}
		findings, outside := SplitOutsidePRFindings(candidate.findings, diff)
		scopes[scopeKey] = &ReviewScope{
			PreviousHeadSHA:   previousHead,
			MergeBase:         strings.TrimSpace(diff.MergeBase),
			Findings:          findings,
			OutsidePRFindings: outside,
			ChangedFiles:      append([]string(nil), diff.ChangedFiles...),
		}
	}
	for key, aggregate := range routineScopeAggregates(candidates, scopes) {
		scopes[key] = aggregate
	}
	return scopes, nil
}

func laterReviewScopeCandidate(candidate, prior reviewScopeCandidate) bool {
	if candidate.round != prior.round {
		return candidate.round > prior.round
	}
	if candidate.job.UpdatedAt != prior.job.UpdatedAt {
		return candidate.job.UpdatedAt > prior.job.UpdatedAt
	}
	if candidate.job.CreatedAt != prior.job.CreatedAt {
		return candidate.job.CreatedAt > prior.job.CreatedAt
	}
	return candidate.job.ID > prior.job.ID
}

// NamedReviewFindings renders a verdict's findings as plain strings for a
// bounded follow-up brief. Exported for the review router's delta reviews
// (#2177), which build the same brief from a prior router verdict.
func NamedReviewFindings(result AgentResult) []string {
	findings := make([]string, 0, len(result.Findings))
	filed := result.RoundCap.FiledIssues()
	for index, raw := range result.Findings {
		// A finding the review round cap deferred (#2799) was filed as a
		// follow-up issue; naming it again would let it block the next round.
		if _, deferred := filed[index]; deferred {
			continue
		}
		var text string
		if err := json.Unmarshal(raw, &text); err == nil {
			findings = append(findings, text)
			continue
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err == nil {
			findings = append(findings, compact.String())
		}
	}
	findings = stableUniqueStrings(findings)
	// The summary stands in only for a verdict that named nothing at all; a
	// verdict whose findings were all deferred named them, and they are filed.
	if len(findings) == 0 && result.RoundCap == nil && strings.TrimSpace(result.Decision) == "changes_requested" && strings.TrimSpace(result.Summary) != "" {
		findings = []string{strings.TrimSpace(result.Summary)}
	}
	return findings
}

func stableUniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func sortedUniqueStrings(values []string) []string {
	out := stableUniqueStrings(values)
	sort.Strings(out)
	return out
}

func scopedReviewInstructions(event PullRequestEvent, scope *ReviewScope) string {
	var instructions strings.Builder
	fmt.Fprintf(&instructions, "Review pull request #%d as a scoped follow-up for PR record %s.\n", event.PullRequest, taskLabel(event.TaskID, event.TaskTitle))
	instructions.WriteString(ReviewScopeInstructions(event.HeadSHA, scope))
	return instructions.String()
}

// ReviewDesignChecklist is the advisory design check every review brief carries
// (#2556), adapted from caldoai/skills untangle-codebase. It is bounded to what
// the pull request introduces or touches, and its findings never block: a
// design opinion must not hold a merge the way a correctness defect does.
const ReviewDesignChecklist = "Also check what this pull request adds or changes for design problems: " +
	"hidden links (logic or values copied from elsewhere, or a call order or shared state that callers must just know about), " +
	"needless links (code that reaches into another module's internals, or stable code that now imports something more volatile), " +
	"surplus (pass-through wrappers, config or extension points for things that never vary, dead code), " +
	"and special cases (an if for one value, a parameter for one caller, a swallowed error, a retry or sleep, a disabled test) that a general fix would remove. " +
	"Read code outside the diff when you need it to judge this, but report only problems the diff introduces or touches; " +
	"never report problems that already existed in untouched code, and never ask for a refactor beyond this pull request. " +
	"Report each as a P3 finding with a file:line locator and the simpler shape you would expect. " +
	"These findings never justify changes_requested on their own: approve when nothing else blocks."

// ReviewScopeInstructions renders the bounded-input paragraph shared by the
// engine's follow-up reviews and the review router's delta reviews (#2177).
// The text is identical on both paths deliberately: a reviewer must not be able
// to tell which producer bounded it, or the two briefs drift apart.
//
// The diff base is the merge base, never the prior head (#2682): a range from
// the prior head carries everything a merge of the base branch brought in, and
// reviewing that as this pull request's change blocked PRs on other PRs' code.
func ReviewScopeInstructions(currentHead string, scope *ReviewScope) string {
	var instructions strings.Builder
	fmt.Fprintf(&instructions, "The reviewer last saw exact head %s; the current head is %s; this pull request's merge base with its base branch is %s. ", scope.PreviousHeadSHA, currentHead, scope.MergeBase)
	fmt.Fprintf(&instructions, "Read the listed files' changes against the merge base (git diff %s %s -- <file>), never against the prior head: a range from the prior head also carries whatever a merge of the base branch brought in, and that is not this pull request's change.\n", scope.MergeBase, currentHead)
	instructions.WriteString("Report only defects in lines this pull request adds or changes. Anything else goes under 'Outside this PR' as P3 at most and never justifies changes_requested.\n")
	instructions.WriteString("Named findings still in scope:\n")
	if len(scope.Findings) == 0 {
		instructions.WriteString("- none\n")
	} else {
		for _, finding := range scope.Findings {
			fmt.Fprintf(&instructions, "- %s\n", finding)
		}
	}
	if len(scope.OutsidePRFindings) > 0 {
		instructions.WriteString("Previously reported outside this PR: do not re-raise as blocking:\n")
		for _, finding := range scope.OutsidePRFindings {
			fmt.Fprintf(&instructions, "- %s\n", finding)
		}
	}
	instructions.WriteString("Files whose own changes moved since the reviewer last saw the branch:\n")
	if len(scope.ChangedFiles) == 0 {
		instructions.WriteString("- none\n")
	} else {
		for _, path := range scope.ChangedFiles {
			fmt.Fprintf(&instructions, "- %s\n", path)
		}
	}
	instructions.WriteString("Do not re-review the full PR-to-base diff. Validate the named findings and the listed changed files, inspecting dependencies only as needed to detect defects introduced by those changes. Report each unresolved named finding and each new defect you find.")
	// #2799: the round cap defers a late-round finding only on the reviewer's
	// explicit word that the change since the prior head did not introduce it.
	// The reviewer grades and decides as if there were no cap; the engine
	// applies it, so a finding whose follow-up issue cannot be filed still
	// blocks.
	instructions.WriteString(" Mark each new finding in_delta: true when the change since the prior head introduced it, or in_delta: false when the defect already existed at the prior head; leave in_delta out for an unresolved named finding. Choose decision and severity from every open finding as if no review round cap existed: the engine applies the cap itself.")
	if len(scope.Findings) == 0 && len(scope.ChangedFiles) == 0 {
		instructions.WriteString(" The scope is empty: approve without rereading the full diff.")
	}
	return instructions.String()
}
