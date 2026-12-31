package boardreplay

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

type replayFixture struct {
	at                                              func(int) *time.Time
	run                                             func(...Event) UnitMeasurement
	b                                               string
	accept, ready, work, replace, live, gate, claim Event
}

func replayMinute(m int) *time.Time {
	tm := time.Date(2026, 12, 30, 10, m, 0, 0, time.UTC)
	return &tm
}

func replayInputs(t *testing.T) replayFixture {
	return replayWindow(t, TimeWindow{Start: replayMinute(0), End: replayMinute(60)})
}

func replayWindow(t *testing.T, bounds TimeWindow) replayFixture {
	at := replayMinute
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	run := func(events ...Event) UnitMeasurement {
		t.Helper()
		for i := range events {
			e := &events[i]
			e.Project, e.Attempt = "example/widget", "trial"
			if e.EventID == "" {
				e.EventID = fmt.Sprintf("e%d", i)
			}
			if e.Basis == "" {
				e.Basis = BasisObserved
			}
			if e.ObservedAt == nil {
				e.ObservedAt = e.OccurredAt
			}
		}
		u := UnitInput{Project: "example/widget", Attempt: "trial", UnitID: "unit", Owner: "lead", Roster: []string{"worker"},
			RosterSource: "opt-in", Arm: ArmB, Stratum: Stratum{ChangeSize: ChangeSizeSingle, QueueState: QueueEmpty},
			RequiredGates: []string{"ci"}, Window: bounds, Events: events}
		r, err := Replay(Dataset{ContractVersion: "1", Units: []UnitInput{u}})
		if err != nil || len(r.UnitMeasurements) != 1 {
			t.Fatalf("replay: %v, %v", r, err)
		}
		return r.UnitMeasurements[0]
	}
	accept := Event{Kind: KindScopeAccepted, Actor: "lead", Epoch: 1, Revision: a, OccurredAt: at(1)}
	ready := Event{Kind: KindReady, Epoch: 1, Actor: "worker", Responsible: "worker", HandoffID: "take", OccurredAt: at(2)}
	work := Event{Kind: KindExecution, Epoch: 1, Actor: "worker", LinkedHandoffID: "take", OccurredAt: at(20), EndedAt: at(25)}
	replace := Event{Kind: KindEpochReplaced, Actor: "lead", Epoch: 2, Revision: b, ObservedAt: at(10)}
	live := Event{Kind: KindOutcome, Epoch: 1, Revision: a, Basis: BasisVerified, TrustedEvidenceAdapter: true, Outcome: OutcomeVerifiedLive, OccurredAt: at(30)}
	gate := Event{Kind: KindGateEvidence, Epoch: 1, Revision: a, Basis: BasisVerified, TrustedEvidenceAdapter: true, GateID: "ci", GateStatus: GatePassed, OccurredAt: at(5)}
	claim := Event{Kind: KindClaim, ClaimID: "mine", ClaimAction: ClaimReserve, Scope: []string{"api"}, Actor: "worker", Epoch: 1, OccurredAt: at(3)}
	return replayFixture{at, run, b, accept, ready, work, replace, live, gate, claim}
}

