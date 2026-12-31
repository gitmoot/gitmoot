package boardreplay

import (
	"slices"
	"sort"
)

// RoleTimeAggregate aggregates exclusive role-time totals across a cohort,
// keeping working (executing), waiting on a named condition, blocked, queued,
// finished, actionable idle, and unknown strictly separate. Inactivity without
// positive availability + actionable work stays in unknown, never idle or working.
type RoleTimeAggregate struct {
	ObservedUnits        int      `json:"observed_units"`
	EligibleUnits        int      `json:"eligible_units"`
	MissingUnits         int      `json:"missing_units"`
	BlockedSeconds       *float64 `json:"blocked_seconds"`
	ExecutingSeconds     *float64 `json:"executing_seconds"`
	QueuedSeconds        *float64 `json:"queued_seconds"`
	ActionableIdleSec    *float64 `json:"actionable_idle_seconds"`
	WaitingOnCondSeconds *float64 `json:"waiting_on_condition_seconds"`
	FinishedSeconds      *float64 `json:"finished_seconds"`
	UnknownSeconds       *float64 `json:"unknown_seconds"`
}

// WakeAggregate summarizes cohort wake volume, cause, and actionability with
// explicit coverage denominators (missing != 0).
type WakeAggregate struct {
	ObservedUnits    int                        `json:"observed_units"`
	EligibleUnits    int                        `json:"eligible_units"`
	MissingUnits     int                        `json:"missing_units"`
	Total            DistributionSummary        `json:"total"`
	ByClassification map[WakeClassification]int `json:"by_classification,omitempty"`
	ByCause          map[string]int             `json:"by_cause,omitempty"`
}

// CostAggregate summarizes disjoint coordination cost dimensions across a cohort.
// Every metric keeps nil stats when observed count < MinCohortSize or unobserved.
type CostAggregate struct {
	InputTokens       DistributionSummary `json:"input_tokens"`
	OutputTokens      DistributionSummary `json:"output_tokens"`
	CacheTokens       DistributionSummary `json:"cache_tokens"`
	RunnerSeconds     DistributionSummary `json:"runner_seconds"`
	OperatorMinutes   DistributionSummary `json:"operator_minutes"`
	DeliveryBytes     DistributionSummary `json:"delivery_bytes"`
	DeliveryLatencyMs DistributionSummary `json:"delivery_latency_ms"`
}

// ActivityOverheadBand reports aggregate delivery bytes and latency with the
// optional observer disabled vs enabled within one activity band (empty, normal,
// burst, or unknown). Delta means are nil unless both off and on have at least
// MinCohortSize observed samples.
type ActivityOverheadBand struct {
	ActivityBand       string               `json:"activity_band"`
	UnitCount          int                  `json:"unit_count,omitempty"`
	Suppressed         bool                 `json:"suppressed"`
	SuppressionReason  string               `json:"suppression_reason,omitempty"`
	ObserverOffBytes   *DistributionSummary `json:"observer_off_bytes,omitempty"`
	ObserverOnBytes    *DistributionSummary `json:"observer_on_bytes,omitempty"`
	ObserverOffLatency *DistributionSummary `json:"observer_off_latency_ms,omitempty"`
	ObserverOnLatency  *DistributionSummary `json:"observer_on_latency_ms,omitempty"`
	BytesDeltaMean     *float64             `json:"bytes_delta_mean"`
	LatencyMsDeltaMean *float64             `json:"latency_ms_delta_mean"`
}

// CohortMetrics extends CohortSummary with aggregated role-time states, wake
// causes/classifications, disjoint cost metrics, and classification provenance
// while enforcing MinCohortSize suppression.
type CohortMetrics struct {
	CohortSummary
	SuppressionReason        string             `json:"suppression_reason,omitempty"`
	RoleTime                 *RoleTimeAggregate `json:"role_time,omitempty"`
	Wakes                    *WakeAggregate     `json:"wakes,omitempty"`
	Costs                    *CostAggregate     `json:"costs,omitempty"`
	ClassificationProvenance map[string]int     `json:"classification_provenance,omitempty"`
}

