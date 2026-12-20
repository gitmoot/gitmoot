package github

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

type Client interface {
	Ping(ctx context.Context) error
	Preflight(ctx context.Context, repo Repository) error
	RepositoryExists(ctx context.Context, repo Repository) (bool, error)
	CreateRepository(ctx context.Context, repo Repository, private bool) error
	CloneRepository(ctx context.Context, repo Repository, dir string) error
	DeleteRepository(ctx context.Context, repo Repository) error
	ListUserRepositories(ctx context.Context, limit int) ([]RepoSummary, error)
	ListPullRequests(ctx context.Context, repo Repository, state string) ([]PullRequest, error)
	// ListRecentClosedPullRequests returns a bounded page of the most-recently-
	// updated closed PRs (#467) so the per-tick revert scan never re-paginates the
	// repo's entire closed-PR history.
	ListRecentClosedPullRequests(ctx context.Context, repo Repository) ([]PullRequest, error)
	ListIssues(ctx context.Context, repo Repository, state string) ([]Issue, error)
	GetPullRequest(ctx context.Context, repo Repository, number int64) (PullRequest, error)
	GetOpenPullRequestByHead(ctx context.Context, repo Repository, head string, base string) (PullRequest, bool, error)
	CreatePullRequest(ctx context.Context, input CreatePullRequestInput) (PullRequest, error)
	EnsurePullRequest(ctx context.Context, input CreatePullRequestInput) (PullRequest, error)
	CreateIssue(ctx context.Context, input CreateIssueInput) (Issue, error)
	// AddIssueLabels adds labels to an issue and returns the names of every
	// label the issue carries afterwards. Unlike CreateIssue's best-effort
	// labelling, a failed add is an error.
	AddIssueLabels(ctx context.Context, repo Repository, issueNumber int64, labels []string) ([]string, error)
	CloseIssue(ctx context.Context, repo Repository, issueNumber int64) (Issue, error)
	ListIssueComments(ctx context.Context, repo Repository, issueNumber int64) ([]IssueComment, error)
	// ListRepoIssueComments returns one bounded page of the repo's issue/PR
	// conversation comments updated at/after `since` (#566), collapsing the
	// per-issue comment fan-out into a single repo-wide call.
	ListRepoIssueComments(ctx context.Context, repo Repository, since time.Time) ([]IssueComment, error)
	PostIssueComment(ctx context.Context, repo Repository, issueNumber int64, body string) (IssueComment, error)
	GetUserPermission(ctx context.Context, repo Repository, username string) (UserPermission, error)
	MergePullRequest(ctx context.Context, input MergePullRequestInput) (MergeResult, error)
	BaseRequiresUpToDateHead(ctx context.Context, repo Repository, branch string) (required bool, known bool, err error)
	RequiredStatusCheckContexts(ctx context.Context, repo Repository, branch string) (contexts []string, known bool, err error)
	GetCombinedStatus(ctx context.Context, repo Repository, ref string) (CombinedStatus, error)
	ListCheckRunsForRef(ctx context.Context, repo Repository, ref string) ([]PullRequestCheck, error)
	CompareCommits(ctx context.Context, repo Repository, base string, head string) (CompareResult, error)
	ListPullRequestChecks(ctx context.Context, repo Repository, number int64) ([]PullRequestCheck, error)
	CreateCommitStatus(ctx context.Context, input CommitStatusInput) (CommitStatus, error)
	ListPullRequestFiles(ctx context.Context, repo Repository, number int64) ([]PullRequestFile, error)
	ListPullRequestCommits(ctx context.Context, repo Repository, number int64) ([]PullRequestCommit, error)
	ListCompareCommits(ctx context.Context, repo Repository, base string, head string) ([]PullRequestCommit, error)
	UpsertFile(ctx context.Context, input UpsertFileInput) (RepositoryFile, error)
}

type Repository struct {
	Owner string
	Name  string
}

func (r Repository) FullName() string {
	if r.Owner == "" || r.Name == "" {
		return ""
	}
	return r.Owner + "/" + r.Name
}

type PullRequest struct {
	Number int64  `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	URL    string `json:"html_url"`
	Merged bool   `json:"merged"`
	Draft  bool   `json:"draft"`
	// DraftUnknown distinguishes a forge response that omitted draft (or returned
	// null) from an explicit draft:false. The zero value preserves existing
	// programmatic PullRequest literals as confirmed non-draft observations.
	DraftUnknown bool `json:"-"`
	// MergedAt is the PR's merge timestamp (RFC3339), or "" if not merged. It is
	// additive (#467): the GitHub LIST endpoint (GET /pulls?state=closed) reports
	// merged PRs as state="closed" and OMITS the top-level `merged` boolean —
	// `merged` is computed only on the single-PR GET endpoint. `merged_at` is the
	// ONLY merged signal the list carries, so revert detection treats a non-empty
	// MergedAt as merged (revertPullMerged) rather than trusting list `merged`,
	// which is always false on the list. It defaults to "" so callers that ignore
	// it are byte-identical.
	MergedAt string `json:"merged_at"`
	// ClosedAt is when the PR was closed or merged (RFC3339), or "" while open.
	ClosedAt string `json:"closed_at"`
	// Body is the PR description. It is additive (#467): the daemon's revert
	// detection reads it for a GitHub Revert-button body (`Reverts owner/repo#NN`)
	// to map a revert back to the original PR. It defaults to "" so every existing
	// caller that ignores it is byte-identical.
	Body    string `json:"body"`
	HeadRef string
	// HeadRepoFullName identifies the repository that owns the PR head branch.
	// GitHub permits fork PRs whose HeadRef text matches a local branch, so callers
	// that mutate an existing branch must validate this separately from HeadRef.
	HeadRepoFullName string
	BaseRef          string
	BaseSHA          string
	HeadSHA          string
	MergeSHA         string
	Mergeable        *bool  `json:"mergeable"`
	MergeableState   string `json:"mergeable_state,omitempty"`
	// Labels carries the PR's GitHub labels (parsed from the list/get JSON, no
	// extra API call). It is additive (#650): existing callers that ignore it are
	// byte-identical; the opt-in risk classifier reads label names from it.
	Labels []PullRequestLabel `json:"labels,omitempty"`

	// BaseRepoDefaultBranch is the default branch of the repository the PR
	// targets (base.repo.default_branch), or "" when the payload omits it.
	BaseRepoDefaultBranch string
	// BaseRepoFullName is the repository's CURRENT owner/name
	// (base.repo.full_name). After a transfer or rename GitHub still serves
	// the old name on REST calls but not in issue search (#2569), so callers
	// that search use this name.
	BaseRepoFullName string
}

// PullRequestLabel is a single GitHub label on a PR (only the name is used).
type PullRequestLabel struct {
	Name string `json:"name"`
}

// LabelNames returns the PR's label names, dropping blanks. It is the input the
// risk classifier consumes.
func (p PullRequest) LabelNames() []string {
	names := make([]string, 0, len(p.Labels))
	for _, l := range p.Labels {
		if name := strings.TrimSpace(l.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func (p *PullRequest) UnmarshalJSON(data []byte) error {
	type wire struct {
		Number         int64           `json:"number"`
		Title          string          `json:"title"`
		State          string          `json:"state"`
		URL            string          `json:"html_url"`
		Merged         bool            `json:"merged"`
		Draft          json.RawMessage `json:"draft"`
		MergedAt       string          `json:"merged_at"`
		ClosedAt       string          `json:"closed_at"`
		Body           string          `json:"body"`
		Mergeable      *bool           `json:"mergeable"`
		MergeableState string          `json:"mergeable_state"`
		MergeSHA       string          `json:"merge_commit_sha"`
		Head           struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo *struct {
				FullName      string `json:"full_name"`
				DefaultBranch string `json:"default_branch"`
			} `json:"repo"`
		} `json:"base"`
		Labels []PullRequestLabel `json:"labels"`
	}
	var decoded wire
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	draft, draftUnknown, err := decodeOptionalBool(decoded.Draft)
	if err != nil {
		return fmt.Errorf("decode pull request draft: %w", err)
	}
	p.Number = decoded.Number
	p.Title = decoded.Title
	p.State = decoded.State
	p.URL = decoded.URL
	p.Merged = decoded.Merged
	p.Draft = draft
	p.DraftUnknown = draftUnknown
	p.MergedAt = decoded.MergedAt
	p.ClosedAt = decoded.ClosedAt
	p.Body = decoded.Body
	p.Mergeable = decoded.Mergeable
	p.MergeableState = strings.TrimSpace(decoded.MergeableState)
	p.HeadRef = decoded.Head.Ref
	p.HeadRepoFullName = ""
	if decoded.Head.Repo != nil {
		p.HeadRepoFullName = decoded.Head.Repo.FullName
	}
	p.HeadSHA = decoded.Head.SHA
	p.MergeSHA = decoded.MergeSHA
	p.BaseRef = decoded.Base.Ref
	p.BaseSHA = decoded.Base.SHA
	p.BaseRepoDefaultBranch = ""
	p.BaseRepoFullName = ""
	if decoded.Base.Repo != nil {
		p.BaseRepoDefaultBranch = decoded.Base.Repo.DefaultBranch
		p.BaseRepoFullName = decoded.Base.Repo.FullName
	}
	p.Labels = decoded.Labels
	return nil
}

func decodeOptionalBool(raw json.RawMessage) (value bool, unknown bool, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false, true, nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return false, true, nil
	}
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return false, false, err
	}
	return value, false, nil
}

type IssueComment struct {
	ID        int64  `json:"id"`
	Body      string `json:"body"`
	URL       string `json:"html_url"`
	Author    string
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	// IssueNumber is the issue/PR number this comment belongs to. The per-issue
	// endpoint omits it (the caller already knows the number), but the REPO-WIDE
	// endpoint (GET /repos/{owner}/{repo}/issues/comments, #566) returns comments
	// for every issue AND PR at once, carrying only an `issue_url`. It is parsed
	// from that `issue_url` so ListRepoIssueComments callers can group the flat
	// result back by issue/PR number. It is 0 when the source payload carried no
	// parseable issue_url (the per-issue endpoint), so existing callers that ignore
	// it are byte-identical.
	IssueNumber int64
}

type UserPermission struct {
	Permission string `json:"permission"`
	RoleName   string `json:"role_name"`
}

