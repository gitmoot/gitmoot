// Package reviewlevel decides whether a pull request head needs an independent
// review before merge, a review after merge, or none (gitmoot/gitmoot#2265).
//
// Fixed rules come first and never call the model: gitmoot/gitmoot is always
// reviewed, a repository can have its level set in config, and a small set of
// paths (CI workflows, migrations, dependency lockfiles, Gitmoot's merge gate and
// credential gateway; never an example or sample file) always is reviewed.
// A head whose every file matches the repository's background_paths is then
// level 2. Everything else is judged by JEV on the diff itself. Every failure
// to judge decides "review before merge".
package reviewlevel

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strings"

	"github.com/gitmoot/gitmoot/internal/jev"
	"github.com/gitmoot/gitmoot/internal/pathglob"
)

const (
	LevelNoReview   = "level1_no_review"
	LevelBackground = "level2_background"
	LevelRequired   = "level3_required"

	// RiskThreshold: a high-impact-category probability ABOVE this forces
	// review before merge. Measured on 259 historical PRs; at 0.35 both real
	// permission-bypass findings in the sample were forced to level 3.
	RiskThreshold = 0.35
	// TruncatedNearTieThreshold: when the diff was truncated and JEV picked
	// level 2, a level-3 probability AT OR ABOVE this forces review before
	// merge, since JEV did not see the whole change (#2674). Over 30 days, 10
	// of 843 truncated level-2 decisions were this close; herdr#437 was
	// 0.44-0.50. A truncated diff with a confident level 2 stays level 2.
	TruncatedNearTieThreshold = 0.30
	// StateBudgetBytes bounds the diff text sent to the model.
	StateBudgetBytes = 48000

	questionRisk    = "fixed_category"
	questionLevel   = "level"
	levelUncertain  = "uncertain"
	truncatedMarker = "\n[... file truncated ...]\n"
)

// AlwaysReviewRepos are reviewed before every merge regardless of the diff.
var AlwaysReviewRepos = []string{"gitmoot/gitmoot"}

// AlwaysReviewRepo reports whether repo is one of AlwaysReviewRepos.
func AlwaysReviewRepo(repo string) bool {
	for _, candidate := range AlwaysReviewRepos {
		if strings.EqualFold(strings.TrimSpace(repo), candidate) {
			return true
		}
	}
	return false
}

// fixedPathPattern names paths whose change always needs review before merge,
// without asking JEV: CI workflows, migrations, the merge gate and credential
// code, and dependency lockfiles. Owner decision 2026-11-25 (#2752): deploy
// config, package manifests, agent instructions and skills go to JEV instead,
// whose rubric already forces review for deploy, CI, merge and review-rule
// changes. Use IsFixedPath, which also applies the sample exemption.
//
// `migrations?/` keeps the singular directory on purpose: #2752 keeps
// migrations forced, the pattern it narrowed already covered `migration/`,
// and Flyway's default location is `db/migration/`.
var fixedPathPattern = regexp.MustCompile(`^\.github/workflows/|(^|/)migrations?/|^internal/workflow/merge_gate|^internal/credgw/|^internal/config/org\.go$|(^|/)(go\.sum|package-lock\.json|pnpm-lock\.yaml|yarn\.lock|Podfile\.lock|Package\.resolved|Cargo\.lock|poetry\.lock|uv\.lock)$`)

// fixedPathExemptPattern names files that are never fixed paths wherever they
// sit: an example or sample file configures nothing (#2752).
var fixedPathExemptPattern = regexp.MustCompile(`\.(example|sample)$`)

// IsFixedPath reports whether a change to path always needs review before
// merge.
func IsFixedPath(path string) bool {
	return fixedPathPattern.MatchString(path) && !fixedPathExemptPattern.MatchString(path)
}

// File is one changed file. Patch is empty when GitHub omitted it (binary or
// too large), which makes the diff incomplete. PreviousPath is a renamed
// file's old path, empty otherwise.
type File struct {
	Path         string
	PreviousPath string
	// ShownPath replaces Path in what the judge gets, when set.
	ShownPath string
	Patch     string
	// Withheld keeps Patch from the judge, which sees only the path and the
	// number of changed lines.
	Withheld bool
}

