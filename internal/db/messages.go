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

// Message is immutable conversation data. Status describes the notification,
// never whether the recipient read, accepted or completed anything.
type Message struct {
	ID                 int64  `json:"id"`
	ThreadID           int64  `json:"thread_id"`
	ReplyTo            int64  `json:"reply_to,omitempty"`
	Sender             string `json:"from"`
	Recipient          string `json:"to"`
	Body               string `json:"message"`
	WorkflowID         string `json:"workflow,omitempty"`
	CreatedAt          string `json:"created_at"`
	Status             string `json:"notification_status"`
	Kind               string `json:"kind"`
	SourceKind         string `json:"source_kind"`
	SourceID           string `json:"source_id"`
	Historical         bool   `json:"historical,omitempty"`
	NotificationReason string `json:"notification_reason,omitempty"`
	Lifecycle          string `json:"lifecycle,omitempty"`
	SourcePayload      string `json:"-"`
	Repo               string `json:"repo,omitempty"`
	PullRequest        int    `json:"pull_request,omitempty"`
	HeadSHA            string `json:"head_sha,omitempty"`
	ReviewPurpose      string `json:"review_purpose,omitempty"`
	SourceJobID        string `json:"source_job_id,omitempty"`
	SourceState        string `json:"source_state,omitempty"`
	ReviewDecision     string `json:"review_decision,omitempty"`
	// Urgent is the sender's mark that the message must wake its recipient at
	// once, never held with routine messages (#3239).
	Urgent bool `json:"urgent,omitempty"`
	// FYI is the sender's mark that the message needs no answer: it waits for
	// the recipient's next turn instead of starting one.
	FYI bool `json:"fyi,omitempty"`
	// NoTurnObserved is true when the message was submitted to a pane and no
	// turn started afterwards (read from wake_outbox.no_turn_notice_at, never
	// a live probe).
	NoTurnObserved bool `json:"no_turn_observed,omitempty"`
	// Local send inputs only. Recheck mutable pane and address bindings in
	// the same transaction that writes the immutable participants.
	Mailbox        *Mailbox `json:"-"`
	MailboxAddress string   `json:"-"`
}

// Only typed decisions from the recipient change ownership. An acknowledgment
// (including a target ack) proves receipt, never acceptance.
const handoffDecisionSQL = `COALESCE((SELECT CASE a.kind WHEN 'handoff_accept' THEN 'accepted'
 WHEN 'handoff_refused' THEN 'refused' ELSE 'blocked' END FROM messages a
 WHERE a.thread_id=root.id AND a.sender=root.recipient AND a.recipient=root.sender
 AND a.kind IN ('handoff_accept','handoff_refused','handoff_blocked')
 ORDER BY a.kind='handoff_accept' DESC,a.id DESC LIMIT 1),'pending')`

const messageSelect = `SELECT m.id,m.thread_id,COALESCE(m.reply_to,0),m.sender,m.recipient,m.body,
 n.workflow_id,n.created_at,
 CASE WHEN mb.state IS NOT NULL THEN mb.state
 WHEN w.id IS NULL THEN CASE WHEN m.recipient='@system' THEN 'not_required' ELSE 'not_notified' END
 WHEN effective.id IS NULL OR (effective.state='superseded' AND effective.last_error LIKE 'coalesced into wake outbox row %')
 THEN 'delivery_unknown' ELSE effective.state END,
 m.kind,m.source_kind,m.source_id,m.historical,
 CASE WHEN mb.state IS NOT NULL THEN mb.detail WHEN w.id IS NULL THEN ''
 WHEN effective.id IS NULL OR (effective.state='superseded' AND effective.last_error LIKE 'coalesced into wake outbox row %')
 THEN 'coalesced notification has an invalid or missing survivor; delivery uncertain'
 WHEN w.state='superseded' AND w.coalesced_into IS NOT NULL
 THEN 'coalesced into wake outbox row '||w.coalesced_into||CASE WHEN effective.last_error!='' THEN ': '||effective.last_error ELSE '' END
 ELSE effective.last_error END,
 CASE root.kind
 WHEN 'directive' THEN CASE
 WHEN EXISTS(SELECT 1 FROM messages receipt JOIN workflow_notes r ON r.id=receipt.id WHERE receipt.thread_id=root.id AND receipt.kind='directive_receipt' AND r.body LIKE '[org:directive-done id='||root.id||' %') THEN 'completed'
 WHEN EXISTS(SELECT 1 FROM messages receipt JOIN workflow_notes r ON r.id=receipt.id WHERE receipt.thread_id=root.id AND receipt.kind='directive_receipt' AND r.body LIKE '[org:directive-cancel id='||root.id||' %') THEN 'cancelled'
 WHEN EXISTS(SELECT 1 FROM workflow_notes d WHERE d.id=root.id AND TRIM(d.directive_parked_at) <> '') THEN 'parked'
 ELSE ` + handoffDecisionSQL + ` END
 WHEN 'handoff' THEN CASE
 WHEN EXISTS(SELECT 1 FROM messages a WHERE a.thread_id=root.id AND a.kind='handoff_done' AND a.sender=root.recipient) THEN 'completed'
 WHEN EXISTS(SELECT 1 FROM messages a WHERE a.thread_id=root.id AND a.kind='handoff_cancel' AND a.sender=root.sender) THEN 'cancelled'
 ELSE ` + handoffDecisionSQL + ` END
 WHEN 'escalation' THEN CASE WHEN EXISTS(SELECT 1 FROM messages receipt JOIN workflow_notes r ON r.id=receipt.id WHERE receipt.thread_id=root.id AND receipt.kind='escalation_receipt' AND r.body LIKE '[org:escalate-resolved id='||root.id||' %') THEN 'resolved' ELSE 'open' END
 ELSE '' END, m.source_payload, m.urgent, m.fyi,
 CASE WHEN COALESCE(w.no_turn_notice_at, '') != '' THEN 1 ELSE 0 END
 FROM messages m JOIN messages root ON root.id=m.thread_id
 JOIN workflow_notes n ON n.id=m.id
 LEFT JOIN mailbox_notifications mb ON mb.message_id=m.id
 LEFT JOIN wake_outbox w ON w.source_kind=m.source_kind AND w.source_id=m.source_id AND w.target_role=m.recipient
 LEFT JOIN wake_outbox effective ON effective.id = (
 WITH RECURSIVE batch(id, state, coalesced_into) AS (
   SELECT w.id, w.state, w.coalesced_into WHERE w.id IS NOT NULL
   UNION
   SELECT parent.id, parent.state, parent.coalesced_into
   FROM batch JOIN wake_outbox parent ON parent.id=batch.coalesced_into
   WHERE batch.state='superseded'
     AND parent.target_role=w.target_role AND parent.coalesce_key=w.coalesce_key
 )
 SELECT id FROM batch WHERE state!='superseded' OR coalesced_into IS NULL LIMIT 1
 )`

