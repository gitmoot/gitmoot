package boardreplay

import (
	"encoding/json"
	"math"
	"testing"
)

// Round-6 regression suite: every test drives ReplayJSON and inspects the
// serialized JSON report via generic maps so EVERY test compiles unchanged
// against 1f14db34, fails RED on 1f14db34, and passes GREEN on Round 6.

func r6ReplayMap(t *testing.T, payload string) map[string]any {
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

func r6Map(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("key %q = %T (%v), want object", key, m[key], m[key])
	}
	return v
}

func r6Slice(t *testing.T, m map[string]any, key string) []any {
	t.Helper()
	v, ok := m[key].([]any)
	if !ok {
		t.Fatalf("key %q = %T (%v), want array", key, m[key], m[key])
	}
	return v
}

func r6Num(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("key %q = %T (%v), want number", key, m[key], m[key])
	}
	return v
}

func r6Opt(t *testing.T, m map[string]any, key string) (float64, bool) {
	t.Helper()
	raw, exists := m[key]
	if !exists || raw == nil {
		return 0, false
	}
	if f, ok := raw.(float64); ok {
		return f, true
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("key %q = %T (%v), want number or optional object", key, raw, raw)
	}
	k, _ := obj["known"].(bool)
	if !k {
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

// R6-1 (new [1]): A non-reviewer Owner outside Roster must have its non-role-time
// records (costs, relays, wakes, ready handoffs, and blocker resolutions) admitted.
func TestRegressionR6OffRosterOwnerNonRoleTimeRecordsAdmitted(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-owner-all","project":"example/widget","attempt":"a1",
			"owner":"lead","roster":["role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c1","kind":"cost","basis":"observed","actor":"role_build","input_tokens":100,"output_tokens":10,"cache_tokens":5,"occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c2","kind":"cost","basis":"observed","actor":"lead","input_tokens":900,"output_tokens":90,"cache_tokens":45,"occurred_at":"2026-12-30T10:02:00Z","observed_at":"2026-12-30T10:02:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rel1","kind":"handoff_relay","basis":"observed","actor":"role_build","recipient":"role_test","linked_handoff_id":"h1","occurred_at":"2026-12-30T10:03:00Z","observed_at":"2026-12-30T10:03:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rel2","kind":"handoff_relay","basis":"observed","actor":"lead","recipient":"role_build","linked_handoff_id":"h2","occurred_at":"2026-12-30T10:03:10Z","observed_at":"2026-12-30T10:03:10Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rel3","kind":"handoff_relay","basis":"observed","actor":"lead","recipient":"role_test","linked_handoff_id":"h3","occurred_at":"2026-12-30T10:03:20Z","observed_at":"2026-12-30T10:03:20Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"w1","kind":"wake","basis":"observed","actor":"role_build","recipient":"role_test","wake_id":"wk1","wake_cause":"direct_relay","wake_classification":"actionable","delivery_state":"delivered","occurred_at":"2026-12-30T10:04:00Z","observed_at":"2026-12-30T10:04:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"w2","kind":"wake","basis":"observed","actor":"lead","recipient":"role_test","wake_id":"wk2","wake_cause":"direct_relay","wake_classification":"actionable","delivery_state":"delivered","occurred_at":"2026-12-30T10:04:10Z","observed_at":"2026-12-30T10:04:10Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"bo","kind":"blocked","basis":"observed","actor":"role_build","responsible":"role_build","unblocker":"lead","blocker_id":"b1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"br","kind":"blocked","basis":"observed","actor":"lead","blocker_id":"b1","blocker_resolved":true,"occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rd","kind":"ready","basis":"observed","actor":"lead","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"ex","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z","ended_at":"2026-12-30T10:40:00Z"}
			]
		}]
	}`
	rep := r6ReplayMap(t, payload)
	m := r6Map(t, r6Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	in := r6Map(t, m, "input_tokens")
	rel, relKnown := r6Opt(t, m, "coordinator_relays")
	wakes, wakesKnown := r6Opt(t, m, "wakes_total")
	blk, blkKnown := r6Opt(t, m, "blocked_union_seconds")
	wait, waitKnown := r6Opt(t, m, "actionable_wait_seconds")

	if r6Num(t, in, "total") != 1000 || r6Num(t, in, "eligible_count") != 2 {
		t.Fatalf("off-roster owner cost dropped: %v", in)
	}
	if !relKnown || rel != 3 || !wakesKnown || wakes != 2 {
		t.Fatalf("off-roster owner relays/wakes dropped: rel=%v(%v) wakes=%v(%v)", rel, relKnown, wakes, wakesKnown)
	}
	if !blkKnown || math.Abs(blk-600) > 1e-6 {
		t.Fatalf("off-roster owner unblocker resolution dropped: blk=%v(%v)", blk, blkKnown)
	}
	if !waitKnown || math.Abs(wait-1500) > 1e-6 {
		t.Fatalf("off-roster owner ready handoff dropped: wait=%v(%v)", wait, waitKnown)
	}
}

// R6-2 (open #3477-f6): Actionable idle must remain unknown whenever any part
// of an actionable interval (not covered by blocked, execution, or queue) lacks
// availability evidence over it (e.g. availability only in epoch 1 while the
// actionable handoff is in epoch 2).
func TestRegressionR6AvailabilityCoverageMeasuredOverActualActionableInterval(t *testing.T) {
	pEpochGap := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-avail-gap","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"av1","kind":"availability","basis":"observed","actor":"role_test","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"r2","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h2","occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"x2","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h2","occurred_at":"2026-12-30T10:40:00Z","observed_at":"2026-12-30T10:40:00Z","ended_at":"2026-12-30T10:50:00Z"}
			]
		}]
	}`
	rep := r6ReplayMap(t, pEpochGap)
	m := r6Map(t, r6Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	if v, known := r6Opt(t, m, "actionable_idle_seconds"); known {
		t.Fatalf("epoch-1-only availability must not report known idle=%v for epoch-2 actionable interval", v)
	}
}

