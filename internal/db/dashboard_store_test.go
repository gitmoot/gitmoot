package db

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestDashboardChangeCursor(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()

	events, notes, taskEvents, err := store.DashboardChangeCursor(ctx)
	if err != nil {
		t.Fatalf("DashboardChangeCursor(empty): %v", err)
	}
	if events != 0 || notes != 0 || taskEvents != 0 {
		t.Fatalf("empty cursor = %d.%d.%d, want 0.0.0", events, notes, taskEvents)
	}

	if err := store.CreateJobWithEvent(ctx,
		Job{ID: "job-1", Agent: "worker", Type: "ask", State: "queued"},
		JobEvent{Kind: "queued", Message: "created"}); err != nil {
		t.Fatalf("CreateJobWithEvent: %v", err)
	}
	events, notes, taskEvents, err = store.DashboardChangeCursor(ctx)
	if err != nil || events != 1 || notes != 0 || taskEvents != 0 {
		t.Fatalf("event cursor = %d.%d.%d, err=%v, want 1.0.0", events, notes, taskEvents, err)
	}

	if _, err := store.InsertWorkflowNote(ctx, WorkflowNote{WorkflowID: "release/one", Body: "checkpoint"}); err != nil {
		t.Fatalf("InsertWorkflowNote: %v", err)
	}
	events, notes, taskEvents, err = store.DashboardChangeCursor(ctx)
	if err != nil || events != 1 || notes != 1 || taskEvents != 0 {
		t.Fatalf("note cursor = %d.%d.%d, err=%v, want 1.1.0", events, notes, taskEvents, err)
	}
	if err := store.UpsertTask(ctx, Task{ID: "task-1", State: "implementing"}); err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}
	if err := store.AddTaskEvent(ctx, TaskEvent{TaskID: "task-1", Kind: "task_dismissed_manual", FromState: "implementing", ToState: "dismissed"}); err != nil {
		t.Fatalf("AddTaskEvent: %v", err)
	}
	events, notes, taskEvents, err = store.DashboardChangeCursor(ctx)
	if err != nil || events != 1 || notes != 1 || taskEvents != 1 {
		t.Fatalf("task event cursor = %d.%d.%d, err=%v, want 1.1.1", events, notes, taskEvents, err)
	}

	events2, notes2, taskEvents2, err := store.DashboardChangeCursor(ctx)
	if err != nil || events2 != events || notes2 != notes || taskEvents2 != taskEvents {
		t.Fatalf("repeat cursor = %d.%d.%d, err=%v, want %d.%d.%d", events2, notes2, taskEvents2, err, events, notes, taskEvents)
	}
}

func TestListDashboardTasksExcludesDismissed(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	for _, task := range []Task{
		{ID: "visible", State: "implementing"},
		{ID: "hidden", State: "dismissed"},
	} {
		if err := store.UpsertTask(ctx, task); err != nil {
			t.Fatalf("UpsertTask(%s): %v", task.ID, err)
		}
	}
	tasks, err := store.ListDashboardTasks(ctx, "2000-01-01 00:00:00")
	if err != nil {
		t.Fatalf("ListDashboardTasks: %v", err)
	}
	if len(tasks) != 1 || tasks[0].ID != "visible" {
		t.Fatalf("dashboard tasks = %+v, want only visible", tasks)
	}
}

