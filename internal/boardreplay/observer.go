package boardreplay

import (
	"slices"
	"sort"
	"strings"
)

// ObserverCoverage reports aggregate denominators, missingness, and provenance
// for an ObserverFeed without exposing per-unit keys, raw IDs, or excluded rows.
type ObserverCoverage struct {
	EligibleUnits            int            `json:"eligible_units"`
	SuppressedCohorts        int            `json:"suppressed_cohorts"`
	UnitsWithUnknownOutcome  int            `json:"units_with_unknown_outcome"`
	UnitsWithMissingCost     int            `json:"units_with_missing_cost"`
	UnitsWithConflicts       int            `json:"units_with_conflicts"`
	UnitsWithUnverifiedGates int            `json:"units_with_unverified_gates"`
	UnitsWithUnknownMember   int            `json:"units_with_unknown_membership"`
	ClassificationProvenance map[string]int `json:"classification_provenance,omitempty"`
}

// ObserverFeed is the strictly read-only, scoped, aggregate-only export for an
// optional observer (#3472). Unlike Report, it structurally excludes per-unit
// measurements, excluded-unit lists, role IDs, raw event IDs, raw project or
// attempt IDs, raw timestamps, message bodies, prompts, credentials, and review
// content. It carries no training, labeling, routing, or wake directives.
type ObserverFeed struct {
	ContractVersion   string                 `json:"contract_version"`
	MinCohortSize     int                    `json:"min_cohort_size"`
	Suppressed        bool                   `json:"suppressed"`
	SuppressionReason string                 `json:"suppression_reason,omitempty"`
	Cohorts           []CohortMetrics        `json:"cohorts,omitempty"`
	Comparisons       []ArmComparison        `json:"comparisons,omitempty"`
	ObserverOverhead  []ActivityOverheadBand `json:"observer_overhead,omitempty"`
	Coverage          *ObserverCoverage      `json:"coverage,omitempty"`
}

// BuildObserverFeed constructs a privacy-safe, aggregate-only ObserverFeed from
// sanitized UnitMeasurement records, enforcing minimum cohort size and
// complementary suppression. When len(units) < minCohortSize, the entire feed
// is suppressed with zero counts or breakdowns emitted.
func BuildObserverFeed(units []UnitMeasurement, minCohortSize int) ObserverFeed {
	if minCohortSize < DefaultMinCohortSize {
		minCohortSize = DefaultMinCohortSize
	}
	if len(units) == 0 {
		return ObserverFeed{
			ContractVersion:   ContractVersion,
			MinCohortSize:     minCohortSize,
			Suppressed:        true,
			SuppressionReason: "no_eligible_units",
		}
	}
	if len(units) < minCohortSize {
		return ObserverFeed{
			ContractVersion:   ContractVersion,
			MinCohortSize:     minCohortSize,
			Suppressed:        true,
			SuppressionReason: "small_cohort",
		}
	}

	summary := AggregateMetrics(units, minCohortSize)
	cov := ObserverCoverage{
		EligibleUnits:            len(units),
		SuppressedCohorts:        summary.SuppressedCohorts,
		ClassificationProvenance: cloneStringIntMap(summary.ClassificationProvenance),
	}
	for _, m := range units {
		if m.Outcome == OutcomeUnknown {
			cov.UnitsWithUnknownOutcome++
		}
		if _, ok := unitTotalTokens(m); !ok {
			cov.UnitsWithMissingCost++
		}
		if m.DataQuality.ContradictoryEvidence > 0 || m.DataQuality.MissingVersionConflicts > 0 || m.DataQuality.RevisionMismatches > 0 {
			cov.UnitsWithConflicts++
		}
		if m.Measures.RequiredGates.Unverified > 0 {
			cov.UnitsWithUnverifiedGates++
		}
		if m.DataQuality.MembershipUnknown {
			cov.UnitsWithUnknownMember++
		}
	}

	feed := ObserverFeed{
		ContractVersion:  summary.ContractVersion,
		MinCohortSize:    summary.MinCohortSize,
		Suppressed:       false,
		Cohorts:          summary.Cohorts,
		Comparisons:      summary.Comparisons,
		ObserverOverhead: summary.ObserverOverhead,
		Coverage:         &cov,
	}
	return feed.Clone()
}

