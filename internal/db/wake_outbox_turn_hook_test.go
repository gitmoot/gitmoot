package db

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func insertTurnHookTestNote(t *testing.T, store *Store, target, body string) int64 {
	t.Helper()
	note, err := store.InsertWorkflowNote(context.Background(), WorkflowNote{
		WorkflowID: "turn-hook/claim", Author: "operator", Body: body, AddressedTarget: target,
	})
	if err != nil {
		t.Fatal(err)
	}
	return note.ID
}

func pendingTurnHookIDs(t *testing.T, store *Store, role string) []int64 {
	t.Helper()
	projection, err := store.ListWakeOutboxObligationsForRole(context.Background(), role, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(projection.AgedAttempted)+len(projection.Blocked) != 0 {
		t.Fatalf("role %s projection has non-pending obligations: %+v", role, projection)
	}
	ids := make([]int64, 0, len(projection.Pending))
	for _, row := range projection.Pending {
		if row.MessageID == 0 || row.TargetRole != role {
			t.Fatalf("pending row %d is not %s's inbox mail: %+v", row.ID, role, row)
		}
		ids = append(ids, row.ID)
	}
	return ids
}

// Two hooks firing together (a PostToolUse racing a Stop, or two sessions bound
// to one role) must split the mail, never both show the same item. Each claim
// runs on its own pooled SQLite connection, as separate hook processes do.
func TestClaimWakeOutboxForTurnHookClaimsEachRowOnceAcrossProcesses(t *testing.T) {
	first, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { first.Close() })
	for range 6 {
		insertTurnHookTestNote(t, first, "deimos", "work")
	}
	ids := pendingTurnHookIDs(t, first, "deimos")
	if len(ids) != 6 {
		t.Fatalf("pending ids = %v, want six", ids)
	}
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	results := make([][]int64, 4)
	var wg sync.WaitGroup
	for index := range results {
		store := first
		wg.Add(1)
		go func() {
			defer wg.Done()
			claimed, err := store.ClaimWakeOutboxForTurnHook(context.Background(), "deimos", ids, "turn-hook:claude:PostToolUse", now)
			if err != nil {
				t.Error(err)
			}
			results[index] = claimed
		}()
	}
	wg.Wait()
	seen := map[int64]int{}
	for _, claimed := range results {
		for _, id := range claimed {
			seen[id]++
		}
	}
	if len(seen) != len(ids) {
		t.Fatalf("claimed %v across both hooks, want all of %v", results, ids)
	}
	for id, count := range seen {
		if count != 1 {
			t.Fatalf("row %d claimed %d times", id, count)
		}
	}
	if again, err := first.ClaimWakeOutboxForTurnHook(context.Background(), "deimos", ids, "turn-hook:claude:Stop", now); err != nil || len(again) != 0 {
		t.Fatalf("re-claim = %v, %v; want nothing", again, err)
	}
	delivered, err := first.ListWakeOutbox(context.Background(), WakeOutboxStateDelivered)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range delivered {
		if entry.LastError != "turn-hook:claude:PostToolUse" || entry.FinishedAt == "" {
			t.Fatalf("delivered row lacks its turn-hook receipt: %+v", entry)
		}
	}
}

func TestClaimWakeOutboxForTurnHookNeverTakesOtherRolesOrAttemptedRows(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	insertTurnHookTestNote(t, store, "deimos", "mine")
	insertTurnHookTestNote(t, store, "deimos", "already with the daemon")
	insertTurnHookTestNote(t, store, "jarvis", "theirs")
	mine := pendingTurnHookIDs(t, store, "deimos")
	theirs := pendingTurnHookIDs(t, store, "jarvis")
	if len(mine) != 2 || len(theirs) != 1 {
		t.Fatalf("mine=%v theirs=%v", mine, theirs)
	}
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	// The daemon's claim is an attempt whose receipt may be unknown; a hook
	// must not turn that uncertain row into a second showing.
	if ok, err := store.ClaimWakeOutbox(ctx, mine[1], nil, now); err != nil || !ok {
		t.Fatalf("daemon claim = %v, %v", ok, err)
	}
	all := append(append([]int64{}, mine...), theirs...)
	claimed, err := store.ClaimWakeOutboxForTurnHook(ctx, "deimos", all, "turn-hook:codex:UserPromptSubmit", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0] != mine[0] {
		t.Fatalf("claimed = %v, want only %d", claimed, mine[0])
	}
	if left := pendingTurnHookIDs(t, store, "jarvis"); len(left) != 1 || left[0] != theirs[0] {
		t.Fatalf("jarvis pending = %v, want untouched %v", left, theirs)
	}
	if _, err := store.ClaimWakeOutboxForTurnHook(ctx, "deimos", mine, "daemon", now); err == nil {
		t.Fatal("claim accepted a receipt without the turn-hook marker")
	}
}

func TestHasPendingInboxWakeOutboxTracksUnclaimedMail(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	if waiting, err := store.HasPendingInboxWakeOutbox(ctx); err != nil || waiting {
		t.Fatalf("empty store waiting = %v, %v", waiting, err)
	}
	insertTurnHookTestNote(t, store, "deimos", "mail")
	if waiting, err := store.HasPendingInboxWakeOutbox(ctx); err != nil || !waiting {
		t.Fatalf("waiting after mail = %v, %v", waiting, err)
	}
	ids := pendingTurnHookIDs(t, store, "deimos")
	if _, err := store.ClaimWakeOutboxForTurnHook(ctx, "deimos", ids, "turn-hook:claude:Stop", time.Now()); err != nil {
		t.Fatal(err)
	}
	if waiting, err := store.HasPendingInboxWakeOutbox(ctx); err != nil || waiting {
		t.Fatalf("waiting after claim = %v, %v", waiting, err)
	}
}

