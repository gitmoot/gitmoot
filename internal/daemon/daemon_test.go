package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func TestPollOnceCreatesJobAndAcknowledgement(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{
			Number:  7,
			Title:   "Task 7",
			State:   "open",
			URL:     "https://github.com/gitmoot/gitmoot/pull/7",
			HeadRef: "task-7",
			BaseRef: "main",
			HeadSHA: "abc123",
		}},
		comments: map[int64][]github.IssueComment{
			7: {{ID: 101, Body: "/gitmoot audit review focus on tests", Author: "alice"}},
		},
	}

	err := (Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &workflow.Engine{Store: store, RequireWorkflowPolicy: func(string) workflow.RequireWorkflowPolicy {
		return workflow.RequireWorkflowPolicy{Enabled: true, Mode: "strict"}
	}}}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.posted) != 1 {
		t.Fatalf("posted acknowledgements = %+v, want 1", client.posted)
	}
	if !strings.Contains(client.posted[0].body, "queued `review` run") || !strings.Contains(client.posted[0].body, "`audit`") {
		t.Fatalf("ack body = %q", client.posted[0].body)
	}

	jobID := jobID(repo, 7, 101, 0, "audit", "review")
	job, err := store.GetJob(ctx, jobID)
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if job.Agent != "audit" || job.Type != "review" || job.State != string(workflow.JobQueued) {
		t.Fatalf("job = %+v", job)
	}
	var payload workflow.JobPayload
	if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.Repo != repo.FullName() || payload.Branch != "task-7" || payload.PullRequest != 7 || payload.Sender != "alice" || payload.Instructions != "focus on tests" {
		t.Fatalf("payload = %+v", payload)
	}
	if !strings.HasPrefix(payload.WorkflowID, "adhoc/") {
		t.Fatalf("strict comment dispatch workflow=%q, want auto label", payload.WorkflowID)
	}
	events, err := store.ListJobEvents(ctx, jobID)
	if err != nil {
		t.Fatalf("ListJobEvents returned error: %v", err)
	}
	// review_pool_unresolved is expected here: this daemon has no engine wired,
	// so the comment-dispatched review genuinely has no provider fallback (#2186).
	if len(events) != 4 || events[0].Kind != string(workflow.JobQueued) || events[1].Kind != "workflow_autolabeled" ||
		events[2].Kind != "review_pool_unresolved" || events[3].Kind != "routed" {
		t.Fatalf("events = %+v", events)
	}
}

func TestPollOnceAcknowledgesAgentWithoutRepoAccess(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{
			Number:  7,
			Title:   "Task 7",
			State:   "open",
			URL:     "https://github.com/gitmoot/gitmoot/pull/7",
			HeadRef: "task-7",
			BaseRef: "main",
			HeadSHA: "abc123",
		}},
		comments: map[int64][]github.IssueComment{
			7: {{ID: 101, Body: "/gitmoot audit review focus on tests", Author: "alice"}},
		},
	}

	err := (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.posted) != 1 || !strings.Contains(client.posted[0].body, "not allowed") {
		t.Fatalf("posted acknowledgements = %+v, want not-allowed ack", client.posted)
	}
	jobID := jobID(repo, 7, 101, 0, "audit", "review")
	if _, err := store.GetJob(ctx, jobID); err == nil {
		t.Fatal("job was queued for agent without repo access")
	}
}

func TestPollOnceRecordsAlreadyRoutedPullRequestWithoutDuplicateReviewRound(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "lead",
		Role:           "lead",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"implement"},
		AutonomyPolicy: "workspace-write",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent lead returned error: %v", err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent audit returned error: %v", err)
	}
	stalePayload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-7",
		PullRequest: 7,
		HeadSHA:     "old123",
		TaskID:      "task-7",
		LeadAgent:   "lead",
		Reviewers:   []string{"audit"},
		ReviewRound: "review-1",
	})
	if err != nil {
		t.Fatalf("Marshal returned error: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID:      "review-audit-task-7-review-1",
		Agent:   "audit",
		Type:    "review",
		State:   string(workflow.JobQueued),
		Payload: string(stalePayload),
	}, db.JobEvent{Kind: string(workflow.JobQueued), Message: "old routed review"}); err != nil {
		t.Fatalf("CreateJobWithEvent stale returned error: %v", err)
	}
	currentPayload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-7",
		PullRequest: 7,
		HeadSHA:     "abc123",
		TaskID:      "task-7",
		LeadAgent:   "lead",
		Reviewers:   []string{"audit"},
		ReviewRound: "review-2",
	})
	if err != nil {
		t.Fatalf("Marshal current returned error: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID:      "review-audit-task-7-review-2",
		Agent:   "audit",
		Type:    "review",
		State:   string(workflow.JobQueued),
		Payload: string(currentPayload),
	}, db.JobEvent{Kind: string(workflow.JobQueued), Message: "already routed by engine"}); err != nil {
		t.Fatalf("CreateJobWithEvent returned error: %v", err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo.FullName(),
		Number:       7,
		HeadBranch:   "task-7",
		HeadSHA:      "abc123",
		State:        "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{
			Number:  7,
			Title:   "Task 7",
			State:   "open",
			URL:     "https://github.com/gitmoot/gitmoot/pull/7",
			HeadRef: "task-7",
			BaseRef: "main",
			HeadSHA: "abc123",
		}},
		comments: map[int64][]github.IssueComment{7: {}},
	}
	engine := workflow.Engine{
		Store: store,
		JobID: func(request workflow.JobRequest) string {
			parts := []string{request.Action, request.Agent, request.TaskID}
			if request.ReviewRound != "" {
				parts = append(parts, request.ReviewRound)
			}
			return strings.Join(parts, "-")
		},
	}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if _, err := store.GetJob(ctx, "review-audit-task-7-review-3"); err == nil {
		t.Fatal("already routed pull request created a duplicate review round")
	}
	if pr, err := store.GetPullRequest(ctx, repo.FullName(), 7); err != nil || pr.HeadSHA != "abc123" {
		t.Fatalf("stored pull request = %+v err=%v", pr, err)
	}
}

func TestPollOnceReconcilesReviewingPullRequestWithApprovedCurrentReview(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "lead",
		Role:           "lead",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"implement"},
		AutonomyPolicy: "workspace-write",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent lead returned error: %v", err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent audit returned error: %v", err)
	}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "task-007",
		RepoFullName: repo.FullName(),
		GoalID:       "goal-1",
		Title:        "Task 7",
		State:        string(workflow.TaskReviewing),
		Branch:       "task-7",
	}); err != nil {
		t.Fatalf("UpsertTask returned error: %v", err)
	}
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-7",
		PullRequest: 7,
		HeadSHA:     "abc123",
		TaskID:      "task-007",
		TaskTitle:   "Task 7",
		LeadAgent:   "lead",
		Reviewers:   []string{"audit"},
		ReviewRound: "review-1",
		Result:      &workflow.AgentResult{Decision: "approved", Summary: "approved", TestsRun: []string{"go test ./... -> ok"}},
	})
	if err != nil {
		t.Fatalf("Marshal returned error: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID:      "review-audit-task-007-review-1",
		Agent:   "audit",
		Type:    "review",
		State:   string(workflow.JobSucceeded),
		Payload: string(payload),
	}, db.JobEvent{Kind: string(workflow.JobSucceeded), Message: "review completed before daemon reconciliation"}); err != nil {
		t.Fatalf("CreateJobWithEvent returned error: %v", err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo.FullName(),
		Number:       7,
		HeadBranch:   "task-7",
		BaseBranch:   "main",
		HeadSHA:      "abc123",
		State:        "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{
			Number:  7,
			Title:   "Task 7",
			State:   "open",
			URL:     "https://github.com/gitmoot/gitmoot/pull/7",
			HeadRef: "task-7",
			BaseRef: "main",
			HeadSHA: "abc123",
		}},
		comments: map[int64][]github.IssueComment{7: {}},
	}
	gate := &fakeWorkflowMergeGate{decision: workflow.MergeDecision{Ready: true}}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	task, err := store.GetTask(ctx, "task-007")
	if err != nil {
		t.Fatalf("GetTask returned error: %v", err)
	}
	if task.State != string(workflow.TaskReadyToMerge) {
		t.Fatalf("task state = %q, want ready_to_merge", task.State)
	}
	if len(gate.requests) != 1 || gate.requests[0].HeadSHA != "abc123" {
		t.Fatalf("merge gate requests = %+v", gate.requests)
	}
}

func TestPollOnceRetriesReadyToMergePullRequestWithoutHeadChange(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "task-7",
		RepoFullName: repo.FullName(),
		GoalID:       "goal-1",
		Title:        "Task 7",
		State:        string(workflow.TaskReadyToMerge),
		Branch:       "task-7",
	}); err != nil {
		t.Fatalf("UpsertTask returned error: %v", err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "builder",
		Role:           "builder",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"implement"},
		AutonomyPolicy: "workspace-write",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo.FullName(),
		Number:       7,
		URL:          "https://github.com/gitmoot/gitmoot/pull/7",
		HeadBranch:   "task-7",
		BaseBranch:   "main",
		HeadSHA:      "abc123",
		State:        "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{
			Number:  7,
			Title:   "Task 7",
			State:   "open",
			URL:     "https://github.com/gitmoot/gitmoot/pull/7",
			HeadRef: "task-7",
			BaseRef: "main",
			HeadSHA: "abc123",
		}},
		comments: map[int64][]github.IssueComment{7: {}},
	}
	gate := &fakeWorkflowMergeGate{decision: workflow.MergeDecision{Ready: true, Merged: true}}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(gate.requests) != 1 || gate.requests[0].PullRequest != 7 || gate.requests[0].HeadSHA != "abc123" {
		t.Fatalf("merge gate requests = %+v", gate.requests)
	}
}

func TestPollOnceRetriesReadyToMergePullRequestDespiteConsecutiveChangedPolls(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "task-7",
		RepoFullName: repo.FullName(),
		GoalID:       "goal-1",
		Title:        "Task 7",
		State:        string(workflow.TaskReadyToMerge),
		Branch:       "task-7",
	}); err != nil {
		t.Fatalf("UpsertTask returned error: %v", err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo.FullName(),
		Number:       7,
		URL:          "https://github.com/gitmoot/gitmoot/pull/7",
		HeadBranch:   "task-7",
		BaseBranch:   "main",
		HeadSHA:      "current-head",
		State:        "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-7",
		PullRequest: 7,
		HeadSHA:     "stale-head",
		TaskID:      "task-7",
		LeadAgent:   "lead",
		Reviewers:   []string{"reviewer"},
		ReviewRound: "review-1",
		Result:      &workflow.AgentResult{Decision: "approved", TestsRun: []string{"go test ./... -> ok"}},
	})
	if err != nil {
		t.Fatalf("Marshal review payload returned error: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID:      "review-reviewer-task-7-review-1",
		Agent:   "reviewer",
		Type:    "review",
		State:   string(workflow.JobSucceeded),
		Payload: string(payload),
	}, db.JobEvent{Kind: string(workflow.JobSucceeded), Message: "review completed on stale head"}); err != nil {
		t.Fatalf("CreateJobWithEvent returned error: %v", err)
	}
	pull := github.PullRequest{
		Number:           7,
		Title:            "Task 7",
		State:            "open",
		URL:              "https://github.com/gitmoot/gitmoot/pull/7",
		HeadRef:          "task-7",
		HeadRepoFullName: repo.FullName(),
		BaseRef:          "main",
		HeadSHA:          "current-head",
	}
	client := &fakeGitHub{
		pulls:    []github.PullRequest{pull},
		comments: map[int64][]github.IssueComment{7: {}},
	}
	gate := &fakeWorkflowMergeGate{decision: workflow.MergeDecision{Ready: true}}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	for poll := 1; poll <= 2; poll++ {
		changed, err := daemon.pullRequestChanged(ctx, pull, newReviewJobsMemo(store, daemon.Repo.FullName()))
		if err != nil {
			t.Fatalf("poll %d pullRequestChanged returned error: %v", poll, err)
		}
		if !changed {
			t.Fatalf("poll %d pullRequestChanged = false, want true from retained stale-head review", poll)
		}
		ready, err := daemon.pullRequestReadyToMerge(ctx, pull)
		if err != nil {
			t.Fatalf("poll %d pullRequestReadyToMerge returned error: %v", poll, err)
		}
		if !ready {
			t.Fatalf("poll %d pullRequestReadyToMerge = false, want true", poll)
		}
		if err := daemon.PollOnce(ctx); err != nil {
			t.Fatalf("poll %d PollOnce returned error: %v", poll, err)
		}
	}

	if len(gate.requests) != 2 {
		t.Fatalf("merge gate requests = %+v, want one for each changed poll", gate.requests)
	}
}

func TestPollOnceClearedMergeGateSupersedesInitialMarker(t *testing.T) {
	ctx := context.Background()
	_, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskReadyToMerge)
	client.checks[0].Bucket = "pass"
	client.checks[0].State = "COMPLETED"
	client.checks[0].CompletedAt = "2026-08-31T03:20:15Z"

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.statuses) != 2 {
		t.Fatalf("statuses = %+v, want initial pending marker followed by success", client.statuses)
	}
	if marker := client.statuses[0]; marker.Context != "gitmoot/merge-gate" ||
		marker.State != "pending" ||
		marker.Description != "Gitmoot merge gate has not cleared this head" {
		t.Fatalf("initial status = %+v, want uncleared-head pending marker", marker)
	}
	if cleared := client.statuses[1]; cleared.Context != "gitmoot/merge-gate" || cleared.State != "success" {
		t.Fatalf("final status = %+v, want cleared-head success", cleared)
	}
	if len(client.merges) != 1 {
		t.Fatalf("merge inputs = %+v, want one merge", client.merges)
	}
}

func TestPollOnceMarksManagedHeadBeforeMergeGateIsEligible(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskChangesRequested)

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.statuses) != 1 {
		t.Fatalf("statuses = %+v, want one pending marker", client.statuses)
	}
	if marker := client.statuses[0]; marker.Context != "gitmoot/merge-gate" ||
		marker.State != "pending" ||
		marker.Description != "Gitmoot merge gate has not cleared this head" {
		t.Fatalf("status = %+v, want uncleared-head pending marker", marker)
	}
	if len(client.merges) != 0 {
		t.Fatalf("merge inputs = %+v, want none", client.merges)
	}
	observation, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGateStatusObservation returned error: %v", err)
	}
	if observation.HeadSHA != "abc123" || observation.Kind != mergeGateStatusMarker {
		t.Fatalf("status observation = %+v, want current-head marker", observation)
	}
	if _, err := store.GetMergeGate(ctx, "gitmoot/gitmoot", 7); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetMergeGate error = %v, want marker bookkeeping separate from gate decisions", err)
	}
}

func TestMergeGateMarkerRetriesAfterHeadStorageAdvances(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskChangesRequested)
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: "gitmoot/gitmoot",
		Number:       7,
		HeadBranch:   "task-7",
		BaseBranch:   "main",
		HeadSHA:      "old123",
		State:        "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}
	blocked := db.MergeGate{
		RepoFullName: "gitmoot/gitmoot",
		PullRequest:  7,
		State:        "blocked",
		Reason:       "external commit status ci is not successful",
	}
	if err := store.UpsertMergeGate(ctx, blocked); err != nil {
		t.Fatalf("UpsertMergeGate returned error: %v", err)
	}
	// The stored row, UpdatedAt included, is the expectation, so a rewrite of
	// the blocked verdict is caught by its state, reason or updated_at.
	blocked, err := store.GetMergeGate(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGate returned error: %v", err)
	}
	client.statusErrs = []error{errors.New("transient status failure")}
	pull := client.pulls[0]

	daemon.ensureMergeGateStatus(ctx, pull)
	if err := daemon.recordPullRequest(ctx, pull); err != nil {
		t.Fatalf("recordPullRequest returned error: %v", err)
	}
	daemon.ensureMergeGateStatus(ctx, pull)

	if len(client.statuses) != 2 || client.statusSucceeded[0] || !client.statusSucceeded[1] {
		t.Fatalf("status attempts = %+v succeeded=%v, want failed write followed by retry", client.statuses, client.statusSucceeded)
	}
	observation, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGateStatusObservation returned error: %v", err)
	}
	if observation.HeadSHA != "abc123" || observation.Kind != mergeGateStatusMarker {
		t.Fatalf("status observation = %+v, want successful retry at current head", observation)
	}
	gate, err := store.GetMergeGate(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGate returned error: %v", err)
	}
	if gate != blocked {
		t.Fatalf("merge gate = %+v, want blocked verdict preserved as %+v", gate, blocked)
	}
}

func TestPollOnceAutoMergeDisabledDoesNotPublishMarker(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskChangesRequested)
	daemon.AutoMergeEnabled = func(string) bool { return false }

	for poll := 1; poll <= 2; poll++ {
		if err := daemon.PollOnce(ctx); err != nil {
			t.Fatalf("poll %d PollOnce returned error: %v", poll, err)
		}
	}
	if len(client.statuses) != 0 {
		t.Fatalf("statuses = %+v, want no marker when auto-merge is disabled", client.statuses)
	}
	if client.combinedStatusCalls != 1 {
		t.Fatalf("GetCombinedStatus calls = %d, want one inactive-head probe", client.combinedStatusCalls)
	}
	observation, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGateStatusObservation returned error: %v", err)
	}
	if observation.HeadSHA != "abc123" || observation.Kind != mergeGateStatusCleared {
		t.Fatalf("status observation = %+v, want cleared current head", observation)
	}
}

func TestPollOnceExternalMergeGateDoesNotPublishMarker(t *testing.T) {
	ctx := context.Background()
	t.Setenv("GITMOOT_DISABLE_NATIVE_MERGE_GATE", "1")
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskChangesRequested)

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.statuses) != 0 {
		t.Fatalf("statuses = %+v, want no marker when an external gate owns the decision", client.statuses)
	}
	observation, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGateStatusObservation returned error: %v", err)
	}
	if observation.Kind != mergeGateStatusCleared {
		t.Fatalf("status observation = %+v, want inactive under an external gate", observation)
	}
}

