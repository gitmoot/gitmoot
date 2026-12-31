package boardreplay

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

type interval struct {
	start time.Time
	end   time.Time
}

type activeClaim struct {
	holder    string
	mode      ClaimMode
	scopes    []string
	expiresAt *time.Time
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

// openBlockerGroup tracks every currently blocked role (and its earliest open
// source timestamp) for one (epoch, blocker_id) pair. Role "" represents a
// unit-wide blocker applying to all eligible roles.
type openBlockerGroup struct {
	epoch int
	roles map[string]time.Time
}

// Comparable value types so KindCost plugs into the same unified per-source
// version resolver as gates and outcomes.
type optInt64 struct {
	set bool
	val int64
}

type optFloat64 struct {
	set bool
	val float64
}

type optBool struct {
	set bool
	val bool
}

type costPayload struct {
	in       optInt64
	out      optInt64
	cache    optInt64
	runner   optFloat64
	operator optFloat64
	delBytes optInt64
	delLat   optInt64
	observer optBool
}

func makeCostPayload(ev Event) costPayload {
	var p costPayload
	if ev.InputTokens != nil {
		p.in = optInt64{set: true, val: *ev.InputTokens}
	}
	if ev.OutputTokens != nil {
		p.out = optInt64{set: true, val: *ev.OutputTokens}
	}
	if ev.CacheTokens != nil {
		p.cache = optInt64{set: true, val: *ev.CacheTokens}
	}
	if ev.RunnerSeconds != nil {
		p.runner = optFloat64{set: true, val: *ev.RunnerSeconds}
	}
	if ev.OperatorMinutes != nil {
		p.operator = optFloat64{set: true, val: *ev.OperatorMinutes}
	}
	if ev.DeliveryBytes != nil {
		p.delBytes = optInt64{set: true, val: *ev.DeliveryBytes}
	}
	if ev.DeliveryLatencyMs != nil {
		p.delLat = optInt64{set: true, val: *ev.DeliveryLatencyMs}
	}
	if ev.ObserverEnabled != nil {
		p.observer = optBool{set: true, val: *ev.ObserverEnabled}
	}
	return p
}

func (o optInt64) ptr() *int64 {
	if !o.set {
		return nil
	}
	v := o.val
	return &v
}

func (o optFloat64) ptr() *float64 {
	if !o.set {
		return nil
	}
	v := o.val
	return &v
}

func (o optBool) ptr() *bool {
	if !o.set {
		return nil
	}
	v := o.val
	return &v
}

// replayUnit runs Stages 1-5 on one release unit and returns its sanitized,
// independent per-unit measurement record.
func replayUnit(unitKey string, u UnitInput, datasetWindow TimeWindow, defaultClassSource string) UnitMeasurement {
	arm := normalizeArm(u.Arm)
	stratum := u.Stratum.normalized()
	classSource := defaultClassSource
	if strings.TrimSpace(u.ClassificationSource) != "" {
		classSource = normalizeClassificationSource(u.ClassificationSource)
	}

	norm := ingestAndNormalize(u, datasetWindow)
	dq := norm.dq

	// Stage 4: Separate historical work/cost/wake/relay/blocker/claim accounting
	// from readiness/gate/outcome state advancement.
	type epochGateKey struct {
		epoch  int
		gateID string
	}
	gateByKey := map[epochGateKey][]versionedRecord[GateStatus]{}
	verifiedOutcomes := []versionedRecord[ReleaseOutcome]{}
	observedOutcome := OutcomeUnknown
	hasObservedOutcome := false
	var acceptedAt *time.Time

	costBySource := map[string][]versionedRecord[costPayload]{}
	costSourceOrder := []string{}

	handoffs := map[string]*handoffRecord{}
	handoffList := []*handoffRecord{}
	activeClaimsByEpoch := map[int]map[string]activeClaim{}

	relayKeys := map[string]struct{}{}
	wakeKeys := map[string]struct{}{}
	relayCount := 0
	wakeCount := 0
	dupExclusiveCount := 0

	// Per-stream coverage observation flags (so an unrelated event never implies
	// zero relays, wakes, duplicate starts, or role-time).
	hasRelayStream := false
	hasWakeStream := false
	hasClaimStream := false
	hasRoleTimeStream := false

	// Timing unknownness flags for missing source boundaries or missing resolutions.
	blockerTimingUnknown := false
	execTimingUnknown := false
	queueTimingUnknown := false

	blockedByRole := map[string][]interval{}
	openBlockers := map[string]*openBlockerGroup{}
	executingByRole := map[string][]interval{}
	queuedByRole := map[string][]interval{}
	availableByRole := map[string][]interval{}
	waitingByRole := map[string][]interval{}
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

	for _, ev := range norm.events {
		if sup, unauth := matchSupersession(ev, norm.supRules, norm.owner); sup {
			dq.SupersededEvents++
			continue
		} else if unauth {
			dq.UnauthorizedIgnored++
		}

		srcTime := eventSourceTime(ev)
		ordTime := eventOrderTime(ev)

		// --- 4A: Unit-wide cost and wake accounting (all epochs, never stale-skipped) ---
		switch ev.Kind {
		case KindCost:
			sKey := eventSourceKey(ev)
			if _, exists := costBySource[sKey]; !exists {
				costSourceOrder = append(costSourceOrder, sKey)
			}
			costBySource[sKey] = append(costBySource[sKey], versionedRecord[costPayload]{
				sourceKey: sKey,
				version:   ev.SourceVersion,
				value:     makeCostPayload(ev),
				at:        srcTime,
			})
			continue

		case KindWake:
			hasWakeStream = true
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
			wakeCount++
			measures.WakesByCause[ev.WakeCause]++
			measures.WakesByClass[ev.WakeClass]++
			if ev.DeliveryBytes != nil || ev.DeliveryLatencyMs != nil {
				addDeliveryCost(&measures, ev.DeliveryBytes, ev.DeliveryLatencyMs, ev.ObserverEnabled)
			}
			continue
		}

		// --- 4B: Historical work, relays, blockers, holds, queue, availability ---
		// Retained across replaced epochs even when observed late, bounded by
		// each epoch's source-clock end boundary (never fabricating from observed_at).
		switch ev.Kind {
		case KindHandoffRelay:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			if epEnd, epKnown := norm.epochSourceEndFor(ev.Epoch); epKnown && srcTime != nil && ev.Epoch < norm.latestEpoch && !srcTime.Before(epEnd) {
				dq.StaleEpochEventsIgnored++
				continue
			}
			hasRelayStream = true
			if ev.LinkedHandoffID != "" && ev.Recipient != "" {
				rKey := fmt.Sprintf("%d|%s|%s", ev.Epoch, ev.LinkedHandoffID, ev.Recipient)
				if _, dup := relayKeys[rKey]; !dup {
					relayKeys[rKey] = struct{}{}
					relayCount++
				}
			}
			continue

		case KindExecution:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			hasRoleTimeStream = true
			execEvents = append(execEvents, ev)
			role := defaultString(ev.Actor, ev.Responsible)
			if role != "" {
				if _, eligible := norm.rosterSet[role]; eligible {
					epEnd, epKnown := norm.epochSourceEndFor(ev.Epoch)
					iv, ok, missingBoundary := historicalInterval(ev, epEnd, epKnown)
					if missingBoundary {
						execTimingUnknown = true
					} else if ok {
						executingByRole[role] = append(executingByRole[role], iv)
					}
				}
			}
			continue

		case KindQueue:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			hasRoleTimeStream = true
			role := defaultString(ev.Responsible, ev.Actor)
			if role != "" {
				if _, eligible := norm.rosterSet[role]; eligible {
					epEnd, epKnown := norm.epochSourceEndFor(ev.Epoch)
					iv, ok, missingBoundary := historicalInterval(ev, epEnd, epKnown)
					if missingBoundary {
						queueTimingUnknown = true
					} else if ok {
						queuedByRole[role] = append(queuedByRole[role], iv)
					}
				}
			}
			continue

		case KindAvailability:
			hasRoleTimeStream = true
			role := defaultString(ev.Actor, ev.Responsible)
			if role != "" {
				if _, eligible := norm.rosterSet[role]; eligible {
					epEnd, epKnown := norm.epochSourceEndFor(ev.Epoch)
					if iv, ok, _ := historicalInterval(ev, epEnd, epKnown); ok {
						availableByRole[role] = append(availableByRole[role], iv)
					}
				}
			}
			continue

		case KindHold:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			hasRoleTimeStream = true
			// Only mandatory holds block roles or subtract from actionable wait.
			if !ev.IsMandatoryHold {
				continue
			}
			role := defaultString(ev.Responsible, ev.Actor)
			if role != "" {
				if _, eligible := norm.rosterSet[role]; !eligible {
					continue
				}
			}
			epEnd, epKnown := norm.epochSourceEndFor(ev.Epoch)
			iv, ok, missingBoundary := historicalInterval(ev, epEnd, epKnown)
			if missingBoundary {
				blockerTimingUnknown = true
			} else if ok {
				addBlockedInterval(blockedByRole, norm.eligibleRoles, role, iv)
			}
			continue

		case KindBlocked:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			hasRoleTimeStream = true
			bKey := fmt.Sprintf("%d|%s", ev.Epoch, ev.BlockerID)
			if ev.BlockerResolved && ev.BlockerID != "" {
				group, ok := openBlockers[bKey]
				if !ok {
					continue
				}
				// Determine which blocked role(s) this resolution closes:
				// specific Responsible role if listed, else Actor if Actor is
				// itself blocked, else all open roles under this blocker_id
				// (e.g. an unblocker resolving without Responsible).
				targets := targetRolesForResolution(group.roles, ev.Responsible, ev.Actor)
				if srcTime == nil {
					// Resolution lacks occurred_at: close open state without
					// running to window end, and mark blocker timing unknown.
					for _, r := range targets {
						delete(group.roles, r)
					}
					if len(group.roles) == 0 {
						delete(openBlockers, bKey)
					}
					blockerTimingUnknown = true
					continue
				}
				endAt := *srcTime
				if epEnd, epKnown := norm.epochSourceEndFor(ev.Epoch); epKnown && ev.Epoch < norm.latestEpoch && endAt.After(epEnd) {
					endAt = epEnd
				}
				for _, r := range targets {
					start := group.roles[r]
					delete(group.roles, r)
					if start.Before(endAt) {
						addBlockedInterval(blockedByRole, norm.eligibleRoles, r, interval{start: start, end: endAt})
					}
				}
				if len(group.roles) == 0 {
					delete(openBlockers, bKey)
				}
				continue
			}

			role := defaultString(ev.Responsible, ev.Actor)
			if role != "" {
				if _, eligible := norm.rosterSet[role]; !eligible {
					role = ""
				}
			}
			if ev.EndedAt == nil && ev.BlockerID != "" {
				if srcTime == nil {
					blockerTimingUnknown = true
					continue
				}
				group, ok := openBlockers[bKey]
				if !ok {
					group = &openBlockerGroup{epoch: ev.Epoch, roles: map[string]time.Time{}}
					openBlockers[bKey] = group
				}
				if prev, exists := group.roles[role]; !exists || srcTime.Before(prev) {
					group.roles[role] = *srcTime
				}
				continue
			}
			epEnd, epKnown := norm.epochSourceEndFor(ev.Epoch)
			iv, ok, missingBoundary := historicalInterval(ev, epEnd, epKnown)
			if missingBoundary {
				blockerTimingUnknown = true
			} else if ok {
				addBlockedInterval(blockedByRole, norm.eligibleRoles, role, iv)
			}
			continue
		}

		// --- 4C: State-advancing / readiness kinds (late stale-epoch skipped) ---
		if norm.isLateStaleEpoch(ev) {
			dq.StaleEpochEventsIgnored++
			continue
		}

		switch ev.Kind {
		case KindScopeAccepted:
			if srcTime != nil && (acceptedAt == nil || srcTime.Before(*acceptedAt)) {
				cp := *srcTime
				acceptedAt = &cp
			}

		case KindGateEvidence:
			gateID := defaultString(ev.GateID, ev.SourceID)
			if gateID == "" || ev.Basis != BasisVerified {
				continue
			}
			if !norm.revisionMatchesEpoch(ev, true) {
				dq.RevisionMismatches++
				continue
			}
			key := epochGateKey{epoch: ev.Epoch, gateID: gateID}
			gateByKey[key] = append(gateByKey[key], versionedRecord[GateStatus]{
				sourceKey: eventSourceKey(ev),
				version:   ev.SourceVersion,
				value:     ev.GateStatus,
				at:        srcTime,
			})

		case KindClaim:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			hasClaimStream = true
			expireClaimsAt(ev.Epoch, ordTime)
			if activeClaimsByEpoch[ev.Epoch] == nil {
				activeClaimsByEpoch[ev.Epoch] = map[string]activeClaim{}
			}
			claims := activeClaimsByEpoch[ev.Epoch]
			claimID := defaultString(ev.ClaimID, ev.EventID)
			actor := ev.Actor
			mode := ev.ClaimMode
			if mode != ClaimAdvisory {
				mode = ClaimExclusive
			}
			switch ev.ClaimAction {
			case ClaimReserve:
				measures.ClaimsReserved++
				// Per-claim owner invariant: reusing another holder's active
				// claim_id is NEVER an implicit takeover (with or without is_retry).
				if existing, exists := claims[claimID]; exists && existing.holder != actor {
					if mode == ClaimExclusive || existing.mode == ClaimExclusive {
						dupExclusiveCount++
					} else {
						measures.AdvisoryClaimOverlaps++
					}
					continue
				}

				hasExclusiveConflict := false
				hasAdvisoryOverlap := false
				var retryReplaceIDs []string
				for otherID, other := range claims {
					if otherID == claimID {
						// Same claimID and same holder (checked above): renewal.
						continue
					}
					if !scopesIntersect(other.scopes, ev.Scope) {
						continue
					}
					if mode == ClaimExclusive && other.mode == ClaimExclusive {
						if ev.IsRetry && other.holder == actor && actor != "" {
							retryReplaceIDs = append(retryReplaceIDs, otherID)
						} else {
							hasExclusiveConflict = true
						}
					} else {
						hasAdvisoryOverlap = true
					}
				}
				if mode == ClaimExclusive && hasExclusiveConflict {
					dupExclusiveCount++
				} else {
					for _, oldID := range retryReplaceIDs {
						delete(claims, oldID)
					}
					if hasAdvisoryOverlap {
						measures.AdvisoryClaimOverlaps++
					}
					claims[claimID] = activeClaim{
						holder:    actor,
						mode:      mode,
						scopes:    ev.Scope,
						expiresAt: ev.ExpiresAt,
					}
				}
			case ClaimRelease:
				if cur, ok := claims[claimID]; ok && (cur.holder == "" || cur.holder == actor) {
					measures.ClaimsReleased++
					delete(claims, claimID)
				}
			case ClaimAbandon:
				if cur, ok := claims[claimID]; ok && (cur.holder == "" || cur.holder == actor) {
					measures.ClaimsAbandoned++
					delete(claims, claimID)
				}
			case ClaimTransfer:
				if _, eligible := norm.rosterSet[ev.AcceptedSuccessor]; eligible {
					if cur, ok := claims[claimID]; ok && (cur.holder == "" || cur.holder == actor) {
						measures.ClaimsTransferred++
						cur.holder = ev.AcceptedSuccessor
						if ev.ExpiresAt != nil {
							cur.expiresAt = ev.ExpiresAt
						}
						claims[claimID] = cur
					}
				}
			}

		case KindReady:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			hasRoleTimeStream = true
			hID := defaultString(ev.HandoffID, ev.EventID)
			owner := defaultString(ev.Responsible, ev.Recipient)
			if _, ok := norm.rosterSet[owner]; !ok {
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
					at:     srcTime,
				}
				handoffs[key] = rec
				handoffList = append(handoffList, rec)
			}

		case KindOutcome:
			if ev.Epoch < norm.latestEpoch {
				continue
			}
			if ev.Basis == BasisVerified && ev.TrustedEvidenceAdapter {
				if !norm.revisionMatchesEpoch(ev, true) {
					dq.RevisionMismatches++
					continue
				}
				verifiedOutcomes = append(verifiedOutcomes, versionedRecord[ReleaseOutcome]{
					sourceKey: eventSourceKey(ev),
					version:   ev.SourceVersion,
					value:     ev.Outcome,
					at:        srcTime,
				})
			} else {
				// Lower-basis posts never override a trusted verified outcome
				// and cannot establish verified_live.
				switch ev.Outcome {
				case OutcomeFailed, OutcomeRollback, OutcomeCensored, OutcomeUnknown:
					observedOutcome = ev.Outcome
					hasObservedOutcome = true
				case OutcomeVerifiedLive:
					if !hasObservedOutcome {
						observedOutcome = OutcomeUnknown
						hasObservedOutcome = true
					}
				}
			}
		}
	}

	// Stage 4D: Resolve costs per source identity using the unified resolver.
	// Highest version wins; conflicting same-version/unversioned copies become
	// missing/unknown rather than summing twice.
	for _, sKey := range costSourceOrder {
		res := resolveSingleSource(costBySource[sKey])
		if res.hasMissingVer {
			dq.MissingVersionConflicts++
		}
		if res.hasConflict {
			dq.ContradictoryEvidence++
			addTokenCost(&measures.InputTokens, nil)
			addTokenCost(&measures.OutputTokens, nil)
			addTokenCost(&measures.CacheTokens, nil)
			addFloatCost(&measures.RunnerSeconds, nil)
			addFloatCost(&measures.OperatorMinutes, nil)
			continue
		}
		p := res.value
		addTokenCost(&measures.InputTokens, p.in.ptr())
		addTokenCost(&measures.OutputTokens, p.out.ptr())
		addTokenCost(&measures.CacheTokens, p.cache.ptr())
		addFloatCost(&measures.RunnerSeconds, p.runner.ptr())
		addFloatCost(&measures.OperatorMinutes, p.operator.ptr())
		if p.delBytes.set || p.delLat.set {
			addDeliveryCost(&measures, p.delBytes.ptr(), p.delLat.ptr(), p.observer.ptr())
		}
	}

	// Close remaining open blockers using strictly source-clock epoch boundaries
	// (never observed_at). Missing boundary marks blockerTimingUnknown.
	for _, group := range openBlockers {
		epEnd, epKnown := norm.epochSourceEndFor(group.epoch)
		if !epKnown {
			if len(group.roles) > 0 {
				blockerTimingUnknown = true
			}
			continue
		}
		for r, start := range group.roles {
			if start.Before(epEnd) {
				addBlockedInterval(blockedByRole, norm.eligibleRoles, r, interval{start: start, end: epEnd})
			}
		}
	}

	// Expire active claims at their epoch's order end (claim expiry is a
	// lifecycle check against expires_at, not a measured duration).
	if norm.hasWindow {
		for ep := range activeClaimsByEpoch {
			epEnd := norm.windowEnd
			for _, nextEp := range norm.epochNums {
				if nextEp > ep {
					if start, ok := norm.epochOrderStart[nextEp]; ok && start.Before(epEnd) {
						epEnd = start
					}
				}
			}
			expireClaimsAt(ep, &epEnd)
		}
	}

	// Stage 5: Resolve outcomes, gates, handoffs, actionable wait, and role-time.
	outcome, verifiedLiveAt, outConflict, outMissingVer := resolveUnitOutcome(verifiedOutcomes, observedOutcome, hasObservedOutcome)
	if outConflict {
		dq.ContradictoryEvidence++
	}
	if outMissingVer {
		dq.MissingVersionConflicts++
	}

	resolvedGates := map[epochGateKey]gateResolution{}
	for key, recs := range gateByKey {
		res := resolveUnitGate(recs)
		if res.hasMissingVer {
			dq.MissingVersionConflicts++
		}
		if res.hasConflict {
			dq.ContradictoryEvidence++
		}
		resolvedGates[key] = res
	}

	measures.RequiredGates.RequiredTotal = len(u.RequiredGates)
	for _, gID := range u.RequiredGates {
		res, ok := resolvedGates[epochGateKey{epoch: norm.latestEpoch, gateID: gID}]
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

	// Handoff readiness and actionable wait.
	actionableIntervalsByRole := map[string][]interval{}
	actionableWaitByRole := map[string][]interval{}
	satisfiedHandoffIDsLatest := map[string]bool{}
	missedHandoffIDsLatest := map[string]bool{}
	hasUnknownWaitTiming := false

	for _, h := range handoffList {
		if h.owner == "" {
			continue
		}
		epEnd, epEndKnown := norm.epochSourceEndFor(h.epoch)
		allPassed := true
		anyFailed := false
		missingDepTime := false
		var latestDepAt *time.Time

		for _, dep := range h.deps {
			res, ok := resolvedGates[epochGateKey{epoch: h.epoch, gateID: dep}]
			if !ok || res.status != GatePassed {
				allPassed = false
				if ok && res.status == GateFailed {
					anyFailed = true
				}
				continue
			}
			if res.verifiedPassedAt == nil {
				missingDepTime = true
				continue
			}
			if latestDepAt == nil || res.verifiedPassedAt.After(*latestDepAt) {
				cp := *res.verifiedPassedAt
				latestDepAt = &cp
			}
		}

		if !allPassed {
			if h.at != nil && epEndKnown && h.at.Before(epEnd) {
				waitingByRole[h.owner] = append(waitingByRole[h.owner], interval{start: *h.at, end: epEnd})
			}
			if h.epoch == norm.latestEpoch && anyFailed {
				missedHandoffIDsLatest[h.id] = true
			}
			continue
		}

		// Cleared handoff ALWAYS enters the denominator, even if its ready time
		// or prerequisite pass time is missing (so the wait total becomes unknown
		// instead of silently understating wait).
		measures.ActionableWaitHandoffs.Denominator++
		if h.at == nil || missingDepTime {
			hasUnknownWaitTiming = true
			continue
		}

		actionableAt := *h.at
		if latestDepAt != nil && latestDepAt.After(actionableAt) {
			actionableAt = *latestDepAt
		}
		if h.at.Before(actionableAt) {
			waitingByRole[h.owner] = append(waitingByRole[h.owner], interval{start: *h.at, end: actionableAt})
		}

		var workStart *time.Time
		linkedExecMissingTime := false
		for _, ex := range execEvents {
			if ex.Epoch != h.epoch {
				continue
			}
			role := defaultString(ex.Actor, ex.Responsible)
			if role != h.owner {
				continue
			}
			linked := ex.LinkedHandoffID == h.id || scopesIntersect(ex.Scope, h.scopes)
			if !linked {
				continue
			}
			exStart := eventSourceTime(ex)
			if exStart == nil {
				linkedExecMissingTime = true
				continue
			}
			if exStart.Before(actionableAt) {
				continue
			}
			if workStart == nil || exStart.Before(*workStart) {
				cp := *exStart
				workStart = &cp
			}
		}

		if linkedExecMissingTime && workStart == nil {
			hasUnknownWaitTiming = true
			continue
		}

		if workStart != nil {
			measures.ActionableWaitHandoffs.Count++
			if h.epoch == norm.latestEpoch {
				satisfiedHandoffIDsLatest[h.id] = true
			}
			if actionableAt.Before(*workStart) {
				rawWait := interval{start: actionableAt, end: *workStart}
				actionableIntervalsByRole[h.owner] = append(actionableIntervalsByRole[h.owner], rawWait)
				net := subtractIntervals(rawWait, blockedByRole[h.owner])
				actionableWaitByRole[h.owner] = append(actionableWaitByRole[h.owner], net...)
			}
		} else if epEndKnown && actionableAt.Before(epEnd) {
			actionableIntervalsByRole[h.owner] = append(actionableIntervalsByRole[h.owner], interval{start: actionableAt, end: epEnd})
		}
	}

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

	if measures.ActionableWaitHandoffs.Denominator > 0 &&
		measures.ActionableWaitHandoffs.Count == measures.ActionableWaitHandoffs.Denominator &&
		!hasUnknownWaitTiming && !blockerTimingUnknown {
		var totalWait float64
		for _, role := range norm.eligibleRoles {
			totalWait += unionDurationSeconds(actionableWaitByRole[role])
		}
		measures.ActionableWaitSeconds = OptionalDuration{Seconds: floatPtr(totalWait), Known: true}
	}

	measures.SourceToObservationLagEvents = CountWithDenominator{
		Count:       norm.lagObserved,
		Denominator: norm.lagEligible,
	}
	if norm.lagObserved > 0 {
		measures.SourceToObservationLagSec = OptionalDuration{Seconds: floatPtr(norm.lagTotalSec), Known: true}
	}

	// Explicit per-stream coverage (missing != 0 across relays, wakes, claims, role-time).
	var covRelays, covWakes, covClaims, covRoleTime *bool
	if u.Coverage != nil {
		covRelays = u.Coverage.Relays
		covWakes = u.Coverage.Wakes
		covClaims = u.Coverage.Claims
		covRoleTime = u.Coverage.RoleTime
	}
	if streamCovered(covRelays, u.MetadataExpired, hasRelayStream) {
		measures.CoordinatorRelays = OptionalInt{Value: intPtr(relayCount), Known: true}
	}
	if streamCovered(covWakes, u.MetadataExpired, hasWakeStream) {
		measures.WakesTotal = OptionalInt{Value: intPtr(wakeCount), Known: true}
	}
	if streamCovered(covClaims, u.MetadataExpired, hasClaimStream) {
		measures.DuplicateExclusiveStarts = OptionalInt{Value: intPtr(dupExclusiveCount), Known: true}
	}

	// Release time uses strictly source (occurred_at) timestamps.
	if outcome == OutcomeVerifiedLive && acceptedAt != nil && verifiedLiveAt != nil && !verifiedLiveAt.Before(*acceptedAt) {
		sec := verifiedLiveAt.Sub(*acceptedAt).Seconds()
		measures.ReleaseTimeSeconds = OptionalDuration{Seconds: floatPtr(sec), Known: true}
	}
	if outcome == OutcomeUnknown {
		dq.UnknownOutcomeCount = 1
	}

	// Separate union totals and exclusive role-time accounting across [windowStart, windowEnd].
	var finishedInterval *interval
	if outcome == OutcomeVerifiedLive && verifiedLiveAt != nil && norm.hasWindow && verifiedLiveAt.Before(norm.windowEnd) {
		finishedInterval = &interval{start: *verifiedLiveAt, end: norm.windowEnd}
	}

	var execTotal, queueTotal, blockTotal float64
	if norm.hasWindow && norm.windowStart.Before(norm.windowEnd) {
		for _, role := range norm.eligibleRoles {
			execClipped := clipIntervals(executingByRole[role], norm.windowStart, norm.windowEnd)
			queueClipped := clipIntervals(queuedByRole[role], norm.windowStart, norm.windowEnd)
			blockClipped := clipIntervals(blockedByRole[role], norm.windowStart, norm.windowEnd)
			availClipped := clipIntervals(availableByRole[role], norm.windowStart, norm.windowEnd)
			actClipped := clipIntervals(actionableIntervalsByRole[role], norm.windowStart, norm.windowEnd)
			waitClipped := clipIntervals(waitingByRole[role], norm.windowStart, norm.windowEnd)
			var finClipped []interval
			if finishedInterval != nil {
				finClipped = clipIntervals([]interval{*finishedInterval}, norm.windowStart, norm.windowEnd)
			}

			execTotal += unionDurationSeconds(execClipped)
			queueTotal += unionDurationSeconds(queueClipped)
			blockTotal += unionDurationSeconds(blockClipped)

			partition := partitionExclusiveRoleTime(
				norm.windowStart, norm.windowEnd,
				blockClipped, execClipped, queueClipped, availClipped, actClipped, waitClipped, finClipped,
			)
			for state, sec := range partition {
				measures.ExclusiveRoleSeconds[state] += sec
			}
		}
	}

	roleTimeCovered := norm.hasWindow && streamCovered(covRoleTime, u.MetadataExpired, hasRoleTimeStream)
	if roleTimeCovered && !execTimingUnknown {
		measures.ExecutionUnionSeconds = OptionalDuration{Seconds: floatPtr(execTotal), Known: true}
	}
	if roleTimeCovered && !queueTimingUnknown {
		measures.QueueUnionSeconds = OptionalDuration{Seconds: floatPtr(queueTotal), Known: true}
	}
	if roleTimeCovered && !blockerTimingUnknown {
		measures.BlockedUnionSeconds = OptionalDuration{Seconds: floatPtr(blockTotal), Known: true}
	}
	if roleTimeCovered && !blockerTimingUnknown && !execTimingUnknown && !queueTimingUnknown && !hasUnknownWaitTiming {
		idleSec := measures.ExclusiveRoleSeconds[RoleStateActionableIdle]
		measures.ActionableIdleSeconds = OptionalDuration{Seconds: floatPtr(idleSec), Known: true}
	}

	return UnitMeasurement{
		UnitKey:              unitKey,
		Arm:                  arm,
		Stratum:              stratum,
		ClassificationSource: classSource,
		Outcome:              outcome,
		LatestEpoch:          norm.latestEpoch,
		RosterSize:           len(norm.eligibleRoles),
		WorkloadMode:         normalizeWorkloadMode(u.WorkloadMode),
		QueueDepthAtEnroll:   cloneIntPtr(u.QueueDepthAtEnroll),
		ConcurrencyAtEnroll:  cloneIntPtr(u.ConcurrencyAtEnroll),
		Measures:             measures,
		DataQuality:          dq,
	}
}

func streamCovered(explicit *bool, metadataExpired bool, observedStream bool) bool {
	if metadataExpired {
		return false
	}
	if explicit != nil {
		return *explicit
	}
	return observedStream
}

func targetRolesForResolution(openRoles map[string]time.Time, responsible, actor string) []string {
	if responsible != "" {
		if _, ok := openRoles[responsible]; ok {
			return []string{responsible}
		}
	}
	if responsible == "" && actor != "" {
		if _, ok := openRoles[actor]; ok {
			return []string{actor}
		}
	}
	out := make([]string, 0, len(openRoles))
	for r := range openRoles {
		out = append(out, r)
	}
	slices.Sort(out)
	return out
}

func historicalInterval(ev Event, epochEnd time.Time, epochEndKnown bool) (iv interval, ok bool, missingBoundary bool) {
	start := eventSourceTime(ev)
	if start == nil {
		return interval{}, false, true
	}
	if ev.EndedAt != nil {
		end := *ev.EndedAt
		if epochEndKnown && end.After(epochEnd) {
			end = epochEnd
		}
		if !start.Before(end) {
			return interval{}, false, false
		}
		return interval{start: *start, end: end}, true, false
	}
	if !epochEndKnown {
		return interval{}, false, true
	}
	if !start.Before(epochEnd) {
		return interval{}, false, false
	}
	return interval{start: *start, end: epochEnd}, true, false
}

// resolveUnitGate resolves each source identity independently via
// resolveSingleSource, then requires all sources reporting on the gate to agree.
func resolveUnitGate(recs []versionedRecord[GateStatus]) gateResolution {
	if len(recs) == 0 {
		return gateResolution{status: GateUnknown}
	}
	bySource := map[string][]versionedRecord[GateStatus]{}
	sourceKeys := []string{}
	for _, r := range recs {
		if _, ok := bySource[r.sourceKey]; !ok {
			sourceKeys = append(sourceKeys, r.sourceKey)
		}
		bySource[r.sourceKey] = append(bySource[r.sourceKey], r)
	}
	slices.Sort(sourceKeys)

	statuses := map[GateStatus]struct{}{}
	var (
		hasConflict   bool
		hasMissingVer bool
		missingPassAt bool
		latestPassAt  *time.Time
	)
	for _, sk := range sourceKeys {
		sr := resolveSingleSource(bySource[sk])
		if sr.hasConflict {
			hasConflict = true
		}
		if sr.hasMissingVer {
			hasMissingVer = true
		}
		if sr.hasConflict {
			statuses[GateUnknown] = struct{}{}
			continue
		}
		statuses[sr.value] = struct{}{}
		if sr.value == GatePassed {
			if sr.earliestAt == nil {
				missingPassAt = true
			} else if latestPassAt == nil || sr.earliestAt.After(*latestPassAt) {
				cp := *sr.earliestAt
				latestPassAt = &cp
			}
		}
	}

	if hasConflict {
		return gateResolution{
			status:        GateUnknown,
			hasConflict:   true,
			hasMissingVer: hasMissingVer,
		}
	}
	if len(statuses) != 1 {
		return gateResolution{
			status:      GateUnknown,
			hasConflict: true,
		}
	}
	for st := range statuses {
		if st == GatePassed {
			if missingPassAt {
				return gateResolution{status: GatePassed, verifiedPassedAt: nil}
			}
			return gateResolution{status: GatePassed, verifiedPassedAt: latestPassAt}
		}
		return gateResolution{status: st}
	}
	return gateResolution{status: GateUnknown}
}

// resolveUnitOutcome resolves verified outcomes per source identity first, then
// orders successive distinct-source outcomes by strict source timestamp (so a
// later verified rollback after verified_live, or verified_live after failed,
// succeeds without false contradiction). Same-source or same-timestamp
// disagreements resolve to OutcomeUnknown with conflict.
func resolveUnitOutcome(verified []versionedRecord[ReleaseOutcome], observed ReleaseOutcome, hasObserved bool) (ReleaseOutcome, *time.Time, bool, bool) {
	if len(verified) == 0 {
		if hasObserved {
			return observed, nil, false, false
		}
		return OutcomeUnknown, nil, false, false
	}

	bySource := map[string][]versionedRecord[ReleaseOutcome]{}
	sourceKeys := []string{}
	for _, r := range verified {
		if _, ok := bySource[r.sourceKey]; !ok {
			sourceKeys = append(sourceKeys, r.sourceKey)
		}
		bySource[r.sourceKey] = append(bySource[r.sourceKey], r)
	}
	slices.Sort(sourceKeys)

	resolved := make([]sourceResolution[ReleaseOutcome], 0, len(sourceKeys))
	distinct := map[ReleaseOutcome]struct{}{}
	for _, sk := range sourceKeys {
		sr := resolveSingleSource(bySource[sk])
		if sr.hasConflict {
			return OutcomeUnknown, nil, true, sr.hasMissingVer
		}
		resolved = append(resolved, sr)
		distinct[sr.value] = struct{}{}
	}

	if len(distinct) == 1 {
		var out ReleaseOutcome
		var earliestLive *time.Time
		for _, sr := range resolved {
			out = sr.value
			if out == OutcomeVerifiedLive && sr.earliestAt != nil {
				if earliestLive == nil || sr.earliestAt.Before(*earliestLive) {
					cp := *sr.earliestAt
					earliestLive = &cp
				}
			}
		}
		if out == OutcomeVerifiedLive {
			return OutcomeVerifiedLive, earliestLive, false, false
		}
		return out, nil, false, false
	}

	// Multiple distinct verified outcomes from distinct sources: require strict
	// source timestamps on all sources to prove temporal succession.
	var maxAt *time.Time
	for _, sr := range resolved {
		if sr.latestAt == nil {
			return OutcomeUnknown, nil, true, false
		}
		if maxAt == nil || sr.latestAt.After(*maxAt) {
			cp := *sr.latestAt
			maxAt = &cp
		}
	}

	atMax := map[ReleaseOutcome]struct{}{}
	var winLiveAt *time.Time
	for _, sr := range resolved {
		if sr.latestAt.Equal(*maxAt) {
			atMax[sr.value] = struct{}{}
			if sr.value == OutcomeVerifiedLive && sr.earliestAt != nil {
				if winLiveAt == nil || sr.earliestAt.Before(*winLiveAt) {
					cp := *sr.earliestAt
					winLiveAt = &cp
				}
			}
		}
	}
	if len(atMax) != 1 {
		return OutcomeUnknown, nil, true, false
	}
	for out := range atMax {
		if out == OutcomeVerifiedLive {
			return OutcomeVerifiedLive, winLiveAt, false, false
		}
		return out, nil, false, false
	}
	return OutcomeUnknown, nil, false, false
}

func addBlockedInterval(blockedByRole map[string][]interval, eligibleRoles []string, role string, iv interval) {
	if role != "" {
		blockedByRole[role] = append(blockedByRole[role], iv)
		return
	}
	for _, r := range eligibleRoles {
		blockedByRole[r] = append(blockedByRole[r], iv)
	}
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

func defaultString(v, fallback string) string {
	if s := strings.TrimSpace(v); s != "" {
		return s
	}
	return fallback
}

func floatPtr(v float64) *float64 {
	return &v
}

func intPtr(v int) *int {
	return &v
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}