func TestReplayObservationBoundaries(t *testing.T) {
	f := replayInputs(t)
	at, run, b, accept, live := f.at, f.run, f.b, f.accept, f.live
	t.Run("future gap preserves completed dependency", func(t *testing.T) {
		ready, work, gate := f.ready, f.work, f.gate
		ready.DependencyIDs = []string{"ci"}
		bad := gate
		bad.Epoch, bad.Revision, bad.GateStatus = 2, b, GateFailed
		second, later := ready, work
		second.HandoffID, second.DependencyIDs, second.OccurredAt = "next", nil, at(25)
		later.LinkedHandoffID, later.OccurredAt, later.EndedAt = "next", at(30), at(31)
		avail := Event{Kind: KindAvailability, Actor: "worker", Epoch: 1, OccurredAt: at(0), EndedAt: at(60)}
		m := run(accept, gate, ready, work, second, later, avail, bad).Measures
		if m.RequiredGates.Unverified != 1 || m.ActionableWaitHandoffs.Count != 2 ||
			!m.ActionableWaitSeconds.Known || *m.ActionableWaitSeconds.Seconds != 1200 ||
			!m.ActionableIdleSeconds.Known || *m.ActionableIdleSeconds.Seconds != 1200 {
			t.Fatalf("later evidence changed historical handoffs: %+v", m)
		}
	})
	t.Run("missing replacement cannot order acceptance", func(t *testing.T) {
		replace := f.replace
		old, newer, end := accept, accept, live
		old.OccurredAt = at(15)
		newer.Epoch, newer.Revision, newer.ObservedAt = 2, b, at(10)
		end.Epoch, end.Revision = 2, b
		for _, stamp := range []*time.Time{nil, at(10)} {
			newer.OccurredAt = stamp
			if run(old, newer, live).Measures.ReleaseTimeSeconds.Known {
				t.Errorf("unopened acceptance at %v silently ignored", stamp)
			}
		}
		if run(old, replace, end).Measures.ReleaseTimeSeconds.Known {
			t.Error("old acceptance has no proven source boundary")
		}
		replace.OccurredAt, newer.OccurredAt = at(10), nil
		if got := run(accept, replace, newer, end).Measures.ReleaseTimeSeconds; !got.Known || *got.Seconds != 1740 {
			t.Fatalf("timed replacement proves original acceptance first: %+v", got)
		}
	})
	t.Run("future work is outside the cut not stale", func(t *testing.T) {
		late, future := f.work, f.replace
		late.OccurredAt, late.EndedAt = at(70), at(72)
		future.OccurredAt, future.ObservedAt = at(80), at(80)
		relay := Event{Kind: KindHandoffRelay, Epoch: 1, Actor: "lead", LinkedHandoffID: "take", Recipient: "worker", OccurredAt: at(70)}
		reserve := f.claim
		reserve.OccurredAt = at(70)
		for _, more := range [][]Event{nil, {future}} {
			u := run(append([]Event{accept, f.ready, late, relay, reserve}, more...)...)
			if u.Measures.ActionableWaitSeconds.Known || u.Measures.CoordinatorRelays.Known ||
				u.Measures.ClaimsReserved.Known || u.DataQuality.StaleEpochEventsIgnored != 0 {
				t.Fatalf("work beyond observation cutoff counted: %+v", u)
			}
		}
	})
	t.Run("unauthorized counted once", func(t *testing.T) {
		bad := Event{Kind: KindBlocked, Epoch: 2, Actor: "lead", OccurredAt: at(10)}
		optional := Event{Kind: KindHold, Epoch: 1, Actor: "lead", OccurredAt: at(5)}
		if got := run(bad, optional).DataQuality.UnauthorizedIgnored; got != 1 {
			t.Fatalf("one unauthorized event, got %d", got)
		}
	})
}

func TestReplayLateSafetyCorrections(t *testing.T) {
	f := replayInputs(t)
	live := f.live
	v1, v2 := int64(1), int64(2)
	live.SourceID, live.EventID, live.SourceVersion = "outcome", "installed", &v1
	withdraw := Event{Kind: KindSuperseded, Epoch: 1, TrustedEvidenceAdapter: true, Replaces: live.EventID, OccurredAt: f.at(70)}
	correction := live
	correction.EventID, correction.SourceVersion, correction.Outcome, correction.OccurredAt = "correction", &v2, OutcomeFailed, f.at(70)
	rollback := correction
	rollback.SourceID, rollback.Outcome = "other", OutcomeRollback
	for _, tc := range []struct {
		change Event
		want   ReleaseOutcome
	}{{withdraw, OutcomeUnknown}, {correction, OutcomeFailed}, {rollback, OutcomeRollback}} {
		u := f.run(tc.change, f.accept, live)
		if u.Outcome != tc.want || u.Measures.ReleaseTimeSeconds.Known {
			t.Errorf("late %s/%s left %s, want %s without a duration", tc.change.Kind, tc.change.Outcome, u.Outcome, tc.want)
		}
	}
	late := live
	late.OccurredAt = f.at(70)
	u := f.run(f.accept, late)
	data, err := json.Marshal(u.DataQuality)
	var quality struct {
		Skipped int `json:"after_window_ignored"`
	}
	if err != nil || json.Unmarshal(data, &quality) != nil || u.Outcome == OutcomeVerifiedLive || quality.Skipped != 1 {
		t.Errorf("out-of-window success: %+v", u)
	}
	other := f.accept
	other.Revision = f.b
	for _, outcome := range []ReleaseOutcome{OutcomeFailed, OutcomeRollback} {
		report := Event{Kind: KindOutcome, Epoch: 1, Actor: "lead", Outcome: outcome, OccurredAt: f.at(30)}
		if got := f.run(f.accept, other, report).Outcome; got != outcome {
			t.Errorf("observed %s under conflicting pins became %s", outcome, got)
		}
	}
}

