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
