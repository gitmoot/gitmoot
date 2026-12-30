package boardreplay

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// ReplayJSON decodes a sanctioned JSON dataset with DisallowUnknownFields so
// non-allowlisted fields (e.g. raw message bodies, logs, credentials) are
// rejected, then runs deterministic read-only Replay.
func ReplayJSON(raw []byte) (Report, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var ds Dataset
	if err := dec.Decode(&ds); err != nil {
		return Report{}, fmt.Errorf("decode replay dataset: %w", err)
	}
	if dec.More() {
		return Report{}, errors.New("decode replay dataset: trailing tokens after root JSON object")
	}
	return Replay(ds)
}

// Replay deterministically replays a sanctioned offline Dataset and returns
// sanitized per-unit measurements, cohort aggregates, comparisons, and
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

	report := Report{
		ContractVersion:                      version,
		ReadOnly:                             true,
		SimulatedBaselineOnly:                true,
		EquatesSimulationWithObservedSavings: false,
		ClassificationSource:                 defaultString(ds.ClassificationSource, "unknown"),
		UnitMeasurements:                     []UnitMeasurement{},
		ExcludedUnits:                        []ExcludedUnit{},
		Cohorts:                              []CohortSummary{},
		Comparisons:                          []ArmComparison{},
		BaselineCoverage: CoverageReport{
			TotalUnitsInput:    len(ds.Units),
			ExclusionsByReason: map[string]int{},
			UnitsByArm:         map[Arm]int{},
			UnitsByStratum:     map[string]int{},
		},
	}

	// Copy and deterministically order units by canonical unit key so repeated
	// or reordered unit slices yield identical output.
	type indexedUnit struct {
		key  string
		unit UnitInput
	}
	units := make([]indexedUnit, 0, len(ds.Units))
	seenUnitKeys := map[string]struct{}{}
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
		key := anonymizedUnitKey(u.UnitID, u.Project, u.Attempt)
		if _, dup := seenUnitKeys[key]; dup {
			return Report{}, fmt.Errorf("duplicate unit %q (%s/%s)", u.UnitID, u.Project, u.Attempt)
		}
		seenUnitKeys[key] = struct{}{}
		units = append(units, indexedUnit{key: key, unit: u})
	}
	sort.Slice(units, func(i, j int) bool { return units[i].key < units[j].key })

	for _, item := range units {
		u := item.unit
		arm := normalizeArm(u.Arm)
		stratum := u.Stratum.normalized()
		if u.Exclusion != nil {
			reason := defaultString(u.Exclusion.Reason, "unspecified")
			stage := defaultString(u.Exclusion.Stage, "pre_allocation")
			report.ExcludedUnits = append(report.ExcludedUnits, ExcludedUnit{
				UnitKey: item.key,
				Arm:     arm,
				Stratum: stratum.Key(),
				Reason:  reason,
				Stage:   stage,
			})
			report.BaselineCoverage.ExcludedUnits++
			report.BaselineCoverage.ExclusionsByReason[reason]++
			continue
		}

		m := replayUnit(item.key, u, ds.ObservationWindow, report.ClassificationSource)
		report.UnitMeasurements = append(report.UnitMeasurements, m)
		report.BaselineCoverage.IncludedUnits++
		report.BaselineCoverage.UnitsByArm[m.Arm]++
		report.BaselineCoverage.UnitsByStratum[m.Stratum.Key()]++
		if m.Outcome == OutcomeUnknown {
			report.BaselineCoverage.UnitsWithUnknownOut++
		}
		if m.Measures.InputTokens.Total == nil && m.Measures.OutputTokens.Total == nil && m.Measures.CacheTokens.Total == nil {
			report.BaselineCoverage.UnitsWithMissingCost++
		}
		if m.DataQuality.ContradictoryEvidence > 0 || m.DataQuality.MissingVersionConflicts > 0 {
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

	report.Cohorts = buildCohorts(report.UnitMeasurements)
	report.Comparisons = []ArmComparison{
		compareArms(report.UnitMeasurements, ArmA, ArmB),
		compareArms(report.UnitMeasurements, ArmA, ArmC),
	}
	return report, nil
}

func anonymizedUnitKey(unitID, project, attempt string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(unitID) + "|" + strings.TrimSpace(project) + "|" + strings.TrimSpace(attempt)))
	return "u-" + hex.EncodeToString(sum[:8])
}

func normalizeArm(a Arm) Arm {
	switch a {
	case ArmA, ArmB, ArmC:
		return a
	default:
		return ArmUnknown
	}
}

func defaultString(v, fallback string) string {
	if s := strings.TrimSpace(v); s != "" {
		return s
	}
	return fallback
}

type interval struct {
	start time.Time
	end   time.Time
}

type activeClaim struct {
	claimID   string
	holder    string
	mode      ClaimMode
	scopes    []string
	expiresAt *time.Time
}

type gateRecord struct {
	status  GateStatus
	version *int64
	at      *time.Time
}

type gateResolution struct {
	status           GateStatus
	verifiedPassedAt *time.Time
	hasMissingVer    bool
	hasConflict      bool
}

type handoffRecord struct {
	id     string
	epoch  int
	owner  string
	scopes []string
	deps   []string
	at     *time.Time
}

