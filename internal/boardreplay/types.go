// Package boardreplay implements deterministic, offline, read-only replay and
// handoff-baseline measurement over sanctioned release-board metadata (#3466).
//
// It performs no live-system reads or writes, sends no notifications, and
// starts no model turns (enforced structurally by a strict stdlib import
// allowlist across all non-test files). All replay outputs represent offline
// simulated baselines only and never equate simulated time savings with
// observed live savings.
//
// Pipeline architecture:
//  1. Ingest & normalize (UTC timestamps, allowlisted enums, scope/reviewer/roster
//     auth, total-order sort with Sequence commit order, payload-aware dedup).
//  2. Authoritative epochs & revisions (owner/trusted epoch replacement only,
//     separate ordering vs source epoch boundaries, strict revision binding,
//     epoch/version-scoped supersession).
//  3. Unified per-source version resolver across gates, outcomes, and costs.
//  4. Separated historical work/cost/wake/relay/blocker/claim accounting vs
//     readiness/gate/outcome/handoff evaluation, with explicit per-measure
//     coverage (missing != 0 across all measures).
//  5. Final allowlist & cohort-size suppression layer enforced uniformly on
//     unit measurements, cohort summaries, distribution stats, and arm
//     comparisons.
package boardreplay

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// ContractVersion names the release-board contract version this replay implements.
const ContractVersion = "1"

// DefaultMinCohortSize is the minimum unit count required before a cohort's
// aggregate summary, distribution statistics, or arm comparison stratum is
// emitted unsuppressed (suppressing small/identifying groups per BOARDS.md).
const DefaultMinCohortSize = 3

// Arm identifies the experiment mode / arm from BOARDS.md.
type Arm string

const (
	ArmA       Arm = "A"       // Current direct coordination (off)
	ArmShadow  Arm = "shadow"  // Zero-send shadow evaluation (never mixed with live arms)
	ArmB       Arm = "B"       // Bounded shared updates during normal work
	ArmC       Arm = "C"       // Selective updates plus verified dependency wakes
	ArmUnknown Arm = "unknown" // Missing/unassigned arm
)

// StratumChangeSize classifies single vs multiple changes in a release batch.
type StratumChangeSize string

const (
	ChangeSizeSingle   StratumChangeSize = "single"
	ChangeSizeMultiple StratumChangeSize = "multiple"
	ChangeSizeUnknown  StratumChangeSize = "unknown"
)

// StratumQueueState classifies queue empty vs occupied at enrollment.
type StratumQueueState string

const (
	QueueEmpty    StratumQueueState = "empty"
	QueueOccupied StratumQueueState = "occupied"
	QueueUnknown  StratumQueueState = "unknown"
)

// Stratum groups comparable release batches for stratified analysis.
type Stratum struct {
	ChangeSize StratumChangeSize `json:"change_size"`
	QueueState StratumQueueState `json:"queue_state"`
}

func (s Stratum) normalized() Stratum {
	out := s
	if out.ChangeSize != ChangeSizeSingle && out.ChangeSize != ChangeSizeMultiple {
		out.ChangeSize = ChangeSizeUnknown
	}
	if out.QueueState != QueueEmpty && out.QueueState != QueueOccupied {
		out.QueueState = QueueUnknown
	}
	return out
}

// Key returns the canonical grouping key for this stratum.
func (s Stratum) Key() string {
	n := s.normalized()
	return string(n.ChangeSize) + "|" + string(n.QueueState)
}

// EventKind enumerates the allowlisted event kinds for replay.
type EventKind string

