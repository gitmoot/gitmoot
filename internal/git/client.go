package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

type Client struct {
	runner subprocess.Runner
	dir    string
}

// NewClient binds every git command to an explicit subprocess runner. Job paths
// pass a backend-resolved runner; operator tooling that intentionally executes
// on the host uses NewHostClient.
func NewClient(dir string, runner subprocess.Runner) Client {
	return Client{runner: runner, dir: dir}
}

// NewHostClient explicitly selects host execution for non-job CLI and daemon
// administration paths.
func NewHostClient(dir string) Client {
	return NewClient(dir, subprocess.ExecRunner{})
}

// Dir returns the checkout directory bound to this client.
func (c Client) Dir() string { return c.dir }

// At returns a client bound to dir with the same runner.
func (c Client) At(dir string) Client { c.dir = dir; return c }

const maxGitErrorStderrRunes = 4096

type terminalWorktreeRemovalError struct {
	err error
}

func (e terminalWorktreeRemovalError) Error() string {
	return e.err.Error()
}

func (e terminalWorktreeRemovalError) Unwrap() error {
	return e.err
}

// TerminalWorktreeRemoval marks a stale worktree-admin/registered-root mismatch
// that cannot become healthy by retrying the same registered-root command.
func (e terminalWorktreeRemovalError) TerminalWorktreeRemoval() bool {
	return true
}

func (c Client) CreateBranch(ctx context.Context, branch string, base string) error {
	if err := validateBranch(branch); err != nil {
		return err
	}
	args := []string{"switch", "-c", branch}
	if strings.TrimSpace(base) != "" {
		args = append(args, base)
	}
	_, err := c.run(ctx, args...)
	return err
}

// CheckoutBranchAt attaches HEAD to branch at ref, replacing a copied local
// branch when necessary. It is intended for a fresh independent clone whose refs
// were copied from the registered checkout but whose writable fix branch must be
// reset to the just-fetched forge head.
func (c Client) CheckoutBranchAt(ctx context.Context, branch string, ref string) error {
	if err := validateBranch(branch); err != nil {
		return err
	}
	if err := validateRef(ref); err != nil {
		return err
	}
	_, err := c.run(ctx, "checkout", "-B", branch, ref)
	return err
}

func (c Client) AddWorktree(ctx context.Context, branch string, path string, base string) error {
	if err := validateBranch(branch); err != nil {
		return err
	}
	path, err := validateWorktreePath(path)
	if err != nil {
		return err
	}
	base = strings.TrimSpace(base)
	if err := validateRef(base); err != nil {
		return err
	}
	_, err = c.run(ctx, "worktree", "add", "-b", branch, path, base)
	return err
}

func (c Client) AddExistingBranchWorktree(ctx context.Context, branch string, path string) error {
	if err := validateBranch(branch); err != nil {
		return err
	}
	path, err := validateWorktreePath(path)
	if err != nil {
		return err
	}
	_, err = c.run(ctx, "worktree", "add", path, branch)
	return err
}

func (c Client) AddDetachedWorktree(ctx context.Context, path string, ref string) error {
	path, err := validateWorktreePath(path)
	if err != nil {
		return err
	}
	if err := validateRef(ref); err != nil {
		return err
	}
	_, err = c.run(ctx, "worktree", "add", "--detach", path, ref)
	return err
}

// CloneLocalNoCheckout makes an INDEPENDENT local clone of this repo (c.dir) into
// dest via `git clone --local --no-checkout`. Because the source is local, git
// HARDLINKS everything under objects/ (fast, space-cheap) and copies refs, but the
// clone gets its OWN git directory: its own object DB directory, refs, config, HEAD,
// and worktree registry. A command later run INSIDE the clone (`git config`,
// `git update-ref`, `git gc`, `git worktree prune`) therefore mutates only the
// clone's git state, never the source repo's — the containment property a detached
// `git worktree` off the source CANNOT provide (a worktree shares the source's
// object DB, refs, and config). --no-checkout leaves the working tree empty for a
// subsequent CheckoutDetach at a specific ref. Because objects are copied wholesale
// (not just reachable ones), any SHA present in the source's object DB stays
// checkoutable in the clone, so it preserves the availability of a raw
// `git worktree add --detach <sha>`.
func (c Client) CloneLocalNoCheckout(ctx context.Context, dest string) error {
	dest, err := validateWorktreePath(dest)
	if err != nil {
		return err
	}
	src := strings.TrimSpace(c.dir)
	if src == "" {
		return errors.New("clone source (client dir) is required")
	}
	_, err = c.run(ctx, "clone", "--local", "--no-checkout", src, dest)
	return err
}

// CheckoutDetach checks out ref as a detached HEAD (`git checkout --detach <ref>`).
// It accepts a raw SHA even when unreachable from any ref, so it pairs with
// CloneLocalNoCheckout to materialize an exact merged head in a fresh clone.
func (c Client) CheckoutDetach(ctx context.Context, ref string) error {
	if err := validateRef(ref); err != nil {
		return err
	}
	_, err := c.run(ctx, "checkout", "--detach", ref)
	return err
}

// RemoveRemote drops a configured remote (`git remote remove <name>`). It is used to
// sever a throwaway sandbox clone from its origin (the daemon checkout) so a verifier
// command can never `git fetch`/`git push` back against the live repo.
func (c Client) RemoveRemote(ctx context.Context, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("remote name is required")
	}
	if strings.HasPrefix(name, "-") {
		return fmt.Errorf("remote name %q must not start with '-'", name)
	}
	_, err := c.run(ctx, "remote", "remove", name)
	return err
}

func (c Client) SetRemoteURL(ctx context.Context, name string, url string) error {
	name = strings.TrimSpace(name)
	url = strings.TrimSpace(url)
	if name == "" {
		return errors.New("remote name is required")
	}
	if strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n") {
		return fmt.Errorf("remote name %q is invalid", name)
	}
	if url == "" {
		return errors.New("remote URL is required")
	}
	_, err := c.run(ctx, "remote", "set-url", name, url)
	return err
}

func (c Client) BranchExists(ctx context.Context, branch string) (bool, error) {
	if err := validateBranch(branch); err != nil {
		return false, err
	}
	_, err := c.run(ctx, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return false, nil
	}
	return true, nil
}

