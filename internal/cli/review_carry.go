package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	reviewVerdictCarriedEventKind       = "review_verdict_carried"
	reviewVerdictCarryRefusedEventKind  = "review_verdict_carry_refused"
	postMergeCarrySummaryPrefixTemplate = "Carried from review %s, the pre-merge verdict at this same head; no new review ran (#2854)."
)

// postMergeCarrySource picks the pre-merge review whose saved verdict answers
// a post-merge request at the same exact head (#2854): the merged tree is the
// tree that review read, so a second review of it spends tokens for nothing.
// Only a plain request carries. A request that names a different reviewer, a
// runtime or a model, supersedes a verdict, or adds evidence or related trees
// asks for something that verdict did not answer, and runs a real review.
func postMergeCarrySource(ctx context.Context, store *db.Store, opts reviewRequestOptions, repo, head string, noExecution, extraInputs bool) (db.Job, db.Agent, error) {
	if !opts.postMerge || opts.supersede != "" || extraInputs ||
		strings.TrimSpace(opts.runtime) != "" || strings.TrimSpace(opts.model) != "" {
		return db.Job{}, db.Agent{}, nil
	}
	source, err := preMergeVerdictAtHead(ctx, store, repo, opts.pr, head, opts.purpose, opts.part, noExecution)
	if err != nil || source.ID == "" {
		return db.Job{}, db.Agent{}, err
	}
	if named := strings.TrimSpace(opts.reviewer); named != "" && !strings.EqualFold(named, source.Agent) {
		return db.Job{}, db.Agent{}, nil
	}
	agent, err := store.GetAgent(ctx, source.Agent)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Job{}, db.Agent{}, nil
	}
	if err != nil {
		return db.Job{}, db.Agent{}, err
	}
	return source, agent, nil
}

// preMergeVerdictAtHead returns the pre-merge review of this purpose and part
// at exactly head whose verdict is current, or a zero job. The newest such job
// decides: one still queued, running or blocked is a review in flight that may
// replace the verdict, so nothing carries; one that ended without a verdict
// (a failed run) is skipped for the verdict before it. A carried verdict is
// never itself a source, so every carry names the review that actually ran. A
// static-only verdict does not answer a request that needs execution.
func preMergeVerdictAtHead(ctx context.Context, store *db.Store, repo string, pr int, head, purpose, part string, noExecution bool) (db.Job, error) {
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
		if strings.TrimSpace(payload.ReviewCarriedFrom) != "" || payload.ReviewNoExecution && !noExecution {
			return db.Job{}, nil
		}
		return job, nil
	}
	return db.Job{}, nil
}

// carriedVerdictAdapter answers a delivery with a saved verdict instead of
// starting a runtime.
type carriedVerdictAdapter struct {
	raw string
}

func (a carriedVerdictAdapter) Deliver(context.Context, runtime.Agent, runtime.Job) (runtime.Result, error) {
	return runtime.Result{Raw: a.raw}, nil
}

