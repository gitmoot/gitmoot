package boardreplay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// normalizedUnit holds the Stage 1 + Stage 2 output for one release unit:
// authorized, UTC-normalized, enum-normalized, total-ordered, payload-deduped
// events together with authoritative epochs, source-clock epoch boundaries,
// owner/trusted pinned full revisions, explicitly targeted supersession rules,
// and window bounds.
type normalizedUnit struct {
	owner          string
	rosterSet      map[string]struct{}
	eligibleRoles  []string
	events         []Event
	dq             UnitDataQuality
	latestEpoch    int
	openEpochs     map[int]bool
	lateCostEpochs map[int]time.Time
	epochNums      []int
	epochSrcStart  map[int]*time.Time
	epochRevision  map[int]string
	epochRevConf   map[int]bool
	supRules       []supersessionRule
	allSupRules    []supersessionRule
	lagTotalSec    float64
	lagObserved    int
	lagEligible    int
	cutoff         *time.Time
	windowStart    time.Time
	windowEnd      time.Time
	hasWindow      bool
}

// Derived bounds can time work, but only an explicit end excludes evidence.
func afterCutoff(at, cutoff *time.Time) bool {
	return cutoff != nil && at != nil && at.After(*cutoff)
}

// supersessionRule carries explicit target selectors (Replaces, ReplacesNamespace,
// ReplacesVersion) distinct from the superseding event's own SourceNamespace and
// SourceVersion so unrelated metadata on the superseder never blocks a valid
// withdrawal or withdraws a newer target version.
type supersessionRule struct {
	target          string
	epoch           int
	targetNamespace string
	targetVersion   *int64
	actor           string
	sourceEv        Event
	trusted         bool
}