// MetricsSummary is the deterministic, cohort-level aggregation derived from
// sanitized UnitMeasurement records (either directly from Replay or from closed
// frozen measurement records that outlive raw board expiry).
type MetricsSummary struct {
	ContractVersion          string                 `json:"contract_version"`
	MinCohortSize            int                    `json:"min_cohort_size"`
	Cohorts                  []CohortMetrics        `json:"cohorts"`
	Comparisons              []ArmComparison        `json:"comparisons"`
	ObserverOverhead         []ActivityOverheadBand `json:"observer_overhead"`
	ClassificationProvenance map[string]int         `json:"classification_provenance"`
	SuppressedCohorts        int                    `json:"suppressed_cohorts"`
}

// AggregateMetrics computes cohort-level metrics, arm comparisons (B vs A and
// C vs A only, never mixing shadow with live arms), and observer on/off overhead
// from sanitized UnitMeasurement records with identical baseline parity to Replay.
func AggregateMetrics(units []UnitMeasurement, minCohortSize int) MetricsSummary {
	if minCohortSize < DefaultMinCohortSize {
		minCohortSize = DefaultMinCohortSize
	}
	baseCohorts, _ := buildCohorts(units, minCohortSize)

	type cohortKey struct {
		arm     Arm
		stratum string
	}
	grouped := map[cohortKey][]UnitMeasurement{}
	for _, u := range units {
		k := cohortKey{arm: normalizeArm(u.Arm), stratum: u.Stratum.Key()}
		grouped[k] = append(grouped[k], u)
	}

	cohorts := make([]CohortMetrics, 0, len(baseCohorts))
	for _, base := range baseCohorts {
		k := cohortKey{arm: base.Arm, stratum: base.Stratum.Key()}
		members := grouped[k]
		cm := CohortMetrics{CohortSummary: base}
		if base.Suppressed {
			cm.SuppressionReason = "small_cohort"
			cohorts = append(cohorts, cm)
			continue
		}
		rt := aggregateRoleTime(members, minCohortSize)
		wakes := aggregateWakes(members, minCohortSize)
		costs := aggregateCosts(members, minCohortSize)
		cm.RoleTime = &rt
		cm.Wakes = &wakes
		cm.Costs = &costs
		cm.ClassificationProvenance = countClassificationSources(members)
		cohorts = append(cohorts, cm)
	}

	// Complementary suppression: ensure that whenever any cohort is suppressed,
	// the combined pool of hidden units across suppressed cohorts is at least
	// minCohortSize (both within each arm and across the whole feed) so
	// arithmetic subtraction against totals can never isolate < minCohortSize units.
	applyComplementaryCohortSuppression(cohorts, minCohortSize)

	suppressedCount := 0
	for _, c := range cohorts {
		if c.Suppressed {
			suppressedCount++
		}
	}

	overhead := buildObserverOverhead(units, minCohortSize)
	applyComplementaryOverheadSuppression(overhead, minCohortSize)

	return MetricsSummary{
		ContractVersion:          ContractVersion,
		MinCohortSize:            minCohortSize,
		Cohorts:                  cohorts,
		Comparisons:              []ArmComparison{compareArms(units, ArmA, ArmB, minCohortSize), compareArms(units, ArmA, ArmC, minCohortSize)},
		ObserverOverhead:         overhead,
		ClassificationProvenance: countClassificationSources(units),
		SuppressedCohorts:        suppressedCount,
	}
}

