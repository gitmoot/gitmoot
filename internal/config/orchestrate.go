package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/creachadair/tomledit"
	"github.com/creachadair/tomledit/parser"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
	"github.com/gitmoot/gitmoot/internal/reviewseverity"
)

// OrchestratePolicy contains host-level orchestration settings read from the
// [orchestrate] section of the gitmoot config.
type OrchestratePolicy struct {
	// BlockedTTL is the opt-in maximum time a job may sit BLOCKED — paused awaiting a
	// human (an operator permission gate or an unrecoverable BlockedError) — before
	// the daemon's housekeeping sweep dismisses it via CancelJob (#631), as a Go
	// duration string. Empty or zero (the DEFAULT) means the sweep is DISABLED: a
	// blocked job is a human-awaiting decision and is NEVER auto-discarded unless the
	// operator opts in with a positive duration; a negative value is rejected. The
	// daemon resolves it per tick via resolveBlockedTTL.
	BlockedTTL string
	// BlockedRoleWakeAfter is the opt-in age after which a continuously blocked
	// task or Herdr-backed organization role emits one synthesized blocked event.
	// Zero (the default) disables both evaluators; negative values are rejected.
	BlockedRoleWakeAfter time.Duration
	// MaxConsecutiveMissedWakes is the per-role threshold at which org chart and
	// status flag a role whose delivered prompts repeatedly stall. 0 (the default)
	// disables flagging; negative values are rejected.
	MaxConsecutiveMissedWakes int
}

func DefaultOrchestratePolicy() OrchestratePolicy {
	return OrchestratePolicy{
		BlockedTTL:                "",
		BlockedRoleWakeAfter:      0,
		MaxConsecutiveMissedWakes: 0,
	}
}

func LoadOrchestratePolicy(paths Paths) (OrchestratePolicy, error) {
	content, err := readConfigFile(paths.ConfigFile)
	if err != nil {
		return OrchestratePolicy{}, err
	}
	policy := DefaultOrchestratePolicy()
	current := false
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(stripConfigComment(raw))
		if line == "" {
			continue
		}
		if section, ok := sectionHeader(line); ok {
			current = section == "orchestrate"
			continue
		}
		if !current {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if err := applyOrchestratePolicyField(&policy, strings.TrimSpace(key), strings.TrimSpace(value)); err != nil {
			return OrchestratePolicy{}, fmt.Errorf("parse [orchestrate].%s: %w", strings.TrimSpace(key), err)
		}
	}
	if err := validateOrchestratePolicy(policy); err != nil {
		return OrchestratePolicy{}, err
	}
	return policy, nil
}

func applyOrchestratePolicyField(policy *OrchestratePolicy, key string, value string) error {
	switch key {
	case "blocked_ttl":
		parsed, err := parseConfigString(value)
		policy.BlockedTTL = strings.TrimSpace(parsed)
		return err
	case "blocked_role_wake_after":
		parsed, err := parseConfigString(value)
		if err != nil {
			return err
		}
		parsed = strings.TrimSpace(parsed)
		if parsed == "" {
			policy.BlockedRoleWakeAfter = 0
			return nil
		}
		policy.BlockedRoleWakeAfter, err = time.ParseDuration(parsed)
		return err
	case "max_consecutive_missed_wakes":
		parsed, err := strconv.Atoi(value)
		policy.MaxConsecutiveMissedWakes = parsed
		return err
	default:
		// Unknown keys are ignored, so a home that still carries a retired key
		// (the #2588 delegation budgets, timeouts and escalation settings) loads.
		return nil
	}
}

func validateOrchestratePolicy(policy OrchestratePolicy) error {
	if ttl := strings.TrimSpace(policy.BlockedTTL); ttl != "" {
		parsed, err := time.ParseDuration(ttl)
		if err != nil {
			return fmt.Errorf("orchestrate.blocked_ttl %q is invalid: %w", ttl, err)
		}
		// Zero is the explicit "disabled" form (like an empty value); only a
		// NEGATIVE duration is a misconfiguration to reject, since the blocked_ttl
		// sweep is off-by-default and a non-positive value simply keeps it off.
		if parsed < 0 {
			return fmt.Errorf("orchestrate.blocked_ttl must be zero (disabled) or a positive duration")
		}
	}
	if policy.BlockedRoleWakeAfter < 0 {
		return fmt.Errorf("orchestrate.blocked_role_wake_after must be zero (disabled) or a positive duration")
	}
	if policy.MaxConsecutiveMissedWakes < 0 {
		return fmt.Errorf("orchestrate.max_consecutive_missed_wakes must be 0 (disabled) or positive")
	}
	return nil
}

// ReviewPolicy is the resolved review policy for one repository. Native review
// fanout is disabled by default: agents and coordinators request reviews
// explicitly, while operators may opt a repository back into native scheduling.
type ReviewPolicy struct {
	// NativeFanoutEnabled permits HandlePullRequestOpened to schedule the
	// configured native reviewer roster. Default false = OFF.
	NativeFanoutEnabled bool
	// BlockingSeverity is the least severe changes-requested review that restarts
	// the fix loop. Default P3 preserves the historical block-all behavior.
	BlockingSeverity string
	// RoundCap is the review round of a pull request from which a finding
	// blocks only if it is P0 or introduced by the delta since the previously
	// reviewed head; other findings become follow-up issues (#2799). A round is
	// a review at a new head. Default 4; 0 disables the cap.
	RoundCap int
	// StopRound is the review round of a pull request from which a finding
	// blocks only if it is P0, or P1 and marked a regression against the base
	// branch (regression_vs_base: true); every other open finding is deferred into
	// one follow-up issue linked from the PR. Default 6; 0 disables it.
	StopRound int
	// HighRiskPaths is the changed-path glob list that resolves the `high` tier.
	// Empty falls back to the engine's built-in defaults.
	HighRiskPaths []string
	// RiskLabelHigh / RiskLabelRoutine are the PR label names that force a tier
	// (winning over path heuristics). Empty falls back to the engine defaults
	// (risk:high / risk:routine).
	RiskLabelHigh    string
	RiskLabelRoutine string
	// RemoteRequireCIGreen opts remote review admission into a current-head CI
	// requirement. Default false preserves local and remote review behavior;
	// only an explicit global or repository declaration spends this check.
	RemoteRequireCIGreen bool
	// ChecksWaitMax bounds how long a disk-guard- or checks-routed remote
	// review stays queued waiting for its head's checks to turn green, whether
	// they are pending, red (a re-run can still pass) or unreadable. It is
	// measured from the review's first wait since it last started running;
	// past it the review fails. Default DefaultReviewChecksWaitMax.
	ChecksWaitMax time.Duration
	// RemoteRoutingEnabled opts this repository into automatic review routing.
	// Absent config stays local even when the process-wide backend is remote.
	RemoteRoutingEnabled bool
	// RemotePurposes are review purposes eligible for the high-risk route.
	// A green current-head CI result is required for every policy route.
	RemotePurposes []string
	// RemoteFinalReviews also routes routine, ready exact heads after green CI.
	RemoteFinalReviews bool
	// RemoteProvider is the provider a remote review runs on when nothing
	// else names one (#3095): empty or "e2b" is cloud E2B, "anysandbox"
	// AnySandbox. It covers policy, disk-guard and explicit remote reviews.
	// A repository's checks route still wins; unlike one, this default does
	// not mark the review checks-routed, so the stale-head and CI-green
	// admission gates still apply. A repository that declares its own
	// remote_provider takes remote_router_prefer from its own section only.
	// Only [review] values are kept here: ReviewConfig.RemoteReviewDefault
	// resolves a repository's effective default.
	RemoteProvider string
	// RemoteRouterPrefer is AnySandbox's X-Router-Prefer for those reviews.
	RemoteRouterPrefer string
	// FindingsConsumption declares whether a repository CONSUMES review findings
	// or treats them as ADVISORY (#1969). Three values, and the empty one is not
	// a synonym for either:
	//
	//   ""           undeclared. Behaves exactly as before this field existed:
	//                unobserved obligations hold the merge. Reported as
	//                undeclared so the absence is visible rather than assumed.
	//   "consuming"  the same behaviour, stated on purpose.
	//   "advisory"   findings are still recorded and still reported, but they do
	//                not hold the merge.
	//
	// WHY THE ADVISORY OPTION EXISTS, measured. 211 findings were recorded across
	// five repositories that have never answered one, and the obligation gate is
	// live: it refused 16 times across 5 repositories, including vetrina#126 on
	// 37 prior findings all "still open" and coordinator-checkin#3 on 17. That is
	// exactly the wedge findings_ledger_writer.go's header predicts when the
	// write half runs without the read half - a guard that rejects valid input.
	//
	// It is a DECLARATION, not a default, and it is deliberately not inferred
	// from behaviour: a repository that has answered nothing might be ignoring
	// its reviews or might simply be new. Only an operator knows which, so an
	// undeclared repository keeps the blocking behaviour and shows up as
	// undeclared in `gitmoot findings`.
	FindingsConsumption string
}

