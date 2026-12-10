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
	"github.com/gitmoot/gitmoot/internal/subprocess"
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
	if p1.ReviewRoutingRound != 1 {
		t.Fatalf("round 1 ReviewRoutingRound = %d, want 1", p1.ReviewRoutingRound)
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
	if p2.ReviewRoutingRound != 2 {
		t.Fatalf("round 2 ReviewRoutingRound = %d, want 2", p2.ReviewRoutingRound)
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
	if ppm.ReviewRoutingRound != 0 {
		t.Fatalf("post-merge ReviewRoutingRound = %d, want 0", ppm.ReviewRoutingRound)
	}

	// Invalid later_rounds_model config on round 2 keeps basePool and records
	// a review_later_rounds_model_warning diagnostic event instead of dropping it.
	seedAgent(t, store, "bad-reviewer", []string{"review"}, "owner/bad")
	badR1, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-bad-r1", Agent: "bad-reviewer", Action: "review",
		Repo: "owner/bad", Branch: "feat", PullRequest: 9, HeadSHA: head1,
	})
	if err != nil {
		t.Fatalf("enqueue bad r1: %v", err)
	}
	pBad1, err := ParseJobPayload(badR1.Payload)
	if err != nil {
		t.Fatalf("parse bad r1 payload: %v", err)
	}
	pBad1.Result = &AgentResult{Decision: "changes_requested", Summary: "fix"}
	encBad1, err := json.Marshal(pBad1)
	if err != nil {
		t.Fatalf("marshal bad r1: %v", err)
	}
	if err := store.UpdateJobPayloadAndStateWithEvent(ctx, badR1.ID, string(encBad1), string(JobSucceeded), db.JobEvent{Kind: "succeeded", Message: "done"}); err != nil {
		t.Fatalf("complete bad r1: %v", err)
	}
	badR2, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-bad-r2", Agent: "bad-reviewer", Action: "review",
		Repo: "owner/bad", Branch: "feat", PullRequest: 9, HeadSHA: head2,
	})
	if err != nil {
		t.Fatalf("enqueue bad r2: %v", err)
	}
	pBad2, err := ParseJobPayload(badR2.Payload)
	if err != nil {
		t.Fatalf("parse bad r2 payload: %v", err)
	}
	if !slices.Equal(pBad2.ReviewModelPool, basePool) {
		t.Fatalf("invalid config round 2 pool = %v, want %v", pBad2.ReviewModelPool, basePool)
	}
	if pBad2.ReviewRoutingRound != 2 {
		t.Fatalf("invalid config round 2 ReviewRoutingRound = %d, want 2", pBad2.ReviewRoutingRound)
	}
	events, err := store.ListJobEvents(ctx, badR2.ID)
	if err != nil {
		t.Fatalf("ListJobEvents(badR2): %v", err)
	}
	foundDiag := false
	for _, ev := range events {
		if ev.Kind == ReviewLaterRoundsWarningEventKind && strings.Contains(ev.Message, "invalid later_rounds_model") {
			foundDiag = true
		}
	}
	if !foundDiag {
		t.Fatalf("expected %s event on badR2, got %+v", ReviewLaterRoundsWarningEventKind, events)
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

func TestMailboxDeliverRecordsExecutedModelWhenDefaultChangesBeforeDelivery(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)

	const (
		repo     = "other/repo"
		gptModel = "openai-codex/gpt-6.2-sol"
		newModel = "anthropic/claude-opus-5-5"
	)
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "unpinned-omp",
		Role:           "agent",
		Runtime:        runtime.OmpRuntime,
		RuntimeRef:     "omp",
		RepoScope:      repo,
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent: %v", err)
	}

	currentDefault := gptModel
	mailbox := NewMailbox(store)
	mailbox.RuntimeDefaultModel = func(rt string) string {
		if rt == runtime.OmpRuntime {
			return currentDefault
		}
		return ""
	}

	head1 := strings.Repeat("a", 40)
	job, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-unpinned-default-shift", Agent: "unpinned-omp", Action: "review",
		Repo: repo, Branch: "feat", PullRequest: 77, HeadSHA: head1,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if job.Model != gptModel {
		t.Fatalf("enqueued jobs.model = %q, want %q", job.Model, gptModel)
	}
	enqueuedPayload, err := ParseJobPayload(job.Payload)
	if err != nil {
		t.Fatalf("ParseJobPayload(enqueued): %v", err)
	}
	if enqueuedPayload.ExecutedModel != "" {
		t.Fatalf("enqueued payload.ExecutedModel = %q, want empty before delivery", enqueuedPayload.ExecutedModel)
	}
	if enqueuedPayload.ReviewRoutingRound != 1 {
		t.Fatalf("enqueued payload.ReviewRoutingRound = %d, want 1", enqueuedPayload.ReviewRoutingRound)
	}

	// Default model changes between enqueue and delivery.
	currentDefault = newModel
	approvedJSON := `{"gitmoot_result":{"decision":"approved","summary":"ok","findings":[],"changes_made":[],"tests_run":["go test ./..."],"needs":[],"evidence":"executed"}}`
	adapter := &fakeDelivery{outputs: []string{approvedJSON}}
	ompAgent := runtime.Agent{Name: "unpinned-omp", Role: "agent", Runtime: runtime.OmpRuntime, RuntimeRef: "omp", RepoScope: repo}
	if _, err := mailbox.Run(ctx, job.ID, ompAgent, adapter); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(adapter.models) != 1 || adapter.models[0] != "" {
		t.Fatalf("delivered explicit pin = %v, want [\"\"]", adapter.models)
	}
	if len(adapter.runtimeDefault) != 1 || adapter.runtimeDefault[0] != newModel {
		t.Fatalf("delivered runtimeDefault = %v, want [%s]", adapter.runtimeDefault, newModel)
	}

	settled, err := store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob(settled): %v", err)
	}
	settledPayload, err := ParseJobPayload(settled.Payload)
	if err != nil {
		t.Fatalf("ParseJobPayload(settled): %v", err)
	}
	if settledPayload.ExecutedModel != newModel {
		t.Fatalf("settled payload.ExecutedModel = %q, want %q", settledPayload.ExecutedModel, newModel)
	}
	if settled.Model != newModel {
		t.Fatalf("settled jobs.model = %q, want %q", settled.Model, newModel)
	}
}

