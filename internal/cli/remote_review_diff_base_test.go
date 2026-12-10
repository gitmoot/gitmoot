package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

type diffBaseForgeStub struct{ pull github.PullRequest }

func (s diffBaseForgeStub) GetPullRequest(context.Context, github.Repository, int64) (github.PullRequest, error) {
	return s.pull, nil
}

func (s diffBaseForgeStub) ListCheckRunsForRef(context.Context, github.Repository, string) ([]github.PullRequestCheck, error) {
	return nil, nil
}

func (s diffBaseForgeStub) GetCombinedStatus(context.Context, github.Repository, string) (github.CombinedStatus, error) {
	return github.CombinedStatus{}, nil
}

// A queued review resolves its sandbox scope from origin/<base>. When the
// checkout's remote-tracking ref lags the real base branch, the merge base is
// an older commit and the sandbox diff silently grows to include changes that
// are already merged — the failure observed on 2026-09-18, where a review of
// PR #2231 was handed twenty files from unrelated prior work.
func TestRemoteReviewDiffBaseHEADRefreshesStaleBaseRef(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)

	origin := createDaemonWorkerGitCheckout(t, "main")
	runDaemonWorkerGit(t, origin, "remote", "remove", "origin")

	checkout := t.TempDir()
	runDaemonWorkerGit(t, checkout, "clone", origin, checkout)
	runDaemonWorkerGit(t, checkout, "config", "user.email", "gitmoot@example.com")
	runDaemonWorkerGit(t, checkout, "config", "user.name", "Gitmoot")

	// The base branch advances after the clone: this commit is already merged
	// and must NOT appear in the review scope.
	writeReviewBaseFile(t, origin, "already-merged.txt", "merged before the review\n")
	runDaemonWorkerGit(t, origin, "add", "-A")
	runDaemonWorkerGit(t, origin, "commit", "-m", "merged base commit")
	freshBase := gitOutputForTest(t, origin, "rev-parse", "HEAD")

	// The PR head branches off the fresh base.
	runDaemonWorkerGit(t, origin, "switch", "-c", "review-head")
	writeReviewBaseFile(t, origin, "under-review.txt", "the actual review subject\n")
	runDaemonWorkerGit(t, origin, "add", "-A")
	runDaemonWorkerGit(t, origin, "commit", "-m", "review head commit")
	head := gitOutputForTest(t, origin, "rev-parse", "HEAD")
	runDaemonWorkerGit(t, origin, "switch", "main")

	// The daemon has the head but a stale origin/main, exactly as a checkout
	// that fetched the PR ref alone would.
	runDaemonWorkerGit(t, checkout, "fetch", "origin", "review-head")
	staleBase := gitOutputForTest(t, checkout, "rev-parse", "origin/main")
	if staleBase == freshBase {
		t.Fatal("test setup failed to produce a stale origin/main")
	}

	const repo = "owner/repo"
	seedDaemonWorkerRepo(t, store, repo, checkout)
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo, Number: 2231, URL: "https://github.com/owner/repo/pull/2231",
		HeadBranch: "review-head", BaseBranch: "main", HeadSHA: head, State: "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest: %v", err)
	}

	payload, err := json.Marshal(workflow.JobPayload{
		Repo: repo, Branch: "review-head", PullRequest: 2231, HeadSHA: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	worker := defaultJobWorker(store, io.Discard)
	job := db.Job{ID: "review-stale-base", Agent: "reviewer", Type: "review", Payload: string(payload)}

	base, err := worker.remoteReviewDiffBaseHEAD(ctx, job, checkout)
	if err != nil {
		t.Fatalf("remoteReviewDiffBaseHEAD: %v", err)
	}
	if base != freshBase {
		t.Fatalf("review diff base = %s, want the refreshed base %s (stale ref was %s)", base, freshBase, staleBase)
	}

	// The scope the sandbox will show must be the PR's own change alone.
	changed := strings.Fields(gitOutputForTest(t, checkout, "diff", "--name-only", base, head))
	if len(changed) != 1 || changed[0] != "under-review.txt" {
		t.Fatalf("review scope = %v, want only under-review.txt", changed)
	}
}

// The forge is authoritative for a PR that the local watcher has never cached.
// A missing row must not prevent a valid exact-head review from reaching the
// remote sandbox, nor substitute an unverified local branch name for its base.
func TestRemoteReviewDiffBaseHEADUsesForgeOnCacheMiss(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	origin := createDaemonWorkerGitCheckout(t, "main")
	runDaemonWorkerGit(t, origin, "remote", "remove", "origin")
	base := gitOutputForTest(t, origin, "rev-parse", "HEAD")
	runDaemonWorkerGit(t, origin, "switch", "-c", "review-head")
	writeReviewBaseFile(t, origin, "under-review.txt", "review subject\n")
	runDaemonWorkerGit(t, origin, "add", "-A")
	runDaemonWorkerGit(t, origin, "commit", "-m", "review head")
	head := gitOutputForTest(t, origin, "rev-parse", "HEAD")
	runDaemonWorkerGit(t, origin, "switch", "main")

	checkout := t.TempDir()
	runDaemonWorkerGit(t, checkout, "clone", origin, checkout)
	runDaemonWorkerGit(t, checkout, "fetch", "origin", "review-head")
	const repo = "owner/repo"
	seedDaemonWorkerRepo(t, store, repo, checkout)
	payload, err := json.Marshal(workflow.JobPayload{Repo: repo, Branch: "review-head", PullRequest: 2211, HeadSHA: head})
	if err != nil {
		t.Fatal(err)
	}
	worker := defaultJobWorker(store, io.Discard)
	worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub {
		return diffBaseForgeStub{pull: github.PullRequest{BaseRef: "main", HeadSHA: head}}
	}
	job := db.Job{ID: "review-uncached-pr", Agent: "reviewer", Type: "review", Payload: string(payload)}
	resolved, err := worker.remoteReviewDiffBaseHEAD(ctx, job, checkout)
	if err != nil {
		t.Fatalf("uncached review diff base: %v", err)
	}
	if resolved != base {
		t.Fatalf("uncached review diff base = %s, want %s", resolved, base)
	}
	changed := strings.Fields(gitOutputForTest(t, checkout, "diff", "--name-only", resolved, head))
	if len(changed) != 1 || changed[0] != "under-review.txt" {
		t.Fatalf("uncached review scope = %v, want only under-review.txt", changed)
	}
	worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub {
		return diffBaseForgeStub{pull: github.PullRequest{BaseRef: "main", HeadSHA: base}}
	}
	if _, err := worker.remoteReviewDiffBaseHEAD(ctx, job, checkout); err == nil || !strings.Contains(err.Error(), "head moved") {
		t.Fatalf("moved uncached PR head should be refused, got %v", err)
	}
}

// Cached rows recorded without a base branch (seen for merged PRs) must fall
// back to the forge exactly like a cache miss, instead of failing the review.
func TestRemoteReviewDiffBaseHEADUsesForgeWhenCachedBaseIsEmpty(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	origin := createDaemonWorkerGitCheckout(t, "main")
	runDaemonWorkerGit(t, origin, "remote", "remove", "origin")
	base := gitOutputForTest(t, origin, "rev-parse", "HEAD")
	runDaemonWorkerGit(t, origin, "switch", "-c", "review-head")
	writeReviewBaseFile(t, origin, "under-review.txt", "review subject\n")
	runDaemonWorkerGit(t, origin, "add", "-A")
	runDaemonWorkerGit(t, origin, "commit", "-m", "review head")
	head := gitOutputForTest(t, origin, "rev-parse", "HEAD")
	runDaemonWorkerGit(t, origin, "switch", "main")

	checkout := t.TempDir()
	runDaemonWorkerGit(t, checkout, "clone", origin, checkout)
	runDaemonWorkerGit(t, checkout, "fetch", "origin", "review-head")
	const repo = "owner/repo"
	seedDaemonWorkerRepo(t, store, repo, checkout)
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo, Number: 95, HeadBranch: "review-head", BaseBranch: "", HeadSHA: head, State: "merged",
	}); err != nil {
		t.Fatalf("UpsertPullRequest: %v", err)
	}
	payload, err := json.Marshal(workflow.JobPayload{Repo: repo, Branch: "review-head", PullRequest: 95, HeadSHA: head})
	if err != nil {
		t.Fatal(err)
	}
	worker := defaultJobWorker(store, io.Discard)
	worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub {
		return diffBaseForgeStub{pull: github.PullRequest{BaseRef: "main", HeadSHA: head}}
	}
	job := db.Job{ID: "review-empty-cached-base", Agent: "reviewer", Type: "review", Payload: string(payload)}
	resolved, err := worker.remoteReviewDiffBaseHEAD(ctx, job, checkout)
	if err != nil {
		t.Fatalf("empty cached base: %v", err)
	}
	if resolved != base {
		t.Fatalf("empty cached base diff base = %s, want %s", resolved, base)
	}
}

