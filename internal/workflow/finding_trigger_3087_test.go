package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

const testHeadSHA3087 = "1111111111111111111111111111111111111111"

// TestFindingTriggerNormalizationLedgerAndStopRound covers #3087 (a) and (b)
// through the real ExtractAgentResult -> Mailbox.Run -> stop_round ->
// RecordReviewFindingsToLedger path: a P1 without trigger (or with
// whitespace-only trigger) is downgraded to P2, gets downgrade_reason, lowers
// top-level P1 severity to P2, is stored as P2 in the findings ledger, and
// does not block after stop_round; a P1 with trigger stays P1.
func TestFindingTriggerNormalizationLedgerAndStopRound(t *testing.T) {
	t.Run("P1 without trigger is stored as P2 and deferred at stop_round", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			triggerField string
		}{
			{name: "missing trigger", triggerField: ""},
			{name: "whitespace trigger", triggerField: `,"trigger":"   \t\n  "`},
			// r1: a placeholder of another type names no input.
			{name: "boolean trigger", triggerField: `,"trigger":false`},
			{name: "empty object trigger", triggerField: `,"trigger":{}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rawOutput := `{"gitmoot_result":{"decision":"changes_requested","severity":"P1","summary":"possible bug","evidence":"executed","findings":[` +
					`{"severity":"P1","title":"possible nil deref","detail":"might panic","file":"a.go","line":10,"regression_vs_base":true,"base_vs_head":{"base":"safe","head":"panics"}` + tc.triggerField + `}` +
					`],"changes_made":[],"tests_run":["go test ./..."],"needs":[]}}`

				// 1. Ledger path (below stop round so the finding is recorded to the ledger).
				ledgerStore := openTestStore(t)
				filer := &roundCapFiler{}
				ledgerPayload := runReviewAtHeadWithCaps(t, ledgerStore, "rev-ledger", testHeadSHA3087, rawOutput, nil, 4, 6, filer)
				if ledgerPayload.Result.Severity != "P2" {
					t.Fatalf("persisted top-level severity = %q, want P2", ledgerPayload.Result.Severity)
				}
				if got := EffectiveReviewDecision(ledgerPayload.Result, "P1"); got != "approved" {
					t.Fatalf("EffectiveReviewDecision at P1 = %q, want approved", got)
				}
				var persisted map[string]any
				if err := json.Unmarshal(ledgerPayload.Result.Findings[0], &persisted); err != nil {
					t.Fatalf("unmarshal persisted finding: %v", err)
				}
				if persisted["severity"] != "P2" || persisted["regression_vs_base"] != false {
					t.Fatalf("persisted finding = %+v, want severity=P2 regression_vs_base=false", persisted)
				}
				reason, _ := persisted["downgrade_reason"].(string)
				if !strings.Contains(reason, "trigger") {
					t.Fatalf("downgrade_reason = %q, want mention of trigger", reason)
				}

				job, err := ledgerStore.GetJob(context.Background(), "rev-ledger")
				if err != nil {
					t.Fatal(err)
				}
				if err := testEngine(ledgerStore).RecordReviewFindingsToLedger(context.Background(), job, ledgerPayload); err != nil {
					t.Fatalf("RecordReviewFindingsToLedger: %v", err)
				}
				rows, err := ledgerStore.ListReviewFindingObservationsByJob(context.Background(), roundCapRepo, 7, job.ID, testHeadSHA3087)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 || rows[0].Severity != "P2" {
					t.Fatalf("ledger rows = %+v, want one P2 row", rows)
				}

				// 2. Stop-round path: downgraded P1 without trigger must not block at stop_round.
				stopStore := openTestStore(t)
				seedReviewedHeads(t, stopStore, "h1", "h2", "h3", "h4", "h5")
				stopFiler := &roundCapFiler{}
				stopPayload := runReviewAtHeadWithCaps(t, stopStore, "rev-stop", "h6", rawOutput, nil, 4, 6, stopFiler)
				if stopPayload.Result.RoundCap == nil || stopPayload.Result.RoundCap.Stop != 6 ||
					stopPayload.Result.RoundCap.Severity != "" || len(stopPayload.Result.RoundCap.Deferred) != 1 {
					t.Fatalf("stop round stamp = %+v, want finding deferred with no blocking severity", stopPayload.Result.RoundCap)
				}
				if got := EffectiveReviewDecision(stopPayload.Result, "P1"); got != "approved" {
					t.Fatalf("stop round EffectiveReviewDecision = %q, want approved", got)
				}
			})
		}
	})

	t.Run("P1 with trigger stays P1 in ledger and verdict", func(t *testing.T) {
		rawOutput := `{"gitmoot_result":{"decision":"changes_requested","severity":"P1","summary":"real bug","evidence":"executed","findings":[` +
			`{"severity":"P1","title":"nil deref on empty query","detail":"panics in handler","file":"a.go","line":10,"trigger":"GET /search?q=","regression_vs_base":false}` +
			`],"changes_made":[],"tests_run":["go test ./..."],"needs":[]}}`

		store := openTestStore(t)
		payload := runReviewAtHeadWithCaps(t, store, "rev-p1-trigger", testHeadSHA3087, rawOutput, nil, 4, 6, &roundCapFiler{})
		if payload.Result.Severity != "P1" {
			t.Fatalf("top-level severity = %q, want P1", payload.Result.Severity)
		}
		if got := EffectiveReviewDecision(payload.Result, "P1"); got != "changes_requested" {
			t.Fatalf("EffectiveReviewDecision at P1 = %q, want changes_requested", got)
		}
		var persisted map[string]any
		if err := json.Unmarshal(payload.Result.Findings[0], &persisted); err != nil {
			t.Fatal(err)
		}
		if persisted["severity"] != "P1" {
			t.Fatalf("persisted finding = %+v, want severity=P1", persisted)
		}
		if _, hasReason := persisted["downgrade_reason"]; hasReason {
			t.Fatalf("persisted finding unexpectedly has downgrade_reason: %+v", persisted)
		}
		job, err := store.GetJob(context.Background(), "rev-p1-trigger")
		if err != nil {
			t.Fatal(err)
		}
		if err := testEngine(store).RecordReviewFindingsToLedger(context.Background(), job, payload); err != nil {
			t.Fatalf("RecordReviewFindingsToLedger: %v", err)
		}
		rows, err := store.ListReviewFindingObservationsByJob(context.Background(), roundCapRepo, 7, job.ID, testHeadSHA3087)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Severity != "P1" {
			t.Fatalf("ledger rows = %+v, want one P1 row", rows)
		}
	})
}

// TestFindingRegressionWithoutBaseVsHeadCleared covers #3087 (c): a
// regression with a trigger but no comparison of two different outcomes is
// downgraded to P2 and non-regression, and defers at stop_round.
func TestFindingRegressionWithoutBaseVsHeadCleared(t *testing.T) {
	for _, tc := range []struct {
		name            string
		baseVsHeadField string
	}{
		{name: "missing base_vs_head", baseVsHeadField: ""},
		{name: "whitespace base_vs_head", baseVsHeadField: `,"base_vs_head":"  \n "`},
		{name: "prose base_vs_head", baseVsHeadField: `,"base_vs_head":"base returns 200; head returns 500"`},
		{name: "empty object base_vs_head", baseVsHeadField: `,"base_vs_head":{}`},
		{name: "same outcome on base and head", baseVsHeadField: `,"base_vs_head":{"base":"returns 500","head":" returns 500\n"}`},
		{name: "one side only", baseVsHeadField: `,"base_vs_head":{"head":"returns 500"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawOutput := `{"gitmoot_result":{"decision":"changes_requested","severity":"P1","summary":"claimed regression","evidence":"executed","findings":[` +
				`{"severity":"P1","title":"bad status code","detail":"returns 500","file":"a.go","line":20,"trigger":"POST /items with empty name","regression_vs_base":true` + tc.baseVsHeadField + `}` +
				`],"changes_made":[],"tests_run":["go test ./..."],"needs":[]}}`

			store := openTestStore(t)
			seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
			filer := &roundCapFiler{}
			payload := runReviewAtHeadWithCaps(t, store, "rev-reg-no-diff", "h6", rawOutput, nil, 4, 6, filer)

			var persisted map[string]any
			if err := json.Unmarshal(payload.Result.Findings[0], &persisted); err != nil {
				t.Fatal(err)
			}
			if persisted["severity"] != "P2" || persisted["regression_vs_base"] != false {
				t.Fatalf("persisted finding = %+v, want severity=P2 regression_vs_base=false", persisted)
			}
			reason, _ := persisted["downgrade_reason"].(string)
			if !strings.Contains(reason, "base_vs_head") {
				t.Fatalf("downgrade_reason = %q, want mention of base_vs_head", reason)
			}

			// Because regression_vs_base was cleared, stop_round defers it.
			if payload.Result.RoundCap == nil || payload.Result.RoundCap.Stop != 6 ||
				payload.Result.RoundCap.Severity != "" || len(payload.Result.RoundCap.Deferred) != 1 {
				t.Fatalf("stop round stamp = %+v, want deferred with no blocking severity", payload.Result.RoundCap)
			}
			if got := EffectiveReviewDecision(payload.Result, "P1"); got != "approved" {
				t.Fatalf("EffectiveReviewDecision = %q, want approved", got)
			}
		})
	}
}

