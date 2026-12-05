package reviewcarry

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

type repo struct {
	t   *testing.T
	dir string
}

func newRepo(t *testing.T) repo {
	t.Helper()
	r := repo{t: t, dir: filepath.Join(t.TempDir(), "r")}
	r.git("init", "-q", "-b", "main", r.dir)
	r.write("a.txt", lines(1, 20))
	r.write("b.txt", "b\n")
	r.commit("base")
	return r
}

func lines(from, to int) string {
	var b strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

func (r repo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.dir}, args...)...)
	if args[0] == "init" {
		cmd = exec.Command("git", args...)
	}
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// gitMayFail runs git and reports whether it succeeded.
func (r repo) gitMayFail(args ...string) bool {
	cmd := exec.Command("git", append([]string{"-C", r.dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	return cmd.Run() == nil
}

func (r repo) write(name, content string) {
	r.t.Helper()
	path := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r repo) replaceLine(name string, n int, text string) {
	r.t.Helper()
	data, err := os.ReadFile(filepath.Join(r.dir, name))
	if err != nil {
		r.t.Fatal(err)
	}
	all := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	all[n-1] = text
	r.write(name, strings.Join(all, "\n")+"\n")
}

func (r repo) commit(message string) string {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", message)
	return r.git("rev-parse", "HEAD")
}

func (r repo) mergeMain(message string) string {
	r.t.Helper()
	r.git("merge", "-q", "--no-ff", "-m", message, "main")
	return r.git("rev-parse", "HEAD")
}

func (r repo) check(prev, head string) (Evidence, error) {
	r.t.Helper()
	return Check(context.Background(), filepath.Join(r.dir, ".git"), prev, head, r.git("rev-parse", "main"))
}

func requireNotCarried(t *testing.T, err error, reason string) {
	t.Helper()
	var not NotCarriedError
	if !errors.As(err, &not) || !strings.Contains(not.Reason, reason) {
		t.Fatalf("err = %v, want not carried because %q", err, reason)
	}
}

// prBranch makes the pull request's reviewed head: one own change on a.txt.
func prBranch(r repo) string {
	r.git("checkout", "-q", "-b", "pr")
	r.replaceLine("a.txt", 15, "pr change")
	return r.commit("pr change")
}

// mainMoves commits an unrelated change on main and returns to the branch.
func mainMoves(r repo, file, content string) {
	r.git("checkout", "-q", "main")
	r.write(file, content)
	r.commit("main moves")
	r.git("checkout", "-q", "pr")
}

func TestCarriesAcrossACleanMergeOfMain(t *testing.T) {
	r := newRepo(t)
	prev := prBranch(r)
	mainMoves(r, "c.txt", "from main\n")
	head := r.mergeMain("merge main")
	evidence, err := r.check(prev, head)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.DiffID == "" || !slices.Equal(evidence.Merges, []string{head}) {
		t.Fatalf("evidence = %+v, want a diff id and the one merge %s", evidence, head)
	}
	if line := evidence.Line("job-1"); !strings.Contains(line, "carried from job-1 at "+prev) || !strings.Contains(line, evidence.DiffID) {
		t.Fatalf("line = %q", line)
	}
}

// A gitlink change is the pull request's own change whatever diff.submodule
// the repository sets: two different gitlink bumps never share a diff id,
// and a gitlink-only pull request still carries across a clean merge of main.
func TestGitlinkChangeIsComparedUnderDiffSubmoduleLog(t *testing.T) {
	r := newRepo(t)
	r.git("config", "diff.submodule", "log")
	r.git("checkout", "-q", "-b", "pr")
	r.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",sub")
	r.git("commit", "-q", "-m", "bump sub")
	prev := r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "-b", "other", "main")
	r.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("2", 40)+",sub")
	r.git("commit", "-q", "-m", "other bump")
	other := r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "pr")

	gitDir := filepath.Join(r.dir, ".git")
	main := r.git("rev-parse", "main")
	prevID, err := ownDiffID(context.Background(), gitDir, prev, main)
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := ownDiffID(context.Background(), gitDir, other, main)
	if err != nil {
		t.Fatal(err)
	}
	if prevID == "" || prevID == otherID {
		t.Fatalf("diff ids %q and %q: two different gitlink bumps must differ", prevID, otherID)
	}

	mainMoves(r, "c.txt", "from main\n")
	head := r.mergeMain("merge main")
	evidence, err := r.check(prev, head)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.DiffID != prevID {
		t.Fatalf("carried diff id %q, want %q", evidence.DiffID, prevID)
	}
}

