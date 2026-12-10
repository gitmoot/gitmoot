package cli

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/db"
)

// watcherNotices returns every held-wake watcher notice, whoever it went to.
func (f deferralNoticeFixture) watcherNotices() []db.Message {
	f.t.Helper()
	raw, err := sql.Open("sqlite", f.store.DatabasePath())
	if err != nil {
		f.t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.Query(`SELECT recipient, body FROM messages WHERE sender = ? AND body LIKE 'Message % from %' ORDER BY id`, db.MessageSystemSender)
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

// #3136: the [org] held_wake_watcher gets one copy of the sender's notice,
// with the reason, in the same pass and never again; a held wake TO the
// watcher, or one it sent itself, does not copy it.
func TestHeldWakeWatcherGetsOneCopyOfTheSenderNotice3136(t *testing.T) {
	f := newDeferralNoticeFixtureWith(t, "agent:worker", []replyWakeTestRole{{"jarvis", "w1:p9"}}, "[org]\nheld_wake_watcher = \"Jarvis\"\n")
	f.bindWorker()
	f.wake.promptErr = &cockpit.NotificationDeferred{Reason: "dialog"}
	message, createdAt := f.send("owner", "worker")

	f.tick(createdAt.Add(2 * time.Minute))
	if notices := f.watcherNotices(); len(notices) != 0 {
		t.Fatalf("watcher notices before the threshold = %+v, want none", notices)
	}
	f.tick(createdAt.Add(4 * time.Minute))
	f.tick(createdAt.Add(5 * time.Minute))
	f.tick(createdAt.Add(20 * time.Minute))
	if notices := f.notices(); len(notices) != 1 || notices[0].Recipient != "owner" {
		t.Fatalf("sender notices = %+v, want one to owner", notices)
	}
	notices := f.watcherNotices()
	if len(notices) != 1 || notices[0].Recipient != "jarvis" {
		t.Fatalf("watcher notices = %+v, want exactly one to jarvis", notices)
	}
	for _, want := range []string{
		fmt.Sprintf("Message %d from owner to worker", message.ID),
		"waited 4m undelivered",
		"Current reason: notification deferred: dialog.",
		"owner was told",
	} {
		if !strings.Contains(notices[0].Body, want) {
			t.Fatalf("watcher notice %q does not contain %q", notices[0].Body, want)
		}
	}

	// The watcher's own message, and a message to the watcher, tell only the
	// sender.
	own, ownAt := f.send("jarvis", "worker")
	toWatcher, toAt := f.send("owner", "jarvis")
	f.tick(ownAt.Add(4 * time.Minute))
	f.tick(toAt.Add(4 * time.Minute))
	if notices := f.watcherNotices(); len(notices) != 1 {
		t.Fatalf("watcher notices after its own and its inbound messages (%d, %d) = %+v, want still one", own.ID, toWatcher.ID, notices)
	}
}

// #3136: with no watcher configured, or one that is not a registered role,
// only the sender is told.
func TestHeldWakeWatcherUnsetOrUnregisteredTellsOnlyTheSender3136(t *testing.T) {
	for name, section := range map[string]string{
		"unset":        "",
		"unregistered": "[org]\nheld_wake_watcher = \"ghost\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newDeferralNoticeFixtureWith(t, "agent:worker", nil, section)
			f.bindWorker()
			f.wake.promptErr = &cockpit.NotificationDeferred{Reason: "draft"}
			_, createdAt := f.send("owner", "worker")
			f.tick(createdAt.Add(4 * time.Minute))
			if notices := f.notices(); len(notices) != 1 {
				t.Fatalf("sender notices = %+v, want one", notices)
			}
			if notices := f.watcherNotices(); len(notices) != 0 {
				t.Fatalf("watcher notices = %+v, want none", notices)
			}
		})
	}
}
