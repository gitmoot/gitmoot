package cli

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// The stalled-PR evaluator (#2677) joins what GitHub knows about an open pull
// request (head, draft, mergeable, CI at the head) with what gitmoot knows
// (review level at the head, the verdict or a running review at the head, the
// merge gate, holds) and names the pull requests stuck between two steps. One
// evaluator feeds `gitmoot pr stalled` and the daemon sweep.

const (
	prStallNoCIOnHead      = "no_ci_on_head"
	prStallCheckMissing    = "required_check_missing"
	prStallCIRed           = "ci_red"
	prStallAwaitingReview  = "awaiting_review"
	prStallGreenNotMerged  = "green_not_merged"
	prStallWaitingForTrain = "waiting_for_merge_train"
	prStallDraftStale      = "draft_stale"
)

// prStalledGitHub is the GitHub surface the evaluator reads: one GraphQL query
// per repository, which also carries each base branch's required checks.
type prStalledGitHub interface {
	OpenPullRequestFacts(ctx context.Context, repo github.Repository) (github.OpenPullRequestFacts, error)
	// GetPullRequest reads the head `pr hold` binds the hold to.
	GetPullRequest(ctx context.Context, repo github.Repository, number int64) (github.PullRequest, error)
}

// prStalledGitHubClient builds the GitHub client; tests replace it.
var prStalledGitHubClient = func() prStalledGitHub { return github.NewClient("") }

// prStallFacts is everything the classifier decides from, for one pull request.
type prStallFacts struct {
	Repo string
	// PR carries the base branch's required checks: PR.RequiredKnown=false
	// counts every reported check as required.
	PR github.PullRequestFacts
	// Level is the review level at the head ("" when none was recorded).
	Level string
	// ReviewRunning reports a pre-merge review queued, running or blocked at
	// the head; Verdict is the newest saved verdict at the head.
	ReviewRunning bool
	Verdict       string
	VerdictAt     time.Time
	MergeGate     *db.MergeGate
	Hold          *prHold
}

// prStall is one classified stalled pull request.
type prStall struct {
	State string
	Since time.Time
	Cause string
	Next  string
}

