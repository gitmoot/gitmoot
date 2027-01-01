package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Mailbox.Key is the participant recorded on messages, never an address or
// org role. Only (Host, ID) survives all pane, session and name changes.
type Mailbox struct {
	Key, Host, Socket, ID, Session, Name, Address, Kind, Pane, State string
	OwnerMS                                                          int64
}

const mailboxPrefix = "@mailbox:"

func IsMailboxKey(s string) bool { return strings.HasPrefix(s, mailboxPrefix) }

const mailboxSelect = `SELECT '@mailbox:'||id,host,socket,agent_id,session,name,address,kind,pane,state,owner_ms FROM mailboxes`

func scanMailbox(row interface{ Scan(...any) error }) (Mailbox, error) {
	var m Mailbox
	err := row.Scan(&m.Key, &m.Host, &m.Socket, &m.ID, &m.Session, &m.Name, &m.Address, &m.Kind, &m.Pane, &m.State, &m.OwnerMS)
	return m, err
}
func (s *Store) MailboxByPane(ctx context.Context, socket, pane string) (Mailbox, error) {
	return scanMailbox(s.db.QueryRowContext(ctx, mailboxSelect+` WHERE socket=? AND pane=? AND state='live'`, socket, pane))
}
func (s *Store) MailboxByKey(ctx context.Context, key string) (Mailbox, error) {
	if !IsMailboxKey(key) {
		return Mailbox{}, sql.ErrNoRows
	}
	return scanMailbox(s.db.QueryRowContext(ctx, mailboxSelect+` WHERE id=?`, strings.TrimPrefix(key, mailboxPrefix)))
}

const mailboxAddressSQL = mailboxSelect + ` WHERE address=? OR id=(SELECT mailbox_id FROM mailbox_aliases WHERE address=?)`

func (s *Store) MailboxByAddress(ctx context.Context, address string) (Mailbox, error) {
	return scanMailbox(s.db.QueryRowContext(ctx, mailboxAddressSQL, address, address))
}

type mailboxReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func listMailboxes(ctx context.Context, q mailboxReader) ([]Mailbox, error) {
	rows, err := q.QueryContext(ctx, mailboxSelect+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var boxes []Mailbox
	for rows.Next() {
		m, err := scanMailbox(rows)
		if err != nil {
			return nil, err
		}
		boxes = append(boxes, m)
	}
	return boxes, rows.Err()
}
func (s *Store) ListMailboxes(ctx context.Context) ([]Mailbox, error) {
	return listMailboxes(ctx, s.db)
}

// Reserve the SQLite writer before any binding read. A deferred transaction
// that reads first cannot safely upgrade its snapshot under concurrent sync.
func lockMailboxes(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE mailboxes SET id=id WHERE 0`)
	return err
}
func validateMailboxMessage(ctx context.Context, tx *sql.Tx, in Message) error {
	if err := lockMailboxes(ctx, tx); err != nil {
		return err
	}
	if IsMailboxKey(in.Sender) {
		m := in.Mailbox
		if m == nil || m.Key != in.Sender {
			return errors.New("mailbox sender requires a live pane")
		}
		current, err := scanMailbox(tx.QueryRowContext(ctx, mailboxSelect+` WHERE socket=? AND pane=? AND state='live'`, m.Socket, m.Pane))
		if err != nil || current.Key != in.Sender || current.Session != m.Session {
			return errors.New("mailbox pane changed; send again from the current pane")
		}
	}
	if IsMailboxKey(in.Recipient) && in.ReplyTo == 0 {
		current, err := scanMailbox(tx.QueryRowContext(ctx, mailboxAddressSQL, in.MailboxAddress, in.MailboxAddress))
		if err != nil || current.Key != in.Recipient {
			return errors.New("mailbox address changed; check message peers")
		}
	}
	return nil
}

type MailboxResult struct {
	ID      string `json:"id"`
	Address string `json:"address"`
	Seat    bool   `json:"seat"`
	Waiting int    `json:"waiting"`
	Inbox   string `json:"inbox,omitempty"`
}

// SyncMailboxes applies one complete server snapshot. Reserve unchanged live
// addresses first. A closed agent keeps its address until it is reclaimed;
// changing that address never changes the recipient of an existing message.
func (s *Store) SyncMailboxes(ctx context.Context, host, socket string, agents []Mailbox, seats map[string]string, reserved []string) ([]MailboxResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := lockMailboxes(ctx, tx); err != nil {
		return nil, err
	}
	old, err := listMailboxes(ctx, tx)
	if err != nil {
		return nil, err
	}
	next := slices.Clone(old)
	byID := make(map[string]int, len(agents))
	for i, m := range old {
		// Host + ID follows a terminal to a new socket. The snapshot only
		// replaces bindings on its own socket, including any previous host.
		if m.Host == host {
			byID[m.ID] = i
		}
		if m.Socket == socket {
			next[i].State = "closed"
		}
	}
	out := make([]MailboxResult, len(agents))
	for i, a := range agents {
		out[i].ID = a.ID
		if seat := seats[a.Pane]; seat != "" {
			if j, ok := byID[a.ID]; ok {
				next[j].State = "closed"
			}
			out[i].Address = seat
			out[i].Seat = true
			continue
		}
		a.Host, a.Socket = host, socket
		if j, ok := byID[a.ID]; ok {
			a.Key = old[j].Key
			a.OwnerMS = max(a.OwnerMS, old[j].OwnerMS)
			if a.Name == old[j].Name {
				a.Address = old[j].Address
			}
			next[j] = a
		} else {
			byID[a.ID] = len(next)
			next = append(next, a)
		}
	}
	taken := make(map[string]bool, len(next)+len(reserved))
	for _, name := range reserved {
		taken[strings.ToLower(name)] = true
	}
	for _, state := range []string{"live", "asleep", "closed"} {
		for i, m := range next {
			if m.State != state || m.Address == "" {
				continue
			}
			name := strings.ToLower(m.Address)
			if taken[name] {
				next[i].Address = ""
			} else {
				taken[name] = true
			}
		}
		for i, m := range next {
			if m.State != state || m.Address != "" {
				continue
			}
			address := m.Name
			for n := 2; taken[strings.ToLower(address)]; n++ {
				address = m.Name + "-" + strconv.Itoa(n)
			}
			taken[strings.ToLower(address)] = true
			next[i].Address = address
		}
	}
	// Release changing bindings first: a single snapshot may swap names or panes.
	for i, m := range old {
		if m == next[i] {
			continue
		}
		id := strings.TrimPrefix(m.Key, mailboxPrefix)
		if _, err := tx.ExecContext(ctx, `UPDATE mailboxes SET state='closed',address=? WHERE id=?`, m.Key, id); err != nil {
			return nil, err
		}
		if !taken[strings.ToLower(m.Address)] {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mailbox_aliases(address,mailbox_id) VALUES(?,?) ON CONFLICT(address) DO UPDATE SET mailbox_id=excluded.mailbox_id`, m.Address, id); err != nil {
				return nil, err
			}
		}
	}
	for i, m := range next {
		if i < len(old) && m == old[i] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO mailboxes(host,socket,agent_id,session,name,address,kind,pane,state,owner_ms) VALUES(?,?,?,?,?,?,?,?,?,?)
   ON CONFLICT(host,agent_id) DO UPDATE SET socket=excluded.socket,session=excluded.session,name=excluded.name,address=excluded.address,
   kind=excluded.kind,pane=excluded.pane,state=excluded.state,owner_ms=excluded.owner_ms`, m.Host, m.Socket, m.ID, m.Session, m.Name, m.Address, m.Kind, m.Pane, m.State, m.OwnerMS); err != nil {
			return nil, fmt.Errorf("sync mailbox %q: %w", m.ID, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mailbox_aliases WHERE address IN (SELECT address FROM mailboxes)`); err != nil {
		return nil, err
	}
	for _, name := range reserved {
		if _, err := tx.ExecContext(ctx, `DELETE FROM mailbox_aliases WHERE address=?`, name); err != nil {
			return nil, err
		}
	}
	waiting, err := mailboxWaiting(ctx, tx)
	if err != nil {
		return nil, err
	}
	for i, r := range out {
		if !r.Seat {
			m := next[byID[r.ID]]
			out[i].Address = m.Address
			out[i].Waiting = waiting[m.Key]
		}
	}
	return out, tx.Commit()
}

func mailboxWaiting(ctx context.Context, tx *sql.Tx) (map[string]int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.recipient,count(*) FROM mailbox_notifications n JOIN messages m ON m.id=n.message_id WHERE n.state='queued' GROUP BY m.recipient`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]int)
	for rows.Next() {
		var key string
		var n int
		if err := rows.Scan(&key, &n); err != nil {
			return nil, err
		}
		counts[key] = n
	}
	return counts, rows.Err()
}