func (c *IssueComment) UnmarshalJSON(data []byte) error {
	type wire struct {
		ID        int64  `json:"id"`
		Body      string `json:"body"`
		URL       string `json:"html_url"`
		IssueURL  string `json:"issue_url"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	var decoded wire
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	c.ID = decoded.ID
	c.Body = decoded.Body
	c.URL = decoded.URL
	c.Author = decoded.User.Login
	c.CreatedAt = decoded.CreatedAt
	c.UpdatedAt = decoded.UpdatedAt
	c.IssueNumber = issueNumberFromURL(decoded.IssueURL)
	return nil
}

// issueNumberFromURL extracts the trailing issue/PR number from a GitHub
// `issue_url` (e.g. https://api.github.com/repos/owner/repo/issues/123 -> 123).
// It returns 0 for an empty or unparseable URL, which the repo-wide comment
// grouping treats as "unknown issue" and skips. Every comment (issue OR PR) on
// the /issues/comments endpoint carries this shape; PR review/diff comments live
// on a different endpoint and are not returned here.
func issueNumberFromURL(issueURL string) int64 {
	issueURL = strings.TrimRight(strings.TrimSpace(issueURL), "/")
	if issueURL == "" {
		return 0
	}
	idx := strings.LastIndex(issueURL, "/")
	if idx < 0 || idx == len(issueURL)-1 {
		return 0
	}
	number, err := strconv.ParseInt(issueURL[idx+1:], 10, 64)
	if err != nil || number <= 0 {
		return 0
	}
	return number
}

type Issue struct {
	Number    int64  `json:"number"`
	Title     string `json:"title"`
	State     string `json:"state"`
	URL       string `json:"html_url"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at,omitempty"`
	// Labels are the names of the labels the issue carries, decoded from the
	// response's label objects (UnmarshalJSON).
	Labels []string `json:"-"`
	// IsPullRequest is true when this row came back from the /issues listing as a
	// pull request. The GitHub issues endpoint returns issues AND PRs; PRs carry
	// a `pull_request` object. Callers that want plain issues filter these out so
	// the PR-watcher is not duplicated.
	IsPullRequest bool `json:"-"`
}

func (i *Issue) UnmarshalJSON(data []byte) error {
	type wire struct {
		Number      int64           `json:"number"`
		Title       string          `json:"title"`
		State       string          `json:"state"`
		URL         string          `json:"html_url"`
		Body        string          `json:"body"`
		CreatedAt   string          `json:"created_at"`
		Labels      []issueLabel    `json:"labels"`
		PullRequest json.RawMessage `json:"pull_request"`
	}
	var decoded wire
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	i.Number = decoded.Number
	i.Title = decoded.Title
	i.State = decoded.State
	i.URL = decoded.URL
	i.Body = decoded.Body
	i.CreatedAt = decoded.CreatedAt
	i.Labels = issueLabelNames(decoded.Labels)
	i.IsPullRequest = len(decoded.PullRequest) > 0 && string(decoded.PullRequest) != "null"
	return nil
}

// issueLabel is one label object in an issue response.
type issueLabel struct {
	Name string `json:"name"`
}

func issueLabelNames(labels []issueLabel) []string {
	var names []string
	for _, label := range labels {
		if name := strings.TrimSpace(label.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

type CreateIssueInput struct {
	Repo   Repository
	Title  string
	Body   string
	Labels []string
}

type CreatePullRequestInput struct {
	Repo  Repository
	Title string
	Body  string
	Head  string
	Base  string
	Draft bool
}

type MergePullRequestInput struct {
	Repo            Repository
	Number          int64
	Method          string
	Subject         string
	Body            string
	MatchHeadCommit string
	DeleteBranch    bool
}

type MergeResult struct {
	SHA     string `json:"sha"`
	Merged  bool   `json:"merged"`
	Message string `json:"message"`
}

type CombinedStatus struct {
	State    string         `json:"state"`
	Statuses []CommitStatus `json:"statuses"`
}

type CompareResult struct {
	Status     string `json:"status"`
	AheadBy    int    `json:"ahead_by"`
	BehindBy   int    `json:"behind_by"`
	BaseCommit struct {
		SHA string `json:"sha"`
	} `json:"base_commit"`
	// MergeBaseCommit is the merge base of a three-dot `base...head` compare:
	// Files are the change from it to head.
	MergeBaseCommit struct {
		SHA string `json:"sha"`
	} `json:"merge_base_commit"`
	Files []PullRequestFile `json:"files"`
	// Truncated reports that Files is demonstrably INCOMPLETE for this range:
	// the compare endpoint returned its 300-file maximum and CompareCommits
	// could not recover the remainder. It is computed by CompareCommits and
	// deliberately never decoded from a payload, so no API response can claim
	// a file list is complete when it is not.
	Truncated bool `json:"-"`
}

type MergeQueueRule struct {
	RulesetID int64
}

type CommitStatusInput struct {
	Repo        Repository
	SHA         string
	State       string
	Context     string
	Description string
	TargetURL   string
	// Unconditional posts without CreateCommitStatus's duplicate check, for a
	// caller that has just read the state it is replacing.
	Unconditional bool
}

type CommitStatus struct {
	ID          int64  `json:"id"`
	State       string `json:"state"`
	Context     string `json:"context"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
	URL         string `json:"url"`
}

type PullRequestCheck struct {
	Name        string `json:"name"`
	State       string `json:"state"`
	Bucket      string `json:"bucket"`
	Link        string `json:"link"`
	Workflow    string `json:"workflow"`
	CompletedAt string `json:"completedAt"`
}

type PullRequestFile struct {
	Filename string `json:"filename"`
	Status   string `json:"status"`
	SHA      string `json:"sha"`
	Patch    string `json:"patch"`
	// PreviousFilename is the old path of a renamed file; GitHub sets it only
	// when Status is "renamed".
	PreviousFilename string `json:"previous_filename,omitempty"`
}

type PullRequestCommit struct {
	SHA string `json:"sha"`
}

type UpsertFileInput struct {
	Repo    Repository
	Path    string
	Content []byte
	Message string
	Branch  string
}

type DeleteFileInput struct {
	Repo    Repository
	Path    string
	Message string
	Branch  string
}

type RepositoryFile struct {
	Path string
	URL  string
	SHA  string
}

type GhClient struct {
	Runner     subprocess.Runner
	Dir        string
	Sleep      func(context.Context, time.Duration) error
	MaxRetries int
	// Limiter is the process-wide GitHub-call scheduler (#683). When nil the client
	// uses the package-global DefaultLimiter() so every GhClient constructed via
	// NewClient shares one budget + one secondary-rate-limit backoff window. Tests
	// set it to an isolated limiter (fake clock) to exercise smoothing/backoff.
	Limiter        *RateLimiter
	runnerRequired bool

	mutateMu sync.Mutex
	statsMu  sync.Mutex
	stats    ConditionalRequestStats
}

func NewClient(dir string) *GhClient {
	return &GhClient{Dir: dir}
}

func NewClientWithRunner(dir string, runner subprocess.Runner) *GhClient {
	return &GhClient{Dir: dir, Runner: runner, runnerRequired: true}
}

// WithRunner returns an equivalent client bound to dir and runner. Runtime
// counters and mutexes are intentionally fresh; policy seams are preserved.
func (c *GhClient) WithRunner(dir string, runner subprocess.Runner) *GhClient {
	if c == nil {
		return NewClientWithRunner(dir, runner)
	}
	return &GhClient{
		Runner:         runner,
		Dir:            dir,
		Sleep:          c.Sleep,
		MaxRetries:     c.MaxRetries,
		Limiter:        c.Limiter,
		runnerRequired: true,
	}
}

func (c *GhClient) Ping(ctx context.Context) error {
	_, err := c.run(ctx, false, "repo", "view", "--json", "nameWithOwner")
	return err
}

func (c *GhClient) Preflight(ctx context.Context, repo Repository) error {
	if _, err := c.run(ctx, false, "--version"); err != nil {
		return fmt.Errorf("GitHub CLI preflight failed: `gh --version` failed; install GitHub CLI (`gh`) and ensure it is on PATH: %w", err)
	}
	if _, err := c.run(ctx, false, "auth", "status", "--hostname", "github.com"); err != nil {
		return fmt.Errorf("GitHub CLI preflight failed: `gh auth status --hostname github.com` failed; run `gh auth login --hostname github.com`: %w", err)
	}
	if strings.TrimSpace(repo.FullName()) != "" {
		if _, err := c.run(ctx, false, "repo", "view", repo.FullName(), "--json", "nameWithOwner"); err != nil {
			return fmt.Errorf("GitHub CLI preflight failed: cannot view expected repo %s; check repo access or run `gh auth login --hostname github.com`: %w", repo.FullName(), err)
		}
	}
	return nil
}

// RepoSummary is one repository in a recency-sorted listing.
type RepoSummary struct {
	FullName  string
	UpdatedAt string
}

// ListUserRepositories lists the authenticated user's repositories, most
// recently updated first, via `gh repo list`.
func (c *GhClient) ListUserRepositories(ctx context.Context, limit int) ([]RepoSummary, error) {
	if limit <= 0 {
		limit = 30
	}
	result, err := c.run(ctx, false, "repo", "list", "--json", "nameWithOwner,updatedAt", "--limit", strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		NameWithOwner string `json:"nameWithOwner"`
		UpdatedAt     string `json:"updatedAt"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &rows); err != nil {
		return nil, fmt.Errorf("parse gh repo list output: %w", err)
	}
	repos := make([]RepoSummary, 0, len(rows))
	for _, row := range rows {
		if strings.TrimSpace(row.NameWithOwner) == "" {
			continue
		}
		repos = append(repos, RepoSummary{FullName: row.NameWithOwner, UpdatedAt: row.UpdatedAt})
	}
	sort.SliceStable(repos, func(i, j int) bool { return repos[i].UpdatedAt > repos[j].UpdatedAt })
	return repos, nil
}

// RepositoryExists reports whether the repo is visible to the authenticated gh
// user. A 404, "not found", or the GraphQL "could not resolve to a repository"
// phrasing maps to (false, nil); any other error (auth, network, rate limit)
// propagates so callers never offer to create a repo on an ambiguous failure.
func (c *GhClient) RepositoryExists(ctx context.Context, repo Repository) (bool, error) {
	if strings.TrimSpace(repo.FullName()) == "" {
		return false, fmt.Errorf("repository owner/name is required")
	}
	result, err := c.run(ctx, false, "repo", "view", repo.FullName(), "--json", "nameWithOwner")
	if err != nil {
		if isNotFound(result) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// CreateRepository creates the repo via `gh repo create`. It rides the mutate
// lock like other write operations.
func (c *GhClient) CreateRepository(ctx context.Context, repo Repository, private bool) error {
	if strings.TrimSpace(repo.FullName()) == "" {
		return fmt.Errorf("repository owner/name is required")
	}
	visibility := "--public"
	if private {
		visibility = "--private"
	}
	// --add-readme gives the new repo an initial commit and a default branch, so
	// it is immediately clonable into a usable checkout (gitmoot only creates
	// repos for its own workflows, where an empty repo is never useful).
	_, err := c.run(ctx, true, "repo", "create", repo.FullName(), visibility, "--add-readme")
	return err
}

// CloneRepository clones repo into dir via `gh repo clone`. dir must not already
// exist (gh refuses to clone into a non-empty target).
func (c *GhClient) CloneRepository(ctx context.Context, repo Repository, dir string) error {
	if strings.TrimSpace(repo.FullName()) == "" {
		return fmt.Errorf("repository owner/name is required")
	}
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("clone destination is required")
	}
	_, err := c.run(ctx, false, "repo", "clone", repo.FullName(), dir)
	return err
}

// DeleteRepository deletes the repo via `gh repo delete`. GitHub requires the
// non-default delete_repo token scope; a scope failure is mapped to the exact
// remedy so callers can show it verbatim.
func (c *GhClient) DeleteRepository(ctx context.Context, repo Repository) error {
	if strings.TrimSpace(repo.FullName()) == "" {
		return fmt.Errorf("repository owner/name is required")
	}
	result, err := c.run(ctx, true, "repo", "delete", repo.FullName(), "--yes")
	if err != nil && isMissingDeleteRepoScope(result) {
		return fmt.Errorf("deleting %s requires the delete_repo token scope; run `gh auth refresh -h github.com -s delete_repo` and retry: %w", repo.FullName(), err)
	}
	return err
}

func isMissingDeleteRepoScope(result subprocess.Result) bool {
	text := strings.ToLower(result.Stdout + "\n" + result.Stderr)
	return strings.Contains(text, "delete_repo") ||
		(strings.Contains(text, "http 403") && strings.Contains(text, "scope"))
}

func (c *GhClient) ListPullRequests(ctx context.Context, repo Repository, state string) ([]PullRequest, error) {
	if state == "" {
		state = "open"
	}
	if !conditionalEnabled() {
		return apiPaginatedJSON[PullRequest](ctx, c, getFieldArgs(endpoint(repo, "pulls"), []string{"state=" + state})...)
	}
	return conditionalListJSON[PullRequest](ctx, c, repo, endpoint(repo, "pulls"), state)
}

// recentClosedPullRequestsPerPage caps the bounded closed-PR scan (#467) at one
// page of the most-recently-updated closed PRs. GitHub's pulls list allows up to
// 100 per page; 100 keeps the per-tick GitHub cost a single, fixed request even on
// a repo with thousands of closed PRs. A merged GitHub Revert-button PR is freshly
// updated when it lands, so sort=updated&direction=desc puts it at the top of this
// window — far more than enough to catch a revert between poll ticks.
const recentClosedPullRequestsPerPage = 100

// ListRecentClosedPullRequests returns ONE page of the most-recently-updated
// CLOSED PRs (sort=updated&direction=desc, no --paginate), bounding the per-tick
// cost of the revert scan (#467) to a single fixed GitHub request instead of
// walking the repo's entire closed-PR history every poll. It is the bounded
// counterpart to ListPullRequests(state="closed"); revert detection only needs
// recently-landed reverts, so a single recent page is sufficient.
func (c *GhClient) ListRecentClosedPullRequests(ctx context.Context, repo Repository) ([]PullRequest, error) {
	args := []string{
		"-X", "GET", endpoint(repo, "pulls"),
		"-f", "state=closed",
		"-f", "sort=updated",
		"-f", "direction=desc",
		"-f", "per_page=" + strconv.Itoa(recentClosedPullRequestsPerPage),
	}
	if !conditionalEnabled() {
		return apiPageJSON[PullRequest](ctx, c, args...)
	}
	values, _, err := conditionalPageJSON[PullRequest](ctx, c, repo, args...)
	return values, err
}

// ListIssues lists repository issues via GET /repos/{owner}/{repo}/issues. That
// endpoint returns issues AND pull requests; PRs carry a `pull_request` object,
// so the result is filtered down to plain issues here (IsPullRequest == true is
// dropped) to keep the issue-comment watcher from duplicating the PR-watcher.
func (c *GhClient) ListIssues(ctx context.Context, repo Repository, state string) ([]Issue, error) {
	return c.listIssues(ctx, repo, state, nil)
}

// ListOpenIssuesWithLabels returns open non-PR issues in repo carrying all
// specified labels.
func (c *GhClient) ListOpenIssuesWithLabels(ctx context.Context, repo Repository, labels []string) ([]Issue, error) {
	if strings.TrimSpace(repo.FullName()) == "" {
		return nil, fmt.Errorf("repository owner/name is required")
	}
	return c.listIssues(ctx, repo, "open", labels)
}

func (c *GhClient) listIssues(ctx context.Context, repo Repository, state string, labels []string) ([]Issue, error) {
	if state == "" {
		state = "open"
	}
	var fields []string
	cleaned := make([]string, 0, len(labels))
	for _, label := range labels {
		if trimmed := strings.TrimSpace(label); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) > 0 {
		fields = append(fields, "labels="+strings.Join(cleaned, ","))
	}
	var issues []Issue
	var err error
	if conditionalEnabled() {
		issues, err = conditionalListJSON[Issue](ctx, c, repo, endpoint(repo, "issues"), state, fields...)
	} else {
		issues, err = apiPaginatedJSON[Issue](ctx, c, getFieldArgs(endpoint(repo, "issues"), append([]string{"state=" + state}, fields...))...)
	}
	if err != nil {
		return nil, err
	}
	filtered := make([]Issue, 0, len(issues))
	for _, issue := range issues {
		if issue.IsPullRequest {
			continue
		}
		filtered = append(filtered, issue)
	}
	return filtered, nil
}

// GetIssue returns one canonical issue row. It is intentionally a concrete
// capability rather than part of Client: task disposal discovers it through a
// narrow optional interface, avoiding a repository-wide widening of test fakes.
func (c *GhClient) GetIssue(ctx context.Context, repo Repository, number int64) (Issue, error) {
	if number <= 0 {
		return Issue{}, fmt.Errorf("issue number must be positive")
	}
	var issue Issue
	if err := c.apiJSON(ctx, false, &issue, endpoint(repo, "issues", number)); err != nil {
		return Issue{}, err
	}
	if issue.IsPullRequest {
		return Issue{}, fmt.Errorf("%s#%d is a pull request, not an issue", repo.FullName(), number)
	}
	return issue, nil
}

func (c *GhClient) GetPullRequest(ctx context.Context, repo Repository, number int64) (PullRequest, error) {
	return c.getPullRequest(ctx, repo, number)
}

func (c *GhClient) CreatePullRequest(ctx context.Context, input CreatePullRequestInput) (PullRequest, error) {
	bodyArgs, cleanup, err := bodyFlagArgs(input.Body)
	if err != nil {
		return PullRequest{}, err
	}
	defer cleanup()
	args := []string{"pr", "create", "--repo", input.Repo.FullName(), "--title", input.Title}
	args = append(args, bodyArgs...)
	args = append(args, "--head", input.Head, "--base", input.Base)
	if input.Draft {
		args = append(args, "--draft")
	}
	result, err := c.run(ctx, true, args...)
	if err != nil {
		return PullRequest{}, err
	}
	ref, err := ParsePullRequestURL(firstLine(result.Stdout))
	if err != nil {
		return PullRequest{}, err
	}
	pr, err := c.getPullRequest(ctx, input.Repo, int64(ref.Number))
	if err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

// GetOpenPullRequestByHead returns the open PR whose head branch is `head` and
// whose base branch is `base`, if one exists, via `gh pr list`. Filtering by
// both head and base makes the match exact: GitHub guarantees a single open PR
// per (head, same-base) pair — that uniqueness is exactly the 422 "a pull
// request already exists" case. The boolean is false (with a nil error) when no
// open PR is found. `gh pr list --json` field names differ from the REST API
// (url/headRefOid/baseRefName), so the response is decoded through a dedicated
// wire shape and mapped onto PullRequest.
func (c *GhClient) GetOpenPullRequestByHead(ctx context.Context, repo Repository, head string, base string) (PullRequest, bool, error) {
	if strings.TrimSpace(repo.FullName()) == "" {
		return PullRequest{}, false, fmt.Errorf("repository owner/name is required")
	}
	if strings.TrimSpace(head) == "" {
		return PullRequest{}, false, fmt.Errorf("head branch is required")
	}
	if strings.TrimSpace(base) == "" {
		return PullRequest{}, false, fmt.Errorf("base branch is required")
	}
	result, err := c.run(ctx, false,
		"pr", "list",
		"--repo", repo.FullName(),
		"--head", head,
		"--base", base,
		"--state", "open",
		"--json", "number,url,headRefOid,baseRefName,state,isDraft",
	)
	if err != nil {
		return PullRequest{}, false, err
	}
	var wire []struct {
		Number      int64  `json:"number"`
		URL         string `json:"url"`
		HeadRefOid  string `json:"headRefOid"`
		BaseRefName string `json:"baseRefName"`
		State       string `json:"state"`
		IsDraft     bool   `json:"isDraft"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &wire); err != nil {
		return PullRequest{}, false, fmt.Errorf("decode gh pr list response: %w", err)
	}
	if len(wire) == 0 {
		return PullRequest{}, false, nil
	}
	w := wire[0]
	return PullRequest{
		Number:  w.Number,
		URL:     w.URL,
		State:   strings.ToLower(strings.TrimSpace(w.State)),
		Draft:   w.IsDraft,
		HeadRef: head,
		HeadSHA: w.HeadRefOid,
		BaseRef: w.BaseRefName,
	}, true, nil
}

// EnsurePullRequest returns the open PR for input.Head idempotently: it adopts
// an existing open head PR (query-first, no create), otherwise creates one, and
// if create races a concurrent open (a 422 "a pull request already exists") it
// re-queries by head and adopts the winner. This removes the TOCTOU window
// where two finalizers (or an out-of-band PR) turn a benign "already exists"
// into a hard error.
func (c *GhClient) EnsurePullRequest(ctx context.Context, input CreatePullRequestInput) (PullRequest, error) {
	if existing, ok, err := c.GetOpenPullRequestByHead(ctx, input.Repo, input.Head, input.Base); err != nil {
		return PullRequest{}, err
	} else if ok {
		return existing, nil
	}
	pr, err := c.CreatePullRequest(ctx, input)
	if err == nil {
		return pr, nil
	}
	if !isPullRequestAlreadyExists(err) {
		return PullRequest{}, err
	}
	// A concurrent create won the race; adopt the now-existing open PR.
	if existing, ok, qerr := c.GetOpenPullRequestByHead(ctx, input.Repo, input.Head, input.Base); qerr != nil {
		return PullRequest{}, qerr
	} else if ok {
		return existing, nil
	}
	return PullRequest{}, err
}

// isPullRequestAlreadyExists detects the gh/GitHub 422 raised when a PR already
// exists for the head branch. gh surfaces it in the error text, so match on the
// "already exists" phrasing (and the 422 status) robustly.
func isPullRequestAlreadyExists(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "already exists") ||
		(strings.Contains(text, "422") && strings.Contains(text, "pull request"))
}

// ListIssueComments reads one issue or PR conversation whole, in comment order,
// CommentPageSize per page: a thread shorter than that is one request, so no
// concurrent edit can shift a comment between pages of the read (#2791).
// When ETags are on, the first page is an ETag request, so an unchanged short
// thread costs a 304, which GitHub does not count against the REST quota
// (#3001). A thread once seen to fill a page is read batched, as before.
func (c *GhClient) ListIssueComments(ctx context.Context, repo Repository, issueNumber int64) ([]IssueComment, error) {
	path := endpoint(repo, "issues", issueNumber, "comments") + "?per_page=" + strconv.Itoa(CommentPageSize)
	if conditionalEnabled() {
		key := conditionalRequestKey(repo, []string{path})
		if loadListPages(key) <= 1 {
			first, _, err := conditionalPageJSON[IssueComment](ctx, c, repo, path)
			if err != nil {
				return nil, err
			}
			if len(first) < CommentPageSize {
				return dedupeComments(first), nil
			}
			evictConditionalEntry(key)
			storeListPages(key, 2)
		}
	}
	comments, err := apiPaginatedJSON[IssueComment](ctx, c, path)
	return dedupeComments(comments), err
}

// IssueEvent is one entry of an issue's or pull request's event log. Event
// names the kind, such as base_ref_changed for a pull request retargeted to
// another base branch.
type IssueEvent struct {
	Event     string `json:"event"`
	CreatedAt string `json:"created_at"`
}

// ListIssueEvents returns every event of issue or pull request issueNumber
// (GET /repos/{owner}/{repo}/issues/{number}/events), all pages.
func (c *GhClient) ListIssueEvents(ctx context.Context, repo Repository, issueNumber int64) ([]IssueEvent, error) {
	return apiPaginatedJSON[IssueEvent](ctx, c, endpoint(repo, "issues", issueNumber, "events")+"?per_page=100")
}

// ListRepoIssueComments returns a SINGLE bounded page of the repo's issue/PR
// conversation comments updated at or after `since` (#566), ordered oldest-first
// (sort=updated&direction=asc) so the poller always makes forward progress and can
// advance its `since` cursor to the newest comment it saw.
//
// It hits GET /repos/{owner}/{repo}/issues/comments — the REPO-WIDE endpoint that
// returns comments for EVERY issue AND pull request in one paginated call
// (excluding only PR review/diff comments, which the @mention command flow does
// not use). This collapses the daemon's former O(issues) per-issue comment
// fan-out into ONE gh call per repo per tick. Each returned comment carries its
// IssueNumber (parsed from `issue_url`) so callers can group the flat result back
// by issue/PR.
//
// BOUNDED COST: like ListRecentClosedPullRequests (#467) it fetches ONE page
// (apiPageJSON, no --paginate) with per_page=100. With direction=asc a backlog
// larger than one page is drained across successive ticks as the caller advances
// `since`, so steady-state polling is a single fixed request rather than
// re-paginating the repo's entire comment history. A zero `since` omits the
// filter (the caller seeds a bounded window on first poll, so this is only a
// safety fallback). A result of CommentPageSize comments may be truncated;
// callers that need completeness must treat it that way.
func (c *GhClient) ListRepoIssueComments(ctx context.Context, repo Repository, since time.Time) ([]IssueComment, error) {
	args := []string{
		"-X", "GET", endpoint(repo, "issues", "comments"),
		"-f", "sort=updated",
		"-f", "direction=asc",
		"-f", "per_page=" + strconv.Itoa(CommentPageSize),
	}
	if !since.IsZero() {
		args = append(args, "-f", "since="+since.UTC().Format(time.RFC3339))
	}
	var comments []IssueComment
	var err error
	if conditionalEnabled() {
		comments, _, err = conditionalPageJSON[IssueComment](ctx, c, repo, args...)
	} else {
		comments, err = apiPageJSON[IssueComment](ctx, c, args...)
	}
	return dedupeComments(comments), err
}

// CommentPageSize is the page size of both comment reads: the one page
// ListRepoIssueComments returns, and each page of ListIssueComments.
const CommentPageSize = 100

func (c *GhClient) PostIssueComment(ctx context.Context, repo Repository, issueNumber int64, body string) (IssueComment, error) {
	var comment IssueComment
	bodyArgs, cleanup, err := apiBodyFieldArgs(body)
	if err != nil {
		return IssueComment{}, err
	}
	defer cleanup()
	args := append([]string{endpoint(repo, "issues", issueNumber, "comments")}, bodyArgs...)
	err = c.apiJSON(ctx, true, &comment, args...)
	return comment, err
}

func (c *GhClient) SearchOpenIssues(ctx context.Context, repo Repository, text string) ([]Issue, error) {
	if strings.TrimSpace(repo.FullName()) == "" {
		return nil, fmt.Errorf("repository owner/name is required")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, fmt.Errorf("issue search text is required")
	}
	var response struct {
		Items []Issue `json:"items"`
	}
	query := fmt.Sprintf("repo:%s is:issue is:open in:body %q", repo.FullName(), text)
	err := c.apiJSON(ctx, false, &response, "-X", "GET", "search/issues", "-f", "q="+query)
	return response.Items, err
}

// SearchIssuesByTitle returns the repository's issues, open or closed, whose
// title is exactly title. Search matches title words, so the exact comparison
// is made here. The query names no label: CreateIssue applies labels best
// effort, so an issue whose labels never landed must still be found.
func (c *GhClient) SearchIssuesByTitle(ctx context.Context, repo Repository, title string) ([]Issue, error) {
	if strings.TrimSpace(repo.FullName()) == "" {
		return nil, fmt.Errorf("repository owner/name is required")
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, fmt.Errorf("issue title is required")
	}
	var response struct {
		Items []Issue `json:"items"`
	}
	query := fmt.Sprintf("repo:%s is:issue in:title %q", repo.FullName(), title)
	if err := c.apiJSON(ctx, false, &response, "-X", "GET", "search/issues", "-f", "q="+query); err != nil {
		return nil, err
	}
	var matches []Issue
	for _, issue := range response.Items {
		if !issue.IsPullRequest && strings.TrimSpace(issue.Title) == title {
			matches = append(matches, issue)
		}
	}
	return matches, nil
}

// SearchIssuesByBody returns the repository's issues, open or closed, whose
// body contains text as a phrase, from the first page of issue search (search
// rate limit, not core). Pull requests are dropped; callers match exactly.
// complete is false when GitHub flags the result incomplete (a timed-out
// search): a miss in it proves nothing.
func (c *GhClient) SearchIssuesByBody(ctx context.Context, repo Repository, text string) (issues []Issue, complete bool, err error) {
	if strings.TrimSpace(repo.FullName()) == "" {
		return nil, false, fmt.Errorf("repository owner/name is required")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, false, fmt.Errorf("search text is required")
	}
	var response struct {
		Incomplete bool    `json:"incomplete_results"`
		Items      []Issue `json:"items"`
	}
	query := fmt.Sprintf("repo:%s is:issue in:body %q", repo.FullName(), text)
	if err := c.apiJSON(ctx, false, &response, "-X", "GET", "search/issues", "-f", "q="+query, "-f", "per_page=100"); err != nil {
		return nil, false, err
	}
	for _, issue := range response.Items {
		if !issue.IsPullRequest {
			issues = append(issues, issue)
		}
	}
	return issues, !response.Incomplete, nil
}

// ListNewestIssues returns the repository's most recently created issues, open
// or closed, from one page of n issues and pull requests (pull requests are
// then dropped). It is one core request, conditional when ETags are on.
func (c *GhClient) ListNewestIssues(ctx context.Context, repo Repository, n int) ([]Issue, error) {
	if strings.TrimSpace(repo.FullName()) == "" {
		return nil, fmt.Errorf("repository owner/name is required")
	}
	args := []string{
		"-X", "GET", endpoint(repo, "issues"),
		"-f", "state=all",
		"-f", "sort=created",
		"-f", "direction=desc",
		"-f", "per_page=" + strconv.Itoa(n),
	}
	var page []Issue
	var err error
	if conditionalEnabled() {
		page, _, err = conditionalPageJSON[Issue](ctx, c, repo, args...)
	} else {
		page, err = apiPageJSON[Issue](ctx, c, args...)
	}
	if err != nil {
		return nil, err
	}
	issues := make([]Issue, 0, len(page))
	for _, issue := range page {
		if !issue.IsPullRequest {
			issues = append(issues, issue)
		}
	}
	return issues, nil
}

func (c *GhClient) CreateIssue(ctx context.Context, input CreateIssueInput) (Issue, error) {
	var issue Issue
	bodyArgs, cleanup, err := apiBodyFieldArgs(input.Body)
	if err != nil {
		return Issue{}, err
	}
	defer cleanup()
	args := []string{endpoint(input.Repo, "issues"), "-f", "title=" + input.Title}
	args = append(args, bodyArgs...)
	err = c.apiJSON(ctx, true, &issue, args...)
	if err != nil {
		return Issue{}, err
	}
	// Best effort: the issue exists either way. Labels is set only from a
	// successful add, so a caller that needs the labels can check them.
	if labels, err := c.AddIssueLabels(ctx, input.Repo, issue.Number, input.Labels); err == nil {
		issue.Labels = labels
	}
	return issue, nil
}

// knownLabels is the (repo, label) pairs GitHub has confirmed exist in this
// process: a create that succeeded or was refused as already_exists. Only those
// skip the create POST, which on an existing label is a 422 that just spends
// core quota. A create that failed any other way is not recorded, so the next
// call tries again, and a label the issue-labels POST did not attach is
// forgotten, so a label deleted since is created again. GhClient values are
// short-lived, so it is package level.
var knownLabels = struct {
	sync.Mutex
	seen map[string]struct{}
}{seen: map[string]struct{}{}}

func knownLabelKey(repo Repository, label string) string {
	return strings.ToLower(repo.FullName() + "\x00" + strings.TrimSpace(label))
}

func labelKnown(repo Repository, label string) bool {
	knownLabels.Lock()
	defer knownLabels.Unlock()
	_, ok := knownLabels.seen[knownLabelKey(repo, label)]
	return ok
}

func setLabelKnown(repo Repository, label string, known bool) {
	knownLabels.Lock()
	defer knownLabels.Unlock()
	if known {
		knownLabels.seen[knownLabelKey(repo, label)] = struct{}{}
	} else {
		delete(knownLabels.seen, knownLabelKey(repo, label))
	}
}

// resetKnownLabels clears the label cache (tests).
func resetKnownLabels() {
	knownLabels.Lock()
	knownLabels.seen = map[string]struct{}{}
	knownLabels.Unlock()
}

func (c *GhClient) AddIssueLabels(ctx context.Context, repo Repository, issueNumber int64, labels []string) ([]string, error) {
	labels = compactUniqueStrings(labels)
	if strings.TrimSpace(repo.FullName()) == "" {
		return nil, fmt.Errorf("repository owner/name is required")
	}
	if issueNumber <= 0 {
		return nil, fmt.Errorf("issue number is required")
	}
	if len(labels) == 0 {
		return nil, fmt.Errorf("no label to add to issue #%d", issueNumber)
	}
	// Creating the label first gives it gitmoot's color and description; a
	// label that already exists refuses the create, which is fine. A label
	// GitHub already confirmed in this process skips the create (knownLabels).
	var skipped []string
	for _, label := range labels {
		if labelKnown(repo, label) {
			skipped = append(skipped, label)
			continue
		}
		c.createIssueLabel(ctx, repo, label)
	}
	names, err := c.attachIssueLabels(ctx, repo, issueNumber, labels)
	if err != nil {
		return nil, err
	}
	// A skipped create rests on a confirmation that may be stale: a label
	// deleted since. When the attach did not carry such a label, create it now
	// and attach it again, so the issue that exposed the deletion is repaired
	// rather than only the next one.
	var retry []string
	for _, label := range skipped {
		if !labelNamed(names, label) {
			setLabelKnown(repo, label, false)
			c.createIssueLabel(ctx, repo, label)
			retry = append(retry, label)
		}
	}
	if len(retry) > 0 {
		if names, err = c.attachIssueLabels(ctx, repo, issueNumber, retry); err != nil {
			return nil, err
		}
	}
	for _, label := range labels {
		if !labelNamed(names, label) {
			setLabelKnown(repo, label, false)
		}
	}
	return names, nil
}

// createIssueLabel creates label with gitmoot's metadata and records it as
// known when GitHub confirms it exists: created, or refused as already_exists.
func (c *GhClient) createIssueLabel(ctx context.Context, repo Repository, label string) {
	color, description := issueLabelMetadata(label)
	args := []string{
		"api",
		endpoint(repo, "labels"),
		"-f", "name=" + label,
		"-f", "color=" + color,
	}
	if description != "" {
		args = append(args, "-f", "description="+description)
	}
	result, err := c.run(ctx, true, args...)
	if err == nil || strings.Contains(result.Stdout+"\n"+result.Stderr, "already_exists") {
		setLabelKnown(repo, label, true)
	}
}

// attachIssueLabels adds labels to the issue and returns every label it carries.
func (c *GhClient) attachIssueLabels(ctx context.Context, repo Repository, issueNumber int64, labels []string) ([]string, error) {
	args := []string{endpoint(repo, "issues", issueNumber, "labels")}
	for _, label := range labels {
		args = append(args, "-f", "labels[]="+label)
	}
	var current []issueLabel
	if err := c.apiJSON(ctx, true, &current, args...); err != nil {
		return nil, err
	}
	return issueLabelNames(current), nil
}

func labelNamed(names []string, label string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(label)) })
}

func issueLabelMetadata(label string) (string, string) {
	switch label {
	case "gitmoot-dashboard-report":
		return "5319e7", "Gitmoot-generated bug report"
	case "bug":
		return "d73a4a", "Something is not working"
	default:
		return "ededed", ""
	}
}

func compactUniqueStrings(values []string) []string {
	seen := map[string]bool{}
	var compacted []string
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		compacted = append(compacted, value)
	}
	return compacted
}

func (c *GhClient) CloseIssue(ctx context.Context, repo Repository, issueNumber int64) (Issue, error) {
	var issue Issue
	err := c.apiJSON(ctx, true, &issue, "-X", "PATCH", endpoint(repo, "issues", issueNumber), "-f", "state=closed")
	return issue, err
}

func (c *GhClient) GetUserPermission(ctx context.Context, repo Repository, username string) (UserPermission, error) {
	var permission UserPermission
	result, err := c.run(ctx, false, "api", endpoint(repo, "collaborators", username, "permission"))
	if err != nil {
		if isNotFound(result) {
			return UserPermission{Permission: "none"}, nil
		}
		return UserPermission{}, err
	}
	if err := json.Unmarshal([]byte(result.Stdout), &permission); err != nil {
		return UserPermission{}, fmt.Errorf("decode gh api response: %w", err)
	}
	return permission, nil
}

// BaseMergeQueueRule reports the active merge-queue rule for a base branch.
// known=false preserves the existing direct-merge path when the token cannot
// read repository rules; the merge call remains authoritative in that case.
func (c *GhClient) BaseMergeQueueRule(ctx context.Context, repo Repository, branch string) (rule MergeQueueRule, required bool, known bool, err error) {
	branch = strings.TrimSpace(branch)
	if strings.TrimSpace(repo.FullName()) == "" || branch == "" {
		return MergeQueueRule{}, false, false, nil
	}
	result, runErr := c.run(ctx, false, "api", endpoint(repo, "rules", "branches", url.PathEscape(branch)))
	if runErr != nil {
		return MergeQueueRule{}, false, false, nil
	}
	var rules []struct {
		Type      string `json:"type"`
		RulesetID int64  `json:"ruleset_id"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &rules); err != nil {
		return MergeQueueRule{}, false, false, fmt.Errorf("decode branch rules response: %w", err)
	}
	for _, candidate := range rules {
		if candidate.Type == "merge_queue" {
			return MergeQueueRule{RulesetID: candidate.RulesetID}, true, true, nil
		}
	}
	return MergeQueueRule{}, false, true, nil
}

func (c *GhClient) MergePullRequest(ctx context.Context, input MergePullRequestInput) (MergeResult, error) {
	method := input.Method
	if method == "" {
		method = "squash"
	}
	args := []string{"pr", "merge", strconv.FormatInt(input.Number, 10), "--repo", input.Repo.FullName()}
	switch method {
	case "merge":
		args = append(args, "--merge")
	case "rebase":
		args = append(args, "--rebase")
	case "squash":
		args = append(args, "--squash")
	default:
		return MergeResult{}, fmt.Errorf("unsupported merge method: %s", method)
	}
	if input.Subject != "" {
		args = append(args, "--subject", input.Subject)
	}
	if input.Body != "" {
		bodyArgs, cleanup, err := bodyFlagArgs(input.Body)
		if err != nil {
			return MergeResult{}, err
		}
		defer cleanup()
		args = append(args, bodyArgs...)
	}
	if input.MatchHeadCommit != "" {
		args = append(args, "--match-head-commit", input.MatchHeadCommit)
	}
	if input.DeleteBranch {
		args = append(args, "--delete-branch")
	}
	if _, err := c.run(ctx, true, args...); err != nil {
		return MergeResult{}, err
	}
	pr, err := c.getPullRequest(ctx, input.Repo, input.Number)
	if err != nil {
		return MergeResult{}, fmt.Errorf("fetch merged pull request: %w", err)
	}
	if !pr.Merged && strings.TrimSpace(pr.State) != "merged" {
		return MergeResult{Message: fmt.Sprintf("pull request merge is pending; current state is %q", pr.State)}, nil
	}
	return MergeResult{SHA: pr.MergeSHA, Merged: true}, nil
}

// BaseRequiresUpToDateHead reports whether branch protection on branch demands
// that a pull request head be up to date with the base before merging, and
// whether that could be DETERMINED at all.
//
// #1865: the merge gate used to request a branch update for every behind head
// at verdict-advancement time, which created a merge commit and superseded the
// head the verdict was bound to within seconds - buying a fresh paid review per
// occurrence. Skipping that update is only safe where GitHub does not require
// an up-to-date head, so the gate has to be able to ask.
//
// known=false means UNDETERMINED, not "not required": an unprotected branch
// returns 404, but so does a token without the permission to read protection.
// Callers must fail closed on known=false and keep requesting the update.
func (c *GhClient) BaseRequiresUpToDateHead(ctx context.Context, repo Repository, branch string) (required bool, known bool, err error) {
	branch = strings.TrimSpace(branch)
	if strings.TrimSpace(repo.FullName()) == "" || branch == "" {
		return false, false, nil
	}
	result, err := c.run(ctx, false, "api",
		fmt.Sprintf("repos/%s/branches/%s/protection", repo.FullName(), branch),
		"--jq", ".required_status_checks.strict // false")
	if err != nil {
		// 404 on an unprotected branch, or a permission failure. Both are
		// UNDETERMINED here; the distinction needs a scope probe this call has
		// no business making.
		return false, false, nil
	}
	switch strings.TrimSpace(result.Stdout) {
	case "true":
		return true, true, nil
	case "false":
		return false, true, nil
	default:
		return false, false, nil
	}
}

// RequiredStatusCheckContexts reports the status-check contexts that branch
// protection on branch requires before merging, and whether that set could be
// DETERMINED at all. It unions the classic protection's
// required_status_checks (both the legacy contexts[] and checks[].context)
// with every repository ruleset's required_status_checks rule that applies to
// the branch.
//
// #2605: the merge gate blocked on an on-demand check run whose conclusion was
// action_required although branch protection deliberately did not require it.
// Ignoring such a check is only safe where the required set is known, so the
// gate has to be able to ask.
//
// known=false means UNDETERMINED, not "nothing required": an unprotected
// branch returns 404, but so does a token without the permission to read
// protection, and a failed rulesets read could hide a required check. Callers
// must fail closed on known=false.
func (c *GhClient) RequiredStatusCheckContexts(ctx context.Context, repo Repository, branch string) (contexts []string, known bool, err error) {
	branch = strings.TrimSpace(branch)
	if strings.TrimSpace(repo.FullName()) == "" || branch == "" {
		return nil, false, nil
	}
	escaped := url.PathEscape(branch)
	classic, runErr := c.run(ctx, false, "api", endpoint(repo, "branches", escaped, "protection"))
	if runErr != nil {
		// 404 on an unprotected branch, or a permission failure: UNDETERMINED.
		return nil, false, nil
	}
	var protection struct {
		RequiredStatusChecks *struct {
			Contexts []string `json:"contexts"`
			Checks   []struct {
				Context string `json:"context"`
			} `json:"checks"`
		} `json:"required_status_checks"`
	}
	if json.Unmarshal([]byte(classic.Stdout), &protection) != nil {
		return nil, false, nil
	}
	if checks := protection.RequiredStatusChecks; checks != nil {
		contexts = append(contexts, checks.Contexts...)
		for _, check := range checks.Checks {
			contexts = append(contexts, check.Context)
		}
	}
	// Every page of the applicable rules is read (gh api --paginate); a
	// required_status_checks rule on a later page must not be missed, and any
	// failing page leaves the set UNDETERMINED (#2605 review).
	type branchRule struct {
		Type       string `json:"type"`
		Parameters struct {
			RequiredStatusChecks []struct {
				Context string `json:"context"`
			} `json:"required_status_checks"`
		} `json:"parameters"`
	}
	rules, rulesErr := apiPaginatedJSON[branchRule](ctx, c, endpoint(repo, "rules", "branches", escaped)+"?per_page=100")
	if rulesErr != nil {
		return nil, false, nil
	}
	for _, rule := range rules {
		if rule.Type != "required_status_checks" {
			continue
		}
		for _, check := range rule.Parameters.RequiredStatusChecks {
			contexts = append(contexts, check.Context)
		}
	}
	return compactUniqueStrings(contexts), true, nil
}

// GetCombinedStatus reads the combined commit status for a ref. per_page=100
// matches ListCheckRunsForRef below: GitHub returns at most 30 statuses by
// default, and a truncated page makes a real gitmoot/merge-gate verdict look
// ABSENT to callers, which now causes a marker WRITE over that verdict rather
// than a harmless no-op (#1714 round-8 review). A ref with more contexts than
// one page holds has every page read (#3048 review): a context past the first
// page is as real as one on it, and dropping a failing one reads as green.
func (c *GhClient) GetCombinedStatus(ctx context.Context, repo Repository, ref string) (CombinedStatus, error) {
	var page struct {
		CombinedStatus
		TotalCount int `json:"total_count"`
	}
	path := endpoint(repo, "commits", ref, "status") + "?per_page=100"
	if err := c.readJSON(ctx, repo, &page, path); err != nil {
		return CombinedStatus{}, err
	}
	if page.TotalCount <= len(page.Statuses) {
		return page.CombinedStatus, nil
	}
	statuses, err := c.paginatedStatuses(ctx, path)
	if err != nil {
		return CombinedStatus{}, err
	}
	page.Statuses = statuses
	return page.CombinedStatus, nil
}

// paginatedStatuses reads every page of a ref's combined status contexts in
// one batched call.
func (c *GhClient) paginatedStatuses(ctx context.Context, path string) ([]CommitStatus, error) {
	result, err := c.run(ctx, false, "api", "--paginate", "--jq", ".statuses[]", path)
	if err != nil {
		return nil, err
	}
	var statuses []CommitStatus
	scanner := bufio.NewScanner(strings.NewReader(result.Stdout))
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for line := 1; scanner.Scan(); line++ {
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" {
			continue
		}
		var status CommitStatus
		if err := json.Unmarshal([]byte(raw), &status); err != nil {
			return nil, fmt.Errorf("decode gh commit-status line %d: %w", line, err)
		}
		statuses = append(statuses, status)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan gh commit-status response: %w", err)
	}
	return statuses, nil
}

// ListCheckRunsForRef returns the check runs at ref, minus superseded CANCELLED duplicates (#2413).
//
// The check-runs endpoint returns every run at the commit. A workflow that ran twice for the same
// head, the earlier run cancelled by concurrency as superseded, leaves a cancelled run beside the
// newer one, and a consumer that blocks on any non-passing run then blocks on a result GitHub
// itself treats as replaced. The check-run payload carries no workflow identity, so (app id, name)
// cannot tell a superseded duplicate from a distinct same-named check (two workflows with a job
// "test"). The filter is therefore FAIL-CLOSED, never worse than returning every run:
//   - only a run whose conclusion is "cancelled" can be dropped;
//   - and only when another run with the same non-zero app id and the same name has a parsed
//     started_at strictly LATER than the cancelled run's own parsed started_at.
//
// A failed, timed-out or action-required run is never dropped, so a failing same-named check is
// never hidden. A run with a missing started_at (a queued rerun) is always kept and can supersede
// nothing. App-less runs (app id 0) are never deduplicated.
func (c *GhClient) ListCheckRunsForRef(ctx context.Context, repo Repository, ref string) ([]PullRequestCheck, error) {
	path := endpoint(repo, "commits", ref, "check-runs") + "?per_page=100"
	runs, whole, err := c.conditionalCheckRuns(ctx, repo, path)
	if err != nil {
		return nil, err
	}
	if !whole {
		if runs, err = c.paginatedCheckRuns(ctx, path); err != nil {
			return nil, err
		}
	}
	type key struct {
		app  int64
		name string
	}
	latestStart := map[key]time.Time{}
	for _, run := range runs {
		if started, ok := parseCheckRunStart(run.StartedAt); ok && run.AppID != 0 {
			k := key{app: run.AppID, name: run.Name}
			if started.After(latestStart[k]) {
				latestStart[k] = started
			}
		}
	}
	checks := make([]PullRequestCheck, 0, len(runs))
	for _, run := range runs {
		if run.AppID != 0 && strings.EqualFold(strings.TrimSpace(run.Conclusion), "cancelled") {
			if started, ok := parseCheckRunStart(run.StartedAt); ok && latestStart[key{app: run.AppID, name: run.Name}].After(started) {
				continue // superseded by a later-started run of the same check
			}
		}
		state := strings.TrimSpace(run.Conclusion)
		if state == "" {
			state = strings.TrimSpace(run.Status)
		}
		checks = append(checks, PullRequestCheck{
			Name: run.Name, State: state, Link: run.HTMLURL, CompletedAt: run.CompletedAt,
		})
	}
	return checks, nil
}

func parseCheckRunStart(value string) (time.Time, bool) {
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(value))
	return parsed, err == nil
}

// checkRun is the part of a check run ListCheckRunsForRef reads.
type checkRun struct {
	AppID       int64  `json:"app_id"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	HTMLURL     string `json:"html_url"`
	StartedAt   string `json:"started_at"`
	CompletedAt string `json:"completed_at"`
}

// conditionalCheckRuns reads the first page of a commit's check runs as an
// ETag request, so an unchanged commit costs a 304, which GitHub does not count
// against the REST quota (#3001). whole is false when the page is not the whole
// list (more runs than one page, or ETags off); the caller then reads it
// batched, as before. A commit once seen to need more than one page skips the
// probe, so a long list costs no more than it did.
func (c *GhClient) conditionalCheckRuns(ctx context.Context, repo Repository, path string) (runs []checkRun, whole bool, err error) {
	if !conditionalEnabled() {
		return nil, false, nil
	}
	key := conditionalRequestKey(repo, []string{path})
	if loadListPages(key) > 1 {
		return nil, false, nil
	}
	result, key, err := c.conditionalRun(ctx, repo, path)
	if err != nil {
		return nil, false, err
	}
	var page struct {
		TotalCount *int `json:"total_count"`
		CheckRuns  []struct {
			App *struct {
				ID int64 `json:"id"`
			} `json:"app"`
			Name        string `json:"name"`
			Status      string `json:"status"`
			Conclusion  string `json:"conclusion"`
			HTMLURL     string `json:"html_url"`
			StartedAt   string `json:"started_at"`
			CompletedAt string `json:"completed_at"`
		} `json:"check_runs"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &page); err != nil {
		evictConditionalEntry(key)
		return nil, false, fmt.Errorf("decode gh check-runs response: %w", err)
	}
	// A response without total_count is not a check-runs page; reading it as
	// an empty one would report a commit with no CI.
	if page.TotalCount == nil {
		evictConditionalEntry(key)
		return nil, false, errors.New("decode gh check-runs response: no total_count")
	}
	if *page.TotalCount > len(page.CheckRuns) {
		evictConditionalEntry(key)
		storeListPages(key, 2)
		return nil, false, nil
	}
	runs = make([]checkRun, 0, len(page.CheckRuns))
	for _, run := range page.CheckRuns {
		record := checkRun{Name: run.Name, Status: run.Status, Conclusion: run.Conclusion, HTMLURL: run.HTMLURL, StartedAt: run.StartedAt, CompletedAt: run.CompletedAt}
		if run.App != nil {
			record.AppID = run.App.ID
		}
		runs = append(runs, record)
	}
	return runs, true, nil
}

// paginatedCheckRuns reads every page of a commit's check runs in one batched
// call.
func (c *GhClient) paginatedCheckRuns(ctx context.Context, path string) ([]checkRun, error) {
	result, err := c.run(ctx, false,
		"api", "--paginate", "--jq",
		".check_runs[] | {app_id: .app.id, name, status, conclusion, html_url, started_at, completed_at}",
		path,
	)
	if err != nil {
		return nil, err
	}
	var runs []checkRun
	scanner := bufio.NewScanner(strings.NewReader(result.Stdout))
	for line := 1; scanner.Scan(); line++ {
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" {
			continue
		}
		var run checkRun
		if err := json.Unmarshal([]byte(raw), &run); err != nil {
			return nil, fmt.Errorf("decode gh check-run line %d: %w", line, err)
		}
		runs = append(runs, run)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan gh check-runs response: %w", err)
	}
	return runs, nil
}

// ActionsJobLog reads the plain-text log of one GitHub Actions job. It is a
// read-only call; callers bound how much of it they keep.
func (c *GhClient) ActionsJobLog(ctx context.Context, repo Repository, jobID int64) (string, error) {
	result, err := c.run(ctx, false, "api", endpoint(repo, "actions", "jobs", strconv.FormatInt(jobID, 10), "logs"))
	if err != nil {
		return "", err
	}
	return result.Stdout, nil
}

// WorkflowsExistAtRef reports whether the repository has a `.github/workflows`
// directory at the given ref (#596). The merge gate uses it as a cheap, one-read
// workflow-awareness signal: if the head tree demonstrably carries workflow
// files, a zero-external-CI observation means GitHub Actions has not created the
// run yet (or it is queued), so the gate must NOT conclude "no CI". A 404 (no
// such path) reports false; any other error is returned so the caller can fail
// safe toward the grace path rather than instant-stamping.
func (c *GhClient) WorkflowsExistAtRef(ctx context.Context, repo Repository, ref string) (bool, error) {
	args := []string{"api", "-X", "GET", endpoint(repo, "contents", ".github/workflows")}
	if r := strings.TrimSpace(ref); r != "" {
		args = append(args, "-f", "ref="+r)
	}
	result, err := c.run(ctx, false, args...)
	if err == nil {
		return true, nil
	}
	if isNotFound(result) {
		return false, nil
	}
	return false, err
}

// compareFilesCap is GitHub's hard ceiling on the compare endpoint's `files`
// array. Per the REST reference for "Compare two commits": "The list of changed
// files is only shown on the FIRST page of results, and it includes up to 300
// changed files FOR THE ENTIRE COMPARISON."
// (https://docs.github.com/en/rest/commits/commits#compare-two-commits)
//
// So `page`/`per_page` page the COMMITS array only; page 2 of a compare carries
// no `files` at all, and merging pages cannot recover a capped file list. There
// is no second hosted enumeration that can witness its own completeness either:
//
//   - The payload carries no total-file count (`status`, `ahead_by`, `behind_by`,
//     `total_commits`, `commits`, `files` and the URL fields are all of it), so
//     a list cannot be checked against a declared size.
//   - The `application/vnd.github.diff` media type is NOT capped at 300 — it
//     enumerated 1360 of 1360 files for a 909-commit gitmoot range (22.5 MB) —
//     but it truncates SILENTLY. Measured against api.github.com on 2026-08-31,
//     five identical requests for torvalds/linux v6.5...v6.6 returned HTTP 200
//     with a self-consistent Content-Length and 8451, 12792, 13158, 13279 and
//     13897 `diff --git` headers respectively. A truncated diff still names
//     every path the capped JSON page named, so cross-checking the two sources
//     reports "complete" on a body that is provably missing thousands of files.
//
// A capped page is therefore reported as Truncated, and completeness is
// established out of band from a local checkout (see wireReviewChangedFiles).
const compareFilesCap = 300

// CompareCommits reports the base...head comparison. `Files` carries at most
// compareFilesCap entries because GitHub caps the compare payload there, and
// Truncated says exactly that: no compare response proves its own file list is
// the whole range, so a capped page is flagged rather than presented as
// complete. Callers needing a complete list (review scoping) prove completeness
// from a local checkout and fail closed on the flag; callers reading only the
// object-level status (the merge gate's branch-freshness check) must not start
// erroring on large diffs, so the cap is never an error and never a second
// request.
func (c *GhClient) CompareCommits(ctx context.Context, repo Repository, base string, head string) (CompareResult, error) {
	var result CompareResult
	path := endpoint(repo, "compare", url.PathEscape(base+"..."+head))
	if err := c.readJSON(ctx, repo, &result, path); err != nil {
		return CompareResult{}, err
	}
	result.Truncated = len(result.Files) >= compareFilesCap
	return result, nil
}

// ListCompareCommits lists every commit of the three-dot range base...head:
// the commits a pull request with that base and head carries. GitHub's pull
// request commit list stops at 250 commits; the compare endpoint paginates the
// whole range, and the result is refused unless it holds exactly the range's
// total_commits entries, so a short read can never pass for a complete one.
func (c *GhClient) ListCompareCommits(ctx context.Context, repo Repository, base string, head string) ([]PullRequestCommit, error) {
	result, err := c.run(ctx, false,
		"api", "--paginate", "--jq", "{total: .total_commits, shas: [.commits[].sha]}",
		endpoint(repo, "compare", url.PathEscape(base+"..."+head))+"?per_page=100",
	)
	if err != nil {
		return nil, err
	}
	var commits []PullRequestCommit
	total := -1
	scanner := bufio.NewScanner(strings.NewReader(result.Stdout))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for line := 1; scanner.Scan(); line++ {
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" {
			continue
		}
		var page struct {
			Total *int     `json:"total"`
			SHAs  []string `json:"shas"`
		}
		if err := json.Unmarshal([]byte(raw), &page); err != nil {
			return nil, fmt.Errorf("decode gh compare page %d: %w", line, err)
		}
		if page.Total == nil || (total >= 0 && *page.Total != total) {
			return nil, fmt.Errorf("gh compare page %d reports no consistent total_commits", line)
		}
		total = *page.Total
		for _, sha := range page.SHAs {
			commits = append(commits, PullRequestCommit{SHA: sha})
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan gh compare response: %w", err)
	}
	if total < 0 || len(commits) != total {
		return nil, fmt.Errorf("compare %s...%s listed %d of %d commits", base, head, len(commits), total)
	}
	return commits, nil
}

func (c *GhClient) ListPullRequestChecks(ctx context.Context, repo Repository, number int64) ([]PullRequestCheck, error) {
	result, err := c.run(ctx, false,
		"pr", "checks", strconv.FormatInt(number, 10),
		"--repo", repo.FullName(),
		"--json", "name,state,bucket,link,workflow,completedAt",
	)
	if err != nil && isUnsupportedJSONFlag(result) {
		return c.listPullRequestChecksViaView(ctx, repo, number)
	}
	if err != nil && strings.TrimSpace(result.Stdout) == "" {
		if isNoChecks(result) {
			return nil, nil
		}
		return nil, err
	}
	var checks []PullRequestCheck
	if decodeErr := json.Unmarshal([]byte(result.Stdout), &checks); decodeErr != nil {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("decode gh pr checks response: %w", decodeErr)
	}
	return checks, nil
}

func (c *GhClient) listPullRequestChecksViaView(ctx context.Context, repo Repository, number int64) ([]PullRequestCheck, error) {
	result, err := c.run(ctx, false,
		"pr", "view", strconv.FormatInt(number, 10),
		"--repo", repo.FullName(),
		"--json", "statusCheckRollup",
	)
	if err != nil {
		return nil, err
	}
	var response struct {
		StatusCheckRollup []statusCheckRollupItem `json:"statusCheckRollup"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &response); err != nil {
		return nil, fmt.Errorf("decode gh pr view statusCheckRollup response: %w", err)
	}
	checks := make([]PullRequestCheck, 0, len(response.StatusCheckRollup))
	for _, item := range response.StatusCheckRollup {
		checks = append(checks, item.pullRequestCheck())
	}
	return checks, nil
}

type statusCheckRollupItem struct {
	Name         string `json:"name"`
	Context      string `json:"context"`
	State        string `json:"state"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	DetailsURL   string `json:"detailsUrl"`
	TargetURL    string `json:"targetUrl"`
	WorkflowName string `json:"workflowName"`
}

func (i statusCheckRollupItem) pullRequestCheck() PullRequestCheck {
	state := firstNonEmpty(i.State, i.Conclusion, i.Status)
	return PullRequestCheck{
		Name:     firstNonEmpty(i.Name, i.Context),
		State:    state,
		Bucket:   checkBucket(i),
		Link:     firstNonEmpty(i.DetailsURL, i.TargetURL),
		Workflow: i.WorkflowName,
	}
}

func checkBucket(item statusCheckRollupItem) string {
	state := strings.ToLower(strings.TrimSpace(item.State))
	if state != "" {
		switch state {
		case "success":
			return "pass"
		case "expected", "pending":
			return "pending"
		case "failure", "error":
			return "fail"
		}
	}
	status := strings.ToLower(strings.TrimSpace(item.Status))
	if status != "" && status != "completed" {
		return "pending"
	}
	switch strings.ToLower(strings.TrimSpace(item.Conclusion)) {
	case "success", "neutral":
		return "pass"
	case "skipped":
		return "skipping"
	case "failure", "cancelled", "timed_out", "action_required":
		return "fail"
	case "":
		if status == "completed" {
			return "pass"
		}
	}
	return ""
}

// CreateCommitStatus posts a commit status. When ETags are on it first reads
// the commit's combined status, an ETag request that costs a 304 when nothing
// changed, and posts nothing when the context already carries exactly this
// state, description and target URL (#3001): the daemon re-asserts the same
// status on every poll, and each post spent the shared REST quota. The read is
// of GitHub's current state, never a local memory, so a status another process
// changed meanwhile is still corrected. A failed read posts as before. An
// Unconditional input skips that read: its caller has just read the state.
func (c *GhClient) CreateCommitStatus(ctx context.Context, input CommitStatusInput) (CommitStatus, error) {
	if conditionalEnabled() && !input.Unconditional {
		if current, err := c.GetCombinedStatus(ctx, input.Repo, input.SHA); err == nil {
			for _, existing := range current.Statuses {
				if existing.Context != input.Context {
					continue
				}
				if existing.State == input.State && existing.Description == input.Description && existing.TargetURL == input.TargetURL {
					return existing, nil
				}
				break
			}
		}
	}
	var status CommitStatus
	args := []string{
		endpoint(input.Repo, "statuses", input.SHA),
		"-f", "state=" + input.State,
		"-f", "context=" + input.Context,
	}
	if input.Description != "" {
		args = append(args, "-f", "description="+input.Description)
	}
	if input.TargetURL != "" {
		args = append(args, "-f", "target_url="+input.TargetURL)
	}
	err := c.apiJSON(ctx, true, &status, args...)
	return status, err
}

func (c *GhClient) ListPullRequestFiles(ctx context.Context, repo Repository, number int64) ([]PullRequestFile, error) {
	return apiPaginatedJSON[PullRequestFile](ctx, c, endpoint(repo, "pulls", number, "files"))
}

func (c *GhClient) ListPullRequestCommits(ctx context.Context, repo Repository, number int64) ([]PullRequestCommit, error) {
	return apiPaginatedJSON[PullRequestCommit](ctx, c, endpoint(repo, "pulls", number, "commits"))
}

func (c *GhClient) UpsertFile(ctx context.Context, input UpsertFileInput) (RepositoryFile, error) {
	path := strings.Trim(strings.TrimSpace(input.Path), "/")
	if input.Repo.FullName() == "" {
		return RepositoryFile{}, errors.New("repository is required")
	}
	if path == "" {
		return RepositoryFile{}, errors.New("file path is required")
	}
	message := strings.TrimSpace(input.Message)
	if message == "" {
		message = "Update " + path
	}
	sha := ""
	var existing struct {
		SHA string `json:"sha"`
	}
	getArgs := []string{"api", "-X", "GET", endpoint(input.Repo, "contents", path)}
	if branch := strings.TrimSpace(input.Branch); branch != "" {
		getArgs = append(getArgs, "-f", "ref="+branch)
	}
	result, err := c.run(ctx, false, getArgs...)
	if err == nil {
		if decodeErr := json.Unmarshal([]byte(result.Stdout), &existing); decodeErr != nil {
			return RepositoryFile{}, fmt.Errorf("decode github contents response: %w", decodeErr)
		}
		sha = strings.TrimSpace(existing.SHA)
	} else if !isNotFound(result) {
		return RepositoryFile{}, err
	}
	args := []string{
		"-X", "PUT",
		endpoint(input.Repo, "contents", path),
		"-f", "message=" + message,
		"-f", "content=" + base64.StdEncoding.EncodeToString(input.Content),
	}
	if sha != "" {
		args = append(args, "-f", "sha="+sha)
	}
	if branch := strings.TrimSpace(input.Branch); branch != "" {
		args = append(args, "-f", "branch="+branch)
	}
	var response struct {
		Content struct {
			Path string `json:"path"`
			URL  string `json:"html_url"`
			SHA  string `json:"sha"`
		} `json:"content"`
	}
	if err := c.apiJSON(ctx, true, &response, args...); err != nil {
		return RepositoryFile{}, err
	}
	return RepositoryFile{
		Path: firstNonEmpty(response.Content.Path, path),
		URL:  response.Content.URL,
		SHA:  response.Content.SHA,
	}, nil
}

// DeleteFile removes a repository file through the GitHub contents API. A
// concurrently vanished path is an idempotent success.
func (c *GhClient) DeleteFile(ctx context.Context, input DeleteFileInput) (RepositoryFile, error) {
	path := strings.Trim(strings.TrimSpace(input.Path), "/")
	if input.Repo.FullName() == "" {
		return RepositoryFile{}, errors.New("repository is required")
	}
	if path == "" {
		return RepositoryFile{}, errors.New("file path is required")
	}
	message := strings.TrimSpace(input.Message)
	if message == "" {
		message = "Delete " + path
	}
	var existing struct {
		SHA string `json:"sha"`
	}
	getArgs := []string{"api", "-X", "GET", endpoint(input.Repo, "contents", path)}
	if branch := strings.TrimSpace(input.Branch); branch != "" {
		getArgs = append(getArgs, "-f", "ref="+branch)
	}
	result, err := c.run(ctx, false, getArgs...)
	if err != nil {
		if isNotFound(result) {
			return RepositoryFile{Path: path}, nil
		}
		return RepositoryFile{}, err
	}
	if err := json.Unmarshal([]byte(result.Stdout), &existing); err != nil {
		return RepositoryFile{}, fmt.Errorf("decode github contents response: %w", err)
	}
	sha := strings.TrimSpace(existing.SHA)
	if sha == "" {
		return RepositoryFile{}, errors.New("github contents response did not include a file sha")
	}
	args := []string{
		"api", "-X", "DELETE", endpoint(input.Repo, "contents", path),
		"-f", "message=" + message,
		"-f", "sha=" + sha,
	}
	if branch := strings.TrimSpace(input.Branch); branch != "" {
		args = append(args, "-f", "branch="+branch)
	}
	if _, err := c.run(ctx, true, args...); err != nil {
		return RepositoryFile{}, err
	}
	return RepositoryFile{Path: path, SHA: sha}, nil
}

// getPullRequest is one core read, conditional when ETags are on: the daemon
// re-reads the same pulls/N every tick, and a 304 replays the cached body
// without spending the shared REST quota (#2920).
func (c *GhClient) getPullRequest(ctx context.Context, repo Repository, number int64) (PullRequest, error) {
	var pr PullRequest
	if err := c.readJSON(ctx, repo, &pr, endpoint(repo, "pulls", number)); err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

// readJSON decodes one GET of path into output, as an ETag request when ETags
// are on: a 304 replays the cached body without spending the shared REST
// quota.
func (c *GhClient) readJSON(ctx context.Context, repo Repository, output any, path string) error {
	if !conditionalEnabled() {
		return c.apiJSON(ctx, false, output, path)
	}
	result, key, err := c.conditionalRun(ctx, repo, path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(result.Stdout), output); err != nil {
		evictConditionalEntry(key)
		return fmt.Errorf("decode gh api response: %w", err)
	}
	return nil
}

func (c *GhClient) apiJSON(ctx context.Context, mutate bool, output any, args ...string) error {
	result, err := c.run(ctx, mutate, append([]string{"api"}, args...)...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(result.Stdout), output); err != nil {
		return fmt.Errorf("decode gh api response: %w", err)
	}
	return nil
}

func apiPaginatedJSON[T any](ctx context.Context, c *GhClient, args ...string) ([]T, error) {
	result, err := c.run(ctx, false, append([]string{"api", "--paginate"}, args...)...)
	if err != nil {
		return nil, err
	}
	values, err := decodePaginatedJSON[T](result.Stdout)
	if err != nil {
		return nil, fmt.Errorf("decode paginated gh api response: %w", err)
	}
	return values, nil
}

// apiPageJSON fetches a SINGLE page (no --paginate), so the caller controls the
// page size and never walks the entire result set. It is the bounded counterpart
// to apiPaginatedJSON, used by ListRecentClosedPullRequests (#467) so the per-tick
// revert scan does not re-paginate a repo's entire closed-PR history.
func apiPageJSON[T any](ctx context.Context, c *GhClient, args ...string) ([]T, error) {
	result, err := c.run(ctx, false, append([]string{"api"}, args...)...)
	if err != nil {
		return nil, err
	}
	var values []T
	if err := json.Unmarshal([]byte(result.Stdout), &values); err != nil {
		return nil, fmt.Errorf("decode gh api response: %w", err)
	}
	return values, nil
}

func conditionalPageJSON[T any](ctx context.Context, c *GhClient, repo Repository, args ...string) ([]T, string, error) {
	result, key, err := c.conditionalRun(ctx, repo, args...)
	if err != nil {
		return nil, key, err
	}
	var values []T
	if err := json.Unmarshal([]byte(result.Stdout), &values); err != nil {
		evictConditionalEntry(key)
		return nil, key, fmt.Errorf("decode gh api response: %w", err)
	}
	return values, key, nil
}

// conditionalListPageSize is the page size of every conditional list read.
const conditionalListPageSize = 100

// maxConditionalListPages is the longest list read page by page. Every page is
// a separate gh call with its own limiter admission, so longer lists keep the
// batched --paginate read they had before #2952.
const maxConditionalListPages = 10

// maxPageWalkPacing bounds the limiter spacing a page-wise read may add over the
// batched read. With a larger min_interval the list is read batched.
const maxPageWalkPacing = 5 * time.Second

func getFieldArgs(path string, fields []string) []string {
	args := make([]string, 0, 3+2*len(fields))
	args = append(args, "-X", "GET", path)
	for _, field := range fields {
		args = append(args, "-f", field)
	}
	return args
}

// listPageArgs is the request for page (2 or later) of the list pageOne asks
// for.
func listPageArgs(pageOne []string, page int) []string {
	return append(pageOne[:len(pageOne):len(pageOne)], "-f", "page="+strconv.Itoa(page))
}

// pageWalkCallAllowance is the time budgeted for one page call (gh start-up
// plus the HTTP round trip) when deciding whether a page walk fits the
// caller's deadline.
const pageWalkCallAllowance = 2 * time.Second

// pageWalkFits reports whether reading pages-1 more pages one gh call at a time
// adds at most maxPageWalkPacing of limiter spacing and still fits the caller's
// deadline. During a secondary-limit backoff every list is read batched.
func (c *GhClient) pageWalkFits(ctx context.Context, pages int) bool {
	limiter := c.Limiter
	if limiter == nil {
		limiter = DefaultLimiter()
	}
	state := limiter.Snapshot()
	spacing := state.MinInterval * time.Duration(pages-1)
	if state.InBackoff || spacing > maxPageWalkPacing {
		return false
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	// The walk may end in the batched fallback, so the deadline must cover
	// both: pages-1 page calls, then one more admission whose --paginate
	// reads the list at whatever length it has grown to. The fallback is
	// budgeted for the longest list a walk serves (maxConditionalListPages
	// plus the terminal page); a list longer than that needs at least as long
	// in the batched read without a walk.
	walk := spacing + pageWalkCallAllowance*time.Duration(pages-1)
	fallback := state.MinInterval + pageWalkCallAllowance*time.Duration(maxConditionalListPages+1)
	return time.Until(deadline) >= walk+fallback
}

// conditionalListJSON reads a list endpoint whose first page is an ETag request.
// A short first page is the whole list, as before #2952.
//
// A full first page used to be followed by a batched --paginate read on every
// call, which GitHub bills page by page even when nothing changed. An open
// list instead remembers how many pages it took last time and, when that fits
// maxConditionalListPages, the limiter pacing and the caller's deadline
// (pageWalkFits), reads the other pages as ETag requests too (`-f page=N`), so
// an unchanged list costs only 304s, which GitHub does not count against the
// REST quota (#2952). The walk may follow the list one page further than last
// time; a list that grew more than that, a first read, or an oversized list is
// read batched, which costs what it did before. Pages past the current end are
// dropped from the cache.
//
// Closed and all-state lists (large and read rarely) keep the old behaviour
// exactly: a full first page is evicted and the list is read batched. state is
// passed once and decides both the request's state field and that policy.
func conditionalListJSON[T any](ctx context.Context, c *GhClient, repo Repository, path, state string, fields ...string) ([]T, error) {
	pageWise := state == "open"
	args := getFieldArgs(path, append([]string{"state=" + state}, fields...))
	pageOne := append(args[:len(args):len(args)], "-f", "per_page="+strconv.Itoa(conditionalListPageSize))
	first, firstKey, err := conditionalPageJSON[T](ctx, c, repo, pageOne...)
	if err != nil {
		return nil, err
	}
	if !pageWise {
		if len(first) < conditionalListPageSize {
			return first, nil
		}
		evictConditionalEntry(firstKey)
		return apiPaginatedJSON[T](ctx, c, args...)
	}
	known := loadListPages(firstKey)
	// settle records the list's page count and drops every cached page after
	// cachedThrough, including pages a failed earlier read left behind. Pages
	// past maxConditionalListPages are never cached.
	settle := func(cachedThrough, pages int) {
		for page := cachedThrough + 1; page <= maxConditionalListPages; page++ {
			evictConditionalEntry(conditionalRequestKey(repo, listPageArgs(pageOne, page)))
		}
		storeListPages(firstKey, pages)
	}
	if len(first) < conditionalListPageSize {
		if known != 1 {
			settle(1, 1)
		}
		return first, nil
	}
	// batch reads the whole list in one --paginate call. Pages up to
	// cachedThrough were just validated and stay cached unless the batch
	// shows the list now ends before them.
	batch := func(cachedThrough int) ([]T, error) {
		values, err := apiPaginatedJSON[T](ctx, c, args...)
		if err != nil {
			return nil, err
		}
		// The page count includes the empty page a walk reads to find the
		// end of a list that fills its last page; the pages that still hold
		// rows do not, and a cached page past them is obsolete (#2958).
		withRows := (len(values) + conditionalListPageSize - 1) / conditionalListPageSize
		settle(min(cachedThrough, withRows), len(values)/conditionalListPageSize+1)
		return values, nil
	}
	limit := min(known+1, maxConditionalListPages)
	if known < 2 || known > maxConditionalListPages || !c.pageWalkFits(ctx, limit) {
		return batch(1)
	}
	values := first
	for page := 2; page <= limit; page++ {
		items, _, err := conditionalPageJSON[T](ctx, c, repo, listPageArgs(pageOne, page)...)
		if err != nil {
			return nil, err
		}
		values = append(values, items...)
		if len(items) < conditionalListPageSize {
			settle(page, page)
			return values, nil
		}
	}
	return batch(limit)
}

func decodePaginatedJSON[T any](output string) ([]T, error) {
	decoder := json.NewDecoder(strings.NewReader(output))
	var values []T
	for {
		var page []T
		if err := decoder.Decode(&page); err != nil {
			if errors.Is(err, io.EOF) {
				return values, nil
			}
			return nil, err
		}
		values = append(values, page...)
	}
}

// ConditionalRequestStats returns this client's per-tick conditional-read
// accounting. A fresh GhClient is constructed for each daemon repository poll.
func (c *GhClient) ConditionalRequestStats() ConditionalRequestStats {
	if c == nil {
		return ConditionalRequestStats{}
	}
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	return c.stats
}

func (c *GhClient) noteConditionalRequest(miss bool) {
	c.statsMu.Lock()
	c.stats.Calls++
	if miss {
		c.stats.Misses++
	}
	c.statsMu.Unlock()
}

func (c *GhClient) noteNonConditionalGET() {
	c.statsMu.Lock()
	c.stats.Misses++
	c.statsMu.Unlock()
}

func (c *GhClient) noteConditionalMiss() {
	c.statsMu.Lock()
	c.stats.Misses++
	c.statsMu.Unlock()
}

// conditionalRun executes one ETag-capable REST read. It adds gh's include
// flag, replays a cached raw body on 304, and atomically replaces the cache on a
// valid 200. A missing/corrupt body after 304 is evicted and retried once without
// If-None-Match.
func (c *GhClient) conditionalRun(ctx context.Context, repo Repository, args ...string) (subprocess.Result, string, error) {
	key := conditionalRequestKey(repo, args)
	forceUnconditional := false
	for cacheAttempt := 0; cacheAttempt < 2; cacheAttempt++ {
		entry, cached := loadConditionalEntry(key)
		requestArgs := []string{"api", "-i"}
		if cached && !forceUnconditional {
			requestArgs = append(requestArgs, "-H", "If-None-Match: "+entry.etag)
		}
		requestArgs = append(requestArgs, args...)
		result, err := c.runRequest(ctx, false, true, requestArgs...)
		response := parseConditionalResponse([]byte(result.Stdout))
		if response.status == 304 {
			if cached && !forceUnconditional && len(entry.body) > 0 && json.Valid(entry.body) {
				result.Stdout = string(entry.body)
				return result, key, nil
			}
			c.noteConditionalMiss()
			evictConditionalEntry(key)
			if cacheAttempt == 0 {
				forceUnconditional = true
				continue
			}
			return result, key, fmt.Errorf("GitHub returned 304 without a usable cached response")
		}
		if err != nil {
			return result, key, err
		}
		if response.headers {
			result.Stdout = string(response.body)
		}
		if response.status == 200 {
			if response.etag != "" && json.Valid(response.body) {
				storeConditionalEntry(key, response.etag, response.body)
			} else {
				evictConditionalEntry(key)
			}
		} else if !response.headers {
			// `-i` should always supply headers. Preserve the body for decoding but
			// do not retain an older validator against an unparseable response.
			evictConditionalEntry(key)
		}
		return result, key, nil
	}
	return subprocess.Result{}, key, fmt.Errorf("conditional GitHub request retry exhausted")
}

func (c *GhClient) run(ctx context.Context, mutate bool, args ...string) (subprocess.Result, error) {
	return c.runRequest(ctx, mutate, false, args...)
}

func (c *GhClient) runRequest(ctx context.Context, mutate bool, conditional bool, args ...string) (subprocess.Result, error) {
	if mutate {
		c.mutateMu.Lock()
		defer c.mutateMu.Unlock()
	}
	args = argvWithoutNUL(args)

	runner := c.Runner
	if runner == nil {
		if c.runnerRequired {
			return subprocess.Result{}, errors.New("GitHub client requires an explicit subprocess runner")
		}
		runner = subprocess.ExecRunner{}
	}
	retries := c.MaxRetries
	if retries == 0 {
		retries = 2
	}
	limiter := c.Limiter
	if limiter == nil {
		limiter = DefaultLimiter()
	}
	var result subprocess.Result
	var err error
	sawSecondary := false
	for attempt := 0; attempt <= retries; attempt++ {
		// Acquire smooths bursts (concurrency cap + min-interval) and, critically,
		// waits out any active process-wide secondary-rate-limit backoff so a fresh
		// gh call does not fire into an abuse window that another call already tripped.
		if acqErr := limiter.Acquire(ctx); acqErr != nil {
			return result, acqErr
		}
		limiter.NoteCall()
		result, err = runner.Run(ctx, c.Dir, "gh", args...)
		limiter.Release()
		if conditional {
			status := parseConditionalResponse([]byte(result.Stdout)).status
			c.noteConditionalRequest(status != 304)
			// gh 2.45 exits non-zero for a valid 304. Handle it before any
			// transient/rate-limit classifier can turn an ETag hit into a failure.
			if status == 304 {
				limiter.NoteSuccess()
				err = nil
				break
			}
		} else if !mutate && isRESTGet(args) {
			c.noteNonConditionalGET()
		}
		if err == nil {
			limiter.NoteSuccess()
			break
		}
		// A recovered retry never pauses the whole process; only a call that
		// ULTIMATELY fails with a secondary limit engages the process-wide backoff,
		// so a transient hit that the retry below clears stays byte-identical.
		if isSecondaryRateLimit(result) {
			sawSecondary = true
		}
		// A 5xx carrying Retry-After is not a rate limit (#3246), but the
		// server asked for a retry, so the retry keeps its old signature.
		if !(isRateLimit(result) || carriesRetryAfter(result)) || attempt == retries {
			break
		}
		if sleepErr := c.sleep(ctx, time.Duration(attempt+1)*time.Second); sleepErr != nil {
			return result, sleepErr
		}
	}
	if err != nil && sawSecondary {
		// Pause further GitHub calls process-wide (respecting Retry-After, else
		// exponential fallback) rather than retry-storming the abuse detector.
		limiter.NoteSecondaryLimit(parseRetryAfter(result))
	}
	if err != nil {
		// Tag a network/GitHub-outage failure with the transparent TransientError
		// marker (#532 slice D) so a caller that propagates it to a TERMINAL job
		// failure can be classified as network_outage and short-backoff deferred.
		// Non-outage failures (and every failure's exact text) are untouched, and
		// best-effort callers that swallow the error are byte-identical.
		failure := commandError(result, err)
		if isServerError(result) {
			// #3246: say what a 5xx is, so nobody reads it as a quota problem.
			failure = fmt.Errorf("%w; GitHub server error, retry shortly", failure)
		}
		failure = classifyTransientError(result, failure)
		// #1994: A PRIMARY rate limit reaches the operator with its RESET, because
		// the reset decides whether waiting or re-dispatching is correct and the
		// bare message decides nothing. Scoped to the primary class deliberately:
		// a SECONDARY limit already engages the process-wide backoff above and
		// answers to Retry-After rather than to a window reset, so probing it
		// would add a request to an abuse window this code is trying to leave
		// alone.
		//
		// It WRAPS, so the original text and the TransientError marker both
		// survive, and it is best effort: a probe that cannot answer leaves the
		// failure exactly as it was.
		//
		// A probe whose headers show quota left proves the refusal was not
		// primary exhaustion (#3246: a 503 with 4930/5000 remaining was
		// reported as "exhausted"), so only an empty bucket earns the wrap.
		if isRateLimit(result) && !sawSecondary {
			if window, ok := c.rateLimitWindowForRequest(ctx, runner, args); ok && (!window.RemainingKnown || window.Remaining == 0) {
				return result, &RateLimitError{Window: window, Err: failure}
			}
		}
		if sawSecondary {
			// The limiter's process-wide pause is now active even when the final
			// attempt failed differently (a 502 after an abuse refusal), so the
			// caller must see a rate limit, not that last error alone (#2819).
			return result, &SecondaryRateLimitError{Err: failure}
		}
		return result, failure
	}
	return result, nil
}

// argvWithoutNUL drops NUL bytes from every gh argument (#2688). execve takes C
// strings, so one NUL anywhere in argv makes os/exec refuse the whole call with
// EINVAL: a permanent failure that no retry can clear. Bodies never reach this
// with a NUL — bodyNeedsFile moves them to a temp file, which carries the byte —
// so it only touches short free-text fields built from job text (titles, merge
// subjects, status descriptions, search queries), whose NUL has no meaning on
// GitHub. The common case returns args unchanged without copying.
func argvWithoutNUL(args []string) []string {
	for i, arg := range args {
		if strings.IndexByte(arg, 0) < 0 {
			continue
		}
		clean := append([]string(nil), args...)
		for j := i; j < len(clean); j++ {
			clean[j] = strings.ReplaceAll(clean[j], "\x00", "")
		}
		return clean
	}
	return args
}

func isRESTGet(args []string) bool {
	// `gh api graphql` is a POST, not a REST read.
	if len(args) == 0 || args[0] != "api" || (len(args) > 1 && args[1] == "graphql") {
		return false
	}
	for i := 1; i+1 < len(args); i++ {
		if args[i] == "-X" || args[i] == "--method" {
			return strings.EqualFold(args[i+1], "GET")
		}
	}
	return true
}

func (c *GhClient) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func commandError(result subprocess.Result, err error) error {
	detail := strings.TrimSpace(result.Stderr)
	if detail == "" {
		detail = strings.TrimSpace(result.Stdout)
	}
	if detail == "" {
		return err
	}
	return fmt.Errorf("%s: %w", detail, err)
}

// bodyFileThreshold is the byte size above which a GitHub body (issue/PR/comment)
// is handed to gh via a temp file instead of a single argv argument. The OS caps
// a single argv element (and the whole argv+env block) at roughly 128KB
// (MAX_ARG_STRLEN); passing a larger body inline makes fork/exec fail with
// "argument list too long" before gh ever runs (#734). 100KB leaves headroom for
// the surrounding flags while staying byte-identical to the old inline behavior
// for every ordinary body.
const bodyFileThreshold = 100 * 1024

// writeGhBodyTempFile writes body to a fresh temp file and returns its path plus
// a cleanup func that removes it. The caller MUST defer cleanup so the file is
// removed after the gh invocation (including all internal retries) completes.
func writeGhBodyTempFile(body string) (string, func(), error) {
	f, err := os.CreateTemp("", "gitmoot-gh-body-*.md")
	if err != nil {
		return "", func() {}, err
	}
	name := f.Name()
	cleanup := func() { _ = os.Remove(name) }
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		cleanup()
		return "", func() {}, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return name, cleanup, nil
}

// bodyNeedsFile reports whether body must reach gh through a temp file rather
// than argv: it is too large for one argv element (#734), or it holds a NUL
// byte, which no argv element can carry — execve takes C strings, so os/exec
// refuses the whole call with EINVAL before gh runs (#2688). The file carries
// any byte, so the body is delivered unaltered rather than stripped.
func bodyNeedsFile(body string) bool {
	return len(body) > bodyFileThreshold || strings.IndexByte(body, 0) >= 0
}

// bodyFlagArgs returns the gh arguments that supply body to a gh verb that
// accepts `--body`/`--body-file` (e.g. `gh pr create`, `gh pr merge`). An
// ordinary body is passed inline as `--body <body>` — byte-identical to the
// historical behavior — while one bodyNeedsFile rejects for argv is written to a
// temp file and passed as `--body-file <path>` (#734, #2688). The returned
// cleanup removes any temp file and must be deferred by the caller.
func bodyFlagArgs(body string) (args []string, cleanup func(), err error) {
	if !bodyNeedsFile(body) {
		return []string{"--body", body}, func() {}, nil
	}
	path, cleanup, err := writeGhBodyTempFile(body)
	if err != nil {
		return nil, func() {}, err
	}
	return []string{"--body-file", path}, cleanup, nil
}

// apiBodyFieldArgs returns the `gh api` field arguments that supply the "body"
// parameter. An ordinary body is passed inline as `-f body=<body>` —
// byte-identical to the historical behavior — while one bodyNeedsFile rejects
// for argv is written to a temp file and passed as `-F body=@<path>`, which
// tells `gh api` to read the field value from that file instead of taking it as
// a single argv argument (#734, #2688). gh's `-F/--field` `@file`
// magic reads the file content verbatim as the string value; the file-read path
// bypasses the true/false/number type coercion, so a body is never re-typed. The
// returned cleanup removes any temp file and must be deferred by the caller.
func apiBodyFieldArgs(body string) (args []string, cleanup func(), err error) {
	if !bodyNeedsFile(body) {
		return []string{"-f", "body=" + body}, func() {}, nil
	}
	path, cleanup, err := writeGhBodyTempFile(body)
	if err != nil {
		return nil, func() {}, err
	}
	return []string{"-F", "body=@" + path}, cleanup, nil
}

func isRateLimit(result subprocess.Result) bool {
	return isRateLimitText(result.Stdout + "\n" + result.Stderr)
}

// isRateLimitText reports a rate-limit signature. Retry-After alone counts only
// when the response is not a 5xx: GitHub sends it with a 503 too, and a server
// error is not a rate limit (#3246).
func isRateLimitText(text string) bool {
	text = strings.ToLower(text)
	return strings.Contains(text, "rate limit") || strings.Contains(text, "http 429") ||
		(strings.Contains(text, "retry-after") && !serverErrorPattern.MatchString(text))
}

// serverErrorPattern matches the HTTP 5xx status gh prints for a GitHub server
// error, as "(HTTP 503)" in an error or "HTTP/2.0 503" in -i output.
var serverErrorPattern = regexp.MustCompile(`(?i)\bhttp(?:/[\d.]+)? 5\d\d\b`)

func carriesRetryAfter(result subprocess.Result) bool {
	return strings.Contains(strings.ToLower(result.Stdout+"\n"+result.Stderr), "retry-after")
}

func isServerError(result subprocess.Result) bool {
	return serverErrorPattern.MatchString(result.Stdout + "\n" + result.Stderr)
}

func isNotFound(result subprocess.Result) bool {
	text := strings.ToLower(result.Stdout + "\n" + result.Stderr)
	// `gh repo view` reports a missing repo via the GraphQL resolver phrasing
	// rather than an HTTP 404 ("Could not resolve to a Repository with the
	// name 'owner/name'"). gh uses the same phrasing for repos that exist but
	// the token cannot see (private/org/EMU); treating those as "not found"
	// is safe because the follow-up `gh repo create` then fails loudly with
	// "name already exists" instead of leaving the caller dead-ended.
	return strings.Contains(text, "http 404") ||
		strings.Contains(text, "not found") ||
		strings.Contains(text, "could not resolve to a repository")
}

func isNoChecks(result subprocess.Result) bool {
	text := strings.ToLower(result.Stdout + "\n" + result.Stderr)
	return strings.Contains(text, "no checks reported")
}

func isUnsupportedJSONFlag(result subprocess.Result) bool {
	text := strings.ToLower(result.Stdout + "\n" + result.Stderr)
	return strings.Contains(text, "unknown flag: --json") || strings.Contains(text, "unknown shorthand flag") && strings.Contains(text, "json")
}

func endpoint(repo Repository, parts ...any) string {
	values := []string{"repos", repo.Owner, repo.Name}
	for _, part := range parts {
		values = append(values, fmt.Sprint(part))
	}
	return strings.Join(values, "/")
}

func dedupeComments(comments []IssueComment) []IssueComment {
	seen := make(map[int64]struct{}, len(comments))
	unique := make([]IssueComment, 0, len(comments))
	for _, comment := range comments {
		if _, ok := seen[comment.ID]; ok {
			continue
		}
		seen[comment.ID] = struct{}{}
		unique = append(unique, comment)
	}
	return unique
}

func firstLine(value string) string {
	for _, line := range strings.Split(value, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return line
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return ""
}

// ParseRepository parses an "owner/repo" argument into a Repository.
//
// It lives here rather than in internal/daemon because it CONSTRUCTS the Repository
// type this package owns, so callers need not import internal/daemon for this one
// symbol (#1760). internal/git was the other candidate and was rejected: it does
// not import internal/github, so putting a Repository constructor there would ADD
// an import edge.
func ParseRepository(value string) (Repository, error) {
	parts := strings.Split(strings.TrimSpace(value), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return Repository{}, fmt.Errorf("repo must be owner/repo")
	}
	return Repository{Owner: parts[0], Name: parts[1]}, nil
}
