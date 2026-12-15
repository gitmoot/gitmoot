package workflow

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
)

const (
	TaskEventBlockedTerminalNoPR    = "task_blocked_terminal_no_pr"
	TaskEventBlockedJobFailed       = "task_blocked_job_failed"
	TaskEventTerminalPushedToOpenPR = "task_terminal_pushed_to_open_pr"
)

// FindLiveTaskJob returns one job that still owns lifecycle progress for task.
// Matching is deliberately broader than implement jobs: a redirected canonical
// branch can be advanced by any job type, so either the payload task id or the
// exact non-empty repo+branch identity is sufficient.
func FindLiveTaskJob(ctx context.Context, store *db.Store, task db.Task) (db.Job, bool, error) {
	// Only a payload whose text contains the task id or branch can match, so
	// SQLite filters on that text first; jobMatchesTask still decides. Reading
	// every payload of the repo instead held 209 MB live on the daemon's poll
	// of energy-finance-map (#3073).
	repo := ""
	if strings.TrimSpace(task.RepoFullName) != "" {
		repo = task.RepoFullName
	}
	jobs, err := store.ListJobsWithPayloadContaining(ctx, repo, taskPayloadNeedles(task))
	if err != nil {
		return db.Job{}, false, err
	}
	for _, job := range jobs {
		payload, err := ParseJobPayload(job.Payload)
		if err != nil || !jobMatchesTask(payload, task) {
			continue
		}
		if job.State == string(JobQueued) || job.State == string(JobRunning) {
			return job, true, nil
		}
		events, err := store.ListJobEvents(ctx, job.ID)
		if err != nil {
			return db.Job{}, false, err
		}
		if jobKeepsTaskLive(job, events) {
			return job, true, nil
		}
	}
	return db.Job{}, false, nil
}