// TestFindingTriggerNormalizationScopePreservesP0AndP2P3 covers #3087 (d) and
// (e): P0 without trigger is untouched (keeps blocking at stop_round and stays
// P0 in the ledger), P2 and P3 without trigger are untouched, while a sibling
// P1 without trigger in the same verdict is downgraded to P2.
func TestFindingTriggerNormalizationScopePreservesP0AndP2P3(t *testing.T) {
	rawOutput := `{"gitmoot_result":{"decision":"changes_requested","severity":"P0","summary":"mixed severities","evidence":"executed","findings":[` +
		`{"severity":"P0","title":"auth bypass","detail":"skips token check","file":"auth.go","line":5},` +
		`{"severity":"P1","title":"unsubstantiated p1","detail":"no trigger given","file":"a.go","line":12},` +
		`{"severity":"P2","title":"edge case","detail":"contrived input","file":"b.go","line":20},` +
		`{"severity":"P3","title":"naming nit","detail":"rename var","file":"c.go","line":30}` +
		`],"changes_made":[],"tests_run":["go test ./..."],"needs":[]}}`

	store := openTestStore(t)
	payload := runReviewAtHeadWithCaps(t, store, "rev-scope", testHeadSHA3087, rawOutput, nil, 4, 6, &roundCapFiler{})
	if payload.Result.Severity != "P0" {
		t.Fatalf("top-level severity = %q, want P0 untouched", payload.Result.Severity)
	}
	if got := EffectiveReviewDecision(payload.Result, "P1"); got != "changes_requested" {
		t.Fatalf("EffectiveReviewDecision = %q, want changes_requested", got)
	}

	job, err := store.GetJob(context.Background(), "rev-scope")
	if err != nil {
		t.Fatal(err)
	}
	if err := testEngine(store).RecordReviewFindingsToLedger(context.Background(), job, payload); err != nil {
		t.Fatalf("RecordReviewFindingsToLedger: %v", err)
	}
	rows, err := store.ListReviewFindingObservationsByJob(context.Background(), roundCapRepo, 7, job.ID, testHeadSHA3087)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("got %d ledger rows, want 4: %+v", len(rows), rows)
	}
	gotByTitle := map[string]string{}
	for _, row := range rows {
		gotByTitle[row.Title] = row.Severity
	}
	wantByTitle := map[string]string{
		"auth bypass":        "P0",
		"unsubstantiated p1": "P2",
		"edge case":          "P2",
		"naming nit":         "P3",
	}
	for title, want := range wantByTitle {
		if got := gotByTitle[title]; got != want {
			t.Fatalf("ledger severity for %q = %q, want %q", title, got, want)
		}
	}

	// P0, P2, P3 have no downgrade_reason; only the P1 without trigger does.
	for i, wantDowngraded := range []bool{false, true, false, false} {
		var obj map[string]any
		if err := json.Unmarshal(payload.Result.Findings[i], &obj); err != nil {
			t.Fatal(err)
		}
		_, hasReason := obj["downgrade_reason"]
		if hasReason != wantDowngraded {
			t.Fatalf("finding[%d] has downgrade_reason=%v, want %v: %+v", i, hasReason, wantDowngraded, obj)
		}
	}

	// At stop_round, P0 without trigger still blocks while P1-downgraded, P2, P3 defer.
	split, ok := classifyStopRoundFindings(payload.Result)
	if !ok || split.severity != "P0" || len(split.candidates) != 3 {
		t.Fatalf("stop round split = %+v (ok=%v), want P0 blocking and 3 deferred", split, ok)
	}
}

