package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// OrgRolePresence is the last sign of life of a role: the newer of its last
// recorded command and its last sent message (#1785).
type OrgRolePresence struct {
	Role        string `json:"role"`
	LastSeenAt  string `json:"last_seen_at"`
	LastCommand string `json:"last_command"`
}

// orgRolePresenceSQL reads one row per role that ran a recorded command or sent
// a message. Only a few commands record presence, so a seat that worked through
// messages alone looked idle for weeks (#1785). The senders CTE steps from one
// sender to the next through idx_messages_sender_id instead of reading every
// message; both timestamps are CURRENT_TIMESTAMP text and compare as such.
const orgRolePresenceSQL = `
WITH RECURSIVE senders(role) AS (
	SELECT MIN(sender) FROM messages
	UNION ALL
	SELECT (SELECT MIN(sender) FROM messages WHERE sender > senders.role) FROM senders WHERE senders.role IS NOT NULL
),
seen(role, seen_at, command) AS (
	SELECT role, last_seen_at, last_command FROM org_role_presence
	UNION ALL
	SELECT s.role, n.created_at, 'message'
	FROM senders s
	JOIN workflow_notes n ON n.id = (SELECT MAX(id) FROM messages WHERE sender = s.role)
	WHERE s.role <> '` + MessageSystemSender + `'
)
SELECT role, MAX(seen_at), command FROM seen`

func (s *Store) TouchOrgRolePresence(ctx context.Context, role, command string) error {
	// Canonicalize the key (trim+lower). Org role names are validated lowercase
	// (validOrgRoleName), but cfg.Role accepts case-insensitively, so a raw
	// --org-role like "OWNER" must not create a case-variant row the recycle
	// enforcement read (GetOrgRolePresence) would then miss.
	role = strings.ToLower(strings.TrimSpace(role))
	command = strings.TrimSpace(command)
	if role == "" {
		return errors.New("org role is required")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO org_role_presence(role, last_seen_at, last_command)
		VALUES (?, CURRENT_TIMESTAMP, ?)
		ON CONFLICT(role) DO UPDATE SET
			last_seen_at = CURRENT_TIMESTAMP,
			last_command = excluded.last_command`, role, command)
	return err
}

func (s *Store) GetOrgRolePresence(ctx context.Context, role string) (OrgRolePresence, bool, error) {
	var presence OrgRolePresence
	err := s.db.QueryRowContext(ctx, orgRolePresenceSQL+` WHERE role = ? GROUP BY role`, strings.ToLower(strings.TrimSpace(role))).Scan(&presence.Role, &presence.LastSeenAt, &presence.LastCommand)
	if errors.Is(err, sql.ErrNoRows) {
		return OrgRolePresence{}, false, nil
	}
	if err != nil {
		return OrgRolePresence{}, false, err
	}
	return presence, true, nil
}

func (s *Store) ListOrgRolePresence(ctx context.Context) ([]OrgRolePresence, error) {
	rows, err := s.db.QueryContext(ctx, orgRolePresenceSQL+` GROUP BY role ORDER BY role`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []OrgRolePresence
	for rows.Next() {
		var presence OrgRolePresence
		if err := rows.Scan(&presence.Role, &presence.LastSeenAt, &presence.LastCommand); err != nil {
			return nil, err
		}
		result = append(result, presence)
	}
	return result, rows.Err()
}