// ReconcileTerminalDrivingJob closes the post-advancement lifecycle gap for a
// top-level implement job that has finished without a pull request or any live
// successor. It must be called only after RunJob/AdvanceJob (and delegation
// dispatch) has settled: FindLiveTaskJob is the authoritative successor/pending-
// advancement gate, so queued retries and continuation work keep the task live.
// Delegation children are excluded because their parent DAG owns advancement.
func (e Engine) ReconcileTerminalDrivingJob(ctx context.Context, jobID string) error {
	if err := e.validate(); err != nil {
		return err
	}
	job, payload, err := e.jobPayload(ctx, jobID)
	if err != nil {
		return err
	}
	if job.Type != "implement" || strings.TrimSpace(payload.ParentJobID) != "" || strings.TrimSpace(payload.DelegationID) != "" {
		return nil
	}
	if !IsSettledJobState(job.State) || payload.PullRequest > 0 || strings.TrimSpace(payload.TaskID) == "" {
		return nil
	}
	task, err := e.Store.GetTask(ctx, payload.TaskID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if TaskState(task.State) != TaskImplementing {
		return nil
	}
	if _, live, err := FindLiveTaskJob(ctx, e.Store, task); err != nil {
		return err
	} else if live {
		return nil
	}

	kind := TaskEventBlockedJobFailed
	reason := fmt.Sprintf("top-level implement job %s ended in %s without a pull request or live successor", job.ID, job.State)
	if job.State == string(JobSucceeded) && payload.Result != nil && payload.Result.Decision == "implemented" {
		pr, prErr := e.Store.GetPullRequestByRepoBranch(ctx, task.RepoFullName, task.Branch)
		if prErr == nil && strings.EqualFold(strings.TrimSpace(pr.State), "open") {
			// Repo+branch is the durable task/PR binding. Do not require HeadSHA
			// equality here: payload.HeadSHA is the allocated/finalized head when
			// available, while the independently refreshed PR row can lag it. An
			// equality gate would recreate the false block this reconciliation is
			// meant to heal.
			reason = fmt.Sprintf("top-level implement job %s pushed to existing open PR #%d on branch %q", job.ID, pr.Number, task.Branch)
			_, _, err = e.Store.TransitionTaskStateWithEvent(ctx, task.ID,
				[]string{string(TaskImplementing)}, string(TaskPullRequestOpen), TaskEventTerminalPushedToOpenPR, reason)
			return err
		}
		if prErr != nil && !errors.Is(prErr, sql.ErrNoRows) {
			return prErr
		}
		kind = TaskEventBlockedTerminalNoPR
		branch := strings.TrimSpace(task.Branch)
		if branch == "" {
			branch = "<unknown>"
		}
		headSHA := strings.TrimSpace(payload.HeadSHA)
		if headSHA == "" {
			headSHA = "<unknown>"
		}
		reason = fmt.Sprintf("top-level implement job %s succeeded with decision implemented on branch %q at commit %s but produced no open pull request or live successor", job.ID, branch, headSHA)
	} else if payload.Result != nil && strings.TrimSpace(payload.Result.Decision) != "" {
		reason = fmt.Sprintf("top-level implement job %s ended in %s with decision %s and no pull request or live successor", job.ID, job.State, payload.Result.Decision)
	}
	_, _, err = e.Store.TransitionTaskStateWithEvent(ctx, task.ID,
		[]string{string(TaskImplementing)}, string(TaskBlocked), kind, reason)
	return err
}

// taskPayloadNeedles are the texts that a payload jobMatchesTask accepts for
// task must contain: each non-empty trimmed task id and branch, raw and as
// encoding/json writes it inside a string, with and without HTML escaping.
// JSON escapes a string rune by rune, so a field whose trimmed value is v
// contains one of these whichever encoder wrote it.
func taskPayloadNeedles(task db.Task) []string {
	var needles []string
	add := func(needle string) {
		if needle != "" && !slices.Contains(needles, needle) {
			needles = append(needles, needle)
		}
	}
	for _, value := range []string{strings.TrimSpace(task.ID), strings.TrimSpace(task.Branch)} {
		if value == "" {
			continue
		}
		add(value)
		var plain bytes.Buffer
		encoder := json.NewEncoder(&plain)
		encoder.SetEscapeHTML(false)
		// Encode appends a newline; both forms drop the enclosing quotes.
		if err := encoder.Encode(value); err == nil {
			encoded := strings.TrimSuffix(plain.String(), "\n")
			add(encoded[1 : len(encoded)-1])
		}
		if escaped, err := json.Marshal(value); err == nil {
			add(string(escaped[1 : len(escaped)-1]))
		}
	}
	return needles
}

func jobMatchesTask(payload JobPayload, task db.Task) bool {
	if taskID := strings.TrimSpace(task.ID); taskID != "" && strings.TrimSpace(payload.TaskID) == taskID {
		return true
	}
	branch := strings.TrimSpace(task.Branch)
	return branch != "" && strings.TrimSpace(payload.Branch) == branch &&
		strings.TrimSpace(payload.Repo) == strings.TrimSpace(task.RepoFullName)
}

func jobKeepsTaskLive(job db.Job, events []db.JobEvent) bool {
	switch JobState(job.State) {
	case JobQueued, JobRunning:
		return true
	}
	if IsSettledJobState(job.State) && advancementPending(events) {
		return true
	}
	return job.State == string(JobCancelled) && cancellationFromRunningUnsettled(events)
}

// advancementPending answers "does this settled job still OWE its parent an
// advance", which is what keeps the coordinator's task alive while the debt is
// outstanding.
//
// Two independent mechanisms open that debt and both must be recognised here
// (#1673/#1731). advance_retry is the retry actuator's marker, written after the
// terminal state. supersede_finalize_pending is the closed-PR supersession's, and
// it commits in the SAME transaction as the terminal write. Knowing only the first
// makes a superseded child with outstanding debt look finally dead: the sweep would
// still re-drive it, but the coordinator's task would already have been treated as
// dead while the parent was still waiting.
func advancementPending(events []db.JobEvent) bool {
	pending := false
	seen := false
	for _, event := range events {
		switch event.Kind {
		case "advance_started", "advance_retry", JobEventSupersedeFinalizePending:
			pending = true
			seen = true
		case "advance_completed", "advance_retried", "advance_blocked", "advance_retry_skipped", "retry_queued", JobEventSupersedeFinalizeCompleted, ReviewLoopDetectedEventKind:
			pending = false
			seen = true
		}
	}
	return seen && pending
}

func cancellationFromRunningUnsettled(events []db.JobEvent) bool {
	for i := len(events) - 1; i >= 0; i-- {
		switch events[i].Kind {
		case "cancel_settled":
			return false
		case string(JobCancelled), JobEventSupersededStaleHead:
			return strings.HasPrefix(events[i].Message, "cancel requested from running")
		}
	}
	return false
}
