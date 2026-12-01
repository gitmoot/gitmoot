package cli

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	gitutil "github.com/gitmoot/gitmoot/internal/git"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// loadReviewConfig reads the global and repository-scoped [review] settings for
// a `home` that may be either an already-resolved <home>/.gitmoot root or a raw
// --home. Invalid blocking_severity fields retain unrelated valid settings
// because the parser replaces them with fail-closed P3. Any other parse or read
// error rejects the policy and restores P3 with native fanout and risk tiers
// off, and with the review round cap off: the cap relaxes blocking, so a policy
// that cannot be read must not enable it (#2799). An absent config file keeps
// the default cap.
func loadReviewConfig(home string) config.ReviewConfig {
	cfg := resolveConfigFile(home)
	if cfg == "" {
		return config.ReviewConfig{Global: config.DefaultReviewPolicy()}
	}
	policy, err := config.LoadReviewConfig(config.Paths{ConfigFile: cfg})
	if err != nil && !config.ReviewConfigErrorsOnlyBlockingSeverity(err) {
		failClosed := config.DefaultReviewPolicy()
		failClosed.RoundCap = 0
		return config.ReviewConfig{Global: failClosed}
	}
	return policy
}

// applyReviewPolicy installs the repository-aware native-fanout,
// blocking-severity and findings-consumption resolvers onto the engine.
func applyReviewPolicy(engine *workflow.Engine, home string) {
	cfg := loadReviewConfig(home)
	engine.NativeReviewFanoutEnabled = func(repo string) bool {
		return cfg.For(repo).NativeFanoutEnabled
	}
	engine.ReviewBlockingSeverity = func(repo string) string {
		return cfg.For(repo).BlockingSeverity
	}
	// #1969: installed beside the severity resolver, from the SAME cfg value, so
	// a repository cannot end up with one review policy field resolved and
	// another not. Undeclared and consuming both resolve false.
	engine.FindingsAdvisory = func(repo string) bool {
		return cfg.For(repo).FindingsAreAdvisory()
	}
	// #2799: the review round cap, from the same cfg value.
	engine.ReviewRoundCap = func(repo string) int {
		return cfg.For(repo).RoundCap
	}
}

// wireReviewPostMergeIssues installs the engine seam that files one issue per
// review follow-up: a P2 from a post-merge review (#2265) or a finding the
// review round cap deferred (#2799). The caller passes the finding's uid, and
// the body ends with a "finding-uid: <uid>" line. A repeated call for the same
// uid returns the issue already filed: one whose LAST non-empty body line is
// that marker, among the repo's open issues and its issues closed within
// followUpIssueReplayWindow. Only the last line counts, so finding prose
// quoting a marker cannot match. Both reads use the issues endpoint, the one
// CreateIssue itself depends on, so a lookup works whenever filing could; the
// search API was rejected for lagging behind a just-filed issue and for its
// separate rate limit.
func wireReviewPostMergeIssues(engine *workflow.Engine, gh github.Client) {
	if engine == nil || gh == nil {
		return
	}
	engine.PostMergeFollowUpIssue = func(ctx context.Context, repo, uid, title, body string, labels []string) (string, error) {
		r, err := github.ParseRepository(repo)
		if err != nil {
			return "", err
		}
		if uid = strings.TrimSpace(uid); uid != "" {
			url, found, err := findFollowUpIssue(ctx, gh, r, uid)
			if err != nil {
				return "", err
			}
			if found {
				return url, nil
			}
		}
		issue, err := gh.CreateIssue(ctx, github.CreateIssueInput{Repo: r, Title: title, Body: body, Labels: labels})
		if err != nil {
			return "", err
		}
		return issue.URL, nil
	}
}

