package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CreateHandoff opts a new peer conversation into acceptance tracking. The
// ordinary message and remote APIs never take a caller-supplied kind.
func (s *Store) CreateHandoff(ctx context.Context, input Message) (Message, error) {
	if input.ReplyTo != 0 || input.FYI || input.Urgent || strings.TrimSpace(input.Sender) == MessageSystemSender || strings.TrimSpace(input.Recipient) == MessageSystemSender {
		return Message{}, errors.New("handoff needs a new assignment between two roles")
	}
	return s.createMessage(ctx, input, nil, "handoff")
}

var ErrHandoffRole = errors.New("only the recipient can accept, update or finish; only the sender can cancel")

// UpdateHubHandoff commits a recipient response and its machine attribution
// together. A replay returning an existing receipt is not a second write.
func (s *Store) UpdateHubHandoff(ctx context.Context, machineID, id int64, by, action, text string, until time.Time) (Message, error) {
	if machineID <= 0 || action == "cancel" {
		return Message{}, errors.New("hub handoffs require a machine and a recipient action")
	}
	return s.updateHandoff(ctx, id, by, action, text, until, machineID)
}

// UpdateHandoff records recipient decisions and progress on either type of assignment.
// Only the directive verbs can finish or cancel a directive.
func (s *Store) UpdateHandoff(ctx context.Context, id int64, by, action, text string, until time.Time) (Message, error) {
	return s.updateHandoff(ctx, id, by, action, text, until, 0)
}

