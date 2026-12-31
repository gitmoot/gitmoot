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

func countClassificationSources(units []UnitMeasurement) map[string]int {
	out := map[string]int{}
	for _, u := range units {
		src := normalizeClassificationSource(u.ClassificationSource)
		out[src]++
	}
	return out
}
