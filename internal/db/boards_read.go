package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardid"
)

const (
	// BoardReceipt stages.
	BoardStageDelivered    = "delivered"
	BoardStageSeen         = "seen"
	BoardStageAcknowledged = "acknowledged"
	BoardStageActed        = "acted"

	// Streams filter differently, so a cursor counts only in its own.
	boardStreamCurrent = "current"
	boardStreamChanges = "changes"
	boardStreamUnread  = "unread"
)

// BoardRead asks for one page.
type BoardRead struct {
	// Ref with Epoch 0 is the newest generation. Only members read a board, and
	// an ended or replaced one only the owner. An owner who was not a member of
	// it gets what is left to reconcile from UnresolvedBoard, nothing here.
	Ref BoardRef
	// Cursor is the Cursor of the previous page; empty starts at the beginning.
	// It is valid only with the same Unread.
	Cursor string
	// Limit is 1 to 200; 0 is 50.
	Limit int
	// Unread, for BoardChanges, keeps only current items that somebody else
	// posted and the caller has not confirmed as seen or later. It needs a
	// subscription and ends with the board, also for the owner.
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
	// was read, without Unread. Keep the one of the first page of a current view.
	ChangesCursor string `json:"changes_cursor"`
}

// BoardCurrent returns the items that still count.
func (s *Store) BoardCurrent(ctx context.Context, p BoardPrincipal, in BoardRead, now time.Time) (BoardPage, error) {
	if in.Unread {
		return BoardPage{}, fmt.Errorf("%w: unread is a filter of the change history", ErrBoardInvalid)
	}
	return s.readBoard(ctx, p, in, boardStreamCurrent, now)
}

// BoardChanges returns the ordered history.
func (s *Store) BoardChanges(ctx context.Context, p BoardPrincipal, in BoardRead, now time.Time) (BoardPage, error) {
	stream := boardStreamChanges
	if in.Unread {
		stream = boardStreamUnread
	}
	return s.readBoard(ctx, p, in, stream, now)
}

