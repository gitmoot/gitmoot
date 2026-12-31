package boardreplay

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"
)

// Round-4 regression suite: every test drives ReplayJSON and inspects the
// serialized JSON report via generic maps so EVERY test compiles unchanged
// against d6346e67, fails RED on d6346e67, and passes GREEN on Round 4.

func r4ReplayMap(t *testing.T, payload string) (map[string]any, []byte) {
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
		t.Fatalf("unmarshal report: %v", err)
	}
	return out, raw
}

func r4Map(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("key %q = %T (%v), want object", key, m[key], m[key])
	}
	return v
}

func r4Slice(t *testing.T, m map[string]any, key string) []any {
	t.Helper()
	v, ok := m[key].([]any)
	if !ok {
		t.Fatalf("key %q = %T (%v), want array", key, m[key], m[key])
	}
	return v
}

func r4Num(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("key %q = %T (%v), want number", key, m[key], m[key])
	}
	return v
}

func r4Bool(t *testing.T, m map[string]any, key string) bool {
	t.Helper()
	v, ok := m[key].(bool)
	if !ok {
		t.Fatalf("key %q = %T (%v), want bool", key, m[key], m[key])
	}
	return v
}

func r4Opt(t *testing.T, m map[string]any, key string) (float64, bool) {
	t.Helper()
	obj := r4Map(t, m, key)
	if !r4Bool(t, obj, "known") {
		return 0, false
	}
	if f, ok := obj["value"].(float64); ok {
		return f, true
	}
	if f, ok := obj["seconds"].(float64); ok {
		return f, true
	}
	t.Fatalf("key %q marked known=true without value/seconds: %v", key, obj)
	return 0, false
}

