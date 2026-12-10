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
		id, repo, model, payload, created string
		pr                                int
	}{
		{
			id: "t-r1", repo: "jerryfane/energy-finance-map", pr: 1, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":1,"head_sha":"` + head1 + `","model":"openai-codex/gpt-6.2-sol","result":{"decision":"changes_requested"}}`,
			created: "2026-12-11 10:00:00",
		},
		{
			id: "t-r2", repo: "jerryfane/energy-finance-map", pr: 1, model: "anthropic/claude-opus-5-5",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":1,"head_sha":"` + head2 + `","model":"anthropic/claude-opus-5-5","result":{"decision":"approved"}}`,
			created: "2026-12-11 12:00:00",
		},
		{
			id: "o-r1", repo: "other/repo", pr: 2, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"other/repo","pull_request":2,"head_sha":"` + head1 + `","model":"openai-codex/gpt-6.2-sol","result":{"decision":"approved"}}`,
			created: "2026-12-11 11:00:00",
		},
		{
			id: "o-pm", repo: "other/repo", pr: 2, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"other/repo","pull_request":2,"head_sha":"` + head1 + `","model":"openai-codex/gpt-6.2-sol","post_merge_review":true,"result":{"decision":"changes_requested"}}`,
			created: "2026-12-11 13:00:00",
		},
		// Pre-window round 1 (Dec 9) + in-window round 2 at a new head (Dec 11):
		// must be numbered as round 2 (bucket 2+) and counted as a later-round PR.
		{
			id: "t3-r1-prewindow", repo: "jerryfane/energy-finance-map", pr: 3, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":3,"head_sha":"` + head1 + `","model":"openai-codex/gpt-6.2-sol","result":{"decision":"changes_requested"}}`,
			created: "2026-12-09 10:00:00",
		},
		{
			id: "t3-r2-inwindow", repo: "jerryfane/energy-finance-map", pr: 3, model: "anthropic/claude-opus-5-5",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":3,"head_sha":"` + head2 + `","model":"anthropic/claude-opus-5-5","result":{"decision":"approved"}}`,
			created: "2026-12-11 10:00:00",
		},
		// Pre-window-only PR: must NOT enter the reporting window.
		{
			id: "t4-prewindow-only", repo: "jerryfane/energy-finance-map", pr: 4, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":4,"head_sha":"` + head1 + `","model":"openai-codex/gpt-6.2-sol","result":{"decision":"approved"}}`,
			created: "2026-12-09 09:00:00",
		},
		// Unrelated post-merge-only trial PR (no pre-merge review in window):
		// must NOT be counted in the post-merge trial cohort metrics.
		{
			id: "t99-pm-unrelated", repo: "jerryfane/energy-finance-map", pr: 99, model: "openai-codex/gpt-6.2-sol",
			payload: `{"repo":"jerryfane/energy-finance-map","pull_request":99,"head_sha":"` + head1 + `","model":"openai-codex/gpt-6.2-sol","post_merge_review":true,"result":{"decision":"changes_requested"}}`,
			created: "2026-12-11 14:00:00",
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
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO review_finding_observations(finding_uid, repo, pull_request, head_sha, observer_job, state, severity, evidence_kind)
		VALUES
			('f-1', 'other/repo', 2, ?, 'o-pm', 'open', 'P1', 'STATIC'),
			('f-99', 'jerryfane/energy-finance-map', 99, ?, 't99-pm-unrelated', 'open', 'P1', 'STATIC')
	`, head1, head1); err != nil {
		t.Fatalf("insert post-merge findings: %v", err)
	}

	// Execute each semicolon-terminated statement in the SQL file.
	var nonEmptyStmts []string
	for _, stmt := range strings.Split(string(rawSQL), ";") {
		if stmt = strings.TrimSpace(stmt); stmt != "" {
			nonEmptyStmts = append(nonEmptyStmts, stmt)
		}
	}
	if len(nonEmptyStmts) != 3 {
		t.Fatalf("found %d SQL statements, want 3", len(nonEmptyStmts))
	}

	// Query 1: Rounds per PR.
	type roundsRow struct {
		prsReviewed, totalRounds, maxRounds, prsWithLater int
		avgRounds                                         float64
	}
	q1 := map[string]roundsRow{}
	rows1, err := store.db.QueryContext(ctx, nonEmptyStmts[0])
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
	if got := q1["trial"]; got.prsReviewed != 2 || got.totalRounds != 4 || got.prsWithLater != 2 {
		t.Fatalf("query #1 trial = %+v, want prsReviewed=2 totalRounds=4 prsWithLater=2", got)
	}
	if got := q1["other"]; got.prsReviewed != 1 || got.totalRounds != 1 || got.prsWithLater != 0 {
		t.Fatalf("query #1 other = %+v, want prsReviewed=1 totalRounds=1 prsWithLater=0", got)
	}

	// Query 2: Per-round approval rate by executed model.
	type bucketKey struct{ cohort, bucket, model string }
	type approvalRow struct {
		reviews, approved int
		rate              float64
	}
	q2 := map[bucketKey]approvalRow{}
	rows2, err := store.db.QueryContext(ctx, nonEmptyStmts[1])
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
	if _, misclassified := q2[bucketKey{"trial", "1", "anthropic/claude-opus-5-5"}]; misclassified {
		t.Fatalf("query #2 misclassified Dec 11 round-2 Opus verdict as bucket 1: %+v", q2)
	}
	if got := q2[bucketKey{"trial", "2+", "anthropic/claude-opus-5-5"}]; got.reviews != 2 || got.approved != 2 {
		t.Fatalf("query #2 trial 2+ opus = %+v, want reviews=2 approved=2 (all rows: %+v)", got, q2)
	}
	if got := q2[bucketKey{"trial", "1", "openai-codex/gpt-6.2-sol"}]; got.reviews != 1 || got.approved != 0 {
		t.Fatalf("query #2 trial 1 gpt = %+v, want reviews=1 approved=0", got)
	}
	if got := q2[bucketKey{"other", "1", "openai-codex/gpt-6.2-sol"}]; got.reviews != 1 || got.approved != 1 {
		t.Fatalf("query #2 other 1 gpt = %+v, want reviews=1 approved=1", got)
	}

	// Query 3: Post-merge open P0/P1 findings (must only include PRs in the pre-merge cohort).
	type pmRow struct {
		prs, p0, p1, prsWithP0P1 int
		rate                     float64
	}
	q3 := map[string]pmRow{}
	rows3, err := store.db.QueryContext(ctx, nonEmptyStmts[2])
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
	if _, leaked := q3["trial"]; leaked {
		t.Fatalf("query #3 included unrelated post-merge-only trial PR #99: %+v", q3["trial"])
	}
	if got := q3["other"]; got.prs != 1 || got.p0 != 0 || got.p1 != 1 || got.prsWithP0P1 != 1 {
		t.Fatalf("query #3 other = %+v, want prs=1 p0=0 p1=1 prsWithP0P1=1", got)
	}
}