// paths are the file's names: its path, and its old path when renamed.
func (f File) paths() []string {
	if f.PreviousPath == "" || f.PreviousPath == f.Path {
		return []string{f.Path}
	}
	return []string{f.PreviousPath, f.Path}
}

// Input is one pull request head.
type Input struct {
	Repo    string
	PR      int
	Title   string
	HeadSHA string
	Files   []File
	// ConfiguredLevel is the level set for Repo in config
	// ([repos."owner/repo".review] level), "" when none. It wins over the
	// fixed paths and JEV, never over AlwaysReviewRepos.
	ConfiguredLevel string
	// BackgroundPaths are Repo's background_paths globs
	// ([repos."owner/repo".review], #3090). A head whose every changed file
	// matches one, touching no fixed path, is level 2 without asking JEV.
	BackgroundPaths []string
	// LookupAnswer, when set, returns a previously recorded valid JEV response
	// for the exact request digest before Decide calls the judge (#3399).
	LookupAnswer func(digest string) (jev.Response, bool)
}

// Decision is the chosen level and why.
type Decision struct {
	Level           string             `json:"level"`
	Source          string             `json:"source"`
	Reason          string             `json:"reason"`
	HeadSHA         string             `json:"head_sha"`
	RiskProbability *float64           `json:"risk_probability,omitempty"`
	JEVChoice       string             `json:"jev_choice,omitempty"`
	Probabilities   map[string]float64 `json:"probabilities,omitempty"`
	DiffComplete    bool               `json:"diff_complete"`
	// RequestDigest is the SHA-256 digest of the complete JEV request as sent
	// when the judge produced RiskProbability, JEVChoice and Probabilities.
	RequestDigest string `json:"request_digest,omitempty"`
	// AnswerReused reports that the judge's raw answer came from a recorded
	// entry with the same RequestDigest rather than a new model call.
	AnswerReused bool `json:"answer_reused"`
	// Judged is this head's own judgement when Source is SourceRatchet or
	// SourceHistoryUnreadable; RiskProbability, JEVChoice and Probabilities
	// stay those of that judgement.
	Judged *Judgement `json:"judged,omitempty"`
	// HeldBy is the earlier decision that holds a SourceRatchet level.
	HeldBy *Hold `json:"held_by,omitempty"`
}

// Judgement is a level with its source and reason.
type Judgement struct {
	Level  string `json:"level"`
	Source string `json:"source"`
	Reason string `json:"reason"`
}

// Hold is an earlier recorded decision that keeps a pull request's level up.
type Hold struct {
	Time    string `json:"time"`
	HeadSHA string `json:"head_sha"`
	Judgement
}

const (
	// SourceRatchet: an earlier real judgement of the same pull request had a
	// higher level, and a pull request's level never drops (#2674).
	SourceRatchet = "ratchet"
	// SourceHistoryUnreadable: the earlier decisions could not be read, so a
	// higher earlier level cannot be ruled out.
	SourceHistoryUnreadable = "history_unreadable"
	// SourceHistoryLocked: the record of earlier decisions stayed locked by
	// another writer, so this decision could not be ratcheted against it.
	SourceHistoryLocked = "history_locked"
	// SourceConfig: the repository's level is set in config. It is a policy,
	// not a judgement of the pull request, so the ratchet neither holds it
	// down to an earlier level nor lets it hold a later one.
	SourceConfig = "config"
	// SourceBackgroundPaths: every changed file matches the repository's
	// background_paths, and none is a fixed path. It is a judgement of the
	// pull request's files, so the ratchet applies to it.
	SourceBackgroundPaths = "background_paths"
	// pullRequestFilesLimit is the most files GitHub lists for a pull request.
	// A list that long may be cut short, so it cannot show that every changed
	// file matches background_paths.
	pullRequestFilesLimit = 3000
)

