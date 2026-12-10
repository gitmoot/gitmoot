package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/runtime"
)

func TestMailboxEnqueueAppliesLaterRoundsModelOnRoundTwo(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)
	seedAgent(t, store, "reviewer", []string{"review"}, "jerryfane/energy-finance-map")

	basePool := []string{"openai-codex/gpt-6.2-sol", "devin/swe-2"}
	laterModel := "anthropic/claude-opus-5-5"

	mailbox := NewMailbox(store)
	mailbox.ReviewModelPool = func(string) []string { return basePool }
	mailbox.ReviewLaterRoundsModel = func(repo string, _ time.Time) (string, error) {
		if strings.EqualFold(repo, "jerryfane/energy-finance-map") {
			return laterModel, nil
		}
		if strings.EqualFold(repo, "owner/bad") {
			return "", errors.New("invalid later_rounds_model")
		}
		return "", nil
	}

	head1 := strings.Repeat("1", 40)
	head2 := strings.Repeat("2", 40)

	// Round 1 stays on the default pool.
	r1, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-r1", Agent: "reviewer", Action: "review",
		Repo: "jerryfane/energy-finance-map", Branch: "feat", PullRequest: 42, HeadSHA: head1,
	})
	if err != nil {
		t.Fatalf("enqueue r1: %v", err)
	}
	p1, err := ParseJobPayload(r1.Payload)
	if err != nil {
		t.Fatalf("parse r1 payload: %v", err)
	}
	if !slices.Equal(p1.ReviewModelPool, basePool) {
		t.Fatalf("round 1 pool = %v, want %v", p1.ReviewModelPool, basePool)
	}

	// Mark round 1 as a succeeded pre-merge changes_requested verdict.
	p1.Result = &AgentResult{Decision: "changes_requested", Summary: "fix issue"}
	encodedP1, err := json.Marshal(p1)
	if err != nil {
		t.Fatalf("marshal p1: %v", err)
	}
	if err := store.UpdateJobPayloadAndStateWithEvent(ctx, r1.ID, string(encodedP1), string(JobSucceeded), db.JobEvent{Kind: "succeeded", Message: "done"}); err != nil {
		t.Fatalf("complete r1: %v", err)
	}

	// Round 2 prepends later_rounds_model ahead of the existing pool.
	r2, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-r2", Agent: "reviewer", Action: "review",
		Repo: "jerryfane/energy-finance-map", Branch: "feat", PullRequest: 42, HeadSHA: head2,
	})
	if err != nil {
		t.Fatalf("enqueue r2: %v", err)
	}
	p2, err := ParseJobPayload(r2.Payload)
	if err != nil {
		t.Fatalf("parse r2 payload: %v", err)
	}
	wantR2 := []string{laterModel, "openai-codex/gpt-6.2-sol", "devin/swe-2"}
	if !slices.Equal(p2.ReviewModelPool, wantR2) {
		t.Fatalf("round 2 pool = %v, want %v", p2.ReviewModelPool, wantR2)
	}

	// Post-merge review is not a pre-merge round: stays on default pool.
	pm, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-pm", Agent: "reviewer", Action: "review",
		Repo: "jerryfane/energy-finance-map", Branch: "feat", PullRequest: 42, HeadSHA: head2,
		PostMergeReview: true,
	})
	if err != nil {
		t.Fatalf("enqueue post-merge: %v", err)
	}
	ppm, err := ParseJobPayload(pm.Payload)
	if err != nil {
		t.Fatalf("parse post-merge payload: %v", err)
	}
	if !slices.Equal(ppm.ReviewModelPool, basePool) {
		t.Fatalf("post-merge pool = %v, want %v", ppm.ReviewModelPool, basePool)
	}
}