func TestPollOnceExternalMergeGateClearsGenericMarker(t *testing.T) {
	ctx := context.Background()
	t.Setenv("GITMOOT_DISABLE_NATIVE_MERGE_GATE", "1")
	_, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskChangesRequested)
	if _, err := client.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        daemon.Repo,
		SHA:         "abc123",
		State:       "pending",
		Context:     workflow.GitmootMergeGateContext,
		Description: mergeGateUnclearedDescription,
	}); err != nil {
		t.Fatalf("seed CreateCommitStatus returned error: %v", err)
	}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.statuses) != 2 {
		t.Fatalf("statuses = %+v, want seeded marker followed by not-applied success", client.statuses)
	}
	cleared := client.statuses[1]
	if cleared.State != "success" || cleared.Description != mergeGateNotAppliedDescription {
		t.Fatalf("clearance status = %+v, want not-applied success", cleared)
	}
}

func TestPollOnceAwaitingHumanClearsTheGenericMarker(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskAwaitingHumanMerge)
	if _, err := client.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        daemon.Repo,
		SHA:         "abc123",
		State:       "pending",
		Context:     workflow.GitmootMergeGateContext,
		Description: mergeGateUnclearedDescription,
	}); err != nil {
		t.Fatalf("seed CreateCommitStatus returned error: %v", err)
	}
	if err := store.UpsertMergeGateStatusObservation(ctx, db.MergeGateStatusObservation{
		RepoFullName: "gitmoot/gitmoot",
		PullRequest:  7,
		HeadSHA:      "abc123",
		Kind:         mergeGateStatusMarker,
	}); err != nil {
		t.Fatalf("UpsertMergeGateStatusObservation returned error: %v", err)
	}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.statuses) != 2 {
		t.Fatalf("statuses = %+v, want marker followed by not-applied success", client.statuses)
	}
	cleared := client.statuses[1]
	if cleared.State != "success" ||
		cleared.Context != workflow.GitmootMergeGateContext ||
		cleared.Description != mergeGateNotAppliedDescription {
		t.Fatalf("clearance status = %+v, want not-applied success", cleared)
	}
	observation, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGateStatusObservation returned error: %v", err)
	}
	if observation.Kind != mergeGateStatusCleared {
		t.Fatalf("status observation = %+v, want cleared", observation)
	}
}

// #3233: the poll that hands a ready head to a person also clears the pending
// reason the gate left on it, instead of the next poll minutes later.
func TestPollOnceClearsThePendingGateStatusItHandsToAHuman3233(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskReadyToMerge)
	daemon.Workflow = &workflow.Engine{Store: store, MergeGate: &fakeWorkflowMergeGate{decision: workflow.MergeDecision{
		LeaveOpen: true, Reason: workflow.PlainReason("human merge required"),
	}}}
	if _, err := client.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        daemon.Repo,
		SHA:         "abc123",
		State:       "pending",
		Context:     workflow.GitmootMergeGateContext,
		Description: "external CI check build is pending",
	}); err != nil {
		t.Fatal(err)
	}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	task, err := store.GetTask(ctx, "task-7")
	if err != nil || task.State != string(workflow.TaskAwaitingHumanMerge) {
		t.Fatalf("task = %+v, %v; want awaiting_human_merge", task, err)
	}
	last := client.statuses[len(client.statuses)-1]
	if last.Context != workflow.GitmootMergeGateContext || last.State != "success" || last.Description != mergeGateNotAppliedDescription {
		t.Fatalf("statuses = %+v, want the pending gate status cleared in the same poll", client.statuses)
	}
}

func TestPollOnceInactiveTaskPreservesRealGateVerdict(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskAwaitingHumanMerge)
	if _, err := client.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        daemon.Repo,
		SHA:         "abc123",
		State:       "failure",
		Context:     workflow.GitmootMergeGateContext,
		Description: "external CI failed",
	}); err != nil {
		t.Fatalf("seed CreateCommitStatus returned error: %v", err)
	}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.statuses) != 1 || client.statuses[0].State != "failure" {
		t.Fatalf("statuses = %+v, want real gate verdict preserved", client.statuses)
	}
	observation, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGateStatusObservation returned error: %v", err)
	}
	if observation.Kind != mergeGateStatusCleared {
		t.Fatalf("status observation = %+v, want reconciled cleared head", observation)
	}
}

func TestPollOnceForkHeadCollidingWithReadyTaskRequestsNoMerge(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskReadyToMerge)
	gate := &fakeWorkflowMergeGate{decision: workflow.MergeDecision{Ready: true, Merged: true}}
	daemon.Workflow = &workflow.Engine{Store: store, MergeGate: gate}
	// Only the fork pull request is open: the local ready task's own PR is gone
	// from the listing, so nothing but branch-name collision can reach the gate.
	fork := client.pulls[0]
	fork.Number = 99
	fork.HeadRepoFullName = "fork/gitmoot"
	fork.HeadSHA = "fork123"
	client.pulls = []github.PullRequest{fork}
	client.pullsByState = map[string][]github.PullRequest{"open": {fork}}
	client.comments = map[int64][]github.IssueComment{99: {}}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: "gitmoot/gitmoot",
		Number:       99,
		HeadBranch:   "task-7",
		BaseBranch:   "main",
		HeadSHA:      "fork123",
		State:        "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(gate.requests) != 0 {
		t.Fatalf("merge gate requests = %+v, want none for a fork head", gate.requests)
	}
	task, err := store.GetTask(ctx, "task-7")
	if err != nil {
		t.Fatalf("GetTask returned error: %v", err)
	}
	if task.State != string(workflow.TaskReadyToMerge) {
		t.Fatalf("task state = %q, want %q left untouched by a fork pull request", task.State, workflow.TaskReadyToMerge)
	}
}

func TestPollOnceForkHeadCollidingWithManagedBranchGetsNoMarker(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskChangesRequested)
	// A fork pull request whose head branch TEXT collides with the managed
	// task-7 branch. Seeded in the local mirror at its own head so routing sees
	// no change and the marker reconciler is the only consumer under test.
	fork := client.pulls[0]
	fork.Number = 99
	fork.HeadRepoFullName = "fork/gitmoot"
	fork.HeadSHA = "fork123"
	client.pulls = append(client.pulls, fork)
	// An addressed comment from a commenter without write access: its refusal ack
	// on #99 is the proof below that the poll reached the fork PR.
	client.comments[99] = []github.IssueComment{{ID: 9901, Body: "/gitmoot status", Author: "outsider"}}
	client.permissions = map[string]string{"outsider": "read"}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: "gitmoot/gitmoot",
		Number:       99,
		HeadBranch:   "task-7",
		BaseBranch:   "main",
		HeadSHA:      "fork123",
		State:        "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	// Non-vacuity: the poll must actually have iterated BOTH pulls. Without this
	// the test would also pass if the fake silently stopped returning the fork PR,
	// which is the one way a fork-rejection assertion can pass for the wrong reason.
	// PR comments come from one repo-wide feed (#2791), so a per-PR call count no
	// longer shows iteration; the refusal ack posted to #99 does.
	reachedFork := false
	for _, posted := range client.posted {
		if posted.issueNumber == 99 {
			reachedFork = true
		}
	}
	if !reachedFork {
		t.Fatalf("posted = %+v, want the refusal ack on fork PR #99 (managed PR and fork PR both polled)", client.posted)
	}
	// The managed same-repo head is still marked in this very poll, so the guard
	// rejects fork identity rather than disabling the feature.
	if client.combinedStatusCalls != 1 || len(client.statuses) != 1 {
		t.Fatalf("GetCombinedStatus calls = %d statuses = %+v, want exactly the managed head reconciled", client.combinedStatusCalls, client.statuses)
	}
	if client.statuses[0].SHA != "abc123" {
		t.Fatalf("status SHA = %q, want the managed head abc123 and never the fork head", client.statuses[0].SHA)
	}
	if _, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 99); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetMergeGateStatusObservation error = %v, want no observation for a fork pull request", err)
	}
}

func TestPollOnceMarkerObservationAvoidsRepeatedStatusReads(t *testing.T) {
	ctx := context.Background()
	_, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskChangesRequested)

	for poll := 1; poll <= 2; poll++ {
		if err := daemon.PollOnce(ctx); err != nil {
			t.Fatalf("poll %d PollOnce returned error: %v", poll, err)
		}
	}
	if len(client.statuses) != 1 {
		t.Fatalf("statuses = %+v, want one marker write", client.statuses)
	}
	if client.combinedStatusCalls != 1 {
		t.Fatalf("GetCombinedStatus calls = %d, want one current-head probe", client.combinedStatusCalls)
	}
}

func TestPollOncePreservesExistingCurrentHeadGateStatus(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskChangesRequested)
	if _, err := client.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        daemon.Repo,
		SHA:         "abc123",
		State:       "pending",
		Context:     workflow.GitmootMergeGateContext,
		Description: "external CI check is pending",
	}); err != nil {
		t.Fatalf("seed CreateCommitStatus returned error: %v", err)
	}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.statuses) != 1 || client.statuses[0].Description != "external CI check is pending" {
		t.Fatalf("statuses = %+v, want existing verdict unchanged", client.statuses)
	}
	observation, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGateStatusObservation returned error: %v", err)
	}
	if observation.Kind != mergeGateStatusObserved {
		t.Fatalf("status observation = %+v, want observed gate verdict", observation)
	}
}

func TestPollOnceUnmanagedPullRequestSkipsMergeGateStatusProbe(t *testing.T) {
	ctx := context.Background()
	_, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskChangesRequested)
	client.pulls[0].HeadRef = "unmanaged"

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if client.combinedStatusCalls != 0 || len(client.statuses) != 0 {
		t.Fatalf("GetCombinedStatus calls = %d statuses = %+v, want unmanaged PR untouched", client.combinedStatusCalls, client.statuses)
	}
}

func TestPollOnceMarkerWriteFailureDoesNotBlockClearedHead(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskReadyToMerge)
	client.checks[0].Bucket = "pass"
	client.checks[0].State = "COMPLETED"
	client.checks[0].CompletedAt = "2026-08-31T03:20:15Z"
	client.statusErrs = []error{errors.New("marker status bookkeeping unavailable")}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.statuses) != 2 || client.statuses[0].State != "pending" || client.statuses[1].State != "success" {
		t.Fatalf("statuses = %+v, want failed pending attempt followed by success", client.statuses)
	}
	if len(client.merges) != 1 {
		t.Fatalf("merge inputs = %+v, want one merge despite marker write failure", client.merges)
	}
	task, err := store.GetTask(ctx, "task-7")
	if err != nil {
		t.Fatalf("GetTask returned error: %v", err)
	}
	if task.State != string(workflow.TaskMerged) {
		t.Fatalf("task state = %q, want %q", task.State, workflow.TaskMerged)
	}
}

func TestMergeGateSkippedFanoutStaysPendingWhileNamedCheckRuns(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, gate := newSkippedFanoutPendingGateDaemon(t, workflow.TaskReadyToMerge)
	request := workflow.MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 7, TaskID: "task-7"}

	decision, err := gate.Evaluate(ctx, request)
	if err != nil {
		t.Fatalf("initial Evaluate returned error: %v", err)
	}
	if !decision.Ready || decision.Merged {
		t.Fatalf("initial decision = %+v", decision)
	}
	if len(client.statuses) != 1 || client.statuses[0].Context != "gitmoot/merge-gate" || client.statuses[0].State != "pending" {
		t.Fatalf("initial statuses = %+v", client.statuses)
	}

	for poll := 1; poll <= 2; poll++ {
		if err := daemon.PollOnce(ctx); err != nil {
			t.Fatalf("pending poll %d returned error: %v", poll, err)
		}
		status := client.statuses[len(client.statuses)-1]
		if status.Context != "gitmoot/merge-gate" || status.State != "pending" {
			t.Fatalf("pending poll %d status = %+v", poll, status)
		}
		if len(client.merges) != 0 {
			t.Fatalf("pending poll %d merge inputs = %+v", poll, client.merges)
		}
		task, err := store.GetTask(ctx, "task-7")
		if err != nil {
			t.Fatalf("pending poll %d GetTask returned error: %v", poll, err)
		}
		if task.State != string(workflow.TaskReadyToMerge) {
			t.Fatalf("pending poll %d task state = %q, want %q", poll, task.State, workflow.TaskReadyToMerge)
		}
	}
}

func TestPollOnceSkippedFanoutReevaluatesCompletedNamedCheck(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, gate := newSkippedFanoutPendingGateDaemon(t, workflow.TaskReadyToMerge)
	request := workflow.MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 7, TaskID: "task-7"}

	decision, err := gate.Evaluate(ctx, request)
	if err != nil {
		t.Fatalf("initial Evaluate returned error: %v", err)
	}
	if !decision.Ready || decision.Merged {
		t.Fatalf("initial decision = %+v", decision)
	}
	if len(client.statuses) != 1 || client.statuses[0].State != "pending" {
		t.Fatalf("initial statuses = %+v", client.statuses)
	}

	client.checks[0].Bucket = "pass"
	client.checks[0].State = "COMPLETED"
	client.checks[0].CompletedAt = "2026-08-31T03:20:15Z"
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("completed poll returned error: %v", err)
	}
	if len(client.statuses) != 2 {
		t.Fatalf("completed poll statuses = %+v", client.statuses)
	}
	status := client.statuses[len(client.statuses)-1]
	if status.Context != "gitmoot/merge-gate" || status.State != "success" {
		t.Fatalf("completed poll status = %+v", status)
	}
	if len(client.merges) != 1 {
		t.Fatalf("completed poll merge inputs = %+v", client.merges)
	}
	task, err := store.GetTask(ctx, "task-7")
	if err != nil {
		t.Fatalf("completed poll GetTask returned error: %v", err)
	}
	if task.State != string(workflow.TaskMerged) {
		t.Fatalf("completed poll task state = %q, want %q", task.State, workflow.TaskMerged)
	}
}

func TestPollOnceSkippedFanoutRetriesAfterPendingStatusWriteFailure(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskPullRequestOpen)
	client.statusErrs = []error{errors.New("status bookkeeping unavailable")}

	if err := daemon.Workflow.AdvanceJob(ctx, "review-job"); err != nil {
		t.Fatalf("AdvanceJob returned error: %v", err)
	}
	if len(client.statuses) != 1 || client.statuses[0].State != "pending" {
		t.Fatalf("AdvanceJob statuses = %+v", client.statuses)
	}
	task, err := store.GetTask(ctx, "task-7")
	if err != nil {
		t.Fatalf("AdvanceJob GetTask returned error: %v", err)
	}
	if task.State != string(workflow.TaskReadyToMerge) {
		t.Fatalf("AdvanceJob task state = %q, want %q", task.State, workflow.TaskReadyToMerge)
	}

	client.checks[0].Bucket = "pass"
	client.checks[0].State = "COMPLETED"
	client.checks[0].CompletedAt = "2026-08-31T03:20:15Z"
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("retry PollOnce returned error: %v", err)
	}
	if len(client.statuses) != 3 ||
		client.statuses[1].State != "pending" ||
		client.statuses[1].Description != mergeGateUnclearedDescription ||
		client.statuses[2].State != "success" {
		t.Fatalf("retry PollOnce statuses = %+v, want failed pending, visible retry marker, then success", client.statuses)
	}
	if len(client.merges) != 1 {
		t.Fatalf("retry PollOnce merge inputs = %+v", client.merges)
	}
}

func newSkippedFanoutPendingGateDaemon(t *testing.T, initialState workflow.TaskState) (*db.Store, *mergeGateRaceGitHub, Daemon, *workflow.PolicyMergeGate) {
	t.Helper()
	ctx := context.Background()
	store := testStore(t)
	// #2004: the merge gate resolves a runtime FAMILY for the reviewer and every
	// recorded implementer and fails closed when it cannot. This fixture names an
	// agent and never registered one, which is a shape production does not have.
	// Seeded here rather than at testStore, because a package-wide seed also
	// registers agents for tests that deliberately model an ABSENT or unscoped
	// one - measured: it turned four unrelated poll tests red.
	dbtest.SeedGateFixtureAgent(t, store, "audit")
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "task-7",
		RepoFullName: repo.FullName(),
		GoalID:       "goal-1",
		Title:        "Task 7",
		State:        string(initialState),
		Branch:       "task-7",
	}); err != nil {
		t.Fatalf("UpsertTask returned error: %v", err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "lead",
		Role:           "implementer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"implement"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo.FullName(),
		Number:       7,
		URL:          "https://github.com/gitmoot/gitmoot/pull/7",
		HeadBranch:   "task-7",
		BaseBranch:   "main",
		HeadSHA:      "abc123",
		State:        "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}
	insertCompleted := func(job db.Job, payload workflow.JobPayload) {
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("json.Marshal returned error: %v", err)
		}
		job.State = string(workflow.JobSucceeded)
		job.Payload = string(encoded)
		if err := store.CreateJobWithEvent(ctx, job, db.JobEvent{
			Kind:    string(workflow.JobSucceeded),
			Message: "done",
		}); err != nil {
			t.Fatalf("CreateJobWithEvent returned error: %v", err)
		}
	}
	insertCompleted(db.Job{ID: "implement-job", Agent: "lead", Type: "implement"}, workflow.JobPayload{
		Repo:        repo.FullName(),
		PullRequest: 7,
		HeadSHA:     "abc123",
		TaskID:      "task-7",
		Result:      &workflow.AgentResult{Decision: "implemented", Summary: "implemented"},
	})
	insertCompleted(db.Job{ID: "review-job", Agent: "audit", Type: "review"}, workflow.JobPayload{
		Repo:        repo.FullName(),
		PullRequest: 7,
		HeadSHA:     "abc123",
		TaskID:      "task-7",
		ReviewRound: "review-1",
		Result:      &workflow.AgentResult{Decision: "approved", Summary: "ready", TestsRun: []string{"go test ./... -> ok"}},
	})
	mergeable := true
	baseClient := &fakeGitHub{
		pulls: []github.PullRequest{{
			Number:           7,
			Title:            "Task 7",
			State:            "open",
			URL:              "https://github.com/gitmoot/gitmoot/pull/7",
			HeadRef:          "task-7",
			HeadRepoFullName: repo.FullName(),
			BaseRef:          "main",
			HeadSHA:          "abc123",
			Mergeable:        &mergeable,
		}},
		comments: map[int64][]github.IssueComment{7: {}},
	}
	client := &mergeGateRaceGitHub{
		fakeGitHub: baseClient,
		checks: []github.PullRequestCheck{{
			Name:   "shard 4 / test",
			Bucket: "pending",
			State:  "IN_PROGRESS",
		}},
	}
	gate := &workflow.PolicyMergeGate{AutoMerge: true, Store: store, GitHub: client}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}
	return store, client, daemon, gate
}