// PathExistsAtRev reports whether a repo-relative path exists in the tree at
// rev, via `git cat-file -e <rev>:<path>`.
//
// It exists for the #1822 findings ledger: a STATIC discharge cites a locator,
// and an answer whose cited path no longer exists at the head is not an answer
// any more. The structural check on that locator lives at the store boundary,
// which has no tree; this is the existence half.
//
// AN UNRESOLVABLE REV IS AN ERROR, NOT AN ABSENCE, AND THAT DISTINCTION IS THE
// WHOLE POINT OF THIS METHOD'S SHAPE (#1850 round 2 F2, P1). My first version
// swallowed EVERY non-zero exit as "absent". But cat-file also exits non-zero
// when the REV is unknown to this checkout, which is the normal state after a
// force-push, on a cold or stale checkout, and for a fork head. The ledger's
// consumer branches on error-versus-absent, so a swallowed rev failure landed on
// the ABSENT arm and re-armed every STATIC-answered finding as a spurious
// obligation - turning an instrument outage into a merge block, the exact
// inversion of the doctrine LedgerScope declares. Its own comment argued the
// swallow was safe because some other layer distinguished them; no such layer
// existed, which is the same false premise class as a comment naming a caller
// that does not exist.
//
// So the rev is resolved FIRST and separately. A failure there returns an error
// the caller can degrade on; only a resolvable rev reaches the path probe, where
// a non-zero exit really does mean the path is not in that tree.
func (c Client) PathExistsAtRev(ctx context.Context, rev string, path string) (bool, error) {
	rev, path = strings.TrimSpace(rev), strings.TrimSpace(path)
	if rev == "" || path == "" {
		return false, fmt.Errorf("path existence needs both a rev and a path, got rev=%q path=%q", rev, path)
	}
	if strings.HasPrefix(path, "-") || strings.HasPrefix(rev, "-") {
		return false, fmt.Errorf("refusing a rev or path that reads as a flag: rev=%q path=%q", rev, path)
	}
	if _, err := c.run(ctx, "rev-parse", "--verify", "--quiet", rev+"^{commit}"); err != nil {
		return false, fmt.Errorf("rev %s does not resolve in %s: %w", rev, c.dir, err)
	}
	if _, err := c.run(ctx, "cat-file", "-e", rev+":"+path); err != nil {
		return false, nil
	}
	return true, nil
}

// RemoteBranches returns the requested branches that exist on origin using one
// exact-ref ls-remote call. Callers batch a bounded candidate set so stale-task
// reconciliation never performs one subprocess/network round trip per task.
func (c Client) RemoteBranches(ctx context.Context, branches []string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	if len(branches) == 0 {
		return out, nil
	}
	args := []string{"ls-remote", "--heads", "origin"}
	requested := make(map[string]string, len(branches))
	for _, branch := range branches {
		branch = strings.TrimSpace(branch)
		if err := validateBranch(branch); err != nil {
			return nil, err
		}
		ref := "refs/heads/" + branch
		args = append(args, ref)
		requested[ref] = branch
	}
	result, err := c.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(result.Stdout, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if branch, ok := requested[fields[1]]; ok {
			out[branch] = struct{}{}
		}
	}
	return out, nil
}

func (c Client) RemoveWorktree(ctx context.Context, path string) error {
	return c.removeWorktree(ctx, path, false)
}

// RemoveWorktreeForce removes a worktree even when it has uncommitted or
// untracked changes. It is intended for throwaway worktrees (e.g. detached
// read-only delegation fan-out worktrees) whose contents are never integrated,
// so a runtime that left scratch files behind must not block disposal.
func (c Client) RemoveWorktreeForce(ctx context.Context, path string) error {
	return c.removeWorktree(ctx, path, true)
}

func (c Client) removeWorktree(ctx context.Context, path string, force bool) error {
	path, err := validateWorktreePath(path)
	if err != nil {
		return err
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, path)
	result, err := c.run(ctx, args...)
	if err == nil || !strings.Contains(strings.ToLower(result.Stderr), "is not a working tree") {
		return err
	}
	// A path that vanished between the caller's stat and this removal is a race,
	// not a registration failure: the next pass sees an absent path and reconciles
	// it. Classifying it terminal is sticky and permanently retires the candidate.
	if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
		return err
	}
	owner, ownerErr := worktreeOwnerCheckout(path)
	if ownerErr != nil {
		if errors.Is(ownerErr, os.ErrNotExist) {
			return err
		}
		return terminalWorktreeRemovalError{err: fmt.Errorf("%w: resolve owning checkout: %v", err, ownerErr)}
	}
	if filepath.Clean(owner) == filepath.Clean(c.dir) {
		return terminalWorktreeRemovalError{err: err}
	}
	fallbackResult, fallbackErr := NewClient(owner, c.runner).run(ctx, args...)
	if fallbackErr == nil {
		return nil
	}
	if terminalWorktreeRegistrationFailure(fallbackResult.Stderr) {
		return terminalWorktreeRemovalError{err: fmt.Errorf("%w: owning checkout %s also rejected removal: %v", err, owner, fallbackErr)}
	}
	return fallbackErr
}

func terminalWorktreeRegistrationFailure(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "is not a working tree") ||
		strings.Contains(lower, "not a git repository") ||
		strings.Contains(lower, "cannot change to")
}

// MoveWorktree moves a registered worktree to another path (git worktree move),
// updating its administrative entry. git renames the directory and refuses a
// destination on another file system, so it never copies.
func (c Client) MoveWorktree(ctx context.Context, from, to string) error {
	from, err := validateWorktreePath(from)
	if err != nil {
		return err
	}
	to, err = validateWorktreePath(to)
	if err != nil {
		return err
	}
	_, err = c.run(ctx, "worktree", "move", from, to)
	return err
}

// PruneWorktrees removes stale administrative entries left by interrupted or
// forcibly removed worktrees. It runs against the primary checkout's shared git
// directory and is idempotent.
func (c Client) PruneWorktrees(ctx context.Context) error {
	_, err := c.run(ctx, "worktree", "prune")
	return err
}

// DeleteBranch force-deletes a local branch (git branch -D). It is used to tear
// down a terminal implement delegation's gitmoot-delegation-* branch so it does
// not linger in the shared checkout and contaminate a later coordinator's
// planning. Force (-D) because the branch may be unmerged in the shared checkout.
func (c Client) DeleteBranch(ctx context.Context, branch string) error {
	if err := validateBranch(branch); err != nil {
		return err
	}
	_, err := c.run(ctx, "branch", "-D", branch)
	return err
}

