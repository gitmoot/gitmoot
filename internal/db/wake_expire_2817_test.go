package db

import (
	"context"
	"fmt"
	"testing"
)

// #2817: a directive's TTL nudge re-inserts its wake through the directive
// upsert, which revives a delivered row. It must leave an EXPIRED row ended:
// reviving it would make the next drain expire it again and notify the sender
// again, once per nudge, for as long as the recipient stays gone.
func TestDirectiveNudgeDoesNotReviveAnExpiredWake(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	addDirective := func() WorkflowNote {
		note, err := store.InsertWorkflowNote(ctx, WorkflowNote{
			WorkflowID: "phase/expiry", Author: "owner",
			Body:            "[org:directive to=gone from=owner wf=phase/expiry]\nact",
			AddressedTarget: "gone", AddressedWakeKind: WakeOutboxKindDirective,
		})
		if err != nil {
			t.Fatal(err)
		}
		return note
	}
	rowFor := func(note WorkflowNote) WakeOutboxEntry {
		t.Helper()
		rows, err := store.ListWakeOutbox(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.SourceKind == WakeOutboxSourceWorkflowNote && row.SourceID == fmt.Sprint(note.ID) && row.TargetRole == "gone" {
				return row
			}
		}
		t.Fatalf("no wake row for directive %d in %+v", note.ID, rows)
		return WakeOutboxEntry{}
	}
	nudge := func(note WorkflowNote) {
		t.Helper()
		if err := store.InsertWakeOutbox(ctx, WakeOutboxSourceWorkflowNote, fmt.Sprint(note.ID), WakeOutboxKindDirective, []string{"gone"}); err != nil {
			t.Fatal(err)
		}
	}

	expired := addDirective()
	if _, err := store.ExpireUndeliverableWakeOutbox(ctx, []WakeExpiry{{ID: rowFor(expired).ID, Reason: "not delivered for 7 days; gone"}},
		func(string) bool { return true }, func(string, []ExpiredWake) string { return "stopped" }); err != nil {
		t.Fatal(err)
	}
	nudge(expired)
	if row := rowFor(expired); row.State != WakeOutboxStateSuperseded || row.LastError != WakeExpiredReasonPrefix+"not delivered for 7 days; gone" {
		t.Fatalf("expired directive wake after a nudge = %+v, want still superseded with its expiry reason", row)
	}

	// The revive the upsert exists for is untouched: a delivered directive
	// wake still comes back to pending on a nudge.
	delivered := addDirective()
	if _, err := store.db.ExecContext(ctx, `UPDATE wake_outbox SET state = ? WHERE id = ?`, WakeOutboxStateDelivered, rowFor(delivered).ID); err != nil {
		t.Fatal(err)
	}
	nudge(delivered)
	if row := rowFor(delivered); row.State != WakeOutboxStatePending {
		t.Fatalf("delivered directive wake after a nudge = %+v, want pending", row)
	}
}
