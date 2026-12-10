package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func TestApplyLaterRoundsReviewModel(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := dbtest.Open(t, filepath.Join(dir, "gitmoot.db"))
	if err != nil {
		t.Fatalf("dbtest.Open: %v", err)
	}
	defer store.Close()
	cfgPath := filepath.Join(dir, "config.toml")
	cfgContent := `
[repos."jerryfane/energy-finance-map".review]
later_rounds_model = "anthropic/claude-opus-5-5"
later_rounds_model_until = "2026-12-17"

[repos."owner/invalid".review]
later_rounds_model = "bad-model"
`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	paths := config.Paths{ConfigFile: cfgPath}
	basePool := []string{"openai-codex/gpt-6.2-sol", "devin/swe-2"}
	head1 := strings.Repeat("a", 40)
	head2 := strings.Repeat("b", 40)
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	seedPreMergeVerdict := func(id, repo string, pr int, head string) {
		t.Helper()
		payload, err := json.Marshal(workflow.JobPayload{
			Repo:        repo,
			PullRequest: pr,
			HeadSHA:     head,
			Result:      &workflow.AgentResult{Decision: "changes_requested", Summary: "fix"},
		})
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		if err := store.CreateJob(ctx, db.Job{
			ID:      id,
			Agent:   "reviewer",
			Type:    "review",
			State:   string(workflow.JobSucceeded),
			Payload: string(payload),
			Model:   basePool[0],
		}); err != nil {
			t.Fatalf("create prior review job: %v", err)
		}
	}

	// Round 1: unchanged, round=1.
	got, round, err := applyLaterRoundsReviewModel(ctx, store, paths, "jerryfane/energy-finance-map", 10, head1, basePool, now, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("round 1 err = %v", err)
	}
	if round != 1 {
		t.Fatalf("round 1 = %d, want 1", round)
	}
	if !slices.Equal(got, basePool) {
		t.Fatalf("round 1 pool = %v, want %v", got, basePool)
	}

	// Seed round 1 verdict, then test round 2.
	seedPreMergeVerdict("r1-trial", "jerryfane/energy-finance-map", 10, head1)
	got, round, err = applyLaterRoundsReviewModel(ctx, store, paths, "jerryfane/energy-finance-map", 10, head2, basePool, now, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("round 2 err = %v", err)
	}
	if round != 2 {
		t.Fatalf("round 2 = %d, want 2", round)
	}
	wantRound2 := []string{"anthropic/claude-opus-5-5", "openai-codex/gpt-6.2-sol", "devin/swe-2"}
	if !slices.Equal(got, wantRound2) {
		t.Fatalf("round 2 pool = %v, want %v", got, wantRound2)
	}

	// Expired date leaves default pool in force, still reports round 2.
	expired := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	got, round, err = applyLaterRoundsReviewModel(ctx, store, paths, "jerryfane/energy-finance-map", 10, head2, basePool, expired, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("expired err = %v", err)
	}
	if round != 2 {
		t.Fatalf("expired round = %d, want 2", round)
	}
	if !slices.Equal(got, basePool) {
		t.Fatalf("expired pool = %v, want %v", got, basePool)
	}

	// Other repo stays on default pool even on round 2.
	seedPreMergeVerdict("r1-other", "other/repo", 11, head1)
	got, round, err = applyLaterRoundsReviewModel(ctx, store, paths, "other/repo", 11, head2, basePool, now, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("other repo err = %v", err)
	}
	if round != 2 {
		t.Fatalf("other repo round = %d, want 2", round)
	}
	if !slices.Equal(got, basePool) {
		t.Fatalf("other repo pool = %v, want %v", got, basePool)
	}

	// Invalid config value warns on stderr and keeps default pool, still reports round 2.
	seedPreMergeVerdict("r1-invalid", "owner/invalid", 12, head1)
	var stderr bytes.Buffer
	got, round, err = applyLaterRoundsReviewModel(ctx, store, paths, "owner/invalid", 12, head2, basePool, now, &stderr)
	if err != nil {
		t.Fatalf("invalid config err = %v", err)
	}
	if round != 2 {
		t.Fatalf("invalid config round = %d, want 2", round)
	}
	if !slices.Equal(got, basePool) {
		t.Fatalf("invalid config pool = %v, want %v", got, basePool)
	}
	if !strings.Contains(stderr.String(), "later_rounds_model") {
		t.Fatalf("stderr = %q, want warning mentioning later_rounds_model", stderr.String())
	}
}