func (s *Store) updateHandoff(ctx context.Context, id int64, by, action, text string, until time.Time, machineID int64) (Message, error) {
	text = strings.TrimSpace(text)
	if id <= 0 || by == "" || by == MessageSystemSender || len(text) > 16000 {
		return Message{}, errors.New("invalid handoff update")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()
	if err := lockHandoff(ctx, tx, id); err != nil {
		return Message{}, err
	}
	root, err := scanMessage(tx.QueryRowContext(ctx, messageSelect+` WHERE m.id=? AND m.thread_id=m.id AND m.kind IN ('directive','handoff') AND m.historical=0 AND (m.sender=? OR m.recipient=?)`, id, by, by))
	if err != nil {
		return Message{}, err
	}
	if by != root.Recipient && action != "cancel" || action == "cancel" && by != root.Sender {
		return Message{}, ErrHandoffRole
	}
	recipient := root.Sender
	if action == "cancel" {
		recipient = root.Recipient
	}
	switch action {
	case "accept", "done", "cancel":
		if (root.Kind != "handoff" && action != "accept") || text != "" || !until.IsZero() {
			return Message{}, errors.New("finish or cancel directives with message directive; receipts take no extra arguments")
		}
		var existing int64
		err = tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE thread_id=? AND kind=? AND sender=? ORDER BY id LIMIT 1`, id, "handoff_"+action, by).Scan(&existing)
		if err == nil {
			return scanMessage(tx.QueryRowContext(ctx, messageSelect+` WHERE m.id=?`, existing))
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Message{}, err
		}
	case "refused":
		if text == "" || !until.IsZero() {
			return Message{}, errors.New("refusal needs a reason and no deadline")
		}
	case "update", "wait", "blocked":
		if text == "" || action == "wait" && until.IsZero() || !until.IsZero() && (!until.After(time.Now()) || until.Year() > 9999) {
			return Message{}, errors.New("provide progress or a blocker; a wait needs a future deadline")
		}
	default:
		return Message{}, errors.New("unknown handoff action")
	}
	canRespond := root.Lifecycle == "pending" || root.Lifecycle == "blocked"
	allowed := canRespond && (action == "accept" || action == "blocked" || action == "refused") ||
		root.Lifecycle == "accepted" && action != "refused" ||
		action == "cancel" && (canRespond || root.Lifecycle == "refused")
	if !allowed {
		return Message{}, errors.New("handoff is closed, parked or not yet accepted")
	}
	body := fmt.Sprintf("%s %d: %s", root.Kind, id, action)
	if !until.IsZero() {
		body += " until " + until.UTC().Format(time.RFC3339Nano)
	}
	if text != "" {
		body += ": " + text
	}
	msg := Message{ThreadID: id, ReplyTo: id, Sender: by, Recipient: recipient, Body: body, Kind: "handoff_" + action}
	if !until.IsZero() {
		msg.SourcePayload = until.UTC().Format(time.RFC3339Nano)
	}
	noteID, err := insertHandoffReply(ctx, tx, root.WorkflowID, msg, recipient)
	if err != nil {
		return Message{}, err
	}
	if machineID != 0 {
		if err := insertHubWrite(ctx, tx, machineID, by, "message.handoff."+action, fmt.Sprintf("message:%d", noteID), time.Now().UTC()); err != nil {
			return Message{}, fmt.Errorf("record hub write: %w", err)
		}
	}
	// Only a deferred *acceptance* escalation is superseded by a late
	// acceptance. Never restart an exhausted completion ladder.
	if action == "accept" && root.Kind == "directive" {
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_notes SET directive_exhausted_at='' WHERE id=? AND directive_exhausted_at!='' AND EXISTS
		(SELECT 1 FROM messages WHERE thread_id=? AND kind='handoff_request' AND sender='@system')`, id, id); err != nil {
			return Message{}, err
		}
	}
	if action == "accept" || action == "cancel" || action == "done" || action == "blocked" || action == "refused" {
		if _, err := tx.ExecContext(ctx, `UPDATE wake_outbox SET state='superseded',last_error='handoff response recorded before notification',
			finished_at=strftime('%Y-%m-%dT%H:%M:%fZ','now'),updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE source_kind='workflow_note' AND source_id=CAST(? AS TEXT) AND target_role=? AND state IN ('pending','failed','stalled')`, id, root.Recipient); err != nil {
			return Message{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Message{}, err
	}
	return s.GetMessage(ctx, noteID, by)
}

func lockHandoff(ctx context.Context, tx *sql.Tx, id int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE workflow_notes SET workflow_id=workflow_id WHERE id=?`, id)
	return err
}

func insertHandoffReply(ctx context.Context, tx *sql.Tx, workflow string, msg Message, wake string) (int64, error) {
	return insertWorkflowNoteTx(ctx, tx, WorkflowNote{WorkflowID: workflow, Author: msg.Sender,
		Body: fmt.Sprintf("[message from=%s to=%s]\n%s", msg.Sender, msg.Recipient, msg.Body), AddressedTarget: wake, Inbox: &msg})
}

// HandoffClock is the snapshot a reminder is based on. A target reply is
// activity in this thread only. It never substitutes for explicit acceptance.
type HandoffClock struct {
	ID, LastID                                     int64
	Kind, Sender, Recipient, WorkflowID, CreatedAt string
	AcceptedAt, UpdatedAt, Until, LastPing         string
	Blocked, Refused, Outstanding                  bool
	Pings, ProgressPings                           int
	// AnsweredChecks counts progress checks followed by a recipient reply
	// before the next check. It says nothing about delivery or completion.
	AnsweredChecks int
}

// The root selection is indexed for both the peer sweep and single directives.
// Read only typed state and dates, not the content of progress reports.
const handoffClockSQL = `SELECT root.id,root.kind,root.sender,root.recipient,n.workflow_id,n.created_at,
	m.id,m.kind,m.sender,m.recipient,r.created_at,
	CASE WHEN m.kind IN ('handoff_wait','handoff_update','handoff_blocked','handoff_request','handoff_check') THEN m.source_payload ELSE '' END,
	CASE WHEN m.kind IN ('handoff_request','handoff_check') THEN EXISTS(SELECT 1 FROM wake_outbox w
	 WHERE w.source_kind=m.source_kind AND w.source_id=m.source_id AND w.target_role=m.recipient AND w.state IN ('pending','attempted')) ELSE 0 END
	FROM messages root JOIN workflow_notes n ON n.id=root.id JOIN messages m ON m.thread_id=root.id JOIN workflow_notes r ON r.id=m.id
	WHERE root.thread_id=root.id AND root.historical=0 AND root.sender!='@system' AND root.recipient!='@system' AND root.sender!=root.recipient AND `

func handoffClocks(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, filter string, args ...any) ([]HandoffClock, error) {
	rows, err := q.QueryContext(ctx, handoffClockSQL+filter+` ORDER BY root.id,m.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var clocks []HandoffClock
	var h HandoffClock
	var closed, awaitingReply bool
	for rows.Next() {
		var base HandoffClock
		var kind, sender, recipient, at, payload string
		var pending bool
		if err := rows.Scan(&base.ID, &base.Kind, &base.Sender, &base.Recipient, &base.WorkflowID, &base.CreatedAt, &base.LastID, &kind, &sender, &recipient, &at, &payload, &pending); err != nil {
			return nil, err
		}
		if h.ID != base.ID {
			if h.ID != 0 && !closed {
				clocks = append(clocks, h)
			}
			h, closed, awaitingReply = base, false, false
		}
		h.LastID = base.LastID
		h.Outstanding = h.Outstanding || pending
		switch {
		case kind == "handoff_done" || kind == "handoff_cancel":
			closed = true
		case kind == "handoff_request" && sender == MessageSystemSender:
			h.Pings++
			h.LastPing = payload
		case kind == "handoff_check" && sender == MessageSystemSender:
			h.ProgressPings++
			h.LastPing = payload
			awaitingReply = true
		case sender != h.Recipient || recipient != h.Sender:
			continue
		case kind == "handoff_refused":
			h.Refused = true
		case kind == "handoff_accept":
			if h.AcceptedAt == "" {
				h.AcceptedAt = at
				h.LastPing, h.Until, h.UpdatedAt, h.Blocked = "", "", "", false
			}
		case kind == "handoff_wait" || kind == "handoff_blocked" || kind == "handoff_update" || kind == "message":
			if awaitingReply {
				h.AnsweredChecks++
				awaitingReply = false
			}
			h.UpdatedAt = at
			if kind != "message" {
				h.Until, h.Blocked = payload, kind == "handoff_blocked" && payload == ""
			}
		}
	}
	if h.ID != 0 && !closed {
		clocks = append(clocks, h)
	}
	return clocks, rows.Err()
}

func (s *Store) PeerHandoffs(ctx context.Context) ([]HandoffClock, error) {
	return handoffClocks(ctx, s.db, `root.kind='handoff' AND NOT EXISTS (SELECT 1 FROM messages x WHERE x.thread_id=root.id AND x.kind IN ('handoff_cancel','handoff_done'))`)
}

// DirectiveHandoffs reads the live sweep window in one indexed lookup per thread,
// without joining every closed assignment on each daemon tick.
func (s *Store) DirectiveHandoffs(ctx context.Context, items []OrgDirectiveObligation) (map[int64]HandoffClock, error) {
	if len(items) == 0 {
		return nil, nil
	}
	ids := make([]int64, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := handoffClocks(ctx, s.db, `root.kind='directive' AND root.id IN (SELECT value FROM json_each(?))`, string(data))
	if err != nil {
		return nil, err
	}
	out := make(map[int64]HandoffClock, len(rows))
	for _, h := range rows {
		out[h.ID] = h
	}
	return out, nil
}

// A reminder or an escalation must still match the whole clock after
// acquiring the writer lock, including any pending delivery and late reply.
func lockCurrentHandoff(ctx context.Context, tx *sql.Tx, h HandoffClock) (bool, error) {
	if err := lockHandoff(ctx, tx, h.ID); err != nil {
		return false, err
	}
	rows, err := handoffClocks(ctx, tx, `root.id=? AND root.kind IN ('directive','handoff') AND trim(n.directive_parked_at)='' AND trim(n.directive_exhausted_at)=''
		AND NOT EXISTS (SELECT 1 FROM org_role_archived WHERE role=root.recipient)
		AND NOT EXISTS (SELECT 1 FROM org_archive_pending WHERE role=root.recipient)`, h.ID)
	if err != nil || len(rows) != 1 || rows[0] != h {
		return false, err
	}
	if h.Kind == "directive" {
		for _, kind := range []string{"done", "cancel"} {
			closed, err := orgDirectiveReceiptExistsTx(ctx, tx, h.WorkflowID, h.ID, kind)
			if err != nil || closed {
				return false, err
			}
		}
	}
	return true, nil
}

// ExhaustDeferredDirective ends a phase once without claiming that the
// recipient saw any reminder. Keep its one pending delivery for a safe turn.
func (s *Store) ExhaustDeferredDirective(ctx context.Context, h HandoffClock, now time.Time) (bool, error) {
	if h.Kind != "directive" || !h.Outstanding || h.Refused || h.Blocked {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if current, err := lockCurrentHandoff(ctx, tx, h); err != nil || !current {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_notes SET directive_exhausted_at=? WHERE id=?`, now.UTC().Format(time.RFC3339Nano), h.ID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// QueueHandoffFollowup serializes with replies, replacements and other
// sweepers. A busy seat keeps at most one pending reminder for this thread.
func (s *Store) QueueHandoffFollowup(ctx context.Context, h HandoffClock, now time.Time, maxNudges int, senderNotice string) (bool, error) {
	if h.Blocked || h.Refused || h.Outstanding || maxNudges <= 0 {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if current, err := lockCurrentHandoff(ctx, tx, h); err != nil || !current {
		return false, err
	}
	kind, body := "handoff_check", fmt.Sprintf("Any progress, blocker or agreed wait on %s %d? Update the original thread with gitmoot message handoff update %d TEXT.", h.Kind, h.ID, h.ID)
	if h.AcceptedAt == "" {
		kind = "handoff_request"
		body = fmt.Sprintf("Check %s %d and its thread first. If authorized and taking ownership: gitmoot message handoff accept %d. Otherwise use handoff blocked or refused with the reason. No new assignment.", h.Kind, h.ID, h.ID)
	}
	_, err = insertHandoffReply(ctx, tx, h.WorkflowID, Message{ThreadID: h.ID, ReplyTo: h.ID, Sender: MessageSystemSender, Recipient: h.Recipient, Body: body, Kind: kind, SourcePayload: now.UTC().Format(time.RFC3339Nano)}, h.Recipient)
	if err != nil {
		return false, err
	}
	if h.Kind == "directive" {
		stamp := now.UTC().Format(time.RFC3339Nano)
		var result sql.Result
		if h.AcceptedAt == "" {
			result, err = tx.ExecContext(ctx, `UPDATE workflow_notes SET directive_last_nudged_at=?, directive_nudge_count=directive_nudge_count+1 WHERE id=? AND directive_nudge_count<?`, stamp, h.ID, maxNudges)
		} else {
			// The first reminder can also be the last. Commit the sender's
			// notice before exhaustion, atomically with the recipient's ping.
			if senderNotice != "" {
				if _, err := sendOrgDirectiveOverdueNoticeTx(ctx, tx, h.ID, h.Sender, senderNotice, now); err != nil {
					return false, err
				}
			}
			result, err = tx.ExecContext(ctx, `UPDATE workflow_notes SET directive_last_nudged_at=?, directive_done_nudge_count=directive_done_nudge_count+1,
			directive_exhausted_at=CASE WHEN directive_done_nudge_count+1>=? THEN ? ELSE '' END WHERE id=? AND directive_done_nudge_count<?`, stamp, maxNudges, stamp, h.ID, maxNudges)
		}
		if err != nil {
			return false, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return false, err
		}
	}
	return true, tx.Commit()
}

// Retire a pending reminder in the same commit as the response. A claimed
// batch is rechecked by its delivery owner, never stolen from it.
func retireHandoffPingTx(ctx context.Context, tx *sql.Tx, m Message) error {
	if m.ReplyTo == 0 || m.Sender == MessageSystemSender {
		return nil
	}
	if m.Kind == "directive_receipt" && strings.HasPrefix(m.Body, "[org:directive-ack ") {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE wake_outbox SET state='superseded',last_error='assignment changed before follow-up',
	 finished_at=strftime('%Y-%m-%dT%H:%M:%fZ','now'), updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')
	 WHERE source_kind='workflow_note' AND source_id IN (SELECT CAST(p.id AS TEXT) FROM messages p JOIN messages root ON root.id=p.thread_id
	 WHERE p.thread_id=? AND p.kind IN ('handoff_request','handoff_check') AND (root.recipient=? OR ? IN ('directive_receipt','handoff_cancel'))) AND state='pending'`, m.ThreadID, m.Sender, m.Kind)
	return err
}

// liveHandoffReminderSQL is shared by local, turn-hook and hub claims.
// The caller binds the outbox row w and its role and delivery state.
const liveHandoffReminderSQL = `EXISTS(SELECT 1 FROM messages p
		 JOIN messages root ON root.id=p.thread_id JOIN workflow_notes n ON n.id=root.id
		 WHERE p.id=CAST(w.source_id AS INTEGER) AND w.source_kind='workflow_note'
		 AND p.recipient=w.target_role AND p.sender='@system' AND p.kind IN ('handoff_check','handoff_request')
		 AND root.recipient=p.recipient AND root.kind IN ('directive','handoff') AND root.historical=0
		 AND n.directive_parked_at='' AND NOT EXISTS (SELECT 1 FROM org_role_archived WHERE role=root.recipient)
		 AND NOT EXISTS (SELECT 1 FROM org_archive_pending WHERE role=root.recipient)
		 AND NOT EXISTS (SELECT 1 FROM messages a WHERE a.thread_id=root.id AND a.id>p.id
		 AND (a.sender=root.recipient OR a.kind IN ('directive_receipt','handoff_cancel','handoff_request','handoff_check'))
		 AND NOT (a.kind='directive_receipt' AND a.body LIKE '[org:directive-ack %'))
		 AND (root.kind!='directive' OR NOT EXISTS (SELECT 1 FROM workflow_notes r WHERE r.workflow_id=n.workflow_id AND
		 (r.body LIKE '[org:directive-done id='||root.id||' %' OR r.body LIKE '[org:directive-cancel id='||root.id||' %'))))`

// CheckHandoffBatch runs after claim and binding resolution, immediately before
// runtime admission. Discard changed threads and return unaffected ones to the
// queue rather than send a stale coalesced preview or lose another reminder.
func (s *Store) CheckHandoffBatch(ctx context.Context, ids []int64, role string) (bool, error) {
	var stale, keep []int64
	for _, id := range ids {
		var live bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM wake_outbox w WHERE w.id=? AND w.state='attempted' AND w.target_role=? AND `+liveHandoffReminderSQL+`)`, id, role).Scan(&live)
		if err != nil {
			return false, err
		}
		if live {
			keep = append(keep, id)
		} else {
			stale = append(stale, id)
		}
	}
	if len(stale) == 0 {
		return true, nil
	}
	now := time.Now().UTC()
	if err := s.FinishWakeOutbox(ctx, stale, WakeOutboxStateSuperseded, "assignment changed before follow-up", now); err != nil {
		return false, err
	}
	if len(keep) > 0 {
		return false, s.DeferAttemptedWakeOutbox(ctx, keep, "rebuild follow-up batch", now)
	}
	return false, nil
}
