package execbackend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// MergedTreeSource is a review upload of exactly two parentless commits built
// on the host (#2861): Head holds the pull request merged into the current tip
// of its target branch, Base holds that tip, and both trees lack the excluded
// paths. History is a bare repository holding only those two commits' objects,
// so no commit history, no other ref and no excluded blob reaches the
// instance, and `git diff Base Head` is exactly the pull request's change.
type MergedTreeSource struct {
	History string
	Head    string
	Base    string
	// PullHead and MainSHA are the real commits the two were built from, kept
	// for the review record and prompt; neither exists inside the instance.
	PullHead string
	MainSHA  string
}

// MergedTreeRequest builds a MergedTreeSource from Cache, a host bare
// repository that already holds BaseSHA and HeadSHA.
type MergedTreeRequest struct {
	Cache   string
	BaseSHA string
	HeadSHA string
	// Exclude lists repository-relative paths removed from both trees: a path
	// and everything below it. Each must pass NormalizeUploadExclude.
	Exclude []string
	// GateCommand, when set, is an absolute path run before anything is
	// exported, with GIT_DIR=Cache and the merged commit as $1. Only exit 0
	// lets the upload proceed.
	GateCommand string
	GateTimeout time.Duration
	// ExportRoot is an existing directory the export repository is created in.
	ExportRoot string
}

// ErrMergedTreeConflict reports a pull request that does not merge cleanly
// into the current tip of its target branch.
var ErrMergedTreeConflict = errors.New("pull request does not merge cleanly into its target branch")

// mergedTreeIdentity fixes author, committer and dates, so the two commits'
// ids depend only on their trees and messages.
var mergedTreeIdentity = []string{
	"GIT_AUTHOR_NAME=gitmoot", "GIT_AUTHOR_EMAIL=gitmoot@localhost", "GIT_AUTHOR_DATE=@0 +0000",
	"GIT_COMMITTER_NAME=gitmoot", "GIT_COMMITTER_EMAIL=gitmoot@localhost", "GIT_COMMITTER_DATE=@0 +0000",
}

// NormalizeUploadExclude returns the canonical form of one exclude entry, a
// clean repository-relative path with no trailing slash, or an error for an
// entry that is empty, absolute, escapes the repository or names its root.
func NormalizeUploadExclude(entry string) (string, error) {
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" {
		return "", errors.New("empty exclude path")
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("exclude path %q must be relative to the repository root", entry)
	}
	cleaned := path.Clean(strings.TrimSuffix(trimmed, "/"))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("exclude path %q must name a path inside the repository", entry)
	}
	return cleaned, nil
}

// uploadPathExcluded reports whether a repository path is an excluded path or
// lies below one. Matching is literal and anchored at the repository root: no
// glob, and output/ never matches sub/output/.
func uploadPathExcluded(repoPath string, exclude []string) bool {
	for _, entry := range exclude {
		if repoPath == entry || strings.HasPrefix(repoPath, entry+"/") {
			return true
		}
	}
	return false
}

