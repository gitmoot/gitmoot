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

	"github.com/gitmoot/gitmoot/internal/boardid"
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
	// ExpiresAt or TTL sets the board deadline (at most BoardRetention away).
	// Supply one, not both; TTL is resolved inside the first committed execution
	// so idempotent operation retries keep the original expiry.
	ExpiresAt time.Time
	TTL       time.Duration
}

// BoardOpened is a new generation and the generation it replaced.
type BoardOpened struct {
	Ref           BoardRef `json:"ref"`
	ReplacedEpoch int64    `json:"replaced_epoch,omitempty"`
	// ReplacedUnresolved is how many items the replaced generation still owed at
	// that moment. Only a number, as this result outlives that generation; read
	// the items with UnresolvedBoard.
	ReplacedUnresolved int `json:"replaced_unresolved,omitempty"`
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
	if (!in.ExpiresAt.IsZero() && in.TTL != 0) || in.TTL < 0 || in.TTL > BoardRetention {
		return BoardOpened{}, fmt.Errorf("%w: use either expiry timestamp or positive ttl within %s", ErrBoardInvalid, BoardRetention)
	}
	if !boardid.ValidRevision(in.Revision) || !boardid.Valid(in.AssignmentBlock) {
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
	expiresAt := in.ExpiresAt
	if in.TTL > 0 {
		expiresAt = a.now.Add(in.TTL)
	}
	if !expiresAt.After(a.now) || expiresAt.After(a.now.Add(BoardRetention)) {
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
	if a.board != nil {
		var err error
		if out.ReplacedUnresolved, err = countOwedBoardItemsTx(ctx, a.tx, a.board.Epoch, a.now); err != nil {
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
		a.policy.Activation, string(scopes), formatWorkspaceTime(a.now), formatWorkspaceTime(expiresAt))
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
	if err := supersedeBoardWaitsTx(ctx, tx, epoch, "board "+state, now); err != nil {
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
			unresolved, err := queryBoardChanges(ctx, a.tx, a.now, owedBoardItems+` ORDER BY c.seq`, owedBoardArgs(in.Ref.Epoch, a.now)...)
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

// boardItemOwed is true for a change c that keeps its ended generation from
// being purged. It takes the time twice, for boardActionable.
const boardItemOwed = `c.retired_seq = 0 AND c.kind IN ` + boardUnresolvedKinds +
	` AND c.fallback_id = '' AND ` + boardActionable

// owedBoardItems selects those of one generation; its arguments are
// owedBoardArgs.
const owedBoardItems = `c.epoch = ? AND ` + boardItemOwed

func owedBoardArgs(epoch int64, now time.Time) []any {
	stamp := formatWorkspaceTime(now)
	return []any{epoch, stamp, stamp}
}

func countOwedBoardItemsTx(ctx context.Context, tx *sql.Tx, epoch int64, now time.Time) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM board_changes c WHERE `+owedBoardItems, owedBoardArgs(epoch, now)...).Scan(&n)
	return n, err
}

// retiredBoardTx returns a generation whose end is recorded. That a switch or
// clock has ended it is not enough: until CloseBoard, OpenBoard or MaintainBoards
// records it, its unsent wakes are still pending.
func retiredBoardTx(ctx context.Context, a *boardAccess, ref BoardRef) (boardRow, error) {
	board, err := scanBoard(a.tx.QueryRowContext(ctx, `SELECT `+boardColumns+` FROM boards
		WHERE epoch = ? AND project = ? AND attempt = ?`, ref.Epoch, ref.Project, ref.Attempt))
	if errors.Is(err, sql.ErrNoRows) {
		return board, ErrBoardStale
	}
	if err == nil && board.state == BoardStateOpen {
		err = fmt.Errorf("%w: the board has not been retired yet", ErrBoardConflict)
	}
	return board, err
}

// BoardUnresolved is what a retired generation still owes.
type BoardUnresolved struct {
	Ref   BoardRef `json:"ref"`
	State string   `json:"state"`
	// Items are the first 200 without a fallback, in sequence order. Reconcile
	// them and read again for the rest.
	Items     []BoardChange `json:"items"`
	Remaining int           `json:"remaining"`
}

// UnresolvedBoard returns the items of a retired generation that still need a
// fallback. Epoch 0 is the attempt's oldest retired generation that has any.
func (s *Store) UnresolvedBoard(ctx context.Context, r BoardReconciler, ref BoardRef, now time.Time) (BoardUnresolved, error) {
	if err := ref.normalize(); err != nil {
		return BoardUnresolved{}, err
	}
	var out BoardUnresolved
	err := s.withBoardReconciler(ctx, r, ref, false, now, func(a *boardAccess) error {
		if ref.Epoch == 0 {
			stamp := formatWorkspaceTime(a.now)
			err := a.tx.QueryRowContext(ctx, `SELECT b.epoch FROM boards b WHERE b.project = ? AND b.attempt = ? AND b.state != 'open'
				ORDER BY EXISTS(SELECT 1 FROM board_changes c WHERE c.epoch = b.epoch AND `+boardItemOwed+`) DESC, b.epoch LIMIT 1`,
				ref.Project, ref.Attempt, stamp, stamp).Scan(&ref.Epoch)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		board, err := retiredBoardTx(ctx, a, ref)
		if err != nil {
			return err
		}
		out.Ref, out.State = board.BoardRef, board.state
		if out.Remaining, err = countOwedBoardItemsTx(ctx, a.tx, board.Epoch, a.now); err != nil {
			return err
		}
		out.Items, err = queryBoardChanges(ctx, a.tx, a.now, owedBoardItems+` ORDER BY c.seq LIMIT ?`,
			append(owedBoardArgs(board.Epoch, a.now), boardMaxPage)...)
		return err
	})
	if err != nil {
		return BoardUnresolved{}, err
	}
	return out, nil
}

// BoardFallback names the record that carries an unresolved item from now on: a
// message, directive, note, awaited_fact or job in this store. It must be what
// SourceKind says, still count, and belong to the board's project; a message or
// directive that records no project must be between roster roles instead. What
// reaches one role only, so a message, directive or awaited_fact, must reach the
// role that owes the item or the owner. An unowned claim is owed by nobody: the
// owner may also give it to a roster role in a message or directive.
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
	Ref       BoardRef `json:"ref"`
	Remaining int      `json:"remaining"`
}

// ReconcileBoard links unresolved items of a retired generation to the direct
// records that carry them. It writes only the link, never those records.
func (s *Store) ReconcileBoard(ctx context.Context, r BoardReconciler, in BoardReconcile, now time.Time) (BoardReconciled, error) {
	err := normalizeBoardOperation(&in.Ref, in.OperationID)
	if err != nil {
		return BoardReconciled{}, err
	}
	if len(in.Fallbacks) == 0 || len(in.Fallbacks) > boardMaxPage {
		return BoardReconciled{}, fmt.Errorf("%w: between 1 and %d fallbacks", ErrBoardInvalid, boardMaxPage)
	}
	var out BoardReconciled
	err = s.withBoardReconciler(ctx, r, in.Ref, true, now, func(a *boardAccess) error {
		out, err = boardOperation(ctx, a, in.Ref, "reconcile", in.OperationID, in, func() (BoardReconciled, int64, error) {
			board, err := retiredBoardTx(ctx, a, in.Ref)
			if err != nil {
				return BoardReconciled{}, 0, err
			}
			for _, fallback := range in.Fallbacks {
				if err := reconcileBoardItemTx(ctx, a, &board, fallback); err != nil {
					return BoardReconciled{}, 0, err
				}
			}
			remaining, err := countOwedBoardItemsTx(ctx, a.tx, in.Ref.Epoch, a.now)
			return BoardReconciled{Ref: in.Ref, Remaining: remaining}, in.Ref.Epoch, err
		})
		return err
	})
	if err != nil {
		return BoardReconciled{}, err
	}
	return out, nil
}

func reconcileBoardItemTx(ctx context.Context, a *boardAccess, board *boardRow, fallback BoardFallback) error {
	epoch := board.Epoch
	seq, ok := parseBoardEventID(epoch, fallback.EventID)
	if !ok {
		return fmt.Errorf("%w: event ID", ErrBoardInvalid)
	}
	// An offer that expired since the caller read it is still accepted here.
	items, err := queryBoardChanges(ctx, a.tx, a.now, `c.epoch = ? AND c.seq = ? AND c.retired_seq = 0
		AND c.kind IN `+boardUnresolvedKinds, epoch, seq)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return fmt.Errorf("%w: %s is not an unresolved item", ErrBoardConflict, fallback.EventID)
	}
	owes := boardItemOwedBy(items[0], board.endedAt)
	if ok, err = boardFallbackCarriesTx(ctx, a, board.Project, owes, fallback); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: the fallback for %s is not a live %s of this project or audience", ErrBoardInvalid, fallback.EventID, fallback.SourceKind)
	}
	_, err = a.tx.ExecContext(ctx, `UPDATE board_changes SET fallback_kind = ?, fallback_id = ? WHERE epoch = ? AND seq = ?`,
		fallback.SourceKind, fallback.SourceID, epoch, seq)
	return err
}

// Freeze responsibility at retirement. A delay in reconciling must not
// turn a claim held at close into an unowned assignment.
func boardItemOwedBy(item BoardChange, endedAt time.Time) string {
	switch item.Kind {
	case BoardKindClaim:
		return item.claimHolderAt(endedAt)
	case BoardKindBlocked:
		return item.Unblocker
	}
	return item.Recipient
}

// boardFallbackCarriesTx checks a fallback against its own record.
func boardFallbackCarriesTx(ctx context.Context, a *boardAccess, project, owes string, fallback BoardFallback) (bool, error) {
	// Leaving the optional board does not cancel a direct obligation.
	// Losing the org assignment does: the owner must take it over.
	mayCarry := func(role string, assigned bool) (bool, error) {
		if role == a.policy.Owner {
			return true, nil // already checked by withBoardReconciler
		}
		if !assigned && (owes == "" || role != owes) {
			return false, nil
		}
		active, _, err := boardOrgRoleTx(ctx, a.tx, a.policy, role)
		return active, err
	}
	if fallback.SourceKind == "job" {
		var ok bool
		err := a.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE id = ? AND lower(repo) = ?
			AND state IN ('queued', 'running', 'blocked', 'succeeded'))`, fallback.SourceID, project).Scan(&ok)
		return ok, err
	}
	if !slices.Contains([]string{"message", "directive", "note", "awaited_fact"}, fallback.SourceKind) {
		return false, fmt.Errorf("%w: a fallback is a message, directive, note, awaited_fact or job", ErrBoardInvalid)
	}
	id, err := strconv.ParseInt(fallback.SourceID, 10, 64)
	if err != nil || strconv.FormatInt(id, 10) != fallback.SourceID {
		return false, fmt.Errorf("%w: fallback ID", ErrBoardInvalid)
	}
	if fallback.SourceKind == "awaited_fact" {
		fact, err := scanAwaitedFactSubject(a.tx.QueryRowContext(ctx, awaitedFactSubjectQuery+`
			AND (state = 'satisfied' OR (state = 'waiting' AND NOT (`+awaitedFactDue+`)))`,
			id, a.now.Format(time.RFC3339Nano)))
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil || fact.SubjectKind != AwaitedFactSubjectReviewVerdict {
			return false, err
		}
		repo, _, _, err := parseReviewVerdictSubjectKey(fact.SubjectKey)
		if err != nil || !strings.EqualFold(repo, project) {
			return false, nil
		}
		if ok, err := mayCarry(strings.ToLower(fact.WaiterRole), false); err != nil || !ok {
			return false, err
		}
		if fact.State == AwaitedFactStateSatisfied {
			return true, nil
		}
		// A wait the pull request has moved past will end without telling anybody.
		reason, err := awaitedFactSupersededTx(ctx, a.tx, fact)
		return err == nil && reason == "", err
	}

	// A directive is an inbox message of that kind, and both are journal notes.
	// Only the note may record a project; its campaign may name some too.
	var repo, kind, sender, recipient string
	var control, cancelled, campaignFits bool
	err = a.tx.QueryRowContext(ctx, `SELECT lower(n.repo), COALESCE(m.kind, ''), lower(COALESCE(m.sender, '')),
			lower(COALESCE(m.recipient, '')), substr(n.body, 1, 5) = '[org:',
			`+directiveMarkerExists("n.id", "cancel")+`,
			COALESCE((SELECT MAX(named.repo = ?) FROM (
				SELECT lower(repo) AS repo FROM workflow_notes WHERE workflow_id = n.workflow_id AND workflow_id != '' AND repo != ''
				UNION ALL SELECT lower(repo) FROM jobs WHERE workflow_id = n.workflow_id AND workflow_id != '' AND repo != '') named), 1)
		FROM workflow_notes n LEFT JOIN messages m ON m.id = n.id WHERE n.id = ?`, project, id).
		Scan(&repo, &kind, &sender, &recipient, &control, &cancelled, &campaignFits)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch fallback.SourceKind {
	case "note":
		return repo == project && !control && (kind == "" || kind == "notification"), nil
	case "message":
		if kind != "message" && kind != "escalation" {
			return false, nil
		}
	case "directive":
		if kind != "directive" || cancelled {
			return false, nil
		}
	}
	onRoster := slices.Contains(a.policy.Members, recipient)
	if repo == "" {
		if !campaignFits || !onRoster || !slices.Contains(a.policy.Members, sender) {
			return false, nil
		}
	} else if repo != project {
		return false, nil
	}
	return mayCarry(recipient, owes == "" && sender == a.policy.Owner && onRoster)
}

// BoardRevoke ends one membership.
type BoardRevoke struct {
	OperationID string
	Ref         BoardRef
	Role        string
}

// BoardRevoked lists the revoked role's claims, now visibly unowned.
type BoardRevoked struct {
	Ref       BoardRef      `json:"ref"`
	Role      string        `json:"role"`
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
// once, its unsent board wakes are retired, claim offers made to it are
// withdrawn and its claims are abandoned, not handed to anybody.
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
		if a.board == nil || a.member == nil || (!a.isOwner() && in.Role != a.role) {
			return ErrBoardUnavailable
		}
		out, err = boardOperation(ctx, a, in.Ref, "revoke", in.OperationID, in, func() (BoardRevoked, int64, error) {
			out := BoardRevoked{Ref: in.Ref, Role: in.Role}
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
			// First, while a cleared wait whose wake is still queued can be told
			// from one that was handed out.
			if err := reconcileBoardWaitsTx(ctx, a); err != nil {
				return out, 0, err
			}
			if err := retireBoardWakesTx(ctx, a.tx, in.Ref.Epoch, 0, in.Role, "board membership revoked", a.now); err != nil {
				return out, 0, err
			}
			if err := withdrawBoardOffersTx(ctx, a, in.Role); err != nil {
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
	// unresolved item has no fallback, or a board wake is still in flight or has
	// an unknown outcome that nobody has settled with `gitmoot org wake`.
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
				a := &boardAccess{tx: tx, board: &board, policy: r.policy, now: now.UTC()}
				disposition, err := s.reconcileBoardEvidenceTx(ctx, a)
				if err != nil {
					return BoardMaintenance{}, err
				}
				if disposition == boardEvidenceRolledBack {
					out.RolledBack++
				} else if err := reconcileBoardWaitsTx(ctx, a); err != nil {
					return BoardMaintenance{}, err
				}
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
		// A wake that was claimed when its board ended may have been returned.
		if err := retireBoardWakesTx(ctx, tx, board.Epoch, 0, "", "board "+board.state, now); err != nil {
			return BoardMaintenance{}, err
		}
		if now.Before(board.endedAt.Add(BoardRetention)) || r.policy.Activation <= 0 ||
			slices.Contains(r.policy.Preserve, board.Attempt) {
			continue
		}
		purged, err := purgeBoardTx(ctx, tx, board.Epoch, now)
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
// owed. A wake that was coalesced into another has that one's outcome. The epoch
// itself stays used: see the boards table.
func purgeBoardTx(ctx context.Context, tx *sql.Tx, epoch int64, now time.Time) (bool, error) {
	if owed, err := countOwedBoardItemsTx(ctx, tx, epoch, now); err != nil || owed > 0 {
		return false, err
	}
	var uncertain bool
	if err := tx.QueryRowContext(ctx, `WITH RECURSIVE wakes(id, state, coalesced_into) AS (
			SELECT id, state, coalesced_into FROM wake_outbox WHERE source_kind = ? AND source_id GLOB ?
			UNION SELECT w.id, w.state, w.coalesced_into FROM wake_outbox w JOIN wakes ON w.id = wakes.coalesced_into)
		SELECT EXISTS(SELECT 1 FROM wakes WHERE state IN ('pending', 'attempted', 'delivery_unknown'))`,
		WakeOutboxSourceBoard, fmt.Sprintf("%d:*", epoch)).Scan(&uncertain); err != nil || uncertain {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM awaited_facts WHERE subject_kind = ? AND subject_key GLOB ?`,
		awaitedFactSubjectBoard, fmt.Sprintf("%d:*", epoch)); err != nil {
		return false, err
	}
	for _, table := range []string{"board_receipts", "board_operations", "board_changes", "board_members", "boards"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE epoch = ?`, epoch); err != nil {
			return false, err
		}
	}
	return true, nil
}
