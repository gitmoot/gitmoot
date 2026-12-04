package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
// --full, --supersede, --campaign, evidence or related trees, a no-execution
// contract, or any choice of reviewer, runtime, model, effort, session,
// execution backend or provider asks for a review that verdict did not give,
// so it takes the normal path.
func postMergeAttachSource(ctx context.Context, store *db.Store, opts reviewRequestOptions, repo, head string, noExecution, extraInputs bool) (db.Job, error) {
	if !opts.postMerge || noExecution || extraInputs || opts.full || opts.execBackendSet {
		return db.Job{}, nil
	}
	for _, chosen := range []string{opts.supersede, opts.reviewer, opts.runtime, opts.model, opts.effort, opts.session, opts.execBackend, opts.execProvider, opts.message, opts.workflowID} {
		if strings.TrimSpace(chosen) != "" {
			return db.Job{}, nil
		}
	}
	// A post-merge review already claimed for this question answers it, live
	// or settled; the normal path attaches to that one.
	subjectKey, err := db.ReviewRequestSubjectKey(repo, opts.pr, head, db.ReviewRequestPurpose(opts.purpose, true, opts.part))
	if err != nil {
		return db.Job{}, err
	}
	if _, err := store.GetReviewRequest(ctx, subjectKey); err == nil {
		return db.Job{}, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return db.Job{}, err
	}
	return preMergeVerdictAtHead(ctx, store, repo, opts.pr, head, opts.purpose, opts.part)
}

// preMergeVerdictAtHead returns the pre-merge review of this purpose and part
// at exactly head whose saved verdict answers a post-merge request, or a zero
// job. The job is the one a subscription to the pre-merge verdict resolves
// (db.CanonicalReviewVerdictJob), so the response and the requester's wake
// name the same verdict. It answers only when:
//   - no post-merge review of the question exists, in any state;
//   - no pre-merge review is queued, running or blocked, since it may replace
//     the verdict;
//   - that verdict is an executed approval from an executing seat that a
//     post-merge review would not turn into a fix-or-revert action: no
//     P0/P1 severity and no open P0/P1 finding, by the post-merge
//     classifier itself.
func preMergeVerdictAtHead(ctx context.Context, store *db.Store, repo string, pr int, head, purpose, part string) (db.Job, error) {
	jobs, err := store.ListReviewJobsForPullRequest(ctx, repo, pr)
	if err != nil {
		return db.Job{}, err
	}
	want := db.ReviewRequestPurpose(purpose, false, part)
	for _, job := range jobs {
		payload, err := workflow.DecodeJobPayload(job)
		if err != nil || !strings.EqualFold(strings.TrimSpace(payload.HeadSHA), head) ||
			db.ReviewRequestPurpose(payload.ReviewPurpose, false, payload.ReviewPart) != want {
			continue
		}
		if payload.PostMergeReview {
			return db.Job{}, nil
		}
		switch job.State {
		case string(workflow.JobQueued), string(workflow.JobRunning), string(workflow.JobBlocked):
			return db.Job{}, nil
		}
	}
	jobID, err := canonicalPreMergeVerdictJob(ctx, store, repo, pr, head, purpose, part)
	if err != nil || jobID == "" {
		return db.Job{}, err
	}
	job, err := store.GetJob(ctx, jobID)
	if err != nil {
		return db.Job{}, err
	}
	payload, err := workflow.DecodeJobPayload(job)
	if err != nil || payload.PostMergeReview || !cleanExecutedApproval(job, payload) {
		return db.Job{}, nil
	}
	return job, nil
}

func canonicalPreMergeVerdictJob(ctx context.Context, store *db.Store, repo string, pr int, head, purpose, part string) (string, error) {
	key, err := db.ReviewRequestSubjectKey(repo, pr, head, db.ReviewRequestPurpose(purpose, false, part))
	if err != nil {
		return "", err
	}
	return store.CanonicalReviewVerdictJob(ctx, key)
}

func cleanExecutedApproval(job db.Job, payload workflow.JobPayload) bool {
	if payload.ReviewNoExecution || payload.Result == nil || !workflow.EvidenceWasExecuted(*payload.Result) {
		return false
	}
	if reviewVerdictDecision(job, payload) != "approved" {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(payload.Result.Severity)) {
	case "P0", "P1":
		return false
	}
	return !workflow.PostMergeFindingsNeedUrgentAction(payload.Result.Findings)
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
	// The wake resolved whatever verdict answered the key at subscribe time;
	// one that landed since the selection would make the two disagree.
	current, err := canonicalPreMergeVerdictJob(ctx, store, output.Repo, output.PullRequest, output.HeadSHA, opts.purpose, opts.part)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	if current != source.ID {
		return reviewRequestOutput{}, fmt.Errorf("the pre-merge verdict at %s changed from review %s to %s while this request attached; re-run the request", output.HeadSHA, source.ID, firstNonEmpty(current, "none"))
	}
	output.Holds = append(output.Holds, holds...)
	output.SubscriptionHolds = holds
	output.AwaitedFactID = factID
	return output, nil
}
