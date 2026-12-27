package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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
// returns err when set, no URL when noURL is set, or a URL numbered by call.
// noReceipt also refuses the local receipt a failed filing falls back to
// (#3085), the one path on which a finding still keeps blocking.
type roundCapFiler struct {
	calls     []FollowUpIssue
	err       error
	noURL     bool
	noReceipt bool
}

func (f *roundCapFiler) refuseReceipt(context.Context, db.ReviewDeferralFiling, string, time.Time, time.Time) error {
	return errors.New("receipt store refused the write")
}

func (f *roundCapFiler) file(_ context.Context, issue FollowUpIssue) (string, error) {
	f.calls = append(f.calls, issue)
	if f.err != nil {
		return "", f.err
	}
	if f.noURL {
		return "", nil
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
	if filer.noReceipt {
		mailbox.recordDeferralReceipt = filer.refuseReceipt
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
	`{"severity":"P1","title":"old defect found late","detail":"the parser drops the last row","file":"a.go","line":3,"in_delta":false,"trigger":"parsing a 2-row CSV without trailing newline"},` +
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
			finding(map[string]any{"severity": "P1", "title": "still broken", "continues_uid": "gitmoot/gitmoot#7-f1", "in_delta": false, "trigger": "real request"}),
			finding(map[string]any{"severity": "P1", "title": "old defect", "in_delta": false, "trigger": "real request"}),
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
	filer := &roundCapFiler{err: fmt.Errorf("github is down"), noReceipt: true}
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
	payload := runCappedReviewFiling(t, store, "capped-approval-unfiled", approvedOutput, scope, &roundCapFiler{err: fmt.Errorf("github is down"), noReceipt: true})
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
	allDeferred.RoundCap = &ReviewRoundCap{Round: 5, Cap: 4, Deferred: []int{0}, Issues: []string{"https://github.com/gitmoot/gitmoot/issues/901"}}
	if named := NamedReviewFindings(allDeferred); len(named) != 0 {
		t.Fatalf("named findings = %q, want none: the summary must not stand in for filed findings", named)
	}
}

const stopRoundOutput = `{"gitmoot_result":{"decision":"changes_requested","severity":"P1","summary":"in-delta and continued findings","evidence":"executed","findings":[` +
	`{"severity":"P1","title":"in-delta edge case","detail":"fails on empty header","file":"a.go","line":12,"in_delta":true,"regression_vs_base":false,"trigger":"HTTP request with empty X-Header"},` +
	`{"severity":"P1","title":"continued finding","detail":"still logs twice","file":"b.go","line":24,"continues_uid":"gitmoot/gitmoot#7-f1","trigger":"normal startup"}` +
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

func TestReviewStopRoundKeepsP0AndP1RegressionsBlocking(t *testing.T) {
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
				finding(map[string]any{"severity": "P1", "title": "broke base behavior", "regression_vs_base": true, "trigger": "POST /sync", "base_vs_head": map[string]any{"base": "returns 200", "head": "returns 500"}}),
				finding(map[string]any{"severity": "P1", "title": "new feature edge case", "regression_vs_base": false, "trigger": "POST /new"}),
			},
			wantStamped: true, wantSeverity: "P1", wantDeferred: []int{1},
		},
		{
			name: "string true on regression_vs_base still blocks",
			findings: []json.RawMessage{
				finding(map[string]any{"severity": "P1", "title": "quoted regression", "regression_vs_base": "true", "trigger": "POST /sync", "base_vs_head": map[string]any{"base": "succeeds", "head": "errors"}}),
				finding(map[string]any{"severity": "P2", "title": "minor nit"}),
			},
			wantStamped: true, wantSeverity: "P1", wantDeferred: []int{1},
		},
		{
			// #3088: after the stop round a P2 or P3 regression no longer blocks.
			name: "P2 and P3 regressions defer while a P1 regression blocks",
			findings: []json.RawMessage{
				finding(map[string]any{"severity": "P1", "title": "broke base behavior", "regression_vs_base": true, "trigger": "POST /sync", "base_vs_head": map[string]any{"base": "returns 200", "head": "returns 500"}}),
				finding(map[string]any{"severity": "P2", "title": "slower on base path", "regression_vs_base": true, "trigger": "POST /sync", "base_vs_head": map[string]any{"base": "10ms", "head": "20ms"}}),
				finding(map[string]any{"severity": "P3", "title": "log wording regressed", "regression_vs_base": true, "trigger": "POST /sync", "base_vs_head": map[string]any{"base": "says ok", "head": "says done"}}),
			},
			wantStamped: true, wantSeverity: "P1", wantDeferred: []int{1, 2},
		},
		{
			name: "only P0 and regressions leaves nothing to defer",
			findings: []json.RawMessage{
				finding(map[string]any{"severity": "P0", "title": "crash"}),
				finding(map[string]any{"severity": "P1", "title": "regression", "regression_vs_base": true, "trigger": "POST /sync", "base_vs_head": map[string]any{"base": "returns 200", "head": "panics"}}),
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
	filer := &roundCapFiler{err: fmt.Errorf("github unavailable"), noReceipt: true}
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

// #2821: a deferral's URL is a receipt, so both deferral stages ask the filer
// to confirm the issue carries their labels, and a filer that cannot (the label
// add failed) fails the filing: no receipt, and the findings keep blocking.
func TestReviewStopRoundAndRoundCapFilingsRequireTheirLabels(t *testing.T) {
	scope := &ReviewScope{PreviousHeadSHA: "h5", MergeBase: "base", ChangedFiles: []string{"a.go"}}
	for _, tc := range []struct {
		name      string
		stopLimit int
		output    string
	}{
		{name: "stop round", stopLimit: 6, output: strings.Replace(stopRoundOutput, `"decision":"changes_requested","severity":"P1"`, `"decision":"approved","severity":"P3"`, 1)},
		{name: "round cap", stopLimit: 0, output: lateRoundOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openTestStore(t)
			seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
			filer := &roundCapFiler{err: errors.New("follow-up issue lacks label(s) review-deferred and adding them failed: HTTP 403"), noReceipt: true}
			payload := runReviewWithCaps(t, store, "deferral-labels", tc.output, scope, 4, tc.stopLimit, filer)
			if len(filer.calls) == 0 {
				t.Fatal("no filing was attempted")
			}
			for _, call := range filer.calls {
				if !call.RequireLabels || strings.Join(call.Labels, ",") != "review-deferred,agent:gitmoot" {
					t.Fatalf("filing = %+v, want RequireLabels with review-deferred,agent:gitmoot", call)
				}
			}
			if payload.Result.RoundCap != nil {
				t.Fatalf("stamp = %+v, want no receipt when the labels cannot be confirmed", payload.Result.RoundCap)
			}
			if got := effectiveReviewDecision(payload.Result, "P1"); got != "changes_requested" {
				t.Fatalf("effective decision = %q, want changes_requested: the unlabeled filing must not relax blocking", got)
			}
		})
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

// seedLocatorlessPriorP1 records a prior open P1 that names no file, line or
// locator: quoted evidence only, which is the shape round 2's synthetic
// withdrawal could not record against.
func seedLocatorlessPriorP1(t *testing.T, store *db.Store, head string) string {
	t.Helper()
	uid, err := store.RecordReviewFindingObservation(context.Background(), db.ReviewFindingObservation{
		Repo: roundCapRepo, PullRequest: 7, HeadSHA: head, ObserverJob: "prior-review", SourceJob: "prior-review",
		State: db.FindingOpen, Severity: "P1", Title: "parser drops the last row", EvidenceKind: db.EvidenceQuoted,
	})
	if err != nil {
		t.Fatalf("seed prior finding: %v", err)
	}
	return uid
}

// stopRoundContinuation is a stop-round review output whose only finding
// continues uid; file and regression decide its locator and whether it blocks.
func stopRoundContinuation(uid, file string, regression bool) string {
	location := ""
	if file != "" {
		location = `"file":"` + file + `","line":3,`
	}
	return fmt.Sprintf(`{"gitmoot_result":{"decision":"changes_requested","severity":"P1","summary":"stop round","evidence":"static_only","findings":[`+
		`{"severity":"P1","title":"parser still drops the last row","detail":"the off-by-one is unchanged",%s"continues_uid":%q,"regression_vs_base":%t,"trigger":"parsing 2-row CSV","base_vs_head":{"base":"parses 2 rows","head":"drops row 2"}}`+
		`],"changes_made":[],"tests_run":["go test ./..."],"needs":[]}}`, location, uid, regression)
}

// runStopRoundReviewIntoLedger runs a stop-round review at head through
// Mailbox.Run and the production ledger writer, as the engine does.
func runStopRoundReviewIntoLedger(t *testing.T, store *db.Store, id, head, output string, filer *roundCapFiler) JobPayload {
	t.Helper()
	payload := runReviewAtHeadWithCaps(t, store, id, head, output, nil, 4, 6, filer)
	job, err := store.GetJob(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := testEngine(store).RecordReviewFindingsToLedger(context.Background(), job, payload); err != nil {
		t.Fatalf("RecordReviewFindingsToLedger: %v", err)
	}
	return payload
}

// stopRoundGate runs the production merge gate for the round-cap PR at head.
func stopRoundGate(t *testing.T, store *db.Store, head string) error {
	t.Helper()
	return (PolicyMergeGate{Store: store}).ensureFinalReviewCaptured(context.Background(), MergeRequest{
		Repo: roundCapRepo, PullRequest: 7,
	}, head)
}

// seedStopRoundImplementer records who implemented the round-cap PR, so the
// gate's independence check is satisfied and only the ledger and the verdicts
// at the head can refuse.
func seedStopRoundImplementer(t *testing.T, store *db.Store) {
	t.Helper()
	seedMergeGateFixtureAgent(t, store, "implementer")
	insertCompletedJob(t, store, db.Job{ID: "stop-implement", Agent: "implementer", Type: "implement"}, JobPayload{
		Repo: roundCapRepo, PullRequest: 7, Result: &AgentResult{Decision: "implemented", Summary: "implemented"},
	})
}

// requireLedgerRefusal fails unless err is the findings ledger refusing uid.
func requireLedgerRefusal(t *testing.T, err error, uid, why string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "findings ledger") || !strings.Contains(err.Error(), uid) {
		t.Fatalf("%s: want the findings ledger to refuse %s, got %v", why, uid, err)
	}
}

// A locatorless prior P1 that the stop round at head H deferred into its filed
// issue no longer holds the merge at H, and still holds it at any other head.
// The short "#N-fM" citation discharges the same uid as the full one.
func TestReviewStopRoundDeferredLocatorlessContinuationIsDischargedAtItsHead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		short bool
	}{
		{name: "full uid"},
		{name: "short #N-fM uid", short: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openEngineStore(t)
			const head = "2222222222222222222222222222222222222222"
			const otherHead = "3333333333333333333333333333333333333333"
			uid := seedLocatorlessPriorP1(t, store, "1111111111111111111111111111111111111111")
			seedStopRoundImplementer(t, store)
			cited := uid
			if tc.short {
				cited = strings.TrimPrefix(uid, roundCapRepo)
				if !strings.HasPrefix(cited, "#") {
					t.Fatalf("short uid = %q, want a # prefix", cited)
				}
			}
			requireLedgerRefusal(t, stopRoundGate(t, store, head), uid, "before the stop round")
			seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
			payload := runStopRoundReviewIntoLedger(t, store, "stop-continuation", head, stopRoundContinuation(cited, "", false), &roundCapFiler{})
			if filed := payload.Result.RoundCap.FiledIssues(); payload.Result.RoundCap.Stop != 6 || filed[0] != "https://github.com/gitmoot/gitmoot/issues/901" {
				t.Fatalf("stamp = %+v, want the continuation deferred at stop round 6 into issue 901", payload.Result.RoundCap)
			}
			if err := stopRoundGate(t, store, head); err != nil {
				t.Fatalf("a locatorless continuation the stop round filed at %s still holds the merge there: %v", head, err)
			}
			requireLedgerRefusal(t, stopRoundGate(t, store, otherHead), uid, "a deferral at another head")
			// #2843: the reader outside the gate runs the gate's selection in
			// every context the gate could evaluate, so what the gate
			// discharges here is in Certain or Possible, and nothing is at a
			// head the gate holds it at.
			for _, at := range []struct {
				head string
				want bool
			}{{head, true}, {otherHead, false}} {
				got, err := StopRoundDischargeForPullRequest(context.Background(), store, roundCapRepo, 7, at.head)
				if err != nil || (got.Certain[uid] || got.Possible[uid]) != at.want {
					t.Fatalf("StopRoundDischargeForPullRequest at %s = %+v, %v; want %s discharged in some context = %t, as the gate decides", at.head, got, err, uid, at.want)
				}
			}
		})
	}
}

// A stop-round deferral without a filed issue URL discharges nothing, and a
// filing that returns no URL is not a deferral.
func TestReviewStopRoundDeferralWithoutIssueURLDoesNotDischarge(t *testing.T) {
	ctx := context.Background()
	const head = "6666666666666666666666666666666666666666"

	t.Run("stored stamp with an empty URL", func(t *testing.T) {
		store := openEngineStore(t)
		uid := seedLocatorlessPriorP1(t, store, "1111111111111111111111111111111111111111")
		job := db.Job{ID: "stop-no-url", Agent: "audit", Type: "review", Repo: roundCapRepo, PullRequest: 7}
		payload := JobPayload{Repo: roundCapRepo, PullRequest: 7, HeadSHA: head, Result: &AgentResult{
			Decision: "changes_requested", Severity: "P1", Summary: "stop round", Evidence: "static_only",
			Findings: []json.RawMessage{json.RawMessage(`{"severity":"P1","title":"parser still drops the last row","detail":"unchanged","continues_uid":"` + uid + `"}`)},
			RoundCap: &ReviewRoundCap{Round: 6, Cap: 4, Stop: 6, Deferred: []int{0}, Issues: []string{" "}},
		}}
		insertCompletedJob(t, store, job, payload)
		if err := testEngine(store).RecordReviewFindingsToLedger(ctx, job, payload); err != nil {
			t.Fatalf("RecordReviewFindingsToLedger: %v", err)
		}
		discharged := map[string]bool{}
		stopRoundDischarges(discharged, roundCapRepo, payload)
		if len(discharged) != 0 {
			t.Fatalf("a deferral with no issue URL discharged %v", discharged)
		}
		requireLedgerRefusal(t, stopRoundGate(t, store, head), uid, "a deferral with no issue URL")
	})

	t.Run("filing that returns no URL", func(t *testing.T) {
		store := openEngineStore(t)
		uid := seedLocatorlessPriorP1(t, store, "1111111111111111111111111111111111111111")
		seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
		payload := runStopRoundReviewIntoLedger(t, store, "stop-empty-url", head, stopRoundContinuation(uid, "", false), &roundCapFiler{noURL: true, noReceipt: true})
		if payload.Result.RoundCap != nil || payload.Result.Decision != "changes_requested" {
			t.Fatalf("result = %+v, want no stamp and changes_requested when the issue has no URL", payload.Result)
		}
		requireLedgerRefusal(t, stopRoundGate(t, store, head), uid, "an unfiled deferral")
	})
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

// A stop-round deferral of uid at H discharges it only while that verdict is
// active at H. A later review at H that still reports uid as a regression
// blocks: whether it supersedes the deferral or the two cannot be ordered, its
// open row at H keeps the deferral from discharging uid, so the ledger holds it.
func TestReviewStopRoundLaterRegressionAtHeadBlocks(t *testing.T) {
	const head = "8888888888888888888888888888888888888888"
	setup := func(t *testing.T) (*db.Store, string) {
		t.Helper()
		store := openEngineStore(t)
		uid := seedLocatorlessPriorP1(t, store, "1111111111111111111111111111111111111111")
		seedStopRoundImplementer(t, store)
		seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
		deferred := runStopRoundReviewIntoLedger(t, store, "stop-deferred", head, stopRoundContinuation(uid, "a.go", false), &roundCapFiler{})
		if _, filed := deferred.Result.RoundCap.FiledIssues()[0]; !filed {
			t.Fatalf("deferred stamp = %+v, want a filed stop-round deferral", deferred.Result.RoundCap)
		}
		setMergeGateJobTimestamps(t, store, "stop-deferred", sameSecond)
		if err := stopRoundGate(t, store, head); err != nil {
			t.Fatalf("before the regression, the deferral at %s must discharge %s: %v", head, uid, err)
		}
		regression := runStopRoundReviewIntoLedger(t, store, "stop-regression", head, stopRoundContinuation(uid, "a.go", true), &roundCapFiler{})
		if regression.Result.RoundCap != nil {
			t.Fatalf("regression stamp = %+v, want none: a regression keeps blocking", regression.Result.RoundCap)
		}
		return store, uid
	}

	t.Run("recorded after the deferral", func(t *testing.T) {
		store, uid := setup(t)
		setMergeGateJobTimestamps(t, store, "stop-regression", laterSecond)
		requireLedgerRefusal(t, stopRoundGate(t, store, head), uid, "the regression superseded the deferral")
	})
	t.Run("not ordered against the deferral", func(t *testing.T) {
		store, uid := setup(t)
		setMergeGateJobTimestamps(t, store, "stop-regression", sameSecond)
		requireLedgerRefusal(t, stopRoundGate(t, store, head), uid, "both verdicts are active at the head")
	})
}

// sameSecond and laterSecond pin job created_at/updated_at so the gate's own
// supersession decides which verdicts at a head are active.
const (
	sameSecond  = "2026-01-02 03:04:05"
	laterSecond = "2026-01-02 03:04:09"
)

// FiledIssues reads a stamp's pairs: the first pair naming an index wins and a
// blank or missing URL is not filed, even when a later pair repeats the index
// with a URL.
func TestRoundCapFiledIssuesFirstIndexWinsAndBlankIsUnfiled(t *testing.T) {
	stamp := &ReviewRoundCap{Stop: 6, Deferred: []int{0, 1, 0, 2, 1, 3}, Issues: []string{"u0", " ", "dup0", " u2 ", "dup1"}}
	filed := stamp.FiledIssues()
	if len(filed) != 2 || filed[0] != "u0" || filed[2] != "u2" {
		t.Fatalf("FiledIssues = %v, want only 0:u0 and 2:u2", filed)
	}
	var none *ReviewRoundCap
	if got := none.FiledIssues(); got == nil || len(got) != 0 {
		t.Fatalf("nil stamp FiledIssues = %v, want an empty map", got)
	}
}

// `gitmoot job retry A` re-runs A under the same job id and keeps its
// created_at. Review A fails at H; review B then records the uid open at H (its
// own filing failed, so it blocks); A is retried and its stop round files the
// issue. Whether that discharges the uid is the gate's own supersession: the
// merge goes through only when A supersedes B, and otherwise B's open row keeps
// the ledger holding the uid.
func TestReviewStopRoundRetriedJobFilingDischargesOnlyThroughSupersession(t *testing.T) {
	const head = "abababababababababababababababababababab"
	setup := func(t *testing.T) (*db.Store, string) {
		t.Helper()
		ctx := context.Background()
		store := openEngineStore(t)
		uid := seedLocatorlessPriorP1(t, store, "1111111111111111111111111111111111111111")
		seedStopRoundImplementer(t, store)
		seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
		filer := &roundCapFiler{}
		mailbox := Mailbox{
			store:               store,
			resultCheckMode:     ResultChecksOff,
			reviewRoundLimits:   func(string) (int, int) { return 4, 6 },
			reviewFollowUpIssue: filer.file,
		}
		agent := shellAgent()
		agent.Role = "reviewer"
		if _, err := mailbox.Enqueue(ctx, JobRequest{ID: "stop-retried", Agent: "audit", Action: "review", Repo: roundCapRepo,
			PullRequest: 7, HeadSHA: head, ReviewRequester: "gitmoot"}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		_, _ = mailbox.Run(ctx, "stop-retried", agent, &fakeDelivery{err: fmt.Errorf("runtime crashed")})
		if job, err := store.GetJob(ctx, "stop-retried"); err != nil || job.State != string(JobFailed) {
			t.Fatalf("first attempt = %+v, %v; want a failed job", job, err)
		}

		open := runStopRoundReviewIntoLedger(t, store, "stop-open", head, stopRoundContinuation(uid, "", false), &roundCapFiler{err: fmt.Errorf("github 502"), noReceipt: true})
		if open.Result.RoundCap != nil || open.Result.Decision != "changes_requested" {
			t.Fatalf("open review = %+v, want no stamp and changes_requested: its filing failed", open.Result)
		}

		if _, err := RetryJob(ctx, store, "stop-retried"); err != nil {
			t.Fatalf("RetryJob: %v", err)
		}
		if _, err := mailbox.Run(ctx, "stop-retried", agent, &fakeDelivery{outputs: []string{stopRoundContinuation(uid, "", false)}}); err != nil {
			t.Fatalf("retry Run: %v", err)
		}
		retried, err := store.GetJob(ctx, "stop-retried")
		if err != nil {
			t.Fatal(err)
		}
		payload, err := unmarshalPayload(retried.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, filed := payload.Result.RoundCap.FiledIssues()[0]; !filed {
			t.Fatalf("retried stamp = %+v, want a filed stop-round deferral", payload.Result.RoundCap)
		}
		if err := testEngine(store).RecordReviewFindingsToLedger(ctx, retried, payload); err != nil {
			t.Fatalf("RecordReviewFindingsToLedger: %v", err)
		}
		return store, uid
	}

	t.Run("retry recorded after the open review supersedes it", func(t *testing.T) {
		store, uid := setup(t)
		setMergeGateJobTimestamps(t, store, "stop-open", sameSecond)
		setMergeGateJobRecordedTimes(t, store, "stop-retried", "2026-01-02 03:04:00", laterSecond)
		if err := stopRoundGate(t, store, head); err != nil {
			t.Fatalf("the retry superseded the open review, so its filing must discharge %s at %s: %v", uid, head, err)
		}
		requireLedgerRefusal(t, stopRoundGate(t, store, "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"), uid, "a deferral at another head")
	})
	t.Run("open review not ordered against the retry keeps the uid", func(t *testing.T) {
		store, uid := setup(t)
		setMergeGateJobTimestamps(t, store, "stop-open", sameSecond)
		setMergeGateJobTimestamps(t, store, "stop-retried", sameSecond)
		requireLedgerRefusal(t, stopRoundGate(t, store, head), uid, "the open review is still active")
	})
	t.Run("open review recorded after the retry keeps the uid", func(t *testing.T) {
		store, uid := setup(t)
		setMergeGateJobRecordedTimes(t, store, "stop-retried", "2026-01-02 03:04:00", sameSecond)
		setMergeGateJobTimestamps(t, store, "stop-open", laterSecond)
		requireLedgerRefusal(t, stopRoundGate(t, store, head), uid, "the open review superseded the retry")
	})
}

// stopRoundGateAt runs the production merge gate for the round-cap PR at head
// with the given blocking severity.
func stopRoundGateAt(t *testing.T, store *db.Store, head, blocking string) error {
	t.Helper()
	return (PolicyMergeGate{Store: store}).ensureFinalReviewCaptured(context.Background(), MergeRequest{
		Repo: roundCapRepo, PullRequest: 7, ReviewBlockingSeverity: blocking,
	}, head)
}

// stopRoundP2Continuation is stopRoundContinuation at P2, so under
// blocking_severity=P1 its verdict folds to approval.
func stopRoundP2Continuation(uid string, regression bool) string {
	return strings.ReplaceAll(stopRoundContinuation(uid, "", regression), `"severity":"P1"`, `"severity":"P2"`)
}

// With blocking_severity=P1, review X files a continuation of uid at H while
// another review Y at H holds uid open in its current verdict. Y's verdict
// folds to approval under the threshold, so only the ledger can hold the
// merge: X's filing must not discharge uid while Y is active, whether or not
// Y's ledger rows are written yet, and does once Y is superseded.
func TestReviewStopRoundFilingDoesNotDischargeAnotherActiveReviewsOpenRow(t *testing.T) {
	const head = "efefefefefefefefefefefefefefefefefefefef"
	setup := func(t *testing.T, yOutput func(uid string) string, yFiler *roundCapFiler, yLedger bool) (*db.Store, string) {
		t.Helper()
		store := openEngineStore(t)
		uid := seedLocatorlessPriorP1(t, store, "1111111111111111111111111111111111111111")
		seedStopRoundImplementer(t, store)
		seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
		x := runStopRoundReviewIntoLedger(t, store, "stop-x", head, stopRoundContinuation(uid, "", false), &roundCapFiler{})
		if _, filed := x.Result.RoundCap.FiledIssues()[0]; !filed {
			t.Fatalf("X stamp = %+v, want a filed stop-round deferral", x.Result.RoundCap)
		}
		var y JobPayload
		if yLedger {
			y = runStopRoundReviewIntoLedger(t, store, "stop-y", head, yOutput(uid), yFiler)
		} else {
			y = runReviewAtHeadWithCaps(t, store, "stop-y", head, yOutput(uid), nil, 4, 6, yFiler)
			if rows := ledgerRowsBy(t, store, "stop-y"); len(rows) != 0 {
				t.Fatalf("Y ledger rows = %+v, want none: its ledger write has not happened yet", rows)
			}
		}
		if y.Result.RoundCap != nil {
			t.Fatalf("Y stamp = %+v, want none: Y holds uid open", y.Result.RoundCap)
		}
		return store, uid
	}
	for _, tc := range []struct {
		name    string
		yOutput func(uid string) string
		yFiler  *roundCapFiler
		yLedger bool
	}{
		// A P2 regression no longer holds a finding open at the stop round
		// (#3088): Y holds uid open because its deferral could not be filed
		// and no local receipt could be stored (#3085).
		{name: "Y filing failed", yOutput: func(uid string) string { return stopRoundP2Continuation(uid, false) }, yFiler: &roundCapFiler{err: fmt.Errorf("github 502"), noReceipt: true}, yLedger: true},
		{name: "Y filing failed before its ledger rows are written", yOutput: func(uid string) string { return stopRoundP2Continuation(uid, true) }, yFiler: &roundCapFiler{err: fmt.Errorf("github 502"), noReceipt: true}},
		// The `uid` alias with a declared answer the ledger downgrades to OPEN
		// (quoted evidence only) is an objection like continues_uid.
		{name: "Y answer through the uid alias", yOutput: func(uid string) string {
			return strings.Replace(stopRoundP2Continuation(uid, true), `"continues_uid":`, `"state":"answered","uid":`, 1)
		}, yFiler: &roundCapFiler{err: fmt.Errorf("github 502"), noReceipt: true}, yLedger: true},
	} {
		t.Run(tc.name+" while active refuses", func(t *testing.T) {
			store, uid := setup(t, tc.yOutput, tc.yFiler, tc.yLedger)
			setMergeGateJobTimestamps(t, store, "stop-x", sameSecond)
			setMergeGateJobTimestamps(t, store, "stop-y", sameSecond)
			// #3084: Y's open row is a P2, which holds only under a P2 bar.
			requireLedgerRefusal(t, stopRoundGateAt(t, store, head, "P2"), uid, "active Y holds uid open at the head")
		})
	}
	t.Run("superseded Y merges", func(t *testing.T) {
		store, uid := setup(t, func(uid string) string { return stopRoundP2Continuation(uid, true) }, &roundCapFiler{err: fmt.Errorf("github 502"), noReceipt: true}, true)
		setMergeGateJobTimestamps(t, store, "stop-y", sameSecond)
		setMergeGateJobTimestamps(t, store, "stop-x", laterSecond)
		if err := stopRoundGateAt(t, store, head, "P1"); err != nil {
			t.Fatalf("Y is superseded by X, so X's filing must discharge %s at %s: %v", uid, head, err)
		}
	})
	// An answer the ledger records as ANSWERED (a cited file, not quoted
	// evidence) is not an objection: it must not veto X's filing.
	t.Run("active Y answering uid does not veto", func(t *testing.T) {
		answer := func(uid string) string {
			return strings.Replace(stopRoundP2Continuation(uid, true), `"continues_uid":`, `"file":"parser.go","line":3,"state":"answered","rationale":"the last row is now kept","continues_uid":`, 1)
		}
		store, uid := setup(t, answer, &roundCapFiler{}, true)
		setMergeGateJobTimestamps(t, store, "stop-x", sameSecond)
		setMergeGateJobTimestamps(t, store, "stop-y", sameSecond)
		if err := stopRoundGateAt(t, store, head, "P1"); err != nil {
			t.Fatalf("Y answered %s, which is no objection to X's filing: %v", uid, err)
		}
	})
}

// A stop-round filing whose finding names the prior uid through the `uid`
// alias (a declared answer downgraded to OPEN by quoted evidence, then
// filed) discharges that uid, as the ledger reads the alias.
func TestReviewStopRoundFilingThroughTheUIDAliasDischarges(t *testing.T) {
	const head = "edededededededededededededededededededed"
	store := openEngineStore(t)
	uid := seedLocatorlessPriorP1(t, store, "1111111111111111111111111111111111111111")
	seedStopRoundImplementer(t, store)
	seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
	output := strings.Replace(stopRoundContinuation(uid, "", false), `"continues_uid":`, `"state":"answered","uid":`, 1)
	x := runStopRoundReviewIntoLedger(t, store, "stop-x", head, output, &roundCapFiler{})
	if _, filed := x.Result.RoundCap.FiledIssues()[0]; !filed {
		t.Fatalf("X stamp = %+v, want a filed stop-round deferral", x.Result.RoundCap)
	}
	if err := stopRoundGateAt(t, store, head, "P1"); err != nil {
		t.Fatalf("X filed %s through the uid alias, so it must discharge at %s: %v", uid, head, err)
	}
}

// ledgerRowsBy is every findings-ledger observation the round-cap PR's ledger
// holds from observer job id.
func ledgerRowsBy(t *testing.T, store *db.Store, id string) []db.ReviewFindingObservation {
	t.Helper()
	observations, err := store.ListReviewFindingObservations(context.Background(), roundCapRepo, 7)
	if err != nil {
		t.Fatalf("ListReviewFindingObservations: %v", err)
	}
	var rows []db.ReviewFindingObservation
	for _, obs := range observations {
		if obs.ObserverJob == id {
			rows = append(rows, obs)
		}
	}
	return rows
}

// Reviews X and Y at H each first recorded uid open at H (their filings
// failed), then ended failed and were retried in place under the same job ids,
// and both retries filed uid. The first attempts' open rows stay in the ledger
// under X's and Y's ids, but neither current verdict holds uid open, so the
// filings discharge uid and the merge goes through.
func TestReviewStopRoundRetriedFilersStaleOpenRowsDoNotVetoEachOther(t *testing.T) {
	ctx := context.Background()
	const head = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	store := openEngineStore(t)
	uid := seedLocatorlessPriorP1(t, store, "1111111111111111111111111111111111111111")
	seedStopRoundImplementer(t, store)
	seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
	filer := &roundCapFiler{}
	mailbox := Mailbox{
		store:               store,
		resultCheckMode:     ResultChecksOff,
		reviewRoundLimits:   func(string) (int, int) { return 4, 6 },
		reviewFollowUpIssue: filer.file,
	}
	agent := shellAgent()
	agent.Role = "reviewer"
	for _, id := range []string{"stop-x", "stop-y"} {
		first := runStopRoundReviewIntoLedger(t, store, id, head, stopRoundContinuation(uid, "", false), &roundCapFiler{err: fmt.Errorf("github 502"), noReceipt: true})
		if first.Result.RoundCap != nil {
			t.Fatalf("%s first attempt stamp = %+v, want none: its filing failed", id, first.Result.RoundCap)
		}
		stale := false
		for _, obs := range ledgerRowsBy(t, store, id) {
			if obs.State == db.FindingOpen && obs.HeadSHA == head && db.QualifyFindingUID(roundCapRepo, obs.FindingUID) == uid {
				stale = true
			}
		}
		if !stale {
			t.Fatalf("%s ledger rows = %+v, want its first attempt's open row for %s at %s", id, ledgerRowsBy(t, store, id), uid, head)
		}
		if err := store.UpdateJobState(ctx, id, string(JobFailed)); err != nil {
			t.Fatalf("fail %s: %v", id, err)
		}
		if _, err := RetryJob(ctx, store, id); err != nil {
			t.Fatalf("RetryJob %s: %v", id, err)
		}
		if _, err := mailbox.Run(ctx, id, agent, &fakeDelivery{outputs: []string{stopRoundContinuation(uid, "", false)}}); err != nil {
			t.Fatalf("retry Run %s: %v", id, err)
		}
		retried, err := store.GetJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := unmarshalPayload(retried.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, filed := payload.Result.RoundCap.FiledIssues()[0]; !filed {
			t.Fatalf("%s retried stamp = %+v, want a filed stop-round deferral", id, payload.Result.RoundCap)
		}
		if err := testEngine(store).RecordReviewFindingsToLedger(ctx, retried, payload); err != nil {
			t.Fatalf("RecordReviewFindingsToLedger %s: %v", id, err)
		}
		setMergeGateJobTimestamps(t, store, id, sameSecond)
	}
	if err := stopRoundGateAt(t, store, head, "P1"); err != nil {
		t.Fatalf("both active retries filed %s at %s, so their stale rows must not hold it: %v", uid, head, err)
	}
}