func TestReplayLateSourceVersions(t *testing.T) {
	f := replayInputs(t)
	v1, v2 := int64(1), int64(2)
	for _, versioned := range []bool{false, true} {
		first, second := f.live, f.live
		first.SourceID, second.SourceID, second.OccurredAt = "out", "out", f.at(70)
		gate, repeat := f.gate, f.gate
		gate.SourceID, repeat.SourceID, repeat.OccurredAt = "job", "job", f.at(70)
		if versioned {
			first.SourceVersion, second.SourceVersion = &v1, &v2
			gate.SourceVersion, repeat.SourceVersion = &v1, &v2
		}
		ready := f.ready
		ready.DependencyIDs = []string{"ci"}
		u := f.run(f.accept, second, first, ready, repeat, gate, f.work)
		m := u.Measures
		if u.Outcome != OutcomeVerifiedLive || !m.ReleaseTimeSeconds.Known || *m.ReleaseTimeSeconds.Seconds != 1740 ||
			m.RequiredGates.Satisfied != 1 || !m.ActionableWaitSeconds.Known || *m.ActionableWaitSeconds.Seconds != 900 {
			t.Errorf("repeated success changed in-window proof (versioned=%t): %+v", versioned, u)
		}
		if versioned {
			first.Outcome, gate.GateStatus = OutcomeFailed, GateFailed
			u = f.run(f.accept, first, second, gate, repeat)
			if u.Outcome != OutcomeCensored || u.Measures.ReleaseTimeSeconds.Known || u.Measures.RequiredGates.Unverified != 1 {
				t.Errorf("late positive correction credited as timely: %+v", u)
			}
		}
	}
	bad, corrected := f.live, f.live
	bad.SourceID, bad.SourceVersion, bad.Outcome, bad.OccurredAt = "other", &v1, OutcomeFailed, f.at(70)
	corrected.SourceID, corrected.SourceVersion, corrected.OccurredAt = "other", &v2, f.at(75)
	for _, outcome := range []ReleaseOutcome{OutcomeVerifiedLive, OutcomeUnknown} {
		corrected.Outcome = outcome
		u := f.run(corrected, f.live, f.accept, bad)
		if u.Outcome != outcome || u.Measures.ReleaseTimeSeconds.Known != (outcome == OutcomeVerifiedLive) {
			t.Errorf("corrected late failure: want %s, got %+v", outcome, u)
		}
	}
	a, b := int64(100), int64(500)
	cost := Event{Kind: KindCost, Epoch: 1, SourceID: "compute", SourceVersion: &v1, InputTokens: &a, OccurredAt: f.at(10)}
	update := cost
	update.SourceVersion, update.InputTokens, update.OccurredAt = &v2, &b, f.at(70)
	if got := f.run(update, cost).Measures.InputTokens.Total; got == nil || *got != b {
		t.Errorf("late cost correction not applied: %v", got)
	}
}