// ValidLevel reports whether level is one of the three review levels.
func ValidLevel(level string) bool {
	return Rank(level) > 0
}

// Record is one earlier decision for a pull request, as recorded.
type Record struct {
	Time string
	Decision
}

// RealJudgement reports whether a decision from source judged the pull
// request itself. Fail-closed results (classifier_error,
// classifier_unavailable, history_unreadable, history_locked) do not, so
// recovering from an outage lowers the level again; ratchet results only
// repeat an earlier one.
func RealJudgement(source string) bool {
	switch strings.TrimSpace(source) {
	case "repo", "path", "risk", "uncertain", "jev", "truncated", "truncated_near_tie", SourceBackgroundPaths:
		return true
	}
	return false
}

// Rank orders levels by how much review they ask for before merge; a value
// that is not a level ranks below level 1.
func Rank(level string) int {
	switch level {
	case LevelNoReview:
		return 1
	case LevelBackground:
		return 2
	case LevelRequired:
		return 3
	}
	return 0
}

// Ratchet keeps a pull request's level from dropping: it returns fresh unless
// an earlier real judgement of the same pull request (history, oldest first,
// any head) had a higher level. Then it returns that level, source
// SourceRatchet, naming the newest such decision, with fresh kept in Judged.
// A configured level (SourceConfig) is returned as is: the repository's
// policy replaces earlier judgements of its pull requests.
func Ratchet(fresh Decision, history []Record) Decision {
	if fresh.Source == SourceConfig {
		return fresh
	}
	var hold *Record
	for i := range history {
		record := &history[i]
		if !RealJudgement(record.Source) || Rank(record.Level) <= Rank(fresh.Level) {
			continue
		}
		if hold == nil || Rank(record.Level) >= Rank(hold.Level) {
			hold = record
		}
	}
	if hold == nil {
		return fresh
	}
	held := fresh
	held.Judged = judgedOf(fresh)
	held.HeldBy = &Hold{Time: hold.Time, HeadSHA: hold.HeadSHA, Judgement: Judgement{Level: hold.Level, Source: hold.Source, Reason: hold.Reason}}
	held.Level, held.Source = hold.Level, SourceRatchet
	held.Reason = fmt.Sprintf("held at %s by the decision at head %s on %s (%s: %s); this head was judged %s",
		hold.Level, shortHead(hold.HeadSHA), hold.Time, hold.Source, hold.Reason, describeJudgement(held.Judged))
	return held
}

// HistoryUnavailable fails closed when the earlier decisions could not be
// consulted (source SourceHistoryUnreadable or SourceHistoryLocked, why says
// what failed): a fresh level below level 3 becomes level 3. fresh may be
// empty when nothing was judged. A configured level does not depend on the
// history, so it is returned as is.
func HistoryUnavailable(fresh Decision, source, why string) Decision {
	if fresh.Level == LevelRequired || fresh.Source == SourceConfig {
		return fresh
	}
	held := fresh
	held.Level, held.Source = LevelRequired, source
	held.Reason = why + ", so a higher earlier level cannot be ruled out"
	if fresh.Level != "" {
		held.Judged = judgedOf(fresh)
		held.Reason += "; this head was judged " + describeJudgement(held.Judged)
	}
	return held
}

// judgedOf keeps the original judgement of a decision that is already held.
func judgedOf(decision Decision) *Judgement {
	if decision.Judged != nil {
		judged := *decision.Judged
		return &judged
	}
	return &Judgement{Level: decision.Level, Source: decision.Source, Reason: decision.Reason}
}

func describeJudgement(judged *Judgement) string {
	return fmt.Sprintf("%s (%s: %s)", judged.Level, judged.Source, judged.Reason)
}

func shortHead(head string) string {
	head = strings.TrimSpace(head)
	if len(head) > 12 {
		return head[:12]
	}
	return head
}

// Judge evaluates one JEV request; *jev.Client satisfies it.
type Judge interface {
	Evaluate(ctx context.Context, request jev.Request) (jev.Exchange, error)
}