func TestDoesNotCarryAnOwnCommit(t *testing.T) {
	r := newRepo(t)
	prev := prBranch(r)
	mainMoves(r, "c.txt", "from main\n")
	r.mergeMain("merge main")
	r.write("d.txt", "own\n")
	head := r.commit("own change after the merge")
	_, err := r.check(prev, head)
	requireNotCarried(t, err, "commit(s) of its own")
}

func TestDoesNotCarryAConflictResolution(t *testing.T) {
	r := newRepo(t)
	prev := prBranch(r)
	r.git("checkout", "-q", "main")
	r.replaceLine("a.txt", 15, "main change")
	r.commit("main conflicts")
	r.git("checkout", "-q", "pr")
	if r.gitMayFail("merge", "-q", "--no-ff", "-m", "merge main", "main") {
		t.Fatal("fixture: the merge did not conflict")
	}
	r.replaceLine("a.txt", 15, "pr change")
	head := r.commit("merge main, keeping the pr line")
	_, err := r.check(prev, head)
	requireNotCarried(t, err, "resolved a conflict")
}

func TestDoesNotCarryAMergeEditedByHand(t *testing.T) {
	r := newRepo(t)
	prev := prBranch(r)
	mainMoves(r, "c.txt", "from main\n")
	r.git("merge", "-q", "--no-ff", "--no-commit", "main")
	r.write("b.txt", "edited inside the merge\n")
	head := r.commit("merge main with an edit")
	_, err := r.check(prev, head)
	requireNotCarried(t, err, "edited during the merge")
}

func TestDoesNotCarryAMergeOfAnotherBranch(t *testing.T) {
	r := newRepo(t)
	prev := prBranch(r)
	r.git("checkout", "-q", "-b", "other", "main")
	r.write("other.txt", "other\n")
	r.commit("other branch")
	r.git("checkout", "-q", "pr")
	r.git("merge", "-q", "--no-ff", "-m", "merge other", "other")
	head := r.git("rev-parse", "HEAD")
	_, err := r.check(prev, head)
	// The other branch's commits are on neither main nor the reviewed head,
	// so they count as the pull request's own: refused before the merge's
	// second parent is even examined.
	requireNotCarried(t, err, "commit(s) of its own")
}

func TestDoesNotCarryRewrittenHistory(t *testing.T) {
	r := newRepo(t)
	prev := prBranch(r)
	r.git("commit", "-q", "--amend", "-m", "pr change, reworded")
	head := r.git("rev-parse", "HEAD")
	_, err := r.check(prev, head)
	requireNotCarried(t, err, "does not extend")
}

// Main changing lines inside the pull request's diff context changes its own
// diff even though the merge is clean: a fresh review, by design.
func TestDoesNotCarryWhenMainChangesTheDiffContext(t *testing.T) {
	r := newRepo(t)
	prev := prBranch(r)
	r.git("checkout", "-q", "main")
	r.replaceLine("a.txt", 13, "main changed nearby")
	r.commit("main nearby")
	r.git("checkout", "-q", "pr")
	head := r.mergeMain("merge main")
	_, err := r.check(prev, head)
	requireNotCarried(t, err, "own diff changed")
}

