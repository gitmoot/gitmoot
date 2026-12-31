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

	events := []Event{
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 1, EventID: "e1", Kind: KindScopeAccepted, Basis: BasisObserved, Actor: "role_owner", OccurredAt: tPtr(t0), ObservedAt: tPtr(t0)},
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 2, EventID: "e2", Kind: KindAvailability, Basis: BasisObserved, Actor: "role_build", OccurredAt: tPtr(execStart), EndedAt: tPtr(execEnd), ObservedAt: tPtr(execStart)},
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 3, EventID: "e3", Kind: KindExecution, Basis: BasisObserved, Actor: "role_build", OccurredAt: tPtr(execStart), EndedAt: tPtr(execEnd), ObservedAt: tPtr(execStart)},
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 4, EventID: "e4", Kind: KindBlocked, Basis: BasisObserved, Actor: "role_build", Responsible: "role_build", Unblocker: "role_owner", BlockerID: "blk-1", OccurredAt: tPtr(blockStart), EndedAt: tPtr(blockEnd), ObservedAt: tPtr(blockStart)},
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 5, EventID: "e5", Kind: KindReady, Basis: BasisObserved, Actor: "role_build", Recipient: "role_test", Scope: []string{"api"}, HandoffID: "h-1", DependencyIDs: []string{"gate-ci"}, NextAction: "verify", OccurredAt: tPtr(waitStart), ObservedAt: tPtr(waitStart)},
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 6, EventID: "e6", Kind: KindGateEvidence, Basis: BasisVerified, TrustedEvidenceAdapter: true, GateID: "gate-ci", GateStatus: GatePassed, SourceKind: "check", SourceID: "ci-1", OccurredAt: tPtr(waitEnd), ObservedAt: tPtr(waitEnd)},
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 7, EventID: "e7", Kind: KindAvailability, Basis: BasisObserved, Actor: "role_test", OccurredAt: tPtr(availStart), EndedAt: tPtr(availEnd), ObservedAt: tPtr(availStart)},
		// Actionable wake with duplicate receipt (delivered -> seen): counted once.
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 8, EventID: "e8", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_test", WakeID: "w-act", WakeCause: "verified_dependency", WakeClass: WakeActionable, DeliveryState: "delivered", DeliveryBytes: int64Ptr(deliveryBytes), DeliveryLatencyMs: int64Ptr(deliveryLatMs), ObserverEnabled: boolPtr(observerOn), OccurredAt: tPtr(availStart), ObservedAt: tPtr(availStart)},
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 9, EventID: "e9", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_test", WakeID: "w-act", WakeCause: "verified_dependency", WakeClass: WakeActionable, DeliveryState: "seen", DeliveryBytes: int64Ptr(deliveryBytes), DeliveryLatencyMs: int64Ptr(deliveryLatMs), ObserverEnabled: boolPtr(observerOn), OccurredAt: tPtr(availStart.Add(5 * time.Second)), ObservedAt: tPtr(availStart.Add(5 * time.Second))},
		// Redundant submitted wake (direct_relay).
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 10, EventID: "e10", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_build", WakeID: "w-red", WakeCause: "direct_relay", WakeClass: WakeRedundant, DeliveryState: "delivered", OccurredAt: tPtr(availStart.Add(10 * time.Second)), ObservedAt: tPtr(availStart.Add(10 * time.Second))},
		// Turn attachment: never counted as a submitted wake, still accounts delivery bytes/latency.
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 11, EventID: "e11", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_build", WakeID: "att-1", WakeCause: "turn_attachment", WakeClass: WakeActionable, DeliveryState: "delivered", DeliveryBytes: int64Ptr(deliveryBytes / 2), DeliveryLatencyMs: int64Ptr(deliveryLatMs / 2), ObserverEnabled: boolPtr(observerOn), OccurredAt: tPtr(availStart.Add(12 * time.Second)), ObservedAt: tPtr(availStart.Add(12 * time.Second))},
		// Wake transitioning queued -> uncertain on a later receipt (Finding #10): must resolve as WakeUnknown!
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 12, EventID: "e12", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_test", WakeID: "w-unc", WakeCause: "blocker_cleared", WakeClass: WakeActionable, DeliveryState: "queued", OccurredAt: tPtr(availStart.Add(13 * time.Second)), ObservedAt: tPtr(availStart.Add(13 * time.Second))},
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 13, EventID: "e13", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_test", WakeID: "w-unc", WakeCause: "blocker_cleared", WakeClass: WakeActionable, DeliveryState: "uncertain", OccurredAt: tPtr(availStart.Add(14 * time.Second)), ObservedAt: tPtr(availStart.Add(14 * time.Second))},
		// Suppressed/unsent wake -> excluded from submitted wakes.
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 14, EventID: "e14", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_build", WakeID: "w-sup", WakeCause: "shadow_candidate", WakeClass: WakeUnknown, DeliveryState: "suppressed", OccurredAt: tPtr(availStart.Add(15 * time.Second)), ObservedAt: tPtr(availStart.Add(15 * time.Second))},
		// Verified outcome at +20m.
		{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 15, EventID: "e15", Kind: KindOutcome, Basis: BasisVerified, TrustedEvidenceAdapter: true, Outcome: OutcomeVerifiedLive, SourceKind: "verification", SourceID: "live-1", OccurredAt: tPtr(relEnd), ObservedAt: tPtr(relEnd)},
	}
	if includeCost {
		events = append(events, Event{
			Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 16, EventID: "e16",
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
			Relays: boolPtr(true), Wakes: boolPtr(true), Claims: boolPtr(true),
			Execution: boolPtr(true), Queue: boolPtr(true), Blocked: boolPtr(true),
			Availability: boolPtr(true), RoleTime: boolPtr(true),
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
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("b-off-%d", i), fmt.Sprintf("att-boff-%d", i), ArmB, st, "normal", base, false, 200, 20, true))
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("b-on-%d", i), fmt.Sprintf("att-bon-%d", i), ArmB, st, "normal", base, true, 300, 32, true))
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("c-%d", i), fmt.Sprintf("att-c-%d", i), ArmC, st, "burst", base, true, 500, 48, true))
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
		gotJSON, _ := json.Marshal(summary.Cohorts[i].CohortSummary)
		wantJSON, _ := json.Marshal(report.Cohorts[i])
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("cohort[%d] diverged from baseline Replay:\n got: %s\nwant: %s", i, gotJSON, wantJSON)
		}
	}
	gotCmpJSON, _ := json.Marshal(summary.Comparisons)
	wantCmpJSON, _ := json.Marshal(report.Comparisons)
	if string(gotCmpJSON) != string(wantCmpJSON) {
		t.Fatalf("comparisons diverged from baseline Replay:\n got: %s\nwant: %s", gotCmpJSON, wantCmpJSON)
	}

	// Shadow cohort exists separately as ArmShadow (not unknown); Comparisons compare only B vs A and C vs A.
	foundShadow := false
	for _, c := range summary.Cohorts {
		if c.Arm == ArmShadow && !c.Suppressed && c.UnitCount == 3 {
			foundShadow = true
		}
	}
	if !foundShadow {
		t.Fatalf("expected unsuppressed ArmShadow cohort with 3 units, got %+v", summary.Cohorts)
	}

	// Verify queued->uncertain wake stays WakeUnknown (Finding #10), turn_attachment excluded from wakes.
	c0 := summary.Cohorts[0]
	if c0.Wakes == nil || c0.Wakes.ByClassification[WakeActionable] != 3 ||
		c0.Wakes.ByClassification[WakeRedundant] != 3 ||
		c0.Wakes.ByClassification[WakeUnknown] != 3 {
		t.Fatalf("expected 3 actionable + 3 redundant + 3 queued->uncertain(unknown) wakes, got %+v", c0.Wakes)
	}
	if c0.Wakes.ByCause["turn_attachment"] != 0 || c0.Wakes.Total.Mean == nil || *c0.Wakes.Total.Mean != 3 {
		t.Fatalf("turn_attachment must not count as submitted wake: %+v", c0.Wakes)
	}
	if c0.RoleTime == nil || c0.RoleTime.Executing.TotalSeconds == nil || *c0.RoleTime.Executing.TotalSeconds <= 0 ||
		c0.RoleTime.Blocked.TotalSeconds == nil || *c0.RoleTime.Blocked.TotalSeconds <= 0 ||
		c0.RoleTime.ActionableIdle.TotalSeconds == nil || *c0.RoleTime.ActionableIdle.TotalSeconds <= 0 ||
		c0.RoleTime.Unknown.TotalSeconds == nil || *c0.RoleTime.Unknown.TotalSeconds <= 0 {
		t.Fatalf("expected distinct covered role-time totals, got %+v", c0.RoleTime)
	}

	// Verify within-cell observer overhead in ObserverFeed (Arm B has 3 off + 3 on in same cell -> exact delta +150 bytes, +18 ms;
	// Arm C has 3 on / 0 off -> suppressed/inconclusive; ArmShadow is excluded from observer overhead delta!).
	feed := BuildObserverFeed(report.UnitMeasurements, DefaultMinCohortSize)
	if feed.Suppressed {
		t.Fatalf("expected unsuppressed feed, got %+v", feed)
	}
	byArm := map[Arm]ObserverCell{}
	for _, cell := range feed.Cells {
		byArm[cell.Arm] = cell
	}
	cellB := byArm[ArmB]
	if cellB.ObserverOverhead == nil || cellB.ObserverOverhead.Suppressed || cellB.ObserverOverhead.Inconclusive ||
		cellB.ObserverOverhead.BytesDeltaMean == nil || math.Abs(*cellB.ObserverOverhead.BytesDeltaMean-150) > 1e-6 ||
		cellB.ObserverOverhead.LatencyMsDeltaMean == nil || math.Abs(*cellB.ObserverOverhead.LatencyMsDeltaMean-18) > 1e-6 {
		t.Fatalf("expected exact within-cell observer overhead delta (+150B, +18ms) in Arm B, got %+v", cellB.ObserverOverhead)
	}
	// Arm C (only observer-on) and ArmShadow (shadow mode) must NOT report confounded cross-arm deltas (Finding #9).
	if cellC := byArm[ArmC]; cellC.ObserverOverhead == nil || cellC.ObserverOverhead.BytesDeltaMean != nil || !cellC.ObserverOverhead.Inconclusive {
		t.Fatalf("Arm C without within-cell off samples must be inconclusive/nil delta, got %+v", cellC.ObserverOverhead)
	}
	if cellS := byArm[ArmShadow]; cellS.ObserverOverhead == nil || cellS.ObserverOverhead.BytesDeltaMean != nil || !cellS.ObserverOverhead.Inconclusive {
		t.Fatalf("ArmShadow must never compute live observer overhead delta, got %+v", cellS.ObserverOverhead)
	}
}