// mergeGateRaceGitHub keeps a status write ledger, and its combined status
// carries only the latest successful status per context, as GitHub's does.
type mergeGateRaceGitHub struct {
	*fakeGitHub
	checks              []github.PullRequestCheck
	statuses            []github.CommitStatusInput
	statusSucceeded     []bool
	statusErrs          []error
	combinedStatusCalls int
	merges              []github.MergePullRequestInput
}

func (f *mergeGateRaceGitHub) GetCombinedStatus(_ context.Context, _ github.Repository, ref string) (github.CombinedStatus, error) {
	f.combinedStatusCalls++
	var latest []github.CommitStatus
	at := map[string]int{}
	for i, input := range f.statuses {
		if !f.statusSucceeded[i] || input.SHA != ref {
			continue
		}
		status := github.CommitStatus{State: input.State, Context: input.Context, Description: input.Description, TargetURL: input.TargetURL}
		if j, ok := at[status.Context]; ok {
			latest[j] = status
			continue
		}
		at[status.Context] = len(latest)
		latest = append(latest, status)
	}
	return github.CombinedStatus{Statuses: latest}, nil
}

func (f *mergeGateRaceGitHub) ListCheckRunsForRef(context.Context, github.Repository, string) ([]github.PullRequestCheck, error) {
	return append([]github.PullRequestCheck(nil), f.checks...), nil
}

func (f *mergeGateRaceGitHub) CreateCommitStatus(_ context.Context, input github.CommitStatusInput) (github.CommitStatus, error) {
	f.statuses = append(f.statuses, input)
	var err error
	if len(f.statusErrs) > 0 {
		err = f.statusErrs[0]
		f.statusErrs = f.statusErrs[1:]
	}
	f.statusSucceeded = append(f.statusSucceeded, err == nil)
	return github.CommitStatus{ID: int64(len(f.statuses)), Context: input.Context, State: input.State, Description: input.Description}, err
}

func (f *mergeGateRaceGitHub) CompareCommits(context.Context, github.Repository, string, string) (github.CompareResult, error) {
	// #2074 round four, P2: AHEAD CARRIES A POSITIVE ahead_by. GitHub's producer
	// does not emit status=ahead with ahead_by=0 - the exact PR ancestry probe on
	// this repo returned status=ahead, ahead_by=5, behind_by=0 - so the zero left
	// this fake describing a tuple the API cannot produce. `identical` is the
	// status that carries zero on both axes.
	return github.CompareResult{Status: "ahead", AheadBy: 3}, nil
}

func (f *mergeGateRaceGitHub) MergePullRequest(_ context.Context, input github.MergePullRequestInput) (github.MergeResult, error) {
	f.merges = append(f.merges, input)
	return github.MergeResult{Merged: true, SHA: "merge123"}, nil
}

func TestPollOnceRetriesReadyToMergePullRequestAfterBranchUpdateHeadChange(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "task-7",
		RepoFullName: repo.FullName(),
		GoalID:       "goal-1",
		Title:        "Task 7",
		State:        string(workflow.TaskReadyToMerge),
		Branch:       "task-7",
	}); err != nil {
		t.Fatalf("UpsertTask returned error: %v", err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "builder",
		Role:           "builder",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"implement"},
		AutonomyPolicy: "workspace-write",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo.FullName(),
		Number:       7,
		URL:          "https://github.com/gitmoot/gitmoot/pull/7",
		HeadBranch:   "task-7",
		BaseBranch:   "main",
		HeadSHA:      "old123",
		State:        "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{
			Number:  7,
			Title:   "Task 7",
			State:   "open",
			URL:     "https://github.com/gitmoot/gitmoot/pull/7",
			HeadRef: "task-7",
			BaseRef: "main",
			HeadSHA: "old123",
		}},
		comments: map[int64][]github.IssueComment{7: {}},
	}
	gate := &fakeWorkflowMergeGate{decision: workflow.MergeDecision{Ready: true, Reason: workflow.PlainReason("branch update requested")}}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("first PollOnce returned error: %v", err)
	}
	client.pulls[0].HeadSHA = "new456"
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce returned error: %v", err)
	}

	if len(gate.requests) != 2 {
		t.Fatalf("merge gate requests = %+v, want 2", gate.requests)
	}
	if gate.requests[0].HeadSHA != "old123" || gate.requests[1].HeadSHA != "new456" {
		t.Fatalf("merge gate request heads = %q, %q; want old123 then new456", gate.requests[0].HeadSHA, gate.requests[1].HeadSHA)
	}
}

func TestPollOnceRetriesClosedReadyToMergePullRequest(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "task-7",
		RepoFullName: repo.FullName(),
		GoalID:       "goal-1",
		Title:        "Task 7",
		State:        string(workflow.TaskReadyToMerge),
		Branch:       "task-7",
	}); err != nil {
		t.Fatalf("UpsertTask returned error: %v", err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo.FullName(),
		Number:       7,
		URL:          "https://github.com/gitmoot/gitmoot/pull/7",
		HeadBranch:   "task-7",
		BaseBranch:   "main",
		HeadSHA:      "abc123",
		State:        "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}
	client := &fakeGitHub{
		pullsByState: map[string][]github.PullRequest{
			"open": {},
			"closed": {{
				Number:  6,
				Title:   "Task 7 old",
				State:   "closed",
				Merged:  true,
				URL:     "https://github.com/gitmoot/gitmoot/pull/6",
				HeadRef: "task-7",
				BaseRef: "main",
				HeadSHA: "old123",
			}, {
				Number:  7,
				Title:   "Task 7",
				State:   "closed",
				Merged:  true,
				URL:     "https://github.com/gitmoot/gitmoot/pull/7",
				HeadRef: "task-7",
				BaseRef: "main",
				HeadSHA: "abc123",
			}},
		},
		comments: map[int64][]github.IssueComment{},
	}
	gate := &fakeWorkflowMergeGate{decision: workflow.MergeDecision{Ready: true, Merged: true}}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(gate.requests) != 1 || gate.requests[0].PullRequest != 7 || gate.requests[0].HeadSHA != "abc123" {
		t.Fatalf("merge gate requests = %+v", gate.requests)
	}
	stored, err := store.GetPullRequest(ctx, repo.FullName(), 7)
	if err != nil || stored.State != "merged" {
		t.Fatalf("stored pull request = %+v, err=%v; want merged", stored, err)
	}
}

func TestPollOnceDedupesSeenComments(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{Number: 3, Title: "Task 3", State: "open", HeadRef: "task-3", BaseRef: "main"}},
		comments: map[int64][]github.IssueComment{
			3: {{ID: 202, Body: "/gitmoot audit review", Author: "bob"}},
		},
	}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("first PollOnce returned error: %v", err)
	}
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce returned error: %v", err)
	}
	if len(client.posted) != 1 {
		t.Fatalf("posted acknowledgements = %+v, want one after duplicate poll", client.posted)
	}
}

func TestPollOnceQueuesRepeatedCommandsInOneComment(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{Number: 6, Title: "Task 6", State: "open", HeadRef: "task-6", BaseRef: "main"}},
		comments: map[int64][]github.IssueComment{
			6: {{ID: 505, Body: "/gitmoot audit review first\n/gitmoot audit review second", Author: "erin"}},
		},
	}

	err := (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.posted) != 2 {
		t.Fatalf("posted acknowledgements = %+v, want 2", client.posted)
	}
	for sequence := 0; sequence < 2; sequence++ {
		if _, err := store.GetJob(ctx, jobID(repo, 6, 505, sequence, "audit", "review")); err != nil {
			t.Fatalf("GetJob for sequence %d returned error: %v", sequence, err)
		}
	}
}

func TestPollOnceAcknowledgesUnknownAgentWithoutJob(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{Number: 4, Title: "Task 4", State: "open", HeadRef: "task-4", BaseRef: "main"}},
		comments: map[int64][]github.IssueComment{
			4: {{ID: 303, Body: "/gitmoot missing review", Author: "carol"}},
		},
	}

	err := (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.posted) != 1 || !strings.Contains(client.posted[0].body, "could not find subscribed reviewer `missing`") {
		t.Fatalf("posted acknowledgements = %+v", client.posted)
	}
	if _, err := store.GetJob(ctx, jobID(repo, 4, 303, 0, "missing", "review")); err == nil {
		t.Fatal("unknown agent created a job")
	}
}

func TestPollOnceRejectsUnauthorizedCommenter(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{
		permissions: map[string]string{"mallory": "read"},
		pulls:       []github.PullRequest{{Number: 8, Title: "Task 8", State: "open", HeadRef: "task-8", BaseRef: "main"}},
		comments: map[int64][]github.IssueComment{
			8: {{ID: 606, Body: "/gitmoot audit review", Author: "mallory"}},
		},
	}

	err := (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.posted) != 1 || !strings.Contains(client.posted[0].body, "ignored comment 606") {
		t.Fatalf("posted acknowledgements = %+v", client.posted)
	}
	if _, err := store.GetJob(ctx, jobID(repo, 8, 606, 0, "audit", "review")); err == nil {
		t.Fatal("unauthorized commenter created a job")
	}
	seen, err := store.HasCommentSeen(ctx, repo.FullName(), 606)
	if err != nil {
		t.Fatalf("HasCommentSeen returned error: %v", err)
	}
	if !seen {
		t.Fatal("unauthorized command was not marked seen after acknowledgement")
	}
}

func TestPollOnceAcknowledgesMissingCapabilityWithoutJob(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "builder",
		Role:           "builder",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"implement"},
		AutonomyPolicy: "workspace-write",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{Number: 5, Title: "Task 5", State: "open", HeadRef: "task-5", BaseRef: "main"}},
		comments: map[int64][]github.IssueComment{
			5: {{ID: 404, Body: "/gitmoot builder review", Author: "dana"}},
		},
	}

	err := (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.posted) != 1 || !strings.Contains(client.posted[0].body, "does not advertise `review` capability") {
		t.Fatalf("posted acknowledgements = %+v", client.posted)
	}
}

func TestPollOnceReportsStatusCommand(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "task-010",
		RepoFullName: repo.FullName(),
		GoalID:       "goal-1",
		Title:        "Task 10",
		State:        string(workflow.TaskReviewing),
		Branch:       "task-10",
	}); err != nil {
		t.Fatalf("UpsertTask returned error: %v", err)
	}
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-10",
		PullRequest: 10,
		TaskID:      "task-010",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := store.CreateJob(ctx, db.Job{ID: "job-1", Agent: "audit", Type: "review", State: string(workflow.JobQueued), Payload: string(payload)}); err != nil {
		t.Fatalf("CreateJob returned error: %v", err)
	}
	if err := store.UpsertMergeGate(ctx, db.MergeGate{RepoFullName: repo.FullName(), PullRequest: 10, State: "pending", Reason: "ci pending"}); err != nil {
		t.Fatalf("UpsertMergeGate returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{Number: 10, Title: "Task 10", State: "open", HeadRef: "task-10", BaseRef: "main", HeadSHA: "abc123"}},
		comments: map[int64][]github.IssueComment{
			10: {{ID: 909, Body: "/gitmoot status", Author: "dana"}},
		},
	}

	err = (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.posted) != 1 {
		t.Fatalf("posted acknowledgements = %+v, want 1", client.posted)
	}
	body := client.posted[0].body
	for _, want := range []string{"Gitmoot status for PR #10", "pr: `task-010` `reviewing`", "queued=1", "merge_gate: `pending` ci pending"} {
		if !strings.Contains(body, want) {
			t.Fatalf("status body missing %q:\n%s", want, body)
		}
	}
}

func TestPollOnceReportsHelpCommand(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"review", "ask"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{
			Number:  10,
			Title:   "Task 10",
			State:   "open",
			URL:     "https://github.com/gitmoot/gitmoot/pull/10",
			HeadRef: "task-10",
			BaseRef: "main",
			HeadSHA: "abc123",
		}},
		comments: map[int64][]github.IssueComment{
			10: {{ID: 709, Body: "/gitmoot help", Author: "alice"}},
		},
	}

	if err := (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.posted) != 1 {
		t.Fatalf("posted = %+v, want one help comment", client.posted)
	}
	for _, want := range []string{"Gitmoot help for `gitmoot/gitmoot` PR #10", "`audit`: review,ask", "/gitmoot <reviewer> <review|ask>"} {
		if !strings.Contains(client.posted[0].body, want) {
			t.Fatalf("help output missing %q:\n%s", want, client.posted[0].body)
		}
	}
}

func TestPollOnceRetriesJobFromComment(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-10",
		PullRequest: 10,
		TaskID:      "task-010",
		RawOutputs:  []string{"raw"},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{ID: "job-retry", Agent: "audit", Type: "review", State: string(workflow.JobFailed), Payload: string(payload)}, db.JobEvent{
		Kind:    string(workflow.JobFailed),
		Message: "failed",
	}); err != nil {
		t.Fatalf("CreateJobWithEvent returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{Number: 10, Title: "Task 10", State: "open", HeadRef: "task-10", BaseRef: "main", HeadSHA: "abc123"}},
		comments: map[int64][]github.IssueComment{
			10: {{ID: 920, Body: "/gitmoot retry job-retry", Author: "dana"}},
		},
	}

	err = (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	job, err := store.GetJob(ctx, "job-retry")
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if job.State != string(workflow.JobQueued) || !strings.Contains(job.Payload, `"raw_outputs":["raw"]`) {
		t.Fatalf("job after retry = %+v", job)
	}
	if len(client.posted) != 1 || !strings.Contains(client.posted[0].body, "queued retry for job `job-retry`") {
		t.Fatalf("posted acknowledgements = %+v", client.posted)
	}
}

func TestPollOnceCancelsJobFromComment(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-10",
		PullRequest: 10,
		TaskID:      "task-010",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{ID: "job-cancel", Agent: "audit", Type: "review", State: string(workflow.JobRunning), Payload: string(payload)}, db.JobEvent{
		Kind:    string(workflow.JobRunning),
		Message: "running",
	}); err != nil {
		t.Fatalf("CreateJobWithEvent returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{Number: 10, Title: "Task 10", State: "open", HeadRef: "task-10", BaseRef: "main", HeadSHA: "abc123"}},
		comments: map[int64][]github.IssueComment{
			10: {{ID: 921, Body: "/gitmoot cancel job-cancel", Author: "dana"}},
		},
	}

	err = (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	job, err := store.GetJob(ctx, "job-cancel")
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if job.State != string(workflow.JobCancelled) {
		t.Fatalf("job state = %q, want cancelled", job.State)
	}
	if len(client.posted) != 1 || !strings.Contains(client.posted[0].body, "cancelled job `job-cancel`") {
		t.Fatalf("posted acknowledgements = %+v", client.posted)
	}
}

func TestPollRecoveryCommandsOnceOnlyHandlesJobRecovery(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-10",
		PullRequest: 10,
		TaskID:      "task-010",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{ID: "job-cancel", Agent: "audit", Type: "review", State: string(workflow.JobRunning), Payload: string(payload)}, db.JobEvent{
		Kind:    string(workflow.JobRunning),
		Message: "running",
	}); err != nil {
		t.Fatalf("CreateJobWithEvent returned error: %v", err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{Number: 10, Title: "Task 10", State: "open", HeadRef: "task-10", BaseRef: "main", HeadSHA: "abc123"}},
		comments: map[int64][]github.IssueComment{
			10: {
				{ID: 921, Body: "/gitmoot cancel job-cancel", Author: "dana"},
				{ID: 922, Body: "/gitmoot audit review later", Author: "dana"},
			},
		},
	}

	err = (Daemon{Repo: repo, Store: store, GitHub: client}).PollRecoveryCommandsOnce(ctx)

	if err != nil {
		t.Fatalf("PollRecoveryCommandsOnce returned error: %v", err)
	}
	job, err := store.GetJob(ctx, "job-cancel")
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if job.State != string(workflow.JobCancelled) {
		t.Fatalf("job state = %q, want cancelled", job.State)
	}
	if len(client.posted) != 1 || !strings.Contains(client.posted[0].body, "cancelled job `job-cancel`") {
		t.Fatalf("posted acknowledgements = %+v", client.posted)
	}
	jobs, err := store.ListJobs(ctx)
	if err != nil {
		t.Fatalf("ListJobs returned error: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("jobs = %+v, want only recovery target", jobs)
	}
}

func TestPollOnceDoesNotRetryRunningJobCancelledInSameComment(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-10",
		PullRequest: 10,
		TaskID:      "task-010",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{ID: "job-cancel-retry", Agent: "audit", Type: "review", State: string(workflow.JobRunning), Payload: string(payload)}, db.JobEvent{
		Kind:    string(workflow.JobRunning),
		Message: "running",
	}); err != nil {
		t.Fatalf("CreateJobWithEvent returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{Number: 10, Title: "Task 10", State: "open", HeadRef: "task-10", BaseRef: "main", HeadSHA: "abc123"}},
		comments: map[int64][]github.IssueComment{
			10: {{ID: 923, Body: "/gitmoot cancel job-cancel-retry\n/gitmoot retry job-cancel-retry", Author: "dana"}},
		},
	}

	err = (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	job, err := store.GetJob(ctx, "job-cancel-retry")
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if job.State != string(workflow.JobCancelled) {
		t.Fatalf("job state = %q, want cancelled", job.State)
	}
	if len(client.posted) != 2 || !strings.Contains(client.posted[1].body, "wait for the active worker to settle") {
		t.Fatalf("posted acknowledgements = %+v", client.posted)
	}
}

func TestPollOnceRejectsJobRecoveryForDifferentPullRequest(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-11",
		PullRequest: 11,
		TaskID:      "task-011",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{ID: "job-other", Agent: "audit", Type: "review", State: string(workflow.JobFailed), Payload: string(payload)}, db.JobEvent{
		Kind:    string(workflow.JobFailed),
		Message: "failed",
	}); err != nil {
		t.Fatalf("CreateJobWithEvent returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{Number: 10, Title: "Task 10", State: "open", HeadRef: "task-10", BaseRef: "main", HeadSHA: "abc123"}},
		comments: map[int64][]github.IssueComment{
			10: {{ID: 922, Body: "/gitmoot retry job-other", Author: "dana"}},
		},
	}

	err = (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	job, err := store.GetJob(ctx, "job-other")
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if job.State != string(workflow.JobFailed) {
		t.Fatalf("job state = %q, want failed", job.State)
	}
	if len(client.posted) != 1 || !strings.Contains(client.posted[0].body, "belongs to gitmoot/gitmoot PR #11") {
		t.Fatalf("posted acknowledgements = %+v", client.posted)
	}
}

func TestPollOnceReportsStatusCommandCountsUnregisteredPRJobs(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-10",
		PullRequest: 10,
		TaskID:      "pr-10-comment-111",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := store.CreateJob(ctx, db.Job{ID: "job-1", Agent: "audit", Type: "review", State: string(workflow.JobQueued), Payload: string(payload)}); err != nil {
		t.Fatalf("CreateJob returned error: %v", err)
	}
	client := &fakeGitHub{
		pulls: []github.PullRequest{{Number: 10, Title: "Task 10", State: "open", HeadRef: "task-10", BaseRef: "main", HeadSHA: "abc123"}},
		comments: map[int64][]github.IssueComment{
			10: {{ID: 909, Body: "/gitmoot status", Author: "dana"}},
		},
	}

	err = (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.posted) != 1 {
		t.Fatalf("posted acknowledgements = %+v, want 1", client.posted)
	}
	body := client.posted[0].body
	for _, want := range []string{"pr: `pr-10-comment-909` not registered", "queued=1"} {
		if !strings.Contains(body, want) {
			t.Fatalf("status body missing %q:\n%s", want, body)
		}
	}
}

func TestPollOnceMergeCommandRunsMergeGate(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "task-010",
		RepoFullName: repo.FullName(),
		GoalID:       "goal-1",
		Title:        "Task 10",
		State:        string(workflow.TaskReadyToMerge),
		Branch:       "task-10",
	}); err != nil {
		t.Fatalf("UpsertTask returned error: %v", err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent audit returned error: %v", err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo.FullName(),
		Number:       10,
		HeadBranch:   "task-10",
		BaseBranch:   "main",
		HeadSHA:      "abc123",
		State:        "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}
	gate := &fakeWorkflowMergeGate{decision: workflow.MergeDecision{Ready: true, Merged: true, MergeCommitSHA: "merge123"}}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	client := &fakeGitHub{}
	err := (Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}).handleMergeCommand(
		ctx,
		github.PullRequest{Number: 10, Title: "Task 10", State: "open", HeadRef: "task-10", HeadRepoFullName: repo.FullName(), BaseRef: "main", HeadSHA: "abc123"},
		github.IssueComment{ID: 910, Body: "/gitmoot merge", Author: "dana"},
	)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(gate.requests) != 1 {
		t.Fatalf("merge gate requests = %+v, want 1", gate.requests)
	}
	request := gate.requests[0]
	if request.Repo != repo.FullName() || request.Branch != "task-10" || request.PullRequest != 10 || request.TaskID != "task-010" {
		t.Fatalf("merge request = %+v", request)
	}
	if request.ReviewOptional {
		t.Fatalf("merge request ReviewOptional = true, want false when repo review agents are configured")
	}
	if len(client.posted) != 1 || !strings.Contains(client.posted[0].body, "Gitmoot merged PR #10") {
		t.Fatalf("posted acknowledgements = %+v", client.posted)
	}
	task, err := store.GetTask(ctx, "task-010")
	if err != nil {
		t.Fatalf("GetTask returned error: %v", err)
	}
	if task.State != string(workflow.TaskMerged) {
		t.Fatalf("task state = %q, want merged", task.State)
	}
}

func TestPollOnceMergeCommandAcceptsAwaitingHumanMergeTask(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertTask(ctx, db.Task{ID: "task-awaiting", RepoFullName: repo.FullName(), Title: "Awaiting human merge", State: string(workflow.TaskAwaitingHumanMerge), Branch: "task-awaiting"}); err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}
	gate := &fakeWorkflowMergeGate{decision: workflow.MergeDecision{Ready: true, Merged: true, MergeCommitSHA: "merge-awaiting"}}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	client := &fakeGitHub{}
	if err := (Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}).handleMergeCommand(ctx,
		github.PullRequest{Number: 27, State: "open", HeadRef: "task-awaiting", HeadRepoFullName: repo.FullName(), BaseRef: "main", HeadSHA: "abc"},
		github.IssueComment{ID: 27, Body: "/gitmoot merge", Author: "operator"}); err != nil {
		t.Fatalf("handleMergeCommand: %v", err)
	}
	if len(gate.requests) != 1 || !gate.requests[0].HumanMergeRequested {
		t.Fatalf("merge requests = %+v; want one explicit human request", gate.requests)
	}
	task, err := store.GetTask(ctx, "task-awaiting")
	if err != nil || task.State != string(workflow.TaskMerged) {
		t.Fatalf("task = %+v, err=%v; want merged", task, err)
	}
}

func TestPollOnceMergeCommandRequiresReadyTask(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "task-010",
		RepoFullName: repo.FullName(),
		GoalID:       "goal-1",
		Title:        "Task 10",
		State:        string(workflow.TaskReviewing),
		Branch:       "task-10",
	}); err != nil {
		t.Fatalf("UpsertTask returned error: %v", err)
	}
	gate := &fakeWorkflowMergeGate{decision: workflow.MergeDecision{Ready: true, Merged: true, MergeCommitSHA: "merge123"}}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	client := &fakeGitHub{}
	err := (Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}).handleMergeCommand(
		ctx,
		github.PullRequest{Number: 10, Title: "Task 10", State: "open", HeadRef: "task-10", HeadRepoFullName: repo.FullName(), BaseRef: "main", HeadSHA: "abc123"},
		github.IssueComment{ID: 911, Body: "/gitmoot merge", Author: "dana"},
	)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(gate.requests) != 0 {
		t.Fatalf("merge gate requests = %+v, want none", gate.requests)
	}
	if len(client.posted) != 1 || !strings.Contains(client.posted[0].body, "not `ready_to_merge`") {
		t.Fatalf("posted acknowledgements = %+v", client.posted)
	}
}