func DefaultReviewPolicy() ReviewPolicy {
	return ReviewPolicy{
		NativeFanoutEnabled: false,
		BlockingSeverity:    reviewseverity.DefaultBlocking,
		RoundCap:            DefaultReviewRoundCap,
		StopRound:           DefaultReviewStopRound,
		ChecksWaitMax:       DefaultReviewChecksWaitMax,
		RemotePurposes:      []string{"security"},
		// Undeclared, which behaves as consuming. Defaulting to "consuming" here
		// would make an operator's explicit declaration indistinguishable from
		// never having made one, and the whole point is that the absence shows.
		FindingsConsumption: "",
	}
}

// DefaultReviewRoundCap is the fleet-wide review round cap (#2799, owner
// decision relayed in gitmoot message 592010).
const DefaultReviewRoundCap = 4

// DefaultReviewStopRound is the fleet-wide review stop round (owner decision
// 2026-12-04): from this round on, only P0 findings and regressions against
// the base branch still block.
const DefaultReviewStopRound = 6

// DefaultReviewChecksWaitMax is how long a routed remote review waits for
// green head checks before it fails (owner-approved assignment, jarvis
// message 695108).
const DefaultReviewChecksWaitMax = 60 * time.Minute

// Findings-consumption declarations. A repository is CONSUMING unless it says
// otherwise, so the zero value cannot relax a gate.
const (
	FindingsConsuming = "consuming"
	FindingsAdvisory  = "advisory"
)

// FindingsAreAdvisory reports whether unobserved obligations may be recorded
// without holding the merge. Only an explicit "advisory" relaxes it.
func (p ReviewPolicy) FindingsAreAdvisory() bool {
	return strings.EqualFold(strings.TrimSpace(p.FindingsConsumption), FindingsAdvisory)
}

// RemoteReviewDefault is the provider and router preference a remote review
// of repo that names no provider runs on (#3095), repository section first.
// E2B is returned as "", the value a payload has always carried for it, and a
// preference only with AnySandbox. Provider, preference and diagnostic are
// resolved together: any unreadable selector repo inherits from [review], any
// unreadable selector in a section naming repo in any letter case, or such
// sections spelled differently that disagree, returns E2B with diag saying
// why. A [review] field the repository section replaces is not inherited, so
// its error does not apply.
func (c ReviewConfig) RemoteReviewDefault(repo string) (provider, routerPrefer string, diag error) {
	overrideProvider, overridePrefer, err := c.remoteDefaultOverride(repo)
	// The repository's provider replaces the fleet preference with it.
	inheritsProvider := overrideProvider == nil
	inheritsPrefer := inheritsProvider && overridePrefer == nil
	if inheritsProvider {
		err = errors.Join(err, c.remoteProviderErr)
	}
	if inheritsPrefer {
		err = errors.Join(err, c.remotePreferErr)
	}
	if err != nil {
		return "", "", err
	}
	provider, routerPrefer = c.Global.RemoteProvider, c.Global.RemoteRouterPrefer
	if !inheritsProvider {
		provider, routerPrefer = *overrideProvider, ""
	}
	if overridePrefer != nil {
		routerPrefer = *overridePrefer
	}
	if provider != RemoteExecProviderAnySandbox {
		return "", "", nil
	}
	return RemoteExecProviderAnySandbox, routerPrefer, nil
}

// parseRemoteReviewProvider accepts the cloud providers a review lane serves.
// sandboxd providers are opt-in per job and stay out of a fleet default.
func parseRemoteReviewProvider(value string) (string, error) {
	parsed, err := parseConfigString(value)
	if err != nil {
		return "", err
	}
	switch provider := strings.ToLower(strings.TrimSpace(parsed)); provider {
	case RemoteExecProviderE2B, RemoteExecProviderAnySandbox:
		return provider, nil
	default:
		return "", fmt.Errorf("unsupported remote_provider %q: use %q or %q", parsed, RemoteExecProviderE2B, RemoteExecProviderAnySandbox)
	}
}

// parseRemoteReviewRouterPrefer reads remote_router_prefer.
func parseRemoteReviewRouterPrefer(value string) (string, error) {
	parsed, err := parseConfigString(value)
	if err != nil {
		return "", err
	}
	return parseRouterPrefer("remote_router_prefer", strings.TrimSpace(parsed))
}

// ReviewConfig is the parsed global [review] policy plus repository-scoped
// native_fanout_enabled and blocking_severity overrides.
type ReviewConfig struct {
	Global ReviewPolicy
	repos  map[string]reviewPolicyOverride
	// levelMisplaced reports a `level` key in the global [review] section.
	// It is kept out of the joined load error so it never resets unrelated
	// review controls; only ReviewLevel returns it.
	levelMisplaced error
	// gatesOptOutUnreadable is why no checks_remote_gates = "skip" applies:
	// the file is not valid TOML. A diagnostic only, never a load error
	// (ChecksRemoteGatesUnreadable).
	gatesOptOutUnreadable error
	// remoteProviderErr and remotePreferErr are why [review] remote_provider
	// or remote_router_prefer could not be read (#3095). Like levelMisplaced
	// they stay out of the joined load error: no other review control or
	// repository is reset by them, and a repository that inherits the field
	// keeps E2B.
	remoteProviderErr error
	remotePreferErr   error
	// background is every background_paths declaration (#3090), read by a
	// strict TOML parse of its own; see parseBackgroundPaths.
	background backgroundPathsPolicy
	// carryRefused reports a review config the #2977 approval carry must not
	// trust: any field parse error, even one a later line overwrote, a
	// misplaced global level, a line without an assignment in a review
	// section, a file the TOML parser rejects, or a declaration of
	// carry_approval_across_base_merge in any other shape than a boolean
	// under a repository's review table.
	carryRefused bool
	// carryTrue holds the repository names, exactly as written, whose plain
	// [repos."<name>".review] table assigns the carry key true, as the TOML
	// parser decodes the file; carryVeto holds the lower-cased names with a
	// false declaration in any shape.
	carryTrue, carryVeto map[string]bool
	// globalCarry is the line loader's [review] carry declaration, nil when
	// undeclared (#3084); globalCarryTrue and globalCarryVeto are the TOML
	// parser's reading of the same plain [review] key.
	globalCarry                      *bool
	globalCarryTrue, globalCarryVeto bool
}

// CarryApprovalAcrossBaseMerge reports the #2977 opt-in of repo: whether an
// approval may carry to a head that only merged the base branch in, with the
// pull request's own patches unchanged. A repository opts in in its own
// review table, or every repository does through [review] (#3084); a
// repository's false always wins over the global true. Setting it states that
// the repository lands pull requests through a path that runs its required CI on the tree
// that lands (a merge queue or merge train), since nobody reviews the merged
// tree. The opt-in is read from the same section For reads for repo, so the
// policy that judges a carried verdict (its blocking severity) is the one
// that allowed it. It is strict where For is lenient: a false declaration
// wins, including one under another capitalization of the name or an earlier
// line of the same section, and a review config with any invalid declaration
// (a field error, a misplaced level, a line that assigns nothing, a file the
// TOML parser rejects, or the key declared in any other shape than a boolean
// under a repository's review table or [review]) never carries. The line loader and the
// TOML parser must both read a true under the exact name: the parser decodes
// what the loader cannot (escapes, quoted keys, inline tables, strings
// holding `#`). The global key follows the same rules under [review].
func (c ReviewConfig) CarryApprovalAcrossBaseMerge(repo string) bool {
	if c.carryRefused {
		return false
	}
	repo = strings.TrimSpace(repo)
	for name, other := range c.repos {
		if strings.EqualFold(name, repo) && other.carryApprovalAcrossBaseMerge != nil && !*other.carryApprovalAcrossBaseMerge {
			return false
		}
	}
	if c.carryVeto[strings.ToLower(repo)] {
		return false
	}
	if override, ok := c.repos[repo]; ok && override.carryApprovalAcrossBaseMerge != nil {
		// A repository's own true counts only when the parser read it too.
		return c.carryTrue[repo]
	}
	return c.globalCarry != nil && *c.globalCarry && c.globalCarryTrue && !c.globalCarryVeto
}

