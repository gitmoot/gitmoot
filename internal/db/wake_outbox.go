package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	WakeOutboxStatePending    = "pending"
	WakeOutboxStateAttempted  = "attempted"
	WakeOutboxStateDelivered  = "delivered"
	WakeOutboxStateStalled    = "stalled"
	WakeOutboxStateFailed     = "failed"
	WakeOutboxStateSuperseded = "superseded"
	// WakeOutboxStateDeliveryUnknown means a prior process claimed the row but
	// disappeared before recording whether Herdr accepted the wake. It is
	// terminal and MUST NOT be retried blindly.
	WakeOutboxStateDeliveryUnknown = "delivery_unknown"
	wakeOutboxStateCount           = iota
)

const (
	WakeOutboxDeliveryUnknownEventKind = "wake_delivery_unknown"
	// WakeOutboxDeliveredEventKind records an aged row whose delivery the store
	// could PROVE from destination evidence rather than infer from its columns
	// (#1958 item 3). It is a distinct kind because an operator reading the
	// stream must be able to tell a resolved obligation from an unknown one.
	WakeOutboxDeliveredEventKind = "wake_delivered"
	// WakeOutboxDeliveryFailedEventKind records a wake that will NOT be retried
	// again: either its cause is not transient or its attempt budget is spent
	// (#1982). It exists so an undelivered obligation is attributable from the
	// store, naming role, cause and attempts, rather than only from a daemon
	// log line nobody reads.
	WakeOutboxDeliveryFailedEventKind = "wake_delivery_failed"

	// WakeOutboxUnroutableEventKind records a wake addressed to a role that
	// CANNOT RECEIVE IT, because no enabled event rule exists for that role and
	// kind. Such a row is not wrong and is not retried: it waits, correctly, for
	// a rule that may never come. What was missing is that it waited SILENTLY,
	// so 49 awaited-fact obligations sat pending from 2026-08-02 and ten
	// escalations addressed to a retired coordinator dead-ended unobserved.
	//
	// Owner decision of 2026-09-08, relayed by phobos, chose making the
	// dead-end LOUD over rerouting it: rerouting would rebuild the coordinator
	// layer that was just retired. This event is the loudness, and it wakes
	// nobody.
	WakeOutboxUnroutableEventKind = "wake_unroutable"
	// WakeOutboxUnroutableRouteRemoved marks a role whose route once existed and
	// was deleted after the row was created: a RETIRED seat, which is usually
	// correct and needs no remedy.
	WakeOutboxUnroutableRouteRemoved = "route_removed"
	// WakeOutboxUnroutableNeverConfigured marks a role with no recorded route
	// history for this kind at all: the 2026-08-02 gap, where the remedy is a
	// route. The two are separated because the remedy differs.
	//
	// LIMIT OF THE DISTINCTION, stated because it is not visible from the
	// record: it rests on the event_rule_deletions tombstones, and that table
	// has no rows before 2026-08-30. A role retired before then reads as
	// never-configured.
	WakeOutboxUnroutableNeverConfigured = "never_configured"

	WakeOutboxKindReply      = "reply"
	WakeOutboxKindBlocked    = "blocked"
	WakeOutboxKindEscalation = "escalation"
	WakeOutboxKindDirective  = "directive"
	WakeOutboxKindFact       = "fact"
	WakeOutboxKindEvent      = "event"

	WakeOutboxSourceWorkflowNote = "workflow_note"
	WakeOutboxSourceBlocked      = WakeOutboxKindBlocked
	WakeOutboxSourceEscalation   = WakeOutboxKindEscalation
	WakeOutboxSourceEvent        = WakeOutboxKindEvent
	WakeOutboxSourceAwaitedFact  = "awaited_fact"

	WakeOutboxReplyCoalescePrefix     = WakeOutboxKindReply + ":"
	WakeOutboxDirectiveCoalescePrefix = WakeOutboxKindDirective + ":"
	WakeOutboxFactCoalescePrefix      = WakeOutboxKindFact + ":"

	WakeOutboxDirectivePhaseAcknowledgment = "acknowledgment"
	WakeOutboxDirectivePhaseCompletion     = "completion"
	WakeOutboxDirectivePhaseTerminal       = "terminal"
)

type wakeOutboxStateInterpretation uint8

const (
	wakeOutboxStatePendingObligation wakeOutboxStateInterpretation = iota
	wakeOutboxStateAgedAttemptObligation
	wakeOutboxStateTerminal
	wakeOutboxStateDeliveryUnknown
	wakeOutboxStateFailedObligation
)

type wakeOutboxStateDefinition struct {
	state          string
	interpretation wakeOutboxStateInterpretation
}

var wakeOutboxStateDefinitions = [...]wakeOutboxStateDefinition{
	{WakeOutboxStatePending, wakeOutboxStatePendingObligation},
	{WakeOutboxStateAttempted, wakeOutboxStateAgedAttemptObligation},
	{WakeOutboxStateDelivered, wakeOutboxStateTerminal},
	{WakeOutboxStateStalled, wakeOutboxStateFailedObligation},
	{WakeOutboxStateFailed, wakeOutboxStateFailedObligation},
	{WakeOutboxStateSuperseded, wakeOutboxStateTerminal},
	{WakeOutboxStateDeliveryUnknown, wakeOutboxStateDeliveryUnknown},
}

// Opposing lengths make an unclassified state or a stray definition fail compilation.
var (
	_ [wakeOutboxStateCount - len(wakeOutboxStateDefinitions)]struct{}
	_ [len(wakeOutboxStateDefinitions) - wakeOutboxStateCount]struct{}
)

// WakeOutboxEntry is one durable delivery item. A pending row is positive,
// queryable evidence that no delivery attempt has happened yet.
type WakeOutboxEntry struct {
	ID           int64  `json:"id"`
	SourceKind   string `json:"source_kind"`
	SourceID     string `json:"source_id"`
	TargetRole   string `json:"target_role"`
	CoalesceKey  string `json:"coalesce_key"`
	State        string `json:"state"`
	AttemptCount int    `json:"attempt_count"`
	LastError    string `json:"last_error,omitempty"`
	CreatedAt    string `json:"created_at"`
	AttemptedAt  string `json:"attempted_at,omitempty"`
	FinishedAt   string `json:"finished_at,omitempty"`
	UpdatedAt    string `json:"updated_at"`
}

