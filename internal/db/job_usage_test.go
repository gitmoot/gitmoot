package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestUpdateJobUsageRoundTrip pins the #338 Part B usage write path: a job starts
// at 0/0 (the column default), UpdateJobUsage persists input/output counts, and
// every jobs SELECT reads them back consistently.
func TestUpdateJobUsageRoundTrip(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer store.Close()

	if err := store.CreateJob(ctx, Job{ID: "j1", Agent: "w", Type: "ask", State: "succeeded", Payload: "{}"}); err != nil {
		t.Fatalf("CreateJob returned error: %v", err)
	}

	// Default before any usage is recorded.
	got, err := store.GetJob(ctx, "j1")
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if got.InputTokens != 0 || got.OutputTokens != 0 || got.CacheReadTokens != 0 || got.CacheWriteTokens != 0 {
		t.Fatalf("new job usage = (%d, %d, %d, %d), want (0, 0, 0, 0)",
			got.InputTokens, got.OutputTokens, got.CacheReadTokens, got.CacheWriteTokens)
	}

	if err := store.UpdateJobUsage(ctx, "j1", JobUsage{InputTokens: 1500, OutputTokens: 320, CacheReadTokens: 109542, CacheWriteTokens: 847}); err != nil {
		t.Fatalf("UpdateJobUsage returned error: %v", err)
	}

	got, err = store.GetJob(ctx, "j1")
	if err != nil {
		t.Fatalf("GetJob (after update) returned error: %v", err)
	}
	if got.InputTokens != 1500 || got.OutputTokens != 320 || got.CacheReadTokens != 109542 || got.CacheWriteTokens != 847 {
		t.Fatalf("GetJob usage = (%d, %d, %d, %d), want (1500, 320, 109542, 847)",
			got.InputTokens, got.OutputTokens, got.CacheReadTokens, got.CacheWriteTokens)
	}

	// ListJobs must scan the same columns consistently.
	jobs, err := store.ListJobs(ctx)
	if err != nil {
		t.Fatalf("ListJobs returned error: %v", err)
	}
	if len(jobs) != 1 || jobs[0].InputTokens != 1500 || jobs[0].OutputTokens != 320 || jobs[0].CacheReadTokens != 109542 || jobs[0].CacheWriteTokens != 847 {
		t.Fatalf("ListJobs usage = %+v, want one job with (1500, 320, 109542, 847)", jobs)
	}

	// Negative deltas clamp to 0 so a malformed runtime report cannot drive a tree
	// aggregate negative; usage accumulates, so a clamped delta preserves the prior
	// total rather than resetting it.
	if err := store.UpdateJobUsage(ctx, "j1", JobUsage{InputTokens: -5, OutputTokens: -7, CacheReadTokens: -11, CacheWriteTokens: -13}); err != nil {
		t.Fatalf("UpdateJobUsage (negative) returned error: %v", err)
	}
	got, err = store.GetJob(ctx, "j1")
	if err != nil {
		t.Fatalf("GetJob (after negative) returned error: %v", err)
	}
	if got.InputTokens != 1500 || got.OutputTokens != 320 || got.CacheReadTokens != 109542 || got.CacheWriteTokens != 847 {
		t.Fatalf("after a clamped-negative delta usage = (%d, %d, %d, %d), want (1500, 320, 109542, 847) preserved",
			got.InputTokens, got.OutputTokens, got.CacheReadTokens, got.CacheWriteTokens)
	}

	// A second positive delivery ACCUMULATES (a malformed-output repair re-delivers
	// the same job id) instead of overwriting the first write.
	if err := store.UpdateJobUsage(ctx, "j1", JobUsage{InputTokens: 100, OutputTokens: 80, CacheReadTokens: 458, CacheWriteTokens: 153}); err != nil {
		t.Fatalf("UpdateJobUsage (accumulate) returned error: %v", err)
	}
	got, err = store.GetJob(ctx, "j1")
	if err != nil {
		t.Fatalf("GetJob (after accumulate) returned error: %v", err)
	}
	if got.InputTokens != 1600 || got.OutputTokens != 400 || got.CacheReadTokens != 110000 || got.CacheWriteTokens != 1000 {
		t.Fatalf("accumulated usage = (%d, %d, %d, %d), want (1600, 400, 110000, 1000)",
			got.InputTokens, got.OutputTokens, got.CacheReadTokens, got.CacheWriteTokens)
	}

	// Unknown job id is an error (mirrors UpdateJobPayload's requireAffected).
	if err := store.UpdateJobUsage(ctx, "nope", JobUsage{InputTokens: 1, OutputTokens: 1}); err == nil {
		t.Fatal("UpdateJobUsage on unknown job should error")
	}

	// Reset/replay via TransitionJobStatePayloadUsageWithEvent overwrites all
	// four columns identically (including resetting to 0 when omitted) and
	// clamps negatives to 0.
	if err := store.CreateJob(ctx, Job{ID: "j-sess", Agent: "w", Type: "implement", State: "running", Payload: "{}"}); err != nil {
		t.Fatalf("CreateJob(j-sess): %v", err)
	}
	if err := store.UpdateJobUsage(ctx, "j-sess", JobUsage{InputTokens: 50, OutputTokens: 20, CacheReadTokens: 500, CacheWriteTokens: 40}); err != nil {
		t.Fatalf("UpdateJobUsage(j-sess): %v", err)
	}
	ok, err := store.TransitionJobStatePayloadUsageWithEvent(ctx, "j-sess", "running", "succeeded", "{}", "claude-opus-4",
		JobUsage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 1000, CacheWriteTokens: 200},
		JobEvent{JobID: "j-sess", Kind: "succeeded", Message: "done"})
	if err != nil || !ok {
		t.Fatalf("TransitionJobStatePayloadUsageWithEvent = (%v, %v), want (true, nil)", ok, err)
	}
	got, err = store.GetJob(ctx, "j-sess")
	if err != nil {
		t.Fatalf("GetJob(j-sess): %v", err)
	}
	if got.InputTokens != 10 || got.OutputTokens != 5 || got.CacheReadTokens != 1000 || got.CacheWriteTokens != 200 {
		t.Fatalf("session close usage = (%d, %d, %d, %d), want (10, 5, 1000, 200)",
			got.InputTokens, got.OutputTokens, got.CacheReadTokens, got.CacheWriteTokens)
	}
	// Replaying with zero/negative usage resets all four columns to 0.
	ok, err = store.TransitionJobStatePayloadUsageWithEvent(ctx, "j-sess", "succeeded", "succeeded", "{}", "claude-opus-4",
		JobUsage{InputTokens: -1, OutputTokens: -2, CacheReadTokens: -3, CacheWriteTokens: -4},
		JobEvent{JobID: "j-sess", Kind: "succeeded", Message: "replay"})
	if err != nil || !ok {
		t.Fatalf("TransitionJobStatePayloadUsageWithEvent(replay) = (%v, %v), want (true, nil)", ok, err)
	}
	got, err = store.GetJob(ctx, "j-sess")
	if err != nil {
		t.Fatalf("GetJob(j-sess replay): %v", err)
	}
	if got.InputTokens != 0 || got.OutputTokens != 0 || got.CacheReadTokens != 0 || got.CacheWriteTokens != 0 {
		t.Fatalf("replayed usage = (%d, %d, %d, %d), want (0, 0, 0, 0)",
			got.InputTokens, got.OutputTokens, got.CacheReadTokens, got.CacheWriteTokens)
	}
}

