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
// slot until its TTL. The reaper now re-sends the delete for this process's
// own destroying attempt whose delete is not in flight, settles it on
// success with its runtime cost, and leaves every other attempt alone: a
// running one, one whose owner's delete is in flight, and another process's.
func TestExecBackendLedgerRetriesAFailedTeardownOfItsOwnAttempt(t *testing.T) {
	store := openExecBackendLedgerTestStore(t)
	ctx := context.Background()
	destroying := func(jobID, sandboxID, fence string) db.ExecBackendAttemptKey {
		t.Helper()
		key := seedRunningExecBackendAttempt(t, store, jobID, sandboxID, fence, "boot")
		if changed, err := store.MarkExecBackendAttemptCollecting(ctx, key); err != nil || !changed {
			t.Fatalf("mark collecting: changed=%v err=%v", changed, err)
		}
		if changed, err := store.MarkExecBackendAttemptDestroying(ctx, key); err != nil || !changed {
			t.Fatalf("mark destroying: changed=%v err=%v", changed, err)
		}
		return key
	}
	failed := destroying("job-delete-failed", "sandbox-failed", "fence")
	inFlight := destroying("job-delete-in-flight", "sandbox-in-flight", "fence")
	foreign := destroying("job-other-process", "sandbox-foreign", "other-fence")
	live := seedRunningExecBackendAttempt(t, store, "job-live", "sandbox-live", "fence", "boot")
	listed := func(id string, key db.ExecBackendAttemptKey, fence string) execbackend.ProviderInstance {
		return execbackend.ProviderInstance{ID: id, JobID: key.JobID, Attempt: 1, LifecycleGeneration: 3, DaemonFencingToken: fence, BootID: "boot"}
	}
	inner := &ledgerTestBackend{report: execbackend.ReapReport{InventoryObserved: true, Inventory: []execbackend.ProviderInstance{
		listed("sandbox-failed", failed, "fence"),
		listed("sandbox-in-flight", inFlight, "fence"),
		listed("sandbox-foreign", foreign, "other-fence"),
		listed("sandbox-live", live, "fence"),
	}}}
	execBackendTeardowns.add(inFlight)
	defer execBackendTeardowns.remove(inFlight)

	var output bytes.Buffer
	backend := newExecBackendLedgerForTest(t, store, inner, &output, "fence", "boot")
	backend.setPerHourUSD(1)
	if _, err := backend.ReapInventory(ctx); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(inner.observedIDs) != 1 || inner.observedIDs[0] != "sandbox-failed" {
		t.Fatalf("deleted %v, want only the failed teardown's sandbox", inner.observedIDs)
	}
	settled := execBackendAttemptForTest(t, store, failed)
	if settled.State != db.ExecBackendAttemptStateDestroyed || settled.CostActualUSD == nil {
		t.Fatalf("retried teardown settled as %q with cost %v, want destroyed with its runtime cost", settled.State, settled.CostActualUSD)
	}
	for key, want := range map[db.ExecBackendAttemptKey]string{
		inFlight: db.ExecBackendAttemptStateDestroying,
		foreign:  db.ExecBackendAttemptStateDestroying,
		live:     db.ExecBackendAttemptStateRunning,
	} {
		if state := execBackendAttemptForTest(t, store, key).State; state != want {
			t.Fatalf("attempt %s state = %q, want %q", key.JobID, state, want)
		}
	}
}

// #3079 r2: the reaper's snapshot of a destroying attempt can be stale by the
// time it reaches the sandbox: the owner's teardown may have deleted it and
// recorded destroyed. The reaper re-reads the row under the teardown marker
// and sends no second DELETE, whose 404 would prove nothing.
func TestExecBackendLedgerSkipsARetryWhoseTeardownFinishedMeanwhile(t *testing.T) {
	store := openExecBackendLedgerTestStore(t)
	ctx := context.Background()
	destroying := func(jobID, sandboxID string) db.ExecBackendAttemptKey {
		t.Helper()
		key := seedRunningExecBackendAttempt(t, store, jobID, sandboxID, "fence", "boot")
		if changed, err := store.MarkExecBackendAttemptCollecting(ctx, key); err != nil || !changed {
			t.Fatalf("mark collecting: changed=%v err=%v", changed, err)
		}
		if changed, err := store.MarkExecBackendAttemptDestroying(ctx, key); err != nil || !changed {
			t.Fatalf("mark destroying: changed=%v err=%v", changed, err)
		}
		return key
	}
	first := destroying("job-first", "sandbox-first")
	stale := destroying("job-stale", "sandbox-stale")
	listed := func(id string, key db.ExecBackendAttemptKey) execbackend.ProviderInstance {
		return execbackend.ProviderInstance{ID: id, JobID: key.JobID, Attempt: 1, LifecycleGeneration: 3, DaemonFencingToken: "fence", BootID: "boot"}
	}
	inner := &ledgerTestBackend{report: execbackend.ReapReport{InventoryObserved: true, Inventory: []execbackend.ProviderInstance{
		listed("sandbox-first", first),
		listed("sandbox-stale", stale),
	}}}
	// The owner of the second attempt finishes its teardown while the reaper
	// deletes the first sandbox.
	inner.onDestroyObserved = func(instance execbackend.ProviderInstance) {
		if instance.ID != "sandbox-first" {
			return
		}
		if changed, err := store.MarkExecBackendAttemptDestroyed(ctx, stale, nil); err != nil || !changed {
			t.Errorf("owner teardown: changed=%v err=%v", changed, err)
		}
	}
	backend := newExecBackendLedgerForTest(t, store, inner, &bytes.Buffer{}, "fence", "boot")
	if _, err := backend.ReapInventory(ctx); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(inner.observedIDs) != 1 || inner.observedIDs[0] != "sandbox-first" {
		t.Fatalf("deleted %v, want only the sandbox whose teardown was still failed", inner.observedIDs)
	}
}
