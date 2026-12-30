package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
)

const (
	// BoardReceipt stages.
	BoardStageDelivered    = "delivered"
	BoardStageSeen         = "seen"
	BoardStageAcknowledged = "acknowledged"
	BoardStageActed        = "acted"

	boardStreamCurrent = "current"
	boardStreamChanges = "changes"
)

// BoardRead asks for one page.
type BoardRead struct {
	// Ref with Epoch 0 is the newest generation. Only the owner may read an
	// ended or replaced one, and of one it was not a member of, only the current
	// unresolved items: it has to reconcile those.
	Ref BoardRef
	// Cursor is the Cursor of the previous page; empty starts at the beginning.
	Cursor string
	// Limit is 1 to 200; 0 is 50.
	Limit int
	// Unread, for BoardChanges, keeps only current items that somebody else
	// posted and the caller has not confirmed as seen or later. It needs a
	// subscription.
	Unread bool
}

// BoardPage is one page of a board, in sequence order. Reading confirms
// nothing: see ConfirmBoardChanges.
type BoardPage struct {
	Ref             BoardRef           `json:"ref"`
	Revision        string             `json:"revision"`
	State           string             `json:"state"`
	Mode            string             `json:"mode"`
	Owner           string             `json:"owner"`
	RosterSource    string             `json:"roster_source"`
	AssignmentBlock string             `json:"assignment_block"`
	Scopes          []string           `json:"scopes"`
	Members         []BoardMemberInput `json:"members"`
	ExpiresAt       time.Time          `json:"expires_at"`
	Items           []BoardChange      `json:"items"`
	// Cursor continues this stream; More says that it has further items now.
	Cursor string `json:"cursor"`
	More   bool   `json:"more"`
	// ChangesCursor continues BoardChanges with what happens after this page
	// was read. Keep the one of the first page of a current view.
	ChangesCursor string `json:"changes_cursor"`
}

// BoardCurrent returns the items that still count.
func (s *Store) BoardCurrent(ctx context.Context, p BoardPrincipal, in BoardRead, now time.Time) (BoardPage, error) {
	if in.Unread {
		return BoardPage{}, fmt.Errorf("%w: unread is a filter of the change history", ErrBoardInvalid)
	}
	return s.readBoard(ctx, p, in, boardStreamCurrent, `c.epoch = ? AND c.seq > ? AND c.retired_seq = 0`, now)
}

// BoardChanges returns the ordered history.
func (s *Store) BoardChanges(ctx context.Context, p BoardPrincipal, in BoardRead, now time.Time) (BoardPage, error) {
	return s.readBoard(ctx, p, in, boardStreamChanges, `c.epoch = ? AND c.seq > ?`, now)
}

