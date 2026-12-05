package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #2904: a PR-comment review request at a base-merge-only head skips enqueuing
// a new review when an earlier blocking changes_requested verdict still stands,
// replies with the standing findings, and honors `/gitmoot <agent> review --full`
// as the explicit override.
func TestPRCommentReviewSkipsWhenBlockingChangesRequestedStandsAtBaseMergeHead(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name:           "audit",
		Role:           "reviewer",
		Runtime:        "omp",
		RuntimeRef:     "fresh:audit",
		RepoScope:      repo.FullName(),
		Capabilities:   []string{"review"},
		AutonomyPolicy: "read-only",
		HealthStatus:   "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent: %v", err)
	}
	priorHead := "1111111111111111111111111111111111111111"
	mergedHead := "2222222222222222222222222222222222222222"
	priorPayload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "feature/7",
		PullRequest: 7,
		HeadSHA:     priorHead,
		Result: &workflow.AgentResult{
			Decision: "changes_requested",
			Severity: "P1",
			Summary:  "missing bounds check",
			Findings: []json.RawMessage{
				json.RawMessage(`{"severity":"P1","state":"open","file":"pkg/foo.go","line":42,"title":"missing bounds check"}`),
			},
			Evidence: workflow.EvidenceExecuted,
			TestsRun: []string{"go test ./..."},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateJob(ctx, db.Job{
		ID:          "prior-review-7",
		Agent:       "audit",
		Type:        "review",
		State:       string(workflow.JobSucceeded),
		Payload:     string(priorPayload),
		Repo:        repo.FullName(),
		PullRequest: 7,
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	engine := &workflow.Engine{
		Store: store,
		ReviewChangedFiles: func(_ context.Context, _ string, _ int, _ string, prev, head string) (workflow.ReviewScopeDiff, error) {
			if prev == priorHead && head == mergedHead {
				return workflow.ReviewScopeDiff{
					MergeBase:     "3333333333333333333333333333333333333333",
					BaseMoved:     true,
					OwnFiles:      []string{"pkg/foo.go"},
					PriorOwnLines: map[string][]workflow.ReviewLineRange{"pkg/foo.go": {{Start: 40, End: 50}}},
				}, nil
			}
			return workflow.ReviewScopeDiff{}, workflow.ReviewScopeUnavailableError{Reason: "not ancestor"}
		},
	}

	client := &fakeGitHub{
		pulls: []github.PullRequest{{
			Number:  7,
			Title:   "PR 7",
			State:   "open",
			URL:     "https://github.com/gitmoot/gitmoot/pull/7",
			HeadRef: "feature/7",
			BaseRef: "main",
			HeadSHA: mergedHead,
		}},
		comments: map[int64][]github.IssueComment{
			7: {{ID: 201, Body: "/gitmoot audit review please check", Author: "alice"}},
		},
	}

	d := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: engine}
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if _, err := store.GetJob(ctx, jobID(repo, 7, 201, 0, "audit", "review")); err == nil {
		t.Fatal("comment review job was enqueued despite standing blocking changes_requested")
	}
	if len(client.posted) != 1 {
		t.Fatalf("posted comments = %d, want 1", len(client.posted))
	}
	body := client.posted[0].body
	if !strings.Contains(body, "prior-review-7") || !strings.Contains(body, "missing bounds check") || !strings.Contains(body, "/gitmoot audit review --full") {
		t.Fatalf("ack body = %q, want standing objection, finding, and --full hint", body)
	}

	// Explicit --full override dispatches a normal review with --full stripped.
	client.comments[7] = append(client.comments[7], github.IssueComment{
		ID: 202, Body: "/gitmoot audit review --full recheck after main fix", Author: "alice",
	})
	if err := d.PollOnce(ctx); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	fullJobID := jobID(repo, 7, 202, 0, "audit", "review")
	job, err := store.GetJob(ctx, fullJobID)
	if err != nil {
		t.Fatalf("expected --full comment to enqueue job %s, got: %v", fullJobID, err)
	}
	payload, err := workflow.DecodeJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}
	if payload.Instructions != "recheck after main fix" {
		t.Fatalf("instructions = %q, want --full stripped", payload.Instructions)
	}
}
