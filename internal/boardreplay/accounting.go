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

// Generic comparable optional wrapper so cost records plug directly into
// resolveBySource without per-type boilerplate.
type opt[T comparable] struct {
	set bool
	val T
}

func makeOpt[T comparable](p *T) opt[T] {
	if p == nil {
		return opt[T]{}
	}
	return opt[T]{set: true, val: *p}
}

func (o opt[T]) ptr() *T {
	if !o.set {
		return nil
	}
	v := o.val
	return &v
}

type costPayload struct {
	in       opt[int64]
	out      opt[int64]
	cache    opt[int64]
	runner   opt[float64]
	operator opt[float64]
	delBytes opt[int64]
	delLat   opt[int64]
	observer opt[bool]
}

func makeCostPayload(ev Event) costPayload {
	return costPayload{
		in:       makeOpt(ev.InputTokens),
		out:      makeOpt(ev.OutputTokens),
		cache:    makeOpt(ev.CacheTokens),
		runner:   makeOpt(ev.RunnerSeconds),
		operator: makeOpt(ev.OperatorMinutes),
		delBytes: makeOpt(ev.DeliveryBytes),
		delLat:   makeOpt(ev.DeliveryLatencyMs),
		observer: makeOpt(ev.ObserverEnabled),
	}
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

	// Stage 4: Single-pass accounting across opened and unopened epochs with
	// per-measure unknown propagation, one source-end filter, and unified
	// per-source version resolution.
	type epochGateKey struct {
		epoch  int
		gateID string
	}
	gateByKey := map[epochGateKey][]versionedRecord[GateStatus]{}
	verifiedOutcomes := []versionedRecord[ReleaseOutcome]{}
	var lateUnplaced []versionedRecord[ReleaseOutcome]
	observedOutcome := OutcomeUnknown
	hasObservedOutcome := false

	var acceptedAt *time.Time
	acceptedAtEpoch := 0
	minUnplacedAcceptEpoch := 0

	costRecs := make([]versionedRecord[costPayload], 0)
	handoffs := map[string]*handoffRecord{}
	handoffList := []*handoffRecord{}
	activeClaimsByEpoch := map[int]map[string]activeClaim{}

	type trackedWake struct {
		key              string
		cause            string
		class            WakeClassification
		finalState       string
		isTurnAttachment bool
		deliveryBytes    *int64
		deliveryLatMs    *int64
		observerEnabled  *bool
	}
	relayKeys := map[string]struct{}{}
	wakeKeys := map[string]struct{}{}
	wakeByKey := map[string]*trackedWake{}
	wakeOrder := []*trackedWake{}
	unopenedWakes := []Event{}
	relayCount := 0
	wakeCount := 0
	dupExclusiveCount := 0
	expiredClaimsCount := 0
	var reserved, released, abandoned, transferred, overlaps int

	// Per-measure stream coverage observation flags (set ONLY after attribution
	// to an eligible role; one stream never vouches for an unrelated measure).
	hasRelayStream := false
	relayLinkUnknown := false
	hasWakeStream := false
	hasClaimStream := false
	claimTimingUnknown := false
	claimExpiryUnknown := false
	hasExecStream := false
	hasQueueStream := false
	hasBlockedStream := false
	availCoveredRoles := map[string]bool{}

	// An unplaced event (missing opener, conflicting pin or uncertain
	// replacement boundary) invalidates only the measures it could change.
	missingOutcome := false
	missingGates := map[string]bool{}
	relayMissing := false
	unopenedWakeMissing := false
	claimMissing := false
	execMissing := false
	queueMissing := false
	blockedMissing := false
	availMissing := false
	readyMissing := false

	// Timing unknownness flags for missing source boundaries or resolutions.
	blockerTimingUnknown := false
	execTimingUnknown := false
	queueTimingUnknown := false
	availabilityTimingUnknown := false

	blockedByRole := map[string][]interval{}
	openBlockers := map[string]*openBlockerGroup{}
	executingByRole := map[string][]interval{}
	queuedByRole := map[string][]interval{}
	availableByRole := map[string][]interval{}
	waitingByRole := map[string][]interval{}
	execEvents := []Event{}

	matchedSupRules := make([]bool, len(norm.supRules))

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
				expiredClaimsCount++
			}
		}
	}

	for _, ev := range norm.events {
		unopened := !norm.openEpochs[ev.Epoch]
		if unopened {
			if sup, _ := matchSupersession(ev, norm.allSupRules, norm.owner, nil); sup {
				continue
			}
		} else {
			if sup, unauth := matchSupersession(ev, norm.supRules, norm.owner, matchedSupRules); sup {
				dq.SupersededEvents++
				continue
			} else if unauth {
				dq.UnauthorizedIgnored++
			}
		}

		srcTime := eventSourceTime(ev)
		late := afterCutoff(srcTime, norm.cutoff)

		// --- 4A: Unit-wide cost and wake accounting (single pass, all epochs) ---
		switch ev.Kind {
		case KindCost:
			costRecs = append(costRecs, versionedRecord[costPayload]{
				sourceKey: eventSourceKey(ev),
				version:   ev.SourceVersion,
				value:     makeCostPayload(ev),
				late:      late,
				at:        srcTime,
				unopened:  unopened && !costAfterReplacement(norm.lateCostEpochs, ev),
			})
			continue

		case KindWake:
			isSuppressed := ev.DeliveryState == "suppressed" || ev.DeliveryState == "unsent"
			if unopened {
				if isSuppressed {
					continue
				}
				unopenedWakes = append(unopenedWakes, ev)
				continue
			}
			hasWakeStream = true
			wKey := defaultString(ev.WakeID, defaultString(ev.SourceID, ev.EventID))
			var w *trackedWake
			if wKey != "" {
				w = wakeByKey[wKey]
			}
			if w == nil {
				if isSuppressed {
					continue
				}
				w = &trackedWake{
					key:              wKey,
					cause:            ev.WakeCause,
					class:            ev.WakeClass,
					finalState:       ev.DeliveryState,
					isTurnAttachment: ev.WakeCause == "turn_attachment",
					deliveryBytes:    ev.DeliveryBytes,
					deliveryLatMs:    ev.DeliveryLatencyMs,
					observerEnabled:  ev.ObserverEnabled,
				}
				if wKey != "" {
					wakeByKey[wKey] = w
					wakeKeys[wKey] = struct{}{}
				}
				wakeOrder = append(wakeOrder, w)
			} else {
				// Subsequent receipts for the same WakeID advance its final
				// delivery state (e.g., queued -> uncertain) and merge missing
				// delivery-cost fields independently without double-counting.
				if ev.DeliveryState != "" {
					w.finalState = ev.DeliveryState
				}
				if !isSuppressed {
					if w.deliveryBytes == nil && ev.DeliveryBytes != nil {
						w.deliveryBytes = ev.DeliveryBytes
					}
					if w.deliveryLatMs == nil && ev.DeliveryLatencyMs != nil {
						w.deliveryLatMs = ev.DeliveryLatencyMs
					}
					if w.observerEnabled == nil && ev.ObserverEnabled != nil {
						w.observerEnabled = ev.ObserverEnabled
					}
				}
			}
			continue
		}

		// Withdrawals have already taken effect in normalization. They are
		// neither stale work nor another occurrence of the withdrawn event.
		if ev.Kind == KindSuperseded || ev.Kind == KindHold && !ev.IsMandatoryHold {
			continue
		}
		if !unopened && norm.afterEpochEnd(ev) {
			dq.StaleEpochEventsIgnored++
			continue
		}

		// Resolve eligibility before deciding whether a gap matters. An
		// off-roster owner can account for costs and resolve a blocker, but
		// their own execution, queue or availability is never role time.
		role := defaultString(ev.Actor, ev.Responsible)
		if ev.Kind == KindQueue || ev.Kind == KindHold || ev.Kind == KindBlocked {
			role = defaultString(ev.Responsible, ev.Actor)
		}
		_, eligible := norm.rosterSet[role]
		switch ev.Kind {
		case KindExecution, KindQueue, KindAvailability:
			if !eligible {
				continue
			}
		case KindHold, KindBlocked:
			if role != "" && !eligible && !(ev.Kind == KindBlocked && ev.BlockerResolved && ev.BlockerID != "") {
				if !unopened {
					dq.UnauthorizedIgnored++
				}
				continue
			}
		}

		uncertainEnd := false
		if !unopened && ev.Epoch < norm.latestEpoch {
			_, known := norm.epochSourceEndFor(ev.Epoch)
			uncertainEnd = !known
		}
		// An observed failure or rollback is not a revision-bound proof.
		observedResult := ev.Kind == KindOutcome && ev.Basis != BasisVerified
		if unopened || norm.epochRevConf[ev.Epoch] && !observedResult || uncertainEnd && ev.Kind != KindScopeAccepted {
			// An unplaced outcome can withdraw a late safety report from
			// the same source, but never supply proof for the current release.
			if late && ev.Kind == KindOutcome && ev.Epoch >= norm.latestEpoch && ev.Basis == BasisVerified {
				lateUnplaced = append(lateUnplaced, versionedRecord[ReleaseOutcome]{
					sourceKey: fmt.Sprintf("%d:%q:%s", ev.Epoch, ev.Revision, eventSourceKey(ev)),
					version:   ev.SourceVersion, value: ev.Outcome, late: true, at: srcTime,
				})
				continue
			}
			if late && (ev.Kind == KindGateEvidence || ev.Kind == KindOutcome) {
				dq.AfterWindowIgnored++
				continue
			}
			switch ev.Kind {
			case KindHandoffRelay:
				relayMissing = true
			case KindClaim:
				claimMissing = true
			case KindExecution:
				execMissing = true
			case KindQueue:
				queueMissing = true
			case KindBlocked, KindHold:
				blockedMissing = true
			case KindAvailability:
				availMissing = true
			case KindReady:
				readyMissing = true
			case KindOutcome:
				if ev.Epoch >= norm.latestEpoch && ev.Basis == BasisVerified {
					missingOutcome = true
				}
			case KindGateEvidence:
				if ev.Epoch >= norm.latestEpoch && ev.Basis == BasisVerified {
					missingGates[defaultString(ev.GateID, ev.SourceID)] = true
				}
			case KindScopeAccepted:
				if minUnplacedAcceptEpoch == 0 || ev.Epoch < minUnplacedAcceptEpoch {
					minUnplacedAcceptEpoch = ev.Epoch
				}
			}
			continue
		}

		// --- 4B: Epoch-scoped historical & readiness accounting ---
		switch ev.Kind {
		case KindScopeAccepted:
			if srcTime == nil {
				if minUnplacedAcceptEpoch == 0 || ev.Epoch < minUnplacedAcceptEpoch {
					minUnplacedAcceptEpoch = ev.Epoch
				}
			} else if acceptedAt == nil || srcTime.Before(*acceptedAt) || (srcTime.Equal(*acceptedAt) && ev.Epoch < acceptedAtEpoch) {
				cp := *srcTime
				acceptedAt = &cp
				acceptedAtEpoch = ev.Epoch
			}

		case KindClaim:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			hasClaimStream = true
			if srcTime == nil {
				claimTimingUnknown = true
			}
			expireClaimsAt(ev.Epoch, srcTime)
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
				reserved++
				if existing, exists := claims[claimID]; exists && existing.holder != actor {
					if mode == ClaimExclusive || existing.mode == ClaimExclusive {
						dupExclusiveCount++
					} else {
						overlaps++
					}
					continue
				}

				hasExclusiveConflict := false
				hasAdvisoryOverlap := false
				var retryReplaceIDs []string
				for otherID, other := range claims {
					if otherID == claimID {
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
						overlaps++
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
					released++
					delete(claims, claimID)
				}
			case ClaimAbandon:
				if cur, ok := claims[claimID]; ok && (cur.holder == "" || cur.holder == actor) {
					abandoned++
					delete(claims, claimID)
				}
			case ClaimTransfer:
				if _, eligible := norm.rosterSet[ev.AcceptedSuccessor]; eligible {
					if cur, ok := claims[claimID]; ok && (cur.holder == "" || cur.holder == actor) {
						transferred++
						cur.holder = ev.AcceptedSuccessor
						if ev.ExpiresAt != nil {
							cur.expiresAt = ev.ExpiresAt
						}
						claims[claimID] = cur
					}
				}
			}

		case KindHandoffRelay:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			if ev.LinkedHandoffID == "" || ev.Recipient == "" {
				relayLinkUnknown = true
				continue
			}
			hasRelayStream = true
			rKey := fmt.Sprintf("%d|%s|%s", ev.Epoch, ev.LinkedHandoffID, ev.Recipient)
			if _, dup := relayKeys[rKey]; !dup {
				relayKeys[rKey] = struct{}{}
				relayCount++
			}

		case KindExecution:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			hasExecStream = true
			execEvents = append(execEvents, ev)
			epEnd, epKnown := norm.epochSourceEndFor(ev.Epoch)
			iv, ok, missingBoundary := historicalInterval(ev, epEnd, epKnown)
			if missingBoundary {
				execTimingUnknown = true
			} else if ok {
				executingByRole[role] = append(executingByRole[role], iv)
			}

		case KindQueue:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			hasQueueStream = true
			epEnd, epKnown := norm.epochSourceEndFor(ev.Epoch)
			iv, ok, missingBoundary := historicalInterval(ev, epEnd, epKnown)
			if missingBoundary {
				queueTimingUnknown = true
			} else if ok {
				queuedByRole[role] = append(queuedByRole[role], iv)
			}

		case KindAvailability:
			availCoveredRoles[role] = true
			epEnd, epKnown := norm.epochSourceEndFor(ev.Epoch)
			iv, ok, missingBoundary := historicalInterval(ev, epEnd, epKnown)
			if missingBoundary {
				availabilityTimingUnknown = true
			} else if ok {
				availableByRole[role] = append(availableByRole[role], iv)
			}

		case KindHold:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			hasBlockedStream = true
			epEnd, epKnown := norm.epochSourceEndFor(ev.Epoch)
			iv, ok, missingBoundary := historicalInterval(ev, epEnd, epKnown)
			if missingBoundary {
				blockerTimingUnknown = true
			} else if ok {
				addBlockedInterval(blockedByRole, norm.eligibleRoles, role, iv)
			}

		case KindBlocked:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
			bKey := fmt.Sprintf("%d|%s", ev.Epoch, ev.BlockerID)
			if ev.BlockerResolved && ev.BlockerID != "" {
				group, ok := openBlockers[bKey]
				if !ok {
					continue
				}
				hasBlockedStream = true
				targets := targetRolesForResolution(group.roles, ev.Responsible, ev.Actor)
				if srcTime == nil {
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

			hasBlockedStream = true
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
				late:      late,
				at:        srcTime,
			})

		case KindReady:
			if !norm.revisionMatchesEpoch(ev, false) {
				dq.RevisionMismatches++
				continue
			}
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
					late:      late,
					at:        srcTime,
				})
			} else {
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

	// Count supersession withdrawals that matched nothing.
	for _, matched := range matchedSupRules {
		if !matched {
			dq.UnmatchedSupersessions++
		}
	}

	// Stage 4D: Resolve all cost records (opened and unopened) in ONE pass via
	// resolveBySource so cross-epoch updates to one source never double-count.
	for _, res := range resolveBySource(costRecs, &dq, sourceWindow[costPayload]{}) {
		if res.hasMissingVer {
			dq.MissingVersionConflicts++
		}
		if res.hasConflict {
			dq.ContradictoryEvidence++
			addMissingCostRecord(&measures, res.records)
			continue
		}
		if res.allCandidatesUnopened {
			addMissingCostRecord(&measures, res.records)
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

	// Finalize deduplicated open-epoch wakes using each WakeID's final
	// delivery state so a wake transitioning queued -> uncertain stays unknown.
	for _, w := range wakeOrder {
		if w.finalState == "suppressed" || w.finalState == "unsent" {
			continue
		}
		hasDeliveryCost := w.deliveryBytes != nil || w.deliveryLatMs != nil || w.observerEnabled != nil
		if w.isTurnAttachment {
			// Turn attachments ride an existing turn: never count as a submitted
			// wake, while still accounting their delivery bytes/latency and
			// observer overhead as coordination cost.
			if hasDeliveryCost {
				addDeliveryCost(&measures, w.deliveryBytes, w.deliveryLatMs, w.observerEnabled)
			}
			continue
		}
		wakeCount++
		measures.WakesByCause[w.cause]++
		cls := w.class
		if w.finalState == "uncertain" {
			cls = WakeUnknown
		}
		measures.WakesByClass[cls]++
		if hasDeliveryCost {
			addDeliveryCost(&measures, w.deliveryBytes, w.deliveryLatMs, w.observerEnabled)
		}
	}

	// Account for distinct wakes that appeared ONLY in unopened epochs (shared
	// wakeKeys prevents double-counting a wake already present in an open epoch).
	for _, ev := range unopenedWakes {
		wKey := defaultString(ev.WakeID, defaultString(ev.SourceID, ev.EventID))
		if wKey != "" {
			if _, dup := wakeKeys[wKey]; dup {
				continue
			}
			wakeKeys[wKey] = struct{}{}
		}
		if ev.WakeCause != "turn_attachment" {
			unopenedWakeMissing = true
		}
		if ev.DeliveryBytes != nil || ev.DeliveryLatencyMs != nil || ev.ObserverEnabled != nil {
			addDeliveryCost(&measures, nil, nil, ev.ObserverEnabled)
		}
	}

	// Close remaining open blockers using strictly source-clock epoch boundaries.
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

	// Expire active claims using strictly source-clock epoch boundaries; if a
	// claim with an expiry sits in an epoch without a known source end, mark
	// claims_expired_unowned unknown rather than reporting a definite 0.
	for ep, claims := range activeClaimsByEpoch {
		if epEnd, epKnown := norm.epochSourceEndFor(ep); epKnown {
			expireClaimsAt(ep, &epEnd)
		} else {
			for _, c := range claims {
				if c.expiresAt != nil {
					claimExpiryUnknown = true
					break
				}
			}
		}
	}

	// Stage 5: Resolve outcomes, gates, handoffs, actionable wait, and role-time.
	outcome, verifiedLiveAt, outConflict, outMissingVer := resolveUnitOutcome(verifiedOutcomes, observedOutcome, hasObservedOutcome, &dq)
	for _, r := range resolveBySource(lateUnplaced, &dq, outcomeWindow()) {
		// The resolver already discarded late-only histories without a
		// safety report or corrected to live. Unknown is not a retraction.
		missingOutcome = true
		if r.hasConflict {
			dq.ContradictoryEvidence++
		}
		if r.hasMissingVer {
			dq.MissingVersionConflicts++
		}
	}
	if missingOutcome {
		outcome, verifiedLiveAt = OutcomeUnknown, nil
	}
	if outConflict {
		dq.ContradictoryEvidence++
	}
	if outMissingVer {
		dq.MissingVersionConflicts++
	}

	resolvedGates := map[epochGateKey]gateResolution{}
	for key, recs := range gateByKey {
		res := resolveUnitGate(recs, &dq)
		if res.hasMissingVer {
			dq.MissingVersionConflicts++
		}
		if res.hasConflict {
			dq.ContradictoryEvidence++
		}
		// A gap in a later epoch affects the release checklist, not the
		// historical dependency that made this epoch's handoff actionable.
		resolvedGates[key] = res
	}

	measures.RequiredGates.RequiredTotal = len(u.RequiredGates)
	for _, gID := range u.RequiredGates {
		res, ok := resolvedGates[epochGateKey{epoch: norm.latestEpoch, gateID: gID}]
		if !ok || missingGates[gID] {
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
	actionableEndUnknown := false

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
				if ex.EndedAt == nil || ex.EndedAt.After(actionableAt) {
					linkedExecMissingTime = true
				}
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

		if linkedExecMissingTime {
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
		} else if !epEndKnown {
			actionableEndUnknown = true
		} else if actionableAt.Before(epEnd) {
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
		!hasUnknownWaitTiming && !blockerTimingUnknown && !readyMissing && !blockedMissing && !execMissing {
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

	// Per-measure explicit coverage (missing != 0 across every measure).
	var covRelays, covWakes, covClaims, covExec, covQueue, covBlocked, covAvail, covRoleTime *bool
	if u.Coverage != nil {
		covRelays = u.Coverage.Relays
		covWakes = u.Coverage.Wakes
		covClaims = u.Coverage.Claims
		covExec = u.Coverage.Execution
		covQueue = u.Coverage.Queue
		covBlocked = u.Coverage.Blocked
		covAvail = u.Coverage.Availability
		covRoleTime = u.Coverage.RoleTime
	}
	if covExec == nil {
		covExec = covRoleTime
	}
	if covQueue == nil {
		covQueue = covRoleTime
	}
	if covBlocked == nil {
		covBlocked = covRoleTime
	}
	if covAvail == nil {
		covAvail = covRoleTime
	}

	if streamCovered(covRelays, u.MetadataExpired, hasRelayStream) && !relayLinkUnknown && !relayMissing {
		measures.CoordinatorRelays = OptionalInt{Value: intPtr(relayCount), Known: true}
	}
	if streamCovered(covWakes, u.MetadataExpired, hasWakeStream) && !unopenedWakeMissing {
		measures.WakesTotal = OptionalInt{Value: intPtr(wakeCount), Known: true}
	}
	if streamCovered(covClaims, u.MetadataExpired, hasClaimStream) && !claimTimingUnknown && !claimMissing {
		measures.DuplicateExclusiveStarts = OptionalInt{Value: intPtr(dupExclusiveCount), Known: true}
		measures.ClaimsReserved = OptionalInt{Value: intPtr(reserved), Known: true}
		measures.ClaimsReleased = OptionalInt{Value: intPtr(released), Known: true}
		measures.ClaimsTransferred = OptionalInt{Value: intPtr(transferred), Known: true}
		measures.ClaimsAbandoned = OptionalInt{Value: intPtr(abandoned), Known: true}
		measures.AdvisoryClaimOverlaps = OptionalInt{Value: intPtr(overlaps), Known: true}
	}
	if streamCovered(covClaims, u.MetadataExpired, hasClaimStream) && !claimTimingUnknown && !claimExpiryUnknown && !claimMissing {
		measures.ClaimsExpiredUnowned = OptionalInt{Value: intPtr(expiredClaimsCount), Known: true}
	}

	// The earliest timed candidate must belong to its epoch. A real, timed
	// successor can also put an unplaced acceptance strictly after it; the
	// end of the observation window cannot establish either ordering.
	acceptedTimeUnknown := acceptedAt == nil
	if acceptedAt != nil && (acceptedAtEpoch < norm.latestEpoch || minUnplacedAcceptEpoch != 0) {
		acceptedTimeUnknown = true
		for _, next := range norm.epochNums {
			if next <= acceptedAtEpoch {
				continue
			}
			at := norm.epochSrcStart[next]
			acceptedTimeUnknown = at == nil || !acceptedAt.Before(*at) ||
				(minUnplacedAcceptEpoch != 0 && next > minUnplacedAcceptEpoch)
			break
		}
	}
	if outcome == OutcomeVerifiedLive && !acceptedTimeUnknown && verifiedLiveAt != nil && !verifiedLiveAt.Before(*acceptedAt) {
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
	anyUncoveredActionable := false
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

			partition, uncoveredAct := partitionExclusiveRoleTime(
				norm.windowStart, norm.windowEnd,
				blockClipped, execClipped, queueClipped, availClipped, actClipped, waitClipped, finClipped,
			)
			if uncoveredAct {
				anyUncoveredActionable = true
			}
			for state, sec := range partition {
				measures.ExclusiveRoleSeconds[state] += sec
			}
		}
	}

	if norm.hasWindow && streamCovered(covExec, u.MetadataExpired, hasExecStream) && !execTimingUnknown && !execMissing {
		measures.ExecutionUnionSeconds = OptionalDuration{Seconds: floatPtr(execTotal), Known: true}
	}
	if norm.hasWindow && streamCovered(covQueue, u.MetadataExpired, hasQueueStream) && !queueTimingUnknown && !queueMissing {
		measures.QueueUnionSeconds = OptionalDuration{Seconds: floatPtr(queueTotal), Known: true}
	}
	if norm.hasWindow && streamCovered(covBlocked, u.MetadataExpired, hasBlockedStream) && !blockerTimingUnknown && !blockedMissing {
		measures.BlockedUnionSeconds = OptionalDuration{Seconds: floatPtr(blockTotal), Known: true}
	}
	// Actionable idle requires availability over the actual actionable intervals
	// (after blockers, execution, and queue) unless explicit availability
	// coverage is declared in the unit input.
	allActionableAvailCovered := len(availCoveredRoles) > 0 && !anyUncoveredActionable
	if norm.hasWindow &&
		streamCovered(covAvail, u.MetadataExpired, allActionableAvailCovered) &&
		!availabilityTimingUnknown && !blockerTimingUnknown && !execTimingUnknown &&
		!queueTimingUnknown && !hasUnknownWaitTiming && !actionableEndUnknown &&
		!availMissing && !blockedMissing && !execMissing &&
		!queueMissing && !readyMissing {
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

func addMissingCostRecord(m *SanitizedMeasures, recs []versionedRecord[costPayload]) {
	addTokenCost(&m.InputTokens, nil)
	addTokenCost(&m.OutputTokens, nil)
	addTokenCost(&m.CacheTokens, nil)
	addFloatCost(&m.RunnerSeconds, nil)
	addFloatCost(&m.OperatorMinutes, nil)

	hasDel := false
	sawObsOn := false
	sawObsOff := false
	for _, r := range recs {
		if r.value.delBytes.set || r.value.delLat.set {
			hasDel = true
			if r.value.observer.set {
				if r.value.observer.val {
					sawObsOn = true
				} else {
					sawObsOff = true
				}
			}
		}
	}
	if !hasDel {
		return
	}
	addTokenCost(&m.DeliveryBytes, nil)
	addFloatCostInt(&m.DeliveryLatencyMs, nil)
	if sawObsOn {
		addTokenCost(&m.DeliveryBytesObserverOn, nil)
		addFloatCostInt(&m.DeliveryLatencyMsObserverOn, nil)
	}
	if sawObsOff {
		addTokenCost(&m.DeliveryBytesObserverOff, nil)
		addFloatCostInt(&m.DeliveryLatencyMsObserverOff, nil)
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
// resolveBySource, then requires all sources reporting on the gate to agree.
func resolveUnitGate(recs []versionedRecord[GateStatus], dq *UnitDataQuality) gateResolution {
	resolved := resolveBySource(recs, dq, sourceWindow[GateStatus]{success: GatePassed, uncredited: GateUnknown})
	if len(resolved) == 0 {
		return gateResolution{status: GateUnknown}
	}

	statuses := map[GateStatus]struct{}{}
	var (
		hasConflict   bool
		hasMissingVer bool
		missingPassAt bool
		latestPassAt  *time.Time
	)
	for _, sr := range resolved {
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

func safetyOutcome(o ReleaseOutcome) bool {
	return o == OutcomeFailed || o == OutcomeRollback
}

func outcomeWindow() sourceWindow[ReleaseOutcome] {
	return sourceWindow[ReleaseOutcome]{
		success: OutcomeVerifiedLive, uncredited: OutcomeCensored,
		safety: safetyOutcome,
	}
}

// resolveUnitOutcome resolves verified outcomes per source identity first via
// resolveBySource, then orders successive distinct-source outcomes by strict
// source timestamp. Same-source or same-timestamp disagreements resolve to
// OutcomeUnknown with conflict.
func resolveUnitOutcome(verified []versionedRecord[ReleaseOutcome], observed ReleaseOutcome, hasObserved bool, dq *UnitDataQuality) (ReleaseOutcome, *time.Time, bool, bool) {
	resolved := resolveBySource(verified, dq, outcomeWindow())
	// A correction to live after the cutoff withdraws that source's
	// earlier result. It cannot compete on time with other sources.
	before := len(resolved)
	resolved = slices.DeleteFunc(resolved, func(r sourceResolution[ReleaseOutcome]) bool {
		return r.uncreditedSuccess
	})
	if len(resolved) == 0 {
		if before != 0 {
			return OutcomeCensored, nil, false, false
		}
		if hasObserved {
			return observed, nil, false, false
		}
		return OutcomeUnknown, nil, false, false
	}

	distinct := map[ReleaseOutcome]struct{}{}
	for _, sr := range resolved {
		if sr.hasConflict {
			return OutcomeUnknown, nil, true, sr.hasMissingVer
		}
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

// partitionExclusiveRoleTime partitions [start, end] according to BOARDS.md
// priority order and reports uncoveredActionable=true if any actionable segment
// not covered by blocked, executing, or queued lacks availability evidence.
func partitionExclusiveRoleTime(
	start, end time.Time,
	blocked, executing, queued, available, actionable, waiting, finished []interval,
) (map[RoleTimeState]float64, bool) {
	out := map[RoleTimeState]float64{}
	uncoveredActionable := false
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
		case coversSegment(actionable, a, b):
			if coversSegment(available, a, b) {
				out[RoleStateActionableIdle] += dur
			} else {
				uncoveredActionable = true
				out[RoleStateUnknown] += dur
			}
		case coversSegment(waiting, a, b):
			out[RoleStateWaitingOnCondition] += dur
		case coversSegment(finished, a, b):
			out[RoleStateFinished] += dur
		default:
			out[RoleStateUnknown] += dur
		}
	}
	return out, uncoveredActionable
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
