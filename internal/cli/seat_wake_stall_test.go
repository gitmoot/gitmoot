package cli

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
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
	if err := f.store.AddEventRule(context.Background(), db.EventRule{
		ID: "blocked-worker", OnKind: "blocked", WakeRole: "worker", Enabled: true,
	}); err != nil {
		f.t.Fatal(err)
	}
	insertOptionalBlockedWake(f.t, f.store, "worker")
	rows, err := f.store.ListWakeOutbox(context.Background(), db.WakeOutboxStatePending)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, row := range rows {
		if row.SourceKind == db.WakeOutboxSourceBlocked && row.TargetRole == "worker" {
			createdAt, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
			if err != nil {
				f.t.Fatal(err)
			}
			return row.ID, createdAt
		}
	}
	f.t.Fatalf("no blocked wake row for worker in %+v", rows)
	return 0, time.Time{}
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