const (
	KindClaim         EventKind = "claim"
	KindFinding       EventKind = "finding"
	KindWarning       EventKind = "warning"
	KindQuestion      EventKind = "question"
	KindBlocked       EventKind = "blocked"
	KindReady         EventKind = "ready"
	KindDone          EventKind = "done"
	KindSuperseded    EventKind = "superseded"
	KindScopeAccepted EventKind = "scope_accepted"
	KindEpochReplaced EventKind = "epoch_replaced"
	KindExecution     EventKind = "execution"
	KindQueue         EventKind = "queue"
	KindAvailability  EventKind = "availability"
	KindHold          EventKind = "hold"
	KindGateEvidence  EventKind = "gate_evidence"
	KindHandoffRelay  EventKind = "handoff_relay"
	KindWake          EventKind = "wake"
	KindCost          EventKind = "cost"
	KindOutcome       EventKind = "release_outcome"
)

// EvidenceBasis separates observed facts, hypotheses, and verified evidence.
type EvidenceBasis string

const (
	BasisObserved   EvidenceBasis = "observed"
	BasisHypothesis EvidenceBasis = "hypothesis"
	BasisVerified   EvidenceBasis = "verified"
)

// ClaimAction enumerates claim lifecycle transitions (#3476).
type ClaimAction string

const (
	ClaimReserve  ClaimAction = "reserve"
	ClaimRelease  ClaimAction = "release"
	ClaimAbandon  ClaimAction = "abandon"
	ClaimTransfer ClaimAction = "transfer"
)

// ClaimMode distinguishes exclusive reservations from advisory overlaps (#3476).
type ClaimMode string

const (
	ClaimExclusive ClaimMode = "exclusive"
	ClaimAdvisory  ClaimMode = "advisory"
)

// ReleaseOutcome classifies the terminal or right-censored status of a unit.
type ReleaseOutcome string

const (
	OutcomeVerifiedLive ReleaseOutcome = "verified_live"
	OutcomeFailed       ReleaseOutcome = "failed"
	OutcomeRollback     ReleaseOutcome = "rollback"
	OutcomeCensored     ReleaseOutcome = "censored"
	OutcomeUnknown      ReleaseOutcome = "unknown"
)

// GateStatus classifies an evidence record for a prerequisite check or gate.
type GateStatus string

const (
	GatePassed  GateStatus = "passed"
	GateFailed  GateStatus = "failed"
	GateUnknown GateStatus = "unknown"
)

// WakeClassification classifies a submitted wake-up.
type WakeClassification string

const (
	WakeActionable WakeClassification = "actionable"
	WakeRedundant  WakeClassification = "redundant"
	WakeIncorrect  WakeClassification = "incorrect"
	WakeUnknown    WakeClassification = "unknown"
)

// RoleTimeState enumerates exclusive role-time states in BOARDS.md priority order.
type RoleTimeState string

const (
	RoleStateBlocked            RoleTimeState = "blocked"
	RoleStateExecuting          RoleTimeState = "executing"
	RoleStateQueued             RoleTimeState = "queued"
	RoleStateActionableIdle     RoleTimeState = "actionable_idle"
	RoleStateWaitingOnCondition RoleTimeState = "waiting_on_condition"
	RoleStateFinished           RoleTimeState = "finished"
	RoleStateUnknown            RoleTimeState = "unknown"
)

// Dataset is the offline, read-only input collection for replay.
type Dataset struct {
	ContractVersion      string      `json:"contract_version"`
	ClassificationSource string      `json:"classification_source"`
	ObservationWindow    TimeWindow  `json:"observation_window"`
	MinCohortSize        int         `json:"min_cohort_size,omitempty"`
	Units                []UnitInput `json:"units"`
}

// TimeWindow bounds a replay observation period in UTC.
type TimeWindow struct {
	Start *time.Time `json:"start,omitempty"`
	End   *time.Time `json:"end,omitempty"`
}

// Exclusion records a predeclared exclusion made before allocation/outcome.
type Exclusion struct {
	Reason string `json:"reason"`
	Stage  string `json:"stage,omitempty"`
}

