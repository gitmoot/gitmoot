package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mergedTreeCacheTestGit(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// #2861 round 2: a target branch renamed to a name below its old one keeps
// working. With raw branch paths, refs/gitmoot/base/release blocked creating
// refs/gitmoot/base/release/v2 and every later review of the new branch failed.
func TestMergedTreeBaseAnchorSurvivesABranchRenamedBelowItself(t *testing.T) {
	ctx := context.Background()
	cache := filepath.Join(t.TempDir(), "cache.git")
	if err := ensureMergedTreeCache(ctx, cache); err != nil {
		t.Fatal(err)
	}
	tree := mergedTreeCacheTestGit(t, cache, nil, "mktree")
	commit := mergedTreeCacheTestGit(t, cache, nil, "commit-tree", tree, "-m", "c")
	for _, branch := range []string{"release", "release/v2", "release-v2"} {
		if _, err := mergedTreeCacheGit(ctx, cache, "update-ref", mergedTreeBaseAnchor(branch), commit); err != nil {
			t.Fatalf("anchor for %q: %v", branch, err)
		}
	}
	if a, b := mergedTreeBaseAnchor("release/v2"), mergedTreeBaseAnchor("release-v2"); a == b {
		t.Fatalf("distinct branches share anchor %s", a)
	}
}

// The kept negotiation refs are bounded: per prefix, only the newest
// mergedTreeAnchorKeep refs by commit date survive, and none older than
// mergedTreeAnchorMaxAge.
func TestPruneMergedTreeNegotiationRefsBoundsEachPrefix(t *testing.T) {
	ctx := context.Background()
	cache := filepath.Join(t.TempDir(), "cache.git")
	if err := ensureMergedTreeCache(ctx, cache); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(2_000_000_000, 0)
	tree := mergedTreeCacheTestGit(t, cache, nil, "mktree")
	commitAt := func(at time.Time, n int) string {
		date := fmt.Sprintf("GIT_COMMITTER_DATE=%d +0000", at.Unix())
		return mergedTreeCacheTestGit(t, cache, []string{date}, "commit-tree", tree, "-m", fmt.Sprint(n))
	}
	total := mergedTreeAnchorKeep + 5
	for n := range total {
		// Pull n's head is n hours old, so the oldest five fall beyond the keep.
		mergedTreeCacheTestGit(t, cache, nil, "update-ref", fmt.Sprintf("%s%d", mergedTreePullAnchorPrefix, n), commitAt(now.Add(-time.Duration(n)*time.Hour), n))
	}
	fresh := commitAt(now.Add(-time.Hour), -1)
	stale := commitAt(now.Add(-mergedTreeAnchorMaxAge-time.Hour), -2)
	mergedTreeCacheTestGit(t, cache, nil, "update-ref", mergedTreeBaseAnchor("main"), fresh)
	mergedTreeCacheTestGit(t, cache, nil, "update-ref", mergedTreeBaseAnchor("old"), stale)

	if err := pruneMergedTreeNegotiationRefs(ctx, cache, now); err != nil {
		t.Fatal(err)
	}
	refs := mergedTreeCacheTestGit(t, cache, nil, "for-each-ref", "--format=%(refname)")
	for n := range total {
		ref := fmt.Sprintf("%s%d", mergedTreePullAnchorPrefix, n)
		if kept := strings.Contains(refs+"\n", ref+"\n"); kept != (n < mergedTreeAnchorKeep) {
			t.Fatalf("%s kept = %v, want only the newest %d pull refs", ref, kept, mergedTreeAnchorKeep)
		}
	}
	if !strings.Contains(refs, mergedTreeBaseAnchor("main")) || strings.Contains(refs, mergedTreeBaseAnchor("old")) {
		t.Fatalf("base anchors after prune:\n%s\nwant the fresh one kept and the stale one removed", refs)
	}
}
