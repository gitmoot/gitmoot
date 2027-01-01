package db

import (
	"context"
	"database/sql"
	"strings"
)

// Notification states of a message to a mailbox. A claim records
// MailboxNoticeUnknown before anything is written to the agent, so a crash in
// between can never lead to a second delivery.
const (
	MailboxNoticeQueued    = "queued"
	MailboxNoticeUnknown   = "delivery_unknown"
	MailboxNoticeDelivered = "delivered"
	MailboxNoticeFailed    = "failed"
)

const mailboxNoticeInFlight = "delivery started; its outcome is not recorded"

// MailboxNoticePreview is how many characters of a message body a notice reads.
const MailboxNoticePreview = 500

// WaitingMailbox is a live mailbox with queued messages. Newest is the id of
// the latest one.
type WaitingMailbox struct {
	Mailbox
	Newest int64
}

// MailboxNotice is one queued message as its recipient is told about it.
type MailboxNotice struct {
	MessageID int64
	// From is the address the recipient can answer, never a mailbox key.
	From        string
	FromMailbox bool
	// Preview is the start of the body; Cut says that the body is longer.
	Preview string
	Cut     bool
	Detail  string
}

// WaitingMailboxes lists the live mailboxes that have queued messages.
func (s *Store) WaitingMailboxes(ctx context.Context) ([]WaitingMailbox, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT '@mailbox:'||b.id,b.host,b.socket,b.agent_id,b.session,b.name,b.address,b.kind,b.pane,b.state,b.owner_ms,q.newest
FROM (SELECT m.recipient AS recipient, MAX(m.id) AS newest
 FROM mailbox_notifications n CROSS JOIN messages m ON m.id=n.message_id
 WHERE n.state='queued' GROUP BY m.recipient) q
JOIN mailboxes b ON b.id=CAST(substr(q.recipient,length('@mailbox:')+1) AS INTEGER)
WHERE b.state='live' ORDER BY q.newest`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var waiting []WaitingMailbox
	for rows.Next() {
		var w WaitingMailbox
		if err := rows.Scan(&w.Key, &w.Host, &w.Socket, &w.ID, &w.Session, &w.Name, &w.Address, &w.Kind, &w.Pane, &w.State, &w.OwnerMS, &w.Newest); err != nil {
			return nil, err
		}
		waiting = append(waiting, w)
	}
	return waiting, rows.Err()
}

// QueuedMailboxNotices returns the oldest queued messages of one mailbox.
func (s *Store) QueuedMailboxNotices(ctx context.Context, key string, limit int) ([]MailboxNotice, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT m.id,COALESCE(b.address,m.sender),b.id IS NOT NULL,substr(m.body,1,?),length(m.body)>?,n.detail
FROM mailbox_notifications n CROSS JOIN messages m ON m.id=n.message_id
LEFT JOIN mailboxes b ON m.sender LIKE '@mailbox:%' AND b.id=CAST(substr(m.sender,length('@mailbox:')+1) AS INTEGER)
WHERE n.state='queued' AND m.recipient=? ORDER BY n.message_id LIMIT ?`, MailboxNoticePreview, MailboxNoticePreview, key, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notices []MailboxNotice
	for rows.Next() {
		var n MailboxNotice
		if err := rows.Scan(&n.MessageID, &n.From, &n.FromMailbox, &n.Preview, &n.Cut, &n.Detail); err != nil {
			return nil, err
		}
		// Seat and local mail have different instructions. Keep delivery in
		// order without ever giving a seat message the local wrapper.
		if len(notices) > 0 && n.FromMailbox != notices[0].FromMailbox {
			break
		}
		notices = append(notices, n)
	}
	return notices, rows.Err()
}

// ClaimMailboxNotices marks queued messages as being delivered to exactly the
// agent described by box. It claims all of them or, when one is no longer
// queued or the mailbox has another pane, session or state by now, none.
func (s *Store) ClaimMailboxNotices(ctx context.Context, box Mailbox, ids []int64) (bool, error) {
	if len(ids) == 0 {
		return false, nil
	}
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	tx, err := s.db.BeginTx(writeCtx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	args := []any{MailboxNoticeUnknown, mailboxNoticeInFlight, strings.TrimPrefix(box.Key, mailboxPrefix), box.Host, box.Socket, box.ID, box.Session, box.Pane}
	claimed, err := updateMailboxNotices(writeCtx, tx, `UPDATE mailbox_notifications SET state=?,detail=?
WHERE state='queued' AND EXISTS(SELECT 1 FROM mailboxes WHERE id=? AND host=? AND socket=? AND agent_id=? AND session=? AND pane=? AND state='live')`, args, ids)
	if err != nil || claimed != int64(len(ids)) {
		return false, err
	}
	return true, tx.Commit()
}

// SettleMailboxNotices records the outcome of claimed messages. Queued is only
// for an attempt that provably wrote nothing.
func (s *Store) SettleMailboxNotices(ctx context.Context, ids []int64, state, detail string) error {
	return s.settleMailboxNotices(ctx, ids, MailboxNoticeUnknown, state, detail)
}

// ExplainMailboxNotices records why unclaimed messages still wait.
func (s *Store) ExplainMailboxNotices(ctx context.Context, ids []int64, detail string) error {
	return s.settleMailboxNotices(ctx, ids, MailboxNoticeQueued, MailboxNoticeQueued, detail)
}

func (s *Store) settleMailboxNotices(ctx context.Context, ids []int64, from, to, detail string) error {
	if len(ids) == 0 {
		return nil
	}
	writeCtx, cancel := s.durableWriteContext(ctx, 1)
	defer cancel()
	_, err := updateMailboxNotices(writeCtx, s.db, `UPDATE mailbox_notifications SET state=?,detail=? WHERE state=?`, []any{to, detail, from}, ids)
	return err
}

func updateMailboxNotices(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, update string, args []any, ids []int64) (int64, error) {
	for _, id := range ids {
		args = append(args, id)
	}
	result, err := db.ExecContext(ctx, update+` AND message_id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