// TestObserverFeedNonInvertibleSuppressionAndCoverageNegativePaths covers
// Round 1 findings #5, #6, #7, #8, #9, #13.
func TestObserverFeedNonInvertibleSuppressionAndCoverageNegativePaths(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	stSingle := Stratum{ChangeSize: ChangeSizeSingle, QueueState: QueueEmpty}
	stMulti := Stratum{ChangeSize: ChangeSizeMultiple, QueueState: QueueOccupied}

	// Finding #5a: At n = 3 (minCohortSize), ObserverFeed must publish ONLY Mean (NO Median, NO IQR, NO Q1/Q3)
	// so the 3 individual values (111, 5000, 90210) cannot be inverted!
	vals := []int64{111, 5000, 90210}
	var units3 []UnitInput
	for i, v := range vals {
		u := makeSyntheticMetricsUnit(fmt.Sprintf("inv-%d", i), fmt.Sprintf("att-inv-%d", i), ArmA, stSingle, "normal", base, false, 200, 20, false)
		u.Events = append(u.Events, Event{
			Project: "example/widget", Attempt: u.Attempt, Epoch: 1, Revision: strings.Repeat("a", 40), Sequence: 20, EventID: "c-exact",
			Kind: KindCost, Basis: BasisObserved, Actor: "role_owner", InputTokens: int64Ptr(v),
			OccurredAt: tPtr(base.Add(20 * time.Minute)), ObservedAt: tPtr(base.Add(20 * time.Minute)),
		})
		units3 = append(units3, u)
	}
	rep3, err := Replay(Dataset{ContractVersion: ContractVersion, Units: units3})
	if err != nil {
		t.Fatal(err)
	}
	feed3 := BuildObserverFeed(rep3.UnitMeasurements, DefaultMinCohortSize)
	if feed3.Suppressed || len(feed3.Cells) != 1 {
		t.Fatalf("expected 1 unsuppressed cell of n=3, got %+v", feed3)
	}
	inDist := feed3.Cells[0].Costs.InputTokens
	if inDist.Mean == nil || inDist.Median != nil || inDist.IQR != nil {
		t.Fatalf("at n=3 ObserverDistribution must omit Median and IQR to prevent inversion, got %+v", inDist)
	}
	rawJSON, _ := json.Marshal(feed3)
	for _, forbidden := range []string{`"q1"`, `"q3"`, `"unit_measurements"`, `"excluded_units"`, "att-inv-", "role_owner", "example/widget"} {
		if strings.Contains(string(rawJSON), forbidden) {
			t.Fatalf("ObserverFeed JSON leaked forbidden token %s:\n%s", forbidden, rawJSON)
		}
	}

	// Finding #5b: Within a single 4-unit cell (3 observer-off + 1 observer-on),
	// observer overhead MUST suppress BOTH off and on so subtraction cannot isolate the 1 on unit!
	var units4 []UnitInput
	for i := range 3 {
		units4 = append(units4, makeSyntheticMetricsUnit(fmt.Sprintf("off-%d", i), fmt.Sprintf("att-off-%d", i), ArmB, stSingle, "normal", base, false, 200, 20, true))
	}
	units4 = append(units4, makeSyntheticMetricsUnit("on-single", "att-on-1", ArmB, stSingle, "normal", base, true, 9000, 900, true))
	rep4, err := Replay(Dataset{ContractVersion: ContractVersion, Units: units4})
	if err != nil {
		t.Fatal(err)
	}
	feed4 := BuildObserverFeed(rep4.UnitMeasurements, DefaultMinCohortSize)
	if feed4.Suppressed || len(feed4.Cells) != 1 {
		t.Fatalf("expected 1 cell of 4 units, got %+v", feed4)
	}
	ov4 := feed4.Cells[0].ObserverOverhead
	if ov4 == nil || !ov4.Suppressed || ov4.ObserverOffBytes != nil || ov4.ObserverOnBytes != nil || ov4.BytesDeltaMean != nil {
		t.Fatalf("3-off + 1-on split must suppress BOTH off and on to prevent subtraction, got %+v", ov4)
	}

	// Finding #6: Arm comparisons MUST NOT republish cohorts hidden by complementary suppression.
	// 3 A/single + 3 B/single + 1 A/multiple -> A/single is complementary-suppressed, so B vs A must NOT show baseline_eligible=3!
	var compUnits []UnitInput
	for i := range 3 {
		compUnits = append(compUnits, makeSyntheticMetricsUnit(fmt.Sprintf("ca-%d", i), fmt.Sprintf("ca-%d", i), ArmA, stSingle, "normal", base, false, 200, 20, true))
		compUnits = append(compUnits, makeSyntheticMetricsUnit(fmt.Sprintf("cb-%d", i), fmt.Sprintf("cb-%d", i), ArmB, stSingle, "normal", base, false, 200, 20, true))
	}
	compUnits = append(compUnits, makeSyntheticMetricsUnit("ca-singleton", "ca-singleton", ArmA, stMulti, "normal", base, false, 200, 20, true))
	compRep, err := Replay(Dataset{ContractVersion: ContractVersion, Units: compUnits})
	if err != nil {
		t.Fatal(err)
	}
	compFeed := BuildObserverFeed(compRep.UnitMeasurements, DefaultMinCohortSize)
	if compFeed.Coverage == nil || compFeed.Coverage.PublishedUnits != 3 {
		t.Fatalf("Coverage.PublishedUnits must count ONLY unsuppressed B units (3), not hidden Arm A, got %+v", compFeed.Coverage)
	}
	if !compFeed.Comparisons[0].Inconclusive || compFeed.Comparisons[0].Metrics[0].BaselineEligible != 0 || compFeed.Comparisons[0].Metrics[0].BaselineMean != nil {
		t.Fatalf("B vs A comparison republished complementary-suppressed Arm A cohort: %+v", compFeed.Comparisons[0])
	}
	// Same guarantee in AggregateMetrics:
	compMetrics := AggregateMetrics(compRep.UnitMeasurements, DefaultMinCohortSize)
	if !compMetrics.Comparisons[0].Inconclusive || compMetrics.Comparisons[0].Metrics[0].BaselineEligible != 0 {
		t.Fatalf("AggregateMetrics comparison republished complementary-suppressed Arm A cohort: %+v", compMetrics.Comparisons[0])
	}

	// Finding #7: Partial cost totals (unit has 2 cost events, second missing input_tokens and runner_seconds)
	// MUST NOT be reported as complete observations!
	var partialUnits []UnitInput
	for i := range 3 {
		u := makeSyntheticMetricsUnit(fmt.Sprintf("p-%d", i), fmt.Sprintf("att-p-%d", i), ArmA, stSingle, "normal", base, false, 200, 20, true)
		u.Events = append(u.Events, Event{
			Project: "example/widget", Attempt: u.Attempt, Epoch: 1, Revision: strings.Repeat("a", 40), Sequence: 20, EventID: "c-partial",
			Kind: KindCost, Basis: BasisObserved, Actor: "role_owner",
			// InputTokens and RunnerSeconds deliberately nil (missing on second cost record).
			OutputTokens: int64Ptr(50),
			OccurredAt:   tPtr(base.Add(21 * time.Minute)), ObservedAt: tPtr(base.Add(21 * time.Minute)),
		})
		partialUnits = append(partialUnits, u)
	}
	partRep, err := Replay(Dataset{ContractVersion: ContractVersion, Units: partialUnits})
	if err != nil {
		t.Fatal(err)
	}
	partFeed := BuildObserverFeed(partRep.UnitMeasurements, DefaultMinCohortSize)
	if partFeed.Cells[0].Costs.InputTokens.ObservedCount != 0 || partFeed.Cells[0].Costs.InputTokens.MissingCount != 3 || partFeed.Cells[0].Costs.InputTokens.Mean != nil {
		t.Fatalf("partial input_tokens must be reported as missing (observed=0, missing=3, mean=nil), got %+v", partFeed.Cells[0].Costs.InputTokens)
	}
	if partFeed.Cells[0].Costs.RunnerSeconds.ObservedCount != 0 || partFeed.Cells[0].Costs.RunnerSeconds.MissingCount != 3 || partFeed.Cells[0].Costs.RunnerSeconds.Mean != nil {
		t.Fatalf("partial runner_seconds must be reported as missing, got %+v", partFeed.Cells[0].Costs.RunnerSeconds)
	}
	if partFeed.Cells[0].Costs.OutputTokens.ObservedCount != 3 || partFeed.Cells[0].Costs.OutputTokens.Mean == nil {
		t.Fatalf("complete output_tokens across all 3 units should remain observed, got %+v", partFeed.Cells[0].Costs.OutputTokens)
	}

	// Finding #8: Uncovered role-time (Coverage unset and no execution/blocked/availability events)
	// MUST report observed_count=0, missing_count=3, total_seconds=nil (NEVER 0 seconds!).
	var uncovUnits []UnitInput
	for i := range 3 {
		rev := strings.Repeat("a", 40)
		uncovUnits = append(uncovUnits, UnitInput{
			UnitID: fmt.Sprintf("uc-%d", i), Project: "example/widget", Attempt: fmt.Sprintf("att-uc-%d", i),
			Owner: "role_owner", Roster: []string{"role_owner", "role_build"}, RosterSource: "consent-7",
			Arm: ArmA, Stratum: stSingle, WorkloadMode: "empty",
			Window: TimeWindow{Start: tPtr(base), End: tPtr(base.Add(30 * time.Minute))},
			Events: []Event{
				{Project: "example/widget", Attempt: fmt.Sprintf("att-uc-%d", i), Epoch: 1, Revision: rev, Sequence: 1, EventID: "e1", Kind: KindScopeAccepted, Basis: BasisObserved, Actor: "role_owner", OccurredAt: tPtr(base), ObservedAt: tPtr(base)},
			},
		})
	}
	uncovRep, err := Replay(Dataset{ContractVersion: ContractVersion, Units: uncovUnits})
	if err != nil {
		t.Fatal(err)
	}
	uncovFeed := BuildObserverFeed(uncovRep.UnitMeasurements, DefaultMinCohortSize)
	rt := uncovFeed.Cells[0].RoleTime
	if rt == nil || rt.Executing.ObservedCount != 0 || rt.Executing.MissingCount != 3 || rt.Executing.TotalSeconds != nil ||
		rt.Blocked.ObservedCount != 0 || rt.Blocked.TotalSeconds != nil ||
		rt.ActionableIdle.ObservedCount != 0 || rt.ActionableIdle.TotalSeconds != nil ||
		rt.Unknown.ObservedCount != 0 || rt.Unknown.TotalSeconds != nil {
		t.Fatalf("uncovered role-time must report observed=0, missing=3, total=nil (never 0), got %+v", rt)
	}

	// Per-metric within-cell observer subtraction check: 3 observer-off with
	// bytes+latency, 3 observer-on where all 3 have latency but only 1 has bytes.
	// Bytes overhead MUST be suppressed (both off & on nil so cell total - off
	// cannot invert the 1 on-bytes unit), while latency overhead (3 off vs 3 on,
	// 0 remainder) is emitted safely.
	var partialSplitUnits []UnitInput
	for i := range 3 {
		partialSplitUnits = append(partialSplitUnits, makeSyntheticMetricsUnit(fmt.Sprintf("ps-off-%d", i), fmt.Sprintf("att-ps-off-%d", i), ArmC, stSingle, "normal", base, false, 200, 20, true))
	}
	for i := range 3 {
		u := makeSyntheticMetricsUnit(fmt.Sprintf("ps-on-%d", i), fmt.Sprintf("att-ps-on-%d", i), ArmC, stSingle, "normal", base, true, 260, 35, true)
		if i > 0 {
			// Drop delivery bytes on 2 of the 3 observer-on units so only 1 has complete bytes.
			for j := range u.Events {
				if u.Events[j].Kind == KindWake {
					u.Events[j].DeliveryBytes = nil
				}
			}
		}
		partialSplitUnits = append(partialSplitUnits, u)
	}
	psRep, err := Replay(Dataset{ContractVersion: ContractVersion, Units: partialSplitUnits})
	if err != nil {
		t.Fatal(err)
	}
	psFeed := BuildObserverFeed(psRep.UnitMeasurements, DefaultMinCohortSize)
	psOH := psFeed.Cells[0].ObserverOverhead
	if psOH == nil || psOH.ObserverOffBytes != nil || psOH.ObserverOnBytes != nil || psOH.BytesDeltaMean != nil {
		t.Fatalf("partial observer-on bytes (n=1) must suppress both off/on bytes distributions to block cell subtraction, got %+v", psOH)
	}
	if psOH.LatencyMsDeltaMean == nil || *psOH.LatencyMsDeltaMean <= 0 {
		t.Fatalf("complete 3v3 latency split should still emit latency delta, got %+v", psOH)
	}

	// Finding #9 (direct): Even when ArmShadow has 3 observer-off AND 3 observer-on
	// units in the same cell, observer overhead MUST refuse to emit live overhead deltas.
	var shadowSplit []UnitInput
	for i := range 3 {
		shadowSplit = append(shadowSplit, makeSyntheticMetricsUnit(fmt.Sprintf("sh-off-%d", i), fmt.Sprintf("att-sh-off-%d", i), ArmShadow, stSingle, "burst", base, false, 100, 10, true))
		shadowSplit = append(shadowSplit, makeSyntheticMetricsUnit(fmt.Sprintf("sh-on-%d", i), fmt.Sprintf("att-sh-on-%d", i), ArmShadow, stSingle, "burst", base, true, 700, 67, true))
	}
	shRep, err := Replay(Dataset{ContractVersion: ContractVersion, Units: shadowSplit})
	if err != nil {
		t.Fatal(err)
	}
	shFeed := BuildObserverFeed(shRep.UnitMeasurements, DefaultMinCohortSize)
	if shFeed.Suppressed || len(shFeed.Cells) != 1 {
		t.Fatalf("expected 1 shadow cell of 6 units, got %+v", shFeed)
	}
	shOH := shFeed.Cells[0].ObserverOverhead
	if shOH == nil || !shOH.Inconclusive || shOH.InconclusiveReason != "observer_overhead_live_arms_only" || shOH.BytesDeltaMean != nil || shOH.LatencyMsDeltaMean != nil {
		t.Fatalf("ArmShadow 3v3 cell must remain inconclusive with nil overhead deltas, got %+v", shOH)
	}
}