func TestReplayLateReplacementCost(t *testing.T) {
	f := replayInputs(t)
	a, b, v1, v2 := int64(100), int64(500), int64(1), int64(2)
	cost := Event{Kind: KindCost, Epoch: 1, SourceID: "compute", SourceVersion: &v1, InputTokens: &a, OccurredAt: f.at(10)}
	update := cost
	update.Epoch, update.SourceVersion, update.InputTokens, update.OccurredAt = 2, &v2, &b, f.at(70)
	open := f.replace
	open.EventID, open.OccurredAt, open.ObservedAt = "replacement", f.at(65), f.at(66)
	for _, trusted := range []bool{false, true} {
		opener := open
		if trusted {
			opener.Actor, opener.TrustedEvidenceAdapter = "adapter", true
		}
		got := f.run(update, f.accept, opener, f.gate, cost, f.live, opener)
		m := got.Measures
		if m.InputTokens.Total == nil || *m.InputTokens.Total != b || m.InputTokens.EligibleCount != 1 || m.InputTokens.MissingCount != 0 ||
			got.LatestEpoch != 1 || got.Outcome != OutcomeVerifiedLive || !m.ReleaseTimeSeconds.Known || *m.ReleaseTimeSeconds.Seconds != 1740 ||
			m.RequiredGates.Satisfied != 1 || m.SourceToObservationLagEvents.Denominator != 4 || got.DataQuality.UnauthorizedIgnored != 0 {
			t.Fatalf("cost correction moved release evidence or lost the update: %+v", got)
		}
	}
	unauthorized, later := open, open
	unauthorized.Actor = "worker"
	later.OccurredAt = f.at(75)
	withdraw := Event{Kind: KindSuperseded, Epoch: 2, Actor: "lead", Replaces: open.EventID, OccurredAt: f.at(80)}
	for _, events := range [][]Event{{cost, update}, {cost, update, unauthorized}, {cost, update, later}, {cost, update, open, withdraw}} {
		if m := f.run(events...).Measures.InputTokens; m.Total != nil || m.MissingCount != 1 {
			t.Errorf("unconfirmed correction earned credit: %+v", m)
		}
	}
	update.SourceID = "new-source"
	if m := f.run(cost, update, open).Measures.InputTokens; m.Total == nil || *m.Total != a || m.EligibleCount != 1 {
		t.Errorf("new late source added cost: %+v", m)
	}
}

func TestReplayExplicitCutoff(t *testing.T) {
	f := replayInputs(t)
	newer, gate, live := f.replace, f.gate, f.live
	newer.OccurredAt, newer.ObservedAt = f.at(65), f.at(65)
	gate.Epoch, gate.Revision, gate.OccurredAt = 2, f.b, f.at(70)
	live.Epoch, live.Revision, live.OccurredAt = 2, f.b, f.at(80)
	u := f.run(f.accept, f.gate, f.live, newer, gate, live)
	if u.Outcome != OutcomeVerifiedLive || u.Measures.RequiredGates.Satisfied != 1 || u.DataQuality.AfterWindowIgnored != 3 {
		t.Errorf("future epoch erased current proof: %+v", u)
	}
	live.Outcome = OutcomeRollback
	if got := f.run(f.accept, f.live, live); got.Outcome != OutcomeUnknown || got.Measures.ReleaseTimeSeconds.Known {
		t.Errorf("unplaced rollback lost: %+v", got)
	}

	n := int64(100)
	cost := Event{Kind: KindCost, Epoch: 1, SourceID: "compute", InputTokens: &n, OccurredAt: f.at(10)}
	unplaced := cost
	unplaced.Epoch, unplaced.SourceID, unplaced.OccurredAt = 2, "other", f.at(40)
	open := replayWindow(t, TimeWindow{Start: f.at(0)})
	u = open.run(f.accept, cost, f.live, unplaced)
	if got := u.Measures.InputTokens; got.EligibleCount != 2 || got.MissingCount != 1 || u.DataQuality.AfterWindowIgnored != 0 {
		t.Errorf("derived end dropped missing cost: %+v", u)
	}

	endOnly := replayWindow(t, TimeWindow{End: f.at(60)})
	cost.OccurredAt = f.at(70)
	if got := endOnly.run(cost); got.Measures.InputTokens.Total != nil || got.DataQuality.AfterWindowIgnored != 1 {
		t.Errorf("late cost counted without a start: %+v", got)
	}
	accept, gate, live := f.accept, f.gate, f.live
	accept.OccurredAt, gate.OccurredAt, live.OccurredAt = nil, f.at(70), f.at(80)
	u = endOnly.run(accept, gate, live)
	if u.Outcome == OutcomeVerifiedLive || u.Measures.RequiredGates.Satisfied != 0 || u.DataQuality.AfterWindowIgnored != 2 {
		t.Errorf("late success credited without a start: %+v", u)
	}
	live.ObservedAt = f.at(90)
	u = f.run(f.accept, f.live, live)
	lag := u.Measures.SourceToObservationLagEvents
	if lag.Count != 2 || lag.Denominator != 2 || u.DataQuality.DelayedEvents != 0 || u.DataQuality.AfterWindowIgnored != 1 {
		t.Errorf("late update altered lag: %+v", u)
	}

	v1, v2 := int64(1), int64(2)
	other := f.live
	other.SourceID, other.SourceVersion, other.OccurredAt = "other", &v1, f.at(20)
	live.SourceID, live.SourceVersion = other.SourceID, &v2
	for _, prior := range []ReleaseOutcome{OutcomeUnknown, OutcomeFailed} {
		other.Outcome = prior
		u = f.run(f.accept, other, f.live, live)
		if u.Outcome != OutcomeVerifiedLive || !u.Measures.ReleaseTimeSeconds.Known || *u.Measures.ReleaseTimeSeconds.Seconds != 1740 {
			t.Errorf("late correction of %s displaced independent timely proof: %+v", prior, u)
		}
	}
}