func TestClaimWakeOutboxForTurnHookValidatesHandoffFreshness(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)

	ordinaryNote := insertTurnHookTestNote(t, store, "deimos", "ordinary mail")
	liveRoot, err := store.CreateHandoff(ctx, Message{Sender: "jarvis", Recipient: "deimos", Body: "live handoff"})
	if err != nil {
		t.Fatal(err)
	}
	clocks, err := store.PeerHandoffs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var liveClock HandoffClock
	for _, c := range clocks {
		if c.ID == liveRoot.ID {
			liveClock = c
			break
		}
	}
	if liveClock.ID == 0 {
		t.Fatalf("live handoff clock not found for %d", liveRoot.ID)
	}
	if ok, err := store.QueueHandoffFollowup(ctx, liveClock, now, 2, ""); err != nil || !ok {
		t.Fatalf("QueueHandoffFollowup live = %v, %v", ok, err)
	}

	// Queue a directive handoff reminder for deimos and park the directive so
	// the reminder is stale while its wake_outbox row is still pending.
	dir, _, err := store.InsertReplacingOrgDirective(ctx, WorkflowNote{
		WorkflowID:        "org/directives",
		Author:            "owner",
		Body:              "[org:directive to=deimos from=owner] parked task",
		AddressedTarget:   "deimos",
		AddressedWakeKind: WakeOutboxKindDirective,
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	dirClocks, err := store.DirectiveHandoffs(ctx, []OrgDirectiveObligation{{WorkflowNote: WorkflowNote{ID: dir.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.QueueHandoffFollowup(ctx, dirClocks[dir.ID], now, 2, ""); err != nil || !ok {
		t.Fatalf("QueueHandoffFollowup stale = %v, %v", ok, err)
	}
	if parked, err := store.ParkMalformedOrgDirective(ctx, dir.ID, now); err != nil || !parked {
		t.Fatalf("ParkMalformedOrgDirective = %v, %v", parked, err)
	}

	// Another role's stale directive reminder must remain untouched.
	otherDir, _, err := store.InsertReplacingOrgDirective(ctx, WorkflowNote{
		WorkflowID:        "org/directives",
		Author:            "owner",
		Body:              "[org:directive to=jarvis from=owner] jarvis parked task",
		AddressedTarget:   "jarvis",
		AddressedWakeKind: WakeOutboxKindDirective,
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	otherClocks, err := store.DirectiveHandoffs(ctx, []OrgDirectiveObligation{{WorkflowNote: WorkflowNote{ID: otherDir.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.QueueHandoffFollowup(ctx, otherClocks[otherDir.ID], now, 2, ""); err != nil || !ok {
		t.Fatalf("QueueHandoffFollowup other = %v, %v", ok, err)
	}
	if parked, err := store.ParkMalformedOrgDirective(ctx, otherDir.ID, now); err != nil || !parked {
		t.Fatalf("ParkMalformedOrgDirective other = %v, %v", parked, err)
	}

	deimosProj, err := store.ListWakeOutboxObligationsForRole(ctx, "deimos", now)
	if err != nil {
		t.Fatal(err)
	}
	var ordinaryID, liveReminderID, staleReminderID int64
	for _, row := range deimosProj.Pending {
		switch {
		case row.MessageID == ordinaryNote:
			ordinaryID = row.ID
		case row.MessageKind == "handoff_request" && row.MessageThreadID == liveRoot.ID:
			liveReminderID = row.ID
		case row.MessageKind == "handoff_request" && row.MessageThreadID == dir.ID:
			staleReminderID = row.ID
		}
	}
	if ordinaryID == 0 || liveReminderID == 0 || staleReminderID == 0 {
		t.Fatalf("missing pending rows: ordinary=%d live=%d stale=%d", ordinaryID, liveReminderID, staleReminderID)
	}
	jarvisProj, err := store.ListWakeOutboxObligationsForRole(ctx, "jarvis", now)
	if err != nil {
		t.Fatal(err)
	}
	var otherStaleID int64
	for _, row := range jarvisProj.Pending {
		if row.MessageKind == "handoff_request" && row.MessageThreadID == otherDir.ID {
			otherStaleID = row.ID
		}
	}
	if otherStaleID == 0 {
		t.Fatalf("missing jarvis stale reminder row")
	}

	claimed, err := store.ClaimWakeOutboxForTurnHook(ctx, "deimos", []int64{ordinaryID, liveReminderID, staleReminderID, otherStaleID}, "turn-hook:claude:UserPromptSubmit", now)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(claimed) != fmt.Sprint([]int64{ordinaryID, liveReminderID}) {
		t.Fatalf("claimed = %v, want [%d %d]", claimed, ordinaryID, liveReminderID)
	}
	allRows, err := store.ListWakeOutbox(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]WakeOutboxEntry{}
	for _, entry := range allRows {
		byID[entry.ID] = entry
	}
	if entry := byID[staleReminderID]; entry.State != WakeOutboxStateSuperseded || entry.LastError != "assignment changed before follow-up" {
		t.Fatalf("stale reminder = %+v, want superseded", entry)
	}
	if entry := byID[otherStaleID]; entry.State != WakeOutboxStatePending {
		t.Fatalf("other role stale reminder was modified: %+v", entry)
	}
}