// classifyStalledPR returns the state a pull request is stalled in, or false.
// An active hold (bound to the current head) silences it.
func classifyStalledPR(f prStallFacts, policy config.PRStalledPolicy, now time.Time) (prStall, bool) {
	pr := f.PR
	if f.Hold != nil && strings.EqualFold(f.Hold.Head, pr.HeadSHA) {
		return prStall{}, false
	}
	ref := fmt.Sprintf("%d --repo %s", pr.Number, f.Repo)
	checks := prCIChecks(pr.Checks)
	// A repository whose PR can trigger no workflow and whose base requires
	// no check runs no CI: no check will ever report, so the head is judged
	// on the later states.
	noCI := prNoCIConfigured(pr)
	if len(checks) == 0 && !noCI {
		since := firstNonZeroTime(pr.HeadCommittedAt, pr.CreatedAt)
		if now.Sub(since) < policy.NoCIAfter {
			return prStall{}, false
		}
		stall := prStall{State: prStallNoCIOnHead, Since: since}
		switch {
		case pr.Mergeable == "CONFLICTING":
			stall.Cause = "conflicting with " + firstNonEmpty(pr.BaseRef, "the base") + ", so pull_request CI cannot run"
			stall.Next = fmt.Sprintf("rebase onto %s and push: git fetch origin && git rebase origin/%s", firstNonEmpty(pr.BaseRef, "the base"), firstNonEmpty(pr.BaseRef, "main"))
		case pr.Draft:
			stall.Cause = "a draft, so CI did not run"
			stall.Next = "gh pr ready " + ref
		default:
			stall.Cause = "no check reported at the head"
			stall.Next = fmt.Sprintf("check the workflow triggers: gh run list --repo %s --commit %s", f.Repo, pr.HeadSHA)
		}
		return stall, true
	}
	if pr.Draft {
		since := laterTime(pr.CreatedAt, pr.HeadCommittedAt)
		if now.Sub(since) < policy.DraftStaleAfter {
			return prStall{}, false
		}
		return prStall{State: prStallDraftStale, Since: since, Cause: "a draft with no push since",
			Next: "gh pr ready " + ref + ", or close it"}, true
	}
	ci := summarizePRChecks(checks, pr.Required, pr.RequiredKnown)
	// Red on nothing but the merge train's own checks (#3307) is green here:
	// the pull request still needs its review, then waits for the train.
	trainChecks := policy.TrainChecks(f.Repo)
	failedBesides := failedCheckBesides(checks, trainChecks)
	waitsForTrain := ci.failed != "" && !pr.ChecksTruncated && failedBesides == ""
	if ci.failed != "" && !waitsForTrain {
		// A labelled batch PR is red by design until its train runs the
		// check; the train, not the seat, moves it (#2855).
		if prHasAnyLabel(pr.Labels, policy.CIRedSkipLabels) {
			return prStall{}, false
		}
		since := firstNonZeroTime(ci.redSince, pr.HeadCommittedAt)
		if now.Sub(since) < policy.CIRedAfter {
			return prStall{}, false
		}
		cause := fmt.Sprintf("required check %q failed", ci.failed)
		if failedBesides != "" && slices.Contains(trainChecks, strings.TrimSpace(ci.failed)) {
			cause = fmt.Sprintf("check %q failed", failedBesides) // the seat cannot turn the train's own check green
		}
		if pr.ChecksTruncated {
			cause += " (checks truncated)"
		}
		return prStall{State: prStallCIRed, Since: since, Cause: cause,
			Next: "gh pr checks " + ref + ", then fix the failure or re-run it"}, true
	}
	// A truncated check page is no evidence of green, nor of a required check
	// that never reported: it may be on the page not read.
	if pr.ChecksTruncated {
		return prStall{}, false
	}
	if ci.missing != "" {
		since := firstNonZeroTime(pr.HeadCommittedAt, pr.CreatedAt)
		if now.Sub(since) < policy.NoCIAfter {
			return prStall{}, false
		}
		return prStall{State: prStallCheckMissing, Since: since, Cause: fmt.Sprintf("required check %q never reported", ci.missing),
			Next: fmt.Sprintf("check the workflow triggers: gh run list --repo %s --commit %s", f.Repo, pr.HeadSHA)}, true
	}
	if ci.pending {
		return prStall{}, false
	}
	greenSince := firstNonZeroTime(laterTime(ci.greenSince, ci.redSince), pr.HeadCommittedAt)
	level := prStallLevelLabel(f.Level)
	green := "green"
	if waitsForTrain {
		green = fmt.Sprintf("red only on the merge train's check %q", ci.failed)
	}
	if f.Verdict == "changes_requested" {
		return prStall{}, false
	}
	if f.Level != reviewlevel.LevelNoReview && f.Level != reviewlevel.LevelBackground {
		// Level 3, or no level recorded at the head (which counts as level 3).
		if f.ReviewRunning {
			return prStall{}, false
		}
		if f.Verdict == "" {
			if now.Sub(greenSince) < policy.AwaitingReviewAfter {
				return prStall{}, false
			}
			return prStall{State: prStallAwaitingReview, Since: greenSince,
				Cause: level + ", " + green + ", and no review requested or running at the head",
				Next:  fmt.Sprintf("gitmoot review request --repo %s --pr %d --head %s", f.Repo, pr.Number, pr.HeadSHA)}, true
		}
		greenSince = laterTime(greenSince, f.VerdictAt)
	}
	if now.Sub(greenSince) < policy.GreenNotMergedAfter || f.mergeGateProgressing(policy, now) {
		return prStall{}, false
	}
	cause := level + " and " + green + ", not merged"
	if f.Verdict == "approved" {
		cause = level + ", approved and " + green + ", not merged"
	}
	if waitsForTrain {
		return prStall{State: prStallWaitingForTrain, Since: greenSince, Cause: cause,
			Next: "wait for the merge train to take it"}, true
	}
	if f.MergeGate != nil && f.MergeGate.State == "blocked" {
		cause += "; merge gate: " + truncateForWake(f.MergeGate.Reason, 120)
	}
	return prStall{State: prStallGreenNotMerged, Since: greenSince, Cause: cause,
		Next: fmt.Sprintf("comment /gitmoot merge on %s#%d (gitmoot review status --repo %s --pr %d shows the gate)", f.Repo, pr.Number, f.Repo, pr.Number)}, true
}

// mergeGateProgressing reports an armed merge gate making progress: pending
// and evaluated again within the green_not_merged threshold.
func (f prStallFacts) mergeGateProgressing(policy config.PRStalledPolicy, now time.Time) bool {
	if f.MergeGate == nil || f.MergeGate.State != "pending" {
		return false
	}
	updated := parseTranscriptStoreTime(f.MergeGate.UpdatedAt)
	return !updated.IsZero() && now.Sub(updated) < policy.GreenNotMergedAfter
}