// findFollowUpIssue looks for the issue already filed for uid.
func findFollowUpIssue(ctx context.Context, gh github.Client, repo github.Repository, uid string) (string, bool, error) {
	marker := "finding-uid: " + uid
	matches := func(issues []github.Issue) (string, bool) {
		for _, issue := range issues {
			if lastNonEmptyLine(issue.Body) == marker {
				return issue.URL, true
			}
		}
		return "", false
	}
	open, err := gh.ListIssues(ctx, repo, "open")
	if err != nil {
		return "", false, err
	}
	if url, ok := matches(open); ok {
		return url, true, nil
	}
	closed, ok := gh.(interface {
		ListClosedIssuesUpdatedSince(context.Context, github.Repository, time.Time) ([]github.Issue, error)
	})
	if !ok {
		return "", false, nil
	}
	recent, err := closed.ListClosedIssuesUpdatedSince(ctx, repo, time.Now().Add(-followUpIssueReplayWindow))
	if err != nil {
		return "", false, err
	}
	url, found := matches(recent)
	return url, found, nil
}

// followUpIssueReplayWindow bounds how far back closed issues are read for a
// repeated filing. A uid is repeated only when its job replays: an advance
// retried after a crash or a daemon restart, which happens within hours of the
// first filing, so an issue filed for it and closed since was updated inside
// this window.
const followUpIssueReplayWindow = 14 * 24 * time.Hour

func lastNonEmptyLine(text string) string {
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

// wireReviewChangedFiles installs the engine seam that scopes an incremental
// review to the files whose own change moved in a follow-up round (#2682).
//
// Completeness is the whole difficulty: an INCOMPLETE list silently
// under-reviews, so the seam must only ever return a list it can prove whole.
// No hosted compare response can supply that proof (see
// github.compareFilesCap), so the primary instrument is the daemon's own
// checkout, where every diff is uncapped and unambiguous. The API remains the
// fallback for a daemon with no checkout or a range whose objects cannot be
// fetched, and there it fails CLOSED on a capped page: a conservative
// ReviewScopeUnavailableError costs one unscoped full review at the same head,
// which HandlePullRequestOpened already degrades to.
func wireReviewChangedFiles(engine *workflow.Engine, gh github.Client, checkout string, runner subprocess.Runner) {
	if engine == nil {
		return
	}
	checkout = strings.TrimSpace(checkout)
	if gh == nil && checkout == "" {
		return
	}
	engine.ReviewChangedFiles = func(ctx context.Context, repo string, number int, baseBranch string, previousHead string, currentHead string) (workflow.ReviewScopeDiff, error) {
		owner, name, ok := strings.Cut(strings.TrimSpace(repo), "/")
		if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
			return workflow.ReviewScopeDiff{}, fmt.Errorf("review scope: invalid repo %q", repo)
		}
		repository := github.Repository{Owner: owner, Name: name}
		subject := &reviewScopeSubject{baseBranch: strings.TrimSpace(baseBranch), gh: gh, repo: repository, number: number}
		prev, head := strings.TrimSpace(previousHead), strings.TrimSpace(currentHead)
		if checkout != "" {
			diff, err := localReviewScopeDiff(ctx, jobGitClient(checkout, runner), subject, prev, head)
			if err == nil {
				return diff, nil
			}
			var unavailable workflow.ReviewScopeUnavailableError
			if errors.As(err, &unavailable) {
				// The local objects PROVE the range is not a direct follow-up.
				// The API cannot overturn a proof, so do not spend a call on it.
				return workflow.ReviewScopeDiff{}, err
			}
			// The instrument could not RUN (cold checkout, refused fetch, git
			// failure). Fall through to the API, which fails closed on a capped
			// page rather than guessing at the remainder.
		}
		if gh == nil {
			return workflow.ReviewScopeDiff{}, workflow.ReviewScopeUnavailableError{
				Reason: "review scope has no local checkout and no GitHub client",
			}
		}
		return forgeReviewScopeDiff(ctx, gh, repository, subject, prev, head)
	}
}

