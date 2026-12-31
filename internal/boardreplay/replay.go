package boardreplay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
)

// ReplayJSON decodes a sanctioned JSON dataset with DisallowUnknownFields so
// non-allowlisted fields (e.g. raw message bodies, logs, credentials) are
// rejected, rejects any trailing tokens/garbage after the root object, and
// runs deterministic read-only Replay.
func ReplayJSON(raw []byte) (Report, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var ds Dataset
	if err := dec.Decode(&ds); err != nil {
		return Report{}, fmt.Errorf("decode replay dataset: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return Report{}, errors.New("decode replay dataset: trailing data after root JSON object")
	}
	return Replay(ds)
}

// Replay deterministically replays a sanctioned offline Dataset and returns
// sanitized per-unit measurements, cohort aggregates, arm comparisons, and
// coverage/exclusion accounting. It performs zero writes, notifications, or
// model turns, and does not mutate ds.
func Replay(ds Dataset) (Report, error) {
	version := strings.TrimSpace(ds.ContractVersion)
	if version == "" {
		version = ContractVersion
	}
	if version != ContractVersion {
		return Report{}, fmt.Errorf("unsupported board contract version %q (want %q)", version, ContractVersion)
	}
	minCohortSize := ds.MinCohortSize
	if minCohortSize < DefaultMinCohortSize {
		minCohortSize = DefaultMinCohortSize
	}

	report := Report{
		ContractVersion:      version,
		MinCohortSize:        minCohortSize,
		ClassificationSource: normalizeClassificationSource(ds.ClassificationSource),
		UnitMeasurements:     []UnitMeasurement{},
		ExcludedUnits:        []ExcludedUnit{},
		Cohorts:              []CohortSummary{},
		Comparisons:          []ArmComparison{},
		BaselineCoverage: CoverageReport{
			TotalUnitsInput:    len(ds.Units),
			ExclusionsByReason: map[string]int{},
			UnitsByArm:         map[Arm]int{},
			UnitsByStratum:     map[string]int{},
		},
	}

	type indexedUnit struct {
		sortKey string
		unit    UnitInput
	}
	units := make([]indexedUnit, 0, len(ds.Units))
	seenUnits := map[string]struct{}{}
	for _, u := range ds.Units {
		if strings.TrimSpace(u.UnitID) == "" {
			return Report{}, errors.New("unit_id is required")
		}
		if strings.TrimSpace(u.Attempt) == "" {
			return Report{}, fmt.Errorf("unit %q: attempt is required", u.UnitID)
		}
		if err := validateCanonicalProject(u.Project); err != nil {
			return Report{}, fmt.Errorf("unit %q: %w", u.UnitID, err)
		}
		sk := canonicalUnitSortKey(u.UnitID, u.Project, u.Attempt)
		if _, dup := seenUnits[sk]; dup {
			return Report{}, fmt.Errorf("duplicate unit %q (%s/%s)", u.UnitID, u.Project, u.Attempt)
		}
		seenUnits[sk] = struct{}{}
		units = append(units, indexedUnit{sortKey: sk, unit: u})
	}
	sort.Slice(units, func(i, j int) bool { return units[i].sortKey < units[j].sortKey })

	includedOrdinal := 0
	excludedOrdinal := 0
	for _, item := range units {
		u := item.unit
		arm := normalizeArm(u.Arm)
		stratum := u.Stratum.normalized()
		if u.Exclusion != nil {
			excludedOrdinal++
			reason := normalizeExclusionReason(u.Exclusion.Reason)
			stage := normalizeExclusionStage(u.Exclusion.Stage)
			report.ExcludedUnits = append(report.ExcludedUnits, ExcludedUnit{
				UnitKey: fmt.Sprintf("ex-%04d", excludedOrdinal),
				Arm:     arm,
				Stratum: stratum.Key(),
				Reason:  reason,
				Stage:   stage,
			})
			report.BaselineCoverage.ExcludedUnits++
			report.BaselineCoverage.ExclusionsByReason[reason]++
			continue
		}

		includedOrdinal++
		unitKey := fmt.Sprintf("u-%04d", includedOrdinal)
		m := replayUnit(unitKey, u, ds.ObservationWindow, report.ClassificationSource)
		report.UnitMeasurements = append(report.UnitMeasurements, m)
		report.BaselineCoverage.IncludedUnits++
		report.BaselineCoverage.UnitsByArm[m.Arm]++
		report.BaselineCoverage.UnitsByStratum[m.Stratum.Key()]++
		if m.Outcome == OutcomeUnknown {
			report.BaselineCoverage.UnitsWithUnknownOut++
		}
		if _, ok := unitTotalTokens(m); !ok {
			report.BaselineCoverage.UnitsWithMissingCost++
		}
		if m.DataQuality.ContradictoryEvidence > 0 || m.DataQuality.MissingVersionConflicts > 0 || m.DataQuality.RevisionMismatches > 0 {
			report.BaselineCoverage.UnitsWithConflicts++
		}
		if m.Measures.RequiredGates.Unverified > 0 {
			report.BaselineCoverage.UnitsWithUnverGates++
		}
		if m.DataQuality.MembershipUnknown {
			report.BaselineCoverage.UnitsWithUnknownMem++
		}
		if u.MetadataExpired {
			report.BaselineCoverage.MetadataExpiredUnits++
		}
	}

	// Stage 6: One final allowlist & cohort-size suppression layer enforced
	// uniformly across cohorts, distribution stats, and arm comparisons.
	report.Cohorts, report.BaselineCoverage.SuppressedCohorts = buildCohorts(report.UnitMeasurements, minCohortSize)
	report.Comparisons = []ArmComparison{
		compareArms(report.UnitMeasurements, ArmA, ArmB, minCohortSize),
		compareArms(report.UnitMeasurements, ArmA, ArmC, minCohortSize),
	}
	return report, nil
}

func canonicalUnitSortKey(unitID, project, attempt string) string {
	return strings.TrimSpace(unitID) + "\x00" + strings.TrimSpace(project) + "\x00" + strings.TrimSpace(attempt)
}

func buildCohorts(units []UnitMeasurement, minCohortSize int) ([]CohortSummary, int) {
	type cohortKey struct {
		arm     Arm
		stratum string
	}
	grouped := map[cohortKey][]UnitMeasurement{}
	keys := []cohortKey{}
	for _, u := range units {
		k := cohortKey{arm: u.Arm, stratum: u.Stratum.Key()}
		if _, ok := grouped[k]; !ok {
			keys = append(keys, k)
		}
		grouped[k] = append(grouped[k], u)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].arm != keys[j].arm {
			return keys[i].arm < keys[j].arm
		}
		return keys[i].stratum < keys[j].stratum
	})

	out := make([]CohortSummary, 0, len(keys))
	suppressedCount := 0
	for _, k := range keys {
		members := grouped[k]
		summary := CohortSummary{
			Arm:       k.arm,
			Stratum:   members[0].Stratum,
			UnitCount: len(members),
		}
		if len(members) < minCohortSize {
			summary.Suppressed = true
			suppressedCount++
			out = append(out, summary)
			continue
		}

		outcomeCounts := map[ReleaseOutcome]int{}
		var (
			relTimes   []float64
			actWaits   []float64
			actIdles   []float64
			relays     []float64
			duplicates []float64
			wakes      []float64
			tokens     []float64
			gMissed    int
			gUnver     int
			gReq       int
			hMissed    int
			hUnver     int
			hReq       int
		)
		for _, m := range members {
			outcomeCounts[m.Outcome]++
			if m.Measures.ReleaseTimeSeconds.Known && m.Measures.ReleaseTimeSeconds.Seconds != nil {
				relTimes = append(relTimes, *m.Measures.ReleaseTimeSeconds.Seconds)
			}
			if m.Measures.ActionableWaitSeconds.Known && m.Measures.ActionableWaitSeconds.Seconds != nil {
				actWaits = append(actWaits, *m.Measures.ActionableWaitSeconds.Seconds)
			}
			if m.Measures.ActionableIdleSeconds.Known && m.Measures.ActionableIdleSeconds.Seconds != nil {
				actIdles = append(actIdles, *m.Measures.ActionableIdleSeconds.Seconds)
			}
			if m.Measures.CoordinatorRelays.Known && m.Measures.CoordinatorRelays.Value != nil {
				relays = append(relays, float64(*m.Measures.CoordinatorRelays.Value))
			}
			if m.Measures.DuplicateExclusiveStarts.Known && m.Measures.DuplicateExclusiveStarts.Value != nil {
				duplicates = append(duplicates, float64(*m.Measures.DuplicateExclusiveStarts.Value))
			}
			if m.Measures.WakesTotal.Known && m.Measures.WakesTotal.Value != nil {
				wakes = append(wakes, float64(*m.Measures.WakesTotal.Value))
			}
			if tot, ok := unitTotalTokens(m); ok {
				tokens = append(tokens, tot)
			}
			gMissed += m.Measures.RequiredGates.Missed
			gUnver += m.Measures.RequiredGates.Unverified
			gReq += m.Measures.RequiredGates.RequiredTotal
			hMissed += m.Measures.RequiredHandoff.Missed
			hUnver += m.Measures.RequiredHandoff.Unverified
			hReq += m.Measures.RequiredHandoff.RequiredTotal
		}
		n := len(members)
		summary.OutcomeCounts = outcomeCounts
		relDist := summarizeDist(relTimes, n, minCohortSize)
		waitDist := summarizeDist(actWaits, n, minCohortSize)
		idleDist := summarizeDist(actIdles, n, minCohortSize)
		relayDist := summarizeDist(relays, n, minCohortSize)
		dupDist := summarizeDist(duplicates, n, minCohortSize)
		wakeDist := summarizeDist(wakes, n, minCohortSize)
		tokDist := summarizeDist(tokens, n, minCohortSize)
		summary.ReleaseTimeSec = &relDist
		summary.ActionableWait = &waitDist
		summary.ActionableIdle = &idleDist
		summary.Relays = &relayDist
		summary.Duplicates = &dupDist
		summary.WakesTotal = &wakeDist
		summary.TotalTokens = &tokDist
		summary.GatesMissed = intPtr(gMissed)
		summary.GatesUnverify = intPtr(gUnver)
		summary.GatesRequired = intPtr(gReq)
		summary.HandoffMissed = intPtr(hMissed)
		summary.HandoffUnver = intPtr(hUnver)
		summary.HandoffReq = intPtr(hReq)
		out = append(out, summary)
	}
	return out, suppressedCount
}