// anyCarryTrue reports whether the line loader applied a true carry opt-in
// globally or to any repository.
func (c ReviewConfig) anyCarryTrue() bool {
	if c.globalCarry != nil && *c.globalCarry {
		return true
	}
	for _, override := range c.repos {
		if override.carryApprovalAcrossBaseMerge != nil && *override.carryApprovalAcrossBaseMerge {
			return true
		}
	}
	return false
}

// carryApprovalKey is the #2977 opt-in key.
const carryApprovalKey = "carry_approval_across_base_merge"

// parseCarryDeclarations decodes every carry_approval_across_base_merge
// declaration in doc, tomledit's parse of the config file, nil when tomledit
// rejects it. carryTrue names, exactly as
// written, each repository whose plain [repos."<name>".review] table assigns
// it true; carryVeto names, lower-cased, each repository with a false in any
// shape. globalTrue and globalVeto read the same for the plain [review]
// table (#3084). ok is false when the parser rejected the file, or the key
// appears in any other shape: a table heading or dotted path through it, an
// array-of-tables or array element, a path other than repos.<name>.review or
// review, a non-boolean, or a true the line loader cannot see (dotted or
// inline).
func parseCarryDeclarations(doc *tomledit.Document) (carryTrue, carryVeto map[string]bool, globalTrue, globalVeto, ok bool) {
	if doc == nil {
		return nil, nil, false, false, false
	}
	// A table array whose name is a prefix of a declaration's table (repos,
	// repos.<name> or the review table itself) makes that table a subtable
	// of an array element, whose own heading does not say so: such a
	// declaration is no repository's. Unrelated table arrays do not matter.
	var arrays []parser.Key
	for _, section := range doc.Sections {
		if heading := section.Heading; heading != nil && heading.IsArray {
			arrays = append(arrays, heading.Name)
		}
	}
	carryTrue, carryVeto, ok = map[string]bool{}, map[string]bool{}, true
	doc.Scan(func(key parser.Key, entry *tomledit.Entry) bool {
		if entry.KeyValue != nil && arrayNamesCarryKey(entry.KeyValue.Value.X) {
			ok = false
			return false
		}
		if !slices.Contains(key, carryApprovalKey) {
			return true
		}
		global := entry.KeyValue != nil && len(key) == 2 && key[0] == "review" && key[1] == carryApprovalKey
		if !global && (entry.KeyValue == nil || len(key) != 4 || key[0] != "repos" || key[2] != "review" || key[3] != carryApprovalKey) {
			ok = false
			return false
		}
		table := key[:len(key)-1]
		value := ""
		if token, isToken := entry.KeyValue.Value.X.(parser.Token); isToken {
			value = token.String()
		}
		heading := entry.Section.Heading
		plain := heading != nil && heading.Name.Equals(table) && len(entry.KeyValue.Name) == 1
		switch {
		case slices.ContainsFunc(arrays, func(array parser.Key) bool { return array.IsPrefixOf(table) }):
			ok = false
		case value == "false" && global:
			globalVeto = true
		case value == "false":
			carryVeto[strings.ToLower(key[1])] = true
		case value == "true" && plain && global:
			globalTrue = true
		case value == "true" && plain:
			carryTrue[key[1]] = true
		default:
			ok = false
		}
		return ok
	})
	return carryTrue, carryVeto, globalTrue, globalVeto, ok
}

// arrayNamesCarryKey reports whether datum is an array holding, at any
// depth, an inline table with a key path through carryApprovalKey.
func arrayNamesCarryKey(datum parser.Datum) bool {
	array, isArray := datum.(parser.Array)
	if !isArray {
		return false
	}
	var walk func(parser.Datum) bool
	walk = func(datum parser.Datum) bool {
		switch value := datum.(type) {
		case parser.Array:
			for _, item := range value {
				if element, isValue := item.(parser.Value); isValue && walk(element.X) {
					return true
				}
			}
		case parser.Inline:
			for _, kv := range value {
				if slices.Contains(kv.Name, carryApprovalKey) || walk(kv.Value.X) {
					return true
				}
			}
		}
		return false
	}
	return walk(array)
}

type reviewConfigFieldError struct {
	section string
	// repo is the repository whose section held the field; empty for the
	// global [review] section, which applies to every repository.
	repo  string
	field string
	err   error
}

func (e *reviewConfigFieldError) Error() string {
	return fmt.Sprintf("parse %s.%s: %v", e.section, e.field, e.err)
}

func (e *reviewConfigFieldError) Unwrap() error {
	return e.err
}

// ReviewConfigErrorsOnlyBlockingSeverity reports whether every parse failure is
// a blocking_severity field. Those failures are safe to retain because the
// parser replaces that field with the fail-closed P3 default. Any other parse
// failure makes the applied review policy ambiguous and must reject the file.
func ReviewConfigErrorsOnlyBlockingSeverity(err error) bool {
	if err == nil {
		return false
	}
	seen := false
	onlyBlockingSeverity := true
	var visit func(error)
	visit = func(current error) {
		if current == nil {
			return
		}
		if fieldErr, ok := current.(*reviewConfigFieldError); ok {
			seen = true
			if fieldErr.field != "blocking_severity" {
				onlyBlockingSeverity = false
			}
			return
		}
		if joined, ok := current.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				visit(child)
			}
			return
		}
		if wrapped, ok := current.(interface{ Unwrap() error }); ok {
			visit(wrapped.Unwrap())
			return
		}
		seen = true
		onlyBlockingSeverity = false
	}
	visit(err)
	return seen && onlyBlockingSeverity
}

// ReviewConfigErrorAffectsField reports whether a LoadReviewConfig error can
// change field in repo's effective review policy: a parse error of that field
// in the global [review] section or in repo's own section, or any error that
// is not a field error (an unreadable or malformed file). The loader keeps
// every other field as parsed and falls back per failed field, so a typo in a
// field the caller does not read, or in another repository's section, must
// not fail the caller's work (#3048). A section counts under the same key For
// resolves its values by, so an error is applicable exactly where a valid
// value would apply (#3145).
func ReviewConfigErrorAffectsField(err error, repo, field string) bool {
	affects := false
	var visit func(error)
	visit = func(current error) {
		if current == nil || affects {
			return
		}
		if fieldErr, ok := current.(*reviewConfigFieldError); ok {
			if fieldErr.field == field && (fieldErr.repo == "" || fieldErr.repo == strings.TrimSpace(repo)) {
				affects = true
			}
			return
		}
		if joined, ok := current.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				visit(child)
			}
			return
		}
		affects = true
	}
	visit(err)
	return affects
}

type reviewPolicyOverride struct {
	nativeFanoutEnabled  *bool
	blockingSeverity     *string
	roundCap             *int
	stopRound            *int
	checksWaitMax        *time.Duration
	findingsConsumption  *string
	remoteRequireCIGreen *bool
	remoteRoutingEnabled *bool
	remotePurposes       *[]string
	remoteFinalReviews   *bool
	remoteProvider       *string
	remoteRouterPrefer   *string
	// remoteDefaultErr is why this section's remote_provider or
	// remote_router_prefer could not be read; the field keeps E2B for this
	// repository only (RemoteReviewDefaultError).
	remoteDefaultErr error
	checks           ReviewChecksRoute
	// checksErr is why this repository's checks_* routing is unusable. It is
	// kept per repository so dispatch refuses reviews of THAT repository
	// instead of quietly running them locally, while other repositories load.
	checksErr error
	// carryApprovalAcrossBaseMerge is the #2977 opt-in, nil when undeclared.
	carryApprovalAcrossBaseMerge *bool
	// execution is the repository's declared review execution policy (#2364),
	// empty when undeclared. executionErr is why the declaration could not be
	// read; ReviewExecution then refuses rather than allow execution.
	execution    string
	executionErr error
	// level is the repository's configured review level, empty when unset.
	// levelErr is why the declaration could not be read; ReviewLevel then
	// returns it and callers keep the normal rules (fixed paths, then JEV).
	level    string
	levelErr error
	// laterRoundsModel overrides the first model in the review pool for
	// pre-merge review rounds >= 2 (#3089). laterRoundsModelUntil bounds the
	// override so a trial expires without a config edit; zero means no expiry.
	// laterRoundsModelErr stays on this repository only so an invalid value
	// leaves the default pool in force without affecting other repositories.
	laterRoundsModel      string
	laterRoundsModelUntil time.Time
	laterRoundsModelErr   error
	// policyRefusal is the repository's content-refusal policy (#3253),
	// empty when undeclared; policyRefusalErr is why it could not be read.
	policyRefusal    string
	policyRefusalErr error
	// privateEvidence and messageFilter are the review privacy settings
	// (#3270), empty when undeclared; privacyErr is why one could not be read.
	privateEvidence string
	messageFilter   string
	privacyErr      error
}

