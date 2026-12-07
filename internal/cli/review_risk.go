package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/gitmoot/gitmoot/internal/config"
	gitutil "github.com/gitmoot/gitmoot/internal/git"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// loadReviewConfigFile reads the global and repository-scoped [review]
// settings from configFile, the exact config file of the store being served:
// storeConfigFile for a raw --home, rootConfigFile for a resolved
// <home>/.gitmoot root. It never guesses which of the two a home is (#2880):
// that guess preferred a config.toml directly under a raw --home, a file the
// store never reads, so one reader of the same repository's policy could
// disagree with another. Invalid blocking_severity fields retain unrelated
// valid settings because the parser replaces them with fail-closed P3. Any
// other parse or read error rejects the policy and restores P3 with native
// fanout and risk tiers off, and with the review round cap off: the cap relaxes
// blocking, so a policy that cannot be read must not enable it (#2799). An
// absent config file keeps the default cap.
func loadReviewConfigFile(configFile string) config.ReviewConfig {
	if configFile == "" {
		return config.ReviewConfig{Global: config.DefaultReviewPolicy()}
	}
	return reviewPolicyConfig(config.LoadReviewConfig(config.Paths{ConfigFile: configFile}))
}

// storeConfigFile is the config file of the store a raw --home opens: the
// one withStoreAndPaths initializes and opens the database beside.
func storeConfigFile(home string) string {
	paths, err := pathsFromFlag(home)
	if err != nil {
		return ""
	}
	return paths.ConfigFile
}

// rootConfigFile is the config file of an already-resolved <home>/.gitmoot
// root (config.Paths.Home). An empty root is the default home's.
func rootConfigFile(root string) string {
	if root == "" {
		return storeConfigFile("")
	}
	return filepath.Join(root, config.ConfigName)
}

// reviewPolicyConfig applies loadReviewConfigFile's error rule to one parse of the
// config file, so a caller that also needs the parse itself reads the file once.
func reviewPolicyConfig(policy config.ReviewConfig, err error) config.ReviewConfig {
	if err != nil && !config.ReviewConfigErrorsOnlyBlockingSeverity(err) {
		failClosed := config.DefaultReviewPolicy()
		failClosed.RoundCap = 0
		failClosed.StopRound = 0
		return config.ReviewConfig{Global: failClosed}
	}
	return policy
}

// applyReviewPolicy installs the repository-aware native-fanout,
// blocking-severity and findings-consumption resolvers onto the engine, from
// the exact configFile (see loadReviewConfigFile).
func applyReviewPolicy(engine *workflow.Engine, configFile string) {
	cfg := loadReviewConfigFile(configFile)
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
	// #2799: the review round cap and stop round, from the same cfg value and
	// one policy lookup.
	engine.ReviewRoundLimits = func(repo string) (int, int) {
		policy := cfg.For(repo)
		return policy.RoundCap, policy.StopRound
	}
	// #2977: the base-merge approval carry, a repository-scoped opt-in from the
	// same cfg value. Any config error loads the defaults, which never carry.
	engine.CarryApprovalAllowed = func(repo string) bool {
		return cfg.For(repo).CarryApprovalAcrossBaseMerge
	}
}