// A re-review bounded to a prior head keeps that head, and never widens to the
// base branch.
func TestRemoteReviewDiffBaseHEADHonorsPriorReviewHead(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	checkout := createDaemonWorkerGitCheckout(t, "main")
	priorHead := gitOutputForTest(t, checkout, "rev-parse", "HEAD")
	writeReviewBaseFile(t, checkout, "round-two.txt", "second round\n")
	runDaemonWorkerGit(t, checkout, "add", "-A")
	runDaemonWorkerGit(t, checkout, "commit", "-m", "second round")
	head := gitOutputForTest(t, checkout, "rev-parse", "HEAD")

	const repo = "owner/repo"
	seedDaemonWorkerRepo(t, store, repo, checkout)
	payload, err := json.Marshal(workflow.JobPayload{
		Repo: repo, Branch: "main", PullRequest: 7, HeadSHA: head,
		ReviewScope: &workflow.ReviewScope{PreviousHeadSHA: priorHead},
	})
	if err != nil {
		t.Fatal(err)
	}
	worker := defaultJobWorker(store, io.Discard)
	job := db.Job{ID: "review-round-two", Agent: "reviewer", Type: "review", Payload: string(payload)}

	base, err := worker.remoteReviewDiffBaseHEAD(ctx, job, checkout)
	if err != nil {
		t.Fatalf("remoteReviewDiffBaseHEAD: %v", err)
	}
	if base != priorHead {
		t.Fatalf("review diff base = %s, want prior head %s", base, priorHead)
	}
}

