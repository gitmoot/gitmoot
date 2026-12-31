package boardreplay

import (
	"maps"
	"sort"
)

// ObserverCostAggregate exposes only non-invertible ObserverDistribution
// summaries for disjoint coordination cost metrics.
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
// actionability totals for one published observer cell.
type ObserverWakeAggregate struct {
	ObservedUnits    int                        `json:"observed_units"`
	EligibleUnits    int                        `json:"eligible_units"`
	MissingUnits     int                        `json:"missing_units"`
	Total            ObserverDistribution       `json:"total"`
	ByClassification map[WakeClassification]int `json:"by_classification,omitempty"`
	ByCause          map[string]int             `json:"by_cause,omitempty"`
}

// ObserverCell is one cell of the SINGLE fixed nonoverlapping partition
// (arm, stratum, activity_band) emitted in an ObserverFeed. Every published
// unit appears in at most one cell of one published batch, eliminating
// cross-table subtraction and multi-feed differencing.
type ObserverCell struct {
	Arm                      Arm                    `json:"arm"`
	Stratum                  Stratum                `json:"stratum"`
	ActivityBand             string                 `json:"activity_band"`
	UnitCount                int                    `json:"unit_count,omitempty"`
	Suppressed               bool                   `json:"suppressed"`
	SuppressionReason        string                 `json:"suppression_reason,omitempty"`
	OutcomeCounts            map[ReleaseOutcome]int `json:"outcome_counts,omitempty"`
	ReleaseTimeSec           *ObserverDistribution  `json:"release_time_seconds,omitempty"`
	ActionableWait           *ObserverDistribution  `json:"actionable_wait_seconds,omitempty"`
	ActionableIdle           *ObserverDistribution  `json:"actionable_idle_seconds,omitempty"`
	Relays                   *ObserverDistribution  `json:"coordinator_relays,omitempty"`
	Duplicates               *ObserverDistribution  `json:"duplicate_exclusive_starts,omitempty"`
	TotalTokens              *ObserverDistribution  `json:"total_tokens,omitempty"`
	RoleTime                 *RoleTimeAggregate     `json:"role_time,omitempty"`
	Wakes                    *ObserverWakeAggregate `json:"wakes,omitempty"`
	Costs                    *ObserverCostAggregate `json:"costs,omitempty"`
	ObserverOverhead         *CellObserverOverhead  `json:"observer_overhead,omitempty"`
	ClassificationProvenance map[string]int         `json:"classification_provenance,omitempty"`
}

// ObserverCoverage reports aggregate denominators, missingness, and provenance
// over ONLY the unsuppressed published cells of an ObserverFeed (never exposing
// raw IDs, per-unit keys, or counts that allow subtracting hidden cells).
type ObserverCoverage struct {
	PublishedUnits           int            `json:"published_units"`
	SuppressedCells          int            `json:"suppressed_cells"`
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
// attempt IDs, raw timestamps, invertible small-n quartiles, message bodies,
// prompts, credentials, and review content.
type ObserverFeed struct {
	ContractVersion   string            `json:"contract_version"`
	BatchID           string            `json:"batch_id,omitempty"`
	MinCohortSize     int               `json:"min_cohort_size"`
	Suppressed        bool              `json:"suppressed"`
	SuppressionReason string            `json:"suppression_reason,omitempty"`
	Cells             []ObserverCell    `json:"cells,omitempty"`
	Comparisons       []ArmComparison   `json:"comparisons,omitempty"`
	Coverage          *ObserverCoverage `json:"coverage,omitempty"`
}

// PartitionKey returns the canonical nonoverlapping partition key
// (arm, stratum, activity_band) of one sanitized UnitMeasurement.
func PartitionKey(u UnitMeasurement) string {
	return string(normalizeArm(u.Arm)) + "|" + u.Stratum.Key() + "|" + normalizeActivityBand(u.WorkloadMode)
}

type cellKey struct {
	arm     Arm
	stratum string
	band    string
}

// BuildObserverFeed builds a privacy-safe, non-invertible ObserverFeed over
// ONE fixed nonoverlapping partition (arm, stratum, activity_band).
//
// Cells with fewer than minCohortSize units are suppressed using fresh empty
// structs. Complementary suppression ensures hidden cells never form a small
// pool recoverable from totals, Coverage sums ONLY unsuppressed published
// cells, and arm comparisons (B vs A, C vs A; shadow excluded) run strictly on
// unsuppressed live cells.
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

	grouped := map[cellKey][]UnitMeasurement{}
	var keys []cellKey
	for _, u := range units {
		k := cellKey{
			arm:     normalizeArm(u.Arm),
			stratum: u.Stratum.Key(),
			band:    normalizeActivityBand(u.WorkloadMode),
		}
		if _, ok := grouped[k]; !ok {
			keys = append(keys, k)
		}
		grouped[k] = append(grouped[k], u)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].arm != keys[j].arm {
			return keys[i].arm < keys[j].arm
		}
		if keys[i].stratum != keys[j].stratum {
			return keys[i].stratum < keys[j].stratum
		}
		return keys[i].band < keys[j].band
	})

	cells := make([]ObserverCell, 0, len(keys))
	origCounts := make([]int, 0, len(keys))
	for _, k := range keys {
		members := grouped[k]
		origCounts = append(origCounts, len(members))
		if len(members) < minCohortSize {
			cells = append(cells, ObserverCell{
				Arm:               k.arm,
				Stratum:           members[0].Stratum.normalized(),
				ActivityBand:      k.band,
				Suppressed:        true,
				SuppressionReason: "small_cohort",
			})
			continue
		}
		cells = append(cells, buildObserverCell(k, members, minCohortSize))
	}

	// Complementary suppression across cells (per-arm and feed-wide) using fresh
	// suppressed cell structs so no field can leak by omission.
	byArm := map[Arm][]int{}
	for i := range cells {
		byArm[cells[i].Arm] = append(byArm[cells[i].Arm], i)
	}
	suppressCell := func(i int) {
		cells[i] = ObserverCell{
			Arm:               cells[i].Arm,
			Stratum:           cells[i].Stratum,
			ActivityBand:      cells[i].ActivityBand,
			Suppressed:        true,
			SuppressionReason: "complementary_suppression",
		}
	}
	for _, idxs := range byArm {
		enforceComplementaryPool(idxs, func(i int) bool { return cells[i].Suppressed }, func(i int) int { return origCounts[i] }, suppressCell, minCohortSize)
	}
	all := make([]int, len(cells))
	for i := range cells {
		all[i] = i
	}
	enforceComplementaryPool(all, func(i int) bool { return cells[i].Suppressed }, func(i int) int { return origCounts[i] }, suppressCell, minCohortSize)

	// Collect ONLY unsuppressed published units for Coverage and Comparisons so
	// neither Coverage totals nor ArmComparisons can reveal suppressed cells.
	var publishedUnits []UnitMeasurement
	suppressedCells := 0
	for i, c := range cells {
		if c.Suppressed {
			suppressedCells++
			continue
		}
		publishedUnits = append(publishedUnits, grouped[keys[i]]...)
	}

	if len(publishedUnits) == 0 {
		return ObserverFeed{
			ContractVersion:   ContractVersion,
			MinCohortSize:     minCohortSize,
			Suppressed:        true,
			SuppressionReason: "small_cohort",
		}
	}

	cov := ObserverCoverage{
		PublishedUnits:           len(publishedUnits),
		SuppressedCells:          suppressedCells,
		ClassificationProvenance: countClassificationSources(publishedUnits),
	}
	for _, m := range publishedUnits {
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

	return ObserverFeed{
		ContractVersion: ContractVersion,
		MinCohortSize:   minCohortSize,
		Suppressed:      false,
		Cells:           cells,
		Comparisons: []ArmComparison{
			compareArms(publishedUnits, ArmA, ArmB, minCohortSize),
			compareArms(publishedUnits, ArmA, ArmC, minCohortSize),
		},
		Coverage: &cov,
	}
}