// wireReviewPostMergeIssues installs the engine seam that files one issue per
// review follow-up: a P2 from a post-merge review (#2265) or a finding the
// review round cap deferred (#2799). The filer ends each body with the
// canonical "finding-uid: <uid>" line, and a repeated call for the same uid
// returns the issue already filed: one, open or closed, whose LAST non-empty
// body line is that marker. Only the last line counts, so finding prose
// quoting a marker cannot match.
//
// The lookup tries, in order:
//  1. the issue number this process last filed or found for the uid
//     (followUpIssueMemo), re-read from GitHub (one core request) and accepted
//     only while its trailing line is still the marker. A memo hit therefore
//     never returns a deleted issue or stale labels; a 404/410 or a changed
//     body drops the entry and falls through;
//  2. issue search on the marker phrase (followUpIssueFinder; search has its
//     own rate limit, core is the scarce bucket). A hit is final. A complete
//     miss is confirmed against the newest page of issues (one core request):
//     an issue the search index has not caught up with was created within the
//     index lag, so it is among the newest. An error, an incomplete search or
//     a failed newest-page read falls back to
//  3. the full listing of every issue, the only lookup before #2841. On a
//     repository with ~3k issues it cost ~33 core requests per filing.
//
// The residual risk is a duplicate issue, never a lost filing, and only if
// more than a page of issues and pull requests were created inside the search
// index lag. No host clock is used. A label filter is not used because
// CreateIssue applies labels only best effort. A request with RequireLabels
// then has its labels confirmed on the issue, reused or created
// (ensureFollowUpIssueLabels).
func wireReviewPostMergeIssues(engine *workflow.Engine, gh github.Client) {
	if engine == nil || gh == nil {
		return
	}
	finder, _ := gh.(followUpIssueFinder)
	reader, _ := gh.(followUpIssueReader)
	engine.PostMergeFollowUpIssue = func(ctx context.Context, request workflow.FollowUpIssue) (string, error) {
		r, err := github.ParseRepository(request.Repo)
		if err != nil {
			return "", err
		}
		uid := strings.TrimSpace(request.UID)
		if uid == "" {
			return "", fmt.Errorf("follow-up issue %q has no finding uid", request.Title)
		}
		marker := followUpIssueMarker(uid)
		key := r.FullName() + "\x00" + uid
		issue, found, err := rereadFollowUpIssue(ctx, reader, r, key, marker)
		if err != nil {
			return "", err
		}
		if !found {
			if issue, found, err = findFollowUpIssue(ctx, gh, finder, r, marker); err != nil {
				return "", err
			}
		}
		if !found {
			body := strings.TrimRight(request.Body, "\n") + "\n\n" + marker + "\n"
			issue, err = gh.CreateIssue(ctx, github.CreateIssueInput{Repo: r, Title: request.Title, Body: body, Labels: request.Labels})
			if err != nil {
				return "", err
			}
		}
		if reader != nil && issue.Number > 0 {
			followUpIssueMemo.put(key, issue.Number)
		}
		if request.RequireLabels {
			if err := ensureFollowUpIssueLabels(ctx, gh, r, issue, request.Labels); err != nil {
				return "", err
			}
		}
		return issue.URL, nil
	}
}

// rereadFollowUpIssue resolves the memo entry for key with a fresh read of the
// issue. It reports not found, dropping the entry, when the issue is gone, is
// no longer this repository's issue of that number, or no longer ends with
// marker; any other read failure is returned.
func rereadFollowUpIssue(ctx context.Context, reader followUpIssueReader, repo github.Repository, key, marker string) (github.Issue, bool, error) {
	if reader == nil {
		return github.Issue{}, false, nil
	}
	number, ok := followUpIssueMemo.get(key)
	if !ok {
		return github.Issue{}, false, nil
	}
	issue, err := reader.GetIssue(ctx, repo, number)
	if err != nil {
		if !followUpIssueGone(err) {
			return github.Issue{}, false, fmt.Errorf("re-read follow-up issue %s#%d: %w", repo.FullName(), number, err)
		}
		followUpIssueMemo.forget(key)
		return github.Issue{}, false, nil
	}
	// GitHub answers a read of a transferred issue with the issue in its new
	// repository, under a new number. Only this repository's issue of the
	// remembered number is the one filed here; anything else is looked up
	// again, as the full listing (this repository's issues only) would.
	if issue.Number != number || !issueURLIn(issue.URL, repo, number) || lastNonEmptyLine(issue.Body) != marker {
		followUpIssueMemo.forget(key)
		return github.Issue{}, false, nil
	}
	return issue, true, nil
}

// issueURLIn reports whether url is repo's issue number, compared
// case-insensitively on the path (the host varies with the GitHub instance).
func issueURLIn(url string, repo github.Repository, number int64) bool {
	suffix := fmt.Sprintf("/%s/issues/%d", repo.FullName(), number)
	return strings.HasSuffix(strings.ToLower(strings.TrimRight(strings.TrimSpace(url), "/")), strings.ToLower(suffix))
}

// followUpIssueGone reports a read failure that proves the issue is no longer
// a readable issue: deleted (404), gone (410), or now a pull request.
func followUpIssueGone(err error) bool {
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "http 404") || strings.Contains(text, "http 410") || strings.Contains(text, "is a pull request")
}

// followUpIssueMemo remembers, for the life of the process, the issue number
// filed or found for each repo and finding uid. It is package-level because the
// daemon rebuilds its workflow engine, and so this filer's closure, on every
// tick. It keeps only the number: every hit is re-read before use.
var followUpIssueMemo = &followUpIssueMemory{entries: map[string]int64{}}

// followUpIssueMemoLimit bounds the memo. Clearing it when full only costs a
// search for a uid filed long ago; it never loses a filing.
const followUpIssueMemoLimit = 4096

type followUpIssueMemory struct {
	mu      sync.Mutex
	entries map[string]int64
}

func (m *followUpIssueMemory) get(key string) (int64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	number, ok := m.entries[key]
	return number, ok
}

func (m *followUpIssueMemory) put(key string, number int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.entries[key]; !ok && len(m.entries) >= followUpIssueMemoLimit {
		clear(m.entries)
	}
	m.entries[key] = number
}

func (m *followUpIssueMemory) forget(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, key)
}