// A base that is not an ancestor of the head cannot describe the review, and
// is refused rather than handed to the sandbox as a nonsense diff.
func TestRemoteReviewDiffBaseHEADRefusesUnrelatedBase(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	checkout := createDaemonWorkerGitCheckout(t, "main")
	head := gitOutputForTest(t, checkout, "rev-parse", "HEAD")
	runDaemonWorkerGit(t, checkout, "switch", "--orphan", "unrelated")
	writeReviewBaseFile(t, checkout, "unrelated.txt", "unrelated history\n")
	runDaemonWorkerGit(t, checkout, "add", "-A")
	runDaemonWorkerGit(t, checkout, "commit", "-m", "unrelated root")
	unrelated := gitOutputForTest(t, checkout, "rev-parse", "HEAD")

	const repo = "owner/repo"
	seedDaemonWorkerRepo(t, store, repo, checkout)
	payload, err := json.Marshal(workflow.JobPayload{
		Repo: repo, Branch: "main", PullRequest: 9, HeadSHA: head,
		ReviewScope: &workflow.ReviewScope{PreviousHeadSHA: unrelated},
	})
	if err != nil {
		t.Fatal(err)
	}
	worker := defaultJobWorker(store, io.Discard)
	job := db.Job{ID: "review-unrelated", Agent: "reviewer", Type: "review", Payload: string(payload)}

	if _, err := worker.remoteReviewDiffBaseHEAD(ctx, job, checkout); err == nil || !strings.Contains(err.Error(), "not an ancestor") {
		t.Fatalf("remoteReviewDiffBaseHEAD error = %v, want an ancestry refusal", err)
	}
}

