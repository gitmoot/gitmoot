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
	workload string,
	base time.Time,
	observerOn bool,
	delBytes, delLatMs int64,
	includeCost bool,
) UnitInput {
	rev := strings.Repeat("a", 40)

	events := []Event{
		{
			Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev,
			Sequence: 1, EventID: "e1", Kind: KindScopeAccepted, Basis: BasisObserved,
			Actor: "role_owner", OccurredAt: tPtr(base), ObservedAt: tPtr(base),
		},
		{
			Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev,
			Sequence: 2, EventID: "e2", Kind: KindAvailability, Basis: BasisObserved,
			Actor: "role_build", OccurredAt: tPtr(base.Add(time.Minute)), EndedAt: tPtr(base.Add(10 * time.Minute)), ObservedAt: tPtr(base.Add(time.Minute)),
		},
		{
			Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev,
			Sequence: 3, EventID: "e3", Kind: KindExecution, Basis: BasisObserved,
			Actor: "role_build", OccurredAt: tPtr(base.Add(2 * time.Minute)), EndedAt: tPtr(base.Add(10 * time.Minute)), ObservedAt: tPtr(base.Add(2 * time.Minute)),
		},
		// Submitted actionable wake (delivered).
		{
			Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev,
			Sequence: 5, EventID: "e5", Kind: KindWake, Basis: BasisObserved,
			Actor: "role_owner", WakeID: "w-1", WakeCause: "verified_dependency",
			WakeClass: WakeActionable, DeliveryState: "delivered",
			DeliveryBytes: int64Ptr(delBytes), DeliveryLatencyMs: int64Ptr(delLatMs), ObserverEnabled: boolPtr(observerOn),
			OccurredAt: tPtr(base.Add(3 * time.Minute)), ObservedAt: tPtr(base.Add(3 * time.Minute)),
		},
		// Turn attachment: never counted as a submitted wake, still accounts delivery cost.
		{
			Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev,
			Sequence: 6, EventID: "e6", Kind: KindWake, Basis: BasisObserved,
			Actor: "role_owner", WakeID: "w-attach", WakeCause: "turn_attachment",
			WakeClass: WakeActionable, DeliveryState: "delivered",
			DeliveryBytes: int64Ptr(50), DeliveryLatencyMs: int64Ptr(5), ObserverEnabled: boolPtr(observerOn),
			OccurredAt: tPtr(base.Add(4 * time.Minute)), ObservedAt: tPtr(base.Add(4 * time.Minute)),
		},
		// Wake transitioning queued -> uncertain MUST resolve as WakeUnknown!
		{
			Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev,
			Sequence: 7, EventID: "e7", Kind: KindWake, Basis: BasisObserved,
			Actor: "role_owner", WakeID: "w-uncertain", WakeCause: "blocker_cleared",
			WakeClass: WakeActionable, DeliveryState: "queued",
			OccurredAt: tPtr(base.Add(5 * time.Minute)), ObservedAt: tPtr(base.Add(5 * time.Minute)),
		},
		{
			Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev,
			Sequence: 8, EventID: "e8", Kind: KindWake, Basis: BasisObserved,
			Actor: "role_owner", WakeID: "w-uncertain", WakeCause: "blocker_cleared",
			WakeClass: WakeActionable, DeliveryState: "uncertain",
			OccurredAt: tPtr(base.Add(6 * time.Minute)), ObservedAt: tPtr(base.Add(6 * time.Minute)),
		},
		{
			Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev,
			Sequence: 9, EventID: "e9", Kind: KindOutcome, Basis: BasisVerified,
			TrustedEvidenceAdapter: true, SourceKind: "verification", SourceID: "live-1",
			Actor: "verifier", Outcome: OutcomeVerifiedLive,
			OccurredAt: tPtr(base.Add(20 * time.Minute)), ObservedAt: tPtr(base.Add(20 * time.Minute)),
		},
	}
	if includeCost {
		events = append(events, Event{
			Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev,
			Sequence: 10, EventID: "e10", Kind: KindCost, Basis: BasisObserved,
			Actor: "role_owner", InputTokens: int64Ptr(1000), OutputTokens: int64Ptr(250), CacheTokens: int64Ptr(150),
			RunnerSeconds: f64Ptr(42.5), OperatorMinutes: f64Ptr(1.5),
			OccurredAt: tPtr(base.Add(19 * time.Minute)), ObservedAt: tPtr(base.Add(19 * time.Minute)),
		})
	}
	return UnitInput{
		UnitID:               unitID,
		Project:              "example/widget",
		Attempt:              attempt,
		Owner:                "role_owner",
		Roster:               []string{"role_owner", "role_build"},
		RosterSource:         "consent-7",
		Arm:                  arm,
		Stratum:              stratum,
		ClassificationSource: "sanctioned_metadata_v1",
		WorkloadMode:         workload,
		Window:               TimeWindow{Start: tPtr(base), End: tPtr(base.Add(30 * time.Minute))},
		Coverage: &SourceCoverage{
			Execution:    boolPtr(true),
			Queue:        boolPtr(true),
			Blocked:      boolPtr(true),
			Availability: boolPtr(true),
			Relays:       boolPtr(true),
			Wakes:        boolPtr(true),
			Claims:       boolPtr(true),
			RoleTime:     boolPtr(true),
		},
		Events: events,
	}
}

