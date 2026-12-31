package boardreplay

import (
	"maps"
	"sort"
)

// ObserverCell is one cell of the SINGLE fixed nonoverlapping partition
// (arm, stratum, activity_band) emitted in an ObserverFeed. Every published
// unit appears in at most one cell of one published batch, with strictly
// disjoint metrics (no redundant token marginals, no cross-band comparisons,
// and no invertible small-n quartiles).
type ObserverCell struct {
	Arm                      Arm                    `json:"arm"`
	Stratum                  Stratum                `json:"stratum"`
	ActivityBand             string                 `json:"activity_band"`
	UnitCount                int                    `json:"unit_count"`
	OutcomeCounts            map[ReleaseOutcome]int `json:"outcome_counts,omitempty"`
	ReleaseTimeSec           *ObserverDistribution  `json:"release_time_seconds,omitempty"`
	ActionableWait           *ObserverDistribution  `json:"actionable_wait_seconds,omitempty"`
	Relays                   *ObserverDistribution  `json:"coordinator_relays,omitempty"`
	Duplicates               *ObserverDistribution  `json:"duplicate_exclusive_starts,omitempty"`
	RoleTime                 *RoleTimeAggregate     `json:"role_time,omitempty"`
	Wakes                    *ObserverWakeAggregate `json:"wakes,omitempty"`
	Costs                    *ObserverCostAggregate `json:"costs,omitempty"`
	ObserverOverhead         *CellObserverOverhead  `json:"observer_overhead,omitempty"`
	ClassificationProvenance map[string]int         `json:"classification_provenance,omitempty"`
}

// ObserverCoverage reports aggregate denominators, missingness, and provenance
// over ONLY the emitted cells of an ObserverFeed (never exposing raw IDs,
// per-unit keys, or counts of unpublished small cells).
type ObserverCoverage struct {
	PublishedUnits           int            `json:"published_units"`
	UnitsWithUnknownOutcome  int            `json:"units_with_unknown_outcome"`
	UnitsWithMissingCost     int            `json:"units_with_missing_cost"`
	UnitsWithConflicts       int            `json:"units_with_conflicts"`
	UnitsWithUnverifiedGates int            `json:"units_with_unverified_gates"`
	UnitsWithUnknownMember   int            `json:"units_with_unknown_membership"`
	ClassificationProvenance map[string]int `json:"classification_provenance,omitempty"`
}

// ObserverFeed is the strictly read-only, scoped, minimal aggregate-only export
// for an optional observer (#3472). Richer offline cohort comparisons remain in
// Replay's Report; ObserverFeed exports only fixed nonoverlapping per-cell
// summaries with zero cross-band pooling, zero redundant token marginals, zero
// per-unit measurements, and zero raw identifiers.
type ObserverFeed struct {
	ContractVersion   string            `json:"contract_version"`
	BatchID           string            `json:"batch_id,omitempty"`
	MinCohortSize     int               `json:"min_cohort_size"`
	Suppressed        bool              `json:"suppressed"`
	SuppressionReason string            `json:"suppression_reason,omitempty"`
	Cells             []ObserverCell    `json:"cells,omitempty"`
	Coverage          *ObserverCoverage `json:"coverage,omitempty"`
}

// ObserverBatchResult holds one minimal fixed-partition ObserverFeed together
// with the exact input slice indices of units published into its emitted cells.
// Callers persist PublishedIndices atomically with Feed so every unit is
// emitted in at most one disjoint batch ever.
type ObserverBatchResult struct {
	Feed             ObserverFeed
	PublishedIndices []int
}

type cellKey struct {
	arm     Arm
	stratum string
	band    string
}