func TestMergeCommandShowsAmbiguousBranchlessTasksAndRemedy(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	taskIDs := []string{"review-pr-41-first", "review-pr-41-second"}
	for _, id := range taskIDs {
		if err := store.UpsertTask(ctx, db.Task{
			ID:           id,
			RepoFullName: repo.FullName(),
			Title:        "Ambiguous branchless review",
			State:        string(workflow.TaskReadyToMerge),
		}); err != nil {
			t.Fatalf("UpsertTask(%s): %v", id, err)
		}
	}
	client := &fakeGitHub{}
	gate := &fakeWorkflowMergeGate{decision: workflow.MergeDecision{Ready: true, Merged: true}}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	err := daemon.handleMergeCommand(ctx,
		github.PullRequest{Number: 41, State: "open", HeadRef: "fix/operator-output", HeadRepoFullName: repo.FullName(), BaseRef: "main", HeadSHA: "current123"},
		github.IssueComment{ID: 42, Body: "/gitmoot merge", Author: "operator"})
	if err != nil {
		t.Fatalf("handleMergeCommand: %v", err)
	}
	if len(client.posted) != 1 {
		t.Fatalf("posted acknowledgements = %+v, want one", client.posted)
	}
	if len(gate.requests) != 0 {
		t.Fatalf("merge gate requests = %+v, want none for ambiguous task identity", gate.requests)
	}
	for _, id := range taskIDs {
		task, err := store.GetTask(ctx, id)
		if err != nil {
			t.Fatalf("GetTask(%s): %v", id, err)
		}
		if task.State != string(workflow.TaskReadyToMerge) {
			t.Fatalf("task %s state = %q, want unchanged %q", id, task.State, workflow.TaskReadyToMerge)
		}
	}
	for _, want := range []string{
		"Gitmoot cannot merge PR #41 because multiple branchless PR records match it",
		"`review-pr-41-first`, `review-pr-41-second`",
		"Gitmoot cannot pick which record owns the pull request, so merge PR #41 from GitHub",
	} {
		if !strings.Contains(client.posted[0].body, want) {
			t.Fatalf("operator-visible reply %q does not contain %q", client.posted[0].body, want)
		}
	}
}

func testGateMissReason(t *testing.T, category, cause, headSHA string) workflow.MergeReason {
	t.Helper()
	reason, err := workflow.GateMissReason(category, cause, headSHA)
	if err != nil {
		t.Fatalf("GateMissReason: %v", err)
	}
	return reason
}

func TestMergeCommandShowsMergeRuleRefusalAndRemedy(t *testing.T) {
	body, request := runMergeCommandForOutput(t, workflow.MergeDecision{
		LeaveOpen: true,
		Reason: testGateMissReason(t, "org merge rule",
			"PR implementer role `gm-integrity` has `merge_rule = \"owner\"`, which reserves the merge for owner role `owner`; `/gitmoot merge` refuses this PR whoever asks. Remedy: have that owner merge outside Gitmoot, or change the role's merge rule before retrying `/gitmoot merge`",
			"current123"),
	}, true)
	if request.ActingOrgRole != "gm-integrity" {
		t.Fatalf("merge request acting role = %q, want gm-integrity", request.ActingOrgRole)
	}

	for _, want := range []string{
		"Gitmoot did not merge PR #41.",
		"PR implementer role `gm-integrity`",
		"`/gitmoot merge` refuses this PR whoever asks",
		"Remedy: have that owner merge outside Gitmoot",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("operator-visible reply %q does not contain %q", body, want)
		}
	}
}

// TestMergeCommandLeavesUnattributedPullRequestUnattributed pins the other
// polarity of the merge_rule source: a PR with no recorded implementer role
// reaches the gate with an empty acting role, which mergeRuleRefusal allows.
func TestMergeCommandLeavesUnattributedPullRequestUnattributed(t *testing.T) {
	_, request := runMergeCommandForOutputWithImplementerRole(t, workflow.MergeDecision{Merged: true, MergeCommitSHA: "merge41"}, true, "")
	if request.ActingOrgRole != "" {
		t.Fatalf("merge request acting role = %q, want empty for an unattributed PR", request.ActingOrgRole)
	}
}

func TestMergeCommandShowsMergeQueueRulesetRefusalAndRemedy(t *testing.T) {
	body, _ := runMergeCommandForOutput(t, workflow.MergeDecision{
		LeaveOpen: true,
		Reason: testGateMissReason(t, "repository merge rule",
			"repository ruleset 22536038 requires GitHub's merge queue and refuses Gitmoot's direct merge, including `--admin`. Remedy: enqueue PR #41 through GitHub's merge queue",
			"current123"),
	}, true)

	for _, want := range []string{
		"repository ruleset 22536038",
		"refuses Gitmoot's direct merge, including `--admin`",
		"Remedy: enqueue PR #41 through GitHub's merge queue",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("operator-visible reply %q does not contain %q", body, want)
		}
	}
}

func TestMergeCommandShowsMissingCurrentHeadApprovalAndRemedy(t *testing.T) {
	body, _ := runMergeCommandForOutput(t, workflow.MergeDecision{
		LeaveOpen: true,
		Reason: testGateMissReason(t, "review gate",
			"no approval is bound to the current head. Remedy: dispatch one independent review",
			"current123"),
	}, true)

	for _, want := range []string{
		"no approval is bound to the current head",
		"Remedy: dispatch one independent review for head current123",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("operator-visible reply %q does not contain %q", body, want)
		}
	}
	if got := strings.Count(body, "current123"); got != 1 {
		t.Fatalf("operator-visible reply repeats current head %d times: %q", got, body)
	}
}

func TestMergeCommandShowsAncestorApprovalAndRemedy(t *testing.T) {
	body, _ := runMergeCommandForOutput(t, workflow.MergeDecision{
		LeaveOpen: true,
		Reason: testGateMissReason(t, "review gate",
			"approval from reviewer is bound to ancestor head ancestor123, not the current head. Remedy: dispatch one independent review",
			"current123"),
	}, true)

	for _, want := range []string{
		"approval from reviewer is bound to ancestor head ancestor123",
		"not the current head",
		"Remedy: dispatch one independent review for head current123",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("operator-visible reply %q does not contain %q", body, want)
		}
	}
	if got := strings.Count(body, "current123"); got != 1 {
		t.Fatalf("operator-visible reply repeats current head %d times: %q", got, body)
	}
}

func TestMergeCommandExplainsAbsentMarkerWhenAutoMergeDisabled(t *testing.T) {
	body, _ := runMergeCommandForOutput(t, workflow.MergeDecision{
		LeaveOpen: true,
		Reason: testGateMissReason(t, "review gate",
			"required reviewer approval is missing",
			"current123"),
	}, false)

	for _, want := range []string{
		"`merge_gate.auto_merge = false`",
		"no prior `gitmoot/merge-gate` marker was expected",
		"Its absence does not mean the gate passed",
		"this explicit `/gitmoot merge` request ran the gate now",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("operator-visible reply %q does not contain %q", body, want)
		}
	}
}

func TestMergeCommandShowsTerminalBlockedTaskState(t *testing.T) {
	body, _ := runMergeCommandForOutput(t, workflow.MergeDecision{
		Reason: workflow.PlainReason("review at evaluated head has a blocking result"),
	}, true)

	for _, want := range []string{
		"Gitmoot did not merge PR #41; the PR is now `blocked`.",
		"Cause: review at evaluated head has a blocking result.",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("operator-visible reply %q does not contain %q", body, want)
		}
	}
}

func runMergeCommandForOutput(t *testing.T, decision workflow.MergeDecision, autoMerge bool) (string, workflow.MergeRequest) {
	t.Helper()
	return runMergeCommandForOutputWithImplementerRole(t, decision, autoMerge, "gm-integrity")
}

// runMergeCommandForOutputWithImplementerRole drives `/gitmoot merge` on PR #41.
// A non-empty role seeds the PR's session implement job the way
// `gitmoot job record --acting-role` does: externally driven, carrying
// acting_org_role and the PR number, with a task id unrelated to the merge task.
func runMergeCommandForOutputWithImplementerRole(t *testing.T, decision workflow.MergeDecision, autoMerge bool, role string) (string, workflow.MergeRequest) {
	t.Helper()
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	const branch = "fix/operator-output"
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "review-pr-41-output",
		RepoFullName: repo.FullName(),
		Title:        "Operator output",
		State:        string(workflow.TaskReadyToMerge),
		Branch:       "",
	}); err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}
	if role != "" {
		payload, err := json.Marshal(workflow.JobPayload{
			Repo:          repo.FullName(),
			Branch:        branch,
			PullRequest:   41,
			TaskID:        "seat-free-form",
			ActingOrgRole: role,
		})
		if err != nil {
			t.Fatalf("marshal implement payload: %v", err)
		}
		if err := store.CreateExternallyDrivenJobWithEvent(ctx, db.Job{
			ID: "session-implement-41", Agent: "builder", Type: "implement", State: "succeeded", Payload: string(payload),
		}, db.JobEvent{Kind: "succeeded", Message: "recorded"}); err != nil {
			t.Fatalf("CreateExternallyDrivenJobWithEvent: %v", err)
		}
	}
	gate := &fakeWorkflowMergeGate{decision: decision}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	client := &fakeGitHub{}
	daemon := Daemon{
		Repo:             repo,
		Store:            store,
		GitHub:           client,
		Workflow:         &engine,
		AutoMergeEnabled: func(string) bool { return autoMerge },
	}
	if err := daemon.handleMergeCommand(ctx,
		github.PullRequest{Number: 41, State: "open", HeadRef: branch, HeadRepoFullName: repo.FullName(), BaseRef: "main", HeadSHA: "current123"},
		github.IssueComment{ID: 41, Body: "/gitmoot merge", Author: "operator"}); err != nil {
		t.Fatalf("handleMergeCommand: %v", err)
	}
	if len(client.posted) != 1 {
		t.Fatalf("posted acknowledgements = %+v, want one", client.posted)
	}
	if len(gate.requests) != 1 {
		t.Fatalf("merge requests = %+v, want one", gate.requests)
	}
	if gate.requests[0].TaskID != "review-pr-41-output" {
		t.Fatalf("merge request task = %q, want branchless review task", gate.requests[0].TaskID)
	}
	return client.posted[0].body, gate.requests[0]
}

func TestPollOnceRetriesUnseenCommentAfterAckFailure(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{
		postErrs: []error{errors.New("temporary ack failure")},
		pulls:    []github.PullRequest{{Number: 9, Title: "Task 9", State: "open", HeadRef: "task-9", BaseRef: "main"}},
		comments: map[int64][]github.IssueComment{
			9: {{ID: 707, Body: "/gitmoot audit review", Author: "frank"}},
		},
	}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client}

	if err := daemon.PollOnce(ctx); err == nil {
		t.Fatal("first PollOnce succeeded despite acknowledgement failure")
	}
	seen, err := store.HasCommentSeen(ctx, repo.FullName(), 707)
	if err != nil {
		t.Fatalf("HasCommentSeen returned error: %v", err)
	}
	if seen {
		t.Fatal("comment was marked seen before acknowledgement succeeded")
	}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce returned error: %v", err)
	}
	if len(client.posted) != 2 {
		t.Fatalf("posted acknowledgements = %+v, want 2 attempts", client.posted)
	}
	events, err := store.ListJobEvents(ctx, jobID(repo, 9, 707, 0, "audit", "review"))
	if err != nil {
		t.Fatalf("ListJobEvents returned error: %v", err)
	}
	// The property is NO DUPLICATION from the acknowledgement retry, not a raw
	// count: an advisory added elsewhere (#2186's review_pool_unresolved) must
	// not make this read as a re-enqueue.
	counts := map[string]int{}
	for _, event := range events {
		counts[event.Kind]++
	}
	if counts[string(workflow.JobQueued)] != 1 || counts["routed"] != 1 {
		t.Fatalf("events = %+v, want exactly one queued and one routed after the retry", events)
	}
}

func TestPollOnceWithoutWatchIssuesIgnoresIssues(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "researcher",
		Role:           "researcher",
		Runtime:        "claude",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"ask"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{
		issues: []github.Issue{{Number: 42, Title: "Question", State: "open"}},
		comments: map[int64][]github.IssueComment{
			42: {{ID: 900, Body: "/gitmoot researcher ask what is best", Author: "alice"}},
		},
	}

	// WatchIssues defaults to false: the issue loop must not run at all.
	err := (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx)

	if err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if client.listIssuesCalls != 0 {
		t.Fatalf("ListIssues calls = %d, want 0 when --watch-issues is off", client.listIssuesCalls)
	}
	if len(client.posted) != 0 {
		t.Fatalf("posted = %+v, want none when --watch-issues is off", client.posted)
	}
	if _, err := store.GetJob(ctx, issueJobID(repo, 42, 900, 0, "researcher", "ask")); err == nil {
		t.Fatal("issue ask created a job while --watch-issues was off")
	}
}

