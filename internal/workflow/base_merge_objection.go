package workflow

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/reviewseverity"
)

// StandingBaseMergeObjection is a proven prior blocking changes_requested
// verdict whose open blocking findings still stand at a base-merge-only head
// (#2904): the pull request merged its base branch in without changing its own
// diff, so running another full review would only re-report the same unfixed
// findings. Nothing changes what counts as a verdict or how the merge gate
// decides; the PR stays blocked until the findings are fixed (or --full forces
// a fresh review).
type StandingBaseMergeObjection struct {
	Job           db.Job
	Payload       JobPayload
	PriorHead     string
	MergeBase     string
	OpenFindings  []string
	FormattedList []string
}

// ReviewSkippedStandingObjectionEventKind records on a pull request's task that
// native review dispatch skipped a base-merge-only head because an earlier
// blocking changes_requested verdict still stands (#2904).
const ReviewSkippedStandingObjectionEventKind = "review_skipped_standing_objection"

type openBlockingFinding struct {
	raw       string
	formatted string
}

// OpenBlockingReviewFindings returns the open, non-deferred findings in result
// that meet blockingSeverity when result's effective decision is
// changes_requested. Any verdict whose effective decision is not
// changes_requested (including approved, folded approved-with-notes, blocked, or
// failed) returns nil. A changes_requested verdict with zero provably open
// blocking findings also returns nil so callers fail closed and run a normal
// review.
func OpenBlockingReviewFindings(result *AgentResult, blockingSeverity string) (raw []string, formatted []string) {
	items := collectOpenBlockingFindings(result, blockingSeverity)
	if len(items) == 0 {
		return nil, nil
	}
	raw = make([]string, 0, len(items))
	formatted = make([]string, 0, len(items))
	for _, item := range items {
		raw = append(raw, item.raw)
		formatted = append(formatted, item.formatted)
	}
	return raw, formatted
}

func collectOpenBlockingFindings(result *AgentResult, blockingSeverity string) []openBlockingFinding {
	if result == nil || EffectiveReviewDecision(result, blockingSeverity) != "changes_requested" {
		return nil
	}
	threshold := normalizedReviewBlockingSeverity(blockingSeverity)
	filed := result.RoundCap.FiledIssues()
	verdictSeverity := strings.ToUpper(strings.TrimSpace(result.Severity))
	var out []openBlockingFinding
	seen := make(map[string]struct{}, len(result.Findings))
	for index, entry := range result.Findings {
		if _, deferred := filed[index]; deferred {
			continue
		}
		var text string
		if err := json.Unmarshal(entry, &text); err == nil {
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			if _, dup := seen[text]; dup {
				continue
			}
			seen[text] = struct{}{}
			label := text
			if verdictSeverity != "" {
				label = fmt.Sprintf("[%s] %s", verdictSeverity, text)
			}
			out = append(out, openBlockingFinding{raw: text, formatted: label})
			continue
		}
		wire, err := decodeReviewFinding(entry)
		if err != nil {
			// Unreadable finding element: fail closed by treating the verdict as
			// uncertain rather than guessing whether it blocks.
			return nil
		}
		if classifyLedgerFinding(wire, *result).state != db.FindingOpen {
			continue
		}
		sev := strings.ToUpper(strings.TrimSpace(wire.Severity))
		if sev == "" {
			sev = verdictSeverity
		}
		if !reviewseverity.Blocks(sev, threshold) {
			continue
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, entry); err != nil {
			return nil
		}
		key := compact.String()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, openBlockingFinding{
			raw:       key,
			formatted: formatStandingFinding(wire, sev),
		})
	}
	return out
}

func formatStandingFinding(wire reviewFindingWire, severity string) string {
	var b strings.Builder
	if severity != "" {
		fmt.Fprintf(&b, "[%s] ", severity)
	}
	loc := strings.TrimSpace(wire.File)
	if loc != "" {
		if wire.Line > 0 {
			loc = fmt.Sprintf("%s:%d", loc, wire.Line)
		}
	} else if wire.Location != "" {
		loc = strings.TrimSpace(wire.Location)
	}
	title := strings.TrimSpace(wire.Title)
	if title == "" {
		title = strings.TrimSpace(wire.Detail)
		if len(title) > 160 {
			title = title[:157] + "..."
		}
	}
	switch {
	case loc != "" && title != "":
		fmt.Fprintf(&b, "%s: %s", loc, title)
	case title != "":
		b.WriteString(title)
	case loc != "":
		b.WriteString(loc)
	default:
		b.WriteString("blocking finding")
	}
	return b.String()
}