// CheckSnapshotDifferencing prevents an observer from recovering a small group
// (1 to minCohortSize-1 units) by subtracting two successive aggregate releases.
//
// currentSet and each entry in priorSets hold opaque unit digests (never raw
// IDs). Exact equality with a prior release is allowed (idempotent re-release).
// Any addition, removal, or symmetric difference with cardinality in
// [1, minCohortSize-1] against ANY prior release is suppressed.
func CheckSnapshotDifferencing(currentSet []string, priorSets [][]string, minCohortSize int) (bool, string) {
	if minCohortSize < DefaultMinCohortSize {
		minCohortSize = DefaultMinCohortSize
	}
	cur := canonicalDigestSet(currentSet)
	if len(cur) == 0 {
		return false, "no_eligible_units"
	}
	if len(cur) < minCohortSize {
		return false, "small_cohort"
	}
	curMap := make(map[string]struct{}, len(cur))
	for _, d := range cur {
		curMap[d] = struct{}{}
	}
	for _, rawPrev := range priorSets {
		prev := canonicalDigestSet(rawPrev)
		prevMap := make(map[string]struct{}, len(prev))
		for _, d := range prev {
			prevMap[d] = struct{}{}
		}
		added := 0
		for d := range curMap {
			if _, ok := prevMap[d]; !ok {
				added++
			}
		}
		removed := 0
		for d := range prevMap {
			if _, ok := curMap[d]; !ok {
				removed++
			}
		}
		if added == 0 && removed == 0 {
			continue
		}
		if (added > 0 && added < minCohortSize) || (removed > 0 && removed < minCohortSize) || (added+removed < minCohortSize) {
			return false, "differencing_risk"
		}
	}
	return true, ""
}