// R6-3 (open #3477-f38): Even when epoch 2's epoch_replaced lacks occurred_at,
// an epoch 1 acceptance dated AFTER epoch 2's acceptance must not shorten
// release_time_seconds (earliest valid source acceptance across epochs wins).
func TestRegressionR6EarliestValidSourceAcceptanceAcrossEpochsWhenReplacementUntimed(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-acc-untimed-ep","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"acc2","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc1-late","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"live","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"outcome":"verified_live","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z"}
			]
		}]
	}`
	rep := r6ReplayMap(t, payload)
	m := r6Map(t, r6Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	rel, known := r6Opt(t, m, "release_time_seconds")
	if !known || math.Abs(rel-1200) > 1e-6 {
		t.Fatalf("earliest valid source acceptance must yield 1200s (not 900s), got %v (known=%v)", rel, known)
	}
}

// R6-4 (new [4] / #3482): An epoch-1 execution dated after epoch 2 opened must
// be excluded as stale before execEvents so it never terminates epoch 1's handoff wait.
func TestRegressionR6StaleExecutionAfterEpochEndIgnoredForHandoffWait(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-stale-exec","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"av1","kind":"availability","basis":"observed","actor":"role_test","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z","ended_at":"2026-12-30T11:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:02:00Z","observed_at":"2026-12-30T10:02:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x1-stale","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:20:00Z","observed_at":"2026-12-30T10:20:00Z","ended_at":"2026-12-30T10:25:00Z"}
			]
		}]
	}`
	rep := r6ReplayMap(t, payload)
	u := r6Slice(t, rep, "unit_measurements")[0].(map[string]any)
	m := r6Map(t, u, "measures")
	dq := r6Map(t, u, "data_quality")
	if v, known := r6Opt(t, m, "actionable_wait_seconds"); known {
		t.Fatalf("stale post-replacement execution must not end epoch-1 handoff wait, got %v", v)
	}
	idle, idleKnown := r6Opt(t, m, "actionable_idle_seconds")
	if !idleKnown || math.Abs(idle-480) > 1e-6 || r6Num(t, dq, "stale_epoch_events_ignored") != 1 {
		t.Fatalf("expected 480s idle and 1 stale ignored, got idle=%v(%v) dq=%v", idle, idleKnown, dq)
	}
}

// R6-5 (new [5] / #3483): Relays, claims, and executions in an unopened epoch
// must mark their respective measures unknown instead of reporting truncated totals.
func TestRegressionR6UnopenedEpochRelaysClaimsAndWorkMakeMeasuresUnknown(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-unopen-streams","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"B","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rel1","kind":"handoff_relay","basis":"observed","actor":"role_owner","recipient":"role_test","linked_handoff_id":"h1","occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"rel2","kind":"handoff_relay","basis":"observed","actor":"role_owner","recipient":"role_test","linked_handoff_id":"h2","occurred_at":"2026-12-30T10:11:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"occurred_at":"2026-12-30T10:02:00Z","observed_at":"2026-12-30T10:02:00Z","ended_at":"2026-12-30T10:04:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"x2","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"occurred_at":"2026-12-30T10:12:00Z","observed_at":"2026-12-30T10:12:00Z","ended_at":"2026-12-30T10:22:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c1","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"k1","occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"c2","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"k2","occurred_at":"2026-12-30T10:11:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"c3","kind":"claim","basis":"observed","actor":"role_test","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"k3","occurred_at":"2026-12-30T10:12:00Z","observed_at":"2026-12-30T10:12:00Z"}
			]
		}]
	}`
	rep := r6ReplayMap(t, payload)
	m := r6Map(t, r6Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	for _, field := range []string{"coordinator_relays", "execution_union_seconds", "duplicate_exclusive_starts"} {
		if v, known := r6Opt(t, m, field); known {
			t.Fatalf("unopened epoch-2 %s must make measure unknown, got %v", field, v)
		}
	}
}

// R6-6 (new [6] / #3484): A stale epoch-1 scope_accepted dated after epoch 2
// opened must be ignored BEFORE revision pinning so it cannot conflict epoch 1's pin.
func TestRegressionR6StaleOldEpochAcceptanceDoesNotConflictRevisionPin(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-stale-pin","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc1","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"occurred_at":"2026-12-30T10:02:00Z","observed_at":"2026-12-30T10:02:00Z","ended_at":"2026-12-30T10:08:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"cccccccccccccccccccccccccccccccccccccccc","event_id":"acc1-stale","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:15:00Z","observed_at":"2026-12-30T10:15:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"x2","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"occurred_at":"2026-12-30T10:12:00Z","observed_at":"2026-12-30T10:12:00Z","ended_at":"2026-12-30T10:14:00Z"}
			]
		}]
	}`
	rep := r6ReplayMap(t, payload)
	m := r6Map(t, r6Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	ex, known := r6Opt(t, m, "execution_union_seconds")
	if !known || math.Abs(ex-480) > 1e-6 {
		t.Fatalf("stale epoch-1 acceptance must not conflict revision pin and drop epoch-1 execution: ex=%v(%v)", ex, known)
	}
}