// TestListDashboardTasksOwnerAgreesWithPullRequestActingRole pins the shared
// pullRequestActingRoleSelector: the dashboard's bulk task owner and
// PullRequestActingRole pick the same implement job (earliest created_at, not
// lowest id), ignore other job types, and leave a PR-less task unattributed.
func TestListDashboardTasksOwnerAgreesWithPullRequestActingRole(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	const repo = "acme/widget"
	for _, task := range []Task{
		{ID: "with-pr", RepoFullName: repo, Branch: "feat", State: "pr_open"},
		{ID: "no-pr", RepoFullName: repo, Branch: "other", State: "implementing"},
	} {
		if err := store.UpsertTask(ctx, task); err != nil {
			t.Fatalf("UpsertTask(%s): %v", task.ID, err)
		}
	}
	if err := store.UpsertPullRequest(ctx, PullRequest{RepoFullName: repo, Number: 12, HeadBranch: "feat", State: "open"}); err != nil {
		t.Fatalf("UpsertPullRequest: %v", err)
	}
	jobs := []struct {
		id, typ, payload, createdAt string
	}{
		{"impl-a", "implement", `{"repo":"acme/widget","pull_request":12,"acting_org_role":"second"}`, "2026-11-01 10:05:00"},
		{"impl-b", "implement", `{"repo":"acme/widget","pull_request":12,"acting_org_role":"first"}`, "2026-11-01 10:00:00"},
		{"review-0", "review", `{"repo":"acme/widget","pull_request":12,"acting_org_role":"reviewer"}`, "2026-11-01 09:00:00"},
		{"impl-nopr", "implement", `{"repo":"acme/widget","acting_org_role":"stray"}`, "2026-11-01 08:00:00"},
	}
	for _, j := range jobs {
		if err := store.CreateJob(ctx, Job{ID: j.id, Agent: "worker", Type: j.typ, State: "succeeded", Payload: j.payload}); err != nil {
			t.Fatalf("CreateJob(%s): %v", j.id, err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET created_at = ? WHERE id = ?`, j.createdAt, j.id); err != nil {
			t.Fatal(err)
		}
	}

	role, err := store.PullRequestActingRole(ctx, repo, 12)
	if err != nil || role != "first" {
		t.Fatalf("PullRequestActingRole = %q, err=%v, want first (earliest implement job)", role, err)
	}
	tasks, err := store.ListDashboardTasks(ctx, "2000-01-01 00:00:00")
	if err != nil {
		t.Fatalf("ListDashboardTasks: %v", err)
	}
	byID := map[string]DashboardTaskRow{}
	for _, task := range tasks {
		byID[task.ID] = task
	}
	if got := byID["with-pr"]; got.Agent != role || got.PRNumber != 12 {
		t.Fatalf("with-pr row = %+v, want owner %q on PR 12", got, role)
	}
	if got := byID["no-pr"]; got.Agent != "" || got.PRNumber != 0 {
		t.Fatalf("no-pr row = %+v, want no owner and no PR", got)
	}
}

// The bulk owner is resolved once per distinct in-scope PR (#2639). Pin that it
// still equals PullRequestActingRole for every task: a PR whose implement jobs
// carry no acting role, the same PR number in another repo, and tasks with no
// PR, which must stay unattributed even when an implement job with
// pull_request 0 carries a role.
func TestListDashboardTasksOwnerPerPullRequestMatchesActingRole(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	tasks := []Task{
		{ID: "a-feat-1", RepoFullName: "acme/a", Branch: "feat", State: "pr_open"},
		{ID: "a-quiet", RepoFullName: "acme/a", Branch: "quiet", State: "pr_open"},
		{ID: "b-feat", RepoFullName: "acme/b", Branch: "feat", State: "pr_open"},
		{ID: "a-nopr", RepoFullName: "acme/a", Branch: "nopr", State: "implementing"},
		{ID: "norepo", State: "implementing"},
	}
	for _, task := range tasks {
		if err := store.UpsertTask(ctx, task); err != nil {
			t.Fatalf("UpsertTask(%s): %v", task.ID, err)
		}
	}
	for _, pr := range []PullRequest{
		{RepoFullName: "acme/a", Number: 5, HeadBranch: "feat", State: "open"},
		{RepoFullName: "acme/a", Number: 6, HeadBranch: "quiet", State: "open"},
		{RepoFullName: "acme/b", Number: 5, HeadBranch: "feat", State: "open"},
	} {
		if err := store.UpsertPullRequest(ctx, pr); err != nil {
			t.Fatalf("UpsertPullRequest: %v", err)
		}
	}
	for _, job := range []Job{
		{ID: "a5-impl", Type: "implement", Payload: `{"repo":"acme/a","pull_request":5,"acting_org_role":" builder "}`},
		{ID: "a6-impl", Type: "implement", Payload: `{"repo":"acme/a","pull_request":6}`},
		{ID: "b5-impl", Type: "implement", Payload: `{"repo":"acme/b","pull_request":5,"acting_org_role":"other"}`},
		{ID: "a0-impl", Type: "implement", Payload: `{"repo":"acme/a","acting_org_role":"stray"}`},
	} {
		job.Agent, job.State = "worker", "succeeded"
		if err := store.CreateJob(ctx, job); err != nil {
			t.Fatalf("CreateJob(%s): %v", job.ID, err)
		}
	}

	rows, err := store.ListDashboardTasks(ctx, "2000-01-01 00:00:00")
	if err != nil {
		t.Fatalf("ListDashboardTasks: %v", err)
	}
	if len(rows) != len(tasks) {
		t.Fatalf("ListDashboardTasks = %d rows, want %d: %+v", len(rows), len(tasks), rows)
	}
	want := map[string]struct {
		owner string
		pr    int
	}{
		"a-feat-1": {"builder", 5}, "a-quiet": {"", 6},
		"b-feat": {"other", 5}, "a-nopr": {"", 0}, "norepo": {"", 0},
	}
	for _, row := range rows {
		role, err := store.PullRequestActingRole(ctx, row.Repo, row.PRNumber)
		if err != nil {
			t.Fatalf("PullRequestActingRole(%s#%d): %v", row.Repo, row.PRNumber, err)
		}
		if row.Agent != role {
			t.Fatalf("%s owner = %q, PullRequestActingRole = %q; the bulk read must agree", row.ID, row.Agent, role)
		}
		if w := want[row.ID]; row.Agent != w.owner || row.PRNumber != w.pr {
			t.Fatalf("%s = owner %q PR %d, want owner %q PR %d", row.ID, row.Agent, row.PRNumber, w.owner, w.pr)
		}
	}
}

func TestListDashboardUnlabeledJobsIsWindowedAndLabelFiltered(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	for _, job := range []Job{
		{ID: "recent-empty", Type: "ask", State: "queued", Payload: `{"workflow_id":""}`},
		{ID: "old-empty", Type: "ask", State: "queued", Payload: `{"workflow_id":""}`},
		{ID: "recent-labeled", Type: "ask", State: "queued", Payload: `{"workflow_id":"team/campaign"}`},
	} {
		if err := store.CreateJob(ctx, job); err != nil {
			t.Fatalf("CreateJob(%s): %v", job.ID, err)
		}
	}
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET created_at = ? WHERE id = 'recent-empty'`, now.Format("2006-01-02 15:04:05")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET created_at = ? WHERE id = 'old-empty'`, now.Add(-25*time.Hour).Format("2006-01-02 15:04:05")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET created_at = ? WHERE id = 'recent-labeled'`, now.Format("2006-01-02 15:04:05")); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListDashboardUnlabeledJobs(ctx, now.Add(-24*time.Hour).Format("2006-01-02 15:04:05"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != "recent-empty" || rows[0].WorkflowID != "" {
		t.Fatalf("rows=%+v", rows)
	}
}

type mergedDashboardJobSummary struct {
	ID                string
	Agent             string
	Type              string
	State             string
	Model             string
	Instructions      string
	ParentJobID       string
	DelegationDepth   int
	RegisteredRuntime string
	EphemeralRuntime  string
	Repo              string
	PullRequest       int
	InputTokens       int
	OutputTokens      int
	CacheReadTokens   int
	CacheWriteTokens  int
	UpdatedAt         string
	CreatedAt         string
}

func mergeDashboardJobSummary(b DashboardJobSummaryBase, p DashboardJobSummaryPayload) mergedDashboardJobSummary {
	repo := b.Repo
	if repo == "" {
		repo = p.Repo
	}
	pr := b.PullRequest
	if pr == 0 {
		pr = p.PullRequest
	}
	return mergedDashboardJobSummary{
		ID:                b.Key.ID,
		Agent:             b.Agent,
		Type:              b.Type,
		State:             b.State,
		Model:             b.Model,
		Instructions:      p.Instructions,
		ParentJobID:       b.ParentJobID,
		DelegationDepth:   b.DelegationDepth,
		RegisteredRuntime: b.RegisteredRuntime,
		EphemeralRuntime:  p.EphemeralRuntime,
		Repo:              repo,
		PullRequest:       pr,
		InputTokens:       b.InputTokens,
		OutputTokens:      b.OutputTokens,
		CacheReadTokens:   b.CacheReadTokens,
		CacheWriteTokens:  b.CacheWriteTokens,
		UpdatedAt:         b.UpdatedAt,
		CreatedAt:         b.CreatedAt,
	}
}

func listAllDashboardJobSummaries(t *testing.T, store *Store) []mergedDashboardJobSummary {
	t.Helper()
	payloads := map[string]DashboardJobSummaryPayload{}
	base, err := store.ListDashboardJobSummaries(context.Background(), func(DashboardJobPayloadKey) bool {
		return true
	}, func(key DashboardJobPayloadKey, payload DashboardJobSummaryPayload) error {
		payloads[key.ID] = payload
		return nil
	})
	if err != nil {
		t.Fatalf("ListDashboardJobSummaries: %v", err)
	}
	out := make([]mergedDashboardJobSummary, 0, len(base))
	for _, b := range base {
		out = append(out, mergeDashboardJobSummary(b, payloads[b.Key.ID]))
	}
	return out
}

func TestListDashboardJobSummariesProjectsLegacyAndMalformedPayloads(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	if err := store.UpsertAgent(ctx, Agent{Name: "registered", Runtime: "codex"}); err != nil {
		t.Fatalf("UpsertAgent: %v", err)
	}
	jobs := []Job{
		{
			ID: "current", Agent: "registered", Type: "ask", State: "running",
			Model:       "gpt-5.6-sol",
			Payload:     `{"instructions":"  current title  ","repo":"acme/current","pull_request":42,"ephemeral":{"runtime":"kimi"}}`,
			InputTokens: 3, OutputTokens: 5,
		},
		{
			ID: "ephemeral", Agent: "temp-worker", Type: "implement", State: "queued",
			Model:   "claude-fable-5",
			Payload: `{"instructions":"inline","repo":"acme/inline","ephemeral":{"runtime":"claude"}}`,
		},
		{
			ID: "legacy", Agent: "registered", Type: "review", State: "succeeded",
			Payload: `{"instructions":"legacy","repo":"acme/legacy","pull_request":7}`,
		},
		{ID: "malformed", Agent: "unknown", Type: "ask", State: "failed", Payload: `{"instructions":`},
	}
	for _, job := range jobs {
		if err := store.CreateJob(ctx, job); err != nil {
			t.Fatalf("CreateJob(%s): %v", job.ID, err)
		}
		if job.InputTokens != 0 || job.OutputTokens != 0 {
			if err := store.UpdateJobUsage(ctx, job.ID, JobUsage{InputTokens: job.InputTokens, OutputTokens: job.OutputTokens}); err != nil {
				t.Fatalf("UpdateJobUsage(%s): %v", job.ID, err)
			}
		}
	}
	// Simulate a row written before repo/pull_request were denormalized.
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET repo = '', pull_request = 0 WHERE id = 'legacy'`); err != nil {
		t.Fatalf("clear legacy projections: %v", err)
	}

	rows := listAllDashboardJobSummaries(t, store)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4", len(rows))
	}
	byID := make(map[string]mergedDashboardJobSummary, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	current := byID["current"]
	if current.Instructions != "current title  " || current.Repo != "acme/current" || current.PullRequest != 42 ||
		current.RegisteredRuntime != "codex" || current.EphemeralRuntime != "kimi" || current.Model != "gpt-5.6-sol" || current.InputTokens != 3 || current.OutputTokens != 5 {
		t.Fatalf("current projection = %+v", current)
	}
	inline := byID["ephemeral"]
	if inline.RegisteredRuntime != "" || inline.EphemeralRuntime != "claude" || inline.Model != "claude-fable-5" || inline.Repo != "acme/inline" {
		t.Fatalf("ephemeral projection = %+v", inline)
	}
	legacy := byID["legacy"]
	if legacy.Repo != "acme/legacy" || legacy.PullRequest != 7 || legacy.Instructions != "legacy" || legacy.Model != "" {
		t.Fatalf("legacy projection = %+v", legacy)
	}
	malformed := byID["malformed"]
	if malformed.Instructions != "" || malformed.Repo != "" || malformed.PullRequest != 0 || malformed.EphemeralRuntime != "" || malformed.Model != "" {
		t.Fatalf("malformed projection = %+v, want empty payload fields", malformed)
	}
}

// /api/runs lists every job; each row once carried its whole prompt, so one
// request read ~385 MB of instructions on the live store and the dashboard
// peaked at 921 MB RSS. Only the title prefix may cross into Go.
func TestListDashboardJobSummariesBoundsInstructionsToTheTitlePrefix(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	body := "\n \t\n  Fix the dashboard — memory\n" + strings.Repeat("é", 50_000)
	payload := `{"instructions":` + strconv.Quote(body) + `}`
	if err := store.CreateJob(ctx, Job{ID: "long", Agent: "a", Type: "ask", State: "queued", Payload: payload}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	rows := listAllDashboardJobSummaries(t, store)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	got := rows[0].Instructions
	if n := utf8.RuneCountInString(got); n != dashboardInstructionsPrefixRunes {
		t.Fatalf("instructions = %d runes, want the %d-rune prefix", n, dashboardInstructionsPrefixRunes)
	}
	if !strings.HasPrefix(got, "Fix the dashboard — memory\né") {
		t.Fatalf("instructions prefix = %q", got[:40])
	}
}

// TestListDashboardJobSummariesMarksTruncatedWhitespaceFirstLine pins #3218:
// when a first line exceeds the 1024-rune prefix and has non-whitespace past
// the cut, the prefix carries a trailing ellipsis so consumers still see a
// >60-rune line; trailing whitespace alone does not get an ellipsis.
func TestListDashboardJobSummariesMarksTruncatedWhitespaceFirstLine(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	cases := []struct {
		id       string
		body     string
		wantMark bool
	}{
		{"spaces-then-text", "abc" + strings.Repeat(" ", 1100) + "def", true},
		{"spaces-then-text-nl", "abc" + strings.Repeat(" ", 1100) + "def\nsecond", true},
		{"spaces-only", "abc" + strings.Repeat(" ", 1100), false},
		{"spaces-then-nl", "abc" + strings.Repeat(" ", 1100) + "\nsecond", false},
	}
	for _, tc := range cases {
		payload := `{"instructions":` + strconv.Quote(tc.body) + `}`
		if err := store.CreateJob(ctx, Job{ID: tc.id, Agent: "a", Type: "ask", State: "queued", Payload: payload}); err != nil {
			t.Fatalf("CreateJob(%s): %v", tc.id, err)
		}
	}
	rows := listAllDashboardJobSummaries(t, store)
	byID := make(map[string]string, len(rows))
	for _, r := range rows {
		byID[r.ID] = r.Instructions
	}
	for _, tc := range cases {
		got := byID[tc.id]
		if n := utf8.RuneCountInString(got); n != dashboardInstructionsPrefixRunes {
			t.Fatalf("%s: prefix runes = %d, want %d", tc.id, n, dashboardInstructionsPrefixRunes)
		}
		hasMark := strings.HasSuffix(got, "…")
		if hasMark != tc.wantMark {
			t.Fatalf("%s: HasSuffix(…) = %v, want %v", tc.id, hasMark, tc.wantMark)
		}
	}
}

var benchmarkDashboardJobRows any

func TestListDashboardJobSummariesReadsOnlyChangedPayloads(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	if err := store.UpsertAgent(ctx, Agent{Name: "registered", Runtime: "codex"}); err != nil {
		t.Fatalf("UpsertAgent: %v", err)
	}
	longPrompt := "\n \tFix the dashboard\n" + strings.Repeat("é", 2000)
	jobs := []Job{
		{
			ID: "current", Agent: "registered", Type: "ask", State: "running",
			Model:       "gpt-5.6-sol",
			Payload:     `{"instructions":"  current title  ","repo":"acme/current","pull_request":42,"ephemeral":{"runtime":"kimi"}}`,
			InputTokens: 3, OutputTokens: 5,
		},
		{
			ID: "ephemeral", Agent: "temp-worker", Type: "implement", State: "queued",
			Model:   "claude-fable-5",
			Payload: `{"instructions":"inline","repo":"acme/inline","ephemeral":{"runtime":"claude"}}`,
		},
		{
			ID: "legacy", Agent: "registered", Type: "review", State: "succeeded",
			Payload: `{"instructions":"legacy","repo":"acme/legacy","pull_request":7}`,
		},
		{ID: "malformed", Agent: "unknown", Type: "ask", State: "failed", Payload: `{"instructions":`},
		{ID: "empty", Agent: "registered", Type: "ask", State: "succeeded", Payload: ""},
		{ID: "long", Agent: "registered", Type: "ask", State: "queued", Payload: `{"instructions":` + strconv.Quote(longPrompt) + `}`},
		{ID: "trunc-ws", Agent: "registered", Type: "ask", State: "queued", Payload: `{"instructions":` + strconv.Quote("abc"+strings.Repeat(" ", 1100)+"def") + `}`},
	}
	for _, job := range jobs {
		if err := store.CreateJob(ctx, job); err != nil {
			t.Fatalf("CreateJob(%s): %v", job.ID, err)
		}
		if job.InputTokens != 0 || job.OutputTokens != 0 {
			if err := store.UpdateJobUsage(ctx, job.ID, JobUsage{InputTokens: job.InputTokens, OutputTokens: job.OutputTokens}); err != nil {
				t.Fatalf("UpdateJobUsage(%s): %v", job.ID, err)
			}
		}
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET repo = '', pull_request = 0 WHERE id = 'legacy'`); err != nil {
		t.Fatalf("clear legacy projections: %v", err)
	}

	plan := explainQueryPlan(t, store, dashboardJobSummaryPayloadsSQL(3), int64(1), int64(2), int64(3))
	if !strings.Contains(plan, "INTEGER PRIMARY KEY (rowid=?)") {
		t.Fatalf("payload batch plan does not seek rowid:\n%s", plan)
	}

	cache := map[string]struct {
		key     DashboardJobPayloadKey
		payload DashboardJobSummaryPayload
	}{}
	assemble := func() (map[string]mergedDashboardJobSummary, int) {
		t.Helper()
		visits := 0
		base, err := store.ListDashboardJobSummaries(ctx, func(key DashboardJobPayloadKey) bool {
			entry, ok := cache[key.ID]
			return !ok || entry.key != key
		}, func(key DashboardJobPayloadKey, payload DashboardJobSummaryPayload) error {
			visits++
			cache[key.ID] = struct {
				key     DashboardJobPayloadKey
				payload DashboardJobSummaryPayload
			}{key: key, payload: payload}
			return nil
		})
		if err != nil {
			t.Fatalf("ListDashboardJobSummaries: %v", err)
		}
		byID := make(map[string]mergedDashboardJobSummary, len(base))
		for _, b := range base {
			byID[b.Key.ID] = mergeDashboardJobSummary(b, cache[b.Key.ID].payload)
		}
		return byID, visits
	}

	byID, visits := assemble()
	if visits != len(jobs) {
		t.Fatalf("cold visits = %d, want %d", visits, len(jobs))
	}
	if got := byID["current"]; got.Instructions != "current title  " || got.Repo != "acme/current" || got.PullRequest != 42 || got.RegisteredRuntime != "codex" || got.EphemeralRuntime != "kimi" {
		t.Fatalf("current = %+v", got)
	}
	if got := byID["ephemeral"]; got.Instructions != "inline" || got.Repo != "acme/inline" || got.RegisteredRuntime != "" || got.EphemeralRuntime != "claude" {
		t.Fatalf("ephemeral = %+v", got)
	}
	if got := byID["legacy"]; got.Instructions != "legacy" || got.Repo != "acme/legacy" || got.PullRequest != 7 {
		t.Fatalf("legacy = %+v", got)
	}
	if got := byID["malformed"]; got.Instructions != "" || got.Repo != "" || got.PullRequest != 0 || got.EphemeralRuntime != "" {
		t.Fatalf("malformed = %+v", got)
	}
	if got := byID["empty"]; got.Instructions != "" || got.Repo != "" || got.PullRequest != 0 || got.EphemeralRuntime != "" {
		t.Fatalf("empty = %+v", got)
	}
	if got := byID["long"]; utf8.RuneCountInString(got.Instructions) != dashboardInstructionsPrefixRunes || !strings.HasPrefix(got.Instructions, "Fix the dashboard\né") {
		t.Fatalf("long instructions len=%d prefix=%q", utf8.RuneCountInString(got.Instructions), got.Instructions[:min(len(got.Instructions), 40)])
	}
	if got := byID["trunc-ws"]; utf8.RuneCountInString(got.Instructions) != dashboardInstructionsPrefixRunes || !strings.HasSuffix(got.Instructions, "…") {
		t.Fatalf("trunc-ws instructions len=%d suffix=%q", utf8.RuneCountInString(got.Instructions), got.Instructions[max(0, len(got.Instructions)-8):])
	}

	_, visits = assemble()
	if visits != 0 {
		t.Fatalf("warm unchanged visits = %d, want 0", visits)
	}

	// Payload change bumps payload_rev via trigger; only that row is visited.
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET payload = '{"instructions":"rewritten","repo":"acme/new","pull_request":99}' WHERE id = 'current'`); err != nil {
		t.Fatalf("update payload: %v", err)
	}
	byID, visits = assemble()
	if visits != 1 {
		t.Fatalf("after 1 payload change visits = %d, want 1", visits)
	}
	if got := byID["current"]; got.Instructions != "rewritten" || got.Repo != "acme/current" || got.PullRequest != 42 {
		t.Fatalf("updated current = %+v (denormalized columns win over payload)", got)
	}
}