// failedCheckBesides returns a failed check that is none of names, or "".
func failedCheckBesides(checks []github.PullRequestCheckFact, names []string) string {
	for _, check := range checks {
		if check.Bucket == "fail" && !slices.Contains(names, strings.TrimSpace(check.Name)) {
			return check.Name
		}
	}
	return ""
}

// prHasAnyLabel reports whether labels holds one of wanted, compared
// case-insensitively as GitHub compares label names.
func prHasAnyLabel(labels, wanted []string) bool {
	for _, label := range labels {
		for _, want := range wanted {
			if strings.EqualFold(strings.TrimSpace(label), strings.TrimSpace(want)) {
				return true
			}
		}
	}
	return false
}

// isCIContext reports whether a check or required-check context is CI.
// Gitmoot's own bookkeeping statuses (gitmoot/merge-gate, gitmoot/review-level)
// are not: the merge gate's progress is read from its store row instead.
func isCIContext(name string) bool {
	return !strings.HasPrefix(strings.ToLower(strings.TrimSpace(name)), "gitmoot/")
}

// prCIChecks keeps the checks that are CI (isCIContext).
func prCIChecks(checks []github.PullRequestCheckFact) []github.PullRequestCheckFact {
	out := make([]github.PullRequestCheckFact, 0, len(checks))
	for _, check := range checks {
		if isCIContext(check.Name) {
			out = append(out, check)
		}
	}
	return out
}

// prNoCIConfigured reports a pull request no CI will ever report on (#2683):
// the base's required set is known and has no CI context, and the three
// workflow trees that can start a run for it (the base branch's, the head's,
// whose pull_request workflows run from the merge commit, and the default
// branch's, whose pull_request_target workflows run whatever the base) were
// all read and hold no workflow file. Anything unread is unknown, which is
// not "no CI".
func prNoCIConfigured(pr github.PullRequestFacts) bool {
	if !pr.RequiredKnown {
		return false
	}
	for _, name := range pr.Required {
		if strings.TrimSpace(name) != "" && isCIContext(name) {
			return false
		}
	}
	for _, dir := range []github.WorkflowDir{pr.BaseWorkflows, pr.HeadWorkflows, pr.DefaultBranchWorkflows} {
		if !dir.Known || dir.Files > 0 {
			return false
		}
	}
	return true
}

type prCheckSummary struct {
	failed     string // the earliest failing required check
	redSince   time.Time
	missing    string // a required check that has not reported
	pending    bool
	greenSince time.Time
}

// summarizePRChecks judges CI. With a known, non-empty required set only the
// required checks count, and every one of them must have reported; otherwise
// (unknown, or protection that requires no check) every reported check counts.
func summarizePRChecks(checks []github.PullRequestCheckFact, required []string, requiredKnown bool) prCheckSummary {
	var summary prCheckSummary
	requiredSet := make(map[string]bool, len(required))
	for _, name := range required {
		if name = strings.TrimSpace(name); name != "" && isCIContext(name) {
			requiredSet[name] = true
		}
	}
	requiredKnown = requiredKnown && len(requiredSet) > 0
	reported := map[string]bool{}
	for _, check := range checks {
		name := strings.TrimSpace(check.Name)
		if requiredKnown && !requiredSet[name] {
			continue
		}
		reported[name] = true
		at := firstNonZeroTime(check.CompletedAt, check.StartedAt)
		switch check.Bucket {
		case "fail":
			if summary.failed == "" || (!at.IsZero() && at.Before(summary.redSince)) {
				summary.failed, summary.redSince = check.Name, at
			}
		case "pass", "skipping":
			summary.greenSince = laterTime(summary.greenSince, at)
		default:
			summary.pending = true
		}
	}
	if requiredKnown {
		names := make([]string, 0, len(requiredSet))
		for name := range requiredSet {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if !reported[name] {
				summary.missing = name
				break
			}
		}
	}
	return summary
}

func prStallLevelLabel(level string) string {
	switch level {
	case reviewlevel.LevelNoReview:
		return "level 1"
	case reviewlevel.LevelBackground:
		return "level 2"
	case reviewlevel.LevelRequired:
		return "level 3"
	}
	return "level unknown"
}

func firstNonZeroTime(values ...time.Time) time.Time {
	for _, value := range values {
		if !value.IsZero() {
			return value
		}
	}
	return time.Time{}
}

func laterTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// prStalledRow is one flagged pull request as reported.
type prStalledRow struct {
	Repo        string    `json:"repo"`
	PullRequest int       `json:"pr"`
	Title       string    `json:"title"`
	Head        string    `json:"head_sha"`
	State       string    `json:"state"`
	Since       time.Time `json:"since"`
	Age         string    `json:"age"`
	Level       string    `json:"level"`
	Owner       string    `json:"owner_role"`
	OwnerSource string    `json:"owner_source"`
	Cause       string    `json:"cause"`
	Next        string    `json:"next"`
	// ChecksTruncated: the head has more check contexts than one page read.
	ChecksTruncated bool `json:"checks_truncated,omitempty"`
	// NoCIConfigured: no CI can report on the PR (prNoCIConfigured), so it is
	// judged without CI.
	NoCIConfigured bool `json:"no_ci_configured,omitempty"`
	// OwnerGone is the attributed role when it is no longer a live role; the
	// alert then goes to the repo's coordinator.
	OwnerGone string `json:"owner_gone,omitempty"`
	// attributed is the role the PR's own records name, before any roster
	// check; the alert carries it and the sink validates it.
	attributed string
}

// prHeldRow is one pull request silenced by a hold at its current head.
type prHeldRow struct {
	Repo        string `json:"repo"`
	PullRequest int    `json:"pr"`
	Head        string `json:"head_sha"`
	By          string `json:"by"`
	Reason      string `json:"reason"`
	At          string `json:"at"`
}

type prStalledReport struct {
	Repo      string         `json:"repo"`
	Open      int            `json:"open"`
	Truncated bool           `json:"truncated,omitempty"`
	Cost      int            `json:"graphql_cost"`
	Stalled   []prStalledRow `json:"stalled"`
	Held      []prHeldRow    `json:"held"`
	// ChecksTruncated lists the open pull requests whose head has more check
	// contexts than one page read; none of them is judged green.
	ChecksTruncated []int `json:"checks_truncated"`
	// NoCIConfigured lists the open pull requests no CI can report on
	// (prNoCIConfigured): none is flagged no_ci_on_head.
	NoCIConfigured []int `json:"no_ci_configured"`
	// open maps every open pull request read to its head.
	open map[int]string
}

// prStalledEnv is what one evaluation shares across repositories.
type prStalledEnv struct {
	gh prStalledGitHub
	// levels loads the review-level log once per evaluation pass.
	levels func() (map[string]map[int][]reviewLevelLogEntry, error)
	org    config.OrgConfig
	orgOK  bool
	roster orgRoster
	// blockingSeverity resolves each repository's [review] blocking severity,
	// so a verdict is classified by its effective decision (#2799).
	blockingSeverity func(repo string) string
	// configuredLevel is the repository's configured review level
	// ([repos."owner/repo".review] level), "" when none or unreadable.
	configuredLevel func(repo string) string
}

// newPRStalledEnv takes the resolved <home>/.gitmoot root (config.Paths.Home),
// not a raw --home: its review policy is read from rootConfigFile(home).
func newPRStalledEnv(ctx context.Context, store *db.Store, home string, gh prStalledGitHub) *prStalledEnv {
	env := &prStalledEnv{gh: gh}
	// One parse serves both rules: blocking severity follows
	// loadReviewConfigFile's fallback, while the level keeps its own error
	// boundary, so an unrelated field error that resets the review policy
	// cannot drop it.
	parsed := config.ReviewConfig{}
	reviewConfig := config.ReviewConfig{Global: config.DefaultReviewPolicy()}
	if configFile := rootConfigFile(home); configFile != "" {
		var err error
		parsed, err = config.LoadReviewConfig(config.Paths{ConfigFile: configFile})
		reviewConfig = reviewPolicyConfig(parsed, err)
	}
	env.blockingSeverity = func(repo string) string { return reviewConfig.For(repo).BlockingSeverity }
	env.configuredLevel = func(repo string) string {
		level, _ := parsed.ReviewLevel(repo)
		return level
	}
	var once sync.Once
	var histories map[string]map[int][]reviewLevelLogEntry
	var historyErr error
	env.levels = func() (map[string]map[int][]reviewLevelLogEntry, error) {
		once.Do(func() { histories, historyErr = reviewLevelHistories(rawHomeFromResolved(home)) })
		return histories, historyErr
	}
	if cfg, ok := loadMergeGateOrgConfig(home); ok && cfg.Enabled() {
		env.org, env.orgOK = cfg, true
		env.roster = loadOrgRoster(ctx, store, cfg)
	}
	return env
}

