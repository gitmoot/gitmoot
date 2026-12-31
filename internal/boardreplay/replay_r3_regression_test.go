package boardreplay

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// Round-3 regression suite: every test drives ReplayJSON and inspects the
// serialized JSON report via generic maps so EVERY test compiles unchanged
// against e44b6cc2, fails RED on e44b6cc2, and passes GREEN on Round 3.

func r3ReplayMap(t *testing.T, payload string) (map[string]any, []byte) {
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

func r3Map(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("key %q = %T (%v), want object", key, m[key], m[key])
	}
	return v
}

func r3Slice(t *testing.T, m map[string]any, key string) []any {
	t.Helper()
	v, ok := m[key].([]any)
	if !ok {
		t.Fatalf("key %q = %T (%v), want array", key, m[key], m[key])
	}
	return v
}

func r3Num(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("key %q = %T (%v), want number", key, m[key], m[key])
	}
	return v
}

func r3Bool(t *testing.T, m map[string]any, key string) bool {
	t.Helper()
	v, ok := m[key].(bool)
	if !ok {
		t.Fatalf("key %q = %T (%v), want bool", key, m[key], m[key])
	}
	return v
}

func r3Str(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	v, ok := m[key].(string)
	if !ok {
		t.Fatalf("key %q = %T (%v), want string", key, m[key], m[key])
	}
	return v
}

// r3OptNum reads either a raw JSON number (prior head schema) or an OptionalInt
// / OptionalDuration object {"value"|"seconds": N|null, "known": bool} (Round 3).
func r3OptNum(t *testing.T, m map[string]any, key string) (val float64, known bool) {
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
	t.Fatalf("key %q marked known=true without numeric value/seconds: %v", key, obj)
	return 0, false
}

func r3FindMetric(t *testing.T, rep map[string]any, arm, metric string) map[string]any {
	t.Helper()
	for _, rc := range r3Slice(t, rep, "comparisons") {
		c := rc.(map[string]any)
		if r3Str(t, c, "treatment_arm") != arm {
			continue
		}
		for _, rm := range r3Slice(t, c, "metrics") {
			mc := rm.(map[string]any)
			if r3Str(t, mc, "metric") == metric {
				return mc
			}
		}
	}
	t.Fatalf("metric (%s, %s) not found", arm, metric)
	return nil
}

// R3-1 (open #3477-f6): Three metadata_expired units with no events must have
// observed_count=0 (missing=3, mean=nil) for wakes_total, duplicate_exclusive_starts,
// and actionable_idle_seconds; an arm B unit whose only event is a cost record
// must NOT count as known 0 relays.
func TestRegressionR3PerMeasureCoverageNoImplicitZero(t *testing.T) {
	expiredPayload := `{
		"contract_version": "1",
		"units": [
			{"unit_id":"e1","project":"example/widget","attempt":"e1","owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1","arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"metadata_expired":true,"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},"events":[]},
			{"unit_id":"e2","project":"example/widget","attempt":"e2","owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1","arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"metadata_expired":true,"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},"events":[]},
			{"unit_id":"e3","project":"example/widget","attempt":"e3","owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1","arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"metadata_expired":true,"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},"events":[]}
		]
	}`
	rep, _ := r3ReplayMap(t, expiredPayload)
	cohort := r3Slice(t, rep, "cohorts")[0].(map[string]any)
	for _, field := range []string{"wakes_total", "duplicate_exclusive_starts", "actionable_idle_seconds"} {
		dist := r3Map(t, cohort, field)
		if r3Num(t, dist, "observed_count") != 0 || r3Num(t, dist, "missing_count") != 3 || dist["mean"] != nil {
			t.Fatalf("expired zero-event cohort %s must have observed=0 missing=3 mean=nil, got %v", field, dist)
		}
	}

	// Unrelated cost event must NOT imply known 0 coordinator_relays.
	costOnlyPayload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"c1","project":"example/widget","attempt":"c1","owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"B","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"c1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"cost1","kind":"cost","basis":"observed","actor":"role_owner","input_tokens":100,"output_tokens":50,"cache_tokens":25,"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}
			]
		}]
	}`
	repCost, _ := r3ReplayMap(t, costOnlyPayload)
	u := r3Slice(t, repCost, "unit_measurements")[0].(map[string]any)
	measures := r3Map(t, u, "measures")
	if _, known := r3OptNum(t, measures, "coordinator_relays"); known {
		t.Fatalf("cost-only unit must not report known coordinator_relays, got %v", measures["coordinator_relays"])
	}
}

// R3-2 (open #3477-f10): An epoch_replaced carrying only observed_at (no occurred_at)
// must never be used as a source-clock end boundary to fabricate blocked_union_seconds.
func TestRegressionR3EpochBoundaryWithoutSourceTimeNeverFabricatesDuration(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-ep-obs","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"b1","kind":"blocked","basis":"observed","actor":"role_test","responsible":"role_test","blocker_id":"blk1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","observed_at":"2026-12-30T10:20:00Z"}
			]
		}]
	}`
	rep, _ := r3ReplayMap(t, payload)
	u := r3Slice(t, rep, "unit_measurements")[0].(map[string]any)
	measures := r3Map(t, u, "measures")
	if v, known := r3OptNum(t, measures, "blocked_union_seconds"); known {
		t.Fatalf("epoch_replaced without occurred_at fabricated known blocked_union_seconds=%v", v)
	}
}