// Questions returns the frozen rubric questions (levels-v2-rubric.json).
func Questions() map[string]jev.Question {
	return map[string]jev.Question{
		questionRisk: {
			Type:         "noul",
			Instructions: "Answer yes ONLY if the diff itself changes one of: (a) security, credentials/secrets, authentication, permissions, sandbox/isolation; (b) data that cannot easily be restored (schema/migration, destructive deletes of stored user data); (c) deploy, CI, merge, or review rules; (d) WHETHER money is spent or charged, or WHETHER messages/emails go to people outside the team (a new send path, or changing the gate that allows it); (e) deletes or weakens existing test assertions without an equivalent replacement. Merely mentioning payments, paid features, outreach wording, monitoring, or cost is NOT enough. Ordinary features and bug fixes are NO.",
			Criteria: map[string]string{
				"true":  "The diff itself changes one of the listed high-impact categories.",
				"false": "Ordinary feature, bug fix, docs, or refactor; none of the listed categories.",
			},
		},
		questionLevel: {
			Type:         "choice",
			Instructions: "Pick the review level for this change by the IMPACT of a possible mistake, not by size, and not by whether it is a feature. Assume checks pass and the change can be reverted. If diffComplete=false, do not pick level1. Pick uncertain only when essential evidence is missing, never just because a change is large or complex.",
			Criteria: map[string]string{
				LevelNoReview:   "No behavior change for users or agents: docs, comments, formatting, test-only additions, internal scripts, or a refactor covered by existing tests.",
				LevelBackground: "Changes behavior (feature or bug fix, even a large one) but a mistake would be contained and fixed by reverting: no lasting damage, no outside side effects.",
				LevelRequired:   "A mistake would be hard to undo by revert, or would cause wide damage before anyone could notice.",
				levelUncertain:  "Essential evidence is missing.",
			},
		},
	}
}

// Decide chooses the review level for one head. It never returns an error:
// anything that prevents a judgement decides review before merge.
func Decide(ctx context.Context, judge Judge, model string, in Input) Decision {
	if configured := strings.TrimSpace(in.ConfiguredLevel); configured != "" && !AlwaysReviewRepo(in.Repo) {
		return configuredDecision(in, configured)
	}
	if decision, ok := DecideWithoutJudge(in); ok {
		return decision
	}
	state, complete := BuildState(in)
	decision := Decision{HeadSHA: in.HeadSHA, DiffComplete: complete}
	required := func(source, reason string) Decision {
		decision.Level, decision.Source, decision.Reason = LevelRequired, source, reason
		return decision
	}
	req := jev.Request{Model: model, State: state, Questions: Questions()}
	digest, digestErr := jev.RequestDigest(req)
	var (
		risk   float64
		level  jev.Answer
		reused bool
	)
	if digestErr == nil && in.LookupAnswer != nil {
		if recorded, ok := in.LookupAnswer(digest); ok {
			if r, rErr := riskAnswer(recorded); rErr == nil {
				if l, lErr := levelAnswer(recorded); lErr == nil {
					risk, level, reused = r, l, true
				}
			}
		}
	}
	if !reused {
		if judge == nil {
			return required("classifier_unavailable", "no JEV API key configured")
		}
		exchange, err := judge.Evaluate(ctx, req)
		if err != nil {
			return required("classifier_error", err.Error())
		}
		var riskErr, levelErr error
		risk, riskErr = riskAnswer(exchange.Response)
		level, levelErr = levelAnswer(exchange.Response)
		if err := errors.Join(riskErr, levelErr); err != nil {
			return required("classifier_error", err.Error())
		}
	}
	decision.RiskProbability = &risk
	decision.JEVChoice = level.Choice
	decision.Probabilities = level.Probabilities
	if digestErr == nil {
		decision.RequestDigest = digest
	}
	decision.AnswerReused = reused

	switch {
	case risk > RiskThreshold:
		return required("risk", fmt.Sprintf("high-impact category (p=%.2f)", risk))
	case level.Choice == levelUncertain:
		return required("uncertain", "JEV could not decide from the available evidence")
	case level.Choice == LevelBackground && !complete && level.Probabilities[LevelRequired] >= TruncatedNearTieThreshold:
		return required("truncated_near_tie", fmt.Sprintf("JEV judged a truncated diff level 2 with level 3 at p=%.2f", level.Probabilities[LevelRequired]))
	case level.Choice == LevelNoReview && !complete:
		decision.Level, decision.Source, decision.Reason = LevelBackground, "truncated", "diff was truncated, so no-review is not allowed"
		return decision
	}
	decision.Level, decision.Source = level.Choice, "jev"
	decision.Reason = fmt.Sprintf("impact judged by JEV (risk p=%.2f)", risk)
	return decision
}

