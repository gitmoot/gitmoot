package cli

import (
	"context"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// postMergeAttachSource picks the pre-merge review whose saved verdict answers
// a post-merge request at the same exact head (#2854): the merged tree is the
// tree that review read, so a second review of it spends tokens for nothing.
// The request attaches to that verdict the way a repeated pre-merge request
// at the head attaches to the existing review: no claim, no job, no runtime.
// Only a request that adds nothing to the question attaches. Instructions,
// --full, --supersede, evidence or related trees, a no-execution contract, or
// any choice of reviewer, runtime, model, effort, session, execution backend
// or provider asks for a review that verdict did not give, so it dispatches
// a new one.
func postMergeAttachSource(ctx context.Context, store *db.Store, opts reviewRequestOptions, repo, head string, noExecution, extraInputs bool) (db.Job, error) {
	if !opts.postMerge || noExecution || extraInputs || opts.full || opts.execBackendSet {
		return db.Job{}, nil
	}
	for _, chosen := range []string{opts.supersede, opts.reviewer, opts.runtime, opts.model, opts.effort, opts.session, opts.execBackend, opts.execProvider, opts.message} {
		if strings.TrimSpace(chosen) != "" {
			return db.Job{}, nil
		}
	}
	return preMergeVerdictAtHead(ctx, store, repo, opts.pr, head, opts.purpose, opts.part)
}

// preMergeVerdictAtHead returns the pre-merge review of this purpose and part
// at exactly head whose saved verdict answers a post-merge request, or a zero
// job. The newest such job decides: one still queued, running or blocked may
// replace the verdict, so nothing attaches; one that ended without a verdict
// (a failed run) is skipped for the verdict before it. The verdict must say
// its checks ran, since a post-merge review is an executed review.
func preMergeVerdictAtHead(ctx context.Context, store *db.Store, repo string, pr int, head, purpose, part string) (db.Job, error) {
	jobs, err := store.ListReviewJobsForPullRequest(ctx, repo, pr)
	if err != nil {
		return db.Job{}, err
	}
	want := db.ReviewRequestPurpose(purpose, false, part)
	for _, job := range jobs {
		payload, err := workflow.DecodeJobPayload(job)
		if err != nil || payload.PostMergeReview || !strings.EqualFold(strings.TrimSpace(payload.HeadSHA), head) ||
			db.ReviewRequestPurpose(payload.ReviewPurpose, false, payload.ReviewPart) != want {
			continue
		}
		switch job.State {
		case string(workflow.JobQueued), string(workflow.JobRunning), string(workflow.JobBlocked):
			return db.Job{}, nil
		}
		if reviewVerdictDecision(job, payload) == "" {
			continue
		}
		if payload.ReviewNoExecution || !workflow.EvidenceWasExecuted(*payload.Result) {
			return db.Job{}, nil
		}
		return job, nil
	}
	return db.Job{}, nil
}

// finishPostMergeAttach answers a post-merge request with source's saved
// verdict and subscribes the requester to it, which wakes the requester at
// once because the verdict exists. Nothing is enqueued, so no organization,
// workflow, quota or ledger path runs, exactly as for a same-head pre-merge
// attach. The pre-merge verdict's findings were delivered when it was saved;
// none are filed again as post-merge follow-ups.
func finishPostMergeAttach(ctx context.Context, store *db.Store, output reviewRequestOutput, source db.Job, opts reviewRequestOptions) (reviewRequestOutput, error) {
	payload, err := workflow.DecodeJobPayload(source)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	output.State = reviewRequestVerdictExists
	output.Verdict = reviewVerdictDecision(source, payload)
	output.JobID = source.ID
	output.JobState = source.State
	output.Reviewer = source.Agent
	output.Model = firstNonEmpty(payload.Model, source.Model)
	output.Runtime = firstNonEmpty(payload.RuntimeOverride, source.Runtime)
	output.ModelPool = payload.ReviewModelPool
	output.PreMergeReview = source.ID
	output.WatchCommand = jobWatchCommand(source.ID, opts.home)
	factID, holds, err := subscribeRoleToReviewVerdict(ctx, store, opts.role, output.Repo, output.PullRequest, output.HeadSHA, db.ReviewRequestPurpose(opts.purpose, false, opts.part), opts.ttl)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	output.Holds = append(output.Holds, holds...)
	output.SubscriptionHolds = holds
	output.AwaitedFactID = factID
	return output, nil
}
