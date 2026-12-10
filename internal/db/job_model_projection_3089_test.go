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
		VALUES ('f-1', 'other/repo', 2, ?, 'o-pm', 'open', 'P1', 'STATIC')
	`, head1); err != nil {
		t.Fatalf("insert post-merge finding: %v", err)
	}

	// Execute each semicolon-terminated statement in the SQL file.
	stmts := strings.Split(string(rawSQL), ";")
	executed := 0
	for _, stmt := range stmts {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		rows, err := store.db.QueryContext(ctx, stmt)
		if err != nil {
			t.Fatalf("query #%d failed: %v\nSQL:\n%s", executed+1, err, stmt)
		}
		count := 0
		for rows.Next() {
			count++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("rows #%d err: %v", executed+1, err)
		}
		rows.Close()
		if count == 0 {
			t.Fatalf("query #%d returned 0 rows", executed+1)
		}
		executed++
	}
	if executed != 3 {
		t.Fatalf("executed %d queries, want 3", executed)
	}
}