func aggregateRoleTime(members []UnitMeasurement, minCohortSize int) RoleTimeAggregate {
	rt := RoleTimeAggregate{EligibleUnits: len(members)}
	var blocked, executing, queued, idle, waiting, finished, unknown float64
	for _, m := range members {
		if len(m.Measures.ExclusiveRoleSeconds) == 0 && !m.Measures.ActionableIdleSeconds.Known {
			rt.MissingUnits++
			continue
		}
		rt.ObservedUnits++
		blocked += m.Measures.ExclusiveRoleSeconds[RoleStateBlocked]
		executing += m.Measures.ExclusiveRoleSeconds[RoleStateExecuting]
		queued += m.Measures.ExclusiveRoleSeconds[RoleStateQueued]
		idle += m.Measures.ExclusiveRoleSeconds[RoleStateActionableIdle]
		waiting += m.Measures.ExclusiveRoleSeconds[RoleStateWaitingOnCondition]
		finished += m.Measures.ExclusiveRoleSeconds[RoleStateFinished]
		unknown += m.Measures.ExclusiveRoleSeconds[RoleStateUnknown]
	}
	if rt.ObservedUnits >= minCohortSize {
		rt.BlockedSeconds = floatPtr(blocked)
		rt.ExecutingSeconds = floatPtr(executing)
		rt.QueuedSeconds = floatPtr(queued)
		rt.ActionableIdleSec = floatPtr(idle)
		rt.WaitingOnCondSeconds = floatPtr(waiting)
		rt.FinishedSeconds = floatPtr(finished)
		rt.UnknownSeconds = floatPtr(unknown)
	}
	return rt
}

func aggregateWakes(members []UnitMeasurement, minCohortSize int) WakeAggregate {
	wa := WakeAggregate{EligibleUnits: len(members)}
	var totals []float64
	byClass := map[WakeClassification]int{
		WakeActionable: 0,
		WakeRedundant:  0,
		WakeIncorrect:  0,
		WakeUnknown:    0,
	}
	byCause := map[string]int{}
	for _, m := range members {
		if !m.Measures.WakesTotal.Known || m.Measures.WakesTotal.Value == nil {
			wa.MissingUnits++
			continue
		}
		wa.ObservedUnits++
		totals = append(totals, float64(*m.Measures.WakesTotal.Value))
		for cls, cnt := range m.Measures.WakesByClass {
			byClass[normalizeWakeClass(cls)] += cnt
		}
		for cause, cnt := range m.Measures.WakesByCause {
			if cnt > 0 {
				byCause[normalizeWakeCause(cause)] += cnt
			}
		}
	}
	wa.Total = summarizeDist(totals, len(members), minCohortSize)
	if wa.ObservedUnits >= minCohortSize {
		wa.ByClassification = byClass
		if len(byCause) > 0 {
			wa.ByCause = byCause
		}
	}
	return wa
}

func aggregateCosts(members []UnitMeasurement, minCohortSize int) CostAggregate {
	n := len(members)
	var inTok, outTok, cacheTok, runnerSec, opMin, delBytes, delLat []float64
	for _, m := range members {
		if m.Measures.InputTokens.Total != nil {
			inTok = append(inTok, float64(*m.Measures.InputTokens.Total))
		}
		if m.Measures.OutputTokens.Total != nil {
			outTok = append(outTok, float64(*m.Measures.OutputTokens.Total))
		}
		if m.Measures.CacheTokens.Total != nil {
			cacheTok = append(cacheTok, float64(*m.Measures.CacheTokens.Total))
		}
		if m.Measures.RunnerSeconds.Total != nil {
			runnerSec = append(runnerSec, *m.Measures.RunnerSeconds.Total)
		}
		if m.Measures.OperatorMinutes.Total != nil {
			opMin = append(opMin, *m.Measures.OperatorMinutes.Total)
		}
		if m.Measures.DeliveryBytes.Total != nil {
			delBytes = append(delBytes, float64(*m.Measures.DeliveryBytes.Total))
		}
		if m.Measures.DeliveryLatencyMs.Total != nil {
			delLat = append(delLat, *m.Measures.DeliveryLatencyMs.Total)
		}
	}
	return CostAggregate{
		InputTokens:       summarizeDist(inTok, n, minCohortSize),
		OutputTokens:      summarizeDist(outTok, n, minCohortSize),
		CacheTokens:       summarizeDist(cacheTok, n, minCohortSize),
		RunnerSeconds:     summarizeDist(runnerSec, n, minCohortSize),
		OperatorMinutes:   summarizeDist(opMin, n, minCohortSize),
		DeliveryBytes:     summarizeDist(delBytes, n, minCohortSize),
		DeliveryLatencyMs: summarizeDist(delLat, n, minCohortSize),
	}
}

