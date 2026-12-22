package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

// #3256, the owner rule of 2026-12-04 ("P1 means real data or real users;
// contrived edge cases are P2"), through the real intake and stop-round path:
// a P1 regression whose reviewer declares its trigger constructed is stored as
// P2 and non-regression, so it no longer blocks at the stop round, while the
// same finding with an observed trigger, or with no trigger_source, still
// blocks there. evolver#40 R8 is the constructed case.
func TestConstructedTriggerIsP2AndStopsBlockingAtStopRound3256(t *testing.T) {
	finding := func(source string) string {
		return `{"gitmoot_result":{"decision":"changes_requested","severity":"P1","summary":"promotion credit","evidence":"executed","findings":[` +
			`{"severity":"P1","title":"An adjective before the benchmark noun turns a purpose denial into a retraction","file":"rank.py","line":40,` +
			`"trigger":"Rank a promotion whose note says Built on A, but not for the final paired benchmark against B.",` + source +
			`"regression_vs_base":true,"base_vs_head":{"base":"A is excluded","head":"A is selected"}}` +
			`],"changes_made":[],"tests_run":["pytest"],"needs":[]}}`
	}
	for _, tc := range []struct {
		name, source string
		blocks       bool
	}{
		{"constructed", `"trigger_source":"constructed",`, false},
		{"constructed in another case", `"trigger_source":" Constructed ",`, false},
		{"a synonym of constructed", `"trigger_source":"hypothetical",`, false},
		{"observed", `"trigger_source":"observed",`, true},
		{"undeclared", ``, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openTestStore(t)
			seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
			payload := runReviewAtHeadWithCaps(t, store, "rev-stop", "h6", finding(tc.source), nil, 4, 6, &roundCapFiler{})
			var persisted map[string]any
			if err := json.Unmarshal(payload.Result.Findings[0], &persisted); err != nil {
				t.Fatal(err)
			}
			blocks := EffectiveReviewDecision(payload.Result, "P1") == "changes_requested"
			if blocks != tc.blocks {
				t.Fatalf("blocks at the stop round = %t, want %t (finding %+v, round cap %+v)", blocks, tc.blocks, persisted, payload.Result.RoundCap)
			}
			if tc.blocks {
				if persisted["severity"] != "P1" || persisted["regression_vs_base"] != true {
					t.Fatalf("persisted finding = %+v, want it kept as a P1 regression", persisted)
				}
				return
			}
			reason, _ := persisted["downgrade_reason"].(string)
			if persisted["severity"] != "P2" || persisted["regression_vs_base"] != false || !strings.Contains(reason, "constructed") {
				t.Fatalf("persisted finding = %+v, want P2, not a regression, with a reason naming the constructed trigger", persisted)
			}
			if payload.Result.Severity != "P2" || !strings.Contains(payload.Result.VerdictDowngradeReason, "constructed") {
				t.Fatalf("verdict severity = %q reason = %q, want P2 naming the constructed trigger", payload.Result.Severity, payload.Result.VerdictDowngradeReason)
			}
		})
	}
}
