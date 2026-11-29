package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func TestPollOnceReconcilesExternallyMergedLifecycleTasks(t *testing.T) {
	states := []workflow.TaskState{
		workflow.TaskPullRequestOpen,
		workflow.TaskReviewing,
		workflow.TaskChangesRequested,
		workflow.TaskReadyToMerge,
		workflow.TaskAwaitingHumanMerge,
		workflow.TaskBlocked,
	}
	for _, state := range states {
		t.Run(string(state), func(t *testing.T) {
			ctx := context.Background()
			repo := github.Repository{Owner: "owner", Name: "repo"}
			store := testStore(t)
			seedExternalMergeTask(t, store, repo, "task-7", "feature/seven", state, 7)
			client := &fakeGitHub{
				pullsByState:  map[string][]github.PullRequest{"open": nil, "closed": nil},
				pullsByNumber: map[int64]github.PullRequest{7: mergedPull(7, "feature/seven")},
				comments:      map[int64][]github.IssueComment{},
			}
			engine := workflow.Engine{Store: store}
			daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

			if err := daemon.PollOnce(ctx); err != nil {
				t.Fatalf("PollOnce: %v", err)
			}
			assertExternalMergeState(t, store, repo.FullName(), "task-7", 7, workflow.TaskMerged, "merged")
			if !reflect.DeepEqual(client.getPullRequestCalls, []int64{7}) {
				t.Fatalf("GetPullRequest calls = %v, want [7]", client.getPullRequestCalls)
			}
		})
	}
}

func TestPollOnceRecoversRetainedClaimForExternallyMergedReviewTask(t *testing.T) {
	ctx := context.Background()
	repo := github.Repository{Owner: "owner", Name: "repo"}
	store := testStore(t)
	const (
		taskID       = "review-pr-7-agent"
		branch       = "feature/seven"
		worktreePath = "/tmp/gitmoot-retained-review-worktree"
	)
	seedExternalMergeTask(t, store, repo, taskID, branch, workflow.TaskReviewing, 7)
	task, err := store.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	task.WorktreePath = worktreePath
	if err := store.UpsertTask(ctx, task); err != nil {
		t.Fatal(err)
	}

	token, claimed, current, err := store.ClaimTaskState(ctx, taskID, string(workflow.TaskReviewing),
		db.TaskStateClaimKindExternalMerge, time.Minute)
	if err != nil || !claimed || current != string(workflow.TaskReviewing) {
		t.Fatalf("ClaimTaskState = token %q claimed %v current %q err %v", token, claimed, current, err)
	}
	retained, err := store.RetainTaskStateClaim(ctx, taskID, token,
		string(workflow.TaskReviewing), db.TaskStateClaimKindExternalMergeUncertain)
	if err != nil || !retained {
		t.Fatalf("RetainTaskStateClaim = retained %v err %v", retained, err)
	}

	client := &fakeGitHub{
		pullsByState:  map[string][]github.PullRequest{"open": nil, "closed": nil},
		pullsByNumber: map[int64]github.PullRequest{7: mergedPull(7, branch)},
		comments:      map[int64][]github.IssueComment{},
	}
	worktrees := &retainedClaimWorktreeManager{}
	engine := workflow.Engine{Store: store, DelegationWorktrees: worktrees}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce with retained merge claim: %v", err)
	}
	assertExternalMergeState(t, store, repo.FullName(), taskID, 7, workflow.TaskMerged, "merged")
	if claimed, err := store.HasTaskStateClaim(ctx, taskID); err != nil || claimed {
		t.Fatalf("retained claim after merged reconciliation = %v, err=%v; want cleared", claimed, err)
	}
	task, err = store.GetTask(ctx, taskID)
	if err != nil || task.WorktreePath != "" {
		t.Fatalf("task after merged cleanup = %+v err=%v, want empty worktree", task, err)
	}
	if !reflect.DeepEqual(worktrees.removed, []string{worktreePath}) {
		t.Fatalf("removed worktrees = %v, want [%s]", worktrees.removed, worktreePath)
	}
	reconciliation, err := store.BeginPullRequestTerminalReconciliation(ctx, db.PullRequestTerminalReconciliation{
		RepoFullName: repo.FullName(), PullRequest: 7, HeadSHA: "head-7", OwnerTaskID: taskID,
	}, []string{taskID})
	if err != nil || !reconciliation.EffectsCompleted {
		t.Fatalf("terminal reconciliation = %+v, err=%v; want completed effects", reconciliation, err)
	}
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce after retained merge claim recovery: %v", err)
	}
	assertExternalMergeState(t, store, repo.FullName(), taskID, 7, workflow.TaskMerged, "merged")
	if len(worktrees.removed) != 1 {
		t.Fatalf("second poll removed worktrees=%v, want cleanup exactly once", worktrees.removed)
	}
}

type retainedClaimWorktreeManager struct {
	removed []string
}

func (*retainedClaimWorktreeManager) AddWorktree(context.Context, string, string, string) error {
	return errors.New("unexpected AddWorktree")
}

func (*retainedClaimWorktreeManager) AddDetachedWorktree(context.Context, string, string) error {
	return errors.New("unexpected AddDetachedWorktree")
}

func (m *retainedClaimWorktreeManager) RemoveWorktreeForce(_ context.Context, path string) error {
	m.removed = append(m.removed, path)
	return nil
}

