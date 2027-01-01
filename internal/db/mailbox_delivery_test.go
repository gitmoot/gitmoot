package db_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
)

const mailboxTestSocket = "/tmp/example/herdr.sock"

func syncTestMailboxes(t *testing.T, store *db.Store, agents ...db.Mailbox) {
	t.Helper()
	if _, err := store.SyncMailboxes(context.Background(), "machine_test", mailboxTestSocket, agents, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestMailboxServerSnapshots(t *testing.T) {
	ctx := context.Background()
	store, err := dbtest.Open(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sync := func(host, socket, id string) db.Mailbox {
		t.Helper()
		agent := db.Mailbox{ID: id, Session: "1", Name: id, Kind: "omp", Pane: "p1", State: "live"}
		if _, err := store.SyncMailboxes(ctx, host, socket, []db.Mailbox{agent}, nil, nil); err != nil {
			t.Fatal(err)
		}
		m, err := store.MailboxByPane(ctx, socket, "p1")
		if err != nil || m.ID != id || m.Host != host {
			t.Fatalf("wrong binding on %s: %+v %v", socket, m, err)
		}
		return m
	}
	first := sync("host", "/one", "alice")
	second := sync("host", "/two", "bob")
	if m, err := store.MailboxByPane(ctx, "/one", "p1"); err != nil || m.Key != first.Key {
		t.Fatalf("another server closed alice: %+v %v", m, err)
	}
	if moved := sync("host", "/three", "alice"); moved.Key != first.Key {
		t.Fatal("moving servers lost alice's mailbox")
	}
	if replaced := sync("other", "/two", "bob"); replaced.Key == second.Key {
		t.Fatal("another host inherited bob's mailbox")
	}
	if old, err := store.MailboxByKey(ctx, second.Key); err != nil || old.State != "closed" {
		t.Fatalf("stale live binding: %+v %v", old, err)
	}
}

func TestMailboxNoticeClaim(t *testing.T) {
	ctx := context.Background()
	designer := db.Mailbox{ID: "term_1", Session: "1", Name: "designer", Kind: "claude", Pane: "w1:p1", State: "live"}
	builder := db.Mailbox{ID: "term_2", Session: "1", Name: "builder", Kind: "omp", Pane: "w1:p2", State: "live"}
	asleep, resumed, moved := builder, builder, builder
	asleep.State = "asleep"
	resumed.Session = "2"
	moved.Pane = "w1:p3"

	for _, tc := range []struct {
		name    string
		now     db.Mailbox
		claimed bool
	}{
		{"same agent", builder, true},
		{"fell asleep", asleep, false},
		{"new session", resumed, false},
		{"other pane", moved, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := dbtest.Open(t, filepath.Join(t.TempDir(), "gitmoot.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			syncTestMailboxes(t, store, designer, builder)
			from, err := store.MailboxByAddress(ctx, "designer")
			if err != nil {
				t.Fatal(err)
			}
			to, err := store.MailboxByAddress(ctx, "builder")
			if err != nil {
				t.Fatal(err)
			}
			message, err := store.CreateMessage(ctx, db.Message{Sender: from.Key, Mailbox: &from, Recipient: to.Key, MailboxAddress: "builder", Body: "hello"})
			if err != nil {
				t.Fatal(err)
			}
			waiting, err := store.WaitingMailboxes(ctx)
			if err != nil || len(waiting) != 1 || waiting[0].Mailbox != to || waiting[0].Newest != message.ID {
				t.Fatalf("waiting = %+v, %v", waiting, err)
			}
			notices, err := store.QueuedMailboxNotices(ctx, to.Key, 10)
			if err != nil || len(notices) != 1 || notices[0].From != "designer" {
				t.Fatalf("notices = %+v, %v; want one from the address designer", notices, err)
			}

			syncTestMailboxes(t, store, designer, tc.now)
			ids := []int64{message.ID}
			claimed, err := store.ClaimMailboxNotices(ctx, to, ids)
			if err != nil || claimed != tc.claimed {
				t.Fatalf("claimed = %v, %v; want %v", claimed, err, tc.claimed)
			}
			notices, err = store.QueuedMailboxNotices(ctx, to.Key, 10)
			if err != nil || (len(notices) == 0) != tc.claimed {
				t.Fatalf("queued after claim = %+v, %v", notices, err)
			}
			if !tc.claimed {
				return
			}
			// A daemon that dies here must not find the message again.
			if waiting, err := store.WaitingMailboxes(ctx); err != nil || len(waiting) != 0 {
				t.Fatalf("in-flight message is offered again: %+v, %v", waiting, err)
			}
			if again, err := store.ClaimMailboxNotices(ctx, to, ids); err != nil || again {
				t.Fatalf("second claim = %v, %v", again, err)
			}
			got, err := store.GetMessage(ctx, message.ID, to.Key)
			if err != nil || got.Status != "uncertain" {
				t.Fatalf("status in flight = %q, %v", got.Status, err)
			}
		})
	}
}

func TestMailboxNoticeClaimTakesAllOrNone(t *testing.T) {
	ctx := context.Background()
	store, err := dbtest.Open(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	syncTestMailboxes(t, store, db.Mailbox{ID: "term_1", Session: "1", Name: "builder", Kind: "omp", Pane: "w1:p1", State: "live"})
	box, err := store.MailboxByAddress(ctx, "builder")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for range 2 {
		message, err := store.CreateMessage(ctx, db.Message{Sender: "lead", Recipient: box.Key, MailboxAddress: "builder", Body: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, message.ID)
	}
	if ok, err := store.ClaimMailboxNotices(ctx, box, ids[:1]); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if ok, err := store.ClaimMailboxNotices(ctx, box, ids); err != nil || ok {
		t.Fatalf("claim including a claimed message = %v, %v", ok, err)
	}
	notices, err := store.QueuedMailboxNotices(ctx, box.Key, 10)
	if err != nil || len(notices) != 1 || notices[0].MessageID != ids[1] {
		t.Fatalf("queued = %+v, %v; want only message %d", notices, err, ids[1])
	}
}
