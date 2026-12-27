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

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// Spelled out rather than taken from the production constants, so the test
// also pins the wording a sender and a recipient's status show.
const (
	deferralNoticeOfflineReason      = "recipient is offline or its binding is unresolved"
	deferralNoticeUnregisteredReason = "recipient role is not registered; no destination guessed"
	deferralNoticeNoSeatReason       = "recipient has no current seat; message remains in inbox"
)

// deferralNoticeFixture is the production drain (runReplyWakeOutboxDrainOnce
// with the daemon's own delivery resolver) over a registry of owner and
// worker. Each step returns the snapshot so a case can bind, unbind or busy
// the worker; the owner stays unbound so its notice wakes stay pending.
type deferralNoticeFixture struct {
	t        *testing.T
	store    *db.Store
	wake     *fakeEventWake
	snapshot org.Snapshot
	tick     func(time.Time)
	home     string
}

func newDeferralNoticeFixture(t *testing.T, workerPane string) deferralNoticeFixture {
	t.Helper()
	return newDeferralNoticeFixtureWith(t, workerPane, nil, "")
}

// newDeferralNoticeFixtureWith adds extra roles to the registry (unbound, so
// their notice wakes stay pending) and prepends orgSection, a raw [org] block.
func newDeferralNoticeFixtureWith(t *testing.T, workerPane string, extra []replyWakeTestRole, orgSection string) deferralNoticeFixture {
	t.Helper()
	store, sink, wake, home := replyWakeTestHarness(t, append([]replyWakeTestRole{{"owner", "w1:p1"}, {"worker", workerPane}}, extra...))
	if orgSection != "" {
		path := config.PathsForHome(home).ConfigFile
		roles, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append([]byte(orgSection), roles...), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := org.Snapshot{
		States:       map[string]org.RoleLiveState{"worker": {State: org.StateIdle}},
		PaneBindings: map[string]org.PaneBinding{},
		Sessions:     map[string]org.SessionActivity{},
	}
	withOrgProvider(t, orgFixtureProvider{snapshot: snapshot})
	worker := defaultJobWorker(store, io.Discard, home)
	installReplyWakeProductionSink(t, worker, sink.sink)
	return deferralNoticeFixture{t: t, store: store, wake: wake, snapshot: snapshot, home: home, tick: func(now time.Time) {
		t.Helper()
		runReplyWakeOutboxDrainOnce(context.Background(), store, worker, io.Discard, now, nil)
	}}
}

// bindWorker makes the worker an idle, bound OMP seat that the fake transport
// reaches, so its wake is delivered unless the add-on defers it.
func (f deferralNoticeFixture) bindWorker() {
	f.snapshot.PaneBindings["worker"] = org.PaneBinding{PaneID: "w1:p2"}
	f.snapshot.Sessions["worker"] = org.SessionActivity{PaneID: "w1:p2", Agent: "omp"}
	f.wake.labelToPane = map[string]string{"agent:worker": "w1:p2"}
}

// send stores a message and returns it with its wake row's creation time.
func (f deferralNoticeFixture) send(sender, recipient string) (db.Message, time.Time) {
	f.t.Helper()
	ctx := context.Background()
	message, err := f.store.CreateMessage(ctx, db.Message{Sender: sender, Recipient: recipient, Body: "please rebase onto main"})
	if err != nil {
		f.t.Fatal(err)
	}
	return message, f.wakeRow(message).createdAt
}

type deferralNoticeWakeRow struct {
	state, lastError string
	createdAt        time.Time
}

func (f deferralNoticeFixture) wakeRow(message db.Message) deferralNoticeWakeRow {
	f.t.Helper()
	rows, err := f.store.ListWakeOutbox(context.Background(), "")
	if err != nil {
		f.t.Fatal(err)
	}
	for _, row := range rows {
		if row.SourceID == fmt.Sprint(message.ID) && row.TargetRole == message.Recipient {
			createdAt, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
			if err != nil {
				f.t.Fatal(err)
			}
			return deferralNoticeWakeRow{state: row.State, lastError: row.LastError, createdAt: createdAt}
		}
	}
	f.t.Fatalf("no wake row for message %d in %+v", message.ID, rows)
	return deferralNoticeWakeRow{}
}

// notices returns every deferral notice in the store, whoever it went to.
func (f deferralNoticeFixture) notices() []db.Message {
	f.t.Helper()
	raw, err := sql.Open("sqlite", f.store.DatabasePath())
	if err != nil {
		f.t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.Query(`SELECT recipient, body FROM messages WHERE sender = ? AND body LIKE 'Your message %' ORDER BY id`, db.MessageSystemSender)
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

// #2574, #3136: a message whose wake stays undelivered past the three-minute
// threshold earns its sender exactly one system notice naming the message,
// recipient, wait and current reason; nothing before the threshold and
// nothing on later passes. "runtime busy" is the 11 Nov incident: an idle OMP
// add-on deferring as busy. "draft" and "dialog" are #3136: a seven-minute
// hold behind a sign-in prompt told the sender nothing.
func TestMessageDeferralNoticeTellsTheSenderOnce(t *testing.T) {
	for _, test := range []struct {
		name   string
		setup  func(deferralNoticeFixture)
		reason string
	}{
		{
			name: "runtime busy",
			setup: func(f deferralNoticeFixture) {
				f.bindWorker()
				f.wake.promptErr = &cockpit.NotificationDeferred{Reason: "busy"}
			},
			reason: "notification deferred: busy",
		},
		{
			name: "operator draft",
			setup: func(f deferralNoticeFixture) {
				f.bindWorker()
				f.wake.promptErr = &cockpit.NotificationDeferred{Reason: "draft"}
			},
			reason: "notification deferred: draft",
		},
		{
			name: "sign-in dialog",
			setup: func(f deferralNoticeFixture) {
				f.bindWorker()
				f.wake.promptErr = &cockpit.NotificationDeferred{Reason: "dialog"}
			},
			reason: "notification deferred: dialog",
		},
		{name: "recipient offline", setup: func(deferralNoticeFixture) {}, reason: deferralNoticeOfflineReason},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeferralNoticeFixture(t, "agent:worker")
			test.setup(f)
			message, createdAt := f.send("owner", "worker")

			f.tick(createdAt.Add(2 * time.Minute))
			if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending || row.lastError != test.reason {
				t.Fatalf("wake row after 2m = %+v, want pending with %q", row, test.reason)
			}
			if notices := f.notices(); len(notices) != 0 {
				t.Fatalf("notices before the threshold = %+v, want none", notices)
			}

			f.tick(createdAt.Add(4 * time.Minute))
			notices := f.notices()
			if len(notices) != 1 || notices[0].Recipient != "owner" {
				t.Fatalf("notices after 4m = %+v, want one to the sender", notices)
			}
			for _, want := range []string{
				fmt.Sprintf("Your message %d to worker", message.ID),
				"waited 4m undelivered",
				"Current reason: " + test.reason + ".",
				"stays queued and gitmoot keeps retrying",
				"ask worker's coordinator to check the pane",
			} {
				if !strings.Contains(notices[0].Body, want) {
					t.Fatalf("notice %q does not contain %q", notices[0].Body, want)
				}
			}

			f.tick(createdAt.Add(5 * time.Minute))
			f.tick(createdAt.Add(16 * time.Minute))
			f.tick(createdAt.Add(30 * time.Minute))
			if notices := f.notices(); len(notices) != 1 {
				t.Fatalf("notices after later passes = %+v, want still one", notices)
			}
		})
	}
}

// #2574: who is never told. Each case drives the same production drain past
// the threshold and first proves the row reached the state the case names, so
// a passing case cannot be a fixture that never deferred.
func TestMessageDeferralNoticeSkips(t *testing.T) {
	for _, test := range []struct {
		name       string
		workerPane string
		setup      func(*testing.T, deferralNoticeFixture) (db.Message, time.Time)
		after      time.Duration
		wantState  string
		wantReason string
	}{
		{
			// Held offline first, so the row carries a reason the drain's opening
			// projection still shows when the same pass delivers it.
			name: "delivered", workerPane: "agent:worker",
			setup: func(t *testing.T, f deferralNoticeFixture) (db.Message, time.Time) {
				message, createdAt := f.send("owner", "worker")
				f.tick(createdAt.Add(2 * time.Minute))
				if row := f.wakeRow(message); row.lastError != deferralNoticeOfflineReason {
					t.Fatalf("wake row before binding = %+v, want held offline", row)
				}
				f.bindWorker()
				return message, createdAt
			},
			after: 16 * time.Minute, wantState: db.WakeOutboxStateDelivered,
		},
		{
			name: "system sender", workerPane: "agent:worker",
			setup: func(_ *testing.T, f deferralNoticeFixture) (db.Message, time.Time) {
				return f.send(db.MessageSystemSender, "worker")
			},
			after: 16 * time.Minute, wantState: db.WakeOutboxStatePending, wantReason: deferralNoticeOfflineReason,
		},
		{
			name: "self message", workerPane: "agent:worker",
			setup: func(t *testing.T, f deferralNoticeFixture) (db.Message, time.Time) {
				message, createdAt := f.send("owner", "worker")
				// The schema refuses sender = recipient exactly, but role names
				// are case-insensitive, so "WORKER" to "worker" is still the
				// recipient writing to itself, and a registered role besides.
				raw, err := sql.Open("sqlite", f.store.DatabasePath())
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
				if _, err := raw.Exec(`UPDATE messages SET sender = upper(recipient) WHERE id = ?`, message.ID); err != nil {
					t.Fatal(err)
				}
				return message, createdAt
			},
			after: 16 * time.Minute, wantState: db.WakeOutboxStatePending, wantReason: deferralNoticeOfflineReason,
		},
		{
			name: "unregistered sender", workerPane: "agent:worker",
			setup: func(_ *testing.T, f deferralNoticeFixture) (db.Message, time.Time) {
				return f.send("ghost", "worker")
			},
			after: 16 * time.Minute, wantState: db.WakeOutboxStatePending, wantReason: deferralNoticeOfflineReason,
		},
		{
			name: "recipient not registered", workerPane: "agent:worker",
			setup: func(t *testing.T, f deferralNoticeFixture) (db.Message, time.Time) {
				if err := f.store.AddEventRule(context.Background(), db.EventRule{ID: "reply-retired", OnKind: "reply", WakeRole: "retired", Enabled: true}); err != nil {
					t.Fatal(err)
				}
				return f.send("owner", "retired")
			},
			after: 16 * time.Minute, wantState: db.WakeOutboxStatePending, wantReason: deferralNoticeUnregisteredReason,
		},
		{
			name: "recipient has no current seat", workerPane: "",
			setup: func(_ *testing.T, f deferralNoticeFixture) (db.Message, time.Time) {
				return f.send("owner", "worker")
			},
			after: 16 * time.Minute, wantState: db.WakeOutboxStatePending, wantReason: deferralNoticeNoSeatReason,
		},
		{
			// The deploy-day cutoff: 24h is messageDeferralNoticeMaxAge.
			name: "older than the notice window", workerPane: "agent:worker",
			setup: func(_ *testing.T, f deferralNoticeFixture) (db.Message, time.Time) {
				return f.send("owner", "worker")
			},
			after: 24*time.Hour + time.Minute, wantState: db.WakeOutboxStatePending, wantReason: deferralNoticeOfflineReason,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeferralNoticeFixture(t, test.workerPane)
			message, createdAt := test.setup(t, f)
			for _, after := range []time.Duration{test.after, test.after + time.Minute} {
				f.tick(createdAt.Add(after))
			}
			if row := f.wakeRow(message); row.state != test.wantState || row.lastError != test.wantReason {
				t.Fatalf("wake row = %+v, want state %q reason %q", row, test.wantState, test.wantReason)
			}
			if notices := f.notices(); len(notices) != 0 {
				t.Fatalf("notices = %+v, want none", notices)
			}
		})
	}
}