func (s *Store) readBoard(ctx context.Context, p BoardPrincipal, in BoardRead, stream, where string, now time.Time) (BoardPage, error) {
	if err := in.Ref.normalize(); err != nil {
		return BoardPage{}, err
	}
	if in.Limit == 0 {
		in.Limit = 50
	}
	if in.Limit < 0 || in.Limit > boardMaxPage {
		return BoardPage{}, fmt.Errorf("%w: limit is 1 to %d", ErrBoardInvalid, boardMaxPage)
	}
	var page BoardPage
	err := s.withBoard(ctx, p, in.Ref, false, now, func(a *boardAccess) error {
		board, state, member, err := readableBoardTx(ctx, a, in.Ref)
		if err != nil {
			return err
		}
		if !member {
			if stream != boardStreamCurrent {
				return ErrBoardUnavailable
			}
			where += ` AND c.kind IN ` + boardUnresolvedKinds
		}
		after, err := parseBoardCursor(in.Cursor, board.BoardRef, a.role, stream, board.lastSeq)
		if err != nil {
			return err
		}
		args := []any{board.Epoch, after}
		if in.Unread {
			if a.member == nil || !a.member.subscribed || board.Epoch != a.board.Epoch {
				return fmt.Errorf("%w: unread needs a subscription", ErrBoardInvalid)
			}
			where += ` AND c.retired_seq = 0 AND c.actor != ? AND NOT EXISTS(SELECT 1 FROM board_receipts r
				WHERE r.epoch = c.epoch AND r.seq = c.seq AND r.role = ? AND r.stage != 'delivered')`
			args = append(args, a.role, a.role)
		}
		items, err := queryBoardChanges(ctx, a.tx, a.now, where+` ORDER BY c.seq LIMIT ?`, append(args, in.Limit+1)...)
		if err != nil {
			return err
		}
		page = BoardPage{Ref: board.BoardRef, Revision: board.revision, State: state, Mode: board.mode, Owner: board.owner,
			RosterSource: board.rosterSource, AssignmentBlock: board.assignmentBlock, Scopes: board.scopes,
			ExpiresAt: board.expiresAt, Items: items, ChangesCursor: boardCursor(board.BoardRef, a.role, boardStreamChanges, board.lastSeq)}
		last := board.lastSeq
		if page.More = len(items) > in.Limit; page.More {
			page.Items = items[:in.Limit]
			last = page.Items[in.Limit-1].Seq
		}
		page.Cursor = boardCursor(board.BoardRef, a.role, stream, last)
		if state != BoardStateOpen {
			for i := range page.Items {
				page.Items[i].Holder = ""
			}
		}
		if page.Members, err = listBoardMembersTx(ctx, a.tx, board.Epoch); err != nil {
			return err
		}
		return fillBoardReceiptsTx(ctx, a.tx, board.Epoch, page.Items)
	})
	if err != nil {
		return BoardPage{}, err
	}
	return page, nil
}

// readableBoardTx picks the generation the caller may read, with its state now
// and whether the caller is a member of that very generation.
func readableBoardTx(ctx context.Context, a *boardAccess, ref BoardRef) (boardRow, string, bool, error) {
	if a.board == nil {
		return boardRow{}, "", false, ErrBoardUnavailable
	}
	board, member := *a.board, a.member
	if ref.Epoch != 0 && ref.Epoch != board.Epoch {
		if !a.isOwner() {
			return boardRow{}, "", false, ErrBoardStale
		}
		var err error
		if board, err = scanBoard(a.tx.QueryRowContext(ctx, `SELECT `+boardColumns+` FROM boards
			WHERE epoch = ? AND project = ? AND attempt = ?`, ref.Epoch, ref.Project, ref.Attempt)); errors.Is(err, sql.ErrNoRows) {
			return boardRow{}, "", false, ErrBoardStale
		} else if err != nil {
			return boardRow{}, "", false, err
		}
		if member, err = boardMemberTx(ctx, a.tx, board.Epoch, a.role); err != nil {
			return boardRow{}, "", false, err
		}
	}
	state := board.effectiveState(a.policy, a.now)
	if state != BoardStateOpen && !a.isOwner() {
		return boardRow{}, "", false, ErrBoardClosed
	}
	return board, state, member != nil, nil
}

func listBoardMembersTx(ctx context.Context, tx *sql.Tx, epoch int64) ([]BoardMemberInput, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.role, s.value FROM board_members m LEFT JOIN json_each(m.scopes) s
		WHERE m.epoch = ? AND m.revoked_at = '' ORDER BY m.role, s.key`, epoch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []BoardMemberInput
	for rows.Next() {
		var role string
		var scope sql.NullString
		if err := rows.Scan(&role, &scope); err != nil {
			return nil, err
		}
		if len(members) == 0 || members[len(members)-1].Role != role {
			members = append(members, BoardMemberInput{Role: role})
		}
		if m := &members[len(members)-1]; scope.Valid {
			m.Scopes = append(m.Scopes, scope.String)
		}
	}
	return members, rows.Err()
}

func fillBoardReceiptsTx(ctx context.Context, tx *sql.Tx, epoch int64, items []BoardChange) error {
	if len(items) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq, role, stage, at FROM board_receipts
		WHERE epoch = ? AND seq BETWEEN ? AND ? ORDER BY seq, at, role, stage`, epoch, items[0].Seq, items[len(items)-1].Seq)
	if err != nil {
		return err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var seq int64
		var receipt BoardReceipt
		var at string
		if err := rows.Scan(&seq, &receipt.Role, &receipt.Stage, &at); err != nil {
			return err
		}
		if receipt.At, err = parseWorkspaceTime(at); err != nil {
			return err
		}
		for items[i].Seq < seq {
			i++
		}
		if items[i].Seq == seq {
			items[i].Receipts = append(items[i].Receipts, receipt)
		}
	}
	return rows.Err()
}