// evaluateStalledPullRequests evaluates every open pull request of repo: one
// GraphQL query, then store reads only.
func evaluateStalledPullRequests(ctx context.Context, store *db.Store, env *prStalledEnv, repo string, policy config.PRStalledPolicy, now time.Time) (prStalledReport, error) {
	report := prStalledReport{Repo: repo, Stalled: []prStalledRow{}, Held: []prHeldRow{}, ChecksTruncated: []int{}, NoCIConfigured: []int{}, open: map[int]string{}}
	ghRepo, err := github.ParseRepository(repo)
	if err != nil {
		return report, err
	}
	facts, err := env.gh.OpenPullRequestFacts(ctx, ghRepo)
	if err != nil {
		return report, fmt.Errorf("read open pull requests of %s: %w", repo, err)
	}
	report.Open, report.Cost = facts.Total, facts.Cost
	report.Truncated = facts.Total > len(facts.PullRequests)
	if len(facts.PullRequests) == 0 {
		return report, nil
	}
	numbers := make([]int, 0, len(facts.PullRequests))
	for _, pr := range facts.PullRequests {
		numbers = append(numbers, pr.Number)
		report.open[pr.Number] = pr.HeadSHA
	}
	threshold := ""
	if env.blockingSeverity != nil {
		threshold = env.blockingSeverity(repo)
	}
	reviews, err := prStalledReviewsAtHead(ctx, store, repo, numbers, threshold)
	if err != nil {
		return report, err
	}
	gates, err := store.ListMergeGatesByRepo(ctx, repo)
	if err != nil {
		return report, err
	}
	holds, err := listPRHolds(ctx, store, repo)
	if err != nil {
		return report, err
	}
	configured := ""
	if env.configuredLevel != nil {
		configured = env.configuredLevel(repo)
	}
	// A configured level needs no history: it is not ratcheted.
	var levelsByPR map[int][]reviewLevelLogEntry
	var historyErr error
	if configured == "" {
		var histories map[string]map[int][]reviewLevelLogEntry
		histories, historyErr = env.levels()
		levelsByPR = histories[strings.ToLower(repo)]
	}
	for _, pr := range facts.PullRequests {
		f := prStallFacts{Repo: repo, PR: pr, Level: configured}
		if configured == "" && historyErr == nil {
			f.Level = prLevelAtHead(levelsByPR[pr.Number], pr.HeadSHA)
		}
		review := reviews[prHeadKey(pr.Number, pr.HeadSHA)]
		if pr.ChecksTruncated {
			report.ChecksTruncated = append(report.ChecksTruncated, pr.Number)
		}
		noCI := prNoCIConfigured(pr)
		if noCI {
			report.NoCIConfigured = append(report.NoCIConfigured, pr.Number)
		}
		f.ReviewRunning, f.Verdict, f.VerdictAt = review.running, review.verdict, review.verdictAt
		if gate, ok := gates[int64(pr.Number)]; ok {
			f.MergeGate = &gate
		}
		if hold, ok := holds[pr.Number]; ok {
			f.Hold = &hold
			if strings.EqualFold(hold.Head, pr.HeadSHA) {
				report.Held = append(report.Held, prHeldRow{Repo: repo, PullRequest: pr.Number, Head: pr.HeadSHA, By: hold.By, Reason: hold.Reason, At: hold.At})
				continue
			}
		}
		stall, ok := classifyStalledPR(f, policy, now)
		if !ok {
			continue
		}
		row := prStalledRow{Repo: repo, PullRequest: pr.Number, Title: pr.Title, Head: pr.HeadSHA, State: stall.State,
			Since: stall.Since, Age: formatStallAge(now.Sub(stall.Since)), Level: prStallLevelLabel(f.Level),
			Cause: stall.Cause, Next: stall.Next, ChecksTruncated: pr.ChecksTruncated, NoCIConfigured: noCI}
		if row.NoCIConfigured {
			row.Cause += " (no CI configured)"
		}
		attributed, err := pullRequestAttributedRole(ctx, store, repo, pr.Number)
		if err != nil {
			return report, err
		}
		row.attributed = attributed
		row.Owner, row.OwnerSource, row.OwnerGone = env.resolveOwner(attributed, repo)
		report.Stalled = append(report.Stalled, row)
	}
	sort.SliceStable(report.Stalled, func(i, j int) bool { return report.Stalled[i].Since.Before(report.Stalled[j].Since) })
	return report, nil
}