// WakeOutboxObligation is the row data needed to act on an outstanding wake.
// State is deliberately absent: ListWakeOutboxObligations classifies it before
// returning across the package boundary.
type WakeOutboxObligation struct {
	ID          int64
	SourceKind  string
	SourceID    string
	TargetRole  string
	CoalesceKey string
	CreatedAt   string
	// AttemptCount is the row's spent delivery attempts; with LastError it
	// tells a wake no pass has tried yet (#2830).
	AttemptCount int
	// LastError and UpdatedAt are the row's most recently recorded reason for
	// not delivering ("" when none was recorded) and when it was recorded; the
	// stale-notification flag reports them (#2303).
	LastError       string
	UpdatedAt       string
	DirectivePhase  string
	DirectiveParked bool
	// DirectiveBody is the directive's own actionable text, projected from the
	// same query that derives the phase (#1981). A prompt that names a row
	// instead of carrying its body forces the seat to fetch, and the fetch is
	// another turn; carrying it is the whole point of the delivery.
	DirectiveBody        string
	MessageID            int64
	MessageThreadID      int64
	MessageKind          string
	MessageSender        string
	MessageBody          string
	MessageSourcePayload string
	// MessageUrgent is the inbox message's urgent mark (#3239).
	MessageUrgent bool
	// MessageFYI is the inbox message's "no answer needed" mark.
	MessageFYI bool
	// DeferralNoticeAt is when someone was told this wake is still
	// undelivered ("" when not yet): the message's sender (#2574) or, for a
	// wake that carries no message, the seat's org parent (#3009). One notice
	// per row.
	DeferralNoticeAt string
}

// WakeOutboxObligationProjection exposes decisions, not persisted states.
// Only Pending obligations carry DirectiveBody, MessageBody and
// MessageSourcePayload; AgedAttempted and Blocked obligations are only counted
// by a drain pass, so their body columns stay empty (#3208, #3211).
type WakeOutboxObligationProjection struct {
	Pending       []WakeOutboxObligation
	AgedAttempted []WakeOutboxObligation
	// Blocked obligations are counted, never delivered, so like AgedAttempted
	// they carry no DirectiveBody, MessageBody or MessageSourcePayload (only
	// Pending obligations carry bodies): on the live store they were about
	// 1,090 of 1,160 open rows and 1.6 MB of text read on every 5 s drain pass
	// (#3208, #3211).
	Blocked []WakeOutboxObligation
	// Unknown counts blocked obligations without conclusive submission evidence.
	Unknown int
}

func (p WakeOutboxObligationProjection) Len() int {
	return len(p.Pending) + len(p.AgedAttempted) + len(p.Blocked)
}

func insertWorkflowNoteWakeOutboxTx(ctx context.Context, tx *sql.Tx, noteID int64, targetRole, wakeKind string) error {
	if err := insertWakeOutboxTx(
		ctx, tx, WakeOutboxSourceWorkflowNote, strconv.FormatInt(noteID, 10),
		wakeKind, targetRole,
	); err != nil {
		return fmt.Errorf("insert workflow note wake outbox: %w", err)
	}
	return nil
}

// supersedeDirectiveWakeOutboxTx retires a receipt wake in the same transaction
// that records the receipt. A later completion nudge revives the same stable row.
func supersedeDirectiveWakeOutboxTx(ctx context.Context, tx *sql.Tx, directiveID int64, receiptKind string) error {
	_, err := tx.ExecContext(ctx, `
UPDATE wake_outbox
SET state = 'superseded', coalesced_into = NULL,
	last_error = ?,
	finished_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
	updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE source_kind = ? AND source_id = ?
	AND coalesce_key LIKE 'directive:%' AND state = 'pending'`,
		"directive "+strings.TrimSpace(receiptKind)+" recorded before wake delivery",
		WakeOutboxSourceWorkflowNote,
		strconv.FormatInt(directiveID, 10),
	)
	if err != nil {
		return fmt.Errorf("supersede directive wake outbox: %w", err)
	}
	return nil
}

// InsertWakeOutbox persists one event as a durable obligation for each target
// role. All rows share the event-kind coalescing namespace.
func (s *Store) InsertWakeOutbox(
	ctx context.Context,
	sourceKind, sourceID, wakeKind string,
	targetRoles []string,
) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	seen := make(map[string]struct{}, len(targetRoles))
	for _, targetRole := range targetRoles {
		role := strings.ToLower(strings.TrimSpace(targetRole))
		if role == "" {
			continue
		}
		if _, exists := seen[role]; exists {
			continue
		}
		seen[role] = struct{}{}
		if err := insertWakeOutboxTx(ctx, tx, sourceKind, sourceID, wakeKind, role); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// insertWakeOutboxTx writes one obligation row.
//
// INVARIANT ASYMMETRY, DOCUMENTED BECAUSE IT LOOKS LIKE AN INCONSISTENCY AND IS
// NOT (#1352): DIRECTIVE ROWS KEY A PER-OBLIGATION STATE MACHINE — pending,
// revivable from delivered — WHILE EVERY OTHER KIND KEYS AN EVENT.
//
// The table's implicit assumption is that source_id is event-unique. AT
// event_rule_sink.go — and only there — the non-directive kinds get that free
// from serialized payloads; this is NOT a property of the table, since the
// workflow-note writer passes its own source id. Directives
// alone carry a LITERAL directive id, because the decoder (wakeOutboxEvent)
// renders source_id straight into the command an operator reads back:
// `gitmoot message directive ack <id>`. Storing a payload there instead produced
// `ack {"schema_version":1,...}`.
//
// That literal id is STABLE ACROSS NAGS, so repeated nags are the SAME
// obligation, not new ones — therefore REVIVE rather than insert. Do NOT "tidy"
// the directive branch back to serialized payloads for uniformity: it would
// restore uniqueness and silently recreate the malformed-command defect, which
// cost three review rounds to find.
func insertWakeOutboxTx(ctx context.Context, tx *sql.Tx, sourceKind, sourceID, wakeKind, targetRole string) error {
	sourceKind = strings.TrimSpace(sourceKind)
	if sourceKind == "" {
		return errors.New("wake outbox source kind is required")
	}
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return errors.New("wake outbox source id is required")
	}
	role := strings.ToLower(strings.TrimSpace(targetRole))
	if role == "" {
		return errors.New("wake outbox target role is required")
	}
	coalesceKey, err := wakeOutboxCoalesceKey(wakeKind, role)
	if err != nil {
		return err
	}
	if err := indexWakeMessageTx(ctx, tx, sourceKind, sourceID, role, false); err != nil {
		return err
	}
	// #1352: REVIVE SEMANTICS BIND TO THE DIRECTIVE BRANCH ONLY. The other writer
	// on this generic seam — workflow-note insertion — keeps HARD-INSERT
	// semantics, untouched.
	//
	// The reasoning is obligation-specific: directive rows key a PER-OBLIGATION
	// STATE MACHINE, while every other kind keys an EVENT. Extending revive to
	// workflow notes would apply an obligation semantic to
	// things that are not obligations.
	//
	// SCOPE OF THE SAFETY ARGUMENT, stated precisely because a looser version was
	// wrong: Store.InsertWakeOutbox has ONE production caller (Emit in
	// event_rule_sink.go). This generic seam has THREE production paths, so the
	// single-caller argument covers the OUTER function only — which is why the
	// upsert is scoped to the directive kind here rather than applied to the seam.
	if strings.EqualFold(strings.TrimSpace(wakeKind), WakeOutboxKindDirective) {
		// A DELIVERED row REVIVES to pending — the obligation still stands. An
		// ALREADY-PENDING row is LEFT UNTOUCHED (nothing new to say), which gives
		// nag suppression for free. A second row is never created. An EXPIRED
		// row (#2817) stays ended: its recipient was unregistered or unseated
		// for days, and reviving it would re-expire it and notify the sender
		// again on every nudge. The directive stays in the recipient's inbox.
		// Clearing no_turn_notice_at unmarks the row for the new hand-over; one
		// further no-turn notice per re-delivered nudge in the same episode is
		// accepted because the nudge was handed over again.
		_, err = tx.ExecContext(ctx, `
INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key)
VALUES (?, ?, ?, ?)
ON CONFLICT(source_kind, source_id, target_role) DO UPDATE SET
	state = 'pending',
	coalesced_into = NULL,
	coalesce_key = excluded.coalesce_key,
	attempt_count = 0,
	last_error = '',
	attempted_at = NULL,
	finished_at = NULL,
	no_turn_notice_at = '',
	updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE wake_outbox.state <> 'pending'
	AND NOT (wake_outbox.state = 'superseded' AND substr(wake_outbox.last_error, 1, length(?)) = ?)`,
			sourceKind,
			sourceID,
			role,
			coalesceKey,
			WakeExpiredReasonPrefix,
			WakeExpiredReasonPrefix)
	} else {
		_, err = tx.ExecContext(ctx, `
INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key)
VALUES (?, ?, ?, ?)`,
			sourceKind,
			sourceID,
			role,
			coalesceKey)
	}
	if err != nil {
		return err
	}
	return nil
}

