package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// The deferral-notice migration (#2574) upgrades a database at the previous
// schema through the real Open path, leaves existing rows un-noticed, and the
// upgraded column makes the sender notice exactly-once per wake row.
func TestMessageDeferralNoticeMigrationUpgradesThroughOpen(t *testing.T) {
	ctx := context.Background()
	released := migrationsBefore(t, "ADD COLUMN deferral_notice_at")
	path := filepath.Join(t.TempDir(), "previous.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	previous := &Store{db: raw}
	for version, migration := range released {
		if err := previous.applyMigration(ctx, version+1, migration); err != nil {
			t.Fatalf("applyMigration(%d): %v", version+1, err)
		}
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO wake_outbox (source_kind, source_id, target_role, coalesce_key) VALUES ('workflow_note', '999', 'worker', 'reply:worker')`); err != nil {
		t.Fatalf("seed previous wake row: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close previous store: %v", err)
	}

	store, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatalf("upgrade through Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var seeded string
	if err := store.db.QueryRowContext(ctx, `SELECT deferral_notice_at FROM wake_outbox WHERE source_id = '999'`).Scan(&seeded); err != nil || seeded != "" {
		t.Fatalf("existing row after upgrade: deferral_notice_at=%q err=%v, want un-noticed", seeded, err)
	}

	message, err := store.CreateMessage(ctx, Message{Sender: "owner", Recipient: "worker", Body: "please rebase"})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	var wakeID int64
	if err := store.db.QueryRowContext(ctx, `SELECT id FROM wake_outbox WHERE source_kind = 'workflow_note' AND source_id = ? AND target_role = 'worker'`, message.ID).Scan(&wakeID); err != nil {
		t.Fatalf("message wake row: %v", err)
	}
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	if sent, err := store.SendMessageDeferralNotice(ctx, MessageDeferralNotice{WakeID: wakeID, Sender: "intruder", Body: "notice"}, now); err != nil || sent {
		t.Fatalf("notice to a non-sender = %v, %v; want nothing sent", sent, err)
	}
	if sent, err := store.SendMessageDeferralNotice(ctx, MessageDeferralNotice{WakeID: wakeID, Sender: "owner", Body: "notice"}, now); err != nil || !sent {
		t.Fatalf("first notice = %v, %v; want sent", sent, err)
	}
	if sent, err := store.SendMessageDeferralNotice(ctx, MessageDeferralNotice{WakeID: wakeID, Sender: "owner", Body: "notice"}, now.Add(time.Minute)); err != nil || sent {
		t.Fatalf("second notice = %v, %v; want nothing sent", sent, err)
	}
	inbox, err := store.ListMessages(ctx, "owner", 0, 10)
	if err != nil || len(inbox) != 1 || inbox[0].Sender != MessageSystemSender || inbox[0].Body != "notice" {
		t.Fatalf("owner inbox = %+v, %v; want the one system notice", inbox, err)
	}
	var stamped string
	if err := store.db.QueryRowContext(ctx, `SELECT deferral_notice_at FROM wake_outbox WHERE id = ?`, wakeID).Scan(&stamped); err != nil || stamped != now.Format(time.RFC3339Nano) {
		t.Fatalf("deferral_notice_at = %q, %v; want %q", stamped, err, now.Format(time.RFC3339Nano))
	}
}

func TestMessageNoTurnNoticeMigrationAndQueryPlan(t *testing.T) {
	ctx := context.Background()
	released := migrationsBefore(t, "ADD COLUMN no_turn_notice_at")
	path := filepath.Join(t.TempDir(), "previous.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	previous := &Store{db: raw}
	for version, migration := range released {
		if err := previous.applyMigration(ctx, version+1, migration); err != nil {
			t.Fatalf("applyMigration(%d): %v", version+1, err)
		}
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO wake_outbox (source_kind, source_id, target_role, coalesce_key, state, attempted_at) VALUES ('workflow_note', '999', 'worker', 'reply:worker', 'delivered', '2026-12-26T10:00:00.000000000Z')`); err != nil {
		t.Fatalf("seed previous wake row: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close previous store: %v", err)
	}

	store, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatalf("upgrade through Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var seeded string
	if err := store.db.QueryRowContext(ctx, `SELECT no_turn_notice_at FROM wake_outbox WHERE source_id = '999'`).Scan(&seeded); err != nil || seeded != "" {
		t.Fatalf("existing row after upgrade: no_turn_notice_at=%q err=%v, want empty", seeded, err)
	}

	// Verify every no-turn query uses its partial index, never a full scan.
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	plan := explainPlan(t, store, listRecentDeliveredPaneWakesSQL,
		base.Add(-24*time.Hour).Format(BlockedEpisodeTimeLayout),
		base.Add(-10*time.Minute).Format(BlockedEpisodeTimeLayout))
	if !strings.Contains(plan, "USING INDEX idx_wake_outbox_delivered_attempted") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("listRecentDeliveredPaneWakesSQL plan does not walk partial index:\n%s", plan)
	}
	epPlan := explainPlan(t, store, listNoTurnEpisodeWakeIDsSQL, "worker", base.Format(BlockedEpisodeTimeLayout))
	if !strings.Contains(epPlan, "idx_wake_outbox_no_turn_episode") || strings.Contains(epPlan, "SCAN ") {
		t.Fatalf("listNoTurnEpisodeWakeIDsSQL plan does not use episode index:\n%s", epPlan)
	}
	carriedPlan := explainPlan(t, store, listCarriedMessagesSQL, 1)
	if !strings.Contains(carriedPlan, "idx_wake_outbox_coalesced_into") ||
		!strings.Contains(carriedPlan, "SEARCH m USING INDEX idx_messages_source (source_kind=? AND source_id=? AND recipient=?)") ||
		strings.Contains(carriedPlan, "SCAN wake_outbox") {
		t.Fatalf("listCarriedMessagesSQL plan does not use coalesced_into + full idx_messages_source key:\n%s", carriedPlan)
	}
	stampCarriedPlan := explainPlan(t, store, stampCarriedNoTurnNoticeSQL, 1, base.Format(BlockedEpisodeTimeLayout), 1)
	if !strings.Contains(stampCarriedPlan, "idx_wake_outbox_coalesced_into") ||
		strings.Contains(stampCarriedPlan, "SCAN wake_outbox") {
		t.Fatalf("stampCarriedNoTurnNoticeSQL plan does not use coalesced_into index:\n%s", stampCarriedPlan)
	}
	sentPlan := explainPlan(t, store, roleSentMessageSinceSQL, "worker")
	if !strings.Contains(sentPlan, "idx_messages_sender_id") ||
		!strings.Contains(sentPlan, "SEARCH n USING INTEGER PRIMARY KEY") ||
		strings.Contains(sentPlan, "TEMP B-TREE") ||
		strings.Contains(sentPlan, "SCAN ") {
		t.Fatalf("roleSentMessageSinceSQL plan does not use idx_messages_sender_id + PK search:\n%s", sentPlan)
	}

	// Atomicity and coalesced rows: two messages coalesced into one delivered
	// survivor. First call fails on empty watcher body and must roll back BOTH
	// the marker and the sender notice; second call commits both notices and
	// marks both messages' GetMessage view with NoTurnObserved.
	m1, err := store.CreateMessage(ctx, Message{Sender: "alice", Recipient: "worker", Body: "first"})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := store.CreateMessage(ctx, Message{Sender: "bob", Recipient: "worker", Body: "second"})
	if err != nil {
		t.Fatal(err)
	}
	var w1, w2 int64
	if err := store.db.QueryRowContext(ctx, `SELECT id FROM wake_outbox WHERE source_id = ? AND target_role = 'worker'`, m1.ID).Scan(&w1); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT id FROM wake_outbox WHERE source_id = ? AND target_role = 'worker'`, m2.ID).Scan(&w2); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.ClaimWakeOutbox(ctx, w1, []int64{w2}, base); err != nil || !ok {
		t.Fatalf("ClaimWakeOutbox = %v, %v", ok, err)
	}
	if err := store.FinishWakeOutbox(ctx, []int64{w1, w2}, WakeOutboxStateDelivered, "", base.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	episode := base.Add(-30 * time.Minute)
	reg := func(role string) bool { return role == "alice" || role == "bob" || role == "jarvis" }
	wakes := []DeliveredPaneWake{{ID: w1, TargetRole: "worker", AttemptedAt: base}}
	if err := store.SendMessageNoTurnNotice(ctx, MessageNoTurnNotice{
		TargetRole: "worker", Episode: episode, Wakes: wakes, Registered: reg, Watcher: "jarvis",
		SenderBody:  func([]int64, time.Time) string { return "sender notice" },
		WatcherBody: func([]string, []int64, time.Time) string { return "" },
	}); err == nil {
		t.Fatal("expected error on empty watcher body")
	}
	// Rollback check: neither sender got a notice and wake row stayed unstamped.
	for _, who := range []string{"alice", "bob", "jarvis"} {
		if inbox, err := store.ListMessages(ctx, who, 0, 10); err != nil || len(inbox) != 0 {
			t.Fatalf("%s inbox after rollback = %+v, %v; want empty", who, inbox, err)
		}
	}
	for _, id := range []int64{w1, w2} {
		var marker string
		if err := store.db.QueryRowContext(ctx, `SELECT no_turn_notice_at FROM wake_outbox WHERE id = ?`, id).Scan(&marker); err != nil || marker != "" {
			t.Fatalf("wake %d no_turn_notice_at after rollback = %q, %v; want empty", id, marker, err)
		}
	}

	if err := store.SendMessageNoTurnNotice(ctx, MessageNoTurnNotice{
		TargetRole: "worker", Episode: episode, Wakes: wakes, Registered: reg, Watcher: "jarvis",
		SenderBody: func(ids []int64, _ time.Time) string { return "no-turn notice" },
		WatcherBody: func(senders []string, ids []int64, _ time.Time) string {
			return "watcher for " + strings.Join(senders, ",")
		},
	}); err != nil {
		t.Fatal(err)
	}
	wantStamp := episode.UTC().Format(BlockedEpisodeTimeLayout)
	for _, id := range []int64{w1, w2} {
		var marker string
		if err := store.db.QueryRowContext(ctx, `SELECT no_turn_notice_at FROM wake_outbox WHERE id = ?`, id).Scan(&marker); err != nil || marker != wantStamp {
			t.Fatalf("wake %d no_turn_notice_at after commit = %q, %v; want %q", id, marker, err, wantStamp)
		}
	}
	for _, who := range []string{"alice", "bob", "jarvis"} {
		inbox, err := store.ListMessages(ctx, who, 0, 10)
		if err != nil || len(inbox) != 1 || inbox[0].Sender != MessageSystemSender {
			t.Fatalf("%s inbox = %+v, %v; want 1 system notice", who, inbox, err)
		}
	}
	for _, id := range []int64{m1.ID, m2.ID} {
		got, err := store.GetMessage(ctx, id, "worker")
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "submitted" || !got.NoTurnObserved {
			t.Fatalf("GetMessage(%d) = status=%q noTurn=%v, want submitted + true", id, got.Status, got.NoTurnObserved)
		}
	}
}