func TestBlockedTaskExternalMergeReconcileE2E(t *testing.T) {
	// PollOnce's reconcile path performs no runtime delivery; the fake GitHub
	// client and t.TempDir-backed store make this a deterministic no-LLM E2E.
	// Keep the process environment isolated if that path ever grows orchestration.
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/throwaway")
	t.Setenv("HERDR_ENV", "")

	ctx := context.Background()
	repo := github.Repository{Owner: "owner", Name: "repo"}
	store := testStore(t)
	seedExternalMergeTask(t, store, repo, "blocked-task", "feature/blocked", workflow.TaskBlocked, 953)
	if err := store.CreateJob(ctx, db.Job{ID: "workflow-job", Agent: "worker", Type: "implement", State: "succeeded",
		Payload: `{"workflow_id":"gitmoot4/blocked-reconcile-953","repo":"owner/repo","branch":"feature/blocked","pull_request":953}`}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	client := &fakeGitHub{
		pullsByState:  map[string][]github.PullRequest{"open": nil, "closed": nil},
		pullsByNumber: map[int64]github.PullRequest{953: mergedPull(953, "feature/blocked")},
		comments:      map[int64][]github.IssueComment{},
	}
	engine := workflow.Engine{Store: store}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	assertExternalMergeState(t, store, repo.FullName(), "blocked-task", 953, workflow.TaskMerged, "merged")
	notes, err := store.ListWorkflowNotes(ctx, "gitmoot4/blocked-reconcile-953", 0)
	if err != nil || len(notes) != 1 || notes[0].Author != db.WorkflowAutoNoteAuthor || notes[0].Body != "[auto:pr:953:merged] PR #953 merged" {
		t.Fatalf("workflow notes after two ticks = %+v, err=%v", notes, err)
	}
	meta, err := store.GetWorkflowMeta(ctx, "gitmoot4/blocked-reconcile-953")
	if err != nil || meta.Status != "active" || meta.Description != "blocked-reconcile-953" {
		t.Fatalf("workflow meta after two ticks = %+v, err=%v", meta, err)
	}
}

func TestExternalMergeCandidateState(t *testing.T) {
	tests := []struct {
		state workflow.TaskState
		want  bool
	}{
		{workflow.TaskPullRequestOpen, true},
		{workflow.TaskReviewing, true},
		{workflow.TaskChangesRequested, true},
		{workflow.TaskReadyToMerge, true},
		{workflow.TaskAwaitingHumanMerge, true},
		{workflow.TaskBlocked, true},
		{workflow.TaskAwaitingHuman, false},
		{workflow.TaskPlanned, false},
	}
	for _, test := range tests {
		t.Run(string(test.state), func(t *testing.T) {
			if got := externalMergeCandidateState(string(test.state)); got != test.want {
				t.Fatalf("externalMergeCandidateState(%q) = %v, want %v", test.state, got, test.want)
			}
		})
	}
}

func TestPollOnceBlocksClosedUnmergedPullRequestOpenTask(t *testing.T) {
	ctx := context.Background()
	repo := github.Repository{Owner: "owner", Name: "repo"}
	store := testStore(t)
	seedExternalMergeTask(t, store, repo, "task-7", "feature/seven", workflow.TaskPullRequestOpen, 7)
	client := &fakeGitHub{
		pullsByState: map[string][]github.PullRequest{"open": nil, "closed": {
			{Number: 7, State: "closed", HeadRef: "feature/seven", HeadSHA: "head-7"},
		}},
		pullsByNumber: map[int64]github.PullRequest{7: {Number: 7, State: "closed", HeadRef: "feature/seven", HeadSHA: "head-7"}},
		comments:      map[int64][]github.IssueComment{},
	}
	engine := workflow.Engine{Store: store}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	assertExternalMergeState(t, store, repo.FullName(), "task-7", 7, workflow.TaskBlocked, "closed")
	events, err := store.ListTaskEvents(ctx, "task-7")
	if err != nil || len(events) != 1 || events[0].Kind != "pr_closed_unmerged" {
		t.Fatalf("task events = %+v, err=%v", events, err)
	}
}

// TestPollOnceRecordsClosedBreadcrumbForWorkflowLinkedPROpenTask covers #958's
// acceptance criterion that a closed-unmerged PR reads as "closed" on the
// workflow view even when the task never entered `reviewing`. The clean closed-
// unmerged detection blocks the task while the workflow breadcrumb remains
// idempotent across ticks and never implies success.
func TestPollOnceRecordsClosedBreadcrumbForWorkflowLinkedPROpenTask(t *testing.T) {
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/throwaway")
	t.Setenv("HERDR_ENV", "")

	ctx := context.Background()
	repo := github.Repository{Owner: "owner", Name: "repo"}
	store := testStore(t)
	seedExternalMergeTask(t, store, repo, "task-7", "feature/seven", workflow.TaskPullRequestOpen, 7)
	if err := store.CreateJob(ctx, db.Job{ID: "wf-job", Agent: "worker", Type: "implement", State: "succeeded",
		Payload: `{"workflow_id":"gitmoot4/selfdesc-958","repo":"owner/repo","branch":"feature/seven","pull_request":7}`}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	client := &fakeGitHub{
		pullsByState: map[string][]github.PullRequest{"open": nil, "closed": {
			{Number: 7, State: "closed", HeadRef: "feature/seven", HeadSHA: "head-7"},
		}},
		pullsByNumber: map[int64]github.PullRequest{7: {Number: 7, State: "closed", HeadRef: "feature/seven", HeadSHA: "head-7"}},
		comments:      map[int64][]github.IssueComment{},
	}
	engine := workflow.Engine{Store: store}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}

	assertExternalMergeState(t, store, repo.FullName(), "task-7", 7, workflow.TaskBlocked, "closed")
	taskEvents, err := store.ListTaskEvents(ctx, "task-7")
	if err != nil || len(taskEvents) != 1 || taskEvents[0].Kind != "pr_closed_unmerged" {
		t.Fatalf("task events after two ticks = %+v, err=%v", taskEvents, err)
	}

	notes, err := store.ListWorkflowNotes(ctx, "gitmoot4/selfdesc-958", 0)
	if err != nil || len(notes) != 1 || notes[0].Author != db.WorkflowAutoNoteAuthor || notes[0].Body != "[auto:pr:7:closed] PR #7 closed without merging" {
		t.Fatalf("workflow notes after two ticks = %+v, err=%v", notes, err)
	}
	meta, err := store.GetWorkflowMeta(ctx, "gitmoot4/selfdesc-958")
	if err != nil || meta.Status != "active" {
		t.Fatalf("workflow meta after two ticks = %+v, err=%v", meta, err)
	}
}

func TestPollOnceReconcilesEmptyBranchReviewTaskByPullRequestNumber(t *testing.T) {
	ctx := context.Background()
	repo := github.Repository{Owner: "owner", Name: "repo"}
	store := testStore(t)
	// The implement task owns the unique (repo, branch) slot. The legacy review
	// task is intentionally branchless and can only be associated through its id.
	if err := store.UpsertTask(ctx, db.Task{ID: "implement-11", RepoFullName: repo.FullName(), Title: "Implement", State: string(workflow.TaskImplementing), Branch: "feature/eleven"}); err != nil {
		t.Fatalf("Upsert implement task: %v", err)
	}
	if err := store.UpsertTask(ctx, db.Task{ID: "review-pr-11-44cd8322", RepoFullName: repo.FullName(), GoalID: "local-review", Title: "Review PR #11", State: string(workflow.TaskReviewing)}); err != nil {
		t.Fatalf("Upsert review task: %v", err)
	}
	client := &fakeGitHub{
		pullsByState:  map[string][]github.PullRequest{"open": nil, "closed": nil},
		pullsByNumber: map[int64]github.PullRequest{11: mergedPull(11, "feature/eleven")},
		comments:      map[int64][]github.IssueComment{},
	}
	engine := workflow.Engine{Store: store}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	reviewTask, err := store.GetTask(ctx, "review-pr-11-44cd8322")
	if err != nil || reviewTask.State != string(workflow.TaskMerged) || reviewTask.Branch != "" {
		t.Fatalf("review task = %+v, err=%v; want merged with empty branch", reviewTask, err)
	}
	implementTask, err := store.GetTask(ctx, "implement-11")
	if err != nil || implementTask.State != string(workflow.TaskImplementing) || implementTask.Branch != "feature/eleven" {
		t.Fatalf("implement task changed = %+v, err=%v", implementTask, err)
	}
	pr, err := store.GetPullRequest(ctx, repo.FullName(), 11)
	if err != nil || pr.State != "merged" || pr.HeadBranch != "feature/eleven" {
		t.Fatalf("PR mirror = %+v, err=%v", pr, err)
	}
}

// #2493 (phobos-assistant#318): a blocked review task with a branch but no
// stored PR row must still reach merged once its pull request merged
// externally; its id pins the PR number and the fetched head confirms the
// branch. A task whose branch is not that PR's head is left alone.
func TestPollOnceReconcilesBranchReviewTaskWithoutStoredPullRequest(t *testing.T) {
	ctx := context.Background()
	repo := github.Repository{Owner: "owner", Name: "repo"}
	store := testStore(t)
	if err := store.UpsertTask(ctx, db.Task{ID: "review-pr-318-c7af4d24", RepoFullName: repo.FullName(), GoalID: "local-review", Title: "Review PR #318", State: string(workflow.TaskBlocked), Branch: "feat/gmail-attachment-limits"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertTask(ctx, db.Task{ID: "review-pr-320-c7af4d24", RepoFullName: repo.FullName(), GoalID: "local-review", Title: "Review PR #320", State: string(workflow.TaskBlocked), Branch: "feat/other"}); err != nil {
		t.Fatal(err)
	}
	client := &fakeGitHub{
		pullsByState: map[string][]github.PullRequest{"open": nil, "closed": nil},
		pullsByNumber: map[int64]github.PullRequest{
			318: mergedPull(318, "feat/gmail-attachment-limits"),
			// The id says #320, but #320's head is a different branch.
			320: mergedPull(320, "feat/unrelated"),
		},
		comments: map[int64][]github.IssueComment{},
	}
	engine := workflow.Engine{Store: store}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	merged, err := store.GetTask(ctx, "review-pr-318-c7af4d24")
	if err != nil || merged.State != string(workflow.TaskMerged) {
		t.Fatalf("review task = %+v, err=%v; want merged", merged, err)
	}
	other, err := store.GetTask(ctx, "review-pr-320-c7af4d24")
	if err != nil || other.State != string(workflow.TaskBlocked) {
		t.Fatalf("task with a mismatched head = %+v, err=%v; want untouched", other, err)
	}
}

// #2493: with more candidates than the per-poll lookup limit, the capped
// window advances by its whole size each POLL (a cursor persisted per repo),
// so every candidate is looked up within ceil(G/N) polls whatever the poll
// cadence. Ids are zero-padded so task order is numeric. Every candidate but
// the last stays open on GitHub, so the backlog keeps its size G and only the
// last one may move to merged. At a 2-minute cadence with G=40 a start derived
// from the clock never read candidates 21-40 (#2497 review).
func TestPollOnceReachesExternalMergeCandidatesPastTheLookupLimit(t *testing.T) {
	n := externalMergeReconcileLookupLimit
	for _, tc := range []struct {
		name    string
		total   int
		cadence time.Duration
	}{
		{"one_minute_G_2N_plus_5", 2*n + 5, time.Minute},
		{"two_minutes_G_2N", 2 * n, 2 * time.Minute},
		{"five_minutes_G_3N_plus_1", 3*n + 1, 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repo := github.Repository{Owner: "owner", Name: "repo"}
			store := testStore(t)
			pulls := map[int64]github.PullRequest{}
			for i := 1; i <= tc.total; i++ {
				pull := github.PullRequest{Number: int64(i), State: "open", HeadRef: fmt.Sprintf("b-%04d", i), BaseRef: "main", HeadSHA: "h"}
				if i == tc.total {
					pull = mergedPull(int64(i), fmt.Sprintf("b-%04d", i))
				}
				pulls[int64(i)] = pull
				if err := store.UpsertTask(ctx, db.Task{ID: fmt.Sprintf("review-pr-%04d-x", i), RepoFullName: repo.FullName(), GoalID: "local-review", State: string(workflow.TaskBlocked), Branch: fmt.Sprintf("b-%04d", i)}); err != nil {
					t.Fatal(err)
				}
			}
			client := &fakeGitHub{
				pullsByState:  map[string][]github.PullRequest{"open": nil, "closed": nil},
				pullsByNumber: pulls,
				comments:      map[int64][]github.IssueComment{},
			}
			engine := workflow.Engine{Store: store}
			clock := time.Date(2026, 11, 2, 19, 0, 0, 0, time.UTC)
			polls := (tc.total + n - 1) / n
			for poll := 0; poll < polls; poll++ {
				clock = clock.Add(tc.cadence)
				// A fresh Daemon per poll, as the supervisor builds one.
				daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine, Now: func() time.Time { return clock }}
				if err := daemon.PollOnce(ctx); err != nil {
					t.Fatalf("PollOnce: %v", err)
				}
			}
			task, err := store.GetTask(ctx, fmt.Sprintf("review-pr-%04d-x", tc.total))
			if err != nil || task.State != string(workflow.TaskMerged) {
				t.Fatalf("candidate %d of %d not reconciled within %d polls every %s: state %q err %v", tc.total, tc.total, polls, tc.cadence, task.State, err)
			}
		})
	}
}

func TestPollOnceReconcilesBranchlessQueuedMergeAsMerged(t *testing.T) {
	runBranchlessQueuedMergeTerminalPolls(t, mergedPull(1732, "task-1732"),
		workflow.TaskMerged, "merged", "pull_request_merged")
}

// A branchless review record holding a retained merge claim is parked blocked
// when its PR closes unmerged (releasing the claim), then retired to dismissed:
// a closed review has nothing left to unblock (#2668).
func TestPollOnceReconcilesBranchlessQueuedMergeAsClosedUnmerged(t *testing.T) {
	runBranchlessQueuedMergeTerminalPolls(t, github.PullRequest{
		Number: 1732, Title: "Review PR #1732", State: "closed",
		HeadRef: "task-1732", BaseRef: "main", HeadSHA: "queued-head",
	}, workflow.TaskDismissed, "closed", "pr_closed_unmerged")
}

func runBranchlessQueuedMergeTerminalPolls(t *testing.T, terminal github.PullRequest, wantTask workflow.TaskState, wantPRState, wantEvent string) {
	t.Helper()
	ctx := context.Background()
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	store := testStore(t)
	mergeable := true
	open := github.PullRequest{
		Number: 1732, Title: "Review PR #1732", State: "open",
		HeadRef: "task-1732", BaseRef: "main", HeadSHA: "queued-head",
		Mergeable: &mergeable,
	}
	taskID := "review-pr-1732-retained"
	workflowID := "gitmoot4/branchless-cleanup-1732"
	seedReadyBranchlessReviewTask(t, store, repo, taskID, open, open.HeadSHA)
	worktreePath := t.TempDir()
	if err := store.UpsertTask(ctx, db.Task{
		ID: taskID, RepoFullName: repo.FullName(), State: string(workflow.TaskReadyToMerge),
		WorktreePath: worktreePath,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name: "builder", Role: "implementer", Runtime: "codex", RuntimeRef: "last",
		RepoScope: repo.FullName(), Capabilities: []string{"implement"},
		AutonomyPolicy: "danger-full-access", HealthStatus: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo.FullName(), Number: open.Number,
		URL:        "https://github.com/gitmoot/gitmoot/pull/1732",
		HeadBranch: open.HeadRef, BaseBranch: open.BaseRef, HeadSHA: open.HeadSHA, State: "open",
	}); err != nil {
		t.Fatal(err)
	}
	implementPayload, err := json.Marshal(workflow.JobPayload{
		Repo: repo.FullName(), Branch: open.HeadRef, PullRequest: int(open.Number),
		HeadSHA: open.HeadSHA, TaskID: taskID, WorkflowID: workflowID,
		Result: &workflow.AgentResult{Decision: "implemented", Summary: "implemented"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID: "implement-1732", Agent: "builder", Type: "implement",
		State: string(workflow.JobSucceeded), Payload: string(implementPayload),
	}, db.JobEvent{Kind: string(workflow.JobSucceeded), Message: "done"}); err != nil {
		t.Fatal(err)
	}
	base := &fakeGitHub{
		pullsByState:  map[string][]github.PullRequest{"open": {open}, "closed": nil},
		pullsByNumber: map[int64]github.PullRequest{open.Number: open},
		comments:      map[int64][]github.IssueComment{open.Number: {}},
	}
	runner := &queuedPollMergeRunner{}
	client := &queuedMergePollGitHub{
		mergeGateRaceGitHub: &mergeGateRaceGitHub{
			fakeGitHub: base,
			checks: []github.PullRequestCheck{{
				Name: "ci", Bucket: "pass", State: "SUCCESS",
			}},
		},
		mergeClient: github.GhClient{Runner: runner},
	}
	postMergeGit := &canonicalPostMergeGit{}
	worktrees := &recordingWorktreeCleaner{}
	nextTasks := &recordingNextTaskEnqueuer{}
	gate := &workflow.PolicyMergeGate{
		AutoMerge: true, Store: store, GitHub: client, Git: postMergeGit,
		Worktrees: worktrees, NextTasks: nextTasks,
	}
	// #2004: the merge gate resolves a runtime FAMILY and fails closed when it
	// cannot. Seeded here rather than at testStore, because a package-wide seed
	// also registers agents for tests that model an ABSENT or unscoped one -
	// measured: it turned four unrelated poll tests red.
	dbtest.SeedGateFixtureAgent(t, store, "reviewer")
	engine := workflow.Engine{Store: store, MergeGate: gate, RequiredReviewers: []string{"reviewer"}}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("queued PollOnce: %v", err)
	}
	task, err := store.GetTask(ctx, taskID)
	if err != nil || task.State != string(workflow.TaskReadyToMerge) || task.Branch != "" {
		gateState, _ := store.GetMergeGate(ctx, repo.FullName(), open.Number)
		events, _ := store.ListTaskEvents(ctx, taskID)
		t.Fatalf("queued task = %+v err=%v gate=%+v events=%+v, want branchless ready_to_merge", task, err, gateState, events)
	}
	if len(client.merges) != 1 || runner.calls != 2 {
		t.Fatalf("queued production merge attempts=%d adapter calls=%d, want one command and one confirmation",
			len(client.merges), runner.calls)
	}
	queuedGate, err := store.GetMergeGate(ctx, repo.FullName(), open.Number)
	if err != nil || queuedGate.State != "pending" {
		t.Fatalf("queued merge gate = %+v err=%v, want pending", queuedGate, err)
	}
	writer, err := db.OpenAlreadyMigrated(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	changed, _, writeErr := writer.CompareAndSwapTaskState(ctx, taskID,
		string(workflow.TaskReadyToMerge), string(workflow.TaskDismissed))
	if writeErr == nil || changed || !strings.Contains(writeErr.Error(), "claimed for an external merge") {
		t.Fatalf("queued conflicting writer = changed %v err %v, want retained claim rejection", changed, writeErr)
	}

	base.pullsByState["open"] = nil
	base.pullsByState["closed"] = []github.PullRequest{terminal}
	base.pullsByNumber[terminal.Number] = terminal
	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("terminal PollOnce: %v", err)
	}
	task, err = store.GetTask(ctx, taskID)
	if err != nil || task.State != string(wantTask) || task.Branch != "" {
		t.Fatalf("terminal task = %+v err=%v, want branchless %s", task, err, wantTask)
	}
	pr, err := store.GetPullRequest(ctx, repo.FullName(), terminal.Number)
	if err != nil || pr.State != wantPRState || pr.HeadBranch != terminal.HeadRef {
		t.Fatalf("terminal PR mirror = %+v err=%v, want state %q branch %q", pr, err, wantPRState, terminal.HeadRef)
	}
	events, err := store.ListTaskEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	matches := 0
	for _, event := range events {
		if event.Kind == wantEvent {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("terminal task events = %+v, want one %q", events, wantEvent)
	}
	notes, err := store.ListWorkflowNotes(ctx, workflowID, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantNote := fmt.Sprintf("[auto:pr:%d:merged] PR #%d merged", terminal.Number, terminal.Number)
	if wantTask != workflow.TaskMerged {
		wantNote = fmt.Sprintf("[auto:pr:%d:closed] PR #%d closed without merging", terminal.Number, terminal.Number)
	}
	terminalNotes := 0
	for _, note := range notes {
		if note.Author == db.WorkflowAutoNoteAuthor && note.Body == wantNote {
			terminalNotes++
		}
	}
	if terminalNotes != 1 {
		t.Fatalf("terminal workflow notes = %+v, want one %q", notes, wantNote)
	}
	token, claimed, current, err := store.ClaimTaskState(ctx, taskID, string(wantTask),
		db.TaskStateClaimKindExternalMerge, time.Minute)
	if err != nil || !claimed || current != string(wantTask) {
		t.Fatalf("post-reconcile claim = token %q claimed %v current %q err %v, want resolved retained claim",
			token, claimed, current, err)
	}
	if err := store.ReleaseTaskStateClaim(ctx, taskID, token); err != nil {
		t.Fatal(err)
	}
	mergedOutcome := wantTask == workflow.TaskMerged
	terminalGate, err := store.GetMergeGate(ctx, repo.FullName(), terminal.Number)
	if err != nil {
		t.Fatal(err)
	}
	if mergedOutcome {
		if terminalGate.State != "merged" {
			t.Fatalf("terminal merge gate = %+v, want merged", terminalGate)
		}
		if task.WorktreePath != "" || len(worktrees.paths) != 1 || worktrees.paths[0] != worktreePath {
			t.Fatalf("merged worktree task=%+v removals=%v, want one canonical cleanup", task, worktrees.paths)
		}
		if len(postMergeGit.updates) != 1 || postMergeGit.updates[0] != "origin/main" {
			t.Fatalf("post-merge base updates = %v, want [origin/main]", postMergeGit.updates)
		}
		if len(nextTasks.taskIDs) != 1 || nextTasks.taskIDs[0] != taskID {
			t.Fatalf("post-merge continuations = %v, want [%s]", nextTasks.taskIDs, taskID)
		}
	} else {
		if terminalGate.State != "pending" {
			t.Fatalf("closed-unmerged merge gate = %+v, want retained pending history", terminalGate)
		}
		if task.WorktreePath != worktreePath || len(worktrees.paths) != 0 ||
			len(postMergeGit.updates) != 0 || len(nextTasks.taskIDs) != 0 {
			t.Fatalf("closed-unmerged cleanup task=%+v removals=%v updates=%v continuations=%v, want none",
				task, worktrees.paths, postMergeGit.updates, nextTasks.taskIDs)
		}
	}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("stable PollOnce: %v", err)
	}
	task, err = store.GetTask(ctx, taskID)
	if err != nil || task.State != string(wantTask) {
		t.Fatalf("stable task = %+v err=%v, want %s", task, err, wantTask)
	}
	stablePR, err := store.GetPullRequest(ctx, repo.FullName(), terminal.Number)
	if err != nil || stablePR.State != pr.State || stablePR.HeadBranch != pr.HeadBranch {
		t.Fatalf("stable PR mirror = %+v err=%v, want unchanged from %+v", stablePR, err, pr)
	}
	stableGate, err := store.GetMergeGate(ctx, repo.FullName(), terminal.Number)
	if err != nil || stableGate.State != terminalGate.State || stableGate.Reason != terminalGate.Reason {
		t.Fatalf("stable merge gate = %+v err=%v, want unchanged from %+v", stableGate, err, terminalGate)
	}
	stableEvents, err := store.ListTaskEvents(ctx, taskID)
	if err != nil || len(stableEvents) != len(events) {
		t.Fatalf("stable task events = %+v err=%v, want %d events", stableEvents, err, len(events))
	}
	stableNotes, err := store.ListWorkflowNotes(ctx, workflowID, 0)
	if err != nil || !reflect.DeepEqual(stableNotes, notes) {
		t.Fatalf("stable workflow notes = %+v err=%v, want unchanged from %+v", stableNotes, err, notes)
	}
	wantCleanupCount := 0
	if mergedOutcome {
		wantCleanupCount = 1
	}
	if len(worktrees.paths) != wantCleanupCount || len(postMergeGit.updates) != wantCleanupCount ||
		len(nextTasks.taskIDs) != wantCleanupCount {
		t.Fatalf("stable cleanup removals=%v updates=%v continuations=%v, want count %d",
			worktrees.paths, postMergeGit.updates, nextTasks.taskIDs, wantCleanupCount)
	}
	if len(client.merges) != 1 || runner.calls != 2 {
		t.Fatalf("stable production merge attempts=%d adapter calls=%d, want one merge command total",
			len(client.merges), runner.calls)
	}
}

type canonicalPostMergeGit struct {
	updates []string
}

func (*canonicalPostMergeGit) WorktreeClean(context.Context) (bool, error) {
	return true, nil
}

func (g *canonicalPostMergeGit) UpdateBase(_ context.Context, remote, branch string) error {
	g.updates = append(g.updates, remote+"/"+branch)
	return nil
}

type recordingWorktreeCleaner struct {
	paths []string
}

func (c *recordingWorktreeCleaner) RemoveWorktree(_ context.Context, path string) error {
	c.paths = append(c.paths, path)
	return nil
}

type recordingNextTaskEnqueuer struct {
	taskIDs []string
}

func (e *recordingNextTaskEnqueuer) EnqueueNextTask(_ context.Context, completedTaskID string) error {
	e.taskIDs = append(e.taskIDs, completedTaskID)
	return nil
}

type queuedMergePollGitHub struct {
	*mergeGateRaceGitHub
	mergeClient github.GhClient
}

func (g *queuedMergePollGitHub) MergePullRequest(ctx context.Context, input github.MergePullRequestInput) (github.MergeResult, error) {
	g.merges = append(g.merges, input)
	return g.mergeClient.MergePullRequest(ctx, input)
}

type queuedPollMergeRunner struct {
	calls int
}

func (r *queuedPollMergeRunner) Run(_ context.Context, _ string, _ string, _ ...string) (subprocess.Result, error) {
	r.calls++
	switch r.calls {
	case 1:
		return subprocess.Result{Stdout: "queued"}, nil
	case 2:
		return subprocess.Result{Stdout: `{"number":1732,"title":"Review PR #1732","state":"open","html_url":"https://github.com/gitmoot/gitmoot/pull/1732","head":{"ref":"task-1732","sha":"queued-head"},"base":{"ref":"main"}}`}, nil
	default:
		return subprocess.Result{}, fmt.Errorf("unexpected queued merge adapter call %d", r.calls)
	}
}

func (*queuedPollMergeRunner) LookPath(file string) (string, error) {
	return file, nil
}

func TestExternalMergeReconcileCapsTargetedLookupsPerTick(t *testing.T) {
	ctx := context.Background()
	repo := github.Repository{Owner: "owner", Name: "repo"}
	store := testStore(t)
	client := &fakeGitHub{
		pullsByState:  map[string][]github.PullRequest{"open": nil, "closed": nil},
		pullsByNumber: map[int64]github.PullRequest{},
		comments:      map[int64][]github.IssueComment{},
	}
	for i := 1; i <= externalMergeReconcileLookupLimit+5; i++ {
		id := fmt.Sprintf("task-%02d", i)
		branch := fmt.Sprintf("feature/%02d", i)
		seedExternalMergeTask(t, store, repo, id, branch, workflow.TaskPullRequestOpen, int64(i))
		client.pullsByNumber[int64(i)] = mergedPull(int64(i), branch)
	}
	engine := workflow.Engine{Store: store}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(client.getPullRequestCalls) != externalMergeReconcileLookupLimit {
		t.Fatalf("GetPullRequest calls = %d (%v), want cap %d", len(client.getPullRequestCalls), client.getPullRequestCalls, externalMergeReconcileLookupLimit)
	}
	merged := 0
	for i := 1; i <= externalMergeReconcileLookupLimit+5; i++ {
		task, err := store.GetTask(ctx, fmt.Sprintf("task-%02d", i))
		if err != nil {
			t.Fatalf("GetTask(%d): %v", i, err)
		}
		if task.State == string(workflow.TaskMerged) {
			merged++
		}
	}
	if merged != externalMergeReconcileLookupLimit {
		t.Fatalf("merged tasks = %d, want %d", merged, externalMergeReconcileLookupLimit)
	}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	if len(client.getPullRequestCalls) != externalMergeReconcileLookupLimit+5 {
		t.Fatalf("GetPullRequest calls after second tick = %d (%v), want %d", len(client.getPullRequestCalls), client.getPullRequestCalls, externalMergeReconcileLookupLimit+5)
	}
	for i := 1; i <= externalMergeReconcileLookupLimit+5; i++ {
		task, err := store.GetTask(ctx, fmt.Sprintf("task-%02d", i))
		if err != nil || task.State != string(workflow.TaskMerged) {
			t.Fatalf("task %d after second tick = %+v, err=%v; want merged", i, task, err)
		}
	}
}

func seedExternalMergeTask(t *testing.T, store *db.Store, repo github.Repository, id, branch string, state workflow.TaskState, number int64) {
	t.Helper()
	ctx := context.Background()
	if err := store.UpsertTask(ctx, db.Task{ID: id, RepoFullName: repo.FullName(), GoalID: "goal-1", Title: id, State: string(state), Branch: branch}); err != nil {
		t.Fatalf("UpsertTask(%s): %v", id, err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo.FullName(), Number: number, URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo.FullName(), number),
		HeadBranch: branch, BaseBranch: "main", HeadSHA: fmt.Sprintf("head-%d", number), State: "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest(%d): %v", number, err)
	}
}

func mergedPull(number int64, branch string) github.PullRequest {
	return github.PullRequest{Number: number, State: "closed", Merged: true, MergedAt: "2026-07-13T00:00:00Z", HeadRef: branch, BaseRef: "main", HeadSHA: fmt.Sprintf("head-%d", number)}
}

func assertExternalMergeState(t *testing.T, store *db.Store, repo, taskID string, number int64, taskState workflow.TaskState, prState string) {
	t.Helper()
	task, err := store.GetTask(context.Background(), taskID)
	if err != nil || task.State != string(taskState) {
		t.Fatalf("task %s = %+v, err=%v; want state %s", taskID, task, err, taskState)
	}
	pr, err := store.GetPullRequest(context.Background(), repo, number)
	if err != nil || pr.State != prState {
		t.Fatalf("PR #%d = %+v, err=%v; want state %s", number, pr, err, prState)
	}
}

// TestPollOnceRetiresClosedUnmergedReviewRecords covers #2668 at the poll: a
// review record whose PR closed unmerged is retired to dismissed whether it is
// already blocked with a branch, or branchless; one whose review job is still
// live is parked blocked and retires on a later poll once the job settles.
func TestPollOnceRetiresClosedUnmergedReviewRecords(t *testing.T) {
	tests := []struct {
		name    string
		state   workflow.TaskState
		branch  string
		liveJob bool
		// noStoredRow leaves no local PR mirror row, so the closed-list pass
		// cannot reach the task and only this pass can settle it (#2787).
		noStoredRow bool
	}{
		{name: "blocked with a branch", state: workflow.TaskBlocked, branch: "feature/seven"},
		{name: "branchless reviewing", state: workflow.TaskReviewing},
		{name: "reviewing while its job is live", state: workflow.TaskReviewing, branch: "feature/seven", liveJob: true},
		{name: "changes_requested with a branch and no stored PR row", state: workflow.TaskChangesRequested, branch: "feature/seven", noStoredRow: true},
		{name: "ready_to_merge with a branch and no stored PR row", state: workflow.TaskReadyToMerge, branch: "feature/seven", noStoredRow: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			repo := github.Repository{Owner: "owner", Name: "repo"}
			store := testStore(t)
			const taskID = "review-pr-7-0a1b2c3d"
			if err := store.UpsertTask(ctx, db.Task{ID: taskID, RepoFullName: repo.FullName(), GoalID: "local-review",
				Title: "Review PR #7", State: string(test.state), Branch: test.branch}); err != nil {
				t.Fatal(err)
			}
			if test.branch != "" && !test.noStoredRow {
				if err := store.UpsertPullRequest(ctx, db.PullRequest{RepoFullName: repo.FullName(), Number: 7,
					HeadBranch: test.branch, BaseBranch: "main", HeadSHA: "head-7", State: "open"}); err != nil {
					t.Fatal(err)
				}
			}
			if test.liveJob {
				if err := store.CreateJob(ctx, db.Job{ID: "review-job-7", Agent: "reviewer", Type: "review", State: string(workflow.JobRunning),
					Payload: `{"repo":"owner/repo","pull_request":7,"task_id":"` + taskID + `"}`}); err != nil {
					t.Fatal(err)
				}
			}
			closed := github.PullRequest{Number: 7, State: "closed", HeadRef: "feature/seven", BaseRef: "main", HeadSHA: "head-7"}
			client := &fakeGitHub{
				pullsByState:  map[string][]github.PullRequest{"open": nil, "closed": {closed}},
				pullsByNumber: map[int64]github.PullRequest{7: closed},
				comments:      map[int64][]github.IssueComment{},
			}
			engine := workflow.Engine{Store: store}
			daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

			if err := daemon.PollOnce(ctx); err != nil {
				t.Fatalf("PollOnce: %v", err)
			}
			if test.liveJob {
				assertExternalMergeState(t, store, repo.FullName(), taskID, 7, workflow.TaskBlocked, "closed")
				if err := store.UpdateJobState(ctx, "review-job-7", string(workflow.JobSucceeded)); err != nil {
					t.Fatal(err)
				}
				if err := daemon.PollOnce(ctx); err != nil {
					t.Fatalf("PollOnce after the job settled: %v", err)
				}
			}
			assertExternalMergeState(t, store, repo.FullName(), taskID, 7, workflow.TaskDismissed, "closed")
		})
	}
}

