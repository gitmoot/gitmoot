package db

import (
	"context"
	"errors"
	"testing"
)

// #3079: the caller serves older capacity waiters first by reserving with
// headroom for them; the guarded INSERT must leave that room under both the
// concurrency and the dollar cap, and the refusal names it.
func TestReserveLeavesHeadroomForOlderWaiters(t *testing.T) {
	ctx := context.Background()
	for name, policy := range map[string]ExecBackendCostCap{
		"concurrency cap": capTestPolicy(100, 2),
		"dollar cap":      capTestPolicy(2, 0),
	} {
		t.Run(name, func(t *testing.T) {
			store := openCapTestStore(t)
			if err := store.ReserveExecBackendAttempt(ctx, capTestReservation("job-live", 1), policy); err != nil {
				t.Fatalf("seed live attempt: %v", err)
			}
			behind := capTestReservation("job-behind", 1)
			behind.Headroom = 1
			err := store.ReserveExecBackendAttempt(ctx, behind, policy)
			var refusal *ExecBackendCapRefusal
			if !errors.As(err, &refusal) || refusal.QueuedAhead != 1 {
				t.Fatalf("reservation with headroom 1 for the last slot: err = %v, want a refusal naming 1 waiter ahead", err)
			}
			if err := store.ReserveExecBackendAttempt(ctx, capTestReservation("job-first", 1), policy); err != nil {
				t.Fatalf("reservation with no one ahead refused the last slot: %v", err)
			}
		})
	}
	negative := capTestReservation("job-negative", 1)
	negative.Headroom = -1
	if err := openCapTestStore(t).ReserveExecBackendAttempt(ctx, negative, capTestPolicy(100, 2)); err == nil {
		t.Fatal("negative headroom admitted")
	}
}