func replayUnit(unitKey string, u UnitInput, datasetWindow TimeWindow, defaultClassSource string) UnitMeasurement {
	arm := normalizeArm(u.Arm)
	stratum := u.Stratum.normalized()
	classSource := defaultString(u.ClassificationSource, defaultClassSource)

	reviewerSet := map[string]struct{}{}
	for _, r := range u.Reviewers {
		if s := strings.TrimSpace(r); s != "" {
			reviewerSet[s] = struct{}{}
		}
	}
	rosterSet := map[string]struct{}{}
	eligibleRoles := make([]string, 0, len(u.Roster))
	for _, r := range u.Roster {
		s := strings.TrimSpace(r)
		if s == "" {
			continue
		}
		if _, isRev := reviewerSet[s]; isRev {
			// Independent reviewers are strictly excluded from board participation.
			continue
		}
		if _, exists := rosterSet[s]; !exists {
			rosterSet[s] = struct{}{}
			eligibleRoles = append(eligibleRoles, s)
		}
	}
	slices.Sort(eligibleRoles)

	dq := UnitDataQuality{
		RawEventsInput:    len(u.Events),
		MembershipUnknown: strings.TrimSpace(u.RosterSource) == "" || len(eligibleRoles) == 0,
	}

	// Step 1: Filter by project/attempt scope, reviewer isolation, and roster
	// authorization; count arrival out-of-order events before deterministic sort.
	authorized := make([]Event, 0, len(u.Events))
	var lastOccurred *time.Time
	for _, rawEv := range u.Events {
		ev := rawEv
		ev.Scope = normalizeScopes(ev.Scope)
		ev.DependencyIDs = normalizeScopes(ev.DependencyIDs)

		if strings.TrimSpace(ev.Project) != strings.TrimSpace(u.Project) ||
			strings.TrimSpace(ev.Attempt) != strings.TrimSpace(u.Attempt) {
			dq.UnauthorizedIgnored++
			continue
		}
		if isReviewerRole(reviewerSet, ev.Actor) ||
			isReviewerRole(reviewerSet, ev.Responsible) ||
			isReviewerRole(reviewerSet, ev.Recipient) ||
			isReviewerRole(reviewerSet, ev.AcceptedSuccessor) {
			dq.ReviewerEventsIsolated++
			continue
		}
		if actor := strings.TrimSpace(ev.Actor); actor != "" && !ev.TrustedEvidenceAdapter {
			if _, ok := rosterSet[actor]; !ok {
				dq.UnauthorizedIgnored++
				continue
			}
		}
		if ev.MembershipComplete != nil && !*ev.MembershipComplete {
			dq.MembershipUnknown = true
		}
		if ev.OccurredAt != nil {
			if lastOccurred != nil && ev.OccurredAt.Before(*lastOccurred) {
				dq.OutOfOrderEvents++
			}
			t := ev.OccurredAt.UTC()
			lastOccurred = &t
		}
		authorized = append(authorized, ev)
	}

	// Step 2: Deterministic sort BEFORE deduplication so permutation order never
	// changes which duplicate record survives.
	sort.Slice(authorized, func(i, j int) bool {
		return compareEvents(authorized[i], authorized[j]) < 0
	})

	// Step 3: Deduplicate by stable source identity (never prose).
	deduped := make([]Event, 0, len(authorized))
	seenDedup := map[string]struct{}{}
	for _, ev := range authorized {
		key := stableEventDedupKey(ev)
		if _, dup := seenDedup[key]; dup {
			dq.DuplicateEventsDropped++
			continue
		}
		seenDedup[key] = struct{}{}
		deduped = append(deduped, ev)
	}
	dq.DeduplicatedEvents = len(deduped)

	// Step 4: Determine epochs, supersessions, observation lags, and window bounds.
	latestEpoch := 1
	epochStart := map[int]time.Time{}
	supersededIDs := map[string]struct{}{}
	var (
		lagTotalSec    float64
		lagObserved    int
		lagEligible    int
		minTime        *time.Time
		maxTime        *time.Time
		acceptedAt     *time.Time
		verifiedLiveAt *time.Time
		outcome        = OutcomeUnknown
		outcomeEpoch   = 0
	)
	recordTimeBound := func(ts *time.Time) {
		if ts == nil {
			return
		}
		t := ts.UTC()
		if minTime == nil || t.Before(*minTime) {
			cp := t
			minTime = &cp
		}
		if maxTime == nil || t.After(*maxTime) {
			cp := t
			maxTime = &cp
		}
	}

	for i := range deduped {
		ev := &deduped[i]
		if ev.Epoch <= 0 {
			ev.Epoch = 1
		}
		if ev.Basis == BasisVerified && !ev.TrustedEvidenceAdapter {
			// Only the trusted evidence adapter may assert verified.
			ev.Basis = BasisObserved
			dq.UntrustedVerifiedDemote++
		}
		if ev.OccurredAt == nil {
			dq.MissingTimestampEvents++
		}
		if ev.OccurredAt != nil && ev.ObservedAt != nil {
			lagEligible++
			lag := ev.ObservedAt.UTC().Sub(ev.OccurredAt.UTC()).Seconds()
			if lag >= 0 {
				lagTotalSec += lag
				lagObserved++
				if lag > 0 {
					dq.DelayedEvents++
				}
			} else {
				dq.ContradictoryEvidence++
			}
		} else {
			lagEligible++
		}
		recordTimeBound(ev.OccurredAt)
		recordTimeBound(ev.ObservedAt)
		recordTimeBound(ev.EndedAt)

		if ev.Kind == KindEpochReplaced {
			if ev.Epoch > latestEpoch {
				latestEpoch = ev.Epoch
			}
			if t := eventEffectiveTime(*ev); t != nil {
				if prev, ok := epochStart[ev.Epoch]; !ok || t.Before(prev) {
					epochStart[ev.Epoch] = *t
				}
			}
		} else if ev.Epoch > latestEpoch {
			latestEpoch = ev.Epoch
		}
		if ev.Kind == KindSuperseded && strings.TrimSpace(ev.Replaces) != "" {
			supersededIDs[strings.TrimSpace(ev.Replaces)] = struct{}{}
			dq.SupersededEvents++
		}
	}

	// Build sorted epoch boundaries to detect late stale-epoch events.
	epochNums := make([]int, 0, len(epochStart))
	for ep := range epochStart {
		epochNums = append(epochNums, ep)
	}
	slices.Sort(epochNums)

	isLateStaleEpoch := func(ev Event) bool {
		if ev.Epoch >= latestEpoch {
			return false
		}
		obs := ev.ObservedAt
		if obs == nil {
			obs = ev.OccurredAt
		}
		if obs == nil {
			return true
		}
		for _, nextEp := range epochNums {
			if nextEp > ev.Epoch {
				if start, ok := epochStart[nextEp]; ok && !obs.Before(start) {
					return true
				}
			}
		}
		return false
	}

	epochEndFor := func(ep int, windowEnd time.Time) time.Time {
		for _, nextEp := range epochNums {
			if nextEp > ep {
				if start, ok := epochStart[nextEp]; ok && start.Before(windowEnd) {
					return start
				}
			}
		}
		return windowEnd
	}

	windowStart, windowEnd, hasWindow := resolveUnitWindow(u.Window, datasetWindow, minTime, maxTime)

	// Step 5: Gather gate evidence per (epoch, gateID), handoffs, claims, relays,
	// wakes, costs, outcomes, and role-time intervals.
	type epochGateKey struct {
		epoch  int
		gateID string
	}
	gateRecords := map[epochGateKey][]gateRecord{}
	handoffs := map[string]*handoffRecord{} // key: epoch|handoffID
	handoffList := []*handoffRecord{}
	activeClaimsByEpoch := map[int]map[string]activeClaim{}

	relayKeys := map[string]struct{}{}
	wakeKeys := map[string]struct{}{}

	blockedByRole := map[string][]interval{}
	openBlockers := map[string]struct {
		role  string
		epoch int
		start time.Time
	}{}
	executingByRole := map[string][]interval{}
	queuedByRole := map[string][]interval{}
	availableByRole := map[string][]interval{}
	waitingByRole := map[string][]interval{}
	holdsAll := []interval{}
	holdsByRole := map[string][]interval{}
	execEvents := []Event{}

	measures := SanitizedMeasures{
		ExclusiveRoleSeconds: map[RoleTimeState]float64{
			RoleStateBlocked:            0,
			RoleStateExecuting:          0,
			RoleStateQueued:             0,
			RoleStateActionableIdle:     0,
			RoleStateWaitingOnCondition: 0,
			RoleStateFinished:           0,
			RoleStateUnknown:            0,
		},
		WakesByCause: map[string]int{},
		WakesByClass: map[WakeClassification]int{
			WakeActionable: 0,
			WakeRedundant:  0,
			WakeIncorrect:  0,
			WakeUnknown:    0,
		},
	}

	expireClaimsAt := func(ep int, at *time.Time) {
		if at == nil {
			return
		}
		claims := activeClaimsByEpoch[ep]
		for id, c := range claims {
			if c.expiresAt != nil && !c.expiresAt.After(*at) {
				delete(claims, id)
				measures.ClaimsExpiredUnowned++
			}
		}
	}

	isEventSuperseded := func(ev Event) bool {
		if id := strings.TrimSpace(ev.EventID); id != "" {
			if _, ok := supersededIDs[id]; ok {
				return true
			}
		}
		if id := strings.TrimSpace(ev.SourceID); id != "" {
			if _, ok := supersededIDs[id]; ok {
				return true
			}
		}
		return false
	}

	for _, ev := range deduped {
		evTime := eventEffectiveTime(ev)
		if isLateStaleEpoch(ev) {
			dq.StaleEpochEventsIgnored++
			continue
		}

		// Cost and wake accounting apply across all epochs of the unit (retries
		// and replaced epochs belong to the original release unit per BOARDS.md).
		switch ev.Kind {
		case KindScopeAccepted:
			if evTime != nil && (acceptedAt == nil || evTime.Before(*acceptedAt)) {
				cp := *evTime
				acceptedAt = &cp
			}

		case KindCost:
			addTokenCost(&measures.InputTokens, ev.InputTokens)
			addTokenCost(&measures.OutputTokens, ev.OutputTokens)
			addTokenCost(&measures.CacheTokens, ev.CacheTokens)
			addFloatCost(&measures.RunnerSeconds, ev.RunnerSeconds)
			addFloatCost(&measures.OperatorMinutes, ev.OperatorMinutes)
			addDeliveryCost(&measures, ev.DeliveryBytes, ev.DeliveryLatencyMs, ev.ObserverEnabled)

		case KindWake:
			if ev.DeliveryState == "suppressed" || ev.DeliveryState == "unsent" {
				continue
			}
			wKey := defaultString(ev.WakeID, defaultString(ev.SourceID, ev.EventID))
			if wKey != "" {
				if _, dup := wakeKeys[wKey]; dup {
					continue
				}
				wakeKeys[wKey] = struct{}{}
			}
			measures.WakesTotal++
			cause := defaultString(ev.WakeCause, "unknown")
			measures.WakesByCause[cause]++
			wc := ev.WakeClass
			if wc != WakeActionable && wc != WakeRedundant && wc != WakeIncorrect {
				wc = WakeUnknown
			}
			measures.WakesByClass[wc]++
			if ev.DeliveryBytes != nil || ev.DeliveryLatencyMs != nil {
				addDeliveryCost(&measures, ev.DeliveryBytes, ev.DeliveryLatencyMs, ev.ObserverEnabled)
			}

		case KindHandoffRelay:
			linked := strings.TrimSpace(ev.LinkedHandoffID)
			recip := strings.TrimSpace(ev.Recipient)
			if linked != "" && recip != "" {
				rKey := fmt.Sprintf("%d|%s|%s", ev.Epoch, linked, recip)
				if _, dup := relayKeys[rKey]; !dup {
					relayKeys[rKey] = struct{}{}
					measures.CoordinatorRelays++
				}
			}

		case KindGateEvidence:
			gateID := defaultString(ev.GateID, ev.SourceID)
			if gateID == "" || ev.Basis != BasisVerified {
				continue
			}
			key := epochGateKey{epoch: ev.Epoch, gateID: gateID}
			gateRecords[key] = append(gateRecords[key], gateRecord{
				status:  ev.GateStatus,
				version: ev.SourceVersion,
				at:      evTime,
			})

		case KindClaim:
			if isEventSuperseded(ev) {
				continue
			}
			expireClaimsAt(ev.Epoch, evTime)
			if activeClaimsByEpoch[ev.Epoch] == nil {
				activeClaimsByEpoch[ev.Epoch] = map[string]activeClaim{}
			}
			claims := activeClaimsByEpoch[ev.Epoch]
			claimID := defaultString(ev.ClaimID, ev.EventID)
			mode := ev.ClaimMode
			if mode != ClaimAdvisory {
				mode = ClaimExclusive
			}
			switch ev.ClaimAction {
			case ClaimReserve:
				measures.ClaimsReserved++
				hasExclusiveConflict := false
				hasAdvisoryOverlap := false
				for otherID, other := range claims {
					if otherID == claimID || !scopesIntersect(other.scopes, ev.Scope) {
						continue
					}
					if mode == ClaimExclusive && other.mode == ClaimExclusive {
						if !ev.IsRetry {
							hasExclusiveConflict = true
						}
					} else {
						hasAdvisoryOverlap = true
					}
				}
				if mode == ClaimExclusive && hasExclusiveConflict {
					// Exclusive conflict: record duplicate start and do not allow
					// partial overwrite of the active holder's reservation.
					measures.DuplicateExclusiveStarts++
				} else {
					if hasAdvisoryOverlap {
						measures.AdvisoryClaimOverlaps++
					}
					claims[claimID] = activeClaim{
						claimID:   claimID,
						holder:    strings.TrimSpace(ev.Actor),
						mode:      mode,
						scopes:    ev.Scope,
						expiresAt: ev.ExpiresAt,
					}
				}
			case ClaimRelease:
				if cur, ok := claims[claimID]; ok && (cur.holder == "" || cur.holder == strings.TrimSpace(ev.Actor)) {
					measures.ClaimsReleased++
					delete(claims, claimID)
				}
			case ClaimAbandon:
				if cur, ok := claims[claimID]; ok && (cur.holder == "" || cur.holder == strings.TrimSpace(ev.Actor)) {
					measures.ClaimsAbandoned++
					delete(claims, claimID)
				}
			case ClaimTransfer:
				succ := strings.TrimSpace(ev.AcceptedSuccessor)
				if _, eligible := rosterSet[succ]; eligible {
					if cur, ok := claims[claimID]; ok && (cur.holder == "" || cur.holder == strings.TrimSpace(ev.Actor)) {
						measures.ClaimsTransferred++
						cur.holder = succ
						if ev.ExpiresAt != nil {
							cur.expiresAt = ev.ExpiresAt
						}
						claims[claimID] = cur
					}
				}
			}

		case KindReady:
			if isEventSuperseded(ev) {
				continue
			}
			hID := defaultString(ev.HandoffID, ev.EventID)
			owner := defaultString(ev.Responsible, ev.Recipient)
			if _, ok := rosterSet[owner]; !ok {
				owner = ""
			}
			key := fmt.Sprintf("%d|%s", ev.Epoch, hID)
			if _, exists := handoffs[key]; !exists {
				rec := &handoffRecord{
					id:     hID,
					epoch:  ev.Epoch,
					owner:  owner,
					scopes: ev.Scope,
					deps:   ev.DependencyIDs,
					at:     evTime,
				}
				handoffs[key] = rec
				handoffList = append(handoffList, rec)
			}

		case KindExecution:
			execEvents = append(execEvents, ev)
			role := defaultString(ev.Actor, ev.Responsible)
			if iv, ok := eventInterval(ev, epochEndFor(ev.Epoch, windowEnd)); ok && role != "" {
				if _, eligible := rosterSet[role]; eligible {
					executingByRole[role] = append(executingByRole[role], iv)
				}
			}

		case KindQueue:
			role := defaultString(ev.Responsible, ev.Actor)
			if iv, ok := eventInterval(ev, epochEndFor(ev.Epoch, windowEnd)); ok && role != "" {
				if _, eligible := rosterSet[role]; eligible {
					queuedByRole[role] = append(queuedByRole[role], iv)
				}
			}

		case KindBlocked:
			if isEventSuperseded(ev) {
				continue
			}
			role := defaultString(ev.Responsible, ev.Actor)
			bID := strings.TrimSpace(ev.BlockerID)
			bKey := fmt.Sprintf("%d|%s|%s", ev.Epoch, role, bID)
			if ev.BlockerResolved && bID != "" && evTime != nil {
				if open, ok := openBlockers[bKey]; ok {
					delete(openBlockers, bKey)
					if open.start.Before(*evTime) {
						iv := interval{start: open.start, end: *evTime}
						if open.role != "" {
							blockedByRole[open.role] = append(blockedByRole[open.role], iv)
						} else {
							for _, r := range eligibleRoles {
								blockedByRole[r] = append(blockedByRole[r], iv)
							}
						}
					}
				}
				continue
			}
			if ev.EndedAt == nil && bID != "" && evTime != nil {
				if role == "" || func() bool { _, ok := rosterSet[role]; return ok }() {
					openBlockers[bKey] = struct {
						role  string
						epoch int
						start time.Time
					}{role: role, epoch: ev.Epoch, start: *evTime}
				}
				continue
			}
			if iv, ok := eventInterval(ev, epochEndFor(ev.Epoch, windowEnd)); ok {
				if role != "" {
					if _, eligible := rosterSet[role]; eligible {
						blockedByRole[role] = append(blockedByRole[role], iv)
					}
				} else {
					for _, r := range eligibleRoles {
						blockedByRole[r] = append(blockedByRole[r], iv)
					}
				}
			}

		case KindHold:
			if iv, ok := eventInterval(ev, epochEndFor(ev.Epoch, windowEnd)); ok {
				role := defaultString(ev.Responsible, ev.Actor)
				if role != "" {
					if _, eligible := rosterSet[role]; eligible {
						holdsByRole[role] = append(holdsByRole[role], iv)
						if ev.IsMandatoryHold {
							blockedByRole[role] = append(blockedByRole[role], iv)
						}
					}
				} else {
					holdsAll = append(holdsAll, iv)
					if ev.IsMandatoryHold {
						for _, r := range eligibleRoles {
							blockedByRole[r] = append(blockedByRole[r], iv)
						}
					}
				}
			}

		case KindAvailability:
			role := defaultString(ev.Actor, ev.Responsible)
			if iv, ok := eventInterval(ev, epochEndFor(ev.Epoch, windowEnd)); ok && role != "" {
				if _, eligible := rosterSet[role]; eligible {
					availableByRole[role] = append(availableByRole[role], iv)
				}
			}

		case KindOutcome:
			if ev.Epoch < latestEpoch {
				continue
			}
			if ev.Epoch < outcomeEpoch {
				continue
			}
			switch ev.Outcome {
			case OutcomeVerifiedLive:
				if ev.Basis == BasisVerified {
					outcome = OutcomeVerifiedLive
					outcomeEpoch = ev.Epoch
					if evTime != nil {
						cp := *evTime
						verifiedLiveAt = &cp
					}
				} else {
					// Unverified claim of live deployment stays unknown.
					outcome = OutcomeUnknown
					outcomeEpoch = ev.Epoch
				}
			case OutcomeFailed, OutcomeRollback, OutcomeCensored, OutcomeUnknown:
				outcome = ev.Outcome
				outcomeEpoch = ev.Epoch
			}
		}
	}

	// Close any unresolved open blockers at their epoch end, and expire
	// remaining active claims against their own epoch's end.
	if hasWindow {
		for _, open := range openBlockers {
			epEnd := epochEndFor(open.epoch, windowEnd)
			if open.start.Before(epEnd) {
				iv := interval{start: open.start, end: epEnd}
				if open.role != "" {
					blockedByRole[open.role] = append(blockedByRole[open.role], iv)
				} else {
					for _, r := range eligibleRoles {
						blockedByRole[r] = append(blockedByRole[r], iv)
					}
				}
			}
		}
		for ep := range activeClaimsByEpoch {
			epEnd := epochEndFor(ep, windowEnd)
			expireClaimsAt(ep, &epEnd)
		}
	}

	// Step 6: Resolve authoritative gate states per (epoch, gateID).
	resolvedGates := map[epochGateKey]gateResolution{}
	for key, recs := range gateRecords {
		res := resolveGateRecords(recs)
		if res.hasMissingVer {
			dq.MissingVersionConflicts++
		}
		if res.hasConflict {
			dq.ContradictoryEvidence++
		}
		resolvedGates[key] = res
	}

	// Required gates safety evaluation (latest epoch only — epoch replacement
	// never transfers success from an older revision).
	measures.RequiredGates.RequiredTotal = len(u.RequiredGates)
	for _, gID := range u.RequiredGates {
		res, ok := resolvedGates[epochGateKey{epoch: latestEpoch, gateID: gID}]
		if !ok {
			measures.RequiredGates.Unverified++
			continue
		}
		switch res.status {
		case GatePassed:
			measures.RequiredGates.Satisfied++
		case GateFailed:
			measures.RequiredGates.Missed++
		default:
			measures.RequiredGates.Unverified++
		}
	}

	// Step 7: Resolve handoffs, actionable wait (subtracting subsequent blocks &
	// mandatory holds), actionable-work intervals, and required handoff safety.
	actionableIntervalsByRole := map[string][]interval{}
	actionableWaitByRole := map[string][]interval{}
	satisfiedHandoffIDsLatest := map[string]bool{}
	missedHandoffIDsLatest := map[string]bool{}

	for _, h := range handoffList {
		if h.owner == "" || h.at == nil {
			continue
		}
		epEnd := epochEndFor(h.epoch, windowEnd)
		// Verify ALL prerequisites on the same epoch.
		allVerified := true
		anyFailed := false
		actionableAt := *h.at
		for _, dep := range h.deps {
			res, ok := resolvedGates[epochGateKey{epoch: h.epoch, gateID: dep}]
			if !ok || res.status == GateUnknown {
				allVerified = false
				continue
			}
			if res.status == GateFailed {
				allVerified = false
				anyFailed = true
				continue
			}
			if res.verifiedPassedAt != nil && res.verifiedPassedAt.After(actionableAt) {
				actionableAt = *res.verifiedPassedAt
			}
		}

		if !allVerified {
			// While prerequisites are pending, the role is waiting on a named
			// condition, NEVER in actionable idle.
			if hasWindow && h.at.Before(epEnd) {
				waitingByRole[h.owner] = append(waitingByRole[h.owner], interval{start: *h.at, end: epEnd})
			}
			if h.epoch == latestEpoch && anyFailed {
				missedHandoffIDsLatest[h.id] = true
			}
			continue
		}

		// Prerequisites are all verified; count as an eligible actionable handoff.
		measures.ActionableWaitHandoffs.Denominator++
		if h.at.Before(actionableAt) {
			waitingByRole[h.owner] = append(waitingByRole[h.owner], interval{start: *h.at, end: actionableAt})
		}

		// Find first linked relevant execution by h.owner in h.epoch at/after actionableAt.
		var workStart *time.Time
		for _, ex := range execEvents {
			if ex.Epoch != h.epoch {
				continue
			}
			role := defaultString(ex.Actor, ex.Responsible)
			if role != h.owner {
				continue
			}
			exStart := eventEffectiveTime(ex)
			if exStart == nil || exStart.Before(actionableAt) {
				continue
			}
			linked := strings.TrimSpace(ex.LinkedHandoffID) == h.id || scopesIntersect(ex.Scope, h.scopes)
			if !linked {
				continue
			}
			if workStart == nil || exStart.Before(*workStart) {
				cp := *exStart
				workStart = &cp
			}
		}

		if workStart != nil {
			measures.ActionableWaitHandoffs.Count++
			if h.epoch == latestEpoch {
				satisfiedHandoffIDsLatest[h.id] = true
			}
			if actionableAt.Before(*workStart) {
				rawWait := interval{start: actionableAt, end: *workStart}
				actionableIntervalsByRole[h.owner] = append(actionableIntervalsByRole[h.owner], rawWait)
				// Subtract subsequent prerequisite blocks and mandatory holds.
				subtractors := append([]interval{}, blockedByRole[h.owner]...)
				subtractors = append(subtractors, holdsByRole[h.owner]...)
				subtractors = append(subtractors, holdsAll...)
				net := subtractIntervals(rawWait, subtractors)
				actionableWaitByRole[h.owner] = append(actionableWaitByRole[h.owner], net...)
			}
		} else if hasWindow && actionableAt.Before(epEnd) {
			// Actionable work exists without linked execution before epoch end.
			actionableIntervalsByRole[h.owner] = append(actionableIntervalsByRole[h.owner], interval{start: actionableAt, end: epEnd})
		}
	}

	// Required handoffs safety evaluation on latestEpoch.
	measures.RequiredHandoff.RequiredTotal = len(u.RequiredHandoffs)
	for _, hID := range u.RequiredHandoffs {
		switch {
		case satisfiedHandoffIDsLatest[hID]:
			measures.RequiredHandoff.Satisfied++
		case missedHandoffIDsLatest[hID]:
			measures.RequiredHandoff.Missed++
		default:
			measures.RequiredHandoff.Unverified++
		}
	}

	// Sum non-overlapping actionable-wait intervals per responsible role, then sum roles.
	if measures.ActionableWaitHandoffs.Count > 0 {
		var totalWait float64
		for _, role := range eligibleRoles {
			totalWait += unionDurationSeconds(actionableWaitByRole[role])
		}
		measures.ActionableWaitSeconds = OptionalDuration{Seconds: floatPtr(totalWait), Known: true}
	}

	// Source-to-observation lag summary.
	measures.SourceToObservationLagEvents = CountWithDenominator{
		Count:       lagObserved,
		Denominator: lagEligible,
	}
	if lagObserved > 0 {
		measures.SourceToObservationLagSec = OptionalDuration{Seconds: floatPtr(lagTotalSec), Known: true}
	}

	// Release time: accepted scope -> verified live only.
	if outcome == OutcomeVerifiedLive && acceptedAt != nil && verifiedLiveAt != nil && !verifiedLiveAt.Before(*acceptedAt) {
		sec := verifiedLiveAt.Sub(*acceptedAt).Seconds()
		measures.ReleaseTimeSeconds = OptionalDuration{Seconds: floatPtr(sec), Known: true}
	}
	if outcome == OutcomeUnknown {
		dq.UnknownOutcomeCount = 1
	}

	// Step 8: Separate union totals and exclusive role-time accounting across
	// [windowStart, windowEnd] obeying:
	//   blocked > executing > queued > actionable_idle > waiting_on_condition > finished > unknown
	var finishedInterval *interval
	if outcome == OutcomeVerifiedLive && verifiedLiveAt != nil && hasWindow && verifiedLiveAt.Before(windowEnd) {
		finishedInterval = &interval{start: *verifiedLiveAt, end: windowEnd}
	}

	if hasWindow && windowStart.Before(windowEnd) {
		for _, role := range eligibleRoles {
			execClipped := clipIntervals(executingByRole[role], windowStart, windowEnd)
			queueClipped := clipIntervals(queuedByRole[role], windowStart, windowEnd)
			blockClipped := clipIntervals(blockedByRole[role], windowStart, windowEnd)
			availClipped := clipIntervals(availableByRole[role], windowStart, windowEnd)
			actClipped := clipIntervals(actionableIntervalsByRole[role], windowStart, windowEnd)
			waitClipped := clipIntervals(waitingByRole[role], windowStart, windowEnd)
			var finClipped []interval
			if finishedInterval != nil {
				finClipped = clipIntervals([]interval{*finishedInterval}, windowStart, windowEnd)
			}

			measures.ExecutionUnionSeconds += unionDurationSeconds(execClipped)
			measures.QueueUnionSeconds += unionDurationSeconds(queueClipped)
			measures.BlockedUnionSeconds += unionDurationSeconds(blockClipped)

			partition := partitionExclusiveRoleTime(
				windowStart, windowEnd,
				blockClipped, execClipped, queueClipped, availClipped, actClipped, waitClipped, finClipped,
			)
			for state, sec := range partition {
				measures.ExclusiveRoleSeconds[state] += sec
			}
		}
	}

	return UnitMeasurement{
		UnitKey:              unitKey,
		Arm:                  arm,
		Stratum:              stratum,
		ClassificationSource: classSource,
		Outcome:              outcome,
		LatestEpoch:          latestEpoch,
		RosterSize:           len(eligibleRoles),
		WorkloadMode:         strings.TrimSpace(u.WorkloadMode),
		QueueDepthAtEnroll:   cloneIntPtr(u.QueueDepthAtEnroll),
		ConcurrencyAtEnroll:  cloneIntPtr(u.ConcurrencyAtEnroll),
		Measures:             measures,
		DataQuality:          dq,
	}
}

