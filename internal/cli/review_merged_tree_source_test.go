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

// #2861 rounds 2 and 3: a target branch renamed to a name below its old one,
// or a long valid branch name, keeps working. Raw branch paths let
// refs/gitmoot/base/release block refs/gitmoot/base/release/v2, and a
// hex-encoded name doubled a 128-byte branch past the file name limit.
func TestMergedTreeBaseAnchorSurvivesRenamesAndLongNames(t *testing.T) {
	ctx := context.Background()
	cache := filepath.Join(t.TempDir(), "cache.git")
	if err := ensureMergedTreeCache(ctx, cache); err != nil {
		t.Fatal(err)
	}
	tree := mergedTreeCacheTestGit(t, cache, nil, "mktree")
	commit := mergedTreeCacheTestGit(t, cache, nil, "commit-tree", tree, "-m", "c")
	long := strings.Repeat("feature-", 16) + "x/" + strings.Repeat("y", 120)
	for _, branch := range []string{"release", "release/v2", "release-v2", long} {
		if err := keepMergedTreeAnchor(ctx, cache, mergedTreeBaseAnchor(branch), commit); err != nil {
			t.Fatalf("anchor for %q: %v", branch, err)
		}
	}
	if a, b := mergedTreeBaseAnchor("release/v2"), mergedTreeBaseAnchor("release-v2"); a == b {
		t.Fatalf("distinct branches share anchor %s", a)
	}
}

// #2868: a merged stacked pull request whose target branch was deleted after
// the merge still fetches, because the merged mode needs only the head and the
// recorded base. An open one still fetches the live target tip.
func TestMergedTreeFetchSurvivesADeletedTargetBranch(t *testing.T) {
	ctx := context.Background()
	origin := filepath.Join(t.TempDir(), "origin")
	mergedTreeCacheTestGit(t, filepath.Dir(origin), nil, "init", "--quiet", "-b", "main", origin)
	mergedTreeCacheTestGit(t, origin, nil, "config", "uploadpack.allowAnySHA1InWant", "true")
	mergedTreeCacheTestGit(t, origin, nil, "commit", "--quiet", "--allow-empty", "-m", "base")
	mergedTreeCacheTestGit(t, origin, nil, "checkout", "--quiet", "-b", "stack")
	mergedTreeCacheTestGit(t, origin, nil, "commit", "--quiet", "--allow-empty", "-m", "parent pr")
	recordedBase := mergedTreeCacheTestGit(t, origin, nil, "rev-parse", "HEAD")
	mergedTreeCacheTestGit(t, origin, nil, "checkout", "--quiet", "-b", "child")
	mergedTreeCacheTestGit(t, origin, nil, "commit", "--quiet", "--allow-empty", "-m", "child pr")
	head := mergedTreeCacheTestGit(t, origin, nil, "rev-parse", "HEAD")
	mergedTreeCacheTestGit(t, origin, nil, "checkout", "--quiet", "main")
	mergedTreeCacheTestGit(t, origin, nil, "branch", "--quiet", "-D", "stack")

	fetch := func(merged bool) (string, error) {
		cache := filepath.Join(t.TempDir(), "cache.git")
		if err := ensureMergedTreeCache(ctx, cache); err != nil {
			t.Fatal(err)
		}
		jobRefs := "refs/gitmoot/jobs/j"
		refspecs, baseRef, err := mergedTreeFetchRefspecs(jobRefs, "stack", head, recordedBase, merged)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mergedTreeCacheGit(ctx, cache, append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", origin}, refspecs...)...); err != nil {
			return "", err
		}
		return mergedTreeCacheGit(ctx, cache, "rev-parse", "--verify", baseRef+"^{commit}")
	}
	base, err := fetch(true)
	if err != nil {
		t.Fatalf("merged fetch with the target branch deleted: %v", err)
	}
	if base != recordedBase {
		t.Fatalf("merged base = %s, want the recorded base %s", base, recordedBase)
	}
	if _, err := fetch(false); err == nil {
		t.Fatal("open fetch of a deleted target branch succeeded; want the live tip to be required")
	}
	if _, _, err := mergedTreeFetchRefspecs("refs/gitmoot/jobs/j", "stack", head, "", true); err == nil {
		t.Fatal("merged pull request with no recorded base built refspecs; want a refusal, not the remote's default branch")
	}
}

// #2861 round 3: a pull request whose head is old by commit date but was
// reviewed now keeps its negotiation ref: the anchor records when the cache
// last used it, and its history stays advertised through the stamp's parent.
func TestMergedTreeAnchorAgesByLastUse(t *testing.T) {
	ctx := context.Background()
	cache := filepath.Join(t.TempDir(), "cache.git")
	if err := ensureMergedTreeCache(ctx, cache); err != nil {
		t.Fatal(err)
	}
	tree := mergedTreeCacheTestGit(t, cache, nil, "mktree")
	old := fmt.Sprintf("GIT_COMMITTER_DATE=%d +0000", time.Now().Add(-2*mergedTreeAnchorMaxAge).Unix())
	head := mergedTreeCacheTestGit(t, cache, []string{old}, "commit-tree", tree, "-m", "old head")
	used := mergedTreePullAnchorPrefix + "1"
	// #2865 round 4: an inherited committer date must not back-date the stamp.
	t.Setenv("GIT_COMMITTER_DATE", fmt.Sprintf("%d +0000", time.Now().Add(-2*mergedTreeAnchorMaxAge).Unix()))
	if err := keepMergedTreeAnchor(ctx, cache, used, head); err != nil {
		t.Fatal(err)
	}
	unused := mergedTreePullAnchorPrefix + "2"
	mergedTreeCacheTestGit(t, cache, nil, "update-ref", unused, head)
	if err := pruneMergedTreeNegotiationRefs(ctx, cache, time.Now()); err != nil {
		t.Fatal(err)
	}
	refs := mergedTreeCacheTestGit(t, cache, nil, "for-each-ref", "--format=%(refname)")
	if !strings.Contains(refs+"\n", used+"\n") || strings.Contains(refs+"\n", unused+"\n") {
		t.Fatalf("refs after prune:\n%s\nwant the just-used anchor kept and the unused old one removed", refs)
	}
	if parent := mergedTreeCacheTestGit(t, cache, nil, "rev-parse", used+"^1"); parent != head {
		t.Fatalf("anchor parent = %s, want the reviewed head %s", parent, head)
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
