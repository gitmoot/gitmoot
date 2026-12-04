package cli

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

const undeliverableWakeBound = 7 * 24 * time.Hour

// expiryNotices returns every #2817 expiry notice in the store.
func (f deferralNoticeFixture) expiryNotices() []db.Message {
	f.t.Helper()
	raw, err := sql.Open("sqlite", f.store.DatabasePath())
	if err != nil {
		f.t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.Query(`SELECT recipient, body FROM messages WHERE sender = ? AND body LIKE 'Gitmoot stopped waking%' ORDER BY id`, db.MessageSystemSender)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []db.Message
	for rows.Next() {
		var message db.Message
		if err := rows.Scan(&message.Recipient, &message.Body); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, message)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// pendingObligation reports whether the drain's own projection still counts
// the message's wake row as a pending obligation, which is what feeds the
// drain's health line.
func (f deferralNoticeFixture) pendingObligation(message db.Message, now time.Time) bool {
	f.t.Helper()
	projection, err := f.store.ListWakeOutboxObligations(context.Background(), now)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, row := range projection.Pending {
		if row.MessageID == message.ID {
			return true
		}
	}
	return false
}

// #2817: a wake held because its recipient is not registered, or has no seat,
// stops after seven days (replyWakeUndeliverableExpiry, spelled out here so
// the test also pins the bound). The row leaves pending with the
// reason, the sender is told exactly once, and the message stays in the
// recipient's inbox for a role that is seated again later.
func TestUndeliverableWakeExpiresAfterTheBoundAndTellsTheSenderOnce(t *testing.T) {
	for _, test := range []struct {
		name, workerPane, recipient, reason string
	}{
		{name: "recipient not registered", workerPane: "agent:worker", recipient: "retired", reason: deferralNoticeUnregisteredReason},
		{name: "recipient has no current seat", workerPane: "", recipient: "worker", reason: deferralNoticeNoSeatReason},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeferralNoticeFixture(t, test.workerPane)
			if test.recipient == "retired" {
				if err := f.store.AddEventRule(context.Background(), db.EventRule{ID: "reply-retired", OnKind: "reply", WakeRole: "retired", Enabled: true}); err != nil {
					t.Fatal(err)
				}
			}
			message, createdAt := f.send("owner", test.recipient)

			// Inside the bound the row is only deferred, as before.
			young := createdAt.Add(undeliverableWakeBound - time.Hour)
			f.tick(young)
			if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending || row.lastError != test.reason {
				t.Fatalf("wake row inside the bound = %+v, want pending with %q", row, test.reason)
			}
			if notices := f.expiryNotices(); len(notices) != 0 {
				t.Fatalf("expiry notices inside the bound = %+v, want none", notices)
			}

			old := createdAt.Add(undeliverableWakeBound + time.Hour)
			f.tick(old)
			row := f.wakeRow(message)
			if row.state != db.WakeOutboxStateSuperseded || !strings.Contains(row.lastError, "wake expired: not delivered for 7 days; "+test.reason) {
				t.Fatalf("wake row past the bound = %+v, want superseded naming the bound and %q", row, test.reason)
			}
			if f.pendingObligation(message, old) {
				t.Fatalf("expired wake for message %d is still a pending obligation", message.ID)
			}
			notices := f.expiryNotices()
			if len(notices) != 1 || notices[0].Recipient != "owner" ||
				!strings.Contains(notices[0].Body, fmt.Sprintf("- message %d to %s", message.ID, test.recipient)) {
				t.Fatalf("expiry notices = %+v, want one to owner naming message %d", notices, message.ID)
			}

			f.tick(old.Add(time.Hour))
			if notices := f.expiryNotices(); len(notices) != 1 {
				t.Fatalf("expiry notices after a later pass = %+v, want still one", notices)
			}
			inbox, err := f.store.ListMessages(context.Background(), test.recipient, 0, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(inbox) != 1 || inbox[0].ID != message.ID || inbox[0].Status != "stopped" {
				t.Fatalf("%s inbox = %+v, want message %d still listed with status stopped", test.recipient, inbox, message.ID)
			}
		})
	}
}

// A recipient that is registered and seated but momentarily unreachable is
// not a configuration state: its wake never expires, however old.
func TestTransientlyUndeliverableWakeNeverExpires(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	message, createdAt := f.send("owner", "worker")
	old := createdAt.Add(3 * undeliverableWakeBound)
	f.tick(old)
	f.tick(old.Add(time.Hour))
	if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending || row.lastError != deferralNoticeOfflineReason {
		t.Fatalf("wake row = %+v, want pending with %q", row, deferralNoticeOfflineReason)
	}
	if notices := f.expiryNotices(); len(notices) != 0 {
		t.Fatalf("expiry notices = %+v, want none", notices)
	}
}

// One pass tells a sender once, however many delivery batches its expired
// messages fill: expiry is collected across the pass and written in one
// transaction, not once per batch of replyWakeMaxCoalescedItems.
func TestUndeliverableWakeExpiryTellsASenderOncePerPassAcrossBatches(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	if err := f.store.AddEventRule(context.Background(), db.EventRule{ID: "reply-retired", OnKind: "reply", WakeRole: "retired", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	count := 2*replyWakeMaxCoalescedItems + 3
	messages := make([]db.Message, 0, count)
	var newest time.Time
	for range count {
		message, createdAt := f.send("owner", "retired")
		messages = append(messages, message)
		newest = createdAt
	}
	f.tick(newest.Add(undeliverableWakeBound + time.Hour))
	notices := f.expiryNotices()
	if len(notices) != 1 || notices[0].Recipient != "owner" {
		t.Fatalf("expiry notices = %d %+v, want one to owner", len(notices), notices)
	}
	for _, message := range messages {
		if row := f.wakeRow(message); row.state != db.WakeOutboxStateSuperseded {
			t.Fatalf("wake row of message %d = %+v, want superseded", message.ID, row)
		}
		if !strings.Contains(notices[0].Body, fmt.Sprintf("- message %d to retired", message.ID)) {
			t.Fatalf("notice does not name message %d:\n%s", message.ID, notices[0].Body)
		}
	}
}

// A removed role usually loses its wake route too: org seat rm deletes its
// observer rule. Its wakes must still expire. With no route they could never
// be delivered, and they would otherwise stay pending for good, counted as
// route_removed.
func TestUndeliverableWakeExpiresAfterItsRouteIsRemoved(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	ctx := context.Background()
	if err := f.store.AddEventRule(ctx, db.EventRule{ID: "blocked-retired", OnKind: "blocked", WakeRole: "retired", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	insertOptionalBlockedWake(t, f.store, "retired")
	if err := f.store.DeleteEventRule(ctx, "blocked-retired"); err != nil {
		t.Fatal(err)
	}
	f.tick(time.Now().UTC().Add(undeliverableWakeBound + time.Hour))
	rows, err := f.store.ListWakeOutbox(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].TargetRole != "retired" || rows[0].State != db.WakeOutboxStateSuperseded ||
		!strings.Contains(rows[0].LastError, "wake expired: not delivered for 7 days; "+deferralNoticeUnregisteredReason) {
		t.Fatalf("wake rows with the route removed = %+v, want the retired row superseded with the expiry reason", rows)
	}
}

// A later fresh probe in the same pass outranks an earlier one: when the
// recipient is seated again before the pass's closing recheck, the rows its
// first probe queued for expiry stay pending and deliverable, and no sender
// is told the recipient cannot take them.
func TestUndeliverableWakeExpiryYieldsToANewerProbeInThePass(t *testing.T) {
	ctx := context.Background()
	store, sink, _, home := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p1"}, {"worker", ""}})
	withOrgProvider(t, orgFixtureProvider{snapshot: org.Snapshot{
		States:       map[string]org.RoleLiveState{"worker": {State: org.StateIdle}},
		PaneBindings: map[string]org.PaneBinding{},
		Sessions:     map[string]org.SessionActivity{},
	}})
	worker := defaultJobWorker(store, io.Discard, home)
	installReplyWakeProductionSink(t, worker, sink.sink)
	f := deferralNoticeFixture{t: t, store: store}

	count := replyWakeMaxCoalescedItems + 1
	messages := make([]db.Message, 0, count)
	var newest time.Time
	for range count {
		message, createdAt := f.send("owner", "worker")
		messages = append(messages, message)
		newest = createdAt
	}
	// The first probe finds no seat; every later one runs after the worker
	// was seated in the registry.
	probes := 0
	resolve := func(ctx context.Context) (replyWakeDelivery, error) {
		delivery, err := worker.replyWakeDelivery(ctx)
		if err != nil || delivery.ready == nil {
			return delivery, err
		}
		ready := delivery.ready
		delivery.ready = func(ctx context.Context, role string) (messageRecipientStatus, error) {
			if role == "worker" {
				if probes++; probes == 2 {
					seated := "[org.roles.\"owner\"]\nscope=[\"*\"]\npane=\"w1:p1\"\n[org.roles.\"worker\"]\nscope=[\"*\"]\npane=\"agent:worker\"\nparent=\"owner\"\n"
					if err := os.WriteFile(config.PathsForHome(home).ConfigFile, []byte(seated), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			return ready(ctx, role)
		}
		return delivery, nil
	}
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, newest.Add(undeliverableWakeBound+time.Hour), replyWakeCoalescingWindow, resolve)
	if probes < 2 {
		t.Fatalf("worker probed %d time(s), want the first probe and the closing recheck", probes)
	}
	for _, message := range messages {
		if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending {
			t.Fatalf("wake row of message %d = %+v, want pending once the worker is seated", message.ID, row)
		}
	}
	if notices := f.expiryNotices(); len(notices) != 0 {
		t.Fatalf("expiry notices = %+v, want none", notices)
	}
}

// The flush decides from the registry it reads, not from the probe that
// nominated a row: a role seated after its only probe, before the flush, keeps
// its wake pending, and its sender is not told it has no seat.
func TestUndeliverableWakeExpiryReadsTheRegistryAtFlush(t *testing.T) {
	ctx := context.Background()
	store, sink, _, home := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p1"}, {"worker", ""}})
	withOrgProvider(t, orgFixtureProvider{snapshot: org.Snapshot{
		States:       map[string]org.RoleLiveState{"worker": {State: org.StateIdle}},
		PaneBindings: map[string]org.PaneBinding{},
		Sessions:     map[string]org.SessionActivity{},
	}})
	worker := defaultJobWorker(store, io.Discard, home)
	installReplyWakeProductionSink(t, worker, sink.sink)
	f := deferralNoticeFixture{t: t, store: store}
	message, createdAt := f.send("owner", "worker")

	probes := 0
	resolve := func(ctx context.Context) (replyWakeDelivery, error) {
		delivery, err := worker.replyWakeDelivery(ctx)
		if err != nil || delivery.ready == nil {
			return delivery, err
		}
		ready := delivery.ready
		delivery.ready = func(ctx context.Context, role string) (messageRecipientStatus, error) {
			status, err := ready(ctx, role)
			if role == "worker" {
				probes++
				seated := "[org.roles.\"owner\"]\nscope=[\"*\"]\npane=\"w1:p1\"\n[org.roles.\"worker\"]\nscope=[\"*\"]\npane=\"agent:worker\"\nparent=\"owner\"\n"
				if err := os.WriteFile(config.PathsForHome(home).ConfigFile, []byte(seated), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			return status, err
		}
		return delivery, nil
	}
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, createdAt.Add(undeliverableWakeBound+time.Hour), replyWakeCoalescingWindow, resolve)
	if probes != 1 {
		t.Fatalf("worker probed %d time(s), want exactly one", probes)
	}
	if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending {
		t.Fatalf("wake row = %+v, want pending: the registry at flush seats the worker", row)
	}
	if notices := f.expiryNotices(); len(notices) != 0 {
		t.Fatalf("expiry notices = %+v, want none", notices)
	}
}

// #2849: a config.toml missing at flush reads as a registry with no roles. That
// is not evidence the recipient is unregistered, so the wake stays pending and
// no sender is told; once the file is back, the same wake expires.
func TestUndeliverableWakeExpiryWaitsForARegistryWithRoles(t *testing.T) {
	ctx := context.Background()
	store, sink, _, home := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p1"}, {"worker", ""}})
	withOrgProvider(t, orgFixtureProvider{snapshot: org.Snapshot{
		States:       map[string]org.RoleLiveState{"worker": {State: org.StateIdle}},
		PaneBindings: map[string]org.PaneBinding{},
		Sessions:     map[string]org.SessionActivity{},
	}})
	worker := defaultJobWorker(store, io.Discard, home)
	installReplyWakeProductionSink(t, worker, sink.sink)
	f := deferralNoticeFixture{t: t, store: store}
	message, createdAt := f.send("owner", "worker")
	configFile := config.PathsForHome(home).ConfigFile
	original, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}

	probes := 0
	resolve := func(ctx context.Context) (replyWakeDelivery, error) {
		delivery, err := worker.replyWakeDelivery(ctx)
		if err != nil || delivery.ready == nil {
			return delivery, err
		}
		ready := delivery.ready
		delivery.ready = func(ctx context.Context, role string) (messageRecipientStatus, error) {
			status, err := ready(ctx, role)
			if role == "worker" {
				probes++
				if probes == 1 {
					if err := os.Remove(configFile); err != nil {
						t.Fatal(err)
					}
				}
			}
			return status, err
		}
		return delivery, nil
	}
	late := createdAt.Add(undeliverableWakeBound + time.Hour)
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, late, replyWakeCoalescingWindow, resolve)
	if probes != 1 {
		t.Fatalf("worker probed %d time(s), want exactly one", probes)
	}
	if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending {
		t.Fatalf("wake row = %+v, want pending: config.toml was missing at flush", row)
	}
	if notices := f.expiryNotices(); len(notices) != 0 {
		t.Fatalf("expiry notices = %+v, want none", notices)
	}

	if err := os.WriteFile(configFile, original, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, late, replyWakeCoalescingWindow, resolve)
	if row := f.wakeRow(message); row.state != db.WakeOutboxStateSuperseded {
		t.Fatalf("wake row = %+v, want superseded once the registry is back and still has no seat for worker", row)
	}
	if notices := f.expiryNotices(); len(notices) != 1 {
		t.Fatalf("expiry notices = %+v, want exactly one", notices)
	}
}