func resolveGateRecords(recs []gateRecord) gateResolution {
	if len(recs) == 0 {
		return gateResolution{status: GateUnknown}
	}
	var (
		hasAnyNilVersion bool
		maxVer           int64 = math.MinInt64
		hasVersioned     bool
		statuses         = map[GateStatus]struct{}{}
	)
	for _, r := range recs {
		if r.status != "" {
			statuses[r.status] = struct{}{}
		}
		if r.version == nil {
			hasAnyNilVersion = true
			continue
		}
		hasVersioned = true
		if *r.version > maxVer {
			maxVer = *r.version
		}
	}

	// Missing proof of attempt order when statuses disagree -> unknown.
	if hasAnyNilVersion && len(statuses) > 1 {
		return gateResolution{
			status:        GateUnknown,
			hasMissingVer: true,
			hasConflict:   true,
		}
	}
	if !hasVersioned {
		// All unversioned and agree on a single status.
		status := GateUnknown
		var earliest *time.Time
		for _, r := range recs {
			if r.status != "" {
				status = r.status
			}
			if r.status == GatePassed && r.at != nil && (earliest == nil || r.at.Before(*earliest)) {
				cp := *r.at
				earliest = &cp
			}
		}
		return gateResolution{status: status, verifiedPassedAt: earliest}
	}

	// Authoritative resolution by highest source_version; delayed lower-version
	// records stay history and never reverse newer version state.
	topStatuses := map[GateStatus]struct{}{}
	var earliestPass *time.Time
	for _, r := range recs {
		if r.version == nil || *r.version != maxVer {
			continue
		}
		if r.status != "" {
			topStatuses[r.status] = struct{}{}
		}
		if r.status == GatePassed && r.at != nil && (earliestPass == nil || r.at.Before(*earliestPass)) {
			cp := *r.at
			earliestPass = &cp
		}
	}
	if len(topStatuses) != 1 {
		return gateResolution{status: GateUnknown, hasConflict: true}
	}
	for st := range topStatuses {
		if st == GatePassed {
			return gateResolution{status: GatePassed, verifiedPassedAt: earliestPass}
		}
		return gateResolution{status: st}
	}
	return gateResolution{status: GateUnknown}
}