// SourceCoverage declares explicit source-stream coverage per measure for a
// unit so genuine observed zeros are distinguished from uncaptured streams.
// When a field is nil and metadata is not expired, that stream is considered
// observed only when at least one non-superseded event from that specific
// stream exists (RoleTime acts as a fallback default for the four role-time
// sub-streams only when explicitly set).
type SourceCoverage struct {
	Relays       *bool `json:"relays,omitempty"`
	Wakes        *bool `json:"wakes,omitempty"`
	Claims       *bool `json:"claims,omitempty"`
	Execution    *bool `json:"execution,omitempty"`
	Queue        *bool `json:"queue,omitempty"`
	Blocked      *bool `json:"blocked,omitempty"`
	Availability *bool `json:"availability,omitempty"`
	RoleTime     *bool `json:"role_time,omitempty"`
}

// UnitInput holds the sanctioned metadata for one independent release batch.
// All role and attempt identifiers must be anonymized/pseudonymized; no raw
// message bodies, documents, credentials, or private logs are permitted.
type UnitInput struct {
	UnitID               string          `json:"unit_id"`
	Project              string          `json:"project"`
	Attempt              string          `json:"attempt"`
	Owner                string          `json:"owner"`
	Roster               []string        `json:"roster"`
	RosterSource         string          `json:"roster_source"`
	Reviewers            []string        `json:"reviewers,omitempty"`
	Arm                  Arm             `json:"arm"`
	Stratum              Stratum         `json:"stratum"`
	ClassificationSource string          `json:"classification_source,omitempty"`
	Window               TimeWindow      `json:"window"`
	RequiredGates        []string        `json:"required_gates,omitempty"`
	RequiredHandoffs     []string        `json:"required_handoffs,omitempty"`
	QueueDepthAtEnroll   *int            `json:"queue_depth_at_enroll,omitempty"`
	ConcurrencyAtEnroll  *int            `json:"concurrency_at_enroll,omitempty"`
	WorkloadMode         string          `json:"workload_mode,omitempty"`
	Exclusion            *Exclusion      `json:"exclusion,omitempty"`
	MetadataExpired      bool            `json:"metadata_expired,omitempty"`
	Coverage             *SourceCoverage `json:"coverage,omitempty"`
	Events               []Event         `json:"events"`
}

