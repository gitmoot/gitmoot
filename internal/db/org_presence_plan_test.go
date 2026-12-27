package db

import (
	"path/filepath"
	"strings"
	"testing"
)

// The live store holds 143,000 messages from 148 senders. Without the index
// this read took 18 seconds there, with it one millisecond (#1785).
func TestOrgRolePresenceNeverScansMessages(t *testing.T) {
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if rows, err := store.ListOrgRolePresence(t.Context()); err != nil || len(rows) != 0 {
		t.Fatalf("empty store: rows = %+v, err = %v", rows, err)
	}
	for _, query := range []struct {
		sql  string
		args []any
	}{
		{orgRolePresenceSQL + ` GROUP BY role ORDER BY role`, nil},
		{orgRolePresenceSQL + ` WHERE role = ? GROUP BY role`, []any{"jarvis"}},
	} {
		plan := explainQueryPlan(t, store, query.sql, query.args...)
		if strings.Count(plan, "SEARCH messages USING COVERING INDEX idx_messages_sender_id") != 3 || strings.Contains(plan, "SCAN messages") || strings.Contains(plan, "SCAN n") {
			t.Errorf("plan reads whole tables:\n%s", plan)
		}
	}
}
