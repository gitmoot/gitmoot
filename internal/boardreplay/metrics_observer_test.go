package boardreplay

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func int64Ptr(v int64) *int64     { return &v }
func boolPtr(v bool) *bool        { return &v }
func f64Ptr(v float64) *float64   { return &v }
func tPtr(t time.Time) *time.Time { u := t.UTC(); return &u }

func makeSyntheticMetricsUnit(
	unitID, attempt string,
	arm Arm,
	stratum Stratum,
	workloadMode string,
	base time.Time,
	observerOn bool,
	deliveryBytes, deliveryLatMs int64,
	includeCost bool,
) UnitInput {
	rev := strings.Repeat("a", 40)
	t0 := base
	tEnd := base.Add(30 * time.Minute)
	relEnd := base.Add(20 * time.Minute)
	execStart, execEnd := base.Add(2*time.Minute), base.Add(10*time.Minute)
	blockStart, blockEnd := base.Add(10*time.Minute), base.Add(13*time.Minute)
	waitStart, waitEnd := base.Add(13*time.Minute), base.Add(15*time.Minute)
	availStart, availEnd := base.Add(15*time.Minute), base.Add(18*time.Minute)
	// Deliberate gap from +18m to +20m with NO positive availability evidence ->
	// must stay "unknown", NEVER inferred as productive or actionable_idle.

	events := []Event{
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 1, EventID: "e1", Kind: KindScopeAccepted, Basis: BasisObserved, Actor: "role_owner", OccurredAt: tPtr(t0), ObservedAt: tPtr(t0)},
		// Mixed work: executing overlaps availability -> executing wins (never idle).
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 2, EventID: "e2", Kind: KindAvailability, Basis: BasisObserved, Actor: "role_build", OccurredAt: tPtr(execStart), EndedAt: tPtr(execEnd), ObservedAt: tPtr(execStart)},
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 3, EventID: "e3", Kind: KindExecution, Basis: BasisObserved, Actor: "role_build", OccurredAt: tPtr(execStart), EndedAt: tPtr(execEnd), ObservedAt: tPtr(execStart)},
		// Blocked state.
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 4, EventID: "e4", Kind: KindBlocked, Basis: BasisObserved, Actor: "role_build", Responsible: "role_build", Unblocker: "role_owner", BlockerID: "blk-1", OccurredAt: tPtr(blockStart), EndedAt: tPtr(blockEnd), ObservedAt: tPtr(blockStart)},
		// Waiting on a named condition (unmet gate before verified pass).
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 5, EventID: "e5", Kind: KindReady, Basis: BasisObserved, Actor: "role_build", Recipient: "role_test", Scope: []string{"api"}, HandoffID: "h-1", DependencyIDs: []string{"gate-ci"}, NextAction: "verify", OccurredAt: tPtr(waitStart), ObservedAt: tPtr(waitStart)},
		// Verified prerequisite passes at +15m; role_test is positively available +15m..+18m -> actionable_idle.
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 6, EventID: "e6", Kind: KindGateEvidence, Basis: BasisVerified, TrustedEvidenceAdapter: true, GateID: "gate-ci", GateStatus: GatePassed, SourceKind: "check", SourceID: "ci-1", OccurredAt: tPtr(waitEnd), ObservedAt: tPtr(waitEnd)},
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 7, EventID: "e7", Kind: KindAvailability, Basis: BasisObserved, Actor: "role_test", OccurredAt: tPtr(availStart), EndedAt: tPtr(availEnd), ObservedAt: tPtr(availStart)},
		// Actionable wake with delivery bytes/latency and observer flag.
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 8, EventID: "e8", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_test", WakeID: "w-act", WakeCause: "verified_dependency", WakeClass: WakeActionable, DeliveryState: "delivered", DeliveryBytes: int64Ptr(deliveryBytes), DeliveryLatencyMs: int64Ptr(deliveryLatMs), ObserverEnabled: boolPtr(observerOn), OccurredAt: tPtr(availStart), ObservedAt: tPtr(availStart)},
		// Duplicate receipt of same WakeID w-act -> must NOT double-count!
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 9, EventID: "e9", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_test", WakeID: "w-act", WakeCause: "verified_dependency", WakeClass: WakeActionable, DeliveryState: "seen", DeliveryBytes: int64Ptr(deliveryBytes), DeliveryLatencyMs: int64Ptr(deliveryLatMs), ObserverEnabled: boolPtr(observerOn), OccurredAt: tPtr(availStart.Add(5 * time.Second)), ObservedAt: tPtr(availStart.Add(5 * time.Second))},
		// Redundant submitted wake (direct_relay).
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 10, EventID: "e10", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_build", WakeID: "w-red", WakeCause: "direct_relay", WakeClass: WakeRedundant, DeliveryState: "delivered", OccurredAt: tPtr(availStart.Add(10 * time.Second)), ObservedAt: tPtr(availStart.Add(10 * time.Second))},
		// Turn attachment: rides an existing turn -> MUST NOT count as a submitted wake,
		// yet its bytes & latency MUST still be accounted as delivery cost & observer overhead.
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 11, EventID: "e11", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_build", WakeID: "att-1", WakeCause: "turn_attachment", WakeClass: WakeActionable, DeliveryState: "delivered", DeliveryBytes: int64Ptr(deliveryBytes / 2), DeliveryLatencyMs: int64Ptr(deliveryLatMs / 2), ObserverEnabled: boolPtr(observerOn), OccurredAt: tPtr(availStart.Add(12 * time.Second)), ObservedAt: tPtr(availStart.Add(12 * time.Second))},
		// Uncertain delivery (crash after claim without receipt): stays WakeUnknown, never upgraded to actionable.
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 12, EventID: "e12", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_test", WakeID: "w-unc", WakeCause: "blocker_cleared", WakeClass: WakeActionable, DeliveryState: "uncertain", OccurredAt: tPtr(availStart.Add(14 * time.Second)), ObservedAt: tPtr(availStart.Add(14 * time.Second))},
		// Suppressed/unsent wake -> excluded from submitted wakes.
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 13, EventID: "e13", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_build", WakeID: "w-sup", WakeCause: "shadow_candidate", WakeClass: WakeUnknown, DeliveryState: "suppressed", OccurredAt: tPtr(availStart.Add(15 * time.Second)), ObservedAt: tPtr(availStart.Add(15 * time.Second))},
		// Verified outcome at +20m.
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 14, EventID: "e14", Kind: KindOutcome, Basis: BasisVerified, TrustedEvidenceAdapter: true, Outcome: OutcomeVerifiedLive, SourceKind: "verification", SourceID: "live-1", OccurredAt: tPtr(relEnd), ObservedAt: tPtr(relEnd)},
	}
	if includeCost {
		events = append(events, Event{
			Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 15, EventID: "e15",
			Kind: KindCost, Basis: BasisObserved, Actor: "role_owner",
			InputTokens: int64Ptr(1000), OutputTokens: int64Ptr(250), CacheTokens: int64Ptr(400),
			RunnerSeconds: f64Ptr(42.5), OperatorMinutes: f64Ptr(1.5),
			OccurredAt: tPtr(relEnd), ObservedAt: tPtr(relEnd),
		})
	}
	return UnitInput{
		UnitID:               unitID,
		Project:              "example/widget",
		Attempt:              attempt,
		Owner:                "role_owner",
		Roster:               []string{"role_owner", "role_build", "role_test"},
		RosterSource:         "consent-7",
		Arm:                  arm,
		Stratum:              stratum,
		ClassificationSource: "invented_fixture_v1",
		WorkloadMode:         workloadMode,
		Window:               TimeWindow{Start: tPtr(t0), End: tPtr(tEnd)},
		RequiredGates:        []string{"gate-ci"},
		RequiredHandoffs:     []string{"h-1"},
		Coverage: &SourceCoverage{
			Relays:       boolPtr(true),
			Wakes:        boolPtr(true),
			Claims:       boolPtr(true),
			Execution:    boolPtr(true),
			Queue:        boolPtr(true),
			Blocked:      boolPtr(true),
			Availability: boolPtr(true),
			RoleTime:     boolPtr(true),
		},
		Events: events,
	}
}

func TestAggregateMetricsMatchesBaselineReplayAcrossAllModes(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	st := Stratum{ChangeSize: ChangeSizeSingle, QueueState: QueueEmpty}

	var units []UnitInput
	for i := range 3 {
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("a-%d", i), fmt.Sprintf("att-a-%d", i), ArmA, st, "normal", base, false, 200, 20, true))
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("b-%d", i), fmt.Sprintf("att-b-%d", i), ArmB, st, "normal", base, true, 300, 32, true))
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("c-%d", i), fmt.Sprintf("att-c-%d", i), ArmC, st, "burst", base, true, 500, 48, true))
		// Shadow mode units: must appear in their own cohort, NEVER mixed into live B vs A or C vs A comparisons.
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("s-%d", i), fmt.Sprintf("att-s-%d", i), ArmShadow, st, "burst", base, false, 100, 10, true))
	}

	ds := Dataset{
		ContractVersion:      ContractVersion,
		ClassificationSource: "invented_fixture_v1",
		ObservationWindow:    TimeWindow{Start: tPtr(base), End: tPtr(base.Add(time.Hour))},
		Units:                units,
	}
	report, err := Replay(ds)
	if err != nil {
		t.Fatalf("Replay failed: %v", err)
	}
	summary := AggregateMetrics(report.UnitMeasurements, DefaultMinCohortSize)

	// Exact baseline parity with Replay's Cohorts and Comparisons.
	if len(summary.Cohorts) != len(report.Cohorts) {
		t.Fatalf("cohort count mismatch: aggregate=%d baseline=%d", len(summary.Cohorts), len(report.Cohorts))
	}
	for i := range report.Cohorts {
		got, want := summary.Cohorts[i].CohortSummary, report.Cohorts[i]
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("cohort[%d] diverged from baseline Replay:\n got: %s\nwant: %s", i, gotJSON, wantJSON)
		}
	}
	gotCmpJSON, _ := json.Marshal(summary.Comparisons)
	wantCmpJSON, _ := json.Marshal(report.Comparisons)
	if string(gotCmpJSON) != string(wantCmpJSON) {
		t.Fatalf("comparisons diverged from baseline Replay:\n got: %s\nwant: %s", gotCmpJSON, wantCmpJSON)
	}
	// Shadow cohort must exist separately as ArmShadow (not degraded to unknown),
	// while Comparisons only compare B vs A and C vs A.
	if len(summary.Cohorts) != 4 {
		t.Fatalf("expected 4 cohorts (A, B, C, shadow), got %d", len(summary.Cohorts))
	}
	foundShadow := false
	for _, c := range summary.Cohorts {
		if c.Arm == ArmShadow && !c.Suppressed && c.UnitCount == 3 {
			foundShadow = true
		}
	}
	if !foundShadow {
		t.Fatalf("expected unsuppressed ArmShadow cohort with 3 units, got %+v", summary.Cohorts)
	}
	if len(summary.Comparisons) != 2 || summary.Comparisons[0].TreatmentArm != ArmB || summary.Comparisons[1].TreatmentArm != ArmC {
		t.Fatalf("unexpected arm comparisons (shadow must stay separate): %+v", summary.Comparisons)
	}

	// Verify wake classification, wake cause, duplicate receipt dedup, turn_attachment
	// exclusion from submitted wakes (while its bytes/latency count as cost),
	// uncertain delivery staying WakeUnknown, role-time states, and provenance.
	c0 := summary.Cohorts[0]
	if c0.Wakes == nil || c0.Wakes.ByClassification[WakeActionable] != 3 ||
		c0.Wakes.ByClassification[WakeRedundant] != 3 ||
		c0.Wakes.ByClassification[WakeUnknown] != 3 {
		t.Fatalf("expected 3 actionable + 3 redundant + 3 uncertain(unknown) wakes (deduped, suppressed & turn_attachment excluded), got %+v", c0.Wakes)
	}
	if c0.Wakes.ByCause["verified_dependency"] != 3 || c0.Wakes.ByCause["direct_relay"] != 3 || c0.Wakes.ByCause["blocker_cleared"] != 3 || c0.Wakes.ByCause["turn_attachment"] != 0 {
		t.Fatalf("unexpected wake causes (turn_attachment must not be counted as wake): %+v", c0.Wakes.ByCause)
	}
	if c0.Wakes.Total.Mean == nil || *c0.Wakes.Total.Mean != 3 {
		t.Fatalf("expected mean 3 submitted wakes per unit (excluding turn_attachment & suppressed), got %+v", c0.Wakes.Total)
	}
	if c0.RoleTime == nil || c0.RoleTime.ExecutingSeconds == nil || *c0.RoleTime.ExecutingSeconds <= 0 ||
		c0.RoleTime.BlockedSeconds == nil || *c0.RoleTime.BlockedSeconds <= 0 ||
		c0.RoleTime.ActionableIdleSec == nil || *c0.RoleTime.ActionableIdleSec <= 0 ||
		c0.RoleTime.UnknownSeconds == nil || *c0.RoleTime.UnknownSeconds <= 0 {
		t.Fatalf("expected distinct executing/blocked/actionable_idle/unknown role-time totals, got %+v", c0.RoleTime)
	}
	if c0.ClassificationProvenance["invented_fixture_v1"] != 3 {
		t.Fatalf("expected classification provenance count 3, got %+v", c0.ClassificationProvenance)
	}
	if c0.Costs == nil || c0.Costs.InputTokens.Mean == nil || *c0.Costs.InputTokens.Mean != 1000 ||
		c0.Costs.RunnerSeconds.Mean == nil || *c0.Costs.RunnerSeconds.Mean != 42.5 {
		t.Fatalf("unexpected cohort cost aggregate: %+v", c0.Costs)
	}

	// Verify observer on/off overhead across normal and burst bands.
	byBand := map[string]ActivityOverheadBand{}
	for _, b := range summary.ObserverOverhead {
		byBand[b.ActivityBand] = b
	}
	normal := byBand["normal"]
	if normal.Suppressed || normal.BytesDeltaMean == nil || normal.LatencyMsDeltaMean == nil {
		t.Fatalf("expected unsuppressed normal overhead with deltas, got %+v", normal)
	}
	// Each unit sends 1 actionable (B) + 1 redundant (B/2) = 1.5*B bytes; off=300, on=450 -> delta=+150.
	if math.Abs(*normal.BytesDeltaMean-150) > 1e-6 {
		t.Fatalf("expected normal bytes delta 150, got %v", *normal.BytesDeltaMean)
	}
	if math.Abs(*normal.LatencyMsDeltaMean-18) > 1e-6 {
		t.Fatalf("expected normal latency delta 18, got %v", *normal.LatencyMsDeltaMean)
	}
}

