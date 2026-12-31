package boardreplay

import (
	"encoding/json"
	"math"
	"testing"
)

// Round-5 regression suite: every test drives ReplayJSON and inspects the
// serialized JSON report via generic maps so EVERY test compiles unchanged
// against 3bdd692b, fails RED on 3bdd692b, and passes GREEN on Round 5.

func r5ReplayMap(t *testing.T, payload string) map[string]any {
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
	return out
}

func r5Map(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("key %q = %T (%v), want object", key, m[key], m[key])
	}
	return v
}

func r5Slice(t *testing.T, m map[string]any, key string) []any {
	t.Helper()
	v, ok := m[key].([]any)
	if !ok {
		t.Fatalf("key %q = %T (%v), want array", key, m[key], m[key])
	}
	return v
}

func r5Num(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("key %q = %T (%v), want number", key, m[key], m[key])
	}
	return v
}

func r5Bool(t *testing.T, m map[string]any, key string) bool {
	t.Helper()
	v, ok := m[key].(bool)
	if !ok {
		t.Fatalf("key %q = %T (%v), want bool", key, m[key], m[key])
	}
	return v
}

func r5Opt(t *testing.T, m map[string]any, key string) (float64, bool) {
	t.Helper()
	obj := r5Map(t, m, key)
	if !r5Bool(t, obj, "known") {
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

// R5-1 (open #3477-f6): Actionable idle must remain unknown when the responsible
// role with an actionable interval has no availability evidence (another role's
// availability or an off-roster owner's availability cannot vouch for it), and
// unattributed execution must not set execution coverage.
func TestRegressionR5PerEligibleRoleAvailabilityAndAttributedCoverage(t *testing.T) {
	// Probe 1: handoff for role_test actionable 10:05..10:30, only role_build has availability.
	pOtherRole := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-avail-other","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"av-b","kind":"availability","basis":"observed","actor":"role_build","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z","ended_at":"2026-12-30T10:40:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z","ended_at":"2026-12-30T10:40:00Z"}
			]
		}]
	}`
	rep1 := r5ReplayMap(t, pOtherRole)
	m1 := r5Map(t, r5Slice(t, rep1, "unit_measurements")[0].(map[string]any), "measures")
	if v, known := r5Opt(t, m1, "actionable_idle_seconds"); known {
		t.Fatalf("role_build availability must not vouch for role_test idle, got %v", v)
	}

	// Probe 2: execution without actor/responsible must leave execution_union_seconds unknown.
	pNoActorExec := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-unattr-exec","project":"example/widget","attempt":"a2",
			"owner":"role_owner","roster":["role_owner","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x0","kind":"execution","basis":"observed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z","ended_at":"2026-12-30T10:15:00Z"}
			]
		}]
	}`
	rep2 := r5ReplayMap(t, pNoActorExec)
	m2 := r5Map(t, r5Slice(t, rep2, "unit_measurements")[0].(map[string]any), "measures")
	if v, known := r5Opt(t, m2, "execution_union_seconds"); known {
		t.Fatalf("unattributed execution must leave execution_union_seconds unknown, got %v", v)
	}
}

// R5-2 (new [2]): An off-roster owner is admitted only for authority events
// (scope_accepted, epoch_replaced, superseded); off-roster work/queue/holds/
// blockers must not report known 0 or multiply into blanket unit-wide blockers.
func TestRegressionR5OffRosterOwnerAuthorityOnlyAndNoBlanketBlocker(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-off-owner","project":"example/widget","attempt":"a1",
			"owner":"lead","roster":["role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x1","kind":"execution","basis":"observed","actor":"lead","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z","ended_at":"2026-12-30T10:15:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"q1","kind":"queue","basis":"observed","actor":"lead","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z","ended_at":"2026-12-30T10:15:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"h1","kind":"hold","basis":"observed","actor":"lead","is_mandatory_hold":true,"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z","ended_at":"2026-12-30T10:15:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"b1","kind":"blocked","basis":"observed","actor":"lead","responsible":"lead","occurred_at":"2026-12-30T10:20:00Z","observed_at":"2026-12-30T10:20:00Z","ended_at":"2026-12-30T10:30:00Z"}
			]
		}]
	}`
	rep := r5ReplayMap(t, payload)
	m := r5Map(t, r5Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	for _, field := range []string{"execution_union_seconds", "queue_union_seconds", "blocked_union_seconds"} {
		if v, known := r5Opt(t, m, field); known {
			t.Fatalf("off-roster owner %s must stay unknown (never 0 or blanket 1200s), got %v", field, v)
		}
	}
}

// R5-3 (new [3]): An epoch-1 scope_accepted dated at or after epoch 2's source
// start must be ignored as stale and must not shorten release_time_seconds.
func TestRegressionR5StaleOldEpochScopeAcceptedAfterReplacementIgnored(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-stale-acc","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"acc2","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc1-stale","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"live","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"outcome":"verified_live","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z"}
			]
		}]
	}`
	rep := r5ReplayMap(t, payload)
	u := r5Slice(t, rep, "unit_measurements")[0].(map[string]any)
	m := r5Map(t, u, "measures")
	dq := r5Map(t, u, "data_quality")
	rel, known := r5Opt(t, m, "release_time_seconds")
	if !known || math.Abs(rel-1200) > 1e-6 || r5Num(t, dq, "stale_epoch_events_ignored") != 1 {
		t.Fatalf("stale epoch-1 acceptance after replacement must be ignored: rel=%v known=%v dq=%v", rel, known, dq)
	}
}

