package boardreplay

import (
	"sort"
)

// RoleTimeStateMetric tracks one exclusive role-time state across a cohort
// using its matching stream-coverage Known flag so uncovered states remain nil
// (missing != 0).
type RoleTimeStateMetric struct {
	ObservedCount int      `json:"observed_count"`
	EligibleCount int      `json:"eligible_count"`
	MissingCount  int      `json:"missing_count"`
	TotalSeconds  *float64 `json:"total_seconds"`
}

// RoleTimeAggregate aggregates exclusive role-time totals per state across a
// cohort, keeping working (executing), waiting on a named condition, blocked,
// queued, finished, actionable idle, and unknown strictly separate with
// per-state coverage denominators.
type RoleTimeAggregate struct {
	Blocked            RoleTimeStateMetric `json:"blocked"`
	Executing          RoleTimeStateMetric `json:"executing"`
	Queued             RoleTimeStateMetric `json:"queued"`
	ActionableIdle     RoleTimeStateMetric `json:"actionable_idle"`
	WaitingOnCondition RoleTimeStateMetric `json:"waiting_on_condition"`
	Finished           RoleTimeStateMetric `json:"finished"`
	Unknown            RoleTimeStateMetric `json:"unknown"`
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

// CostAggregate summarizes disjoint coordination cost dimensions across a
// cohort. Only units with complete observations (MissingCount == 0) count as
// observed; partial or missing cost records remain counted as missing.
type CostAggregate struct {
	InputTokens       DistributionSummary `json:"input_tokens"`
	OutputTokens      DistributionSummary `json:"output_tokens"`
	CacheTokens       DistributionSummary `json:"cache_tokens"`
	RunnerSeconds     DistributionSummary `json:"runner_seconds"`
	OperatorMinutes   DistributionSummary `json:"operator_minutes"`
	DeliveryBytes     DistributionSummary `json:"delivery_bytes"`
	DeliveryLatencyMs DistributionSummary `json:"delivery_latency_ms"`
}

// ObserverDistribution is a non-invertible aggregate distribution for external
// observer export. At minCohortSize <= ObservedCount < 2*minCohortSize (e.g.
// n = 3..5), only Mean is emitted so small cohorts cannot be algebraically
// inverted via quartiles/median. Median and IQR width are emitted only once
// ObservedCount >= 2*minCohortSize; individual Q1 and Q3 are never emitted.
type ObserverDistribution struct {
	ObservedCount int      `json:"observed_count"`
	EligibleCount int      `json:"eligible_count"`
	MissingCount  int      `json:"missing_count"`
	Mean          *float64 `json:"mean"`
	Median        *float64 `json:"median,omitempty"`
	IQR           *float64 `json:"iqr,omitempty"`
}

// CellObserverOverhead compares observer-disabled vs observer-enabled delivery
// bytes and latency STRICTLY WITHIN a single live (arm, stratum, activity_band)
// cell (never mixing shadow with live or pooling across arms/strata). Both
// observer-off and observer-on groups must have >= minCohortSize complete
// observations (and any unlabeled remainder must be 0 or >= minCohortSize)
// before stats or deltas are emitted.
type CellObserverOverhead struct {
	Suppressed         bool                  `json:"suppressed"`
	SuppressionReason  string                `json:"suppression_reason,omitempty"`
	Inconclusive       bool                  `json:"inconclusive"`
	InconclusiveReason string                `json:"inconclusive_reason,omitempty"`
	ObserverOffBytes   *ObserverDistribution `json:"observer_off_bytes,omitempty"`
	ObserverOnBytes    *ObserverDistribution `json:"observer_on_bytes,omitempty"`
	ObserverOffLatency *ObserverDistribution `json:"observer_off_latency_ms,omitempty"`
	ObserverOnLatency  *ObserverDistribution `json:"observer_on_latency_ms,omitempty"`
	BytesDeltaMean     *float64              `json:"bytes_delta_mean"`
	LatencyMsDeltaMean *float64              `json:"latency_ms_delta_mean"`
}

// CohortMetrics extends CohortSummary with aggregated per-state role-time,
// wake causes/classifications, complete-only disjoint cost metrics, and
// classification provenance while enforcing MinCohortSize suppression.
type CohortMetrics struct {
	CohortSummary
	SuppressionReason        string             `json:"suppression_reason,omitempty"`
	RoleTime                 *RoleTimeAggregate `json:"role_time,omitempty"`
	Wakes                    *WakeAggregate     `json:"wakes,omitempty"`
	Costs                    *CostAggregate     `json:"costs,omitempty"`
	ClassificationProvenance map[string]int     `json:"classification_provenance,omitempty"`
}

// MetricsSummary is the deterministic, cohort-level aggregation derived from
// sanitized UnitMeasurement records (offline analysis summary, preserving exact
// baseline parity with Replay on Cohorts and Comparisons).
type MetricsSummary struct {
	ContractVersion          string          `json:"contract_version"`
	MinCohortSize            int             `json:"min_cohort_size"`
	Cohorts                  []CohortMetrics `json:"cohorts"`
	Comparisons              []ArmComparison `json:"comparisons"`
	ClassificationProvenance map[string]int  `json:"classification_provenance"`
	SuppressedCohorts        int             `json:"suppressed_cohorts"`
}

type cohortKey struct {
	arm     Arm
	stratum string
}

// AggregateMetrics computes cohort-level metrics and arm comparisons (B vs A
// and C vs A only, never mixing shadow with live arms) from sanitized
// UnitMeasurement records with baseline parity to Replay. Any cohort hidden by
// small-cohort or complementary suppression is excluded from arm comparisons.
func AggregateMetrics(units []UnitMeasurement, minCohortSize int) MetricsSummary {
	if minCohortSize < DefaultMinCohortSize {
		minCohortSize = DefaultMinCohortSize
	}
	baseCohorts, _ := buildCohorts(units, minCohortSize)

	grouped := map[cohortKey][]UnitMeasurement{}
	for _, u := range units {
		k := cohortKey{arm: normalizeArm(u.Arm), stratum: u.Stratum.Key()}
		grouped[k] = append(grouped[k], u)
	}

	cohorts := make([]CohortMetrics, 0, len(baseCohorts))
	for _, base := range baseCohorts {
		k := cohortKey{arm: base.Arm, stratum: base.Stratum.Key()}
		members := grouped[k]
		if base.Suppressed {
			cohorts = append(cohorts, suppressedCohortMetrics(base.Arm, base.Stratum, base.UnitCount, "small_cohort"))
			continue
		}
		rt := aggregateRoleTime(members, minCohortSize)
		wakes := aggregateWakes(members, minCohortSize)
		costs := aggregateCosts(members, minCohortSize)
		cohorts = append(cohorts, CohortMetrics{
			CohortSummary:            base,
			RoleTime:                 &rt,
			Wakes:                    &wakes,
			Costs:                    &costs,
			ClassificationProvenance: countClassificationSources(members),
		})
	}

	applyComplementaryCohortSuppression(cohorts, minCohortSize)

	suppressedKeys := map[cohortKey]bool{}
	suppressedCount := 0
	for _, c := range cohorts {
		if c.Suppressed {
			suppressedCount++
			suppressedKeys[cohortKey{arm: c.Arm, stratum: c.Stratum.Key()}] = true
		}
	}

	// Exclude any unit whose cohort was hidden by small-cohort or complementary
	// suppression so arm comparisons never republish hidden cohorts.
	visibleUnits := make([]UnitMeasurement, 0, len(units))
	for _, u := range units {
		k := cohortKey{arm: normalizeArm(u.Arm), stratum: u.Stratum.Key()}
		if !suppressedKeys[k] {
			visibleUnits = append(visibleUnits, u)
		}
	}

	return MetricsSummary{
		ContractVersion:          ContractVersion,
		MinCohortSize:            minCohortSize,
		Cohorts:                  cohorts,
		Comparisons:              []ArmComparison{compareArms(visibleUnits, ArmA, ArmB, minCohortSize), compareArms(visibleUnits, ArmA, ArmC, minCohortSize)},
		ClassificationProvenance: countClassificationSources(units),
		SuppressedCohorts:        suppressedCount,
	}
}

func suppressedCohortMetrics(arm Arm, stratum Stratum, origCount int, reason string) CohortMetrics {
	if reason == "" {
		reason = "small_cohort"
	}
	return CohortMetrics{
		CohortSummary: CohortSummary{
			Arm:        arm,
			Stratum:    stratum,
			UnitCount:  origCount,
			Suppressed: true,
		},
		SuppressionReason: reason,
	}
}

func aggregateRoleTime(members []UnitMeasurement, minCohortSize int) RoleTimeAggregate {
	stateMetric := func(state RoleTimeState, isKnown func(UnitMeasurement) bool) RoleTimeStateMetric {
		out := RoleTimeStateMetric{EligibleCount: len(members)}
		var sum float64
		for _, m := range members {
			if !isKnown(m) {
				out.MissingCount++
				continue
			}
			out.ObservedCount++
			sum += m.Measures.ExclusiveRoleSeconds[state]
		}
		if out.ObservedCount >= minCohortSize {
			out.TotalSeconds = floatPtr(sum)
		}
		return out
	}
	allCoreKnown := func(m UnitMeasurement) bool {
		return m.Measures.BlockedUnionSeconds.Known &&
			m.Measures.ExecutionUnionSeconds.Known &&
			m.Measures.QueueUnionSeconds.Known &&
			m.Measures.ActionableIdleSeconds.Known
	}
	return RoleTimeAggregate{
		Blocked:            stateMetric(RoleStateBlocked, func(m UnitMeasurement) bool { return m.Measures.BlockedUnionSeconds.Known }),
		Executing:          stateMetric(RoleStateExecuting, func(m UnitMeasurement) bool { return m.Measures.ExecutionUnionSeconds.Known }),
		Queued:             stateMetric(RoleStateQueued, func(m UnitMeasurement) bool { return m.Measures.QueueUnionSeconds.Known }),
		ActionableIdle:     stateMetric(RoleStateActionableIdle, func(m UnitMeasurement) bool { return m.Measures.ActionableIdleSeconds.Known }),
		WaitingOnCondition: stateMetric(RoleStateWaitingOnCondition, allCoreKnown),
		Finished:           stateMetric(RoleStateFinished, allCoreKnown),
		Unknown:            stateMetric(RoleStateUnknown, allCoreKnown),
	}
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

func completeTokenMetric(m TokenCostMetric) (float64, bool) {
	if m.Total == nil || m.MissingCount > 0 || m.ObservedCount == 0 {
		return 0, false
	}
	return float64(*m.Total), true
}

func completeFloatMetric(m CostMetric) (float64, bool) {
	if m.Total == nil || m.MissingCount > 0 || m.ObservedCount == 0 {
		return 0, false
	}
	return *m.Total, true
}

func aggregateCosts(members []UnitMeasurement, minCohortSize int) CostAggregate {
	n := len(members)
	var inTok, outTok, cacheTok, runnerSec, opMin, delBytes, delLat []float64
	for _, m := range members {
		if v, ok := completeTokenMetric(m.Measures.InputTokens); ok {
			inTok = append(inTok, v)
		}
		if v, ok := completeTokenMetric(m.Measures.OutputTokens); ok {
			outTok = append(outTok, v)
		}
		if v, ok := completeTokenMetric(m.Measures.CacheTokens); ok {
			cacheTok = append(cacheTok, v)
		}
		if v, ok := completeFloatMetric(m.Measures.RunnerSeconds); ok {
			runnerSec = append(runnerSec, v)
		}
		if v, ok := completeFloatMetric(m.Measures.OperatorMinutes); ok {
			opMin = append(opMin, v)
		}
		if v, ok := completeTokenMetric(m.Measures.DeliveryBytes); ok {
			delBytes = append(delBytes, v)
		}
		if v, ok := completeFloatMetric(m.Measures.DeliveryLatencyMs); ok {
			delLat = append(delLat, v)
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

func summarizeObserverDist(values []float64, eligible, minCohortSize int) ObserverDistribution {
	full := summarizeDist(values, eligible, minCohortSize)
	out := ObserverDistribution{
		ObservedCount: full.ObservedCount,
		EligibleCount: full.EligibleCount,
		MissingCount:  full.MissingCount,
		Mean:          full.Mean,
	}
	// Median and IQR width are published only once ObservedCount >= 2*minCohortSize
	// so small cohorts (e.g. n = 3..5) cannot be inverted to individual values.
	if full.ObservedCount >= 2*minCohortSize {
		out.Median = full.Median
		out.IQR = full.IQR
	}
	return out
}

func toObserverDist(d *DistributionSummary, minCohortSize int) *ObserverDistribution {
	if d == nil {
		return nil
	}
	out := ObserverDistribution{
		ObservedCount: d.ObservedCount,
		EligibleCount: d.EligibleCount,
		MissingCount:  d.MissingCount,
		Mean:          d.Mean,
	}
	if d.ObservedCount >= 2*minCohortSize {
		out.Median = d.Median
		out.IQR = d.IQR
	}
	return &out
}

// buildCellObserverOverhead computes observer off vs on delivery overhead
// strictly within one (arm, stratum, activity_band) cell.
//
// Shadow mode is excluded (never mixed with live samples). For each delivery
// dimension (bytes and latency independently), both off and on complete sample
// counts must be >= minCohortSize AND any remainder against the cell's complete
// delivery total must be 0 or >= minCohortSize so neither cross-arm confounding
// nor within-cell subtraction can isolate < minCohortSize units.
func buildCellObserverOverhead(arm Arm, members []UnitMeasurement, minCohortSize int) *CellObserverOverhead {
	if arm == ArmShadow || arm == ArmUnknown {
		return &CellObserverOverhead{
			Inconclusive:       true,
			InconclusiveReason: "observer_overhead_live_arms_only",
		}
	}
	var offBytes, onBytes, offLat, onLat []float64
	offUnits := 0
	onUnits := 0
	mixedOrUnlabeled := 0
	totalCompleteBytes := 0
	totalCompleteLat := 0
	for _, m := range members {
		if _, ok := completeTokenMetric(m.Measures.DeliveryBytes); ok {
			totalCompleteBytes++
		}
		if _, ok := completeFloatMetric(m.Measures.DeliveryLatencyMs); ok {
			totalCompleteLat++
		}
		offB, hasOffB := completeTokenMetric(m.Measures.DeliveryBytesObserverOff)
		onB, hasOnB := completeTokenMetric(m.Measures.DeliveryBytesObserverOn)
		offL, hasOffL := completeFloatMetric(m.Measures.DeliveryLatencyMsObserverOff)
		onL, hasOnL := completeFloatMetric(m.Measures.DeliveryLatencyMsObserverOn)
		hasOff := hasOffB || hasOffL
		hasOn := hasOnB || hasOnL
		switch {
		case hasOff && !hasOn:
			offUnits++
			if hasOffB {
				offBytes = append(offBytes, offB)
			}
			if hasOffL {
				offLat = append(offLat, offL)
			}
		case hasOn && !hasOff:
			onUnits++
			if hasOnB {
				onBytes = append(onBytes, onB)
			}
			if hasOnL {
				onLat = append(onLat, onL)
			}
		default:
			mixedOrUnlabeled++
		}
	}
	if offUnits == 0 && onUnits == 0 {
		return &CellObserverOverhead{
			Inconclusive:       true,
			InconclusiveReason: "missing_observer_split",
		}
	}
	if offUnits < minCohortSize || onUnits < minCohortSize || (mixedOrUnlabeled > 0 && mixedOrUnlabeled < minCohortSize) {
		return &CellObserverOverhead{
			Suppressed:         true,
			SuppressionReason:  "small_observer_split",
			Inconclusive:       true,
			InconclusiveReason: "insufficient_within_cell_observer_samples",
		}
	}
	bytesRem := totalCompleteBytes - len(offBytes) - len(onBytes)
	latRem := totalCompleteLat - len(offLat) - len(onLat)
	bytesSafe := len(offBytes) >= minCohortSize && len(onBytes) >= minCohortSize && bytesRem >= 0 && (bytesRem == 0 || bytesRem >= minCohortSize)
	latSafe := len(offLat) >= minCohortSize && len(onLat) >= minCohortSize && latRem >= 0 && (latRem == 0 || latRem >= minCohortSize)
	if !bytesSafe && !latSafe {
		return &CellObserverOverhead{
			Suppressed:         true,
			SuppressionReason:  "small_observer_split",
			Inconclusive:       true,
			InconclusiveReason: "insufficient_within_cell_observer_samples",
		}
	}
	res := &CellObserverOverhead{}
	if bytesSafe {
		offBDist := summarizeObserverDist(offBytes, offUnits, minCohortSize)
		onBDist := summarizeObserverDist(onBytes, onUnits, minCohortSize)
		res.ObserverOffBytes = &offBDist
		res.ObserverOnBytes = &onBDist
		if offBDist.Mean != nil && onBDist.Mean != nil {
			delta := *onBDist.Mean - *offBDist.Mean
			res.BytesDeltaMean = &delta
		}
	}
	if latSafe {
		offLDist := summarizeObserverDist(offLat, offUnits, minCohortSize)
		onLDist := summarizeObserverDist(onLat, onUnits, minCohortSize)
		res.ObserverOffLatency = &offLDist
		res.ObserverOnLatency = &onLDist
		if offLDist.Mean != nil && onLDist.Mean != nil {
			delta := *onLDist.Mean - *offLDist.Mean
			res.LatencyMsDeltaMean = &delta
		}
	}
	return res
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
	byArm := map[Arm][]int{}
	for i := range cohorts {
		byArm[cohorts[i].Arm] = append(byArm[cohorts[i].Arm], i)
	}
	for _, idxs := range byArm {
		enforceComplementaryPool(idxs, func(i int) bool { return cohorts[i].Suppressed }, func(i int) int { return origCounts[i] }, func(i int) {
			cohorts[i] = suppressedCohortMetrics(cohorts[i].Arm, cohorts[i].Stratum, 0, "complementary_suppression")
		}, minCohortSize)
	}
	all := make([]int, len(cohorts))
	for i := range cohorts {
		all[i] = i
	}
	enforceComplementaryPool(all, func(i int) bool { return cohorts[i].Suppressed }, func(i int) int { return origCounts[i] }, func(i int) {
		cohorts[i] = suppressedCohortMetrics(cohorts[i].Arm, cohorts[i].Stratum, 0, "complementary_suppression")
	}, minCohortSize)

	for i := range cohorts {
		if cohorts[i].Suppressed {
			cohorts[i] = suppressedCohortMetrics(cohorts[i].Arm, cohorts[i].Stratum, 0, cohorts[i].SuppressionReason)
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