func TestPollIssuesOnceRoutesAskAndDedupes(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "researcher",
		Role:           "researcher",
		Runtime:        "claude",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"ask"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{
		issues: []github.Issue{
			{Number: 42, Title: "Question", State: "open"},
			// A PR slipped into the listing (defense in depth): it must be skipped.
			{Number: 43, Title: "A PR", State: "open", IsPullRequest: true},
		},
		comments: map[int64][]github.IssueComment{
			42: {{ID: 900, Body: "/gitmoot researcher ask what is the best approach", Author: "alice"}},
			43: {{ID: 901, Body: "/gitmoot researcher ask should never run", Author: "alice"}},
		},
	}

	d := Daemon{Repo: repo, Store: store, GitHub: client, WatchIssues: true}
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}

	if client.listIssuesCalls != 1 {
		t.Fatalf("ListIssues calls = %d, want 1", client.listIssuesCalls)
	}
	if len(client.posted) != 1 || client.posted[0].issueNumber != 42 {
		t.Fatalf("posted acknowledgements = %+v, want 1 on issue 42", client.posted)
	}
	if !strings.Contains(client.posted[0].body, "queued `ask` run") || !strings.Contains(client.posted[0].body, "`researcher`") {
		t.Fatalf("ack body = %q", client.posted[0].body)
	}

	wantID := issueJobID(repo, 42, 900, 0, "researcher", "ask")
	job, err := store.GetJob(ctx, wantID)
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if !strings.HasPrefix(job.ID, "issue-comment-") {
		t.Fatalf("issue job id = %q, want issue-comment- prefix", job.ID)
	}
	if job.Agent != "researcher" || job.Type != "ask" || job.State != string(workflow.JobQueued) {
		t.Fatalf("job = %+v", job)
	}
	var payload workflow.JobPayload
	if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.Repo != repo.FullName() || payload.Branch != "" || payload.HeadSHA != "" {
		t.Fatalf("ask payload should carry empty branch/headSHA: %+v", payload)
	}
	if payload.PullRequest != 42 || payload.Sender != "alice" || payload.Instructions != "what is the best approach" {
		t.Fatalf("payload = %+v", payload)
	}
	if _, err := store.GetJob(ctx, issueJobID(repo, 43, 901, 0, "researcher", "ask")); err == nil {
		t.Fatal("ask on a PR row was routed; PRs must be skipped")
	}
	events, err := store.ListJobEvents(ctx, wantID)
	if err != nil {
		t.Fatalf("ListJobEvents returned error: %v", err)
	}
	if len(events) != 2 || events[1].Kind != "routed" || !strings.Contains(events[1].Message, "issue #42") {
		t.Fatalf("events = %+v", events)
	}

	// Second poll: the comment is already seen, so no duplicate job/ack.
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce returned error: %v", err)
	}
	if len(client.posted) != 1 {
		t.Fatalf("posted acknowledgements after re-poll = %+v, want 1 (deduped)", client.posted)
	}
}

// TestPollIssuesOnceCollapsesToSingleRepoWideCommentCall is the #566 regression
// guard: PollIssuesOnce must make ONE repo-wide ListRepoIssueComments call per
// tick (not N per-issue ListIssueComments calls), group the flat result back by
// issue number, route each open non-PR issue's comments through the unchanged
// handleIssueComment path, advance a persisted since cursor, and dedup an
// already-seen/edited comment on the next tick.
func TestPollIssuesOnceCollapsesToSingleRepoWideCommentCall(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "researcher",
		Role:           "researcher",
		Runtime:        "claude",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"ask"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}

	now := time.Date(2026, 6, 27, 12, 0, 0, 0, time.UTC)
	client := &fakeGitHub{
		issues: []github.Issue{
			{Number: 42, Title: "Question A", State: "open"},
			{Number: 7, Title: "Question B", State: "open"},
			// A PR in the issue listing: its comments must be skipped here (owned by
			// the PR loop), even though the repo-wide endpoint returns them.
			{Number: 43, Title: "A PR", State: "open", IsPullRequest: true},
		},
		repoComments: []github.IssueComment{
			{ID: 900, IssueNumber: 42, Body: "/gitmoot researcher ask question one", Author: "alice", UpdatedAt: "2026-06-27T12:00:30Z"},
			{ID: 901, IssueNumber: 7, Body: "/gitmoot researcher ask question two", Author: "alice", UpdatedAt: "2026-06-27T12:00:45Z"},
			// PR comment (issue 43) and a comment on an unknown/closed issue (99):
			// both must be skipped by the grouping.
			{ID: 902, IssueNumber: 43, Body: "/gitmoot researcher ask on a PR", Author: "alice", UpdatedAt: "2026-06-27T12:00:20Z"},
			{ID: 903, IssueNumber: 99, Body: "/gitmoot researcher ask on unknown", Author: "alice", UpdatedAt: "2026-06-27T12:00:20Z"},
		},
	}
	d := Daemon{Repo: repo, Store: store, GitHub: client, WatchIssues: true, Now: func() time.Time { return now }}

	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}

	// ONE repo-wide comment call, ZERO per-issue comment calls (no open PRs, so the
	// PR command feed makes none either).
	if client.listRepoCommentsCalls != 1 {
		t.Fatalf("ListRepoIssueComments calls = %d, want 1 per tick", client.listRepoCommentsCalls)
	}
	if client.listIssueCommentsCalls != 0 {
		t.Fatalf("per-issue ListIssueComments calls = %d, want 0 (collapsed into the repo-wide call)", client.listIssueCommentsCalls)
	}
	// since seeded from now minus the skew overlap on the first poll.
	if len(client.repoCommentsSince) != 1 || !client.repoCommentsSince[0].Equal(now.Add(-issueCommentPollOverlap)) {
		t.Fatalf("first since = %v, want %v", client.repoCommentsSince, now.Add(-issueCommentPollOverlap))
	}

	// Grouping/routing: jobs for issue 42 and issue 7; none for the PR or unknown.
	if _, err := store.GetJob(ctx, issueJobID(repo, 42, 900, 0, "researcher", "ask")); err != nil {
		t.Fatalf("issue 42 comment was not routed: %v", err)
	}
	if _, err := store.GetJob(ctx, issueJobID(repo, 7, 901, 0, "researcher", "ask")); err != nil {
		t.Fatalf("issue 7 comment was not routed: %v", err)
	}
	if _, err := store.GetJob(ctx, issueJobID(repo, 43, 902, 0, "researcher", "ask")); err == nil {
		t.Fatal("PR comment was routed by the issue watcher; must be skipped")
	}
	if _, err := store.GetJob(ctx, issueJobID(repo, 99, 903, 0, "researcher", "ask")); err == nil {
		t.Fatal("comment on an unknown issue was routed; must be skipped")
	}
	if len(client.posted) != 2 {
		t.Fatalf("acks = %d, want 2 (issues 42 and 7)", len(client.posted))
	}

	// Cursor advanced to the newest comment updated_at seen (12:00:45).
	cursor, ok, err := store.GetIssueCommentPollCursor(ctx, repo.FullName())
	if err != nil || !ok {
		t.Fatalf("GetIssueCommentPollCursor ok=%v err=%v", ok, err)
	}
	wantCursor := time.Date(2026, 6, 27, 12, 0, 45, 0, time.UTC)
	if !cursor.Equal(wantCursor) {
		t.Fatalf("cursor = %v, want %v", cursor, wantCursor)
	}

	// Second poll: an EDITED replay of comment 900 (newer updated_at, so it passes
	// the since filter) plus a genuinely new comment 904. The edit is already seen
	// and must be deduped; only 904 routes.
	client.repoComments = []github.IssueComment{
		{ID: 900, IssueNumber: 42, Body: "/gitmoot researcher ask question one edited", Author: "alice", UpdatedAt: "2026-06-27T12:01:00Z"},
		{ID: 904, IssueNumber: 7, Body: "/gitmoot researcher ask question three", Author: "alice", UpdatedAt: "2026-06-27T12:01:10Z"},
	}
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce returned error: %v", err)
	}
	if client.listRepoCommentsCalls != 2 {
		t.Fatalf("ListRepoIssueComments calls = %d after 2 ticks, want 2", client.listRepoCommentsCalls)
	}
	// Second since = advanced cursor (12:00:45) minus overlap.
	if !client.repoCommentsSince[1].Equal(wantCursor.Add(-issueCommentPollOverlap)) {
		t.Fatalf("second since = %v, want %v", client.repoCommentsSince[1], wantCursor.Add(-issueCommentPollOverlap))
	}
	// Edited already-seen comment 900 produced no second ack; only 904 did.
	if len(client.posted) != 3 {
		t.Fatalf("acks after 2nd poll = %d, want 3 (edited 900 deduped, only 904 new)", len(client.posted))
	}
	if _, err := store.GetJob(ctx, issueJobID(repo, 7, 904, 0, "researcher", "ask")); err != nil {
		t.Fatalf("new comment 904 was not routed: %v", err)
	}
	cursor2, _, err := store.GetIssueCommentPollCursor(ctx, repo.FullName())
	if err != nil {
		t.Fatalf("GetIssueCommentPollCursor: %v", err)
	}
	if !cursor2.Equal(time.Date(2026, 6, 27, 12, 1, 10, 0, time.UTC)) {
		t.Fatalf("cursor after 2nd poll = %v, want 12:01:10", cursor2)
	}
}

// TestPollOnceReadsOnlyPullRequestThreadsWithNewComments covers #2791: one
// repo-wide since-bounded feed call per poll selects the PR threads with new
// comments, and only those are read (whole, through the per-PR endpoint); an
// open PR with no new comment costs no per-PR call. The feed keeps its own
// cursor, a comment whose handling failed keeps the cursor in place, and the
// cursor never passes the open-PR listing time.
func TestPollOnceReadsOnlyPullRequestThreadsWithNewComments(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	// Fork heads: only comment routing runs for them, which is what is under test.
	pulls := []github.PullRequest{}
	for _, number := range []int64{1, 2, 3} {
		pulls = append(pulls, github.PullRequest{Number: number, State: "open", HeadRef: fmt.Sprintf("b-%d", number),
			HeadRepoFullName: "fork/gitmoot", BaseRef: "main", HeadSHA: fmt.Sprintf("h-%d", number)})
	}
	client := &fakeGitHub{
		pulls:       pulls,
		permissions: map[string]string{"outsider": "read"},
		comments: map[int64][]github.IssueComment{
			2: {{ID: 501, Body: "/gitmoot status", Author: "outsider", UpdatedAt: "2026-11-29T19:58:00Z"}},
			// A comment on an issue that is not an open PR selects nothing.
			9: {{ID: 502, Body: "/gitmoot status", Author: "outsider", UpdatedAt: "2026-11-29T19:59:00Z"}},
		},
	}
	d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now }}
	// Steady state: each open PR's thread was read in full on an earlier poll.
	for _, number := range []int64{1, 2, 3} {
		if err := store.SetCommentThread(ctx, repo.FullName(), number, false); err != nil {
			t.Fatal(err)
		}
	}

	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if client.listRepoCommentsCalls != 1 || client.listIssueCommentsCalls != 1 {
		t.Fatalf("feed calls = %d, per-PR calls = %d; want 1 and 1 (only #2 has a new comment)",
			client.listRepoCommentsCalls, client.listIssueCommentsCalls)
	}
	if want := now.Add(-pullRequestCommentSeedWindow - issueCommentPollOverlap); !client.repoCommentsSince[0].Equal(want) {
		t.Fatalf("first since = %v, want the seed window %v", client.repoCommentsSince[0], want)
	}
	if len(client.posted) != 1 || client.posted[0].issueNumber != 2 {
		t.Fatalf("posted = %+v, want one refusal ack on open PR #2 only", client.posted)
	}
	cursor, ok, err := store.GetPullRequestCommentPollCursor(ctx, repo.FullName())
	if err != nil || !ok || !cursor.Equal(time.Date(2026, 11, 29, 19, 59, 0, 0, time.UTC)) {
		t.Fatalf("PR cursor = %v ok=%v err=%v, want 19:59:00", cursor, ok, err)
	}
	if _, ok, err := store.GetIssueCommentPollCursor(ctx, repo.FullName()); err != nil || ok {
		t.Fatalf("issue cursor ok=%v err=%v; the PR feed must not move the issue watcher's cursor", ok, err)
	}

	// Nothing new on any open PR: the feed call is the only one.
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("quiet PollOnce: %v", err)
	}
	if client.listIssueCommentsCalls != 1 {
		t.Fatalf("per-PR calls after a quiet poll = %d, want still 1", client.listIssueCommentsCalls)
	}

	// A new comment whose ack fails: the poll errors and the cursor stays put.
	client.comments[3] = []github.IssueComment{{ID: 503, Body: "/gitmoot status", Author: "outsider", UpdatedAt: "2026-11-29T20:01:00Z"}}
	client.postErrs = []error{errors.New("rate limited")}
	if err := d.PollOnce(ctx); err == nil {
		t.Fatal("PollOnce with a failing ack returned nil, want the error")
	}
	if after, _, _ := store.GetPullRequestCommentPollCursor(ctx, repo.FullName()); !after.Equal(cursor) {
		t.Fatalf("PR cursor after a failed comment = %v, want %v kept", after, cursor)
	}
	// The next poll retries it.
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("retry PollOnce: %v", err)
	}
	acksOn3 := 0
	for _, posted := range client.posted {
		if posted.issueNumber == 3 {
			acksOn3++
		}
	}
	if acksOn3 != 2 {
		t.Fatalf("acks on #3 = %d, want 2 (the failed one, then the retry)", acksOn3)
	}
	// Comment 503 (20:01) is newer than the listing (20:00): the saved cursor is
	// capped at the listing time so a PR opened after the listing is still read.
	if after, _, _ := store.GetPullRequestCommentPollCursor(ctx, repo.FullName()); !after.Equal(now) {
		t.Fatalf("PR cursor after the retry = %v, want the listing time %v", after, now)
	}

	// No open PR: no comment call at all, and the cursor moves to the listing
	// time so a later PR does not start from a stale window.
	client.pulls = nil
	now = now.Add(time.Hour)
	calls := client.listRepoCommentsCalls
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("idle PollOnce: %v", err)
	}
	if client.listRepoCommentsCalls != calls {
		t.Fatalf("idle poll made %d repo-wide comment calls, want 0", client.listRepoCommentsCalls-calls)
	}
	if after, _, _ := store.GetPullRequestCommentPollCursor(ctx, repo.FullName()); !after.Equal(now) {
		t.Fatalf("PR cursor after an idle poll = %v, want the listing time %v", after, now)
	}
}

// TestPullRequestCommentFeedReviewEdges covers the #2792 review findings: a
// feed failure does not stop open-PR lifecycle work; a failed first poll retries
// from the persisted seed, not one recomputed later; a full (possibly truncated)
// feed page reads every open PR and moves the cursor to the listing time; and an
// unchanged cursor is not rewritten.
func TestPullRequestCommentFeedReviewEdges(t *testing.T) {
	ctx := context.Background()
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	pull := func(number int64) github.PullRequest {
		return github.PullRequest{Number: number, State: "open", HeadRef: fmt.Sprintf("b-%d", number),
			HeadRepoFullName: "fork/gitmoot", BaseRef: "main", HeadSHA: fmt.Sprintf("h-%d", number)}
	}

	t.Run("feed error keeps lifecycle", func(t *testing.T) {
		store := testStore(t)
		now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
		client := &fakeGitHub{pulls: []github.PullRequest{pull(4)}, repoCommentsErr: errors.New("secondary rate limit")}
		var reconciled []github.PullRequest
		d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now },
			ReconcileOpenPullRequests: func(_ context.Context, pulls []github.PullRequest) error {
				reconciled = pulls
				return nil
			}}
		if err := d.PollOnce(ctx); err == nil {
			t.Fatal("PollOnce hid the feed error")
		}
		if len(reconciled) != 1 || reconciled[0].Number != 4 {
			t.Fatalf("open-PR reconcile got %+v; a feed error must not skip it", reconciled)
		}
	})

	t.Run("failed first poll retries from the saved seed", func(t *testing.T) {
		store := testStore(t)
		now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
		client := &fakeGitHub{
			pulls:       []github.PullRequest{pull(4)},
			permissions: map[string]string{"outsider": "read"},
			// Just inside the first poll's 24h seed window.
			comments: map[int64][]github.IssueComment{4: {{ID: 41, Body: "/gitmoot status", Author: "outsider", UpdatedAt: "2026-11-28T20:00:30Z"}}},
			postErrs: []error{errors.New("rate limited")},
		}
		d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now }}
		if err := d.PollOnce(ctx); err == nil {
			t.Fatal("PollOnce with a failing ack returned nil")
		}
		now = now.Add(time.Hour)
		if err := d.PollOnce(ctx); err != nil {
			t.Fatalf("retry PollOnce: %v", err)
		}
		seed := time.Date(2026, 11, 28, 20, 0, 0, 0, time.UTC)
		if !client.repoCommentsSince[1].Equal(seed.Add(-issueCommentPollOverlap)) {
			t.Fatalf("retry since = %v, want the saved seed %v", client.repoCommentsSince[1], seed.Add(-issueCommentPollOverlap))
		}
		if len(client.posted) != 2 {
			t.Fatalf("acks = %d, want 2 (failed, then retried)", len(client.posted))
		}
	})

	t.Run("full page reads every open PR", func(t *testing.T) {
		store := testStore(t)
		now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
		if err := store.UpsertPullRequestCommentPollCursor(ctx, repo.FullName(), now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		// A full page of chatter on another issue, all in one second: page one need
		// not show PR #6's command, and its timestamps cannot be relied on to move a
		// cursor past the overlap.
		busy := make([]github.IssueComment, 0, github.CommentPageSize)
		for id := int64(1); id <= github.CommentPageSize; id++ {
			busy = append(busy, github.IssueComment{ID: id, Body: "chatter", Author: "bot", UpdatedAt: "2026-11-29T19:30:00Z"})
		}
		client := &fakeGitHub{
			pulls:        []github.PullRequest{pull(4), pull(6)},
			permissions:  map[string]string{"outsider": "read"},
			repoComments: busy,
			comments: map[int64][]github.IssueComment{
				6: {{ID: 700, Body: "/gitmoot status", Author: "outsider", UpdatedAt: "2026-11-29T19:30:00Z"}},
			},
		}
		d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now }}
		for _, number := range []int64{4, 6} {
			if err := store.SetCommentThread(ctx, repo.FullName(), number, false); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.PollOnce(ctx); err != nil {
			t.Fatalf("PollOnce: %v", err)
		}
		if client.listIssueCommentsCalls != 2 {
			t.Fatalf("per-PR calls = %d, want 2 (every open PR on a full page)", client.listIssueCommentsCalls)
		}
		if len(client.posted) != 1 || client.posted[0].issueNumber != 6 {
			t.Fatalf("posted = %+v, want the ack on #6", client.posted)
		}
		if after, _, _ := store.GetPullRequestCommentPollCursor(ctx, repo.FullName()); !after.Equal(now) {
			t.Fatalf("PR cursor after a full page = %v, want the listing time %v", after, now)
		}
	})

	t.Run("unchanged cursor is not rewritten", func(t *testing.T) {
		store := testStore(t)
		cursor := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
		if err := store.UpsertPullRequestCommentPollCursor(ctx, repo.FullName(), cursor); err != nil {
			t.Fatal(err)
		}
		d := Daemon{Repo: repo, Store: store, GitHub: &fakeGitHub{repoComments: []github.IssueComment{}}}
		if feed, err := d.pullRequestCommentFeed(ctx, true, cursor.Add(time.Hour)); err != nil || feed.save || !feed.next.Equal(cursor) {
			t.Fatalf("next=%v save=%v err=%v, want the stored cursor and no write", feed.next, feed.save, err)
		}
	})

	t.Run("failed prune holds the cursor", func(t *testing.T) {
		store := testStore(t)
		now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
		cursor := now.Add(-time.Hour)
		if err := store.UpsertPullRequestCommentPollCursor(ctx, repo.FullName(), cursor); err != nil {
			t.Fatal(err)
		}
		// #5 closed after its thread was read; dropping its record fails (a busy
		// database, here a trigger).
		if err := store.SetCommentThread(ctx, repo.FullName(), 5, false); err != nil {
			t.Fatal(err)
		}
		if err := store.ExecForTest(ctx, `CREATE TRIGGER fail_forget BEFORE DELETE ON pr_comment_threads BEGIN SELECT RAISE(ABORT, 'database is locked'); END`); err != nil {
			t.Fatal(err)
		}
		d := Daemon{Repo: repo, Store: store, GitHub: &fakeGitHub{}, Now: func() time.Time { return now }}
		if err := d.PollOnce(ctx); err == nil {
			t.Fatal("PollOnce hid the failed prune")
		}
		// Kept, the stale record would skip #5's full read on reopen, so the feed
		// must still cover comments made while it was closed.
		if after, _, _ := store.GetPullRequestCommentPollCursor(ctx, repo.FullName()); !after.Equal(cursor) {
			t.Fatalf("PR cursor after a failed prune = %v, want %v kept", after, cursor)
		}
	})
}

