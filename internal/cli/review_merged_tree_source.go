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
// repository routes its checks with checks_upload = "merged-tree", or nil
// for every other review. Invalid routing refuses the review.
func (w jobWorker) mergedTreeReviewSourceFor(ctx context.Context, job db.Job) (*execbackend.MergedTreeSource, func(), error) {
	payload, err := daemonJobPayload(job)
	if err != nil {
		return nil, nil, err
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
		return nil, nil, nil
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
	// the same time; the objects outlive the refs, the refs do not.
	jobRefs := "refs/gitmoot/jobs/" + job.ID
	defer func() {
		_, _ = mergedTreeCacheGit(context.Background(), cache, "update-ref", "-d", jobRefs+"/base")
		_, _ = mergedTreeCacheGit(context.Background(), cache, "update-ref", "-d", jobRefs+"/head")
	}()
	if _, err := mergedTreeCacheGit(ctx, cache, "-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential",
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "https://github.com/"+repo.FullName()+".git",
		"+refs/heads/"+baseRef+":"+jobRefs+"/base", "+"+head+":"+jobRefs+"/head"); err != nil {
		return nil, nil, fmt.Errorf("merged-tree upload: fetch %s and %s: %w", baseRef, head, err)
	}
	base, err := mergedTreeCacheGit(ctx, cache, "rev-parse", "--verify", jobRefs+"/base^{commit}")
	if err != nil {
		return nil, nil, fmt.Errorf("merged-tree upload: resolve %s: %w", baseRef, err)
	}
	exportRoot, err := os.MkdirTemp(sources, "export-")
	if err != nil {
		return nil, nil, fmt.Errorf("merged-tree upload: export directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(exportRoot) }
	source, err := execbackend.BuildMergedTree(ctx, execbackend.MergedTreeRequest{
		Cache: cache, BaseSHA: base, HeadSHA: head, Exclude: route.UploadExclude,
		GateCommand: route.UploadGateCommand, GateTimeout: mergedTreeGateTimeout, ExportRoot: exportRoot,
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
