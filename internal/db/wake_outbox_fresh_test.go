package db

import (
	"context"
	"maps"
	"testing"
	"time"
)

// The drain loop's fresh check (#2830) reads only the pending rows queued
// since it last looked, by rowid range, and the drain orders its groups by
// whether a pass already claimed a row.
func TestListPendingWakeOutboxRolesReadsOnlyPendingRowsInRange(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	insert := func(target string) int64 {
		if _, err := store.InsertWorkflowNote(ctx, WorkflowNote{
			WorkflowID: "fresh/range", Author: "operator", Body: "note for " + target, AddressedTarget: target,
		}); err != nil {
			t.Fatal(err)
		}
		latest, err := store.LatestWakeOutboxID(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return latest
	}
	before := insert("lane")
	claimed := insert("lane")
	owner := insert("owner")
	if ok, err := store.ClaimWakeOutbox(ctx, claimed, nil, time.Now().UTC()); err != nil || !ok {
		t.Fatalf("claim %d: ok=%v err=%v", claimed, ok, err)
	}

	roles, err := store.ListPendingWakeOutboxRoles(ctx, before, owner)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[int64]string{owner: "owner"}; !maps.Equal(roles, want) {
		t.Fatalf("pending roles after %d through %d = %v, want %v", before, owner, roles, want)
	}
	if roles, err := store.ListPendingWakeOutboxRoles(ctx, owner, owner); err != nil || len(roles) != 0 {
		t.Fatalf("empty range = %v err=%v, want none", roles, err)
	}

	projection, err := store.ListWakeOutboxObligations(ctx, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	attempts := make(map[int64]int)
	for _, row := range append(projection.Pending, projection.AgedAttempted...) {
		attempts[row.ID] = row.AttemptCount
	}
	if want := map[int64]int{before: 0, claimed: 1, owner: 0}; !maps.Equal(attempts, want) {
		t.Fatalf("attempt counts = %v, want %v", attempts, want)
	}
}