// R4-1 (open #3477-f6): Per-measure role-time coverage, positive availability
// requirement for actionable_idle_seconds, unknown epoch boundary on unstarted
// handoff, and unlinked handoff_relay keeping coordinator_relays unknown.
func TestRegressionR4PerMeasureRoleTimeAvailabilityAndUnlinkedRelays(t *testing.T) {
	// Probe 1: ready-only unit must leave execution, queue, blocked, and idle unknown.
	p1 := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-ready-only","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}
			]
		}]
	}`
	rep1, _ := r4ReplayMap(t, p1)
	m1 := r4Map(t, r4Slice(t, rep1, "unit_measurements")[0].(map[string]any), "measures")
	for _, field := range []string{"execution_union_seconds", "queue_union_seconds", "blocked_union_seconds", "actionable_idle_seconds"} {
		if v, known := r4Opt(t, m1, field); known {
			t.Fatalf("ready-only unit reported known %s=%v, want unknown", field, v)
		}
	}

	// Probe 2: handoff with 1500s actionable wait and NO availability event (or
	// availability lacking occurred_at) must keep actionable_idle_seconds unknown.
	p2NoAvail := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-no-avail","project":"example/widget","attempt":"a2",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","dependency_ids":["c9"],"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z","ended_at":"2026-12-30T10:40:00Z"}
			]
		}]
	}`
	rep2, _ := r4ReplayMap(t, p2NoAvail)
	m2 := r4Map(t, r4Slice(t, rep2, "unit_measurements")[0].(map[string]any), "measures")
	if v, known := r4Opt(t, m2, "actionable_idle_seconds"); known {
		t.Fatalf("handoff without availability must leave actionable_idle_seconds unknown, got %v", v)
	}

	// Probe 2b: availability lacking occurred_at must also leave idle unknown.
	p2UntimedAvail := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-untimed-avail","project":"example/widget","attempt":"a2b",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a2b","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"av","kind":"availability","basis":"observed","actor":"role_test","observed_at":"2026-12-30T10:00:00Z","ended_at":"2026-12-30T10:40:00Z"},
				{"project":"example/widget","attempt":"a2b","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a2b","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z","ended_at":"2026-12-30T10:40:00Z"}
			]
		}]
	}`
	rep2b, _ := r4ReplayMap(t, p2UntimedAvail)
	m2b := r4Map(t, r4Slice(t, rep2b, "unit_measurements")[0].(map[string]any), "measures")
	if v, known := r4Opt(t, m2b, "actionable_idle_seconds"); known {
		t.Fatalf("availability without occurred_at must leave actionable_idle_seconds unknown, got %v", v)
	}

	// Probe 3: availability present, epoch 2 lacks source start time, unstarted handoff -> idle unknown.
	p3 := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-ep-end","project":"example/widget","attempt":"a3",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a3","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"av","kind":"availability","basis":"observed","actor":"role_test","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z","ended_at":"2026-12-30T10:40:00Z"},
				{"project":"example/widget","attempt":"a3","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a3","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","observed_at":"2026-12-30T10:20:00Z"}
			]
		}]
	}`
	rep3, _ := r4ReplayMap(t, p3)
	m3 := r4Map(t, r4Slice(t, rep3, "unit_measurements")[0].(map[string]any), "measures")
	if v, known := r4Opt(t, m3, "actionable_idle_seconds"); known {
		t.Fatalf("unstarted handoff hitting untimed epoch boundary must leave idle unknown, got %v", v)
	}

	// Probe 4: handoff_relay without linked_handoff_id must keep coordinator_relays unknown.
	p4 := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-unlinked-rel","project":"example/widget","attempt":"a4",
			"owner":"role_owner","roster":["role_owner","role_coord","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a4","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rel1","kind":"handoff_relay","basis":"observed","actor":"role_coord","recipient":"role_test","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}
			]
		}]
	}`
	rep4, _ := r4ReplayMap(t, p4)
	m4 := r4Map(t, r4Slice(t, rep4, "unit_measurements")[0].(map[string]any), "measures")
	if v, known := r4Opt(t, m4, "coordinator_relays"); known {
		t.Fatalf("unlinked handoff_relay must leave coordinator_relays unknown, got %v", v)
	}
}

// R4-2 (new [2]): compareEvents must be a strict transitive total order even
// when only some same-timestamp events carry a Sequence; all 6 permutations of
// {z(seq 1), a(seq 2), m(no seq)} must produce byte-identical reports.
func TestRegressionR4MixedSequenceOrderIsTransitiveAcrossAllPermutations(t *testing.T) {
	evs := []string{
		`{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":1,"event_id":"z","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"c1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}`,
		`{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":2,"event_id":"a","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"release","claim_mode":"exclusive","claim_id":"c1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}`,
		`{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"m","kind":"claim","basis":"observed","actor":"role_test","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"c2","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}`,
	}
	perms := [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}

	var firstBytes []byte
	for idx, p := range perms {
		payload := `{"contract_version":"1","units":[{"unit_id":"u-perm","project":"example/widget","attempt":"a1","owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1","arm":"B","stratum":{"change_size":"single","queue_state":"empty"},"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},"events":[` +
			evs[p[0]] + `,` + evs[p[1]] + `,` + evs[p[2]] + `]}]}`
		rep, raw := r4ReplayMap(t, payload)
		if idx == 0 {
			firstBytes = raw
			m := r4Map(t, r4Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
			dup, known := r4Opt(t, m, "duplicate_exclusive_starts")
			released, covered := r4Opt(t, m, "claims_released")
			if !known || dup != 0 || !covered || released != 1 {
				t.Fatalf("expected 0 duplicates and 1 release, got dup=%v rel=%v", dup, m["claims_released"])
			}
			continue
		}
		if !bytes.Equal(firstBytes, raw) {
			t.Fatalf("permutation %v produced different report from permutation 0", p)
		}
	}
}