// Event is one typed, allowlisted metadata record for offline replay.
// OccurredAt (source/event clock) and ObservedAt (observation clock) stay
// strictly separate; nil means unknown.
type Event struct {
	Project           string        `json:"project"`
	Attempt           string        `json:"attempt"`
	Epoch             int           `json:"epoch"`
	Revision          string        `json:"revision"`
	Sequence          int64         `json:"sequence"`
	EventID           string        `json:"event_id"`
	Kind              EventKind     `json:"kind"`
	Basis             EvidenceBasis `json:"basis"`
	Scope             []string      `json:"scope,omitempty"`
	Actor             string        `json:"actor,omitempty"`
	Responsible       string        `json:"responsible,omitempty"`
	Recipient         string        `json:"recipient,omitempty"`
	Unblocker         string        `json:"unblocker,omitempty"`
	NextAction        string        `json:"next_action,omitempty"`
	DependencyIDs     []string      `json:"dependency_ids,omitempty"`
	SourceNamespace   string        `json:"source_namespace,omitempty"`
	SourceKind        string        `json:"source_kind,omitempty"`
	SourceID          string        `json:"source_id,omitempty"`
	SourceVersion     *int64        `json:"source_version,omitempty"`
	Replaces          string        `json:"replaces,omitempty"`
	ReplacesNamespace string        `json:"replaces_namespace,omitempty"`
	ReplacesVersion   *int64        `json:"replaces_version,omitempty"`
	OccurredAt        *time.Time    `json:"occurred_at,omitempty"`
	ObservedAt        *time.Time    `json:"observed_at,omitempty"`
	EndedAt           *time.Time    `json:"ended_at,omitempty"`
	ExpiresAt         *time.Time    `json:"expires_at,omitempty"`

	// Claim transition metadata (#3476), kept distinct from NextAction.
	ClaimAction       ClaimAction `json:"claim_action,omitempty"`
	ClaimMode         ClaimMode   `json:"claim_mode,omitempty"`
	ClaimID           string      `json:"claim_id,omitempty"`
	AcceptedSuccessor string      `json:"accepted_successor,omitempty"`
	IsRetry           bool        `json:"is_retry,omitempty"`

	// TrustedEvidenceAdapter must be true for Basis=="verified" to carry
	// verification authority; participant posts cannot self-promote to verified.
	TrustedEvidenceAdapter bool `json:"trusted_evidence_adapter,omitempty"`

	// Typed event-specific metadata (sanctioned allowlist only; no prose bodies).
	GateID             string             `json:"gate_id,omitempty"`
	GateStatus         GateStatus         `json:"gate_status,omitempty"`
	HandoffID          string             `json:"handoff_id,omitempty"`
	LinkedHandoffID    string             `json:"linked_handoff_id,omitempty"`
	WakeID             string             `json:"wake_id,omitempty"`
	WakeCause          string             `json:"wake_cause,omitempty"`
	WakeClass          WakeClassification `json:"wake_classification,omitempty"`
	DeliveryState      string             `json:"delivery_state,omitempty"`
	Outcome            ReleaseOutcome     `json:"outcome,omitempty"`
	BlockerID          string             `json:"blocker_id,omitempty"`
	BlockerResolved    bool               `json:"blocker_resolved,omitempty"`
	IsMandatoryHold    bool               `json:"is_mandatory_hold,omitempty"`
	DeliveryBytes      *int64             `json:"delivery_bytes,omitempty"`
	DeliveryLatencyMs  *int64             `json:"delivery_latency_ms,omitempty"`
	ObserverEnabled    *bool              `json:"observer_enabled,omitempty"`
	InputTokens        *int64             `json:"input_tokens,omitempty"`
	OutputTokens       *int64             `json:"output_tokens,omitempty"`
	CacheTokens        *int64             `json:"cache_tokens,omitempty"`
	RunnerSeconds      *float64           `json:"runner_seconds,omitempty"`
	OperatorMinutes    *float64           `json:"operator_minutes,omitempty"`
	MembershipComplete *bool              `json:"membership_complete,omitempty"`
}

// Report is the top-level deterministic output of Replay.
// Independent sanitized unit measurements are separated from cohort aggregates
// and from audit/diagnostic coverage counters (#3476).
type Report struct {
	ContractVersion      string            `json:"contract_version"`
	MinCohortSize        int               `json:"min_cohort_size"`
	ClassificationSource string            `json:"classification_source"`
	UnitMeasurements     []UnitMeasurement `json:"unit_measurements"`
	ExcludedUnits        []ExcludedUnit    `json:"excluded_units"`
	Cohorts              []CohortSummary   `json:"cohorts"`
	Comparisons          []ArmComparison   `json:"comparisons"`
	BaselineCoverage     CoverageReport    `json:"baseline_coverage"`
}

// ExcludedUnit records a predeclared excluded release unit without raw event/role IDs.
type ExcludedUnit struct {
	UnitKey string `json:"unit_key"`
	Arm     Arm    `json:"arm"`
	Stratum string `json:"stratum"`
	Reason  string `json:"reason"`
	Stage   string `json:"stage"`
}

// UnitMeasurement is the frozen, sanitized per-unit measurement record (#3476).
// By contract it contains ZERO raw event IDs, ZERO role identifiers, ZERO raw
// project/attempt identifiers, and ONLY enumerated string values so it can
// safely outlive raw board metadata expiry.
type UnitMeasurement struct {
	UnitKey              string            `json:"unit_key"`
	Arm                  Arm               `json:"arm"`
	Stratum              Stratum           `json:"stratum"`
	ClassificationSource string            `json:"classification_source"`
	Outcome              ReleaseOutcome    `json:"outcome"`
	LatestEpoch          int               `json:"latest_epoch"`
	RosterSize           int               `json:"roster_size"`
	WorkloadMode         string            `json:"workload_mode,omitempty"`
	QueueDepthAtEnroll   *int              `json:"queue_depth_at_enroll,omitempty"`
	ConcurrencyAtEnroll  *int              `json:"concurrency_at_enroll,omitempty"`
	Measures             SanitizedMeasures `json:"measures"`
	DataQuality          UnitDataQuality   `json:"data_quality"`
}

