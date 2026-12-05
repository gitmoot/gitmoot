// Package reviewcarry decides whether a review verdict given at one head of a
// pull request still stands at a later head (#2853). It stands only when the
// later head adds nothing of the pull request's own and the target branch
// changed nothing the pull request changes: every path the pull request
// changes holds the same object, with the same mode, at both heads and at
// both merge bases, and it changes no other path. That is a comparison of
// tree entries, not of diff text, so no diff setting, context width, hunk
// heading or whitespace rule can make two different changes read the same.
// Every commit between the two heads that is not on the target branch must
// also be a merge of the target branch that git resolves on its own, with no
// conflict and no hand edit in the merge. Anything else, including any git
// error, means a fresh review. CI at the later head is the merge gate's
// concern, not this one's.
package reviewcarry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Evidence records why a verdict carries from Prev to Head.
type Evidence struct {
	Prev, Head, Base string
	// ChangeID identifies the pull request's own change, equal at both
	// heads: a SHA-256 of `git diff-tree --raw` from the merge base, which
	// lists every changed path with its old and new mode and object id.
	ChangeID string
	// Merges are the target-branch merges between the heads.
	Merges []string
}

// Line is the one-line record of the carry, kept with the carried verdict.
func (e Evidence) Line(fromJob string) string {
	return fmt.Sprintf("carried from %s at %s: own change %s unchanged, its files untouched on the target branch; base merge clean (%s) (#2853)",
		fromJob, e.Prev, e.ChangeID, strings.Join(e.Merges, ", "))
}

// NotCarriedError explains why a verdict does not carry. It is the expected
// outcome whenever the pull request changed, not a failure.
type NotCarriedError struct{ Reason string }

func (e NotCarriedError) Error() string { return "verdict does not carry: " + e.Reason }

func notCarried(format string, args ...any) error {
	return NotCarriedError{Reason: fmt.Sprintf(format, args...)}
}

// Check decides whether the verdict at prev carries to head, given base, the
// current tip of the target branch. gitDir is a repository holding all three
// commits and their history.
func Check(ctx context.Context, gitDir, prev, head, base string) (Evidence, error) {
	prev, head, base = strings.ToLower(strings.TrimSpace(prev)), strings.ToLower(strings.TrimSpace(head)), strings.ToLower(strings.TrimSpace(base))
	if prev == "" || head == "" || base == "" {
		return Evidence{}, errors.New("reviewcarry: prev, head and base are required")
	}
	if prev == head {
		return Evidence{}, notCarried("the head did not move")
	}
	if ok, err := isAncestor(ctx, gitDir, prev, head); err != nil {
		return Evidence{}, err
	} else if !ok {
		return Evidence{}, notCarried("%s does not extend the reviewed head %s (rewritten history)", head, prev)
	}
	own, err := git(ctx, gitDir, "rev-list", "--no-merges", prev+".."+head, "^"+base)
	if err != nil {
		return Evidence{}, err
	}
	if commits := strings.Fields(own); len(commits) > 0 {
		return Evidence{}, notCarried("the pull request added %d commit(s) of its own since %s, first %s", len(commits), prev, commits[0])
	}
	listed, err := git(ctx, gitDir, "rev-list", "--merges", "--parents", prev+".."+head, "^"+base)
	if err != nil {
		return Evidence{}, err
	}
	var merges []string
	for _, line := range strings.Split(strings.TrimSpace(listed), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		merge := fields[0]
		if len(fields) != 3 {
			return Evidence{}, notCarried("%s is an octopus merge", merge)
		}
		if err := checkCleanBaseMerge(ctx, gitDir, merge, fields[1], fields[2], base); err != nil {
			return Evidence{}, err
		}
		merges = append(merges, merge)
	}
	if len(merges) == 0 {
		return Evidence{}, notCarried("no merge of the target branch between %s and %s", prev, head)
	}
	prevID, err := ownChangeID(ctx, gitDir, prev, base)
	if err != nil {
		return Evidence{}, err
	}
	headID, err := ownChangeID(ctx, gitDir, head, base)
	if err != nil {
		return Evidence{}, err
	}
	if prevID == "" {
		return Evidence{}, notCarried("the reviewed head %s has no change of its own against the target branch", prev)
	}
	if prevID != headID {
		return Evidence{}, notCarried("the pull request's own change or a file it changes moved (change %s at %s, %s at %s)", prevID, prev, headID, head)
	}
	return Evidence{Prev: prev, Head: head, Base: base, ChangeID: prevID, Merges: merges}, nil
}