// BuildObserverBatch is the single authoritative partition and aggregation
// function for observer exports. It groups units once by the fixed partition
// (arm, stratum, activity_band) and emits ONLY cells with at least
// minCohortSize units. Smaller cells remain unpublished (neither emitted nor
// counted in Coverage), eliminating complementary suppression, cross-band
// pooling, and duplicate partition definitions.
func BuildObserverBatch(units []UnitMeasurement, minCohortSize int) ObserverBatchResult {
	if minCohortSize < DefaultMinCohortSize {
		minCohortSize = DefaultMinCohortSize
	}
	if len(units) == 0 {
		return ObserverBatchResult{
			Feed: ObserverFeed{
				ContractVersion:   ContractVersion,
				MinCohortSize:     minCohortSize,
				Suppressed:        true,
				SuppressionReason: "no_eligible_units",
			},
		}
	}

	type groupedCell struct {
		members []UnitMeasurement
		indices []int
	}
	grouped := map[cellKey]*groupedCell{}
	var keys []cellKey
	for i, u := range units {
		k := cellKey{
			arm:     normalizeArm(u.Arm),
			stratum: u.Stratum.Key(),
			band:    normalizeActivityBand(u.WorkloadMode),
		}
		g, ok := grouped[k]
		if !ok {
			g = &groupedCell{}
			grouped[k] = g
			keys = append(keys, k)
		}
		g.members = append(g.members, u)
		g.indices = append(g.indices, i)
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

	var cells []ObserverCell
	var publishedUnits []UnitMeasurement
	var publishedIndices []int
	for _, k := range keys {
		g := grouped[k]
		if len(g.members) < minCohortSize {
			continue
		}
		cells = append(cells, buildObserverCell(k, g.members, minCohortSize))
		publishedUnits = append(publishedUnits, g.members...)
		publishedIndices = append(publishedIndices, g.indices...)
	}

	if len(cells) == 0 {
		return ObserverBatchResult{
			Feed: ObserverFeed{
				ContractVersion:   ContractVersion,
				MinCohortSize:     minCohortSize,
				Suppressed:        true,
				SuppressionReason: "small_cohort",
			},
		}
	}

	sort.Ints(publishedIndices)
	cov := ObserverCoverage{
		PublishedUnits:           len(publishedUnits),
		ClassificationProvenance: countClassificationSources(publishedUnits),
	}
	for _, m := range publishedUnits {
		if m.Outcome == OutcomeUnknown {
			cov.UnitsWithUnknownOutcome++
		}
		if m.hasMissingCost() {
			cov.UnitsWithMissingCost++
		}
		if m.hasConflicts() {
			cov.UnitsWithConflicts++
		}
		if m.hasUnverifiedGates() {
			cov.UnitsWithUnverifiedGates++
		}
		if m.hasUnknownMembership() {
			cov.UnitsWithUnknownMember++
		}
	}

	return ObserverBatchResult{
		Feed: ObserverFeed{
			ContractVersion: ContractVersion,
			MinCohortSize:   minCohortSize,
			Suppressed:      false,
			Cells:           cells,
			Coverage:        &cov,
		},
		PublishedIndices: publishedIndices,
	}
}

func buildObserverCell(k cellKey, members []UnitMeasurement, minCohortSize int) ObserverCell {
	baseCohorts, _ := buildCohorts(members, minCohortSize)
	base := baseCohorts[0]
	rt := aggregateRoleTime(members, minCohortSize)
	wakes := aggregateObserverWakes(members, minCohortSize)
	costs := aggregateObserverCosts(members, minCohortSize)
	return ObserverCell{
		Arm:                      k.arm,
		Stratum:                  members[0].Stratum.normalized(),
		ActivityBand:             k.band,
		UnitCount:                len(members),
		OutcomeCounts:            maps.Clone(base.OutcomeCounts),
		ReleaseTimeSec:           toObserverDist(base.ReleaseTimeSec, minCohortSize),
		ActionableWait:           toObserverDist(base.ActionableWait, minCohortSize),
		Relays:                   toObserverDist(base.Relays, minCohortSize),
		Duplicates:               toObserverDist(base.Duplicates, minCohortSize),
		RoleTime:                 &rt,
		Wakes:                    &wakes,
		Costs:                    &costs,
		ObserverOverhead:         buildCellObserverOverhead(k.arm, members, minCohortSize),
		ClassificationProvenance: countClassificationSources(members),
	}
}