// OptionalDuration represents a measured duration where nil means unknown/unobserved
// (distinct from 0).
type OptionalDuration struct {
	Seconds *float64 `json:"seconds"`
	Known   bool     `json:"known"`
}

// OptionalInt represents a measured count where nil means unknown/unobserved
// (distinct from 0).
type OptionalInt struct {
	Value *int `json:"value"`
	Known bool `json:"known"`
}

// CountWithDenominator reports observed counts alongside an explicit denominator.
type CountWithDenominator struct {
	Count       int `json:"count"`
	Denominator int `json:"denominator"`
}

// SafetyOutcome counts required obligations separately as satisfied, missed, and unverified.
type SafetyOutcome struct {
	RequiredTotal int `json:"required_total"`
	Satisfied     int `json:"satisfied"`
	Missed        int `json:"missed"`
	Unverified    int `json:"unverified"`
}

// CostMetric tracks one cost dimension with explicit missingness (missing != 0).
type CostMetric struct {
	Total         *float64 `json:"total"`
	ObservedCount int      `json:"observed_count"`
	EligibleCount int      `json:"eligible_count"`
	MissingCount  int      `json:"missing_count"`
}

// TokenCostMetric tracks one disjoint integer token category (missing != 0).
type TokenCostMetric struct {
	Total         *int64 `json:"total"`
	ObservedCount int    `json:"observed_count"`
	EligibleCount int    `json:"eligible_count"`
	MissingCount  int    `json:"missing_count"`
}

