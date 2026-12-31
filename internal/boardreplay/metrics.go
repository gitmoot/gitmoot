package boardreplay

// RoleTimeStateMetric tracks one exclusive role-time state across a cohort
// using cumulative priority stream-coverage Known flags so uncovered or
// upper-bounded states remain nil (missing != 0).
type RoleTimeStateMetric struct {
	ObservedCount int      `json:"observed_count"`
	EligibleCount int      `json:"eligible_count"`
	MissingCount  int      `json:"missing_count"`
	TotalSeconds  *float64 `json:"total_seconds"`
}

// RoleTimeAggregate aggregates exclusive role-time totals per state across a
// cell, keeping blocked, executing, queued, actionable idle, waiting on a named
// condition, finished, and unknown strictly separate with per-state coverage
// denominators. Because exclusive allocation assigns priority in the order
// blocked -> executing -> queued -> actionable_idle -> other, each lower state
// is counted as observed only when all higher-priority states are also known.
type RoleTimeAggregate struct {
	Blocked            RoleTimeStateMetric `json:"blocked"`
	Executing          RoleTimeStateMetric `json:"executing"`
	Queued             RoleTimeStateMetric `json:"queued"`
	ActionableIdle     RoleTimeStateMetric `json:"actionable_idle"`
	WaitingOnCondition RoleTimeStateMetric `json:"waiting_on_condition"`
	Finished           RoleTimeStateMetric `json:"finished"`
	Unknown            RoleTimeStateMetric `json:"unknown"`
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

// ObserverCostAggregate exposes strictly disjoint, non-invertible cost
// dimensions for one published observer cell. Redundant sums such as
// total_tokens are intentionally omitted so partial component coverage cannot
// be subtracted to isolate a single unit.
type ObserverCostAggregate struct {
	InputTokens       ObserverDistribution `json:"input_tokens"`
	OutputTokens      ObserverDistribution `json:"output_tokens"`
	CacheTokens       ObserverDistribution `json:"cache_tokens"`
	RunnerSeconds     ObserverDistribution `json:"runner_seconds"`
	OperatorMinutes   ObserverDistribution `json:"operator_minutes"`
	DeliveryBytes     ObserverDistribution `json:"delivery_bytes"`
	DeliveryLatencyMs ObserverDistribution `json:"delivery_latency_ms"`
}

// ObserverWakeAggregate exposes non-invertible wake distribution, cause, and
// actionability totals over one common observed unit set for a published cell.
type ObserverWakeAggregate struct {
	ObservedUnits    int                        `json:"observed_units"`
	EligibleUnits    int                        `json:"eligible_units"`
	MissingUnits     int                        `json:"missing_units"`
	Total            ObserverDistribution       `json:"total"`
	ByClassification map[WakeClassification]int `json:"by_classification,omitempty"`
	ByCause          map[string]int             `json:"by_cause,omitempty"`
}

// CellObserverOverhead compares observer-disabled vs observer-enabled delivery
// bytes and latency STRICTLY WITHIN a single live (arm, stratum, activity_band)
// cell (never mixing shadow with live or pooling across arms/strata). For each
// delivery dimension independently, both observer-off and observer-on complete
// counts must be >= minCohortSize and any remainder against the cell's complete
// delivery total must be 0 or >= minCohortSize before stats or deltas emit.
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

func (m UnitMeasurement) hasMissingCost() bool {
	_, ok := unitTotalTokens(m)
	return !ok
}

func (m UnitMeasurement) hasConflicts() bool {
	return m.DataQuality.ContradictoryEvidence > 0 ||
		m.DataQuality.MissingVersionConflicts > 0 ||
		m.DataQuality.RevisionMismatches > 0
}

func (m UnitMeasurement) hasUnverifiedGates() bool {
	return m.Measures.RequiredGates.Unverified > 0
}

func (m UnitMeasurement) hasUnknownMembership() bool {
	return m.DataQuality.MembershipUnknown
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
	blockedKnown := func(m UnitMeasurement) bool {
		return m.Measures.BlockedUnionSeconds.Known
	}
	execKnown := func(m UnitMeasurement) bool {
		return blockedKnown(m) && m.Measures.ExecutionUnionSeconds.Known
	}
	queueKnown := func(m UnitMeasurement) bool {
		return execKnown(m) && m.Measures.QueueUnionSeconds.Known
	}
	allCoreKnown := func(m UnitMeasurement) bool {
		return queueKnown(m) && m.Measures.ActionableIdleSeconds.Known
	}
	return RoleTimeAggregate{
		Blocked:            stateMetric(RoleStateBlocked, blockedKnown),
		Executing:          stateMetric(RoleStateExecuting, execKnown),
		Queued:             stateMetric(RoleStateQueued, queueKnown),
		ActionableIdle:     stateMetric(RoleStateActionableIdle, allCoreKnown),
		WaitingOnCondition: stateMetric(RoleStateWaitingOnCondition, allCoreKnown),
		Finished:           stateMetric(RoleStateFinished, allCoreKnown),
		Unknown:            stateMetric(RoleStateUnknown, allCoreKnown),
	}
}

func aggregateObserverWakes(members []UnitMeasurement, minCohortSize int) ObserverWakeAggregate {
	wa := ObserverWakeAggregate{EligibleUnits: len(members)}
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
	wa.Total = summarizeObserverDist(totals, len(members), minCohortSize)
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

func aggregateObserverCosts(members []UnitMeasurement, minCohortSize int) ObserverCostAggregate {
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
	return ObserverCostAggregate{
		InputTokens:       summarizeObserverDist(inTok, n, minCohortSize),
		OutputTokens:      summarizeObserverDist(outTok, n, minCohortSize),
		CacheTokens:       summarizeObserverDist(cacheTok, n, minCohortSize),
		RunnerSeconds:     summarizeObserverDist(runnerSec, n, minCohortSize),
		OperatorMinutes:   summarizeObserverDist(opMin, n, minCohortSize),
		DeliveryBytes:     summarizeObserverDist(delBytes, n, minCohortSize),
		DeliveryLatencyMs: summarizeObserverDist(delLat, n, minCohortSize),
	}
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
	// Median and IQR width are published only once ObservedCount >= 2*minCohortSize
	// so small cohorts (e.g. n = 3..5) cannot be inverted to individual values.
	if d.ObservedCount >= 2*minCohortSize {
		out.Median = d.Median
		out.IQR = d.IQR
	}
	return &out
}

func summarizeObserverDist(values []float64, eligible, minCohortSize int) ObserverDistribution {
	full := summarizeDist(values, eligible, minCohortSize)
	return *toObserverDist(&full, minCohortSize)
}

// buildCellObserverOverhead computes observer off vs on delivery overhead
// strictly within one (arm, stratum, activity_band) cell.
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