// TestPollOnceRereadsLongCommentThreadsEveryPoll covers the #2792 round-3 and
// round-5 findings. A thread of at least one full page is read across offset
// pages, and a deletion between them can shift an unread command onto a page
// already read. Such a thread is re-read on every poll, as every thread was
// before the feed, so the next read sees the shifted command even though the
// feed shows nothing. Closing a PR drops its record, and reopening it reads the
// whole thread.
func TestPollOnceRereadsLongCommentThreadsEveryPoll(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	pull := github.PullRequest{Number: 8, State: "open", HeadRef: "b-8", HeadRepoFullName: "fork/gitmoot", BaseRef: "main", HeadSHA: "h-8"}
	long := make([]github.IssueComment, 0, github.CommentPageSize)
	for id := int64(1); id <= github.CommentPageSize; id++ {
		long = append(long, github.IssueComment{ID: id, Body: "chatter", Author: "bot", UpdatedAt: "2026-11-29T19:50:00Z"})
	}
	client := &fakeGitHub{
		pulls:       []github.PullRequest{pull},
		permissions: map[string]string{"outsider": "read"},
		comments:    map[int64][]github.IssueComment{8: long},
	}
	d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now }}
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if marked, err := store.ListCommentThreads(ctx, repo.FullName()); err != nil || !marked[8] {
		t.Fatalf("long threads = %v err=%v, want #8 recorded after a full-page read", marked, err)
	}

	// The command the first read missed (a deletion shifted it): older than the
	// cursor, so the feed no longer shows it.
	client.comments[8] = append(append([]github.IssueComment(nil), long[1:]...),
		github.IssueComment{ID: 900, Body: "/gitmoot status", Author: "outsider", UpdatedAt: "2026-11-29T19:50:00Z"})
	now = now.Add(time.Minute)
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	if client.listIssueCommentsCalls != 2 {
		t.Fatalf("per-PR reads = %d, want 2 (the long thread re-read without feed activity)", client.listIssueCommentsCalls)
	}
	if len(client.posted) != 1 || client.posted[0].issueNumber != 8 {
		t.Fatalf("posted = %+v, want the shifted command on #8 acknowledged", client.posted)
	}

	// A short recovery read holding a command the feed window has passed, whose
	// ack fails: the record must survive so the next poll reads the thread again.
	client.comments[8] = []github.IssueComment{
		client.comments[8][len(client.comments[8])-1],
		{ID: 901, Body: "/gitmoot status", Author: "outsider", UpdatedAt: "2026-11-29T19:50:00Z"},
	}
	client.postErrs = []error{errors.New("rate limited")}
	if err := d.PollOnce(ctx); err == nil {
		t.Fatal("third PollOnce with a failing ack returned nil")
	}
	if marked, _ := store.ListCommentThreads(ctx, repo.FullName()); !marked[8] {
		t.Fatal("#8 cleared by a short read whose command was not handled")
	}
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("fourth PollOnce: %v", err)
	}
	if len(client.posted) != 3 || client.posted[2].issueNumber != 8 {
		t.Fatalf("posted = %+v, want comment 901's ack retried on #8", client.posted)
	}
	// Handled in full, the short read clears the long mark.
	if marked, _ := store.ListCommentThreads(ctx, repo.FullName()); marked[8] {
		t.Fatal("#8 still recorded long after a fully handled short read")
	}

	// A closed PR's record is pruned, also when no PR is open at all.
	if err := store.SetCommentThread(ctx, repo.FullName(), 77, true); err != nil {
		t.Fatal(err)
	}
	client.pulls = nil
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("idle PollOnce: %v", err)
	}
	if marked, _ := store.ListCommentThreads(ctx, repo.FullName()); len(marked) != 0 {
		t.Fatalf("records after a poll with no open PR = %v, want none (closed #8 and #77 dropped)", marked)
	}

	// #8 reopens holding a command older than the feed cursor (posted while it was
	// closed, or missed by a long read): with no record, its thread is read in full.
	client.comments[8] = []github.IssueComment{{ID: 902, Body: "/gitmoot status", Author: "outsider", UpdatedAt: "2026-11-29T19:50:00Z"}}
	client.pulls = []github.PullRequest{pull}
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("reopen PollOnce: %v", err)
	}
	if len(client.posted) != 4 || client.posted[3].issueNumber != 8 {
		t.Fatalf("posted = %+v, want comment 902 acknowledged on reopened #8", client.posted)
	}
}

// TestPollRecoveryCommandsOnceSkipsQuietOpenPRs covers #2819 (a): with N open
// PRs and no new feed activity, the first recovery poll reads each PR once and
// the second reads zero threads (instead of fanning out ListIssueComments to
// every open PR every tick). Long threads recorded in pr_comment_threads are
// still re-read, and a full feed page still falls back to reading every open PR.
func TestPollRecoveryCommandsOnceSkipsQuietOpenPRs(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	pulls := make([]github.PullRequest, 0, 5)
	for number := int64(1); number <= 5; number++ {
		pulls = append(pulls, github.PullRequest{
			Number:           number,
			State:            "open",
			HeadRef:          fmt.Sprintf("b-%d", number),
			HeadRepoFullName: "fork/gitmoot",
			BaseRef:          "main",
			HeadSHA:          fmt.Sprintf("h-%d", number),
		})
	}
	// None of the PRs are recorded in pr_comment_threads, and none have recent
	// feed activity.
	client := &fakeGitHub{
		pulls:        pulls,
		repoComments: []github.IssueComment{},
	}
	d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now }}

	if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
		t.Fatalf("first PollRecoveryCommandsOnce: %v", err)
	}
	if client.listIssueCommentsCalls != len(pulls) {
		t.Fatalf("first recovery poll per-PR calls = %d, want %d (each unread PR once)", client.listIssueCommentsCalls, len(pulls))
	}
	beforeCalls := client.listIssueCommentsCalls
	beforeFeedCalls := client.listRepoCommentsCalls

	now = now.Add(time.Minute)
	if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
		t.Fatalf("second PollRecoveryCommandsOnce: %v", err)
	}
	if got := client.listRepoCommentsCalls - beforeFeedCalls; got != 1 {
		t.Fatalf("second recovery poll repo feed calls = %d, want 1", got)
	}
	if got := client.listIssueCommentsCalls - beforeCalls; got != 0 {
		t.Fatalf("second recovery poll per-PR ListIssueComments calls = %d, want 0", got)
	}

	// A long thread recorded in pr_comment_threads is still re-read without feed
	// activity so offset-page deletion shifts cannot hide a recovery command.
	if err := store.SetCommentThread(ctx, repo.FullName(), 4, true); err != nil {
		t.Fatalf("SetCommentThread: %v", err)
	}
	beforeCalls = client.listIssueCommentsCalls
	now = now.Add(time.Minute)
	if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
		t.Fatalf("long-thread PollRecoveryCommandsOnce: %v", err)
	}
	if got := client.listIssueCommentsCalls - beforeCalls; got != 1 {
		t.Fatalf("long-thread recovery poll per-PR calls = %d, want 1 (long PR #4 only)", got)
	}

	// A full feed page may be truncated, so recovery poll falls back to reading
	// every open PR and advances its cursor to listedAt.
	busy := make([]github.IssueComment, 0, github.CommentPageSize)
	for id := int64(1); id <= github.CommentPageSize; id++ {
		busy = append(busy, github.IssueComment{ID: id, Body: "chatter", Author: "bot", UpdatedAt: "2026-12-04T08:01:30Z"})
	}
	client.repoComments = busy
	beforeCalls = client.listIssueCommentsCalls
	now = now.Add(time.Minute)
	if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
		t.Fatalf("full-page PollRecoveryCommandsOnce: %v", err)
	}
	if got := client.listIssueCommentsCalls - beforeCalls; got != len(pulls) {
		t.Fatalf("full-page recovery poll per-PR calls = %d, want %d (all open PRs)", got, len(pulls))
	}
	if cursor, ok, err := store.GetRecoveryCommentPollCursor(ctx, repo.FullName()); err != nil || !ok || !cursor.Equal(now) {
		t.Fatalf("recovery cursor after full page = %v ok=%v err=%v, want %v", cursor, ok, err, now)
	}
}

// TestPollRecoveryCommandsOnceHandlesNewRecoveryCommand covers #2819 (b): a new
// recovery command arriving on one open PR is handled on the next recovery poll,
// reading only that PR's thread.
func TestPollRecoveryCommandsOnceHandlesNewRecoveryCommand(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)

	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-3",
		PullRequest: 3,
		TaskID:      "task-003",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID:      "job-cancel-3",
		Agent:   "audit",
		Type:    "review",
		State:   string(workflow.JobRunning),
		Payload: string(payload),
	}, db.JobEvent{Kind: string(workflow.JobRunning), Message: "running"}); err != nil {
		t.Fatalf("CreateJobWithEvent: %v", err)
	}

	pulls := make([]github.PullRequest, 0, 5)
	for number := int64(1); number <= 5; number++ {
		pulls = append(pulls, github.PullRequest{
			Number:  number,
			Title:   fmt.Sprintf("Task %d", number),
			State:   "open",
			HeadRef: fmt.Sprintf("task-%d", number),
			BaseRef: "main",
			HeadSHA: fmt.Sprintf("sha-%d", number),
		})
	}
	client := &fakeGitHub{
		pulls:    pulls,
		comments: map[int64][]github.IssueComment{},
	}
	d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now }}

	// Initial quiet recovery poll seeds the recovery cursor and reads each open
	// PR's thread once.
	if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
		t.Fatalf("initial PollRecoveryCommandsOnce: %v", err)
	}
	if client.listIssueCommentsCalls != len(pulls) {
		t.Fatalf("initial quiet per-PR calls = %d, want %d (each unread PR once)", client.listIssueCommentsCalls, len(pulls))
	}
	beforeCalls := client.listIssueCommentsCalls

	// A recovery command arrives on PR #3.
	now = now.Add(time.Minute)
	client.comments[3] = []github.IssueComment{
		{ID: 951, Body: "/gitmoot cancel job-cancel-3", Author: "dana", UpdatedAt: "2026-12-04T08:00:30Z"},
	}
	if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
		t.Fatalf("second PollRecoveryCommandsOnce: %v", err)
	}
	if got := client.listIssueCommentsCalls - beforeCalls; got != 1 {
		t.Fatalf("per-PR calls after recovery command = %d, want 1 (PR #3 only)", got)
	}
	job, err := store.GetJob(ctx, "job-cancel-3")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.State != string(workflow.JobCancelled) {
		t.Fatalf("job state = %q, want cancelled", job.State)
	}
	if len(client.posted) != 1 || client.posted[0].issueNumber != 3 || !strings.Contains(client.posted[0].body, "cancelled job `job-cancel-3`") {
		t.Fatalf("posted = %+v, want cancel ack on PR #3", client.posted)
	}
}

// TestPollRecoveryCommandsOncePreservesPollOnceCursorForNonRecoveryCommands
// covers #2819 (c): a non-recovery command arriving while the repo is
// recovery-only is ignored by PollRecoveryCommandsOnce without advancing
// PollOnce's cursor or marking the thread recorded, so the next PollOnce still
// handles it.
func TestPollRecoveryCommandsOncePreservesPollOnceCursorForNonRecoveryCommands(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)

	pulls := []github.PullRequest{
		{Number: 1, State: "open", HeadRef: "b-1", HeadRepoFullName: "fork/gitmoot", BaseRef: "main", HeadSHA: "h-1"},
		{Number: 2, State: "open", HeadRef: "b-2", HeadRepoFullName: "fork/gitmoot", BaseRef: "main", HeadSHA: "h-2"},
		{Number: 3, State: "open", HeadRef: "b-3", HeadRepoFullName: "fork/gitmoot", BaseRef: "main", HeadSHA: "h-3"},
	}
	client := &fakeGitHub{
		pulls:       pulls,
		permissions: map[string]string{"dana": "write"},
		comments:    map[int64][]github.IssueComment{},
	}
	d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now }}

	// Establish steady state for PollOnce on PRs #1 and #2 (recorded short) while
	// leaving PR #3 unrecorded, and park PollOnce's cursor at 07:59:00.
	prCursorBefore := time.Date(2026, 12, 4, 7, 59, 0, 0, time.UTC)
	if err := store.UpsertPullRequestCommentPollCursor(ctx, repo.FullName(), prCursorBefore); err != nil {
		t.Fatalf("UpsertPullRequestCommentPollCursor: %v", err)
	}
	for _, number := range []int64{1, 2} {
		if err := store.SetCommentThread(ctx, repo.FullName(), number, false); err != nil {
			t.Fatalf("SetCommentThread: %v", err)
		}
	}

	// While recovery-only, non-recovery commands arrive on recorded PR #2 and
	// unrecorded PR #3 (and an unrelated comment later on issue #9 moves the
	// recovery cursor past them).
	client.comments[2] = []github.IssueComment{
		{ID: 961, Body: "/gitmoot status", Author: "dana", UpdatedAt: "2026-12-04T08:00:00Z"},
	}
	client.comments[3] = []github.IssueComment{
		{ID: 963, Body: "/gitmoot status", Author: "dana", UpdatedAt: "2026-12-04T08:00:30Z"},
	}
	client.comments[9] = []github.IssueComment{
		{ID: 962, Body: "chatter", Author: "dana", UpdatedAt: "2026-12-04T08:01:00Z"},
	}
	now = time.Date(2026, 12, 4, 8, 2, 0, 0, time.UTC)
	if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
		t.Fatalf("PollRecoveryCommandsOnce: %v", err)
	}
	if len(client.posted) != 0 {
		t.Fatalf("recovery poll posted = %+v, want 0 (non-recovery commands must be left for PollOnce)", client.posted)
	}
	// Recovery cursor advanced to 08:01:00, while PollOnce's cursor stayed at
	// 07:59:00 and unrecorded PR #3 remained unrecorded.
	if recCursor, ok, err := store.GetRecoveryCommentPollCursor(ctx, repo.FullName()); err != nil || !ok || !recCursor.Equal(time.Date(2026, 12, 4, 8, 1, 0, 0, time.UTC)) {
		t.Fatalf("recovery cursor = %v ok=%v err=%v, want 08:01:00", recCursor, ok, err)
	}
	if prCursor, ok, err := store.GetPullRequestCommentPollCursor(ctx, repo.FullName()); err != nil || !ok || !prCursor.Equal(prCursorBefore) {
		t.Fatalf("PR cursor = %v ok=%v err=%v, want unchanged %v", prCursor, ok, err, prCursorBefore)
	}
	if threads, err := store.ListCommentThreads(ctx, repo.FullName()); err != nil {
		t.Fatalf("ListCommentThreads: %v", err)
	} else if _, recorded := threads[3]; recorded {
		t.Fatalf("PR #3 was marked recorded in pr_comment_threads by recovery poll: %v", threads)
	}

	// Next PollOnce must still see comments 961 (#2) and 963 (#3) and handle both.
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(client.posted) != 2 || client.posted[0].issueNumber != 2 || client.posted[1].issueNumber != 3 {
		t.Fatalf("PollOnce posted = %+v, want status acks on PR #2 and PR #3", client.posted)
	}
	for _, id := range []int64{961, 963} {
		seen, err := store.HasCommentSeen(ctx, repo.FullName(), id)
		if err != nil || !seen {
			t.Fatalf("HasCommentSeen(%d) = %v, %v; want true", id, seen, err)
		}
	}
}