// SanitizedMeasures holds every frozen comparison measure from BOARDS.md for one unit.
// Measures that depend on source coverage or source clocks use OptionalDuration /
// OptionalInt so missing evidence is never reported as zero.
type SanitizedMeasures struct {
	// Release time: accepted scope -> verified live using source (occurred_at)
	// timestamps only. Unknown/nil for failed, rollback, censored, or missing timestamps.
	ReleaseTimeSeconds OptionalDuration `json:"release_time_seconds"`

	// Separate union totals across roles (in seconds; unknown when role-time
	// coverage or required source boundaries are missing).
	ExecutionUnionSeconds OptionalDuration `json:"execution_union_seconds"`
	QueueUnionSeconds     OptionalDuration `json:"queue_union_seconds"`
	BlockedUnionSeconds   OptionalDuration `json:"blocked_union_seconds"`

	// Exclusive role-time accounting summed across eligible roles, obeying
	// blocked > executing > queued > actionable_idle > waiting_on_condition > finished > unknown.
	// ActionableIdleSeconds is optional so missing role-time coverage is not reported as 0.
	ActionableIdleSeconds OptionalDuration          `json:"actionable_idle_seconds"`
	ExclusiveRoleSeconds  map[RoleTimeState]float64 `json:"exclusive_role_seconds"`

	// Actionable wait: verified prerequisites + eligible owner -> first linked
	// work, minus subsequent prerequisite blocks and mandatory holds.
	ActionableWaitSeconds        OptionalDuration     `json:"actionable_wait_seconds"`
	ActionableWaitHandoffs       CountWithDenominator `json:"actionable_wait_handoffs"`
	SourceToObservationLagSec    OptionalDuration     `json:"source_to_observation_lag_seconds"`
	SourceToObservationLagEvents CountWithDenominator `json:"source_to_observation_lag_events"`

	// Coverage-aware counts (nil when stream lacks coverage; missing != 0).
	CoordinatorRelays        OptionalInt `json:"coordinator_relays"`
	DuplicateExclusiveStarts OptionalInt `json:"duplicate_exclusive_starts"`
	AdvisoryClaimOverlaps    OptionalInt `json:"advisory_claim_overlaps"`
	ClaimsReserved           OptionalInt `json:"claims_reserved"`
	ClaimsReleased           OptionalInt `json:"claims_released"`
	ClaimsAbandoned          OptionalInt `json:"claims_abandoned"`
	ClaimsTransferred        OptionalInt `json:"claims_transferred"`
	ClaimsExpiredUnowned     OptionalInt `json:"claims_expired_unowned"`

	// Wakes (coverage-aware OptionalInt) and safety denominators.
	WakesTotal      OptionalInt                `json:"wakes_total"`
	WakesByCause    map[string]int             `json:"wakes_by_cause"`
	WakesByClass    map[WakeClassification]int `json:"wakes_by_classification"`
	RequiredGates   SafetyOutcome              `json:"required_gates"`
	RequiredHandoff SafetyOutcome              `json:"required_handoffs"`

	// Disjoint cost metrics (nil Total when unobserved or conflicting; missing != 0).
	InputTokens                  TokenCostMetric `json:"input_tokens"`
	OutputTokens                 TokenCostMetric `json:"output_tokens"`
	CacheTokens                  TokenCostMetric `json:"cache_tokens"`
	RunnerSeconds                CostMetric      `json:"runner_seconds"`
	OperatorMinutes              CostMetric      `json:"operator_minutes"`
	DeliveryBytes                TokenCostMetric `json:"delivery_bytes"`
	DeliveryLatencyMs            CostMetric      `json:"delivery_latency_ms"`
	DeliveryBytesObserverOn      TokenCostMetric `json:"delivery_bytes_observer_on"`
	DeliveryBytesObserverOff     TokenCostMetric `json:"delivery_bytes_observer_off"`
	DeliveryLatencyMsObserverOn  CostMetric      `json:"delivery_latency_ms_observer_on"`
	DeliveryLatencyMsObserverOff CostMetric      `json:"delivery_latency_ms_observer_off"`
}

// UnitDataQuality captures coverage, duplicates, conflicts, and anomalies without raw IDs.
type UnitDataQuality struct {
	RawEventsInput          int  `json:"raw_events_input"`
	DeduplicatedEvents      int  `json:"deduplicated_events"`
	DuplicateEventsDropped  int  `json:"duplicate_events_dropped"`
	OutOfOrderEvents        int  `json:"out_of_order_events"`
	DelayedEvents           int  `json:"delayed_events"`
	StaleEpochEventsIgnored int  `json:"stale_epoch_events_ignored"`
	AfterWindowIgnored      int  `json:"after_window_ignored"`
	RevisionMismatches      int  `json:"revision_mismatches"`
	SupersededEvents        int  `json:"superseded_events"`
	UnmatchedSupersessions  int  `json:"unmatched_supersessions"`
	UnauthorizedIgnored     int  `json:"unauthorized_events_ignored"`
	ReviewerEventsIsolated  int  `json:"reviewer_events_isolated"`
	UntrustedVerifiedDemote int  `json:"untrusted_verified_demoted"`
	MissingTimestampEvents  int  `json:"missing_timestamp_events"`
	MissingVersionConflicts int  `json:"missing_version_conflicts"`
	ContradictoryEvidence   int  `json:"contradictory_evidence"`
	MembershipUnknown       bool `json:"membership_unknown"`
	UnknownOutcomeCount     int  `json:"unknown_outcome_count"`
}

