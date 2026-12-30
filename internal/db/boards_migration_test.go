package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// The board migration (#3467) upgrades a populated database through the real
// Open path. While boards are off, neither the upgrade nor the maintenance
// sweep adds a row or touches an existing obligation.
func TestBoardMigrationLeavesExistingObligationsAlone(t *testing.T) {
	ctx := context.Background()
	released := migrationsBefore(t, "CREATE TABLE boards (")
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
	for _, statement := range []string{
		`INSERT INTO workflow_notes(id, workflow_id, author, body) VALUES (1, 'org', 'lead', 'order')`,
		`INSERT INTO messages(id, thread_id, sender, recipient, body) VALUES (1, 1, 'lead', 'ann', 'hello')`,
		`INSERT INTO awaited_facts(waiter_role, subject_kind, subject_key, deadline) VALUES ('ann', 'pr_merged', 'example/widget#1', '2099-01-01T00:00:00Z')`,
		`INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key) VALUES ('directive', '1', 'ann', 'k')`,
	} {
		if _, err := raw.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed previous-schema store: %v\n%s", err, statement)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close previous store: %v", err)
	}

	store, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatalf("upgrade through Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetBoardPolicy(func(context.Context, string) (BoardPolicy, error) { return BoardPolicy{Mode: BoardModeOff}, nil })
	if out, err := store.MaintainBoards(ctx, time.Now()); err != nil || out.RolledBack+out.Expired+out.Purged != 0 {
		t.Fatalf("maintenance while off = %+v, %v", out, err)
	}
	for _, table := range []string{"boards", "board_members", "board_changes", "board_receipts", "board_operations"} {
		var count int
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s after the upgrade: count=%d err=%v, want 0", table, count, err)
		}
	}
	var kept string
	if err := store.db.QueryRowContext(ctx, `SELECT (SELECT body FROM workflow_notes) || '/' || (SELECT body FROM messages) || '/' ||
		(SELECT state FROM awaited_facts) || '/' || (SELECT state FROM wake_outbox)`).Scan(&kept); err != nil || kept != "order/hello/waiting/pending" {
		t.Fatalf("obligations after the upgrade = %q, %v", kept, err)
	}
}