// TestJobTokenMigrationOnPreExistingDB pins that the input_tokens/output_tokens
// migration applies to a database that already has a populated jobs table without
// the token columns: existing rows gain the columns at their 0 default and remain
// readable through the standard Job scans.
func TestJobTokenMigrationOnPreExistingDB(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gitmoot.db")

	// Build an "old" database: a jobs table at the pre-#338B shape (no token
	// columns, no root_id) with one row, and a schema_migrations table marking
	// every migration up to but excluding the token-column ALTER as applied, so
	// Open()'s Migrate runs the token-column ALTER (the column under test) onto the
	// pre-existing populated table. The #420 root_id ALTER+backfill (the last
	// migration) runs in the same pass and is a no-op for this assertion.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open returned error: %v", err)
	}
	if _, err := raw.ExecContext(ctx, `
CREATE TABLE jobs (
	id TEXT PRIMARY KEY,
	agent TEXT NOT NULL,
	type TEXT NOT NULL,
	state TEXT NOT NULL,
	payload TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
	parent_job_id TEXT NOT NULL DEFAULT '',
	delegation_id TEXT NOT NULL DEFAULT '',
	delegation_depth INTEGER NOT NULL DEFAULT 0,
	delegated_by TEXT NOT NULL DEFAULT '',
	root_killed INTEGER NOT NULL DEFAULT 0
);
-- A minimal agent_template_versions table (as it existed at the input_tokens
-- migration point) so the later #484 canary ALTER ADD COLUMN has its table; the
-- real table was created by an earlier (here pre-seeded-as-applied) migration.
CREATE TABLE agent_template_versions (
	id TEXT PRIMARY KEY,
	template_id TEXT NOT NULL,
	version INTEGER NOT NULL,
	state TEXT NOT NULL
);
-- A minimal agents table (as it existed at the input_tokens migration point) so
-- the later #33 preset_delivery ALTER ADD COLUMN that runs in this pass has its
-- table; the real table was created by an earlier (here pre-seeded-as-applied)
-- migration.
CREATE TABLE agents (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL UNIQUE,
	role TEXT NOT NULL,
	runtime TEXT NOT NULL,
	runtime_ref TEXT NOT NULL,
	repo_scope TEXT NOT NULL
);
-- A minimal agent_instances table so later additive per-instance column
-- migrations can run. The real table was created by an earlier migration that
-- this fixture marks as applied.
CREATE TABLE agent_instances (
	name TEXT PRIMARY KEY
);
-- A minimal repos table (as it existed at the input_tokens migration point) so
-- the later #831 primary_checkout_path ALTER ADD COLUMN that runs in this pass
-- has its table; the real table was created by an earlier (here pre-seeded-as-
-- applied) migration.
CREATE TABLE repos (
	owner TEXT NOT NULL,
	name TEXT NOT NULL,
	full_name TEXT NOT NULL,
	default_branch TEXT NOT NULL DEFAULT 'main',
	remote_url TEXT NOT NULL DEFAULT '',
	checkout_path TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	poll_interval TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (owner, name)
);
-- A minimal tasks table at the pre-input_tokens shape. Its base and additive
-- repo/worktree migrations are marked applied below, while the #1344 tail still
-- needs the existing table and its index columns for the disposal ALTERs.
CREATE TABLE tasks (
	id TEXT PRIMARY KEY,
	goal_id TEXT NOT NULL,
	title TEXT NOT NULL,
	state TEXT NOT NULL,
	branch TEXT NOT NULL DEFAULT '',
	repo_full_name TEXT NOT NULL DEFAULT '',
	worktree_path TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);
-- A minimal branch_locks table so the later #1250 acting_org_role ALTER ADD
-- COLUMN that runs in this pass has its table; the real table was created by an
-- earlier (here pre-seeded-as-applied) migration. NOTE for whoever appends the
-- next migration: this fixture marks early migrations applied WITHOUT running
-- them, so any tail migration that ALTERs an early-created table must add its
-- table here too.
CREATE TABLE branch_locks (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	repo_full_name TEXT NOT NULL,
	branch TEXT NOT NULL,
	owner TEXT NOT NULL
);
-- A minimal org_blocked_episodes table at its base shape. That base migration
-- is explicitly marked applied below so the #1344 tail exercises its ALTERs
-- against a pre-existing table instead of trying to recreate it.
CREATE TABLE org_blocked_episodes (
	subject TEXT PRIMARY KEY,
	blocked_since TEXT NOT NULL,
	emitted_at TEXT,
	updated_at TEXT NOT NULL
);
-- job_events as it existed at an earlier (here pre-seeded-as-applied) migration,
-- so the #549 job_events index migration that runs in this pass has its table.
CREATE TABLE job_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	job_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	message TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);
-- Minimal memory tables at the pre-#842 shape. The original memory base-table
-- migration is marked applied below, while later additive migrations still run;
-- this makes the new confirmed_memories.context ALTER exercise a pre-existing
-- table instead of relying on a fresh-schema create in this old-schema fixture.
CREATE TABLE confirmed_memories (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	owner_kind TEXT NOT NULL,
	owner_ref TEXT NOT NULL,
	owner_version TEXT NOT NULL DEFAULT '',
	repo TEXT,
	key TEXT NOT NULL,
	superseded_by INTEGER
);
CREATE UNIQUE INDEX idx_confirmed_repo_key ON confirmed_memories(owner_kind, owner_ref, owner_version, repo, key) WHERE repo IS NOT NULL;
CREATE UNIQUE INDEX idx_confirmed_general_key ON confirmed_memories(owner_kind, owner_ref, owner_version, key) WHERE repo IS NULL;
CREATE TABLE memory_observations (id INTEGER PRIMARY KEY AUTOINCREMENT);
-- A minimal resource_locks table (created by an earlier, here pre-seeded-as-
-- applied migration) so the #651 owner_boot_id ALTER ADD COLUMN that runs in this
-- pass has its table.
CREATE TABLE resource_locks (
	resource_key TEXT PRIMARY KEY,
	owner_job_id TEXT NOT NULL,
	acquired_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	expires_at TEXT NOT NULL
);
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL);
INSERT INTO jobs(id, agent, type, state, payload) VALUES ('old', 'w', 'ask', 'succeeded', '{}');
`); err != nil {
		t.Fatalf("seed old schema returned error: %v", err)
	}
	// Mark every migration before the token-column ALTER as already applied, then
	// leave that ALTER (and everything after it) unapplied so they all run on Open.
	// The seeded jobs table is missing the token columns AND root_id, so the
	// token-column ALTER and the #420 root_id ALTER both succeed; any later
	// migrations are independent and also run.
	// We locate the token migration by CONTENT rather than position so appending
	// new migrations never breaks this pin.
	tokenMigrationVersion := -1
	confirmedMemoryBaseVersion := -1
	blockedEpisodesBaseVersion := -1
	skillOptRemovalVersion := -1
	pipelineRemovalVersion := -1
	for i, m := range migrations {
		if tokenMigrationVersion < 0 && strings.Contains(m, "input_tokens") {
			tokenMigrationVersion = i + 1 // migration versions are 1-indexed
		}
		if strings.Contains(m, "CREATE TABLE confirmed_memories") {
			confirmedMemoryBaseVersion = i + 1
		}
		if strings.Contains(m, "CREATE TABLE org_blocked_episodes") {
			blockedEpisodesBaseVersion = i + 1
		}
		if strings.Contains(m, "ALTER TABLE agent_template_versions DROP COLUMN canary_sample") {
			skillOptRemovalVersion = i + 1
		}
		if strings.Contains(m, pipelineRemovalMarker) {
			pipelineRemovalVersion = i + 1
		}
	}
	if tokenMigrationVersion < 1 {
		t.Fatalf("could not locate the input_tokens migration")
	}
	if confirmedMemoryBaseVersion < 1 {
		t.Fatalf("could not locate the confirmed-memory base migration")
	}
	if blockedEpisodesBaseVersion < 1 {
		t.Fatalf("could not locate the org-blocked-episodes base migration")
	}
	if skillOptRemovalVersion < 1 {
		t.Fatalf("could not locate the #1752 SkillOpt-removal migration")
	}
	if pipelineRemovalVersion < 1 {
		t.Fatalf("could not locate the #2542 pipeline-removal migration")
	}
	for v := 1; v < tokenMigrationVersion; v++ {
		if _, err := raw.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, 'seed')`, v); err != nil {
			t.Fatalf("seed schema_migrations v%d returned error: %v", v, err)
		}
	}
	if confirmedMemoryBaseVersion >= tokenMigrationVersion {
		if _, err := raw.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, 'seed')`, confirmedMemoryBaseVersion); err != nil {
			t.Fatalf("seed confirmed-memory base migration v%d returned error: %v", confirmedMemoryBaseVersion, err)
		}
	}
	if blockedEpisodesBaseVersion >= tokenMigrationVersion {
		if _, err := raw.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, 'seed')`, blockedEpisodesBaseVersion); err != nil {
			t.Fatalf("seed org-blocked-episodes base migration v%d returned error: %v", blockedEpisodesBaseVersion, err)
		}
	}
	// The #1752 SkillOpt-removal migration reconciles agent_templates rows, and this
	// fixture's minimal schema never creates that table (the migration that would
	// have is marked applied above). Mark it applied for the same reason
	// confirmed_memories and org_blocked_episodes are: the pin here is the
	// token-column ALTER, not later table-dependent migrations.
	if skillOptRemovalVersion >= tokenMigrationVersion {
		if _, err := raw.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, 'seed')`, skillOptRemovalVersion); err != nil {
			t.Fatalf("seed skillopt-removal migration v%d returned error: %v", skillOptRemovalVersion, err)
		}
	}
	// The #2542 pipeline-removal migration deletes from agent_repos, which this
	// minimal fixture never creates; mark it applied for the same reason.
	if pipelineRemovalVersion >= tokenMigrationVersion {
		if _, err := raw.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, 'seed')`, pipelineRemovalVersion); err != nil {
			t.Fatalf("seed pipeline-removal migration v%d returned error: %v", pipelineRemovalVersion, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw db returned error: %v", err)
	}

	// Re-open through the real Store: Migrate must apply the token-column ALTER to
	// the pre-existing, populated jobs table without error.
	store, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatalf("Open (migrate) returned error: %v", err)
	}
	defer store.Close()

	got, err := store.GetJob(ctx, "old")
	if err != nil {
		t.Fatalf("GetJob after migration returned error: %v", err)
	}
	if got.InputTokens != 0 || got.OutputTokens != 0 || got.CacheReadTokens != 0 || got.CacheWriteTokens != 0 {
		t.Fatalf("migrated existing row usage = (%d, %d, %d, %d), want (0, 0, 0, 0)",
			got.InputTokens, got.OutputTokens, got.CacheReadTokens, got.CacheWriteTokens)
	}

	// The new columns are writable on the migrated row.
	if err := store.UpdateJobUsage(ctx, "old", JobUsage{InputTokens: 42, OutputTokens: 7, CacheReadTokens: 900, CacheWriteTokens: 12}); err != nil {
		t.Fatalf("UpdateJobUsage on migrated row returned error: %v", err)
	}
	got, err = store.GetJob(ctx, "old")
	if err != nil {
		t.Fatalf("GetJob (post-write) returned error: %v", err)
	}
	if got.InputTokens != 42 || got.OutputTokens != 7 || got.CacheReadTokens != 900 || got.CacheWriteTokens != 12 {
		t.Fatalf("migrated row usage after write = (%d, %d, %d, %d), want (42, 7, 900, 12)",
			got.InputTokens, got.OutputTokens, got.CacheReadTokens, got.CacheWriteTokens)
	}
}

// TestJobModelMigrationOnPreExistingDB pins the additive model migration and
// every Job-valued projection. A legacy row defaults to the honest unknown
// value, while all three insert paths and every selector round-trip a new
// enqueue-time snapshot without positional scan drift.
func TestJobModelMigrationOnPreExistingDB(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gitmoot.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	preModel := &Store{db: raw, path: path}
	modelMigration := -1
	for i, migration := range migrations {
		if strings.Contains(migration, "ALTER TABLE jobs ADD COLUMN model TEXT") {
			modelMigration = i
			break
		}
	}
	if modelMigration < 0 {
		t.Fatal("model migration not found")
	}
	for version, migration := range migrations[:modelMigration] {
		if err := preModel.applyMigration(ctx, version+1, migration); err != nil {
			t.Fatalf("apply pre-model migration %d: %v", version+1, err)
		}
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO jobs(id, agent, type, state, payload) VALUES ('legacy-model', 'old-agent', 'ask', 'succeeded', '{}')`); err != nil {
		t.Fatalf("insert legacy job: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close pre-model db: %v", err)
	}

	store, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	defer store.Close()
	legacy, err := store.GetJob(ctx, "legacy-model")
	if err != nil {
		t.Fatalf("GetJob legacy: %v", err)
	}
	if legacy.Model != "" {
		t.Fatalf("legacy Model = %q, want empty", legacy.Model)
	}

	basePayload := `{"root_job_id":"model-root","workflow_id":"model-wf","repo":"owner/repo"}`
	if err := store.CreateJob(ctx, Job{
		ID: "model-base", Agent: "worker", Type: "ask", State: "queued", Payload: basePayload,
		Model: "gpt-5.6-sol", ParentJobID: "model-parent",
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, Job{
		ID: "model-event", Agent: "worker", Type: "review", State: "running", Payload: `{}`, Model: "k3",
	}, JobEvent{Kind: "queued", Message: "created"}); err != nil {
		t.Fatalf("CreateJobWithEvent: %v", err)
	}
	if err := store.CreateExternallyDrivenJobWithEvent(ctx, Job{
		ID: "model-external", Agent: "worker", Type: "ask", State: "running", Payload: `{}`, Model: "claude-fable-5",
	}, JobEvent{Kind: "running", Message: "opened"}); err != nil {
		t.Fatalf("CreateExternallyDrivenJobWithEvent: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET updated_at = '2000-01-01 00:00:00' WHERE id = 'model-event'`); err != nil {
		t.Fatalf("backdate running job: %v", err)
	}

	assertJobModel := func(label string, jobs []Job, err error, id, want string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		for _, job := range jobs {
			if job.ID == id {
				if job.Model != want {
					t.Fatalf("%s %s Model = %q, want %q", label, id, job.Model, want)
				}
				return
			}
		}
		t.Fatalf("%s missing %s: %+v", label, id, jobs)
	}

	got, err := store.GetJob(ctx, "model-base")
	if err != nil || got.Model != "gpt-5.6-sol" {
		t.Fatalf("GetJob model-base = %+v, err=%v", got, err)
	}
	for id, want := range map[string]string{"model-event": "k3", "model-external": "claude-fable-5"} {
		got, err := store.GetJob(ctx, id)
		if err != nil || got.Model != want {
			t.Fatalf("GetJob %s = %+v, err=%v, want Model %q", id, got, err, want)
		}
	}
	jobs, err := store.ListJobs(ctx)
	assertJobModel("ListJobs", jobs, err, "model-base", "gpt-5.6-sol")
	jobs, err = store.ListJobsByType(ctx, "ask")
	assertJobModel("ListJobsByType", jobs, err, "model-base", "gpt-5.6-sol")
	jobs, err = store.ListJobsByParent(ctx, "model-parent")
	assertJobModel("ListJobsByParent", jobs, err, "model-base", "gpt-5.6-sol")
	jobs, err = store.ListJobsByRoot(ctx, "model-root")
	assertJobModel("ListJobsByRoot", jobs, err, "model-base", "gpt-5.6-sol")
	jobs, err = store.ListQueuedJobs(ctx)
	assertJobModel("ListQueuedJobs", jobs, err, "model-base", "gpt-5.6-sol")
	jobs, err = store.ListRunningJobsUpdatedBefore(ctx, time.Now().Add(time.Hour))
	assertJobModel("ListRunningJobsUpdatedBefore", jobs, err, "model-event", "k3")
	jobs, err = store.ListJobsByWorkflow(ctx, "model-wf", 0)
	assertJobModel("ListJobsByWorkflow", jobs, err, "model-base", "gpt-5.6-sol")
	jobs, err = store.ListWorkflowGraphJobs(ctx, "model-wf")
	assertJobModel("ListWorkflowGraphJobs", jobs, err, "model-base", "gpt-5.6-sol")
}
