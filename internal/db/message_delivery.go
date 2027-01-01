package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

// DeferMessageNotifications records why no input was attempted. It cannot
// reopen an attempted, uncertain or terminal delivery, or spend retry budget.
func (s *Store) DeferMessageNotifications(ctx context.Context, ids []int64, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE wake_outbox SET last_error=?,updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id=? AND state='pending' AND last_error!=?`, reason, id, reason); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// insertSystemMessageTx sends recipient an inbox message from gitmoot itself.
func insertSystemMessageTx(ctx context.Context, tx *sql.Tx, recipient, body string) error {
	message := Message{Sender: MessageSystemSender, Recipient: recipient, Body: body, Kind: "message", SourceKind: WakeOutboxSourceWorkflowNote}
	_, err := insertWorkflowNoteTx(ctx, tx, WorkflowNote{
		Author:          MessageSystemSender,
		Body:            fmt.Sprintf("[message from=%s to=%s]\n%s", MessageSystemSender, recipient, body),
		AddressedTarget: recipient, Inbox: &message,
	})
	return err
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
	err := retryBusyWrite(writeCtx, func() error {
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
		if err := insertSystemMessageTx(ctx, tx, out.to, out.body); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// SendOrgDirectiveOverdueNotice tells a directive's sender once that the
// directive passed its completion time (#3447). The stamp and the system
// message share ONE transaction: a repeated or concurrent sweep sends nothing
// more, and a failed send stays owed. The stamp matches only a directive that
// is still open, so one that was completed, cancelled, parked or exhausted
// after the sweep listed it returns false and writes nothing.
func (s *Store) SendOrgDirectiveOverdueNotice(ctx context.Context, id int64, sender, body string, now time.Time) (bool, error) {
	sender = strings.TrimSpace(sender)
	if id <= 0 || sender == "" || sender == MessageSystemSender || strings.TrimSpace(body) == "" {
		return false, errors.New("directive overdue notice needs a directive, a sender and a body")
	}
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	sent := false
	err := retryBusyWrite(writeCtx, func() error {
		var err error
		sent, err = s.sendOrgDirectiveOverdueNoticeOnce(writeCtx, id, sender, body, now)
		return err
	})
	return sent, err
}

func (s *Store) sendOrgDirectiveOverdueNoticeOnce(ctx context.Context, id int64, sender, body string, now time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	sent, err := sendOrgDirectiveOverdueNoticeTx(ctx, tx, id, sender, body, now)
	if err != nil || !sent {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func sendOrgDirectiveOverdueNoticeTx(ctx context.Context, tx *sql.Tx, id int64, sender, body string, now time.Time) (bool, error) {
	result, err := tx.ExecContext(ctx, `
 UPDATE workflow_notes SET directive_sender_notified_at = ?
WHERE id = ?
	AND directive_sender_notified_at = ''
	AND TRIM(directive_exhausted_at) = ''
	AND TRIM(directive_parked_at) = ''
	AND substr(body, 1, length('[org:directive ')) = '[org:directive '
	AND NOT EXISTS (
		SELECT 1 FROM workflow_notes r
		WHERE r.workflow_id = workflow_notes.workflow_id AND (
			substr(r.body, 1, length('[org:directive-cancel id=' || workflow_notes.id || ' ')) = '[org:directive-cancel id=' || workflow_notes.id || ' '
			OR substr(r.body, 1, length('[org:directive-done id=' || workflow_notes.id || ' ')) = '[org:directive-done id=' || workflow_notes.id || ' '
		)
	)`, now.UTC().Format(time.RFC3339Nano), id)
	if err != nil {
		return false, err
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return false, err
	}
	if err := insertSystemMessageTx(ctx, tx, sender, body); err != nil {
		return false, err
	}
	return true, nil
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
	err := retryBusyWrite(writeCtx, func() error {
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
		// Match seatWakeHasRoleSender: a mailbox, unlike a role, cannot
		// receive a sender deferral notice.
		result, err := tx.ExecContext(ctx, `
UPDATE wake_outbox SET deferral_notice_at = ?
WHERE id = ? AND state = 'pending' AND deferral_notice_at = ''
	AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.source_kind = wake_outbox.source_kind
		AND m.source_id = wake_outbox.source_id AND m.recipient = wake_outbox.target_role
		AND trim(m.sender) != '' AND m.sender != ? AND trim(m.sender) NOT GLOB ?
		AND lower(trim(m.sender)) != lower(wake_outbox.target_role))`,
			stamp, id, MessageSystemSender, mailboxPrefix+"*")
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
	if err := insertSystemMessageTx(ctx, tx, parent, text); err != nil {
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
	err := retryBusyWrite(writeCtx, func() error {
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
		if err := insertSystemMessageTx(ctx, tx, sender, text); err != nil {
			return nil, err
		}
	}
	return expired, tx.Commit()
}

// A pane delivery always clears last_error (eventRuleSink's delivered case
// through finishWakeOutbox, claimWakeOutboxIDs, FinishWakeOutbox); turn hooks,
// remote clients, owner Grams, and aged-evidence resolutions all write a
// non-empty receipt.
const listRecentDeliveredPaneWakesSQL = `
SELECT id, target_role, attempted_at
FROM wake_outbox
WHERE state = 'delivered'
	AND attempted_at IS NOT NULL
	AND no_turn_notice_at = ''
	AND last_error = ''
	AND attempted_at >= ?
	AND attempted_at <= ?
