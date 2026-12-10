package db

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJobModelUpdatesFromPayloadOnFallbackAndReroute(t *testing.T) {
	ctx := context.Background()
	store := openStoreOperationsTestStore(t)

	initialPayload := `{"repo":"jerryfane/energy-finance-map","pull_request":7,"model":"openai-codex/gpt-6.2-sol"}`
	if err := store.CreateJob(ctx, Job{
		ID:      "job-fallback-model",
		Agent:   "reviewer",
		Type:    "review",
		State:   "running",
		Payload: initialPayload,
		Model:   "openai-codex/gpt-6.2-sol",
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	// Blocker fallback path: TransitionJobStatePayloadWithEventAtGeneration
	// writes the fallback model into payload.model and must update jobs.model.
	fallbackPayload := `{"repo":"jerryfane/energy-finance-map","pull_request":7,"model":"anthropic/claude-opus-5-5"}`
	ok, err := store.TransitionJobStatePayloadWithEventAtGeneration(
		ctx, "job-fallback-model", "running", 0, "queued", fallbackPayload,
		JobEvent{JobID: "job-fallback-model", Kind: "review_model_fallback", Message: "fell back"},
	)
	if err != nil || !ok {
		t.Fatalf("TransitionJobStatePayloadWithEventAtGeneration = (%v, %v), want (true, nil)", ok, err)
	}
	got, err := store.GetJob(ctx, "job-fallback-model")
	if err != nil {
		t.Fatalf("GetJob after fallback: %v", err)
	}
	if got.Model != "anthropic/claude-opus-5-5" {
		t.Fatalf("jobs.model after fallback = %q, want anthropic/claude-opus-5-5", got.Model)
	}

	// Cooldown skip path: RerouteQueuedJobPayload writes the next pool model
	// into payload.model and must update jobs.model.
	cooldownPayload := `{"repo":"jerryfane/energy-finance-map","pull_request":7,"model":"devin/swe-2"}`
	ok, err = store.RerouteQueuedJobPayload(
		ctx, "job-fallback-model", cooldownPayload, got.LifecycleGeneration,
		JobEvent{JobID: "job-fallback-model", Kind: "review_model_cooldown_skip", Message: "skipped"},
	)
	if err != nil || !ok {
		t.Fatalf("RerouteQueuedJobPayload = (%v, %v), want (true, nil)", ok, err)
	}
	got, err = store.GetJob(ctx, "job-fallback-model")
	if err != nil {
		t.Fatalf("GetJob after cooldown reroute: %v", err)
	}
	if got.Model != "devin/swe-2" {
		t.Fatalf("jobs.model after cooldown reroute = %q, want devin/swe-2", got.Model)
	}

	// Empty payload.model must NOT blank out jobs.model (preserves agent/default model).
	emptyModelPayload := `{"repo":"jerryfane/energy-finance-map","pull_request":7}`
	if err := store.UpdateJobPayload(ctx, "job-fallback-model", emptyModelPayload); err != nil {
		t.Fatalf("UpdateJobPayload(empty model): %v", err)
	}
	got, err = store.GetJob(ctx, "job-fallback-model")
	if err != nil {
		t.Fatalf("GetJob after empty model payload: %v", err)
	}
	if got.Model != "devin/swe-2" {
		t.Fatalf("jobs.model after empty payload.model = %q, want preserved devin/swe-2", got.Model)
	}
}

func TestCleanupPayloadWritersProjectJobModel(t *testing.T) {
	ctx := context.Background()
	store := openStoreOperationsTestStore(t)

	// 1. RecordCleanupArtifactSnapshot reprojects non-empty payload.model onto a stale jobs.model.
	p1 := `{"repo":"jerryfane/energy-finance-map","pull_request":11,"model":"anthropic/claude-opus-5-5"}`
	if err := store.CreateJob(ctx, Job{
		ID:      "job-cleanup-artifact-model",
		Agent:   "reviewer",
		Type:    "review",
		State:   "succeeded",
		Payload: p1,
		Model:   "openai-codex/gpt-6.2-sol",
	}); err != nil {
		t.Fatalf("CreateJob(artifact): %v", err)
	}
	// Simulate a historical row where jobs.model drifted behind payload.model.
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET model = 'openai-codex/gpt-6.2-sol' WHERE id = 'job-cleanup-artifact-model'`); err != nil {
		t.Fatalf("seed stale model(artifact): %v", err)
	}
	owner1, err := store.GetJob(ctx, "job-cleanup-artifact-model")
	if err != nil {
		t.Fatalf("GetJob(artifact): %v", err)
	}
	ok, err := store.RecordCleanupArtifactSnapshot(ctx, owner1, `{"worktree_removed":true}`)
	if err != nil || !ok {
		t.Fatalf("RecordCleanupArtifactSnapshot = (%v, %v), want (true, nil)", ok, err)
	}
	got1, err := store.GetJob(ctx, "job-cleanup-artifact-model")
	if err != nil {
		t.Fatalf("GetJob after artifact cleanup: %v", err)
	}
	if got1.Model != "anthropic/claude-opus-5-5" {
		t.Fatalf("jobs.model after RecordCleanupArtifactSnapshot = %q, want anthropic/claude-opus-5-5", got1.Model)
	}

	// 2. RecordReadOnlyCleanupDiff reprojects non-empty payload.model onto a stale jobs.model.
	p2 := `{"repo":"jerryfane/energy-finance-map","pull_request":12,"model":"anthropic/claude-opus-5-5"}`
	if err := store.CreateJob(ctx, Job{
		ID:      "job-cleanup-diff-model",
		Agent:   "reviewer",
		Type:    "review",
		State:   "succeeded",
		Payload: p2,
		Model:   "openai-codex/gpt-6.2-sol",
	}); err != nil {
		t.Fatalf("CreateJob(diff): %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET model = 'openai-codex/gpt-6.2-sol' WHERE id = 'job-cleanup-diff-model'`); err != nil {
		t.Fatalf("seed stale model(diff): %v", err)
	}
	owner2, err := store.GetJob(ctx, "job-cleanup-diff-model")
	if err != nil {
		t.Fatalf("GetJob(diff): %v", err)
	}
	ok, err = store.RecordReadOnlyCleanupDiff(ctx, owner2, "diff --git a/x b/x", false, "")
	if err != nil || !ok {
		t.Fatalf("RecordReadOnlyCleanupDiff = (%v, %v), want (true, nil)", ok, err)
	}
	got2, err := store.GetJob(ctx, "job-cleanup-diff-model")
	if err != nil {
		t.Fatalf("GetJob after diff cleanup: %v", err)
	}
	if got2.Model != "anthropic/claude-opus-5-5" {
		t.Fatalf("jobs.model after RecordReadOnlyCleanupDiff = %q, want anthropic/claude-opus-5-5", got2.Model)
	}

	// 3. Empty payload.model must NOT blank out jobs.model during cleanup write.
	p3 := `{"repo":"jerryfane/energy-finance-map","pull_request":13}`
	if err := store.CreateJob(ctx, Job{
		ID:      "job-cleanup-empty-model",
		Agent:   "reviewer",
		Type:    "review",
		State:   "succeeded",
		Payload: p3,
		Model:   "openai-codex/gpt-6.2-sol",
	}); err != nil {
		t.Fatalf("CreateJob(empty): %v", err)
	}
	owner3, err := store.GetJob(ctx, "job-cleanup-empty-model")
	if err != nil {
		t.Fatalf("GetJob(empty): %v", err)
	}
	ok, err = store.RecordCleanupArtifactSnapshot(ctx, owner3, `{"worktree_removed":true}`)
	if err != nil || !ok {
		t.Fatalf("RecordCleanupArtifactSnapshot(empty) = (%v, %v), want (true, nil)", ok, err)
	}
	got3, err := store.GetJob(ctx, "job-cleanup-empty-model")
	if err != nil {
		t.Fatalf("GetJob after empty-model cleanup: %v", err)
	}
	if got3.Model != "openai-codex/gpt-6.2-sol" {
		t.Fatalf("jobs.model after empty-model cleanup = %q, want preserved openai-codex/gpt-6.2-sol", got3.Model)
	}
}

func TestReviewRoundTrialMetricsSQL(t *testing.T) {
	ctx := context.Background()
	store := openStoreOperationsTestStore(t)

	rawSQL, err := os.ReadFile(filepath.Join("..", "..", "scripts", "review-round-trial-metrics.sql"))
	if err != nil {
		t.Fatalf("read metrics sql: %v", err)
	}
	head1 := strings.Repeat("a", 40)
	head2 := strings.Repeat("b", 40)
	for _, job := range []struct {
		id, repo, model, payload, created, settled string
		pr                                         int
	}{
		// Trial PR #1: round 1 on head1 (GPT), round 2 on head2 (Opus).
		{
			id: "t-r1", repo: "jerryfane/energy-finance-map", pr: 1, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":1,"head_sha":"` + head1 + `","model":"openai-codex/gpt-6.2-sol","executed_model":"openai-codex/gpt-6.2-sol","review_routing_round":1,"result":{"decision":"changes_requested"}}`,
			created: "2026-12-11 10:00:00",
		},
		{
			id: "t-r2", repo: "jerryfane/energy-finance-map", pr: 1, model: "anthropic/claude-opus-5-5",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":1,"head_sha":"` + head2 + `","model":"anthropic/claude-opus-5-5","executed_model":"anthropic/claude-opus-5-5","review_routing_round":2,"result":{"decision":"approved"}}`,
			created: "2026-12-11 12:00:00",
		},
		// Other PR #2: round 1 on head1 (GPT) + post-merge review with one open P1
		// (discharged only by QUOTED, which must NOT clear it).
		{
			id: "o-r1", repo: "other/repo", pr: 2, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"other/repo","pull_request":2,"head_sha":"` + head1 + `","model":"openai-codex/gpt-6.2-sol","executed_model":"openai-codex/gpt-6.2-sol","review_routing_round":1,"result":{"decision":"approved"}}`,
			created: "2026-12-11 11:00:00",
		},
		{
			id: "o-pm", repo: "other/repo", pr: 2, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"other/repo","pull_request":2,"head_sha":"` + head1 + `","model":"openai-codex/gpt-6.2-sol","executed_model":"openai-codex/gpt-6.2-sol","post_merge_review":true,"result":{"decision":"changes_requested"}}`,
			created: "2026-12-11 13:00:00",
		},
		// Trial PR #3: pre-window round 1 (Dec 9) + in-window round 2 at head2 (Dec 11).
		{
			id: "t3-r1-prewindow", repo: "jerryfane/energy-finance-map", pr: 3, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":3,"head_sha":"` + head1 + `","model":"openai-codex/gpt-6.2-sol","executed_model":"openai-codex/gpt-6.2-sol","review_routing_round":1,"result":{"decision":"changes_requested"}}`,
			created: "2026-12-09 10:00:00",
		},
		{
			id: "t3-r2-inwindow", repo: "jerryfane/energy-finance-map", pr: 3, model: "anthropic/claude-opus-5-5",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":3,"head_sha":"` + head2 + `","model":"anthropic/claude-opus-5-5","executed_model":"anthropic/claude-opus-5-5","review_routing_round":2,"result":{"decision":"approved"}}`,
			created: "2026-12-11 10:00:00",
		},
		// Pre-window-only PR #4: must NOT enter the reporting window.
		{
			id: "t4-prewindow-only", repo: "jerryfane/energy-finance-map", pr: 4, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":4,"head_sha":"` + head1 + `","model":"openai-codex/gpt-6.2-sol","executed_model":"openai-codex/gpt-6.2-sol","review_routing_round":1,"result":{"decision":"approved"}}`,
			created: "2026-12-09 09:00:00",
		},
		// P1 probe #1 (routing round vs ROW_NUMBER):
		// Trial PR #5 has head1 queued first (round 1), head2 queued before head1
		// succeeded (also routed as round 1), then head1 re-reviewed after head2
		// succeeded (routed as round 2 on Opus).
		{
			id: "t5-h1-r1", repo: "jerryfane/energy-finance-map", pr: 5, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":5,"head_sha":"` + head1 + `","executed_model":"openai-codex/gpt-6.2-sol","review_routing_round":1,"result":{"decision":"changes_requested"}}`,
			created: "2026-12-12 09:00:00",
		},
		{
			id: "t5-h2-overlap-r1", repo: "jerryfane/energy-finance-map", pr: 5, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":5,"head_sha":"` + head2 + `","executed_model":"openai-codex/gpt-6.2-sol","review_routing_round":1,"result":{"decision":"changes_requested"}}`,
			created: "2026-12-12 09:05:00",
		},
		{
			id: "t5-h1-rereview-r2", repo: "jerryfane/energy-finance-map", pr: 5, model: "anthropic/claude-opus-5-5",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":5,"head_sha":"` + head1 + `","executed_model":"anthropic/claude-opus-5-5","review_routing_round":2,"result":{"decision":"approved"}}`,
			created: "2026-12-12 10:00:00",
		},
		// P1 probe #2 (executed model vs enqueue-only snapshot) + pre-trial unknown round:
		// Other PR #6 has no review_routing_round and no executed_model (only enqueue
		// jobs.model = GPT); must land in (unknown, unknown), never (1, GPT).
		{
			id: "o6-enqueue-only", repo: "other/repo", pr: 6, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"other/repo","pull_request":6,"head_sha":"` + head1 + `","result":{"decision":"approved"}}`,
			created: "2026-12-12 11:00:00",
		},
		// P1 probe #3 (discharged post-merge finding):
		// Trial PR #1 post-merge review opens a P1 finding that is later answered
		// in-window with EXECUTED evidence -> must fold to 0 open P1s.
		{
			id: "t1-pm", repo: "jerryfane/energy-finance-map", pr: 1, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":1,"head_sha":"` + head2 + `","executed_model":"openai-codex/gpt-6.2-sol","post_merge_review":true,"result":{"decision":"changes_requested"}}`,
			created: "2026-12-12 12:00:00",
		},
		// P1 probe #4 (out-of-window answer cutoff):
		// Trial PR #3 post-merge review opens a P1 finding in-window, and an
		// EXECUTED answer is recorded AFTER until_utc (2026-12-19) -> must stay
		// open for the closed 2026-12-10..2026-12-18 window.
		{
			id: "t3-pm", repo: "jerryfane/energy-finance-map", pr: 3, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":3,"head_sha":"` + head2 + `","executed_model":"openai-codex/gpt-6.2-sol","post_merge_review":true,"result":{"decision":"changes_requested"}}`,
			created: "2026-12-12 13:00:00",
		},
		// Unrelated post-merge-only trial PR #99 (no pre-merge review in window):
		// must NOT be counted in the post-merge trial cohort metrics.
		{
			id: "t99-pm-unrelated", repo: "jerryfane/energy-finance-map", pr: 99, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":99,"head_sha":"` + head1 + `","executed_model":"openai-codex/gpt-6.2-sol","post_merge_review":true,"result":{"decision":"changes_requested"}}`,
			created: "2026-12-11 14:00:00",
		},
		// #3121: queued inside the window, settled after until_utc. Neither
		// may change the closed window: a late pre-merge approval on a new
		// trial PR #7, and a clean post-merge review of trial PR #5.
		{
			id: "t7-late-approval", repo: "jerryfane/energy-finance-map", pr: 7, model: "anthropic/claude-opus-5-5",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":7,"head_sha":"` + head1 + `","executed_model":"anthropic/claude-opus-5-5","review_routing_round":2,"result":{"decision":"approved"}}`,
			created: "2026-12-17 23:50:00", settled: "2026-12-18 00:30:00",
		},
		{
			id: "t5-pm-late-clean", repo: "jerryfane/energy-finance-map", pr: 5, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":5,"head_sha":"` + head1 + `","executed_model":"openai-codex/gpt-6.2-sol","post_merge_review":true,"result":{"decision":"approved"}}`,
			created: "2026-12-17 23:55:00", settled: "2026-12-18 00:40:00",
		},
	} {
		if err := store.CreateJob(ctx, Job{
			ID: job.id, Agent: "reviewer", Type: "review", State: "succeeded",
			Payload: job.payload, Model: job.model,
		}); err != nil {
			t.Fatalf("CreateJob(%s): %v", job.id, err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET created_at = ? WHERE id = ?`, job.created, job.id); err != nil {
			t.Fatalf("set created_at(%s): %v", job.id, err)
		}
		settled := job.settled
		if settled == "" {
			settled = job.created
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message, created_at) VALUES (?, 'succeeded', 'job succeeded', ?)`, job.id, settled); err != nil {
			t.Fatalf("insert succeeded event(%s): %v", job.id, err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO review_finding_observations(finding_uid, repo, pull_request, head_sha, observed_at, observer_job, state, severity, evidence_kind)
		VALUES
			('f-1', 'other/repo', 2, ?, '2026-12-11T10:00:00Z', 'o-pm', 'open', 'P1', 'STATIC'),
			('f-1', 'other/repo', 2, ?, '2026-12-11T11:00:00Z', 'o-pm-quoted', 'answered', 'P1', 'QUOTED'),
			('f-t1', 'jerryfane/energy-finance-map', 1, ?, '2026-12-12T12:05:00Z', 't1-pm', 'open', 'P1', 'STATIC'),
			('f-t1', 'jerryfane/energy-finance-map', 1, ?, '2026-12-12T15:00:00Z', 't1-pm-followup', 'answered', 'P1', 'EXECUTED'),
			('f-t3', 'jerryfane/energy-finance-map', 3, ?, '2026-12-12T13:05:00Z', 't3-pm', 'open', 'P1', 'STATIC'),
			('f-t3', 'jerryfane/energy-finance-map', 3, ?, '2026-12-19T00:00:00Z', 't3-pm-after-window', 'answered', 'P1', 'EXECUTED'),
			('f-99', 'jerryfane/energy-finance-map', 99, ?, '2026-12-11T14:05:00Z', 't99-pm-unrelated', 'open', 'P1', 'STATIC'),
			-- r4 probe: an older pre-merge P1 that the in-window post-merge
			-- review t1-pm only answers AFTER the cutoff. The late answer must
			-- not seed the finding into the closed window's fold.
			('f-late', 'jerryfane/energy-finance-map', 1, ?, '2026-12-11T10:30:00Z', 't-r1', 'open', 'P1', 'STATIC'),
			('f-late', 'jerryfane/energy-finance-map', 1, ?, '2026-12-19T01:00:00Z', 't1-pm', 'answered', 'P1', 'EXECUTED')
	`, head1, head1, head2, head2, head2, head2, head1, head1, head2); err != nil {
		t.Fatalf("insert post-merge findings: %v", err)
	}

	// Execute all statements on one connection so TEMP VIEWs persist across
	// all three report SELECTs (matching sqlite3 -readonly < script.sql).
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatalf("db.Conn: %v", err)
	}
	defer conn.Close()

	var selectStmts []string
	for _, stmt := range strings.Split(string(rawSQL), ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		// Strip leading comment lines to classify setup DDL vs report SELECTs.
		var bodyLines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "--") {
				continue
			}
			bodyLines = append(bodyLines, trimmed)
		}
		if len(bodyLines) == 0 {
			continue
		}
		firstWord := strings.ToUpper(strings.Fields(bodyLines[0])[0])
		if firstWord == "DROP" || firstWord == "CREATE" {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("exec setup stmt %q: %v", bodyLines[0], err)
			}
			continue
		}
		selectStmts = append(selectStmts, stmt)
	}
	if len(selectStmts) != 3 {
		t.Fatalf("found %d report SELECT statements, want 3", len(selectStmts))
	}
	// The script's window and repository list are the operator's deployment
	// inputs and move with each trial. Replace them with the fixture's own
	// window and cohort; the report SELECTs read these views at query time,
	// so the assertions below test query behavior, not today's dates (#3123).
	for _, stmt := range []string{
		`DROP VIEW IF EXISTS temp.trial_report_params`,
		`CREATE TEMP VIEW trial_report_params AS SELECT '2026-12-10 00:00:00' AS since_utc, '2026-12-18 00:00:00' AS until_utc`,
		`DROP VIEW IF EXISTS temp.trial_report_repos`,
		`CREATE TEMP VIEW trial_report_repos AS SELECT 'jerryfane/energy-finance-map' AS repo`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("install test parameters %q: %v", stmt, err)
		}
	}

	// Query 1: Rounds per PR.
	type roundsRow struct {
		prsReviewed, totalRounds, maxRounds, prsWithLater int
		avgRounds                                         float64
	}
	q1 := map[string]roundsRow{}
	rows1, err := conn.QueryContext(ctx, selectStmts[0])
	if err != nil {
		t.Fatalf("query #1 failed: %v", err)
	}
	defer rows1.Close()
	for rows1.Next() {
		var cohort string
		var r roundsRow
		if err := rows1.Scan(&cohort, &r.prsReviewed, &r.totalRounds, &r.avgRounds, &r.maxRounds, &r.prsWithLater); err != nil {
			t.Fatalf("scan query #1: %v", err)
		}
		q1[cohort] = r
	}
	if err := rows1.Err(); err != nil {
		t.Fatalf("rows #1 err: %v", err)
	}
	// Trial PRs in window: #1 (2 heads), #3 (2 heads), #5 (2 heads) -> 3 PRs, 6 total rounds, 3 with later rounds.
	if got := q1["trial"]; got.prsReviewed != 3 || got.totalRounds != 6 || got.prsWithLater != 3 {
		t.Fatalf("query #1 trial = %+v, want prsReviewed=3 totalRounds=6 prsWithLater=3", got)
	}
	// Other PRs in window: #2 (1 head), #6 (1 head) -> 2 PRs, 2 total rounds, 0 with later rounds.
	if got := q1["other"]; got.prsReviewed != 2 || got.totalRounds != 2 || got.prsWithLater != 0 {
		t.Fatalf("query #1 other = %+v, want prsReviewed=2 totalRounds=2 prsWithLater=0", got)
	}

	// Query 2: Per-round approval rate by persisted routing round and executed model.
	type bucketKey struct{ cohort, bucket, model string }
	type approvalRow struct {
		reviews, approved int
		rate              float64
	}
	q2 := map[bucketKey]approvalRow{}
	rows2, err := conn.QueryContext(ctx, selectStmts[1])
	if err != nil {
		t.Fatalf("query #2 failed: %v", err)
	}
	defer rows2.Close()
	for rows2.Next() {
		var k bucketKey
		var r approvalRow
		if err := rows2.Scan(&k.cohort, &k.bucket, &k.model, &r.reviews, &r.approved, &r.rate); err != nil {
			t.Fatalf("scan query #2: %v", err)
		}
		q2[k] = r
	}
	if err := rows2.Err(); err != nil {
		t.Fatalf("rows #2 err: %v", err)
	}
	// Opus verdicts: t-r2 (round 2), t3-r2-inwindow (round 2), t5-h1-rereview-r2 (round 2) -> all 3 in bucket 2+, none in bucket 1.
	if _, misclassified := q2[bucketKey{"trial", "1", "anthropic/claude-opus-5-5"}]; misclassified {
		t.Fatalf("query #2 misclassified round-2 Opus verdict as bucket 1: %+v", q2)
	}
	if got := q2[bucketKey{"trial", "2+", "anthropic/claude-opus-5-5"}]; got.reviews != 3 || got.approved != 3 {
		t.Fatalf("query #2 trial 2+ opus = %+v, want reviews=3 approved=3 (all rows: %+v)", got, q2)
	}
	// Trial GPT verdicts: t-r1 (round 1), t5-h1-r1 (round 1), t5-h2-overlap-r1 (round 1) -> all 3 in bucket 1, none in bucket 2+.
	if _, misclassified := q2[bucketKey{"trial", "2+", "openai-codex/gpt-6.2-sol"}]; misclassified {
		t.Fatalf("query #2 misclassified overlapping round-1 GPT verdict as bucket 2+: %+v", q2)
	}
	if got := q2[bucketKey{"trial", "1", "openai-codex/gpt-6.2-sol"}]; got.reviews != 3 || got.approved != 0 {
		t.Fatalf("query #2 trial 1 gpt = %+v, want reviews=3 approved=0 (all rows: %+v)", got, q2)
	}
	// Other PR #2: round 1 GPT.
	if got := q2[bucketKey{"other", "1", "openai-codex/gpt-6.2-sol"}]; got.reviews != 1 || got.approved != 1 {
		t.Fatalf("query #2 other 1 gpt = %+v, want reviews=1 approved=1", got)
	}
	// Other PR #6 (enqueue-only snapshot, no review_routing_round / executed_model):
	// must land in (unknown, unknown), never in (1, GPT).
	if got := q2[bucketKey{"other", "unknown", "unknown"}]; got.reviews != 1 || got.approved != 1 {
		t.Fatalf("query #2 other unknown/unknown = %+v, want reviews=1 approved=1 (all rows: %+v)", got, q2)
	}

	// Query 3: Post-merge open P0/P1 findings (folded per UID, scoped to eligible PRs).
	type pmRow struct {
		prs, p0, p1, prsWithP0P1 int
		rate                     float64
	}
	q3 := map[string]pmRow{}
	rows3, err := conn.QueryContext(ctx, selectStmts[2])
	if err != nil {
		t.Fatalf("query #3 failed: %v", err)
	}
	defer rows3.Close()
	for rows3.Next() {
		var cohort string
		var r pmRow
		if err := rows3.Scan(&cohort, &r.prs, &r.p0, &r.p1, &r.prsWithP0P1, &r.rate); err != nil {
			t.Fatalf("scan query #3: %v", err)
		}
		q3[cohort] = r
	}
	if err := rows3.Err(); err != nil {
		t.Fatalf("rows #3 err: %v", err)
	}
	// Trial: PR #1 has 1 post-merge review whose P1 was answered in-window with
	// EXECUTED evidence (cleared); PR #3 has 1 post-merge review whose P1 was
	// answered after until_utc (still open in the closed window); unrelated
	// PR #99 is excluded. Total: 2 post-merge PRs, 1 open P1, 50% rate.
	if got := q3["trial"]; got.prs != 2 || got.p0 != 0 || got.p1 != 1 || got.prsWithP0P1 != 1 || got.rate != 50.0 {
		t.Fatalf("query #3 trial = %+v, want prs=2 p0=0 p1=1 prsWithP0P1=1 rate=50.0", got)
	}
	// Other: PR #2 has 1 post-merge review whose P1 had only a QUOTED answer, so it stays open.
	if got := q3["other"]; got.prs != 1 || got.p0 != 0 || got.p1 != 1 || got.prsWithP0P1 != 1 {
		t.Fatalf("query #3 other = %+v, want prs=1 p0=0 p1=1 prsWithP0P1=1", got)
	}
}
