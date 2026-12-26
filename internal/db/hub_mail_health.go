package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// RemoteClientReasonPrefix starts the last_error of a pending wake row whose
// recipient's machine refused it, so the daemon's own pass can tell the
// client's reason from its own and leave it in place (#3347).
const RemoteClientReasonPrefix = "refused by the client on "

// HubMailRole is what one role's mail client on a machine last did.
type HubMailRole struct {
	Role string
	// LastClaimAt is when the client last asked for mail; zero when never.
	LastClaimAt time.Time
	// RefusingSince is when it began to hand every message back; zero while it
	// delivers, has nothing to deliver, or waits for the operator.
	RefusingSince  time.Time
	RefusingReason string
}

// HubMailMachine is one unrevoked machine whose mail client has asked for
// mail at least once.
type HubMailMachine struct {
	ID   int64
	Name string
	// Reported is set while the machine's stall notice is out.
	Reported bool
	Roles    []HubMailRole
}

// RecordHubMailClaim records a client's request for mail and when it was made.
func (s *Store) RecordHubMailClaim(ctx context.Context, machineID int64, role string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertHubWrite(ctx, tx, machineID, role, "notifications.omp.claim", "", now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE hub_machine_roles SET mail_claimed_at = ? WHERE machine_id = ? AND lower(role) = lower(?)`,
		formatWorkspaceTime(now), machineID, role); err != nil {
		return err
	}
	return tx.Commit()
}

// SetHubMailRefusal records that a client refuses the mail it asked for, with
// its reason, or with an empty reason that it does not. The start of an
// ongoing refusal is kept.
func (s *Store) SetHubMailRefusal(ctx context.Context, machineID int64, role, reason string, now time.Time) error {
	if reason == "" {
		_, err := s.db.ExecContext(ctx, `UPDATE hub_machine_roles SET mail_refusing_since = '', mail_refusing_reason = ''
			WHERE machine_id = ? AND lower(role) = lower(?) AND mail_refusing_since != ''`, machineID, role)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE hub_machine_roles
		SET mail_refusing_since = CASE mail_refusing_since WHEN '' THEN ? ELSE mail_refusing_since END, mail_refusing_reason = ?
		WHERE machine_id = ? AND lower(role) = lower(?) AND (mail_refusing_since = '' OR mail_refusing_reason != ?)`,
		formatWorkspaceTime(now), reason, machineID, role, reason)
	return err
}

// ListHubMailMachines returns the unrevoked machines whose client has asked
// for mail, with the roles it asked for.
func (s *Store) ListHubMailMachines(ctx context.Context) ([]HubMailMachine, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.id, m.name, m.mail_stall_reported_at, r.role, r.mail_claimed_at, r.mail_refusing_since, r.mail_refusing_reason
		FROM hub_machines m JOIN hub_machine_roles r ON r.machine_id = m.id
		WHERE m.revoked_at = '' AND r.mail_claimed_at != '' ORDER BY m.id, r.role`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var machines []HubMailMachine
	for rows.Next() {
		var machine HubMailMachine
		var role HubMailRole
		var reported, claimed, refusing string
		if err := rows.Scan(&machine.ID, &machine.Name, &reported, &role.Role, &claimed, &refusing, &role.RefusingReason); err != nil {
			return nil, err
		}
		if role.LastClaimAt, err = parseWorkspaceTime(claimed); err != nil {
			return nil, fmt.Errorf("hub machine %s: %w", machine.Name, err)
		}
		if role.RefusingSince, err = parseWorkspaceTime(refusing); err != nil {
			return nil, fmt.Errorf("hub machine %s: %w", machine.Name, err)
		}
		machine.Reported = reported != ""
		if last := len(machines) - 1; last >= 0 && machines[last].ID == machine.ID {
			machines[last].Roles = append(machines[last].Roles, role)
			continue
		}
		machine.Roles = []HubMailRole{role}
		machines = append(machines, machine)
	}
	return machines, rows.Err()
}

// SendHubMailNotice marks a machine's mail stall as reported, or as over, and
// sends body to each recipient, in one transaction. It returns false and sends
// nothing when the machine is in that state already.
func (s *Store) SendHubMailNotice(ctx context.Context, machineID int64, stalled bool, recipients []string, body string, now time.Time) (bool, error) {
	if strings.TrimSpace(body) == "" {
		return false, errors.New("hub mail notice body is empty")
	}
	query, args := `UPDATE hub_machines SET mail_stall_reported_at = '' WHERE id = ? AND mail_stall_reported_at != ''`, []any{machineID}
	if stalled {
		query, args = `UPDATE hub_machines SET mail_stall_reported_at = ? WHERE id = ? AND mail_stall_reported_at = ''`, []any{formatWorkspaceTime(now), machineID}
	}
	writeCtx, cancel := s.durableWriteContext(ctx, 2)
	defer cancel()
	sent := false
	err := retryNotificationWrite(writeCtx, func() error {
		sent = false
		tx, err := s.db.BeginTx(writeCtx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		result, err := tx.ExecContext(writeCtx, query, args...)
		if err != nil {
			return err
		}
		if changed, err := result.RowsAffected(); err != nil || changed == 0 {
			return err
		}
		for _, recipient := range recipients {
			message := Message{Sender: MessageSystemSender, Recipient: recipient, Body: body, Kind: "message", SourceKind: WakeOutboxSourceWorkflowNote}
			if _, err := insertWorkflowNoteTx(writeCtx, tx, WorkflowNote{
				Author:          MessageSystemSender,
				Body:            fmt.Sprintf("[message from=%s to=%s]\n%s", MessageSystemSender, recipient, body),
				AddressedTarget: recipient, Inbox: &message,
			}); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		sent = true
		return nil
	})
	return sent, err
}