func TestReplayLateUnplacedCorrection(t *testing.T) {
	f := replayInputs(t)
	v1, v2 := int64(1), int64(2)
	failure := f.live
	failure.Epoch, failure.Revision, failure.SourceID = 2, f.b, "install"
	failure.Outcome, failure.SourceVersion, failure.OccurredAt = OutcomeFailed, &v1, f.at(70)
	correction := failure
	correction.Outcome, correction.SourceVersion, correction.OccurredAt = OutcomeVerifiedLive, &v2, f.at(75)
	for _, history := range [][]Event{{failure, correction}, {correction, failure}, {failure, failure, correction}} {
		got := f.run(append([]Event{f.accept, f.live}, history...)...)
		d := got.Measures.ReleaseTimeSeconds
		if got.Outcome != OutcomeVerifiedLive || !d.Known || *d.Seconds != 1740 {
			t.Fatalf("corrected late report displaced timely proof: %+v", got)
		}
	}
	if got := f.run(f.accept, failure, correction); got.Outcome == OutcomeVerifiedLive || got.Measures.ReleaseTimeSeconds.Known {
		t.Fatalf("late correction supplied a success: %+v", got)
	}
	for name, change := range map[string]func(*Event){
		"different source":   func(e *Event) { e.SourceID = "elsewhere" },
		"different epoch":    func(e *Event) { e.Epoch++ },
		"different revision": func(e *Event) { e.Revision = f.live.Revision },
		"conflict":           func(e *Event) { e.SourceVersion = &v1 },
		"missing version":    func(e *Event) { e.SourceVersion = nil },
		"still unsafe":       func(e *Event) { e.Outcome = OutcomeRollback },
		"unknown":            func(e *Event) { e.Outcome = OutcomeUnknown },
		"censored":           func(e *Event) { e.Outcome = OutcomeCensored },
		"unrecognized":       func(e *Event) { e.Outcome = "unrecognized" },
		"untrusted":          func(e *Event) { e.TrustedEvidenceAdapter = false },
	} {
		c := correction
		change(&c)
		got := f.run(f.accept, f.live, failure, c)
		if got.Outcome != OutcomeUnknown || got.Measures.ReleaseTimeSeconds.Known {
			t.Errorf("%s cleared an unresolved safety report: %+v", name, got)
		}
	}
}

func TestReplayDistinctOutcomeSources(t *testing.T) {
	f := replayInputs(t)
	v1, v2 := int64(1), int64(2)
	failure, correction := f.live, f.live
	failure.SourceNamespace, failure.SourceID = "team|a", "install"
	failure.Outcome, failure.SourceVersion, failure.OccurredAt = OutcomeFailed, &v1, f.at(70)
	correction.SourceNamespace, correction.SourceID = "team", "a|install"
	correction.SourceVersion, correction.OccurredAt = &v2, f.at(75)
	got := f.run(f.accept, f.live, failure, correction)
	if got.Outcome != OutcomeFailed || got.Measures.ReleaseTimeSeconds.Known {
		t.Fatalf("another namespace retracted the late failure: %+v", got)
	}
}