// R3-3 (open #3477-f11): Arm comparisons must suppress strata where either arm
// has fewer than min_cohort_size (3) units and omit baseline/treatment means.
func TestRegressionR3ArmComparisonsSuppressSmallCohorts(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [
			{
				"unit_id":"a1","project":"example/widget","attempt":"a1","owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
				"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
				"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
				"events":[
					{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"ca1","kind":"cost","basis":"observed","actor":"role_owner","input_tokens":1000,"output_tokens":200,"cache_tokens":34,"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}
				]
			},
			{
				"unit_id":"b1","project":"example/widget","attempt":"b1","owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
				"arm":"B","stratum":{"change_size":"single","queue_state":"empty"},
				"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
				"events":[
					{"project":"example/widget","attempt":"b1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"cb1","kind":"cost","basis":"observed","actor":"role_owner","input_tokens":700,"output_tokens":70,"cache_tokens":7,"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}
				]
			}
		]
	}`
	rep, _ := r3ReplayMap(t, payload)
	tok := r3FindMetric(t, rep, "B", "total_tokens")
	if !r3Bool(t, tok, "inconclusive") || tok["baseline_mean"] != nil || tok["treatment_mean"] != nil {
		t.Fatalf("1-unit arm comparison leaked exact means: %v", tok)
	}
}

// R3-4 (open #3477-f12): A second role reusing the current holder's claim_id
// must record a duplicate exclusive conflict and NEVER take over ownership.
func TestRegressionR3ReusedClaimIDCannotTakeOverExclusiveClaim(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-clm-reuse","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"B","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":1,"event_id":"c1","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"k","occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":2,"event_id":"c2","kind":"claim","basis":"observed","actor":"role_test","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"k","occurred_at":"2026-12-30T10:02:00Z","observed_at":"2026-12-30T10:02:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":3,"event_id":"c3","kind":"claim","basis":"observed","actor":"role_test","scope":["api"],"claim_action":"release","claim_mode":"exclusive","claim_id":"k","occurred_at":"2026-12-30T10:03:00Z","observed_at":"2026-12-30T10:03:00Z"}
			]
		}]
	}`
	rep, _ := r3ReplayMap(t, payload)
	u := r3Slice(t, rep, "unit_measurements")[0].(map[string]any)
	measures := r3Map(t, u, "measures")
	dup, known := r3OptNum(t, measures, "duplicate_exclusive_starts")
	released, covered := r3OptNum(t, measures, "claims_released")
	if !known || dup != 1 || !covered || released != 0 {
		t.Fatalf("reused claim_id takeover must record 1 duplicate and reject non-holder release: dup=%v known=%v rel=%v",
			dup, known, measures["claims_released"])
	}
}

