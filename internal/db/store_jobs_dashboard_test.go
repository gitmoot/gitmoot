package db

import (
	"context"
	"fmt"
	"testing"
)

func TestListDashboardAttentionJobsProjectsLegacyMalformedAndMissing(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()

	jobs := []Job{
		{
			ID: "att-current", Agent: "alice", Type: "review", State: "blocked",
			Payload: `{"instructions":"\n  First line title\nsecond line","repo":"acme/current","pull_request":42}`,
		},
		{
			ID: "att-legacy", Agent: "bob", Type: "implement", State: "blocked",
			Payload: `{"instructions":"Legacy task","repo":"acme/legacy","pull_request":7}`,
		},
		{
			ID: "att-malformed", Agent: "carol", Type: "ask", State: "blocked",
			Payload: `{"instructions":`,
		},
		{
			ID: "att-wrong-types", Agent: "dave", Type: "ask", State: "blocked",
			Payload: `{"instructions":123,"repo":["acme/x"],"pull_request":"42"}`,
		},
		{
			ID: "att-missing-keys", Agent: "erin", Type: "ask", State: "blocked",
			Payload: `{}`,
		},
		{
			ID: "att-unrelated", Agent: "frank", Type: "ask", State: "succeeded",
			Payload: `{"instructions":"Should not be returned","repo":"acme/other","pull_request":99}`,
		},
	}
	for _, job := range jobs {
		if err := store.CreateJob(ctx, job); err != nil {
			t.Fatalf("CreateJob(%s): %v", job.ID, err)
		}
	}
	// Simulate a legacy row written before repo/pull_request were denormalized.
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET repo = '', pull_request = 0 WHERE id = 'att-legacy'`); err != nil {
		t.Fatalf("clear legacy columns: %v", err)
	}

	// Empty input returns empty slice without error.
	empty, err := store.ListDashboardAttentionJobs(ctx, nil)
	if err != nil {
		t.Fatalf("ListDashboardAttentionJobs(nil): %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("ListDashboardAttentionJobs(nil) = %+v, want empty", empty)
	}

	// Request > dashboardAttentionIDBatchSize IDs to exercise batching as well as
	// missing-ID omission and unrelated-row exclusion.
	ids := []string{"att-current", "att-legacy", "att-malformed", "att-wrong-types", "att-missing-keys", "att-does-not-exist"}
	for i := 0; i < dashboardAttentionIDBatchSize; i++ {
		ids = append(ids, fmt.Sprintf("missing-pad-%04d", i))
	}
	rows, err := store.ListDashboardAttentionJobs(ctx, ids)
	if err != nil {
		t.Fatalf("ListDashboardAttentionJobs: %v", err)
	}
	if len(rows) != 5 {
		t.Fatalf("len(rows) = %d, want 5: %+v", len(rows), rows)
	}
	byID := make(map[string]DashboardAttentionJobRow, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	if _, leaked := byID["att-unrelated"]; leaked {
		t.Fatalf("unrelated job leaked into attention projection")
	}

	cur := byID["att-current"]
	if cur.Agent != "alice" || cur.State != "blocked" || cur.Repo != "acme/current" || cur.PullRequest != 42 || cur.Instructions != "First line title\nsecond line" {
		t.Fatalf("att-current = %+v", cur)
	}
	leg := byID["att-legacy"]
	if leg.Repo != "acme/legacy" || leg.PullRequest != 7 || leg.Instructions != "Legacy task" {
		t.Fatalf("att-legacy = %+v", leg)
	}
	mal := byID["att-malformed"]
	if mal.Instructions != "" || mal.Repo != "" || mal.PullRequest != 0 {
		t.Fatalf("att-malformed = %+v, want zero payload fields", mal)
	}
	wt := byID["att-wrong-types"]
	if wt.Instructions != "" || wt.Repo != "" || wt.PullRequest != 0 {
		t.Fatalf("att-wrong-types = %+v, want zero payload fields", wt)
	}
	mk := byID["att-missing-keys"]
	if mk.Instructions != "" || mk.Repo != "" || mk.PullRequest != 0 {
		t.Fatalf("att-missing-keys = %+v, want zero payload fields", mk)
	}
}

func TestListDashboardAgentJobsFiltersAndHandlesMalformedPayload(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()

	jobs := []Job{
		{ID: "ag-1", Agent: "alice", Type: "ask", State: "succeeded", Payload: `{"instructions":"ok"}`},
		{ID: "ag-2", Agent: "  alice  ", Type: "ask", State: "running", Payload: `not-valid-json`},
		{ID: "ag-3", Agent: "\talice\n", Type: "ask", State: "queued", Payload: `{}`},
		{ID: "ag-4", Agent: "bob", Type: "review", State: "failed", Payload: `{}`},
	}
	for _, job := range jobs {
		if err := store.CreateJob(ctx, job); err != nil {
			t.Fatalf("CreateJob(%s): %v", job.ID, err)
		}
	}

	all, err := store.ListDashboardAgentJobs(ctx)
	if err != nil {
		t.Fatalf("ListDashboardAgentJobs: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("len(all) = %d, want 4: %+v", len(all), all)
	}
	for _, r := range all {
		if r.UpdatedAt == "" {
			t.Fatalf("expected non-empty UpdatedAt on %+v", r)
		}
	}

	alice, err := store.ListDashboardAgentJobsFor(ctx, "alice")
	if err != nil {
		t.Fatalf("ListDashboardAgentJobsFor(alice): %v", err)
	}
	if len(alice) != 3 {
		t.Fatalf("len(alice) = %d, want 3: %+v", len(alice), alice)
	}
	if alice[0].State != "succeeded" || alice[1].State != "running" || alice[2].State != "queued" {
		t.Fatalf("alice states = %+v", alice)
	}

	none, err := store.ListDashboardAgentJobsFor(ctx, "nobody")
	if err != nil {
		t.Fatalf("ListDashboardAgentJobsFor(nobody): %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("len(nobody) = %d, want 0", len(none))
	}
}

func TestListDashboardChartJobsProjectsRepoEphemeralAndMalformed(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()

	if err := store.UpsertAgent(ctx, Agent{Name: "registered", Runtime: "omp"}); err != nil {
		t.Fatalf("UpsertAgent: %v", err)
	}
	jobs := []Job{
		{
			ID: "ch-1-reg", Agent: "registered", Type: "review", State: "succeeded",
			Payload:     `{"repo":"acme/reg","ephemeral":{"runtime":"shell"}}`,
			InputTokens: 100, OutputTokens: 50,
		},
		{
			ID: "ch-2-eph", Agent: "temp-worker", Type: "ask", State: "failed",
			Payload:     `{"repo":"acme/eph","ephemeral":{"runtime":"omp"}}`,
			InputTokens: 20, OutputTokens: 10,
		},
		{
			ID: "ch-3-legacy", Agent: "temp-legacy", Type: "ask", State: "succeeded",
			Payload: `{"repo":"acme/legacy","ephemeral":{"runtime":"shell"}}`,
		},
		{
			ID: "ch-4-malformed", Agent: "temp-bad", Type: "ask", State: "failed",
			Payload: `{"repo":`,
		},
		{
			ID: "ch-5-wrong-types", Agent: "temp-types", Type: "ask", State: "cancelled",
			Payload: `{"repo":123,"ephemeral":{"runtime":456}}`,
		},
		{
			ID: "ch-6-missing", Agent: "temp-empty", Type: "ask", State: "queued",
			Payload: `{"ephemeral":null}`,
		},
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
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET repo = '' WHERE id = 'ch-3-legacy'`); err != nil {
		t.Fatalf("clear legacy repo: %v", err)
	}

	rows, err := store.ListDashboardChartJobs(ctx)
	if err != nil {
		t.Fatalf("ListDashboardChartJobs: %v", err)
	}
	if len(rows) != 6 {
		t.Fatalf("len(rows) = %d, want 6: %+v", len(rows), rows)
	}
	// Ordered by id: ch-1-reg .. ch-6-missing. The payload's ephemeral runtime
	// is projected even for a registered agent; the caller prefers the registry.
	if rows[0].Agent != "registered" || rows[0].Repo != "acme/reg" || rows[0].EphemeralRuntime != "shell" || rows[0].InputTokens != 100 || rows[0].OutputTokens != 50 {
		t.Fatalf("ch-1-reg = %+v", rows[0])
	}
	if rows[1].Agent != "temp-worker" || rows[1].Repo != "acme/eph" || rows[1].EphemeralRuntime != "omp" || rows[1].InputTokens != 20 || rows[1].OutputTokens != 10 {
		t.Fatalf("ch-2-eph = %+v", rows[1])
	}
	if rows[2].Agent != "temp-legacy" || rows[2].Repo != "acme/legacy" || rows[2].EphemeralRuntime != "shell" {
		t.Fatalf("ch-3-legacy = %+v", rows[2])
	}
	if rows[3].Repo != "" || rows[3].EphemeralRuntime != "" {
		t.Fatalf("ch-4-malformed = %+v, want empty payload fields", rows[3])
	}
	if rows[4].Repo != "" || rows[4].EphemeralRuntime != "" {
		t.Fatalf("ch-5-wrong-types = %+v, want empty payload fields", rows[4])
	}
	if rows[5].Repo != "" || rows[5].EphemeralRuntime != "" {
		t.Fatalf("ch-6-missing = %+v, want empty payload fields", rows[5])
	}
}