// R5-4 (new [4]): Late-observed old-epoch ready and gate records that occurred
// before epoch replacement must remain in historical actionable wait without
// satisfying the new epoch's required gates.
func TestRegressionR5LateObservedOldEpochReadyAndGatePreservedInHistoricalWait(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-late-wait","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc1","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","dependency_ids":["c9"],"occurred_at":"2026-12-30T10:02:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:03:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:08:00Z","observed_at":"2026-12-30T10:08:00Z","ended_at":"2026-12-30T10:09:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"r2","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h2","occurred_at":"2026-12-30T10:12:00Z","observed_at":"2026-12-30T10:12:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"x2","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h2","occurred_at":"2026-12-30T10:14:00Z","observed_at":"2026-12-30T10:14:00Z","ended_at":"2026-12-30T10:16:00Z"}
			]
		}]
	}`
	rep := r5ReplayMap(t, payload)
	m := r5Map(t, r5Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	wait, known := r5Opt(t, m, "actionable_wait_seconds")
	denom := r5Map(t, m, "actionable_wait_handoffs")
	gates := r5Map(t, m, "required_gates")
	if !known || math.Abs(wait-420) > 1e-6 || r5Num(t, denom, "count") != 2 || r5Num(t, denom, "denominator") != 2 {
		t.Fatalf("late-observed epoch-1 ready+gate must yield 420s over 2/2 handoffs, got wait=%v known=%v denom=%v", wait, known, denom)
	}
	if r5Num(t, gates, "satisfied") != 0 || r5Num(t, gates, "unverified") != 1 {
		t.Fatalf("epoch-1 gate must not satisfy epoch-2 required gate: %v", gates)
	}
}

// R5-5 (new [5]): Wakes in an unopened epoch must make wakes_total unknown and
// record a missing entry for their delivery cost.
func TestRegressionR5UnopenedEpochWakesMakeWakesUnknownAndDeliveryMissing(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-unopen-wake","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"C","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"w1","kind":"wake","basis":"observed","actor":"role_owner","recipient":"role_test","wake_id":"wk1","wake_cause":"direct_relay","wake_classification":"actionable","delivery_state":"delivered","delivery_bytes":100,"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"w2","kind":"wake","basis":"observed","actor":"role_owner","recipient":"role_test","wake_id":"wk2","wake_cause":"direct_relay","wake_classification":"actionable","delivery_state":"delivered","delivery_bytes":200,"occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z"}
			]
		}]
	}`
	rep := r5ReplayMap(t, payload)
	m := r5Map(t, r5Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	if v, known := r5Opt(t, m, "wakes_total"); known {
		t.Fatalf("unopened-epoch wake must keep wakes_total unknown, got %v", v)
	}
	del := r5Map(t, m, "delivery_bytes")
	if r5Num(t, del, "eligible_count") != 2 || r5Num(t, del, "missing_count") != 1 {
		t.Fatalf("unopened-epoch wake delivery must record missing_count=1: %v", del)
	}
}

// R5-6 (new [6]): A claim transition lacking occurred_at must keep
// duplicate_exclusive_starts unknown regardless of observation time.
func TestRegressionR5UntimedClaimTransitionMakesDuplicateStartsUnknown(t *testing.T) {
	for _, obsTime := range []string{"2026-12-30T10:02:00Z", "2026-12-30T10:11:00Z"} {
		payload := `{
			"contract_version":"1",
			"units":[{
				"unit_id":"u-untimed-clm","project":"example/widget","attempt":"a1",
				"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
				"arm":"B","stratum":{"change_size":"single","queue_state":"empty"},
				"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
				"events":[
					{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c1","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"k1","occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
					{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c2","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"release","claim_mode":"exclusive","claim_id":"k1","observed_at":"` + obsTime + `"},
					{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c3","kind":"claim","basis":"observed","actor":"role_test","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"k2","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}
				]
			}]
		}`
		rep := r5ReplayMap(t, payload)
		m := r5Map(t, r5Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
		if v, known := r5Opt(t, m, "duplicate_exclusive_starts"); known {
			t.Fatalf("untimed claim release (obs=%s) must keep duplicate_exclusive_starts unknown, got %v", obsTime, v)
		}
	}
}

// R5-7 (new [7] P3): Two valid withdrawals naming the same target must both be
// marked matched (unmatched_supersessions == 0).
func TestRegressionR5RepeatedValidWithdrawalNotCountedAsUnmatched(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-rep-sup","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"s1","kind":"superseded","basis":"verified","trusted_evidence_adapter":true,"replaces":"c9","occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"s2","kind":"superseded","basis":"verified","trusted_evidence_adapter":true,"replaces":"c9","occurred_at":"2026-12-30T10:07:00Z","observed_at":"2026-12-30T10:07:00Z"}
			]
		}]
	}`
	rep := r5ReplayMap(t, payload)
	dq := r5Map(t, r5Slice(t, rep, "unit_measurements")[0].(map[string]any), "data_quality")
	if r5Num(t, dq, "superseded_events") != 1 || r5Num(t, dq, "unmatched_supersessions") != 0 {
		t.Fatalf("repeated valid withdrawal must report unmatched_supersessions=0: %v", dq)
	}
}

// R5-8 (new [8] P3): Unopened-epoch cost records must share version resolution
// so versions 1 and 2 of one source count as 1 eligible/missing source, not 2.
func TestRegressionR5UnopenedEpochCostSharesVersionResolution(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-unopen-ver","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"c1","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"r1","source_version":1,"input_tokens":100,"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"c2","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"r1","source_version":2,"input_tokens":200,"occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"}
			]
		}]
	}`
	rep := r5ReplayMap(t, payload)
	in := r5Map(t, r5Map(t, r5Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures"), "input_tokens")
	if r5Num(t, in, "eligible_count") != 1 || r5Num(t, in, "missing_count") != 1 {
		t.Fatalf("versions 1 & 2 of one unopened-epoch cost source must resolve to eligible=1 missing=1, got %v", in)
	}
}
