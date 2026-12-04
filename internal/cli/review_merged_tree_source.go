package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
// review whose repository no longer routes that way is refused, never moved
// to a GitHub-fetching source.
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
	if !routed || route.Upload != config.ReviewChecksUploadMergedTree {
		return nil, nil, fmt.Errorf("review of %s was routed with checks_upload = %q, which its configuration no longer sets; re-dispatch it", payload.Repo, config.ReviewChecksUploadMergedTree)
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
	// the same time; the objects outlive the refs, the refs do not. One kept
	// ref per target branch anchors the next fetch's negotiation, so only new
	// history is transferred.
	jobRefs := "refs/gitmoot/jobs/" + job.ID
	anchor := "refs/gitmoot/base/" + baseRef
	defer func() {
		cleanupCtx := context.WithoutCancel(ctx)
		_, _ = mergedTreeCacheGit(cleanupCtx, cache, "update-ref", "-d", jobRefs+"/base")
		_, _ = mergedTreeCacheGit(cleanupCtx, cache, "update-ref", "-d", jobRefs+"/head")
		_, _ = mergedTreeCacheGit(cleanupCtx, cache, "update-ref", "-d", jobRefs+"/recorded-base")
		// Reclaims packs once enough accumulate. Objects only a finished
		// job's refs held stay until gc's prune expiry, so a concurrent job's
		// objects are never pruned under it.
		_, _ = mergedTreeCacheGit(cleanupCtx, cache, "-c", "gc.auto=6700", "-c", "gc.autoDetach=false", "gc", "--auto", "--quiet")
	}()
	// A merged pull request is compared with the target as GitHub recorded it
	// before the merge, so its own change shows whatever the merge style.
	merged := payload.PostMergeReview || pull.Merged || strings.TrimSpace(pull.MergedAt) != ""
	recordedBase := strings.ToLower(strings.TrimSpace(pull.BaseSHA))
	refspecs := []string{"+refs/heads/" + baseRef + ":" + jobRefs + "/base", "+" + head + ":" + jobRefs + "/head"}
	if merged {
		if err := dispatchHeadSHAError(recordedBase); err != nil {
			return nil, nil, fmt.Errorf("merged-tree upload: merged pull request has no recorded base: %w", err)
		}
		refspecs = append(refspecs, "+"+recordedBase+":"+jobRefs+"/recorded-base")
	}
	if _, err := mergedTreeCacheGit(ctx, cache, append([]string{"-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential",
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "https://github.com/" + repo.FullName() + ".git"}, refspecs...)...); err != nil {
		return nil, nil, fmt.Errorf("merged-tree upload: fetch %s and %s: %w", baseRef, head, err)
	}
	base, err := mergedTreeCacheGit(ctx, cache, "rev-parse", "--verify", jobRefs+"/base^{commit}")
	if err != nil {
		return nil, nil, fmt.Errorf("merged-tree upload: resolve %s: %w", baseRef, err)
	}
	if _, err := mergedTreeCacheGit(ctx, cache, "update-ref", anchor, base); err != nil {
		return nil, nil, fmt.Errorf("merged-tree upload: keep %s: %w", anchor, err)
	}
	exportRoot, err := os.MkdirTemp(sources, "export-")
	if err != nil {
		return nil, nil, fmt.Errorf("merged-tree upload: export directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(exportRoot) }
	compareWith := base
	if merged {
		compareWith = recordedBase
	}
	source, err := execbackend.BuildMergedTree(ctx, execbackend.MergedTreeRequest{
		Cache: cache, BaseSHA: compareWith, HeadSHA: head, Exclude: route.UploadExclude,
		GateCommand: route.UploadGateCommand, GateTimeout: mergedTreeGateTimeout, ExportRoot: exportRoot,
		PostMerge: merged,
	})
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return &source, cleanup, nil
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

// mergedTreeCacheGit runs git on the host cache isolated from system and user
// configuration; the fetch names its one credential helper itself.
func mergedTreeCacheGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "gc.auto=0"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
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