// R4-3 (new [3]): Supersession must NOT compare the superseding event's own
// source_version or source_namespace against the target's.
func TestRegressionR4SupersessionDoesNotCompareOwnVersionOrNamespace(t *testing.T) {
	// Probe 1: c9 v5 passes at min 5; trusted superseded at min 6 with its OWN
	// source_id=sup1, source_version=1, source_namespace=board, replaces=c9 must withdraw c9.
	p1 := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-sup1","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g5","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":5,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"s1","kind":"superseded","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"board","source_id":"sup1","source_version":1,"replaces":"c9","occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"}
			]
		}]
	}`
	rep1, _ := r4ReplayMap(t, p1)
	u1 := r4Slice(t, rep1, "unit_measurements")[0].(map[string]any)
	g1 := r4Map(t, r4Map(t, u1, "measures"), "required_gates")
	dq1 := r4Map(t, u1, "data_quality")
	if r4Num(t, g1, "satisfied") != 0 || r4Num(t, g1, "unverified") != 1 || r4Num(t, dq1, "superseded_events") != 1 {
		t.Fatalf("trusted superseded with own version=1/ns=board must withdraw prior c9 v5: gates=%v dq=%v", g1, dq1)
	}

	// Probe 2: superseded with own source_version=9 at min 6 must NOT withdraw
	// a later c9 v2 pass at min 7.
	p2 := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-sup2","project":"example/widget","attempt":"a2",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"s9","kind":"superseded","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"sup9","source_version":9,"replaces":"c9","occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g2","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":2,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:07:00Z","observed_at":"2026-12-30T10:07:00Z"}
			]
		}]
	}`
	rep2, _ := r4ReplayMap(t, p2)
	u2 := r4Slice(t, rep2, "unit_measurements")[0].(map[string]any)
	g2 := r4Map(t, r4Map(t, u2, "measures"), "required_gates")
	if r4Num(t, g2, "satisfied") != 1 {
		t.Fatalf("superseded own version=9 at min 6 must not withdraw later c9 v2 at min 7: gates=%v", g2)
	}
}

// R4-4 (new [4]): A non-reviewer Owner outside Roster must be authorized to
// replace an epoch, and costs referencing unopened epochs must be counted as
// missing rather than silently dropped.
func TestRegressionR4OwnerOutsideRosterCanReplaceEpochAndUnopenedEpochCostMarkedMissing(t *testing.T) {
	p1 := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-owner-out","project":"example/widget","attempt":"a1",
			"owner":"lead","roster":["role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"lead","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c1","kind":"cost","basis":"observed","actor":"role_build","input_tokens":100,"output_tokens":20,"cache_tokens":10,"occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"lead","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"c2","kind":"cost","basis":"observed","actor":"role_build","input_tokens":500,"output_tokens":50,"cache_tokens":25,"occurred_at":"2026-12-30T10:12:00Z","observed_at":"2026-12-30T10:12:00Z"}
			]
		}]
	}`
	rep1, _ := r4ReplayMap(t, p1)
	u1 := r4Slice(t, rep1, "unit_measurements")[0].(map[string]any)
	m1 := r4Map(t, u1, "measures")
	g1 := r4Map(t, m1, "required_gates")
	in1 := r4Map(t, m1, "input_tokens")
	if r4Num(t, u1, "latest_epoch") != 2 || r4Num(t, g1, "unverified") != 1 || r4Num(t, in1, "total") != 600 {
		t.Fatalf("owner outside roster must open epoch 2 and include epoch-2 cost: latest=%v gates=%v in=%v",
			u1["latest_epoch"], g1, in1)
	}

	// Probe 2: cost event in an unopened epoch must be marked missing (not silently dropped).
	p2 := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-unopen-cost","project":"example/widget","attempt":"a2",
			"owner":"lead","roster":["role_build"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c1","kind":"cost","basis":"observed","actor":"role_build","input_tokens":100,"output_tokens":20,"cache_tokens":10,"occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"c2","kind":"cost","basis":"observed","actor":"role_build","input_tokens":500,"output_tokens":50,"cache_tokens":25,"occurred_at":"2026-12-30T10:12:00Z","observed_at":"2026-12-30T10:12:00Z"}
			]
		}]
	}`
	rep2, _ := r4ReplayMap(t, p2)
	in2 := r4Map(t, r4Map(t, r4Slice(t, rep2, "unit_measurements")[0].(map[string]any), "measures"), "input_tokens")
	if r4Num(t, in2, "missing_count") < 1 || r4Num(t, in2, "eligible_count") != 2 {
		t.Fatalf("unopened-epoch cost must increment missing_count: %v", in2)
	}
}