func TestMailboxEnqueueAndDeliverRoundTwoSelectsLaterRoundsModel(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)

	const (
		repo       = "jerryfane/energy-finance-map"
		gptModel   = "openai-codex/gpt-6.2-sol"
		laterModel = "anthropic/claude-opus-5-5"
	)
	basePool := []string{gptModel, "devin/swe-2"}

	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "omp-reviewer",
		Role:           "agent",
		Runtime:        runtime.OmpRuntime,
		RuntimeRef:     "omp",
		Model:          gptModel,
		RepoScope:      repo,
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent(omp-reviewer): %v", err)
	}
	seedAgent(t, store, "shell-reviewer", []string{"review"}, repo)

	mailbox := NewMailbox(store)
	mailbox.ReviewModelPool = func(string) []string { return basePool }
	mailbox.ReviewLaterRoundsModel = func(r string, _ time.Time) (string, error) {
		if strings.EqualFold(r, repo) {
			return laterModel, nil
		}
		return "", nil
	}
	mailbox.RuntimeDefaultModel = func(rt string) string {
		if rt == runtime.OmpRuntime {
			return gptModel
		}
		return ""
	}

	head1 := strings.Repeat("1", 40)
	head2 := strings.Repeat("2", 40)
	head3 := strings.Repeat("3", 40)

	// Seed succeeded round-1 verdict at head1.
	r1, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-deliv-r1", Agent: "omp-reviewer", Action: "review",
		Repo: repo, Branch: "feat", PullRequest: 55, HeadSHA: head1,
	})
	if err != nil {
		t.Fatalf("enqueue r1: %v", err)
	}
	p1, err := ParseJobPayload(r1.Payload)
	if err != nil {
		t.Fatalf("parse r1 payload: %v", err)
	}
	p1.Result = &AgentResult{Decision: "changes_requested", Summary: "needs fixes"}
	enc1, err := json.Marshal(p1)
	if err != nil {
		t.Fatalf("marshal p1: %v", err)
	}
	if err := store.UpdateJobPayloadAndStateWithEvent(ctx, r1.ID, string(enc1), string(JobSucceeded), db.JobEvent{Kind: "succeeded", Message: "done"}); err != nil {
		t.Fatalf("complete r1: %v", err)
	}

	approvedJSON := `{"gitmoot_result":{"decision":"approved","summary":"ok","findings":[],"changes_made":[],"tests_run":["go test ./..."],"needs":[],"evidence":"executed"}}`
	ompAgent := runtime.Agent{Name: "omp-reviewer", Role: "agent", Runtime: runtime.OmpRuntime, RuntimeRef: "omp", Model: gptModel, RepoScope: repo}
	adapter := &fakeDelivery{outputs: []string{approvedJSON, approvedJSON}}

	// Eligible round-2 omp review without an explicit pin must start on laterModel.
	r2, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-deliv-r2", Agent: "omp-reviewer", Action: "review",
		Repo: repo, Branch: "feat", PullRequest: 55, HeadSHA: head2,
	})
	if err != nil {
		t.Fatalf("enqueue r2: %v", err)
	}
	p2, err := ParseJobPayload(r2.Payload)
	if err != nil {
		t.Fatalf("parse r2 payload: %v", err)
	}
	if p2.Model != laterModel {
		t.Fatalf("round 2 payload.Model = %q, want %q", p2.Model, laterModel)
	}
	if r2.Model != laterModel {
		t.Fatalf("round 2 job.Model = %q, want %q", r2.Model, laterModel)
	}
	if _, err := mailbox.Run(ctx, r2.ID, ompAgent, adapter); err != nil {
		t.Fatalf("Run(r2): %v", err)
	}
	if len(adapter.models) != 1 || adapter.models[0] != laterModel {
		t.Fatalf("delivered r2 model = %v, want [%s]", adapter.models, laterModel)
	}

	// Explicit model pin on round 2 must be preserved at enqueue and delivery.
	r2Pin, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-deliv-r2-pin", Agent: "omp-reviewer", Action: "review",
		Repo: repo, Branch: "feat", PullRequest: 55, HeadSHA: head3,
		Model: gptModel,
	})
	if err != nil {
		t.Fatalf("enqueue r2 pinned: %v", err)
	}
	p2Pin, err := ParseJobPayload(r2Pin.Payload)
	if err != nil {
		t.Fatalf("parse r2 pinned payload: %v", err)
	}
	if p2Pin.Model != gptModel {
		t.Fatalf("pinned round 2 payload.Model = %q, want %q", p2Pin.Model, gptModel)
	}
	if _, err := mailbox.Run(ctx, r2Pin.ID, ompAgent, adapter); err != nil {
		t.Fatalf("Run(r2 pinned): %v", err)
	}
	if len(adapter.models) != 2 || adapter.models[1] != gptModel {
		t.Fatalf("delivered pinned r2 model = %v, want second entry %q", adapter.models, gptModel)
	}

	// Non-omp reviewer must NOT receive an omp pool model.
	r2Shell, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-deliv-r2-shell", Agent: "shell-reviewer", Action: "review",
		Repo: repo, Branch: "feat", PullRequest: 55, HeadSHA: head3,
	})
	if err != nil {
		t.Fatalf("enqueue r2 shell: %v", err)
	}
	p2Shell, err := ParseJobPayload(r2Shell.Payload)
	if err != nil {
		t.Fatalf("parse r2 shell payload: %v", err)
	}
	if p2Shell.Model != "" {
		t.Fatalf("non-omp round 2 payload.Model = %q, want empty", p2Shell.Model)
	}
}
