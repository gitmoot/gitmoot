package remote

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/execbackend"
)

// #2861: a merged-tree review lands on the host-built merged commit, tracking
// the host-built base, with nothing of the pull request's own history and
// none of the excluded paths.
func TestRemoteSyncInMergedTreeChecksOutMergeTrackingBase(t *testing.T) {
	source := testSourceRepo(t)
	testGit(t, source, "add", "-A")
	testGit(t, source, "commit", "-q", "-m", "base")
	testGit(t, source, "switch", "-q", "-c", "pr")
	testWriteFile(t, source, "pr.txt", []byte("pr change\n"), 0o644)
	testWriteFile(t, source, "output/secret.txt", []byte("excluded\n"), 0o644)
	testGit(t, source, "add", "-A")
	testGit(t, source, "commit", "-q", "-m", "pr change")
	prHead := strings.TrimSpace(testGit(t, source, "rev-parse", "HEAD"))
	testGit(t, source, "switch", "-q", "-")
	testWriteFile(t, source, "main.txt", []byte("main moved\n"), 0o644)
	testGit(t, source, "add", "-A")
	testGit(t, source, "commit", "-q", "-m", "main moved")
	mainTip := strings.TrimSpace(testGit(t, source, "rev-parse", "HEAD"))

	merged, err := execbackend.BuildMergedTree(context.Background(), execbackend.MergedTreeRequest{
		Cache: source, BaseSHA: mainTip, HeadSHA: prHead, Exclude: []string{"output/"},
		ExportRoot: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}

	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "review-job", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.SyncIn(context.Background(), instance, execbackend.Materials{SourceWorktree: source, MergedTree: &merged}); err == nil {
		t.Fatal("SyncIn accepted a merged tree together with a host worktree")
	}
	if err := backend.SyncIn(context.Background(), instance, execbackend.Materials{MergedTree: &merged}); err != nil {
		t.Fatal(err)
	}

	if got := strings.TrimSpace(testGit(t, harness.workspace, "rev-parse", "HEAD")); got != merged.Head || instance.BaseHEAD != merged.Head {
		t.Fatalf("instance HEAD = %s BaseHEAD = %s, want merged commit %s", got, instance.BaseHEAD, merged.Head)
	}
	if got := strings.TrimSpace(testGit(t, harness.workspace, "rev-parse", "@{upstream}")); got != merged.Base {
		t.Fatalf("instance @{upstream} = %s, want merged base %s", got, merged.Base)
	}
	changed := strings.Fields(testGit(t, harness.workspace, "diff", "--name-only", "@{upstream}", "HEAD", "--"))
	if want := []string{"pr.txt"}; !reflect.DeepEqual(changed, want) {
		t.Fatalf("merged-tree review diff files = %v, want %v", changed, want)
	}
	if _, err := os.Stat(filepath.Join(harness.workspace, "main.txt")); err != nil {
		t.Fatalf("merged workspace lacks the target branch's change: %v", err)
	}
	if _, err := os.Stat(filepath.Join(harness.workspace, "output")); !os.IsNotExist(err) {
		t.Fatalf("merged workspace carries the excluded path: %v", err)
	}
	// The pull request's own comparison, the one a scoped review selected
	// its files from, is pinned beside the merge comparison.
	for branch, want := range map[string]string{"gitmoot-pr-base": merged.ChangeBase, "gitmoot-pr-head": merged.ChangeHead} {
		if got := strings.TrimSpace(testGit(t, harness.workspace, "rev-parse", branch)); got != want {
			t.Fatalf("%s = %s, want %s", branch, got, want)
		}
	}
	if got := strings.Fields(testGit(t, harness.workspace, "diff", "--name-only", "gitmoot-pr-base", "gitmoot-pr-head", "--")); !reflect.DeepEqual(got, []string{"pr.txt"}) {
		t.Fatalf("pull request comparison files = %v, want [pr.txt]", got)
	}
	if err := exec.Command("git", "-C", harness.workspace, "cat-file", "-e", prHead+"^{commit}").Run(); err == nil {
		t.Fatalf("merged workspace holds the pull request's own commit %s", prHead)
	}
}