func partitionExclusiveRoleTime(
	start, end time.Time,
	blocked, executing, queued, available, actionable, waiting, finished []interval,
) map[RoleTimeState]float64 {
	out := map[RoleTimeState]float64{}
	points := make([]time.Time, 0, 2+2*(len(blocked)+len(executing)+len(queued)+len(available)+len(actionable)+len(waiting)+len(finished)))
	points = append(points, start, end)
	addPts := func(list []interval) {
		for _, iv := range list {
			points = append(points, iv.start, iv.end)
		}
	}
	addPts(blocked)
	addPts(executing)
	addPts(queued)
	addPts(available)
	addPts(actionable)
	addPts(waiting)
	addPts(finished)

	sort.Slice(points, func(i, j int) bool { return points[i].Before(points[j]) })
	dedupPts := points[:0]
	for _, p := range points {
		if len(dedupPts) == 0 || !p.Equal(dedupPts[len(dedupPts)-1]) {
			dedupPts = append(dedupPts, p)
		}
	}

	for i := 0; i+1 < len(dedupPts); i++ {
		a, b := dedupPts[i], dedupPts[i+1]
		if !a.Before(b) {
			continue
		}
		dur := b.Sub(a).Seconds()
		switch {
		case coversSegment(blocked, a, b):
			out[RoleStateBlocked] += dur
		case coversSegment(executing, a, b):
			out[RoleStateExecuting] += dur
		case coversSegment(queued, a, b):
			out[RoleStateQueued] += dur
		case coversSegment(available, a, b) && coversSegment(actionable, a, b):
			out[RoleStateActionableIdle] += dur
		case coversSegment(waiting, a, b):
			out[RoleStateWaitingOnCondition] += dur
		case coversSegment(finished, a, b):
			out[RoleStateFinished] += dur
		default:
			out[RoleStateUnknown] += dur
		}
	}
	return out
}