// carriedVerdictOutput renders the source verdict as runtime output, with a
// summary that says where it came from.
func carriedVerdictOutput(source db.Job, result workflow.AgentResult) (string, error) {
	result.Summary = strings.TrimSpace(fmt.Sprintf(postMergeCarrySummaryPrefixTemplate, source.ID) + " " + result.Summary)
	encoded, err := json.Marshal(map[string]workflow.AgentResult{"gitmoot_result": result})
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// runCarriedReview completes a review job that carries a saved verdict
// (#2854) through the normal engine path, so post-merge follow-ups, verdict
// facts and the PR comment happen exactly as for a review that ran. It runs
// before routing and backend selection, so a carried job never provisions a
// sandbox. The source is checked again here: when it no longer qualifies (a
// newer review at the head, a different reviewer, a deleted job), the link is
// cleared with an event and handled is false, and the caller runs a real
// review of the returned job.
func (w jobWorker) runCarriedReview(ctx context.Context, job db.Job, payload workflow.JobPayload) (db.Job, workflow.JobPayload, bool, error) {
	sourceID := strings.TrimSpace(payload.ReviewCarriedFrom)
	source, err := preMergeVerdictAtHead(ctx, w.Store, payload.Repo, payload.PullRequest, payload.HeadSHA, payload.ReviewPurpose, payload.ReviewPart, payload.ReviewNoExecution)
	if err != nil {
		return job, payload, true, err
	}
	reason := ""
	switch {
	case !payload.PostMergeReview:
		reason = "only a post-merge review carries a verdict"
	case source.ID == "":
		reason = "no current pre-merge verdict at this head"
	case source.ID != sourceID:
		reason = fmt.Sprintf("the current pre-merge verdict at this head is %s, not %s", source.ID, sourceID)
	case !strings.EqualFold(source.Agent, job.Agent):
		reason = fmt.Sprintf("the verdict's reviewer %s is not this job's agent %s", source.Agent, job.Agent)
	}
	if reason != "" {
		payload.ReviewCarriedFrom = ""
		encoded, err := json.Marshal(payload)
		if err != nil {
			return job, payload, true, err
		}
		updated, err := w.Store.UpdateJobPayloadAtGeneration(ctx, job.ID, string(encoded), job.LifecycleGeneration)
		if err != nil || !updated {
			return job, payload, true, err
		}
		job.Payload = string(encoded)
		if err := w.Store.AddJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: reviewVerdictCarryRefusedEventKind,
			Message: fmt.Sprintf("not carrying %s: %s; running a review", sourceID, reason)}); err != nil {
			return job, payload, true, err
		}
		return job, payload, false, nil
	}
	sourcePayload, err := workflow.DecodeJobPayload(source)
	if err != nil {
		return job, payload, true, err
	}
	raw, err := carriedVerdictOutput(source, *sourcePayload.Result)
	if err != nil {
		return job, payload, true, err
	}
	dbAgent, err := w.lookupAgent(ctx, job.Agent)
	if err != nil {
		if finishErr := w.finishQueuedJob(ctx, job, workflow.JobFailed, err); finishErr != nil {
			return job, payload, true, finishErr
		}
		_ = w.postJobResultComment(ctx, job.ID, runtime.Agent{Name: job.Agent}, "", err)
		return job, payload, true, nil
	}
	agent := runtimeAgent(dbAgent)
	runner, err := jobSubprocessRunnerForBackend(execbackend.Local)
	if err != nil {
		return job, payload, true, err
	}
	if err := w.Store.AddJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: reviewVerdictCarriedEventKind,
		Message: fmt.Sprintf("carrying the %s verdict of pre-merge review %s at head %s; no new review runs", sourcePayload.Result.Decision, source.ID, payload.HeadSHA)}); err != nil {
		return job, payload, true, err
	}
	writeLine(w.Stdout, "carrying verdict of %s into job %s", source.ID, job.ID)
	engine := w.workflowForJob("", runner)
	engine.BlockerDeferrer = w.deferOperationalBlockerPreTerminal
	_, err = engine.RunJob(ctx, job.ID, agent, carriedVerdictAdapter{raw: raw})
	err = w.recordUnrecordedResult(ctx, engine, err)
	if err != nil {
		if errors.Is(err, workflow.ErrJobDeferred) {
			return job, payload, true, nil
		}
		if markErr := w.handleRunJobError(ctx, job.ID, observedJobLifecycle(job), err); markErr != nil {
			return job, payload, true, markErr
		}
		if reconcileErr := engine.ReconcileTerminalDrivingJob(ctx, job.ID); reconcileErr != nil {
			return job, payload, true, reconcileErr
		}
		_ = w.postJobResultComment(ctx, job.ID, agent, "", err)
		writeLine(w.Stdout, "job %s failed: %v", job.ID, err)
		return job, payload, true, nil
	}
	if err := engine.ReconcileTerminalDrivingJob(ctx, job.ID); err != nil {
		return job, payload, true, err
	}
	_ = w.postJobResultComment(ctx, job.ID, agent, "", nil)
	writeLine(w.Stdout, "job %s completed", job.ID)
	return job, payload, true, nil
}