ORDER BY attempted_at, id`

const listNoTurnEpisodeWakeIDsSQL = `
SELECT id
FROM wake_outbox
WHERE target_role = ? AND no_turn_notice_at != '' AND no_turn_notice_at = ?
ORDER BY id`

const listCarriedMessagesSQL = `
WITH RECURSIVE carried(id, source_kind, source_id, target_role, attempted_at) AS (
	SELECT id, source_kind, source_id, target_role, attempted_at
	FROM wake_outbox
	WHERE id = ?
	UNION
	SELECT child.id, child.source_kind, child.source_id, child.target_role, child.attempted_at
	FROM carried
	JOIN wake_outbox child ON child.coalesced_into = carried.id
	WHERE child.state = 'superseded'
		AND child.coalesced_into IS NOT NULL
		AND child.target_role = carried.target_role
		AND child.attempted_at = carried.attempted_at
)
SELECT m.id, m.sender, m.fyi
FROM carried c
CROSS JOIN messages m
WHERE c.source_kind = 'workflow_note'
	AND m.source_kind = c.source_kind
	AND m.source_id = c.source_id
	AND m.recipient = c.target_role
ORDER BY m.id`

const stampCarriedNoTurnNoticeSQL = `
WITH RECURSIVE carried(id, target_role, attempted_at) AS (
	SELECT id, target_role, attempted_at
	FROM wake_outbox
	WHERE id = ?
	UNION
	SELECT child.id, child.target_role, child.attempted_at
	FROM carried
	JOIN wake_outbox child ON child.coalesced_into = carried.id
	WHERE child.state = 'superseded'
		AND child.coalesced_into IS NOT NULL
		AND child.target_role = carried.target_role
		AND child.attempted_at = carried.attempted_at
)
UPDATE wake_outbox
SET no_turn_notice_at = ?
WHERE id IN (SELECT id FROM carried WHERE id != ?)
	AND no_turn_notice_at = ''
