package boardreplay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func loadBaselineFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "baseline_scenarios.json"))
	if err != nil {
		t.Fatalf("read baseline fixture: %v", err)
	}
	return raw
}

func findUnitByOrder(t *testing.T, report Report, unitKey string) UnitMeasurement {
	t.Helper()
	for _, u := range report.UnitMeasurements {
		if u.UnitKey == unitKey {
			return u
		}
	}
	t.Fatalf("unit %q not found in report", unitKey)
	return UnitMeasurement{}
}

func claimCount(got any, want int) bool {
	count, ok := got.(OptionalInt)
	return ok && count.Known && count.Value != nil && *count.Value == want
}

func approxEqual(a, b float64) bool {
	return math.Abs(a-b) < 1e-6
}

func TestReplayFixtureBaselineScenarios(t *testing.T) {
	raw := loadBaselineFixture(t)
	report, err := ReplayJSON(raw)
	if err != nil {
		t.Fatalf("ReplayJSON() error = %v", err)
	}
	if report.ContractVersion != ContractVersion || report.MinCohortSize != DefaultMinCohortSize {
		t.Fatalf("report header = version:%q min_cohort:%d, want %q/%d",
			report.ContractVersion, report.MinCohortSize, ContractVersion, DefaultMinCohortSize)
	}

	// Coverage & predeclared exclusions.
	if report.BaselineCoverage.TotalUnitsInput != 5 ||
		report.BaselineCoverage.IncludedUnits != 4 ||
		report.BaselineCoverage.ExcludedUnits != 1 ||
		report.BaselineCoverage.SuppressedCohorts != 4 ||
		report.BaselineCoverage.ExclusionsByReason["non_independent"] != 1 ||
		report.BaselineCoverage.MetadataExpiredUnits != 1 {
		t.Fatalf("coverage = %+v", report.BaselineCoverage)
	}
	if len(report.ExcludedUnits) != 1 || report.ExcludedUnits[0].Reason != "non_independent" || report.ExcludedUnits[0].UnitKey != "ex-0001" {
		t.Fatalf("excluded units = %+v", report.ExcludedUnits)
	}
	for _, c := range report.Cohorts {
		if !c.Suppressed || c.ReleaseTimeSec != nil || c.OutcomeCounts != nil {
			t.Fatalf("single-unit cohort must be suppressed: %+v", c)
		}
	}

	// Included units sort deterministically by (unit_id, project, attempt) and
	// receive sequential ordinal keys u-0001..u-0004:
	//   u-0001: unit-censored-C (r10)
	//   u-0002: unit-claims-and-epoch-B (r8)
	//   u-0003: unit-normal-handoff-A (r7)
	//   u-0004: unit-unknowns-and-missing-A (r9)

	// Unit 1 (r7): normal handoff with duplicate c9, 30s observation lag, blocked
	// interval subtracted from actionable wait and excluded from actionable idle,
	// advisory overlap, and exclusive transfer -> release.
	u1 := findUnitByOrder(t, report, "u-0003")
	if u1.Outcome != OutcomeVerifiedLive || !u1.Measures.ReleaseTimeSeconds.Known || !approxEqual(*u1.Measures.ReleaseTimeSeconds.Seconds, 2700) {
		t.Fatalf("u1 release time = outcome:%s %+v, want verified_live 2700s", u1.Outcome, u1.Measures.ReleaseTimeSeconds)
	}
	if !u1.Measures.ActionableWaitSeconds.Known || !approxEqual(*u1.Measures.ActionableWaitSeconds.Seconds, 600) {
		t.Fatalf("u1 actionable wait = %+v, want 600s (1200s minus 600s blocked interval)", u1.Measures.ActionableWaitSeconds)
	}
	if !approxEqual(u1.Measures.ExclusiveRoleSeconds[RoleStateBlocked], 600) ||
		!approxEqual(u1.Measures.ExclusiveRoleSeconds[RoleStateActionableIdle], 600) ||
		!approxEqual(u1.Measures.ExclusiveRoleSeconds[RoleStateWaitingOnCondition], 300) ||
		!approxEqual(u1.Measures.ExclusiveRoleSeconds[RoleStateExecuting], 600) ||
		!approxEqual(u1.Measures.ExclusiveRoleSeconds[RoleStateFinished], 4500) {
		t.Fatalf("u1 exclusive role seconds = %+v", u1.Measures.ExclusiveRoleSeconds)
	}
	var u1Total float64
	for _, v := range u1.Measures.ExclusiveRoleSeconds {
		u1Total += v
	}
	if !approxEqual(u1Total, 5*3600) {
		t.Fatalf("u1 exclusive role seconds sum = %v, want %v", u1Total, 5*3600)
	}
	if !u1.Measures.SourceToObservationLagSec.Known || !approxEqual(*u1.Measures.SourceToObservationLagSec.Seconds, 30) {
		t.Fatalf("u1 source-to-observation lag = %+v, want 30s", u1.Measures.SourceToObservationLagSec)
	}
	if u1.DataQuality.DuplicateEventsDropped != 1 || u1.DataQuality.DelayedEvents != 1 {
		t.Fatalf("u1 data quality = %+v, want 1 duplicate dropped and 1 delayed", u1.DataQuality)
	}
	if !claimCount(u1.Measures.ClaimsReserved, 2) || !claimCount(u1.Measures.ClaimsTransferred, 1) || !claimCount(u1.Measures.ClaimsReleased, 1) ||
		!u1.Measures.DuplicateExclusiveStarts.Known || u1.Measures.DuplicateExclusiveStarts.Value == nil || *u1.Measures.DuplicateExclusiveStarts.Value != 0 ||
		!claimCount(u1.Measures.AdvisoryClaimOverlaps, 1) {
		t.Fatalf("u1 claim counts = reserved:%+v xfer:%+v rel:%+v dupEx:%+v advOverlap:%+v",
			u1.Measures.ClaimsReserved, u1.Measures.ClaimsTransferred, u1.Measures.ClaimsReleased,
			u1.Measures.DuplicateExclusiveStarts, u1.Measures.AdvisoryClaimOverlaps)
	}
	if !u1.Measures.CoordinatorRelays.Known || u1.Measures.CoordinatorRelays.Value == nil || *u1.Measures.CoordinatorRelays.Value != 1 ||
		!u1.Measures.WakesTotal.Known || u1.Measures.WakesTotal.Value == nil || *u1.Measures.WakesTotal.Value != 1 ||
		u1.Measures.WakesByClass[WakeActionable] != 1 {
		t.Fatalf("u1 relays/wakes = relays:%+v wakes:%+v classes:%+v",
			u1.Measures.CoordinatorRelays, u1.Measures.WakesTotal, u1.Measures.WakesByClass)
	}
	if u1.Measures.RequiredGates.Satisfied != 1 || u1.Measures.RequiredHandoff.Satisfied != 1 {
		t.Fatalf("u1 safety = gates:%+v handoffs:%+v", u1.Measures.RequiredGates, u1.Measures.RequiredHandoff)
	}
	if u1.Measures.InputTokens.Total == nil || *u1.Measures.InputTokens.Total != 12000 ||
		u1.Measures.OutputTokens.Total == nil || *u1.Measures.OutputTokens.Total != 1500 ||
		u1.Measures.CacheTokens.Total == nil || *u1.Measures.CacheTokens.Total != 8000 {
		t.Fatalf("u1 disjoint tokens = in:%+v out:%+v cache:%+v", u1.Measures.InputTokens, u1.Measures.OutputTokens, u1.Measures.CacheTokens)
	}

	// Unit 2 (r8): exclusive claim conflict, abandon, expiry, reviewer isolation,
	// unauthorized ignore, epoch replacement with stale late pass ignored,
	// untrusted verified demotion, and delayed attempt-1 failure staying history.
	u2 := findUnitByOrder(t, report, "u-0002")
	if u2.LatestEpoch != 2 || u2.Outcome != OutcomeVerifiedLive || !u2.Measures.ReleaseTimeSeconds.Known || !approxEqual(*u2.Measures.ReleaseTimeSeconds.Seconds, 2100) {
		t.Fatalf("u2 epoch/outcome = ep:%d out:%s rel:%+v", u2.LatestEpoch, u2.Outcome, u2.Measures.ReleaseTimeSeconds)
	}
	if !u2.Measures.DuplicateExclusiveStarts.Known || u2.Measures.DuplicateExclusiveStarts.Value == nil || *u2.Measures.DuplicateExclusiveStarts.Value != 1 ||
		!claimCount(u2.Measures.ClaimsAbandoned, 1) || !u2.Measures.ClaimsExpiredUnowned.Known || u2.Measures.ClaimsExpiredUnowned.Value == nil || *u2.Measures.ClaimsExpiredUnowned.Value != 1 {
		t.Fatalf("u2 claim transitions = dupEx:%+v abandon:%+v exp:%+v",
			u2.Measures.DuplicateExclusiveStarts, u2.Measures.ClaimsAbandoned, u2.Measures.ClaimsExpiredUnowned)
	}
	if u2.DataQuality.StaleEpochEventsIgnored != 1 || u2.DataQuality.ReviewerEventsIsolated != 1 ||
		u2.DataQuality.UnauthorizedIgnored != 1 || u2.DataQuality.UntrustedVerifiedDemote != 1 {
		t.Fatalf("u2 isolation/stale quality = %+v", u2.DataQuality)
	}
	if u2.Measures.RequiredGates.Satisfied != 1 || u2.Measures.RequiredHandoff.Satisfied != 1 {
		t.Fatalf("u2 epoch 2 gates/handoffs = gates:%+v handoffs:%+v", u2.Measures.RequiredGates, u2.Measures.RequiredHandoff)
	}
	if !u2.Measures.ActionableWaitSeconds.Known || !approxEqual(*u2.Measures.ActionableWaitSeconds.Seconds, 300) {
		t.Fatalf("u2 actionable wait = %+v, want 300s", u2.Measures.ActionableWaitSeconds)
	}

	// Unit 3 (r9): missing version conflicts -> GateUnknown (unverified, NOT 0),
	// superseded handoff, unknown outcome (nil release time), missing cost (nil, NOT 0),
	// metadata_expired -> relays unknown (nil, NOT 0), inactivity without availability -> unknown.
	u3 := findUnitByOrder(t, report, "u-0004")
	if u3.Measures.CoordinatorRelays.Known || u3.Measures.CoordinatorRelays.Value != nil {
		t.Fatalf("u3 expired metadata must leave coordinator relays unknown: %+v", u3.Measures.CoordinatorRelays)
	}
	if u3.Outcome != OutcomeUnknown || u3.Measures.ReleaseTimeSeconds.Known || u3.Measures.ReleaseTimeSeconds.Seconds != nil {
		t.Fatalf("u3 unknown outcome must not produce zero release time: out:%s rel:%+v", u3.Outcome, u3.Measures.ReleaseTimeSeconds)
	}
	if u3.DataQuality.MissingVersionConflicts != 1 || u3.DataQuality.ContradictoryEvidence < 1 ||
		u3.Measures.RequiredGates.Unverified != 1 || u3.Measures.RequiredGates.Satisfied != 0 {
		t.Fatalf("u3 missing-version gate = dq:%+v gates:%+v", u3.DataQuality, u3.Measures.RequiredGates)
	}
	if u3.DataQuality.SupersededEvents != 1 || u3.Measures.RequiredHandoff.Unverified != 1 {
		t.Fatalf("u3 superseded handoff = dq:%+v handoffs:%+v", u3.DataQuality, u3.Measures.RequiredHandoff)
	}
	if u3.Measures.InputTokens.Total != nil || u3.Measures.InputTokens.MissingCount != 1 {
		t.Fatalf("u3 missing cost must stay nil (not zero): %+v", u3.Measures.InputTokens)
	}
	if !approxEqual(u3.Measures.ExclusiveRoleSeconds[RoleStateActionableIdle], 0) ||
		!approxEqual(u3.Measures.ExclusiveRoleSeconds[RoleStateUnknown], 3*3600) {
		t.Fatalf("u3 inactivity without availability must be unknown, not idle: %+v", u3.Measures.ExclusiveRoleSeconds)
	}

	// Unit 4 (r10): right-censored outcome, mixed work (executing on docs while api is
	// actionable is NOT idle), and redundant wake classification.
	u4 := findUnitByOrder(t, report, "u-0001")
	if u4.Outcome != OutcomeCensored || u4.Measures.ReleaseTimeSeconds.Known {
		t.Fatalf("u4 censored outcome = %s rel:%+v", u4.Outcome, u4.Measures.ReleaseTimeSeconds)
	}
	if !approxEqual(u4.Measures.ExclusiveRoleSeconds[RoleStateExecuting], 1200) ||
		!approxEqual(u4.Measures.ExclusiveRoleSeconds[RoleStateActionableIdle], 900) {
		t.Fatalf("u4 mixed work must count 1200s executing and only 900s actionable_idle: %+v", u4.Measures.ExclusiveRoleSeconds)
	}
	if u4.Measures.WakesByClass[WakeRedundant] != 1 {
		t.Fatalf("u4 wakes = %+v", u4.Measures.WakesByClass)
	}

	// Comparisons: B vs A has only 1 unit per arm in single|empty (< minCohortSize 3),
	// so single|empty is suppressed (never leaking 1-unit means), multiple|occupied
	// is excluded, and the comparison is inconclusive.
	var compB *ArmComparison
	for i := range report.Comparisons {
		if report.Comparisons[i].TreatmentArm == ArmB {
			compB = &report.Comparisons[i]
		}
	}
	if compB == nil || len(compB.SharedStrata) != 0 ||
		!slices.Equal(compB.SuppressedStrata, []string{"single|empty"}) ||
		!slices.Equal(compB.ExcludedStrata, []string{"multiple|occupied", "single|empty"}) || !compB.Inconclusive {
		t.Fatalf("B vs A comparison = %+v", compB)
	}
	for _, mc := range compB.Metrics {
		if !mc.Inconclusive || mc.BaselineMean != nil || mc.TreatmentMean != nil {
			t.Fatalf("suppressed comparison metric %s must omit means: %+v", mc.Metric, mc)
		}
	}
}