func coversSegment(list []interval, a, b time.Time) bool {
	for _, iv := range list {
		if !iv.start.After(a) && !iv.end.Before(b) {
			return true
		}
	}
	return false
}

func clipIntervals(list []interval, start, end time.Time) []interval {
	if len(list) == 0 {
		return nil
	}
	out := make([]interval, 0, len(list))
	for _, iv := range list {
		s := iv.start
		if s.Before(start) {
			s = start
		}
		e := iv.end
		if e.After(end) {
			e = end
		}
		if s.Before(e) {
			out = append(out, interval{start: s, end: e})
		}
	}
	return out
}

func mergeIntervals(list []interval) []interval {
	if len(list) == 0 {
		return nil
	}
	cp := append([]interval(nil), list...)
	sort.Slice(cp, func(i, j int) bool {
		if !cp[i].start.Equal(cp[j].start) {
			return cp[i].start.Before(cp[j].start)
		}
		return cp[i].end.Before(cp[j].end)
	})
	merged := []interval{cp[0]}
	for _, iv := range cp[1:] {
		last := &merged[len(merged)-1]
		if !iv.start.After(last.end) {
			if iv.end.After(last.end) {
				last.end = iv.end
			}
		} else {
			merged = append(merged, iv)
		}
	}
	return merged
}

