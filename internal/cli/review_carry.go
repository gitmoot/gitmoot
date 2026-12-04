package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	reviewVerdictCarriedEventKind      = "review_verdict_carried"
	reviewVerdictCarryRefusedEventKind = "review_verdict_carry_refused"
)

// postMergeCarrySource picks the pre-merge review whose saved verdict answers
// a post-merge request at the same exact head (#2854): the merged tree is the
// tree that review read, so a second review of it spends tokens for nothing.
// Only a request that adds nothing to that question carries. Any reviewer,
// runtime or model choice, instructions, --full, --supersede, evidence or
// related trees, or a no-execution contract asks for a review that verdict
// did not give, so it runs a new one.
func postMergeCarrySource(ctx context.Context, store *db.Store, opts reviewRequestOptions, repo, head string, noExecution, extraInputs bool) (db.Job, error) {
	if !opts.postMerge || noExecution || extraInputs || opts.full || opts.supersede != "" ||
		strings.TrimSpace(opts.reviewer) != "" || strings.TrimSpace(opts.runtime) != "" ||
		strings.TrimSpace(opts.model) != "" || strings.TrimSpace(opts.message) != "" {
		return db.Job{}, nil
	}
	return preMergeVerdictAtHead(ctx, store, repo, opts.pr, head, opts.purpose, opts.part)
}

// preMergeVerdictAtHead returns the pre-merge review of this purpose and part
// at exactly head whose verdict a post-merge review may carry, or a zero job.
// The newest such job decides: one still queued, running or blocked may
// replace the verdict, so nothing carries; one that ended without a verdict
// (a failed run) is skipped for the verdict before it. The verdict must say
// its checks ran, since a post-merge review is an executed review, and must
// hold no round-cap split: the round cap already filed its deferred findings
// as follow-ups, which a post-merge settlement would file again. A carried
// verdict is never a source, so every carry names the review that ran.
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
		if strings.TrimSpace(payload.ReviewCarriedFrom) != "" || payload.ReviewNoExecution ||
			!workflow.EvidenceWasExecuted(*payload.Result) || payload.Result.RoundCap != nil {
			return db.Job{}, nil
		}
		return job, nil
	}
	return db.Job{}, nil
}

// enqueueCarriedPostMergeReview queues the post-merge job that carries
// source's verdict. It goes straight to the mailbox: the job never runs a
// reviewer, so it takes none of the dispatch path's runtime preflight,
// worktree preparation or reviewer eligibility, and its agent is the
// verdict's author as a record of who reviewed, not a seat that must run.
func enqueueCarriedPostMergeReview(ctx context.Context, store *db.Store, opts reviewRequestOptions, repo, head, branch, jobID string, source db.Job) (db.Job, error) {
	return workflow.NewMailbox(store).Enqueue(ctx, workflow.JobRequest{
		ID:                jobID,
		Agent:             source.Agent,
		Action:            "review",
		Repo:              repo,
		PullRequest:       opts.pr,
		HeadSHA:           head,
		Branch:            branch,
		WorkflowID:        strings.TrimSpace(opts.workflowID),
		ActingOrgRole:     opts.role,
		PostMergeReview:   true,
		ReviewPurpose:     opts.purpose,
		ReviewPart:        opts.part,
		ReviewRequester:   opts.role,
		ReviewCarriedFrom: source.ID,
		Instructions:      fmt.Sprintf("Post-merge review of %s#%d at %s, answered by the pre-merge verdict of review %s at this same head (#2854); no reviewer runs.", repo, opts.pr, head, source.ID),
	})
}

// runCarriedReview completes a review job that carries a saved verdict
// (#2854). It runs before routing and backend selection, so a carried job
// never provisions a sandbox or starts a runtime. The source is checked again
// here; when it no longer qualifies (a newer review at the head, a deleted
// job) the job fails with that reason, which wakes the requester to ask
// again: a fresh request then dispatches a real review, with the preparation
// this job skipped.
func (w jobWorker) runCarriedReview(ctx context.Context, job db.Job, payload workflow.JobPayload) error {
	sourceID := strings.TrimSpace(payload.ReviewCarriedFrom)
	source, err := preMergeVerdictAtHead(ctx, w.Store, payload.Repo, payload.PullRequest, payload.HeadSHA, payload.ReviewPurpose, payload.ReviewPart)
	if err != nil {
		return err
	}
	reason := ""
	switch {
	case !payload.PostMergeReview:
		reason = "only a post-merge review carries a verdict"
	case source.ID == "":
		reason = "no pre-merge verdict at this head can be carried any more"
	case source.ID != sourceID:
		reason = fmt.Sprintf("the current pre-merge verdict at this head is %s, not %s", source.ID, sourceID)
	}
	if reason != "" {
		cause := fmt.Errorf("not carrying %s: %s; request the post-merge review again to run a new one", sourceID, reason)
		if err := w.Store.AddJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: reviewVerdictCarryRefusedEventKind, Message: cause.Error()}); err != nil {
			return err
		}
		if err := w.finishQueuedJob(ctx, job, workflow.JobFailed, cause); err != nil {
			return err
		}
		_ = w.postJobResultComment(ctx, job.ID, runtime.Agent{Name: job.Agent}, "", cause)
		return nil
	}
	sourcePayload, err := workflow.DecodeJobPayload(source)
	if err != nil {
		return err
	}
	result := *sourcePayload.Result
	result.Summary = strings.TrimSpace(fmt.Sprintf("Carried from review %s, the pre-merge verdict at this same head; no new review ran (#2854). %s", source.ID, result.Summary))
	if err := w.Store.AddJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: reviewVerdictCarriedEventKind,
		Message: fmt.Sprintf("carrying the %s verdict of pre-merge review %s at head %s; no new review runs", result.Decision, source.ID, payload.HeadSHA)}); err != nil {
		return err
	}
	runner, err := jobSubprocessRunnerForBackend(execbackend.Local)
	if err != nil {
		return err
	}
	engine := w.workflowForJob("", runner)
	err = engine.SettleCarriedReview(ctx, job.ID, result)
	var advance workflow.AdvanceError
	if errors.As(err, &advance) {
		writeLine(w.Stdout, "job %s carried its verdict; advancement failed and the daemon retries it: %v", job.ID, err)
	} else if err != nil {
		if err = w.recordUnrecordedResult(ctx, engine, err); err != nil {
			return err
		}
	}
	if err := engine.ReconcileTerminalDrivingJob(ctx, job.ID); err != nil {
		return err
	}
	_ = w.postJobResultComment(ctx, job.ID, runtime.Agent{Name: job.Agent}, "", nil)
	writeLine(w.Stdout, "job %s completed with the verdict of %s", job.ID, source.ID)
	return nil
}
