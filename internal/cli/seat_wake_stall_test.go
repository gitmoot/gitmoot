package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/org"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// stallNotices returns every seat wake stall notice in the store.
func (f deferralNoticeFixture) stallNotices() []db.Message {
	f.t.Helper()
	raw, err := sql.Open("sqlite", f.store.DatabasePath())
	if err != nil {
		f.t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.Query(`SELECT recipient, body FROM messages WHERE sender = ? AND body LIKE 'Wakes for %' ORDER BY id`, db.MessageSystemSender)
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

// blockedWake queues a wake that carries no inbox message (the anysandbox
// incident's event and awaited-fact rows) and returns its id and creation time.
func (f deferralNoticeFixture) blockedWake() (int64, time.Time) {
	f.t.Helper()
	f.routeBlockedWakes()
	return f.blockedWakeFor("job-worker", time.Time{})
}

func (f deferralNoticeFixture) routeBlockedWakes() {
	f.t.Helper()
	if err := f.store.AddEventRule(context.Background(), db.EventRule{
		ID: "blocked-worker", OnKind: "blocked", WakeRole: "worker", Enabled: true,
	}); err != nil {
		f.t.Fatal(err)
	}
}

// blockedWakeFor queues a blocked wake for job; a non-zero createdAt backdates
// or postdates the row so a test can place it on the drain's clock.
func (f deferralNoticeFixture) blockedWakeFor(job string, createdAt time.Time) (int64, time.Time) {
	f.t.Helper()
	ctx := context.Background()
	event := events.NewEvent(
		events.EventJobBlocked, job, "blocked-"+job, "owner/repo",
		"blocked", "requires attention", time.Now().UTC(), workflow.RedactCommentText,
	)
	event.WakeTargetRole = "worker"
	payload, err := json.Marshal(event)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.InsertWakeOutbox(ctx, db.WakeOutboxSourceBlocked, string(payload), db.WakeOutboxKindBlocked, []string{"worker"}); err != nil {
		f.t.Fatal(err)
	}
	rows, err := f.store.ListWakeOutbox(ctx, db.WakeOutboxStatePending)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, row := range rows {
		if row.SourceKind != db.WakeOutboxSourceBlocked || row.SourceID != string(payload) {
			continue
		}
		if !createdAt.IsZero() {
			raw, err := sql.Open("sqlite", f.store.DatabasePath())
			if err != nil {
				f.t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.Exec(`UPDATE wake_outbox SET created_at = ? WHERE id = ?`, createdAt.UTC().Format(time.RFC3339Nano), row.ID); err != nil {
				f.t.Fatal(err)
			}
			return row.ID, createdAt
		}
		created, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
		if err != nil {
			f.t.Fatal(err)
		}
		return row.ID, created
	}
	f.t.Fatalf("no blocked wake row for %s in %+v", job, rows)
	return 0, time.Time{}
}

// #3009 review: one notice per hold EPISODE, not per row. Wakes that keep
// arriving while the seat stays held add no notice; once the episode's wakes
// are delivered, a later hold is a new episode and is reported again.
func TestSeatWakeStallNoticeOncePerHoldEpisode(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	f.routeBlockedWakes()
	first, t0 := f.blockedWakeFor("job-a", time.Time{})
	f.tick(t0.Add(16 * time.Minute))
	if notices := f.stallNotices(); len(notices) != 1 {
		t.Fatalf("stall notices after the first hold = %+v, want one", notices)
	}
	second, _ := f.blockedWakeFor("job-b", t0.Add(20*time.Minute))
	f.tick(t0.Add(21 * time.Minute))
	f.tick(t0.Add(40 * time.Minute))
	if notices := f.stallNotices(); len(notices) != 1 {
		t.Fatalf("stall notices while the seat stays held = %+v, want still one", notices)
	}

	f.bindWorker()
	f.tick(t0.Add(41 * time.Minute))
	for _, id := range []int64{first, second} {
		if row := f.wakeRowByID(id); row.State == db.WakeOutboxStatePending {
			t.Fatalf("wake row %d after binding = %+v, want out of pending", id, row)
		}
	}

	delete(f.snapshot.PaneBindings, "worker")
	_, t1 := f.blockedWakeFor("job-c", t0.Add(50*time.Minute))
	f.tick(t1.Add(16 * time.Minute))
	notices := f.stallNotices()
	if len(notices) != 2 || !strings.Contains(notices[1].Body, "waited 16m") {
		t.Fatalf("stall notices after a second hold = %+v, want a second notice for the new episode", notices)
	}
}

func (f deferralNoticeFixture) wakeRowByID(id int64) db.WakeOutboxEntry {
	f.t.Helper()
	rows, err := f.store.ListWakeOutbox(context.Background(), "")
	if err != nil {
		f.t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == id {
			return row
		}
	}
	f.t.Fatalf("no wake row %d", id)
	return db.WakeOutboxEntry{}
}

// #3009: a seat wake with no inbox message, held in a momentary state past
// seatWakeStallAfter, earns the seat's org parent exactly one notice naming
// the seat, the rows, the wait and the reason. The reason names the observed
// pane state, so "blocked" is distinguishable from "unknown".
func TestSeatWakeStallNoticeTellsTheParentOnce(t *testing.T) {
	for _, test := range []struct {
		name   string
		setup  func(deferralNoticeFixture)
		reason string
	}{
		{name: "recipient offline", setup: func(deferralNoticeFixture) {}, reason: deferralNoticeOfflineReason},
		{
			name: "pane blocked",
			setup: func(f deferralNoticeFixture) {
				f.bindWorker()
				f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateBlocked}
			},
			reason: "recipient activity is not safely deliverable (state blocked); notification deferred",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeferralNoticeFixture(t, "agent:worker")
			test.setup(f)
			id, createdAt := f.blockedWake()

			f.tick(createdAt.Add(5 * time.Minute))
			if row := f.wakeRowByID(id); row.State != db.WakeOutboxStatePending || row.LastError != test.reason {
				t.Fatalf("wake row after 5m = %+v, want pending with %q", row, test.reason)
			}
			if notices := f.stallNotices(); len(notices) != 0 {
				t.Fatalf("stall notices before the threshold = %+v, want none", notices)
			}

			f.tick(createdAt.Add(16 * time.Minute))
			notices := f.stallNotices()
			if len(notices) != 1 || notices[0].Recipient != "owner" {
				t.Fatalf("stall notices after 16m = %+v, want one to the parent", notices)
			}
			for _, want := range []string{
				"Wakes for worker have waited 16m undelivered",
				fmt.Sprintf("(wake rows %d)", id),
				"Current reason: " + test.reason + ".",
			} {
				if !strings.Contains(notices[0].Body, want) {
					t.Fatalf("notice %q does not contain %q", notices[0].Body, want)
				}
			}
			if row := f.wakeRowByID(id); row.State != db.WakeOutboxStatePending {
				t.Fatalf("wake row after the notice = %+v, want still pending", row)
			}

			f.tick(createdAt.Add(17 * time.Minute))
			f.tick(createdAt.Add(30 * time.Minute))
			if notices := f.stallNotices(); len(notices) != 1 {
				t.Fatalf("stall notices after later passes = %+v, want still one", notices)
			}
		})
	}
}

// #3009: who is never told about a stalled seat wake. A message wake tells its
// sender instead (#2574); a seat that became deliverable is simply woken.
func TestSeatWakeStallMailboxSender(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	mailboxTestSync(t, f.home, mailboxTestAgent("a", "writer"))
	inMailboxPane(t, "a")
	sent := mailboxTestMessage(t, messageOK(t, f.home, "send", "worker", "Please check this.", "--json"))
	message := db.Message{ID: sent.ID, Recipient: "worker"}
	createdAt := f.wakeRow(message).createdAt
	f.tick(createdAt.Add(16 * time.Minute))
	f.tick(createdAt.Add(17 * time.Minute))
	if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending || row.lastError != deferralNoticeOfflineReason {
		t.Fatalf("message wake row = %+v, want pending offline", row)
	}
	if notices := f.stallNotices(); len(notices) != 1 || notices[0].Recipient != "owner" {
		t.Fatalf("stall notices = %+v, want one to the parent", notices)
	}
}

func TestSeatWakeStallNoticeSkips(t *testing.T) {
	t.Run("message wake", func(t *testing.T) {
		f := newDeferralNoticeFixture(t, "agent:worker")
		message, createdAt := f.send("owner", "worker")
		f.tick(createdAt.Add(16 * time.Minute))
		if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending || row.lastError != deferralNoticeOfflineReason {
			t.Fatalf("message wake row = %+v, want pending offline", row)
		}
		if notices := f.notices(); len(notices) != 1 {
			t.Fatalf("sender notices = %+v, want one", notices)
		}
		if notices := f.stallNotices(); len(notices) != 0 {
			t.Fatalf("stall notices = %+v, want none for a message wake", notices)
		}
	})
	// A message from a role is that sender's business even when the sender is
	// not registered and so gets no notice of its own: the parent is told only
	// about wakes no role is waiting on.
	t.Run("unregistered role sender", func(t *testing.T) {
		f := newDeferralNoticeFixture(t, "agent:worker")
		message, createdAt := f.send("ghost", "worker")
		f.tick(createdAt.Add(16 * time.Minute))
		if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending || row.lastError != deferralNoticeOfflineReason {
			t.Fatalf("message wake row = %+v, want pending offline", row)
		}
		if notices := f.stallNotices(); len(notices) != 0 {
			t.Fatalf("stall notices = %+v, want none for a role-sent message", notices)
		}
	})
	t.Run("delivered", func(t *testing.T) {
		f := newDeferralNoticeFixture(t, "agent:worker")
		id, createdAt := f.blockedWake()
		f.tick(createdAt.Add(5 * time.Minute))
		if row := f.wakeRowByID(id); row.LastError != deferralNoticeOfflineReason {
			t.Fatalf("wake row before binding = %+v, want held offline", row)
		}
		f.bindWorker()
		f.tick(createdAt.Add(16 * time.Minute))
		if row := f.wakeRowByID(id); row.State != db.WakeOutboxStateDelivered {
			t.Fatalf("wake row after binding = %+v, want delivered", row)
		}
		if notices := f.stallNotices(); len(notices) != 0 {
			t.Fatalf("stall notices = %+v, want none once delivered", notices)
		}
	})
}