// recoveryCancelFixture stores a running job on PR #3 and returns open local
// PRs #1-#5.
func recoveryCancelFixture(t *testing.T, store *db.Store, repo github.Repository) []github.PullRequest {
	t.Helper()
	payload, err := json.Marshal(workflow.JobPayload{Repo: repo.FullName(), Branch: "task-3", PullRequest: 3, TaskID: "task-003"})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := store.CreateJobWithEvent(context.Background(), db.Job{
		ID:      "job-cancel-3",
		Agent:   "audit",
		Type:    "review",
		State:   string(workflow.JobRunning),
		Payload: string(payload),
	}, db.JobEvent{Kind: string(workflow.JobRunning), Message: "running"}); err != nil {
		t.Fatalf("CreateJobWithEvent: %v", err)
	}
	pulls := make([]github.PullRequest, 0, 5)
	for number := int64(1); number <= 5; number++ {
		pulls = append(pulls, github.PullRequest{
			Number:  number,
			Title:   fmt.Sprintf("Task %d", number),
			State:   "open",
			HeadRef: fmt.Sprintf("task-%d", number),
			BaseRef: "main",
			HeadSHA: fmt.Sprintf("sha-%d", number),
		})
	}
	return pulls
}

func recoveryCancelJobState(t *testing.T, store *db.Store) string {
	t.Helper()
	job, err := store.GetJob(context.Background(), "job-cancel-3")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	return job.State
}

// TestPollRecoveryCommandsOnceReadsReopenedPullRequest: a cancel posted while
// its PR is closed is behind the recovery cursor once the PR reopens, so the
// recovery poll drops a closed PR's record and reads the reopened thread once.
func TestPollRecoveryCommandsOnceReadsReopenedPullRequest(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	pulls := recoveryCancelFixture(t, store, repo)
	client := &fakeGitHub{pulls: pulls, comments: map[int64][]github.IssueComment{}}
	d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now }}
	if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
		t.Fatalf("initial PollRecoveryCommandsOnce: %v", err)
	}

	// PR #3 closes, the cancel is posted on it, and later chatter on issue #9
	// moves the recovery cursor past the cancel.
	var closedThree []github.PullRequest
	for _, pull := range pulls {
		if pull.Number != 3 {
			closedThree = append(closedThree, pull)
		}
	}
	client.pulls = closedThree
	client.comments[3] = []github.IssueComment{
		{ID: 971, Body: "/gitmoot cancel job-cancel-3", Author: "dana", UpdatedAt: "2026-12-04T08:00:30Z"},
	}
	client.comments[9] = []github.IssueComment{
		{ID: 972, Body: "chatter", Author: "dana", UpdatedAt: "2026-12-04T08:01:00Z"},
	}
	now = time.Date(2026, 12, 4, 8, 2, 0, 0, time.UTC)
	if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
		t.Fatalf("closed-PR PollRecoveryCommandsOnce: %v", err)
	}
	if cursor, ok, err := store.GetRecoveryCommentPollCursor(ctx, repo.FullName()); err != nil || !ok || !cursor.Equal(time.Date(2026, 12, 4, 8, 1, 0, 0, time.UTC)) {
		t.Fatalf("recovery cursor = %v ok=%v err=%v, want 08:01:00 (past the cancel)", cursor, ok, err)
	}
	if state := recoveryCancelJobState(t, store); state != string(workflow.JobRunning) {
		t.Fatalf("job state while PR closed = %q, want running", state)
	}

	// PR #3 reopens with no newer comment: its thread is read once, alone.
	client.pulls = pulls
	before := client.listIssueCommentsCalls
	now = time.Date(2026, 12, 4, 8, 3, 0, 0, time.UTC)
	if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
		t.Fatalf("reopened-PR PollRecoveryCommandsOnce: %v", err)
	}
	if got := client.listIssueCommentsCalls - before; got != 1 {
		t.Fatalf("per-PR calls after reopen = %d, want 1 (PR #3 only)", got)
	}
	if state := recoveryCancelJobState(t, store); state != string(workflow.JobCancelled) {
		t.Fatalf("job state after reopen = %q, want cancelled", state)
	}
	if len(client.posted) != 1 || client.posted[0].issueNumber != 3 || !strings.Contains(client.posted[0].body, "cancelled job `job-cancel-3`") {
		t.Fatalf("posted = %+v, want cancel ack on PR #3", client.posted)
	}
}

// TestPollRecoveryCommandsOnceFeedFailure: a feed failure that thread reads can
// survive (a 5xx) falls back to reading every open thread and holds the cursor;
// a rate limit or an ended context ends the pass without reading any thread.
func TestPollRecoveryCommandsOnceFeedFailure(t *testing.T) {
	ctx := context.Background()
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	cancel := []github.IssueComment{{ID: 981, Body: "/gitmoot cancel job-cancel-3", Author: "dana", UpdatedAt: "2026-12-04T08:00:30Z"}}
	setup := func(t *testing.T) (*db.Store, *fakeGitHub, Daemon, time.Time) {
		store := testStore(t)
		now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
		client := &fakeGitHub{pulls: recoveryCancelFixture(t, store, repo), comments: map[int64][]github.IssueComment{}}
		d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now }}
		if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
			t.Fatalf("initial PollRecoveryCommandsOnce: %v", err)
		}
		cursor, ok, err := store.GetRecoveryCommentPollCursor(ctx, repo.FullName())
		if err != nil || !ok {
			t.Fatalf("seeded recovery cursor = %v ok=%v err=%v", cursor, ok, err)
		}
		client.comments[3] = cancel
		return store, client, d, cursor
	}

	t.Run("gateway error reads every open thread", func(t *testing.T) {
		store, client, d, cursor := setup(t)
		client.repoCommentsErr = github.TransientError{Err: errors.New("gh: HTTP 502: Bad Gateway (https://api.github.com/repos/gitmoot/gitmoot/issues/comments)")}
		before := client.listIssueCommentsCalls
		if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
			t.Fatalf("PollRecoveryCommandsOnce = %v, want the per-PR fallback to succeed", err)
		}
		if got := client.listIssueCommentsCalls - before; got != len(client.pulls) {
			t.Fatalf("per-PR calls = %d, want %d (every open PR)", got, len(client.pulls))
		}
		if state := recoveryCancelJobState(t, store); state != string(workflow.JobCancelled) {
			t.Fatalf("job state = %q, want cancelled", state)
		}
		if after, ok, err := store.GetRecoveryCommentPollCursor(ctx, repo.FullName()); err != nil || !ok || !after.Equal(cursor) {
			t.Fatalf("recovery cursor = %v ok=%v err=%v, want unchanged %v", after, ok, err, cursor)
		}
	})

	for name, feedErr := range map[string]error{
		"rate limit ends the pass":       errors.New("gh: API rate limit exceeded for user ID 38183696. (HTTP 403)"),
		"abuse detection ends the pass":  errors.New("gh: You have triggered an abuse detection mechanism. Please wait a few minutes before you try again. (HTTP 403)"),
		"context deadline ends the pass": fmt.Errorf("list repo comments: %w", context.DeadlineExceeded),
	} {
		t.Run(name, func(t *testing.T) {
			store, client, d, _ := setup(t)
			client.repoCommentsErr = feedErr
			before := client.listIssueCommentsCalls
			if err := d.PollRecoveryCommandsOnce(ctx); !errors.Is(err, feedErr) {
				t.Fatalf("PollRecoveryCommandsOnce = %v, want %v", err, feedErr)
			}
			if got := client.listIssueCommentsCalls - before; got != 0 {
				t.Fatalf("per-PR calls = %d, want 0 (no fan-out)", got)
			}
			if state := recoveryCancelJobState(t, store); state != string(workflow.JobRunning) {
				t.Fatalf("job state = %q, want running", state)
			}
		})
	}

	// A store error reading the cursor is not a feed failure: it is returned and
	// no thread is read.
	t.Run("cursor store error ends the pass", func(t *testing.T) {
		store, client, d, _ := setup(t)
		if err := store.ExecForTest(ctx, `DROP TABLE pr_recovery_comment_poll_state`); err != nil {
			t.Fatalf("drop recovery cursor table: %v", err)
		}
		before := client.listIssueCommentsCalls
		feedCalls := client.listRepoCommentsCalls
		if err := d.PollRecoveryCommandsOnce(ctx); err == nil || !strings.Contains(err.Error(), "pr_recovery_comment_poll_state") {
			t.Fatalf("PollRecoveryCommandsOnce = %v, want the cursor store error", err)
		}
		if got := client.listRepoCommentsCalls - feedCalls; got != 0 {
			t.Fatalf("feed reads = %d, want 0", got)
		}
		if got := client.listIssueCommentsCalls - before; got != 0 {
			t.Fatalf("per-PR calls = %d, want 0 (no fan-out)", got)
		}
		if state := recoveryCancelJobState(t, store); state != string(workflow.JobRunning) {
			t.Fatalf("job state = %q, want running", state)
		}
	})
}

// TestCommentFeedReplayReadsNoThread: the feed window starts
// issueCommentPollOverlap before the cursor, so every quiet tick replays the
// newest comment, which sits exactly at the cursor. A replayed comment that is
// ordinary chatter, or a command already handled, must not select its thread,
// in PollOnce and in the recovery poll alike; a same-second edit that turns the
// chatter into a command still does.
func TestCommentFeedReplayReadsNoThread(t *testing.T) {
	ctx := context.Background()
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	passes := map[string]func(Daemon) func(context.Context) error{
		"PollOnce":                 func(d Daemon) func(context.Context) error { return d.PollOnce },
		"PollRecoveryCommandsOnce": func(d Daemon) func(context.Context) error { return d.PollRecoveryCommandsOnce },
	}
	comments := map[string]string{
		"ordinary comment":         "looks good to me",
		"handled recovery command": "/gitmoot cancel job-cancel-3",
	}
	for passName, bind := range passes {
		for commentName, body := range comments {
			t.Run(passName+"/"+commentName, func(t *testing.T) {
				store := testStore(t)
				// One open short-thread PR, a fork head so PollOnce runs only its
				// comment handling for it.
				pull := recoveryCancelFixture(t, store, repo)[2]
				pull.HeadRepoFullName = "fork/gitmoot"
				handledAt := "2026-12-04T08:00:30Z"
				client := &fakeGitHub{
					pulls:       []github.PullRequest{pull},
					permissions: map[string]string{"dana": "write"},
					comments: map[int64][]github.IssueComment{
						3: {{ID: 1001, Body: body, Author: "dana", UpdatedAt: handledAt}},
					},
				}
				now := time.Date(2026, 12, 4, 8, 1, 0, 0, time.UTC)
				d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now }}
				poll := bind(d)
				if err := poll(ctx); err != nil {
					t.Fatalf("first poll: %v", err)
				}
				if client.listIssueCommentsCalls != 1 {
					t.Fatalf("first poll per-PR calls = %d, want 1", client.listIssueCommentsCalls)
				}
				wantState := string(workflow.JobRunning)
				if commentName != "ordinary comment" {
					wantState = string(workflow.JobCancelled)
				}
				if state := recoveryCancelJobState(t, store); state != wantState {
					t.Fatalf("job state after first poll = %q, want %q", state, wantState)
				}

				for tick := 1; tick <= 3; tick++ {
					now = now.Add(time.Minute)
					before, feedBefore := client.listIssueCommentsCalls, client.listRepoCommentsCalls
					if err := poll(ctx); err != nil {
						t.Fatalf("quiet poll %d: %v", tick, err)
					}
					if client.listRepoCommentsCalls == feedBefore {
						t.Fatalf("quiet poll %d did not read the feed", tick)
					}
					if got := client.listIssueCommentsCalls - before; got != 0 {
						t.Fatalf("quiet poll %d per-PR calls = %d, want 0 (the replayed comment was already handled)", tick, got)
					}
				}
				if commentName != "ordinary comment" {
					return
				}

				// The chatter is edited into a cancel within the cursor's own second.
				client.comments[3] = []github.IssueComment{{ID: 1001, Body: "/gitmoot cancel job-cancel-3", Author: "dana", UpdatedAt: handledAt}}
				now = now.Add(time.Minute)
				before := client.listIssueCommentsCalls
				if err := poll(ctx); err != nil {
					t.Fatalf("poll after same-second edit: %v", err)
				}
				if got := client.listIssueCommentsCalls - before; got != 1 {
					t.Fatalf("per-PR calls after same-second edit = %d, want 1", got)
				}
				if state := recoveryCancelJobState(t, store); state != string(workflow.JobCancelled) {
					t.Fatalf("job state after same-second edit = %q, want cancelled", state)
				}
			})
		}
	}
}

// TestPollRecoveryCommandsOnceLongThreadStaysWithPollOnce: recovery may mark a
// thread long in pr_comment_threads but never short, so a non-recovery command
// in an unrecorded thread recovery promoted is still handled by PollOnce.
func TestPollRecoveryCommandsOnceLongThreadStaysWithPollOnce(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	thread := []github.IssueComment{{ID: 990, Body: "/gitmoot status", Author: "dana", UpdatedAt: "2026-12-04T07:30:00Z"}}
	for id := int64(991); len(thread) < github.CommentPageSize; id++ {
		thread = append(thread, github.IssueComment{ID: id, Body: "chatter", Author: "bot", UpdatedAt: "2026-12-04T07:31:00Z"})
	}
	client := &fakeGitHub{
		pulls:       []github.PullRequest{{Number: 3, State: "open", HeadRef: "b-3", HeadRepoFullName: "fork/gitmoot", BaseRef: "main", HeadSHA: "h-3"}},
		permissions: map[string]string{"dana": "write"},
		comments:    map[int64][]github.IssueComment{3: thread},
	}
	d := Daemon{Repo: repo, Store: store, GitHub: client, Now: func() time.Time { return now }}

	if err := d.PollRecoveryCommandsOnce(ctx); err != nil {
		t.Fatalf("PollRecoveryCommandsOnce: %v", err)
	}
	if len(client.posted) != 0 {
		t.Fatalf("recovery poll posted = %+v, want 0", client.posted)
	}
	threads, err := store.ListCommentThreads(ctx, repo.FullName())
	if err != nil {
		t.Fatalf("ListCommentThreads: %v", err)
	}
	if long, recorded := threads[3]; !recorded || !long {
		t.Fatalf("PR #3 thread record = long %v recorded %v, want promoted to long", long, recorded)
	}

	now = now.Add(time.Minute)
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(client.posted) != 1 || client.posted[0].issueNumber != 3 {
		t.Fatalf("PollOnce posted = %+v, want the status ack on PR #3", client.posted)
	}
	if seen, err := store.HasCommentSeen(ctx, repo.FullName(), 990); err != nil || !seen {
		t.Fatalf("HasCommentSeen(990) = %v, %v; want true", seen, err)
	}
}

func TestPollIssuesOnceIgnoresNonAskAndUnknownAgent(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	client := &fakeGitHub{
		issues: []github.Issue{{Number: 7, Title: "Issue 7", State: "open"}},
		comments: map[int64][]github.IssueComment{
			// review/implement/status are PR-only: ignored on a plain issue, and the
			// comment must NOT be marked seen so a later real ask is still picked up.
			7: {{ID: 11, Body: "/gitmoot someone review please", Author: "alice"}},
		},
	}

	d := Daemon{Repo: repo, Store: store, GitHub: client, WatchIssues: true}
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.posted) != 0 {
		t.Fatalf("posted = %+v, want none for a non-ask issue comment", client.posted)
	}
	seen, err := store.HasCommentSeen(ctx, repo.FullName(), 11)
	if err != nil {
		t.Fatalf("HasCommentSeen returned error: %v", err)
	}
	if seen {
		t.Fatal("non-ask issue comment was marked seen; a later ask would be lost")
	}
}

// TestHandleIssueCommentRoutesMentionForm is the daemon-level regression guard
// for the #389 live bug. The existing PollIssuesOnce test fed `/gitmoot <agent>
// ask …` and passed, so it never exercised the form a real user types: a bare
// `@<agent> ask …` mention. handleIssueComment ran ParseCommands on that mention,
// got zero commands, and silently returned nil — no job, no reply. This drives
// the real handleIssueComment with the exact live mention body and asserts it
// enqueues the deduped issue ask job and posts the acknowledgement.
func TestHandleIssueCommentRoutesMentionForm(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "helper",
		Role:           "helper",
		Runtime:        "codex",
		RuntimeRef:     "last",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"ask"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent returned error: %v", err)
	}
	client := &fakeGitHub{}
	d := Daemon{Repo: repo, Store: store, GitHub: client, WatchIssues: true}

	issue := github.Issue{Number: 1, Title: "Question", State: "open"}
	comment := github.IssueComment{ID: 900, Body: "@helper ask Reply with exactly: ok", Author: "alice"}
	if err := d.handleIssueComment(ctx, issue, comment); err != nil {
		t.Fatalf("handleIssueComment returned error: %v", err)
	}

	wantID := issueJobID(repo, 1, 900, 0, "helper", "ask")
	job, err := store.GetJob(ctx, wantID)
	if err != nil {
		t.Fatalf("GetJob returned error (mention was not routed): %v", err)
	}
	if job.Agent != "helper" || job.Type != "ask" || job.State != string(workflow.JobQueued) {
		t.Fatalf("job = %+v", job)
	}
	var payload workflow.JobPayload
	if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.Instructions != "Reply with exactly: ok" {
		t.Fatalf("payload instructions = %q", payload.Instructions)
	}
	if len(client.posted) != 1 || client.posted[0].issueNumber != 1 {
		t.Fatalf("posted = %+v, want 1 ack on issue 1", client.posted)
	}
	if !strings.Contains(client.posted[0].body, "queued `ask` run") || !strings.Contains(client.posted[0].body, "`helper`") {
		t.Fatalf("ack body = %q", client.posted[0].body)
	}

	// Re-running the same mention must dedupe: the comment is now seen, so no
	// duplicate job or ack.
	if err := d.handleIssueComment(ctx, issue, comment); err != nil {
		t.Fatalf("second handleIssueComment returned error: %v", err)
	}
	if len(client.posted) != 1 {
		t.Fatalf("posted after re-run = %+v, want 1 (deduped)", client.posted)
	}
}

func testStore(t *testing.T) *db.Store {
	t.Helper()
	store, err := dbtest.Open(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	})
	return store
}