func TestMailboxPersistsRoutingRoundForReReviewAndOverlappingHeads(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)

	const (
		repo       = "jerryfane/energy-finance-map"
		gptModel   = "openai-codex/gpt-6.2-sol"
		laterModel = "anthropic/claude-opus-5-5"
	)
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
		t.Fatalf("UpsertAgent: %v", err)
	}

	mailbox := NewMailbox(store)
	mailbox.ReviewModelPool = func(string) []string { return []string{gptModel, "devin/swe-2"} }
	mailbox.ReviewLaterRoundsModel = func(r string, _ time.Time) (string, error) {
		if strings.EqualFold(r, repo) {
			return laterModel, nil
		}
		return "", nil
	}

	head1 := strings.Repeat("1", 40)
	head2 := strings.Repeat("2", 40)

	// Queue head1 and head2 while neither has a succeeded verdict yet:
	// both are routed as round 1.
	j1, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-overlap-h1", Agent: "omp-reviewer", Action: "review",
		Repo: repo, Branch: "feat", PullRequest: 88, HeadSHA: head1,
	})
	if err != nil {
		t.Fatalf("enqueue h1: %v", err)
	}
	j2, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-overlap-h2", Agent: "omp-reviewer", Action: "review",
		Repo: repo, Branch: "feat", PullRequest: 88, HeadSHA: head2,
	})
	if err != nil {
		t.Fatalf("enqueue h2: %v", err)
	}
	p1, _ := ParseJobPayload(j1.Payload)
	p2, _ := ParseJobPayload(j2.Payload)
	if p1.ReviewRoutingRound != 1 || p2.ReviewRoutingRound != 1 {
		t.Fatalf("overlapping heads routing rounds = (%d, %d), want (1, 1)", p1.ReviewRoutingRound, p2.ReviewRoutingRound)
	}

	// Succeed head2, then re-review head1: head1's re-review sees head2's
	// succeeded verdict, so it is routed as round 2 on laterModel.
	p2.Result = &AgentResult{Decision: "changes_requested", Summary: "needs fixes"}
	enc2, _ := json.Marshal(p2)
	if err := store.UpdateJobPayloadAndStateWithEvent(ctx, j2.ID, string(enc2), string(JobSucceeded), db.JobEvent{Kind: "succeeded", Message: "done"}); err != nil {
		t.Fatalf("complete h2: %v", err)
	}
	j1Re, err := mailbox.Enqueue(ctx, JobRequest{
		ID: "job-rereview-h1", Agent: "omp-reviewer", Action: "review",
		Repo: repo, Branch: "feat", PullRequest: 88, HeadSHA: head1,
	})
	if err != nil {
		t.Fatalf("enqueue h1 re-review: %v", err)
	}
	p1Re, _ := ParseJobPayload(j1Re.Payload)
	if p1Re.ReviewRoutingRound != 2 {
		t.Fatalf("head1 re-review ReviewRoutingRound = %d, want 2", p1Re.ReviewRoutingRound)
	}
	if p1Re.Model != laterModel {
		t.Fatalf("head1 re-review Model = %q, want %q", p1Re.Model, laterModel)
	}
}

type fakeOmpRunner3089 struct {
	stdout string
}

func (r *fakeOmpRunner3089) LookPath(string) (string, error) { return "/usr/local/bin/omp", nil }

func (r *fakeOmpRunner3089) Run(_ context.Context, _ string, _ string, _ ...string) (subprocess.Result, error) {
	return subprocess.Result{Stdout: r.stdout}, nil
}

func (r *fakeOmpRunner3089) RunEnv(_ context.Context, _ string, _ []string, _ string, _ ...string) (subprocess.Result, error) {
	return subprocess.Result{Stdout: r.stdout}, nil
}