// TestPollOnceSettlesMergedReviewRecordReopenedAfterTerminalEffects covers #2787:
// a review that finished after the merge wrote changes_requested over the merged
// record, and its terminal reconciliation was already complete, so every later
// poll fetched the PR and skipped it. The poll restores merged with a state CAS
// alone: terminal effects (worktree cleanup) already ran and are not replayed,
// and a ready_to_merge owner stays with the ready-to-merge paths.
func TestPollOnceSettlesMergedReviewRecordReopenedAfterTerminalEffects(t *testing.T) {
	tests := []struct {
		name  string
		state workflow.TaskState
		want  workflow.TaskState
	}{
		{name: "changes_requested is restored", state: workflow.TaskChangesRequested, want: workflow.TaskMerged},
		{name: "reviewing is restored", state: workflow.TaskReviewing, want: workflow.TaskMerged},
		{name: "ready_to_merge is left alone", state: workflow.TaskReadyToMerge, want: workflow.TaskReadyToMerge},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			repo := github.Repository{Owner: "owner", Name: "repo"}
			store := testStore(t)
			const taskID, worktree = "review-pr-9-704c8de6", "/worktrees/review-nine"
			if err := store.UpsertTask(ctx, db.Task{ID: taskID, RepoFullName: repo.FullName(), GoalID: "local-review",
				Title: "Review PR #9", State: string(test.state), Branch: "feature/nine", WorktreePath: worktree}); err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertPullRequest(ctx, db.PullRequest{RepoFullName: repo.FullName(), Number: 9,
				HeadBranch: "feature/nine", BaseBranch: "main", HeadSHA: "head-9", State: "merged"}); err != nil {
				t.Fatal(err)
			}
			reconciliation, err := store.BeginPullRequestTerminalReconciliation(ctx, db.PullRequestTerminalReconciliation{
				RepoFullName: repo.FullName(), PullRequest: 9, HeadSHA: "head-9", OwnerTaskID: taskID,
			}, []string{taskID})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CompletePullRequestTerminalEffects(ctx, reconciliation); err != nil {
				t.Fatal(err)
			}
			client := &fakeGitHub{
				pullsByState:  map[string][]github.PullRequest{"open": nil, "closed": nil},
				pullsByNumber: map[int64]github.PullRequest{9: mergedPull(9, "feature/nine")},
				comments:      map[int64][]github.IssueComment{},
			}
			engine := workflow.Engine{Store: store}
			daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

			if err := daemon.PollOnce(ctx); err != nil {
				t.Fatalf("PollOnce: %v", err)
			}
			task, err := store.GetTask(ctx, taskID)
			if err != nil {
				t.Fatal(err)
			}
			if task.State != string(test.want) {
				t.Fatalf("task state = %q, want %s", task.State, test.want)
			}
			if task.WorktreePath != worktree {
				t.Fatalf("worktree path = %q, want %q kept: completed terminal effects must not be replayed", task.WorktreePath, worktree)
			}
		})
	}
}