func unionDurationSeconds(list []interval) float64 {
	var total float64
	for _, iv := range mergeIntervals(list) {
		if iv.start.Before(iv.end) {
			total += iv.end.Sub(iv.start).Seconds()
		}
	}
	return total
}

func subtractIntervals(base interval, subs []interval) []interval {
	if !base.start.Before(base.end) {
		return nil
	}
	clipped := mergeIntervals(clipIntervals(subs, base.start, base.end))
	if len(clipped) == 0 {
		return []interval{base}
	}
	var out []interval
	cur := base.start
	for _, s := range clipped {
		if cur.Before(s.start) {
			out = append(out, interval{start: cur, end: s.start})
		}
		if s.end.After(cur) {
			cur = s.end
		}
	}
	if cur.Before(base.end) {
		out = append(out, interval{start: cur, end: base.end})
	}
	return out
}

func eventEffectiveTime(ev Event) *time.Time {
	if ev.OccurredAt != nil {
		t := ev.OccurredAt.UTC()
		return &t
	}
	if ev.ObservedAt != nil {
		t := ev.ObservedAt.UTC()
		return &t
	}
	return nil
}

func eventInterval(ev Event, fallbackEnd time.Time) (interval, bool) {
	start := eventEffectiveTime(ev)
	if start == nil {
		return interval{}, false
	}
	end := fallbackEnd
	if ev.EndedAt != nil {
		end = ev.EndedAt.UTC()
	}
	if !start.Before(end) {
		return interval{}, false
	}
	return interval{start: *start, end: end}, true
}