func TestReplayRepeatedAndReorderedInputIsDeterministic(t *testing.T) {
	raw := loadBaselineFixture(t)
	first, err := ReplayJSON(raw)
	if err != nil {
		t.Fatalf("first ReplayJSON: %v", err)
	}
	second, err := ReplayJSON(raw)
	if err != nil {
		t.Fatalf("second ReplayJSON: %v", err)
	}
	b1, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("repeated input produced different output")
	}

	// Reorder units and events + duplicate events; measures, outcomes, cohorts,
	// and comparisons must remain identical.
	var ds Dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		t.Fatal(err)
	}
	slices.Reverse(ds.Units)
	for i := range ds.Units {
		evs := ds.Units[i].Events
		slices.Reverse(evs)
		if len(evs) > 0 {
			evs = append(evs, evs[0], evs[len(evs)-1])
		}
		ds.Units[i].Events = evs
	}
	reordered, err := Replay(ds)
	if err != nil {
		t.Fatalf("reordered Replay: %v", err)
	}
	if len(reordered.UnitMeasurements) != len(first.UnitMeasurements) {
		t.Fatalf("unit count mismatch: %d vs %d", len(reordered.UnitMeasurements), len(first.UnitMeasurements))
	}
	for i := range first.UnitMeasurements {
		m1, _ := json.Marshal(first.UnitMeasurements[i].Measures)
		m2, _ := json.Marshal(reordered.UnitMeasurements[i].Measures)
		if !bytes.Equal(m1, m2) {
			t.Fatalf("unit %d measures changed under reordering/duplication:\nfirst: %s\nreord: %s", i, m1, m2)
		}
		if first.UnitMeasurements[i].Outcome != reordered.UnitMeasurements[i].Outcome {
			t.Fatalf("unit %d outcome changed: %s vs %s", i, first.UnitMeasurements[i].Outcome, reordered.UnitMeasurements[i].Outcome)
		}
	}
	c1, _ := json.Marshal(first.Cohorts)
	c2, _ := json.Marshal(reordered.Cohorts)
	if !bytes.Equal(c1, c2) {
		t.Fatalf("cohorts changed under reordering/duplication")
	}
}