// reset empties the memo; tests that reuse a uid across cases call it.
func (m *followUpIssueMemory) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.entries)
}

// followUpIssueFinder is the cheap lookup the follow-up filer prefers over a
// full listing; github.GhClient has it.
type followUpIssueFinder interface {
	SearchIssuesByBody(ctx context.Context, repo github.Repository, text string) ([]github.Issue, bool, error)
	ListNewestIssues(ctx context.Context, repo github.Repository, n int) ([]github.Issue, error)
}

// followUpIssueReader re-reads a remembered follow-up issue.
type followUpIssueReader interface {
	GetIssue(ctx context.Context, repo github.Repository, number int64) (github.Issue, error)
}

// followUpNewestIssues is the newest-page size that confirms a search miss.
const followUpNewestIssues = 100

// findFollowUpIssue returns the issue whose last non-empty body line is
// marker: by search confirmed against the newest issues when that works, else
// by listing every issue.
func findFollowUpIssue(ctx context.Context, gh github.Client, finder followUpIssueFinder, repo github.Repository, marker string) (github.Issue, bool, error) {
	if finder != nil {
		if found, complete, err := finder.SearchIssuesByBody(ctx, repo, marker); err == nil && complete {
			if issue, ok := followUpIssueWithMarker(found, marker); ok {
				return issue, true, nil
			}
			if newest, err := finder.ListNewestIssues(ctx, repo, followUpNewestIssues); err == nil {
				issue, ok := followUpIssueWithMarker(newest, marker)
				return issue, ok, nil
			}
		}
	}
	all, err := gh.ListIssues(ctx, repo, "all")
	if err != nil {
		return github.Issue{}, false, err
	}
	issue, ok := followUpIssueWithMarker(all, marker)
	return issue, ok, nil
}

func followUpIssueWithMarker(candidates []github.Issue, marker string) (github.Issue, bool) {
	for _, candidate := range candidates {
		if lastNonEmptyLine(candidate.Body) == marker {
			return candidate, true
		}
	}
	return github.Issue{}, false
}

// ensureFollowUpIssueLabels confirms a follow-up issue, reused or just created,
// carries every required label (#2821). Both paths can miss one: a reused issue
// is matched on its uid marker whatever its labels, and CreateIssue labels only
// best effort. A missing label is added once; an add that fails or still leaves
// one missing fails the filing, so a deferral that needs the label keeps
// blocking rather than taking a receipt for an unlabeled issue.
func ensureFollowUpIssueLabels(ctx context.Context, gh github.Client, repo github.Repository, issue github.Issue, required []string) error {
	missing := missingIssueLabels(issue.Labels, required)
	if len(missing) == 0 {
		return nil
	}
	labels, err := gh.AddIssueLabels(ctx, repo, issue.Number, missing)
	if err != nil {
		return fmt.Errorf("follow-up issue %s lacks label(s) %s and adding them failed: %w", issue.URL, strings.Join(missing, ", "), err)
	}
	if missing = missingIssueLabels(labels, required); len(missing) > 0 {
		return fmt.Errorf("follow-up issue %s still lacks label(s) %s after adding them", issue.URL, strings.Join(missing, ", "))
	}
	return nil
}

// missingIssueLabels is the required labels absent from have, compared as
// GitHub compares label names: trimmed and case-insensitively.
func missingIssueLabels(have, required []string) []string {
	var missing []string
	for _, label := range required {
		label = strings.TrimSpace(label)
		if label == "" || slices.ContainsFunc(missing, func(m string) bool { return strings.EqualFold(m, label) }) {
			continue
		}
		if !slices.ContainsFunc(have, func(h string) bool { return strings.EqualFold(strings.TrimSpace(h), label) }) {
			missing = append(missing, label)
		}
	}
	return missing
}

func followUpIssueMarker(uid string) string {
	return "finding-uid: " + uid
}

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
	if resolver := newReviewChangedFiles(gh, checkout, runner); resolver != nil {
		engine.ReviewChangedFiles = resolver
	}
}

// newReviewChangedFiles is the review-scope resolver wireReviewChangedFiles
// describes, or nil when there is neither a checkout nor a GitHub client. The
// merge gate holds the same resolver to prove a carried approval (#2977).
func newReviewChangedFiles(gh github.Client, checkout string, runner subprocess.Runner) func(ctx context.Context, repo string, number int, baseBranch string, previousHead string, currentHead string) (workflow.ReviewScopeDiff, error) {
	checkout = strings.TrimSpace(checkout)
	if gh == nil && checkout == "" {
		return nil
	}
	return func(ctx context.Context, repo string, number int, baseBranch string, previousHead string, currentHead string) (workflow.ReviewScopeDiff, error) {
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