// DecideWithoutJudge is Decide's decision for an unconfigured level when the
// repository, a fixed path or background_paths settles it; ok is false when
// only JEV can.
func DecideWithoutJudge(in Input) (Decision, bool) {
	_, complete := BuildState(in)
	decision := Decision{HeadSHA: in.HeadSHA, DiffComplete: complete}
	if AlwaysReviewRepo(in.Repo) {
		decision.Level, decision.Source, decision.Reason = LevelRequired, "repo", strings.TrimSpace(in.Repo)+" always requires review before merge"
		return decision, true
	}
	var fixed []string
	for _, file := range in.Files {
		// A rename changes both names: moving a fixed path out is as
		// consequential as moving one in.
		for _, path := range file.paths() {
			if IsFixedPath(path) {
				fixed = append(fixed, path)
			}
		}
	}
	if len(fixed) > 0 {
		if len(fixed) > 3 {
			fixed = fixed[:3]
		}
		decision.Level, decision.Source, decision.Reason = LevelRequired, "path", "fixed path: "+strings.Join(fixed, ", ")
		return decision, true
	}
	if backgroundPathsCover(in) {
		decision.Level, decision.Source = LevelBackground, SourceBackgroundPaths
		decision.Reason = fmt.Sprintf("every changed file matches [repos.%q.review] background_paths", strings.TrimSpace(in.Repo))
		return decision, true
	}
	return Decision{}, false
}

// configuredDecision is the decision for a level set in config. The diff is
// not inspected, so its completeness is not asserted; a level that is not one
// of the three decides review before merge.
func configuredDecision(in Input, configured string) Decision {
	decision := Decision{HeadSHA: in.HeadSHA}
	if !ValidLevel(configured) {
		decision.Level, decision.Source = LevelRequired, "config_invalid"
		decision.Reason = fmt.Sprintf("configured level %q is not a review level", configured)
		return decision
	}
	repo := strings.TrimSpace(in.Repo)
	decision.Level, decision.Source = configured, SourceConfig
	decision.Reason = fmt.Sprintf("level set for %s in [repos.%q.review]", repo, repo)
	return decision
}

// backgroundPathsCover reports whether every changed file of in matches one of
// its background_paths, under both names when renamed. An empty or possibly
// truncated file list never does.
func backgroundPathsCover(in Input) bool {
	if len(in.BackgroundPaths) == 0 || len(in.Files) == 0 || len(in.Files) >= pullRequestFilesLimit {
		return false
	}
	for _, file := range in.Files {
		for _, path := range file.paths() {
			if _, ok := pathglob.MatchAny(path, in.BackgroundPaths); !ok {
				return false
			}
		}
	}
	return true
}

func riskAnswer(response jev.Response) (float64, error) {
	answer, ok := response.Answers[questionRisk]
	if !ok {
		return 0, fmt.Errorf("%s answer missing", questionRisk)
	}
	if answer.Noul == nil || !(*answer.Noul >= 0 && *answer.Noul <= 1) {
		return 0, fmt.Errorf("%s answer has no probability in [0,1]", questionRisk)
	}
	return *answer.Noul, nil
}

