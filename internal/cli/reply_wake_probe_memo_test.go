package cli

import (
	"context"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// TestReplyWakeDrainProbesAnUndeliverableRecipientOncePerPass pins the
// 2026-12-04 stall (jarvis 607168): a seat that cannot take a wake owns one
// group per awaited fact, and probing it per group made one pass take minutes,
// so every live seat's wake waited behind it. One pass, drain plus health,
// probes such a recipient once, and the live recipient's wake still goes out.
func TestReplyWakeDrainProbesAnUndeliverableRecipientOncePerPass(t *testing.T) {
	store, sink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"lane", "w1:p1"}})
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
	probes := map[string]int{}
	base := replyWakeTestDeliveryResolver(sink)
	resolve := func(ctx context.Context) (replyWakeDelivery, error) {
		delivery, err := base(ctx)
		delivery.ready = func(_ context.Context, role string) (messageRecipientStatus, error) {
			probes[role]++
			if role == "lane" {
				return messageRecipientStatus{reason: "recipient is offline or its binding is unresolved"}, nil
			}
			return messageRecipientStatus{state: org.StateIdle}, nil
		}
		return delivery, err
	}
	if _, err := drainReplyWakeOutboxWithHealth(context.Background(), store, time.Now().Add(time.Hour), time.Second, resolve); err != nil {
		t.Logf("health: %v", err)
	}
	if probes["lane"] != 1 {
		t.Fatalf("undeliverable recipient probed %d times in one pass, want 1", probes["lane"])
	}
	if wake.promptCalls != 1 {
		t.Fatalf("live recipient prompts = %d, want 1", wake.promptCalls)
	}
	pending, err := store.ListWakeOutbox(context.Background(), db.WakeOutboxStatePending)
	if err != nil {
		t.Fatal(err)
	}
	lane := 0
	for _, row := range pending {
		if row.TargetRole == "lane" {
			lane++
		}
	}
	if lane != 3 {
		t.Fatalf("undeliverable recipient rows pending = %d, want 3 (deferred, not dropped)", lane)
	}
}