func canonicalDigestSet(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// Clone returns a deep copy of f so a consumer mutating the returned struct,
// slices, or maps can never affect cached or stored state.
func (f ObserverFeed) Clone() ObserverFeed {
	out := ObserverFeed{
		ContractVersion:   f.ContractVersion,
		MinCohortSize:     f.MinCohortSize,
		Suppressed:        f.Suppressed,
		SuppressionReason: f.SuppressionReason,
	}
	if len(f.Cohorts) > 0 {
		out.Cohorts = make([]CohortMetrics, len(f.Cohorts))
		for i, c := range f.Cohorts {
			out.Cohorts[i] = cloneCohortMetrics(c)
		}
	}
	if len(f.Comparisons) > 0 {
		out.Comparisons = make([]ArmComparison, len(f.Comparisons))
		for i, cmp := range f.Comparisons {
			out.Comparisons[i] = cloneArmComparison(cmp)
		}
	}
	if len(f.ObserverOverhead) > 0 {
		out.ObserverOverhead = make([]ActivityOverheadBand, len(f.ObserverOverhead))
		for i, band := range f.ObserverOverhead {
			out.ObserverOverhead[i] = cloneActivityOverheadBand(band)
		}
	}
	if f.Coverage != nil {
		cov := *f.Coverage
		cov.ClassificationProvenance = cloneStringIntMap(f.Coverage.ClassificationProvenance)
		out.Coverage = &cov
	}
	return out
}

func cloneCohortMetrics(c CohortMetrics) CohortMetrics {
	out := c
	if c.OutcomeCounts != nil {
		out.OutcomeCounts = make(map[ReleaseOutcome]int, len(c.OutcomeCounts))
		for k, v := range c.OutcomeCounts {
			out.OutcomeCounts[k] = v
		}
	}
	out.ReleaseTimeSec = cloneDistPtr(c.ReleaseTimeSec)
	out.ActionableWait = cloneDistPtr(c.ActionableWait)
	out.ActionableIdle = cloneDistPtr(c.ActionableIdle)
	out.Relays = cloneDistPtr(c.Relays)
	out.Duplicates = cloneDistPtr(c.Duplicates)
	out.WakesTotal = cloneDistPtr(c.WakesTotal)
	out.TotalTokens = cloneDistPtr(c.TotalTokens)
	out.GatesMissed = cloneIntPtr(c.GatesMissed)
	out.GatesUnverify = cloneIntPtr(c.GatesUnverify)
	out.GatesRequired = cloneIntPtr(c.GatesRequired)
	out.HandoffMissed = cloneIntPtr(c.HandoffMissed)
	out.HandoffUnver = cloneIntPtr(c.HandoffUnver)
	out.HandoffReq = cloneIntPtr(c.HandoffReq)
	if c.RoleTime != nil {
		rt := *c.RoleTime
		rt.BlockedSeconds = cloneFloatPtr(c.RoleTime.BlockedSeconds)
		rt.ExecutingSeconds = cloneFloatPtr(c.RoleTime.ExecutingSeconds)
		rt.QueuedSeconds = cloneFloatPtr(c.RoleTime.QueuedSeconds)
		rt.ActionableIdleSec = cloneFloatPtr(c.RoleTime.ActionableIdleSec)
		rt.WaitingOnCondSeconds = cloneFloatPtr(c.RoleTime.WaitingOnCondSeconds)
		rt.FinishedSeconds = cloneFloatPtr(c.RoleTime.FinishedSeconds)
		rt.UnknownSeconds = cloneFloatPtr(c.RoleTime.UnknownSeconds)
		out.RoleTime = &rt
	}
	if c.Wakes != nil {
		w := *c.Wakes
		w.Total = cloneDist(c.Wakes.Total)
		if c.Wakes.ByClassification != nil {
			w.ByClassification = make(map[WakeClassification]int, len(c.Wakes.ByClassification))
			for k, v := range c.Wakes.ByClassification {
				w.ByClassification[k] = v
			}
		}
		w.ByCause = cloneStringIntMap(c.Wakes.ByCause)
		out.Wakes = &w
	}
	if c.Costs != nil {
		cs := *c.Costs
		cs.InputTokens = cloneDist(c.Costs.InputTokens)
		cs.OutputTokens = cloneDist(c.Costs.OutputTokens)
		cs.CacheTokens = cloneDist(c.Costs.CacheTokens)
		cs.RunnerSeconds = cloneDist(c.Costs.RunnerSeconds)
		cs.OperatorMinutes = cloneDist(c.Costs.OperatorMinutes)
		cs.DeliveryBytes = cloneDist(c.Costs.DeliveryBytes)
		cs.DeliveryLatencyMs = cloneDist(c.Costs.DeliveryLatencyMs)
		out.Costs = &cs
	}
	out.ClassificationProvenance = cloneStringIntMap(c.ClassificationProvenance)
	return out
}

func cloneArmComparison(c ArmComparison) ArmComparison {
	out := c
	out.SharedStrata = cloneStrings(c.SharedStrata)
	out.ExcludedStrata = cloneStrings(c.ExcludedStrata)
	out.SuppressedStrata = cloneStrings(c.SuppressedStrata)
	out.InconclusiveReasons = cloneStrings(c.InconclusiveReasons)
	if len(c.Metrics) > 0 {
		out.Metrics = make([]MetricComparison, len(c.Metrics))
		for i, m := range c.Metrics {
			m.BaselineMean = cloneFloatPtr(m.BaselineMean)
			m.TreatmentMean = cloneFloatPtr(m.TreatmentMean)
			m.AbsoluteChange = cloneFloatPtr(m.AbsoluteChange)
			m.RelativeChange = cloneFloatPtr(m.RelativeChange)
			out.Metrics[i] = m
		}
	}
	return out
}

func cloneActivityOverheadBand(b ActivityOverheadBand) ActivityOverheadBand {
	out := b
	out.ObserverOffBytes = cloneDistPtr(b.ObserverOffBytes)
	out.ObserverOnBytes = cloneDistPtr(b.ObserverOnBytes)
	out.ObserverOffLatency = cloneDistPtr(b.ObserverOffLatency)
	out.ObserverOnLatency = cloneDistPtr(b.ObserverOnLatency)
	out.BytesDeltaMean = cloneFloatPtr(b.BytesDeltaMean)
	out.LatencyMsDeltaMean = cloneFloatPtr(b.LatencyMsDeltaMean)
	return out
}

func cloneDist(d DistributionSummary) DistributionSummary {
	d.Mean = cloneFloatPtr(d.Mean)
	d.Median = cloneFloatPtr(d.Median)
	d.Q1 = cloneFloatPtr(d.Q1)
	d.Q3 = cloneFloatPtr(d.Q3)
	d.IQR = cloneFloatPtr(d.IQR)
	return d
}

func cloneDistPtr(d *DistributionSummary) *DistributionSummary {
	if d == nil {
		return nil
	}
	cp := cloneDist(*d)
	return &cp
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}