// R3-5 (new [16]): Trusted release_outcome free text must be normalized to
// allowlisted enum values (never echoed into unit outcome or outcome_counts).
func TestRegressionR3TrustedOutcomeFreeTextNormalized(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-out-text","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"o1","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"outcome":"alice@example.com deployed PR 42","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"}
			]
		}]
	}`
	rep, raw := r3ReplayMap(t, payload)
	if strings.Contains(string(raw), "alice") || strings.Contains(string(raw), "PR 42") {
		t.Fatalf("report leaked raw trusted outcome text: %s", raw)
	}
	u := r3Slice(t, rep, "unit_measurements")[0].(map[string]any)
	if r3Str(t, u, "outcome") != "unknown" {
		t.Fatalf("unrecognized trusted outcome = %q, want unknown", u["outcome"])
	}
}

// R3-6 (new [17]): Successive verified outcomes from distinct sources (e.g.
// verified_live at min 30 followed by rollback at min 40, or failed followed by
// verified_live) must resolve to the later outcome without contradiction.
func TestRegressionR3SuccessiveVerifiedRollbackAndRecoveryNotContradictory(t *testing.T) {
	rollbackPayload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-rb","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"o1","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"deploy","source_id":"live-1","source_version":1,"outcome":"verified_live","occurred_at":"2026-12-30T10:30:00Z","observed_at":"2026-12-30T10:30:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"o2","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"deploy","source_id":"rb-1","source_version":1,"outcome":"rollback","occurred_at":"2026-12-30T10:40:00Z","observed_at":"2026-12-30T10:40:00Z"}
			]
		}]
	}`
	rep, _ := r3ReplayMap(t, rollbackPayload)
	u := r3Slice(t, rep, "unit_measurements")[0].(map[string]any)
	dq := r3Map(t, u, "data_quality")
	if r3Str(t, u, "outcome") != "rollback" || r3Num(t, dq, "contradictory_evidence") != 0 {
		t.Fatalf("verified rollback after verified_live = outcome:%v dq:%v, want rollback & 0 conflicts", u["outcome"], dq)
	}

	recoveryPayload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-rec","project":"example/widget","attempt":"a2",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"o1","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"deploy","source_id":"fail-1","outcome":"failed","occurred_at":"2026-12-30T10:20:00Z","observed_at":"2026-12-30T10:20:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"o2","kind":"release_outcome","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"deploy","source_id":"live-2","outcome":"verified_live","occurred_at":"2026-12-30T10:35:00Z","observed_at":"2026-12-30T10:35:00Z"}
			]
		}]
	}`
	rep2, _ := r3ReplayMap(t, recoveryPayload)
	u2 := r3Slice(t, rep2, "unit_measurements")[0].(map[string]any)
	dq2 := r3Map(t, u2, "data_quality")
	if r3Str(t, u2, "outcome") != "verified_live" || r3Num(t, dq2, "contradictory_evidence") != 0 {
		t.Fatalf("verified_live after failed = outcome:%v dq:%v, want verified_live & 0 conflicts", u2["outcome"], dq2)
	}
}

// R3-7 (new [18]): Conflicting copies of one cost source_id must NOT be summed
// (must mark missing/contradictory), updated versions of one cost source_id must
// use the highest version only, and UTC-equivalent timezone offsets must deduplicate.
func TestRegressionR3CostVersionResolutionConflictAndTimezoneDedup(t *testing.T) {
	// Case A: conflicting unversioned copies of run-1 (1000 vs 1200) -> missing, NOT 2200.
	conflictPayload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-c1","project":"example/widget","attempt":"a1","owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"e1","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"run-1","input_tokens":1000,"output_tokens":100,"cache_tokens":50,"occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"e2","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"run-1","input_tokens":1200,"output_tokens":100,"cache_tokens":50,"occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:02:00Z"}
			]
		}]
	}`
	repC, _ := r3ReplayMap(t, conflictPayload)
	uC := r3Slice(t, repC, "unit_measurements")[0].(map[string]any)
	inC := r3Map(t, r3Map(t, uC, "measures"), "input_tokens")
	if inC["total"] != nil || r3Num(t, inC, "missing_count") < 1 {
		t.Fatalf("conflicting cost records must stay nil/missing (never summed): %v", inC)
	}

	// Case B: version 1 (1000) and version 2 (1200) of run-1 -> 1200 (not 2200).
	verPayload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-c2","project":"example/widget","attempt":"a2","owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"e1","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"run-1","source_version":1,"input_tokens":1000,"output_tokens":100,"cache_tokens":50,"occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"e2","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"run-1","source_version":2,"input_tokens":1200,"output_tokens":100,"cache_tokens":50,"occurred_at":"2026-12-30T10:02:00Z","observed_at":"2026-12-30T10:02:00Z"}
			]
		}]
	}`
	repV, _ := r3ReplayMap(t, verPayload)
	uV := r3Slice(t, repV, "unit_measurements")[0].(map[string]any)
	inV := r3Map(t, r3Map(t, uV, "measures"), "input_tokens")
	if r3Num(t, inV, "total") != 1200 {
		t.Fatalf("versioned cost update must take v2=1200, got %v", inV)
	}

	// Case C: identical cost record with 10:01Z vs 11:01+01:00 -> deduplicates to 1000 with 0 conflicts.
	tzPayload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-c3","project":"example/widget","attempt":"a3","owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a3","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"e1","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"run-1","source_version":1,"input_tokens":1000,"output_tokens":100,"cache_tokens":50,"occurred_at":"2026-12-30T10:01:00Z","observed_at":"2026-12-30T10:01:00Z"},
				{"project":"example/widget","attempt":"a3","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"e2","kind":"cost","basis":"observed","actor":"role_owner","source_namespace":"run","source_id":"run-1","source_version":1,"input_tokens":1000,"output_tokens":100,"cache_tokens":50,"occurred_at":"2026-12-30T11:01:00+01:00","observed_at":"2026-12-30T11:01:00+01:00"}
			]
		}]
	}`
	repTZ, _ := r3ReplayMap(t, tzPayload)
	uTZ := r3Slice(t, repTZ, "unit_measurements")[0].(map[string]any)
	inTZ := r3Map(t, r3Map(t, uTZ, "measures"), "input_tokens")
	dqTZ := r3Map(t, uTZ, "data_quality")
	if r3Num(t, inTZ, "total") != 1000 || r3Num(t, dqTZ, "contradictory_evidence") != 0 || r3Num(t, dqTZ, "duplicate_events_dropped") != 1 {
		t.Fatalf("UTC-equivalent timezone copy must deduplicate cleanly: in=%v dq=%v", inTZ, dqTZ)
	}
}