// StandingBaseMergeFindings filters open blocking findings against diff,
// keeping only findings that provably belong to the pull request's own diff and
// were not touched by the base merge (mbPrev..mbHead). If every finding was
// outside the PR's own diff or in files modified by the base merge, returns
// nil so callers fail closed and run a normal review.
func StandingBaseMergeFindings(result *AgentResult, blockingSeverity string, diff ReviewScopeDiff) (raw []string, formatted []string) {
	items := collectOpenBlockingFindings(result, blockingSeverity)
	if len(items) == 0 {
		return nil, nil
	}
	rawAll := make([]string, len(items))
	for i, item := range items {
		rawAll[i] = item.raw
	}
	keptRaw, _ := SplitOutsidePRFindings(rawAll, diff)
	keptSet := make(map[string]struct{}, len(keptRaw))
	for _, r := range keptRaw {
		keptSet[r] = struct{}{}
	}
	baseChanged := make(map[string]struct{}, len(diff.BaseChangedFiles))
	for _, p := range diff.BaseChangedFiles {
		baseChanged[cleanFindingPath(p)] = struct{}{}
	}
	baseTouchedOwn := false
	for _, p := range diff.OwnFiles {
		if _, touched := baseChanged[cleanFindingPath(p)]; touched {
			baseTouchedOwn = true
			break
		}
	}
	for _, item := range items {
		if _, ok := keptSet[item.raw]; !ok {
			continue
		}
		locators := findingLocators(item.raw)
		if len(locators) == 0 {
			// A finding with no file locator cannot be proved untouched when the
			// base merge also modified a file in the PR's own diff.
			if baseTouchedOwn {
				continue
			}
		} else {
			allTouchedByBase := true
			for _, loc := range locators {
				if _, touched := baseChanged[cleanFindingPath(loc.path)]; !touched {
					allTouchedByBase = false
					break
				}
			}
			if allTouchedByBase {
				continue
			}
		}
		raw = append(raw, item.raw)
		formatted = append(formatted, item.formatted)
	}
	return raw, formatted
}

type standingVerdictRow struct {
	job     db.Job
	payload JobPayload
	head    string
}

func laterStandingVerdict(candidate, prior standingVerdictRow) bool {
	if candidate.job.UpdatedAt != prior.job.UpdatedAt {
		return candidate.job.UpdatedAt > prior.job.UpdatedAt
	}
	if candidate.job.CreatedAt != prior.job.CreatedAt {
		return candidate.job.CreatedAt > prior.job.CreatedAt
	}
	return candidate.job.ID > prior.job.ID
}