// BoardConfirm confirms one stage for exactly the named items.
type BoardConfirm struct {
	Ref      BoardRef
	EventIDs []string
	Stage    string
}

// ConfirmBoardChanges records the caller's own receipts. Repeating one keeps
// its first time. A receipt settles no wait, directive or message.
func (s *Store) ConfirmBoardChanges(ctx context.Context, p BoardPrincipal, in BoardConfirm, now time.Time) error {
	if err := in.Ref.normalize(); err != nil {
		return err
	}
	if len(in.EventIDs) == 0 || len(in.EventIDs) > boardMaxPage ||
		!slices.Contains([]string{BoardStageDelivered, BoardStageSeen, BoardStageAcknowledged, BoardStageActed}, in.Stage) {
		return fmt.Errorf("%w: stage or number of events", ErrBoardInvalid)
	}
	return s.withBoard(ctx, p, in.Ref, true, now, func(a *boardAccess) error {
		if a.board == nil || a.member == nil {
			return ErrBoardUnavailable
		}
		if err := a.requireOpen(in.Ref); err != nil {
			return err
		}
		for _, id := range in.EventIDs {
			seq, ok := parseBoardEventID(a.board.Epoch, id)
			if !ok || seq > a.board.lastSeq {
				return fmt.Errorf("%w: %s is not on this board", ErrBoardInvalid, id)
			}
			if _, err := a.tx.ExecContext(ctx, `INSERT OR IGNORE INTO board_receipts(epoch, seq, role, stage, at)
				VALUES (?, ?, ?, ?, ?)`, a.board.Epoch, seq, a.role, in.Stage, formatWorkspaceTime(a.now)); err != nil {
				return err
			}
		}
		return nil
	})
}

// BoardExport is a generation without identities. Every role, scope, claim,
// source and subject is replaced by a name that is consistent within this
// export only, and times are kept relative to the opening, as offsets from the
// Unix epoch.
type BoardExport struct {
	Mode    string        `json:"mode"`
	State   string        `json:"state"`
	Changes []BoardChange `json:"changes"`
}

// ExportBoard returns the generation's history for analysis: for the owner, and
// only while the policy approves it.
func (s *Store) ExportBoard(ctx context.Context, p BoardPrincipal, ref BoardRef, now time.Time) (BoardExport, error) {
	if err := ref.normalize(); err != nil {
		return BoardExport{}, err
	}
	var out BoardExport
	err := s.withBoard(ctx, p, ref, false, now, func(a *boardAccess) error {
		if !a.isOwner() || !a.policy.AllowExport {
			return ErrBoardUnavailable
		}
		board, state, member, err := readableBoardTx(ctx, a, ref)
		if err != nil {
			return err
		}
		if !member {
			return ErrBoardUnavailable
		}
		changes, err := queryBoardChanges(ctx, a.tx, a.now, `c.epoch = ? ORDER BY c.seq`, board.Epoch)
		if err != nil {
			return err
		}
		pseudonymizeBoardChanges(changes, board)
		out = BoardExport{Mode: board.mode, State: state, Changes: changes}
		return nil
	})
	if err != nil {
		return BoardExport{}, err
	}
	return out, nil
}