// checkCleanBaseMerge requires merge to bring in the target branch and to hold
// exactly the tree git's own merge of its parents produces.
func checkCleanBaseMerge(ctx context.Context, gitDir, merge, first, second, base string) error {
	if ok, err := isAncestor(ctx, gitDir, second, base); err != nil {
		return err
	} else if !ok {
		return notCarried("%s merges %s, which is not on the target branch", merge, second)
	}
	result, err := git(ctx, gitDir, "merge-tree", "--write-tree", "--no-messages", first, second)
	if err != nil {
		if exitCode(err) == 1 {
			return notCarried("%s resolved a conflict", merge)
		}
		return err
	}
	tree, err := git(ctx, gitDir, "rev-parse", merge+"^{tree}")
	if err != nil {
		return err
	}
	if firstLine(result) != firstLine(tree) {
		return notCarried("%s differs from git's own merge of its parents (edited during the merge)", merge)
	}
	return nil
}

// ownChangeID identifies commit's change against its merge base with base:
// the pull request's own change. It hashes `git diff-tree -r --raw` output,
// which names each changed path with its old and new mode and full object
// id. Two heads share an id only when they change the same paths from the
// same objects to the same objects, so the target branch touching a changed
// file in any way, whitespace and lines far from the change included, gives
// a different id. diff-tree's raw output prints no text, so neither the
// repository's diff settings (context width, textconv, drivers) nor its
// attributes can shape it; renames are off and submodules are compared by
// their gitlink ids. A criss-cross history with several merge bases has no
// single own change and gets a fresh review. An empty change has no id.
func ownChangeID(ctx context.Context, gitDir, commit, base string) (string, error) {
	mergeBases, err := git(ctx, gitDir, "merge-base", "--all", commit, base)
	if err != nil {
		return "", err
	}
	if fields := strings.Fields(mergeBases); len(fields) != 1 {
		return "", notCarried("%s and the target branch have %d merge bases", commit, len(fields))
	}
	raw, err := git(ctx, gitDir, "diff-tree", "-r", "-z", "--raw", "--no-abbrev", "--no-renames", "--ignore-submodules=none", firstLine(mergeBases), commit)
	if err != nil {
		return "", err
	}
	if raw == "" {
		return "", nil
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:]), nil
}

func isAncestor(ctx context.Context, gitDir, ancestor, descendant string) (bool, error) {
	_, err := git(ctx, gitDir, "merge-base", "--is-ancestor", ancestor, descendant)
	switch {
	case err == nil:
		return true, nil
	case exitCode(err) == 1:
		return false, nil
	default:
		return false, err
	}
}

// GitDir resolves the repository directory Check reads for a checkout, which
// may be a linked worktree whose .git is a file.
func GitDir(ctx context.Context, checkout string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", checkout, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return "", fmt.Errorf("reviewcarry: resolve the repository of %s: %w", checkout, err)
	}
	return firstLine(string(out)), nil
}

// Fetch makes commits present in gitDir, fetching them from origin only when
// one is missing. It runs with the caller's git configuration, because a
// private remote needs its credential helper; Check alone runs isolated.
func Fetch(ctx context.Context, gitDir string, commits ...string) error {
	missing := false
	for _, commit := range commits {
		if _, err := git(ctx, gitDir, "cat-file", "-e", strings.TrimSpace(commit)+"^{commit}"); err != nil {
			missing = true
			break
		}
	}
	if !missing {
		return nil
	}
	args := append([]string{"--git-dir", gitDir, "fetch", "--no-tags", "--quiet", "origin"}, commits...)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return gitError{args: []string{"fetch"}, err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	return nil
}

func git(ctx context.Context, gitDir string, args ...string) (string, error) {
	return gitWithInput(ctx, gitDir, "", args...)
}

// gitWithInput runs git against gitDir isolated from system and user
// configuration, so no diff driver, textconv or alias changes the answer.
func gitWithInput(ctx context.Context, gitDir, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir", gitDir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", gitError{args: args, err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	return string(out), nil
}

type gitError struct {
	args   []string
	err    error
	stderr string
}

func (e gitError) Error() string {
	return fmt.Sprintf("git %s: %v: %s", e.args[0], e.err, e.stderr)
}

func (e gitError) Unwrap() error { return e.err }

func exitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func firstLine(value string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(value), "\n")
	return strings.TrimSpace(line)
}