// R3-8 (new [19]): Supersession by source_id must withdraw only prior records in
// the same epoch/namespace and NEVER withdraw a newer version or a later epoch.
func TestRegressionR3SupersessionBySourceIDScopedToEpochAndPriorVersions(t *testing.T) {
	// Probe 1: c9 v1 superseded with replaces=c9, then c9 v2 passes -> satisfied=1, superseded_events=1.
	p1 := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-s1","project":"example/widget","attempt":"a1","owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"failed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"s1","kind":"superseded","basis":"verified","trusted_evidence_adapter":true,"replaces":"c9","occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g2","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":2,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:07:00Z","observed_at":"2026-12-30T10:07:00Z"}
			]
		}]
	}`
	rep1, _ := r3ReplayMap(t, p1)
	u1 := r3Slice(t, rep1, "unit_measurements")[0].(map[string]any)
	g1 := r3Map(t, r3Map(t, u1, "measures"), "required_gates")
	dq1 := r3Map(t, u1, "data_quality")
	if r3Num(t, g1, "satisfied") != 1 || r3Num(t, dq1, "superseded_events") != 1 {
		t.Fatalf("later c9 v2 must survive earlier replaces=c9: gates=%v dq=%v", g1, dq1)
	}

	// Probe 2: epoch-1 replaces=c9 must NEVER withdraw epoch-2 c9 pass.
	p2 := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-s2","project":"example/widget","attempt":"a2","owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"s1","kind":"superseded","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","replaces":"c9","occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"g2","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:12:00Z","observed_at":"2026-12-30T10:12:00Z"}
			]
		}]
	}`
	rep2, _ := r3ReplayMap(t, p2)
	u2 := r3Slice(t, rep2, "unit_measurements")[0].(map[string]any)
	g2 := r3Map(t, r3Map(t, u2, "measures"), "required_gates")
	if r3Num(t, g2, "satisfied") != 1 {
		t.Fatalf("epoch-1 replaces=c9 must not withdraw epoch-2 c9 pass: gates=%v", g2)
	}
}

