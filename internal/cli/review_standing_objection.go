package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// standingBaseMergeObjectionSource checks whether a pre-merge review request at
// a base-merge-only head is already answered by an earlier blocking
// changes_requested verdict whose open blocking findings still stand (#2904).
//
// Fail closed: any explicit bypass (--full, --supersede, --post-merge, pinned
// evidence, or related PRs), any existing claim or review at head, any git or
// store uncertainty, or any mismatch with the canonical verdict at the prior
// head returns ok=false so the caller runs a normal review.
func standingBaseMergeObjectionSource(
	ctx context.Context,
	store *db.Store,
	opts reviewRequestOptions,
	record db.Repo,
	repo github.Repository,
	head string,
	execBackend execbackend.Backend,
	runner subprocess.Runner,
	claimPurpose string,
	extraInputs bool,
) (workflow.StandingBaseMergeObjection, string, bool, error) {
	if opts.full || opts.postMerge || extraInputs || strings.TrimSpace(opts.supersede) != "" {
		return workflow.StandingBaseMergeObjection{}, "", false, nil
	}
	subjectKey, err := db.ReviewRequestSubjectKey(repo.FullName(), opts.pr, head, claimPurpose)
	if err != nil {
		return workflow.StandingBaseMergeObjection{}, "", false, err
	}
	// An active or settled claim at exact head owns this question already.
	if _, err := store.GetReviewRequest(ctx, subjectKey); err == nil {
		return workflow.StandingBaseMergeObjection{}, "", false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return workflow.StandingBaseMergeObjection{}, "", false, err
	}

	blockingSeverity := loadReviewConfigFile(storeConfigFile(opts.home)).For(repo.FullName()).BlockingSeverity
	useRemote := execBackend == execbackend.Remote && !config.IsSandboxdProvider(opts.execProvider)
	standing, ok := resolveStandingBaseMergeObjectionForCLI(
		ctx, store, record, repo, opts.pr, head, claimPurpose, blockingSeverity, useRemote, runner,
	)
	if !ok {
		return workflow.StandingBaseMergeObjection{}, "", false, nil
	}
	// Guarantee that subscribing to (repo, pr, standing.PriorHead, claimPurpose)
	// resolves to standing.Job.ID itself, never a different verdict at that head.
	priorKey, err := db.ReviewRequestSubjectKey(repo.FullName(), opts.pr, standing.PriorHead, claimPurpose)
	if err != nil {
		return workflow.StandingBaseMergeObjection{}, "", false, nil
	}
	canonicalJobID, err := store.CanonicalReviewVerdictJob(ctx, priorKey)
	if err != nil || canonicalJobID != standing.Job.ID {
		return workflow.StandingBaseMergeObjection{}, "", false, nil
	}
	return standing, blockingSeverity, true, nil
}

// resolveStandingBaseMergeObjectionForCLI evaluates the shared #2904 predicate
// from CLI producers (`review request` and direct/foreground `agent review`).
func resolveStandingBaseMergeObjectionForCLI(
	ctx context.Context,
	store *db.Store,
	record db.Repo,
	repo github.Repository,
	pullRequest int,
	head string,
	wantPurpose string,
	blockingSeverity string,
	useRemote bool,
	runner subprocess.Runner,
) (workflow.StandingBaseMergeObjection, bool) {
	if store == nil || pullRequest <= 0 || strings.TrimSpace(head) == "" {
		return workflow.StandingBaseMergeObjection{}, false
	}
	if headKey, err := db.ReviewRequestSubjectKey(repo.FullName(), pullRequest, head, wantPurpose); err != nil {
		return workflow.StandingBaseMergeObjection{}, false
	} else if _, err := store.GetReviewRequest(ctx, headKey); err == nil {
		return workflow.StandingBaseMergeObjection{}, false
	} else if !errors.Is(err, sql.ErrNoRows) {
		return workflow.StandingBaseMergeObjection{}, false
	}
	jobs, err := store.ListReviewJobsForPullRequest(ctx, repo.FullName(), pullRequest)
	if err != nil || len(jobs) == 0 {
		return workflow.StandingBaseMergeObjection{}, false
	}
	if runner == nil {
		return workflow.StandingBaseMergeObjection{}, false
	}
	gh := jobGitHubClient("", newAgentDispatchGitHubClient(""), runner)
	subject, err := newReviewScopeSubject(ctx, store, gh, repo, pullRequest)
	if err != nil {
		return workflow.StandingBaseMergeObjection{}, false
	}

	var (
		isAncestor func(ctx context.Context, ancestor, descendant string) (bool, error)
		scopeDiff  func(ctx context.Context, baseline, head string) (workflow.ReviewScopeDiff, error)
	)
	if !useRemote && strings.TrimSpace(record.CheckoutPath) != "" {
		git := jobGitClient(record.CheckoutPath, runner)
		isAncestor = func(ctx context.Context, ancestor, descendant string) (bool, error) {
			if err := ensureReviewScopeCommits(ctx, git, pullRequest, ancestor, descendant); err != nil {
				return false, err
			}
			return git.IsAncestor(ctx, ancestor, descendant)
		}
		scopeDiff = func(ctx context.Context, baseline, head string) (workflow.ReviewScopeDiff, error) {
			return localReviewScopeDiff(ctx, git, subject, baseline, head)
		}
	} else {
		graph := &remoteReviewGraph{client: gh, repo: repo, head: strings.ToLower(strings.TrimSpace(head)), subject: subject}
		isAncestor = graph.IsAncestor
		scopeDiff = graph.ScopeDiff
	}

	return workflow.ResolveStandingBaseMergeObjection(
		ctx, jobs, repo.FullName(), pullRequest, head, wantPurpose, blockingSeverity,
		isAncestor, scopeDiff,
	)
}