// Content-refusal policy (#3253). "fallback" is the default: a review a
// provider refuses on content (code=cyber_policy) moves to the next pool
// model and the verdict says so. "stop" ends it as a policy refusal with no
// verdict, so a person decides whether to re-request on another model.
const (
	ReviewPolicyRefusalFallback = "fallback"
	ReviewPolicyRefusalStop     = "stop"
)

// ReviewPolicyRefusal returns repo's content-refusal policy. A declaration
// that could not be read stops, with the reason: whoever wrote it meant to
// restrict model switching, and switching anyway would be the wrong way to
// fail.
func (c ReviewConfig) ReviewPolicyRefusal(repo string) (string, error) {
	repo = strings.TrimSpace(repo)
	override, ok := c.repos[repo]
	if !ok {
		return ReviewPolicyRefusalFallback, nil
	}
	if override.policyRefusalErr != nil {
		return ReviewPolicyRefusalStop, fmt.Errorf("[repos.%q.review] %w", repo, override.policyRefusalErr)
	}
	if override.policyRefusal == "" {
		return ReviewPolicyRefusalFallback, nil
	}
	return override.policyRefusal, nil
}

// Review execution policy (#2364). "allowed" is the default: a reviewer may
// build and run tests. "none" makes every review of the repository a
// no-execution review: the reviewer reads code and the host-staged exact-head
// CI evidence, and the seat cannot start any program but its runtime.
const (
	ReviewExecutionAllowed = "allowed"
	ReviewExecutionNone    = "none"
)

// ReviewExecution returns repo's review execution policy: ReviewExecutionNone
// or ReviewExecutionAllowed. A declaration that could not be read is an error;
// callers must refuse that repository's reviews, never treat it as allowed.
func (c ReviewConfig) ReviewExecution(repo string) (string, error) {
	repo = strings.TrimSpace(repo)
	override, ok := c.repos[repo]
	if !ok {
		return ReviewExecutionAllowed, nil
	}
	if override.executionErr != nil {
		return "", fmt.Errorf("[repos.%q.review] %w", repo, override.executionErr)
	}
	if override.execution == "" {
		return ReviewExecutionAllowed, nil
	}
	return override.execution, nil
}

// LoadReviewExecution reads repo's review execution policy from the config
// file. A config file that cannot be read is an error, because its repository
// sections may declare "none", and so is an `execution` key misplaced in the
// global [review] section: whoever wrote it meant to restrict reviews, and
// silently allowing execution would be the wrong way to fail. A field error in
// an unrelated key does not affect this answer and is ignored here.
func LoadReviewExecution(paths Paths, repo string) (string, error) {
	cfg, err := LoadReviewConfig(paths)
	if err != nil && cfg.repos == nil {
		return "", fmt.Errorf("load review execution policy: %w", err)
	}
	if misplaced := findReviewConfigFieldError(err, "execution"); misplaced != nil {
		return "", misplaced
	}
	return cfg.ReviewExecution(repo)
}

// ReviewLevel returns the review level configured for repo in
// [repos."owner/repo".review] level, or "" when none is set. It wins over the
// fixed-path rule and JEV. The repository name matches case-insensitively, as
// GitHub's does. A value that could not be read, sections in different casing
// that disagree, a `level` in the global [review] section, or a level set for
// a repository that always requires review before merge, is an error; the
// caller then decides as if no level were set.
func (c ReviewConfig) ReviewLevel(repo string) (string, error) {
	if c.levelMisplaced != nil {
		return "", c.levelMisplaced
	}
	repo = strings.TrimSpace(repo)
	level, declared := "", ""
	for name, override := range c.repos {
		if !strings.EqualFold(name, repo) || (override.level == "" && override.levelErr == nil) {
			continue
		}
		if override.levelErr != nil {
			return "", fmt.Errorf("[repos.%q.review] %w", name, override.levelErr)
		}
		if declared != "" && override.level != level {
			return "", fmt.Errorf("[repos.%q.review] and [repos.%q.review] set different levels for the same repository", declared, name)
		}
		level, declared = override.level, name
	}
	if level != "" && reviewlevel.AlwaysReviewRepo(repo) {
		return "", fmt.Errorf("[repos.%q.review] level %q is refused: %s always requires review before merge", declared, level, repo)
	}
	return level, nil
}

// LoadReviewLevel reads repo's configured review level from the config file.
// A config file that cannot be read is an error. A field error in an
// unrelated key does not affect this answer and is ignored here.
func LoadReviewLevel(paths Paths, repo string) (string, error) {
	cfg, err := LoadReviewConfig(paths)
	if err != nil && cfg.repos == nil {
		return "", fmt.Errorf("load review level: %w", err)
	}
	return cfg.ReviewLevel(repo)
}

// LaterRoundsModel returns the provider-qualified model configured for
// pre-merge review rounds >= 2 on repo at time now, or "" when unset or
// expired (#3089). Repository names match case-insensitively. An invalid
// later_rounds_model or later_rounds_model_until, or disagreeing sections in
// different casing, returns an error so callers leave the default pool in force.
func (c ReviewConfig) LaterRoundsModel(repo string, now time.Time) (string, error) {
	repo = strings.TrimSpace(repo)
	model, declared := "", ""
	var until time.Time
	for name, override := range c.repos {
		if !strings.EqualFold(name, repo) || (override.laterRoundsModel == "" && override.laterRoundsModelUntil.IsZero() && override.laterRoundsModelErr == nil) {
			continue
		}
		if override.laterRoundsModelErr != nil {
			return "", fmt.Errorf("[repos.%q.review] %w", name, override.laterRoundsModelErr)
		}
		if declared != "" && (override.laterRoundsModel != model || !override.laterRoundsModelUntil.Equal(until)) {
			return "", fmt.Errorf("[repos.%q.review] and [repos.%q.review] set different later_rounds_model settings for the same repository", declared, name)
		}
		model, until, declared = override.laterRoundsModel, override.laterRoundsModelUntil, name
	}
	if model == "" {
		return "", nil
	}
	if !until.IsZero() && !now.UTC().Before(until) {
		return "", nil
	}
	return model, nil
}

// LoadLaterRoundsModel reads repo's later_rounds_model setting at time now.
// A field error in an unrelated key does not affect this answer and is ignored.
func LoadLaterRoundsModel(paths Paths, repo string, now time.Time) (string, error) {
	cfg, err := LoadReviewConfig(paths)
	if err != nil && cfg.repos == nil {
		return "", fmt.Errorf("load later_rounds_model: %w", err)
	}
	if misplaced := findReviewConfigFieldError(err, "later_rounds_model"); misplaced != nil {
		return "", misplaced
	}
	if misplaced := findReviewConfigFieldError(err, "later_rounds_model_until"); misplaced != nil {
		return "", misplaced
	}
	return cfg.LaterRoundsModel(repo, now)
}

// findReviewConfigFieldError returns the first field error for field in a
// (possibly joined) review config load error.
func findReviewConfigFieldError(err error, field string) *reviewConfigFieldError {
	if err == nil {
		return nil
	}
	if fieldErr, ok := err.(*reviewConfigFieldError); ok {
		if fieldErr.field == field {
			return fieldErr
		}
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if found := findReviewConfigFieldError(child, field); found != nil {
				return found
			}
		}
		return nil
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return findReviewConfigFieldError(wrapped.Unwrap(), field)
	}
	return nil
}

// Review checks routing (#2316). checks_backend has one value: a repository
// that sets it runs every review remotely.
const ReviewChecksBackendRemote = "remote"