RETURNING id`

// DeliveredPaneWake is a recently delivered pane wake row that has not yet been
// marked as having started no turn.
type DeliveredPaneWake struct {
	ID          int64
	TargetRole  string
	AttemptedAt time.Time
}

// ListRecentDeliveredPaneWakes returns un-noticed delivered pane wake rows
// where last_error is empty and submission (attempted_at) falls in [since, before).
func (s *Store) ListRecentDeliveredPaneWakes(ctx context.Context, since, before time.Time) ([]DeliveredPaneWake, error) {
	// Pad the SQL range by 1s to cover millisecond-vs-nanosecond text encodings
	// and apply exact time bounds below.
	rows, err := s.db.QueryContext(ctx, listRecentDeliveredPaneWakesSQL,
		since.Add(-time.Second).UTC().Format(BlockedEpisodeTimeLayout),
		before.Add(time.Second).UTC().Format(BlockedEpisodeTimeLayout),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeliveredPaneWake
	for rows.Next() {
		var (
			id         int64
			targetRole string
			rawAttempt string
		)
		if err := rows.Scan(&id, &targetRole, &rawAttempt); err != nil {
			return nil, err
		}
		attemptedAt, err := time.Parse(time.RFC3339Nano, rawAttempt)
		if err != nil {
			continue
		}
		if attemptedAt.Before(since) || !attemptedAt.Before(before) {
			continue
		}
		out = append(out, DeliveredPaneWake{ID: id, TargetRole: targetRole, AttemptedAt: attemptedAt})
	}
	return out, rows.Err()
}

// MessageNoTurnNotice describes one stuck episode for one recipient role:
// Episode is the agent's status_since timestamp.
type MessageNoTurnNotice struct {
	TargetRole  string
	Episode     time.Time
	Wakes       []DeliveredPaneWake
	Registered  func(role string) bool
	Watcher     string
	SenderBody  func(messageIDs []int64, submittedAt time.Time) string
	WatcherBody func(senders []string, messageIDs []int64, submittedAt time.Time) string
}

type carriedMessage struct {
	id     int64
	sender string
	fyi    bool
}

func queryCarriedMessages(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, wakeID int64) ([]carriedMessage, error) {
	rows, err := q.QueryContext(ctx, listCarriedMessagesSQL, wakeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []carriedMessage
	for rows.Next() {
		var m carriedMessage
		if err := rows.Scan(&m.id, &m.sender, &m.fyi); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func eligibleNoTurnSender(m carriedMessage, targetRole string, registered func(string) bool) (string, bool) {
	if m.id <= 0 || m.fyi {
		return "", false
	}
	sender := strings.TrimSpace(m.sender)
	if sender == "" || sender == MessageSystemSender || strings.EqualFold(sender, targetRole) {
		return "", false
	}
	if !registered(sender) {
		return "", false
	}
	return sender, true
}

// SendMessageNoTurnNotice stamps no_turn_notice_at with the episode timestamp
// on the qualifying delivered wake rows for TargetRole (and their carried
// superseded rows from the same claim) and inserts one system notice per untold
// sender (and one to Watcher if not yet told in this episode and not already
// receiving a sender notice), all in ONE transaction.
func (s *Store) SendMessageNoTurnNotice(ctx context.Context, notice MessageNoTurnNotice) error {
	notice.TargetRole = strings.ToLower(strings.TrimSpace(notice.TargetRole))
	notice.Watcher = strings.TrimSpace(notice.Watcher)
	if notice.TargetRole == "" || notice.Episode.IsZero() || len(notice.Wakes) == 0 || notice.Registered == nil || notice.SenderBody == nil {
		return errors.New("no-turn notice needs a target role, episode, wake rows, role check and body")
	}
	if notice.Watcher != "" && (notice.Watcher == MessageSystemSender || notice.WatcherBody == nil) {
		return errors.New("no-turn watcher notice needs a role and a body")
	}
	// Pre-filter outside the write transaction so the write transaction stays
	// write-first and never stamps a wake row carrying no eligible role mail.
	var eligible []DeliveredPaneWake
	for _, wake := range notice.Wakes {
		carried, err := queryCarriedMessages(ctx, s.db, wake.ID)
		if err != nil {
			return err
		}
		for _, m := range carried {
			if _, ok := eligibleNoTurnSender(m, notice.TargetRole, notice.Registered); ok {
				eligible = append(eligible, wake)
				break
			}
		}
	}
	if len(eligible) == 0 {
		return nil
	}
	notice.Wakes = eligible
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	return retryBusyWrite(writeCtx, func() error {
		return s.sendMessageNoTurnNoticeOnce(writeCtx, notice)
	})
}

func (s *Store) sendMessageNoTurnNoticeOnce(ctx context.Context, notice MessageNoTurnNotice) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	episodeStamp := notice.Episode.UTC().Format(BlockedEpisodeTimeLayout)
	var stamped []DeliveredPaneWake
	stampedSet := make(map[int64]bool, len(notice.Wakes))
	for _, wake := range notice.Wakes {
		result, err := tx.ExecContext(ctx, `
