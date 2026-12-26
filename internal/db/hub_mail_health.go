package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// RemoteClientReasonPrefix starts the last_error of a pending wake row whose
// recipient's machine refused it (#3347).
const RemoteClientReasonPrefix = "refused by the client on "

// DeferRemoteNotifications records reason on pending rows whose recipient is
// on another machine, except on those that machine's client refused after
// clientSince: its own reason says more. It returns the reason each pending
// row now has.
func (s *Store) DeferRemoteNotifications(ctx context.Context, ids []int64, reason string, clientSince time.Time) (map[int64]string, error) {
	reasons := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return reasons, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Take the write lock before reading (like CreateTaskSuccessor): a
	// deferred transaction that reads first fails at once on upgrade when
	// another process commits in between.
	if _, err := tx.ExecContext(ctx, `UPDATE wake_outbox SET id = id WHERE id = ?`, ids[0]); err != nil {
		return nil, err
	}
	for _, id := range ids {
		var current, updated string
		err := tx.QueryRowContext(ctx, `SELECT last_error, updated_at FROM wake_outbox WHERE id = ? AND state = 'pending'`, id).Scan(&current, &updated)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(current, RemoteClientReasonPrefix) {
			at, err := time.Parse(time.RFC3339Nano, updated)
			if err != nil {
				return nil, fmt.Errorf("wake %d: %w", id, err)
			}
			if at.After(clientSince) {
				reasons[id] = current
				continue
			}
		}
		reasons[id] = reason
		if current == reason {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE wake_outbox SET last_error = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ? AND state = 'pending'`, reason, id); err != nil {
			return nil, err
		}
	}
	return reasons, tx.Commit()
}

// HubMailRole is what one role's mail client on a machine last did.
type HubMailRole struct {
	Role string
	// Reported is set while the role's stall notice is out.
	Reported bool
	// LastClaimAt is when the client last asked for mail; zero when never.
	LastClaimAt time.Time
	// RefusingSince and RefusedAt are the first and the last refusal of the
	// current run, zero when the last outcome was a delivery.
	RefusingSince  time.Time
	RefusedAt      time.Time
	RefusingReason string
}

// RefusalStalled reports a run of refusals longer than limit. It is measured
// between two real refusals and only a delivery ends it, so time in which
// nothing was offered or the operator held the mail proves nothing.
func (r HubMailRole) RefusalStalled(limit time.Duration) bool {
	return !r.RefusingSince.IsZero() && r.RefusedAt.Sub(r.RefusingSince) > limit
}

// HubMailMachine is one unrevoked machine whose mail client has asked for
// mail at least once.
type HubMailMachine struct {
	ID    int64
	Name  string
	Roles []HubMailRole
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

// RecordHubMailRefusal records that a client handed a message back, and why.
// Refusals form one run while no more than gap lies between them; a run that
// already lasted longer than gap is kept until a delivery ends it.
func (s *Store) RecordHubMailRefusal(ctx context.Context, machineID int64, role, reason string, now time.Time, gap time.Duration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Take the write lock with the first statement (like FinishOrRetryWakeOutbox):
	// a deferred transaction that reads first fails at once on upgrade when
	// another process commits in between.
	var sinceText, lastText string
	if err := tx.QueryRowContext(ctx, `UPDATE hub_machine_roles SET mail_refusing_reason = ?
		WHERE machine_id = ? AND lower(role) = lower(?)
		RETURNING mail_refusing_since, mail_refused_at`,
		reason, machineID, role).Scan(&sinceText, &lastText); err != nil {
		return err
	}
	since, err := parseWorkspaceTime(sinceText)
	if err != nil {
		return err
	}
	last, err := parseWorkspaceTime(lastText)
	if err != nil {
		return err
	}
	current := HubMailRole{RefusingSince: since, RefusedAt: last}
	if since.IsZero() || (now.Sub(last) > gap && !current.RefusalStalled(gap)) {
		since = now
	}
	if _, err := tx.ExecContext(ctx, `UPDATE hub_machine_roles SET mail_refusing_since = ?, mail_refused_at = ?
		WHERE machine_id = ? AND lower(role) = lower(?)`, formatWorkspaceTime(since), formatWorkspaceTime(now), machineID, role); err != nil {
		return err
	}
	return tx.Commit()
}

// EndHubMailRefusal records that a client delivered a message.
func (s *Store) EndHubMailRefusal(ctx context.Context, machineID int64, role string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hub_machine_roles SET mail_refusing_since = '', mail_refused_at = '', mail_refusing_reason = ''
		WHERE machine_id = ? AND lower(role) = lower(?) AND mail_refusing_since != ''`, machineID, role)
	return err
}

// ListHubMailMachines returns the unrevoked machines whose client has asked
// for mail, with the roles it asked for.
func (s *Store) ListHubMailMachines(ctx context.Context) ([]HubMailMachine, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.id, m.name, r.role, r.mail_claimed_at, r.mail_refusing_since, r.mail_refused_at, r.mail_refusing_reason, r.mail_stall_reported_at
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
		var claimed, refusing, refused, reported string
		if err := rows.Scan(&machine.ID, &machine.Name, &role.Role, &claimed, &refusing, &refused, &role.RefusingReason, &reported); err != nil {
			return nil, err
		}
		if role.LastClaimAt, err = parseWorkspaceTime(claimed); err != nil {
			return nil, fmt.Errorf("hub machine %s: %w", machine.Name, err)
		}
		if role.RefusingSince, err = parseWorkspaceTime(refusing); err != nil {
			return nil, fmt.Errorf("hub machine %s: %w", machine.Name, err)
		}
		if role.RefusedAt, err = parseWorkspaceTime(refused); err != nil {
			return nil, fmt.Errorf("hub machine %s: %w", machine.Name, err)
		}
		role.Reported = reported != ""
		if last := len(machines) - 1; last >= 0 && machines[last].ID == machine.ID {
			machines[last].Roles = append(machines[last].Roles, role)
			continue
		}
		machine.Roles = []HubMailRole{role}
		machines = append(machines, machine)
	}
	return machines, rows.Err()
}