type fakeGitHub struct {
	pulls                  []github.PullRequest
	pullsByState           map[string][]github.PullRequest
	pullsByNumber          map[int64]github.PullRequest
	pullRequestFiles       []github.PullRequestFile
	issues                 []github.Issue
	comments               map[int64][]github.IssueComment
	repoComments           []github.IssueComment
	repoCommentsSince      []time.Time
	repoCommentsErr        error
	listRepoCommentsCalls  int
	listIssueCommentsCalls int
	posted                 []postedComment
	permissions            map[string]string
	postErrs               []error
	listPullRequestsErrs   []error
	listIssuesCalls        int
	recentClosedCalls      int
	getPullRequestCalls    []int64
	getPullRequestErr      error
	issueCommentsErr       error
	preserveEmptyHeadRepo  bool
}

type postedComment struct {
	issueNumber int64
	body        string
}

func (f *fakeGitHub) Ping(context.Context) error {
	return nil
}

func (f *fakeGitHub) Preflight(context.Context, github.Repository) error {
	return nil
}

func (f *fakeGitHub) RepositoryExists(context.Context, github.Repository) (bool, error) {
	return true, nil
}

func (f *fakeGitHub) CreateRepository(context.Context, github.Repository, bool) error {
	return nil
}

func (f *fakeGitHub) CloneRepository(context.Context, github.Repository, string) error {
	return nil
}

func (f *fakeGitHub) ListUserRepositories(context.Context, int) ([]github.RepoSummary, error) {
	return nil, nil
}

func (f *fakeGitHub) DeleteRepository(context.Context, github.Repository) error {
	return nil
}

func (f *fakeGitHub) fillDefaultHeadRepo(repo github.Repository, pulls []github.PullRequest) []github.PullRequest {
	out := append([]github.PullRequest(nil), pulls...)
	if f.preserveEmptyHeadRepo {
		return out
	}
	fullName := repo.FullName()
	for i := range out {
		if out[i].HeadRepoFullName == "" {
			out[i].HeadRepoFullName = fullName
		}
	}
	return out
}

func (f *fakeGitHub) ListPullRequests(_ context.Context, repo github.Repository, state string) ([]github.PullRequest, error) {
	if len(f.listPullRequestsErrs) > 0 {
		err := f.listPullRequestsErrs[0]
		f.listPullRequestsErrs = f.listPullRequestsErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	if f.pullsByState != nil {
		return f.fillDefaultHeadRepo(repo, f.pullsByState[state]), nil
	}
	return f.fillDefaultHeadRepo(repo, f.pulls), nil
}

// ListRecentClosedPullRequests models the bounded closed-PR scan (#467): the fake
// simply returns the "closed"-state fixtures (the test fixtures are already small,
// so a single page covers them). It counts calls so the off-path byte-identical
// test can prove no closed read happens when revert detection is disabled.
func (f *fakeGitHub) ListRecentClosedPullRequests(_ context.Context, repo github.Repository) ([]github.PullRequest, error) {
	f.recentClosedCalls++
	if f.pullsByState != nil {
		return f.fillDefaultHeadRepo(repo, f.pullsByState["closed"]), nil
	}
	return f.fillDefaultHeadRepo(repo, f.pulls), nil
}

func (f *fakeGitHub) ListIssues(_ context.Context, _ github.Repository, _ string) ([]github.Issue, error) {
	f.listIssuesCalls++
	return append([]github.Issue(nil), f.issues...), nil
}

func (f *fakeGitHub) CreatePullRequest(context.Context, github.CreatePullRequestInput) (github.PullRequest, error) {
	return github.PullRequest{}, errors.New("not implemented")
}

func (f *fakeGitHub) GetOpenPullRequestByHead(context.Context, github.Repository, string, string) (github.PullRequest, bool, error) {
	return github.PullRequest{}, false, errors.New("not implemented")
}

func (f *fakeGitHub) EnsurePullRequest(context.Context, github.CreatePullRequestInput) (github.PullRequest, error) {
	return github.PullRequest{}, errors.New("not implemented")
}

func (f *fakeGitHub) CreateIssue(context.Context, github.CreateIssueInput) (github.Issue, error) {
	return github.Issue{}, errors.New("not implemented")
}

func (f *fakeGitHub) AddIssueLabels(context.Context, github.Repository, int64, []string) ([]string, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeGitHub) CloseIssue(context.Context, github.Repository, int64) (github.Issue, error) {
	return github.Issue{}, errors.New("not implemented")
}

func (f *fakeGitHub) ListIssueComments(_ context.Context, _ github.Repository, issueNumber int64) ([]github.IssueComment, error) {
	f.listIssueCommentsCalls++
	if f.issueCommentsErr != nil {
		return nil, f.issueCommentsErr
	}
	return append([]github.IssueComment(nil), f.comments[issueNumber]...), nil
}

// ListRepoIssueComments models the repo-wide comment endpoint (#566). It counts
// calls (so a test can prove ONE call per repo per tick, not N per-issue) and
// records the `since` cursor it was handed. Fixtures can be supplied two ways:
//   - repoComments: an explicit flat list (each carries its own IssueNumber and
//     UpdatedAt); comments with a parseable UpdatedAt strictly before `since` are
//     filtered out, mirroring the real endpoint's since= behavior.
//   - comments map (issue-number keyed): flattened with IssueNumber set to the
//     key. Map fixtures carry no timestamps, so they are always returned (the
//     since filter only applies to comments that declare an UpdatedAt).
func (f *fakeGitHub) ListRepoIssueComments(_ context.Context, _ github.Repository, since time.Time) ([]github.IssueComment, error) {
	f.listRepoCommentsCalls++
	f.repoCommentsSince = append(f.repoCommentsSince, since)
	if f.repoCommentsErr != nil {
		return nil, f.repoCommentsErr
	}
	var out []github.IssueComment
	appendIfAfter := func(c github.IssueComment) {
		if !since.IsZero() && strings.TrimSpace(c.UpdatedAt) != "" {
			if t, err := time.Parse(time.RFC3339, c.UpdatedAt); err == nil && t.Before(since) {
				return
			}
		}
		out = append(out, c)
	}
	if f.repoComments != nil {
		for _, c := range f.repoComments {
			appendIfAfter(c)
		}
		return out, nil
	}
	for number, list := range f.comments {
		for _, c := range list {
			c.IssueNumber = number
			appendIfAfter(c)
		}
	}
	return out, nil
}

func (f *fakeGitHub) PostIssueComment(_ context.Context, _ github.Repository, issueNumber int64, body string) (github.IssueComment, error) {
	f.posted = append(f.posted, postedComment{issueNumber: issueNumber, body: body})
	if len(f.postErrs) > 0 {
		err := f.postErrs[0]
		f.postErrs = f.postErrs[1:]
		if err != nil {
			return github.IssueComment{}, err
		}
	}
	return github.IssueComment{ID: int64(len(f.posted)), Body: body}, nil
}

func (f *fakeGitHub) GetUserPermission(_ context.Context, _ github.Repository, username string) (github.UserPermission, error) {
	permission := "write"
	if f.permissions != nil {
		permission = f.permissions[username]
	}
	return github.UserPermission{Permission: permission, RoleName: permission}, nil
}

func (f *fakeGitHub) MergePullRequest(context.Context, github.MergePullRequestInput) (github.MergeResult, error) {
	return github.MergeResult{}, errors.New("not implemented")
}

func (f *fakeGitHub) BaseRequiresUpToDateHead(context.Context, github.Repository, string) (bool, bool, error) {
	// Undetermined: the merge gate fails closed and preserves the reviewed head.
	return false, false, nil
}

func (f *fakeGitHub) RequiredStatusCheckContexts(context.Context, github.Repository, string) ([]string, bool, error) {
	// Undetermined: the merge gate fails closed on action_required checks.
	return nil, false, nil
}

func (f *fakeGitHub) GetPullRequest(_ context.Context, repo github.Repository, number int64) (github.PullRequest, error) {
	f.getPullRequestCalls = append(f.getPullRequestCalls, number)
	if f.getPullRequestErr != nil {
		return github.PullRequest{}, f.getPullRequestErr
	}
	if pull, ok := f.findPull(number); ok {
		if !f.preserveEmptyHeadRepo && pull.HeadRepoFullName == "" {
			pull.HeadRepoFullName = repo.FullName()
		}
		return pull, nil
	}
	return github.PullRequest{}, errors.New("not implemented")
}

func (f *fakeGitHub) findPull(number int64) (github.PullRequest, bool) {
	if f.pullsByNumber != nil {
		if pull, ok := f.pullsByNumber[number]; ok {
			return pull, true
		}
	}
	for _, state := range []string{"open", "closed"} {
		pulls := f.pullsByState[state]
		for _, pull := range pulls {
			if pull.Number == number {
				return pull, true
			}
		}
	}
	for _, pull := range f.pulls {
		if pull.Number == number {
			return pull, true
		}
	}
	return github.PullRequest{}, false
}

func (f *fakeGitHub) GetCombinedStatus(context.Context, github.Repository, string) (github.CombinedStatus, error) {
	return github.CombinedStatus{}, errors.New("not implemented")
}

func (f *fakeGitHub) CompareCommits(context.Context, github.Repository, string, string) (github.CompareResult, error) {
	return github.CompareResult{}, errors.New("not implemented")
}

func (f *fakeGitHub) ListPullRequestChecks(context.Context, github.Repository, int64) ([]github.PullRequestCheck, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeGitHub) ListCheckRunsForRef(context.Context, github.Repository, string) ([]github.PullRequestCheck, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeGitHub) CreateCommitStatus(context.Context, github.CommitStatusInput) (github.CommitStatus, error) {
	return github.CommitStatus{}, errors.New("not implemented")
}

func (f *fakeGitHub) ListPullRequestFiles(context.Context, github.Repository, int64) ([]github.PullRequestFile, error) {
	return append([]github.PullRequestFile(nil), f.pullRequestFiles...), nil
}

// ListPullRequestCommits lists the pull request's head as its only commit, so
// the merge gate's shared-commit check (#2755) sees a head-only pull request.
func (f *fakeGitHub) ListPullRequestCommits(_ context.Context, _ github.Repository, number int64) ([]github.PullRequestCommit, error) {
	if pull, ok := f.findPull(number); ok && strings.TrimSpace(pull.HeadSHA) != "" {
		return []github.PullRequestCommit{{SHA: pull.HeadSHA}}, nil
	}
	return nil, errors.New("not implemented")
}

func (f *fakeGitHub) ListCompareCommits(context.Context, github.Repository, string, string) ([]github.PullRequestCommit, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeGitHub) UpsertFile(context.Context, github.UpsertFileInput) (github.RepositoryFile, error) {
	return github.RepositoryFile{}, errors.New("not implemented")
}

type fakeWorkflowMergeGate struct {
	decision   workflow.MergeDecision
	onEvaluate func(workflow.MergeRequest)
	requests   []workflow.MergeRequest
}

func (f *fakeWorkflowMergeGate) Evaluate(_ context.Context, request workflow.MergeRequest) (workflow.MergeDecision, error) {
	f.requests = append(f.requests, request)
	if f.onEvaluate != nil {
		f.onEvaluate(request)
	}
	return f.decision, nil
}

func hasDaemonJobEvent(events []db.JobEvent, kind string) bool {
	for _, event := range events {
		if event.Kind == kind {
			return true
		}
	}
	return false
}

// A REASONED pending status must clear even when an `inactive` observation
// already exists for that head (#2148).
//
// This is the exact production shape. Clearance matched one literal
// description, so a status carrying a specific reason - here the text that
// stranded jerryfane/herdr#185 - was not recognised as Gitmoot's own output. The
// pass then recorded `inactive`, and the early return on `inactive` meant no
// later pass looked at the head again, so the pending status was PERMANENT and
// the pull request reported `mergeable_state: unstable` on green check-runs.
//
// Measured across this fleet before the fix: 4 OPEN pull requests in 4 separate
// repositories, each with a different reason text, none of them clearable.
//
// Both halves have to hold for the test to mean anything: the status must be
// rewritten, AND the observation must be upgraded past `inactive` so the head is
// not re-probed forever.
func TestPollOnceClearsReasonedPendingStatusDespiteInactiveObservation(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskAwaitingHumanMerge)
	const reasoned = `external CI check "check (macos-latest)" is pending`
	if _, err := client.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        daemon.Repo,
		SHA:         "abc123",
		State:       "pending",
		Context:     workflow.GitmootMergeGateContext,
		Description: reasoned,
	}); err != nil {
		t.Fatalf("seed CreateCommitStatus returned error: %v", err)
	}
	// The legacy short-circuit: a head already written off as inactive.
	if err := store.UpsertMergeGateStatusObservation(ctx, db.MergeGateStatusObservation{
		RepoFullName: "gitmoot/gitmoot",
		PullRequest:  7,
		HeadSHA:      "abc123",
		Kind:         mergeGateStatusInactive,
	}); err != nil {
		t.Fatalf("UpsertMergeGateStatusObservation returned error: %v", err)
	}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.statuses) != 2 {
		t.Fatalf("statuses = %+v, want the reasoned pending status followed by a not-applied success", client.statuses)
	}
	cleared := client.statuses[1]
	if cleared.State != "success" ||
		cleared.Context != workflow.GitmootMergeGateContext ||
		cleared.Description != mergeGateNotAppliedDescription {
		t.Fatalf("clearance status = %+v, want not-applied success; a pending status in Gitmoot's own context is Gitmoot's to resolve whatever its reason text says", cleared)
	}
	observation, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGateStatusObservation returned error: %v", err)
	}
	if observation.Kind != mergeGateStatusCleared {
		t.Fatalf("status observation = %+v, want cleared; leaving it inactive is what made the leftover status permanent", observation)
	}
}

// CONTROL: with no status of Gitmoot's own on the head, the not-applicable pass
// must write nothing and still record `cleared`.
//
// Without this, the test above could pass for the wrong reason - a change that
// wrote a success status unconditionally would satisfy it while adding a status
// to every head Gitmoot does not manage.
func TestPollOnceRecordsClearedWithoutWritingWhenNoOwnedStatusExists(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskAwaitingHumanMerge)

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	if len(client.statuses) != 0 {
		t.Fatalf("statuses = %+v, want none written when Gitmoot owns no status on the head", client.statuses)
	}
	observation, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGateStatusObservation returned error: %v", err)
	}
	if observation.Kind != mergeGateStatusCleared {
		t.Fatalf("status observation = %+v, want cleared with nothing outstanding", observation)
	}
}

// A FAILED clearance write must not be recorded as cleared (#2148).
//
// This exists because a mutant survived: recording `cleared` unconditionally
// after the write attempt passed every other test in the package. That mutant
// recreates the original defect in a new form - the head is short-circuited as
// having nothing outstanding while a pending status Gitmoot owns is still live
// on it, so no later pass ever looks again.
//
// The observation must therefore stay at its prior value so the next pass
// retries, and the retry is the only thing standing between a transient GitHub
// failure and a permanently blocked pull request.
func TestPollOnceFailedClearanceIsNotRecordedAsCleared(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, _ := newSkippedFanoutPendingGateDaemon(t, workflow.TaskAwaitingHumanMerge)
	if _, err := client.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        daemon.Repo,
		SHA:         "abc123",
		State:       "pending",
		Context:     workflow.GitmootMergeGateContext,
		Description: `external CI check "check (macos-latest)" is pending`,
	}); err != nil {
		t.Fatalf("seed CreateCommitStatus returned error: %v", err)
	}
	if err := store.UpsertMergeGateStatusObservation(ctx, db.MergeGateStatusObservation{
		RepoFullName: "gitmoot/gitmoot",
		PullRequest:  7,
		HeadSHA:      "abc123",
		Kind:         mergeGateStatusInactive,
	}); err != nil {
		t.Fatalf("UpsertMergeGateStatusObservation returned error: %v", err)
	}
	// The clearance write is the next status call, and it fails.
	client.statusErrs = []error{errors.New("status bookkeeping unavailable")}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	observation, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil {
		t.Fatalf("GetMergeGateStatusObservation returned error: %v", err)
	}
	if observation.Kind == mergeGateStatusCleared {
		t.Fatalf("status observation = %+v, want it NOT cleared: the pending status is still live, and recording cleared short-circuits every later pass", observation)
	}
}

// TestMergeCommandPendingStatusIsResolvedAfterCIGoesGreen is the #2654 seat's
// path on a kill-switched repository: a marker pass records the head `cleared`;
// `/gitmoot merge` runs the real gate while a check is still in progress, and
// the gate publishes a pending gitmoot/merge-gate status; CI then goes green.
// The `cleared` record used to short-circuit every later pass, so that pending
// status stayed forever and `gh pr checks --watch` never finished.
func TestMergeCommandPendingStatusIsResolvedAfterCIGoesGreen(t *testing.T) {
	ctx := context.Background()
	store, client, daemon, gate := newSkippedFanoutPendingGateDaemon(t, workflow.TaskAwaitingHumanMerge)
	gate.AutoMerge = false
	daemon.AutoMergeEnabled = func(string) bool { return false }

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("first PollOnce returned error: %v", err)
	}
	observation, err := store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil || observation.Kind != mergeGateStatusCleared {
		t.Fatalf("status observation = %+v (err %v), want cleared before the merge request", observation, err)
	}

	if err := daemon.handleMergeCommand(ctx, client.pulls[0],
		github.IssueComment{ID: 99, Body: "/gitmoot merge", Author: "operator"}); err != nil {
		t.Fatalf("handleMergeCommand returned error: %v", err)
	}
	if len(client.statuses) == 0 || client.statuses[len(client.statuses)-1].State != "pending" {
		t.Fatalf("statuses = %+v, want the gate's pending status while a check runs", client.statuses)
	}

	client.checks = []github.PullRequestCheck{{Name: "shard 4 / test", Bucket: "pass", State: "SUCCESS"}}
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce after CI went green returned error: %v", err)
	}
	last := client.statuses[len(client.statuses)-1]
	if last.State != "success" || last.Description != mergeGateNotAppliedDescription {
		t.Fatalf("latest gitmoot/merge-gate status = %+v, want the pending status resolved to not-applied success", last)
	}
	observation, err = store.GetMergeGateStatusObservation(ctx, "gitmoot/gitmoot", 7)
	if err != nil || observation.Kind != mergeGateStatusCleared {
		t.Fatalf("status observation = %+v (err %v), want cleared once nothing of ours is pending", observation, err)
	}
}