// MergeBranches sequentially merges each branch into the worktree at dir (its
// current HEAD). It is used to integrate the per-delegation branches of parallel
// implement legs into one tree before a dependent verify/review step runs
// (issue #332). Sequential (not octopus) so a conflict pinpoints the offending
// branch; on conflict the in-progress merge is aborted and an error naming the
// branch is returned, so the caller can block rather than auto-resolve.
func (c Client) MergeBranches(ctx context.Context, dir string, branches []string, message string) error {
	dir, err := validateWorktreePath(dir)
	if err != nil {
		return err
	}
	if strings.TrimSpace(message) == "" {
		message = "Gitmoot integration merge"
	}
	git := NewClient(dir, c.runner)
	for _, branch := range branches {
		if err := validateBranch(branch); err != nil {
			return err
		}
		if _, err := git.run(ctx, "merge", "--no-edit", "-m", message, branch); err != nil {
			// Leave the worktree clean for disposal even on failure.
			_, _ = git.run(ctx, "merge", "--abort")
			return fmt.Errorf("merge branch %q: %w", branch, err)
		}
	}
	return nil
}

// CommitWorktree stages everything in the worktree at dir and commits it to that
// worktree's current branch, returning whether a commit was made. It lets an
// implement delegation leg persist its work to its own branch on success — even
// in a PR-less local orchestrate where the task/PR finalizer never runs — so a
// dependent integration step (#332) has committed branches to merge. A clean
// worktree (nothing to commit) returns (false, nil). Unlike CommitAll it targets
// an explicit dir and is a no-op (not an error) when there is nothing to commit.
func (c Client) CommitWorktree(ctx context.Context, dir string, message string) (bool, error) {
	dir, err := validateWorktreePath(dir)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(message) == "" {
		message = "Gitmoot delegation commit"
	}
	git := NewClient(dir, c.runner)
	if _, err := git.run(ctx, "add", "-A"); err != nil {
		return false, err
	}
	// `git diff --cached --quiet` exits 0 when nothing is staged.
	if _, err := git.run(ctx, "diff", "--cached", "--quiet"); err == nil {
		return false, nil
	}
	if _, err := git.run(ctx, "commit", "-m", message); err != nil {
		return false, err
	}
	return true, nil
}

func (c Client) CurrentBranch(ctx context.Context) (string, error) {
	result, err := c.run(ctx, "branch", "--show-current")
	if err != nil {
		return "", err
	}
	branch := strings.TrimSpace(result.Stdout)
	if branch == "" {
		return "", errors.New("current git branch is empty")
	}
	return branch, nil
}

func (c Client) PushBranch(ctx context.Context, remote string, branch string) error {
	if strings.TrimSpace(remote) == "" {
		remote = "origin"
	}
	if err := validateBranch(branch); err != nil {
		return err
	}
	_, err := c.run(ctx, "push", "-u", remote, branch)
	return err
}

func (c Client) FetchPullRequest(ctx context.Context, remote string, number int) error {
	if strings.TrimSpace(remote) == "" {
		remote = "origin"
	}
	if number <= 0 {
		return errors.New("pull request number must be positive")
	}
	_, err := c.run(ctx, "fetch", remote, fmt.Sprintf("pull/%d/head", number))
	return err
}

// FetchRemote refreshes every advertised ref from a named remote. Implement
// base resolution uses it before resolving origin/* so a queued job cannot be
// based on a stale remote-tracking ref.
func (c Client) FetchRemote(ctx context.Context, remote string) error {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		remote = "origin"
	}
	if strings.HasPrefix(remote, "-") || strings.ContainsAny(remote, " \t\r\n") {
		return fmt.Errorf("remote %q is invalid", remote)
	}
	_, err := c.run(ctx, "fetch", remote)
	return err
}