// R6-7 (new [7] P3): A claim with an expiry sitting in an epoch whose source
// end is unknown must report claims_expired_unowned as unknown, not definite 0.
func TestRegressionR6ExpiredClaimWithUntimedEpochReplacementIsUnknown(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-exp-unk","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build"],"roster_source":"opt_in_registry_v1",
			"arm":"B","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c1","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"k1","occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z","expires_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","observed_at":"2026-12-30T10:10:00Z"}
			]
		}]
	}`
	rep := r6ReplayMap(t, payload)
	m := r6Map(t, r6Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	if v, known := r6Opt(t, m, "claims_expired_unowned"); known {
		t.Fatalf("claim expiry against untimed epoch replacement must be unknown, got %v", v)
	}
}

// R6-8 (new [8] P3): A late-observed epoch-1 gate that occurred BEFORE epoch 2
// opened and IS used for epoch-1 handoff wait must NOT increment stale_epoch_events_ignored.
func TestRegressionR6UsedLateObservedOldEpochGateNotCountedAsStaleIgnored(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-used-gate","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc1","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","dependency_ids":["c9"],"occurred_at":"2026-12-30T10:02:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:03:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:08:00Z","observed_at":"2026-12-30T10:08:00Z","ended_at":"2026-12-30T10:09:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
			]
		}]
	}`
	rep := r6ReplayMap(t, payload)
	u := r6Slice(t, rep, "unit_measurements")[0].(map[string]any)
	m := r6Map(t, u, "measures")
	dq := r6Map(t, u, "data_quality")
	wait, known := r6Opt(t, m, "actionable_wait_seconds")
	if !known || math.Abs(wait-300) > 1e-6 || r6Num(t, dq, "stale_epoch_events_ignored") != 0 {
		t.Fatalf("used epoch-1 gate must yield wait=300s and stale_epoch_events_ignored=0, got wait=%v(%v) dq=%v", wait, known, dq)
	}
}

// R6-9 (new [10] P3): Single-pass wake dedup and cost resolution across opened
// and unopened epochs must never double-count the same wake ID or cost source.
func TestRegressionR6UnifiedUnopenedPassAvoidsDoubleCountingWakesAndCosts(t *testing.T) {
	payload := `{
		"contract_version":"1",
		"units":[{
			"unit_id":"u-unopen-dup","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"C","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"w1","kind":"wake","basis":"observed","actor":"role_owner","recipient":"role_test","wake_id":"k1","wake_cause":"direct_relay","wake_classification":"actionable","delivery_state":"delivered","delivery_bytes":100,"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"w2","kind":"wake","basis":"observed","actor":"role_owner","recipient":"role_test","wake_id":"k1","wake_cause":"direct_relay","wake_classification":"actionable","delivery_state":"delivered","delivery_bytes":100,"occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"c1","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"r1","source_version":1,"input_tokens":100,"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"c2","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"r1","source_version":2,"input_tokens":200,"occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"}
			]
		}]
	}`
	rep := r6ReplayMap(t, payload)
	m := r6Map(t, r6Slice(t, rep, "unit_measurements")[0].(map[string]any), "measures")
	wakes, wKnown := r6Opt(t, m, "wakes_total")
	del := r6Map(t, m, "delivery_bytes")
	in := r6Map(t, m, "input_tokens")
	if !wKnown || wakes != 1 || r6Num(t, del, "eligible_count") != 1 || r6Num(t, del, "missing_count") != 0 {
		t.Fatalf("duplicate wake k1 across open+unopened epoch must stay 1/1: wakes=%v(%v) del=%v", wakes, wKnown, del)
	}
	if r6Num(t, in, "eligible_count") != 1 || r6Num(t, in, "missing_count") != 1 {
		t.Fatalf("cost r1 v1 (open) + v2 (unopened) must resolve to eligible=1 missing=1, got %v", in)
	}
}