// BuildMergedTree merges HeadSHA into BaseSHA without a worktree, removes the
// excluded paths from both trees, commits each tree without parents, runs the
// gate on the merged commit and exports the two commits alone.
func BuildMergedTree(ctx context.Context, req MergedTreeRequest) (MergedTreeSource, error) {
	exclude := make([]string, 0, len(req.Exclude))
	for _, entry := range req.Exclude {
		normalized, err := NormalizeUploadExclude(entry)
		if err != nil {
			return MergedTreeSource{}, err
		}
		exclude = append(exclude, normalized)
	}
	for _, sha := range []string{req.BaseSHA, req.HeadSHA} {
		if _, err := mergedTreeGit(ctx, req.Cache, nil, nil, "cat-file", "-e", sha+"^{commit}"); err != nil {
			return MergedTreeSource{}, fmt.Errorf("merged-tree upload: commit %s is not in the host cache: %w", sha, err)
		}
	}
	merged, err := mergedTreeGit(ctx, req.Cache, nil, nil, "merge-tree", "--write-tree", "--no-messages", req.BaseSHA, req.HeadSHA)
	if err != nil {
		if isExitCode(err, 1) {
			return MergedTreeSource{}, fmt.Errorf("%w: %s into %s", ErrMergedTreeConflict, req.HeadSHA, req.BaseSHA)
		}
		return MergedTreeSource{}, fmt.Errorf("merged-tree upload: merge: %w", err)
	}
	mergedTree := firstLine(merged)
	baseTree, err := mergedTreeGit(ctx, req.Cache, nil, nil, "rev-parse", req.BaseSHA+"^{tree}")
	if err != nil {
		return MergedTreeSource{}, fmt.Errorf("merged-tree upload: base tree: %w", err)
	}
	indexDir, err := os.MkdirTemp(req.ExportRoot, ".gitmoot-merged-index-")
	if err != nil {
		return MergedTreeSource{}, fmt.Errorf("merged-tree upload: index directory: %w", err)
	}
	defer os.RemoveAll(indexDir)
	filteredBase, err := filterUploadTree(ctx, req.Cache, filepath.Join(indexDir, "base"), firstLine(baseTree), exclude)
	if err != nil {
		return MergedTreeSource{}, err
	}
	filteredMerged, err := filterUploadTree(ctx, req.Cache, filepath.Join(indexDir, "merged"), mergedTree, exclude)
	if err != nil {
		return MergedTreeSource{}, err
	}
	baseCommit, err := mergedTreeGit(ctx, req.Cache, mergedTreeIdentity, nil, "commit-tree", filteredBase,
		"-m", "gitmoot review base: "+req.BaseSHA)
	if err != nil {
		return MergedTreeSource{}, fmt.Errorf("merged-tree upload: base commit: %w", err)
	}
	mergedCommit, err := mergedTreeGit(ctx, req.Cache, mergedTreeIdentity, nil, "commit-tree", filteredMerged,
		"-m", "gitmoot review merge: "+req.HeadSHA+" into "+req.BaseSHA)
	if err != nil {
		return MergedTreeSource{}, fmt.Errorf("merged-tree upload: merged commit: %w", err)
	}
	source := MergedTreeSource{Head: firstLine(mergedCommit), Base: firstLine(baseCommit), PullHead: req.HeadSHA, MainSHA: req.BaseSHA}
	if err := runUploadGate(ctx, req.GateCommand, req.GateTimeout, req.Cache, source.Head); err != nil {
		return MergedTreeSource{}, err
	}
	history := filepath.Join(req.ExportRoot, "history.git")
	if _, err := mergedTreeGit(ctx, req.ExportRoot, nil, nil, "init", "--quiet", "--bare", "--template=", history); err != nil {
		return MergedTreeSource{}, fmt.Errorf("merged-tree upload: export repository: %w", err)
	}
	// Both commits are parentless, so a plain fetch of the two ids carries
	// exactly their trees and blobs and writes no shallow boundary.
	if _, err := mergedTreeGit(ctx, history, nil, nil, "-c", "gc.auto=0", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
		"--upload-pack=git -c uploadpack.allowAnySHA1InWant=true upload-pack", req.Cache, source.Head, source.Base); err != nil {
		return MergedTreeSource{}, fmt.Errorf("merged-tree upload: export: %w", err)
	}
	source.History = history
	return source, nil
}

// filterUploadTree rebuilds tree without the excluded paths in a private
// index file and returns the new tree's id. Gitlinks are kept as entries.
func filterUploadTree(ctx context.Context, repo, indexFile, tree string, exclude []string) (string, error) {
	listing, err := mergedTreeGit(ctx, repo, nil, nil, "ls-tree", "-r", "-z", "--full-tree", tree)
	if err != nil {
		return "", fmt.Errorf("merged-tree upload: list tree: %w", err)
	}
	var kept bytes.Buffer
	for _, record := range strings.Split(listing, "\x00") {
		if record == "" {
			continue
		}
		_, repoPath, ok := strings.Cut(record, "\t")
		if !ok {
			return "", fmt.Errorf("merged-tree upload: unreadable tree entry %q", record)
		}
		if uploadPathExcluded(repoPath, exclude) {
			continue
		}
		kept.WriteString(record)
		kept.WriteByte(0)
	}
	env := []string{"GIT_INDEX_FILE=" + indexFile}
	if _, err := mergedTreeGit(ctx, repo, env, &kept, "update-index", "-z", "--index-info"); err != nil {
		return "", fmt.Errorf("merged-tree upload: index tree: %w", err)
	}
	written, err := mergedTreeGit(ctx, repo, env, nil, "write-tree")
	if err != nil {
		return "", fmt.Errorf("merged-tree upload: write tree: %w", err)
	}
	return firstLine(written), nil
}

// runUploadGate runs the repository's gate on the merged commit. A missing
// command, a non-zero exit or a timeout refuses the upload.
func runUploadGate(ctx context.Context, command string, timeout time.Duration, gitDir, commit string) error {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil
	}
	if !filepath.IsAbs(command) {
		return fmt.Errorf("merged-tree upload gate %q must be an absolute path", command)
	}
	if timeout <= 0 {
		timeout = time.Minute
	}
	gateCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(gateCtx, command, commit)
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "GIT_DIR=" + gitDir,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if gateCtx.Err() != nil {
			return fmt.Errorf("merged-tree upload gate %s timed out after %s; nothing was uploaded", command, timeout)
		}
		return fmt.Errorf("merged-tree upload gate %s refused commit %s (%v): %s; nothing was uploaded", command, commit, err, firstLine(stderr.String()))
	}
	return nil
}

// mergedTreeGit runs git in dir isolated from host and user configuration, so
// no hook, alias or credential helper takes part.
func mergedTreeGit(ctx context.Context, dir string, env []string, stdin *bytes.Buffer, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"), env...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	output, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(output), nil
}

func firstLine(value string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(value), "\n")
	return strings.TrimSpace(line)
}
