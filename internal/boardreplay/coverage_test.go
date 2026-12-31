package boardreplay

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestReplayEvidenceGaps(t *testing.T) {
	at := func(m int) *time.Time {
		tm := time.Date(2026, 12, 30, 10, m, 0, 0, time.UTC)
		return &tm
	}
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
			RequiredGates: []string{"ci"}, Window: TimeWindow{Start: at(0), End: at(60)}, Events: events}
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