// ingestAndNormalize runs Stage 1 (ingest, UTC + enum normalization, scope/
// reviewer/roster+owner filtering, strict transitive total-order sort,
// payload-aware dedup) and Stage 2 (explicitly targeted supersession,
// owner/trusted epoch discovery, source-clock boundaries, owner/trusted full
// revision pinning).
func ingestAndNormalize(u UnitInput, datasetWindow TimeWindow) normalizedUnit {
	owner := strings.TrimSpace(u.Owner)
	reviewerSet := map[string]struct{}{}
	for _, r := range u.Reviewers {
		if s := strings.TrimSpace(r); s != "" {
			reviewerSet[s] = struct{}{}
		}
	}
	// Invalid enrollment: if the declared owner is in the reviewer set, fail
	// closed by revoking owner authority rather than granting access.
	if owner != "" {
		if _, ownerIsRev := reviewerSet[owner]; ownerIsRev {
			owner = ""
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

	// Stage 1a: Normalize timestamps to UTC and enums ONCE on ingest; filter
	// out-of-scope, reviewer, and unauthorized actors. Accept the unit's
	// non-reviewer Owner as an authorized actor even if omitted from Roster.
	authorized := make([]Event, 0, len(u.Events))
	var lateReplacements []Event
	var lastOccurred *time.Time
	wantProj := strings.TrimSpace(u.Project)
	wantAtt := strings.TrimSpace(u.Attempt)
	cutoff := u.Window.End
	if cutoff == nil {
		cutoff = datasetWindow.End
	}

	for _, rawEv := range u.Events {
		ev := normalizeEventInput(rawEv)

		if ev.Project != wantProj || ev.Attempt != wantAtt {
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
		if ev.Actor != "" && !ev.TrustedEvidenceAdapter {
			_, inRoster := rosterSet[ev.Actor]
			isOwner := owner != "" && ev.Actor == owner
			if !inRoster && !isOwner {
				dq.UnauthorizedIgnored++
				continue
			}
		}
		if afterCutoff(ev.OccurredAt, cutoff) {
			// A replacement outside the measured window cannot move a
			// boundary or authorize work. Keep it only for cost corrections.
			if ev.Kind == KindEpochReplaced {
				lateReplacements = append(lateReplacements, ev)
			}
			// A correction can arrive after the work window. Resolve the
			// whole source history before deciding which version counted.
			if ev.Kind != KindSuperseded && ev.Kind != KindCost &&
				!((ev.Kind == KindGateEvidence || ev.Kind == KindOutcome) && ev.TrustedEvidenceAdapter && ev.Basis == BasisVerified) {
				dq.AfterWindowIgnored++
				continue
			}
		} else if ev.MembershipComplete != nil && !*ev.MembershipComplete {
			dq.MembershipUnknown = true
		}
		if ev.OccurredAt != nil {
			if lastOccurred != nil && ev.OccurredAt.Before(*lastOccurred) {
				dq.OutOfOrderEvents++
			}
			cp := *ev.OccurredAt
			lastOccurred = &cp
		}
		authorized = append(authorized, ev)
	}

	// Stage 1b: Strict transitive total-order sort BEFORE deduplication.
	sort.Slice(authorized, func(i, j int) bool {
		return compareEvents(authorized[i], authorized[j]) < 0
	})

	// Stage 1c: Payload-aware deduplication over UTC-normalized semantic payloads.
	deduped := make([]Event, 0, len(authorized))
	seenFingerprints := map[string]map[string]struct{}{}
	for _, ev := range authorized {
		key := stableEventDedupKey(ev)
		fp := eventSemanticFingerprint(ev)
		fps, exists := seenFingerprints[key]
		if !exists {
			seenFingerprints[key] = map[string]struct{}{fp: {}}
			deduped = append(deduped, ev)
			continue
		}
		if _, dup := fps[fp]; dup {
			dq.DuplicateEventsDropped++
			continue
		}
		fps[fp] = struct{}{}
		dq.ContradictoryEvidence++
		deduped = append(deduped, ev)
	}

	// Stage 2a: Demote untrusted verified claims and collect candidate
	// supersession rules using explicit target fields (never the superseder's
	// own SourceNamespace or SourceVersion).
	candidateSup := make([]supersessionRule, 0)
	for i := range deduped {
		ev := &deduped[i]
		if ev.Basis == BasisVerified && !ev.TrustedEvidenceAdapter {
			ev.Basis = BasisObserved
			dq.UntrustedVerifiedDemote++
		}
		if ev.Kind == KindSuperseded && ev.Replaces != "" {
			candidateSup = append(candidateSup, supersessionRule{
				target:          ev.Replaces,
				epoch:           ev.Epoch,
				targetNamespace: ev.ReplacesNamespace,
				targetVersion:   ev.ReplacesVersion,
				actor:           ev.Actor,
				sourceEv:        *ev,
				trusted:         ev.TrustedEvidenceAdapter,
			})
		}
	}

	// Stage 2b: Authoritative epoch discovery — ONLY Owner or trusted adapter
	// may open/replace epochs or pin epoch revisions (including epoch 1).
	isEpochAuthority := func(ev Event) bool {
		if ev.TrustedEvidenceAdapter {
			return true
		}
		return owner != "" && ev.Actor == owner
	}

	var lateCostEpochs map[int]time.Time
	for _, ev := range lateReplacements {
		if !isEpochAuthority(ev) {
			continue
		}
		if sup, _ := matchSupersession(ev, candidateSup, owner, nil); sup {
			continue
		}
		if lateCostEpochs == nil {
			lateCostEpochs = make(map[int]time.Time)
		}
		if start, ok := lateCostEpochs[ev.Epoch]; !ok || ev.OccurredAt.Before(start) {
			lateCostEpochs[ev.Epoch] = *ev.OccurredAt
		}
	}

	openEpochs := map[int]bool{1: true}
	epochSrcStart := map[int]*time.Time{}
	latestEpoch := 1

	for _, ev := range deduped {
		if ev.Kind != KindEpochReplaced {
			continue
		}
		if sup, _ := matchSupersession(ev, candidateSup, owner, nil); sup {
			continue
		}
		if !isEpochAuthority(ev) {
			dq.UnauthorizedIgnored++
			continue
		}
		openEpochs[ev.Epoch] = true
		if ev.Epoch > latestEpoch {
			latestEpoch = ev.Epoch
		}
		if ev.Epoch > 1 {
			if src := eventSourceTime(ev); src != nil {
				if prev := epochSrcStart[ev.Epoch]; prev == nil || src.Before(*prev) {
					cp := *src
					epochSrcStart[ev.Epoch] = &cp
				}
			}
		}
	}

	// Filter out unauthorized openers; keep all remaining events (including
	// unopened-epoch events, which Stage 4 inspects in one unified pass so
	// per-measure unknowns, wakes, and costs stay consistent without double-counting).
	retained := make([]Event, 0, len(deduped))
	openEventCount := 0
	for _, ev := range deduped {
		if ev.Kind == KindEpochReplaced && !isEpochAuthority(ev) {
			continue
		}
		if ev.Kind == KindScopeAccepted && !isEpochAuthority(ev) {
			dq.UnauthorizedIgnored++
			continue
		}
		if openEpochs[ev.Epoch] {
			openEventCount++
		} else if !costAfterReplacement(lateCostEpochs, ev) {
			dq.UnauthorizedIgnored++
		}
		retained = append(retained, ev)
	}
	dq.DeduplicatedEvents = openEventCount

	// Open-epoch supersession rules (tracked for UnmatchedSupersessions) and
	// all rules (so unopened-epoch costs/wakes also honor same-epoch withdrawals).
	supRules := make([]supersessionRule, 0, len(candidateSup))
	for _, rule := range candidateSup {
		if openEpochs[rule.epoch] {
			supRules = append(supRules, rule)
		}
	}

	// Stage 2c: Observation lag, missing-timestamp counts, and time window bounds
	// over open-epoch events.
	var (
		lagTotalSec float64
		lagObserved int
		lagEligible int
		minTime     *time.Time
		maxTime     *time.Time
	)
	recordTimeBound := func(ts *time.Time) {
		if ts == nil {
			return
		}
		if minTime == nil || ts.Before(*minTime) {
			cp := *ts
			minTime = &cp
		}
		if maxTime == nil || ts.After(*maxTime) {
			cp := *ts
			maxTime = &cp
		}
	}
	for _, ev := range retained {
		// Corrections can revise results without expanding the lag sample.
		if !openEpochs[ev.Epoch] || afterCutoff(ev.OccurredAt, cutoff) {
			continue
		}
		if ev.OccurredAt == nil {
			dq.MissingTimestampEvents++
		}
		lagEligible++
		if ev.OccurredAt != nil && ev.ObservedAt != nil {
			lag := ev.ObservedAt.Sub(*ev.OccurredAt).Seconds()
			if lag >= 0 {
				lagTotalSec += lag
				lagObserved++
				if lag > 0 {
					dq.DelayedEvents++
				}
			} else {
				dq.ContradictoryEvidence++
			}
		}
		recordTimeBound(ev.OccurredAt)
		recordTimeBound(ev.ObservedAt)
		recordTimeBound(ev.EndedAt)
	}

	epochNums := make([]int, 0, len(openEpochs))
	for ep := range openEpochs {
		epochNums = append(epochNums, ep)
	}
	slices.Sort(epochNums)

	winStart, winEnd, hasWin := resolveUnitWindow(u.Window.Start, datasetWindow.Start, cutoff, minTime, maxTime)

	norm := normalizedUnit{
		owner:          owner,
		rosterSet:      rosterSet,
		eligibleRoles:  eligibleRoles,
		events:         retained,
		dq:             dq,
		latestEpoch:    latestEpoch,
		openEpochs:     openEpochs,
		lateCostEpochs: lateCostEpochs,
		epochNums:      epochNums,
		epochSrcStart:  epochSrcStart,
		epochRevision:  map[int]string{},
		epochRevConf:   map[int]bool{},
		supRules:       supRules,
		allSupRules:    candidateSup,
		lagTotalSec:    lagTotalSec,
		lagObserved:    lagObserved,
		lagEligible:    lagEligible,
		cutoff:         cutoff,
		windowStart:    winStart,
		windowEnd:      winEnd,
		hasWindow:      hasWin,
	}

	// Stage 2d: Strict owner/trusted full-revision pinning per open epoch.
	// ONLY non-superseded, non-stale (before epoch source end) KindScopeAccepted
	// / KindEpochReplaced from the Owner or a trusted evidence adapter with a
	// valid full commit SHA (40 or 64 hex chars) may pin an epoch's revision.
	authEpochRevs := map[int]map[string]struct{}{}
	for _, ev := range retained {
		if !openEpochs[ev.Epoch] {
			continue
		}
		if ev.Kind != KindScopeAccepted && ev.Kind != KindEpochReplaced {
			continue
		}
		if sup, _ := matchSupersession(ev, supRules, owner, nil); sup {
			continue
		}
		if norm.afterEpochEnd(ev) {
			continue
		}
		if ev.Revision == "" {
			continue
		}
		if !isValidFullRevision(ev.Revision) {
			norm.dq.RevisionMismatches++
			continue
		}
		if authEpochRevs[ev.Epoch] == nil {
			authEpochRevs[ev.Epoch] = map[string]struct{}{}
		}
		authEpochRevs[ev.Epoch][ev.Revision] = struct{}{}
	}

	for ep := range openEpochs {
		revs := authEpochRevs[ep]
		if len(revs) == 1 {
			for r := range revs {
				norm.epochRevision[ep] = r
			}
		} else if len(revs) > 1 {
			norm.epochRevConf[ep] = true
			norm.dq.ContradictoryEvidence++
			norm.dq.RevisionMismatches++
		}
	}

	return norm
}

func costAfterReplacement(starts map[int]time.Time, ev Event) bool {
	start, ok := starts[ev.Epoch]
	return ok && ev.Kind == KindCost && ev.OccurredAt != nil && !ev.OccurredAt.Before(start)
}

func normalizeEventInput(raw Event) Event {
	ev := raw
	ev.Project = strings.TrimSpace(ev.Project)
	ev.Attempt = strings.TrimSpace(ev.Attempt)
	ev.Revision = strings.ToLower(strings.TrimSpace(ev.Revision))
	ev.EventID = strings.TrimSpace(ev.EventID)
	ev.Actor = strings.TrimSpace(ev.Actor)
	ev.Responsible = strings.TrimSpace(ev.Responsible)
	ev.Recipient = strings.TrimSpace(ev.Recipient)
	ev.Unblocker = strings.TrimSpace(ev.Unblocker)
	ev.NextAction = strings.TrimSpace(ev.NextAction)
	ev.SourceNamespace = strings.TrimSpace(ev.SourceNamespace)
	ev.SourceKind = strings.TrimSpace(ev.SourceKind)
	ev.SourceID = strings.TrimSpace(ev.SourceID)
	ev.Replaces = strings.TrimSpace(ev.Replaces)
	ev.ReplacesNamespace = strings.TrimSpace(ev.ReplacesNamespace)
	ev.ClaimID = strings.TrimSpace(ev.ClaimID)
	ev.AcceptedSuccessor = strings.TrimSpace(ev.AcceptedSuccessor)
	ev.GateID = strings.TrimSpace(ev.GateID)
	ev.HandoffID = strings.TrimSpace(ev.HandoffID)
	ev.LinkedHandoffID = strings.TrimSpace(ev.LinkedHandoffID)
	ev.WakeID = strings.TrimSpace(ev.WakeID)
	ev.BlockerID = strings.TrimSpace(ev.BlockerID)
	ev.DeliveryState = strings.ToLower(strings.TrimSpace(ev.DeliveryState))

	ev.Scope = normalizeScopes(ev.Scope)
	ev.DependencyIDs = normalizeScopes(ev.DependencyIDs)
	ev.OccurredAt = toUTCPtr(ev.OccurredAt)
	ev.ObservedAt = toUTCPtr(ev.ObservedAt)
	ev.EndedAt = toUTCPtr(ev.EndedAt)
	ev.ExpiresAt = toUTCPtr(ev.ExpiresAt)

	if ev.Epoch <= 0 {
		ev.Epoch = 1
	}
	if ev.Kind == KindGateEvidence {
		ev.GateStatus = normalizeGateStatus(ev.GateStatus)
	}
	if ev.Kind == KindOutcome {
		ev.Outcome = normalizeReleaseOutcome(ev.Outcome)
	}
	if ev.Kind == KindWake {
		ev.WakeCause = normalizeWakeCause(ev.WakeCause)
		ev.WakeClass = normalizeWakeClass(ev.WakeClass)
	}
	return ev
}

// matchSupersession checks whether ev is withdrawn by any explicitly targeted
// supersession rule. When matchedRules is non-nil, EVERY authorized matching
// rule is marked matched so repeated valid withdrawals are never miscounted as
// unmatched. EventID matches within the same epoch; SourceID matches within the
// same epoch using only explicit targetNamespace/targetVersion (if supplied) or
// strict total order (compareEvents(ev, rule.sourceEv) < 0) when unversioned.
func matchSupersession(ev Event, rules []supersessionRule, owner string, matchedRules []bool) (superseded bool, unauthorizedAttempt bool) {
	if ev.Kind == KindSuperseded || len(rules) == 0 {
		return false, false
	}
	needsTrusted := ev.Basis == BasisVerified && ev.TrustedEvidenceAdapter
	needsOwnerOrTrusted := ev.Kind == KindEpochReplaced || ev.Kind == KindScopeAccepted
	for idx, r := range rules {
		if r.epoch != ev.Epoch {
			continue
		}
		matched := false
		if ev.EventID != "" && r.target == ev.EventID {
			matched = true
		} else if ev.SourceID != "" && r.target == ev.SourceID {
			if r.targetNamespace != "" && ev.SourceNamespace != r.targetNamespace {
				continue
			}
			if r.targetVersion != nil {
				if ev.SourceVersion != nil {
					matched = *ev.SourceVersion <= *r.targetVersion
				} else {
					matched = compareEvents(ev, r.sourceEv) < 0
				}
			} else {
				matched = compareEvents(ev, r.sourceEv) < 0
			}
		}
		if !matched {
			continue
		}
		if needsTrusted && !r.trusted {
			unauthorizedAttempt = true
			continue
		}
		if needsOwnerOrTrusted && !r.trusted && (owner == "" || r.actor != owner) {
			unauthorizedAttempt = true
			continue
		}
		superseded = true
		if idx < len(matchedRules) {
			matchedRules[idx] = true
		}
	}
	if superseded {
		return true, false
	}
	return false, unauthorizedAttempt
}

// afterEpochEnd reports whether ev belongs to a replaced epoch and has a source
// timestamp at or after that epoch's strict source-clock end boundary.
func (n *normalizedUnit) afterEpochEnd(ev Event) bool {
	if ev.Epoch >= n.latestEpoch {
		return false
	}
	src := eventSourceTime(ev)
	if src == nil {
		return false
	}
	// A later timed replacement proves staleness even when the immediate
	// successor has no source time. It does not prove a duration boundary.
	for _, ep := range n.epochNums {
		if ep > ev.Epoch {
			if at := n.epochSrcStart[ep]; at != nil && !src.Before(*at) {
				return true
			}
		}
	}
	return false
}

// epochSourceEndFor returns the strict source-clock end boundary for ep.
// If a later epoch replaced ep without an occurred_at timestamp, ok is false so
// callers never fabricate measured durations from observed_at.
func (n *normalizedUnit) epochSourceEndFor(ep int) (time.Time, bool) {
	for _, nextEp := range n.epochNums {
		if nextEp > ep {
			src := n.epochSrcStart[nextEp]
			if src == nil {
				return time.Time{}, false
			}
			return *src, true
		}
	}
	if !n.hasWindow {
		return time.Time{}, false
	}
	return n.windowEnd, true
}

// revisionMatchesEpoch enforces strict revision binding. When requireRevision is
// true (verified gates and verified outcomes), BOTH the owner/trusted pinned
// full revision for the epoch and ev.Revision must be non-empty and identical.
func (n *normalizedUnit) revisionMatchesEpoch(ev Event, requireRevision bool) bool {
	pinned := n.epochRevision[ev.Epoch]
	if requireRevision {
		return pinned != "" && isValidFullRevision(ev.Revision) && ev.Revision == pinned
	}
	if pinned == "" || ev.Revision == "" {
		return true
	}
	return ev.Revision == pinned
}

// Stage 3: Unified generic per-source version resolver and source grouping
// helper used across gates, outcomes, and costs.

type versionedRecord[T comparable] struct {
	sourceKey string
	version   *int64
	value     T
	at        *time.Time
	unopened  bool
	late      bool
}

type sourceResolution[T comparable] struct {
	sourceKey             string
	value                 T
	earliestAt            *time.Time
	latestAt              *time.Time
	hasConflict           bool
	hasMissingVer         bool
	allCandidatesUnopened bool
	uncreditedSuccess     bool
	records               []versionedRecord[T]
}

// sourceWindow separates credit earned by the cutoff from corrections to
// existing records. Only a safety failure can introduce a new source later.
type sourceWindow[T comparable] struct {
	success, uncredited T
	safety              func(T) bool
}

func resolveBySource[T comparable](recs []versionedRecord[T], dq *UnitDataQuality, window sourceWindow[T]) []sourceResolution[T] {
	if len(recs) == 0 {
		return nil
	}
	grouped := map[string][]versionedRecord[T]{}
	keys := make([]string, 0)
	for _, r := range recs {
		if _, ok := grouped[r.sourceKey]; !ok {
			keys = append(keys, r.sourceKey)
		}
		grouped[r.sourceKey] = append(grouped[r.sourceKey], r)
	}
	slices.Sort(keys)

	out := make([]sourceResolution[T], 0, len(keys))
	for _, k := range keys {
		history := grouped[k]
		// Partition this private group in place. Resolution depends on
		// version, not arrival order, and does not mutate the input events.
		n := 0
		safety := false
		for i, r := range history {
			if !r.late {
				history[n], history[i] = history[i], history[n]
				n++
			} else if window.safety != nil && window.safety(r.value) {
				safety = true
			}
		}
		if n == 0 && !safety {
			dq.AfterWindowIgnored += len(history)
			continue
		}
		res := resolveSingleSource(history)
		if n < len(history) && !res.hasConflict && window.success != window.uncredited && res.value == window.success {
			// A late positive correction can undo a failure but cannot
			// supply a new success time. Repeated success retains its
			// original in-window time, including against newer sources.
			if n == 0 {
				dq.AfterWindowIgnored += len(history)
				continue
			}
			early := resolveSingleSource(history[:n])
			if !early.hasConflict && early.value == window.success {
				res = early
				dq.AfterWindowIgnored += len(history) - n
			} else {
				res.value = window.uncredited
				res.uncreditedSuccess = true
			}
		}
		res.sourceKey = k
		res.records = history
		out = append(out, res)
	}
	return out
}

func resolveSingleSource[T comparable](recs []versionedRecord[T]) sourceResolution[T] {
	var zero T
	if len(recs) == 0 {
		return sourceResolution[T]{value: zero}
	}
	var (
		hasNilVer    bool
		hasVersioned bool
		maxVer       int64 = math.MinInt64
		allValues          = map[T]struct{}{}
	)
	for _, r := range recs {
		allValues[r.value] = struct{}{}
		if r.version == nil {
			hasNilVer = true
			continue
		}
		hasVersioned = true
		if *r.version > maxVer {
			maxVer = *r.version
		}
	}

	if hasNilVer && len(allValues) > 1 {
		return sourceResolution[T]{
			value:         zero,
			hasConflict:   true,
			hasMissingVer: true,
		}
	}

	candidates := recs
	if hasVersioned {
		candidates = make([]versionedRecord[T], 0, len(recs))
		for _, r := range recs {
			if r.version != nil && *r.version == maxVer {
				candidates = append(candidates, r)
			}
		}
	}

	topValues := map[T]struct{}{}
	var earliest, latest *time.Time
	allUnopened := len(candidates) > 0
	for _, r := range candidates {
		if !r.unopened {
			allUnopened = false
		}
		topValues[r.value] = struct{}{}
		if r.at != nil {
			if earliest == nil || r.at.Before(*earliest) {
				cp := *r.at
				earliest = &cp
			}
			if latest == nil || r.at.After(*latest) {
				cp := *r.at
				latest = &cp
			}
		}
	}
	if len(topValues) != 1 {
		return sourceResolution[T]{
			value:                 zero,
			hasConflict:           true,
			allCandidatesUnopened: allUnopened,
		}
	}
	for v := range topValues {
		return sourceResolution[T]{
			value:                 v,
			earliestAt:            earliest,
			latestAt:              latest,
			allCandidatesUnopened: allUnopened,
		}
	}
	return sourceResolution[T]{value: zero}
}

func eventSourceKey(ev Event) string {
	if ev.SourceID != "" {
		// A separator in either field must not join unrelated histories.
		return fmt.Sprintf("src|%q|%q", ev.SourceNamespace, ev.SourceID)
	}
	if ev.EventID != "" {
		return "ev|" + ev.EventID
	}
	return fmt.Sprintf("anon|%s|%d", ev.Kind, ev.Sequence)
}

// eventSourceTime returns strictly the source clock (occurred_at) for measured
// durations. Missing source time stays nil (unknown).
func eventSourceTime(ev Event) *time.Time {
	if ev.OccurredAt != nil {
		t := ev.OccurredAt.UTC()
		return &t
	}
	return nil
}

// eventOrderTime returns occurred_at if present, else observed_at, strictly
// for deterministic ordering (never staleness or measured durations).
func eventOrderTime(ev Event) *time.Time {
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

func resolveUnitWindow(start, datasetStart, end, minTime, maxTime *time.Time) (time.Time, time.Time, bool) {
	if start == nil {
		start = datasetStart
	}
	if start == nil {
		start = minTime
	}
	if end == nil {
		end = maxTime
	}
	if start == nil || end == nil || !start.Before(*end) {
		return time.Time{}, time.Time{}, false
	}
	return start.UTC(), end.UTC(), true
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
	if ev.SourceID != "" {
		return fmt.Sprintf("src|%q|%q|%q|%d|%s|%s|%q|%s",
			ev.SourceNamespace, ev.Project, ev.Attempt, ev.Epoch, string(ev.Kind), sub, ev.SourceID, ver)
	}
	return fmt.Sprintf("ev|%s|%s|%d|%s|%s|%s|%s",
		ev.Project, ev.Attempt, ev.Epoch, string(ev.Kind), sub, ev.EventID, ver)
}

// eventSemanticFingerprint hashes the UTC-normalized event semantic payload
// (excluding arrival-only ObservedAt, Sequence, and EventID when SourceID is set).
func eventSemanticFingerprint(ev Event) string {
	cp := ev
	cp.ObservedAt = nil
	cp.Sequence = 0
	if cp.SourceID != "" {
		cp.EventID = ""
	}
	cp.OccurredAt = toUTCPtr(cp.OccurredAt)
	cp.EndedAt = toUTCPtr(cp.EndedAt)
	cp.ExpiresAt = toUTCPtr(cp.ExpiresAt)
	raw, _ := json.Marshal(cp)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func compareTimePtr(a, b *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	case a.Before(*b):
		return -1
	case a.After(*b):
		return 1
	default:
		return 0
	}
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

// compareEvents defines a strict transitive total order over a pure
// lexicographic tuple: (orderTime, Epoch, !hasSequence, Sequence,
// SourceNamespace, SourceID, SourceVersion, Kind, EventID, ObservedAt,
// SemanticFingerprint). Ranking sequenced events in a dedicated bucket ahead of
// unsequenced events at the same (time, epoch) guarantees transitivity even
// when only some events carry a Sequence.
func compareEvents(a, b Event) int {
	if c := compareTimePtr(eventOrderTime(a), eventOrderTime(b)); c != 0 {
		return c
	}
	if a.Epoch != b.Epoch {
		if a.Epoch < b.Epoch {
			return -1
		}
		return 1
	}
	aHasSeq := a.Sequence > 0
	bHasSeq := b.Sequence > 0
	if aHasSeq != bHasSeq {
		if aHasSeq {
			return -1
		}
		return 1
	}
	if aHasSeq && a.Sequence != b.Sequence {
		if a.Sequence < b.Sequence {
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
	if c := compareTimePtr(a.ObservedAt, b.ObservedAt); c != 0 {
		return c
	}
	return strings.Compare(eventSemanticFingerprint(a), eventSemanticFingerprint(b))
}