// R3-9 (new [20]): A shared blocker_id opened by two roles must charge blocked
// time to BOTH roles (1800s total, not 900s).
func TestRegressionR3SharedBlockerChargedToAllBlockedRoles(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-shared-blk","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"bo1","kind":"blocked","basis":"observed","actor":"role_build","responsible":"role_build","blocker_id":"b1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"bo2","kind":"blocked","basis":"observed","actor":"role_test","responsible":"role_test","blocker_id":"b1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"br1","kind":"blocked","basis":"observed","actor":"role_build","responsible":"role_build","blocker_id":"b1","blocker_resolved":true,"occurred_at":"2026-12-30T10:20:00Z","observed_at":"2026-12-30T10:20:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"br2","kind":"blocked","basis":"observed","actor":"role_test","responsible":"role_test","blocker_id":"b1","blocker_resolved":true,"occurred_at":"2026-12-30T10:20:00Z","observed_at":"2026-12-30T10:20:00Z"}
			]
		}]
	}`
	rep, _ := r3ReplayMap(t, payload)
	u := r3Slice(t, rep, "unit_measurements")[0].(map[string]any)
	measures := r3Map(t, u, "measures")
	blk, known := r3OptNum(t, measures, "blocked_union_seconds")
	if !known || math.Abs(blk-1800) > 1e-6 {
		t.Fatalf("shared blocker for 2 roles must total 1800s, got %v (known=%v)", blk, known)
	}
}

// R3-10 (new [21]): Handoffs missing ready or gate-pass occurred_at must still
// enter the denominator and make actionable_wait_seconds unknown; a blocker
// resolution without occurred_at must not run to window end (3300s).
func TestRegressionR3MissingSourceTimeHandoffsAndBlockerResolutionAreUnknown(t *testing.T) {
	handoffPayload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-ht","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r1","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["api"],"handoff_id":"h1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"x1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"linked_handoff_id":"h1","occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z","ended_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g2","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"r2","kind":"ready","basis":"observed","actor":"role_build","responsible":"role_test","scope":["docs"],"handoff_id":"h2","dependency_ids":["c9"],"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}
			]
		}]
	}`
	rep, _ := r3ReplayMap(t, handoffPayload)
	u := r3Slice(t, rep, "unit_measurements")[0].(map[string]any)
	measures := r3Map(t, u, "measures")
	wait := r3Map(t, measures, "actionable_wait_seconds")
	denom := r3Map(t, measures, "actionable_wait_handoffs")
	if r3Bool(t, wait, "known") || r3Num(t, denom, "denominator") != 2 || r3Num(t, denom, "count") != 1 {
		t.Fatalf("handoff with missing gate occurred_at must count in denominator (1/2) and make wait unknown: wait=%v denom=%v", wait, denom)
	}

	// Blocker resolution without occurred_at must NOT run to window end (3300s).
	blkPayload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-bt","project":"example/widget","attempt":"a2",
			"owner":"role_owner","roster":["role_owner","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"bo","kind":"blocked","basis":"observed","actor":"role_test","responsible":"role_test","blocker_id":"b1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a2","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"br","kind":"blocked","basis":"observed","actor":"role_test","responsible":"role_test","blocker_id":"b1","blocker_resolved":true,"observed_at":"2026-12-30T10:20:00Z"}
			]
		}]
	}`
	repB, _ := r3ReplayMap(t, blkPayload)
	uB := r3Slice(t, repB, "unit_measurements")[0].(map[string]any)
	mB := r3Map(t, uB, "measures")
	if v, known := r3OptNum(t, mB, "blocked_union_seconds"); known {
		t.Fatalf("blocker resolved without occurred_at must be unknown (not %v)", v)
	}
}

// R3-11 (new [22]): Historical epoch-1 execution, relays, and blocker
// resolutions that occurred before epoch 2 started must be retained even when
// observed after epoch_replaced.
func TestRegressionR3LateObservedHistoricalWorkRelaysAndBlockersRetained(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-hist","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_coord","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"ep2","kind":"epoch_replaced","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:10:00Z","observed_at":"2026-12-30T10:10:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"ex1","kind":"execution","basis":"observed","actor":"role_test","scope":["api"],"occurred_at":"2026-12-30T10:02:00Z","ended_at":"2026-12-30T10:08:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"rel1","kind":"handoff_relay","basis":"observed","actor":"role_coord","recipient":"role_test","linked_handoff_id":"h1","occurred_at":"2026-12-30T10:03:00Z","observed_at":"2026-12-30T10:11:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"bo1","kind":"blocked","basis":"observed","actor":"role_test","responsible":"role_test","blocker_id":"b1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"br1","kind":"blocked","basis":"observed","actor":"role_test","responsible":"role_test","blocker_id":"b1","blocker_resolved":true,"occurred_at":"2026-12-30T10:08:00Z","observed_at":"2026-12-30T10:12:00Z"}
			]
		}]
	}`
	rep, _ := r3ReplayMap(t, payload)
	u := r3Slice(t, rep, "unit_measurements")[0].(map[string]any)
	m := r3Map(t, u, "measures")
	exSec, exKnown := r3OptNum(t, m, "execution_union_seconds")
	relCnt, relKnown := r3OptNum(t, m, "coordinator_relays")
	blkSec, blkKnown := r3OptNum(t, m, "blocked_union_seconds")
	if !exKnown || math.Abs(exSec-360) > 1e-6 {
		t.Fatalf("late-observed epoch-1 execution must be 360s, got %v (known=%v)", exSec, exKnown)
	}
	if !relKnown || relCnt != 1 {
		t.Fatalf("late-observed epoch-1 relay must be 1, got %v (known=%v)", relCnt, relKnown)
	}
	if !blkKnown || math.Abs(blkSec-180) > 1e-6 {
		t.Fatalf("late-observed epoch-1 blocker resolution must yield 180s, got %v (known=%v)", blkSec, blkKnown)
	}
}