// A PR merged with a true merge commit has its head inside the base branch,
// so merge-base(origin/<base>, head) is the head itself and the review used
// to receive an empty scope (#2327). The scope must be the PR's own change. A
// squash merge never puts the head into the base branch and keeps the fork
// point it always resolved to.
func TestRemoteReviewDiffBaseHEADScopesMergedPullRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		squash bool
	}{
		{name: "merge commit"},
		{name: "squash", squash: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := daemonWorkerStore(t)
			origin := createDaemonWorkerGitCheckout(t, "main")
			runDaemonWorkerGit(t, origin, "remote", "remove", "origin")
			forkPoint := gitOutputForTest(t, origin, "rev-parse", "HEAD")
			runDaemonWorkerGit(t, origin, "switch", "-c", "review-head")
			writeReviewBaseFile(t, origin, "under-review.txt", "review subject\n")
			runDaemonWorkerGit(t, origin, "add", "-A")
			runDaemonWorkerGit(t, origin, "commit", "-m", "review head")
			head := gitOutputForTest(t, origin, "rev-parse", "HEAD")
			runDaemonWorkerGit(t, origin, "switch", "main")
			// The base branch moves on while the PR is open, so the merge
			// commit's first parent is not the fork point.
			writeReviewBaseFile(t, origin, "base-moved.txt", "landed while the PR was open\n")
			runDaemonWorkerGit(t, origin, "add", "-A")
			runDaemonWorkerGit(t, origin, "commit", "-m", "base advances")
			if tc.squash {
				runDaemonWorkerGit(t, origin, "merge", "--squash", "review-head")
				runDaemonWorkerGit(t, origin, "commit", "-m", "Squash PR #95")
			} else {
				runDaemonWorkerGit(t, origin, "merge", "--no-ff", "-m", "Merge PR #95", "review-head")
			}
			mergeSHA := gitOutputForTest(t, origin, "rev-parse", "HEAD")

			checkout := t.TempDir()
			runDaemonWorkerGit(t, checkout, "clone", origin, checkout)
			runDaemonWorkerGit(t, checkout, "fetch", "origin", "review-head")
			const repo = "owner/repo"
			seedDaemonWorkerRepo(t, store, repo, checkout)
			if err := store.UpsertPullRequest(ctx, db.PullRequest{
				RepoFullName: repo, Number: 95, HeadBranch: "review-head", BaseBranch: "main", HeadSHA: head, State: "merged",
			}); err != nil {
				t.Fatalf("UpsertPullRequest: %v", err)
			}
			payload, err := json.Marshal(workflow.JobPayload{Repo: repo, Branch: "review-head", PullRequest: 95, HeadSHA: head})
			if err != nil {
				t.Fatal(err)
			}
			worker := defaultJobWorker(store, io.Discard)
			worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub {
				return diffBaseForgeStub{pull: github.PullRequest{
					BaseRef: "main", HeadSHA: head, Merged: true, MergedAt: "2026-10-05T00:00:00Z", MergeSHA: mergeSHA,
				}}
			}
			job := db.Job{ID: "review-merged-pr", Agent: "reviewer", Type: "review", Payload: string(payload)}

			resolved, err := worker.remoteReviewDiffBaseHEAD(ctx, job, checkout)
			if err != nil {
				t.Fatalf("merged PR diff base: %v", err)
			}
			if resolved != forkPoint {
				t.Fatalf("merged PR diff base = %s, want fork point %s (head %s)", resolved, forkPoint, head)
			}
			changed := strings.Fields(gitOutputForTest(t, checkout, "diff", "--name-only", resolved, head))
			if len(changed) != 1 || changed[0] != "under-review.txt" {
				t.Fatalf("merged PR review scope = %v, want only under-review.txt", changed)
			}
		})
	}
}

// Two reviews can refresh one repository's origin at the same moment, possibly
// from different daemon job runners, and git fails the loser with `cannot
// lock ref` (#2330). A lost ref-lock race is retried with a bounded backoff:
// a lock released within the budget lets the review through, and one held
// past it fails the review rather than retrying forever.
func TestRemoteReviewDiffBaseHEADRetriesOriginRefreshRefLockRace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		races   int
		wantErr bool
	}{
		{name: "lock released within the retry budget", races: 3},
		{name: "lock held past the retry budget", races: 100, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker, job, checkout, base := diffBaseRefreshFixture(t)
			state := installGitFetchShim(t, `
	echo fetch >> "$STATE/fetches"
	if [ "$(wc -l < "$STATE/fetches")" -le `+strconv.Itoa(tc.races)+` ]; then
		echo "error: cannot lock ref 'refs/remotes/origin/main': is at 1111111 but expected 2222222" >&2
		exit 1
	fi`)

			resolved, err := worker.remoteReviewDiffBaseHEAD(context.Background(), job, checkout)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "cannot lock ref") {
					t.Fatalf("diff base with a held ref lock = %q, %v; want the ref-lock failure", resolved, err)
				}
			} else if err != nil {
				t.Fatalf("diff base after ref-lock races: %v", err)
			} else if resolved != base {
				t.Fatalf("diff base = %s, want %s", resolved, base)
			}
			fetches, err := os.ReadFile(filepath.Join(state, "fetches"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(fetches), "fetch"); got != 4 {
				t.Fatalf("origin fetched %d times, want the first fetch and three retries", got)
			}
		})
	}
}