func TestMailboxDeliverShellAdapterLeavesExecutedModelEmptyAndOmpAdapterRecordsIt(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)

	const (
		repo      = "jerryfane/energy-finance-map"
		poolModel = "anthropic/claude-opus-5-5"
	)
	approvedJSON := `{"gitmoot_result":{"decision":"approved","summary":"ok","findings":[],"changes_made":[],"tests_run":["go test ./..."],"needs":[],"evidence":"executed"}}`

	// 1. ShellAdapter runs a command and never executes an LLM model: even when
	// a pool model and explicit model are carried on the job, executed_model must
	// remain empty (SQL reports 'unknown').
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "shell-reviewer",
		Role:           "agent",
		Runtime:        runtime.ShellRuntime,
		RuntimeRef:     `printf '%s\n' '` + approvedJSON + `'`,
		RepoScope:      repo,
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent(shell): %v", err)
	}
	mailbox := NewMailbox(store)
	shellJob, err := mailbox.Enqueue(ctx, JobRequest{
		ID:              "job-shell-no-model-evidence",
		Agent:           "shell-reviewer",
		Action:          "review",
		Repo:            repo,
		Branch:          "feat",
		PullRequest:     91,
		HeadSHA:         strings.Repeat("c", 40),
		Model:           poolModel,
		ReviewModelPool: []string{poolModel},
	})
	if err != nil {
		t.Fatalf("Enqueue(shell): %v", err)
	}
	shellAgent := runtime.Agent{
		Name:       "shell-reviewer",
		Role:       "agent",
		Runtime:    runtime.ShellRuntime,
		RuntimeRef: `printf '%s\n' '` + approvedJSON + `'`,
		RepoScope:  repo,
	}
	if _, err := mailbox.Run(ctx, shellJob.ID, shellAgent, runtime.ShellAdapter{Runner: subprocess.ExecRunner{}}); err != nil {
		t.Fatalf("Run(shell): %v", err)
	}
	settledShell, err := store.GetJob(ctx, shellJob.ID)
	if err != nil {
		t.Fatalf("GetJob(shell): %v", err)
	}
	shellPayload, err := ParseJobPayload(settledShell.Payload)
	if err != nil {
		t.Fatalf("ParseJobPayload(shell): %v", err)
	}
	if shellPayload.ExecutedModel != "" {
		t.Fatalf("shell settled payload.ExecutedModel = %q, want empty (shell ran no model)", shellPayload.ExecutedModel)
	}

	// 2. Real OmpAdapter launches omp with the effective model and reports it as
	// ExecutedModel on successful delivery.
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "omp-reviewer-real",
		Role:           "agent",
		Runtime:        runtime.OmpRuntime,
		RuntimeRef:     "",
		RepoScope:      repo,
		Capabilities:   []string{"review"},
		AutonomyPolicy: "auto",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent(omp): %v", err)
	}
	ompJob, err := mailbox.Enqueue(ctx, JobRequest{
		ID:              "job-omp-real-model-evidence",
		Agent:           "omp-reviewer-real",
		Action:          "review",
		Repo:            repo,
		Branch:          "feat",
		PullRequest:     92,
		HeadSHA:         strings.Repeat("d", 40),
		Model:           poolModel,
		ReviewModelPool: []string{poolModel},
	})
	if err != nil {
		t.Fatalf("Enqueue(omp): %v", err)
	}
	approvedJSONQuoted, err := json.Marshal(approvedJSON)
	if err != nil {
		t.Fatalf("marshal approvedJSON: %v", err)
	}
	ompStream := `{"type":"message_end","message":{"role":"assistant","provider":"anthropic","model":"claude-opus-5-5","stopReason":"stop","content":[{"type":"text","text":` + string(approvedJSONQuoted) + `}]}}` + "\n" +
		`{"type":"agent_end"}` + "\n"
	ompAgent := runtime.Agent{
		Name:       "omp-reviewer-real",
		Role:       "agent",
		Runtime:    runtime.OmpRuntime,
		RuntimeRef: "",
		RepoScope:  repo,
	}
	if _, err := mailbox.Run(ctx, ompJob.ID, ompAgent, runtime.OmpAdapter{Runner: &fakeOmpRunner3089{stdout: ompStream}}); err != nil {
		t.Fatalf("Run(omp): %v", err)
	}
	settledOmp, err := store.GetJob(ctx, ompJob.ID)
	if err != nil {
		t.Fatalf("GetJob(omp): %v", err)
	}
	ompPayload, err := ParseJobPayload(settledOmp.Payload)
	if err != nil {
		t.Fatalf("ParseJobPayload(omp): %v", err)
	}
	if ompPayload.ExecutedModel != poolModel {
		t.Fatalf("omp settled payload.ExecutedModel = %q, want %q", ompPayload.ExecutedModel, poolModel)
	}
	if settledOmp.Model != poolModel {
		t.Fatalf("omp settled jobs.model = %q, want %q", settledOmp.Model, poolModel)
	}
}