UPDATE wake_outbox SET no_turn_notice_at = ?
WHERE id = ? AND target_role = ? AND state = 'delivered' AND no_turn_notice_at = ''`,
			episodeStamp, wake.ID, notice.TargetRole)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed > 0 {
			stamped = append(stamped, wake)
			stampedSet[wake.ID] = true
			carriedRows, err := tx.QueryContext(ctx, stampCarriedNoTurnNoticeSQL, wake.ID, episodeStamp, wake.ID)
			if err != nil {
				return err
			}
			for carriedRows.Next() {
				var cid int64
				if err := carriedRows.Scan(&cid); err != nil {
					carriedRows.Close()
					return err
				}
				stampedSet[cid] = true
			}
			if err := carriedRows.Err(); err != nil {
				carriedRows.Close()
				return err
			}
			carriedRows.Close()
		}
	}
	if len(stamped) == 0 {
		return nil
	}

	// Find rows already stamped for this exact status_since episode so each
	// sender and the watcher are told at most once per episode.
	priorRows, err := tx.QueryContext(ctx, listNoTurnEpisodeWakeIDsSQL, notice.TargetRole, episodeStamp)
	if err != nil {
		return err
	}
	var priorIDs []int64
	for priorRows.Next() {
		var id int64
		if err := priorRows.Scan(&id); err != nil {
			priorRows.Close()
			return err
		}
		if !stampedSet[id] {
			priorIDs = append(priorIDs, id)
		}
	}
	if err := priorRows.Err(); err != nil {
		priorRows.Close()
		return err
	}
	priorRows.Close()

	alreadyToldSenders := map[string]bool{}
	watcherAlreadyTold := len(priorIDs) > 0
	for _, pid := range priorIDs {
		carried, err := queryCarriedMessages(ctx, tx, pid)
		if err != nil {
			return err
		}
		for _, m := range carried {
			if sender, ok := eligibleNoTurnSender(m, notice.TargetRole, notice.Registered); ok {
				alreadyToldSenders[strings.ToLower(sender)] = true
			}
		}
	}

	type senderGroup struct {
		canonical string
		msgSet    map[int64]bool
		earliest  time.Time
	}
	bySender := map[string]*senderGroup{}
	allMsgSet := map[int64]bool{}
	var overallEarliest time.Time
	for _, wake := range stamped {
		carried, err := queryCarriedMessages(ctx, tx, wake.ID)
		if err != nil {
			return err
		}
		for _, m := range carried {
			sender, ok := eligibleNoTurnSender(m, notice.TargetRole, notice.Registered)
			if !ok {
				continue
			}
			key := strings.ToLower(sender)
			group := bySender[key]
			if group == nil {
				group = &senderGroup{canonical: sender, msgSet: map[int64]bool{}, earliest: wake.AttemptedAt}
				bySender[key] = group
			}
			group.msgSet[m.id] = true
			if wake.AttemptedAt.Before(group.earliest) {
				group.earliest = wake.AttemptedAt
			}
			allMsgSet[m.id] = true
			if overallEarliest.IsZero() || wake.AttemptedAt.Before(overallEarliest) {
				overallEarliest = wake.AttemptedAt
			}
		}
	}

	senderKeys := make([]string, 0, len(bySender))
	for key := range bySender {
		senderKeys = append(senderKeys, key)
	}
	sort.Strings(senderKeys)

	var allSenders []string
	watcherToldAsSender := false
	for _, key := range senderKeys {
		group := bySender[key]
		allSenders = append(allSenders, group.canonical)
		if alreadyToldSenders[key] {
			continue
		}
		ids := sortedInt64Keys(group.msgSet)
		text := strings.TrimSpace(notice.SenderBody(ids, group.earliest))
		if text == "" {
			return errors.New("no-turn sender notice body is empty")
		}
		if err := insertSystemMessageTx(ctx, tx, group.canonical, text); err != nil {
			return err
		}
		if notice.Watcher != "" && strings.EqualFold(notice.Watcher, group.canonical) {
			watcherToldAsSender = true
		}
	}

	if notice.Watcher != "" && !watcherAlreadyTold && !watcherToldAsSender &&
		!strings.EqualFold(notice.Watcher, notice.TargetRole) &&
		!alreadyToldSenders[strings.ToLower(notice.Watcher)] && len(allMsgSet) > 0 {
		allIDs := sortedInt64Keys(allMsgSet)
		text := strings.TrimSpace(notice.WatcherBody(allSenders, allIDs, overallEarliest))
		if text == "" {
			return errors.New("no-turn watcher notice body is empty")
		}
		if err := insertSystemMessageTx(ctx, tx, notice.Watcher, text); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func sortedInt64Keys(m map[int64]bool) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// DeferAttemptedWakeOutbox releases a claimed batch only after an explicit
// runtime rejection. Unknown receipts must never take this path.
func (s *Store) DeferAttemptedWakeOutbox(ctx context.Context, ids []int64, reason string, at time.Time) error {
	if len(ids) == 0 {
		return errors.New("notification deferral requires at least one outbox id")
	}
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	return retryBusyWrite(writeCtx, func() error {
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
func retryBusyWrite(ctx context.Context, write func() error) error {
	for attempt := 0; ; {
		err := write()
		if err == nil {
			return nil
		}
		if code, ok := sqlitePrimaryCode(err); !ok || code != sqlite3.SQLITE_BUSY {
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
