package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// lockedNewDatabase is a database not yet in WAL mode whose write lock another
// connection holds. SQLite then refuses the switch to WAL at once, without its
// busy handler.
func lockedNewDatabase(t *testing.T) (path string, release func()) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "new.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	raw.SetMaxOpenConns(1)
	// The COMMIT in release needs every reader gone. Without a busy timeout one
	// read of the opening store at that moment refuses it, and the lock stays.
	for _, statement := range []string{`PRAGMA busy_timeout=5000`, `CREATE TABLE t(x)`, `BEGIN IMMEDIATE`} {
		if _, err := raw.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	return path, func() {
		if _, err := raw.Exec(`COMMIT`); err != nil {
			t.Errorf("release the lock: %v", err)
		}
	}
}

func TestOpenWaitsWhileANewDatabaseIsLocked(t *testing.T) {
	path, release := lockedNewDatabase(t)
	timer := time.AfterFunc(200*time.Millisecond, release)
	defer timer.Stop()
	store, err := OpenAlreadyMigrated(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
}

// The daemon takes context.DeadlineExceeded for a requested stop and would exit
// without naming the database.
func TestOpenReportsTheLockWhenTheWALSwitchGivesUp(t *testing.T) {
	path, release := lockedNewDatabase(t)
	defer release()
	original := walSwitchBudget
	walSwitchBudget = 100 * time.Millisecond
	t.Cleanup(func() { walSwitchBudget = original })
	_, err := OpenAlreadyMigrated(path)
	if err == nil || !strings.Contains(err.Error(), "SQLITE_BUSY") || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want only SQLite's busy error", err)
	}
}
