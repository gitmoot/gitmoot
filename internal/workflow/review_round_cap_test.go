package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
)

const roundCapRepo = "gitmoot/gitmoot"

// seedReviewedHeads records one completed review verdict per head on the PR.
func seedReviewedHeads(t *testing.T, store *db.Store, heads ...string) {
	t.Helper()
	for i, head := range heads {
		insertCompletedJob(t, store, db.Job{ID: fmt.Sprintf("prior-review-%d", i), Agent: "audit", Type: "review"}, JobPayload{
			Repo: roundCapRepo, PullRequest: 7, HeadSHA: head,
			Result: &AgentResult{Decision: "changes_requested", Severity: "P1", Summary: "prior round"},
		})
	}
}

// runCappedReview runs a review of head h-new through Mailbox.Run with the
// given result output and a round cap of 4, and returns the stored payload.
func runCappedReview(t *testing.T, store *db.Store, id, output string, scope *ReviewScope) JobPayload {
	t.Helper()
	ctx := context.Background()
	mailbox := Mailbox{store: store, resultCheckMode: ResultChecksOff, reviewRoundCap: func(string) int { return 4 }}
	if _, err := mailbox.Enqueue(ctx, JobRequest{ID: id, Agent: "audit", Action: "review", Repo: roundCapRepo,
		PullRequest: 7, HeadSHA: "h-new", ReviewScope: scope}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	agent := shellAgent()
	agent.Role = "reviewer"
	if _, err := mailbox.Run(ctx, id, agent, &fakeDelivery{outputs: []string{output}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	payload, err := unmarshalPayload(job.Payload)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

const lateRoundOutput = `{"gitmoot_result":{"decision":"changes_requested","severity":"P1","summary":"one old defect, one new nit","evidence":"executed","findings":[` +
	`{"severity":"P1","title":"old defect found late","detail":"the parser drops the last row","file":"a.go","line":3,"in_delta":false},` +
	`{"severity":"P2","title":"new edge case","detail":"empty input logs twice","file":"b.go","line":9,"in_delta":true}` +
	`],"changes_made":[],"tests_run":["go test ./..."],"needs":[]}}`

func TestReviewRoundCapDefersOutOfDeltaFindingsFromTheCapRound(t *testing.T) {
	scope := &ReviewScope{PreviousHeadSHA: "h3", MergeBase: "base", ChangedFiles: []string{"b.go"}}

	t.Run("round 4 defers the pre-existing P1 and no longer blocks at P1", func(t *testing.T) {
		store := openTestStore(t)
		seedReviewedHeads(t, store, "h1", "h2", "h3")
		payload := runCappedReview(t, store, "review-round-4", lateRoundOutput, scope)
		stamp := payload.Result.RoundCap
		if stamp == nil || stamp.Round != 4 || stamp.Cap != 4 || stamp.Severity != "P2" ||
			len(stamp.Deferred) != 1 || stamp.Deferred[0] != 0 {
			t.Fatalf("round cap stamp = %+v, want round 4 cap 4 severity P2 deferring finding 0", stamp)
		}
		if got := effectiveReviewDecision(payload.Result, "P1"); got != "approved" {
			t.Fatalf("effective decision at blocking severity P1 = %q, want approved: only the P2 still blocks", got)
		}
		if got := effectiveReviewDecision(payload.Result, "P2"); got != "changes_requested" {
			t.Fatalf("effective decision at blocking severity P2 = %q, want changes_requested: the in-delta P2 still blocks", got)
		}
	})

	t.Run("round 3 is below the cap and keeps every finding blocking", func(t *testing.T) {
		store := openTestStore(t)
		seedReviewedHeads(t, store, "h1", "h2")
		payload := runCappedReview(t, store, "review-round-3", lateRoundOutput, scope)
		if payload.Result.RoundCap != nil {
			t.Fatalf("round 3 stamped %+v, want no stamp below the cap", payload.Result.RoundCap)
		}
		if got := effectiveReviewDecision(payload.Result, "P1"); got != "changes_requested" {
			t.Fatalf("effective decision = %q, want changes_requested", got)
		}
	})

	t.Run("reviews repeated at one head count as one round", func(t *testing.T) {
		store := openTestStore(t)
		seedReviewedHeads(t, store, "h1", "h2", "h2", "h-new")
		payload := runCappedReview(t, store, "review-same-head", lateRoundOutput, scope)
		if payload.Result.RoundCap != nil {
			t.Fatalf("stamped %+v; two prior heads plus this one is round 3", payload.Result.RoundCap)
		}
	})

	t.Run("a review without a prior-head scope keeps every finding blocking", func(t *testing.T) {
		store := openTestStore(t)
		seedReviewedHeads(t, store, "h1", "h2", "h3")
		payload := runCappedReview(t, store, "review-full", lateRoundOutput, nil)
		if payload.Result.RoundCap != nil {
			t.Fatalf("unscoped review stamped %+v, want no stamp", payload.Result.RoundCap)
		}
	})
}

func TestClassifyRoundCapFindings(t *testing.T) {
	scope := &ReviewScope{PreviousHeadSHA: "h3"}
	finding := func(fields map[string]any) json.RawMessage {
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	cases := []struct {
		name         string
		findings     []json.RawMessage
		wantStamped  bool
		wantSeverity string
		wantDeferred []int
	}{
		{name: "P0 out of delta still blocks", findings: []json.RawMessage{
			finding(map[string]any{"severity": "P0", "title": "secret leak", "in_delta": false}),
			finding(map[string]any{"severity": "P2", "title": "old nit", "in_delta": false}),
		}, wantStamped: true, wantSeverity: "P0", wantDeferred: []int{1}},
		{name: "a continued finding still blocks", findings: []json.RawMessage{
			finding(map[string]any{"severity": "P1", "title": "still broken", "continues_uid": "gitmoot/gitmoot#7-f1", "in_delta": false}),
			finding(map[string]any{"severity": "P1", "title": "old defect", "in_delta": false}),
		}, wantStamped: true, wantSeverity: "P1", wantDeferred: []int{1}},
		{name: "a finding that does not say stays in the delta", findings: []json.RawMessage{
			finding(map[string]any{"severity": "P1", "title": "unsaid"}),
			finding(map[string]any{"severity": "P1", "title": "string false", "in_delta": "false"}),
		}, wantStamped: false},
		{name: "every open finding deferred leaves nothing blocking", findings: []json.RawMessage{
			finding(map[string]any{"severity": "P1", "title": "old defect", "in_delta": false}),
			finding(map[string]any{"severity": "P1", "title": "answered", "state": "answered", "file": "a.go", "rationale": "fixed"}),
		}, wantStamped: true, wantSeverity: "", wantDeferred: []int{0}},
		{name: "an open finding without a canonical severity disables the cap", findings: []json.RawMessage{
			finding(map[string]any{"severity": "high", "title": "unranked", "in_delta": true}),
			finding(map[string]any{"severity": "P1", "title": "old defect", "in_delta": false}),
		}, wantStamped: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stamp, ok := classifyRoundCapFindings(&AgentResult{Decision: "changes_requested", Severity: "P1", Evidence: EvidenceExecuted, TestsRun: ResultStringList{"go test"}, Findings: tc.findings}, scope)
			if ok != tc.wantStamped {
				t.Fatalf("stamped = %v (%+v), want %v", ok, stamp, tc.wantStamped)
			}
			if !ok {
				return
			}
			if stamp.Severity != tc.wantSeverity || fmt.Sprint(stamp.Deferred) != fmt.Sprint(tc.wantDeferred) {
				t.Fatalf("stamp = %+v, want severity %q deferred %v", stamp, tc.wantSeverity, tc.wantDeferred)
			}
		})
	}
}

func TestAgentResultCarryingRoundCapIsRefused(t *testing.T) {
	_, err := ExtractAgentResult(`{"gitmoot_result":{"decision":"approved","summary":"s","findings":[],"changes_made":[],"tests_run":[],"needs":[],"round_cap":{"round":9,"cap":4,"severity":"","deferred":[0]}}}`)
	if err == nil || !strings.Contains(err.Error(), "round_cap") {
		t.Fatalf("err = %v, want the engine-owned round_cap field refused", err)
	}
}

func TestRoundCapDeferredFindingsAreFiledAndKeptOutOfTheLedger(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)
	engine := testEngine(store)
	var calls []postMergeIssueCall
	engine.PostMergeFollowUpIssue = func(_ context.Context, repo, title, body string, labels []string) (string, error) {
		calls = append(calls, postMergeIssueCall{repo, title, body, labels})
		return "https://github.com/gitmoot/gitmoot/issues/901", nil
	}
	job := db.Job{ID: "capped-review", Agent: "audit", Type: "review"}
	result := &AgentResult{Decision: "changes_requested", Severity: "P1", Summary: "late round", Evidence: EvidenceExecuted,
		TestsRun: ResultStringList{"go test ./..."},
		Findings: []json.RawMessage{
			rawPostMergeFinding(t, map[string]any{"severity": "P1", "title": "old defect found late", "detail": "the parser drops the last row", "file": "a.go", "line": 3, "in_delta": false}),
			rawPostMergeFinding(t, map[string]any{"severity": "P2", "title": "new edge case", "detail": "empty input logs twice", "file": "b.go", "line": 9, "in_delta": true}),
		},
		RoundCap: &ReviewRoundCap{Round: 5, Cap: 4, Severity: "P2", Deferred: []int{0}},
	}
	payload := JobPayload{Repo: roundCapRepo, PullRequest: 7, HeadSHA: "0bd967c5ba8e506607bd3a9999a94a4db5b881b4", ReviewRequester: "gitmoot", Result: result}
	insertCompletedJob(t, store, job, payload)
	stored, err := store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := engine.RecordReviewFindingsToLedger(ctx, stored, payload); err != nil {
		t.Fatalf("RecordReviewFindingsToLedger: %v", err)
	}
	for range 2 {
		engine.fileRoundCapFollowUps(ctx, stored, payload)
	}

	rows, err := store.ListReviewFindingObservations(ctx, roundCapRepo, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Severity != "P2" {
		t.Fatalf("ledger rows = %+v, want only the in-delta P2: the deferred P1 must not hold the merge", rows)
	}
	if len(calls) != 1 {
		t.Fatalf("issue calls = %d, want one issue for the one deferred finding across both passes: %+v", len(calls), calls)
	}
	call := calls[0]
	if call.repo != roundCapRepo || !strings.HasPrefix(call.title, "[review-deferred] P1: old defect found late") ||
		strings.Join(call.labels, ",") != "review-deferred,agent:gitmoot" ||
		!strings.Contains(call.body, "finding-uid: capped-review/0") || !strings.Contains(call.body, "a.go:3") {
		t.Fatalf("issue call = %+v", call)
	}
}
