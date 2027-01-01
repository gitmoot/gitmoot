package db_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
)

func TestMailboxPauseConcurrentSendAndReply(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mail.db")
	store, err := dbtest.Open(t, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	syncTestMailboxes(t, store,
		db.Mailbox{ID: "1", Session: "a", Name: "writer", Kind: "omp", Pane: "p1", State: "live"},
		db.Mailbox{ID: "2", Session: "b", Name: "reader", Kind: "omp", Pane: "p2", State: "live"})
	a, err := store.MailboxByAddress(ctx, "writer")
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.MailboxByAddress(ctx, "reader")
	if err != nil {
		t.Fatal(err)
	}
	send := db.Message{Sender: a.Key, Mailbox: &a, Recipient: b.Key, MailboxAddress: b.Address, Body: "hello"}
	var parent db.Message
	for range 19 {
		parent, err = store.CreateMessage(ctx, send)
		if err != nil {
			t.Fatal(err)
		}
	}
	other, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	start := make(chan struct{})
	results := make(chan error, 2)
	for s, input := range map[*db.Store]db.Message{
		store: send,
		other: {Sender: b.Key, Mailbox: &b, ReplyTo: parent.ID, Body: "hello back"},
	} {
		go func() {
			<-start
			_, err := s.CreateMessage(ctx, input)
			results <- err
		}()
	}
	close(start)
	sent := 0
	for range 2 {
		if err := <-results; err == nil {
			sent++
		} else if !strings.Contains(err.Error(), "paused after 20 messages") {
			t.Error(err)
		}
	}
	if sent != 1 {
		t.Fatalf("%d messages took the last slot", sent)
	}
	var total int
	for _, key := range []string{a.Key, b.Key} {
		queued, err := store.QueuedMailboxNotices(ctx, key, 100)
		if err != nil {
			t.Fatal(err)
		}
		total += len(queued)
	}
	if total != 20 {
		t.Fatalf("got %d queued messages, want 20", total)
	}
}
