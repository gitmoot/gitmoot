package cli

import (
	"bytes"
	"context"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
)

// #3079: a teardown whose DELETE failed (a provider 502/503) left the attempt
// destroying while the provider still listed the sandbox. The owner is this
// live daemon, so the sandbox was never "reapable", and the row held a cap
// slot until its TTL. The reaper now re-sends the delete for a destroying
// attempt whose exact identity it matched, and settles it on success; a
// running attempt of a live owner is still left alone.
func TestExecBackendLedgerRetriesDeleteOfAListedDestroyingAttempt(t *testing.T) {
	store := openExecBackendLedgerTestStore(t)
	ctx := context.Background()
	stuck := seedRunningExecBackendAttempt(t, store, "job-destroy-failed", "sandbox-stuck", "fence", "boot")
	if changed, err := store.MarkExecBackendAttemptCollecting(ctx, stuck); err != nil || !changed {
		t.Fatalf("mark collecting: changed=%v err=%v", changed, err)
	}
	if changed, err := store.MarkExecBackendAttemptDestroying(ctx, stuck); err != nil || !changed {
		t.Fatalf("mark destroying: changed=%v err=%v", changed, err)
	}
	live := seedRunningExecBackendAttempt(t, store, "job-live", "sandbox-live", "fence", "boot")
	inner := &ledgerTestBackend{report: execbackend.ReapReport{InventoryObserved: true, Inventory: []execbackend.ProviderInstance{
		{ID: "sandbox-stuck", JobID: stuck.JobID, Attempt: 1, LifecycleGeneration: 3, DaemonFencingToken: "fence", BootID: "boot"},
		{ID: "sandbox-live", JobID: live.JobID, Attempt: 1, LifecycleGeneration: 3, DaemonFencingToken: "fence", BootID: "boot"},
	}}}
	var output bytes.Buffer
	backend := newExecBackendLedgerForTest(t, store, inner, &output, "fence", "boot")
	report, err := backend.ReapInventory(ctx)
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(inner.observedIDs) != 1 || inner.observedIDs[0] != "sandbox-stuck" {
		t.Fatalf("deleted %v, want only the destroying attempt's sandbox", inner.observedIDs)
	}
	if len(report.Destroyed) != 1 || report.Destroyed[0] != "sandbox-stuck" {
		t.Fatalf("report destroyed %v, want [sandbox-stuck]", report.Destroyed)
	}
	if state := execBackendAttemptForTest(t, store, stuck).State; state != db.ExecBackendAttemptStateDestroyed {
		t.Fatalf("destroying attempt state = %q after a confirmed delete, want destroyed", state)
	}
	if state := execBackendAttemptForTest(t, store, live).State; state != db.ExecBackendAttemptStateRunning {
		t.Fatalf("live owner's running attempt state = %q, want running", state)
	}
}