// A verdict that never went through intake (ExtractAgentResult or a session
// close), such as one recorded before #3087, is read as recorded: its P1
// still blocks. The rule applies once, at intake; a session close folds the
// same verdict at P1.
func TestFindingTriggerEffectiveBlockingSeverity(t *testing.T) {
	allDowngraded := &AgentResult{
		Decision: "changes_requested",
		Severity: "P1",
		Summary:  "unsubstantiated p1",
		Evidence: EvidenceExecuted,
		TestsRun: ResultStringList{"go test ./..."},
		Findings: []json.RawMessage{
			json.RawMessage(`{"severity":"P1","title":"speculative bug","detail":"no trigger","file":"a.go","line":4}`),
		},
	}
	if got := EffectiveReviewDecision(allDowngraded, "P1"); got != "changes_requested" {
		t.Fatalf("stored pre-rule verdict EffectiveReviewDecision at P1 = %q, want changes_requested", got)
	}

	// Mixed: one P1 without trigger + one P1 WITH trigger -> still blocks at P1.
	mixed := &AgentResult{
		Decision: "changes_requested",
		Severity: "P1",
		Summary:  "mixed p1s",
		Evidence: EvidenceExecuted,
		TestsRun: ResultStringList{"go test ./..."},
		Findings: []json.RawMessage{
			json.RawMessage(`{"severity":"P1","title":"speculative","detail":"no trigger","file":"a.go","line":4}`),
			json.RawMessage(`{"severity":"P1","title":"real bug","detail":"crashes","file":"b.go","line":9,"trigger":"POST /login with empty email"}`),
		},
	}
	if got := EffectiveReviewDecision(mixed, "P1"); got != "changes_requested" {
		t.Fatalf("in-memory mixed EffectiveReviewDecision at P1 = %q, want changes_requested", got)
	}

	// Session review path: CloseSessionJob normalizes findings and folds at P1.
	ctx := context.Background()
	store := openTestStore(t)
	mailbox := Mailbox{
		store:                  store,
		reviewBlockingSeverity: func(string) string { return "P1" },
	}
	opened, err := mailbox.OpenExternalJob(ctx, JobRequest{
		ID:          "session-rev-3087",
		Action:      "review",
		Agent:       "seat-reviewer",
		Repo:        roundCapRepo,
		PullRequest: 7,
		HeadSHA:     "h1",
	})
	if err != nil {
		t.Fatalf("OpenExternalJob: %v", err)
	}
	closed, err := mailbox.CloseExternalJobWithUsage(ctx, opened.ID, *allDowngraded, 0, "", "", ExternalJobUsage{})
	if err != nil {
		t.Fatalf("CloseExternalJobWithUsage: %v", err)
	}
	decoded, err := DecodeJobPayload(closed)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Result.Severity != "P2" {
		t.Fatalf("session closed severity = %q, want P2", decoded.Result.Severity)
	}
	events, err := store.ListJobEvents(ctx, closed.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundFold := false
	for _, ev := range events {
		if ev.Kind == ReviewApprovedWithNotesEventKind {
			foundFold = true
		}
	}
	if !foundFold {
		t.Fatalf("session close events = %+v, want %s", events, ReviewApprovedWithNotesEventKind)
	}
}

// #3111 r1: a verdict lowered at intake is derived again when the remote
// evidence clamp reclassifies the result, and an open P1 restores it.
func TestTheEvidenceClampRederivesALoweredVerdict(t *testing.T) {
	result := AgentResult{
		Decision: "changes_requested", Severity: "P2", Evidence: EvidenceExecuted,
		VerdictDowngradeReason: "lowered at intake",
		TestsRun:               ResultStringList{"go test ./... -> bash: go: command not found"},
		Findings: []json.RawMessage{json.RawMessage(
			`{"severity":"P1","title":"open p1","detail":"fails","file":"a.go","line":3,"trigger":"POST /x"}`)},
	}
	if _, clamped := ApplyRemoteChecksEvidenceCeiling(&result); !clamped {
		t.Fatal("evidence was not clamped")
	}
	if result.Severity != "P1" || result.VerdictDowngradeReason != "" {
		t.Fatalf("severity %q, reason %q; want the P1 restored", result.Severity, result.VerdictDowngradeReason)
	}
}

// #3111 r2: outcomes that differ only in case or interior spacing are two
// outcomes (a path, an exact output), so the regression stands.
func TestCaseAndSpacingMakeDifferentOutcomes(t *testing.T) {
	for _, sides := range []string{
		`{"base":"opens Config.toml","head":"opens config.toml"}`,
		`{"base":"prints \"a  b\"","head":"prints \"a b\""}`,
	} {
		result := AgentResult{Decision: "changes_requested", Severity: "P1", Findings: []json.RawMessage{json.RawMessage(
			`{"severity":"P1","title":"t","detail":"d","file":"a.go","line":1,"trigger":"run it","regression_vs_base":true,"base_vs_head":` + sides + `}`)}}
		normalizeResultFindings(&result)
		wire, err := decodeReviewFinding(result.Findings[0])
		if err != nil {
			t.Fatal(err)
		}
		if wire.Severity != "P1" || !bool(wire.RegressionVsBase) || result.Severity != "P1" {
			t.Fatalf("%s: finding %s regression %v, verdict %s; want the P1 regression kept", sides, wire.Severity, wire.RegressionVsBase, result.Severity)
		}
	}
}

// #3111 r2: only intake's own downgrade lowers the verdict; the same text
// written by the producer lowers nothing.
func TestAProducerWrittenDowngradeReasonDoesNotLowerTheVerdict(t *testing.T) {
	result := AgentResult{Decision: "changes_requested", Severity: "P1", Evidence: EvidenceExecuted, Findings: []json.RawMessage{json.RawMessage(
		`{"severity":"P2","title":"t","detail":"d","file":"a.go","line":1,"downgrade_reason":"` + p1DowngradePrefix + `: missing trigger"}`)}}
	normalizeResultFindings(&result)
	if result.Severity != "P1" || result.VerdictDowngradeReason != "" {
		t.Fatalf("verdict %q, reason %q; want P1 kept", result.Severity, result.VerdictDowngradeReason)
	}
	// The control: intake's own downgrade of the same finding does lower it.
	result = AgentResult{Decision: "changes_requested", Severity: "P1", Evidence: EvidenceExecuted, Findings: []json.RawMessage{json.RawMessage(
		`{"severity":"P1","title":"t","detail":"d","file":"a.go","line":1}`)}}
	normalizeResultFindings(&result)
	if result.Severity != "P2" || result.VerdictDowngradeReason == "" {
		t.Fatalf("verdict %q, reason %q; want P2 lowered by intake", result.Severity, result.VerdictDowngradeReason)
	}
}

// #3111 r1: the rewrite keeps every other member where it was, so duplicate
// and case-folded keys resolve as they did before it.
func TestNormalizationKeepsMemberPrecedence(t *testing.T) {
	result := AgentResult{Severity: "P2", Findings: []json.RawMessage{json.RawMessage(
		`{"severity":"P1","title":"first","Title":"second","file":"a.go","line":1}`)}}
	normalizeResultFindings(&result)
	wire, err := decodeReviewFinding(result.Findings[0])
	if err != nil {
		t.Fatal(err)
	}
	if wire.Severity != "P2" || wire.Title != "second" {
		t.Fatalf("severity %q title %q, want P2 and the later title", wire.Severity, wire.Title)
	}
}

// #3111 r1: normalizing a result copy never rewrites the caller's findings.
func TestNormalizationDoesNotWriteTheCallersFindings(t *testing.T) {
	original := json.RawMessage(`{"severity":"P1","title":"no trigger","file":"a.go","line":1}`)
	callers := []json.RawMessage{original}
	result := AgentResult{Severity: "P1", Findings: callers}
	normalizeResultFindings(&result)
	if string(callers[0]) != string(original) {
		t.Fatalf("caller's finding rewritten to %s", callers[0])
	}
	if string(result.Findings[0]) == string(original) {
		t.Fatal("the result's own finding was not normalized")
	}
}