// subscribeStandingBaseMergeObjection commits the requester's awaited-fact wait
// against standing.PriorHead under SubscribeAwaitedFact's write-locked
// precondition: no review_requests claim at head, and
// StandingBaseMergeObjectionStillHolds against the canonical verdict job at
// standing.PriorHead.
//
// When the precondition fails, nothing is written and attached=false with nil
// error so the caller falls through to a normal review dispatch (#2904).
func subscribeStandingBaseMergeObjection(
	ctx context.Context,
	store *db.Store,
	role string,
	repo string,
	pullRequest int,
	head string,
	claimPurpose string,
	ttl time.Duration,
	blockingSeverity string,
	standing workflow.StandingBaseMergeObjection,
) (factID int64, holds []string, attached bool, err error) {
	headClaimKey, err := db.ReviewRequestSubjectKey(repo, pullRequest, head, claimPurpose)
	if err != nil {
		return 0, nil, false, err
	}
	pre := &db.AwaitedFactPrecondition{
		Repo:                repo,
		PullRequest:         pullRequest,
		AbsentReviewRequest: headClaimKey,
		Check: func(canonicalJobID string, jobs []db.Job) bool {
			return workflow.StandingBaseMergeObjectionStillHolds(
				jobs, repo, pullRequest, head, claimPurpose, blockingSeverity, standing, canonicalJobID,
			)
		},
	}
	factID, holds, err = subscribeRoleToReviewVerdictWhen(
		ctx, store, role, repo, pullRequest, standing.PriorHead, claimPurpose, ttl, pre,
	)
	if errors.Is(err, db.ErrAwaitedFactPreconditionFailed) {
		return 0, nil, false, nil
	}
	if err != nil {
		return 0, nil, false, err
	}
	return factID, holds, true, nil
}

// finishStandingObjectionAttach reports a standing blocking changes_requested
// verdict at standing.PriorHead without creating a claim or enqueuing a review
// at output.HeadSHA, and subscribes the requester to the prior head's verdict
// under SubscribeAwaitedFact's write-locked precondition so the requester wakes
// immediately with that verdict (#2904).
//
// If a concurrent claim, review at output.HeadSHA, or superseding verdict
// landed since selection, the precondition fails with nothing written and
// attached=false, letting requestReview fall through to the normal path.
func finishStandingObjectionAttach(
	ctx context.Context,
	store *db.Store,
	output reviewRequestOutput,
	standing workflow.StandingBaseMergeObjection,
	opts reviewRequestOptions,
	claimPurpose string,
	blockingSeverity string,
) (result reviewRequestOutput, attached bool, err error) {
	factID, holds, attached, err := subscribeStandingBaseMergeObjection(
		ctx, store, opts.role, output.Repo, output.PullRequest, output.HeadSHA,
		claimPurpose, opts.ttl, blockingSeverity, standing,
	)
	if err != nil {
		return reviewRequestOutput{}, false, err
	}
	if !attached {
		return output, false, nil
	}
	output.State = reviewRequestVerdictExists
	output.Verdict = "changes_requested"
	output.JobID = standing.Job.ID
	output.JobState = standing.Job.State
	output.Reviewer = standing.Job.Agent
	output.Model = firstNonEmpty(standing.Payload.Model, standing.Job.Model)
	output.Runtime = firstNonEmpty(standing.Payload.RuntimeOverride, standing.Job.Runtime)
	output.ModelPool = standing.Payload.ReviewModelPool
	output.StandingObjectionHead = standing.PriorHead
	output.StandingFindings = append([]string(nil), standing.FormattedList...)
	output.WatchCommand = jobWatchCommand(standing.Job.ID, opts.home)
	output.Holds = append(output.Holds, holds...)
	output.SubscriptionHolds = holds
	output.AwaitedFactID = factID
	return output, true, nil
}

func formatStandingObjectionSummary(head, priorHead, jobID string, findings []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "standing blocking changes_requested from %s (head %s) still stands at base-merge-only head %s (%d open blocking finding(s)); no new review spent",
		jobID, shortSHA(priorHead), shortSHA(head), len(findings))
	return b.String()
}