// R4-5 (new [5]): Conflicting cost records carrying delivery_bytes / latency
// must mark delivery cost (and observer split) missing rather than dropping it.
func TestRegressionR4CostConflictMarksDeliveryCostAndObserverSplitMissing(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-del-conf","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c1a","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"r1","delivery_bytes":100,"delivery_latency_ms":10,"observer_enabled":true,"occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c1b","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"r1","delivery_bytes":200,"delivery_latency_ms":20,"observer_enabled":true,"occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:02:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c2","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"r2","delivery_bytes":50,"delivery_latency_ms":5,"observer_enabled":true,"occurred_at":"2026-12-30T10:03:00Z","observed_at":"2026-12-30T10:03:00Z"}
			]
		}]
	}`
	rep, _ := r4ReplayMap(t, payload)
	m := r4Map(t, r4Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	del := r4Map(t, m, "delivery_bytes")
	delOn := r4Map(t, m, "delivery_bytes_observer_on")
	if r4Num(t, del, "eligible_count") != 2 || r4Num(t, del, "missing_count") != 1 || r4Num(t, delOn, "missing_count") != 1 {
		t.Fatalf("conflicting delivery cost must record missing_count=1: del=%v delOn=%v", del, delOn)
	}
}

// R4-6 (new [6]): Non-owner participants must NEVER pin or conflict an epoch's
// revision via scope_accepted, epoch_replaced (epoch 1), or findings.
func TestRegressionR4NonOwnerCannotPinOrConflictEpochRevision(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-pin-auth","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc-own","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"acc-bad","kind":"scope_accepted","basis":"observed","actor":"role_build","occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"cccccccccccccccccccccccccccccccccccccccc","event_id":"ep1-bad","kind":"epoch_replaced","basis":"observed","actor":"role_build","occurred_at":"2026-12-30T10:02:00Z","observed_at":"2026-12-30T10:02:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}
			]
		}]
	}`
	rep, _ := r4ReplayMap(t, payload)
	u := r4Slice(t, rep, "unit_measurements")[0].(map[string]any)
	g := r4Map(t, r4Map(t, u, "measures"), "required_gates")
	dq := r4Map(t, u, "data_quality")
	if r4Num(t, g, "satisfied") != 1 || r4Num(t, dq, "unauthorized_events_ignored") < 2 {
		t.Fatalf("non-owner scope_accepted/epoch_replaced must be ignored without invalidating owner pin: gates=%v dq=%v", g, dq)
	}
}