// SelectStandingBaseMergeObjectionCandidate is the pure snapshot selector for
// #2904. Given all review jobs for a pull request, it fails closed (returning
// ok=false) whenever:
//   - any review row for the PR fails DecodeJobPayload;
//   - any review row (in any state) already exists at headSHA for wantPurpose;
//   - no prior succeeded pre-merge verdict for wantPurpose is a strict ancestor
//     of headSHA, or ancestry cannot be established cleanly and linearly;
//   - a succeeded externally-driven headless review landed at or after the
//     latest ancestor verdict; or
//   - no unsuperseded per-reviewer verdict at that latest ancestor head is an
//     effective blocking changes_requested with open blocking findings.
func SelectStandingBaseMergeObjectionCandidate(
	jobs []db.Job,
	repo string,
	pullRequest int,
	headSHA string,
	wantPurpose string,
	blockingSeverity string,
	isAncestor func(ancestor, descendant string) (bool, error),
) (StandingBaseMergeObjection, bool) {
	headSHA = strings.ToLower(strings.TrimSpace(headSHA))
	repo = strings.ToLower(strings.TrimSpace(repo))
	wantPurpose = strings.ToLower(strings.TrimSpace(wantPurpose))
	if wantPurpose == "" {
		wantPurpose = db.DefaultReviewPurpose
	}
	if repo == "" || pullRequest <= 0 || headSHA == "" || isAncestor == nil {
		return StandingBaseMergeObjection{}, false
	}

	var candidates []standingVerdictRow
	var latestHeadlessUpdatedAt string
	for _, job := range jobs {
		if !strings.EqualFold(strings.TrimSpace(job.Type), "review") {
			continue
		}
		if strings.TrimSpace(job.Repo) != "" && !strings.EqualFold(strings.TrimSpace(job.Repo), repo) {
			continue
		}
		if job.PullRequest > 0 && job.PullRequest != pullRequest {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil {
			// Unreadable row: cannot prove whether it is a newer verdict or
			// an existing review at head. Fail closed -> normal review.
			return StandingBaseMergeObjection{}, false
		}
		if !strings.EqualFold(strings.TrimSpace(payload.Repo), repo) || payload.PullRequest != pullRequest {
			continue
		}
		purpose := strings.ToLower(strings.TrimSpace(db.ReviewRequestPurpose(payload.ReviewPurpose, payload.PostMergeReview, payload.ReviewPart)))
		rowHead := strings.ToLower(strings.TrimSpace(payload.HeadSHA))
		if rowHead == headSHA && purpose == wantPurpose {
			// An exact-head review already exists in some state (queued,
			// running, failed, cancelled, blocked, or settled): never bypass it.
			return StandingBaseMergeObjection{}, false
		}
		if job.State != string(JobSucceeded) || payload.Result == nil {
			continue
		}
		decision := strings.ToLower(strings.TrimSpace(payload.Result.Decision))
		if decision != "approved" && decision != "changes_requested" {
			continue
		}
		if rowHead == "" {
			if job.ExternallyDriven && !payload.PostMergeReview && purpose == wantPurpose {
				if job.UpdatedAt > latestHeadlessUpdatedAt {
					latestHeadlessUpdatedAt = job.UpdatedAt
				}
			}
			continue
		}
		if payload.PostMergeReview || purpose != wantPurpose {
			continue
		}
		candidates = append(candidates, standingVerdictRow{job: job, payload: payload, head: rowHead})
	}
	if len(candidates) == 0 {
		return StandingBaseMergeObjection{}, false
	}

	ancestorCache := make(map[string]bool)
	var reachable []standingVerdictRow
	for _, c := range candidates {
		anc, cached := ancestorCache[c.head]
		if !cached {
			var err error
			anc, err = isAncestor(c.head, headSHA)
			if err != nil {
				return StandingBaseMergeObjection{}, false
			}
			ancestorCache[c.head] = anc
		}
		if anc {
			reachable = append(reachable, c)
		}
	}
	if len(reachable) == 0 {
		return StandingBaseMergeObjection{}, false
	}

	newest := reachable[0]
	for _, c := range reachable[1:] {
		if laterStandingVerdict(c, newest) {
			newest = c
		}
	}
	prevHead := newest.head

	// Verify linearity: every other reachable reviewed head must be an ancestor
	// of prevHead so no verdict sits between prevHead and headSHA or on an
	// incomparable branch.
	checkedOther := make(map[string]bool)
	for _, c := range reachable {
		if c.head == prevHead || checkedOther[c.head] {
			continue
		}
		checkedOther[c.head] = true
		anc, err := isAncestor(c.head, prevHead)
		if err != nil || !anc {
			return StandingBaseMergeObjection{}, false
		}
	}

	if latestHeadlessUpdatedAt != "" && latestHeadlessUpdatedAt >= newest.job.UpdatedAt {
		return StandingBaseMergeObjection{}, false
	}

	// Evaluate per-reviewer latest settled verdict at prevHead so a later
	// superseding approval by the same reviewer at prevHead clears its earlier
	// objection.
	latestByReviewer := make(map[string]standingVerdictRow)
	for _, c := range reachable {
		if c.head != prevHead {
			continue
		}
		reviewerKey := strings.ToLower(strings.TrimSpace(reviewDecisionAgent(c.job, c.payload)))
		if reviewerKey == "" {
			reviewerKey = strings.ToLower(strings.TrimSpace(c.job.Agent))
		}
		if prior, exists := latestByReviewer[reviewerKey]; !exists || laterStandingVerdict(c, prior) {
			latestByReviewer[reviewerKey] = c
		}
	}

	var best *standingVerdictRow
	var bestRaw, bestFormatted []string
	for _, row := range latestByReviewer {
		raw, formatted := OpenBlockingReviewFindings(row.payload.Result, blockingSeverity)
		if len(raw) == 0 {
			continue
		}
		r := row
		if best == nil || laterStandingVerdict(r, *best) {
			best = &r
			bestRaw = raw
			bestFormatted = formatted
		}
	}
	if best == nil {
		return StandingBaseMergeObjection{}, false
	}
	return StandingBaseMergeObjection{
		Job:           best.job,
		Payload:       best.payload,
		PriorHead:     prevHead,
		OpenFindings:  bestRaw,
		FormattedList: bestFormatted,
	}, true
}

// StandingBaseMergeObjectionStillHolds revalidates a previously proven standing
// objection against a fresh locked jobs snapshot without re-running git. Used
// inside SubscribeAwaitedFact's write-locked precondition (#2904).
func StandingBaseMergeObjectionStillHolds(
	jobs []db.Job,
	repo string,
	pullRequest int,
	headSHA string,
	wantPurpose string,
	blockingSeverity string,
	expected StandingBaseMergeObjection,
	canonicalJobID string,
) bool {
	if strings.TrimSpace(expected.Job.ID) == "" || strings.TrimSpace(expected.PriorHead) == "" {
		return false
	}
	if canonicalJobID != expected.Job.ID {
		return false
	}
	headSHA = strings.ToLower(strings.TrimSpace(headSHA))
	priorHead := strings.ToLower(strings.TrimSpace(expected.PriorHead))
	repo = strings.ToLower(strings.TrimSpace(repo))
	wantPurpose = strings.ToLower(strings.TrimSpace(wantPurpose))
	if wantPurpose == "" {
		wantPurpose = db.DefaultReviewPurpose
	}

	var atPrior []standingVerdictRow
	for _, job := range jobs {
		if !strings.EqualFold(strings.TrimSpace(job.Type), "review") {
			continue
		}
		if strings.TrimSpace(job.Repo) != "" && !strings.EqualFold(strings.TrimSpace(job.Repo), repo) {
			continue
		}
		if job.PullRequest > 0 && job.PullRequest != pullRequest {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil {
			return false
		}
		if !strings.EqualFold(strings.TrimSpace(payload.Repo), repo) || payload.PullRequest != pullRequest {
			continue
		}
		purpose := strings.ToLower(strings.TrimSpace(db.ReviewRequestPurpose(payload.ReviewPurpose, payload.PostMergeReview, payload.ReviewPart)))
		rowHead := strings.ToLower(strings.TrimSpace(payload.HeadSHA))
		if rowHead == headSHA && purpose == wantPurpose {
			return false
		}
		if job.State != string(JobSucceeded) || payload.Result == nil || payload.PostMergeReview || purpose != wantPurpose {
			continue
		}
		decision := strings.ToLower(strings.TrimSpace(payload.Result.Decision))
		if decision != "approved" && decision != "changes_requested" {
			continue
		}
		if rowHead == "" {
			if job.ExternallyDriven && job.UpdatedAt >= expected.Job.UpdatedAt {
				return false
			}
			continue
		}
		if rowHead == priorHead {
			atPrior = append(atPrior, standingVerdictRow{job: job, payload: payload, head: rowHead})
			continue
		}
		// Any newer verdict at a different head than priorHead invalidates our
		// git-checked assumption; fall through to the normal path.
		if job.UpdatedAt > expected.Job.UpdatedAt || (job.UpdatedAt == expected.Job.UpdatedAt && job.ID > expected.Job.ID) {
			return false
		}
	}

	latestByReviewer := make(map[string]standingVerdictRow)
	for _, c := range atPrior {
		reviewerKey := strings.ToLower(strings.TrimSpace(reviewDecisionAgent(c.job, c.payload)))
		if reviewerKey == "" {
			reviewerKey = strings.ToLower(strings.TrimSpace(c.job.Agent))
		}
		if prior, exists := latestByReviewer[reviewerKey]; !exists || laterStandingVerdict(c, prior) {
			latestByReviewer[reviewerKey] = c
		}
	}
	for _, row := range latestByReviewer {
		if row.job.ID == expected.Job.ID {
			raw, _ := OpenBlockingReviewFindings(row.payload.Result, blockingSeverity)
			return len(raw) > 0
		}
	}
	return false
}

// ResolveStandingBaseMergeObjection runs the full #2904 check: snapshot
// selection, git base-merge-only proof (EmptyAfterBaseMerge), and PR-scoped
// open blocking findings verification. Any error or uncertainty returns ok=false.
func ResolveStandingBaseMergeObjection(
	ctx context.Context,
	jobs []db.Job,
	repo string,
	pullRequest int,
	headSHA string,
	wantPurpose string,
	blockingSeverity string,
	isAncestor func(ctx context.Context, ancestor, descendant string) (bool, error),
	scopeDiff func(ctx context.Context, baseline, head string) (ReviewScopeDiff, error),
) (StandingBaseMergeObjection, bool) {
	if isAncestor == nil || scopeDiff == nil {
		return StandingBaseMergeObjection{}, false
	}
	candidate, ok := SelectStandingBaseMergeObjectionCandidate(
		jobs, repo, pullRequest, headSHA, wantPurpose, blockingSeverity,
		func(ancestor, descendant string) (bool, error) {
			return isAncestor(ctx, ancestor, descendant)
		},
	)
	if !ok {
		return StandingBaseMergeObjection{}, false
	}
	diff, err := scopeDiff(ctx, candidate.PriorHead, headSHA)
	if err != nil || !diff.EmptyAfterBaseMerge() {
		return StandingBaseMergeObjection{}, false
	}
	raw, formatted := StandingBaseMergeFindings(candidate.Payload.Result, blockingSeverity, diff)
	if len(raw) == 0 {
		return StandingBaseMergeObjection{}, false
	}
	candidate.MergeBase = strings.TrimSpace(diff.MergeBase)
	candidate.OpenFindings = raw
	candidate.FormattedList = formatted
	return candidate, true
}

// baseMergeEmptyScopeError carries the already-computed ReviewScopeDiff from
// followUpReviewScopes when EmptyAfterBaseMerge() fired, so HandlePullRequestOpened
// can evaluate the standing-objection guard (#2904) without calling
// ReviewChangedFiles a second time. It unwraps to ReviewScopeUnavailableError
// so any non-matching case falls through to the existing full-review fallback.
type baseMergeEmptyScopeError struct {
	previousHead string
	diff         ReviewScopeDiff
	unavailable  ReviewScopeUnavailableError
}

func (e baseMergeEmptyScopeError) Error() string { return e.unavailable.Error() }
func (e baseMergeEmptyScopeError) Unwrap() error { return e.unavailable }

// CheckStandingBaseMergeObjection evaluates whether a base-merge-only head on
// repo#pullRequest has a standing blocking changes_requested verdict using the
// engine's configured ReviewChangedFiles and ReviewBlockingSeverity resolvers.
// Used by the PR-comment producer (#2904).
func (e Engine) CheckStandingBaseMergeObjection(ctx context.Context, repo string, pullRequest int, baseBranch string, headSHA string, wantPurpose string) (StandingBaseMergeObjection, bool) {
	if e.Store == nil || e.ReviewChangedFiles == nil {
		return StandingBaseMergeObjection{}, false
	}
	jobs, err := e.Store.ListReviewJobsForPullRequest(ctx, repo, pullRequest)
	if err != nil {
		return StandingBaseMergeObjection{}, false
	}
	return e.checkStandingBaseMergeObjectionWithCachedDiff(ctx, jobs, repo, pullRequest, baseBranch, headSHA, wantPurpose, "", ReviewScopeDiff{})
}

func (e Engine) checkStandingBaseMergeObjectionWithCachedDiff(ctx context.Context, jobs []db.Job, repo string, pullRequest int, baseBranch string, headSHA string, wantPurpose string, cachedPrev string, cachedDiff ReviewScopeDiff) (StandingBaseMergeObjection, bool) {
	if e.ReviewChangedFiles == nil {
		return StandingBaseMergeObjection{}, false
	}
	baseBranch = strings.TrimSpace(baseBranch)
	if baseBranch == "" && e.Store != nil {
		if pull, err := e.Store.GetPullRequest(ctx, repo, int64(pullRequest)); err == nil {
			baseBranch = strings.TrimSpace(pull.BaseBranch)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return StandingBaseMergeObjection{}, false
		}
	}
	cachedPrev = strings.ToLower(strings.TrimSpace(cachedPrev))
	targetHead := strings.ToLower(strings.TrimSpace(headSHA))
	isAncestor := func(ctx context.Context, ancestor, descendant string) (bool, error) {
		if cachedPrev != "" && strings.EqualFold(strings.TrimSpace(ancestor), cachedPrev) && strings.EqualFold(strings.TrimSpace(descendant), targetHead) {
			return true, nil
		}
		if e.LedgerResolvers.IsAncestor != nil {
			return e.LedgerResolvers.IsAncestor(ctx, repo, pullRequest, ancestor, descendant)
		}
		_, err := e.ReviewChangedFiles(ctx, repo, pullRequest, baseBranch, ancestor, descendant)
		if err == nil {
			return true, nil
		}
		var unavailable ReviewScopeUnavailableError
		if errors.As(err, &unavailable) {
			return false, nil
		}
		return false, err
	}
	scopeDiff := func(ctx context.Context, baseline, head string) (ReviewScopeDiff, error) {
		if cachedPrev != "" && strings.EqualFold(strings.TrimSpace(baseline), cachedPrev) && strings.EqualFold(strings.TrimSpace(head), targetHead) {
			return cachedDiff, nil
		}
		return e.ReviewChangedFiles(ctx, repo, pullRequest, baseBranch, baseline, head)
	}
	return ResolveStandingBaseMergeObjection(
		ctx, jobs, repo, pullRequest, headSHA, wantPurpose, e.reviewBlockingSeverity(repo),
		isAncestor, scopeDiff,
	)
}
