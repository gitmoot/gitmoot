package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestListWakeOutboxObligationsScopesDirectiveReceiptsToWorkflow(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	addDirective := func(workflowID string) WorkflowNote {
		note, err := store.InsertWorkflowNote(ctx, WorkflowNote{
			WorkflowID:        workflowID,
			Author:            "owner",
			Body:              "[org:directive to=worker from=owner wf=" + workflowID + "]\nact",
			AddressedTarget:   "worker",
			AddressedWakeKind: WakeOutboxKindDirective,
		})
		if err != nil {
			t.Fatal(err)
		}
		return note
	}
	addReceipt := func(workflowID, kind string, directiveID int64) {
		if _, err := store.InsertWorkflowNote(ctx, WorkflowNote{
			WorkflowID: workflowID,
			Author:     "worker",
			Body:       fmt.Sprintf("[org:directive-%s id=%d by=worker]", kind, directiveID),
		}); err != nil {
			t.Fatal(err)
		}
	}

	unread := addDirective("phase/main")
	crossWorkflow := addDirective("phase/main")
	acknowledged := addDirective("phase/main")
	terminated := addDirective("phase/main")
	addReceipt("phase/other", "done", crossWorkflow.ID)
	addReceipt("phase/main", "ack", acknowledged.ID)
	addReceipt("phase/main", "done", terminated.ID)

	obligations, err := store.ListWakeOutboxObligations(ctx, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[int64]string, len(obligations.Pending))
	for _, obligation := range obligations.Pending {
		sourceID, err := strconv.ParseInt(obligation.SourceID, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		got[sourceID] = obligation.DirectivePhase
	}
	want := map[int64]string{
		unread.ID:        WakeOutboxDirectivePhaseAcknowledgment,
		crossWorkflow.ID: WakeOutboxDirectivePhaseAcknowledgment,
		acknowledged.ID:  WakeOutboxDirectivePhaseCompletion,
		terminated.ID:    WakeOutboxDirectivePhaseTerminal,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("directive phases = %v, want %v", got, want)
	}
}

// #2470. The indexed marker lookup must match exactly the original prefix test:
// an id that merely starts with the directive's id is not its marker, the
// `delivered` spelling counts, and a marker note longer than the 64-character
// indexed prefix is still found.
func TestListWakeOutboxObligationsMatchesMarkerBoundariesExactly(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	addNote := func(author, body string) WorkflowNote {
		t.Helper()
		note, err := store.InsertWorkflowNote(ctx, WorkflowNote{WorkflowID: "phase/markers", Author: author, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		return note
	}
	addDirective := func() WorkflowNote {
		t.Helper()
		note, err := store.InsertWorkflowNote(ctx, WorkflowNote{
			WorkflowID: "phase/markers", Author: "owner",
			Body:            "[org:directive to=worker from=owner wf=phase/markers]\nact",
			AddressedTarget: "worker", AddressedWakeKind: WakeOutboxKindDirective,
		})
		if err != nil {
			t.Fatal(err)
		}
		return note
	}
	idPrefixOnly := addDirective()
	delivered := addDirective()
	longDone := addDirective()
	addNote("worker", fmt.Sprintf("[org:directive-ack id=%d0 by=worker]", idPrefixOnly.ID))
	addNote("worker", fmt.Sprintf("[org:directive-done id=%d9 by=worker]", idPrefixOnly.ID))
	addNote("worker", fmt.Sprintf("[org:directive-ack id=%d] no space after the id", idPrefixOnly.ID))
	addNote("daemon", fmt.Sprintf("[org:directive-delivered id=%d by=daemon]", delivered.ID))
	addNote("worker", fmt.Sprintf("[org:directive-done id=%d by=worker %s]", longDone.ID, strings.Repeat("x", 200)))

	obligations, err := store.ListWakeOutboxObligations(ctx, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]string{}
	for _, obligation := range obligations.Pending {
		sourceID, err := strconv.ParseInt(obligation.SourceID, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		got[sourceID] = obligation.DirectivePhase
	}
	want := map[int64]string{
		idPrefixOnly.ID: WakeOutboxDirectivePhaseAcknowledgment,
		delivered.ID:    WakeOutboxDirectivePhaseCompletion,
		longDone.ID:     WakeOutboxDirectivePhaseTerminal,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("directive phases = %v, want %v", got, want)
	}
}

// #2478 review: source_id is free text. A marker prefix longer than the
// 64-character indexed range must still match exactly as before; the range
// alone would compare it greater than every indexed value and miss it.
func TestListWakeOutboxObligationsMatchesMarkersLongerThanTheIndexedPrefix(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	directive, err := store.InsertWorkflowNote(ctx, WorkflowNote{
		WorkflowID: "phase/long", Author: "owner",
		Body: "[org:directive to=worker from=owner wf=phase/long]\nact",
	})
	if err != nil {
		t.Fatal(err)
	}
	// CAST(source_id AS INTEGER) still resolves the directive; the trailing
	// text makes `[org:directive-done id=<source_id> ` 70+ characters long.
	sourceID := fmt.Sprintf("%d%s", directive.ID, strings.Repeat("x", 50))
	if _, err := store.InsertWorkflowNote(ctx, WorkflowNote{
		WorkflowID: "phase/long", Author: "worker",
		Body: "[org:directive-done id=" + sourceID + " by=worker]",
	}); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Format(BlockedEpisodeTimeLayout)
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key, state,
	attempt_count, created_at, updated_at)
VALUES ('workflow_note', ?, 'worker', 'directive:worker', 'pending', 0, ?, ?)`, sourceID, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	obligations, err := store.ListWakeOutboxObligations(ctx, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(obligations.Pending) != 1 || obligations.Pending[0].DirectivePhase != WakeOutboxDirectivePhaseTerminal {
		t.Fatalf("pending obligations = %+v, want one terminal directive", obligations.Pending)
	}
}

func TestWakeOutboxEntryStateRemainsSerializable(t *testing.T) {
	encoded, err := json.Marshal(WakeOutboxEntry{State: WakeOutboxStatePending})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"state":"pending"`) {
		t.Fatalf("encoded wake outbox entry = %s, want serialized state", encoded)
	}
	var decoded WakeOutboxEntry
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.State != WakeOutboxStatePending {
		t.Fatalf("decoded state = %q, want %q", decoded.State, WakeOutboxStatePending)
	}
}

func TestListWakeOutboxObligationsClassifiesAllStates(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	attemptedBefore := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	states := []struct {
		state       string
		attemptedAt any
	}{
		{WakeOutboxStatePending, nil},
		{WakeOutboxStateAttempted, attemptedBefore.Add(-time.Minute).Format(BlockedEpisodeTimeLayout)},
		{WakeOutboxStateDelivered, nil},
		{WakeOutboxStateStalled, nil},
		{WakeOutboxStateFailed, nil},
		{WakeOutboxStateDeliveryUnknown, nil},
	}
	for index, state := range states {
		if _, err := store.db.ExecContext(ctx, `
INSERT INTO wake_outbox(
	source_kind, source_id, target_role, coalesce_key, state, attempted_at
) VALUES ('test', ?, 'owner', 'reply:owner', ?, ?)`,
			strconv.Itoa(index), state.state, state.attemptedAt,
		); err != nil {
			t.Fatal(err)
		}
	}

	obligations, err := store.ListWakeOutboxObligations(ctx, attemptedBefore)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for range obligations.Pending {
		got = append(got, WakeOutboxStatePending)
	}
	for range obligations.AgedAttempted {
		got = append(got, WakeOutboxStateAttempted)
	}
	want := []string{WakeOutboxStatePending, WakeOutboxStateAttempted}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("obligation states = %v, want %v", got, want)
	}
}

func TestAddressedWorkflowNoteWritesOutboxThroughEveryInsertEntryPoint(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	var noteIDs []int64
	first, err := store.InsertWorkflowNote(ctx, WorkflowNote{
		WorkflowID: "wake/simple", Author: "operator", Body: "simple",
		AddressedTarget: "OWNER",
	})
	if err != nil {
		t.Fatal(err)
	}
	noteIDs = append(noteIDs, first.ID)

	second, err := store.InsertWorkflowNoteWithMeta(ctx, WorkflowNote{
		WorkflowID: "wake/meta", Author: "operator", Body: "meta",
		AddressedTarget: "owner",
	}, WorkflowMeta{Summary: "summary", SummarySet: true})
	if err != nil {
		t.Fatal(err)
	}
	noteIDs = append(noteIDs, second.ID)

	outbox, err := store.ListWakeOutbox(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(outbox) != 2 {
		t.Fatalf("outbox rows = %+v, want two", outbox)
	}
	for index, entry := range outbox {
		if entry.SourceKind != WakeOutboxSourceWorkflowNote ||
			entry.SourceID != strconv.FormatInt(noteIDs[index], 10) ||
			entry.TargetRole != "owner" ||
			entry.CoalesceKey != WakeOutboxReplyCoalescePrefix+"owner" ||
			entry.State != WakeOutboxStatePending ||
			entry.AttemptCount != 0 || entry.AttemptedAt != "" || entry.FinishedAt != "" {
			t.Fatalf("outbox[%d] = %+v", index, entry)
		}
	}
}

func TestAddressedWorkflowNoteAndOutboxAreAtomic(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	if _, err := store.db.ExecContext(ctx, `
CREATE TRIGGER reject_wake_outbox
BEFORE INSERT ON wake_outbox
BEGIN
	SELECT RAISE(ABORT, 'forced wake outbox failure');
END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertWorkflowNote(ctx, WorkflowNote{
		WorkflowID: "wake/atomic", Author: "operator", Body: "must roll back",
		AddressedTarget: "owner",
	}); err == nil {
		t.Fatal("InsertWorkflowNote unexpectedly succeeded")
	}
	for _, table := range []string{"workflow_notes", "wake_outbox"} {
		var count int
		if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s count = %d after failed transaction, want zero", table, count)
		}
	}
}

func TestWakeOutboxClaimAndFinishStatesAreQueryable(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	note, err := store.InsertWorkflowNote(ctx, WorkflowNote{
		WorkflowID: "wake/state", Author: "operator", Body: "state",
		AddressedTarget: "owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := store.ListWakeOutbox(ctx, WakeOutboxStatePending)
	if err != nil || len(pending) != 1 || pending[0].SourceID != fmt.Sprint(note.ID) {
		t.Fatalf("pending = %+v, err=%v", pending, err)
	}
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	claimed, err := store.ClaimWakeOutbox(ctx, pending[0].ID, nil, now)
	if err != nil || !claimed {
		t.Fatalf("ClaimWakeOutbox = %v, %v", claimed, err)
	}
	attempted, err := store.ListWakeOutbox(ctx, WakeOutboxStateAttempted)
	if err != nil || len(attempted) != 1 || attempted[0].AttemptCount != 1 || attempted[0].AttemptedAt == "" {
		t.Fatalf("attempted = %+v, err=%v", attempted, err)
	}
	if err := store.FinishWakeOutbox(ctx, []int64{pending[0].ID}, WakeOutboxStateDelivered, "", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	delivered, err := store.ListWakeOutbox(ctx, WakeOutboxStateDelivered)
	if err != nil || len(delivered) != 1 || delivered[0].FinishedAt == "" {
		t.Fatalf("delivered = %+v, err=%v", delivered, err)
	}
}

func TestExpireAgedWakeOutboxRecordsDeliveryUnknownWithoutRetry(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	if _, err := store.InsertWorkflowNote(ctx, WorkflowNote{
		WorkflowID: "wake/unknown", Author: "operator", Body: "unknown",
		AddressedTarget: "owner",
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := store.ListWakeOutbox(ctx, WakeOutboxStatePending)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, err=%v", pending, err)
	}
	attemptedAt := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	claimed, err := store.ClaimWakeOutbox(ctx, pending[0].ID, nil, attemptedAt)
	if err != nil || !claimed {
		t.Fatalf("claim = %v, err=%v", claimed, err)
	}

	obligations, err := store.ListWakeOutboxObligations(ctx, attemptedAt)
	if err != nil || len(obligations.Pending) != 0 || len(obligations.AgedAttempted) != 1 {
		t.Fatalf("obligations = %+v, err=%v", obligations, err)
	}
	expired, err := store.ExpireAgedWakeOutbox(ctx, attemptedAt, attemptedAt.Add(time.Minute))
	if err != nil || len(expired) != 1 || expired[0].ID != pending[0].ID {
		t.Fatalf("expired = %+v, err=%v", expired, err)
	}
	unknown, err := store.ListWakeOutbox(ctx, WakeOutboxStateDeliveryUnknown)
	if err != nil || len(unknown) != 1 ||
		unknown[0].AttemptCount != 1 ||
		unknown[0].FinishedAt == "" ||
		!strings.Contains(unknown[0].LastError, "not retried") {
		t.Fatalf("delivery unknown = %+v, err=%v", unknown, err)
	}
	events, err := store.ListJobEvents(ctx, fmt.Sprintf("wake-outbox:%d", pending[0].ID))
	if err != nil || len(events) != 1 ||
		events[0].Kind != WakeOutboxDeliveryUnknownEventKind ||
		!strings.Contains(events[0].Message, "policy=expire_without_retry") {
		t.Fatalf("delivery unknown events = %+v, err=%v", events, err)
	}
	obligations, err = store.ListWakeOutboxObligations(ctx, attemptedAt.Add(time.Hour))
	if err != nil || len(obligations.Pending) != 0 || len(obligations.AgedAttempted) != 0 || obligations.Len() != 1 {
		t.Fatalf("obligations after expiry = %+v, err=%v", obligations, err)
	}
	expired, err = store.ExpireAgedWakeOutbox(ctx, attemptedAt.Add(time.Hour), attemptedAt.Add(2*time.Hour))
	if err != nil || len(expired) != 0 {
		t.Fatalf("second expiry = %+v, err=%v", expired, err)
	}
	events, err = store.ListJobEvents(ctx, fmt.Sprintf("wake-outbox:%d", pending[0].ID))
	if err != nil || len(events) != 1 {
		t.Fatalf("events after second expiry = %+v, err=%v", events, err)
	}
}

// TestExpireAgedWakeOutboxKeepsACoalescedBatchOneObligation covers the sibling
// seam of FinishWakeOutbox. #1982 moved the coalescing collapse from claim time
// to outcome time so a retry could re-coalesce, which left a whole batch
// `attempted` until its outcome. This function is the OTHER writer of a
// terminal wake state, and it did not learn that: a crashed batch aged out as
// N independent `delivery_unknown` rows, so one undelivered wake counted as N
// unproven obligations and the record that they were a single wake was lost.
//
// The surviving row carries the unknown outcome, because the wake was ITS wake;
// the rest are superseded into it, which is the same accounting a delivered or
// failed batch already uses.
func TestExpireAgedWakeOutboxKeepsACoalescedBatchOneObligation(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	for index := range 3 {
		if _, err := store.InsertWorkflowNote(ctx, WorkflowNote{
			WorkflowID: "wake/aged-batch", Author: "operator",
			Body: fmt.Sprint(index), AddressedTarget: "owner",
		}); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := store.ListWakeOutbox(ctx, WakeOutboxStatePending)
	if err != nil || len(pending) != 3 {
		t.Fatalf("pending = %+v, err=%v", pending, err)
	}
	attemptedAt := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	surviving := pending[0].ID
	coalesced := []int64{pending[1].ID, pending[2].ID}
	claimed, err := store.ClaimWakeOutbox(ctx, surviving, coalesced, attemptedAt)
	if err != nil || !claimed {
		t.Fatalf("claim = %v, err=%v", claimed, err)
	}

	// The process dies before recording an outcome, so the sweep ages the batch.
	expired, err := store.ExpireAgedWakeOutbox(ctx, attemptedAt, attemptedAt.Add(time.Minute))
	if err != nil || len(expired) != 3 {
		t.Fatalf("expired = %+v, err=%v, want the whole claimed batch", expired, err)
	}
	unknown, err := store.ListWakeOutbox(ctx, WakeOutboxStateDeliveryUnknown)
	if err != nil || len(unknown) != 1 || unknown[0].ID != surviving {
		t.Fatalf("delivery unknown = %+v, err=%v, want only the surviving row", unknown, err)
	}
	if !strings.Contains(unknown[0].LastError, "not retried") || unknown[0].FinishedAt == "" {
		t.Fatalf("surviving row = %+v, want the unknown-outcome cause and a finish stamp", unknown[0])
	}
	superseded, err := store.ListWakeOutbox(ctx, WakeOutboxStateSuperseded)
	if err != nil || len(superseded) != 2 {
		t.Fatalf("superseded = %+v, err=%v, want the two collapsed rows", superseded, err)
	}
	for _, row := range superseded {
		if row.LastError != WakeOutboxCoalescedDetail(surviving) {
			t.Fatalf("collapsed row %d last_error = %q, want the surviving row named", row.ID, row.LastError)
		}
		if row.FinishedAt == "" {
			t.Fatalf("collapsed row %d has no finish stamp: %+v", row.ID, row)
		}
	}
	// One undelivered wake produces ONE audit event, on the row that carried it.
	events, err := store.ListJobEvents(ctx, fmt.Sprintf("wake-outbox:%d", surviving))
	if err != nil || len(events) != 1 || events[0].Kind != WakeOutboxDeliveryUnknownEventKind {
		t.Fatalf("surviving row events = %+v, err=%v", events, err)
	}
	for _, id := range coalesced {
		collapsedEvents, err := store.ListJobEvents(ctx, fmt.Sprintf("wake-outbox:%d", id))
		if err != nil || len(collapsedEvents) != 0 {
			t.Fatalf("collapsed row %d events = %+v, err=%v, want none", id, collapsedEvents, err)
		}
	}
	// The sweep must still be idempotent for the whole batch.
	expired, err = store.ExpireAgedWakeOutbox(ctx, attemptedAt.Add(time.Hour), attemptedAt.Add(2*time.Hour))
	if err != nil || len(expired) != 0 {
		t.Fatalf("second expiry = %+v, err=%v", expired, err)
	}
}

func TestWakeOutboxSupersededMigrationPreservesRowsAndScopesTerminalMarkers(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gitmoot.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	preMigration := &Store{db: raw}
	for version, migration := range migrationsBefore(
		t,
		"ALTER TABLE wake_outbox RENAME TO wake_outbox_before_superseded",
	) {
		if err := preMigration.applyMigration(ctx, version+1, migration); err != nil {
			t.Fatalf("applyMigration(%d): %v", version+1, err)
		}
	}
	// Seed only columns present at this point in the migration history.
	addNote := func(workflowID, author, body string) WorkflowNote {
		t.Helper()
		var note WorkflowNote
		if err := raw.QueryRowContext(ctx, `INSERT INTO workflow_notes(workflow_id, author, body)
			VALUES (?, ?, ?) RETURNING id`, workflowID, author, body).Scan(&note.ID); err != nil {
			t.Fatal(err)
		}
		return note
	}
	addDirective := func(workflowID string) WorkflowNote {
		return addNote(workflowID, "owner", "[org:directive to=worker from=owner wf="+workflowID+"]\nact")
	}
	addReceipt := func(workflowID, kind string, directiveID int64) {
		addNote(workflowID, "worker", fmt.Sprintf("[org:directive-%s id=%d by=worker]", kind, directiveID))
	}

	terminalPending := addDirective("migration/main")
	crossWorkflow := addDirective("migration/main")
	acknowledged := addDirective("migration/main")
	terminalAttempted := addDirective("migration/main")
	addReceipt("migration/main", "done", terminalPending.ID)
	addReceipt("migration/other", "done", crossWorkflow.ID)
	addReceipt("migration/main", "ack", acknowledged.ID)
	addReceipt("migration/main", "cancel", terminalAttempted.ID)

	type fixture struct {
		id           int64
		sourceKind   string
		sourceID     string
		coalesceKey  string
		state        string
		attemptCount int
		lastError    string
		createdAt    string
		attemptedAt  any
		finishedAt   any
		updatedAt    string
	}
	fixtures := []fixture{
		{101, WakeOutboxSourceWorkflowNote, strconv.FormatInt(terminalPending.ID, 10), "directive:worker", WakeOutboxStatePending, 0, "", "2026-08-30T01:00:00.000Z", nil, nil, "2026-08-30T01:00:01.000Z"},
		{102, WakeOutboxSourceWorkflowNote, strconv.FormatInt(crossWorkflow.ID, 10), "directive:worker", WakeOutboxStatePending, 1, "cross-workflow-control", "2026-08-30T02:00:00.000Z", nil, nil, "2026-08-30T02:00:01.000Z"},
		{103, WakeOutboxSourceWorkflowNote, strconv.FormatInt(acknowledged.ID, 10), "directive:worker", WakeOutboxStatePending, 2, "completion-control", "2026-08-30T03:00:00.000Z", nil, nil, "2026-08-30T03:00:01.000Z"},
		{104, WakeOutboxSourceWorkflowNote, strconv.FormatInt(terminalAttempted.ID, 10), "directive:worker", WakeOutboxStateAttempted, 3, "attempted-control", "2026-08-30T04:00:00.000Z", "2026-08-30T04:00:02.000Z", nil, "2026-08-30T04:00:03.000Z"},
		{105, WakeOutboxSourceWorkflowNote, "generic", "reply:worker", WakeOutboxStateDelivered, 4, "generic-control", "2026-08-30T05:00:00.000Z", "2026-08-30T05:00:02.000Z", "2026-08-30T05:00:03.000Z", "2026-08-30T05:00:04.000Z"},
	}
	for _, row := range fixtures {
		if _, err := raw.ExecContext(ctx, `
INSERT INTO wake_outbox(
	id, source_kind, source_id, target_role, coalesce_key, state,
	attempt_count, last_error, created_at, attempted_at, finished_at, updated_at
) VALUES (?, ?, ?, 'worker', ?, ?, ?, ?, ?, ?, ?, ?)`,
			row.id, row.sourceKind, row.sourceID, row.coalesceKey, row.state,
			row.attemptCount, row.lastError, row.createdAt, row.attemptedAt,
			row.finishedAt, row.updatedAt,
		); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	rows, err := upgraded.ListWakeOutbox(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(fixtures) {
		t.Fatalf("migrated rows = %+v, want %d", rows, len(fixtures))
	}
	byID := make(map[int64]WakeOutboxEntry, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	superseded := byID[101]
	if superseded.State != WakeOutboxStateSuperseded ||
		superseded.CreatedAt != fixtures[0].createdAt ||
		superseded.AttemptCount != fixtures[0].attemptCount ||
		superseded.FinishedAt == "" ||
		superseded.UpdatedAt == fixtures[0].updatedAt {
		t.Fatalf("terminal pending migration = %+v", superseded)
	}
	for _, fixture := range fixtures[1:] {
		row := byID[fixture.id]
		wantAttempted, _ := fixture.attemptedAt.(string)
		wantFinished, _ := fixture.finishedAt.(string)
		if row.SourceKind != fixture.sourceKind ||
			row.SourceID != fixture.sourceID ||
			row.CoalesceKey != fixture.coalesceKey ||
			row.State != fixture.state ||
			row.AttemptCount != fixture.attemptCount ||
			row.LastError != fixture.lastError ||
			row.CreatedAt != fixture.createdAt ||
			row.AttemptedAt != wantAttempted ||
			row.FinishedAt != wantFinished ||
			row.UpdatedAt != fixture.updatedAt {
			t.Fatalf("migration changed control row %d: %+v", fixture.id, row)
		}
	}
	var indexCount int
	if err := upgraded.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM sqlite_master
WHERE type = 'index' AND name IN ('idx_wake_outbox_pending', 'idx_wake_outbox_attempted')`,
	).Scan(&indexCount); err != nil {
		t.Fatal(err)
	}
	if indexCount != 2 {
		t.Fatalf("wake outbox indexes after migration = %d, want 2", indexCount)
	}
}

func TestListWakeOutboxObligationsOnlyReadsBodiesForPending(t *testing.T) {
	store := openWorkflowTestStore(t)
	ctx := context.Background()
	attemptedBefore := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	agedStamp := attemptedBefore.Add(-time.Minute).Format(BlockedEpisodeTimeLayout)

	for _, tc := range []struct {
		target      string
		state       string
		attemptedAt any
	}{
		{"pending-role", WakeOutboxStatePending, nil},
		{"aged-role", WakeOutboxStateAttempted, agedStamp},
		{"blocked-role", WakeOutboxStateFailed, nil},
	} {
		note, err := store.InsertWorkflowNote(ctx, WorkflowNote{
			WorkflowID:      "wake/body-states",
			Author:          "owner",
			Body:            "[org:directive to=" + tc.target + " from=owner wf=wake/body-states] do the work",
			AddressedTarget: tc.target,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `
UPDATE messages SET source_payload = '{"k":"v"}'
WHERE source_kind = ? AND source_id = ? AND recipient = ?`,
			WakeOutboxSourceWorkflowNote, strconv.FormatInt(note.ID, 10), tc.target,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `
UPDATE wake_outbox SET coalesce_key = ?, state = ?, attempted_at = ?
WHERE source_kind = ? AND source_id = ? AND target_role = ?`,
			WakeOutboxDirectiveCoalescePrefix+tc.target, tc.state, tc.attemptedAt,
			WakeOutboxSourceWorkflowNote, strconv.FormatInt(note.ID, 10), tc.target,
		); err != nil {
			t.Fatal(err)
		}
	}

	obligations, err := store.ListWakeOutboxObligations(ctx, attemptedBefore)
	if err != nil {
		t.Fatal(err)
	}
	if len(obligations.Pending) != 1 || len(obligations.AgedAttempted) != 1 || len(obligations.Blocked) != 1 {
		t.Fatalf("counts = pending:%d aged:%d blocked:%d, want 1/1/1",
			len(obligations.Pending), len(obligations.AgedAttempted), len(obligations.Blocked))
	}
	p := obligations.Pending[0]
	if p.DirectiveBody == "" || p.MessageBody == "" || p.MessageSourcePayload == "" {
		t.Fatalf("pending obligation missing bodies: %+v", p)
	}
	for name, row := range map[string]WakeOutboxObligation{
		"aged_attempted": obligations.AgedAttempted[0],
		"blocked":        obligations.Blocked[0],
	} {
		if row.DirectiveBody != "" || row.MessageBody != "" || row.MessageSourcePayload != "" {
			t.Fatalf("%s obligation carried bodies: directive=%q message=%q payload=%q",
				name, row.DirectiveBody, row.MessageBody, row.MessageSourcePayload)
		}
	}
}