// R4-7 (new [7]): Gate evidence must NEVER pin its own revision when the owner
// has not pinned a full commit SHA for the epoch.
func TestRegressionR4GateEvidenceCannotSelfPinWithoutOwnerPin(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-self-pin","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"ccc","event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}
			]
		}]
	}`
	rep, _ := r4ReplayMap(t, payload)
	u := r4Slice(t, rep, "unit_measurements")[0].(map[string]any)
	g := r4Map(t, r4Map(t, u, "measures"), "required_gates")
	dq := r4Map(t, u, "data_quality")
	if r4Num(t, g, "satisfied") != 0 || r4Num(t, g, "unverified") != 1 || r4Num(t, dq, "revision_mismatches") < 1 {
		t.Fatalf("gate evidence must not self-pin revision 'ccc': gates=%v dq=%v", g, dq)
	}
}

// R4-8 (new [8]): Late-observed epoch-1 scope_accepted and claim conflicts must
// stay preserved as history, and an untimed earlier scope_accepted must make
// release_time_seconds unknown rather than using epoch 2's acceptance time.
func TestRegressionR4LateOrUntimedOldEpochAcceptanceAndClaimsPreserved(t *testing.T) {
	// Probe 1: epoch-1 scope_accepted at min 0 observed at min 11 (after epoch 2 at min 10)
	// + epoch-1 claim conflict at min 3 observed at min 11.
	p1 := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-late-acc","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"B","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc1","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":1,"event_id":"c1","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"k1","occurred_at":"2026-12-30T10:02:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":2,"event_id":"c2","kind":"claim","basis":"observed","actor":"role_test","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"k2","occurred_at":"2026-12-30T10:03:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"acc2","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"live","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"outcome":"verified_live","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z"}
			]
		}]
	}`
	rep1, _ := r4ReplayMap(t, p1)
	m1 := r4Map(t, r4Slice(t, rep1, "unit_measurements")[0].(map[string]any), "measures")
	rel1, relKnown1 := r4Opt(t, m1, "release_time_seconds")
	dup1, dupKnown1 := r4Opt(t, m1, "duplicate_exclusive_starts")
	if !relKnown1 || math.Abs(rel1-1800) > 1e-6 {
		t.Fatalf("late-observed epoch-1 acceptance must yield 1800s release time, got %v (known=%v)", rel1, relKnown1)
	}
	if !dupKnown1 || dup1 != 1 {
		t.Fatalf("late-observed epoch-1 claim conflict must yield 1 duplicate start, got %v (known=%v)", dup1, dupKnown1)
	}

	// Probe 2: epoch-1 scope_accepted WITHOUT occurred_at + epoch-2 scope_accepted at min 10 -> release time UNKNOWN (not 1200s).
	p2 := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-untimed-acc","project":"example/widget","attempt":"a2",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc1","kind":"scope_accepted","basis":"observed","actor":"role_owner","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"acc2","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"live","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"outcome":"verified_live","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z"}
			]
		}]
	}`
	rep2, _ := r4ReplayMap(t, p2)
	m2 := r4Map(t, r4Slice(t, rep2, "unit_measurements")[0].(map[string]any), "measures")
	if v, known := r4Opt(t, m2, "release_time_seconds"); known {
		t.Fatalf("untimed epoch-1 acceptance must leave release_time_seconds unknown, got %v", v)
	}
}

// R4-9 (new [9]): An untimed linked execution whose end is after actionableAt
// (or missing) must make actionable_wait_seconds unknown even when a later
// timed execution exists; an untimed execution that ended at/before actionableAt
// does not pollute the wait.
func TestRegressionR4UntimedLinkedExecutionMakesActionableWaitUnknownEvenWithLaterExec(t *testing.T) {
	pUnknown := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-untx","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x-untimed","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","observed_at":"2026-12-30T10:10:00Z","ended_at":"2026-12-30T10:12:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x-later","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z","ended_at":"2026-12-30T10:40:00Z"}
			]
		}]
	}`
	rep, _ := r4ReplayMap(t, pUnknown)
	m := r4Map(t, r4Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	if v, known := r4Opt(t, m, "actionable_wait_seconds"); known {
		t.Fatalf("untimed linked execution ending after actionableAt must leave wait unknown, got %v", v)
	}

	// Control: untimed execution that ended BEFORE actionableAt (min 4 <= min 5)
	// cannot be first post-actionable work, so later exec at min 30 yields 1500s.
	pPre := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-prex","project":"example/widget","attempt":"a2",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x-pre","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","observed_at":"2026-12-30T10:04:00Z","ended_at":"2026-12-30T10:04:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x-later","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z","ended_at":"2026-12-30T10:40:00Z"}
			]
		}]
	}`
	repPre, _ := r4ReplayMap(t, pPre)
	mPre := r4Map(t, r4Slice(t, repPre, "unit_measurements")[0].(map[string]any), "measures")
	wPre, knownPre := r4Opt(t, mPre, "actionable_wait_seconds")
	if !knownPre || math.Abs(wPre-1500) > 1e-6 {
		t.Fatalf("pre-actionable untimed execution should not block known wait 1500s, got %v (known=%v)", wPre, knownPre)
	}
}