func scanMessage(row interface{ Scan(...any) error }) (Message, error) {
	var m Message
	err := row.Scan(&m.ID, &m.ThreadID, &m.ReplyTo, &m.Sender, &m.Recipient, &m.Body, &m.WorkflowID, &m.CreatedAt, &m.Status, &m.Kind, &m.SourceKind, &m.SourceID, &m.Historical, &m.NotificationReason, &m.Lifecycle, &m.SourcePayload, &m.Urgent, &m.FYI, &m.NoTurnObserved)
	if err == nil {
		err = populateMessageProvenance(&m)
	}
	switch m.Status {
	case WakeOutboxStatePending:
		m.Status = "queued"
	case WakeOutboxStateAttempted:
		m.Status = "submitting"
	case WakeOutboxStateDelivered:
		m.Status = "submitted"
	case WakeOutboxStateDeliveryUnknown:
		m.Status = "uncertain"
	case WakeOutboxStateSuperseded:
		m.Status = "resolved"
		if strings.HasPrefix(m.NotificationReason, WakeExpiredReasonPrefix) {
			m.Status = "stopped"
		}
	}
	return m, err
}

// CreateMessage commits the immutable message, its journal representation and
// existing notification obligation together. Role authorization is the CLI's
// responsibility; participant routing is derived here rather than caller text.
func (s *Store) CreateMessage(ctx context.Context, input Message) (Message, error) {
	return s.createMessage(ctx, input, nil, "message")
}

// CreateHubMessage is CreateMessage for a write that arrived through the hub
// API (#2710). The hub_writes row naming the machine and role is committed in
// the same transaction, so a remote message never exists without its
// attribution, and a failed attribution leaves no message behind.
func (s *Store) CreateHubMessage(ctx context.Context, input Message, origin HubWriteOrigin) (Message, error) {
	if origin.MachineID <= 0 || strings.TrimSpace(origin.Action) == "" {
		return Message{}, errors.New("hub message requires its machine and action")
	}
	return s.createMessage(ctx, input, &origin, "message")
}