func (c Client) Root(ctx context.Context) (string, error) {
	result, err := c.run(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	root := strings.TrimSpace(result.Stdout)
	if root == "" {
		return "", errors.New("git root is empty")
	}
	return root, nil
}

// IsLinkedWorktree reports whether c.dir is a linked worktree rather than the
// primary checkout. Git 2.31 added --path-format=absolute; older versions fall
// back to resolving git-dir/common-dir relative to the client directory.
func (c Client) IsLinkedWorktree(ctx context.Context) (bool, error) {
	result, err := c.run(ctx, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if err != nil {
		result, err = c.run(ctx, "rev-parse", "--git-dir", "--git-common-dir")
		if err != nil {
			return false, err
		}
	}
	paths := strings.Split(strings.TrimSpace(result.Stdout), "\n")
	if len(paths) != 2 {
		return false, fmt.Errorf("git rev-parse returned %d paths, want 2", len(paths))
	}
	gitDir, err := c.absoluteGitPath(paths[0])
	if err != nil {
		return false, err
	}
	commonDir, err := c.absoluteGitPath(paths[1])
	if err != nil {
		return false, err
	}
	return gitDir != commonDir, nil
}

// CommonDir returns the absolute git common directory of c.dir: the directory
// whose refs and objects every linked worktree of the repository shares. Git
// before 2.31 lacks --path-format=absolute, so a relative answer is resolved
// against the client directory.
func (c Client) CommonDir(ctx context.Context) (string, error) {
	result, err := c.run(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		result, err = c.run(ctx, "rev-parse", "--git-common-dir")
		if err != nil {
			return "", err
		}
	}
	return c.absoluteGitPath(result.Stdout)
}

// WorktreeRegistered reports whether path is a worktree registered in this
// repository (git worktree list --porcelain), compared after cleaning.
func (c Client) WorktreeRegistered(ctx context.Context, path string) (bool, error) {
	path = filepath.Clean(strings.TrimSpace(path))
	result, err := c.run(ctx, "worktree", "list", "--porcelain")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(result.Stdout, "\n") {
		if strings.HasPrefix(line, "worktree ") && filepath.Clean(strings.TrimSpace(strings.TrimPrefix(line, "worktree "))) == path {
			return true, nil
		}
	}
	return false, nil
}

// PrimaryWorktree returns the first non-bare record from git's porcelain
// worktree list. Git writes the primary checkout first. A worktree-only repo
// with no non-bare record falls back to the current checkout.
func (c Client) PrimaryWorktree(ctx context.Context) (string, error) {
	result, err := c.run(ctx, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	for _, record := range strings.Split(strings.TrimSpace(result.Stdout), "\n\n") {
		var worktree string
		bare := false
		for _, line := range strings.Split(record, "\n") {
			switch {
			case strings.HasPrefix(line, "worktree "):
				worktree = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
			case strings.TrimSpace(line) == "bare":
				bare = true
			}
		}
		if worktree != "" && !bare {
			absolute, err := c.absoluteGitPath(worktree)
			if err != nil {
				return "", err
			}
			return absolute, nil
		}
	}
	return c.Root(ctx)
}

func (c Client) absoluteGitPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("git path is empty")
	}
	if !filepath.IsAbs(path) {
		base := strings.TrimSpace(c.dir)
		if base == "" {
			base = "."
		}
		path = filepath.Join(base, path)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(absolute), nil
}

func (c Client) OriginRemote(ctx context.Context) (string, error) {
	result, err := c.run(ctx, "remote", "get-url", "origin")
	if err != nil {
		return "", err
	}
	remote := strings.TrimSpace(result.Stdout)
	if remote == "" {
		return "", errors.New("origin remote is empty")
	}
	return remote, nil
}

// RemoteDefaultBranch returns the branch the ORIGIN REMOTE names as its own
// default, read from the `refs/remotes/origin/HEAD` symbolic ref that clone and
// `git remote set-head` maintain.
//
// It exists because the default branch was previously taken from CurrentBranch
// (#2145), which is the branch the local worktree happens to have checked out.
// That is never the repository's default branch except by coincidence: on this
// host `jerryfane/herdr` had recorded `fix/lan-address-portability` while GitHub
// reported `master`, and the recorded value is consumed as the BASE BRANCH for
// advancement and dispatch.
//
// An UNSET origin/HEAD is reported as an error rather than guessed. A guess here
// would be written into the base-branch field, and a wrong base is worse than an
// absent one: callers preserve the previously stored value when this yields
// nothing, whereas a fabricated "main" would silently overwrite a correct record
// on any repository that uses a different default.
//
// The symbolic ref is a LOCAL cache. Git does not update it when the upstream
// repository renames its default branch; operators must run
// `git remote set-head origin -a` in the registered checkout. Until then this
// method deliberately returns the stale cached name rather than guessing.
func (c Client) RemoteDefaultBranch(ctx context.Context) (string, error) {
	result, err := c.run(ctx, "symbolic-ref", "refs/remotes/origin/HEAD")
	if err != nil {
		return "", err
	}
	ref := strings.TrimSpace(result.Stdout)
	// Defensive, and UNREACHABLE via git: measured, `symbolic-ref
	// refs/remotes/origin/HEAD` exits 128 both when the repository has no origin
	// and after `git remote set-head origin --delete`, so the error return above
	// fires and this branch cannot be entered. It is kept for consistency with
	// OriginRemote and OriginRemoteConfigured, which carry the same check. A
	// mutant replacing it with a guessed default therefore survives by design.
	if ref == "" {
		return "", errors.New("origin default branch is empty")
	}
	const originRefPrefix = "refs/remotes/origin/"
	branch, ok := strings.CutPrefix(ref, originRefPrefix)
	if !ok {
		return "", fmt.Errorf("origin default branch ref %q is outside %s", ref, originRefPrefix)
	}
	if branch == "" {
		return "", errors.New("origin default branch is empty")
	}
	return branch, nil
}

// OriginRemoteConfigured returns the literal configured origin URL without Git's
// url.*.insteadOf rewrite. A disposable clone must preserve the forge-facing URL
// in its own config even when the source checkout rewrites transport locally,
// and a checkout's identity is that forge-facing URL.
//
// A remote may carry several url entries (directly or through includeIf), and
// Git fetches from the FIRST in configuration order. `git config --get` returns
// the LAST, so it would name a different repository than the one origin fetches.
// `--get-all` lists them in order, with includes expanded in place.
func (c Client) OriginRemoteConfigured(ctx context.Context) (string, error) {
	result, err := c.run(ctx, "config", "--get-all", "remote.origin.url")
	if err != nil {
		return "", err
	}
	first, _, _ := strings.Cut(strings.TrimLeft(result.Stdout, "\r\n"), "\n")
	remote := strings.TrimSpace(first)
	if remote == "" {
		return "", errors.New("origin remote is empty")
	}
	return remote, nil
}

func (c Client) WorktreeClean(ctx context.Context) (bool, error) {
	result, err := c.run(ctx, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(result.Stdout) == "", nil
}

func (c Client) WorktreeCleanAt(ctx context.Context, path string) (bool, error) {
	return c.worktreeStatusEmptyAt(ctx, path, false)
}

// WorktreePristineAt reports whether a destructive cleanup would preserve all
// tracked, untracked, and ignored content.
func (c Client) WorktreePristineAt(ctx context.Context, path string) (bool, error) {
	return c.worktreeStatusEmptyAt(ctx, path, true)
}

func (c Client) worktreeStatusEmptyAt(ctx context.Context, path string, includeIgnored bool) (bool, error) {
	path, err := validateWorktreePath(path)
	if err != nil {
		return false, err
	}
	args := []string{"status", "--porcelain"}
	if includeIgnored {
		args = append(args, "--ignored")
	}
	result, err := NewClient(path, c.runner).run(ctx, args...)
	if err == nil {
		return strings.TrimSpace(result.Stdout) == "", nil
	}
	gitDir, gitDirErr := worktreeGitDir(path)
	if gitDirErr == nil {
		if _, statErr := os.Stat(gitDir); os.IsNotExist(statErr) {
			return false, terminalWorktreeRemovalError{err: fmt.Errorf("%w: worktree admin directory %s is missing", err, gitDir)}
		}
	} else {
		gitMarker := filepath.Join(path, ".git")
		info, statErr := os.Stat(gitMarker)
		if os.IsNotExist(statErr) || (statErr == nil && !info.IsDir()) {
			return false, terminalWorktreeRemovalError{err: fmt.Errorf("%w: worktree has no valid .git pointer: %v", err, gitDirErr)}
		}
	}
	owner, ownerErr := worktreeOwnerCheckout(path)
	if ownerErr == nil && filepath.Clean(owner) != filepath.Clean(c.dir) {
		return false, terminalWorktreeRemovalError{err: fmt.Errorf("%w: worktree is registered to %s, not %s", err, owner, c.dir)}
	}
	return false, err
}

// cloneReclaimProofNamespace holds the refs fetched from the TRUSTED remote URL
// during a disposable-clone removal proof. It is deliberately separate from
// refs/remotes/origin/*: a disposable clone's own remote configuration is
// writable by whatever ran in it, so origin is not evidence of anything.
const cloneReclaimProofNamespace = "refs/remotes/gitmoot-reclaim-proof/"

// RemoteURL returns the URL of a remote in this client's checkout. The registered
// repository checkout is the trust anchor for disposable-clone removal proofs.
func (c Client) RemoteURL(ctx context.Context, remote string) (string, error) {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		remote = "origin"
	}
	if strings.HasPrefix(remote, "-") || strings.ContainsAny(remote, " \t\r\n") {
		return "", fmt.Errorf("remote %q is invalid", remote)
	}
	result, err := c.run(ctx, "remote", "get-url", remote)
	if err != nil {
		return "", err
	}
	url := strings.TrimSpace(result.Stdout)
	if url == "" {
		return "", fmt.Errorf("remote %q has no url", remote)
	}
	return url, nil
}

// RefreshCloneProofRefs mirrors every branch and tag of the trusted remote URL
// into the clone's proof namespace, pruning refs the remote no longer has. It
// takes a URL rather than a remote name so the proof never consults the
// disposable clone's own (mutable) remote configuration.
func (c Client) RefreshCloneProofRefs(ctx context.Context, path string, remoteURL string) error {
	path, err := validateWorktreePath(path)
	if err != nil {
		return err
	}
	remoteURL = strings.TrimSpace(remoteURL)
	switch {
	case remoteURL == "":
		return errors.New("trusted remote url is required")
	case strings.HasPrefix(remoteURL, "-"):
		return fmt.Errorf("trusted remote url %q must not start with '-'", remoteURL)
	case strings.ContainsAny(remoteURL, " \t\r\n"):
		return fmt.Errorf("trusted remote url %q must not contain whitespace", remoteURL)
	}
	_, err = NewClient(path, c.runner).run(ctx, "fetch", "--prune", "--no-write-fetch-head", remoteURL,
		"+refs/heads/*:"+cloneReclaimProofNamespace+"heads/*",
		"+refs/tags/*:"+cloneReclaimProofNamespace+"tags/*",
	)
	return err
}

// CloneOnlyCommit returns the first commit that some local ref or reflog in the
// clone reaches and no ref of the trusted remote contains, or "" when every
// local commit is published. Removing a clone deletes its whole object database,
// so HEAD ancestry alone is not a proof: side branches, tags, stashes and
// reflog-only commits are exactly what a HEAD check misses.
//
// It is local-only, so callers can repeat it immediately before removal.
// RefreshCloneProofRefs must have populated the proof namespace first; an empty
// namespace makes every local commit clone-only, which retains the clone.
//
// The exclusion globs name EXACTLY the two subnamespaces the refresh fetches and
// prunes. A wider glob over the whole namespace would let any other ref under it
// act as an exclusion tip that prune can never remove, and one such ref hides
// every unpublished commit behind it.
// Clone-local ancestry rewrites are neutralised, because either one lets a clone
// attach an upstream tip to its own unpublished root and make the proof report
// nothing. Replace objects are disabled with --no-replace-objects. A deprecated
// grafts file cannot be disabled from the command line at all — measured on git
// 2.43, `-c core.graftFile=/dev/null` still honours it and only the
// GIT_GRAFT_FILE environment variable suppresses it — so its presence makes the
// clone unprovable and the proof refuses rather than trusting the ancestry.
func (c Client) CloneOnlyCommit(ctx context.Context, path string) (string, error) {
	path, err := validateWorktreePath(path)
	if err != nil {
		return "", err
	}
	graftFile, grafted, err := cloneGraftFile(ctx, NewClient(path, c.runner), path)
	if err != nil {
		return "", err
	}
	if grafted {
		return "", fmt.Errorf("clone %s carries a grafts file (%s); its commit ancestry is rewritten locally and cannot be proven", path, graftFile)
	}
	result, err := NewClient(path, c.runner).run(ctx,
		"--no-replace-objects",
		"rev-list", "--max-count=1", "--all", "--reflog",
		"--not",
		"--glob="+cloneReclaimProofNamespace+"heads/*",
		"--glob="+cloneReclaimProofNamespace+"tags/*")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(result.Stdout, "\n") {
		if sha := strings.TrimSpace(line); sha != "" {
			return sha, nil
		}
	}
	return cloneUnreachableCommit(ctx, NewClient(path, c.runner))
}

// cloneUnreachableCommit reports a commit object the clone holds that no ref and
// no reflog reaches. `git commit-tree` writes exactly that, and so does an
// interrupted rebase or a dropped stash, so a ref-and-reflog traversal alone is
// not a proof that removal loses nothing: the object database goes with the
// directory. Any unreachable commit is by construction absent from the trusted
// remote's refs, since those are refs of this clone too.
//
// It FAILS CLOSED on anything it cannot parse. `git fsck` exits 0 while reporting
// `unreachable unknown <sha>` for a corrupt object and while printing unpack or
// missing-alternate errors on stderr, and an empty result read as "nothing to
// preserve" would authorise deleting exactly the object stores that are already
// damaged. Silence, and only silence, means the clone is disposable.
func cloneUnreachableCommit(ctx context.Context, worktree Client) (string, error) {
	result, err := worktree.run(ctx, "--no-replace-objects",
		"fsck", "--unreachable", "--connectivity-only", "--no-progress", "--no-dangling")
	if err != nil {
		return "", err
	}
	var unparsed []string
	for _, stream := range []string{result.Stdout, result.Stderr} {
		for _, raw := range strings.Split(stream, "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "Checking ") || strings.HasPrefix(line, "notice: ") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) == 3 && fields[0] == "unreachable" {
				if fields[1] == "commit" {
					return fields[2], nil
				}
				if fields[1] == "blob" || fields[1] == "tree" || fields[1] == "tag" {
					// Unreachable non-commit objects are ordinary garbage: a commit that
					// referenced them would itself be reported.
					continue
				}
			}
			unparsed = append(unparsed, line)
		}
	}
	if len(unparsed) > 0 {
		return "", fmt.Errorf("git fsck reported %d line(s) this proof cannot interpret, so the object database is unprovable: %s",
			len(unparsed), strings.Join(unparsed[:min(len(unparsed), 3)], "; "))
	}
	return "", nil
}

// cloneGraftFile locates a clone's deprecated grafts file and reports whether it
// holds any content. The path comes from `git rev-parse --git-path`, because git
// reads grafts from the COMMON directory: a linked worktree's own admin directory
// is the wrong place to look, and probing it would miss an active graft.
func cloneGraftFile(ctx context.Context, worktree Client, path string) (string, bool, error) {
	result, err := worktree.run(ctx, "rev-parse", "--git-path", "info/grafts")
	if err != nil {
		return "", false, err
	}
	graftFile := strings.TrimSpace(result.Stdout)
	if graftFile == "" {
		return "", false, fmt.Errorf("resolve grafts path for %s: git returned no path", path)
	}
	if !filepath.IsAbs(graftFile) {
		graftFile = filepath.Join(path, graftFile)
	}
	graftInfo, err := os.Stat(graftFile)
	if os.IsNotExist(err) {
		return graftFile, false, nil
	}
	if err != nil {
		return graftFile, false, fmt.Errorf("inspect grafts file %s: %w", graftFile, err)
	}
	return graftFile, graftInfo.Size() > 0, nil
}

func (c Client) StatusPorcelain(ctx context.Context) (string, error) {
	result, err := c.run(ctx, "--no-optional-locks", "status", "--porcelain")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(result.Stdout), nil
}

func (c Client) CommitAll(ctx context.Context, message string) error {
	message = strings.TrimSpace(message)
	if message == "" {
		return errors.New("commit message is required")
	}
	if _, err := c.run(ctx, "add", "-A"); err != nil {
		return err
	}
	_, err := c.run(ctx, "commit", "-m", message)
	return err
}

func (c Client) HeadSHA(ctx context.Context) (string, error) {
	result, err := c.run(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(result.Stdout)
	if sha == "" {
		return "", errors.New("git HEAD SHA is empty")
	}
	return sha, nil
}

func (c Client) HeadSHAAt(ctx context.Context, path string) (string, error) {
	path, err := validateWorktreePath(path)
	if err != nil {
		return "", err
	}
	return NewClient(path, c.runner).HeadSHA(ctx)
}

// ObjectType is the type git records for the object rev names in this
// repository ("commit", "tree", "blob" or "tag"), or "" when the object is
// not present here or rev is not a usable revision.
func (c Client) ObjectType(ctx context.Context, rev string) string {
	rev = strings.TrimSpace(rev)
	if rev == "" || strings.HasPrefix(rev, "-") {
		return ""
	}
	result, err := c.run(ctx, "cat-file", "-t", rev)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(result.Stdout)
}

func (c Client) RevParse(ctx context.Context, rev string) (string, error) {
	rev = strings.TrimSpace(rev)
	if rev == "" {
		return "", errors.New("git revision is required")
	}
	// Defense-in-depth against argument injection: a rev starting with '-' would be
	// parsed by git as a flag, not a revision. No legitimate revision (SHA, HEAD,
	// HEAD~1, refs/…, owner/branch) starts with '-'. Mirrors validateBranch.
	if strings.HasPrefix(rev, "-") {
		return "", fmt.Errorf("git revision %q must not start with '-'", rev)
	}
	result, err := c.run(ctx, "rev-parse", rev)
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(result.Stdout)
	if sha == "" {
		return "", errors.New("git revision SHA is empty")
	}
	return sha, nil
}

// CommitExists reports whether rev resolves to a commit in the local object
// database. A missing object is an ordinary false result; repository failures
// remain errors so callers do not misdiagnose corruption as an unfetched ref.
func (c Client) CommitExists(ctx context.Context, rev string) (bool, error) {
	rev = strings.TrimSpace(rev)
	if err := validateRef(rev); err != nil {
		return false, err
	}
	_, err := c.run(ctx, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// IsAncestor reports whether ancestor is reachable from descendant. Git uses
// exit status 1 for the ordinary "not an ancestor" result; every other failure
// remains an error so invalid refs and repository failures fail closed.
func (c Client) IsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	ancestor = strings.TrimSpace(ancestor)
	descendant = strings.TrimSpace(descendant)
	if err := validateRef(ancestor); err != nil {
		return false, err
	}
	if err := validateRef(descendant); err != nil {
		return false, err
	}
	_, err := c.run(ctx, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// MergeBase returns the exact common ancestor used by a three-dot diff.
func (c Client) MergeBase(ctx context.Context, left, right string) (string, error) {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	if err := validateRef(left); err != nil {
		return "", err
	}
	if err := validateRef(right); err != nil {
		return "", err
	}
	result, err := c.run(ctx, "merge-base", left, right)
	if err != nil {
		return "", err
	}
	base := strings.TrimSpace(result.Stdout)
	if base == "" {
		return "", errors.New("git merge-base returned an empty SHA")
	}
	return base, nil
}

// ChangedFiles enumerates the paths a merge-base range changed, matching the
// `base...head` semantics of GitHub's compare endpoint (`git diff A...B` is
// `git diff $(git merge-base A B) B`). Unlike every hosted enumeration of that
// range it is UNCAPPED and cannot truncate silently — the compare payload stops
// at 300 files and the diff media type truncates nondeterministically without
// saying so — which makes it the only instrument that can prove a review scope
// is the whole range. `-z` keeps the output unambiguous for paths carrying
// whitespace, quotes or non-ASCII bytes, which git would otherwise C-quote.
//
// A rename or copy reports its NEW path, the same path the compare API names in
// `files[].filename`.
func (c Client) ChangedFiles(ctx context.Context, base string, head string) ([]string, error) {
	base, head = strings.TrimSpace(base), strings.TrimSpace(head)
	if err := validateRef(base); err != nil {
		return nil, err
	}
	if err := validateRef(head); err != nil {
		return nil, err
	}
	result, err := c.run(ctx, "diff", "-z", "--name-status", base+"..."+head)
	if err != nil {
		return nil, err
	}
	return parseNameStatusZ(result.Stdout)
}

// DiffPaths lists every path whose content differs between two exact commits
// (`from..to`, two-dot, so no merge base is taken). Renames are split into the
// deleted and the added path, so a moved file is named at both ends; `-z`
// keeps paths carrying whitespace, quotes or non-ASCII bytes unambiguous.
func (c Client) DiffPaths(ctx context.Context, from string, to string) ([]string, error) {
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	if err := validateRef(from); err != nil {
		return nil, err
	}
	if err := validateRef(to); err != nil {
		return nil, err
	}
	result, err := c.run(ctx, "diff", "-z", "--name-only", "--no-renames", "--submodule=short", "--ignore-submodules=none", from, to, "--")
	if err != nil {
		return nil, err
	}
	fields := strings.Split(result.Stdout, "\x00")
	if n := len(fields); n > 0 && fields[n-1] == "" {
		fields = fields[:n-1]
	}
	for index, path := range fields {
		if path == "" {
			return nil, fmt.Errorf("git diff --name-only field %d names an empty path", index)
		}
	}
	return fields, nil
}

// DiffPatches returns the `from..to` patch of every changed path, keyed by
// path, renames split as in DiffPaths. Prefixes, color, external drivers and
// textconv are pinned so user configuration cannot change the text, and the
// index line carries full blob ids, so a binary file's patch ("Binary files
// differ") still names exactly which change it is without carrying its bytes.
// The keys are checked against DiffPaths: a patch stream this parser read
// differently from git's own path list is an error, never a silently missing
// file.
func (c Client) DiffPatches(ctx context.Context, from string, to string) (map[string]string, error) {
	paths, err := c.DiffPaths(ctx, from, to)
	if err != nil {
		return nil, err
	}
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	result, err := c.run(ctx, "diff", "-U3", "--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", "--full-index",
		"--submodule=short", "--ignore-submodules=none", "--src-prefix=a/", "--dst-prefix=b/", from, to, "--")
	if err != nil {
		return nil, err
	}
	patches, err := splitFilePatches(result.Stdout)
	if err != nil {
		return nil, err
	}
	if len(patches) != len(paths) {
		return nil, fmt.Errorf("git diff %s..%s: patch stream names %d paths, --name-only names %d", from, to, len(patches), len(paths))
	}
	for _, path := range paths {
		if _, ok := patches[path]; !ok {
			return nil, fmt.Errorf("git diff %s..%s: no patch parsed for %q", from, to, path)
		}
	}
	return patches, nil
}

// splitFilePatches splits `git diff --no-renames` output at its `diff --git`
// headers. Without renames the a/ and b/ paths are the same path, which makes
// an unquoted header unambiguous even when the path holds spaces; a quoted
// header is git's C-quoting, which Go's unquoting reads byte for byte.
func splitFilePatches(out string) (map[string]string, error) {
	patches := make(map[string]string)
	current := ""
	var body strings.Builder
	flush := func() {
		if current != "" {
			patches[current] = body.String()
		}
		body.Reset()
	}
	for len(out) > 0 {
		line := out
		if cut := strings.IndexByte(out, '\n'); cut >= 0 {
			line, out = out[:cut+1], out[cut+1:]
		} else {
			out = ""
		}
		if header, ok := strings.CutPrefix(line, "diff --git "); ok {
			flush()
			path, err := patchHeaderPath(strings.TrimRight(header, "\n"))
			if err != nil {
				return nil, err
			}
			if _, seen := patches[path]; seen {
				return nil, fmt.Errorf("git diff names %q twice", path)
			}
			current = path
		} else if current == "" {
			return nil, fmt.Errorf("git diff output starts outside a file header: %q", strings.TrimRight(line, "\n"))
		}
		body.WriteString(line)
	}
	flush()
	return patches, nil
}

func patchHeaderPath(header string) (string, error) {
	if strings.HasPrefix(header, `"`) {
		quoted, err := strconv.QuotedPrefix(header)
		if err != nil {
			return "", fmt.Errorf("git diff header %q: %w", header, err)
		}
		path, err := strconv.Unquote(quoted)
		if err != nil {
			return "", fmt.Errorf("git diff header %q: %w", header, err)
		}
		if path, ok := strings.CutPrefix(path, "a/"); ok && path != "" {
			return path, nil
		}
		return "", fmt.Errorf("git diff header %q has no a/ path", header)
	}
	// Unquoted, the header is exactly "a/" + path + " b/" + path.
	if len(header) < 7 || (len(header)-5)%2 != 0 || !strings.HasPrefix(header, "a/") {
		return "", fmt.Errorf("git diff header %q is not a same-path header", header)
	}
	size := (len(header) - 5) / 2
	path := header[2 : 2+size]
	if header[2+size:] != " b/"+path {
		return "", fmt.Errorf("git diff header %q is not a same-path header", header)
	}
	return path, nil
}

// parseNameStatusZ decodes `git diff -z --name-status`: NUL-TERMINATED fields
// where a status is followed by one path, except rename/copy statuses (`R100`,
// `C75`) which are followed by the old path AND the new path. A record that runs
// off the end of the output is an error rather than a dropped path, so a
// truncated read can never be mistaken for a complete enumeration.
func parseNameStatusZ(out string) ([]string, error) {
	fields := strings.Split(out, "\x00")
	// -z terminates rather than separates, so a non-empty output ends in "".
	if n := len(fields); n > 0 && fields[n-1] == "" {
		fields = fields[:n-1]
	}
	paths := make([]string, 0, len(fields)/2)
	for index := 0; index < len(fields); {
		status := fields[index]
		if status == "" {
			return nil, fmt.Errorf("git diff --name-status field %d is not a status", index)
		}
		fieldsInRecord := 1
		if status[0] == 'R' || status[0] == 'C' {
			fieldsInRecord = 2
		}
		if index+fieldsInRecord >= len(fields) {
			return nil, fmt.Errorf("git diff --name-status ended mid-record after status %q", status)
		}
		path := fields[index+fieldsInRecord]
		if path == "" {
			return nil, fmt.Errorf("git diff --name-status record %q names an empty path", status)
		}
		paths = append(paths, path)
		index += fieldsInRecord + 1
	}
	return paths, nil
}

// BehindCount reports how many commits upstream has that HEAD does not. It is
// the checkout-side equivalent of `git rev-list --count HEAD..<upstream>`.
func (c Client) BehindCount(ctx context.Context, upstream string) (int, error) {
	upstream = strings.TrimSpace(upstream)
	if err := validateRef(upstream); err != nil {
		return 0, err
	}
	result, err := c.run(ctx, "rev-list", "--count", "HEAD.."+upstream)
	if err != nil {
		return 0, err
	}
	count, err := strconv.Atoi(strings.TrimSpace(result.Stdout))
	if err != nil || count < 0 {
		return 0, fmt.Errorf("invalid git behind count %q", strings.TrimSpace(result.Stdout))
	}
	return count, nil
}

// ErrBaseUpdateSkipped reports that UpdateBase refreshed the remote-tracking
// base but left the checkout's own branch alone. Callers treat it as a
// warning, never a failure.
var ErrBaseUpdateSkipped = errors.New("base update skipped")

// UpdateBase refreshes a registered checkout after a merge into branch. It
// NEVER switches the checkout's branch: a registered checkout can be another
// service's live working directory on its own branch. On 2026-11-15 the merge
// gate switched KeepHair's /root/adstudio from local-imgstudio-sources to main
// in the middle of a video build, nine seconds after adstudio#45 merged.
//
// It always fetches, so remote/branch is current for everything that reads the
// remote-tracking ref. It fast-forwards the local branch only when the checkout
// is already on branch and has no tracked changes; otherwise it returns
// ErrBaseUpdateSkipped naming why. Untracked files are left to git itself:
// `pull --ff-only` refuses rather than overwrite one.
func (c Client) UpdateBase(ctx context.Context, remote string, branch string) error {
	if strings.TrimSpace(remote) == "" {
		remote = "origin"
	}
	if err := validateBranch(branch); err != nil {
		return err
	}
	if _, err := c.run(ctx, "fetch", remote, branch); err != nil {
		return err
	}
	head, err := c.run(ctx, "branch", "--show-current")
	if err != nil {
		return err
	}
	current := strings.TrimSpace(head.Stdout)
	if current != branch {
		if current == "" {
			current = "a detached HEAD"
		} else {
			current = "branch " + strconv.Quote(current)
		}
		return fmt.Errorf("%w: checkout is on %s, not %q; fetched %s/%s without switching", ErrBaseUpdateSkipped, current, branch, remote, branch)
	}
	status, err := c.run(ctx, "--no-optional-locks", "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return err
	}
	if strings.TrimSpace(status.Stdout) != "" {
		return fmt.Errorf("%w: checkout has uncommitted changes on %q; fetched %s/%s without fast-forwarding", ErrBaseUpdateSkipped, branch, remote, branch)
	}
	_, err = c.run(ctx, "pull", "--ff-only", remote, branch)
	return err
}

// VerifyPackIndex asks GIT whether a pack and its index are a valid, readable
// pair, rather than reimplementing the pack format here.
//
// `git verify-pack` walks every object in the pack, checks the index entries and
// offsets, and verifies the checksums — the same validation Git performs before it
// will read objects out of the pair.
//
// The two failure modes are DIFFERENT and the caller must be able to tell them
// apart. A process that ran and rejected the pair proves the pair holds nothing
// readable (valid=false, err=nil). A process that could not run at all — Git
// missing, exec failure — proves nothing (err non-nil), and a caller that treats
// that as "not a Git object database" would delete an object database it simply
// failed to inspect.
//
// objectFormat is passed explicitly because a SHA-256 pair cannot be verified from
// a SHA-1 repository context: Git rejects the index before reading it.
func (c Client) VerifyPackIndex(ctx context.Context, indexPath string, objectFormat string) (bool, error) {
	indexPath = strings.TrimSpace(indexPath)
	if indexPath == "" {
		return false, errors.New("pack index path is required")
	}
	args := []string{"verify-pack"}
	if format := strings.TrimSpace(objectFormat); format != "" {
		args = append(args, "--object-format="+format)
	}
	args = append(args, "--stat-only", "--", indexPath)
	if _, err := c.run(ctx, args...); err != nil {
		// The command RAN and rejected the pair: that is an ANSWER (the pair holds
		// nothing readable). A process that could not run at all proves nothing, and
		// the caller must retain rather than treat the silence as disposability.
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (c Client) run(ctx context.Context, args ...string) (subprocess.Result, error) {
	if c.runner == nil {
		return subprocess.Result{}, errors.New("git subprocess runner is required")
	}
	result, err := c.runner.Run(ctx, c.dir, "git", args...)
	if err != nil {
		if stderr := boundedGitErrorStderr(result.Stderr); stderr != "" {
			return result, fmt.Errorf("git %s: %w (stderr: %s)", strings.Join(args, " "), err, stderr)
		}
		return result, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return result, nil
}

func boundedGitErrorStderr(stderr string) string {
	stderr = strings.TrimSpace(stderr)
	runes := []rune(stderr)
	if len(runes) <= maxGitErrorStderrRunes {
		return stderr
	}
	return string(runes[:maxGitErrorStderrRunes]) + "..."
}

// worktreeGitDir resolves the administrative directory named by a linked
// worktree's .git pointer.
func worktreeGitDir(path string) (string, error) {
	data, err := os.ReadFile(filepath.Join(path, ".git"))
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(data)), "\n")
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	if !ok {
		return "", fmt.Errorf("worktree %s has no gitdir pointer", path)
	}
	gitDir = strings.TrimSpace(gitDir)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(path, gitDir)
	}
	return filepath.Clean(gitDir), nil
}

// worktreeOwnerCheckout resolves the repository that owns a linked worktree
// from the worktree's gitdir pointer, even when Client.dir is a different clone.
func worktreeOwnerCheckout(path string) (string, error) {
	gitDir, err := worktreeGitDir(path)
	if err != nil {
		return "", err
	}
	worktreesDir := filepath.Dir(gitDir)
	if filepath.Base(worktreesDir) != "worktrees" {
		return "", fmt.Errorf("worktree %s has unexpected gitdir %s", path, gitDir)
	}
	commonDir := filepath.Dir(worktreesDir)
	if filepath.Base(commonDir) == ".git" {
		return filepath.Dir(commonDir), nil
	}
	return commonDir, nil
}

func validateBranch(branch string) error {
	trimmed := strings.TrimSpace(branch)
	switch {
	case trimmed == "":
		return errors.New("branch is required")
	case trimmed != branch:
		return fmt.Errorf("branch %q must not contain leading or trailing whitespace", branch)
	case strings.HasPrefix(branch, "-"):
		return fmt.Errorf("branch %q must not start with '-'", branch)
	case strings.ContainsAny(branch, " \t\r\n"):
		return fmt.Errorf("branch %q must not contain whitespace", branch)
	case strings.ContainsAny(branch, ":~^?*[\\"):
		return fmt.Errorf("branch %q contains invalid git ref characters", branch)
	case strings.Contains(branch, ".."):
		return fmt.Errorf("branch %q must not contain '..'", branch)
	case strings.Contains(branch, "@{"):
		return fmt.Errorf("branch %q must not contain '@{'", branch)
	case strings.Contains(branch, "//"):
		return fmt.Errorf("branch %q must not contain '//'", branch)
	case strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/"):
		return fmt.Errorf("branch %q must not start or end with '/'", branch)
	case strings.HasSuffix(branch, ".lock"):
		return fmt.Errorf("branch %q must not end with .lock", branch)
	}
	return nil
}

func validateRef(ref string) error {
	ref = strings.TrimSpace(ref)
	switch {
	case ref == "":
		return errors.New("git ref is required")
	case strings.HasPrefix(ref, "-"):
		return fmt.Errorf("git ref %q must not start with '-'", ref)
	case strings.ContainsAny(ref, " \t\r\n"):
		return fmt.Errorf("git ref %q must not contain whitespace", ref)
	}
	return nil
}

func validateWorktreePath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("worktree path is required")
	}
	return path, nil
}