// TestPollOnceDoesNotRetireOpenReviewRecordThroughClosedSibling covers #2787: the
// branch's stored mirror is its highest-numbered PR, so a review record for open
// #7 that shares a branch with closed-unmerged #8 must be read by its own pinned
// number, not retired because #8 closed.
func TestPollOnceDoesNotRetireOpenReviewRecordThroughClosedSibling(t *testing.T) {
	ctx := context.Background()
	repo := github.Repository{Owner: "owner", Name: "repo"}
	store := testStore(t)
	const taskID, branch = "review-pr-7-0a1b2c3d", "feature/shared"
	if err := store.UpsertTask(ctx, db.Task{ID: taskID, RepoFullName: repo.FullName(), GoalID: "local-review",
		Title: "Review PR #7", State: string(workflow.TaskChangesRequested), Branch: branch}); err != nil {
		t.Fatal(err)
	}
	for _, number := range []int64{7, 8} {
		if err := store.UpsertPullRequest(ctx, db.PullRequest{RepoFullName: repo.FullName(), Number: number,
			HeadBranch: branch, BaseBranch: "main", HeadSHA: "head-shared", State: "open"}); err != nil {
			t.Fatal(err)
		}
	}
	closed := github.PullRequest{Number: 8, State: "closed", HeadRef: branch, BaseRef: "main", HeadSHA: "head-shared"}
	open := github.PullRequest{Number: 7, State: "open", HeadRef: branch, BaseRef: "main", HeadSHA: "head-shared"}
	client := &fakeGitHub{
		pullsByState:  map[string][]github.PullRequest{"open": {open}, "closed": {closed}},
		pullsByNumber: map[int64]github.PullRequest{7: open, 8: closed},
		comments:      map[int64][]github.IssueComment{},
	}
	engine := workflow.Engine{Store: store}
	daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}

	if err := daemon.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	task, err := store.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if workflow.IsDisposedTaskState(task.State) || task.State == string(workflow.TaskBlocked) {
		t.Fatalf("review record for open PR #7 = %q; a closed sibling #8 must not retire it", task.State)
	}
}