func forgeReviewChangedFiles(ctx context.Context, gh github.Client, repo github.Repository, base, head string) ([]string, error) {
	compare, err := gh.CompareCommits(ctx, repo, base, head)
	if err != nil {
		return nil, err
	}
	switch strings.TrimSpace(compare.Status) {
	case "ahead", "identical":
	default:
		return nil, workflow.ReviewScopeUnavailableError{
			Reason: fmt.Sprintf("review scope compare is %q, not a direct follow-up", compare.Status),
		}
	}
	// A capped page is not a complete list and nothing in the response can
	// make it one, so a range at or past the cap is unscopable from the API
	// alone however large the returned array looks.
	if compare.Truncated {
		return nil, workflow.ReviewScopeUnavailableError{
			Reason: fmt.Sprintf(
				"review scope compare file list is capped at %d files and no local checkout could prove the range complete",
				len(compare.Files)),
		}
	}
	paths := make([]string, 0, len(compare.Files))
	for _, file := range compare.Files {
		paths = append(paths, file.Filename)
	}
	return sortedUniqueReviewPaths(paths), nil
}

// localReviewChangedFiles enumerates base...head from the daemon's own checkout.
//
// A ReviewScopeUnavailableError return is a PROOF that the range is unscopable
// (the reviewed head is not an ancestor of the current head, so the range is not
// a direct follow-up — the local equivalent of a "behind"/"diverged" compare).
// Any other error means the instrument could not run and the caller falls back.
func localReviewChangedFiles(ctx context.Context, git gitutil.Client, number int, base string, head string) ([]string, error) {
	if base == "" || head == "" {
		return nil, errors.New("review scope: local enumeration needs both heads")
	}
	if err := ensureReviewScopeCommits(ctx, git, number, base, head); err != nil {
		return nil, err
	}
	// `git merge-base --is-ancestor X X` succeeds, so this also accepts the
	// identical-heads range the compare endpoint reports as "identical".
	ancestor, err := git.IsAncestor(ctx, base, head)
	if err != nil {
		return nil, err
	}
	if !ancestor {
		return nil, workflow.ReviewScopeUnavailableError{
			Reason: fmt.Sprintf(
				"review scope %s...%s is not a direct follow-up: the reviewed head is not an ancestor of the current head",
				base, head),
		}
	}
	files, err := git.ChangedFiles(ctx, base, head)
	if err != nil {
		return nil, err
	}
	return sortedUniqueReviewPaths(files), nil
}

// ensureReviewScopeCommits makes both range endpoints present in the local
// object database, fetching the PR head ref once the way the review dispatch
// path already does when a cold checkout lacks the reviewed commit. A commit
// still missing afterwards is an error, never an empty enumeration.
func ensureReviewScopeCommits(ctx context.Context, git gitutil.Client, number int, refs ...string) error {
	missing, err := missingReviewScopeCommits(ctx, git, refs)
	if err != nil || len(missing) == 0 {
		return err
	}
	if number > 0 {
		if err := git.FetchPullRequest(ctx, "", number); err != nil {
			return fmt.Errorf("review scope: fetch pull/%d/head: %w", number, err)
		}
	} else if err := git.FetchRemote(ctx, ""); err != nil {
		return fmt.Errorf("review scope: fetch origin: %w", err)
	}
	if missing, err = missingReviewScopeCommits(ctx, git, refs); err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("review scope: commits missing from the local checkout: %s", strings.Join(missing, ", "))
	}
	return nil
}

func missingReviewScopeCommits(ctx context.Context, git gitutil.Client, refs []string) ([]string, error) {
	var missing []string
	for _, ref := range refs {
		present, err := git.CommitExists(ctx, ref)
		if err != nil {
			return nil, err
		}
		if !present {
			missing = append(missing, ref)
		}
	}
	return missing, nil
}

// sortedUniqueReviewPaths is the review scope's canonical shape: deduplicated,
// blank-free and sorted, so a scope is byte-comparable across rounds regardless
// of which instrument produced it.
func sortedUniqueReviewPaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if _, exists := seen[path]; exists {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}