// SendHubMailNotice marks the named roles' mail stalls as reported, or as
// over, and sends body to each recipient, in one transaction. It returns false
// and sends nothing when any named role is already in that state.
func (s *Store) SendHubMailNotice(ctx context.Context, machineID int64, roles []string, stalled bool, recipients []string, body string, now time.Time) (bool, error) {
	if strings.TrimSpace(body) == "" {
		return false, errors.New("hub mail notice body is empty")
	}
	unique := make([]string, 0, len(roles))
	seen := make(map[string]bool, len(roles))
	for _, role := range roles {
		key := strings.ToLower(strings.TrimSpace(role))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, key)
	}
	if len(unique) == 0 {
		return false, errors.New("hub mail notice requires at least one role")
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(unique)), ",")
	query := `UPDATE hub_machine_roles SET mail_stall_reported_at = ''
		WHERE machine_id = ? AND lower(role) IN (` + placeholders + `) AND mail_stall_reported_at != ''`
	args := make([]any, 0, len(unique)+2)
	if stalled {
		query = `UPDATE hub_machine_roles SET mail_stall_reported_at = ?
			WHERE machine_id = ? AND lower(role) IN (` + placeholders + `) AND mail_stall_reported_at = ''`
		args = append(args, formatWorkspaceTime(now), machineID)
	} else {
		args = append(args, machineID)
	}
	for _, role := range unique {
		args = append(args, role)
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
		if changed, err := result.RowsAffected(); err != nil || changed != int64(len(unique)) {
			return err
		}
		for _, recipient := range recipients {
			if err := insertSystemMessageTx(writeCtx, tx, recipient, body); err != nil {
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
