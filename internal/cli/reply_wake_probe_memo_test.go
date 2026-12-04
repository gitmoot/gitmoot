package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// insertProbeMemoFacts queues laneFacts awaited facts for lane, one group
// each, and one for owner.
func insertProbeMemoFacts(t *testing.T, store *db.Store, laneFacts int64) {
	t.Helper()
	for id := int64(1); id <= laneFacts; id++ {
		insertAwaitedFactWakeForTest(t, store, db.AwaitedFactWakePayload{
			ID: id, WaiterRole: "lane", SubjectKind: db.AwaitedFactSubjectReviewVerdict,
			SubjectKey: "acme/widget#46@head", State: db.AwaitedFactStateSatisfied,
		})
	}
	insertAwaitedFactWakeForTest(t, store, db.AwaitedFactWakePayload{
		ID: 100, WaiterRole: "owner", SubjectKind: db.AwaitedFactSubjectReviewVerdict,
		SubjectKey: "acme/widget#47@head", State: db.AwaitedFactStateSatisfied,
	})
}

func pendingRowsFor(t *testing.T, store *db.Store, role string) []db.WakeOutboxEntry {
	t.Helper()
	pending, err := store.ListWakeOutbox(context.Background(), db.WakeOutboxStatePending)
	if err != nil {
		t.Fatal(err)
	}
	var rows []db.WakeOutboxEntry
	for _, row := range pending {
		if row.TargetRole == role {
			rows = append(rows, row)
		}
	}
	return rows
}

// probeMemoResolver wraps the harness resolver with a readiness probe that
// counts calls per role and answers from status(role, call number).
func probeMemoResolver(sink synchronousEventRuleTestSink, probes map[string]int, status func(role string, call int) messageRecipientStatus) replyWakeDeliveryResolver {
	base := replyWakeTestDeliveryResolver(sink)
	return func(ctx context.Context) (replyWakeDelivery, error) {
		delivery, err := base(ctx)
		delivery.ready = func(_ context.Context, role string) (messageRecipientStatus, error) {
			probes[role]++
			return status(role, probes[role]), nil
		}
		return delivery, err
	}
}

var awaitingNextTurn = messageRecipientStatus{state: org.StateIdle, reason: cockpit.NotificationAwaitingNextTurn, skipRestOfPass: true}

// TestReplyWakeDrainProbesASkippedRecipientTwicePerPass pins the 2026-12-04
// stall (#2812, jarvis 607168): a seat that collects mail itself owns one
// group per awaited fact, and probing it per group made one pass take
// minutes, so every live seat's wake waited behind it. However many groups it
// owns, one pass (drain plus health) probes it twice: once at its first group
// and once to confirm the reason it records for the rest. Every row keeps
// waiting with that reason, and the live recipient's wake still goes out.
func TestReplyWakeDrainProbesASkippedRecipientTwicePerPass(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"lane", "w1:p1"}})
	insertProbeMemoFacts(t, store, 6)
	probes := map[string]int{}
	resolve := probeMemoResolver(sink, probes, func(role string, _ int) messageRecipientStatus {
		if role == "lane" {
			return awaitingNextTurn
		}
		return messageRecipientStatus{state: org.StateIdle}
	})
	_, err := drainReplyWakeOutboxWithHealth(context.Background(), store, time.Now().Add(time.Hour), time.Second, resolve, nil)
	if err == nil || !strings.Contains(err.Error(), "outstanding obligations: pending=6 ") {
		t.Fatalf("health = %v, want the six deferred lane rows outstanding", err)
	}
	if probes["lane"] != 2 {
		t.Fatalf("skipped recipient probed %d times in one pass, want 2", probes["lane"])
	}
	if wake.promptCalls != 1 {
		t.Fatalf("live recipient prompts = %d, want 1", wake.promptCalls)
	}
	rows := pendingRowsFor(t, store, "lane")
	if len(rows) != 6 {
		t.Fatalf("lane rows pending = %d, want 6 (deferred, not dropped)", len(rows))
	}
	for _, row := range rows {
		if !strings.Contains(row.LastError, cockpit.NotificationAwaitingNextTurn) {
			t.Fatalf("row %d reason = %q, want the confirmed deferral reason", row.ID, row.LastError)
		}
	}
}

