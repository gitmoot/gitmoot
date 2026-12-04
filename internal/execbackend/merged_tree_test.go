package execbackend

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func mergedTreeTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mergedTreeFixture is a host cache holding main and a pull request branched
// before main moved: main later scrubbed a line the branch still carries in
// its own history, and both trees hold an excluded output/ file.
type mergedTreeFixture struct {
	cache, main, head, scrubbedOld string
}

func newMergedTreeFixture(t *testing.T) mergedTreeFixture {
	t.Helper()
	work := filepath.Join(t.TempDir(), "work")
	mergedTreeTestGit(t, filepath.Dir(work), "init", "-q", "-b", "main", work)
	writeTestFile(t, work, "data/deals.csv", "id,counterparty\n1,Old Name\n")
	writeTestFile(t, work, "output/map.csv", "published\n")
	writeTestFile(t, work, "sub/output/keep.txt", "kept\n")
	mergedTreeTestGit(t, work, "add", "-A")
	mergedTreeTestGit(t, work, "commit", "-qm", "base")
	scrubbedOld := mergedTreeTestGit(t, work, "rev-parse", "HEAD:data/deals.csv")
	mergedTreeTestGit(t, work, "checkout", "-qb", "pr")
	writeTestFile(t, work, "src/feature.py", "print('pr')\n")
	mergedTreeTestGit(t, work, "add", "-A")
	mergedTreeTestGit(t, work, "commit", "-qm", "pr")
	head := mergedTreeTestGit(t, work, "rev-parse", "HEAD")
	mergedTreeTestGit(t, work, "checkout", "-q", "main")
	writeTestFile(t, work, "data/deals.csv", "id,counterparty\n1,unknown\n")
	writeTestFile(t, work, "output/map.csv", "published again\n")
	mergedTreeTestGit(t, work, "commit", "-qam", "scrub")
	main := mergedTreeTestGit(t, work, "rev-parse", "HEAD")
	cache := filepath.Join(t.TempDir(), "cache.git")
	mergedTreeTestGit(t, filepath.Dir(cache), "clone", "-q", "--bare", "--no-local", work, cache)
	mergedTreeTestGit(t, cache, "fetch", "-q", work, head)
	return mergedTreeFixture{cache: cache, main: main, head: head, scrubbedOld: scrubbedOld}
}

