package db

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// DeferMessageNotifications records why no input was attempted. It cannot
// reopen an attempted, uncertain or terminal delivery, or spend retry budget.
// With keepClientReason a row keeps the reason its machine's client gave.
func (s *Store) DeferMessageNotifications(ctx context.Context, ids []int64, reason string, keepClientReason bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE wake_outbox SET last_error=?,updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id=? AND state='pending' AND last_error!=? AND NOT (? AND substr(last_error,1,length(?))=?)`,
			reason, id, reason, keepClientReason, RemoteClientReasonPrefix, RemoteClientReasonPrefix); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MessageDeferralNotice is the notice one held wake row owes (#2574, #3136).
type MessageDeferralNotice struct {
	WakeID int64
	// Sender is the role that sent the row's inbox message; it gets Body.
	Sender, Body string
	// Watcher, when set, is a role that watches held wakes ([org]
	// held_wake_watcher); it gets WatcherBody in the same transaction.
	Watcher, WatcherBody string
}

// SendMessageDeferralNotice tells a message's sender, and the watcher if the
// notice names one, that its wake is still undelivered (#2574, #3136). It
// stamps the wake row and inserts the system messages in ONE transaction, so
// a notice is sent at most once per row and a failed send stays owed for the
// next drain. The stamp is written first and only matches a still-pending,
// not-yet-noticed row whose inbox message was sent by notice.Sender; any other
// row returns false and writes nothing.
func (s *Store) SendMessageDeferralNotice(ctx context.Context, notice MessageDeferralNotice, now time.Time) (bool, error) {
	notice.Sender, notice.Watcher = strings.TrimSpace(notice.Sender), strings.TrimSpace(notice.Watcher)
	if notice.WakeID <= 0 || notice.Sender == "" || notice.Sender == MessageSystemSender || strings.TrimSpace(notice.Body) == "" {
		return false, errors.New("message deferral notice needs a wake row, a sender and a body")
	}
	if notice.Watcher != "" && (notice.Watcher == MessageSystemSender || strings.TrimSpace(notice.WatcherBody) == "") {
		return false, errors.New("message deferral notice to a watcher needs a role and a body")
	}
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	sent := false
	err := retryNotificationWrite(writeCtx, func() error {
		var err error
		sent, err = s.sendMessageDeferralNoticeOnce(writeCtx, notice, now)
		return err
	})
	return sent, err
}

func (s *Store) sendMessageDeferralNoticeOnce(ctx context.Context, notice MessageDeferralNotice, now time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
UPDATE wake_outbox SET deferral_notice_at = ?
WHERE id = ? AND state = 'pending' AND deferral_notice_at = ''
	AND EXISTS (SELECT 1 FROM messages m WHERE m.source_kind = wake_outbox.source_kind
		AND m.source_id = wake_outbox.source_id AND m.recipient = wake_outbox.target_role AND m.sender = ?)`,
		now.UTC().Format(time.RFC3339Nano), notice.WakeID, notice.Sender)
	if err != nil {
		return false, err
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return false, err
	}
	for _, out := range []struct{ to, body string }{{notice.Sender, notice.Body}, {notice.Watcher, notice.WatcherBody}} {
		if out.to == "" {
			continue
		}
		message := Message{Sender: MessageSystemSender, Recipient: out.to, Body: out.body, Kind: "message", SourceKind: WakeOutboxSourceWorkflowNote}
		if _, err := insertWorkflowNoteTx(ctx, tx, WorkflowNote{
			Author:          MessageSystemSender,
			Body:            fmt.Sprintf("[message from=%s to=%s]\n%s", MessageSystemSender, out.to, out.body),
			AddressedTarget: out.to, Inbox: &message,
		}); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// SendSeatWakeStallNotice tells a seat's org parent that wakes for the seat
// are still undelivered (#3009). It stamps deferral_notice_at on every row in
// wakeIDs that is still pending, unstamped and carries no message from another
// role (whose sender is told instead), then inserts ONE system message to
// parent whose text body builds from the rows actually stamped, all in one
// transaction: each row is reported at most once, and a failed send leaves
// every row owed. When no row qualifies any more it returns false and writes
// nothing.
func (s *Store) SendSeatWakeStallNotice(ctx context.Context, wakeIDs []int64, parent string, body func(stamped []int64) string, now time.Time) (bool, error) {
	parent = strings.TrimSpace(parent)
	if len(wakeIDs) == 0 || parent == "" || parent == MessageSystemSender || body == nil {
		return false, errors.New("seat wake stall notice needs wake rows, a parent and a body")
	}
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	sent := false
	err := retryNotificationWrite(writeCtx, func() error {
		var err error
		sent, err = s.sendSeatWakeStallNoticeOnce(writeCtx, wakeIDs, parent, body, now)
		return err
	})
	return sent, err
}

func (s *Store) sendSeatWakeStallNoticeOnce(ctx context.Context, wakeIDs []int64, parent string, body func([]int64) string, now time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	stamp := now.UTC().Format(time.RFC3339Nano)
	var stamped []int64
	for _, id := range wakeIDs {
		// A role sender is a non-empty sender other than the system and the
		// recipient itself, matching the drain's seatWakeHasRoleSender.
		result, err := tx.ExecContext(ctx, `
UPDATE wake_outbox SET deferral_notice_at = ?
WHERE id = ? AND state = 'pending' AND deferral_notice_at = ''
	AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.source_kind = wake_outbox.source_kind
		AND m.source_id = wake_outbox.source_id AND m.recipient = wake_outbox.target_role
		AND trim(m.sender) != '' AND m.sender != ? AND lower(trim(m.sender)) != lower(wake_outbox.target_role))`,
			stamp, id, MessageSystemSender)
		if err != nil {
			return false, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		if changed > 0 {
			stamped = append(stamped, id)
		}
	}
	if len(stamped) == 0 {
		return false, nil
	}
	text := body(stamped)
	if strings.TrimSpace(text) == "" {
		return false, errors.New("seat wake stall notice body is empty")
	}
	message := Message{Sender: MessageSystemSender, Recipient: parent, Body: text, Kind: "message", SourceKind: WakeOutboxSourceWorkflowNote}
	if _, err := insertWorkflowNoteTx(ctx, tx, WorkflowNote{
		Author:          MessageSystemSender,
		Body:            fmt.Sprintf("[message from=%s to=%s]\n%s", MessageSystemSender, parent, text),
		AddressedTarget: parent, Inbox: &message,
	}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// WakeExpiredReasonPrefix starts the reason of every wake row
// ExpireUndeliverableWakeOutbox ends, so the inbox can tell a stopped wake
// from one that a resolution or coalescing superseded.
const WakeExpiredReasonPrefix = "wake expired: "

// ExpiredWake is one wake row ExpireUndeliverableWakeOutbox took out of
// pending, with the reason it was given (without WakeExpiredReasonPrefix).
// MessageID and Sender are zero when no inbox message carries it.
type ExpiredWake struct {
	ID         int64
	TargetRole string
	MessageID  int64
	Sender     string
	Reason     string
}

// WakeExpiry names one wake row to expire and the reason recorded on it.
type WakeExpiry struct {
	ID     int64
	Reason string
}

// ExpireUndeliverableWakeOutbox ends the wake of still-pending rows whose
// recipient cannot take one (#2817): each becomes superseded with
// WakeExpiredReasonPrefix and its reason, and every sender registered accepts
// gets ONE system message, built by body, that lists its messages among those
// rows. Both happen in one transaction, and only a row this call moves out of
// pending is listed, so no sender is told twice about a row and a failed
// notice leaves the row pending for the next drain. The inbox message itself
// is untouched: only the wake stops. A directive's TTL nudge does not revive
// such a row (insertWakeOutboxTx).
func (s *Store) ExpireUndeliverableWakeOutbox(ctx context.Context, wakes []WakeExpiry, registered func(string) bool, body func(sender string, wakes []ExpiredWake) string) ([]ExpiredWake, error) {
	if len(wakes) == 0 || registered == nil || body == nil {
		return nil, errors.New("wake expiry needs rows, a sender filter and a notice body")
	}
	rows := make([]WakeExpiry, 0, len(wakes))
	for _, wake := range wakes {
		reason := strings.TrimSpace(wake.Reason)
		if reason == "" {
			return nil, fmt.Errorf("wake expiry of row %d needs a reason", wake.ID)
		}
		rows = append(rows, WakeExpiry{ID: wake.ID, Reason: WakeExpiredReasonPrefix + reason})
	}
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	var expired []ExpiredWake
	err := retryNotificationWrite(writeCtx, func() error {
		var err error
		expired, err = s.expireUndeliverableWakeOutboxOnce(writeCtx, rows, registered, body)
		return err
	})
	return expired, err
}

func (s *Store) expireUndeliverableWakeOutboxOnce(ctx context.Context, wakes []WakeExpiry, registered func(string) bool, body func(string, []ExpiredWake) string) ([]ExpiredWake, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var expired []ExpiredWake
	bySender := map[string][]ExpiredWake{}
	for _, row := range wakes {
		id := row.ID
		result, err := tx.ExecContext(ctx, `UPDATE wake_outbox SET state='superseded',coalesced_into=NULL,last_error=?,
	finished_at=strftime('%Y-%m-%dT%H:%M:%fZ','now'),updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id=? AND state='pending'`, row.Reason, id)
		if err != nil {
			return nil, err
		}
		if changed, err := result.RowsAffected(); err != nil {
			return nil, err
		} else if changed == 0 {
			continue
		}
		wake := ExpiredWake{ID: id, Reason: strings.TrimPrefix(row.Reason, WakeExpiredReasonPrefix)}
		if err := tx.QueryRowContext(ctx, `SELECT w.target_role, COALESCE(m.id,0), COALESCE(m.sender,'')
FROM wake_outbox w LEFT JOIN messages m ON m.source_kind=w.source_kind AND m.source_id=w.source_id AND m.recipient=w.target_role
WHERE w.id=? ORDER BY m.id LIMIT 1`, id).Scan(&wake.TargetRole, &wake.MessageID, &wake.Sender); err != nil {
			return nil, err
		}
		expired = append(expired, wake)
		sender := strings.TrimSpace(wake.Sender)
		if wake.MessageID > 0 && sender != "" && sender != MessageSystemSender &&
			!strings.EqualFold(sender, strings.TrimSpace(wake.TargetRole)) && registered(sender) {
			bySender[sender] = append(bySender[sender], wake)
		}
	}
	senders := make([]string, 0, len(bySender))
	for sender := range bySender {
		senders = append(senders, sender)
	}
	sort.Strings(senders)
	for _, sender := range senders {
		text := body(sender, bySender[sender])
		message := Message{Sender: MessageSystemSender, Recipient: sender, Body: text, Kind: "message", SourceKind: WakeOutboxSourceWorkflowNote}
		if _, err := insertWorkflowNoteTx(ctx, tx, WorkflowNote{
			Author:          MessageSystemSender,
			Body:            fmt.Sprintf("[message from=%s to=%s]\n%s", MessageSystemSender, sender, text),
			AddressedTarget: sender, Inbox: &message,
		}); err != nil {
			return nil, err
		}
	}
	return expired, tx.Commit()
}

// DeferAttemptedWakeOutbox releases a claimed batch only after an explicit
// runtime rejection. Unknown receipts must never take this path.
func (s *Store) DeferAttemptedWakeOutbox(ctx context.Context, ids []int64, reason string, at time.Time) error {
	if len(ids) == 0 {
		return errors.New("notification deferral requires at least one outbox id")
	}
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	return retryNotificationWrite(writeCtx, func() error {
		return s.deferAttemptedWakeOutboxOnce(writeCtx, ids, reason, at)
	})
}

func (s *Store) deferAttemptedWakeOutboxOnce(writeCtx context.Context, ids []int64, reason string, at time.Time) error {
	tx, err := s.db.BeginTx(writeCtx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	query, args, err := wakeOutboxIDUpdateStamps(`
UPDATE wake_outbox
SET state = 'pending', coalesced_into = NULL, last_error = ?, attempted_at = NULL, finished_at = NULL,
	attempt_count = attempt_count - 1, updated_at = ?
WHERE state = 'attempted' AND attempt_count > 0 AND id IN (`, ids, at, 1, strings.TrimSpace(reason))
	if err != nil {
		return err
	}
	if err := execWakeOutboxRowUpdate(writeCtx, tx, query, args, len(ids), "defer"); err != nil {
		return err
	}
	return tx.Commit()
}

// Retry only SQLite BUSY outcomes: the statement/transaction did not commit.
// The caller owns one absolute durability budget for all attempts. No transport
// operation belongs inside this callback, and ambiguous I/O/commit errors are
// deliberately not replayed.
func retryNotificationWrite(ctx context.Context, write func() error) error {
	for attempt := 0; ; {
		err := write()
		if err == nil {
			return nil
		}
		var sqliteErr interface{ Code() int }
		if !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != 5 {
			return err
		}
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
		seqConflictBackoff(attempt)
		if attempt < 6 {
			attempt++
		}
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
	}
}