func TestObserverFeedSuppressionDifferencingMissingEvidenceAndPrivacy(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	stSingle := Stratum{ChangeSize: ChangeSizeSingle, QueueState: QueueEmpty}
	stMulti := Stratum{ChangeSize: ChangeSizeMultiple, QueueState: QueueOccupied}

	// 1. Missing evidence stays unknown (nil), never zero, and small overall cohort is completely suppressed.
	uNoCost1 := makeSyntheticMetricsUnit("m-1", "att-m-1", ArmA, stSingle, "empty", base, false, 100, 10, false)
	uNoCost2 := makeSyntheticMetricsUnit("m-2", "att-m-2", ArmA, stSingle, "empty", base, false, 100, 10, false)
	smallRep, err := Replay(Dataset{ContractVersion: ContractVersion, Units: []UnitInput{uNoCost1, uNoCost2}})
	if err != nil {
		t.Fatal(err)
	}
	smallFeed := BuildObserverFeed(smallRep.UnitMeasurements, DefaultMinCohortSize)
	if !smallFeed.Suppressed || smallFeed.SuppressionReason != "small_cohort" || len(smallFeed.Cohorts) != 0 || smallFeed.Coverage != nil {
		t.Fatalf("cohort < 3 must be completely suppressed with no counts/cohorts, got %+v", smallFeed)
	}

	// 2. Complementary suppression: 3 units in (A, single|empty) + 1 unit in (A, multiple|occupied)
	// must suppress BOTH strata so subtraction against EligibleUnits cannot recover the 1 unit.
	uNoCost3 := makeSyntheticMetricsUnit("m-3", "att-m-3", ArmA, stSingle, "empty", base, false, 100, 10, false)
	uSingleton := makeSyntheticMetricsUnit("m-4", "att-m-4", ArmA, stMulti, "burst", base, true, 900, 99, true)
	compRep, err := Replay(Dataset{ContractVersion: ContractVersion, Units: []UnitInput{uNoCost1, uNoCost2, uNoCost3, uSingleton}})
	if err != nil {
		t.Fatal(err)
	}
	compFeed := BuildObserverFeed(compRep.UnitMeasurements, DefaultMinCohortSize)
	if compFeed.Suppressed {
		t.Fatalf("overall feed of 4 units should emit with cell-level suppression, got %+v", compFeed)
	}
	for _, c := range compFeed.Cohorts {
		if !c.Suppressed || c.UnitCount != 0 || c.Costs != nil || c.RoleTime != nil {
			t.Fatalf("complementary suppression must hide sibling cohort to prevent subtraction: %+v", c)
		}
	}
	for _, b := range compFeed.ObserverOverhead {
		if !b.Suppressed || b.UnitCount != 0 || b.BytesDeltaMean != nil {
			t.Fatalf("complementary suppression must hide sibling overhead band: %+v", b)
		}
	}

	// 3. Structural privacy audit: serialized ObserverFeed must NEVER contain raw IDs, role names, or per-unit rows.
	uGood1 := makeSyntheticMetricsUnit("secret-unit-id-1", "secret-attempt-99", ArmA, stSingle, "normal", base, false, 200, 20, false)
	uGood2 := makeSyntheticMetricsUnit("secret-unit-id-2", "secret-attempt-98", ArmA, stSingle, "normal", base, false, 200, 20, false)
	uGood3 := makeSyntheticMetricsUnit("secret-unit-id-3", "secret-attempt-97", ArmA, stSingle, "normal", base, false, 200, 20, false)
	rep3, err := Replay(Dataset{ContractVersion: ContractVersion, Units: []UnitInput{uGood1, uGood2, uGood3}})
	if err != nil {
		t.Fatal(err)
	}
	feed3 := BuildObserverFeed(rep3.UnitMeasurements, DefaultMinCohortSize)
	if feed3.Suppressed || len(feed3.Cohorts) != 1 || feed3.Cohorts[0].Costs.InputTokens.Mean != nil || feed3.Cohorts[0].Costs.InputTokens.MissingCount != 3 {
		t.Fatalf("missing cost must remain nil with MissingCount=3, got %+v", feed3.Cohorts)
	}
	rawJSON, err := json.Marshal(feed3)
	if err != nil {
		t.Fatal(err)
	}
	text := string(rawJSON)
	for _, forbidden := range []string{
		"secret-unit-id", "secret-attempt", "role_owner", "role_build", "role_test",
		"unit_measurements", "excluded_units", "blk-1", "w-act", "example/widget",
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("ObserverFeed JSON leaked forbidden token %q:\n%s", forbidden, text)
		}
	}

	// 4. Clone immunity: mutating a cloned ObserverFeed must not mutate the original.
	cloned := feed3.Clone()
	cloned.Cohorts[0].UnitCount = 999
	cloned.Coverage.EligibleUnits = 999
	if feed3.Cohorts[0].UnitCount != 3 || feed3.Coverage.EligibleUnits != 3 {
		t.Fatalf("ObserverFeed.Clone did not isolate caller mutations")
	}

	// 5. Cross-snapshot differencing protection.
	prior := [][]string{{"d1", "d2", "d3"}}
	if ok, reason := CheckSnapshotDifferencing([]string{"d1", "d2", "d3"}, prior, 3); !ok || reason != "" {
		t.Fatalf("exact replay must be allowed, got ok=%v reason=%q", ok, reason)
	}
	if ok, reason := CheckSnapshotDifferencing([]string{"d1", "d2", "d3", "d4"}, prior, 3); ok || reason != "differencing_risk" {
		t.Fatalf("+1 unit delta must be blocked for differencing, got ok=%v reason=%q", ok, reason)
	}
	if ok, reason := CheckSnapshotDifferencing([]string{"d1", "d2", "d3", "d4", "d5"}, prior, 3); ok || reason != "differencing_risk" {
		t.Fatalf("+2 unit delta must be blocked for differencing, got ok=%v reason=%q", ok, reason)
	}
	if ok, reason := CheckSnapshotDifferencing([]string{"d1", "d2", "d3", "d4", "d5", "d6"}, prior, 3); !ok || reason != "" {
		t.Fatalf("+3 unit delta must be allowed, got ok=%v reason=%q", ok, reason)
	}
	// Removal of 1 unit from a 4-unit prior snapshot must also be blocked.
	if ok, reason := CheckSnapshotDifferencing([]string{"d1", "d2", "d3"}, [][]string{{"d1", "d2", "d3", "d4"}}, 3); ok || reason != "differencing_risk" {
		t.Fatalf("-1 unit removal must be blocked for differencing, got ok=%v reason=%q", ok, reason)
	}
}