// ReviewChecksRoute is a repository's [repos."owner/repo".review] checks_*
// routing (#2316). When Backend is "remote", every review of that repository
// runs on Provider, with Template replacing that provider's default template
// for those jobs only. It exists for capability, not spend: the CI-green,
// risk-label and stale-head gates of remote_routing_enabled do not apply.
type ReviewChecksRoute struct {
	Backend  string
	Provider string
	Template string
	// Upload is how the reviewed source reaches the instance: "" fetches it
	// from GitHub inside the instance; ReviewChecksUploadMergedTree builds it
	// on the host (#2861). UploadExclude and UploadGateCommand apply only to
	// the merged-tree upload.
	Upload            string
	UploadExclude     []string
	UploadGateCommand string
	// RouterPrefer is checks_router_prefer (#3033): AnySandbox's ordered,
	// comma-separated backend preference, sent as X-Router-Prefer when a
	// review's sandbox is created. Valid only with checks_provider =
	// "anysandbox"; AnySandbox falls back past an unavailable backend itself.
	RouterPrefer string
	// SkipRemoteGates is checks_remote_gates = "skip" (#3048): the routed
	// reviews skip the remote stale-head and CI-green admission gates. Off by
	// default, so choosing a provider never also turns the gates off; set it
	// only for a repository whose CI cannot go green on a review head (efm's
	// red-by-design fast lane).
	SkipRemoteGates bool
}

// ReviewChecksUploadMergedTree uploads two parentless commits built on the
// host: the pull request merged into the current tip of its target branch,
// and that tip, both without UploadExclude, after UploadGateCommand passed.
const ReviewChecksUploadMergedTree = "merged-tree"

// ReviewChecksRemoteGatesSkip is the only checks_remote_gates value (#3048).
const ReviewChecksRemoteGatesSkip = "skip"

// checksRemoteGatesKey is the checks route setting that skips the gates.
const checksRemoteGatesKey = "checks_remote_gates"

// Enabled reports whether the repository routes its reviews remotely.
func (r ReviewChecksRoute) Enabled() bool {
	return r.Backend == ReviewChecksBackendRemote
}

func (r ReviewChecksRoute) isZero() bool {
	return r.Backend == "" && r.Provider == "" && r.Template == "" && r.Upload == "" &&
		len(r.UploadExclude) == 0 && r.UploadGateCommand == "" && r.RouterPrefer == "" && !r.SkipRemoteGates
}

// ChecksRoute returns repo's checks routing. An error means the repository
// declared checks routing that cannot be honoured; callers must refuse rather
// than fall back to a local review the operator opted out of.
func (c ReviewConfig) ChecksRoute(repo string) (ReviewChecksRoute, error) {
	override, ok := c.repos[strings.TrimSpace(repo)]
	if !ok {
		return ReviewChecksRoute{}, nil
	}
	if override.checksErr != nil {
		return ReviewChecksRoute{}, override.checksErr
	}
	return override.checks, nil
}

// ChecksRemoteGatesUnreadable reports why no repository's
// checks_remote_gates = "skip" applies: the config file is not valid TOML,
// so the remote gates stay on until it parses. It names the file, not a
// repository: no reading of a broken file can tell a real skip from a sample
// of one. It is a diagnostic, never a load error, so an invalid file does not
// also reset the review policy every caller of LoadReviewConfig applies
// (#3145). nil when the file parses.
func (c ReviewConfig) ChecksRemoteGatesUnreadable() error {
	return c.gatesOptOutUnreadable
}

// For resolves the effective policy for repo. Risk classification settings remain global;
// native fanout, blocking severity, findings consumption, and remote CI
// admission support repository overrides.
func (c ReviewConfig) For(repo string) ReviewPolicy {
	policy := c.Global
	policy.HighRiskPaths = append([]string(nil), policy.HighRiskPaths...)
	policy.RemotePurposes = append([]string(nil), policy.RemotePurposes...)
	override, ok := c.repos[strings.TrimSpace(repo)]
	if ok && override.nativeFanoutEnabled != nil {
		policy.NativeFanoutEnabled = *override.nativeFanoutEnabled
	}
	if ok && override.blockingSeverity != nil {
		policy.BlockingSeverity = *override.blockingSeverity
	}
	if ok && override.roundCap != nil {
		policy.RoundCap = *override.roundCap
	}
	if ok && override.stopRound != nil {
		policy.StopRound = *override.stopRound
	}
	if ok && override.checksWaitMax != nil {
		policy.ChecksWaitMax = *override.checksWaitMax
	}
	if ok && override.findingsConsumption != nil {
		policy.FindingsConsumption = *override.findingsConsumption
	}
	if ok && override.remoteRequireCIGreen != nil {
		policy.RemoteRequireCIGreen = *override.remoteRequireCIGreen
	}
	if ok && override.remoteRoutingEnabled != nil {
		policy.RemoteRoutingEnabled = *override.remoteRoutingEnabled
	}
	if ok && override.remotePurposes != nil {
		policy.RemotePurposes = append([]string(nil), (*override.remotePurposes)...)
	}
	if ok && override.remoteFinalReviews != nil {
		policy.RemoteFinalReviews = *override.remoteFinalReviews
	}
	return policy
}

// isRemoteReviewDefaultKey reports the #3095 selector keys, whose read errors
// are kept to their own scope instead of the joined load error.
func isRemoteReviewDefaultKey(key string) bool {
	return key == "remote_provider" || key == "remote_router_prefer"
}