// TestReplyWakeDrainDoesNotRecordAReasonThatWentStaleMidPass: the seat's
// runtime changes after its first group was probed. Its later groups record
// no deferral reason (so no notice can cite it) and are delivered next pass.
func TestReplyWakeDrainDoesNotRecordAReasonThatWentStaleMidPass(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"lane", "w1:p1"}})
	insertProbeMemoFacts(t, store, 3)
	probes := map[string]int{}
	resolve := probeMemoResolver(sink, probes, func(role string, call int) messageRecipientStatus {
		if role == "lane" && call == 1 {
			return awaitingNextTurn
		}
		return messageRecipientStatus{state: org.StateIdle}
	})
	now := time.Now().Add(time.Hour)
	if _, err := drainReplyWakeOutboxWithHealth(context.Background(), store, now, time.Second, resolve, nil); err != nil &&
		!strings.Contains(err.Error(), "outstanding obligations:") {
		t.Fatalf("health = %v", err)
	}
	withReason := 0
	for _, row := range pendingRowsFor(t, store, "lane") {
		if row.LastError != "" {
			withReason++
		}
	}
	if withReason != 1 {
		t.Fatalf("lane rows with a recorded reason = %d, want only the first group's", withReason)
	}
	if _, err := drainReplyWakeOutboxWithHealth(context.Background(), store, now.Add(time.Second), time.Second, resolve, nil); err != nil &&
		!strings.Contains(err.Error(), "outstanding obligations:") {
		t.Fatalf("second pass health = %v", err)
	}
	if rows := pendingRowsFor(t, store, "lane"); len(rows) != 0 || wake.promptCalls != 4 {
		t.Fatalf("after the next pass: lane pending=%d prompts=%d, want 0 and 4", len(rows), wake.promptCalls)
	}
}

// orgFixtureFunc is an org provider whose snapshot is computed per call.
type orgFixtureFunc func() org.Snapshot

func (f orgFixtureFunc) Snapshot(context.Context) (org.Snapshot, error) { return f(), nil }

func (orgFixtureFunc) Recycle(context.Context, org.RecycleRequest) error { return nil }

// TestReplyWakeDrainConfirmedReadyRowsEarnNoNoticeFromAnOldReason: a skipped
// batch whose recipient the closing probe finds deliverable must not send its
// sender a deferral notice citing the reason an earlier pass recorded.
func TestReplyWakeDrainConfirmedReadyRowsEarnNoNoticeFromAnOldReason(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	ctx := context.Background()
	// Eleven messages: the first batch of ten is probed, the eleventh batch
	// reuses that result and waits for the closing probe.
	var last db.Message
	var lastCreated time.Time
	for range 11 {
		last, lastCreated = f.send("owner", "worker")
	}
	rows, err := f.store.ListWakeOutbox(ctx, db.WakeOutboxStatePending)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.SourceID == fmt.Sprint(last.ID) {
			if err := f.store.DeferMessageNotifications(ctx, []int64{row.ID}, "notification deferred: an old reason"); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.bindWorker()
	f.snapshot.Sessions["worker"] = org.SessionActivity{PaneID: "w1:p2", Agent: "claude"}
	calls := 0
	withOrgProvider(t, orgFixtureFunc(func() org.Snapshot {
		calls++
		if calls > 1 {
			f.snapshot.Sessions["worker"] = org.SessionActivity{PaneID: "w1:p2", Agent: "omp"}
		}
		return f.snapshot
	}))
	f.tick(lastCreated.Add(messageDeferralNoticeAfter + time.Minute))
	for _, notice := range f.notices() {
		if strings.Contains(notice.Body, fmt.Sprintf("Your message %d ", last.ID)) {
			t.Fatalf("confirmed-ready message earned a notice: %s", notice.Body)
		}
	}
}

// TestReplyWakeDrainReprobesATransientlyOfflineRecipient: an offline or
// unresolved binding can clear between groups of one pass, so it is not
// reused; the seat's later groups are delivered in the same pass.
func TestReplyWakeDrainReprobesATransientlyOfflineRecipient(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"lane", "w1:p1"}})
	insertProbeMemoFacts(t, store, 3)
	probes := map[string]int{}
	resolve := probeMemoResolver(sink, probes, func(role string, call int) messageRecipientStatus {
		if role == "lane" && call == 1 {
			return messageRecipientStatus{reason: "recipient is offline or its binding is unresolved"}
		}
		return messageRecipientStatus{state: org.StateIdle}
	})
	if _, err := drainReplyWakeOutboxWithHealth(context.Background(), store, time.Now().Add(time.Hour), time.Second, resolve, nil); err != nil &&
		!strings.Contains(err.Error(), "outstanding obligations: pending=1 ") {
		t.Fatalf("health = %v", err)
	}
	if rows := pendingRowsFor(t, store, "lane"); len(rows) != 1 {
		t.Fatalf("lane rows pending = %d, want 1: only the group probed while offline waits", len(rows))
	}
	if wake.promptCalls != 3 {
		t.Fatalf("prompts = %d, want 3 (owner plus lane's two later groups)", wake.promptCalls)
	}
}