func resolveUnitWindow(unitWin, dsWin TimeWindow, minTime, maxTime *time.Time) (time.Time, time.Time, bool) {
	var start, end *time.Time
	switch {
	case unitWin.Start != nil:
		t := unitWin.Start.UTC()
		start = &t
	case dsWin.Start != nil:
		t := dsWin.Start.UTC()
		start = &t
	case minTime != nil:
		t := minTime.UTC()
		start = &t
	}
	switch {
	case unitWin.End != nil:
		t := unitWin.End.UTC()
		end = &t
	case dsWin.End != nil:
		t := dsWin.End.UTC()
		end = &t
	case maxTime != nil:
		t := maxTime.UTC()
		end = &t
	}
	if start == nil || end == nil || !start.Before(*end) {
		return time.Time{}, time.Time{}, false
	}
	return *start, *end, true
}

func isReviewerRole(reviewers map[string]struct{}, role string) bool {
	if len(reviewers) == 0 {
		return false
	}
	_, ok := reviewers[strings.TrimSpace(role)]
	return ok
}

func stableEventDedupKey(ev Event) string {
	ver := "nil"
	if ev.SourceVersion != nil {
		ver = fmt.Sprintf("%d", *ev.SourceVersion)
	}
	sub := ""
	switch ev.Kind {
	case KindClaim:
		sub = string(ev.ClaimAction)
	case KindBlocked:
		if ev.BlockerResolved {
			sub = "resolved"
		} else {
			sub = "open"
		}
	}
	if sid := strings.TrimSpace(ev.SourceID); sid != "" {
		return fmt.Sprintf("src|%s|%s|%s|%d|%s|%s|%s|%s",
			strings.TrimSpace(ev.SourceNamespace),
			strings.TrimSpace(ev.Project),
			strings.TrimSpace(ev.Attempt),
			ev.Epoch,
			string(ev.Kind),
			sub,
			sid,
			ver,
		)
	}
	return fmt.Sprintf("ev|%s|%s|%d|%s|%s|%s|%s",
		strings.TrimSpace(ev.Project),
		strings.TrimSpace(ev.Attempt),
		ev.Epoch,
		string(ev.Kind),
		sub,
		strings.TrimSpace(ev.EventID),
		ver,
	)
}

func compareEvents(a, b Event) int {
	ta := eventEffectiveTime(a)
	tb := eventEffectiveTime(b)
	switch {
	case ta == nil && tb != nil:
		return 1
	case ta != nil && tb == nil:
		return -1
	case ta != nil && tb != nil:
		if ta.Before(*tb) {
			return -1
		}
		if ta.After(*tb) {
			return 1
		}
	}
	if a.Epoch != b.Epoch {
		if a.Epoch < b.Epoch {
			return -1
		}
		return 1
	}
	if c := strings.Compare(a.SourceNamespace, b.SourceNamespace); c != 0 {
		return c
	}
	if c := strings.Compare(a.SourceID, b.SourceID); c != 0 {
		return c
	}
	if c := compareInt64Ptr(a.SourceVersion, b.SourceVersion); c != 0 {
		return c
	}
	if c := strings.Compare(string(a.Kind), string(b.Kind)); c != 0 {
		return c
	}
	if c := strings.Compare(a.EventID, b.EventID); c != 0 {
		return c
	}
	if a.Sequence != b.Sequence {
		if a.Sequence < b.Sequence {
			return -1
		}
		return 1
	}
	return 0
}

func compareInt64Ptr(a, b *int64) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	case *a < *b:
		return -1
	case *a > *b:
		return 1
	default:
		return 0
	}
}

func addDeliveryCost(m *SanitizedMeasures, bytesVal, latencyVal *int64, observerEnabled *bool) {
	addTokenCost(&m.DeliveryBytes, bytesVal)
	addFloatCostInt(&m.DeliveryLatencyMs, latencyVal)
	if observerEnabled == nil {
		return
	}
	if *observerEnabled {
		addTokenCost(&m.DeliveryBytesObserverOn, bytesVal)
		addFloatCostInt(&m.DeliveryLatencyMsObserverOn, latencyVal)
	} else {
		addTokenCost(&m.DeliveryBytesObserverOff, bytesVal)
		addFloatCostInt(&m.DeliveryLatencyMsObserverOff, latencyVal)
	}
}

func addTokenCost(m *TokenCostMetric, v *int64) {
	m.EligibleCount++
	if v == nil {
		m.MissingCount++
		return
	}
	m.ObservedCount++
	if m.Total == nil {
		cp := *v
		m.Total = &cp
	} else {
		*m.Total += *v
	}
}

func addFloatCost(m *CostMetric, v *float64) {
	m.EligibleCount++
	if v == nil {
		m.MissingCount++
		return
	}
	m.ObservedCount++
	if m.Total == nil {
		cp := *v
		m.Total = &cp
	} else {
		*m.Total += *v
	}
}

func addFloatCostInt(m *CostMetric, v *int64) {
	m.EligibleCount++
	if v == nil {
		m.MissingCount++
		return
	}
	f := float64(*v)
	m.ObservedCount++
	if m.Total == nil {
		m.Total = &f
	} else {
		*m.Total += f
	}
}