// R3-12 (new [23]): Gate versions must be resolved per source identity first,
// then all sources reporting on the gate must agree (source 'unit' v5 pass must
// NOT override source 'lint' v1 fail).
func TestRegressionR3GateVersionsScopedPerSourceIdentity(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-gsrc","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g-unit","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"unit","source_version":5,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g-lint","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"lint","source_version":1,"gate_id":"c9","gate_status":"failed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}
			]
		}]
	}`
	rep, _ := r3ReplayMap(t, payload)
	u := r3Slice(t, rep, "unit_measurements")[0].(map[string]any)
	g := r3Map(t, r3Map(t, u, "measures"), "required_gates")
	dq := r3Map(t, u, "data_quality")
	if r3Num(t, g, "satisfied") != 0 || r3Num(t, g, "unverified") != 1 || r3Num(t, dq, "contradictory_evidence") < 1 {
		t.Fatalf("unrelated source version 5 pass must not hide source lint version 1 fail: gates=%v dq=%v", g, dq)
	}
}

// R3-13 (new [24]): A verified gate pass in an epoch where NO event carries a
// revision must stay unverified and increment revision_mismatches.
func TestRegressionR3GateWithoutPinnedEpochRevisionFailsClosed(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-norev","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"}
			]
		}]
	}`
	rep, _ := r3ReplayMap(t, payload)
	u := r3Slice(t, rep, "unit_measurements")[0].(map[string]any)
	g := r3Map(t, r3Map(t, u, "measures"), "required_gates")
	dq := r3Map(t, u, "data_quality")
	if r3Num(t, g, "satisfied") != 0 || r3Num(t, g, "unverified") != 1 || r3Num(t, dq, "revision_mismatches") < 1 {
		t.Fatalf("gate with no pinned revision must stay unverified with revision_mismatches>=1: gates=%v dq=%v", g, dq)
	}
}