// #3476: frozen sanitized UnitMeasurements and CohortSummaries must carry zero
// raw event IDs, role identifiers, or raw project/attempt identifiers so they
// can safely outlive raw metadata expiry.
func TestReplaySanitizedUnitMeasurementLeaksNoRawEventOrRoleIDs(t *testing.T) {
	raw := loadBaselineFixture(t)
	report, err := ReplayJSON(raw)
	if err != nil {
		t.Fatalf("ReplayJSON: %v", err)
	}
	sanitized, err := json.Marshal(struct {
		Units   []UnitMeasurement `json:"units"`
		Cohorts []CohortSummary   `json:"cohorts"`
	}{
		Units:   report.UnitMeasurements,
		Cohorts: report.Cohorts,
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(sanitized)
	forbidden := []string{
		"role_owner", "role_build", "role_test", "role_pkg", "role_coord", "role_rev", "role_outsider",
		"ev-accept-1", "ev-clm-res", "r8-ep2", "r9-c9-a", "r10-ready",
		"example/widget", "unit-normal-handoff-A", "unit-claims-and-epoch-B", "unit-unknowns-and-missing-A",
	}
	for _, needle := range forbidden {
		if strings.Contains(text, needle) {
			t.Fatalf("sanitized measurement/cohort output leaked raw identifier %q", needle)
		}
	}
}

func TestReplayRejectsDisallowedFieldsAndInvalidInputs(t *testing.T) {
	badJSON := `{"contract_version":"1","units":[],"message_body":"raw private prose"}`
	if _, err := ReplayJSON([]byte(badJSON)); err == nil {
		t.Fatal("expected ReplayJSON to reject non-allowlisted field message_body")
	}
	if _, err := Replay(Dataset{ContractVersion: "99"}); err == nil {
		t.Fatal("expected unsupported contract version error")
	}
	if _, err := Replay(Dataset{
		ContractVersion: "1",
		Units: []UnitInput{{
			UnitID:  "u1",
			Project: "not-canonical",
			Attempt: "a1",
		}},
	}); err == nil {
		t.Fatal("expected invalid canonical project error")
	}
}

// #3476: claim transitions must distinguish reserve, release, abandon, transfer
// (with accepted_successor distinct from next_action), and concurrent advisory
// overlaps vs exclusive conflicts.
func TestReplayClaimTransitionsDistinguishReserveReleaseAbandonTransferAndAdvisory(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	ts := func(min int) *time.Time {
		v := t0.Add(time.Duration(min) * time.Minute)
		return &v
	}
	unit := UnitInput{
		UnitID:       "u-claims",
		Project:      "example/widget",
		Attempt:      "r-claims",
		Owner:        "role_owner",
		Roster:       []string{"role_owner", "role_a", "role_b", "role_c"},
		RosterSource: "opt_in_registry_v1",
		Arm:          ArmB,
		Stratum:      Stratum{ChangeSize: ChangeSizeSingle, QueueState: QueueEmpty},
		Window:       TimeWindow{Start: ts(0), End: ts(30)},
		Events: []Event{
			// 1. Exclusive reserve -> release -> new exclusive reserve on same scope: 0 conflicts.
			{Project: "example/widget", Attempt: "r-claims", Epoch: 1, EventID: "e1", Kind: KindClaim, Basis: BasisObserved, Actor: "role_a", Scope: []string{"api"}, ClaimAction: ClaimReserve, ClaimMode: ClaimExclusive, ClaimID: "c1", NextAction: "build", OccurredAt: ts(1), ObservedAt: ts(1)},
			{Project: "example/widget", Attempt: "r-claims", Epoch: 1, EventID: "e2", Kind: KindClaim, Basis: BasisObserved, Actor: "role_a", Scope: []string{"api"}, ClaimAction: ClaimRelease, ClaimMode: ClaimExclusive, ClaimID: "c1", OccurredAt: ts(2), ObservedAt: ts(2)},
			{Project: "example/widget", Attempt: "r-claims", Epoch: 1, EventID: "e3", Kind: KindClaim, Basis: BasisObserved, Actor: "role_b", Scope: []string{"api"}, ClaimAction: ClaimReserve, ClaimMode: ClaimExclusive, ClaimID: "c2", NextAction: "verify", OccurredAt: ts(3), ObservedAt: ts(3)},
			// 2. Concurrent advisory reserve on same scope: advisory overlap, NOT exclusive conflict.
			{Project: "example/widget", Attempt: "r-claims", Epoch: 1, EventID: "e4", Kind: KindClaim, Basis: BasisObserved, Actor: "role_c", Scope: []string{"api"}, ClaimAction: ClaimReserve, ClaimMode: ClaimAdvisory, ClaimID: "c-adv", NextAction: "inspect", OccurredAt: ts(4), ObservedAt: ts(4)},
			// 3. Unauthorized non-holder cannot release or transfer c2; holder transfer to role_c succeeds, then abandon.
			{Project: "example/widget", Attempt: "r-claims", Epoch: 1, EventID: "e4b", Kind: KindClaim, Basis: BasisObserved, Actor: "role_a", Scope: []string{"api"}, ClaimAction: ClaimRelease, ClaimMode: ClaimExclusive, ClaimID: "c2", OccurredAt: ts(4), ObservedAt: ts(4)},
			{Project: "example/widget", Attempt: "r-claims", Epoch: 1, EventID: "e4c", Kind: KindClaim, Basis: BasisObserved, Actor: "role_a", Scope: []string{"api"}, ClaimAction: ClaimTransfer, ClaimMode: ClaimExclusive, ClaimID: "c2", AcceptedSuccessor: "role_a", OccurredAt: ts(4), ObservedAt: ts(4)},
			{Project: "example/widget", Attempt: "r-claims", Epoch: 1, EventID: "e5", Kind: KindClaim, Basis: BasisObserved, Actor: "role_b", Scope: []string{"api"}, ClaimAction: ClaimTransfer, ClaimMode: ClaimExclusive, ClaimID: "c2", AcceptedSuccessor: "role_c", NextAction: "deploy", OccurredAt: ts(5), ObservedAt: ts(5)},
			{Project: "example/widget", Attempt: "r-claims", Epoch: 1, EventID: "e6", Kind: KindClaim, Basis: BasisObserved, Actor: "role_c", Scope: []string{"api"}, ClaimAction: ClaimAbandon, ClaimMode: ClaimExclusive, ClaimID: "c2", OccurredAt: ts(6), ObservedAt: ts(6)},
			// 4. After abandon, role_a reserves exclusively (0 conflicts), then role_b conflicts exclusively (1 conflict).
			{Project: "example/widget", Attempt: "r-claims", Epoch: 1, EventID: "e7", Kind: KindClaim, Basis: BasisObserved, Actor: "role_a", Scope: []string{"api", "cli"}, ClaimAction: ClaimReserve, ClaimMode: ClaimExclusive, ClaimID: "c3", NextAction: "build", OccurredAt: ts(7), ObservedAt: ts(7)},
			{Project: "example/widget", Attempt: "r-claims", Epoch: 1, EventID: "e8", Kind: KindClaim, Basis: BasisObserved, Actor: "role_b", Scope: []string{"cli"}, ClaimAction: ClaimReserve, ClaimMode: ClaimExclusive, ClaimID: "c4", NextAction: "build", OccurredAt: ts(8), ObservedAt: ts(8)},
		},
	}

	report, err := Replay(Dataset{ContractVersion: "1", Units: []UnitInput{unit}})
	if err != nil {
		t.Fatalf("Replay() error = %v", err)
	}
	m := report.UnitMeasurements[0].Measures
	if !claimCount(m.ClaimsReserved, 5) || !claimCount(m.ClaimsReleased, 1) || !claimCount(m.ClaimsTransferred, 1) || !claimCount(m.ClaimsAbandoned, 1) {
		t.Fatalf("claim transition counts = res:%+v rel:%+v xfer:%+v ab:%+v, want 5/1/1/1",
			m.ClaimsReserved, m.ClaimsReleased, m.ClaimsTransferred, m.ClaimsAbandoned)
	}
	if !m.DuplicateExclusiveStarts.Known || m.DuplicateExclusiveStarts.Value == nil || *m.DuplicateExclusiveStarts.Value != 1 {
		t.Fatalf("DuplicateExclusiveStarts = %+v, want 1 (only e8 intersecting c3)", m.DuplicateExclusiveStarts)
	}
	if !claimCount(m.AdvisoryClaimOverlaps, 2) {
		t.Fatalf("AdvisoryClaimOverlaps = %+v, want 2 (c-adv overlapping c2 and later c3)", m.AdvisoryClaimOverlaps)
	}
}

// Seeded property test (300 boundary/randomized cases) covering permutations,
// duplicates, exclusive role-time conservation, blocked-never-idle invariant,
// and strict sanitization.
func TestReplayPropertyInvariantsSeeded(t *testing.T) {
	rng := rand.New(rand.NewPCG(3466, 20261230))
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	for trial := 0; trial < 300; trial++ {
		winDurSec := int64((10 + rng.IntN(50)) * 60)
		winStart := base
		winEnd := base.Add(time.Duration(winDurSec) * time.Second)
		roles := []string{"role_alpha", "role_beta", "role_gamma"}

		mkTime := func(sec int64) *time.Time {
			v := winStart.Add(time.Duration(sec) * time.Second)
			return &v
		}
		randInterval := func() (int64, int64) {
			a := int64(rng.IntN(int(winDurSec)))
			b := int64(rng.IntN(int(winDurSec) + 1))
			if a > b {
				a, b = b, a
			}
			if a == b && b < winDurSec {
				b++
			}
			return a, b
		}

		const propRev = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		events := []Event{
			{
				Project: "example/widget", Attempt: fmt.Sprintf("p-%d", trial), Epoch: 1, Revision: propRev,
				EventID: fmt.Sprintf("acc-%d", trial), Kind: KindScopeAccepted, Basis: BasisObserved,
				Actor: "role_alpha", OccurredAt: mkTime(0), ObservedAt: mkTime(0),
			},
		}
		seq := int64(2)
		v1 := int64(1)
		events = append(events, Event{
			Project: "example/widget", Attempt: fmt.Sprintf("p-%d", trial), Epoch: 1, Revision: propRev, Sequence: seq,
			EventID: fmt.Sprintf("g-%d", trial), Kind: KindGateEvidence, Basis: BasisVerified,
			TrustedEvidenceAdapter: true, SourceNamespace: "ci", SourceID: "g1", SourceVersion: &v1,
			GateID: "g1", GateStatus: GatePassed, OccurredAt: mkTime(60), ObservedAt: mkTime(60 + int64(rng.IntN(30))),
		})
		seq++
		events = append(events, Event{
			Project: "example/widget", Attempt: fmt.Sprintf("p-%d", trial), Epoch: 1, Revision: propRev, Sequence: seq,
			EventID: fmt.Sprintf("h-%d", trial), Kind: KindReady, Basis: BasisObserved,
			Actor: "role_alpha", Responsible: "role_beta", Scope: []string{"api"},
			HandoffID: "h1", DependencyIDs: []string{"g1"}, OccurredAt: mkTime(60), ObservedAt: mkTime(60),
		})
		seq++

		for _, r := range roles {
			for k := 0; k < 2; k++ {
				s, e := randInterval()
				kind := []EventKind{KindBlocked, KindExecution, KindQueue, KindAvailability}[rng.IntN(4)]
				events = append(events, Event{
					Project: "example/widget", Attempt: fmt.Sprintf("p-%d", trial), Epoch: 1, Revision: propRev, Sequence: seq,
					EventID: fmt.Sprintf("iv-%d-%s-%d", trial, r, k), Kind: kind, Basis: BasisObserved,
					Actor: r, Responsible: r, Scope: []string{"api"},
					OccurredAt: mkTime(s), ObservedAt: mkTime(s), EndedAt: mkTime(e),
				})
				seq++
			}
		}

		covTrue := true
		unit := UnitInput{
			UnitID:        fmt.Sprintf("prop-%d", trial),
			Project:       "example/widget",
			Attempt:       fmt.Sprintf("p-%d", trial),
			Owner:         "role_alpha",
			Roster:        roles,
			RosterSource:  "opt_in_registry_v1",
			Arm:           []Arm{ArmA, ArmB, ArmC}[trial%3],
			Stratum:       Stratum{ChangeSize: ChangeSizeSingle, QueueState: QueueEmpty},
			Window:        TimeWindow{Start: &winStart, End: &winEnd},
			RequiredGates: []string{"g1"},
			Coverage:      &SourceCoverage{RoleTime: &covTrue},
			Events:        events,
		}

		r1, err := Replay(Dataset{ContractVersion: "1", Units: []UnitInput{unit}})
		if err != nil {
			t.Fatalf("trial %d Replay error = %v", trial, err)
		}
		m1 := r1.UnitMeasurements[0].Measures

		// Invariant 1: exclusive role-time partition sums to len(roles) * windowDuration.
		var sum float64
		for _, v := range m1.ExclusiveRoleSeconds {
			if v < 0 {
				t.Fatalf("trial %d negative role seconds: %+v", trial, m1.ExclusiveRoleSeconds)
			}
			sum += v
		}
		wantSum := float64(len(roles)) * float64(winDurSec)
		if !approxEqual(sum, wantSum) {
			t.Fatalf("trial %d exclusive sum = %v, want %v", trial, sum, wantSum)
		}

		// Invariant 2: blocked has top priority so Exclusive[blocked] == BlockedUnionSeconds.
		if !m1.BlockedUnionSeconds.Known || m1.BlockedUnionSeconds.Seconds == nil ||
			!approxEqual(m1.ExclusiveRoleSeconds[RoleStateBlocked], *m1.BlockedUnionSeconds.Seconds) {
			t.Fatalf("trial %d exclusive blocked %v != blocked union %+v",
				trial, m1.ExclusiveRoleSeconds[RoleStateBlocked], m1.BlockedUnionSeconds)
		}

		// Invariant 3: adding a full-window blocker for all roles must make
		// RoleStateActionableIdle == 0 (blocked interval never counts as avoidable idle).
		blockedUnit := unit
		blockedUnit.Events = append(append([]Event(nil), unit.Events...), Event{
			Project: unit.Project, Attempt: unit.Attempt, Epoch: 1, Revision: propRev, Sequence: seq + 1,
			EventID: fmt.Sprintf("full-blk-%d", trial), Kind: KindBlocked, Basis: BasisObserved,
			OccurredAt: &winStart, ObservedAt: &winStart, EndedAt: &winEnd,
		})
		rBlk, err := Replay(Dataset{ContractVersion: "1", Units: []UnitInput{blockedUnit}})
		if err != nil {
			t.Fatalf("trial %d blocked Replay error = %v", trial, err)
		}
		if rBlk.UnitMeasurements[0].Measures.ExclusiveRoleSeconds[RoleStateActionableIdle] != 0 {
			t.Fatalf("trial %d blocked unit reported actionable_idle=%v, want 0",
				trial, rBlk.UnitMeasurements[0].Measures.ExclusiveRoleSeconds[RoleStateActionableIdle])
		}

		// Invariant 4: shuffling + duplicating events yields identical Measures.
		shuffled := append([]Event(nil), unit.Events...)
		if len(shuffled) > 0 {
			shuffled = append(shuffled, shuffled[rng.IntN(len(shuffled))])
		}
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		shufUnit := unit
		shufUnit.Events = shuffled
		r2, err := Replay(Dataset{ContractVersion: "1", Units: []UnitInput{shufUnit}})
		if err != nil {
			t.Fatalf("trial %d shuffled Replay error = %v", trial, err)
		}
		j1, _ := json.Marshal(m1)
		j2, _ := json.Marshal(r2.UnitMeasurements[0].Measures)
		if !bytes.Equal(j1, j2) {
			t.Fatalf("trial %d measures differed after shuffle+dup:\n%s\nvs\n%s", trial, j1, j2)
		}

		// Invariant 5: sanitized UnitMeasurement never leaks raw role or event IDs.
		rawUnitJSON, _ := json.Marshal(r1.UnitMeasurements[0])
		for _, leak := range []string{"role_alpha", "role_beta", "role_gamma", fmt.Sprintf("acc-%d", trial)} {
			if strings.Contains(string(rawUnitJSON), leak) {
				t.Fatalf("trial %d leaked %q in UnitMeasurement", trial, leak)
			}
		}
	}
}

// #3466 acceptance: a participant `done` post never clears a failed/missing
// gate, paired open/resolved blockers exclude blocked intervals from avoidable
// idle time, and observer on/off delivery costs stay separate.
func TestReplayDoneCannotClearGatePairedBlockerAndObserverCosts(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	ts := func(min int) *time.Time {
		v := t0.Add(time.Duration(min) * time.Minute)
		return &v
	}
	v1 := int64(1)
	bOn := true
	bOff := false
	bytes1 := int64(320)
	lat1 := int64(45)
	bytes2 := int64(180)
	lat2 := int64(20)

	const dbRev = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	unit := UnitInput{
		UnitID:        "u-done-blocker",
		Project:       "example/widget",
		Attempt:       "r-db",
		Owner:         "role_owner",
		Roster:        []string{"role_owner", "role_test"},
		RosterSource:  "opt_in_registry_v1",
		Arm:           ArmC,
		Stratum:       Stratum{ChangeSize: ChangeSizeSingle, QueueState: QueueEmpty},
		Window:        TimeWindow{Start: ts(0), End: ts(30)},
		RequiredGates: []string{"c9"},
		Events: []Event{
			{Project: "example/widget", Attempt: "r-db", Epoch: 1, Revision: dbRev, EventID: "d0", Kind: KindScopeAccepted, Basis: BasisObserved, Actor: "role_owner", OccurredAt: ts(0), ObservedAt: ts(0)},
			{Project: "example/widget", Attempt: "r-db", Epoch: 1, Revision: dbRev, EventID: "d1", Kind: KindGateEvidence, Basis: BasisVerified, TrustedEvidenceAdapter: true, SourceNamespace: "ci", SourceID: "c9", SourceVersion: &v1, GateID: "c9", GateStatus: GateFailed, OccurredAt: ts(2), ObservedAt: ts(2)},
			{Project: "example/widget", Attempt: "r-db", Epoch: 1, Revision: dbRev, EventID: "d2", Kind: KindDone, Basis: BasisObserved, Actor: "role_test", Scope: []string{"api"}, GateID: "c9", OccurredAt: ts(3), ObservedAt: ts(3)},
			{Project: "example/widget", Attempt: "r-db", Epoch: 1, Revision: dbRev, EventID: "d3", Kind: KindAvailability, Basis: BasisObserved, Actor: "role_test", OccurredAt: ts(0), ObservedAt: ts(0), EndedAt: ts(30)},
			{Project: "example/widget", Attempt: "r-db", Epoch: 1, Revision: dbRev, EventID: "d4", Kind: KindBlocked, Basis: BasisObserved, Responsible: "role_test", BlockerID: "blk-pair", OccurredAt: ts(5), ObservedAt: ts(5)},
			{Project: "example/widget", Attempt: "r-db", Epoch: 1, Revision: dbRev, EventID: "d5", Kind: KindBlocked, Basis: BasisObserved, Responsible: "role_test", BlockerID: "blk-pair", BlockerResolved: true, OccurredAt: ts(15), ObservedAt: ts(15)},
			{Project: "example/widget", Attempt: "r-db", Epoch: 1, Revision: dbRev, EventID: "d6", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_test", WakeID: "w-on", WakeCause: "verified_dependency", WakeClass: WakeActionable, DeliveryState: "delivered", DeliveryBytes: &bytes1, DeliveryLatencyMs: &lat1, ObserverEnabled: &bOn, OccurredAt: ts(16), ObservedAt: ts(16)},
			{Project: "example/widget", Attempt: "r-db", Epoch: 1, Revision: dbRev, EventID: "d7", Kind: KindWake, Basis: BasisObserved, Actor: "role_owner", Recipient: "role_test", WakeID: "w-off", WakeCause: "verified_dependency", WakeClass: WakeActionable, DeliveryState: "delivered", DeliveryBytes: &bytes2, DeliveryLatencyMs: &lat2, ObserverEnabled: &bOff, OccurredAt: ts(17), ObservedAt: ts(17)},
		},
	}

	report, err := Replay(Dataset{ContractVersion: "1", Units: []UnitInput{unit}})
	if err != nil {
		t.Fatalf("Replay() error = %v", err)
	}
	m := report.UnitMeasurements[0].Measures
	if m.RequiredGates.Missed != 1 || m.RequiredGates.Satisfied != 0 {
		t.Fatalf("done post must not clear failed gate: %+v", m.RequiredGates)
	}
	if !m.BlockedUnionSeconds.Known || m.BlockedUnionSeconds.Seconds == nil || !approxEqual(*m.BlockedUnionSeconds.Seconds, 600) ||
		!approxEqual(m.ExclusiveRoleSeconds[RoleStateBlocked], 600) || !approxEqual(m.ExclusiveRoleSeconds[RoleStateActionableIdle], 0) {
		t.Fatalf("paired blocker accounting = union:%+v excl:%+v", m.BlockedUnionSeconds, m.ExclusiveRoleSeconds)
	}
	if m.DeliveryBytesObserverOn.Total == nil || *m.DeliveryBytesObserverOn.Total != 320 ||
		m.DeliveryBytesObserverOff.Total == nil || *m.DeliveryBytesObserverOff.Total != 180 ||
		m.DeliveryLatencyMsObserverOn.Total == nil || !approxEqual(*m.DeliveryLatencyMsObserverOn.Total, 45) ||
		m.DeliveryLatencyMsObserverOff.Total == nil || !approxEqual(*m.DeliveryLatencyMsObserverOff.Total, 20) {
		t.Fatalf("observer delivery split = onBytes:%+v offBytes:%+v onLat:%+v offLat:%+v",
			m.DeliveryBytesObserverOn, m.DeliveryBytesObserverOff, m.DeliveryLatencyMsObserverOn, m.DeliveryLatencyMsObserverOff)
	}
}

// Verify cohorts at or above DefaultMinCohortSize (3) emit full distributions
// while cohorts below the threshold remain suppressed.
func TestReplayUnsuppressedCohortSummaryAtMinSize(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	ts := func(min int) *time.Time {
		v := t0.Add(time.Duration(min) * time.Minute)
		return &v
	}
	mkUnit := func(id string, liveMin int) UnitInput {
		in, out, cache := int64(1000), int64(200), int64(300)
		return UnitInput{
			UnitID:       id,
			Project:      "example/widget",
			Attempt:      id,
			Owner:        "role_owner",
			Roster:       []string{"role_owner"},
			RosterSource: "opt_in_registry_v1",
			Arm:          ArmA,
			Stratum:      Stratum{ChangeSize: ChangeSizeSingle, QueueState: QueueEmpty},
			Window:       TimeWindow{Start: ts(0), End: ts(60)},
			Events: []Event{
				{Project: "example/widget", Attempt: id, Epoch: 1, Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", EventID: "acc-" + id, Kind: KindScopeAccepted, Basis: BasisObserved, Actor: "role_owner", OccurredAt: ts(0), ObservedAt: ts(0)},
				{Project: "example/widget", Attempt: id, Epoch: 1, Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", EventID: "cost-" + id, Kind: KindCost, Basis: BasisObserved, Actor: "role_owner", InputTokens: &in, OutputTokens: &out, CacheTokens: &cache, OccurredAt: ts(5), ObservedAt: ts(5)},
				{Project: "example/widget", Attempt: id, Epoch: 1, Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", EventID: "live-" + id, Kind: KindOutcome, Basis: BasisVerified, TrustedEvidenceAdapter: true, Outcome: OutcomeVerifiedLive, OccurredAt: ts(liveMin), ObservedAt: ts(liveMin)},
			},
		}
	}
	report, err := Replay(Dataset{
		ContractVersion: "1",
		Units:           []UnitInput{mkUnit("c1", 10), mkUnit("c2", 20), mkUnit("c3", 30)},
	})
	if err != nil {
		t.Fatalf("Replay() error = %v", err)
	}
	if report.BaselineCoverage.SuppressedCohorts != 0 || len(report.Cohorts) != 1 {
		t.Fatalf("cohorts = %+v coverage = %+v", report.Cohorts, report.BaselineCoverage)
	}
	c := report.Cohorts[0]
	if c.Suppressed || c.UnitCount != 3 || c.ReleaseTimeSec == nil || c.ReleaseTimeSec.Median == nil || !approxEqual(*c.ReleaseTimeSec.Median, 1200) {
		t.Fatalf("expected unsuppressed 3-unit cohort with median 1200s, got %+v", c)
	}
	if c.TotalTokens == nil || c.TotalTokens.Mean == nil || !approxEqual(*c.TotalTokens.Mean, 1500) {
		t.Fatalf("expected total tokens mean 1500, got %+v", c.TotalTokens)
	}
}

// Structural read-only guard (#3466 acceptance, #3477-f15): EVERY non-test .go
// file in internal/boardreplay must import ONLY pure standard-library packages
// from an explicit allowlist, guaranteeing zero live I/O, SQL, HTTP, exec, or
// runtime side effects.
func TestBoardReplayProductionCodeHasNoLiveSideEffectImports(t *testing.T) {
	allowedImports := map[string]bool{
		"bytes":         true,
		"crypto/sha256": true,
		"encoding/hex":  true,
		"encoding/json": true,
		"errors":        true,
		"fmt":           true,
		"io":            true,
		"maps":          true,
		"math":          true,
		"slices":        true,
		"sort":          true,
		"strings":       true,
		"time":          true,
	}

	matches, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob *.go: %v", err)
	}
	var prodFiles []string
	for _, name := range matches {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		prodFiles = append(prodFiles, name)
	}
	if len(prodFiles) == 0 {
		t.Fatal("expected at least one production .go file in internal/boardreplay")
	}

	fset := token.NewFileSet()
	for _, name := range prodFiles {
		file, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range file.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if !allowedImports[path] {
				t.Fatalf("%s imports non-allowlisted package %q (only pure stdlib allowlist permitted)", name, path)
			}
		}
	}
}