// Concurrent reviews of one repository must not run their origin refreshes at
// the same time, so they never race each other for the ref locks (#2330).
// Reviews run in separate linked worktrees of the registered checkout, which
// all share its refs/remotes/origin/*.
func TestRemoteReviewDiffBaseHEADSerializesConcurrentOriginRefreshes(t *testing.T) {
	worker, job, checkout, base := diffBaseRefreshFixture(t)
	worktrees := []string{checkout}
	for i := range 2 {
		worktree := filepath.Join(t.TempDir(), "review-"+strconv.Itoa(i))
		runDaemonWorkerGit(t, checkout, "worktree", "add", "--detach", worktree, "HEAD")
		worktrees = append(worktrees, worktree)
	}
	// A fetch that starts while another is in flight records the overlap and
	// fails the way git does when it loses the ref lock.
	state := installGitFetchShim(t, `
	if ! mkdir "$STATE/inflight" 2>/dev/null; then
		echo overlap >> "$STATE/overlaps"
		echo "error: cannot lock ref 'refs/remotes/origin/main': is at 1111111 but expected 2222222" >&2
		exit 1
	fi
	sleep 0.2
	"$REAL_GIT" "$@"
	status=$?
	rmdir "$STATE/inflight"
	exit $status`)

	reviews := append(worktrees, worktrees[1:]...)
	bases := make([]string, len(reviews))
	errs := make([]error, len(reviews))
	var wg sync.WaitGroup
	for i, dir := range reviews {
		wg.Go(func() {
			bases[i], errs[i] = worker.remoteReviewDiffBaseHEAD(context.Background(), job, dir)
		})
	}
	wg.Wait()
	for i := range reviews {
		if errs[i] != nil {
			t.Errorf("review %d in %s: %v", i, reviews[i], errs[i])
		} else if bases[i] != base {
			t.Errorf("review %d diff base = %s, want %s", i, bases[i], base)
		}
	}
	if overlaps, err := os.ReadFile(filepath.Join(state, "overlaps")); err == nil {
		t.Fatalf("%d origin refreshes overlapped another on the same repository", strings.Count(string(overlaps), "overlap"))
	}
}

// diffBaseRefreshFixture returns a worker and an open-PR review job whose diff
// base resolution refreshes origin, together with the base it resolves to.
func diffBaseRefreshFixture(t *testing.T) (jobWorker, db.Job, string, string) {
	t.Helper()
	store := daemonWorkerStore(t)
	origin := createDaemonWorkerGitCheckout(t, "main")
	runDaemonWorkerGit(t, origin, "remote", "remove", "origin")
	base := gitOutputForTest(t, origin, "rev-parse", "HEAD")
	runDaemonWorkerGit(t, origin, "switch", "-c", "review-head")
	writeReviewBaseFile(t, origin, "under-review.txt", "review subject\n")
	runDaemonWorkerGit(t, origin, "add", "-A")
	runDaemonWorkerGit(t, origin, "commit", "-m", "review head")
	head := gitOutputForTest(t, origin, "rev-parse", "HEAD")
	runDaemonWorkerGit(t, origin, "switch", "main")

	checkout := t.TempDir()
	runDaemonWorkerGit(t, checkout, "clone", origin, checkout)
	runDaemonWorkerGit(t, checkout, "fetch", "origin", "review-head")
	const repo = "owner/repo"
	seedDaemonWorkerRepo(t, store, repo, checkout)
	if err := store.UpsertPullRequest(context.Background(), db.PullRequest{
		RepoFullName: repo, Number: 2330, HeadBranch: "review-head", BaseBranch: "main", HeadSHA: head, State: "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest: %v", err)
	}
	payload, err := json.Marshal(workflow.JobPayload{Repo: repo, Branch: "review-head", PullRequest: 2330, HeadSHA: head})
	if err != nil {
		t.Fatal(err)
	}
	job := db.Job{ID: "review-origin-refresh", Agent: "reviewer", Type: "review", Payload: string(payload)}
	return defaultJobWorker(store, io.Discard), job, checkout, base
}

// installGitFetchShim puts a `git` wrapper first on PATH. It runs fetchBody
// for `git fetch`, then execs the real git unless fetchBody exited. The body
// sees $REAL_GIT and a scratch directory $STATE, which is returned.
func installGitFetchShim(t *testing.T, fetchBody string) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("find git: %v", err)
	}
	bin := t.TempDir()
	state := t.TempDir()
	script := "#!/bin/sh\nREAL_GIT='" + realGit + "'\nSTATE='" + state + "'\n" +
		"if [ \"$1\" = fetch ]; then" + fetchBody + "\nfi\nexec \"$REAL_GIT\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return state
}

func gitOutputForTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

func writeReviewBaseFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", name, err)
	}
}

// #3145: a Sandboxd review's diff base comes from its target branch, and the
// CI verdict that admitted it read that target's protection. The cached pull
// request row can lag a retarget, so an admitted review takes its target from
// the forge and is refused when that is no longer the admitted one, before
// the sandbox is provisioned.
func TestRemoteReviewDiffBaseHEADRefusesARetargetSinceAdmission(t *testing.T) {
	ctx := context.Background()
	origin := createDaemonWorkerGitCheckout(t, "main")
	runDaemonWorkerGit(t, origin, "remote", "remove", "origin")
	mainTip := gitOutputForTest(t, origin, "rev-parse", "HEAD")
	runDaemonWorkerGit(t, origin, "switch", "-c", "release")
	writeReviewBaseFile(t, origin, "release.txt", "release only\n")
	runDaemonWorkerGit(t, origin, "add", "-A")
	runDaemonWorkerGit(t, origin, "commit", "-m", "release commit")
	releaseTip := gitOutputForTest(t, origin, "rev-parse", "HEAD")
	runDaemonWorkerGit(t, origin, "switch", "-c", "review-head")
	writeReviewBaseFile(t, origin, "under-review.txt", "review subject\n")
	runDaemonWorkerGit(t, origin, "add", "-A")
	runDaemonWorkerGit(t, origin, "commit", "-m", "review head")
	head := gitOutputForTest(t, origin, "rev-parse", "HEAD")
	runDaemonWorkerGit(t, origin, "switch", "main")

	checkout := t.TempDir()
	runDaemonWorkerGit(t, checkout, "clone", origin, checkout)
	runDaemonWorkerGit(t, checkout, "fetch", "origin", "review-head")
	const repo = "owner/repo"
	for name, tc := range map[string]struct {
		admitted, forge string
		// scoped: a follow-up review whose scope is frozen at mainTip; the
		// admitted target is still checked before that scope is used.
		scoped bool
		want   string // the diff base; "" wants the retarget refused
	}{
		"the admitted target":                               {admitted: "main", forge: "main", want: mainTip},
		"a retarget the cached row has not seen":            {admitted: "main", forge: "release"},
		"a target admitted after the cached row went stale": {admitted: "release", forge: "release", want: releaseTip},
		"a frozen scope on the admitted target":             {admitted: "main", forge: "main", scoped: true, want: mainTip},
		"a retarget under a frozen scope":                   {admitted: "main", forge: "release", scoped: true},
	} {
		t.Run(name, func(t *testing.T) {
			store := daemonWorkerStore(t)
			seedDaemonWorkerRepo(t, store, repo, checkout)
			if err := store.UpsertPullRequest(ctx, db.PullRequest{
				RepoFullName: repo, Number: 3145, URL: "https://github.com/owner/repo/pull/3145",
				HeadBranch: "review-head", BaseBranch: "main", HeadSHA: head, State: "open",
			}); err != nil {
				t.Fatalf("UpsertPullRequest: %v", err)
			}
			worker := defaultJobWorker(store, io.Discard)
			request := workflow.JobPayload{Repo: repo, Branch: "review-head", PullRequest: 3145, HeadSHA: head}
			if tc.scoped {
				request.ReviewScope = &workflow.ReviewScope{PreviousHeadSHA: mainTip}
			}
			payload, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			job := db.Job{ID: "review-retargeted", Agent: "reviewer", Type: "review", Payload: string(payload)}
			worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub {
				return diffBaseForgeStub{pull: github.PullRequest{BaseRef: tc.forge, HeadSHA: head}}
			}
			base, err := worker.remoteReviewDiffBaseHEAD(withRemoteReviewAdmittedBase(ctx, tc.admitted), job, checkout)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "retargeted from "+tc.admitted+" to "+tc.forge) {
					t.Fatalf("diff base = %s, %v; want the retarget refused", base, err)
				}
				return
			}
			if err != nil || base != tc.want {
				t.Fatalf("diff base = %s, %v; want %s", base, err, tc.want)
			}
		})
	}
}
