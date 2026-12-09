package db

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// #3079: a freed cap slot went to whichever waiting review retried first, so
// a release-blocking review waited 45 minutes while newer ones ran. A
// reservation now leaves room for every older waiter on the same provider
// that is still retrying.
func TestReserveServesOlderCapWaitersFirst(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	activeAfter := now.Add(-2 * time.Minute)

	waiting := func(t *testing.T, store *Store, id, provider string, since, retryAt time.Time) {
		t.Helper()
		payload, err := json.Marshal(map[string]string{
			"remote_cap_wait_provider": provider,
			"remote_cap_wait_since":    since.Format(time.RFC3339Nano),
			"blocker_retry_at":         retryAt.Format(time.RFC3339Nano),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateJob(ctx, Job{ID: id, Agent: "r", Type: "review", State: "queued", Payload: string(payload)}); err != nil {
			t.Fatal(err)
		}
	}
	reservation := func(job string) ExecBackendAttemptReservation {
		r := capTestReservation(job, 1)
		r.QueueActiveAfter = activeAfter
		return r
	}
	// One slot left under each cap: a live attempt holds the other.
	setup := func(t *testing.T, policy ExecBackendCostCap) *Store {
		store := openCapTestStore(t)
		if err := store.ReserveExecBackendAttempt(ctx, capTestReservation("job-live", 1), policy); err != nil {
			t.Fatalf("seed live attempt: %v", err)
		}
		return store
	}
	policies := map[string]ExecBackendCostCap{
		"concurrency cap": capTestPolicy(100, 2),
		"dollar cap":      capTestPolicy(2, 0),
	}
	for name, policy := range policies {
		t.Run(name+": a newcomer leaves the last slot to an older waiter", func(t *testing.T) {
			store := setup(t, policy)
			waiting(t, store, "job-old", "e2b", now.Add(-40*time.Minute), now.Add(20*time.Second))
			if err := store.CreateJob(ctx, Job{ID: "job-new", Agent: "r", Type: "review", State: "running", Payload: "{}"}); err != nil {
				t.Fatal(err)
			}
			err := store.ReserveExecBackendAttempt(ctx, reservation("job-new"), policy)
			var refusal *ExecBackendCapRefusal
			if !errors.As(err, &refusal) || refusal.QueuedAhead != 1 {
				t.Fatalf("newcomer reservation err = %v, want a refusal naming 1 older waiter", err)
			}
			if err := store.ReserveExecBackendAttempt(ctx, reservation("job-old"), policy); err != nil {
				t.Fatalf("oldest waiter refused the free slot: %v", err)
			}
		})
		t.Run(name+": a younger waiter does not hold back an older one", func(t *testing.T) {
			store := setup(t, policy)
			waiting(t, store, "job-old", "e2b", now.Add(-40*time.Minute), now.Add(20*time.Second))
			waiting(t, store, "job-young", "e2b", now.Add(-5*time.Minute), now.Add(20*time.Second))
			if err := store.ReserveExecBackendAttempt(ctx, reservation("job-young"), policy); err == nil {
				t.Fatal("younger waiter took the last slot ahead of the older one")
			}
			if err := store.ReserveExecBackendAttempt(ctx, reservation("job-old"), policy); err != nil {
				t.Fatalf("oldest waiter refused although only younger waiters queue behind it: %v", err)
			}
		})
		t.Run(name+": a waiter that stopped retrying or waits on another provider holds no place", func(t *testing.T) {
			store := setup(t, policy)
			waiting(t, store, "job-stalled", "e2b", now.Add(-3*time.Hour), now.Add(-10*time.Minute))
			waiting(t, store, "job-other", "anysandbox", now.Add(-3*time.Hour), now.Add(20*time.Second))
			if err := store.CreateJob(ctx, Job{ID: "job-bad", Agent: "r", Type: "review", State: "queued", Payload: "not json"}); err != nil {
				t.Fatal(err)
			}
			if err := store.ReserveExecBackendAttempt(ctx, reservation("job-new"), policy); err != nil {
				t.Fatalf("newcomer refused by a stalled, foreign or unreadable waiter: %v", err)
			}
		})
	}
}