// remoteDefaultOverride is the remote_provider and remote_router_prefer a
// repository section declares for repo (#3095), nil when undeclared. GitHub
// repository names are case-insensitive, so every spelling of repo counts;
// spellings that disagree pin E2B and report the conflict rather than choose
// one. err joins each matching section's read errors.
func (c ReviewConfig) remoteDefaultOverride(repo string) (provider, prefer *string, err error) {
	repo = strings.TrimSpace(repo)
	var names []string
	for name := range c.repos {
		if strings.EqualFold(strings.TrimSpace(name), repo) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	found := ""
	for _, name := range names {
		override := c.repos[name]
		err = errors.Join(err, override.remoteDefaultErr)
		if override.remoteProvider == nil && override.remoteRouterPrefer == nil {
			continue
		}
		if found != "" && (!equalOptionalString(provider, override.remoteProvider) || !equalOptionalString(prefer, override.remoteRouterPrefer)) {
			return nil, nil, errors.Join(err, fmt.Errorf("[repos.%q.review] and [repos.%q.review] name one repository with different remote_provider or remote_router_prefer", found, name))
		}
		provider, prefer, found = override.remoteProvider, override.remoteRouterPrefer, name
	}
	return provider, prefer, err
}

func equalOptionalString(a, b *string) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// LoadReviewConfig parses [review] and [repos."owner/repo".review]. A missing
// config file or section yields blocking severity P3, with native fanout
// disabled. Invalid fields retain their safe defaults while valid
// fields continue to load; the joined parse error still lets strict callers
// reject the file.
func LoadReviewConfig(paths Paths) (ReviewConfig, error) {
	content, err := readConfigFile(paths.ConfigFile)
	if err != nil {
		if os.IsNotExist(err) {
			return ReviewConfig{Global: DefaultReviewPolicy(), repos: map[string]reviewPolicyOverride{}}, nil
		}
		return ReviewConfig{}, err
	}
	cfg := ReviewConfig{Global: DefaultReviewPolicy(), repos: map[string]reviewPolicyOverride{}}
	var repo string
	inSection := false
	var parseErrors []error
	file, items := loadReviewTOML(paths.ConfigFile, []byte(content))
	// An invalid file's background_paths setting refuses the carry (below)
	// only where TOML's own boundaries, when tomledit can still find them,
	// agree it is a setting: text inside a multi-line string is not (#3090).
	var lenientItems []reviewConfigItem
	if file.err != nil && file.lenient != nil {
		lenientItems = tomlReviewConfigItems(file.lenient)
	}
	invalidBackgroundVeto := file.err != nil && (file.lenient == nil || reviewTablesSetKey(lenientItems, backgroundPathsKey))
	// checks_remote_gates = "skip" turns the remote gates off, so a file TOML
	// rejects never sets it: no reading of a broken file can tell a real
	// assignment from a sample in a string, a nested key, a duplicate, or a
	// line a sample header moved to another table, and each of those has
	// turned the gates off (#3133 r2-r4). The gates stay on, the side that
	// spends nothing, until the file parses; the rest of the route still
	// loads and the parse error is reported as for any invalid file.
	dropGateOptOut := file.err != nil
	if dropGateOptOut {
		cfg.gatesOptOutUnreadable = fmt.Errorf("the config file is not valid TOML (%v), so no %s = %q applies and the remote gates stay on until it parses", file.err, checksRemoteGatesKey, ReviewChecksRemoteGatesSkip)
	}
	for _, item := range items {
		if item.header {
			section, _ := sectionHeader(item.line)
			if section == "" && malformedHeaderTargets(item.line, "review") {
				// No policy is applied from a file this broken, but the
				// reason no skip applies still reaches the gates (#3145).
				return ReviewConfig{gatesOptOutUnreadable: cfg.gatesOptOutUnreadable}, fmt.Errorf("parse review section: missing closing ]")
			}
			repo, inSection = parseReviewSection(section)
			if inSection && repo != "" {
				if _, ok := cfg.repos[repo]; !ok {
					cfg.repos[repo] = reviewPolicyOverride{}
				}
			}
			continue
		}
		if !inSection {
			continue
		}
		if !item.assigns {
			// `carry_approval_across_base_merge false` assigns nothing, and
			// skipping it must not let an earlier true stand.
			cfg.carryRefused = true
			continue
		}
		key, value := item.key, item.value
		if item.structural {
			key = item.field
			if item.dotted {
				value = unreadableTOMLValue
			}
		}
		if invalidBackgroundVeto && keyTextNames(item.key, backgroundPathsKey) {
			// A background_paths setting this reading found in a review
			// table of a file TOML rejects cannot be read, so the carry is
			// refused as for any unreadable review setting. Only the
			// loader's own reading counts: text elsewhere decides nothing.
			cfg.carryRefused = true
		}
		if dropGateOptOut && keyTextNames(item.key, checksRemoteGatesKey) {
			continue
		}
		if repo == "" {
			if key == "level" {
				cfg.levelMisplaced = fmt.Errorf("[review] level is repository-scoped: set it in [repos.\"owner/repo\".review]")
				cfg.carryRefused = true
				continue
			}
			if key == carryApprovalKey {
				// #3084: the fleet-wide opt-in. Like a repository's, an
				// unreadable value refuses and an earlier false is kept.
				parsed, err := parseConfigBool(value)
				if err != nil {
					cfg.carryRefused = true
					parseErrors = append(parseErrors, &reviewConfigFieldError{section: "[review]", field: key, err: err})
					continue
				}
				if cfg.globalCarry == nil || *cfg.globalCarry {
					cfg.globalCarry = &parsed
				}
				continue
			}
			field := &cfg.Global
			if isRemoteReviewDefaultKey(key) {
				if err := applyReviewPolicyField(field, key, value); err != nil {
					fieldErr := &reviewConfigFieldError{section: "[review]", field: key, err: err}
					if key == "remote_provider" {
						cfg.remoteProviderErr = errors.Join(cfg.remoteProviderErr, fieldErr)
					} else {
						cfg.remotePreferErr = errors.Join(cfg.remotePreferErr, fieldErr)
					}
				}
				continue
			}
			if err := applyReviewPolicyField(field, key, value); err != nil {
				parseErrors = append(parseErrors, &reviewConfigFieldError{
					section: "[review]", field: key, err: err,
				})
			}
			continue
		}
		override := cfg.repos[repo]
		if isRemoteReviewDefaultKey(key) {
			if err := applyReviewPolicyOverrideField(&override, key, value); err != nil {
				override.remoteDefaultErr = errors.Join(override.remoteDefaultErr, &reviewConfigFieldError{
					section: fmt.Sprintf("[repos.%q.review]", repo), field: key, err: err,
				})
			}
			cfg.repos[repo] = override
			continue
		}
		if err := applyReviewPolicyOverrideField(&override, key, value); err != nil {
			parseErrors = append(parseErrors, &reviewConfigFieldError{
				section: fmt.Sprintf("[repos.%q.review]", repo), repo: repo, field: key, err: err,
			})
		}
		if override.levelErr != nil || override.executionErr != nil || override.laterRoundsModelErr != nil {
			// Sticky: a later valid line overwrites the field error.
			cfg.carryRefused = true
		}
		cfg.repos[repo] = override
	}
	validateReviewChecksRoutes(paths, &cfg)
	if len(parseErrors) > 0 {
		cfg.carryRefused = true
	}
	// Per-repository errors stay out of the joined error so they never reset
	// another repository's policy, but the carry trusts only a complete parse.
	for _, override := range cfg.repos {
		if override.levelErr != nil || override.executionErr != nil || override.checksErr != nil || override.laterRoundsModelErr != nil {
			cfg.carryRefused = true
		}
	}
	// background_paths waives review, so it is read strictly and any doubt
	// about it refuses the carry too.
	cfg.background = parseBackgroundPaths(file, items)
	cfg.crossCheckReviewLevels()
	if cfg.background.doubtful() {
		cfg.carryRefused = true
	}
	// Without a true the line loader applied, the carry is off whatever the
	// file holds, so the strict parse is skipped (stock configs included).
	if !cfg.carryRefused && cfg.anyCarryTrue() {
		carryTrue, carryVeto, globalTrue, globalVeto, ok := parseCarryDeclarations(file.tomleditDoc())
		cfg.carryTrue, cfg.carryVeto = carryTrue, carryVeto
		cfg.globalCarryTrue, cfg.globalCarryVeto = globalTrue, globalVeto
		cfg.carryRefused = !ok
	}
	return cfg, errors.Join(parseErrors...)
}

// validateReviewChecksRoutes completes each repository's checks_* routing
// after its whole section is read: provider and template need the backend,
// the provider defaults to e2b, and the provider must be configured in
// [remote_exec]. A failure is kept on that repository only (ChecksRoute
// returns it, and dispatch refuses that repository's reviews) and is not
// joined into the load error, so one repository's unusable checks routing
// never resets the review policy of every other repository. Readability of
// the provider's API key file is checked again at dispatch.
func validateReviewChecksRoutes(paths Paths, cfg *ReviewConfig) {
	var remote *RemoteExecConfig
	var remoteErr error
	for repo, override := range cfg.repos {
		route := override.checks
		if override.checksErr == nil && route.isZero() {
			continue
		}
		switch {
		case override.checksErr != nil:
			// A checks_* value failed to parse; keep that error.
		case !route.Enabled():
			override.checksErr = fmt.Errorf("checks_provider, checks_template, checks_router_prefer, checks_remote_gates and checks_upload* require checks_backend = %q", ReviewChecksBackendRemote)
		case route.Upload != ReviewChecksUploadMergedTree && (len(route.UploadExclude) > 0 || route.UploadGateCommand != ""):
			override.checksErr = fmt.Errorf("checks_upload_exclude and checks_upload_gate_command require checks_upload = %q", ReviewChecksUploadMergedTree)
		default:
			if route.Provider == "" {
				route.Provider = RemoteExecProviderE2B
			}
			if route.Upload == ReviewChecksUploadMergedTree && IsSandboxdProvider(route.Provider) {
				override.checksErr = fmt.Errorf("checks_upload = %q is supported on the e2b and anysandbox providers only, not %q", ReviewChecksUploadMergedTree, route.Provider)
				break
			}
			if route.RouterPrefer != "" && route.Provider != RemoteExecProviderAnySandbox {
				override.checksErr = fmt.Errorf("checks_router_prefer is an AnySandbox routing preference and requires checks_provider = %q, not %q", RemoteExecProviderAnySandbox, route.Provider)
				break
			}
			if remote == nil && remoteErr == nil {
				loaded, err := LoadRemoteExecConfig(paths)
				if err != nil {
					remoteErr = err
				} else {
					remote = &loaded
				}
			}
			if remoteErr != nil {
				override.checksErr = fmt.Errorf("checks_provider %q: load [remote_exec]: %w", route.Provider, remoteErr)
			} else if err := remote.reviewChecksProviderConfigured(route); err != nil {
				override.checksErr = err
			}
		}
		if override.checksErr != nil {
			override.checksErr = fmt.Errorf("[repos.%q.review]: %w", repo, override.checksErr)
		}
		override.checks = route
		cfg.repos[repo] = override
	}
}

func parseReviewSection(section string) (string, bool) {
	section = strings.TrimSpace(section)
	if section == "review" {
		return "", true
	}
	return repoTableKey(section, "review")
}

func parseRemoteReviewPurposes(value string) ([]string, error) {
	purposes, err := parseConfigStringArray(value)
	if err != nil {
		return nil, err
	}
	for i, purpose := range purposes {
		switch normalized := strings.ToLower(strings.TrimSpace(purpose)); normalized {
		case "code", "security", "ui", "architecture":
			purposes[i] = normalized
		default:
			return nil, fmt.Errorf("unsupported review purpose %q (use code, security, ui, or architecture)", purpose)
		}
	}
	return purposes, nil
}

func applyReviewPolicyField(policy *ReviewPolicy, key string, value string) error {
	switch key {
	case "native_fanout_enabled":
		parsed, err := parseConfigBool(value)
		if err != nil {
			return err
		}
		policy.NativeFanoutEnabled = parsed
		return nil
	case "remote_require_ci_green":
		parsed, err := parseConfigBool(value)
		if err != nil {
			return err
		}
		policy.RemoteRequireCIGreen = parsed
		return nil
	case "remote_routing_enabled":
		parsed, err := parseConfigBool(value)
		if err != nil {
			return err
		}
		policy.RemoteRoutingEnabled = parsed
		return nil
	case "remote_final_reviews":
		parsed, err := parseConfigBool(value)
		if err != nil {
			return err
		}
		policy.RemoteFinalReviews = parsed
		return nil
	case "remote_purposes":
		parsed, err := parseRemoteReviewPurposes(value)
		if err != nil {
			return err
		}
		policy.RemotePurposes = parsed
		return nil
	case "remote_provider":
		// An unreadable value keeps E2B, the provider remote reviews used
		// before the default existed.
		parsed, err := parseRemoteReviewProvider(value)
		if err != nil {
			policy.RemoteProvider = ""
			return err
		}
		policy.RemoteProvider = parsed
		return nil
	case "remote_router_prefer":
		parsed, err := parseRemoteReviewRouterPrefer(value)
		if err != nil {
			policy.RemoteRouterPrefer = ""
			return err
		}
		policy.RemoteRouterPrefer = parsed
		return nil
	case "blocking_severity":
		parsed, err := parseReviewBlockingSeverity(value)
		if err != nil {
			policy.BlockingSeverity = reviewseverity.DefaultBlocking
			return err
		}
		policy.BlockingSeverity = parsed
		return nil
	case "round_cap":
		parsed, err := parseReviewRound(key, value)
		if err != nil {
			return err
		}
		policy.RoundCap = parsed
		return nil
	case "stop_round":
		parsed, err := parseReviewRound(key, value)
		if err != nil {
			return err
		}
		policy.StopRound = parsed
		return nil
	case "checks_wait_max":
		parsed, err := parseReviewChecksWaitMax(key, value)
		if err != nil {
			return err
		}
		policy.ChecksWaitMax = parsed
		return nil
	case "high_risk_paths":
		parsed, err := parseConfigStringArray(value)
		if err != nil {
			return err
		}
		policy.HighRiskPaths = parsed
		return nil
	case "risk_label_high":
		parsed, err := parseConfigString(value)
		if err != nil {
			return err
		}
		policy.RiskLabelHigh = strings.TrimSpace(parsed)
		return nil
	case "risk_label_routine":
		parsed, err := parseConfigString(value)
		if err != nil {
			return err
		}
		policy.RiskLabelRoutine = strings.TrimSpace(parsed)
		return nil
	case "findings_consumption":
		parsed, err := parseFindingsConsumption(value)
		if err != nil {
			// Fail CLOSED, like blocking_severity: an unreadable declaration
			// leaves the repository consuming, never advisory, so a typo can
			// never quietly stop findings holding a merge.
			policy.FindingsConsumption = ""
			return err
		}
		policy.FindingsConsumption = parsed
		return nil
	case "checks_backend", "checks_provider", "checks_template", "checks_router_prefer", "checks_remote_gates", "checks_upload", "checks_upload_exclude", "checks_upload_gate_command", "execution", "later_rounds_model", "later_rounds_model_until", "policy_refusal", "private_evidence", "message_filter":
		return fmt.Errorf("%s is repository-scoped: set it in [repos.\"owner/repo\".review]", key)
	default:
		return nil
	}
}

func applyReviewPolicyOverrideField(override *reviewPolicyOverride, key string, value string) error {
	switch key {
	case "native_fanout_enabled":
		parsed, err := parseConfigBool(value)
		if err != nil {
			return err
		}
		override.nativeFanoutEnabled = &parsed
		return nil
	case "remote_require_ci_green":
		parsed, err := parseConfigBool(value)
		if err != nil {
			return err
		}
		override.remoteRequireCIGreen = &parsed
		return nil
	case "remote_routing_enabled":
		parsed, err := parseConfigBool(value)
		if err != nil {
			safe := false
			override.remoteRoutingEnabled = &safe
			return err
		}
		override.remoteRoutingEnabled = &parsed
		return nil
	case "remote_final_reviews":
		parsed, err := parseConfigBool(value)
		if err != nil {
			safe := false
			override.remoteRoutingEnabled = &safe
			return err
		}
		override.remoteFinalReviews = &parsed
		return nil
	case "carry_approval_across_base_merge":
		parsed, err := parseConfigBool(value)
		if err != nil {
			safe := false
			override.carryApprovalAcrossBaseMerge = &safe
			return err
		}
		// A false declared earlier in the section is kept: the carry trusts
		// an explicit refusal over a later line.
		if override.carryApprovalAcrossBaseMerge != nil && !*override.carryApprovalAcrossBaseMerge {
			return nil
		}
		override.carryApprovalAcrossBaseMerge = &parsed
		return nil
	case "remote_purposes":
		parsed, err := parseRemoteReviewPurposes(value)
		if err != nil {
			safe := false
			override.remoteRoutingEnabled = &safe
			return err
		}
		override.remotePurposes = &parsed
		return nil
	case "remote_provider":
		parsed, err := parseRemoteReviewProvider(value)
		if err != nil {
			safe := RemoteExecProviderE2B
			override.remoteProvider = &safe
			return err
		}
		override.remoteProvider = &parsed
		return nil
	case "remote_router_prefer":
		parsed, err := parseRemoteReviewRouterPrefer(value)
		if err != nil {
			safe := ""
			override.remoteRouterPrefer = &safe
			return err
		}
		override.remoteRouterPrefer = &parsed
		return nil
	case "blocking_severity":
		parsed, err := parseReviewBlockingSeverity(value)
		if err != nil {
			safe := reviewseverity.DefaultBlocking
			override.blockingSeverity = &safe
			return err
		}
		override.blockingSeverity = &parsed
		return nil
	case "round_cap":
		parsed, err := parseReviewRound(key, value)
		if err != nil {
			return err
		}
		override.roundCap = &parsed
		return nil
	case "stop_round":
		parsed, err := parseReviewRound(key, value)
		if err != nil {
			return err
		}
		override.stopRound = &parsed
		return nil
	case "checks_wait_max":
		parsed, err := parseReviewChecksWaitMax(key, value)
		if err != nil {
			return err
		}
		override.checksWaitMax = &parsed
		return nil
	case "findings_consumption":
		parsed, err := parseFindingsConsumption(value)
		if err != nil {
			safe := ""
			override.findingsConsumption = &safe
			return err
		}
		override.findingsConsumption = &parsed
		return nil
	case "checks_backend", "checks_provider", "checks_template", "checks_router_prefer", "checks_remote_gates", "checks_upload", "checks_upload_exclude", "checks_upload_gate_command":
		// Errors stay on the repository (see validateReviewChecksRoutes) and
		// are deliberately not returned into the joined load error.
		if err := applyReviewChecksField(&override.checks, key, value); err != nil && override.checksErr == nil {
			override.checksErr = fmt.Errorf("%s: %w", key, err)
		}
		return nil
	case "execution":
		// Fail CLOSED, and on the repository only like checks_*: an
		// unreadable declaration makes ReviewExecution refuse that
		// repository's reviews rather than run them with execution allowed.
		parsed, err := parseConfigString(value)
		parsed = strings.TrimSpace(parsed)
		if err == nil && parsed != ReviewExecutionAllowed && parsed != ReviewExecutionNone {
			err = fmt.Errorf("unsupported execution %q: use %q or %q", parsed, ReviewExecutionAllowed, ReviewExecutionNone)
		}
		if err != nil {
			override.executionErr = fmt.Errorf("execution: %w", err)
			return nil
		}
		override.execution = parsed
		return nil
	case "policy_refusal":
		// On the repository only, failing to "stop" like execution fails closed.
		parsed, err := parseConfigString(value)
		parsed = strings.TrimSpace(parsed)
		if err == nil && parsed != ReviewPolicyRefusalFallback && parsed != ReviewPolicyRefusalStop {
			err = fmt.Errorf("unsupported policy_refusal %q: use %q or %q", parsed, ReviewPolicyRefusalFallback, ReviewPolicyRefusalStop)
		}
		if err != nil {
			override.policyRefusal, override.policyRefusalErr = "", fmt.Errorf("policy_refusal: %w", err)
			return nil
		}
		override.policyRefusal, override.policyRefusalErr = parsed, nil
		return nil
	case "private_evidence", "message_filter":
		applyReviewPrivacyField(override, key, value)
		return nil
	case "level":
		// On the repository only, like execution: an unreadable level is
		// reported by ReviewLevel and the normal rules apply.
		parsed, err := parseConfigString(value)
		parsed = strings.TrimSpace(parsed)
		if err == nil && !reviewlevel.ValidLevel(parsed) {
			err = fmt.Errorf("unsupported level %q: use %q, %q or %q", parsed, reviewlevel.LevelNoReview, reviewlevel.LevelBackground, reviewlevel.LevelRequired)
		}
		if err != nil {
			override.level, override.levelErr = "", fmt.Errorf("level: %w", err)
			return nil
		}
		override.level, override.levelErr = parsed, nil
		return nil
	case "later_rounds_model":
		// On the repository only: an invalid model leaves the default pool in
		// force for this repository without disturbing other repositories.
		parsed, err := parseConfigString(value)
		parsed = strings.TrimSpace(parsed)
		if err == nil {
			err = validateProviderQualifiedModel(parsed)
		}
		if err != nil {
			override.laterRoundsModel = ""
			override.laterRoundsModelErr = errors.Join(override.laterRoundsModelErr, fmt.Errorf("later_rounds_model: %w", err))
			return nil
		}
		override.laterRoundsModel = parsed
		return nil
	case "later_rounds_model_until":
		// Accepts YYYY-MM-DD (inclusive through the end of that UTC day) or an
		// RFC3339 timestamp (active before that instant).
		parsed, err := parseConfigString(value)
		parsed = strings.TrimSpace(parsed)
		var until time.Time
		if err == nil {
			until, err = parseLaterRoundsModelUntil(parsed)
		}
		if err != nil {
			override.laterRoundsModelUntil = time.Time{}
			override.laterRoundsModelErr = errors.Join(override.laterRoundsModelErr, fmt.Errorf("later_rounds_model_until: %w", err))
			return nil
		}
		override.laterRoundsModelUntil = until
		return nil
	default:
		return nil
	}
}

func parseLaterRoundsModelUntil(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, errors.New("expected YYYY-MM-DD or RFC3339 timestamp, got empty string")
	}
	if d, err := time.Parse(time.DateOnly, raw); err == nil {
		return d.UTC().AddDate(0, 0, 1), nil
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid date %q: use YYYY-MM-DD or RFC3339", raw)
}

// parseConfigLiteralStringArray parses a string array keeping each element's
// decoded bytes as written: nothing is trimmed and an empty element is kept
// for validation to refuse, so a path list means exactly what it says
// (#2861). A trailing comma after the last element is allowed.
func parseConfigLiteralStringArray(value string) ([]string, error) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "[") || !strings.HasSuffix(value, "]") {
		return nil, errors.New("expected string array")
	}
	inner := strings.TrimSpace(value[1 : len(value)-1])
	if inner == "" {
		return nil, nil
	}
	parts := splitConfigArrayElements(inner)
	if len(parts) > 1 && strings.TrimSpace(parts[len(parts)-1]) == "" {
		parts = parts[:len(parts)-1]
	}
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		parsed, err := parseConfigString(part)
		if err != nil {
			return nil, err
		}
		values = append(values, parsed)
	}
	return values, nil
}

