package db

import (
	"context"
	"strings"
	"testing"
	"time"
)

// #2913: the obligation read must not scan the whole outbox; it walks the
// partial open-state index, which holds only the ~1K open rows, in the order
// it returns them.
func TestWakeOutboxObligationReadDoesNotScanTheOutbox2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	for _, role := range []string{"", "gitmoot"} {
		query, args := wakeOutboxObligationQuery(time.Now(), role)
		plan := explainPlan(t, store, query, args...)
		if !strings.Contains(plan, "USING INDEX idx_wake_outbox_open") || strings.Contains(plan, "TEMP B-TREE FOR ORDER BY") {
			t.Errorf("role %q: obligation read does not walk the open index in order:\n%s", role, plan)
		}
	}
}

// The open-state term is ANDed onto the obligation predicate, so it may
// exclude only states the definitions call terminal, and it must exclude every
// one of them or the index holds terminal rows the read never wants.
func TestWakeOutboxOpenStateTermExcludesExactlyTheTerminalStates2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	for _, definition := range wakeOutboxStateDefinitions {
		var open bool
		if err := store.db.QueryRowContext(context.Background(),
			`SELECT `+wakeOutboxOpenStateTerm+` FROM (SELECT ? AS state)`, definition.state).Scan(&open); err != nil {
			t.Fatal(err)
		}
		if terminal := definition.interpretation == wakeOutboxStateTerminal; open == terminal {
			t.Errorf("state %q: open term says open=%v, definitions say terminal=%v", definition.state, open, terminal)
		}
	}
}

// #2943 review r1: a full index on state took five other wake_outbox
// statements off better plans. The index must stay partial on the open-state
// term so that no statement without that term can choose it.
func TestWakeOutboxOpenIndexIsPartialOnTheOpenTerm2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	var sql string
	if err := store.db.QueryRowContext(context.Background(),
		`SELECT sql FROM sqlite_master WHERE type = 'index' AND tbl_name = 'wake_outbox' AND name = 'idx_wake_outbox_open'`).Scan(&sql); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "WHERE "+wakeOutboxOpenStateTerm) {
		t.Errorf("idx_wake_outbox_open is not partial on the open-state term:\n%s", sql)
	}
	plan := explainPlan(t, store, `SELECT id, target_role FROM wake_outbox WHERE id > ? AND id <= ? AND state = ?`, 1, 2, WakeOutboxStatePending)
	if strings.Contains(plan, "idx_wake_outbox_open") {
		t.Errorf("a statement without the open-state term chose the open index:\n%s", plan)
	}
}

// #2913: the foreign-boot recovery read runs every 15 seconds and wants the
// few running jobs; it must reach them through the partial running index (a
// scan of that index visits only running rows), not a walk of every job by
// primary key.
func TestForeignBootReadUsesTheRunningIndex2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	plan := explainPlan(t, store, listRunningJobIDsFromForeignBootSQL, "boot")
	if !strings.Contains(plan, "idx_jobs_running_updated_at") {
		t.Errorf("foreign-boot read does not use the running index:\n%s", plan)
	}
}
