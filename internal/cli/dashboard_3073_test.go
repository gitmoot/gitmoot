package cli

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
)

func TestWebDataSourceAttentionProjectionEdgeCases(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatalf("dbtest.Open: %v", err)
	}
	ctx := context.Background()

	jobs := []db.Job{
		{
			ID: "gate-blocked-normal", Agent: "alice", Type: "review", State: "blocked",
			Payload: `{"instructions":"\n  Need approval on PR\nmore details","repo":"acme/app","pull_request":17}`,
		},
		{
			ID: "gate-blocked-legacy", Agent: "bob", Type: "implement", State: "blocked",
			Payload: `{"instructions":"Legacy blocked job","repo":"acme/legacy","pull_request":88}`,
		},
		{
			ID: "gate-blocked-malformed", Agent: "carol", Type: "ask", State: "blocked",
			Payload: `{"instructions":`,
		},
		{
			ID: "gate-cancelled", Agent: "dave", Type: "ask", State: "cancelled",
			Payload: `{"instructions":"Cancelled job","repo":"acme/app","pull_request":19}`,
		},
	}
	for _, j := range jobs {
		if err := store.CreateJob(ctx, j); err != nil {
			t.Fatalf("CreateJob(%s): %v", j.ID, err)
		}
	}
	// Open gates: normal (twice to test dedup of IDs + preserving gate rows),
	// legacy, malformed, non-blocked (must skip), and missing job (must skip).
	for _, g := range []struct {
		jobID string
		needs []string
	}{
		{"gate-blocked-normal", []string{"approve deploy", "confirm rollback"}},
		{"gate-blocked-legacy", []string{"approve legacy"}},
		{"gate-blocked-malformed", []string{"inspect malformed"}},
		{"gate-cancelled", []string{"stale cancelled gate"}},
		{"gate-missing-job", []string{"orphan gate"}},
	} {
		if _, err := store.RecordJobGates(ctx, g.jobID, g.needs); err != nil {
			t.Fatalf("RecordJobGates(%s): %v", g.jobID, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
	// Clear denormalized repo/pull_request on legacy row to prove payload fallback.
	rawDB, err := sql.Open("sqlite", paths.Database)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `UPDATE jobs SET repo = '', pull_request = 0 WHERE id = 'gate-blocked-legacy'`); err != nil {
		rawDB.Close()
		t.Fatalf("clear legacy columns: %v", err)
	}
	rawDB.Close()

	ds := &webDataSource{home: home}
	att, err := ds.Attention(ctx)
	if err != nil {
		t.Fatalf("Attention: %v", err)
	}
	if len(att.Gates) != 4 {
		t.Fatalf("len(Gates) = %d, want 4: %+v", len(att.Gates), att.Gates)
	}
	if att.Gates[0].JobID != "gate-blocked-normal" || att.Gates[0].Title != "Need approval on PR" || att.Gates[0].Repo != "acme/app" || att.Gates[0].PR != 17 || att.Gates[0].Need != "approve deploy" {
		t.Fatalf("Gates[0] = %+v", att.Gates[0])
	}
	if att.Gates[1].JobID != "gate-blocked-normal" || att.Gates[1].Need != "confirm rollback" {
		t.Fatalf("Gates[1] = %+v", att.Gates[1])
	}
	if att.Gates[2].JobID != "gate-blocked-legacy" || att.Gates[2].Title != "Legacy blocked job" || att.Gates[2].Repo != "acme/legacy" || att.Gates[2].PR != 88 {
		t.Fatalf("Gates[2] = %+v", att.Gates[2])
	}
	if att.Gates[3].JobID != "gate-blocked-malformed" || att.Gates[3].Title != "gate-blocked-malformed" || att.Gates[3].Repo != "" || att.Gates[3].PR != 0 {
		t.Fatalf("Gates[3] = %+v", att.Gates[3])
	}
}

func TestWebDataSourceAgentsChartsAndSnapshotProjections(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatalf("dbtest.Open: %v", err)
	}
	ctx := context.Background()

	if err := store.UpsertAgent(ctx, db.Agent{Name: "alice", Runtime: "omp", Role: "reviewer"}); err != nil {
		t.Fatalf("UpsertAgent(alice): %v", err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{Name: "bob", Runtime: "shell", Role: "worker"}); err != nil {
		t.Fatalf("UpsertAgent(bob): %v", err)
	}
	jobs := []db.Job{
		{ID: "j1-alice-ok", Agent: "alice", Type: "review", State: "succeeded", Payload: `{"repo":"acme/core"}`},
		{ID: "j2-alice-run", Agent: "  alice  ", Type: "ask", State: "running", Payload: `not-json`},
		{ID: "j3-eph-queued", Agent: "temp-worker", Type: "implement", State: "queued", Payload: `{"repo":"acme/legacy","ephemeral":{"runtime":"omp"}}`},
		{ID: "j4-empty-state", Agent: "bob", Type: "ask", State: "", Payload: `{}`},
	}
	for _, j := range jobs {
		if err := store.CreateJob(ctx, j); err != nil {
			t.Fatalf("CreateJob(%s): %v", j.ID, err)
		}
	}
	if err := store.UpdateJobUsage(ctx, "j1-alice-ok", db.JobUsage{InputTokens: 300, OutputTokens: 120}); err != nil {
		t.Fatalf("UpdateJobUsage: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
	// Simulate legacy row for j3-eph-queued (empty repo column, repo in payload).
	rawDB, err := sql.Open("sqlite", paths.Database)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `UPDATE jobs SET repo = '' WHERE id = 'j3-eph-queued'`); err != nil {
		rawDB.Close()
		t.Fatalf("clear legacy repo: %v", err)
	}
	rawDB.Close()

	ds := &webDataSource{home: home}

	// Agents() & Agent() must agree on alice's counts (including padded agent name + invalid JSON).
	agents, err := ds.Agents(ctx)
	if err != nil {
		t.Fatalf("Agents: %v", err)
	}
	aliceDetail, err := ds.Agent(ctx, "alice")
	if err != nil {
		t.Fatalf("Agent(alice): %v", err)
	}
	if aliceDetail.JobCount != 2 || aliceDetail.SucceededCount != 1 || aliceDetail.RunningCount != 1 || aliceDetail.FailedCount != 0 {
		t.Fatalf("Agent(alice) = %+v", aliceDetail.AgentSummary)
	}
	var foundAlice bool
	for _, a := range agents {
		if a.Name == "alice" {
			foundAlice = true
			if a.JobCount != aliceDetail.JobCount || a.SucceededCount != aliceDetail.SucceededCount || a.RunningCount != aliceDetail.RunningCount || a.LastActive != aliceDetail.LastActive {
				t.Fatalf("Agents() alice %+v != Agent(alice) %+v", a, aliceDetail.AgentSummary)
			}
		}
	}
	if !foundAlice {
		t.Fatalf("alice not found in Agents(): %+v", agents)
	}

	// Charts() must resolve registered runtime, ephemeral runtime, legacy repo, and ignore invalid JSON.
	charts, err := ds.Charts(ctx, 0)
	if err != nil {
		t.Fatalf("Charts: %v", err)
	}
	if charts.Totals.Jobs != 4 || charts.Totals.TokensIn != 300 || charts.Totals.TokensOut != 120 {
		t.Fatalf("Charts.Totals = %+v", charts.Totals)
	}
	runtimeByName := map[string]string{}
	for _, a := range charts.Agents {
		runtimeByName[a.Name] = a.Runtime
	}
	if runtimeByName["alice"] != "omp" || runtimeByName["temp-worker"] != "omp" || runtimeByName["bob"] != "shell" {
		t.Fatalf("Charts.Agents runtimes = %+v", runtimeByName)
	}
	repoCounts := map[string]int{}
	for _, r := range charts.Repos {
		repoCounts[r.Repo] = r.Jobs
	}
	if repoCounts["acme/core"] != 1 || repoCounts["acme/legacy"] != 1 || len(repoCounts) != 2 {
		t.Fatalf("Charts.Repos = %+v", repoCounts)
	}

	// buildDashboardSnapshot must count all states (including "" -> "unknown") and
	// project active jobs with legacy repo fallback and malformed-JSON tolerance.
	snap, err := buildDashboardSnapshot(home, paths)
	if err != nil {
		t.Fatalf("buildDashboardSnapshot: %v", err)
	}
	if snap.Jobs.Total != 4 || snap.Jobs.ByState["succeeded"] != 1 || snap.Jobs.ByState["running"] != 1 || snap.Jobs.ByState["queued"] != 1 || snap.Jobs.ByState["unknown"] != 1 {
		t.Fatalf("snap.Jobs = %+v", snap.Jobs)
	}
	if len(snap.ActiveJobs) != 2 {
		t.Fatalf("len(snap.ActiveJobs) = %d, want 2: %+v", len(snap.ActiveJobs), snap.ActiveJobs)
	}
	if snap.ActiveJobs[0] != (dashboardActiveJob{ID: "j2-alice-run", Agent: "  alice  ", Repo: "", Type: "ask", State: "running"}) {
		t.Fatalf("snap.ActiveJobs[0] = %+v", snap.ActiveJobs[0])
	}
	if snap.ActiveJobs[1] != (dashboardActiveJob{ID: "j3-eph-queued", Agent: "temp-worker", Repo: "acme/legacy", Type: "implement", State: "queued"}) {
		t.Fatalf("snap.ActiveJobs[1] = %+v", snap.ActiveJobs[1])
	}
}
