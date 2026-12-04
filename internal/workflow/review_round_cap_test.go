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

// roundCapFiler is a fake follow-up issue hook that records each call and
// returns err when set, or a URL numbered by call.
type roundCapFiler struct {
	calls []FollowUpIssue
	err   error
}

func (f *roundCapFiler) file(_ context.Context, issue FollowUpIssue) (string, error) {
	f.calls = append(f.calls, issue)
	if f.err != nil {
		return "", f.err
	}
	return fmt.Sprintf("https://github.com/gitmoot/gitmoot/issues/%d", 900+len(f.calls)), nil
}

// runCappedReview runs a review of head h-new through Mailbox.Run with the
// given result output and a round cap of 4, and returns the stored payload.
func runCappedReview(t *testing.T, store *db.Store, id, output string, scope *ReviewScope) JobPayload {
	t.Helper()
	return runCappedReviewFiling(t, store, id, output, scope, &roundCapFiler{})
}

func runCappedReviewFiling(t *testing.T, store *db.Store, id, output string, scope *ReviewScope, filer *roundCapFiler) JobPayload {
	t.Helper()
	return runReviewWithCaps(t, store, id, output, scope, 4, 0, filer)
}

func runReviewWithCaps(t *testing.T, store *db.Store, id, output string, scope *ReviewScope, capLimit, stopLimit int, filer *roundCapFiler) JobPayload {
	t.Helper()
	return runReviewAtHeadWithCaps(t, store, id, "h-new", output, scope, capLimit, stopLimit, filer)
}