// unitTotalTokens returns the sum of input+output+cache tokens ONLY when all
// three disjoint categories are fully observed with zero missing records.
func unitTotalTokens(m UnitMeasurement) (float64, bool) {
	in := m.Measures.InputTokens
	out := m.Measures.OutputTokens
	cache := m.Measures.CacheTokens
	if in.Total == nil || out.Total == nil || cache.Total == nil {
		return 0, false
	}
	if in.ObservedCount == 0 || out.ObservedCount == 0 || cache.ObservedCount == 0 {
		return 0, false
	}
	if in.MissingCount > 0 || out.MissingCount > 0 || cache.MissingCount > 0 {
		return 0, false
	}
	return float64(*in.Total + *out.Total + *cache.Total), true
}

func summarizeDist(values []float64, eligible int, minCohortSize int) DistributionSummary {
	ds := DistributionSummary{
		ObservedCount: len(values),
		EligibleCount: eligible,
		MissingCount:  eligible - len(values),
	}
	if ds.MissingCount < 0 {
		ds.MissingCount = 0
	}
	if len(values) == 0 || len(values) < minCohortSize {
		return ds
	}
	cp := append([]float64(nil), values...)
	slices.Sort(cp)
	var sum float64
	for _, v := range cp {
		sum += v
	}
	mean := sum / float64(len(cp))
	q1 := quantile(cp, 0.25)
	med := quantile(cp, 0.50)
	q3 := quantile(cp, 0.75)
	iqr := q3 - q1
	ds.Mean = &mean
	ds.Q1 = &q1
	ds.Median = &med
	ds.Q3 = &q3
	ds.IQR = &iqr
	return ds
}

