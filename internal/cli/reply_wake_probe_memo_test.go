package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// insertProbeMemoFacts queues three awaited facts for lane, three groups, and
// one for owner.
func insertProbeMemoFacts(t *testing.T, store *db.Store) {
	t.Helper()
	for id := int64(1); id <= 3; id++ {
		insertAwaitedFactWakeForTest(t, store, db.AwaitedFactWakePayload{
			ID: id, WaiterRole: "lane", SubjectKind: db.AwaitedFactSubjectReviewVerdict,
			SubjectKey: "acme/widget#46@head", State: db.AwaitedFactStateSatisfied,
		})
	}
	insertAwaitedFactWakeForTest(t, store, db.AwaitedFactWakePayload{
		ID: 4, WaiterRole: "owner", SubjectKind: db.AwaitedFactSubjectReviewVerdict,
		SubjectKey: "acme/widget#47@head", State: db.AwaitedFactStateSatisfied,
	})
}

func pendingRowsFor(t *testing.T, store *db.Store, role string) int {
	t.Helper()
	pending, err := store.ListWakeOutbox(context.Background(), db.WakeOutboxStatePending)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, row := range pending {
		if row.TargetRole == role {
			count++
		}
	}
	return count
}

// TestReplyWakeDrainProbesAnUndeliverableRecipientOncePerPass pins the
// 2026-12-04 stall (#2812, jarvis 607168): a seat that collects mail itself
// owns one group per awaited fact, and probing it per group made one pass take
// minutes, so every live seat's wake waited behind it. One pass, drain plus
// health, probes such a recipient once, and the live recipient's wake still
// goes out.
func TestReplyWakeDrainProbesAnUndeliverableRecipientOncePerPass(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"lane", "w1:p1"}})
	insertProbeMemoFacts(t, store)
	probes := map[string]int{}
	base := replyWakeTestDeliveryResolver(sink)
	resolve := func(ctx context.Context) (replyWakeDelivery, error) {
		delivery, err := base(ctx)
		delivery.ready = func(_ context.Context, role string) (messageRecipientStatus, error) {
			probes[role]++
			if role == "lane" {
				return messageRecipientStatus{state: org.StateIdle, reason: cockpit.NotificationAwaitingNextTurn}, nil
			}
			return messageRecipientStatus{state: org.StateIdle}, nil
		}
		return delivery, err
	}
	_, err := drainReplyWakeOutboxWithHealth(context.Background(), store, time.Now().Add(time.Hour), time.Second, resolve)
	if err == nil || !strings.Contains(err.Error(), "outstanding obligations: pending=3 ") {
		t.Fatalf("health = %v, want the three deferred lane rows outstanding", err)
	}
	if probes["lane"] != 1 {
		t.Fatalf("undeliverable recipient probed %d times in one pass, want 1", probes["lane"])
	}
	if wake.promptCalls != 1 {
		t.Fatalf("live recipient prompts = %d, want 1", wake.promptCalls)
	}
	if lane := pendingRowsFor(t, store, "lane"); lane != 3 {
		t.Fatalf("undeliverable recipient rows pending = %d, want 3 (deferred, not dropped)", lane)
	}
}

// TestReplyWakeDrainReprobesATransientlyOfflineRecipient: an offline or
// unresolved binding can clear between groups of one pass, so it is not
// remembered; the seat's later groups are delivered in the same pass.
func TestReplyWakeDrainReprobesATransientlyOfflineRecipient(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"lane", "w1:p1"}})
	insertProbeMemoFacts(t, store)
	laneProbes := 0
	base := replyWakeTestDeliveryResolver(sink)
	resolve := func(ctx context.Context) (replyWakeDelivery, error) {
		delivery, err := base(ctx)
		delivery.ready = func(_ context.Context, role string) (messageRecipientStatus, error) {
			if role == "lane" {
				laneProbes++
				if laneProbes == 1 {
					return messageRecipientStatus{reason: "recipient is offline or its binding is unresolved"}, nil
				}
			}
			return messageRecipientStatus{state: org.StateIdle}, nil
		}
		return delivery, err
	}
	if _, err := drainReplyWakeOutboxWithHealth(context.Background(), store, time.Now().Add(time.Hour), time.Second, resolve); err != nil &&
		!strings.Contains(err.Error(), "outstanding obligations: pending=1 ") {
		t.Fatalf("health = %v", err)
	}
	if lane := pendingRowsFor(t, store, "lane"); lane != 1 {
		t.Fatalf("lane rows pending = %d, want 1: only the group probed while offline waits", lane)
	}
	if wake.promptCalls != 3 {
		t.Fatalf("prompts = %d, want 3 (owner plus lane's two later groups)", wake.promptCalls)
	}
}
