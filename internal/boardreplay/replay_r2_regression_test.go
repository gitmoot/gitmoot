package boardreplay

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// All regression tests in this file drive ReplayJSON and inspect the serialized
// JSON report via generic maps so every test compiles unchanged against the
// prior head (43802cd0) and can be mechanically proven red-before / green-after.

func replayToMap(t *testing.T, payload string) (map[string]any, []byte) {
	t.Helper()
	report, err := ReplayJSON([]byte(payload))
	if err != nil {
		t.Fatalf("ReplayJSON() error = %v", err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal report map: %v", err)
	}
	return out, raw
}

func mapField(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q in %v", key, m)
	}
	sub, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("key %q = %T, want object", key, v)
	}
	return sub
}

func sliceField(t *testing.T, m map[string]any, key string) []any {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q", key)
	}
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("key %q = %T, want array", key, v)
	}
	return arr
}

func numField(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q in %v", key, m)
	}
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("key %q = %T (%v), want number", key, v, v)
	}
	return f
}

func boolField(t *testing.T, m map[string]any, key string) bool {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q in %v", key, m)
	}
	b, ok := v.(bool)
	if !ok {
		t.Fatalf("key %q = %T (%v), want bool", key, v, v)
	}
	return b
}

func strField(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q in %v", key, m)
	}
	s, ok := v.(string)
	if !ok {
		t.Fatalf("key %q = %T (%v), want string", key, v, v)
	}
	return s
}

func findMetricComp(t *testing.T, report map[string]any, treatmentArm, metricName string) map[string]any {
	t.Helper()
	for _, rawComp := range sliceField(t, report, "comparisons") {
		comp := rawComp.(map[string]any)
		if strField(t, comp, "treatment_arm") != treatmentArm {
			continue
		}
		for _, rawMetric := range sliceField(t, comp, "metrics") {
			mc := rawMetric.(map[string]any)
			if strField(t, mc, "metric") == metricName {
				return mc
			}
		}
	}
	t.Fatalf("metric comparison (%s, %s) not found", treatmentArm, metricName)
	return nil
}

// Regression #3477-f1: contradictory evidence under the same source_id (both
// without source_version and with identical source_version) must NOT be dropped
// as duplicate, must resolve to unknown/unverified with contradictory_evidence > 0,
// and must be completely invariant to input ordering even on exact ties.
func TestRegressionF1SameIdentityConflictAndTotalOrder(t *testing.T) {
	mkPayload := func(eventsJSON string) string {
		return `{
			"contract_version": "1",
			"units": [{
				"unit_id": "u-f1",
				"project": "example/widget",
				"attempt": "a1",
				"owner": "role_owner",
				"roster": ["role_owner"],
				"roster_source": "opt_in_registry_v1",
				"arm": "A",
				"stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"required_gates": ["c9"],
				"events": [
					{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc-f1","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
					` + eventsJSON + `
				]
			}]
		}`
	}

	evPassNil := `{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"e-same","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}`
	evFailNil := `{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"e-same","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","gate_id":"c9","gate_status":"failed","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}`

	r1, b1 := replayToMap(t, mkPayload(evPassNil+","+evFailNil))
	_, b2 := replayToMap(t, mkPayload(evFailNil+","+evPassNil))
	if !bytes.Equal(b1, b2) {
		t.Fatalf("swapping equal-key conflicting unversioned events changed report:\n%s\nvs\n%s", b1, b2)
	}
	u1 := sliceField(t, r1, "unit_measurements")[0].(map[string]any)
	gates := mapField(t, mapField(t, u1, "measures"), "required_gates")
	dq := mapField(t, u1, "data_quality")
	if numField(t, gates, "unverified") != 1 || numField(t, gates, "satisfied") != 0 || numField(t, gates, "missed") != 0 {
		t.Fatalf("unversioned same-source_id conflict gates = %v, want unverified=1", gates)
	}
	if numField(t, dq, "contradictory_evidence") < 1 || numField(t, dq, "duplicate_events_dropped") != 0 {
		t.Fatalf("unversioned same-source_id conflict dq = %v, want contradictory>=1, dup=0", dq)
	}

	// Same source_id and same source_version=1 with conflicting statuses.
	evPassV1 := `{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"e-v1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}`
	evFailV1 := `{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"e-v1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"failed","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}`

	v1A, vb1 := replayToMap(t, mkPayload(evPassV1+","+evFailV1))
	_, vb2 := replayToMap(t, mkPayload(evFailV1+","+evPassV1))
	if !bytes.Equal(vb1, vb2) {
		t.Fatalf("swapping equal-key versioned conflicting events changed report")
	}
	uv1 := sliceField(t, v1A, "unit_measurements")[0].(map[string]any)
	vgates := mapField(t, mapField(t, uv1, "measures"), "required_gates")
	vdq := mapField(t, uv1, "data_quality")
	if numField(t, vgates, "unverified") != 1 || numField(t, vdq, "contradictory_evidence") < 1 || numField(t, vdq, "duplicate_events_dropped") != 0 {
		t.Fatalf("versioned same-source_id conflict = gates:%v dq:%v", vgates, vdq)
	}
}