// applyReviewChecksField sets one checks_* key.
func applyReviewChecksField(route *ReviewChecksRoute, key string, value string) error {
	if key == "checks_upload_exclude" {
		entries, err := parseConfigLiteralStringArray(value)
		if err != nil {
			return err
		}
		route.UploadExclude = route.UploadExclude[:0]
		for _, entry := range entries {
			normalized, err := execbackend.NormalizeUploadExclude(entry)
			if err != nil {
				return err
			}
			route.UploadExclude = append(route.UploadExclude, normalized)
		}
		return nil
	}
	parsed, err := parseConfigString(value)
	if err != nil {
		return err
	}
	// The gate is an executable path taken as written: a trailing space is
	// part of a valid Linux file name, so trimming could select a sibling.
	// Only the enum selectors below are trimmed.
	if key == "checks_upload_gate_command" {
		if !filepath.IsAbs(parsed) {
			return fmt.Errorf("checks_upload_gate_command %q must be an absolute path", parsed)
		}
		route.UploadGateCommand = parsed
		return nil
	}
	parsed = strings.TrimSpace(parsed)
	switch key {
	case "checks_upload":
		if parsed != ReviewChecksUploadMergedTree {
			return fmt.Errorf("unsupported checks_upload %q: the only value is %q", parsed, ReviewChecksUploadMergedTree)
		}
		route.Upload = parsed
	case "checks_backend":
		if parsed != ReviewChecksBackendRemote {
			return fmt.Errorf("unsupported checks_backend %q: the only value is %q", parsed, ReviewChecksBackendRemote)
		}
		route.Backend = parsed
	case "checks_provider":
		if !IsRemoteExecProvider(parsed) {
			return UnknownRemoteExecProviderError("checks_provider", parsed)
		}
		route.Provider = parsed
	case "checks_router_prefer":
		normalized, err := parseRouterPrefer(key, parsed)
		if err != nil {
			return err
		}
		route.RouterPrefer = normalized
	case checksRemoteGatesKey:
		if parsed != ReviewChecksRemoteGatesSkip {
			return fmt.Errorf("unsupported checks_remote_gates %q: the only value is %q (remove the line to keep the gates)", parsed, ReviewChecksRemoteGatesSkip)
		}
		route.SkipRemoteGates = true
	case "checks_template":
		if parsed == "" {
			return errors.New("checks_template must name a template")
		}
		route.Template = parsed
	default:
		return fmt.Errorf("unknown checks key %q", key)
	}
	return nil
}

