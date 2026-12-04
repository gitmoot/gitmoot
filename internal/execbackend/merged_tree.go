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
	"syscall"
	"time"
)

// MergedTreeSource is a review upload of parentless commits built on the host
// (#2861), every tree without the excluded paths. History is a bare
// repository holding only those commits' objects, so no commit history, no
// other ref and no excluded blob reaches the instance.
//
// Head holds the pull request merged into the current tip of its target
// branch and Base holds that tip, so `git diff Base Head` is what merging it
// now changes. ChangeBase and ChangeHead hold the pull request's merge base
// and its own head, so `git diff ChangeBase ChangeHead` is the comparison a
// review's file scope and named findings were selected from; a change the
// target already made independently is absent from the first and present in
// the second. For an already merged pull request merging again would show
// nothing, so Head and ChangeHead hold its own head tree and Base and
// ChangeBase its merge base.
type MergedTreeSource struct {
	History    string
	Head       string
	Base       string
	ChangeHead string
	ChangeBase string
	// PullHead and MainSHA are the real commits the upload was built from,
	// kept for the review record and prompt; neither exists in the instance.
	PullHead string
	MainSHA  string
}

// MergedTreeRequest builds a MergedTreeSource from Cache, a host bare
// repository that already holds BaseSHA and HeadSHA.
type MergedTreeRequest struct {
	Cache   string
	BaseSHA string
	HeadSHA string
	// Exclude lists repository-relative paths removed from every exported
	// tree: a path and everything below it. Each must pass
	// NormalizeUploadExclude.
	Exclude []string
	// GateCommand, when set, is an absolute path run before anything is
	// exported, once per exported commit (merged, base, then the pull
	// request's own head and base when they differ), with GIT_DIR=Cache and
	// that commit as $1. Only exit 0 for every one lets the upload proceed:
	// the export carries all of their trees.
	GateCommand string
	GateTimeout time.Duration
	// PostMerge marks a review of a pull request that is already merged. It is
	// also inferred when HeadSHA is an ancestor of BaseSHA.
	PostMerge bool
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
// The entry is literal: whitespace is part of the path, never trimmed.
func NormalizeUploadExclude(entry string) (string, error) {
	if entry == "" {
		return "", errors.New("empty exclude path")
	}
	if strings.HasPrefix(entry, "/") {
		return "", fmt.Errorf("exclude path %q must be relative to the repository root", entry)
	}
	cleaned := path.Clean(strings.TrimSuffix(entry, "/"))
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
// excluded paths from every exported tree, commits each tree without parents,
// runs the gate on every exported commit and exports those commits alone.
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
	contained, err := headContained(ctx, req)
	if err != nil {
		return MergedTreeSource{}, err
	}
	alreadyMerged := contained || req.PostMerge
	compareBase, mergedTree, err := mergedTreeSubject(ctx, req, contained)
	if err != nil {
		return MergedTreeSource{}, err
	}
	indexDir, err := os.MkdirTemp(req.ExportRoot, ".gitmoot-merged-index-")
	if err != nil {
		return MergedTreeSource{}, fmt.Errorf("merged-tree upload: index directory: %w", err)
	}
	defer os.RemoveAll(indexDir)
	// commit filters tree (a tree or commit-ish) and commits it without
	// parents under message.
	commit := func(name, tree, message string) (string, error) {
		resolved, err := mergedTreeGit(ctx, req.Cache, nil, nil, "rev-parse", tree+"^{tree}")
		if err != nil {
			return "", fmt.Errorf("merged-tree upload: %s tree: %w", name, err)
		}
		filtered, err := filterUploadTree(ctx, req.Cache, filepath.Join(indexDir, name), firstLine(resolved), exclude)
		if err != nil {
			return "", err
		}
		created, err := mergedTreeGit(ctx, req.Cache, mergedTreeIdentity, nil, "commit-tree", filtered, "-m", message)
		if err != nil {
			return "", fmt.Errorf("merged-tree upload: %s commit: %w", name, err)
		}
		return firstLine(created), nil
	}
	source := MergedTreeSource{PullHead: req.HeadSHA, MainSHA: compareBase}
	if source.Base, err = commit("base", compareBase, "gitmoot review base: "+compareBase); err != nil {
		return MergedTreeSource{}, err
	}
	message := "gitmoot review merge: " + req.HeadSHA + " into " + compareBase
	if alreadyMerged {
		message = "gitmoot review head: " + req.HeadSHA + " (already merged) against its merge base " + compareBase
	}
	if source.Head, err = commit("merged", mergedTree, message); err != nil {
		return MergedTreeSource{}, err
	}
	exported := []string{source.Head, source.Base}
	if alreadyMerged {
		// The subject already is the pull request's own comparison.
		source.ChangeBase, source.ChangeHead = source.Base, source.Head
	} else {
		mergeBase, err := mergedTreeGit(ctx, req.Cache, nil, nil, "merge-base", req.BaseSHA, req.HeadSHA)
		if err != nil {
			return MergedTreeSource{}, fmt.Errorf("merged-tree upload: merge base of %s and %s: %w", req.HeadSHA, req.BaseSHA, err)
		}
		changeBase := firstLine(mergeBase)
		baseTree, headTree, err := pullChangeTrees(ctx, req.Cache, indexDir, compareBase, changeBase, req.HeadSHA)
		if err != nil {
			return MergedTreeSource{}, err
		}
		if source.ChangeBase, err = commit("change-base", baseTree, "gitmoot review pull request base: "+changeBase+" (changed paths only, on "+compareBase+")"); err != nil {
			return MergedTreeSource{}, err
		}
		if source.ChangeHead, err = commit("change-head", headTree, "gitmoot review pull request head: "+req.HeadSHA+" (changed paths only, on "+compareBase+")"); err != nil {
			return MergedTreeSource{}, err
		}
		exported = append(exported, source.ChangeHead, source.ChangeBase)
	}
	for _, commit := range exported {
		if err := runUploadGate(ctx, req.GateCommand, req.GateTimeout, req.Cache, commit); err != nil {
			return MergedTreeSource{}, err
		}
	}
	history := filepath.Join(req.ExportRoot, "history.git")
	if _, err := mergedTreeGit(ctx, req.ExportRoot, nil, nil, "init", "--quiet", "--bare", "--template=", history); err != nil {
		return MergedTreeSource{}, fmt.Errorf("merged-tree upload: export repository: %w", err)
	}
	// Every exported commit is parentless, so a plain fetch of their ids
	// carries exactly their trees and blobs and writes no shallow boundary.
	if _, err := mergedTreeGit(ctx, history, nil, nil, append([]string{"-c", "gc.auto=0", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
		"--upload-pack=git -c uploadpack.allowAnySHA1InWant=true upload-pack", req.Cache}, exported...)...); err != nil {
		return MergedTreeSource{}, fmt.Errorf("merged-tree upload: export: %w", err)
	}
	source.History = history
	return source, nil
}

// pullChangeTrees returns two trees showing the pull request's own change,
// mergeBase to head, without carrying either commit's whole tree: both are
// tip's tree with exactly the paths the pull request changed set to their
// merge-base version (baseTree) or head version (headTree), a path absent on
// that side removed. Every other path is tip's, so content the target branch
// has since scrubbed and the pull request never touched is not exported.
func pullChangeTrees(ctx context.Context, repo, indexDir, tip, mergeBase, head string) (string, string, error) {
	raw, err := mergedTreeGit(ctx, repo, nil, nil, "diff-tree", "-r", "-z", "--no-renames", mergeBase, head)
	if err != nil {
		return "", "", fmt.Errorf("merged-tree upload: pull request change: %w", err)
	}
	// -z raw records are ":<old mode> <new mode> <old id> <new id> <status>"
	// then the path, each NUL-terminated; mode 0 and the zero id mark a side
	// where the path is absent, which --index-info reads as a removal.
	var baseInfo, headInfo bytes.Buffer
	fields := strings.Split(raw, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		meta := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(meta) != 5 {
			return "", "", fmt.Errorf("merged-tree upload: unexpected diff-tree record %q", fields[i])
		}
		path := fields[i+1]
		fmt.Fprintf(&baseInfo, "%s %s\t%s\x00", meta[0], meta[2], path)
		fmt.Fprintf(&headInfo, "%s %s\t%s\x00", meta[1], meta[3], path)
	}
	trees := make([]string, 0, 2)
	for _, side := range []struct {
		name string
		info *bytes.Buffer
	}{{"overlay-base", &baseInfo}, {"overlay-head", &headInfo}} {
		env := []string{"GIT_INDEX_FILE=" + filepath.Join(indexDir, side.name)}
		if _, err := mergedTreeGit(ctx, repo, env, nil, "read-tree", tip+"^{tree}"); err != nil {
			return "", "", fmt.Errorf("merged-tree upload: %s: %w", side.name, err)
		}
		if _, err := mergedTreeGit(ctx, repo, env, side.info, "update-index", "-z", "--index-info"); err != nil {
			return "", "", fmt.Errorf("merged-tree upload: %s: %w", side.name, err)
		}
		tree, err := mergedTreeGit(ctx, repo, env, nil, "write-tree")
		if err != nil {
			return "", "", fmt.Errorf("merged-tree upload: %s: %w", side.name, err)
		}
		trees = append(trees, firstLine(tree))
	}
	return trees[0], trees[1], nil
}

// headContained reports whether the target tip already contains HeadSHA.
func headContained(ctx context.Context, req MergedTreeRequest) (bool, error) {
	_, err := mergedTreeGit(ctx, req.Cache, nil, nil, "merge-base", "--is-ancestor", req.HeadSHA, req.BaseSHA)
	switch {
	case err == nil:
		return true, nil
	case isExitCode(err, 1):
		return false, nil
	default:
		return false, fmt.Errorf("merged-tree upload: ancestry: %w", err)
	}
}

// mergedTreeSubject returns the comparison base and the tree to review. An
// open pull request is merged into the target tip. An already merged one is
// its own head tree against the commit it branched from, which shows the pull
// request's change where a merge into the tip would show nothing:
//   - a head the tip contains (merge commit) is compared with the merge base
//     of its head and the first parent of the first-parent merge that brought
//     it in;
//   - otherwise (PostMerge, e.g. squash, with BaseSHA the target as it was
//     before the merge) with the merge base of the head and BaseSHA.
func mergedTreeSubject(ctx context.Context, req MergedTreeRequest, contained bool) (string, string, error) {
	if contained || req.PostMerge {
		before := req.BaseSHA
		if contained {
			path, err := mergedTreeGit(ctx, req.Cache, nil, nil, "rev-list", "--first-parent", "--ancestry-path", "--reverse", req.HeadSHA+".."+req.BaseSHA)
			if err != nil {
				return "", "", fmt.Errorf("merged-tree upload: find the merge of %s: %w", req.HeadSHA, err)
			}
			merge := firstLine(path)
			if merge == "" {
				return "", "", fmt.Errorf("merged-tree upload: %s is the target tip itself, so nothing shows where the pull request began; review it against its recorded base", req.HeadSHA)
			}
			before = merge + "^1"
		}
		mergeBase, err := mergedTreeGit(ctx, req.Cache, nil, nil, "merge-base", before, req.HeadSHA)
		if err != nil {
			return "", "", fmt.Errorf("merged-tree upload: merge base of merged pull request: %w", err)
		}
		if firstLine(mergeBase) == req.HeadSHA {
			return "", "", fmt.Errorf("merged-tree upload: %s was merged without a merge commit and no earlier base was given, so its change cannot be shown", req.HeadSHA)
		}
		headTree, err := mergedTreeGit(ctx, req.Cache, nil, nil, "rev-parse", req.HeadSHA+"^{tree}")
		if err != nil {
			return "", "", fmt.Errorf("merged-tree upload: head tree: %w", err)
		}
		return firstLine(mergeBase), firstLine(headTree), nil
	}
	merged, err := mergedTreeGit(ctx, req.Cache, nil, nil, "merge-tree", "--write-tree", "--no-messages", req.BaseSHA, req.HeadSHA)
	if err != nil {
		if isExitCode(err, 1) {
			return "", "", fmt.Errorf("%w: %s into %s", ErrMergedTreeConflict, req.HeadSHA, req.BaseSHA)
		}
		return "", "", fmt.Errorf("merged-tree upload: merge: %w", err)
	}
	return req.BaseSHA, firstLine(merged), nil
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

// mergedTreeGateWaitDelay bounds how long a finished or killed gate may hold
// its stderr pipe open through a surviving descendant.
const mergedTreeGateWaitDelay = 5 * time.Second

// runUploadGate runs the repository's gate on one exported commit. A missing
// command, a non-zero exit or a timeout refuses the upload. The gate runs in
// its own process group with a minimal environment: nothing of the daemon's
// environment reaches it, and a timeout kills the whole group.
func runUploadGate(ctx context.Context, command string, timeout time.Duration, gitDir, commit string) error {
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = mergedTreeGateWaitDelay
	stderr := &boundedBuffer{limit: mergedTreeGateStderrLimit}
	cmd.Stderr = stderr
	err := cmd.Run()
	if cmd.Process != nil {
		// Nothing the gate started may outlive it.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil {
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

// mergedTreeGateStderrLimit bounds what the daemon keeps of a gate's stderr:
// only its first line is reported, and a verbose gate must not grow daemon
// memory until its timeout.
const mergedTreeGateStderrLimit = 4096

// boundedBuffer keeps the first limit bytes written to it and discards the
// rest while reporting every write as complete, so the writer keeps draining.
type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }
