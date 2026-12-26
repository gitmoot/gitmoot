package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/org"
)

// #3340. The wake drain sorts its groups on one read of the event rules and
// the org config, and reads both again for the batch it is about to claim.
func TestReplyWakeDrainPassSharesOneDeliveryUntilItClaims(t *testing.T) {
	ctx := context.Background()
	recipients := []string{"a", "b", "c"}
	setup := func(t *testing.T) (*db.Store, *org.LifecycleState, jobWorker, deferralNoticeFixture, map[string]db.Message, time.Time) {
		store, sink, _, home := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p1"}, {"a", "w1:p2"}, {"b", "w1:p3"}, {"c", "w1:p4"}})
		state := org.StateWorking
		withOrgProvider(t, countingOrgProvider{state: &state, calls: new(int)})
		worker := defaultJobWorker(store, io.Discard, home)
		installReplyWakeProductionSink(t, worker, sink.sink)
		f := deferralNoticeFixture{t: t, store: store}
		messages := map[string]db.Message{}
		var newest time.Time
		for _, recipient := range recipients {
			messages[recipient], newest = f.send("owner", recipient)
		}
		return store, &state, worker, f, messages, newest
	}

	t.Run("nothing due", func(t *testing.T) {
		store, _, worker, _, _, newest := setup(t)
		reads := 0
		resolve := func(ctx context.Context) (replyWakeDelivery, error) {
			reads++
			return worker.replyWakeDelivery(ctx)
		}
		if _, err := drainReplyWakeOutboxWithHealth(ctx, store, newest, replyWakeCoalescingWindow, resolve); err != nil {
			t.Fatal(err)
		}
		if reads != 2 {
			t.Fatalf("deliveries read by a pass over three groups that are not due = %d, want 2 (the groups, the closing health check)", reads)
		}
	})

	// a is still inside its hold when b, already past the same look at the
	// rules, comes up for its claim: what changed in between must count.
	afterFirstProbe := func(t *testing.T, change func(*db.Store, config.Paths)) (deferralNoticeFixture, map[string]db.Message) {
		store, state, worker, f, messages, newest := setup(t)
		paths := config.PathsForHome(worker.ConfigHome)
		changed := false
		resolve := func(ctx context.Context) (replyWakeDelivery, error) {
			delivery, err := worker.replyWakeDelivery(ctx)
			ready := delivery.ready
			delivery.ready = func(ctx context.Context, role string) (messageRecipientStatus, error) {
				status, err := ready(ctx, role)
				if !changed {
					changed = true
					change(store, paths)
					// A new snapshot shows b and c idle, so their mail is due.
					*state = org.StateIdle
					ctx.Value(orgSnapshotMemoKey{}).(*orgSnapshotMemo).full = orgSnapshotReading{}
				}
				return status, err
			}
			return delivery, err
		}
		// The health grading may report the held rows; that is not the subject.
		_, _ = drainReplyWakeOutboxWithHealth(ctx, store, newest, replyWakeCoalescingWindow, resolve)
		return f, messages
	}

	t.Run("control: unchanged rules deliver", func(t *testing.T) {
		f, messages := afterFirstProbe(t, func(*db.Store, config.Paths) {})
		for recipient, want := range map[string]string{"a": db.WakeOutboxStatePending, "b": db.WakeOutboxStateDelivered, "c": db.WakeOutboxStateDelivered} {
			if row := f.wakeRow(messages[recipient]); row.state != want {
				t.Fatalf("wake of %s = %+v, want %s", recipient, row, want)
			}
		}
	})

	t.Run("a seat muted before the claim", func(t *testing.T) {
		f, messages := afterFirstProbe(t, func(store *db.Store, _ config.Paths) {
			if err := store.AddEventRule(ctx, db.EventRule{ID: "mute-b", OnKind: "reply", WakeRole: "b"}); err != nil {
				t.Fatal(err)
			}
		})
		if row := f.wakeRow(messages["b"]); row.state != db.WakeOutboxStatePending {
			t.Fatalf("wake of b = %+v, want pending: it was muted before the claim", row)
		}
		if row := f.wakeRow(messages["c"]); row.state != db.WakeOutboxStateDelivered {
			t.Fatalf("wake of c = %+v, want delivered", row)
		}
	})

	t.Run("a seat removed before the claim", func(t *testing.T) {
		f, messages := afterFirstProbe(t, func(_ *db.Store, paths config.Paths) {
			body, err := os.ReadFile(paths.ConfigFile)
			if err != nil {
				t.Fatal(err)
			}
			without := strings.Replace(string(body), "pane=\"w1:p3\"\n", "", 1)
			if without == string(body) {
				t.Fatal("fixture: b's pane not found in the config")
			}
			if err := os.WriteFile(paths.ConfigFile, []byte(without), 0o600); err != nil {
				t.Fatal(err)
			}
		})
		if row := f.wakeRow(messages["b"]); row.state != db.WakeOutboxStatePending || row.lastError != messageRecipientNoSeatReason {
			t.Fatalf("wake of b = %+v, want pending with %q", row, messageRecipientNoSeatReason)
		}
	})
}

// #3352. A config change during a pass also counts for what the pass reports:
// the reason it records for a waiting row, and its closing health check.
func TestReplyWakeDrainPassReportsOnACurrentOrgConfig(t *testing.T) {
	ctx := context.Background()
	const paneOfB = "pane=\"w1:p3\"\n"
	// run drains mail for a, b and c, whose seats are working, and changes the
	// config after the given number of probes.
	run := func(t *testing.T, before, after func(string) string, probes int) (deferralNoticeFixture, db.Message, error) {
		store, sink, _, home := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p1"}, {"a", "w1:p2"}, {"b", "w1:p3"}, {"c", "w1:p4"}})
		state := org.StateWorking
		withOrgProvider(t, countingOrgProvider{state: &state, calls: new(int)})
		worker := defaultJobWorker(store, io.Discard, home)
		installReplyWakeProductionSink(t, worker, sink.sink)
		f := deferralNoticeFixture{t: t, store: store}
		var toB db.Message
		var newest time.Time
		for _, recipient := range []string{"a", "b", "c"} {
			var message db.Message
			message, newest = f.send("owner", recipient)
			if recipient == "b" {
				toB = message
			}
		}
		configFile := config.PathsForHome(home).ConfigFile
		original, err := os.ReadFile(configFile)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(original), paneOfB) {
			t.Fatal("fixture: b's pane not found in the config")
		}
		write := func(change func(string) string) {
			if err := os.WriteFile(configFile, []byte(change(string(original))), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		write(before)
		seen := 0
		_, err = drainReplyWakeOutboxWithHealth(ctx, store, newest, replyWakeCoalescingWindow, func(ctx context.Context) (replyWakeDelivery, error) {
			delivery, err := worker.replyWakeDelivery(ctx)
			ready := delivery.ready
			delivery.ready = func(ctx context.Context, role string) (messageRecipientStatus, error) {
				status, err := ready(ctx, role)
				if seen++; seen == probes {
					write(after)
				}
				return status, err
			}
			return delivery, err
		})
		return f, toB, err
	}
	seated := func(body string) string { return body }
	unseated := func(body string) string { return strings.Replace(body, paneOfB, "", 1) }

	t.Run("a seat added before its reason is recorded", func(t *testing.T) {
		f, message, err := run(t, unseated, seated, 1)
		if row := f.wakeRow(message); err != nil || row.lastError != "" {
			t.Fatalf("wake of b = %+v, health error %v; want no reason recorded: b had its seat by then", row, err)
		}
	})
	t.Run("a seat that stays away is recorded", func(t *testing.T) {
		f, message, err := run(t, unseated, unseated, 1)
		if row := f.wakeRow(message); err == nil || row.lastError != messageRecipientNoSeatReason {
			t.Fatalf("wake of b = %+v, health error %v; want %q and an unhealthy drain", row, err, messageRecipientNoSeatReason)
		}
	})
	t.Run("a seat removed before the health check", func(t *testing.T) {
		if _, _, err := run(t, seated, unseated, 3); err == nil {
			t.Fatal("health check reported nothing, want b's mail as undeliverable")
		}
	})
}

// The drain evaluates the same rows a second time before a claim, so sorting
// out the rows no rule routes must leave the others where they are.
func TestAuthorizedMessageEventBatchLeavesItsRowsForASecondLook(t *testing.T) {
	now := time.Now().UTC()
	var rows []db.WakeOutboxObligation
	for id, event := range []events.Event{
		{Type: events.EventJobFailed, JobID: "unrouted"},
		{Type: events.EventJobBlocked, JobID: "routed", Cause: "merge_guard"},
	} {
		payload, err := json.Marshal(messageEventSource{Event: event})
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, db.WakeOutboxObligation{
			ID: int64(id + 1), SourceKind: db.WakeOutboxSourceEvent, TargetRole: "a", CoalesceKey: db.WakeOutboxKindEvent,
			CreatedAt: now.Add(-time.Hour).Format(time.RFC3339Nano), MessageSourcePayload: string(payload),
		})
	}
	rules := []db.EventRule{{ID: "guard", OnKind: "guard", WakeRole: "a", Scope: db.EventRuleScopeObserver, Enabled: true}}
	for look := 1; look <= 2; look++ {
		first, err := wakeOutboxEvent(rows, now)
		if err != nil {
			t.Fatal(err)
		}
		kept, _, _, err := authorizedMessageEventBatch(rules, rows, first, now, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(kept) != 1 || kept[0].ID != 2 {
			t.Fatalf("look %d kept %+v, want only row 2", look, kept)
		}
	}
}