func (s *Store) createMessage(ctx context.Context, input Message, origin *HubWriteOrigin, kind string) (Message, error) {
	input.Sender = strings.TrimSpace(input.Sender)
	input.Recipient = strings.TrimSpace(input.Recipient)
	if input.Sender == "" || strings.TrimSpace(input.Body) == "" || len(input.Body) > 16000 {
		return Message{}, fmt.Errorf("message requires a sender and 1–16000 bytes of text")
	}
	if input.ReplyTo < 0 {
		return Message{}, fmt.Errorf("invalid reply id")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()
	if input.ReplyTo > 0 {
		// Reserve the writer before reading the parent. A read-first reply
		// cannot wait safely when upgrading its SQLite snapshot to write.
		// This changes no message content and never retries an insertion.
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET id=id WHERE id=?`, input.ReplyTo); err != nil {
			return Message{}, fmt.Errorf("reserve message reply writer: %w", err)
		}
		parent, err := scanMessage(tx.QueryRowContext(ctx, messageSelect+` WHERE m.id=? AND (m.sender=? OR m.recipient=?)`, input.ReplyTo, input.Sender, input.Sender))
		if err != nil {
			return Message{}, fmt.Errorf("reply parent unavailable to this role: %w", err)
		}
		if input.Recipient != "" || input.WorkflowID != "" {
			return Message{}, fmt.Errorf("reply recipient and workflow are inherited")
		}
		input.Recipient = parent.Sender
		if input.Sender == parent.Sender {
			input.Recipient = parent.Recipient
		}
		input.ThreadID = parent.ThreadID
		input.WorkflowID = parent.WorkflowID
	} else {
		if input.ThreadID != 0 {
			return Message{}, fmt.Errorf("thread id is assigned by the store")
		}
		if input.WorkflowID != "" {
			var exists bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_meta WHERE workflow_id=?) OR EXISTS(SELECT 1 FROM jobs WHERE workflow_id=?) OR EXISTS(SELECT 1 FROM workflow_notes WHERE workflow_id=?)`, input.WorkflowID, input.WorkflowID, input.WorkflowID).Scan(&exists)
			if err != nil {
				return Message{}, err
			}
			if !exists {
				return Message{}, fmt.Errorf("workflow %q is not registered", input.WorkflowID)
			}
		}
	}
	if input.Recipient == "" || input.Recipient == input.Sender {
		return Message{}, fmt.Errorf("message requires a distinct recipient")
	}
	if IsMailboxKey(input.Sender) || IsMailboxKey(input.Recipient) {
		if origin != nil || kind != "message" || input.WorkflowID != "" {
			return Message{}, errors.New("mailboxes support ordinary local messages only")
		}
		if err := validateMailboxMessage(ctx, tx, input); err != nil {
			return Message{}, err
		}
		if IsMailboxKey(input.Sender) && IsMailboxKey(input.Recipient) {
			if err := countMailboxMessage(ctx, tx, input.Sender, input.Recipient); err != nil {
				return Message{}, err
			}
		}
	}
	input.Kind = kind
	input.SourceKind = WakeOutboxSourceWorkflowNote
	input.SourceID = ""
	input.SourcePayload = ""
	input.Historical = false
	target := input.Recipient
	if target == MessageSystemSender {
		target = ""
	}
	// The journal wrapper prevents directive-looking conversation text from
	// becoming a formal control note. The structured row retains the exact body.
	noteID, err := insertWorkflowNoteTx(ctx, tx, WorkflowNote{
		WorkflowID: input.WorkflowID, Author: input.Sender,
		Body:            fmt.Sprintf("[message from=%s to=%s]\n%s", input.Sender, input.Recipient, input.Body),
		AddressedTarget: target, Inbox: &input,
	})
	if err != nil {
		return Message{}, err
	}
	if origin != nil {
		if err := insertHubWrite(ctx, tx, origin.MachineID, input.Sender, origin.Action, "message:"+strconv.FormatInt(noteID, 10), time.Now().UTC()); err != nil {
			return Message{}, fmt.Errorf("record hub write: %w", err)
		}
	}

	if err = tx.Commit(); err != nil {
		return Message{}, err
	}
	return s.GetMessage(ctx, noteID, input.Sender)
}

func (s *Store) GetMessage(ctx context.Context, id int64, role string) (Message, error) {
	if id <= 0 || role == "" {
		return Message{}, sql.ErrNoRows
	}
	return scanMessage(s.db.QueryRowContext(ctx, messageSelect+` WHERE m.id=? AND (m.sender=? OR m.recipient=?)`, id, role, role))
}

// MessageAnswersRecipient reports whether message id replies to a message its
// recipient sent.
func (s *Store) MessageAnswersRecipient(ctx context.Context, id int64) (bool, error) {
	var answers bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m JOIN messages asked ON asked.id=m.reply_to
		WHERE m.id=? AND asked.sender=m.recipient)`, id).Scan(&answers)
	return answers, err
}

// CountMessageRecipients is how many roles got the text of message id from its
// sender. It looks only at messages stored near it, which is where the copies
// of one mail to many are, so it stays cheap on a large table.
func (s *Store) CountMessageRecipients(ctx context.Context, id int64) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT copy.recipient) FROM messages m JOIN messages copy
		ON copy.id BETWEEN m.id-1000 AND m.id+1000 AND copy.sender=m.sender AND copy.body=m.body
		WHERE m.id=?`, id).Scan(&count)
	return count, err
}

// ListMessages is an inbox, not a read receipt. A before-id cursor remains stable
// as newer messages arrive. The caller can request the next older page.
func (s *Store) ListMessages(ctx context.Context, role string, before int64, limit int) ([]Message, error) {
	if role == "" || before < 0 || limit < 1 || limit > 100 {
		return nil, errors.New("inbox requires a role, nonnegative cursor and limit 1–100")
	}
	query := messageSelect + ` WHERE m.recipient=?`
	args := []any{role}
	if before > 0 {
		query += ` AND m.id<?`
		args = append(args, before)
	}
	query += ` ORDER BY m.id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Message, 0)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