func TestBuildObserverBatchParityWakeReceiptsAndWithinCellOverhead(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	st := Stratum{ChangeSize: ChangeSizeSingle, QueueState: QueueEmpty}

	var units []UnitInput
	// Arm A (3 observer-off), Arm B (3 observer-off + 3 observer-on in SAME cell),
	// Arm C (3 observer-on), Arm Shadow (3 observer-off).
	for i := range 3 {
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("a-%d", i), fmt.Sprintf("att-a-%d", i), ArmA, st, "normal", base, false, 100, 10, true))
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("b-off-%d", i), fmt.Sprintf("att-boff-%d", i), ArmB, st, "normal", base, false, 200, 20, true))
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("b-on-%d", i), fmt.Sprintf("att-bon-%d", i), ArmB, st, "normal", base, true, 350, 38, true))
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("c-%d", i), fmt.Sprintf("att-c-%d", i), ArmC, st, "normal", base, true, 400, 45, true))
		units = append(units, makeSyntheticMetricsUnit(fmt.Sprintf("s-%d", i), fmt.Sprintf("att-s-%d", i), ArmShadow, st, "normal", base, false, 120, 12, true))
	}

	report, err := Replay(Dataset{
		ContractVersion:      ContractVersion,
		ClassificationSource: "sanctioned_metadata_v1",
		Units:                units,
	})
	if err != nil {
		t.Fatalf("Replay failed: %v", err)
	}

	// Verify queued->uncertain resolved as WakeUnknown and turn_attachment was not counted as a submitted wake.
	for _, m := range report.UnitMeasurements {
		if m.Measures.WakesTotal.Value == nil || *m.Measures.WakesTotal.Value != 2 {
			t.Fatalf("unit %s wakes_total=%+v, want 2 (1 delivered + 1 uncertain; turn_attachment excluded)", m.UnitKey, m.Measures.WakesTotal)
		}
		if m.Measures.WakesByClass[WakeActionable] != 1 || m.Measures.WakesByClass[WakeUnknown] != 1 {
			t.Fatalf("unit %s wakes_by_class=%+v, want actionable=1 unknown=1", m.UnitKey, m.Measures.WakesByClass)
		}
	}

	batch := BuildObserverBatch(report.UnitMeasurements, DefaultMinCohortSize)
	if batch.Feed.Suppressed || len(batch.PublishedIndices) != len(report.UnitMeasurements) {
		t.Fatalf("expected all %d units published across 4 cells, got suppressed=%t published=%d",
			len(report.UnitMeasurements), batch.Feed.Suppressed, len(batch.PublishedIndices))
	}
	if len(batch.Feed.Cells) != 4 {
		t.Fatalf("expected 4 cells (A, B, C, shadow), got %d", len(batch.Feed.Cells))
	}

	byArm := map[Arm]ObserverCell{}
	for _, cell := range batch.Feed.Cells {
		byArm[cell.Arm] = cell
	}
	// Verify Arm B has 6 units (>= 2*minCohortSize=6): Median and IQR emit cleanly,
	// while offline Replay preserves observer on/off delivery totals on UnitMeasurement
	// and exported ObserverFeed omits observer_overhead completely (R3 #1).
	cellB := byArm[ArmB]
	if cellB.ReleaseTimeSec.Median == nil || cellB.ReleaseTimeSec.IQR == nil {
		t.Fatalf("at n=6 (>=2*min), Median and IQR should emit, got %+v", cellB.ReleaseTimeSec)
	}
	offSeen, onSeen := 0, 0
	for _, m := range report.UnitMeasurements {
		if m.Arm != ArmB {
			continue
		}
		if m.Measures.DeliveryBytesObserverOff.ObservedCount > 0 {
			offSeen++
		}
		if m.Measures.DeliveryBytesObserverOn.ObservedCount > 0 {
			onSeen++
		}
	}
	if offSeen != 3 || onSeen != 3 {
		t.Fatalf("offline Replay must preserve observer on/off delivery splits on UnitMeasurement, got off=%d on=%d", offSeen, onSeen)
	}

	// Finding #6 (R2): Wake receipt field-by-field merge + suppressed-first receipt.
	rev := strings.Repeat("a", 40)
	receiptUnit := UnitInput{
		UnitID: "wr-1", Project: "example/widget", Attempt: "att-wr-1",
		Owner: "role_owner", Roster: []string{"role_owner", "role_build"}, RosterSource: "consent-7",
		Arm: ArmB, Stratum: st, WorkloadMode: "normal",
		Window:   TimeWindow{Start: tPtr(base), End: tPtr(base.Add(30 * time.Minute))},
		Coverage: &SourceCoverage{Wakes: boolPtr(true)},
		Events: []Event{
			{Project: "example/widget", Attempt: "att-wr-1", Epoch: 1, Revision: rev, Sequence: 1, EventID: "e1", Kind: KindScopeAccepted, Basis: BasisObserved, Actor: "role_owner", OccurredAt: tPtr(base), ObservedAt: tPtr(base)},
			// (a) queued with ONLY observer_enabled, then delivered with bytes=500, lat=40.
			{Project: "example/widget", Attempt: "att-wr-1", Epoch: 1, Revision: rev, Sequence: 2, EventID: "e2", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", WakeID: "w-merge-1", WakeCause: "direct_relay", WakeClass: WakeActionable, DeliveryState: "queued", ObserverEnabled: boolPtr(true), OccurredAt: tPtr(base.Add(time.Minute)), ObservedAt: tPtr(base.Add(time.Minute))},
			{Project: "example/widget", Attempt: "att-wr-1", Epoch: 1, Revision: rev, Sequence: 3, EventID: "e3", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", WakeID: "w-merge-1", WakeCause: "direct_relay", WakeClass: WakeActionable, DeliveryState: "delivered", DeliveryBytes: int64Ptr(500), DeliveryLatencyMs: int64Ptr(40), OccurredAt: tPtr(base.Add(2 * time.Minute)), ObservedAt: tPtr(base.Add(2 * time.Minute))},
			// (b) queued with ONLY bytes=300, then delivered with bytes=300 and lat=25.
			{Project: "example/widget", Attempt: "att-wr-1", Epoch: 1, Revision: rev, Sequence: 4, EventID: "e4", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", WakeID: "w-merge-2", WakeCause: "blocker_cleared", WakeClass: WakeActionable, DeliveryState: "queued", DeliveryBytes: int64Ptr(300), ObserverEnabled: boolPtr(true), OccurredAt: tPtr(base.Add(3 * time.Minute)), ObservedAt: tPtr(base.Add(3 * time.Minute))},
			{Project: "example/widget", Attempt: "att-wr-1", Epoch: 1, Revision: rev, Sequence: 5, EventID: "e5", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", WakeID: "w-merge-2", WakeCause: "blocker_cleared", WakeClass: WakeActionable, DeliveryState: "delivered", DeliveryBytes: int64Ptr(300), DeliveryLatencyMs: int64Ptr(25), OccurredAt: tPtr(base.Add(4 * time.Minute)), ObservedAt: tPtr(base.Add(4 * time.Minute))},
			// (c) suppressed(shadow_candidate, unknown) BEFORE delivered(verified_dependency, actionable).
			{Project: "example/widget", Attempt: "att-wr-1", Epoch: 1, Revision: rev, Sequence: 6, EventID: "e6", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", WakeID: "w-sup-first", WakeCause: "shadow_candidate", WakeClass: WakeUnknown, DeliveryState: "suppressed", OccurredAt: tPtr(base.Add(5 * time.Minute)), ObservedAt: tPtr(base.Add(5 * time.Minute))},
			{Project: "example/widget", Attempt: "att-wr-1", Epoch: 1, Revision: rev, Sequence: 7, EventID: "e7", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", WakeID: "w-sup-first", WakeCause: "verified_dependency", WakeClass: WakeActionable, DeliveryState: "delivered", DeliveryBytes: int64Ptr(200), DeliveryLatencyMs: int64Ptr(15), ObserverEnabled: boolPtr(true), OccurredAt: tPtr(base.Add(6 * time.Minute)), ObservedAt: tPtr(base.Add(6 * time.Minute))},
		},
	}
	wrRep, err := Replay(Dataset{ContractVersion: ContractVersion, Units: []UnitInput{receiptUnit}})
	if err != nil {
		t.Fatal(err)
	}
	wm := wrRep.UnitMeasurements[0].Measures
	if wm.WakesTotal.Value == nil || *wm.WakesTotal.Value != 3 || wm.WakesByClass[WakeActionable] != 3 || wm.WakesByCause["verified_dependency"] != 1 || wm.WakesByCause["shadow_candidate"] != 0 {
		t.Fatalf("suppressed-first wake must take cause/class from first submitted receipt, got total=%+v class=%+v cause=%+v", wm.WakesTotal, wm.WakesByClass, wm.WakesByCause)
	}
	if wm.DeliveryBytes.Total == nil || *wm.DeliveryBytes.Total != 1000 || wm.DeliveryBytes.MissingCount != 0 {
		t.Fatalf("merged wake delivery_bytes = %+v, want total=1000 missing=0", wm.DeliveryBytes)
	}
	if wm.DeliveryLatencyMs.Total == nil || math.Abs(*wm.DeliveryLatencyMs.Total-80) > 1e-6 || wm.DeliveryLatencyMs.MissingCount != 0 {
		t.Fatalf("merged wake delivery_latency_ms = %+v, want total=80 missing=0", wm.DeliveryLatencyMs)
	}
	if wm.DeliveryBytesObserverOn.Total == nil || *wm.DeliveryBytesObserverOn.Total != 1000 || wm.DeliveryBytesObserverOn.MissingCount != 0 {
		t.Fatalf("merged wake observer_on bytes = %+v, want total=1000 missing=0", wm.DeliveryBytesObserverOn)
	}
}

// TestObserverFeedNonInvertibleSuppressionAndCoverageNegativePaths covers
// R1 findings #5, #7, #8, #9 and R2 findings #1, #2, #9.
func TestObserverFeedNonInvertibleSuppressionAndCoverageNegativePaths(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	stSingle := Stratum{ChangeSize: ChangeSizeSingle, QueueState: QueueEmpty}

	// Finding #5a (R1) + Finding #1 (R2) + Finding #2 (R2):
	// - At n = 3 (minCohortSize), ObserverDistribution omits Median & IQR (no Q1/Q3).
	// - ObserverCell omits redundant total_tokens so 4 units with 1 missing cache token
	//   cannot be subtracted via sum(in)+sum(out)+sum(cache)-sum(total).
	// - ObserverFeed omits cross-band comparisons entirely so pooling across activity bands
	//   cannot expose a cell-suppressed metric.
	vals := []int64{111, 5000, 90210}
	var units3 []UnitInput
	for i, v := range vals {
		u := makeSyntheticMetricsUnit(fmt.Sprintf("inv-%d", i), fmt.Sprintf("att-inv-%d", i), ArmA, stSingle, "normal", base, false, 200, 20, false)
		u.Events = append(u.Events, Event{
			Project: "example/widget", Attempt: u.Attempt, Epoch: 1, Revision: strings.Repeat("a", 40), Sequence: 20, EventID: "c-exact",
			Kind: KindCost, Basis: BasisObserved, Actor: "role_owner", InputTokens: int64Ptr(v), OutputTokens: int64Ptr(10), CacheTokens: int64Ptr(5),
			OccurredAt: tPtr(base.Add(20 * time.Minute)), ObservedAt: tPtr(base.Add(20 * time.Minute)),
		})
		units3 = append(units3, u)
	}
	// Add a 4th unit in the same cell missing CacheTokens (R2 Finding #1 probe) AND
	// 3 A/burst units where only 1 has complete tokens + 3 B/normal units (R2 Finding #2 probe).
	u4 := makeSyntheticMetricsUnit("inv-3", "att-inv-3", ArmA, stSingle, "normal", base, false, 200, 20, false)
	u4.Events = append(u4.Events, Event{
		Project: "example/widget", Attempt: u4.Attempt, Epoch: 1, Revision: strings.Repeat("a", 40), Sequence: 20, EventID: "c-nocache",
		Kind: KindCost, Basis: BasisObserved, Actor: "role_owner", InputTokens: int64Ptr(77000), OutputTokens: int64Ptr(832),
		OccurredAt: tPtr(base.Add(20 * time.Minute)), ObservedAt: tPtr(base.Add(20 * time.Minute)),
	})
	units3 = append(units3, u4)
	for i := range 3 {
		units3 = append(units3, makeSyntheticMetricsUnit(fmt.Sprintf("bn-%d", i), fmt.Sprintf("att-bn-%d", i), ArmB, stSingle, "normal", base, false, 200, 20, true))
		ub := makeSyntheticMetricsUnit(fmt.Sprintf("ab-%d", i), fmt.Sprintf("att-ab-%d", i), ArmA, stSingle, "burst", base, false, 200, 20, false)
		if i == 0 {
			ub.Events = append(ub.Events, Event{
				Project: "example/widget", Attempt: ub.Attempt, Epoch: 1, Revision: strings.Repeat("a", 40), Sequence: 20, EventID: "c-secret-burst",
				Kind: KindCost, Basis: BasisObserved, Actor: "role_owner", InputTokens: int64Ptr(88888), OutputTokens: int64Ptr(10), CacheTokens: int64Ptr(5),
				OccurredAt: tPtr(base.Add(20 * time.Minute)), ObservedAt: tPtr(base.Add(20 * time.Minute)),
			})
		}
		units3 = append(units3, ub)
	}
	repMix, err := Replay(Dataset{ContractVersion: ContractVersion, Units: units3})
	if err != nil {
		t.Fatal(err)
	}
	batchMix := BuildObserverBatch(repMix.UnitMeasurements, DefaultMinCohortSize)
	if batchMix.Feed.Suppressed || len(batchMix.Feed.Cells) != 3 {
		t.Fatalf("expected 3 published cells (A/normal, A/burst, B/normal), got %+v", batchMix.Feed)
	}
	for _, c := range batchMix.Feed.Cells {
		if c.Arm == ArmA && c.ActivityBand == "burst" {
			if c.Costs.InputTokens.ObservedCount != 1 || c.Costs.InputTokens.Mean != nil {
				t.Fatalf("A/burst single observed token unit must keep mean=nil, got %+v", c.Costs.InputTokens)
			}
		}
		if c.Arm == ArmA && c.ActivityBand == "normal" {
			if c.Costs.InputTokens.Mean == nil || c.Costs.InputTokens.Median != nil || c.Costs.InputTokens.IQR != nil {
				t.Fatalf("at n=4 (< 2*min=6) ObserverDistribution must omit Median and IQR, got %+v", c.Costs.InputTokens)
			}
		}
	}
	rawJSON, _ := json.Marshal(batchMix.Feed)
	for _, forbidden := range []string{
		`"q1"`, `"q3"`, `"total_tokens"`, `"comparisons"`, `"suppressed_cells"`,
		`"unit_measurements"`, `"excluded_units"`, "att-inv-", "role_owner", "example/widget", "88888",
	} {
		if strings.Contains(string(rawJSON), forbidden) {
			t.Fatalf("ObserverFeed JSON leaked forbidden field/value %s:\n%s", forbidden, rawJSON)
		}
	}

	// R3 Finding #1 (mixed-label observer-on/off subtraction probe):
	// 3 observer-off + 3 observer-on units in one B/normal cell where 1 off unit
	// also has an extra delivered wake (73919 bytes, 4321 ms) with NO ObserverEnabled flag.
	// Exported ObserverFeed MUST NOT emit any observer_overhead / on-off sub-split
	// that could be subtracted from cell delivery totals to recover that single wake!
	var mixedLabelUnits []UnitInput
	for i := range 3 {
		u := makeSyntheticMetricsUnit(fmt.Sprintf("ml-off-%d", i), fmt.Sprintf("att-ml-off-%d", i), ArmB, stSingle, "normal", base, false, 200, 20, true)
		if i == 0 {
			u.Events = append(u.Events, Event{
				Project: "example/widget", Attempt: u.Attempt, Epoch: 1, Revision: strings.Repeat("a", 40), Sequence: 25, EventID: "e-unlabeled",
				Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", WakeID: "w-unlabeled", WakeCause: "direct_relay",
				WakeClass: WakeActionable, DeliveryState: "delivered",
				DeliveryBytes: int64Ptr(73919), DeliveryLatencyMs: int64Ptr(4321), // ObserverEnabled deliberately nil
				OccurredAt: tPtr(base.Add(7 * time.Minute)), ObservedAt: tPtr(base.Add(7 * time.Minute)),
			})
		}
		mixedLabelUnits = append(mixedLabelUnits, u)
		mixedLabelUnits = append(mixedLabelUnits, makeSyntheticMetricsUnit(fmt.Sprintf("ml-on-%d", i), fmt.Sprintf("att-ml-on-%d", i), ArmB, stSingle, "normal", base, true, 300, 35, true))
	}
	mlRep, err := Replay(Dataset{ContractVersion: ContractVersion, Units: mixedLabelUnits})
	if err != nil {
		t.Fatal(err)
	}
	mlFeed := BuildObserverBatch(mlRep.UnitMeasurements, DefaultMinCohortSize).Feed
	mlJSON, _ := json.Marshal(mlFeed)
	for _, forbidden := range []string{`"observer_overhead"`, `"observer_off_bytes"`, `"observer_on_bytes"`, `"bytes_delta_mean"`, `"latency_ms_delta_mean"`, "73919", "4321"} {
		if strings.Contains(string(mlJSON), forbidden) {
			t.Fatalf("mixed-label ObserverFeed leaked forbidden observer split or wake value %s:\n%s", forbidden, mlJSON)
		}
	}

	// Finding #7 (R1): Partial cost totals (unit has 2 cost events, second missing input_tokens and runner_seconds)
	// MUST NOT be reported as complete observations!
	var partialUnits []UnitInput
	for i := range 3 {
		u := makeSyntheticMetricsUnit(fmt.Sprintf("p-%d", i), fmt.Sprintf("att-p-%d", i), ArmA, stSingle, "normal", base, false, 200, 20, true)
		u.Events = append(u.Events, Event{
			Project: "example/widget", Attempt: u.Attempt, Epoch: 1, Revision: strings.Repeat("a", 40), Sequence: 20, EventID: "c-partial",
			Kind: KindCost, Basis: BasisObserved, Actor: "role_owner",
			OutputTokens: int64Ptr(50),
			OccurredAt:   tPtr(base.Add(21 * time.Minute)), ObservedAt: tPtr(base.Add(21 * time.Minute)),
		})
		partialUnits = append(partialUnits, u)
	}
	partRep, err := Replay(Dataset{ContractVersion: ContractVersion, Units: partialUnits})
	if err != nil {
		t.Fatal(err)
	}
	partFeed := BuildObserverBatch(partRep.UnitMeasurements, DefaultMinCohortSize).Feed
	if partFeed.Cells[0].Costs.InputTokens.ObservedCount != 0 || partFeed.Cells[0].Costs.InputTokens.MissingCount != 3 || partFeed.Cells[0].Costs.InputTokens.Mean != nil {
		t.Fatalf("partial input_tokens must be reported as missing (observed=0, missing=3, mean=nil), got %+v", partFeed.Cells[0].Costs.InputTokens)
	}
	if partFeed.Cells[0].Costs.RunnerSeconds.ObservedCount != 0 || partFeed.Cells[0].Costs.RunnerSeconds.MissingCount != 3 || partFeed.Cells[0].Costs.RunnerSeconds.Mean != nil {
		t.Fatalf("partial runner_seconds must be reported as missing, got %+v", partFeed.Cells[0].Costs.RunnerSeconds)
	}
	if partFeed.Cells[0].Costs.OutputTokens.ObservedCount != 3 || partFeed.Cells[0].Costs.OutputTokens.Mean == nil {
		t.Fatalf("complete output_tokens across all 3 units should remain observed, got %+v", partFeed.Cells[0].Costs.OutputTokens)
	}

	// Finding #8 (R1) + Finding #9 (R2):
	// When higher-priority Blocked coverage is OFF while Execution coverage is ON,
	// BOTH Blocked AND exclusive Executing MUST be missing (nil, never an unflagged upper bound!).
	var noBlockedUnits []UnitInput
	for i := range 3 {
		u := makeSyntheticMetricsUnit(fmt.Sprintf("nb-%d", i), fmt.Sprintf("att-nb-%d", i), ArmA, stSingle, "normal", base, false, 200, 20, true)
		u.Coverage.Blocked = boolPtr(false)
		noBlockedUnits = append(noBlockedUnits, u)
	}
	nbRep, err := Replay(Dataset{ContractVersion: ContractVersion, Units: noBlockedUnits})
	if err != nil {
		t.Fatal(err)
	}
	nbFeed := BuildObserverBatch(nbRep.UnitMeasurements, DefaultMinCohortSize).Feed
	nbRT := nbFeed.Cells[0].RoleTime
	if nbRT == nil || nbRT.Blocked.ObservedCount != 0 || nbRT.Blocked.TotalSeconds != nil ||
		nbRT.Executing.ObservedCount != 0 || nbRT.Executing.MissingCount != 3 || nbRT.Executing.TotalSeconds != nil ||
		nbRT.Queued.ObservedCount != 0 || nbRT.Queued.TotalSeconds != nil ||
		nbRT.ActionableIdle.ObservedCount != 0 || nbRT.ActionableIdle.TotalSeconds != nil {
		t.Fatalf("unknown higher-priority blocked state must mark exclusive executing/queued/idle missing (nil), got %+v", nbRT)
	}
}