// DistributionSummary reports observed/eligible counts, mean, median, and IQR.
// Summary statistics are nil when ObservedCount < MinCohortSize to avoid
// publishing small/identifying values.
type DistributionSummary struct {
	ObservedCount int      `json:"observed_count"`
	EligibleCount int      `json:"eligible_count"`
	MissingCount  int      `json:"missing_count"`
	Mean          *float64 `json:"mean"`
	Median        *float64 `json:"median"`
	Q1            *float64 `json:"q1"`
	Q3            *float64 `json:"q3"`
	IQR           *float64 `json:"iqr"`
}

// CohortSummary aggregates sanitized unit measurements by (arm, stratum).
// Cohorts with UnitCount < MinCohortSize are suppressed (Suppressed=true and
// summary statistics omitted) so small/identifying groups are never exposed.
type CohortSummary struct {
	Arm            Arm                    `json:"arm"`
	Stratum        Stratum                `json:"stratum"`
	UnitCount      int                    `json:"unit_count"`
	Suppressed     bool                   `json:"suppressed"`
	OutcomeCounts  map[ReleaseOutcome]int `json:"outcome_counts,omitempty"`
	ReleaseTimeSec *DistributionSummary   `json:"release_time_seconds,omitempty"`
	ActionableWait *DistributionSummary   `json:"actionable_wait_seconds,omitempty"`
	ActionableIdle *DistributionSummary   `json:"actionable_idle_seconds,omitempty"`
	Relays         *DistributionSummary   `json:"coordinator_relays,omitempty"`
	Duplicates     *DistributionSummary   `json:"duplicate_exclusive_starts,omitempty"`
	WakesTotal     *DistributionSummary   `json:"wakes_total,omitempty"`
	TotalTokens    *DistributionSummary   `json:"total_tokens,omitempty"`
	GatesMissed    *int                   `json:"gates_missed,omitempty"`
	GatesUnverify  *int                   `json:"gates_unverified,omitempty"`
	GatesRequired  *int                   `json:"gates_required,omitempty"`
	HandoffMissed  *int                   `json:"handoffs_missed,omitempty"`
	HandoffUnver   *int                   `json:"handoffs_unverified,omitempty"`
	HandoffReq     *int                   `json:"handoffs_required,omitempty"`
}

// MetricComparison compares an intervention arm (B or C) against baseline A
// using pooled enrollment-share stratum weights and explicit coverage counts.
// Strata or observed samples below MinCohortSize are suppressed (means/deltas nil).
type MetricComparison struct {
	Metric            string   `json:"metric"`
	BaselineObserved  int      `json:"baseline_observed"`
	BaselineEligible  int      `json:"baseline_eligible"`
	TreatmentObserved int      `json:"treatment_observed"`
	TreatmentEligible int      `json:"treatment_eligible"`
	BaselineMean      *float64 `json:"baseline_mean"`
	TreatmentMean     *float64 `json:"treatment_mean"`
	AbsoluteChange    *float64 `json:"absolute_change"`
	RelativeChange    *float64 `json:"relative_change"`
	Inconclusive      bool     `json:"inconclusive"`
	InconclusiveWhy   string   `json:"inconclusive_reason,omitempty"`
}

// ArmComparison compares arm B or C separately to arm A.
type ArmComparison struct {
	BaselineArm         Arm                `json:"baseline_arm"`
	TreatmentArm        Arm                `json:"treatment_arm"`
	SharedStrata        []string           `json:"shared_strata"`
	ExcludedStrata      []string           `json:"excluded_strata,omitempty"`
	SuppressedStrata    []string           `json:"suppressed_strata,omitempty"`
	Inconclusive        bool               `json:"inconclusive"`
	InconclusiveReasons []string           `json:"inconclusive_reasons,omitempty"`
	Metrics             []MetricComparison `json:"metrics"`
}

