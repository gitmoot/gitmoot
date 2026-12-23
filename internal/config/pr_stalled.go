package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// PRStalledPolicy is the [pr_stalled] section (#2677): the opt-in daemon sweep
// that flags open pull requests stuck between steps and alerts their seat.
type PRStalledPolicy struct {
	// Enabled turns the daemon sweep on. Default false. `gitmoot pr stalled`
	// evaluates on demand either way.
	Enabled bool
	// Interval is how often one repository is evaluated (one GraphQL query).
	Interval time.Duration
	// The five state thresholds.
	NoCIAfter           time.Duration
	CIRedAfter          time.Duration
	AwaitingReviewAfter time.Duration
	GreenNotMergedAfter time.Duration
	DraftStaleAfter     time.Duration
	// Repos, when set, limits the sweep to these repositories; SkipRepos
	// excludes repositories. Both take org-scope patterns: owner/repo,
	// owner/* or *.
	Repos     []string
	SkipRepos []string
	// CIRedSkipLabels names pull request labels that exempt a pull request
	// from ci_red, compared case-insensitively. A repository whose batch
	// train keeps a required check red on purpose until the batch runs it
	// (efm's ci:batch) lists that label here (#2855).
	CIRedSkipLabels []string
	// MergeTrainChecks names, per repository, the checks only a merge train
	// can turn green. A pull request that is red on nothing else is judged as
	// green and waits for the train (#3307).
	MergeTrainChecks []PRStalledTrainCheck
}

// PRStalledTrainCheck is one merge_train_checks entry, "owner/repo: check".
type PRStalledTrainCheck struct {
	Scope string
	Check string
}

// TrainChecks returns the names of repo's merge train checks.
func (p PRStalledPolicy) TrainChecks(repo string) []string {
	var names []string
	for _, entry := range p.MergeTrainChecks {
		if ScopeMatches([]string{entry.Scope}, repo) {
			names = append(names, entry.Check)
		}
	}
	return names
}

func DefaultPRStalledPolicy() PRStalledPolicy {
	return PRStalledPolicy{
		Interval:            30 * time.Minute,
		NoCIAfter:           30 * time.Minute,
		CIRedAfter:          6 * time.Hour,
		AwaitingReviewAfter: time.Hour,
		GreenNotMergedAfter: 2 * time.Hour,
		DraftStaleAfter:     12 * time.Hour,
	}
}

// Covers reports whether the sweep evaluates repo.
func (p PRStalledPolicy) Covers(repo string) bool {
	if len(p.Repos) > 0 && !ScopeMatches(p.Repos, repo) {
		return false
	}
	return !ScopeMatches(p.SkipRepos, repo)
}

// LoadPRStalledPolicy reads [pr_stalled]. A missing file or section is the
// default (disabled). Unknown keys and invalid values are refused, and so is a
// malformed [pr_stalled header, so a typo cannot silently change thresholds.
func LoadPRStalledPolicy(paths Paths) (PRStalledPolicy, error) {
	policy := DefaultPRStalledPolicy()
	content, err := readConfigFile(paths.ConfigFile)
	if errors.Is(err, os.ErrNotExist) {
		return policy, nil
	}
	if err != nil {
		return PRStalledPolicy{}, err
	}
	current := false
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(stripConfigComment(raw))
		if line == "" {
			continue
		}
		if section, ok := sectionHeader(line); ok {
			if section == "" && malformedHeaderTargets(line, "pr_stalled") {
				return PRStalledPolicy{}, fmt.Errorf("malformed section header %q", line)
			}
			current = section == "pr_stalled"
			continue
		}
		if !current {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return PRStalledPolicy{}, fmt.Errorf("parse [pr_stalled]: expected key = value, got %q", line)
		}
		key = strings.TrimSpace(key)
		if err := applyPRStalledField(&policy, key, strings.TrimSpace(value)); err != nil {
			return PRStalledPolicy{}, fmt.Errorf("parse [pr_stalled].%s: %w", key, err)
		}
	}
	return policy, nil
}

func applyPRStalledField(policy *PRStalledPolicy, key, value string) error {
	durations := map[string]*time.Duration{
		"interval":               &policy.Interval,
		"no_ci_after":            &policy.NoCIAfter,
		"ci_red_after":           &policy.CIRedAfter,
		"awaiting_review_after":  &policy.AwaitingReviewAfter,
		"green_not_merged_after": &policy.GreenNotMergedAfter,
		"draft_stale_after":      &policy.DraftStaleAfter,
	}
	if target, ok := durations[key]; ok {
		parsed, err := parseConfigDuration(value)
		if err != nil {
			return err
		}
		if parsed <= 0 {
			return fmt.Errorf("must be a positive duration")
		}
		if key == "interval" && parsed < time.Minute {
			return fmt.Errorf("must be at least 1m")
		}
		*target = parsed
		return nil
	}
	switch key {
	case "enabled":
		parsed, err := parseConfigBool(value)
		policy.Enabled = parsed
		return err
	case "ci_red_skip_labels":
		labels, err := parseConfigStringArray(value)
		if err != nil {
			return err
		}
		policy.CIRedSkipLabels = labels
		return nil
	case "merge_train_checks":
		entries, err := parseConfigStringArray(value)
		if err != nil {
			return err
		}
		checks := make([]PRStalledTrainCheck, 0, len(entries))
		for _, entry := range entries {
			scope, check, _ := strings.Cut(entry, ":")
			check = strings.TrimSpace(check)
			scope, err := normalizeOrgScope(scope)
			if err != nil || check == "" {
				return fmt.Errorf("invalid entry %q; use \"owner/repo: check name\"", entry)
			}
			checks = append(checks, PRStalledTrainCheck{Scope: scope, Check: check})
		}
		policy.MergeTrainChecks = checks
		return nil
	case "repos", "skip_repos":
		patterns, err := parseConfigStringArray(value)
		if err != nil {
			return err
		}
		for i, pattern := range patterns {
			normalized, err := normalizeOrgScope(pattern)
			if err != nil {
				return fmt.Errorf("%w; use owner/repo, owner/* or *", err)
			}
			patterns[i] = normalized
		}
		if key == "repos" {
			policy.Repos = patterns
		} else {
			policy.SkipRepos = patterns
		}
		return nil
	default:
		return fmt.Errorf("unknown key")
	}
}