// Whitespace is part of the change: main removing one space from a line in
// the own diff's context (`mode == "dry run"` becoming `mode == "dryrun"`)
// merges cleanly, yet the reviewed code now reads differently, so the verdict
// does not carry. git patch-id would call both diffs the same.
func TestDoesNotCarryAWhitespaceChangeInTheContext(t *testing.T) {
	r := newRepo(t)
	r.replaceLine("a.txt", 13, `if mode == "dry run":`)
	r.commit("condition")
	prev := prBranch(r)
	r.git("checkout", "-q", "main")
	r.replaceLine("a.txt", 13, `if mode == "dryrun":`)
	r.commit("main drops a space")
	r.git("checkout", "-q", "pr")
	head := r.mergeMain("merge main")
	_, err := r.check(prev, head)
	requireNotCarried(t, err, "own diff changed")
}

// Seeded property check: across random histories of own edits, main edits
// and merges of main into the branch, a carry is granted only when the branch
// added no commit of its own and its own diff reads the same, line for line.
func TestCarryOnlyWhenTheOwnChangeIsUnchanged(t *testing.T) {
	var carried atomic.Int32
	t.Run("cases", func(t *testing.T) {
		for i := 0; i < 200; i++ {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				rng := rand.New(rand.NewPCG(2853, uint64(i)))
				r := newRepo(t)
				prev := prBranch(r)
				ownAfter := false
				for step := rng.IntN(4); step >= 0; step-- {
					switch rng.IntN(5) {
					case 0: // main edits a separate file
						mainMoves(r, fmt.Sprintf("m%d.txt", rng.IntN(3)), fmt.Sprintf("main %d\n", rng.IntN(1000)))
					case 1: // main edits a.txt somewhere
						line := 1 + rng.IntN(20)
						if line == 15 {
							line = 2
						}
						r.git("checkout", "-q", "main")
						r.replaceLine("a.txt", line, fmt.Sprintf("main %d", rng.IntN(1000)))
						r.commit("main a")
						r.git("checkout", "-q", "pr")
					case 2: // merge main if it merges cleanly
						if !r.gitMayFail("merge", "-q", "--no-ff", "-m", "merge main", "main") {
							r.git("merge", "--abort")
						}
					case 3: // an own commit
						r.write(fmt.Sprintf("own%d.txt", rng.IntN(3)), fmt.Sprintf("own %d\n", rng.IntN(1000)))
						r.commit("own")
						ownAfter = true
					case 4: // main changes only the whitespace of an a.txt line
						line := 1 + rng.IntN(20)
						if line == 15 {
							line = 16
						}
						r.git("checkout", "-q", "main")
						r.replaceLine("a.txt", line, fmt.Sprintf("line%d", line))
						r.commit("main whitespace")
						r.git("checkout", "-q", "pr")
					}
				}
				head := r.git("rev-parse", "HEAD")
				base := r.git("rev-parse", "main")
				_, err := Check(context.Background(), filepath.Join(r.dir, ".git"), prev, head, base)
				var not NotCarriedError
				switch {
				case err == nil:
					carried.Add(1)
					if ownAfter {
						t.Fatal("carried although the branch added an own commit")
					}
					if a, b := ownDiffLines(r, prev, base), ownDiffLines(r, head, base); a != b {
						t.Fatalf("carried although the own diff changed:\n%s\n---\n%s", a, b)
					}
				case errors.As(err, &not):
				default:
					t.Fatal(err)
				}
			})
		}
	})
	if carried.Load() == 0 {
		t.Fatal("no case carried: the generator never exercised a carry")
	}
}

// ownDiffLines is the pull request's own diff without index and hunk headers:
// what a reviewer reads, independent of line numbers.
func ownDiffLines(r repo, commit, base string) string {
	mergeBase := r.git("merge-base", commit, base)
	var kept []string
	for _, line := range strings.Split(r.git("diff", mergeBase, commit), "\n") {
		if strings.HasPrefix(line, "index ") || strings.HasPrefix(line, "@@") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}
