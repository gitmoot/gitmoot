package cli

import (
	"context"
	"database/sql"
	"errors"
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

// preMergeVerdictAtHead returns the pre-merge review whose saved verdict
// answers a post-merge request for this purpose and part at exactly head, or
// a zero job. It reads the pull request's reviews and the verdict the
// request's key resolves, and decides with postMergeAttachVerdict: the same
// function the subscription re-runs under its write lock.
func preMergeVerdictAtHead(ctx context.Context, store *db.Store, repo string, pr int, head, purpose, part string) (db.Job, error) {
	jobs, err := store.ListReviewJobsForPullRequest(ctx, repo, pr)
	if err != nil {
		return db.Job{}, err
	}
	key, err := db.ReviewRequestSubjectKey(repo, pr, head, db.ReviewRequestPurpose(purpose, false, part))
	if err != nil {
		return db.Job{}, err
	}
	jobID, err := store.CanonicalReviewVerdictJob(ctx, key)
	if err != nil {
		return db.Job{}, err
	}
	source, _ := postMergeAttachVerdict(jobs, jobID, head)
	return source, nil
}

// postMergeAttachVerdict decides whether a post-merge request at head may
// attach to the pre-merge verdict canonicalJobID, the one the request's key
// resolves, given every review job of the pull request. It is pure so the
// selection and the commit-time precondition cannot disagree (#2854).
//
// It considers EVERY review at the head, whatever its purpose or part, so no
// request scope hides another review's objection. It attaches only when:
//   - no review at the head is a post-merge review, in any state;
//   - none is queued, running or blocked, since it may yet object;
//   - no review at the head, in any state, carries a P0/P1 severity or an
//     open P0/P1 finding by the post-merge classifier itself: a review that
//     failed after finding a defect still reports it (a failure with no
//     findings says nothing and is ignored);
//   - every settled verdict is an executed approval from an executing seat.
//     A newer approval does not outvote an older objection;
//   - canonicalJobID is one of those clean verdicts.
//
// A review whose payload does not decode cannot be placed, so it refuses.
func postMergeAttachVerdict(jobs []db.Job, canonicalJobID, head string) (db.Job, bool) {
	var source db.Job
	for _, job := range jobs {
		payload, err := workflow.DecodeJobPayload(job)
		if err != nil {
			return db.Job{}, false
		}
		if !strings.EqualFold(strings.TrimSpace(payload.HeadSHA), head) {
			continue
		}
		if payload.PostMergeReview {
			return db.Job{}, false
		}
		switch job.State {
		case string(workflow.JobQueued), string(workflow.JobRunning), string(workflow.JobBlocked):
			return db.Job{}, false
		}
		if resultNeedsUrgentAction(payload.Result) {
			return db.Job{}, false
		}
		if reviewVerdictDecision(job, payload) == "" {
			continue
		}
		if !cleanExecutedApproval(job, payload) {
			return db.Job{}, false
		}
		if job.ID == canonicalJobID {
			source = job
		}
	}
	return source, source.ID != ""
}

func cleanExecutedApproval(job db.Job, payload workflow.JobPayload) bool {
	if payload.ReviewNoExecution || payload.Result == nil || !workflow.EvidenceWasExecuted(*payload.Result) {
		return false
	}
	if reviewVerdictDecision(job, payload) != "approved" {
		return false
	}
	return !resultNeedsUrgentAction(payload.Result)
}

// resultNeedsUrgentAction reports whether a review result, from a review in
// any state, holds a P0/P1 severity or an open P0/P1 finding that a
// post-merge review would turn into a fix-or-revert action.
func resultNeedsUrgentAction(result *workflow.AgentResult) bool {
	if result == nil {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(result.Severity)) {
	case "P0", "P1":
		return true
	}
	return workflow.PostMergeFindingsNeedUrgentAction(result.Findings)
}

// finishPostMergeAttach answers a post-merge request with source's saved
// verdict and subscribes the requester to it, which wakes the requester at
// once because the verdict exists. Nothing is enqueued, so no organization,
// workflow, quota or ledger path runs, exactly as for a same-head pre-merge
// attach. The pre-merge verdict's findings were delivered when it was saved;
// none are filed again as post-merge follow-ups.
//
// The subscription commits only if postMergeAttachVerdict still picks source
// under the subscription's write lock: a verdict, review or post-merge review
// that landed since the selection changes the answer, so nothing is written
// and attached is false, and the request takes the normal post-merge path.
func finishPostMergeAttach(ctx context.Context, store *db.Store, output reviewRequestOutput, source db.Job, opts reviewRequestOptions) (result reviewRequestOutput, attached bool, err error) {
	payload, err := workflow.DecodeJobPayload(source)
	if err != nil {
		return reviewRequestOutput{}, false, err
	}
	head := output.HeadSHA
	// A post-merge claim taken after the selection, whose job is not enqueued
	// yet, is the dispatch this request must join instead.
	claimKey, err := db.ReviewRequestSubjectKey(output.Repo, output.PullRequest, head, db.ReviewRequestPurpose(opts.purpose, true, opts.part))
	if err != nil {
		return reviewRequestOutput{}, false, err
	}
	pre := &db.AwaitedFactPrecondition{
		Repo: output.Repo, PullRequest: output.PullRequest, AbsentReviewRequest: claimKey,
		Check: func(canonicalJobID string, jobs []db.Job) bool {
			still, ok := postMergeAttachVerdict(jobs, canonicalJobID, head)
			return ok && still.ID == source.ID
		},
	}
	factID, holds, err := subscribeRoleToReviewVerdictWhen(ctx, store, opts.role, output.Repo, output.PullRequest, head, db.ReviewRequestPurpose(opts.purpose, false, opts.part), opts.ttl, pre)
	if errors.Is(err, db.ErrAwaitedFactPreconditionFailed) {
		return output, false, nil
	}
	if err != nil {
		return reviewRequestOutput{}, false, err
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
	output.Holds = append(output.Holds, holds...)
	output.SubscriptionHolds = holds
	output.AwaitedFactID = factID
	return output, true, nil
}