func TestReplayEvidenceGaps(t *testing.T) {
	f := replayInputs(t)
	at, run, b, accept, live := f.at, f.run, f.b, f.accept, f.live
	ready, work, replace, gate, claim := f.ready, f.work, f.replace, f.gate, f.claim
	t.Run("unknown replacement must not time a wait", func(t *testing.T) {
		u := run(accept, ready, replace, work)
		if u.Measures.ActionableWaitSeconds.Known || u.Measures.ExecutionUnionSeconds.Known {
			t.Fatalf("work on an unbounded old epoch was counted: %+v", u.Measures)
		}
		next := replace
		next.Epoch, next.OccurredAt, next.ObservedAt = 3, at(15), at(15)
		if got := run(accept, replace, work, next).DataQuality.StaleEpochEventsIgnored; got != 1 {
			t.Fatalf("later known replacement proves one stale event, got %d", got)
		}
	})
	t.Run("pin conflict loses coverage", func(t *testing.T) {
		conflict, second := accept, work
		conflict.Revision, second.Epoch = b, 2
		timed := replace
		timed.OccurredAt = at(10)
		first := work
		first.OccurredAt, first.EndedAt = at(5), at(6)
		m := run(accept, conflict, first, ready, claim, timed, second).Measures
		if m.ExecutionUnionSeconds.Known || m.DuplicateExclusiveStarts.Known || m.ActionableWaitSeconds.Known {
			t.Fatalf("conflicting pin left partial measures: %+v", m)
		}
	})
	t.Run("unopened safety evidence", func(t *testing.T) {
		bad, rollback := gate, live
		bad.Epoch, bad.Revision, bad.GateStatus = 2, b, GateFailed
		rollback.Epoch, rollback.Revision, rollback.Outcome, rollback.OccurredAt = 2, b, OutcomeRollback, at(35)
		before := run(accept, gate, live)
		after := run(accept, gate, live, bad, rollback)
		if !before.Measures.ReleaseTimeSeconds.Known || before.Measures.RequiredGates.Satisfied != 1 ||
			after.Outcome != OutcomeUnknown || after.Measures.ReleaseTimeSeconds.Known || after.Measures.RequiredGates.Unverified != 1 {
			t.Fatalf("unopened outcome/gate: %s to %s, %+v", before.Outcome, after.Outcome, after.Measures.RequiredGates)
		}
	})
	t.Run("untimed acceptance", func(t *testing.T) {
		old, newer, end := accept, accept, live
		old.OccurredAt = at(15)
		newer.Epoch, newer.Revision, newer.OccurredAt, newer.ObservedAt = 2, b, nil, at(10)
		end.Epoch, end.Revision = 2, b
		if run(old, replace, newer, end).Measures.ReleaseTimeSeconds.Known {
			t.Fatal("late acceptance shortened release despite missing boundary")
		}
	})
	t.Run("off roster owner does not lose role time", func(t *testing.T) {
		outside := work
		outside.Epoch, outside.Actor = 2, "lead"
		if got := run(work, outside).Measures.ExecutionUnionSeconds; !got.Known || got.Seconds == nil || *got.Seconds != 300 {
			t.Fatalf("worker's five minutes lost: %+v", got)
		}
	})
	t.Run("unopened claim counters", func(t *testing.T) {
		lost := claim
		lost.Epoch = 2
		raw, err := json.Marshal(run(claim, lost).Measures)
		if err != nil {
			t.Fatal(err)
		}
		var counters map[string]any
		if err := json.Unmarshal(raw, &counters); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"claims_reserved", "claims_released", "claims_abandoned", "claims_transferred", "advisory_claim_overlaps"} {
			if _, ok := counters[key]; !ok {
				t.Fatalf("missing measure %s", key)
			}
			if _, known := r6Opt(t, counters, key); known {
				t.Errorf("%s reported a partial count", key)
			}
		}
	})
	t.Run("late withdrawal was applied", func(t *testing.T) {
		timed, reserved := replace, claim
		timed.OccurredAt, reserved.EventID = at(10), "reservation"
		withdraw := Event{Kind: KindSuperseded, Actor: "lead", Epoch: 1, Replaces: reserved.EventID, OccurredAt: at(20)}
		if q := run(reserved, timed, withdraw).DataQuality; q.StaleEpochEventsIgnored != 0 || q.SupersededEvents != 1 {
			t.Fatalf("used withdrawal counted as ignored: %+v", q)
		}
	})
}