func runReviewAtHeadWithCaps(t *testing.T, store *db.Store, id, head, output string, scope *ReviewScope, capLimit, stopLimit int, filer *roundCapFiler) JobPayload {
	t.Helper()
	ctx := context.Background()
	mailbox := Mailbox{
		store:               store,
		resultCheckMode:     ResultChecksOff,
		reviewRoundLimits:   func(string) (int, int) { return capLimit, stopLimit },
		reviewFollowUpIssue: filer.file,
	}
	if _, err := mailbox.Enqueue(ctx, JobRequest{ID: id, Agent: "audit", Action: "review", Repo: roundCapRepo,
		PullRequest: 7, HeadSHA: head, ReviewScope: scope, ReviewRequester: "gitmoot"}); err != nil {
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
			split, ok := classifyRoundCapFindings(&AgentResult{Decision: "changes_requested", Severity: "P1", Evidence: EvidenceExecuted, TestsRun: ResultStringList{"go test"}, Findings: tc.findings}, scope)
			if ok != tc.wantStamped {
				t.Fatalf("stamped = %v (%+v), want %v", ok, split, tc.wantStamped)
			}
			if !ok {
				return
			}
			var deferred []int
			for _, candidate := range split.candidates {
				deferred = append(deferred, candidate.index)
			}
			if split.severity != tc.wantSeverity || fmt.Sprint(deferred) != fmt.Sprint(tc.wantDeferred) {
				t.Fatalf("split = %+v, want severity %q deferred %v", split, tc.wantSeverity, tc.wantDeferred)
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

func TestRoundCapFilesEachDeferredFindingBeforeTheVerdictSettles(t *testing.T) {
	scope := &ReviewScope{PreviousHeadSHA: "h3", MergeBase: "base", ChangedFiles: []string{"b.go"}}
	store := openTestStore(t)
	seedReviewedHeads(t, store, "h1", "h2", "h3")
	filer := &roundCapFiler{}
	payload := runCappedReviewFiling(t, store, "capped-review", lateRoundOutput, scope, filer)
	if len(filer.calls) != 1 {
		t.Fatalf("issue calls = %+v, want one for the one deferred finding", filer.calls)
	}
	call := filer.calls[0]
	if call.Repo != roundCapRepo || call.UID != "capped-review@0/0" ||
		!strings.HasPrefix(call.Title, "[review-deferred] P1: old defect found late") ||
		strings.Join(call.Labels, ",") != "review-deferred,agent:gitmoot" ||
		strings.Contains(call.Body, "finding-uid:") || !strings.Contains(call.Body, "a.go:3") {
		t.Fatalf("issue call = %+v", call)
	}
	stamp := payload.Result.RoundCap
	if stamp == nil || fmt.Sprint(stamp.Issues) != "[https://github.com/gitmoot/gitmoot/issues/901]" {
		t.Fatalf("stamp = %+v, want the filed issue recorded", stamp)
	}
}

func TestRoundCapFindingWhoseIssueCannotBeFiledKeepsBlocking(t *testing.T) {
	scope := &ReviewScope{PreviousHeadSHA: "h3", MergeBase: "base", ChangedFiles: []string{"b.go"}}
	store := openTestStore(t)
	seedReviewedHeads(t, store, "h1", "h2", "h3")
	filer := &roundCapFiler{err: fmt.Errorf("github is down")}
	payload := runCappedReviewFiling(t, store, "capped-review-unfiled", lateRoundOutput, scope, filer)
	if len(filer.calls) != 1 {
		t.Fatalf("issue calls = %d, want the one attempt", len(filer.calls))
	}
	if payload.Result.RoundCap != nil {
		t.Fatalf("stamped %+v although no issue was filed", payload.Result.RoundCap)
	}
	if got := effectiveReviewDecision(payload.Result, "P1"); got != "changes_requested" {
		t.Fatalf("effective decision = %q, want changes_requested: an unfiled finding must keep blocking", got)
	}
	events, err := store.ListJobEvents(context.Background(), "capped-review-unfiled")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		found = found || event.Kind == ReviewRoundCapFilingFailedEventKind
	}
	if !found {
		t.Fatalf("events = %+v, want a %s event", events, ReviewRoundCapFilingFailedEventKind)
	}
}

func TestRoundCapUnfiledFindingTurnsACapAwareApprovalBlocking(t *testing.T) {
	scope := &ReviewScope{PreviousHeadSHA: "h3", MergeBase: "base", ChangedFiles: []string{"b.go"}}
	store := openTestStore(t)
	seedReviewedHeads(t, store, "h1", "h2", "h3")
	approvedOutput := strings.Replace(strings.Replace(lateRoundOutput, `"decision":"changes_requested","severity":"P1"`, `"decision":"approved","severity":"P3"`, 1),
		`"in_delta":true`, `"in_delta":false`, 1)
	payload := runCappedReviewFiling(t, store, "capped-approval-unfiled", approvedOutput, scope, &roundCapFiler{err: fmt.Errorf("github is down")})
	if payload.Result.Decision != "changes_requested" || payload.Result.Severity != "P1" {
		t.Fatalf("verdict = %s %s, want changes_requested P1: the reviewer approved expecting the P1 to be filed", payload.Result.Decision, payload.Result.Severity)
	}
	if got := effectiveReviewDecision(payload.Result, "P1"); got != "changes_requested" {
		t.Fatalf("effective decision = %q, want changes_requested", got)
	}
}

func TestRejectedVerdictIsNotAReviewRound(t *testing.T) {
	store := openTestStore(t)
	seedReviewedHeads(t, store, "h1", "h2")
	encoded, err := marshalPayload(JobPayload{Repo: roundCapRepo, PullRequest: 7, HeadSHA: "h3",
		Result: &AgentResult{Decision: "changes_requested", Severity: "P1", Summary: "refused by result checks"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateJobWithEvent(context.Background(), db.Job{ID: "rejected-review", Agent: "audit", Type: "review",
		State: string(JobFailed), Payload: encoded}, db.JobEvent{Kind: string(JobFailed), Message: "result checks failed"}); err != nil {
		t.Fatal(err)
	}
	round, err := reviewRoundAtHead(context.Background(), store, "this-review", roundCapRepo, 7, "h-new")
	if err != nil {
		t.Fatal(err)
	}
	if round != 3 {
		t.Fatalf("round = %d, want 3: the failed job's verdict at h3 is not a round", round)
	}
}

func TestDeferredFindingsAreKeptOutOfTheLedgerAndTheNextRound(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)
	engine := testEngine(store)
	job := db.Job{ID: "capped-review", Agent: "audit", Type: "review"}
	result := &AgentResult{Decision: "changes_requested", Severity: "P1", Summary: "late round", Evidence: EvidenceExecuted,
		TestsRun: ResultStringList{"go test ./..."},
		Findings: []json.RawMessage{
			rawPostMergeFinding(t, map[string]any{"severity": "P1", "title": "old defect found late", "detail": "the parser drops the last row", "file": "a.go", "line": 3, "in_delta": false}),
			rawPostMergeFinding(t, map[string]any{"severity": "P2", "title": "new edge case", "detail": "empty input logs twice", "file": "b.go", "line": 9, "in_delta": true}),
		},
		RoundCap: &ReviewRoundCap{Round: 5, Cap: 4, Severity: "P2", Deferred: []int{0}, Issues: []string{"https://github.com/gitmoot/gitmoot/issues/901"}},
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
	rows, err := store.ListReviewFindingObservations(ctx, roundCapRepo, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Severity != "P2" {
		t.Fatalf("ledger rows = %+v, want only the in-delta P2: the deferred P1 must not hold the merge", rows)
	}

	named := NamedReviewFindings(*result)
	if len(named) != 1 || !strings.Contains(named[0], "new edge case") {
		t.Fatalf("named findings = %q, want only the in-delta P2 carried into the next round", named)
	}
	allDeferred := *result
	allDeferred.Findings = result.Findings[:1]
	allDeferred.RoundCap = &ReviewRoundCap{Round: 5, Cap: 4, Deferred: []int{0}}
	if named := NamedReviewFindings(allDeferred); len(named) != 0 {
		t.Fatalf("named findings = %q, want none: the summary must not stand in for filed findings", named)
	}
}

const stopRoundOutput = `{"gitmoot_result":{"decision":"changes_requested","severity":"P1","summary":"in-delta and continued findings","evidence":"executed","findings":[` +
	`{"severity":"P1","title":"in-delta edge case","detail":"fails on empty header","file":"a.go","line":12,"in_delta":true,"regression_vs_base":false},` +
	`{"severity":"P1","title":"continued finding","detail":"still logs twice","file":"b.go","line":24,"continues_uid":"gitmoot/gitmoot#7-f1"}` +
	`],"changes_made":[],"tests_run":["go test ./..."],"needs":[]}}`

func TestReviewStopRoundDefersNonP0NonRegressionIntoOneIssue(t *testing.T) {
	scope := &ReviewScope{PreviousHeadSHA: "h5", MergeBase: "base", ChangedFiles: []string{"a.go", "b.go"}}
	store := openTestStore(t)
	seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
	filer := &roundCapFiler{}
	payload := runReviewWithCaps(t, store, "stop-review", stopRoundOutput, scope, 4, 6, filer)

	if len(filer.calls) != 1 {
		t.Fatalf("issue calls = %d, want 1 combined stop-round issue", len(filer.calls))
	}
	call := filer.calls[0]
	if call.Repo != roundCapRepo || call.UID != "stop-review@0:stop" ||
		call.Title != "[review-deferred] PR #7: 2 finding(s) deferred at review round 6" ||
		strings.Join(call.Labels, ",") != "review-deferred,agent:gitmoot" {
		t.Fatalf("issue call = %+v", call)
	}
	for _, want := range []string{"stop round (6)", "in-delta edge case", "a.go:12", "fails on empty header", "continued finding", "b.go:24", "still logs twice", "h-new", "stop-review"} {
		if !strings.Contains(call.Body, want) {
			t.Fatalf("issue body missing %q:\n%s", want, call.Body)
		}
	}
	stamp := payload.Result.RoundCap
	const wantURL = "https://github.com/gitmoot/gitmoot/issues/901"
	if stamp == nil || stamp.Round != 6 || stamp.Cap != 4 || stamp.Stop != 6 || stamp.Severity != "" ||
		fmt.Sprint(stamp.Deferred) != "[0 1]" ||
		fmt.Sprint(stamp.Issues) != fmt.Sprintf("[%s %s]", wantURL, wantURL) {
		t.Fatalf("stamp = %+v, want round=6 cap=4 stop=6 severity=\"\" deferred=[0 1] issues=[%s %s]", stamp, wantURL, wantURL)
	}
	if got := effectiveReviewDecision(payload.Result, "P3"); got != "approved" {
		t.Fatalf("effective decision = %q, want approved", got)
	}
	events, err := store.ListJobEvents(context.Background(), "stop-review")
	if err != nil {
		t.Fatal(err)
	}
	foundStopEvent := false
	for _, event := range events {
		if event.Kind == ReviewRoundCapAppliedEventKind && strings.Contains(event.Message, "stop round 6") {
			foundStopEvent = true
		}
	}
	if !foundStopEvent {
		t.Fatalf("events = %+v, want %s mentioning stop round 6", events, ReviewRoundCapAppliedEventKind)
	}
}

func TestReviewStopRoundWorksWhenRoundCapDisabled(t *testing.T) {
	store := openTestStore(t)
	seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
	filer := &roundCapFiler{}
	payload := runReviewWithCaps(t, store, "stop-no-cap", stopRoundOutput, nil, 0, 6, filer)
	if len(filer.calls) != 1 {
		t.Fatalf("issue calls = %d, want 1", len(filer.calls))
	}
	stamp := payload.Result.RoundCap
	if stamp == nil || stamp.Round != 6 || stamp.Cap != 0 || stamp.Stop != 6 || stamp.Severity != "" || len(stamp.Deferred) != 2 {
		t.Fatalf("stamp = %+v, want round=6 cap=0 stop=6 severity=\"\" with 2 deferred", stamp)
	}
}

func TestReviewStopRoundKeepsP0AndRegressionsBlocking(t *testing.T) {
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
		{
			name: "P0 still blocks while non-regression P1 defers",
			findings: []json.RawMessage{
				finding(map[string]any{"severity": "P0", "title": "auth bypass", "regression_vs_base": false}),
				finding(map[string]any{"severity": "P1", "title": "in-delta bug", "in_delta": true}),
			},
			wantStamped: true, wantSeverity: "P0", wantDeferred: []int{1},
		},
		{
			name: "regression_vs_base true still blocks while non-regression defers",
			findings: []json.RawMessage{
				finding(map[string]any{"severity": "P1", "title": "broke base behavior", "regression_vs_base": true}),
				finding(map[string]any{"severity": "P1", "title": "new feature edge case", "regression_vs_base": false}),
			},
			wantStamped: true, wantSeverity: "P1", wantDeferred: []int{1},
		},
		{
			name: "string true on regression_vs_base still blocks",
			findings: []json.RawMessage{
				finding(map[string]any{"severity": "P1", "title": "quoted regression", "regression_vs_base": "true"}),
				finding(map[string]any{"severity": "P2", "title": "minor nit"}),
			},
			wantStamped: true, wantSeverity: "P1", wantDeferred: []int{1},
		},
		{
			name: "only P0 and regressions leaves nothing to defer",
			findings: []json.RawMessage{
				finding(map[string]any{"severity": "P0", "title": "crash"}),
				finding(map[string]any{"severity": "P1", "title": "regression", "regression_vs_base": true}),
			},
			wantStamped: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			split, ok := classifyStopRoundFindings(&AgentResult{
				Decision: "changes_requested", Severity: "P1", Evidence: EvidenceExecuted,
				TestsRun: ResultStringList{"go test"}, Findings: tc.findings,
			})
			if ok != tc.wantStamped {
				t.Fatalf("stamped = %v (%+v), want %v", ok, split, tc.wantStamped)
			}
			if !ok {
				return
			}
			var deferred []int
			for _, candidate := range split.candidates {
				deferred = append(deferred, candidate.index)
			}
			if split.severity != tc.wantSeverity || fmt.Sprint(deferred) != fmt.Sprint(tc.wantDeferred) {
				t.Fatalf("split = %+v, want severity %q deferred %v", split, tc.wantSeverity, tc.wantDeferred)
			}
		})
	}
}

func TestReviewStopRoundBetweenCapAndStopKeepsRoundCapRule(t *testing.T) {
	scope := &ReviewScope{PreviousHeadSHA: "h4", MergeBase: "base", ChangedFiles: []string{"b.go"}}
	store := openTestStore(t)
	seedReviewedHeads(t, store, "h1", "h2", "h3", "h4")
	filer := &roundCapFiler{}
	payload := runReviewWithCaps(t, store, "between-cap-and-stop", lateRoundOutput, scope, 4, 6, filer)
	stamp := payload.Result.RoundCap
	if stamp == nil || stamp.Round != 5 || stamp.Cap != 4 || stamp.Stop != 0 || stamp.Severity != "P2" ||
		fmt.Sprint(stamp.Deferred) != "[0]" {
		t.Fatalf("stamp = %+v, want round=5 cap=4 stop=0 severity=P2 deferred=[0]", stamp)
	}
}

func TestReviewStopRoundZeroDisablesStopStage(t *testing.T) {
	scope := &ReviewScope{PreviousHeadSHA: "h5", MergeBase: "base", ChangedFiles: []string{"a.go", "b.go"}}
	store := openTestStore(t)
	seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
	filer := &roundCapFiler{}
	payload := runReviewWithCaps(t, store, "stop-disabled", stopRoundOutput, scope, 4, 0, filer)
	if len(filer.calls) != 0 {
		t.Fatalf("issue calls = %d, want 0 when stop_round=0 and all findings are in-delta or continued", len(filer.calls))
	}
	if payload.Result.RoundCap != nil {
		t.Fatalf("stamp = %+v, want nil when stop_round=0", payload.Result.RoundCap)
	}
}

func TestReviewStopRoundFilingFailureKeepsAllBlocking(t *testing.T) {
	scope := &ReviewScope{PreviousHeadSHA: "h5", MergeBase: "base", ChangedFiles: []string{"a.go"}}
	store := openTestStore(t)
	seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
	approvedOutput := strings.Replace(stopRoundOutput, `"decision":"changes_requested","severity":"P1"`, `"decision":"approved","severity":"P3"`, 1)
	filer := &roundCapFiler{err: fmt.Errorf("github unavailable")}
	payload := runReviewWithCaps(t, store, "stop-filing-failed", approvedOutput, scope, 4, 6, filer)
	if len(filer.calls) != 1 {
		t.Fatalf("issue calls = %d, want 1 attempt", len(filer.calls))
	}
	if payload.Result.RoundCap != nil {
		t.Fatalf("stamp = %+v, want nil on filing failure", payload.Result.RoundCap)
	}
	if payload.Result.Decision != "changes_requested" || payload.Result.Severity != "P1" {
		t.Fatalf("verdict = %s %s, want changes_requested P1", payload.Result.Decision, payload.Result.Severity)
	}
	if got := effectiveReviewDecision(payload.Result, "P1"); got != "changes_requested" {
		t.Fatalf("effective decision = %q, want changes_requested", got)
	}
	events, err := store.ListJobEvents(context.Background(), "stop-filing-failed")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		found = found || event.Kind == ReviewRoundCapFilingFailedEventKind
	}
	if !found {
		t.Fatalf("events = %+v, want %s", events, ReviewRoundCapFilingFailedEventKind)
	}
}

func TestReviewStopRoundCommentAndBudgetWording(t *testing.T) {
	result := &AgentResult{
		Decision: "changes_requested",
		Severity: "P1",
		Summary:  "deferred at stop round",
		RoundCap: &ReviewRoundCap{Round: 6, Cap: 4, Stop: 6, Severity: "", Deferred: []int{0, 1}, Issues: []string{"https://github.com/gitmoot/gitmoot/issues/901", "https://github.com/gitmoot/gitmoot/issues/901"}},
	}
	comment := RenderJobResultComment(JobResultComment{
		JobType:                "review",
		Result:                 result,
		ReviewBlockingSeverity: "P1",
	})
	if !strings.Contains(comment, "stop round 6") {
		t.Fatalf("comment missing stop round wording:\n%s", comment)
	}

	ctx := context.Background()
	store := openEngineStore(t)
	engine := testEngine(store)
	job := db.Job{ID: "stop-budget-job", Agent: "audit", Type: "review"}
	payload := JobPayload{Repo: roundCapRepo, PullRequest: 7, HeadSHA: "abc", Result: result}
	insertCompletedJob(t, store, job, payload)
	if err := engine.recordFoldedReviewOutcome(ctx, job, payload); err != nil {
		t.Fatalf("recordFoldedReviewOutcome: %v", err)
	}
	events, err := store.ListJobEvents(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Kind == ReviewApprovedWithNotesEventKind && strings.Contains(event.Message, "stop round 6") {
			found = true
		}
	}
	if !found {
		t.Fatalf("events = %+v, want %s mentioning stop round 6", events, ReviewApprovedWithNotesEventKind)
	}
}

// A finding the stop round files that CONTINUES a prior ledger finding must
// stop holding the merge: the prior P1 is an obligation the merge gate checks,
// so the deferral is recorded against it, naming the follow-up issue.
func TestReviewStopRoundDeferredContinuationNoLongerHoldsTheMerge(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)
	const priorHead = "1111111111111111111111111111111111111111"
	const head = "2222222222222222222222222222222222222222"
	uid, err := store.RecordReviewFindingObservation(ctx, db.ReviewFindingObservation{
		Repo: roundCapRepo, PullRequest: 7, HeadSHA: priorHead, ObserverJob: "prior-review", SourceJob: "prior-review",
		State: db.FindingOpen, Severity: "P1", Title: "parser drops the last row", File: "a.go", Line: 3,
		EvidenceKind: db.EvidenceQuoted,
	})
	if err != nil {
		t.Fatalf("seed prior finding: %v", err)
	}
	if err := EnsureLedgerObligationsObserved(ctx, store, roundCapRepo, 7, head, LedgerScope{}); err == nil || !strings.Contains(err.Error(), uid) {
		t.Fatalf("before the stop round the prior P1 must hold the merge, got %v", err)
	}
	seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
	output := `{"gitmoot_result":{"decision":"changes_requested","severity":"P1","summary":"round six","findings":[` +
		`{"severity":"P1","title":"parser still drops the last row","detail":"the off-by-one is unchanged","file":"a.go","line":3,"continues_uid":"` + uid + `","regression_vs_base":false},` +
		`{"severity":"P2","title":"log line repeats","detail":"logged twice per retry","file":"b.go","line":9,"regression_vs_base":false}` +
		`],"changes_made":[],"tests_run":[],"needs":[]}}`
	filer := &roundCapFiler{}
	payload := runReviewAtHeadWithCaps(t, store, "stop-continuation", head, output, nil, 4, 6, filer)
	if stamp := payload.Result.RoundCap; stamp == nil || fmt.Sprint(stamp.Deferred) != "[0 1]" {
		t.Fatalf("stamp = %+v, want both findings deferred", stamp)
	}
	job, err := store.GetJob(ctx, "stop-continuation")
	if err != nil {
		t.Fatal(err)
	}
	if err := testEngine(store).RecordReviewFindingsToLedger(ctx, job, payload); err != nil {
		t.Fatalf("RecordReviewFindingsToLedger: %v", err)
	}
	if err := EnsureLedgerObligationsObserved(ctx, store, roundCapRepo, 7, head, LedgerScope{}); err != nil {
		t.Fatalf("a continuation filed at the stop round still holds the merge: %v", err)
	}
	rows, err := store.ListReviewFindingObservations(ctx, roundCapRepo, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("ledger rows = %+v, want the prior finding and its deferral only", rows)
	}
	deferral := rows[0]
	if deferral.HeadSHA != head {
		deferral = rows[1]
	}
	if deferral.FindingUID != uid || deferral.HeadSHA != head || deferral.State != db.FindingWithdrawn ||
		!strings.Contains(deferral.WithdrawReason, "stop round 6") ||
		!strings.Contains(deferral.WithdrawReason, "https://github.com/gitmoot/gitmoot/issues/901") {
		t.Fatalf("deferral row = %+v, want %s withdrawn at %s naming stop round 6 and its issue", deferral, uid, head)
	}
	events, err := store.ListJobEvents(ctx, "stop-continuation")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Kind == ledgerSkippedEventKind && strings.Contains(event.Message, "finding[1]") &&
			strings.Contains(event.Message, "deferred by the review stop round 6") {
			found = true
		}
	}
	if !found {
		t.Fatalf("events = %+v, want finding[1] skipped as deferred by the review stop round 6", events)
	}
}

// A finding that carries only severity, file and rationale still reads as a
// finding in the combined issue: the rationale is its detail and its heading.
func TestReviewStopRoundIssueRendersARationaleOnlyFinding(t *testing.T) {
	store := openTestStore(t)
	seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
	output := `{"gitmoot_result":{"decision":"changes_requested","severity":"P2","summary":"one concern","findings":[` +
		`{"severity":"P2","file":"c.go","rationale":"the retry loop never backs off"}` +
		`],"changes_made":[],"tests_run":[],"needs":[]}}`
	filer := &roundCapFiler{}
	runReviewWithCaps(t, store, "stop-rationale", output, nil, 0, 6, filer)
	if len(filer.calls) != 1 {
		t.Fatalf("issue calls = %d, want 1", len(filer.calls))
	}
	body := filer.calls[0].Body
	if !strings.Contains(body, "### [P2] the retry loop never backs off\n") ||
		strings.Count(body, "the retry loop never backs off") < 2 {
		t.Fatalf("issue body must use the rationale as heading and detail:\n%s", body)
	}
}