// resolveOwner mirrors the blocked-event sink (resolveAttributedOrgOwner): the
// attributed role while it is live, the repo's coordinator when it is gone,
// the repo's owner when nothing was attributed, else unowned. gone names an
// orphaned attributed role.
func (env *prStalledEnv) resolveOwner(attributed, repo string) (owner, source, gone string) {
	if !env.orgOK {
		if attributed != "" {
			return attributed, ownerSourceAttributed, ""
		}
		return "", ownerSourceUnowned, ""
	}
	resolution := resolveAttributedOrgOwner(env.roster, env.org, attributed, repo)
	return resolution.Owner, resolution.Source, resolution.Gone
}

// pullRequestAttributedRole is the seat that owns a pull request's change
// (#3077): its implementer (the earliest implement run's acting role, as
// ResolvePullRequestOwner names it), then whoever asked for its first review,
// then the earliest implement run's agent. A review re-run or superseded by
// another seat never moves it. "" means none was recorded.
func pullRequestAttributedRole(ctx context.Context, store *db.Store, repo string, pullRequest int) (string, error) {
	attribution, err := store.PullRequestJobAttribution(ctx, repo, pullRequest)
	if err != nil {
		return "", err
	}
	return workflow.NormalizeActingOrgRole(firstNonEmpty(attribution.Implementer, attribution.Requester, attribution.ImplementAgent)), nil
}

// prLevelAtHead is the ratcheted review level recorded at head, or "" when no
// level was judged at it. A configured level recorded earlier is skipped: the
// caller uses the current setting, and without one the head's judgement holds.
func prLevelAtHead(history []reviewLevelLogEntry, head string) string {
	entry, ok := latestJudgedEntryAtHead(history, head)
	if !ok {
		return ""
	}
	records := make([]reviewlevel.Record, len(history))
	for i, item := range history {
		records[i] = reviewlevel.Record{Time: item.Time, Decision: item.Decision}
	}
	return reviewlevel.Ratchet(entry.Decision, records).Level
}

type prHeadReview struct {
	running   bool
	verdict   string
	verdictAt time.Time
}

func prHeadKey(pr int, head string) string {
	return strconv.Itoa(pr) + "@" + strings.ToLower(strings.TrimSpace(head))
}

// prStalledReviewsAtHead reads, per pull request and head, whether a pre-merge
// review is still running and the newest saved verdict. A non-empty threshold
// folds a changes_requested verdict to the decision the merge gate acts on, so
// a verdict whose blocking findings sit below the bar or were deferred by the
// review round cap (#2799) reads as approved.
func prStalledReviewsAtHead(ctx context.Context, store *db.Store, repo string, numbers []int, threshold string) (map[string]prHeadReview, error) {
	jobs, err := store.ListReviewJobsForPullRequests(ctx, repo, numbers)
	if err != nil {
		return nil, err
	}
	out := map[string]prHeadReview{}
	for _, job := range jobs { // newest first
		payload, err := workflow.DecodeJobPayload(job)
		if err != nil || payload.PostMergeReview || strings.TrimSpace(payload.HeadSHA) == "" {
			continue
		}
		key := prHeadKey(payload.PullRequest, payload.HeadSHA)
		review := out[key]
		switch job.State {
		case string(workflow.JobQueued), string(workflow.JobRunning), string(workflow.JobBlocked):
			review.running = true
		}
		if review.verdict == "" {
			if verdict := reviewVerdictDecision(job, payload); verdict != "" {
				if verdict == "changes_requested" && strings.TrimSpace(threshold) != "" {
					verdict = workflow.EffectiveReviewDecision(payload.Result, threshold)
				}
				review.verdict, review.verdictAt = verdict, parseTranscriptStoreTime(job.UpdatedAt)
			}
		}
		out[key] = review
	}
	return out, nil
}

func formatStallAge(age time.Duration) string {
	if age < 0 {
		age = 0
	}
	age = age.Round(time.Minute)
	hours := int(age / time.Hour)
	minutes := int((age % time.Hour) / time.Minute)
	switch {
	case hours >= 48:
		return fmt.Sprintf("%dd%dh", hours/24, hours%24)
	case hours > 0:
		return fmt.Sprintf("%dh%02dm", hours, minutes)
	default:
		return fmt.Sprintf("%dm", minutes)
	}
}