func TestListDashboardSnapshotActiveJobsProjectsQueuedRunningAndLegacyRepo(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()

	jobs := []Job{
		{ID: "snap-a-queued", Agent: "alice", Type: "ask", State: "queued", Payload: `{"repo":"acme/legacy"}`},
		{ID: "snap-b-running", Agent: "bob", Type: "review", State: "running", Payload: `{"repo":"acme/live"}`},
		{ID: "snap-c-malformed", Agent: "carol", Type: "implement", State: "running", Payload: `{bad-json`},
		{ID: "snap-d-wrong-type", Agent: "dave", Type: "ask", State: "queued", Payload: `{"repo":99}`},
		{ID: "snap-e-succeeded", Agent: "erin", Type: "ask", State: "succeeded", Payload: `{"repo":"acme/done"}`},
		{ID: "snap-f-blocked", Agent: "frank", Type: "ask", State: "blocked", Payload: `{"repo":"acme/wait"}`},
	}
	for _, job := range jobs {
		if err := store.CreateJob(ctx, job); err != nil {
			t.Fatalf("CreateJob(%s): %v", job.ID, err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET repo = '' WHERE id = 'snap-a-queued'`); err != nil {
		t.Fatalf("clear legacy repo: %v", err)
	}

	rows, err := store.ListDashboardSnapshotActiveJobs(ctx)
	if err != nil {
		t.Fatalf("ListDashboardSnapshotActiveJobs: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("len(rows) = %d, want 4: %+v", len(rows), rows)
	}
	if rows[0] != (DashboardSnapshotActiveJobRow{ID: "snap-a-queued", Agent: "alice", Type: "ask", State: "queued", Repo: "acme/legacy"}) {
		t.Fatalf("rows[0] = %+v", rows[0])
	}
	if rows[1] != (DashboardSnapshotActiveJobRow{ID: "snap-b-running", Agent: "bob", Type: "review", State: "running", Repo: "acme/live"}) {
		t.Fatalf("rows[1] = %+v", rows[1])
	}
	if rows[2] != (DashboardSnapshotActiveJobRow{ID: "snap-c-malformed", Agent: "carol", Type: "implement", State: "running", Repo: ""}) {
		t.Fatalf("rows[2] = %+v", rows[2])
	}
	if rows[3] != (DashboardSnapshotActiveJobRow{ID: "snap-d-wrong-type", Agent: "dave", Type: "ask", State: "queued", Repo: ""}) {
		t.Fatalf("rows[3] = %+v", rows[3])
	}
}