func wakeOutboxCoalesceKey(wakeKind, role string) (string, error) {
	kind := strings.ToLower(strings.TrimSpace(wakeKind))
	switch kind {
	case WakeOutboxKindReply, WakeOutboxKindBlocked, WakeOutboxKindEscalation, WakeOutboxKindDirective, WakeOutboxKindFact, WakeOutboxKindEvent:
	default:
		return "", fmt.Errorf("unsupported wake outbox kind %q", wakeKind)
	}
	return kind + ":" + strings.ToLower(strings.TrimSpace(role)), nil
}

// ListWakeOutbox returns durable delivery rows in insertion order. An empty
// state returns every row; otherwise it filters by the exact state enum.
func (s *Store) ListWakeOutbox(ctx context.Context, state string) ([]WakeOutboxEntry, error) {
	state = strings.TrimSpace(state)
	query := `
SELECT id, source_kind, source_id, target_role, coalesce_key, state,
	attempt_count, last_error, created_at, COALESCE(attempted_at, ''),
	COALESCE(finished_at, ''), updated_at
FROM wake_outbox`
	args := []any{}
	if state != "" {
		query += ` WHERE state = ?`
		args = append(args, state)
	}
	query += ` ORDER BY created_at, id`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WakeOutboxEntry{}
	for rows.Next() {
		var entry WakeOutboxEntry
		if err := rows.Scan(
			&entry.ID, &entry.SourceKind, &entry.SourceID, &entry.TargetRole,
			&entry.CoalesceKey, &entry.State, &entry.AttemptCount,
			&entry.LastError, &entry.CreatedAt, &entry.AttemptedAt,
			&entry.FinishedAt, &entry.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// LatestWakeOutboxID returns the highest outbox row id, or 0 for an empty
// outbox. Row ids only grow, so a changed value means a new row was inserted;
// the daemon's drain loop polls it to deliver new rows without waiting for
// the full drain (#2830).
func (s *Store) LatestWakeOutboxID(ctx context.Context) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM wake_outbox`).Scan(&id)
	return id, err
}

// ListPendingWakeOutboxRoles returns the target role of every pending row with
// afterID < id <= throughID. The bounds are a rowid range, so the drain
// loop's fresh check reads only the rows queued since it last looked.
func (s *Store) ListPendingWakeOutboxRoles(ctx context.Context, afterID, throughID int64) (map[int64]string, error) {
	rows, err := s.db.QueryContext(ctx, listPendingWakeOutboxRolesSQL, afterID, throughID, WakeOutboxStatePending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]string)
	for rows.Next() {
		var id int64
		var role string
		if err := rows.Scan(&id, &role); err != nil {
			return nil, err
		}
		out[id] = role
	}
	return out, rows.Err()
}

// listPendingWakeOutboxRolesSQL reads one fresh-drain window. The window is a
// rowid range, so its cost is the window, not the pending backlog (#2944).
const listPendingWakeOutboxRolesSQL = `
SELECT id, target_role FROM wake_outbox
WHERE id > ? AND id <= ? AND state = ?`

// ListWakeOutboxObligations projects undelivered work. Failed and uncertain
// attempts remain visible, but are never returned as automatically retryable.
func (s *Store) ListWakeOutboxObligations(
	ctx context.Context,
	attemptedBefore time.Time,
) (WakeOutboxObligationProjection, error) {
	return listWakeOutboxObligations(ctx, s.db, attemptedBefore, "")
}

// ListWakeOutboxObligationsForRole is ListWakeOutboxObligations for one target
// role. Turn hooks (#2302) read their own seat's pending mail through the same
// state-derived projection the daemon drains.
func (s *Store) ListWakeOutboxObligationsForRole(
	ctx context.Context,
	role string,
	attemptedBefore time.Time,
) (WakeOutboxObligationProjection, error) {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		return WakeOutboxObligationProjection{}, errors.New("wake outbox role projection requires a role")
	}
	return listWakeOutboxObligations(ctx, s.db, attemptedBefore, role)
}

type wakeOutboxQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func listWakeOutboxObligations(
	ctx context.Context,
	queryer wakeOutboxQueryer,
	attemptedBefore time.Time,
	targetRole string,
) (WakeOutboxObligationProjection, error) {
	query, args := wakeOutboxObligationQuery(attemptedBefore, targetRole)
	rows, err := queryer.QueryContext(ctx, query, args...)
	if err != nil {
		return WakeOutboxObligationProjection{}, err
	}
	defer rows.Close()
	out := WakeOutboxObligationProjection{}
	for rows.Next() {
		var entry WakeOutboxEntry
		var directivePhase string
		var directiveParked bool
		var directiveBody string
		var deferralNoticeAt string
		var message Message
		if err := rows.Scan(
			&entry.ID, &entry.SourceKind, &entry.SourceID, &entry.TargetRole,
			&entry.CoalesceKey, &entry.State, &entry.AttemptCount,
			&entry.LastError, &entry.CreatedAt, &entry.AttemptedAt,
			&entry.FinishedAt, &entry.UpdatedAt, &deferralNoticeAt, &directivePhase, &directiveParked, &directiveBody,
			&message.ID, &message.ThreadID, &message.Kind, &message.Sender, &message.Body, &message.SourcePayload, &message.Urgent, &message.FYI,
		); err != nil {
			return WakeOutboxObligationProjection{}, err
		}
		obligation := WakeOutboxObligation{
			ID: entry.ID, SourceKind: entry.SourceKind, SourceID: entry.SourceID,
			TargetRole: entry.TargetRole, CoalesceKey: entry.CoalesceKey,
			CreatedAt: entry.CreatedAt, AttemptCount: entry.AttemptCount, LastError: entry.LastError, UpdatedAt: entry.UpdatedAt,
			DirectivePhase:  directivePhase,
			DirectiveParked: directiveParked,
			DirectiveBody:   directiveBody,
			MessageID:       message.ID, MessageThreadID: message.ThreadID,
			MessageKind: message.Kind, MessageSender: message.Sender,
			MessageBody: message.Body, MessageSourcePayload: message.SourcePayload,
			MessageUrgent:    message.Urgent,
			MessageFYI:       message.FYI,
			DeferralNoticeAt: deferralNoticeAt,
		}
		interpretation, ok := interpretWakeOutboxState(entry.State)
		if !ok {
			return WakeOutboxObligationProjection{}, fmt.Errorf(
				"wake outbox obligation row has unclassified state %q", entry.State,
			)
		}
		switch interpretation {
		case wakeOutboxStatePendingObligation:
			out.Pending = append(out.Pending, obligation)
		case wakeOutboxStateAgedAttemptObligation:
			out.AgedAttempted = append(out.AgedAttempted, obligation)
		case wakeOutboxStateFailedObligation, wakeOutboxStateDeliveryUnknown:
			// Destination evidence outranks an old transport failure. A directive
			// already received or closed is not lost mail and must not wake again.
			if directivePhase == WakeOutboxDirectivePhaseCompletion || directivePhase == WakeOutboxDirectivePhaseTerminal {
				continue
			}
			out.Blocked = append(out.Blocked, obligation)
			if entry.State == WakeOutboxStateDeliveryUnknown {
				out.Unknown++
			}
		default:
			return WakeOutboxObligationProjection{}, fmt.Errorf(
				"wake outbox obligation query returned non-obligation state %q", entry.State,
			)
		}
	}
	if err := rows.Err(); err != nil {
		return WakeOutboxObligationProjection{}, err
	}
	return out, nil
}

// wakeOutboxDestinationEvidenceExists is the ONE definition of DESTINATION
// EVIDENCE for a directive-class wake row: a note in the directive's own
// workflow that acknowledges it or records its delivery. It is a fact about the
// world - the wake reached the seat - so both readers of that fact share this
// definition rather than keeping a copy each.
//
// #1958 item 3 is what a second copy cost. The obligation projection consulted
// this evidence to pick a directive's phase, and ExpireAgedWakeOutbox - the
// function immediately below it - wrote `delivery_unknown` without ever asking.
// #1911 measured the consequence: directive 126123 was acknowledged about two
// minutes after its row was created and 78 minutes before that row was flagged
// as undelivered.
//
// It references wake_outbox.source_id, so it is valid in any statement whose
// subject is wake_outbox, SELECT or UPDATE alike.
var wakeOutboxDestinationEvidenceExists = wakeOutboxDirectiveMarkerExists("ack", "delivered")

// wakeOutboxDirectiveMarkerExists is directiveMarkerExists for the directive a
// wake_outbox row is about.
func wakeOutboxDirectiveMarkerExists(kinds ...string) string {
	return directiveMarkerExists("wake_outbox.source_id", kinds...)
}

// directiveMarkerExists is true when the directive's own workflow holds a
// `[org:directive-<kind> id=<id> ` note for any of kinds. id is the SQL
// expression of the directive's note ID in the enclosing statement, qualified
// by a table name other than d and r.
//
// It is shaped for idx_workflow_notes_directive_markers (#2470): the partial
// predicate selects only marker notes, and the indexed 64-character prefix is
// range-bounded to exactly the notes that start with the marker, so SQLite
// reads a handful of index entries instead of every note body in the workflow.
// Measured on the live store: 6.8s to 0.02s per drain.
//
// The range is exact only while the marker prefix fits in the indexed 64
// characters: a longer prefix would compare greater than every indexed value
// and the range would drop true matches. An outbox source_id is free text, so a prefix
// longer than 64 skips the range and runs the original exact test alone.
// Note ids keep real prefixes at 48 characters or less, so the fallback scan
// is reachable only through malformed rows.
func directiveMarkerExists(id string, kinds ...string) string {
	terms := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		prefix := `'[org:directive-` + kind + ` id=' || ` + id + ` || ' '`
		// The marker prefix ends with a space; '!' is the next byte, so every
		// body that starts with the prefix sorts in [prefix, upper).
		upper := `'[org:directive-` + kind + ` id=' || ` + id + ` || '!'`
		exact := `substr(r.body, 1, length(` + prefix + `)) = ` + prefix
		if kind == "ack" {
			// A supervisor's receipt proves nothing about the destination.
			exact += ` AND r.author=wake_outbox.target_role AND r.body=` + orgDirectiveAckMarkerSQLExpr(id, "wake_outbox.target_role")
		}
		indexed := directiveNoteScan(id, `substr(r.body, 1, 64) >= `+prefix+
			` AND substr(r.body, 1, 64) < `+upper+` AND `+exact)
		terms = append(terms, `(length(`+prefix+`) <= 64 AND `+indexed+`)`,
			`(length(`+prefix+`) > 64 AND `+directiveNoteScan(id, exact)+`)`)
	}
	return `(` + strings.Join(terms, "\n\t\t\tOR ") + `)`
}

// directiveNoteScan is EXISTS over the marker notes in the workflow of
// directive id that satisfy match.
func directiveNoteScan(id, match string) string {
	return `EXISTS (
				SELECT 1
				FROM workflow_notes d
				JOIN workflow_notes r ON r.workflow_id = d.workflow_id
				WHERE d.id = CAST(` + id + ` AS INTEGER)
					AND substr(r.body, 1, ` + directiveMarkerIndexTerm + `
					AND ` + match + `
			)`
}

// wakeOutboxDirectiveClass restricts a predicate to the rows destination
// evidence can exist for. A reply-class row has no equivalent marker, so it
// keeps the unknown outcome rather than being laundered by an absent check.
const wakeOutboxDirectiveClass = `source_kind = 'workflow_note' AND coalesce_key LIKE 'directive:%'`

// wakeOutboxBodyStates is true only for pending obligations, the only rows
// whose message and directive bodies a drain pass reads. Aged-attempted and
// blocked obligations are only counted here (ExpireAgedWakeOutbox re-reads aged
// rows without bodies), so their body columns stay empty (#3208, #3211).
var wakeOutboxBodyStates = func() string {
	var quoted []string
	for _, definition := range wakeOutboxStateDefinitions {
		if definition.interpretation == wakeOutboxStatePendingObligation {
			quoted = append(quoted, "'"+definition.state+"'")
		}
	}
	return "wake_outbox.state IN (" + strings.Join(quoted, ", ") + ")"
}()

// wakeOutboxObligationQuery projects every obligation, or only targetRole's
// when it is non-empty.
func wakeOutboxObligationQuery(attemptedBefore time.Time, targetRole string) (string, []any) {
	predicate, args := wakeOutboxObligationPredicate(attemptedBefore)
	// The open-state term is redundant (the predicate selects no terminal
	// state) and is there for the planner: it makes idx_wake_outbox_open usable.
	predicate = "(" + predicate + ") AND " + idxWakeOutboxOpenTerm2913
	if targetRole != "" {
		predicate += " AND target_role = ?"
		args = append(args, targetRole)
	}
	return `
SELECT wake_outbox.id, wake_outbox.source_kind, wake_outbox.source_id, target_role, coalesce_key, state,
		attempt_count, last_error, created_at, COALESCE(attempted_at, ''),
		COALESCE(finished_at, ''), updated_at, deferral_notice_at,
		CASE
			WHEN wake_outbox.source_kind != 'workflow_note' OR coalesce_key NOT LIKE 'directive:%' THEN ''
			WHEN ` + wakeOutboxDirectiveMarkerExists("cancel", "done") + ` THEN 'terminal'
			WHEN ` + wakeOutboxDestinationEvidenceExists + ` THEN 'completion'
			ELSE 'acknowledgment'
		END,
		CASE WHEN inbox.kind = 'directive' THEN EXISTS (
			SELECT 1 FROM workflow_notes d WHERE d.id = inbox.id AND TRIM(d.directive_parked_at) <> ''
		) ELSE 0 END,
		CASE
			WHEN wake_outbox.source_kind != 'workflow_note' OR coalesce_key NOT LIKE 'directive:%' THEN ''
			WHEN NOT ` + wakeOutboxBodyStates + ` THEN ''
			ELSE COALESCE((
				SELECT d.body FROM workflow_notes d
				WHERE d.id = CAST(wake_outbox.source_id AS INTEGER)
			), '')
		END,
		COALESCE(inbox.id,0), COALESCE(inbox.thread_id,0), COALESCE(inbox.kind,''),
		COALESCE(inbox.sender,''),
		CASE WHEN ` + wakeOutboxBodyStates + ` THEN COALESCE(inbox.body,'') ELSE '' END,
		CASE WHEN ` + wakeOutboxBodyStates + ` THEN COALESCE(inbox.source_payload,'') ELSE '' END,
		COALESCE(inbox.urgent,0), COALESCE(inbox.fyi,0)
FROM wake_outbox
LEFT JOIN messages inbox ON inbox.source_kind=wake_outbox.source_kind AND inbox.source_id=wake_outbox.source_id AND inbox.recipient=wake_outbox.target_role
WHERE ` + predicate + `
ORDER BY created_at, wake_outbox.id`, args
}

// ExpireAgedWakeOutbox marks delivery-unknown rows terminal without re-emitting
// them. Each transition and its audit event share one transaction, so a crash
// cannot silently resolve the obligation without recording the policy outcome.
func (s *Store) ExpireAgedWakeOutbox(ctx context.Context, attemptedBefore, at time.Time) ([]WakeOutboxEntry, error) {
	// #1911: a transaction's contended waits are its first write and its COMMIT,
	// so its budget is two acquisitions, not one.
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	tx, err := s.db.BeginTx(writeCtx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// WRITE-FIRST BY CONSTRUCTION (#2028), in two statements rather than one,
	// both on the write's own budget (#1911).
	//
	// This transaction used to open with the SELECT below, which took a read
	// lock and left the write to UPGRADE into one - and SQLite will not run the
	// busy handler for a write attempted inside a transaction that already
	// holds a read lock, because waiting there could deadlock. Measured under a
	// held write lock: a write-first transaction waits 14.50s, a read-then-write
	// transaction is refused at 0s. So the sweep forfeited its wait entirely and
	// no context budget could help it: #1911's floor was correct here and inert.
	//
	// The obvious single-statement form, UPDATE ... RETURNING, was tried and
	// REJECTED: RETURNING has no defined row order, while the survivor
	// selection below depends on `ORDER BY attempted_at, id` - and no test can
	// discriminate that, because the grouping key contains attempted_at, so
	// intra-group order is by id and RETURNING happens to emit rowid order. A
	// correctness property that only holds by coincidence of the query plan, with
	// no test able to catch its loss, is worse than an extra statement.
	//
	// So the lock is taken by a stamping UPDATE and the read stays exactly the
	// ordered SELECT it was. Stamping updated_at is a real change, not a no-op
	// to grab the lock: these rows are being processed now, and each one this
	// transaction returns gets its terminal state below. The second statement
	// costs nothing in contention terms - the write lock is already held.
	if _, err := tx.ExecContext(writeCtx, `
UPDATE wake_outbox
SET updated_at = ?
WHERE state = 'attempted' AND attempted_at IS NOT NULL AND attempted_at <= ?`,
		at.UTC().Format(BlockedEpisodeTimeLayout),
		attemptedBefore.UTC().Format(BlockedEpisodeTimeLayout),
	); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(writeCtx, `
SELECT id, source_kind, source_id, target_role, coalesce_key, state,
	attempt_count, last_error, created_at, COALESCE(attempted_at, ''),
	COALESCE(finished_at, ''), updated_at
FROM wake_outbox
WHERE state = 'attempted' AND attempted_at IS NOT NULL AND attempted_at <= ?
ORDER BY attempted_at, id`,
		attemptedBefore.UTC().Format(BlockedEpisodeTimeLayout))
	if err != nil {
		return nil, err
	}
	var entries []WakeOutboxEntry
	for rows.Next() {
		var entry WakeOutboxEntry
		if err := rows.Scan(
			&entry.ID, &entry.SourceKind, &entry.SourceID, &entry.TargetRole,
			&entry.CoalesceKey, &entry.State, &entry.AttemptCount,
			&entry.LastError, &entry.CreatedAt, &entry.AttemptedAt,
			&entry.FinishedAt, &entry.UpdatedAt,
		); err != nil {
			_ = rows.Close()
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, tx.Commit()
	}

	stamp := at.UTC().Format(BlockedEpisodeTimeLayout)
	const detail = "delivery outcome unknown after attempted wake aged out; not retried"
	const deliveredByEvidenceDetail = "delivery proven by destination evidence after attempted wake aged out; the directive was acknowledged"
	// A CLAIMED BATCH IS ONE WAKE, AND THIS SWEEP IS THE SIBLING SEAM THAT DID
	// NOT KNOW IT. #1982 moved the coalescing collapse from claim time to
	// outcome time, which left a whole batch `attempted` until its outcome; this
	// function is the other writer of a terminal state, so a crashed batch aged
	// out as N independent `delivery_unknown` rows. One undelivered wake then
	// counted as N unproven obligations and the record that they were a single
	// wake was lost.
	//
	// The surviving row takes the unknown outcome, because the wake was its own,
	// and the rows it collapsed are superseded into it: the same accounting a
	// delivered or failed batch already uses. Rows are ordered by attempted_at
	// then id, so the first row of each claim group is its survivor.
	// DESTINATION EVIDENCE BEFORE THE WRITE-OFF (#1958 item 3). A row whose
	// directive was acknowledged demonstrably reached its seat, so calling it
	// `delivery_unknown` records a negative that the store can disprove. One
	// query for the whole aged set, inside this transaction and after the write
	// lock is already held, so it costs no extra contention.
	delivered := map[int64]struct{}{}
	evidenceRows, err := tx.QueryContext(writeCtx, `
SELECT id FROM wake_outbox
WHERE state = 'attempted' AND attempted_at IS NOT NULL AND attempted_at <= ?
	AND `+wakeOutboxDirectiveClass+`
	AND `+wakeOutboxDestinationEvidenceExists,
		attemptedBefore.UTC().Format(BlockedEpisodeTimeLayout))
	if err != nil {
		return nil, err
	}
	for evidenceRows.Next() {
		var id int64
		if err := evidenceRows.Scan(&id); err != nil {
			_ = evidenceRows.Close()
			return nil, err
		}
		delivered[id] = struct{}{}
	}
	if err := evidenceRows.Close(); err != nil {
		return nil, err
	}

	seenSurvivor := map[string]int64{}
	for index, entry := range entries {
		group := strings.ToLower(strings.TrimSpace(entry.TargetRole)) + "\x00" +
			entry.CoalesceKey + "\x00" + entry.AttemptedAt
		state, rowDetail := WakeOutboxStateDeliveryUnknown, detail
		if _, proven := delivered[entry.ID]; proven {
			state, rowDetail = WakeOutboxStateDelivered, deliveredByEvidenceDetail
		}
		survivor, collapsed := seenSurvivor[group]
		if collapsed {
			state, rowDetail = WakeOutboxStateSuperseded, WakeOutboxCoalescedDetail(survivor)
		} else {
			seenSurvivor[group] = entry.ID
		}
		result, err := tx.ExecContext(writeCtx, `
UPDATE wake_outbox
SET state = ?, last_error = ?, coalesced_into = NULLIF(?, 0), finished_at = ?, updated_at = ?
WHERE id = ? AND state = 'attempted' AND attempted_at <= ?`,
			state, rowDetail, survivor, stamp, stamp, entry.ID,
			attemptedBefore.UTC().Format(BlockedEpisodeTimeLayout))
		if err != nil {
			return nil, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if affected != 1 {
			return nil, fmt.Errorf("expire wake outbox row %d updated %d rows, want 1", entry.ID, affected)
		}
		// THE RETURN DESCRIBES WHAT THIS SWEEP DECIDED, not the row it read
		// (#1958). The caller partitions on it to tell a PROVEN delivery from a
		// genuinely unknown one, and returning the pre-update `attempted` state
		// made every resolution indistinguishable from an unknown - which is how
		// a proven delivery still produced an unknown-delivery diagnostic and
		// drove the drain unhealthy.
		entries[index].State = state
		entries[index].LastError = rowDetail
		entries[index].FinishedAt = stamp
		entries[index].UpdatedAt = stamp
		if collapsed {
			// The audit event belongs to the obligation, not to every row it
			// carried: N events for one undelivered wake is the same
			// over-counting in the job-event stream.
			continue
		}
		kind, policy := WakeOutboxDeliveryUnknownEventKind, "expire_without_retry"
		if state == WakeOutboxStateDelivered {
			// A resolved obligation is not an unknown one, and an event stream
			// that records it as unknown reproduces the defect downstream.
			kind, policy = WakeOutboxDeliveredEventKind, "resolved_by_destination_evidence"
		}
		message := fmt.Sprintf(
			"source=%s:%s target_role=%s attempted_at=%s policy=%s",
			entry.SourceKind, entry.SourceID, entry.TargetRole, entry.AttemptedAt, policy,
		)
		if _, err := tx.ExecContext(writeCtx,
			`INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`,
			fmt.Sprintf("wake-outbox:%d", entry.ID),
			kind,
			message,
		); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return entries, nil
}

// ClaimWakeOutbox atomically claims one coalesced batch. If any member is no
// longer pending, none are claimed; this is the cross-daemon mark-before-emit
// dedup guard.
//
// THE BATCH LEAVES THIS CALL AS ONE OBLIGATION, NOT AS N (#1978), but the
// collapse is recorded at DELIVERY time, not here (#1982). I originally
// superseded the coalesced rows inside this claim and argued it cost nothing
// because every terminal state was terminal and no row was ever re-emitted.
// Retry made that argument false: a stalled batch is now re-attempted, and a
// row already marked `superseded` could not rejoin the retry, so the notes it
// carried would vanish from the next wake. The rows therefore stay `attempted`
// together and FinishWakeOutbox decides their fate from the observed outcome.
func (s *Store) ClaimWakeOutbox(ctx context.Context, surviving int64, coalesced []int64, at time.Time) (bool, error) {
	ids := make([]int64, 0, len(coalesced)+1)
	ids = append(ids, surviving)
	ids = append(ids, coalesced...)
	return s.claimWakeOutboxIDs(ctx, ids, at, nil)
}

func (s *Store) claimWakeOutboxIDs(ctx context.Context, ids []int64, at time.Time, after func(context.Context, *sql.Tx) error) (bool, error) {
	query, args, err := wakeOutboxIDUpdate(`
UPDATE wake_outbox
SET state = 'attempted', coalesced_into = NULL, attempt_count = attempt_count + 1,
	attempted_at = ?, finished_at = NULL, last_error = '', updated_at = ?
WHERE state = 'pending' AND id IN (`, ids, at)
	if err != nil {
		return false, err
	}
	// #1911: a transaction's contended waits are its first write and its COMMIT,
	// so its budget is two acquisitions, not one.
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	tx, err := s.db.BeginTx(writeCtx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(writeCtx, query, args...)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected != int64(len(ids)) {
		return false, tx.Rollback()
	}
	if after != nil {
		if err := after(writeCtx, tx); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// FinishOrRetryWakeOutbox records a NON-delivered outcome for one attempted
// batch (#1982). While `retryBudget` attempts remain and the cause is one the
// caller judged transient, the batch returns to `pending` with its cause
// recorded; otherwise it becomes terminal in `state` and the failure is
// written as a durable, attributable job event naming the target role, the
// cause and the attempts spent.
//
// The decision reads attempt_count inside the same transaction as the write,
// so two daemons cannot both see budget remaining and re-pend the same batch.
func (s *Store) FinishOrRetryWakeOutbox(
	ctx context.Context,
	ids []int64,
	state, cause string,
	retryBudget int,
	at time.Time,
) (retried bool, attempts int, err error) {
	interpretation, ok := interpretWakeOutboxState(state)
	if !ok || (interpretation != wakeOutboxStateTerminal && interpretation != wakeOutboxStateFailedObligation) {
		return false, 0, fmt.Errorf("invalid terminal wake outbox state %q", state)
	}
	if len(ids) == 0 {
		return false, 0, errors.New("wake outbox outcome requires at least one id")
	}
	// #1911: a transaction's contended waits are its first write and its COMMIT,
	// so its budget is two acquisitions, not one.
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	tx, err := s.db.BeginTx(writeCtx, nil)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	// WRITE-FIRST BY CONSTRUCTION (#2028). This read decides the outcome and
	// must stay inside the same transaction as the write - that is the invariant
	// documented above, so two daemons cannot both see budget remaining. But as
	// a SELECT it took a read lock first, and SQLite will not run the busy
	// handler for a write attempted inside a transaction that already holds one,
	// so this transaction forfeited its wait entirely: measured under a held
	// write lock, write-first waits 14.50s while read-then-write is refused at
	// 0s. Reading through an UPDATE ... RETURNING keeps the read in the
	// transaction AND takes the write lock with the first statement.
	//
	// Stamping updated_at is a real change: this row's outcome is being decided
	// now, and every path below writes it again in the same transaction.
	var role string
	if err := tx.QueryRowContext(writeCtx,
		`UPDATE wake_outbox SET updated_at = ? WHERE id = ?
RETURNING attempt_count, target_role`,
		at.UTC().Format(BlockedEpisodeTimeLayout), ids[0],
	).Scan(&attempts, &role); err != nil {
		return false, 0, err
	}
	if attempts < retryBudget {
		query, args, err := wakeOutboxIDUpdateStamps(`
UPDATE wake_outbox
SET state = 'pending', coalesced_into = NULL, last_error = ?, attempted_at = NULL, finished_at = NULL,
	updated_at = ?
WHERE state = 'attempted' AND id IN (`, ids, at, 1, strings.TrimSpace(cause))
		if err != nil {
			return false, attempts, err
		}
		if err := execWakeOutboxRowUpdate(writeCtx, tx, query, args, len(ids), "requeue"); err != nil {
			return false, attempts, err
		}
		if err := tx.Commit(); err != nil {
			return false, attempts, err
		}
		return true, attempts, nil
	}
	query, args, err := wakeOutboxIDUpdate(`
UPDATE wake_outbox
SET state = ?, coalesced_into = NULL, last_error = ?, finished_at = ?, updated_at = ?
WHERE state = 'attempted' AND id IN (`, ids, at, state, strings.TrimSpace(cause))
	if err != nil {
		return false, attempts, err
	}
	if err := execWakeOutboxRowUpdate(writeCtx, tx, query, args, len(ids), "finish"); err != nil {
		return false, attempts, err
	}
	message := fmt.Sprintf(
		"wake delivery failed for %s: %s (attempts=%d, state=%s)",
		role, strings.TrimSpace(cause), attempts, state,
	)
	for _, id := range ids {
		if _, err := tx.ExecContext(writeCtx,
			`INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`,
			fmt.Sprintf("wake-outbox:%d", id),
			WakeOutboxDeliveryFailedEventKind,
			message,
		); err != nil {
			return false, attempts, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, attempts, err
	}
	return false, attempts, nil
}

func execWakeOutboxRowUpdate(ctx context.Context, tx *sql.Tx, query string, args []any, want int, op string) error {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != int64(want) {
		return fmt.Errorf("%s wake outbox updated %d rows, want %d", op, affected, want)
	}
	return nil
}

// WakeOutboxCoalescedDetail is the audit text a suppressed wake carries. It
// names the row that delivered on its behalf, so the saving is countable:
// `SELECT count(*) FROM wake_outbox WHERE last_error LIKE 'coalesced into%'`.
func WakeOutboxCoalescedDetail(surviving int64) string {
	return wakeOutboxCoalescedPrefix + strconv.FormatInt(surviving, 10)
}

// wakeOutboxCoalescedPrefix is the stable prefix a report matches on to count
// suppressed wakes without re-deriving the sentence (#1983).
const wakeOutboxCoalescedPrefix = "coalesced into wake outbox row "

// FinishWakeOutbox records the observed delivery outcome for one attempted
// batch. ids[0] is the SURVIVING row, the one the emitted wake identifies.
//
// On a DELIVERED outcome the survivor is delivered and every row it collapsed
// is recorded `superseded` naming it, so one delivered wake reports exactly
// one delivery and the coalescing saving stays countable (#1978). On any other
// terminal outcome the whole batch carries that outcome, because nothing was
// delivered on anyone's behalf (#1982).
func (s *Store) FinishWakeOutbox(ctx context.Context, ids []int64, state, detail string, at time.Time) error {
	interpretation, ok := interpretWakeOutboxState(state)
	if !ok || interpretation == wakeOutboxStatePendingObligation || interpretation == wakeOutboxStateAgedAttemptObligation {
		return fmt.Errorf("invalid terminal wake outbox state %q", state)
	}
	acquisitions := 1
	if state == WakeOutboxStateDelivered && len(ids) > 1 {
		acquisitions = 2
	}
	writeCtx, cancel := s.durableWriteContext(ctx, acquisitions)
	defer cancel()
	return retryBusyWrite(writeCtx, func() error {
		return s.finishWakeOutboxOnce(writeCtx, ids, state, detail, at)
	})
}

func (s *Store) finishWakeOutboxOnce(writeCtx context.Context, ids []int64, state, detail string, at time.Time) error {
	if state == WakeOutboxStateDelivered && len(ids) > 1 {
		// ONE TRANSACTION, for two independent reasons that happen to share a
		// remedy (#1911).
		//
		// Correctness: as two separate statements, a survivor write that did
		// not land left the collapsed rows `superseded` naming a row that was
		// never delivered - wakes dropped with nothing carrying their
		// obligation, which is exactly what #1978 promised could not happen.
		//
		// Budget: two statements are two contended lock acquisitions, and
		// DurableWriteBudget covers one. A transaction takes the lock at its
		// first write and holds it to COMMIT, so the contended waits are the
		// first statement and the commit rather than one per statement.
		tx, err := s.db.BeginTx(writeCtx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := finishWakeOutboxRowsExec(writeCtx, tx, ids[1:], WakeOutboxStateSuperseded, WakeOutboxCoalescedDetail(ids[0]), at, ids[0]); err != nil {
			return err
		}
		if err := finishWakeOutboxRowsTx(writeCtx, tx, ids[:1], state, detail, at); err != nil {
			return err
		}
		return tx.Commit()
	}
	return finishWakeOutboxRowsExec(writeCtx, s.db, ids, state, detail, at, 0)
}

func finishWakeOutboxRowsTx(ctx context.Context, tx *sql.Tx, ids []int64, state, detail string, at time.Time) error {
	return finishWakeOutboxRowsExec(ctx, tx, ids, state, detail, at, 0)
}

// wakeOutboxExecer is the shared shape of *sql.DB and *sql.Tx, so the finish
// statement has ONE definition whether or not it runs inside a transaction.
type wakeOutboxExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func finishWakeOutboxRowsExec(ctx context.Context, execer wakeOutboxExecer, ids []int64, state, detail string, at time.Time, coalescedInto int64) error {
	query, args, err := wakeOutboxIDUpdate(`
UPDATE wake_outbox
SET state = ?, last_error = ?, coalesced_into = NULLIF(CAST(? AS INTEGER), 0), finished_at = ?, updated_at = ?
WHERE state = 'attempted' AND id IN (`, ids, at, state, strings.TrimSpace(detail), strconv.FormatInt(coalescedInto, 10))
	if err != nil {
		return err
	}
	result, err := execer.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != int64(len(ids)) {
		return fmt.Errorf("finish wake outbox updated %d rows, want %d", affected, len(ids))
	}
	return nil
}

func interpretWakeOutboxState(state string) (wakeOutboxStateInterpretation, bool) {
	for _, definition := range wakeOutboxStateDefinitions {
		if state == definition.state {
			return definition.interpretation, true
		}
	}
	return 0, false
}

func wakeOutboxObligationPredicate(attemptedBefore time.Time) (string, []any) {
	var clauses []string
	var args []any
	for _, definition := range wakeOutboxStateDefinitions {
		interpretation, ok := interpretWakeOutboxState(definition.state)
		if !ok {
			panic(fmt.Sprintf("wake outbox state %q has no interpretation", definition.state))
		}
		switch interpretation {
		case wakeOutboxStatePendingObligation, wakeOutboxStateFailedObligation, wakeOutboxStateDeliveryUnknown:
			clauses = append(clauses, "state = ?")
			args = append(args, definition.state)
		case wakeOutboxStateAgedAttemptObligation:
			clauses = append(clauses, "(state = ? AND attempted_at IS NOT NULL AND attempted_at <= ?)")
			args = append(args, definition.state)
			args = append(args, attemptedBefore.UTC().Format(BlockedEpisodeTimeLayout))
		case wakeOutboxStateTerminal:
			continue
		default:
			panic(fmt.Sprintf("wake outbox state %q has invalid interpretation %d", definition.state, interpretation))
		}
	}
	return strings.Join(clauses, " OR "), args
}

// wakeOutboxIDUpdate builds an `id IN (...)` update whose SET clause takes the
// `leading` values followed by exactly TWO timestamp placeholders.
func wakeOutboxIDUpdate(prefix string, ids []int64, at time.Time, leading ...string) (string, []any, error) {
	return wakeOutboxIDUpdateStamps(prefix, ids, at, 2, leading...)
}

// wakeOutboxIDUpdateStamps is the same builder with an EXPLICIT number of
// timestamp placeholders. The count is a parameter because it silently has to
// match the statement: a SET clause with one stamp and a builder supplying two
// shifts the id arguments by one, so `id IN (?)` binds a timestamp, the update
// matches zero rows, and the caller reports "updated 0 rows" for a row that is
// sitting in exactly the state it asked for (#1982, found by that symptom).
func wakeOutboxIDUpdateStamps(prefix string, ids []int64, at time.Time, stamps int, leading ...string) (string, []any, error) {
	if len(ids) == 0 {
		return "", nil, errors.New("wake outbox update requires at least one id")
	}
	if stamps < 0 {
		return "", nil, fmt.Errorf("invalid wake outbox stamp count %d", stamps)
	}
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return "", nil, fmt.Errorf("invalid wake outbox id %d", id)
		}
		if _, exists := seen[id]; exists {
			return "", nil, fmt.Errorf("duplicate wake outbox id %d", id)
		}
		seen[id] = struct{}{}
	}
	stamp := at.UTC().Format(BlockedEpisodeTimeLayout)
	args := make([]any, 0, len(leading)+stamps+len(ids))
	for _, value := range leading {
		args = append(args, value)
	}
	for range stamps {
		args = append(args, stamp)
	}
	placeholders := make([]string, 0, len(ids))
	for _, id := range ids {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	return prefix + strings.Join(placeholders, ",") + `)`, args, nil
}