func buildObserverOverhead(units []UnitMeasurement, minCohortSize int) []ActivityOverheadBand {
	byBand := map[string][]UnitMeasurement{}
	var bands []string
	for _, u := range units {
		b := normalizeActivityBand(u.WorkloadMode)
		if _, ok := byBand[b]; !ok {
			bands = append(bands, b)
		}
		byBand[b] = append(byBand[b], u)
	}
	bandOrder := map[string]int{"empty": 0, "normal": 1, "burst": 2, "unknown": 3}
	sort.Slice(bands, func(i, j int) bool {
		if bandOrder[bands[i]] != bandOrder[bands[j]] {
			return bandOrder[bands[i]] < bandOrder[bands[j]]
		}
		return bands[i] < bands[j]
	})

	out := make([]ActivityOverheadBand, 0, len(bands))
	for _, b := range bands {
		members := byBand[b]
		row := ActivityOverheadBand{
			ActivityBand: b,
			UnitCount:    len(members),
		}
		if len(members) < minCohortSize {
			row.Suppressed = true
			row.SuppressionReason = "small_cohort"
			out = append(out, row)
			continue
		}
		var offBytes, onBytes, offLat, onLat []float64
		for _, m := range members {
			if m.Measures.DeliveryBytesObserverOff.Total != nil {
				offBytes = append(offBytes, float64(*m.Measures.DeliveryBytesObserverOff.Total))
			}
			if m.Measures.DeliveryBytesObserverOn.Total != nil {
				onBytes = append(onBytes, float64(*m.Measures.DeliveryBytesObserverOn.Total))
			}
			if m.Measures.DeliveryLatencyMsObserverOff.Total != nil {
				offLat = append(offLat, *m.Measures.DeliveryLatencyMsObserverOff.Total)
			}
			if m.Measures.DeliveryLatencyMsObserverOn.Total != nil {
				onLat = append(onLat, *m.Measures.DeliveryLatencyMsObserverOn.Total)
			}
		}
		n := len(members)
		offBDist := summarizeDist(offBytes, n, minCohortSize)
		onBDist := summarizeDist(onBytes, n, minCohortSize)
		offLDist := summarizeDist(offLat, n, minCohortSize)
		onLDist := summarizeDist(onLat, n, minCohortSize)
		row.ObserverOffBytes = &offBDist
		row.ObserverOnBytes = &onBDist
		row.ObserverOffLatency = &offLDist
		row.ObserverOnLatency = &onLDist
		if offBDist.Mean != nil && onBDist.Mean != nil {
			delta := *onBDist.Mean - *offBDist.Mean
			row.BytesDeltaMean = &delta
		}
		if offLDist.Mean != nil && onLDist.Mean != nil {
			delta := *onLDist.Mean - *offLDist.Mean
			row.LatencyMsDeltaMean = &delta
		}
		out = append(out, row)
	}
	return out
}

func countClassificationSources(units []UnitMeasurement) map[string]int {
	out := map[string]int{}
	for _, u := range units {
		src := normalizeClassificationSource(u.ClassificationSource)
		out[src]++
	}
	return out
}