// routerPreferBackend is one AnySandbox backend name in checks_router_prefer.
var routerPreferBackend = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// parseRouterPrefer normalizes a router preference key (checks_router_prefer,
// remote_router_prefer) to the header value: a comma-separated list of
// lowercase backend names, spaces around commas removed. An empty list is
// refused; delete the line to turn it off.
func parseRouterPrefer(key, value string) (string, error) {
	if value == "" {
		return "", fmt.Errorf("%s must name at least one backend (remove the line to turn it off)", key)
	}
	names := strings.Split(value, ",")
	for i, name := range names {
		name = strings.TrimSpace(name)
		if !routerPreferBackend.MatchString(name) {
			return "", fmt.Errorf("%s %q: backend %q must be a lowercase name of letters, digits, '-' or '_'", key, value, name)
		}
		names[i] = name
	}
	return strings.Join(names, ","), nil
}

// parseFindingsConsumption accepts only the two declarations and the empty
// string. An unrecognised value is an ERROR rather than a silent fallback,
// because "advisroy" must not read as undeclared-and-therefore-fine when the
// operator plainly meant to relax the gate and will believe they did.
func parseFindingsConsumption(value string) (string, error) {
	parsed, err := parseConfigString(value)
	if err != nil {
		return "", err
	}
	declaration := strings.ToLower(strings.TrimSpace(parsed))
	switch declaration {
	case "", FindingsConsuming, FindingsAdvisory:
		return declaration, nil
	default:
		return "", fmt.Errorf("unsupported findings_consumption %q; want %q or %q", parsed, FindingsConsuming, FindingsAdvisory)
	}
}

func parseReviewBlockingSeverity(value string) (string, error) {
	parsed, err := parseConfigString(value)
	if err != nil {
		return "", err
	}
	severity := strings.ToUpper(strings.TrimSpace(parsed))
	if !reviewseverity.Valid(severity) {
		return "", fmt.Errorf("blocking severity %q must be one of %s", parsed, strings.Join(reviewseverity.Values, ", "))
	}
	return severity, nil
}

// parseReviewChecksWaitMax reads a quoted Go duration ("90m", "2h"). Zero and
// negative values are refused: a review that may never wait would fail on
// every push it is requested moments after, which is the failure the bound
// exists to stop.
func parseReviewChecksWaitMax(key, value string) (time.Duration, error) {
	text, err := parseConfigString(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a quoted duration such as \"60m\": %w", key, err)
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(text))
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s %q must be a positive duration such as \"60m\"", key, text)
	}
	return parsed, nil
}

// parseReviewRound reads round_cap or stop_round, named by key: a whole number
// of review rounds, where 0 disables the setting.
func parseReviewRound(key, value string) (int, error) {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed < 0 {
		return 0, fmt.Errorf("%s %q must be a whole number of review rounds (0 disables it)", key, value)
	}
	return parsed, nil
}
