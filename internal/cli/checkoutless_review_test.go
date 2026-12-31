package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const checkoutlessHead = "0123456789abcdef0123456789abcdef01234567"

type lifecycleForge struct {
	t        *testing.T
	response map[string]any
	calls    int
	queries  []string
	during   func()
	err      error
}

func (f *lifecycleForge) LookPath(string) (string, error) { return "/usr/bin/gh", nil }
func (f *lifecycleForge) Run(_ context.Context, dir, cmd string, args ...string) (subprocess.Result, error) {
	if dir != "" || cmd != "gh" || len(args) < 4 || args[0] != "api" || args[1] != "graphql" || !slices.Contains(args, "owner=owner") || !slices.Contains(args, "name=repo") {
		f.t.Fatalf("unexpected checkout or command %q %s %v", dir, cmd, args)
	}
	f.calls++
	f.queries = append(f.queries, args[3])
	if f.during != nil {
		f.during()
	}
	out, err := json.Marshal(f.response)
	if err != nil {
		f.t.Fatal(err)
	}
	return subprocess.Result{Stdout: string(out)}, f.err
}
func lifecyclePoller(t *testing.T) (*db.Store, registeredRepoPoller, *lifecycleForge, map[string]any) {
	t.Helper()
	s := daemonWorkerStore(t)
	if err := s.UpsertRepo(t.Context(), db.Repo{Owner: "owner", Name: "repo"}); err != nil {
		t.Fatal(err)
	}
	p := defaultRegisteredRepoPoller(s, 1, false, io.Discard, "", "")
	r := map[string]any{"nameWithOwner": "owner/repo"}
	f := &lifecycleForge{t: t, response: map[string]any{"data": map[string]any{"repository": r}}}
	p.GitHubClient = func(dir string) github.Client { return github.NewClientWithRunner(dir, f) }
	p.WorkflowFactory = func(*db.Store, github.Client, string) *workflow.Engine {
		t.Fatal("checkoutless poll constructed workflow engine")
		return nil
	}
	return s, p, f, r
}
func pollLifecycle(t *testing.T, p registeredRepoPoller) {
	t.Helper()
	r, err := p.Store.GetRepo(t.Context(), "owner/repo")
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.pollRepo(t.Context(), r, time.Now().UTC())
	if err != nil || !strings.HasPrefix(result.LastError, "registered repo has no checkout path") {
		t.Fatalf("lost checkout diagnostic: %+v %v", result, err)
	}
}
func lifecyclePR(n int, state string) map[string]any {
	return map[string]any{"number": n, "state": state, "merged": state == "MERGED", "isDraft": false, "headRefName": fmt.Sprintf("feature-%d", n), "headRefOid": checkoutlessHead, "headRepository": map[string]string{"nameWithOwner": "owner/repo"}}
}
func lifecycleTask(t *testing.T, s *db.Store, n int, state workflow.TaskState, branch bool) db.Task {
	t.Helper()
	task := db.Task{ID: fmt.Sprintf("review-pr-%d-abc", n), RepoFullName: "owner/repo", GoalID: workflow.LocalReviewGoalID, State: string(state), Title: "Review"}
	if branch {
		task.Branch = fmt.Sprintf("feature-%d", n)
	}
	if err := s.UpsertTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	return task
}
func lifecycleJob(t *testing.T, s *db.Store, task db.Task, id, state, head, decision string, markers ...string) db.Job {
	t.Helper()
	n, ok := workflow.ReviewRecordPRNumber(task.ID)
	if !ok {
		t.Fatal(task.ID)
	}
	p := workflow.JobPayload{TaskID: task.ID, Repo: task.RepoFullName, PullRequest: int(n), Branch: fmt.Sprintf("feature-%d", n), HeadSHA: head, ReviewPurpose: "code"}
	if decision != "" {
		p.Result = &workflow.AgentResult{Decision: decision, Summary: "review outcome", TestsRun: []string{"go test ./internal/db"}}
		if decision == "changes_requested" {
			p.Result.Severity = "P1"
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	j := db.Job{ID: id, Type: "review", Agent: id, State: state, Payload: string(raw)}
	if err := s.CreateJob(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	for _, kind := range markers {
		if err := s.AddJobEvent(t.Context(), db.JobEvent{JobID: id, Kind: kind}); err != nil {
			t.Fatal(err)
		}
	}
	return j
}
func requireLifecycleState(t *testing.T, s *db.Store, task db.Task, want workflow.TaskState) {
	t.Helper()
	got, err := s.GetTask(t.Context(), task.ID)
	if err != nil || got.State != string(want) {
		t.Fatalf("%s: state %q, want %q (err %v)", task.ID, got.State, want, err)
	}
}

func TestCheckoutlessReviewTerminalAndAlerts(t *testing.T) {
	ctx := t.Context()
	s, p, f, r := lifecyclePoller(t)
	merged := lifecycleTask(t, s, 7, workflow.TaskBlocked, true)
	closed := lifecycleTask(t, s, 8, workflow.TaskBlocked, true)
	unknown := lifecycleTask(t, s, 9, workflow.TaskBlocked, false)
	for i, task := range []db.Task{merged, closed, unknown} {
		lifecycleJob(t, s, task, fmt.Sprintf("r%d", i), "succeeded", checkoutlessHead, "approved", "advance_completed")
	}
	r["p7"] = lifecyclePR(7, "MERGED")
	r["p8"] = lifecyclePR(8, "CLOSED")
	r["p9"] = nil
	f.response["errors"] = []any{map[string]any{"type": "NOT_FOUND", "path": []string{"repository", "p9"}}}
	f.err = errors.New("exit status 1")
	pollLifecycle(t, p)
	requireLifecycleState(t, s, merged, workflow.TaskMerged)
	requireLifecycleState(t, s, closed, workflow.TaskDismissed)
	requireLifecycleState(t, s, unknown, workflow.TaskBlocked)
	sink := &recordingSink{}
	if err := evaluateBlockedTaskEpisodes(ctx, s, sink, "owner/repo", time.Hour, io.Discard, time.Now().UTC().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	alerts := sink.byType(events.EventJobBlocked)
	if len(alerts) != 1 || alerts[0].JobID != unknown.ID || strings.Contains(alerts[0].Detail, merged.ID) || strings.Contains(alerts[0].Detail, closed.ID) {
		t.Fatalf("alerts: %+v", alerts)
	}
	pollLifecycle(t, p)
	if f.calls != 2 || strings.Contains(f.queries[1], "number:7)") || strings.Contains(f.queries[1], "number:8)") {
		t.Fatalf("retired PRs polled again: %v", f.queries)
	}
	repo := github.Repository{Owner: "owner", Name: "repo"}
	req, err := prepareLocalReviewTask(ctx, s, repo, localAgentDispatchRequest{PullRequest: 8, Branch: closed.Branch, HeadSHA: checkoutlessHead})
	if err != nil || req.TaskID == closed.ID || db.TaskSuccessorRoot(req.TaskID) != closed.ID {
		t.Fatalf("reopen: %s %v", req.TaskID, err)
	}
	req, err = prepareLocalReviewTask(ctx, s, repo, localAgentDispatchRequest{PullRequest: 17, Branch: merged.Branch, HeadSHA: checkoutlessHead})
	if n, ok := workflow.ReviewRecordPRNumber(req.TaskID); err != nil || !ok || n != 17 {
		t.Fatalf("reused branch: %s %v", req.TaskID, err)
	}
	requireLifecycleState(t, s, merged, workflow.TaskMerged)
}

func TestCheckoutlessReviewSupersedingApproval(t *testing.T) {
	for _, tc := range []string{"tested", "delayed cleanup", "padded summary", "different reason", "prior block", "later job", "stale", "objection", "manual block", "older approval", "draft", "other purpose", "untested", "reblocked"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			s, p, f, r := lifecyclePoller(t)
			task := lifecycleTask(t, s, 7, workflow.TaskBlocked, false)
			kind := "workflow_blocked"
			if tc == "manual block" {
				kind = "merge_gate_blocked"
			}
			reason := "review outcome"
			if tc == "padded summary" {
				reason = " review outcome \n"
			} else if tc == "different reason" {
				reason = "access denied"
			}
			if err := s.AddTaskEvent(ctx, db.TaskEvent{TaskID: task.ID, FromState: "reviewing", ToState: "blocked", Kind: kind, Reason: reason}); err != nil {
				t.Fatal(err)
			}
			old := strings.Repeat("a", 40)
			lifecycleJob(t, s, task, "first", "cancelled", old, "blocked", "advance_blocked")
			if _, err := prepareLocalReviewTask(ctx, s, github.Repository{Owner: "owner", Name: "repo"}, localAgentDispatchRequest{TaskID: task.ID, PullRequest: 7, HeadSHA: checkoutlessHead}); err != nil {
				t.Fatal(err)
			}
			requireLifecycleState(t, s, task, workflow.TaskBlocked)
			head := checkoutlessHead
			if tc == "stale" {
				head = old
			}
			lifecycleJob(t, s, task, "later", "succeeded", head, "approved", "advance_completed")
			if tc == "objection" {
				lifecycleJob(t, s, task, "peer", "succeeded", head, "changes_requested", "advance_completed")
			}
			raw, err := sql.Open("sqlite", s.DatabasePath())
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if tc == "padded summary" {
				if _, err := raw.ExecContext(ctx, `UPDATE jobs SET payload=json_set(payload,'$.result.summary',?) WHERE id='first'`, reason); err != nil {
					t.Fatal(err)
				}
			}
			for _, q := range []string{`UPDATE task_events SET created_at='2025-01-01 00:00:00'`, `UPDATE job_events SET created_at='2025-01-01 00:00:00' WHERE job_id='first'`, `UPDATE jobs SET created_at='2024-12-31 23:59:00' WHERE id='first'`} {
				if _, err := raw.ExecContext(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			if q := map[string]string{
				"delayed cleanup": `UPDATE job_events SET created_at='2025-01-01 00:00:02' WHERE job_id='first'`,
				"prior block":     `UPDATE job_events SET created_at='2024-12-31 23:59:59' WHERE job_id='first'`,
				"later job":       `UPDATE jobs SET created_at='2025-01-01 00:00:01' WHERE id='first'`,
				"older approval":  `UPDATE jobs SET created_at='2024-12-31 23:59:59' WHERE id='later'`,
				"other purpose":   `UPDATE jobs SET payload=json_set(payload,'$.review_purpose','audit') WHERE id='later'`,
				"untested":        `UPDATE jobs SET payload=json_remove(payload,'$.result.tests_run') WHERE id='later'`,
			}[tc]; q != "" {
				if _, err := raw.ExecContext(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			pr := lifecyclePR(7, "OPEN")
			pr["isDraft"] = tc == "draft"
			r["p7"] = pr
			if tc == "reblocked" {
				f.during = func() {
					if err := s.AddTaskEvent(ctx, db.TaskEvent{TaskID: task.ID, Kind: "manual", FromState: "blocked", ToState: "blocked"}); err != nil {
						t.Fatal(err)
					}
				}
			}
			pollLifecycle(t, p)
			want := workflow.TaskBlocked
			if tc == "tested" || tc == "delayed cleanup" || tc == "padded summary" {
				want = workflow.TaskAwaitingHumanMerge
			}
			requireLifecycleState(t, s, task, want)
		})
	}
}

func TestCheckoutlessReviewRetrySettlement(t *testing.T) {
	for _, tc := range []struct {
		name, terminal string
		findings       bool
		want           workflow.TaskState
	}{
		{"clean merge", "MERGED", false, workflow.TaskMerged},
		{"clean close", "CLOSED", false, workflow.TaskDismissed},
		{"recorded", "MERGED", true, workflow.TaskMerged},
		{"worker refresh", "CLOSED", true, workflow.TaskDismissed},
		{"reset retry", "MERGED", false, workflow.TaskMerged},
		{"unsettled retry", "MERGED", false, workflow.TaskChangesRequested},
		{"missing ledger", "MERGED", true, workflow.TaskChangesRequested},
		{"wrong ledger", "CLOSED", true, workflow.TaskChangesRequested},
		{"other retry", "MERGED", false, workflow.TaskChangesRequested},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, p, _, r := lifecyclePoller(t)
			seedDaemonWorkerAgent(t, s, "reviewer", runtime.ShellRuntime, "unused", []string{"review"}, "owner/repo")
			task := lifecycleTask(t, s, 7, workflow.TaskChangesRequested, true)
			enqueueDaemonWorkerJob(t, s, workflow.JobRequest{ID: "review", Agent: "reviewer", Action: "review", Repo: task.RepoFullName,
				Branch: task.Branch, TaskID: task.ID, GoalID: task.GoalID, PullRequest: 7, HeadSHA: checkoutlessHead})
			a, err := s.GetAgent(ctx, "reviewer")
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "reset retry" || tc.name == "unsettled retry" {
				for _, kind := range []string{"advance_started", "advance_retry", "retry_queued"} {
					if kind == "retry_queued" && tc.name == "unsettled retry" {
						break
					}
					if err := s.AddJobEvent(ctx, db.JobEvent{JobID: "review", Kind: kind, Message: "database is locked"}); err != nil {
						t.Fatal(err)
					}
				}
			}
			findings := "[]"
			if tc.findings {
				findings = `[{"severity":"P3","title":"missing example","detail":"show the command","file":"example.go","line":2}]`
			}
			adapter := &cliWorkerFakeAdapter{output: `{"gitmoot_result":{"decision":"approved","summary":"tested","findings":` + findings + `,"changes_made":[],"tests_run":["go test ./internal/db"],"needs":[]}}`}
			engine := workflow.Engine{Store: s, MergeGate: &cliWorkerFakeMergeGate{}}
			_, advanceErr := engine.RunJob(ctx, "review", runtimeAgent(a), adapter)
			var advance workflow.AdvanceError
			if !errors.As(advanceErr, &advance) || !strings.Contains(advanceErr.Error(), "review approval held") {
				t.Fatalf("expected unobserved head hold, got %v", advanceErr)
			}
			j, err := s.GetJob(ctx, "review")
			if err != nil || j.State != "succeeded" {
				t.Fatalf("delivery: %s %v", j.State, err)
			}
			worker := defaultJobWorker(s, io.Discard)
			if err := worker.handleRunJobError(ctx, j.ID, observedJobLifecycle(j), advanceErr); err != nil {
				t.Fatal(err)
			}
			if err := worker.advanceJob(ctx, j); err != nil {
				t.Fatal(err)
			}
			if pending, err := worker.jobNeedsAdvanceRetry(ctx, j.ID); err != nil || !pending {
				t.Fatalf("missing checkout retry: %t %v", pending, err)
			}
			r["p7"] = lifecyclePR(7, "OPEN")
			pollLifecycle(t, p)
			requireLifecycleState(t, s, task, workflow.TaskChangesRequested)
			if q := map[string]string{
				"worker refresh": `UPDATE job_events SET message='old preflight diagnostic' WHERE kind='advance_retry'`,
				"missing ledger": `DELETE FROM job_events WHERE kind='findings_ledger_done'`,
				"wrong ledger":   `UPDATE job_events SET message='previous result' WHERE kind='findings_ledger_done'`,
				"other retry":    `UPDATE job_events SET message='pending repository operation' WHERE kind='advance_retry'`,
			}[tc.name]; q != "" {
				raw, err := sql.Open("sqlite", s.DatabasePath())
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
				res, err := raw.ExecContext(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				if count, err := res.RowsAffected(); err != nil || count != 1 {
					t.Fatalf("fault injection: %d %v", count, err)
				}
			}
			if tc.name == "worker refresh" {
				if err := worker.advanceJob(ctx, j); err != nil {
					t.Fatal(err)
				}
			}
			r["p7"] = lifecyclePR(7, tc.terminal)
			pollLifecycle(t, p)
			requireLifecycleState(t, s, task, tc.want)
			if pending, err := s.JobIDsWithPendingAdvanceRetry(ctx); err != nil || slices.Contains(pending, j.ID) != (tc.want == workflow.TaskChangesRequested) {
				t.Fatalf("retry settlement: %v %v", pending, err)
			}
			got, err := s.GetJob(ctx, j.ID)
			if err != nil || got.State != "succeeded" || got.Payload != j.Payload {
				t.Fatalf("review verdict changed: %s %v", got.State, err)
			}
		})
	}
}

func TestCheckoutlessReviewBoundedAndRotating(t *testing.T) {
	s, p, f, r := lifecyclePoller(t)
	for i := 100; i <= 200; i++ {
		task := lifecycleTask(t, s, i, workflow.TaskReviewing, false)
		if i == 200 {
			lifecycleJob(t, s, task, "tail", "succeeded", checkoutlessHead, "approved", "advance_completed")
			r["p200"] = lifecyclePR(200, "MERGED")
		}
	}
	pollLifecycle(t, p)
	pollLifecycle(t, p)
	if len(f.queries) != 2 || strings.Count(f.queries[0], ":pullRequest(") != 100 || strings.Count(f.queries[1], ":pullRequest(") != 1 || !strings.Contains(f.queries[1], "number:200)") {
		t.Fatalf("unbounded or starved queries: %v", f.queries)
	}
	requireLifecycleState(t, s, db.Task{ID: "review-pr-200-abc"}, workflow.TaskMerged)
}

func TestCheckoutlessReviewGuards(t *testing.T) {
	for _, tc := range []string{"unavailable", "unknown", "wrong PR", "fork", "wrong branch", "inconsistent", "active", "queued during read", "pending", "dismissed", "dismiss during read", "claimed", "worktree", "implementation", "dry run", "recovery", "missing directory"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			s, p, f, r := lifecyclePoller(t)
			task := lifecycleTask(t, s, 7, workflow.TaskBlocked, true)
			pr := lifecyclePR(7, "MERGED")
			r["p7"] = pr
			want := workflow.TaskBlocked
			skip := false
			lifecycleJob(t, s, task, "review", "succeeded", checkoutlessHead, "approved", "advance_completed")
			switch tc {
			case "unavailable":
				f.err = errors.New("unavailable")
			case "unknown":
				delete(pr, "merged")
			case "wrong PR":
				pr["number"] = 8
			case "fork":
				pr["headRepository"] = map[string]string{"nameWithOwner": "fork/repo"}
			case "wrong branch":
				pr["headRefName"] = "Feature-7"
			case "inconsistent":
				pr["state"] = "CLOSED"
			case "active":
				lifecycleJob(t, s, task, "active", "running", checkoutlessHead, "")
			case "queued during read":
				f.during = func() { lifecycleJob(t, s, task, "active", "queued", checkoutlessHead, "") }
			case "pending":
				lifecycleJob(t, s, task, "pending", "succeeded", checkoutlessHead, "approved", "advance_started", "advance_retry")
			case "claimed":
				if _, claimed, _, err := s.ClaimTaskState(ctx, task.ID, task.State, db.TaskStateClaimKindExternalMerge, time.Hour); err != nil || !claimed {
					t.Fatalf("claim %t %v", claimed, err)
				}
			case "dismissed", "dismiss during read":
				want = workflow.TaskDismissed
				dismiss := func() {
					if ok, _, err := s.TransitionTaskStateWithEvent(ctx, task.ID, []string{"blocked"}, "dismissed", "task_dismissed_manual", "operator"); err != nil || !ok {
						t.Fatalf("dismiss: %t %v", ok, err)
					}
				}
				if tc == "dismissed" {
					dismiss()
					skip = true
				} else {
					f.during = dismiss
				}
			case "worktree", "implementation":
				if tc == "worktree" {
					task.WorktreePath = t.TempDir()
				} else {
					task.GoalID = "implementation"
				}
				if err := s.UpsertTask(ctx, task); err != nil {
					t.Fatal(err)
				}
				skip = true
			case "dry run":
				p.DryRun = true
				skip = true
			case "recovery":
				p.RecoveryOnly = true
				skip = true
			case "missing directory":
				if err := s.UpsertRepo(ctx, db.Repo{Owner: "owner", Name: "repo", CheckoutPath: t.TempDir() + "/gone"}); err != nil {
					t.Fatal(err)
				}
				skip = true
			}
			if tc == "missing directory" {
				repo, err := s.GetRepo(ctx, "owner/repo")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := p.pollRepo(ctx, repo, time.Now()); err != nil {
					t.Fatal(err)
				}
			} else {
				pollLifecycle(t, p)
			}
			requireLifecycleState(t, s, task, want)
			if skip && f.calls != 0 || !skip && f.calls != 1 {
				t.Fatalf("forge calls: %d", f.calls)
			}
			if want == workflow.TaskDismissed {
				if _, err := prepareLocalReviewTask(ctx, s, github.Repository{Owner: "owner", Name: "repo"}, localAgentDispatchRequest{PullRequest: 7, Branch: task.Branch, HeadSHA: checkoutlessHead}); err == nil {
					t.Fatal("manual dismissal reopened")
				}
			}
		})
	}
}