func TestDirectCLIEnqueueRolelessReviewAppliesLaterRoundsModel(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	checkout := t.TempDir()
	runGit(t, checkout, "init", "-b", "main")
	runGit(t, checkout, "remote", "add", "origin", "https://github.com/jerryfane/energy-finance-map.git")
	runGit(t, checkout, "config", "user.email", "test@example.com")
	runGit(t, checkout, "config", "user.name", "Test")
	runGit(t, checkout, "commit", "--allow-empty", "-m", "c1")
	runGit(t, checkout, "commit", "--allow-empty", "-m", "c2")
	revParse := func(rev string) string {
		t.Helper()
		out, err := exec.Command("git", "-C", checkout, "rev-parse", rev).Output()
		if err != nil {
			t.Fatalf("git rev-parse %s: %v", rev, err)
		}
		return strings.TrimSpace(string(out))
	}
	head1 := revParse("HEAD~1")
	head2 := revParse("HEAD")

	const (
		repo       = "jerryfane/energy-finance-map"
		defaultMod = "openai-codex/gpt-6.2-sol"
		laterMod   = "anthropic/claude-opus-5-5"
	)
	paths, err := pathsFromFlag(home)
	if err != nil {
		t.Fatalf("pathsFromFlag: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	cfgContent := `
[review_router]
code = ["` + defaultMod + `", "devin/swe-2"]

[repos."` + repo + `".review]
later_rounds_model = "` + laterMod + `"
later_rounds_model_until = "2099-12-31"
`
	if err := os.WriteFile(paths.ConfigFile, []byte(cfgContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatalf("dbtest.Open: %v", err)
	}
	defer store.Close()

	if err := store.UpsertRepo(ctx, db.Repo{
		Owner:         "jerryfane",
		Name:          "energy-finance-map",
		CheckoutPath:  checkout,
		DefaultBranch: "main",
	}); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "omp-reviewer",
		Role:           "agent",
		Runtime:        runtime.OmpRuntime,
		RuntimeRef:     "omp",
		RepoScope:      repo,
		Capabilities:   []string{"review"},
		AutonomyPolicy: runtime.AutonomyPolicyReadOnly,
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent: %v", err)
	}

	// Seed a prior succeeded pre-merge verdict at head1 so head2 is round 2.
	priorPayload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo,
		PullRequest: 42,
		HeadSHA:     head1,
		Result:      &workflow.AgentResult{Decision: "changes_requested", Summary: "fix"},
	})
	if err != nil {
		t.Fatalf("marshal prior payload: %v", err)
	}
	if err := store.CreateJob(ctx, db.Job{
		ID:      "prior-r1-verdict",
		Agent:   "omp-reviewer",
		Type:    "review",
		State:   string(workflow.JobSucceeded),
		Payload: string(priorPayload),
		Model:   defaultMod,
	}); err != nil {
		t.Fatalf("CreateJob(prior): %v", err)
	}

	// Roleless background dispatch bypasses `review request` and enters the
	// active CLI enqueue mailbox directly with no pre-resolved ReviewModelPool.
	out, err := dispatchLocalAgentJob(ctx, store, localAgentDispatchRequest{
		RepoFlag:     repo,
		Agent:        "omp-reviewer",
		Action:       "review",
		Instructions: "review round 2",
		Background:   true,
		Home:         home,
		PullRequest:  42,
		HeadSHA:      head2,
		Branch:       "main",
	})
	if err != nil {
		t.Fatalf("dispatchLocalAgentJob: %v", err)
	}
	job, err := store.GetJob(ctx, out.JobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	payload, err := workflow.ParseJobPayload(job.Payload)
	if err != nil {
		t.Fatalf("ParseJobPayload: %v", err)
	}
	if payload.ReviewRoutingRound != 2 {
		t.Fatalf("payload.ReviewRoutingRound = %d, want 2", payload.ReviewRoutingRound)
	}
	wantPool := []string{laterMod, defaultMod, "devin/swe-2"}
	if !slices.Equal(payload.ReviewModelPool, wantPool) {
		t.Fatalf("payload.ReviewModelPool = %v, want %v", payload.ReviewModelPool, wantPool)
	}
	if payload.Model != laterMod {
		t.Fatalf("payload.Model = %q, want %q", payload.Model, laterMod)
	}
	if job.Model != laterMod {
		t.Fatalf("jobs.model = %q, want %q", job.Model, laterMod)
	}
}