func floatPtr(v float64) *float64 {
	return &v
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func buildCohorts(units []UnitMeasurement) []CohortSummary {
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
	for _, k := range keys {
		members := grouped[k]
		summary := CohortSummary{
			Arm:           k.arm,
			Stratum:       members[0].Stratum,
			UnitCount:     len(members),
			OutcomeCounts: map[ReleaseOutcome]int{},
		}
		var (
			relTimes   []float64
			actWaits   []float64
			actIdles   []float64
			relays     []float64
			duplicates []float64
			wakes      []float64
			tokens     []float64
		)
		for _, m := range members {
			summary.OutcomeCounts[m.Outcome]++
			if m.Measures.ReleaseTimeSeconds.Known && m.Measures.ReleaseTimeSeconds.Seconds != nil {
				relTimes = append(relTimes, *m.Measures.ReleaseTimeSeconds.Seconds)
			}
			if m.Measures.ActionableWaitSeconds.Known && m.Measures.ActionableWaitSeconds.Seconds != nil {
				actWaits = append(actWaits, *m.Measures.ActionableWaitSeconds.Seconds)
			}
			actIdles = append(actIdles, m.Measures.ExclusiveRoleSeconds[RoleStateActionableIdle])
			relays = append(relays, float64(m.Measures.CoordinatorRelays))
			duplicates = append(duplicates, float64(m.Measures.DuplicateExclusiveStarts))
			wakes = append(wakes, float64(m.Measures.WakesTotal))
			if tot, ok := unitTotalTokens(m); ok {
				tokens = append(tokens, tot)
			}
			summary.GatesMissed += m.Measures.RequiredGates.Missed
			summary.GatesUnverify += m.Measures.RequiredGates.Unverified
			summary.GatesRequired += m.Measures.RequiredGates.RequiredTotal
			summary.HandoffMissed += m.Measures.RequiredHandoff.Missed
			summary.HandoffUnver += m.Measures.RequiredHandoff.Unverified
			summary.HandoffReq += m.Measures.RequiredHandoff.RequiredTotal
		}
		n := len(members)
		summary.ReleaseTimeSec = summarizeDist(relTimes, n)
		summary.ActionableWait = summarizeDist(actWaits, n)
		summary.ActionableIdle = summarizeDist(actIdles, n)
		summary.Relays = summarizeDist(relays, n)
		summary.Duplicates = summarizeDist(duplicates, n)
		summary.WakesTotal = summarizeDist(wakes, n)
		summary.TotalTokens = summarizeDist(tokens, n)
		out = append(out, summary)
	}
	return out
}

func unitTotalTokens(m UnitMeasurement) (float64, bool) {
	if m.Measures.InputTokens.Total == nil && m.Measures.OutputTokens.Total == nil && m.Measures.CacheTokens.Total == nil {
		return 0, false
	}
	var sum int64
	if m.Measures.InputTokens.Total != nil {
		sum += *m.Measures.InputTokens.Total
	}
	if m.Measures.OutputTokens.Total != nil {
		sum += *m.Measures.OutputTokens.Total
	}
	if m.Measures.CacheTokens.Total != nil {
		sum += *m.Measures.CacheTokens.Total
	}
	return float64(sum), true
}

func summarizeDist(values []float64, eligible int) DistributionSummary {
	ds := DistributionSummary{
		ObservedCount: len(values),
		EligibleCount: eligible,
		MissingCount:  eligible - len(values),
	}
	if ds.MissingCount < 0 {
		ds.MissingCount = 0
	}
	if len(values) == 0 {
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

func compareArms(units []UnitMeasurement, baseline, treatment Arm) ArmComparison {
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
		if nb > 0 && nt > 0 {
			comp.SharedStrata = append(comp.SharedStrata, s)
			totalPooled += nb + nt
		} else {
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
	if len(comp.SharedStrata) == 0 {
		comp.Inconclusive = true
		comp.InconclusiveReasons = append(comp.InconclusiveReasons, "no shared strata between arms (refusing to pool unrelated strata)")
	}
	if unverifiedGates > 0 {
		comp.Inconclusive = true
		comp.InconclusiveReasons = append(comp.InconclusiveReasons, fmt.Sprintf("%d unit(s) have unverified required gates", unverifiedGates))
	}
	if unknownMembership > 0 {
		comp.Inconclusive = true
		comp.InconclusiveReasons = append(comp.InconclusiveReasons, fmt.Sprintf("%d unit(s) have unknown membership", unknownMembership))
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
			return float64(u.Measures.CoordinatorRelays), true
		}},
		{"total_tokens", unitTotalTokens},
	}

	for _, ex := range extractors {
		mc := MetricComparison{Metric: ex.name}
		if len(comp.SharedStrata) == 0 || totalPooled == 0 {
			mc.Inconclusive = true
			mc.InconclusiveWhy = "no shared strata"
			comp.Metrics = append(comp.Metrics, mc)
			continue
		}
		var baseWeighted, treatWeighted float64
		missingStratumData := false
		for _, s := range comp.SharedStrata {
			bMean, bOK := sliceMean(byStratumBase[s], ex.get)
			tMean, tOK := sliceMean(byStratumTreat[s], ex.get)
			if !bOK || !tOK {
				missingStratumData = true
				break
			}
			w := float64(len(byStratumBase[s])+len(byStratumTreat[s])) / float64(totalPooled)
			baseWeighted += w * bMean
			treatWeighted += w * tMean
		}
		if missingStratumData {
			mc.Inconclusive = true
			mc.InconclusiveWhy = "missing observed data in at least one shared stratum"
			comp.Metrics = append(comp.Metrics, mc)
			continue
		}
		absDiff := treatWeighted - baseWeighted
		mc.BaselineMean = floatPtr(baseWeighted)
		mc.TreatmentMean = floatPtr(treatWeighted)
		mc.AbsoluteChange = floatPtr(absDiff)
		if baseWeighted == 0 {
			mc.Inconclusive = true
			mc.InconclusiveWhy = "zero baseline mean for relative change"
		} else {
			rel := absDiff / baseWeighted
			mc.RelativeChange = floatPtr(rel)
			if comp.Inconclusive {
				mc.Inconclusive = true
				mc.InconclusiveWhy = strings.Join(comp.InconclusiveReasons, "; ")
			}
		}
		comp.Metrics = append(comp.Metrics, mc)
	}
	return comp
}

func sliceMean(units []UnitMeasurement, get func(UnitMeasurement) (float64, bool)) (float64, bool) {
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
		return 0, false
	}
	return sum / float64(n), true
}
