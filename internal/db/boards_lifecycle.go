package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// BoardMemberInput enrolls one role and the scopes it was assigned.
type BoardMemberInput struct {
	Role   string   `json:"role"`
	Scopes []string `json:"scopes"`
}

// BoardOpen opens a board, or replaces the attempt's newest generation.
type BoardOpen struct {
	OperationID string
	Project     string
	Attempt     string
	// ExpectedEpoch is the attempt's newest epoch, 0 when it has none.
	ExpectedEpoch int64
	Revision      string
	// AssignmentBlock names the recorded comparison assignment of the release.
	AssignmentBlock string
	// Scopes are all component or task IDs the board may mention.
	Scopes  []string
	Members []BoardMemberInput
	// ExpiresAt is at most BoardRetention away.
	ExpiresAt time.Time
}

// BoardOpened is a new generation, with the generation it replaced and the work
// that one left unresolved.
type BoardOpened struct {
	Ref           BoardRef      `json:"ref"`
	ReplacedEpoch int64         `json:"replaced_epoch,omitempty"`
	Unresolved    []BoardChange `json:"unresolved,omitempty"`
}

// OpenBoard opens the attempt's board under a new epoch. Only the configured
// release owner may, with members who are all on the roster, in scope and not
// reviewing. A generation that is still open ends in the same transaction:
// nothing in it carries over.
func (s *Store) OpenBoard(ctx context.Context, p BoardPrincipal, in BoardOpen, now time.Time) (BoardOpened, error) {
	ref := BoardRef{Project: in.Project, Attempt: in.Attempt, Epoch: in.ExpectedEpoch}
	if err := normalizeBoardOperation(&ref, in.OperationID); err != nil {
		return BoardOpened{}, err
	}
	in.Project, in.ExpiresAt = ref.Project, in.ExpiresAt.UTC()
	if !boardRevisionPattern.MatchString(in.Revision) || !boardIDPattern.MatchString(in.AssignmentBlock) {
		return BoardOpened{}, fmt.Errorf("%w: revision or assignment block", ErrBoardInvalid)
	}
	var err error
	if in.Scopes, err = normalizeBoardIDs("scopes", in.Scopes); err != nil {
		return BoardOpened{}, err
	}
	if len(in.Scopes) == 0 || len(in.Members) == 0 || len(in.Members) > boardMaxItems {
		return BoardOpened{}, fmt.Errorf("%w: a board needs scopes and between 1 and %d members", ErrBoardInvalid, boardMaxItems)
	}
	in.Members = slices.Clone(in.Members)
	for i := range in.Members {
		m := &in.Members[i]
		if err := normalizeBoardRole(&m.Role); err != nil {
			return BoardOpened{}, err
		}
		if m.Scopes, err = normalizeBoardIDs("member scopes", m.Scopes); err != nil {
			return BoardOpened{}, err
		}
		if m.Role == "" || !boardSubset(m.Scopes, in.Scopes) {
			return BoardOpened{}, fmt.Errorf("%w: member role or scopes", ErrBoardInvalid)
		}
	}
	slices.SortFunc(in.Members, func(a, b BoardMemberInput) int { return strings.Compare(a.Role, b.Role) })
	for i := 1; i < len(in.Members); i++ {
		if in.Members[i].Role == in.Members[i-1].Role {
			return BoardOpened{}, fmt.Errorf("%w: a member is listed twice", ErrBoardInvalid)
		}
	}

	var out BoardOpened
	err = s.withBoard(ctx, p, ref, true, now, func(a *boardAccess) error {
		if !a.isOwner() {
			return ErrBoardUnavailable
		}
		out, err = boardOperation(ctx, a, ref, "open", in.OperationID, in, func() (BoardOpened, int64, error) {
			return openBoardTx(ctx, a, ref, in)
		})
		if err != nil || out.ReplacedEpoch == 0 {
			return err
		}
		// Read, not stored: the old generation's metadata must not outlive it.
		out.Unresolved, err = unresolvedBoardChangesTx(ctx, a.tx, BoardRef{ref.Project, ref.Attempt, out.ReplacedEpoch}, a.now)
		return err
	})
	if err != nil {
		return BoardOpened{}, err
	}
	return out, nil
}