// CoverageReport summarizes baseline coverage, exclusions, and unknowns across the dataset.
type CoverageReport struct {
	TotalUnitsInput      int            `json:"total_units_input"`
	IncludedUnits        int            `json:"included_units"`
	ExcludedUnits        int            `json:"excluded_units"`
	SuppressedCohorts    int            `json:"suppressed_cohorts"`
	ExclusionsByReason   map[string]int `json:"exclusions_by_reason"`
	UnitsByArm           map[Arm]int    `json:"units_by_arm"`
	UnitsByStratum       map[string]int `json:"units_by_stratum"`
	UnitsWithUnknownOut  int            `json:"units_with_unknown_outcome"`
	UnitsWithMissingCost int            `json:"units_with_missing_cost"`
	UnitsWithConflicts   int            `json:"units_with_conflicts"`
	UnitsWithUnverGates  int            `json:"units_with_unverified_gates"`
	UnitsWithUnknownMem  int            `json:"units_with_unknown_membership"`
	MetadataExpiredUnits int            `json:"metadata_expired_units"`
}

func validateCanonicalProject(project string) error {
	p := strings.TrimSpace(project)
	parts := strings.Split(p, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(p, " \t\r\n") {
		return fmt.Errorf("invalid canonical project %q (want owner/repo)", project)
	}
	return nil
}

func normalizeScopes(scopes []string) []string {
	if len(scopes) == 0 {
		return nil
	}
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func scopesIntersect(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

// Allowlisted enum normalizers applied ONCE on ingest so free text never passes
// through into sanitized outputs.

func normalizeArm(a Arm) Arm {
	switch a {
	case ArmA, ArmShadow, ArmB, ArmC:
		return a
	default:
		return ArmUnknown
	}
}

func normalizeGateStatus(s GateStatus) GateStatus {
	switch s {
	case GatePassed, GateFailed:
		return s
	default:
		return GateUnknown
	}
}

func normalizeReleaseOutcome(o ReleaseOutcome) ReleaseOutcome {
	switch o {
	case OutcomeVerifiedLive, OutcomeFailed, OutcomeRollback, OutcomeCensored:
		return o
	default:
		return OutcomeUnknown
	}
}

func normalizeWakeClass(c WakeClassification) WakeClassification {
	switch c {
	case WakeActionable, WakeRedundant, WakeIncorrect:
		return c
	default:
		return WakeUnknown
	}
}

func normalizeWakeCause(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "direct_relay", "verified_dependency", "blocker_cleared", "turn_attachment", "shadow_candidate", "escalation", "manual", "unknown":
		return strings.ToLower(strings.TrimSpace(s))
	case "":
		return "unknown"
	default:
		return "other"
	}
}

func normalizeWorkloadMode(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "empty", "normal", "burst", "throughput", "steady", "quiet", "maintenance", "unknown":
		return strings.ToLower(strings.TrimSpace(s))
	case "":
		return ""
	default:
		return "other"
	}
}

// normalizeActivityBand maps WorkloadMode to the BOARDS.md observer-overhead
// activity band without guessing from unrelated workload labels.
func normalizeActivityBand(workloadMode string) string {
	switch strings.ToLower(strings.TrimSpace(workloadMode)) {
	case "empty", "normal", "burst":
		return strings.ToLower(strings.TrimSpace(workloadMode))
	default:
		return "unknown"
	}
}

func normalizeClassificationSource(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "invented_fixture_v1", "sanctioned_metadata_v1", "shadow_replay_v1", "unknown":
		return strings.ToLower(strings.TrimSpace(s))
	case "":
		return "unknown"
	default:
		return "other"
	}
}

func normalizeExclusionReason(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "ineligible", "non_independent", "non_consenting", "unspecified":
		return strings.ToLower(strings.TrimSpace(s))
	case "":
		return "unspecified"
	default:
		return "predeclared_other"
	}
}

func normalizeExclusionStage(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pre_allocation", "unknown":
		return strings.ToLower(strings.TrimSpace(s))
	default:
		return "unknown"
	}
}

func isValidFullRevision(rev string) bool {
	if len(rev) != 40 && len(rev) != 64 {
		return false
	}
	for i := 0; i < len(rev); i++ {
		c := rev[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func toUTCPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