func quantile(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 1 {
		return sorted[0]
	}
	pos := p * float64(n-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	frac := pos - float64(lo)
	return sorted[lo]*(1-frac) + sorted[hi]*frac
}

// compareArms applies the same minCohortSize suppression rule as buildCohorts:
// any stratum where either arm has fewer than minCohortSize units (or any
// metric whose observed sample in either arm within a stratum is below
// minCohortSize) is suppressed so small/identifying unit values are never
// leaked via comparison means.
func compareArms(units []UnitMeasurement, baseline, treatment Arm, minCohortSize int) ArmComparison {
	comp := ArmComparison{
		BaselineArm:  baseline,
		TreatmentArm: treatment,
		SharedStrata: []string{},
		Metrics:      []MetricComparison{},
	}

	byStratumBase := map[string][]UnitMeasurement{}
	byStratumTreat := map[string][]UnitMeasurement{}
	allStrata := map[string]struct{}{}
	unverifiedGates := 0
	unknownMembership := 0
	conflictUnits := 0
	for _, u := range units {
		sk := u.Stratum.Key()
		switch u.Arm {
		case baseline:
			byStratumBase[sk] = append(byStratumBase[sk], u)
			allStrata[sk] = struct{}{}
		case treatment:
			byStratumTreat[sk] = append(byStratumTreat[sk], u)
			allStrata[sk] = struct{}{}
		default:
			continue
		}
		if u.Measures.RequiredGates.Unverified > 0 {
			unverifiedGates++
		}
		if u.DataQuality.MembershipUnknown {
			unknownMembership++
		}
		if u.DataQuality.ContradictoryEvidence > 0 || u.DataQuality.MissingVersionConflicts > 0 || u.DataQuality.RevisionMismatches > 0 {
			conflictUnits++
		}
	}

	sortedStrata := make([]string, 0, len(allStrata))
	for s := range allStrata {
		sortedStrata = append(sortedStrata, s)
	}
	slices.Sort(sortedStrata)

	totalPooled := 0
	for _, s := range sortedStrata {
		nb := len(byStratumBase[s])
		nt := len(byStratumTreat[s])
		switch {
		case nb >= minCohortSize && nt >= minCohortSize:
			comp.SharedStrata = append(comp.SharedStrata, s)
			totalPooled += nb + nt
		case nb > 0 && nt > 0:
			comp.SuppressedStrata = append(comp.SuppressedStrata, s)
			comp.ExcludedStrata = append(comp.ExcludedStrata, s)
		default:
			comp.ExcludedStrata = append(comp.ExcludedStrata, s)
		}
	}

	if len(byStratumBase) == 0 {
		comp.Inconclusive = true
		comp.InconclusiveReasons = append(comp.InconclusiveReasons, fmt.Sprintf("missing baseline arm %s", baseline))
	}
	if len(byStratumTreat) == 0 {
		comp.Inconclusive = true
		comp.InconclusiveReasons = append(comp.InconclusiveReasons, fmt.Sprintf("missing treatment arm %s", treatment))
	}
	if len(comp.SuppressedStrata) > 0 {
		comp.Inconclusive = true
		comp.InconclusiveReasons = append(comp.InconclusiveReasons, fmt.Sprintf("%d shared stratum(s) suppressed below minimum cohort size (%d)", len(comp.SuppressedStrata), minCohortSize))
	}
	if len(comp.SharedStrata) == 0 {
		comp.Inconclusive = true
		comp.InconclusiveReasons = append(comp.InconclusiveReasons, "no unsuppressed shared strata between arms")
	}
	if unverifiedGates > 0 {
		comp.Inconclusive = true
		comp.InconclusiveReasons = append(comp.InconclusiveReasons, fmt.Sprintf("%d unit(s) have unverified required gates", unverifiedGates))
	}
	if unknownMembership > 0 {
		comp.Inconclusive = true
		comp.InconclusiveReasons = append(comp.InconclusiveReasons, fmt.Sprintf("%d unit(s) have unknown membership", unknownMembership))
	}
	if conflictUnits > 0 {
		comp.Inconclusive = true
		comp.InconclusiveReasons = append(comp.InconclusiveReasons, fmt.Sprintf("%d unit(s) have conflicting or revision-mismatched evidence", conflictUnits))
	}

	extractors := []struct {
		name string
		get  func(UnitMeasurement) (float64, bool)
	}{
		{"release_time_seconds", func(u UnitMeasurement) (float64, bool) {
			if !u.Measures.ReleaseTimeSeconds.Known || u.Measures.ReleaseTimeSeconds.Seconds == nil {
				return 0, false
			}
			return *u.Measures.ReleaseTimeSeconds.Seconds, true
		}},
		{"actionable_wait_seconds", func(u UnitMeasurement) (float64, bool) {
			if !u.Measures.ActionableWaitSeconds.Known || u.Measures.ActionableWaitSeconds.Seconds == nil {
				return 0, false
			}
			return *u.Measures.ActionableWaitSeconds.Seconds, true
		}},
		{"coordinator_relays", func(u UnitMeasurement) (float64, bool) {
			if !u.Measures.CoordinatorRelays.Known || u.Measures.CoordinatorRelays.Value == nil {
				return 0, false
			}
			return float64(*u.Measures.CoordinatorRelays.Value), true
		}},
		{"total_tokens", unitTotalTokens},
	}

	for _, ex := range extractors {
		mc := MetricComparison{Metric: ex.name}
		if len(comp.SharedStrata) == 0 || totalPooled == 0 {
			mc.Inconclusive = true
			if len(comp.SuppressedStrata) > 0 {
				mc.InconclusiveWhy = fmt.Sprintf("shared strata suppressed below minimum cohort size (%d)", minCohortSize)
			} else {
				mc.InconclusiveWhy = "no unsuppressed shared strata"
			}
			comp.Metrics = append(comp.Metrics, mc)
			continue
		}
		var (
			baseWeighted     float64
			treatWeighted    float64
			missingStrata    bool
			suppressedSample bool
			coverageGap      bool
		)
		for _, s := range comp.SharedStrata {
			bUnits := byStratumBase[s]
			tUnits := byStratumTreat[s]
			bMean, bObs := sliceMeanCount(bUnits, ex.get)
			tMean, tObs := sliceMeanCount(tUnits, ex.get)
			mc.BaselineObserved += bObs
			mc.BaselineEligible += len(bUnits)
			mc.TreatmentObserved += tObs
			mc.TreatmentEligible += len(tUnits)
			if bObs == 0 || tObs == 0 {
				missingStrata = true
				continue
			}
			if bObs < minCohortSize || tObs < minCohortSize {
				suppressedSample = true
				continue
			}
			if bObs < len(bUnits) || tObs < len(tUnits) {
				coverageGap = true
			}
			w := float64(len(bUnits)+len(tUnits)) / float64(totalPooled)
			baseWeighted += w * bMean
			treatWeighted += w * tMean
		}
		if missingStrata {
			mc.Inconclusive = true
			mc.InconclusiveWhy = "missing observed data in at least one shared stratum"
			comp.Metrics = append(comp.Metrics, mc)
			continue
		}
		if suppressedSample {
			mc.Inconclusive = true
			mc.InconclusiveWhy = fmt.Sprintf("observed sample below minimum cohort size (%d); values suppressed", minCohortSize)
			comp.Metrics = append(comp.Metrics, mc)
			continue
		}
		absDiff := treatWeighted - baseWeighted
		mc.BaselineMean = floatPtr(baseWeighted)
		mc.TreatmentMean = floatPtr(treatWeighted)
		mc.AbsoluteChange = floatPtr(absDiff)
		var reasons []string
		if baseWeighted == 0 {
			reasons = append(reasons, "zero baseline mean for relative change")
		} else {
			mc.RelativeChange = floatPtr(absDiff / baseWeighted)
		}
		if coverageGap {
			reasons = append(reasons, fmt.Sprintf("incomplete coverage (baseline %d/%d, treatment %d/%d)",
				mc.BaselineObserved, mc.BaselineEligible, mc.TreatmentObserved, mc.TreatmentEligible))
		}
		if comp.Inconclusive {
			reasons = append(reasons, comp.InconclusiveReasons...)
		}
		if len(reasons) > 0 {
			mc.Inconclusive = true
			mc.InconclusiveWhy = strings.Join(reasons, "; ")
		}
		comp.Metrics = append(comp.Metrics, mc)
	}
	return comp
}

func sliceMeanCount(units []UnitMeasurement, get func(UnitMeasurement) (float64, bool)) (float64, int) {
	var (
		sum float64
		n   int
	)
	for _, u := range units {
		if v, ok := get(u); ok {
			sum += v
			n++
		}
	}
	if n == 0 {
		return 0, 0
	}
	return sum / float64(n), n
}