func pseudonymizeBoardChanges(changes []BoardChange, board boardRow) {
	names := map[string]map[string]string{}
	rename := func(kind string, value *string) {
		if *value == "" {
			return
		}
		if names[kind] == nil {
			names[kind] = map[string]string{}
		}
		name, ok := names[kind][*value]
		if !ok {
			name = kind + "-" + strconv.Itoa(len(names[kind])+1)
			names[kind][*value] = name
		}
		*value = name
	}
	event := func(id *string) {
		if seq, ok := parseBoardEventID(board.Epoch, *id); ok {
			*id = "event-" + strconv.FormatInt(seq, 10)
		}
	}
	for i := range changes {
		c := &changes[i]
		c.BoardRef, c.Revision, c.FallbackID = BoardRef{}, "", ""
		for _, role := range []*string{&c.Actor, &c.Responsible, &c.Recipient, &c.Unblocker, &c.ClaimFrom, &c.Successor, &c.Holder} {
			rename("role", role)
		}
		for j := range c.Scope {
			rename("scope", &c.Scope[j])
		}
		for j := range c.DependsOn {
			event(&c.DependsOn[j])
		}
		event(&c.EventID)
		event(&c.Replaces)
		rename("claim", &c.ClaimID)
		rename("source", &c.SourceID)
		rename("subject", &c.Subject)
		for _, at := range []*time.Time{&c.OccurredAt, &c.ObservedAt, &c.ExpiresAt} {
			if !at.IsZero() {
				*at = time.Unix(0, 0).UTC().Add(at.Sub(board.openedAt))
			}
		}
	}
}

// BoardDelivery is one item about to be handed to one role.
type BoardDelivery struct {
	Ref     BoardRef
	EventID string
	Role    string
	// Wake is true for a turn of its own, false for an attachment to a turn
	// that happens anyway.
	Wake bool
}

// AuthorizeBoardDelivery returns nil if the item may be handed to the role now.
// Call it immediately before the handoff: a queued delivery proves nothing about
// the mode, the board, the membership or the item by the time it is sent. The
// role must have a proven live process, but only the sender can tell that its
// endpoint is that process.
func (s *Store) AuthorizeBoardDelivery(ctx context.Context, in BoardDelivery, now time.Time) error {
	if err := in.Ref.normalize(); err != nil {
		return err
	}
	if err := normalizeBoardRole(&in.Role); err != nil {
		return err
	}
	return s.withBoardTx(ctx, in.Ref, false, now, func(a *boardAccess) error {
		if a.board == nil || a.policy.Mode == BoardModeShadow || (in.Wake && a.policy.Mode != BoardModeSelective) ||
			a.policy.IsBound == nil || !a.policy.IsBound(in.Role) {
			return ErrBoardUnavailable
		}
		member, err := boardMemberTx(ctx, a.tx, a.board.Epoch, in.Role)
		if err != nil {
			return err
		}
		if member == nil {
			return ErrBoardUnavailable
		}
		if ok, err := boardRoleEligibleTx(ctx, a.tx, a.policy, in.Ref, "", in.Role, a.now); err != nil {
			return err
		} else if !ok {
			return ErrBoardUnavailable
		}
		if err := a.requireOpen(in.Ref); err != nil {
			return err
		}
		item, err := currentBoardChangeTx(ctx, a, in.EventID)
		if err != nil {
			return err
		}
		if item.Actor == in.Role || (!item.ExpiresAt.IsZero() && !a.now.Before(item.ExpiresAt)) {
			return fmt.Errorf("%w: the item is the role's own or has expired", ErrBoardConflict)
		}
		addressed := slices.Contains([]string{item.Responsible, item.Recipient, item.Unblocker}, in.Role)
		if !addressed && (in.Wake || !member.subscribed) {
			return fmt.Errorf("%w: the item does not address the role", ErrBoardConflict)
		}
		return nil
	})
}