func TestBuildMergedTreeUploadsOnlyParentlessFilteredCommits(t *testing.T) {
	f := newMergedTreeFixture(t)
	exportRoot := t.TempDir()
	source, err := BuildMergedTree(context.Background(), MergedTreeRequest{
		Cache: f.cache, BaseSHA: f.main, HeadSHA: f.head, Exclude: []string{"output/"}, ExportRoot: exportRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if source.PullHead != f.head || source.MainSHA != f.main {
		t.Fatalf("source = %+v, want the pull head and main recorded", source)
	}
	objects := strings.Split(mergedTreeTestGit(t, source.History, "cat-file", "--batch-all-objects", "--batch-check=%(objecttype) %(objectname)"), "\n")
	var commits []string
	for _, object := range objects {
		kind, id, _ := strings.Cut(object, " ")
		if kind == "commit" {
			commits = append(commits, id)
		}
		if id == f.scrubbedOld {
			t.Fatalf("export holds the scrubbed blob %s from the branch's own history", id)
		}
	}
	slices.Sort(commits)
	want := []string{source.Base, source.Head, source.ChangeBase, source.ChangeHead}
	slices.Sort(want)
	if !slices.Equal(commits, want) {
		t.Fatalf("export commits = %v, want exactly %v", commits, want)
	}
	for _, commit := range commits {
		if parents := mergedTreeTestGit(t, source.History, "rev-list", "--parents", "-n1", commit); parents != commit {
			t.Fatalf("commit %s has parents: %q", commit, parents)
		}
		files := mergedTreeTestGit(t, source.History, "ls-tree", "-r", "--name-only", commit)
		if strings.Contains("\n"+files, "\noutput/") || !strings.Contains(files, "sub/output/keep.txt") {
			t.Fatalf("commit %s files = %q, want root output/ removed and sub/output/ kept", commit, files)
		}
	}
	if diff := mergedTreeTestGit(t, source.History, "diff", "--name-only", source.Base, source.Head); diff != "src/feature.py" {
		t.Fatalf("diff base..merged = %q, want exactly the pull request's change", diff)
	}
	if line := mergedTreeTestGit(t, source.History, "show", source.Head+":data/deals.csv"); !strings.Contains(line, "unknown") {
		t.Fatalf("merged tree deals.csv = %q, want main's scrubbed line", line)
	}
	if diff := mergedTreeTestGit(t, source.History, "diff", "--name-only", source.ChangeBase, source.ChangeHead); diff != "src/feature.py" {
		t.Fatalf("diff of the pull request's own comparison = %q, want exactly its change", diff)
	}
	// The pull request never touched deals.csv, so its own comparison shows
	// main's scrubbed version, never the one in the branch's history.
	for _, commit := range []string{source.ChangeBase, source.ChangeHead} {
		if line := mergedTreeTestGit(t, source.History, "show", commit+":data/deals.csv"); !strings.Contains(line, "unknown") {
			t.Fatalf("pull request comparison %s deals.csv = %q, want main's scrubbed line", commit, line)
		}
	}
}

// #2861 round 2: a scoped review selects its files from the pull request's
// own comparison. When the target branch independently made one of the pull
// request's changes, the merge comparison no longer shows that file, but the
// pull request's own comparison still does, with additions and deletions.
func TestBuildMergedTreeKeepsThePullRequestsOwnComparison(t *testing.T) {
	work := filepath.Join(t.TempDir(), "work")
	mergedTreeTestGit(t, filepath.Dir(work), "init", "-q", "-b", "main", work)
	writeTestFile(t, work, "a.txt", "a old\n")
	writeTestFile(t, work, "b.txt", "b old\n")
	writeTestFile(t, work, "gone.txt", "removed by the pull request\n")
	mergedTreeTestGit(t, work, "add", "-A")
	mergedTreeTestGit(t, work, "commit", "-qm", "base")
	mergedTreeTestGit(t, work, "checkout", "-qb", "pr")
	writeTestFile(t, work, "a.txt", "a new\n")
	writeTestFile(t, work, "b.txt", "b new\n")
	writeTestFile(t, work, "dir/added.txt", "added\n")
	mergedTreeTestGit(t, work, "rm", "-q", "gone.txt")
	mergedTreeTestGit(t, work, "add", "-A")
	mergedTreeTestGit(t, work, "commit", "-qm", "pr")
	head := mergedTreeTestGit(t, work, "rev-parse", "HEAD")
	mergedTreeTestGit(t, work, "checkout", "-q", "main")
	writeTestFile(t, work, "a.txt", "a new\n")
	writeTestFile(t, work, "main.txt", "main only\n")
	mergedTreeTestGit(t, work, "add", "-A")
	mergedTreeTestGit(t, work, "commit", "-qm", "main picks up a.txt")
	main := mergedTreeTestGit(t, work, "rev-parse", "HEAD")

	source, err := BuildMergedTree(context.Background(), MergedTreeRequest{Cache: work, BaseSHA: main, HeadSHA: head, ExportRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	names := func(from, to string) string {
		return strings.Join(strings.Fields(mergedTreeTestGit(t, source.History, "diff", "--name-only", from, to)), " ")
	}
	if got := names(source.Base, source.Head); got != "b.txt dir/added.txt gone.txt" {
		t.Fatalf("merge comparison = %q, want a.txt absent: the target already has it", got)
	}
	if got := names(source.ChangeBase, source.ChangeHead); got != "a.txt b.txt dir/added.txt gone.txt" {
		t.Fatalf("pull request comparison = %q, want every path the pull request changed", got)
	}
	if got := mergedTreeTestGit(t, source.History, "show", source.ChangeBase+":a.txt"); got != "a old" {
		t.Fatalf("pull request base a.txt = %q, want its merge-base version", got)
	}
	if got := mergedTreeTestGit(t, source.History, "show", source.ChangeHead+":main.txt"); got != "main only" {
		t.Fatalf("pull request head main.txt = %q, want the target tip's untouched path", got)
	}
}

func TestBuildMergedTreeRefusesAConflict(t *testing.T) {
	f := newMergedTreeFixture(t)
	work := filepath.Join(t.TempDir(), "conflict")
	mergedTreeTestGit(t, filepath.Dir(work), "clone", "-q", "--no-local", f.cache, work)
	mergedTreeTestGit(t, work, "checkout", "-q", "-b", "c", f.head)
	writeTestFile(t, work, "data/deals.csv", "id,counterparty\n1,Different\n")
	mergedTreeTestGit(t, work, "commit", "-qam", "conflict")
	conflicting := mergedTreeTestGit(t, work, "rev-parse", "HEAD")
	mergedTreeTestGit(t, f.cache, "fetch", "-q", work, conflicting)
	exportRoot := t.TempDir()
	_, err := BuildMergedTree(context.Background(), MergedTreeRequest{Cache: f.cache, BaseSHA: f.main, HeadSHA: conflicting, ExportRoot: exportRoot})
	if !errors.Is(err, ErrMergedTreeConflict) {
		t.Fatalf("err = %v, want ErrMergedTreeConflict", err)
	}
	if _, statErr := os.Stat(filepath.Join(exportRoot, "history.git")); !os.IsNotExist(statErr) {
		t.Fatalf("a conflict left an export behind: %v", statErr)
	}
}

func TestBuildMergedTreeRunsTheGateBeforeExporting(t *testing.T) {
	f := newMergedTreeFixture(t)
	dir := t.TempDir()
	record := filepath.Join(dir, "gate.log")
	gate := filepath.Join(dir, "gate.sh")
	script := "#!/bin/sh\nprintf '%s %s\\n' \"$GIT_DIR\" \"$1\" >> " + record + "\n" +
		"git show \"$1:data/deals.csv\" | grep -q unknown || { echo 'counterparty not scrubbed' >&2; exit 3; }\n"
	if err := os.WriteFile(gate, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	source, err := BuildMergedTree(context.Background(), MergedTreeRequest{
		Cache: f.cache, BaseSHA: f.main, HeadSHA: f.head, GateCommand: gate, ExportRoot: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(record)
	if want := strings.Join([]string{f.cache + " " + source.Head, f.cache + " " + source.Base, f.cache + " " + source.ChangeHead, f.cache + " " + source.ChangeBase}, "\n"); err != nil || strings.TrimSpace(string(got)) != want {
		t.Fatalf("gate saw %q (%v), want GIT_DIR=%s with $1 each exported commit: merged, base, then the pull request's head and base:\n%s", got, err, f.cache, want)
	}

	// The branch's own tip still has the old line; merged alone it fails the gate.
	exportRoot := t.TempDir()
	_, err = BuildMergedTree(context.Background(), MergedTreeRequest{
		Cache: f.cache, BaseSHA: f.head + "^", HeadSHA: f.head, GateCommand: gate, ExportRoot: exportRoot,
	})
	if err == nil || !strings.Contains(err.Error(), "counterparty not scrubbed") || !strings.Contains(err.Error(), "nothing was uploaded") {
		t.Fatalf("err = %v, want the gate's refusal", err)
	}
	if _, statErr := os.Stat(filepath.Join(exportRoot, "history.git")); !os.IsNotExist(statErr) {
		t.Fatalf("a refused gate left an export behind: %v", statErr)
	}
}

// The export carries the base commit too, so the gate must pass it: a pull
// request that scrubs a line on its own branch passes on the merged tree, while
// the base it is compared with still holds the line.
func TestBuildMergedTreeGatesTheExportedBaseToo(t *testing.T) {
	f := newMergedTreeFixture(t)
	work := filepath.Join(t.TempDir(), "fix")
	mergedTreeTestGit(t, filepath.Dir(work), "clone", "-q", "--no-local", f.cache, work)
	mergedTreeTestGit(t, work, "checkout", "-q", "-b", "fix", f.head)
	writeTestFile(t, work, "data/deals.csv", "id,counterparty\n1,unknown\n")
	mergedTreeTestGit(t, work, "commit", "-qam", "scrub on the branch")
	fixing := mergedTreeTestGit(t, work, "rev-parse", "HEAD")
	mergedTreeTestGit(t, f.cache, "fetch", "-q", work, fixing)
	gate := filepath.Join(t.TempDir(), "gate.sh")
	script := "#!/bin/sh\ngit show \"$1:data/deals.csv\" | grep -q unknown || { echo \"$1 not scrubbed\" >&2; exit 3; }\n"
	if err := os.WriteFile(gate, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	exportRoot := t.TempDir()
	_, err := BuildMergedTree(context.Background(), MergedTreeRequest{
		Cache: f.cache, BaseSHA: f.head, HeadSHA: fixing, GateCommand: gate, ExportRoot: exportRoot,
	})
	if err == nil || !strings.Contains(err.Error(), "not scrubbed") {
		t.Fatalf("err = %v, want the gate to refuse the unscrubbed base", err)
	}
	if _, statErr := os.Stat(filepath.Join(exportRoot, "history.git")); !os.IsNotExist(statErr) {
		t.Fatalf("a refused base left an export behind: %v", statErr)
	}
}

// A merged pull request reviewed after the merge shows its own change: merged
// again into a tip that already holds it, the diff would be empty.
func TestBuildMergedTreeShowsAMergedPullRequestAgainstItsMergeBase(t *testing.T) {
	f := newMergedTreeFixture(t)
	forkPoint := mergedTreeTestGit(t, f.cache, "merge-base", f.main, f.head)
	work := filepath.Join(t.TempDir(), "merged")
	mergedTreeTestGit(t, filepath.Dir(work), "clone", "-q", "--no-local", f.cache, work)
	mergedTreeTestGit(t, work, "checkout", "-q", "main")
	mergedTreeTestGit(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--no-ff", "-m", "merge pr", f.head)
	mergeTip := mergedTreeTestGit(t, work, "rev-parse", "HEAD")
	mergedTreeTestGit(t, work, "checkout", "-q", "-b", "squash", f.main)
	mergedTreeTestGit(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--squash", f.head)
	mergedTreeTestGit(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "squash pr")
	squashTip := mergedTreeTestGit(t, work, "rev-parse", "HEAD")
	mergedTreeTestGit(t, f.cache, "fetch", "-q", work, mergeTip, squashTip)

	for name, req := range map[string]MergedTreeRequest{
		"merge commit, inferred": {BaseSHA: mergeTip},
		"squash, marked":         {BaseSHA: squashTip, PostMerge: true},
	} {
		req.Cache, req.HeadSHA, req.Exclude, req.ExportRoot = f.cache, f.head, []string{"output/"}, t.TempDir()
		source, err := BuildMergedTree(context.Background(), req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if source.MainSHA != forkPoint {
			t.Fatalf("%s: compared with %s, want the merge base %s", name, source.MainSHA, forkPoint)
		}
		if diff := mergedTreeTestGit(t, source.History, "diff", "--name-only", source.Base, source.Head); diff != "src/feature.py" {
			t.Fatalf("%s: diff = %q, want the pull request's own change", name, diff)
		}
	}
}

// A gate that leaves a descendant holding its stderr open is bounded: the
// upload fails closed shortly after the gate exits, not when the descendant
// does, and the descendant does not outlive the gate.
func TestBuildMergedTreeGateCannotHoldTheUploadOpen(t *testing.T) {
	f := newMergedTreeFixture(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	gate := filepath.Join(dir, "gate.sh")
	script := "#!/bin/sh\nsleep 60 >&2 &\necho $! > " + pidFile + "\nexit 0\n"
	if err := os.WriteFile(gate, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err := BuildMergedTree(context.Background(), MergedTreeRequest{
		Cache: f.cache, BaseSHA: f.main, HeadSHA: f.head, GateCommand: gate, GateTimeout: time.Minute, ExportRoot: t.TempDir(),
	})
	if err == nil {
		t.Fatal("a gate whose descendant held stderr open was accepted")
	}
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Fatalf("the upload waited %s on the gate's descendant", elapsed)
	}
	raw, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatal(readErr)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if convErr != nil {
		t.Fatal(convErr)
	}
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("the gate's descendant %d is still running", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestNormalizeUploadExclude(t *testing.T) {
	for entry, want := range map[string]string{"output/": "output", " a/b ": " a/b ", " ": " ", "a//b/": "a/b", "./x": "x"} {
		if got, err := NormalizeUploadExclude(entry); err != nil || got != want {
			t.Fatalf("NormalizeUploadExclude(%q) = %q, %v; want %q", entry, got, err, want)
		}
	}
	for _, entry := range []string{"", "/output", ".", "..", "../x", "a/../.."} {
		if got, err := NormalizeUploadExclude(entry); err == nil {
			t.Fatalf("NormalizeUploadExclude(%q) = %q, want an error", entry, got)
		}
	}
}

// Seeded property check: the filtered tree holds exactly the entries of the
// source tree that no exclude covers, with their blobs unchanged.
func TestFilterUploadTreeKeepsExactlyTheUnexcludedEntries(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "p.git")
	mergedTreeTestGit(t, filepath.Dir(repo), "init", "-q", "--bare", repo)
	blob := func(content string) string {
		cmd := exec.Command("git", "-C", repo, "hash-object", "-w", "--stdin")
		cmd.Stdin = strings.NewReader(content)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	segments := []string{"output", "out", "data", "sub", "a.txt", "output.csv", "x"}
	rng := rand.New(rand.NewPCG(2861, 7))
	ctx := context.Background()
	for round := range 200 {
		entries := map[string]string{}
		for range 1 + rng.IntN(8) {
			depth := 1 + rng.IntN(3)
			parts := make([]string, depth)
			for i := range parts {
				parts[i] = segments[rng.IntN(len(segments))]
			}
			parts[depth-1] += fmt.Sprintf("-%d", rng.IntN(3))
			entries[strings.Join(parts, "/")] = ""
		}
		// A path cannot be both a file and a directory in one tree.
		var listing strings.Builder
		var paths []string
		for p := range entries {
			conflict := false
			for q := range entries {
				if q != p && strings.HasPrefix(q, p+"/") {
					conflict = true
				}
			}
			if !conflict {
				paths = append(paths, p)
			}
		}
		slices.Sort(paths)
		want := map[string]string{}
		exclude := []string{segments[rng.IntN(len(segments))]}
		if rng.IntN(2) == 0 {
			exclude = append(exclude, segments[rng.IntN(len(segments))]+"/"+segments[rng.IntN(len(segments))])
		}
		for _, p := range paths {
			id := blob(p)
			fmt.Fprintf(&listing, "100644 blob %s\t%s\x00", id, p)
			if !uploadPathExcluded(p, exclude) {
				want[p] = id
			}
		}
		index := filepath.Join(t.TempDir(), "src-index")
		cmd := exec.Command("git", "-C", repo, "update-index", "-z", "--index-info")
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index)
		cmd.Stdin = strings.NewReader(listing.String())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("round %d: build source tree: %v\n%s", round, err, out)
		}
		writeTree := exec.Command("git", "-C", repo, "write-tree")
		writeTree.Env = append(os.Environ(), "GIT_INDEX_FILE="+index)
		source, err := writeTree.Output()
		if err != nil {
			t.Fatal(err)
		}
		filtered, err := filterUploadTree(ctx, repo, filepath.Join(t.TempDir(), "idx"), strings.TrimSpace(string(source)), exclude)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		got := map[string]string{}
		if listed := mergedTreeTestGit(t, repo, "ls-tree", "-r", filtered); listed != "" {
			for _, line := range strings.Split(listed, "\n") {
				meta, p, _ := strings.Cut(line, "\t")
				fields := strings.Fields(meta)
				got[p] = fields[2]
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("round %d exclude %q: filtered = %v, want %v", round, exclude, got, want)
		}
	}
}

// #2861 round 2: the daemon keeps a bounded prefix of a gate's stderr. A gate
// that writes far more still drains to exit, and the refusal names its first
// line.
func TestUploadGateStderrIsBounded(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "gate.sh")
	script := "#!/bin/sh\necho 'first line of the refusal' >&2\nhead -c 8388608 /dev/zero | tr '\\0' x >&2\nexit 4\n"
	if err := os.WriteFile(gate, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	err := runUploadGate(context.Background(), gate, time.Minute, t.TempDir(), "commit")
	if err == nil || !strings.Contains(err.Error(), "first line of the refusal") {
		t.Fatalf("err = %v, want the gate's first stderr line", err)
	}
	if len(err.Error()) > 2*mergedTreeGateStderrLimit {
		t.Fatalf("refusal is %d bytes, want it bounded", len(err.Error()))
	}
	buffer := &boundedBuffer{limit: 8}
	for range 3 {
		if n, err := buffer.Write([]byte("0123456")); n != 7 || err != nil {
			t.Fatalf("Write = %d, %v; want every byte accepted", n, err)
		}
	}
	if got := buffer.String(); got != "01234560" {
		t.Fatalf("kept %q, want the first 8 bytes only", got)
	}
}