func applyComplementaryCohortSuppression(cohorts []CohortMetrics, minCohortSize int) {
	origCounts := make([]int, len(cohorts))
	for i := range cohorts {
		origCounts[i] = cohorts[i].UnitCount
	}
	// First enforce per-arm complementary suppression (within each arm, if any
	// stratum is suppressed and total hidden units in that arm < minCohortSize,
	// suppress the smallest unsuppressed sibling(s) until hidden >= minCohortSize).
	byArm := map[Arm][]int{}
	for i := range cohorts {
		byArm[cohorts[i].Arm] = append(byArm[cohorts[i].Arm], i)
	}
	for _, idxs := range byArm {
		enforceComplementaryPool(idxs, func(i int) bool { return cohorts[i].Suppressed }, func(i int) int { return origCounts[i] }, func(i int) {
			cohorts[i].Suppressed = true
			cohorts[i].SuppressionReason = "complementary_suppression"
		}, minCohortSize)
	}
	// Then enforce feed-wide complementary suppression so subtracting all
	// unsuppressed cohorts from EligibleUnits can never isolate < minCohortSize units.
	all := make([]int, len(cohorts))
	for i := range cohorts {
		all[i] = i
	}
	enforceComplementaryPool(all, func(i int) bool { return cohorts[i].Suppressed }, func(i int) int { return origCounts[i] }, func(i int) {
		cohorts[i].Suppressed = true
		cohorts[i].SuppressionReason = "complementary_suppression"
	}, minCohortSize)

	for i := range cohorts {
		if cohorts[i].Suppressed {
			clearCohortMetrics(&cohorts[i], cohorts[i].SuppressionReason)
		}
	}
}

func enforceComplementaryPool(idxs []int, isSuppressed func(int) bool, countOf func(int) int, suppress func(int), minCohortSize int) {
	if len(idxs) < 2 {
		return
	}
	hiddenCount := 0
	hiddenCells := 0
	var unsuppressed []int
	for _, idx := range idxs {
		if isSuppressed(idx) {
			hiddenCells++
			hiddenCount += countOf(idx)
		} else {
			unsuppressed = append(unsuppressed, idx)
		}
	}
	if hiddenCells == 0 || len(unsuppressed) == 0 {
		return
	}
	sort.Slice(unsuppressed, func(i, j int) bool {
		ci, cj := countOf(unsuppressed[i]), countOf(unsuppressed[j])
		if ci != cj {
			return ci < cj
		}
		return unsuppressed[i] < unsuppressed[j]
	})
	for _, idx := range unsuppressed {
		if hiddenCells >= 2 && hiddenCount >= minCohortSize {
			break
		}
		hiddenCount += countOf(idx)
		hiddenCells++
		suppress(idx)
	}
}

func clearCohortMetrics(c *CohortMetrics, reason string) {
	if reason == "" {
		reason = "small_cohort"
	}
	c.Suppressed = true
	c.SuppressionReason = reason
	c.UnitCount = 0
	c.OutcomeCounts = nil
	c.ReleaseTimeSec = nil
	c.ActionableWait = nil
	c.ActionableIdle = nil
	c.Relays = nil
	c.Duplicates = nil
	c.WakesTotal = nil
	c.TotalTokens = nil
	c.GatesMissed = nil
	c.GatesUnverify = nil
	c.GatesRequired = nil
	c.HandoffMissed = nil
	c.HandoffUnver = nil
	c.HandoffReq = nil
	c.RoleTime = nil
	c.Wakes = nil
	c.Costs = nil
	c.ClassificationProvenance = nil
}

func applyComplementaryOverheadSuppression(bands []ActivityOverheadBand, minCohortSize int) {
	origCounts := make([]int, len(bands))
	for i := range bands {
		origCounts[i] = bands[i].UnitCount
	}
	all := make([]int, len(bands))
	for i := range bands {
		all[i] = i
	}
	enforceComplementaryPool(all, func(i int) bool { return bands[i].Suppressed }, func(i int) int { return origCounts[i] }, func(i int) {
		bands[i] = ActivityOverheadBand{
			ActivityBand:      bands[i].ActivityBand,
			Suppressed:        true,
			SuppressionReason: "complementary_suppression",
		}
	}, minCohortSize)
	for i := range bands {
		if bands[i].Suppressed {
			bands[i].UnitCount = 0
		}
	}
}

func cloneStringIntMap(in map[string]int) map[string]int {
	if in == nil {
		return nil
	}
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneStrings(in []string) []string {
	return slices.Clone(in)
}