func (f deferralNoticeFixture) noTurnNotices() []db.Message {
	f.t.Helper()
	raw, err := sql.Open("sqlite", f.store.DatabasePath())
	if err != nil {
		f.t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.Query(`SELECT recipient, body FROM messages WHERE sender = ? AND body LIKE '%started no turn since%' ORDER BY id`, db.MessageSystemSender)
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

func (f deferralNoticeFixture) deliverAt(at time.Time, receipt string, msgs ...db.Message) {
	f.t.Helper()
	ctx := context.Background()
	ids := make([]int64, 0, len(msgs))
	rows, err := f.store.ListWakeOutbox(ctx, "")
	if err != nil {
		f.t.Fatal(err)
	}
	for _, m := range msgs {
		found := false
		for _, r := range rows {
			if r.SourceID == fmt.Sprint(m.ID) && r.TargetRole == m.Recipient {
				ids = append(ids, r.ID)
				found = true
				break
			}
		}
		if !found {
			f.t.Fatalf("no wake row for message %d", m.ID)
		}
	}
	if ok, err := f.store.ClaimWakeOutbox(ctx, ids[0], ids[1:], at); err != nil || !ok {
		f.t.Fatalf("ClaimWakeOutbox = %v, %v", ok, err)
	}
	if err := f.store.FinishWakeOutbox(ctx, ids, db.WakeOutboxStateDelivered, receipt, at.Add(time.Second)); err != nil {
		f.t.Fatalf("FinishWakeOutbox: %v", err)
	}
}

func TestMessageNoTurnNotice(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	t.Run("two senders several messages one episode and message show", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"bob", "w1:p4"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		episode := base.Add(-30 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &episode}

		a1, _ := f.send("alice", "worker")
		a2, _ := f.send("alice", "worker")
		b1, _ := f.send("bob", "worker")
		f.deliverAt(base, "", a1, b1)
		f.deliverAt(base.Add(time.Minute), "", a2)

		// Before 10m: no notice.
		f.tick(base.Add(9 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 0 {
			t.Fatalf("notices before 10m = %+v, want none", got)
		}

		// After 10m (12m > 10m for both wakes): each sender gets ONE notice
		// naming all its message IDs, and jarvis gets ONE watcher notice.
		f.tick(base.Add(12 * time.Minute))
		got := f.noTurnNotices()
		if len(got) != 3 {
			t.Fatalf("notices = %+v, want 3 (alice, bob, jarvis)", got)
		}
		byRecipient := map[string]string{}
		for _, m := range got {
			byRecipient[m.Recipient] = m.Body
		}
		if body := byRecipient["alice"]; !strings.Contains(body, fmt.Sprintf("%d, %d", a1.ID, a2.ID)) ||
			!strings.Contains(body, "status: idle since 2026-12-26 11:30Z") ||
			!strings.Contains(body, "open question or dialog") {
			t.Fatalf("alice notice = %q", body)
		}
		if body := byRecipient["bob"]; !strings.Contains(body, fmt.Sprint(b1.ID)) ||
			!strings.Contains(body, "2026-12-26 12:00Z") {
			t.Fatalf("bob notice = %q", body)
		}
		if body := byRecipient["jarvis"]; !strings.Contains(body, fmt.Sprintf("%d, %d, %d", a1.ID, a2.ID, b1.ID)) ||
			!strings.Contains(body, "alice, bob") {
			t.Fatalf("jarvis notice = %q", body)
		}

		// Another message from alice in the SAME episode brings no second notice.
		a3, _ := f.send("alice", "worker")
		f.deliverAt(base.Add(13*time.Minute), "", a3)
		f.tick(base.Add(25 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 3 {
			t.Fatalf("notices after same-episode message = %+v, want still 3", got)
		}

		// `gitmoot message show` prints (no turn seen) from the marker alone,
		// with no live Herdr call.
		withOrgProvider(t, nil)
		var out strings.Builder
		code := runMessage([]string{"show", fmt.Sprint(b1.ID), "--role", "bob", "--home", f.home}, &out, io.Discard)
		if code != 0 || !strings.Contains(out.String(), "notification=submitted (no turn seen)") {
			t.Fatalf("message show code=%d out=%q, want notification=submitted (no turn seen)", code, out.String())
		}
	})

	t.Run("watcher is also sender not told twice", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		episode := base.Add(-20 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &episode}

		m, _ := f.send("jarvis", "worker")
		f.deliverAt(base, "", m)
		f.tick(base.Add(12 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 1 || got[0].Recipient != "jarvis" {
			t.Fatalf("notices = %+v, want 1 notice to jarvis only", got)
		}
	})

	t.Run("new episode after a turn", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		ep1 := base.Add(-30 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &ep1}

		m1, _ := f.send("alice", "worker")
		f.deliverAt(base, "", m1)
		f.tick(base.Add(12 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 2 {
			t.Fatalf("episode 1 notices = %+v, want 2", got)
		}

		// Agent runs a turn -> status_since moves forward -> new message stalls.
		ep2 := base.Add(20 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &ep2}
		m2, _ := f.send("alice", "worker")
		f.deliverAt(base.Add(25*time.Minute), "", m2)
		f.tick(base.Add(37 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 4 {
			t.Fatalf("episode 2 notices = %+v, want 4 total (2 per episode)", got)
		}
	})

	t.Run("presence after status_since skips notice and leaves show unmarked", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		episode := base.Add(-30 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &episode}
		raw, err := sql.Open("sqlite", f.store.DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.Exec(`INSERT INTO org_role_presence(role, last_seen_at, last_command) VALUES ('worker', ?, 'org brief')`,
			episode.Add(5*time.Minute).Format("2006-01-02 15:04:05")); err != nil {
			t.Fatal(err)
		}

		m, _ := f.send("alice", "worker")
		f.deliverAt(base, "", m)
		f.tick(base.Add(12 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 0 {
			t.Fatalf("notices = %+v, want none when presence is newer than status_since", got)
		}
		var out strings.Builder
		code := runMessage([]string{"show", fmt.Sprint(m.ID), "--role", "alice", "--home", f.home}, &out, io.Discard)
		if code != 0 || !strings.Contains(out.String(), "notification=submitted\n") || strings.Contains(out.String(), "no turn seen") {
			t.Fatalf("message show code=%d out=%q, want unmarked notification=submitted", code, out.String())
		}
	})

	t.Run("presence before status_since still reports", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		episode := base.Add(-30 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &episode}
		raw, err := sql.Open("sqlite", f.store.DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.Exec(`INSERT INTO org_role_presence(role, last_seen_at, last_command) VALUES ('worker', ?, 'org brief')`,
			episode.Add(-5*time.Minute).Format("2006-01-02 15:04:05")); err != nil {
			t.Fatal(err)
		}

		m, _ := f.send("alice", "worker")
		f.deliverAt(base, "", m)
		f.tick(base.Add(12 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 2 {
			t.Fatalf("notices = %+v, want 2 (alice and jarvis) when presence is older than status_since", got)
		}
	})

	t.Run("role sent message after status_since skips notice and leaves show unmarked", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		episode := base.Add(-30 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &episode}

		m, _ := f.send("alice", "worker")
		f.deliverAt(base, "", m)
		reply, _ := f.send("worker", "alice")
		raw, err := sql.Open("sqlite", f.store.DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.Exec(`UPDATE workflow_notes SET created_at = ? WHERE id = ?`,
			episode.Add(5*time.Minute).Format("2006-01-02 15:04:05"), reply.ID); err != nil {
			t.Fatal(err)
		}

		f.tick(base.Add(12 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 0 {
			t.Fatalf("notices = %+v, want none when role sent a message after status_since", got)
		}
		var out strings.Builder
		code := runMessage([]string{"show", fmt.Sprint(m.ID), "--role", "alice", "--home", f.home}, &out, io.Discard)
		if code != 0 || !strings.Contains(out.String(), "notification=submitted\n") || strings.Contains(out.String(), "no turn seen") {
			t.Fatalf("message show code=%d out=%q, want unmarked notification=submitted", code, out.String())
		}
	})

	t.Run("role sent message before status_since still reports", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		episode := base.Add(-30 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &episode}

		m, _ := f.send("alice", "worker")
		f.deliverAt(base, "", m)
		oldMsg, _ := f.send("worker", "alice")
		raw, err := sql.Open("sqlite", f.store.DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.Exec(`UPDATE workflow_notes SET created_at = ? WHERE id = ?`,
			episode.Add(-5*time.Minute).Format("2006-01-02 15:04:05"), oldMsg.ID); err != nil {
			t.Fatal(err)
		}

		f.tick(base.Add(12 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 2 {
			t.Fatalf("notices = %+v, want 2 (alice and jarvis) when role message is older than status_since", got)
		}
	})

	t.Run("directive-delivered receipt note after status_since still reports", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		episode := base.Add(-30 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &episode}

		m, _ := f.send("alice", "worker")
		f.deliverAt(base, "", m)
		// Daemon writes directive-delivered receipt with Author = recipient role.
		inserted, err := f.store.InsertOrgDirectiveReceipt(context.Background(), db.WorkflowNote{
			Author: "worker",
			Body:   fmt.Sprintf("[org:directive-delivered id=%d to=worker]", m.ID),
		}, m.ID, "delivered")
		if err != nil || !inserted {
			t.Fatalf("InsertOrgDirectiveReceipt = %v, %v", inserted, err)
		}
		raw, err := sql.Open("sqlite", f.store.DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.Exec(`UPDATE workflow_notes SET created_at = ? WHERE author = 'worker' AND body LIKE '[org:directive-delivered %'`,
			episode.Add(5*time.Minute).Format("2006-01-02 15:04:05")); err != nil {
			t.Fatal(err)
		}

		f.tick(base.Add(12 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 2 {
			t.Fatalf("notices = %+v, want 2 (alice and jarvis); daemon directive receipt must not count as role activity", got)
		}
	})

	t.Run("role sent message after status_since but before oldest candidate", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		episode := base.Add(-30 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &episode}

		// Worker's message has a LOWER id than the oldest candidate message.
		earlier, _ := f.send("worker", "alice")
		raw, err := sql.Open("sqlite", f.store.DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.Exec(`UPDATE workflow_notes SET created_at = ? WHERE id = ?`,
			episode.Add(5*time.Minute).Format("2006-01-02 15:04:05"), earlier.ID); err != nil {
			t.Fatal(err)
		}
		m, _ := f.send("alice", "worker")
		if earlier.ID >= m.ID {
			t.Fatalf("expected worker message id %d < candidate message id %d", earlier.ID, m.ID)
		}
		f.deliverAt(base, "", m)

		f.tick(base.Add(12 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 0 {
			t.Fatalf("notices = %+v, want none when role sent a message after status_since before oldest candidate", got)
		}
	})

	t.Run("owner role with pane delivered by Gram gets no notice", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		episode := base.Add(-30 * time.Minute)
		f.snapshot.PaneBindings["owner"] = org.PaneBinding{PaneID: "w1:p1"}
		f.snapshot.Sessions["owner"] = org.SessionActivity{PaneID: "w1:p1", Agent: "omp"}
		f.snapshot.States["owner"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &episode}

		m, _ := f.send("alice", "owner")
		f.deliverAt(base, "owner gram gram-1 accepted by herdr (not proof of reading)", m)
		f.tick(base.Add(12 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 0 {
			t.Fatalf("notices = %+v, want none for owner Gram delivery", got)
		}
	})

	t.Run("revived directive clears marker and reports again in a new episode", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		ep1 := base.Add(-30 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &ep1}

		ctx := context.Background()
		note, err := f.store.InsertWorkflowNote(ctx, db.WorkflowNote{
			WorkflowID:        "wf/dir",
			Author:            "alice",
			Body:              "[org:directive to=worker from=alice wf=wf/dir] check the build",
			AddressedTarget:   "worker",
			AddressedWakeKind: db.WakeOutboxKindDirective,
		})
		if err != nil {
			t.Fatal(err)
		}
		dirMsg := db.Message{ID: note.ID, Recipient: "worker"}
		f.deliverAt(base, "", dirMsg)

		// Episode 1: directive stamped and sender + watcher told.
		f.tick(base.Add(12 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 2 {
			t.Fatalf("episode 1 notices = %+v, want 2", got)
		}
		var out strings.Builder
		code := runMessage([]string{"show", fmt.Sprint(note.ID), "--role", "alice", "--home", f.home}, &out, io.Discard)
		if code != 0 || !strings.Contains(out.String(), "notification=submitted (no turn seen)") {
			t.Fatalf("episode 1 show code=%d out=%q", code, out.String())
		}

		// Agent runs a turn, then directive TTL nudges (reviving the wake row)
		// and the nudge is re-delivered -> `message show` must be unmarked.
		ep2 := base.Add(20 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &ep2}
		if err := f.store.InsertWakeOutbox(ctx, db.WakeOutboxSourceWorkflowNote, fmt.Sprint(note.ID), db.WakeOutboxKindDirective, []string{"worker"}); err != nil {
			t.Fatal(err)
		}
		f.deliverAt(base.Add(25*time.Minute), "", dirMsg)
		out.Reset()
		code = runMessage([]string{"show", fmt.Sprint(note.ID), "--role", "alice", "--home", f.home}, &out, io.Discard)
		if code != 0 || !strings.Contains(out.String(), "notification=submitted\n") || strings.Contains(out.String(), "no turn seen") {
			t.Fatalf("after nudge re-delivery show code=%d out=%q, want unmarked notification=submitted", code, out.String())
		}

		// Agent stalls on the re-delivered nudge in ep2 -> sender and watcher told again.
		f.tick(base.Add(37 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 4 {
			t.Fatalf("episode 2 notices = %+v, want 4 total (2 per episode)", got)
		}
	})

	t.Run("coalesced directive survivor nudged excludes earlier child", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"bob", "w1:p4"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		ctx := context.Background()
		d1, err := f.store.InsertWorkflowNote(ctx, db.WorkflowNote{
			WorkflowID: "wf/dir1", Author: "alice",
			Body:            "[org:directive to=worker from=alice wf=wf/dir1] first directive",
			AddressedTarget: "worker", AddressedWakeKind: db.WakeOutboxKindDirective,
		})
		if err != nil {
			t.Fatal(err)
		}
		d2, err := f.store.InsertWorkflowNote(ctx, db.WorkflowNote{
			WorkflowID: "wf/dir2", Author: "bob",
			Body:            "[org:directive to=worker from=bob wf=wf/dir2] second directive",
			AddressedTarget: "worker", AddressedWakeKind: db.WakeOutboxKindDirective,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Earlier hand-over coalesces d2 into survivor d1; agent runs a turn afterwards.
		f.deliverAt(base, "", db.Message{ID: d1.ID, Recipient: "worker"}, db.Message{ID: d2.ID, Recipient: "worker"})

		// Later, only survivor d1 is nudged and re-delivered; agent stalls at ep2.
		ep2 := base.Add(20 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &ep2}
		if err := f.store.InsertWakeOutbox(ctx, db.WakeOutboxSourceWorkflowNote, fmt.Sprint(d1.ID), db.WakeOutboxKindDirective, []string{"worker"}); err != nil {
			t.Fatal(err)
		}
		f.deliverAt(base.Add(25*time.Minute), "", db.Message{ID: d1.ID, Recipient: "worker"})

		f.tick(base.Add(37 * time.Minute))
		got := f.noTurnNotices()
		if len(got) != 2 {
			t.Fatalf("notices = %+v, want 2 (alice and jarvis only, not bob)", got)
		}
		byRecipient := map[string]string{}
		for _, m := range got {
			byRecipient[m.Recipient] = m.Body
		}
		if _, bobTold := byRecipient["bob"]; bobTold {
			t.Fatalf("bob should not be told for survivor's later nudge: %+v", got)
		}
		if body := byRecipient["jarvis"]; !strings.HasPrefix(body, fmt.Sprintf("Message %d from alice ", d1.ID)) || strings.Contains(body, "bob") {
			t.Fatalf("jarvis notice = %q, want only d1 (%d) and alice", body, d1.ID)
		}
		var out strings.Builder
		if code := runMessage([]string{"show", fmt.Sprint(d1.ID), "--role", "alice", "--home", f.home}, &out, io.Discard); code != 0 || !strings.Contains(out.String(), "notification=submitted (no turn seen)") {
			t.Fatalf("d1 show code=%d out=%q, want marked", code, out.String())
		}
		out.Reset()
		if code := runMessage([]string{"show", fmt.Sprint(d2.ID), "--role", "bob", "--home", f.home}, &out, io.Discard); code != 0 || !strings.Contains(out.String(), "notification=submitted\n") || strings.Contains(out.String(), "no turn seen") {
			t.Fatalf("d2 show code=%d out=%q, want unmarked notification=submitted", code, out.String())
		}
	})

	t.Run("coalesced directives stalled then survivor nudged keeps carried mark", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"bob", "w1:p4"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		ep1 := base.Add(-30 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &ep1}
		ctx := context.Background()
		d1, err := f.store.InsertWorkflowNote(ctx, db.WorkflowNote{
			WorkflowID: "wf/dir1", Author: "alice",
			Body:            "[org:directive to=worker from=alice wf=wf/dir1] first directive",
			AddressedTarget: "worker", AddressedWakeKind: db.WakeOutboxKindDirective,
		})
		if err != nil {
			t.Fatal(err)
		}
		d2, err := f.store.InsertWorkflowNote(ctx, db.WorkflowNote{
			WorkflowID: "wf/dir2", Author: "bob",
			Body:            "[org:directive to=worker from=bob wf=wf/dir2] second directive",
			AddressedTarget: "worker", AddressedWakeKind: db.WakeOutboxKindDirective,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Both directives are coalesced into survivor d1 and stall in ep1.
		f.deliverAt(base, "", db.Message{ID: d1.ID, Recipient: "worker"}, db.Message{ID: d2.ID, Recipient: "worker"})
		f.tick(base.Add(12 * time.Minute))
		if got := f.noTurnNotices(); len(got) != 3 {
			t.Fatalf("initial notices = %+v, want 3 (alice, bob, jarvis)", got)
		}

		// Still in ep1, only survivor d1 is nudged and re-delivered:
		// d1's own mark clears, while carried d2 keeps its (no turn seen) mark.
		if err := f.store.InsertWakeOutbox(ctx, db.WakeOutboxSourceWorkflowNote, fmt.Sprint(d1.ID), db.WakeOutboxKindDirective, []string{"worker"}); err != nil {
			t.Fatal(err)
		}
		f.deliverAt(base.Add(20*time.Minute), "", db.Message{ID: d1.ID, Recipient: "worker"})

		var out strings.Builder
		if code := runMessage([]string{"show", fmt.Sprint(d1.ID), "--role", "alice", "--home", f.home}, &out, io.Discard); code != 0 || !strings.Contains(out.String(), "notification=submitted\n") || strings.Contains(out.String(), "no turn seen") {
			t.Fatalf("d1 show after nudge code=%d out=%q, want unmarked notification=submitted", code, out.String())
		}
		out.Reset()
		if code := runMessage([]string{"show", fmt.Sprint(d2.ID), "--role", "bob", "--home", f.home}, &out, io.Discard); code != 0 || !strings.Contains(out.String(), "notification=submitted (no turn seen)") {
			t.Fatalf("d2 show after survivor nudge code=%d out=%q, want kept (no turn seen) mark", code, out.String())
		}

		// Nudged d1 stalls again in the same ep1: alice is told again, bob is
		// not, and watcher jarvis is not because d2 is still marked for ep1.
		f.tick(base.Add(32 * time.Minute))
		got := f.noTurnNotices()
		if len(got) != 4 {
			t.Fatalf("notices after survivor nudge stall = %+v, want 4 (alice told again, jarvis not)", got)
		}
		if got[3].Recipient != "alice" || !strings.Contains(got[3].Body, fmt.Sprint(d1.ID)) {
			t.Fatalf("4th notice = %+v, want alice for d1 (%d)", got[3], d1.ID)
		}

		// Nudging carried d2 clears d2's own mark without disturbing d1's mark.
		if err := f.store.InsertWakeOutbox(ctx, db.WakeOutboxSourceWorkflowNote, fmt.Sprint(d2.ID), db.WakeOutboxKindDirective, []string{"worker"}); err != nil {
			t.Fatal(err)
		}
		f.deliverAt(base.Add(40*time.Minute), "", db.Message{ID: d2.ID, Recipient: "worker"})
		out.Reset()
		if code := runMessage([]string{"show", fmt.Sprint(d2.ID), "--role", "bob", "--home", f.home}, &out, io.Discard); code != 0 || !strings.Contains(out.String(), "notification=submitted\n") || strings.Contains(out.String(), "no turn seen") {
			t.Fatalf("d2 show after own nudge code=%d out=%q, want unmarked notification=submitted", code, out.String())
		}
		out.Reset()
		if code := runMessage([]string{"show", fmt.Sprint(d1.ID), "--role", "alice", "--home", f.home}, &out, io.Discard); code != 0 || !strings.Contains(out.String(), "notification=submitted (no turn seen)") {
			t.Fatalf("d1 show after d2 nudge code=%d out=%q, want kept (no turn seen) mark", code, out.String())
		}
	})

	t.Run("coalesced batch after one failed attempt tells all senders", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker",
			[]replyWakeTestRole{{"alice", "w1:p3"}, {"bob", "w1:p4"}, {"jarvis", "w1:p5"}},
			"[org]\nheld_wake_watcher = \"jarvis\"\n",
		)
		f.bindWorker()
		episode := base.Add(-30 * time.Minute)
		f.snapshot.States["worker"] = org.RoleLiveState{State: org.StateIdle, StatusSince: &episode}

		a1, _ := f.send("alice", "worker")
		b1, _ := f.send("bob", "worker")
		ctx := context.Background()
		rows, err := f.store.ListWakeOutbox(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		var w1, w2 int64
		for _, r := range rows {
			if r.SourceID == fmt.Sprint(a1.ID) {
				w1 = r.ID
			}
			if r.SourceID == fmt.Sprint(b1.ID) {
				w2 = r.ID
			}
		}
		if ok, err := f.store.ClaimWakeOutbox(ctx, w1, []int64{w2}, base.Add(-2*time.Minute)); err != nil || !ok {
			t.Fatalf("first ClaimWakeOutbox = %v, %v", ok, err)
		}
		if retried, _, err := f.store.FinishOrRetryWakeOutbox(ctx, []int64{w1, w2}, db.WakeOutboxStateFailed, "transient", 3, base.Add(-time.Minute)); err != nil || !retried {
			t.Fatalf("FinishOrRetryWakeOutbox = %v, %v", retried, err)
		}
		// Retry succeeds together; both rows share the retry's attempted_at.
		f.deliverAt(base, "", a1, b1)

		f.tick(base.Add(12 * time.Minute))
		got := f.noTurnNotices()
		if len(got) != 3 {
			t.Fatalf("notices = %+v, want 3 (alice, bob, jarvis)", got)
		}
	})

	t.Run("skips non-stuck and excluded cases", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			state   org.LifecycleState
			since   *time.Time
			receipt string
			age     time.Duration
		}{
			{
				name:  "agent started a turn",
				state: org.StateIdle,
				since: func() *time.Time { v := base.Add(5 * time.Second); return &v }(),
				age:   15 * time.Minute,
			},
			{
				name:  "agent is working",
				state: org.StateWorking,
				since: func() *time.Time { v := base.Add(-20 * time.Minute); return &v }(),
				age:   15 * time.Minute,
			},
			{
				name:  "missing status_since",
				state: org.StateIdle,
				since: nil,
				age:   15 * time.Minute,
			},
			{
				name:    "turn-hook receipt",
				state:   org.StateIdle,
				since:   func() *time.Time { v := base.Add(-20 * time.Minute); return &v }(),
				receipt: db.WakeOutboxTurnHookReceiptPrefix + "claude:Stop",
				age:     15 * time.Minute,
			},
			{
				name:    "remote client receipt",
				state:   org.StateIdle,
				since:   func() *time.Time { v := base.Add(-20 * time.Minute); return &v }(),
				receipt: "omp-client:mac",
				age:     15 * time.Minute,
			},
			{
				name:  "older than 24 hours",
				state: org.StateIdle,
				since: func() *time.Time { v := base.Add(-30 * time.Hour); return &v }(),
				age:   24*time.Hour + time.Minute,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newDeferralNoticeFixtureWith(t, "agent:worker",
					[]replyWakeTestRole{{"alice", "w1:p3"}, {"jarvis", "w1:p5"}},
					"[org]\nheld_wake_watcher = \"jarvis\"\n",
				)
				f.bindWorker()
				f.snapshot.States["worker"] = org.RoleLiveState{State: tc.state, StatusSince: tc.since}
				m, _ := f.send("alice", "worker")
				f.deliverAt(base, tc.receipt, m)
				f.tick(base.Add(tc.age))
				if got := f.noTurnNotices(); len(got) != 0 {
					t.Fatalf("notices = %+v, want none", got)
				}
			})
		}
	})
}