func levelAnswer(response jev.Response) (jev.Answer, error) {
	answer, ok := response.Answers[questionLevel]
	if !ok {
		return answer, fmt.Errorf("%s answer missing", questionLevel)
	}
	switch answer.Choice {
	case LevelNoReview, LevelBackground, LevelRequired, levelUncertain:
		return answer, nil
	}
	return answer, fmt.Errorf("%s answer %q is not an offered option", questionLevel, answer.Choice)
}

// RecordedResponse rebuilds a JEV response from a previously recorded Decision
// when it carries a request digest and a complete, valid judge answer. Failed,
// partial, refused or legacy (digest-less) entries return ok=false.
func RecordedResponse(d Decision) (jev.Response, bool) {
	if strings.TrimSpace(d.RequestDigest) == "" {
		return jev.Response{}, false
	}
	if d.RiskProbability == nil || !(*d.RiskProbability >= 0 && *d.RiskProbability <= 1) {
		return jev.Response{}, false
	}
	if len(d.Probabilities) == 0 {
		return jev.Response{}, false
	}
	for _, p := range d.Probabilities {
		if !(p >= 0 && p <= 1) {
			return jev.Response{}, false
		}
	}
	risk := *d.RiskProbability
	resp := jev.Response{
		Answers: map[string]jev.Answer{
			questionRisk:  {Type: "noul", Noul: &risk},
			questionLevel: {Type: "choice", Choice: d.JEVChoice, Probabilities: maps.Clone(d.Probabilities)},
		},
	}
	if _, err := riskAnswer(resp); err != nil {
		return jev.Response{}, false
	}
	if _, err := levelAnswer(resp); err != nil {
		return jev.Response{}, false
	}
	return resp, true
}

// withheldMarker stands for the content of a File that is Withheld.
const withheldMarker = "[content withheld: private data]\n"

// BuildState renders the model input. Every file path is always listed in
// "files"; if the diff exceeds StateBudgetBytes each file gets a fair share of
// the budget, smallest first, so one huge file cannot hide the others. A file
// whose share cannot even hold the truncation marker is left out of "diff"
// (its path is still in "files"), so the diff never exceeds the budget.
func BuildState(in Input) (map[string]any, bool) {
	complete := true
	texts := make([]string, len(in.Files))
	names := make([]string, len(in.Files))
	total := 0
	for i, file := range in.Files {
		if file.Patch == "" || file.Withheld {
			complete = false
		}
		added, deleted := 0, 0
		for _, line := range strings.Split(file.Patch, "\n") {
			switch {
			case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
			case strings.HasPrefix(line, "+"):
				added++
			case strings.HasPrefix(line, "-"):
				deleted++
			}
		}
		shown := file.Path
		if file.ShownPath != "" {
			shown = file.ShownPath
		}
		names[i] = fmt.Sprintf("%s (+%d/-%d)", shown, added, deleted)
		texts[i] = "diff --git a/" + shown + " b/" + shown + "\n"
		if file.Withheld {
			texts[i] += withheldMarker
		} else {
			texts[i] += file.Patch
		}
		total += len(texts[i])
	}
	if total > StateBudgetBytes {
		complete = false
		order := make([]int, len(texts))
		for i := range order {
			order[i] = i
		}
		sort.SliceStable(order, func(a, b int) bool { return len(texts[order[a]]) < len(texts[order[b]]) })
		remaining := StateBudgetBytes
		for n, index := range order {
			share := remaining / (len(order) - n)
			if len(texts[index]) > share {
				if share < len(truncatedMarker) {
					texts[index] = ""
				} else {
					texts[index] = texts[index][:share-len(truncatedMarker)] + truncatedMarker
				}
			}
			remaining -= len(texts[index])
		}
	}
	return map[string]any{
		"repo":         in.Repo,
		"pr":           in.PR,
		"title":        in.Title,
		"head":         in.HeadSHA,
		"files":        names,
		"diffComplete": complete,
		"diff":         strings.Join(texts, ""),
	}, complete
}
