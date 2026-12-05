package db

import (
	"strings"
	"testing"
	"time"
)

// #2913: the obligation read must not scan the whole outbox. Every state term
// of its OR needs an index, or SQLite falls back to a full table scan.
func TestWakeOutboxObligationReadDoesNotScanTheOutbox2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	for _, role := range []string{"", "gitmoot"} {
		query, args := wakeOutboxObligationQuery(time.Now(), role)
		plan := explainPlan(t, store, query, args...)
		if strings.Contains(plan, "SCAN wake_outbox") {
			t.Errorf("role %q: obligation read scans the outbox:\n%s", role, plan)
		}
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