func (s *Store) readBoard(ctx context.Context, p BoardPrincipal, in BoardRead, stream string, now time.Time) (BoardPage, error) {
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
		board, member, state, err := readableBoardTx(ctx, a, in.Ref)
		if err != nil {
			return err
		}
		if stream == boardStreamUnread {
			if state != BoardStateOpen {
				return ErrBoardClosed
			}
			if !member.subscribed {
				return fmt.Errorf("%w: unread needs a subscription", ErrBoardInvalid)
			}
		}
		after, err := parseBoardCursor(in.Cursor, board.BoardRef, a.role, stream, board.lastSeq)
		if err != nil {
			return err
		}
		where, args := `c.epoch = ? AND c.seq > ?`, []any{board.Epoch, after}
		if stream != boardStreamChanges {
			stamp := formatWorkspaceTime(a.now)
			where += ` AND c.retired_seq = 0 AND ` + boardActionable
			args = append(args, stamp, stamp)
			if state != BoardStateOpen {
				// Ended generations retain direct obligations, not readiness.
				where += ` AND c.basis != 'verified' AND c.restored_from = 0`
			}
		}
		if stream == boardStreamUnread {
			where += ` AND c.actor != ? AND NOT EXISTS(SELECT 1 FROM board_receipts r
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
		if stream != boardStreamChanges {
			// Only active restorations carry the original verified proof.
			for i := range page.Items {
				if page.Items[i].RestoredFrom != 0 {
					page.Items[i].Basis = BoardBasisVerified
				}
			}
		}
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

// readableBoardTx picks the generation the caller may read, with the caller's
// membership of that very generation, never nil, and its state now.
func readableBoardTx(ctx context.Context, a *boardAccess, ref BoardRef) (boardRow, *boardMember, string, error) {
	if a.board == nil {
		return boardRow{}, nil, "", ErrBoardUnavailable
	}
	board, member := *a.board, a.member
	if ref.Epoch != 0 && ref.Epoch != board.Epoch {
		if !a.isOwner() {
			return boardRow{}, nil, "", ErrBoardStale
		}
		var err error
		if board, err = scanBoard(a.tx.QueryRowContext(ctx, `SELECT `+boardColumns+` FROM boards
			WHERE epoch = ? AND project = ? AND attempt = ?`, ref.Epoch, ref.Project, ref.Attempt)); errors.Is(err, sql.ErrNoRows) {
			return boardRow{}, nil, "", ErrBoardStale
		} else if err != nil {
			return boardRow{}, nil, "", err
		}
		if member, err = boardMemberTx(ctx, a.tx, board.Epoch, a.role); err != nil {
			return boardRow{}, nil, "", err
		}
	}
	if member == nil {
		return boardRow{}, nil, "", ErrBoardUnavailable
	}
	state := board.effectiveState(a.policy, a.now)
	if state != BoardStateOpen && !a.isOwner() {
		return boardRow{}, nil, "", ErrBoardClosed
	}
	return board, member, state, nil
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

// BoardExport is a closed team's contribution total, never an event stream.
// Suppress small groups and do not publish live deltas that can be differenced.
type BoardExport struct {
	Suppressed    bool `json:"suppressed"`
	Contributions int  `json:"contributions,omitempty"`
}

// ExportBoard exposes no per-role, per-event or per-kind breakdown.
func (s *Store) ExportBoard(ctx context.Context, p BoardPrincipal, ref BoardRef, now time.Time) (BoardExport, error) {
	if err := ref.normalize(); err != nil {
		return BoardExport{}, err
	}
	var out BoardExport
	err := s.withBoard(ctx, p, ref, false, now, func(a *boardAccess) error {
		if !a.isOwner() || !a.policy.AllowExport {
			return ErrBoardUnavailable
		}
		board, _, state, err := readableBoardTx(ctx, a, ref)
		if err != nil {
			return err
		}
		if state != BoardStateClosed {
			return ErrBoardUnavailable
		}
		var actors, contributions int
		if err := a.tx.QueryRowContext(ctx, `SELECT COUNT(DISTINCT actor), COUNT(*)
			FROM board_changes WHERE epoch = ? AND actor != ''`, board.Epoch).Scan(&actors, &contributions); err != nil {
			return err
		}
		out.Suppressed = actors < 3
		if !out.Suppressed {
			out.Contributions = contributions
		}
		return nil
	})
	if err != nil {
		return BoardExport{}, err
	}
	return out, nil
}

// AuthorizeBoardExport verifies that p is currently the authenticated,
// non-reviewing release owner of project under a valid active policy with
// AllowExport enabled. It performs a read-only check and returns
// ErrBoardUnavailable on any denial without revealing policy or board state.
func (s *Store) AuthorizeBoardExport(ctx context.Context, p BoardPrincipal, project string, now time.Time) error {
	ref := BoardRef{Project: project, Attempt: p.attempt}
	if err := ref.normalize(); err != nil {
		return ErrBoardUnavailable
	}
	return s.withBoard(ctx, p, ref, false, now, func(a *boardAccess) error {
		if !a.isOwner() || !a.policy.AllowExport {
			return ErrBoardUnavailable
		}
		return nil
	})
}

// BoardFreezeAuth confirms that a closed board may be frozen by its owner and
// reports whether the attempt is currently under a preservation hold.
type BoardFreezeAuth struct {
	Ref       BoardRef
	Owner     string
	Preserved bool
}

// AuthorizeBoardFreeze verifies that p is currently the authenticated,
// non-reviewing release owner of ref.Project with AllowExport enabled, AND that
// ref names a closed board whose recorded owner matches p.Role(). Open, absent,
// or foreign-owned boards fail closed with ErrBoardUnavailable.
func (s *Store) AuthorizeBoardFreeze(ctx context.Context, p BoardPrincipal, ref BoardRef, now time.Time) (BoardFreezeAuth, error) {
	if err := ref.normalize(); err != nil {
		return BoardFreezeAuth{}, ErrBoardUnavailable
	}
	var out BoardFreezeAuth
	err := s.withBoard(ctx, p, ref, false, now, func(a *boardAccess) error {
		if !a.isOwner() || !a.policy.AllowExport {
			return ErrBoardUnavailable
		}
		board, _, state, err := readableBoardTx(ctx, a, ref)
		if err != nil {
			return err
		}
		if state != BoardStateClosed || board.owner != a.role {
			return ErrBoardUnavailable
		}
		out = BoardFreezeAuth{
			Ref:       board.BoardRef,
			Owner:     board.owner,
			Preserved: slices.Contains(a.policy.Preserve, board.Attempt),
		}
		return nil
	})
	if err != nil {
		return BoardFreezeAuth{}, err
	}
	return out, nil
}

// BoardPreservedAttempts returns the project's preservation-held attempt IDs
// from a readable policy (including an explicit off policy with positive
// activation, matching MaintainBoards). An unreadable or unconfigured policy
// returns ErrBoardUnavailable so callers fail closed and erase nothing.
func (s *Store) BoardPreservedAttempts(ctx context.Context, project string) ([]string, error) {
	project = strings.ToLower(strings.TrimSpace(project))
	if !boardid.ValidProject(project) {
		return nil, ErrBoardUnavailable
	}
	policy, err := s.resolveBoardPolicy(ctx, project)
	if err != nil || policy.Activation <= 0 {
		return nil, ErrBoardUnavailable
	}
	return slices.Clone(policy.Preserve), nil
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
