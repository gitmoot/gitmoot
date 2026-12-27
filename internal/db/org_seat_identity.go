package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// OrgSeatAgentIdentity is the last registered agent an "agent:NAME" seat
// binding resolved to (#2502). Session may be empty when Herdr reported none;
// an empty session is never proof of identity. SessionLocalFile records that
// Session was proven to be a local omp session file when it was observed
// (#2772); rows recorded before that carry no such proof. AlertedBinding is
// the binding whose unresolved state was already reported to the seat's parent.
type OrgSeatAgentIdentity struct {
	Role             string
	AgentName        string
	PaneID           string
	Session          string
	SessionLocalFile bool
	ObservedAt       string
	AlertedBinding   string
}

// GetOrgSeatAgentIdentity returns the recorded identity; ok is false when none
// is recorded.
func (s *Store) GetOrgSeatAgentIdentity(ctx context.Context, role string) (OrgSeatAgentIdentity, bool, error) {
	var id OrgSeatAgentIdentity
	err := s.db.QueryRowContext(ctx, `
SELECT role, agent_name, pane_id, session, session_local_file, observed_at, alerted_binding
FROM org_seat_agent_identity WHERE role = ?`, role).Scan(
		&id.Role, &id.AgentName, &id.PaneID, &id.Session, &id.SessionLocalFile, &id.ObservedAt, &id.AlertedBinding)
	if errors.Is(err, sql.ErrNoRows) {
		return OrgSeatAgentIdentity{}, false, nil
	}
	return id, err == nil, err
}

// RecordOrgSeatAgentIdentity stores what a seat's binding resolved to now,
// replacing any older proof (an empty session replaces it with no proof), and
// ends any unresolved-binding alert episode, including its pending copy to the
// top seat. sessionLocalFile states whether
// session is proven to be a local omp session file.
func (s *Store) RecordOrgSeatAgentIdentity(ctx context.Context, role, agentName, paneID, session string, sessionLocalFile bool, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO org_seat_agent_identity (role, agent_name, pane_id, session, session_local_file, observed_at, alerted_binding)
VALUES (?, ?, ?, ?, ?, ?, '')
ON CONFLICT(role) DO UPDATE SET agent_name = excluded.agent_name, pane_id = excluded.pane_id,
	session = excluded.session, session_local_file = excluded.session_local_file,
	observed_at = excluded.observed_at, alerted_binding = '', alerted_at = ''`,
		role, agentName, paneID, session, sessionLocalFile && strings.TrimSpace(session) != "", now.UTC().Format(time.RFC3339Nano))
	return err
}

// AlertOrgSeatUnreachableOnce sends the system message body, marked urgent, to
// recipient
// unless the seat's unresolved binding was already reported, marking it
// reported in the SAME transaction as the message, so a failure leaves the
// alert pending for the next tick instead of consumed. It works with no
// recorded identity. It returns whether the message was sent.
func (s *Store) AlertOrgSeatUnreachableOnce(ctx context.Context, role, binding, recipient, body string, now time.Time) (bool, error) {
	recipient = strings.TrimSpace(recipient)
	if role == "" || binding == "" || recipient == "" || recipient == MessageSystemSender || strings.TrimSpace(body) == "" {
		return false, fmt.Errorf("seat alert needs a role, binding, recipient and body")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var alerted string
	err = tx.QueryRowContext(ctx, `SELECT alerted_binding FROM org_seat_agent_identity WHERE role = ?`, role).Scan(&alerted)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if alerted == binding {
		return false, nil
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
INSERT INTO org_seat_agent_identity (role, agent_name, pane_id, session, observed_at, alerted_binding, alerted_at)
VALUES (?, '', '', '', ?, ?, ?)
ON CONFLICT(role) DO UPDATE SET alerted_binding = excluded.alerted_binding, alerted_at = excluded.alerted_at`,
		role, stamp, binding, stamp); err != nil {
		return false, err
	}
	if err := insertSeatAlertTx(ctx, tx, recipient, body); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// EscalateOrgSeatUnreachableOnce sends body to recipient when the seat's
// unresolved binding was reported to its parent at least after ago, once per
// report, in one transaction like AlertOrgSeatUnreachableOnce. It returns
// whether the message was sent.
func (s *Store) EscalateOrgSeatUnreachableOnce(ctx context.Context, role, binding, recipient, body string, after time.Duration, now time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var alerted string
	err = tx.QueryRowContext(ctx, `SELECT alerted_at FROM org_seat_agent_identity
WHERE role = ? AND alerted_binding = ? AND alerted_at != ''`, role, binding).Scan(&alerted)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	alertedAt, err := time.Parse(time.RFC3339Nano, alerted)
	if err != nil {
		return false, fmt.Errorf("seat %s alerted_at: %w", role, err)
	}
	if now.Sub(alertedAt) < after {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE org_seat_agent_identity SET alerted_at = '' WHERE role = ?`, role); err != nil {
		return false, err
	}
	if err := insertSeatAlertTx(ctx, tx, recipient, body); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// insertSeatAlertTx files an urgent system message about a seat.
func insertSeatAlertTx(ctx context.Context, tx *sql.Tx, recipient, body string) error {
	message := Message{Sender: MessageSystemSender, Recipient: recipient, Body: body, Kind: "message", SourceKind: WakeOutboxSourceWorkflowNote, Urgent: true}
	_, err := insertWorkflowNoteTx(ctx, tx, WorkflowNote{
		Author:          MessageSystemSender,
		Body:            fmt.Sprintf("[message from=%s to=%s]\n%s", MessageSystemSender, recipient, body),
		AddressedTarget: recipient, Inbox: &message,
	})
	return err
}