func openBoardTx(ctx context.Context, a *boardAccess, ref BoardRef, in BoardOpen) (BoardOpened, int64, error) {
	var out BoardOpened
	if a.board != nil {
		out.ReplacedEpoch = a.board.Epoch
	}
	if ref.Epoch != out.ReplacedEpoch {
		return out, 0, ErrBoardStale
	}
	if !in.ExpiresAt.After(a.now) || in.ExpiresAt.After(a.now.Add(BoardRetention)) {
		return out, 0, fmt.Errorf("%w: a board must expire within %s", ErrBoardInvalid, BoardRetention)
	}
	owner := false
	for _, m := range in.Members {
		owner = owner || m.Role == a.role
		ok, err := boardRoleEligibleTx(ctx, a.tx, a.policy, ref, in.Revision, m.Role, a.now)
		if err != nil {
			return out, 0, err
		}
		if !ok {
			return out, 0, fmt.Errorf("%w: member %s is not eligible", ErrBoardInvalid, m.Role)
		}
	}
	if !owner {
		return out, 0, fmt.Errorf("%w: the owner must be a member", ErrBoardInvalid)
	}
	if a.board != nil && a.board.state == BoardStateOpen {
		state := a.board.effectiveState(a.policy, a.now)
		if state == BoardStateOpen {
			state = BoardStateSuperseded
		}
		if err := endBoardTx(ctx, a.tx, a.board.Epoch, state, a.now); err != nil {
			return out, 0, err
		}
	}
	scopes, err := json.Marshal(in.Scopes)
	if err != nil {
		return out, 0, err
	}
	result, err := a.tx.ExecContext(ctx, `INSERT INTO boards(project, attempt, revision, owner_role, roster_source,
		assignment_block, mode, activation, scopes, opened_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ref.Project, ref.Attempt, in.Revision, a.role, a.policy.RosterSource, in.AssignmentBlock, a.policy.Mode,
		a.policy.Activation, string(scopes), formatWorkspaceTime(a.now), formatWorkspaceTime(in.ExpiresAt))
	if err != nil {
		return out, 0, err
	}
	epoch, err := result.LastInsertId()
	if err != nil {
		return out, 0, err
	}
	for _, m := range in.Members {
		if scopes, err = json.Marshal(m.Scopes); err != nil {
			return out, 0, err
		}
		if _, err := a.tx.ExecContext(ctx, `INSERT INTO board_members(epoch, role, scopes) VALUES (?, ?, ?)`,
			epoch, m.Role, string(scopes)); err != nil {
			return out, 0, err
		}
	}
	out.Ref = BoardRef{ref.Project, ref.Attempt, epoch}
	return out, epoch, nil
}

// endBoardTx ends a generation and retires its wakes that were not sent.
// Claims, readiness and subscriptions end with it: only an open generation
// has any.
func endBoardTx(ctx context.Context, tx *sql.Tx, epoch int64, state string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE boards SET state = ?, ended_at = ? WHERE epoch = ? AND state = 'open'`,
		state, formatWorkspaceTime(now), epoch); err != nil {
		return err
	}
	return retireBoardWakesTx(ctx, tx, epoch, 0, "", "board "+state, now)
}