// R3-14 (new [25]): Only UnitInput.Owner or a trusted adapter may open a new
// epoch via epoch_replaced; non-owner epoch_replaced and findings with unopened
// epoch numbers must be ignored as unauthorized and leave latest_epoch=1.
func TestRegressionR3OnlyOwnerOrTrustedAdapterCanOpenNewEpoch(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-ep-auth","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build"],"roster_source":"opt_in_registry_v1",
			"arm":"A","stratum":{"change_size":"single","queue_state":"empty"},
			"required_gates":["c9"],
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"acc","kind":"scope_accepted","basis":"observed","actor":"role_owner","occurred_at":"2026-12-30T10:00:00Z","observed_at":"2026-12-30T10:00:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","event_id":"g1","kind":"gate_evidence","basis":"verified","trusted_evidence_adapter":true,"source_namespace":"ci","source_id":"c9","source_version":1,"gate_id":"c9","gate_status":"passed","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":2,"revision":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"bad-ep2","kind":"epoch_replaced","basis":"observed","actor":"role_build","occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":9,"revision":"cccccccccccccccccccccccccccccccccccccccc","event_id":"bad-find9","kind":"finding","basis":"observed","actor":"role_build","occurred_at":"2026-12-30T10:07:00Z","observed_at":"2026-12-30T10:07:00Z"}
			]
		}]
	}`
	rep, _ := r3ReplayMap(t, payload)
	u := r3Slice(t, rep, "unit_measurements")[0].(map[string]any)
	g := r3Map(t, r3Map(t, u, "measures"), "required_gates")
	dq := r3Map(t, u, "data_quality")
	if r3Num(t, u, "latest_epoch") != 1 || r3Num(t, g, "satisfied") != 1 || r3Num(t, dq, "unauthorized_events_ignored") < 2 {
		t.Fatalf("non-owner epoch_replaced/finding must not advance epoch or invalidate c9: latest=%v gates=%v dq=%v",
			u["latest_epoch"], g, dq)
	}
}

// R3-15 (new [26]): Same-timestamp transitions must sort by Sequence commit
// order BEFORE EventID (open seq=1 id=z before resolve seq=2 id=a; release
// seq=1 id=z before reserve seq=2 id=b).
func TestRegressionR3SameTimestampOrdersBySequenceBeforeEventID(t *testing.T) {
	payload := `{
		"contract_version": "1",
		"units": [{
			"unit_id":"u-seq","project":"example/widget","attempt":"a1",
			"owner":"role_owner","roster":["role_owner","role_build","role_test"],"roster_source":"opt_in_registry_v1",
			"arm":"B","stratum":{"change_size":"single","queue_state":"empty"},
			"window":{"start":"2026-12-30T10:00:00Z","end":"2026-12-30T11:00:00Z"},
			"events":[
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":1,"event_id":"z-open","kind":"blocked","basis":"observed","actor":"role_test","responsible":"role_test","blocker_id":"b1","occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":2,"event_id":"a-res","kind":"blocked","basis":"observed","actor":"role_test","responsible":"role_test","blocker_id":"b1","blocker_resolved":true,"occurred_at":"2026-12-30T10:05:00Z","observed_at":"2026-12-30T10:05:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":3,"event_id":"c-init","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"c1","occurred_at":"2026-12-30T10:06:00Z","observed_at":"2026-12-30T10:06:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":4,"event_id":"z-rel","kind":"claim","basis":"observed","actor":"role_build","scope":["api"],"claim_action":"release","claim_mode":"exclusive","claim_id":"c1","occurred_at":"2026-12-30T10:07:00Z","observed_at":"2026-12-30T10:07:00Z"},
				{"project":"example/widget","attempt":"a1","epoch":1,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sequence":5,"event_id":"b-res","kind":"claim","basis":"observed","actor":"role_test","scope":["api"],"claim_action":"reserve","claim_mode":"exclusive","claim_id":"c2","occurred_at":"2026-12-30T10:07:00Z","observed_at":"2026-12-30T10:07:00Z"}
			]
		}]
	}`
	rep, _ := r3ReplayMap(t, payload)
	u := r3Slice(t, rep, "unit_measurements")[0].(map[string]any)
	m := r3Map(t, u, "measures")
	blk, blkKnown := r3OptNum(t, m, "blocked_union_seconds")
	dup, dupKnown := r3OptNum(t, m, "duplicate_exclusive_starts")
	if !blkKnown || blk != 0 {
		t.Fatalf("same-time open(seq 1) then resolve(seq 2) must yield 0s blocked, got %v (known=%v)", blk, blkKnown)
	}
	if !dupKnown || dup != 0 {
		t.Fatalf("same-time release(seq 4) then reserve(seq 5) must yield 0 duplicate starts, got %v (known=%v)", dup, dupKnown)
	}
}