func buildObserverCell(k cellKey, members []UnitMeasurement, minCohortSize int) ObserverCell {
	baseCohorts, _ := buildCohorts(members, minCohortSize)
	base := baseCohorts[0]
	rt := aggregateRoleTime(members, minCohortSize)
	wakes := aggregateWakes(members, minCohortSize)
	costs := aggregateCosts(members, minCohortSize)

	obsWakes := ObserverWakeAggregate{
		ObservedUnits:    wakes.ObservedUnits,
		EligibleUnits:    wakes.EligibleUnits,
		MissingUnits:     wakes.MissingUnits,
		Total:            *toObserverDist(&wakes.Total, minCohortSize),
		ByClassification: maps.Clone(wakes.ByClassification),
		ByCause:          maps.Clone(wakes.ByCause),
	}
	obsCosts := ObserverCostAggregate{
		InputTokens:       *toObserverDist(&costs.InputTokens, minCohortSize),
		OutputTokens:      *toObserverDist(&costs.OutputTokens, minCohortSize),
		CacheTokens:       *toObserverDist(&costs.CacheTokens, minCohortSize),
		RunnerSeconds:     *toObserverDist(&costs.RunnerSeconds, minCohortSize),
		OperatorMinutes:   *toObserverDist(&costs.OperatorMinutes, minCohortSize),
		DeliveryBytes:     *toObserverDist(&costs.DeliveryBytes, minCohortSize),
		DeliveryLatencyMs: *toObserverDist(&costs.DeliveryLatencyMs, minCohortSize),
	}
	return ObserverCell{
		Arm:                      k.arm,
		Stratum:                  members[0].Stratum.normalized(),
		ActivityBand:             k.band,
		UnitCount:                len(members),
		OutcomeCounts:            maps.Clone(base.OutcomeCounts),
		ReleaseTimeSec:           toObserverDist(base.ReleaseTimeSec, minCohortSize),
		ActionableWait:           toObserverDist(base.ActionableWait, minCohortSize),
		ActionableIdle:           toObserverDist(base.ActionableIdle, minCohortSize),
		Relays:                   toObserverDist(base.Relays, minCohortSize),
		Duplicates:               toObserverDist(base.Duplicates, minCohortSize),
		TotalTokens:              toObserverDist(base.TotalTokens, minCohortSize),
		RoleTime:                 &rt,
		Wakes:                    &obsWakes,
		Costs:                    &obsCosts,
		ObserverOverhead:         buildCellObserverOverhead(k.arm, members, minCohortSize),
		ClassificationProvenance: countClassificationSources(members),
	}
}