// retireBoardWakesTx supersedes the generation's pending wakes, optionally only
// those of one change or one role. A wake that was already attempted keeps its
// state: its outcome is unknown and must be reconciled, not hidden.
func retireBoardWakesTx(ctx context.Context, tx *sql.Tx, epoch, seq int64, role, detail string, now time.Time) error {
	change := "*"
	if seq != 0 {
		change = strconv.FormatInt(seq, 10)
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	_, err := tx.ExecContext(ctx, `UPDATE wake_outbox SET state = 'superseded', last_error = ?, finished_at = ?, updated_at = ?
		WHERE state = 'pending' AND source_kind = ? AND source_id GLOB ? AND (? = '' OR target_role = ?)`,
		detail, stamp, stamp, WakeOutboxSourceBoard, fmt.Sprintf("%d:%s", epoch, change), role, role)
	return err
}

// BoardClose closes a board.
type BoardClose struct {
	OperationID string
	Ref         BoardRef
}

// BoardClosed is an ended board with the work it left unresolved. That work is
// still owed where it was assigned; closing the board settles none of it.
type BoardClosed struct {
	Ref        BoardRef      `json:"ref"`
	State      string        `json:"state"`
	Unresolved []BoardChange `json:"unresolved,omitempty"`
}

// CloseBoard ends the board. Only the configured release owner may.
func (s *Store) CloseBoard(ctx context.Context, p BoardPrincipal, in BoardClose, now time.Time) (BoardClosed, error) {
	err := normalizeBoardOperation(&in.Ref, in.OperationID)
	if err != nil {
		return BoardClosed{}, err
	}
	var out BoardClosed
	err = s.withBoard(ctx, p, in.Ref, true, now, func(a *boardAccess) error {
		if !a.isOwner() || a.board == nil {
			return ErrBoardUnavailable
		}
		out, err = boardOperation(ctx, a, in.Ref, "close", in.OperationID, in, func() (BoardClosed, int64, error) {
			if err := a.requireOpen(in.Ref); err != nil {
				return BoardClosed{}, 0, err
			}
			if err := endBoardTx(ctx, a.tx, in.Ref.Epoch, BoardStateClosed, a.now); err != nil {
				return BoardClosed{}, 0, err
			}
			unresolved, err := unresolvedBoardChangesTx(ctx, a.tx, in.Ref, a.now)
			return BoardClosed{Ref: in.Ref, State: BoardStateClosed, Unresolved: unresolved}, in.Ref.Epoch, err
		})
		return err
	})
	if err != nil {
		return BoardClosed{}, err
	}
	return out, nil
}

// boardUnresolvedKinds are the current items somebody still has to act on.
const boardUnresolvedKinds = `('claim', 'question', 'blocked', 'ready')`

func unresolvedBoardChangesTx(ctx context.Context, tx *sql.Tx, ref BoardRef, now time.Time) ([]BoardChange, error) {
	return queryBoardChanges(ctx, tx, now, `c.epoch = ? AND b.project = ? AND b.attempt = ?
		AND c.retired_seq = 0 AND c.kind IN `+boardUnresolvedKinds+` ORDER BY c.seq`, ref.Epoch, ref.Project, ref.Attempt)
}

// BoardFallback names the record that carries an unresolved item from now on: a
// message, directive, note, awaited_fact or job in this store.
type BoardFallback struct {
	EventID    string `json:"event_id"`
	SourceKind string `json:"source_kind"`
	SourceID   string `json:"source_id"`
}

// BoardReconcile records where the unresolved work of an ended board went.
type BoardReconcile struct {
	OperationID string
	Ref         BoardRef
	Fallbacks   []BoardFallback
}

// BoardReconciled counts the unresolved items that still have no fallback. The
// board is kept beyond BoardRetention until it is 0.
type BoardReconciled struct {
	Remaining int `json:"remaining"`
}

// ReconcileBoard links unresolved items of an ended generation to the direct
// records that carry them. It writes only the link, never those records.
func (s *Store) ReconcileBoard(ctx context.Context, p BoardPrincipal, in BoardReconcile, now time.Time) (BoardReconciled, error) {
	err := normalizeBoardOperation(&in.Ref, in.OperationID)
	if err != nil {
		return BoardReconciled{}, err
	}
	if len(in.Fallbacks) == 0 || len(in.Fallbacks) > boardMaxPage {
		return BoardReconciled{}, fmt.Errorf("%w: between 1 and %d fallbacks", ErrBoardInvalid, boardMaxPage)
	}
	var out BoardReconciled
	err = s.withBoard(ctx, p, in.Ref, true, now, func(a *boardAccess) error {
		if !a.isOwner() || a.board == nil {
			return ErrBoardUnavailable
		}
		out, err = boardOperation(ctx, a, in.Ref, "reconcile", in.OperationID, in, func() (BoardReconciled, int64, error) {
			var none BoardReconciled
			board, err := scanBoard(a.tx.QueryRowContext(ctx, `SELECT `+boardColumns+` FROM boards
				WHERE epoch = ? AND project = ? AND attempt = ?`, in.Ref.Epoch, in.Ref.Project, in.Ref.Attempt))
			if errors.Is(err, sql.ErrNoRows) {
				return none, 0, ErrBoardStale
			}
			if err != nil {
				return none, 0, err
			}
			if board.effectiveState(a.policy, a.now) == BoardStateOpen {
				return none, 0, fmt.Errorf("%w: the board is still open", ErrBoardConflict)
			}
			for _, fallback := range in.Fallbacks {
				if err := reconcileBoardItemTx(ctx, a.tx, in.Ref.Epoch, fallback); err != nil {
					return none, 0, err
				}
			}
			var out BoardReconciled
			err = a.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM board_changes WHERE epoch = ? AND retired_seq = 0
				AND kind IN `+boardUnresolvedKinds+` AND fallback_id = ''`, in.Ref.Epoch).Scan(&out.Remaining)
			return out, in.Ref.Epoch, err
		})
		return err
	})
	if err != nil {
		return BoardReconciled{}, err
	}
	return out, nil
}

func reconcileBoardItemTx(ctx context.Context, tx *sql.Tx, epoch int64, fallback BoardFallback) error {
	var lookup string
	switch fallback.SourceKind {
	case "message":
		lookup = `SELECT 1 FROM messages WHERE id = ?`
	case "directive", "note":
		lookup = `SELECT 1 FROM workflow_notes WHERE id = ?`
	case "awaited_fact":
		lookup = `SELECT 1 FROM awaited_facts WHERE id = ?`
	case "job":
		lookup = `SELECT 1 FROM jobs WHERE id = ?`
	default:
		return fmt.Errorf("%w: a fallback is a message, directive, note, awaited_fact or job", ErrBoardInvalid)
	}
	var found int
	if err := tx.QueryRowContext(ctx, lookup, fallback.SourceID).Scan(&found); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: fallback %s %s does not exist", ErrBoardInvalid, fallback.SourceKind, fallback.SourceID)
	} else if err != nil {
		return err
	}
	seq, ok := parseBoardEventID(epoch, fallback.EventID)
	if !ok {
		return fmt.Errorf("%w: event ID", ErrBoardInvalid)
	}
	result, err := tx.ExecContext(ctx, `UPDATE board_changes SET fallback_kind = ?, fallback_id = ?
		WHERE epoch = ? AND seq = ? AND retired_seq = 0 AND kind IN `+boardUnresolvedKinds,
		fallback.SourceKind, fallback.SourceID, epoch, seq)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 1 {
		return err
	}
	return fmt.Errorf("%w: %s is not an unresolved item", ErrBoardConflict, fallback.EventID)
}

// BoardRevoke ends one membership.
type BoardRevoke struct {
	OperationID string
	Ref         BoardRef
	Role        string
}

// BoardRevoked lists the revoked role's claims, now visibly unowned.
type BoardRevoked struct {
	Abandoned []BoardChange `json:"abandoned,omitempty"`
}

// BoardSubscribe switches the caller's unread feed on or off.
type BoardSubscribe struct {
	OperationID string
	Ref         BoardRef
	Subscribed  bool
}

// SubscribeBoard switches the caller's own unread feed for this generation. It
// ends with the membership or the generation.
func (s *Store) SubscribeBoard(ctx context.Context, p BoardPrincipal, in BoardSubscribe, now time.Time) error {
	if err := normalizeBoardOperation(&in.Ref, in.OperationID); err != nil {
		return err
	}
	return s.withBoard(ctx, p, in.Ref, true, now, func(a *boardAccess) error {
		if a.member == nil {
			return ErrBoardUnavailable
		}
		_, err := boardOperation(ctx, a, in.Ref, "subscribe", in.OperationID, in, func() (bool, int64, error) {
			if err := a.requireOpen(in.Ref); err != nil {
				return false, 0, err
			}
			_, err := a.tx.ExecContext(ctx, `UPDATE board_members SET subscribed = ? WHERE epoch = ? AND role = ?`,
				in.Subscribed, in.Ref.Epoch, a.role)
			return in.Subscribed, in.Ref.Epoch, err
		})
		return err
	})
}

// RevokeBoardMember ends a membership for the rest of the generation: by the
// owner for anyone else, or by a member for itself. The role loses access at
// once, its unsent board wakes are retired and its claims are abandoned, not
// handed to anybody.
func (s *Store) RevokeBoardMember(ctx context.Context, p BoardPrincipal, in BoardRevoke, now time.Time) (BoardRevoked, error) {
	err := normalizeBoardOperation(&in.Ref, in.OperationID)
	if err == nil {
		err = normalizeBoardRole(&in.Role)
	}
	if err != nil {
		return BoardRevoked{}, err
	}
	var out BoardRevoked
	err = s.withBoard(ctx, p, in.Ref, true, now, func(a *boardAccess) error {
		if a.board == nil || (!a.isOwner() && in.Role != a.role) {
			return ErrBoardUnavailable
		}
		out, err = boardOperation(ctx, a, in.Ref, "revoke", in.OperationID, in, func() (BoardRevoked, int64, error) {
			var out BoardRevoked
			if err := a.requireOpen(in.Ref); err != nil {
				return out, 0, err
			}
			if in.Role == a.policy.Owner {
				return out, 0, fmt.Errorf("%w: close or replace the board instead of revoking its owner", ErrBoardInvalid)
			}
			result, err := a.tx.ExecContext(ctx, `UPDATE board_members SET revoked_at = ?, subscribed = 0
				WHERE epoch = ? AND role = ? AND revoked_at = ''`, formatWorkspaceTime(a.now), in.Ref.Epoch, in.Role)
			if err != nil {
				return out, 0, err
			}
			if n, err := result.RowsAffected(); err != nil {
				return out, 0, err
			} else if n == 0 {
				return out, 0, fmt.Errorf("%w: not a current member", ErrBoardConflict)
			}
			if err := retireBoardWakesTx(ctx, a.tx, in.Ref.Epoch, 0, in.Role, "board membership revoked", a.now); err != nil {
				return out, 0, err
			}
			claims, err := currentBoardClaimsTx(ctx, a.tx, in.Ref.Epoch, a.now)
			if err != nil {
				return out, 0, err
			}
			for _, claim := range claims {
				if claim.Holder != in.Role {
					continue
				}
				abandoned, err := endBoardClaimTx(ctx, a, claim, BoardClaimAbandon, "")
				if err != nil {
					return out, 0, err
				}
				out.Abandoned = append(out.Abandoned, abandoned)
			}
			return out, in.Ref.Epoch, nil
		})
		return err
	})
	if err != nil {
		return BoardRevoked{}, err
	}
	return out, nil
}

// BoardMaintenance is what one MaintainBoards call did.
type BoardMaintenance struct {
	RolledBack, Expired, Purged int
	// Unreconciled boards are past BoardRetention but kept, because an
	// unresolved item has no fallback or a board wake is still in flight.
	Unreconciled []BoardRef
}

// MaintainBoards records what policy and clock have already decided: it ends
// boards that were switched off or replaced by another activation, mode or
// attempt, ends expired ones, and purges those that ended BoardRetention ago.
// Run it on a schedule and also while boards are off. A project whose policy
// cannot be read is left as it is and reported in the error. Without any board
// it is a single read.
func (s *Store) MaintainBoards(ctx context.Context, now time.Time) (BoardMaintenance, error) {
	var out BoardMaintenance
	var found bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM boards)`).Scan(&found); err != nil || !found {
		return out, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err := lockBoardsTx(ctx, tx); err != nil {
		return out, err
	}
	boards, err := listBoardsTx(ctx, tx)
	if err != nil {
		return out, err
	}
	type resolved struct {
		policy BoardPolicy
		err    error
	}
	policies := map[string]resolved{}
	var policyErrs error
	for _, board := range boards {
		r, ok := policies[board.Project]
		if !ok {
			r.policy, r.err = s.resolveBoardPolicy(ctx, board.Project)
			policies[board.Project] = r
			if r.err != nil {
				policyErrs = errors.Join(policyErrs, fmt.Errorf("board policy for %s: %w", board.Project, r.err))
			}
		}
		if r.err != nil {
			continue
		}
		if board.state == BoardStateOpen {
			state := board.effectiveState(r.policy, now)
			switch state {
			case BoardStateOpen:
				continue
			case BoardStateExpired:
				out.Expired++
			default:
				out.RolledBack++
			}
			if err := endBoardTx(ctx, tx, board.Epoch, state, now); err != nil {
				return BoardMaintenance{}, err
			}
			continue
		}
		if now.Before(board.endedAt.Add(BoardRetention)) || r.policy.Activation <= 0 ||
			slices.Contains(r.policy.Preserve, board.Attempt) {
			continue
		}
		purged, err := purgeBoardTx(ctx, tx, board.Epoch)
		if err != nil {
			return BoardMaintenance{}, err
		}
		if purged {
			out.Purged++
		} else {
			out.Unreconciled = append(out.Unreconciled, board.BoardRef)
		}
	}
	if err := tx.Commit(); err != nil {
		return BoardMaintenance{}, err
	}
	return out, policyErrs
}

func listBoardsTx(ctx context.Context, tx *sql.Tx) ([]boardRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+boardColumns+` FROM boards ORDER BY epoch`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var boards []boardRow
	for rows.Next() {
		board, err := scanBoard(rows)
		if err != nil {
			return nil, err
		}
		boards = append(boards, board)
	}
	return boards, rows.Err()
}

// purgeBoardTx deletes an ended generation unless something in it is still
// owed. The epoch itself stays used: see the boards table.
func purgeBoardTx(ctx context.Context, tx *sql.Tx, epoch int64) (bool, error) {
	var owed bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM board_changes WHERE epoch = ? AND retired_seq = 0
			AND kind IN `+boardUnresolvedKinds+` AND fallback_id = '')
		OR EXISTS(SELECT 1 FROM wake_outbox WHERE state IN ('pending', 'attempted') AND source_kind = ? AND source_id GLOB ?)`,
		epoch, WakeOutboxSourceBoard, fmt.Sprintf("%d:*", epoch)).Scan(&owed); err != nil || owed {
		return false, err
	}
	for _, table := range []string{"board_receipts", "board_operations", "board_changes", "board_members", "boards"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE epoch = ?`, epoch); err != nil {
			return false, err
		}
	}
	return true, nil
}
