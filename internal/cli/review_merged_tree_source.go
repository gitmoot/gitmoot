package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/github"
)

// mergedTreeGateTimeout bounds a repository's upload gate command.
const mergedTreeGateTimeout = 2 * time.Minute

// mergedTreeReviewSourceFor returns the merged-tree upload of a review whose
// routing chose checks_upload = "merged-tree", or nil for every other review.
// The routed payload decides, not a fresh configuration read: a merged-tree
// review is built only under the exact upload policy it was routed with, and
// is refused, never moved to a GitHub-fetching source, when its repository's
// configured policy no longer is that policy. The gate and exclusions run
// from the configuration, so a payload alone can never name a host command.
func (w jobWorker) mergedTreeReviewSourceFor(ctx context.Context, job db.Job) (*execbackend.MergedTreeSource, func(), error) {
	payload, err := daemonJobPayload(job)
	if err != nil {
		return nil, nil, err
	}
	if payload.ReviewChecksUpload != config.ReviewChecksUploadMergedTree {
		return nil, nil, nil
	}
	paths, err := w.configPaths()
	if err != nil {
		return nil, nil, err
	}
	route, routed, err := loadReviewChecksRoute(paths, payload.Repo)
	if err != nil {
		return nil, nil, err
	}
	if !routed || !uploadPolicyMatches(payload, route.ReviewChecksRoute) {
		return nil, nil, uploadPolicyChangedError(payload.Repo)
	}
	return w.prepareMergedTreeReviewSource(ctx, job, route.ReviewChecksRoute)
}