// Regression #3477-f2: supersession must withdraw gate_evidence, release_outcome,
// cost, wake, and scope_accepted (not only claims/ready/blocked), while untrusted
// supersession must never withdraw a trusted verified record.
func TestRegressionF2SupersessionAppliesAcrossAllEventKinds(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id": "u-f2",
			"project": "example/widget",
			"attempt": "a2",
			"owner": "role_owner",
			"roster": ["role_owner", "role_test"],
			"roster_source": "opt_in_registry_v1",
			"arm": "A",
			"stratum": {"change_size": "single", "queue_state": "empty"},
			"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
			"required_gates": ["g-withdrawn", "g-protected"],
			"events": [
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc-1","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g-pass-1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"g-withdrawn","source_version":1,"gate_id":"g-withdrawn","gate_status":"passed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"sup-g1","kind":"superseded","basis":"verified","trusted_evidence_adapter":true,"replaces":"g-pass-1","occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g-pass-2","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"g-protected","source_version":1,"gate_id":"g-protected","gate_status":"passed","occurred_at":"2026-12-30T10:07:00Z","observed_at":"2026-12-30T10:07:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"sup-g2-untrusted","kind":"superseded","basis":"observed","trusted_evidence_adapter":false,"actor":"role_test","replaces":"g-pass-2","occurred_at":"2026-12-30T10:08:00Z","observed_at":"2026-12-30T10:08:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"cost-1","kind":"cost","basis":"observed","actor":"role_test","input_tokens":5000,"output_tokens":500,"cache_tokens":100,"occurred_at":"2026-12-30T10:09:00Z","observed_at":"2026-12-30T10:09:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"sup-cost","kind":"superseded","basis":"observed","actor":"role_owner","replaces":"cost-1","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"wake-1","kind":"wake","basis":"observed","actor":"role_owner","recipient":"role_test","wake_id":"w1","wake_cause":"direct_relay","wake_classification":"actionable","delivery_state":"delivered","occurred_at":"2026-12-30T10:11:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"sup-wake","kind":"superseded","basis":"observed","actor":"role_owner","replaces":"wake-1","occurred_at":"2026-12-30T10:12:00Z","observed_at":"2026-12-30T10:12:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"out-live","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"outcome":"verified_live","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"sup-out","kind":"superseded","basis":"verified","trusted_evidence_adapter":true,"replaces":"out-live","occurred_at":"2026-12-30T10:31:00Z","observed_at":"2026-12-30T10:31:00Z"}
			]
		}]
	}`

	rep, _ := replayToMap(t, payload)
	u := sliceField(t, rep, "unit_measurements")[0].(map[string]any)
	measures := mapField(t, u, "measures")
	gates := mapField(t, measures, "required_gates")
	rel := mapField(t, measures, "release_time_seconds")
	inTok := mapField(t, measures, "input_tokens")
	dq := mapField(t, u, "data_quality")

	if numField(t, gates, "unverified") != 1 || numField(t, gates, "satisfied") != 1 {
		t.Fatalf("expected g-withdrawn unverified and g-protected satisfied, got %v", gates)
	}
	if strField(t, u, "outcome") != "unknown" || boolField(t, rel, "known") {
		t.Fatalf("superseded verified_live must become unknown with known=false, got outcome=%v rel=%v", u["outcome"], rel)
	}
	wakes := mapField(t, measures, "wakes_total")
	if inTok["total"] != nil || boolField(t, wakes, "known") {
		t.Fatalf("superseded cost/wake must be withdrawn, got inTok=%v wakes=%v", inTok, wakes)
	}
	if numField(t, dq, "unauthorized_events_ignored") != 1 {
		t.Fatalf("untrusted supersession of trusted gate should increment unauthorized_events_ignored, got %v", dq)
	}
}

// Regression #3477-f3: verified gate and outcome evidence carrying a revision
// different from the epoch's pinned revision must be rejected, and conflicting
// revisions within one epoch must make the epoch unverifiable.
func TestRegressionF3RevisionMismatchAndConflictingEpochRevisions(t *testing.T) {
	mismatchPayload := `{
		"contract_version": "1",
		"units": [{
			"unit_id": "u-f3-a",
			"project": "example/widget",
			"attempt": "a3",
			"owner": "role_owner",
			"roster": ["role_owner"],
			"roster_source": "opt_in_registry_v1",
			"arm": "A",
			"stratum": {"change_size": "single", "queue_state": "empty"},
			"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
			"required_gates": ["c9"],
			"events": [
				{"project":"example/widget","attempt":"a3","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a3","epoch":1,"revision":"ffffffffffffffffffffffffffffffffffffffff","event_id":"g-wrong-rev","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a3","epoch":1,"revision":"ffffffffffffffffffffffffffffffffffffffff","event_id":"out-wrong-rev","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"outcome":"verified_live","occurred_at":"2026-12-30T10:20:00Z","observed_at":"2026-12-30T10:20:00Z"}
			]
		}]
	}`
	rep, _ := replayToMap(t, mismatchPayload)
	u := sliceField(t, rep, "unit_measurements")[0].(map[string]any)
	gates := mapField(t, mapField(t, u, "measures"), "required_gates")
	if numField(t, gates, "unverified") != 1 || numField(t, gates, "satisfied") != 0 {
		t.Fatalf("mismatched revision gate must stay unverified, got %v", gates)
	}
	if strField(t, u, "outcome") != "unknown" {
		t.Fatalf("mismatched revision outcome must stay unknown, got %v", u["outcome"])
	}
	dq := mapField(t, u, "data_quality")
	if numField(t, dq, "revision_mismatches") < 2 {
		t.Fatalf("expected revision_mismatches >= 2, got %v", dq)
	}

	// Conflicting revisions within the same epoch must also fail closed.
	conflictPayload := `{
		"contract_version": "1",
		"units": [{
			"unit_id": "u-f3-b",
			"project": "example/widget",
			"attempt": "a3b",
			"owner": "role_owner",
			"roster": ["role_owner"],
			"roster_source": "opt_in_registry_v1",
			"arm": "A",
			"stratum": {"change_size": "single", "queue_state": "empty"},
			"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
			"required_gates": ["c9"],
			"events": [
				{"project":"example/widget","attempt":"a3b","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc1","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a3b","epoch":1,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"acc2","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a3b","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
			]
		}]
	}`
	repC, _ := replayToMap(t, conflictPayload)
	uC := sliceField(t, repC, "unit_measurements")[0].(map[string]any)
	gC := mapField(t, mapField(t, uC, "measures"), "required_gates")
	if numField(t, gC, "unverified") != 1 || numField(t, gC, "satisfied") != 0 {
		t.Fatalf("conflicting epoch revisions must leave gate unverified, got %v", gC)
	}
}

// Regression #3477-f4: unrecognized gate statuses ('pending', 'cancelled', etc.)
// must fail closed on BOTH required_gates and handoff prerequisites.
func TestRegressionF4UnrecognizedGateStatusFailsClosedOnHandoffs(t *testing.T) {
	for _, badStatus := range []string{"pending", "cancelled"} {
		payload := `{
			"contract_version": "1",
			"units": [{
				"unit_id": "u-f4",
				"project": "example/widget",
				"attempt": "a4",
				"owner": "role_owner",
				"roster": ["role_owner", "role_build", "role_test"],
				"roster_source": "opt_in_registry_v1",
				"arm": "A",
				"stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"required_gates": ["c9"],
				"required_handoffs": ["h1"],
				"events": [
					{"project":"example/widget","attempt":"a4","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc4","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
					{"project":"example/widget","attempt":"a4","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"` + badStatus + `","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
					{"project":"example/widget","attempt":"a4","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","dependency_ids":["c9"],"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
					{"project":"example/widget","attempt":"a4","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"ex1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z","ended_at":"2026-12-30T10:25:00Z"}
				]
			}]
		}`
		rep, _ := replayToMap(t, payload)
		u := sliceField(t, rep, "unit_measurements")[0].(map[string]any)
		measures := mapField(t, u, "measures")
		gates := mapField(t, measures, "required_gates")
		handoffs := mapField(t, measures, "required_handoffs")
		wait := mapField(t, measures, "actionable_wait_seconds")
		if numField(t, gates, "unverified") != 1 || numField(t, handoffs, "unverified") != 1 || numField(t, handoffs, "satisfied") != 0 || boolField(t, wait, "known") {
			t.Fatalf("status=%q must fail closed: gates=%v handoffs=%v wait=%v", badStatus, gates, handoffs, wait)
		}
	}
}

// Regression #3477-f5: costs and wakes from a replaced epoch observed after
// epoch_replaced must still be included in unit totals and coverage.
func TestRegressionF5LateOldEpochCostsAndWakesCounted(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id": "u-f5",
			"project": "example/widget",
			"attempt": "a5",
			"owner": "role_owner",
			"roster": ["role_owner", "role_test"],
			"roster_source": "opt_in_registry_v1",
			"arm": "A",
			"stratum": {"change_size": "single", "queue_state": "empty"},
			"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
			"events": [
				{"project":"example/widget","attempt":"a5","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a5","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a5","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c-ep1-late","kind":"cost","basis":"observed","actor":"role_test","input_tokens":9000,"output_tokens":900,"cache_tokens":100,"occurred_at":"2026-12-30T10:09:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a5","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"w-ep1-late","kind":"wake","basis":"observed","actor":"role_owner","recipient":"role_test","wake_id":"w-old","wake_cause":"direct_relay","wake_classification":"actionable","delivery_state":"delivered","occurred_at":"2026-12-30T10:09:30Z","observed_at":"2026-12-30T10:11:30Z"},
				{"project":"example/widget","attempt":"a5","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"c-ep2","kind":"cost","basis":"observed","actor":"role_test","input_tokens":100,"output_tokens":50,"cache_tokens":25,"occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z"}
			]
		}]
	}`
	rep, _ := replayToMap(t, payload)
	u := sliceField(t, rep, "unit_measurements")[0].(map[string]any)
	measures := mapField(t, u, "measures")
	inTok := mapField(t, measures, "input_tokens")
	if numField(t, inTok, "total") != 9100 || numField(t, inTok, "eligible_count") != 2 {
		t.Fatalf("late epoch-1 cost must be counted: input_tokens=%v", inTok)
	}
	wakes := mapField(t, measures, "wakes_total")
	if !boolField(t, wakes, "known") || numField(t, wakes, "value") != 1 {
		t.Fatalf("late epoch-1 wake must be counted: wakes_total=%v", wakes)
	}
}

// Regression #3477-f6: partial/missing token costs, missing-event / metadata-expired
// relays, and unstarted eligible handoffs must remain unknown and mark comparisons
// inconclusive rather than producing false savings.
func TestRegressionF6CoverageGapsAndAbsentRelaysInconclusive(t *testing.T) {
	// Probe 1: Arm A has complete cost (2000 tokens); Arm B has one unit missing
	// output_tokens and one unit with no cost event at all.
	probe1 := `{
		"contract_version": "1",
		"units": [
			{
				"unit_id": "a1", "project": "example/widget", "attempt": "a1",
				"owner": "role_owner", "roster": ["role_owner"], "roster_source": "opt_in_registry_v1",
				"arm": "A", "stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c1","kind":"cost","basis":"observed","actor":"role_owner","input_tokens":1000,"output_tokens":500,"cache_tokens":500,"occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
				]
			},
			{
				"unit_id": "b1", "project": "example/widget", "attempt": "b1",
				"owner": "role_owner", "roster": ["role_owner"], "roster_source": "opt_in_registry_v1",
				"arm": "B", "stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"b1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"cb1","kind":"cost","basis":"observed","actor":"role_owner","input_tokens":1000,"cache_tokens":0,"occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
				]
			},
			{
				"unit_id": "b2", "project": "example/widget", "attempt": "b2",
				"owner": "role_owner", "roster": ["role_owner"], "roster_source": "opt_in_registry_v1",
				"arm": "B", "stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"b2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc2","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"}
				]
			}
		]
	}`
	rep1, _ := replayToMap(t, probe1)
	tokComp := findMetricComp(t, rep1, "B", "total_tokens")
	if !boolField(t, tokComp, "inconclusive") || tokComp["relative_change"] != nil {
		t.Fatalf("partial/missing token cost must be inconclusive with nil relative_change, got %v", tokComp)
	}

	// Probe 2: Arm A has 1 relay; Arm B is a metadata_expired unit with 0 events.
	probe2 := `{
		"contract_version": "1",
		"units": [
			{
				"unit_id": "a1", "project": "example/widget", "attempt": "a1",
				"owner": "role_owner", "roster": ["role_owner", "role_coord", "role_test"], "roster_source": "opt_in_registry_v1",
				"arm": "A", "stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"handoff_relay","basis":"observed","actor":"role_coord","recipient":"role_test","linked_handoff_id":"h1","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
				]
			},
			{
				"unit_id": "b1", "project": "example/widget", "attempt": "b1",
				"owner": "role_owner", "roster": ["role_owner", "role_coord", "role_test"], "roster_source": "opt_in_registry_v1",
				"arm": "B", "stratum": {"change_size": "single", "queue_state": "empty"},
				"metadata_expired": true,
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": []
			}
		]
	}`
	rep2, _ := replayToMap(t, probe2)
	relComp := findMetricComp(t, rep2, "B", "coordinator_relays")
	if !boolField(t, relComp, "inconclusive") || relComp["relative_change"] != nil {
		t.Fatalf("metadata_expired zero-event unit must make coordinator_relays inconclusive, got %v", relComp)
	}

	// Probe 3: Partial coverage on an unsuppressed (>=3 per arm) stratum
	// (Arm B has 2 complete cost units + 1 partial-cost unit, and 1 unstarted
	// eligible handoff) must mark both metrics inconclusive with observed/eligible counts.
	probe3 := `{
		"contract_version": "1",
		"units": [
			{
				"unit_id": "a1", "project": "example/widget", "attempt": "a1",
				"owner": "role_owner", "roster": ["role_owner", "role_build", "role_test"], "roster_source": "opt_in_registry_v1",
				"arm": "A", "stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rd-a1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
					{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"ex-a1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z","ended_at":"2026-12-30T10:25:00Z"},
					{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c-a1","kind":"cost","basis":"observed","actor":"role_owner","input_tokens":1000,"output_tokens":500,"cache_tokens":500,"occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
				]
			},
			{
				"unit_id": "a2", "project": "example/widget", "attempt": "a2",
				"owner": "role_owner", "roster": ["role_owner", "role_build", "role_test"], "roster_source": "opt_in_registry_v1",
				"arm": "A", "stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rd-a2","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
					{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"ex-a2","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z","ended_at":"2026-12-30T10:25:00Z"},
					{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c-a2","kind":"cost","basis":"observed","actor":"role_owner","input_tokens":1000,"output_tokens":500,"cache_tokens":500,"occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
				]
			},
			{
				"unit_id": "a3", "project": "example/widget", "attempt": "a3",
				"owner": "role_owner", "roster": ["role_owner", "role_build", "role_test"], "roster_source": "opt_in_registry_v1",
				"arm": "A", "stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"a3","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rd-a3","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
					{"project":"example/widget","attempt":"a3","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"ex-a3","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z","ended_at":"2026-12-30T10:25:00Z"},
					{"project":"example/widget","attempt":"a3","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c-a3","kind":"cost","basis":"observed","actor":"role_owner","input_tokens":1000,"output_tokens":500,"cache_tokens":500,"occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
				]
			},
			{
				"unit_id": "b1", "project": "example/widget", "attempt": "b1",
				"owner": "role_owner", "roster": ["role_owner", "role_build", "role_test"], "roster_source": "opt_in_registry_v1",
				"arm": "B", "stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"b1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rd-b1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
					{"project":"example/widget","attempt":"b1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"ex-b1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z","ended_at":"2026-12-30T10:20:00Z"},
					{"project":"example/widget","attempt":"b1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rd-b2","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["docs"],"handoff_id":"h2-never-started","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
					{"project":"example/widget","attempt":"b1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c-b1","kind":"cost","basis":"observed","actor":"role_owner","input_tokens":500,"output_tokens":250,"cache_tokens":250,"occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
				]
			},
			{
				"unit_id": "b2", "project": "example/widget", "attempt": "b2",
				"owner": "role_owner", "roster": ["role_owner", "role_build", "role_test"], "roster_source": "opt_in_registry_v1",
				"arm": "B", "stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"b2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rd-b2a","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
					{"project":"example/widget","attempt":"b2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"ex-b2a","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z","ended_at":"2026-12-30T10:20:00Z"},
					{"project":"example/widget","attempt":"b2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c-b2","kind":"cost","basis":"observed","actor":"role_owner","input_tokens":500,"output_tokens":250,"cache_tokens":250,"occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
				]
			},
			{
				"unit_id": "b3", "project": "example/widget", "attempt": "b3",
				"owner": "role_owner", "roster": ["role_owner", "role_build", "role_test"], "roster_source": "opt_in_registry_v1",
				"arm": "B", "stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"b3","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rd-b3a","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
					{"project":"example/widget","attempt":"b3","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"ex-b3a","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z","ended_at":"2026-12-30T10:20:00Z"},
					{"project":"example/widget","attempt":"b3","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c-b3","kind":"cost","basis":"observed","actor":"role_owner","input_tokens":500,"cache_tokens":250,"occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
				]
			}
		]
	}`
	rep3, _ := replayToMap(t, probe3)
	tokComp3 := findMetricComp(t, rep3, "B", "total_tokens")
	if !boolField(t, tokComp3, "inconclusive") || numField(t, tokComp3, "treatment_observed") != 2 || numField(t, tokComp3, "treatment_eligible") != 3 {
		t.Fatalf("partial cost coverage (2/3) must mark total_tokens inconclusive with observed/eligible counts, got %v", tokComp3)
	}
	waitComp3 := findMetricComp(t, rep3, "B", "actionable_wait_seconds")
	if !boolField(t, waitComp3, "inconclusive") || numField(t, waitComp3, "treatment_observed") != 2 || numField(t, waitComp3, "treatment_eligible") != 3 {
		t.Fatalf("unstarted eligible handoff must mark actionable_wait_seconds inconclusive, got %v", waitComp3)
	}
}

// Regression #3477-f7: lower-basis participant release_outcome posts must never
// override or erase a trusted verified_live outcome, while conflicting trusted
// outcomes resolve to unknown with contradictory_evidence > 0.
func TestRegressionF7UnverifiedOutcomePostCannotOverrideVerifiedLive(t *testing.T) {
	for _, postOutcome := range []string{"verified_live", "failed"} {
		payload := `{
			"contract_version": "1",
			"units": [{
				"unit_id": "u-f7",
				"project": "example/widget",
				"attempt": "a7",
				"owner": "role_owner",
				"roster": ["role_owner", "role_test"],
				"roster_source": "opt_in_registry_v1",
				"arm": "A",
				"stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"a7","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
					{"project":"example/widget","attempt":"a7","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"live-trusted","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"outcome":"verified_live","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z"},
					{"project":"example/widget","attempt":"a7","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"post-echo","kind":"release_outcome","basis":"observed","actor":"role_test","outcome":"` + postOutcome + `","occurred_at":"2026-12-30T10:35:00Z","observed_at":"2026-12-30T10:35:00Z"}
				]
			}]
		}`
		rep, _ := replayToMap(t, payload)
		u := sliceField(t, rep, "unit_measurements")[0].(map[string]any)
		rel := mapField(t, mapField(t, u, "measures"), "release_time_seconds")
		if strField(t, u, "outcome") != "verified_live" || !boolField(t, rel, "known") || math.Abs(numField(t, rel, "seconds")-1800) > 1e-6 {
			t.Fatalf("observed %q post erased trusted verified_live: outcome=%v rel=%v", postOutcome, u["outcome"], rel)
		}
	}
}

// Regression #3477-f8: non-mandatory holds (is_mandatory_hold=false) must NOT
// be subtracted from actionable wait, while mandatory holds ARE subtracted.
func TestRegressionF8NonMandatoryHoldDoesNotSubtractActionableWait(t *testing.T) {
	mk := func(mandatory string) string {
		return `{
			"contract_version": "1",
			"units": [{
				"unit_id": "u-f8",
				"project": "example/widget",
				"attempt": "a8",
				"owner": "role_owner",
				"roster": ["role_owner", "role_build", "role_test"],
				"roster_source": "opt_in_registry_v1",
				"arm": "A",
				"stratum": {"change_size": "single", "queue_state": "empty"},
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"a8","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"av","kind":"availability","basis":"observed","actor":"role_test","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z","ended_at":"2026-12-30T10:30:00Z"},
					{"project":"example/widget","attempt":"a8","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rd","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
					{"project":"example/widget","attempt":"a8","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"hld","kind":"hold","basis":"observed","responsible":"role_test","is_mandatory_hold":` + mandatory + `,"occurred_at":"2026-12-30T10:07:00Z","observed_at":"2026-12-30T10:07:00Z","ended_at":"2026-12-30T10:12:00Z"},
					{"project":"example/widget","attempt":"a8","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"ex","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z","ended_at":"2026-12-30T10:25:00Z"}
				]
			}]
		}`
	}

	repOpt, _ := replayToMap(t, mk("false"))
	uOpt := sliceField(t, repOpt, "unit_measurements")[0].(map[string]any)
	wOpt := mapField(t, mapField(t, uOpt, "measures"), "actionable_wait_seconds")
	if !boolField(t, wOpt, "known") || math.Abs(numField(t, wOpt, "seconds")-600) > 1e-6 {
		t.Fatalf("optional hold must not subtract from actionable wait: want 600s, got %v", wOpt)
	}

	repMand, _ := replayToMap(t, mk("true"))
	uMand := sliceField(t, repMand, "unit_measurements")[0].(map[string]any)
	wMand := mapField(t, mapField(t, uMand, "measures"), "actionable_wait_seconds")
	if !boolField(t, wMand, "known") || math.Abs(numField(t, wMand, "seconds")-300) > 1e-6 {
		t.Fatalf("mandatory hold must subtract from actionable wait: want 300s, got %v", wMand)
	}
}

// Regression #3477-f9: paired blockers must preserve the earliest open start on
// repeated opens and match blocker_resolved posted by a different actor without
// a responsible field.
func TestRegressionF9BlockerPairingRepeatedOpenAndUnblockerResolution(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id": "u-f9",
			"project": "example/widget",
			"attempt": "a9",
			"owner": "role_owner",
			"roster": ["role_owner", "role_build", "role_test"],
			"roster_source": "opt_in_registry_v1",
			"arm": "A",
			"stratum": {"change_size": "single", "queue_state": "empty"},
			"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
			"events": [
				{"project":"example/widget","attempt":"a9","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"b-open-1","kind":"blocked","basis":"observed","actor":"role_test","responsible":"role_test","blocker_id":"b1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a9","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"b-open-2","kind":"blocked","basis":"observed","actor":"role_test","responsible":"role_test","blocker_id":"b1","occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z"},
				{"project":"example/widget","attempt":"a9","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"b-res","kind":"blocked","basis":"observed","actor":"role_build","blocker_id":"b1","blocker_resolved":true,"occurred_at":"2026-12-30T10:20:00Z","observed_at":"2026-12-30T10:20:00Z"}
			]
		}]
	}`
	rep, _ := replayToMap(t, payload)
	u := sliceField(t, rep, "unit_measurements")[0].(map[string]any)
	measures := mapField(t, u, "measures")
	blk := mapField(t, measures, "blocked_union_seconds")
	if !boolField(t, blk, "known") || math.Abs(numField(t, blk, "seconds")-900) > 1e-6 {
		t.Fatalf("blocked_union_seconds = %v, want known 900 (min 5..20)", blk)
	}
}

// Regression #3477-f10: missing occurred_at must NEVER fall back to observed_at
// for measured durations such as release_time_seconds.
func TestRegressionF10MissingSourceTimeNeverFallsBackToObservedAt(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id": "u-f10",
			"project": "example/widget",
			"attempt": "a10",
			"owner": "role_owner",
			"roster": ["role_owner"],
			"roster_source": "opt_in_registry_v1",
			"arm": "A",
			"stratum": {"change_size": "single", "queue_state": "empty"},
			"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
			"events": [
				{"project":"example/widget","attempt":"a10","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a10","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"live-no-src","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"outcome":"verified_live","observed_at":"2026-12-30T10:50:00Z"}
			]
		}]
	}`
	rep, _ := replayToMap(t, payload)
	u := sliceField(t, rep, "unit_measurements")[0].(map[string]any)
	rel := mapField(t, mapField(t, u, "measures"), "release_time_seconds")
	if boolField(t, rel, "known") || rel["seconds"] != nil {
		t.Fatalf("missing occurred_at must keep release_time_seconds unknown/nil, got %v", rel)
	}
}

// Regression #3477-f11: small (<3) cohorts must be suppressed, free-text fields
// (wake_cause, workload_mode, classification_source, exclusion reason) must map
// to allowlisted enums without echoing raw text, and unit_key must not be an
// unsalted guessable hash of unit/project/attempt.
func TestRegressionF11CohortSuppressionFreeTextSanitizationAndNonHashUnitKey(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"classification_source": "alice private notes",
		"units": [
			{
				"unit_id": "u-f11",
				"project": "example/widget",
				"attempt": "a11",
				"owner": "role_owner",
				"roster": ["role_owner", "role_test"],
				"roster_source": "opt_in_registry_v1",
				"arm": "A",
				"stratum": {"change_size": "single", "queue_state": "empty"},
				"workload_mode": "alice on call",
				"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
				"events": [
					{"project":"example/widget","attempt":"a11","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"w1","kind":"wake","basis":"observed","actor":"role_owner","recipient":"role_test","wake_id":"wk1","wake_cause":"asked alice@example.com PR 42","wake_classification":"actionable","delivery_state":"delivered","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
				]
			},
			{
				"unit_id": "u-f11-ex",
				"project": "example/widget",
				"attempt": "a11-ex",
				"owner": "role_owner",
				"roster": ["role_owner"],
				"roster_source": "opt_in_registry_v1",
				"arm": "A",
				"stratum": {"change_size": "single", "queue_state": "empty"},
				"exclusion": {"reason": "alice left early", "stage": "pre_allocation"},
				"events": []
			}
		]
	}`
	rep, raw := replayToMap(t, payload)
	text := string(raw)
	for _, leaked := range []string{"alice", "PR 42", "alice@example.com", "alice on call", "alice private notes", "alice left early"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("sanitized report leaked free-text %q", leaked)
		}
	}

	cohort := sliceField(t, rep, "cohorts")[0].(map[string]any)
	if !boolField(t, cohort, "suppressed") {
		t.Fatalf("single-unit cohort must be suppressed, got %v", cohort)
	}
	if _, hasRel := cohort["release_time_seconds"]; hasRel {
		t.Fatalf("suppressed cohort must omit distribution stats, got %v", cohort)
	}

	u := sliceField(t, rep, "unit_measurements")[0].(map[string]any)
	sum := sha256.Sum256([]byte("u-f11|example/widget|a11"))
	unsaltedHash := "u-" + hex.EncodeToString(sum[:8])
	if strField(t, u, "unit_key") == unsaltedHash {
		t.Fatalf("unit_key %q must not be an unsalted hash of guessable inputs", unsaltedHash)
	}
}

// Regression #3477-f12: is_retry=true must only be honored for the current
// exclusive holder; a different role reserving an already-held exclusive scope
// with is_retry=true must record duplicate_exclusive_starts=1.
func TestRegressionF12RetryFlagCannotBypassExclusiveClaimForDifferentRole(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id": "u-f12",
			"project": "example/widget",
			"attempt": "a12",
			"owner": "role_owner",
			"roster": ["role_owner", "role_build", "role_test"],
			"roster_source": "opt_in_registry_v1",
			"arm": "B",
			"stratum": {"change_size": "single", "queue_state": "empty"},
			"window": {"start": "2026-12-30T10:00:00Z", "end": "2026-12-30T11:00:00Z"},
			"events": [
				{"project":"example/widget","attempt":"a12","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c1","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"clm-1","occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a12","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c2","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"clm-1-retry","is_retry":true,"occurred_at":"2026-12-30T10:02:00Z","observed_at":"2026-12-30T10:02:00Z"},
				{"project":"example/widget","attempt":"a12","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c3","kind":"claim","basis":"observed","actor":"role_test","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"clm-2","is_retry":true,"occurred_at":"2026-12-30T10:03:00Z","observed_at":"2026-12-30T10:03:00Z"}
			]
		}]
	}`
	rep, _ := replayToMap(t, payload)
	u := sliceField(t, rep, "unit_measurements")[0].(map[string]any)
	measures := mapField(t, u, "measures")
	dupEx := mapField(t, measures, "duplicate_exclusive_starts")
	if !boolField(t, dupEx, "known") || numField(t, dupEx, "value") != 1 {
		t.Fatalf("different-role is_retry must count as 1 duplicate exclusive start, got %v", dupEx)
	}
}

// Regression #3477-f13: ReplayJSON must reject trailing closing braces and
// garbage after the root JSON object.
func TestRegressionF13TrailingGarbageAfterClosingBraceRejected(t *testing.T) {
	if _, err := ReplayJSON([]byte(`{"contract_version":"1","units":[]}}garbage`)); err == nil {
		t.Fatal("expected ReplayJSON to reject stray closing brace and trailing garbage")
	}
}

// Regression #3477-f14: always-constant report flags must be removed from the
// serialized Report schema (documented in package doc and enforced by import guard).
func TestRegressionF14NoSurplusConstantReportFlags(t *testing.T) {
	rep, _ := replayToMap(t, `{"contract_version":"1","units":[]}`)
	for _, removed := range []string{"read_only", "simulated_baseline_only", "equates_simulation_with_observed_savings"} {
		if _, exists := rep[removed]; exists {
			t.Fatalf("surplus constant flag %q must not appear in serialized report", removed)
		}
	}
}