// prepareMergedTreeReviewSource builds the #2861 upload of a review whose
// repository sets checks_upload = "merged-tree": the pull request's head
// merged into the current tip of its target branch, and that tip, as two
// parentless commits without the excluded paths, after the repository's gate
// passed. The objects come from a host cache under the gitmoot home; the
// instance never fetches from GitHub. cleanup removes the export and must run
// once the instance is synced.
func (w jobWorker) prepareMergedTreeReviewSource(ctx context.Context, job db.Job, route config.ReviewChecksRoute) (*execbackend.MergedTreeSource, func(), error) {
	payload, err := daemonJobPayload(job)
	if err != nil {
		return nil, nil, err
	}
	repo, err := github.ParseRepository(payload.Repo)
	if err != nil {
		return nil, nil, err
	}
	head := strings.ToLower(strings.TrimSpace(payload.HeadSHA))
	if payload.PullRequest <= 0 || head == "" {
		return nil, nil, errors.New("merged-tree upload requires a pull request and exact head")
	}
	if err := dispatchHeadSHAError(head); err != nil {
		return nil, nil, err
	}
	runner, err := jobSubprocessRunnerForBackend(execbackend.Remote)
	if err != nil {
		return nil, nil, err
	}
	pull, err := w.remoteReviewAdmissionClient("", runner).GetPullRequest(ctx, repo, int64(payload.PullRequest))
	if err != nil {
		return nil, nil, fmt.Errorf("read merged-tree upload subject: %w", err)
	}
	baseRef := strings.TrimSpace(pull.BaseRef)
	if baseRef == "" {
		return nil, nil, errors.New("merged-tree upload: pull request has no target branch")
	}
	if err := remoteReviewRetargetedSinceAdmission(ctx, baseRef); err != nil {
		return nil, nil, fmt.Errorf("merged-tree upload: %w", err)
	}
	paths, err := w.configPaths()
	if err != nil {
		return nil, nil, err
	}
	sources := filepath.Join(paths.Home, "review-sources")
	cache := filepath.Join(sources, repo.Owner, repo.Name+".git")
	if err := ensureMergedTreeCache(ctx, cache); err != nil {
		return nil, nil, err
	}
	// Job-scoped refs let reviews of one repository fetch into the cache at
	// the same time; the objects outlive the refs, the refs do not. Kept
	// negotiation refs, one per target branch and one per pull request,
	// anchor the next fetch so only new history is transferred; they expire
	// (pruneMergedTreeNegotiationRefs) so the cache cannot grow without bound.
	jobRefs := "refs/gitmoot/jobs/" + job.ID
	anchor := mergedTreeBaseAnchor(baseRef)
	pullAnchor := fmt.Sprintf("%s%d", mergedTreePullAnchorPrefix, payload.PullRequest)
	defer func() {
		cleanupCtx := context.WithoutCancel(ctx)
		_, _ = mergedTreeCacheGit(cleanupCtx, cache, "update-ref", "-d", jobRefs+"/base")
		_, _ = mergedTreeCacheGit(cleanupCtx, cache, "update-ref", "-d", jobRefs+"/head")
		_, _ = mergedTreeCacheGit(cleanupCtx, cache, "update-ref", "-d", jobRefs+"/recorded-base")
		_ = pruneMergedTreeNegotiationRefs(cleanupCtx, cache, time.Now())
		// Reclaims packs once enough accumulate. Objects only a finished
		// job's refs held stay until gc's prune expiry, so a concurrent job's
		// objects are never pruned under it.
		_, _ = mergedTreeCacheGit(cleanupCtx, cache, "-c", "gc.auto=6700", "-c", "gc.autoDetach=false", "gc", "--auto", "--quiet")
	}()
	// A merged pull request is compared with the target as GitHub recorded it
	// before the merge, so its own change shows whatever the merge style.
	merged := payload.PostMergeReview || pull.Merged || strings.TrimSpace(pull.MergedAt) != ""
	recordedBase := strings.ToLower(strings.TrimSpace(pull.BaseSHA))
	refspecs, baseJobRef, err := mergedTreeFetchRefspecs(jobRefs, baseRef, head, recordedBase, merged)
	if err != nil {
		return nil, nil, err
	}
	if _, err := mergedTreeCacheGit(ctx, cache, append([]string{"-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential",
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "https://github.com/" + repo.FullName() + ".git"}, refspecs...)...); err != nil {
		return nil, nil, fmt.Errorf("merged-tree upload: fetch %s: %w", strings.Join(refspecs, " "), err)
	}
	base, err := mergedTreeCacheGit(ctx, cache, "rev-parse", "--verify", baseJobRef+"^{commit}")
	if err != nil {
		return nil, nil, fmt.Errorf("merged-tree upload: resolve the base of %s: %w", baseRef, err)
	}
	for ref, commit := range map[string]string{anchor: base, pullAnchor: head} {
		if err := keepMergedTreeAnchor(ctx, cache, ref, commit); err != nil {
			return nil, nil, err
		}
	}
	exportRoot, err := os.MkdirTemp(sources, "export-")
	if err != nil {
		return nil, nil, fmt.Errorf("merged-tree upload: export directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(exportRoot) }
	source, err := execbackend.BuildMergedTree(ctx, execbackend.MergedTreeRequest{
		Cache: cache, BaseSHA: base, HeadSHA: head, Exclude: route.UploadExclude,
		GateCommand: route.UploadGateCommand, GateTimeout: mergedTreeGateTimeout, ExportRoot: exportRoot,
		PostMerge: merged,
	})
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return &source, cleanup, nil
}

// mergedTreeFetchRefspecs names exactly the commits the selected mode compares
// (#2868) and the job ref the base lands in. A merged pull request compares
// with its recorded base, so the live target branch is not fetched: a stacked
// pull request whose target branch was deleted after the merge still has a
// reconstructible review while its head and recorded base exist. An open one
// compares with the target branch's current tip. A merged pull request with
// no recorded base is refused: an empty source in a refspec fetches the
// remote's default branch, which would compare against the wrong tree.
func mergedTreeFetchRefspecs(jobRefs, baseRef, head, recordedBase string, merged bool) ([]string, string, error) {
	refspecs := []string{"+" + head + ":" + jobRefs + "/head"}
	if merged {
		if recordedBase == "" {
			return nil, "", errors.New("merged-tree upload: merged pull request has no recorded base")
		}
		if err := dispatchHeadSHAError(recordedBase); err != nil {
			return nil, "", fmt.Errorf("merged-tree upload: merged pull request has no recorded base: %w", err)
		}
		return append(refspecs, "+"+recordedBase+":"+jobRefs+"/recorded-base"), jobRefs + "/recorded-base", nil
	}
	return append(refspecs, "+refs/heads/"+baseRef+":"+jobRefs+"/base"), jobRefs + "/base", nil
}

func ensureMergedTreeCache(ctx context.Context, cache string) error {
	if _, err := os.Stat(filepath.Join(cache, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(cache), 0o700); err != nil {
		return fmt.Errorf("merged-tree upload: cache directory: %w", err)
	}
	if _, err := mergedTreeCacheGit(ctx, filepath.Dir(cache), "init", "--quiet", "--bare", "--template=", cache); err != nil {
		return fmt.Errorf("merged-tree upload: create cache: %w", err)
	}
	return nil
}

// Negotiation refs a merged-tree cache keeps between jobs (#2861).
const (
	mergedTreeBaseAnchorPrefix = "refs/gitmoot/base/"
	mergedTreePullAnchorPrefix = "refs/gitmoot/pulls/"
	// mergedTreeAnchorKeep and mergedTreeAnchorMaxAge bound each prefix: the
	// most recently used refs are kept, and none unused for longer than the
	// age.
	mergedTreeAnchorKeep   = 64
	mergedTreeAnchorMaxAge = 30 * 24 * time.Hour
)

// mergedTreeBaseAnchor names a target branch's negotiation ref by the SHA-256
// of the branch name: one fixed-width ref component, so no two branch names
// collide, a branch renamed below its old name (release to release/v2) never
// finds the old ref in the way, and a long valid branch name cannot exceed
// the file system's name limit.
func mergedTreeBaseAnchor(branch string) string {
	sum := sha256.Sum256([]byte(branch))
	return mergedTreeBaseAnchorPrefix + hex.EncodeToString(sum[:])
}

// keepMergedTreeAnchor points ref at a cache-owned commit made now, whose one
// parent is commit. Its commit date records when the cache last used the ref,
// which is what pruneMergedTreeNegotiationRefs ages by: an old-dated pull
// request head reviewed today keeps its ref. Negotiation walks through the
// stamp to commit, so the next fetch still advertises commit's history. The
// date is set here, not inherited: a GIT_COMMITTER_DATE in the daemon's
// environment would otherwise back-date every stamp past the prune cutoff.
func keepMergedTreeAnchor(ctx context.Context, cache, ref, commit string) error {
	date := fmt.Sprintf("@%d +0000", time.Now().Unix())
	stamp, err := mergedTreeCacheGitEnv(ctx, cache, []string{"GIT_COMMITTER_DATE=" + date, "GIT_AUTHOR_DATE=" + date},
		"-c", "user.name=gitmoot", "-c", "user.email=gitmoot@localhost",
		"commit-tree", commit+"^{tree}", "-p", commit, "-m", "gitmoot negotiation anchor")
	if err != nil {
		return fmt.Errorf("merged-tree upload: stamp %s: %w", ref, err)
	}
	if _, err := mergedTreeCacheGit(ctx, cache, "update-ref", ref, stamp); err != nil {
		return fmt.Errorf("merged-tree upload: keep %s: %w", ref, err)
	}
	return nil
}

// pruneMergedTreeNegotiationRefs deletes, under each negotiation prefix, the
// refs beyond the mergedTreeAnchorKeep most recently used and every ref
// unused for longer than mergedTreeAnchorMaxAge, last use being the commit
// date keepMergedTreeAnchor stamps. A pruned ref costs only negotiation: the
// next fetch that wants its history transfers it again.
func pruneMergedTreeNegotiationRefs(ctx context.Context, cache string, now time.Time) error {
	for _, prefix := range []string{mergedTreeBaseAnchorPrefix, mergedTreePullAnchorPrefix} {
		listed, err := mergedTreeCacheGit(ctx, cache, "for-each-ref", "--sort=-committerdate", "--format=%(committerdate:unix) %(refname)", prefix)
		if err != nil {
			return err
		}
		kept := 0
		for line := range strings.Lines(listed) {
			stamp, ref, ok := strings.Cut(strings.TrimSpace(line), " ")
			if !ok {
				continue
			}
			seconds, err := strconv.ParseInt(stamp, 10, 64)
			if err == nil && kept < mergedTreeAnchorKeep && now.Sub(time.Unix(seconds, 0)) <= mergedTreeAnchorMaxAge {
				kept++
				continue
			}
			if _, err := mergedTreeCacheGit(ctx, cache, "update-ref", "-d", ref); err != nil {
				return err
			}
		}
	}
	return nil
}

// mergedTreeCacheGit runs git on the host cache isolated from system and user
// configuration; the fetch names its one credential helper itself.
func mergedTreeCacheGit(ctx context.Context, dir string, args ...string) (string, error) {
	return mergedTreeCacheGitEnv(ctx, dir, nil, args...)
}

// mergedTreeCacheGitEnv runs git in the cache with env appended last, so its
// entries win over the same keys inherited from the daemon.
func mergedTreeCacheGitEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "gc.auto=0"}, args...)...)
	cmd.Env = append(append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"), env...)
	output, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}
