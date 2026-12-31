package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardid"
)

// A board wait is an awaited_facts row whose subject_key, "<epoch>:<seq>",
// names the board item that shows where the wait stands now:
//
//   - blocked with a deadline while it waits. This item defines the wait and
//     lists its conditions as dependencies.
//   - ready, once every condition holds, addressed to the waiter.
//   - blocked without a deadline, once it expired, addressed to the escalation.
//   - superseded, once it was cancelled.
//
// The key says nothing about the board to a reader of awaited_facts. The
// deadline is kept on the item only: the ordinary awaited-fact expiry, also
// that of an older binary, must never pick up a board wait.
const awaitedFactSubjectBoard = WakeOutboxSourceBoard

// boardWaitSource is the source_kind of the items the store writes for a wait.
// Their source_id is the wait ID. A post can claim the same source, but only
// the awaited_facts row makes it a wait.
const boardWaitSource = "awaited_fact"

// boardWaitEvidence lists what verified evidence can say, by its source kind.
var boardWaitEvidence = map[string][]string{
	"check":        {"check_passed", "check_failed"},
	"review":       {"approved"},
	"merge":        {"merged"},
	"install":      {"installed"},
	"verification": {"verified"},
	"rollback":     {"rolled_back"},
}

// BoardCondition is one piece of verified evidence a wait needs: the outcome of
// an exact subject, from one kind of source. The revision is the board's own.
type BoardCondition struct {
	SourceKind string `json:"source_kind"`
	Subject    string `json:"subject"`
	Outcome    string `json:"outcome"`
}

func (c BoardCondition) String() string { return c.SourceKind + ":" + c.Outcome + ":" + c.Subject }

// parseBoardCondition reverses String: a kind and an outcome have no colon.
func parseBoardCondition(text string) BoardCondition {
	kind, rest, _ := strings.Cut(text, ":")
	outcome, subject, _ := strings.Cut(rest, ":")
	return BoardCondition{SourceKind: kind, Subject: subject, Outcome: outcome}
}

// BoardWaitRequest registers a wait of the caller for itself.
type BoardWaitRequest struct {
	OperationID string
	Ref         BoardRef
	// Conditions must all hold at once, on verified evidence of this board.
	Conditions []BoardCondition
	// Scope is the work that is held up, and NextAction what the caller does
	// once it is clear. Nothing else of the caller's work is suspended.
	Scope      []string
	NextAction string
	// Unblocker is the other role expected to clear the wait.
	Unblocker string
	// Escalation is told if the wait expires; by default the owner.
	Escalation string
	// ExpiresAt or TTL sets the deadline, within the board's own. One is needed.
	ExpiresAt time.Time
	TTL       time.Duration
}

// BoardWait is a wait and what became of it.
type BoardWait struct {
	BoardRef
	Revision string `json:"revision"`
	WaitID   int64  `json:"wait_id"`
	// EventID is the board item that shows the wait's current state.
	EventID    string           `json:"event_id"`
	Role       string           `json:"role"`
	Conditions []BoardCondition `json:"conditions"`
	Scope      []string         `json:"scope"`
	NextAction string           `json:"next_action"`
	Unblocker  string           `json:"unblocker"`
	Escalation string           `json:"escalation"`
	Deadline   time.Time        `json:"deadline"`
	// State is one of the AwaitedFactState values, and Detail says why.
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	// Delivery is the outbox state of the wake for EventID, or of the one that
	// carried it. Empty means that no wake was due.
	Delivery       string `json:"delivery,omitempty"`
	DeliveryDetail string `json:"delivery_detail,omitempty"`

	item, def BoardChange
	unsent    bool
}

// live reports whether the wait can still change: it waits, or it cleared and
// its wake has not been handed out yet.
func (w *BoardWait) live() bool {
	return w.State == AwaitedFactStateWaiting ||
		w.State == AwaitedFactStateSatisfied && w.unsent && w.item.RetiredBy == 0
}

// clearedBy returns the evidence for every condition, or nil if one is missing.
// What happened after the deadline does not clear a wait.
func (w *BoardWait) clearedBy(evidence map[string]BoardChange) []BoardChange {
	var found []BoardChange
	for _, condition := range w.def.DependsOn {
		c, ok := evidence[condition]
		if !ok || w.State == AwaitedFactStateWaiting && c.OccurredAt.After(w.Deadline) {
			return nil
		}
		found = append(found, c)
	}
	return found
}

func (in *BoardWaitRequest) normalize() error {
	if err := normalizeBoardOperation(&in.Ref, in.OperationID); err != nil {
		return err
	}
	for _, role := range []*string{&in.Unblocker, &in.Escalation} {
		if err := normalizeBoardRole(role); err != nil {
			return err
		}
	}
	var err error
	if in.Scope, err = normalizeBoardIDs("scopes", in.Scope); err != nil {
		return err
	}
	in.Conditions = slices.Clone(in.Conditions)
	slices.SortFunc(in.Conditions, func(a, b BoardCondition) int { return strings.Compare(a.String(), b.String()) })
	in.Conditions = slices.Compact(in.Conditions)
	in.ExpiresAt = in.ExpiresAt.UTC()
	invalid := ""
	switch {
	case len(in.Conditions) == 0 || len(in.Conditions) > boardMaxItems:
		invalid = fmt.Sprintf("a wait needs 1 to %d conditions", boardMaxItems)
	case len(in.Scope) == 0 || in.Unblocker == "":
		invalid = "a wait needs a scope and an unblocker"
	case in.NextAction == "" || in.NextAction == BoardActionAcceptTransfer || !slices.Contains(boardNextActions, in.NextAction):
		invalid = "next action"
	case in.ExpiresAt.IsZero() == (in.TTL == 0) || in.TTL < 0 || in.TTL > BoardRetention:
		invalid = fmt.Sprintf("a wait needs either an expiry timestamp or a positive ttl within %s", BoardRetention)
	}
	subjects := map[string]bool{}
	for _, c := range in.Conditions {
		if !slices.Contains(boardWaitEvidence[c.SourceKind], c.Outcome) || !boardid.ValidSource(c.Subject) {
			invalid = "condition is not something evidence can verify"
		} else if subjects[c.Subject] {
			invalid = "one subject cannot have two outcomes at once"
		}
		subjects[c.Subject] = true
	}
	if invalid != "" {
		return fmt.Errorf("%w: %s", ErrBoardInvalid, invalid)
	}
	return nil
}

// WaitBoard registers a wait and settles it in the same transaction if its
// conditions already hold. Evidence that arrives later settles it when it is
// reconciled. An equal wait that is still good is returned instead of a second
// one. Only a selective board wakes anybody, so only that takes waits.
func (s *Store) WaitBoard(ctx context.Context, p BoardPrincipal, in BoardWaitRequest, now time.Time) (BoardWait, error) {
	err := in.normalize()
	if err != nil {
		return BoardWait{}, err
	}
	var out BoardWait
	err = s.withBoard(ctx, p, in.Ref, true, now, func(a *boardAccess) error {
		if a.member == nil || a.policy.Mode != BoardModeSelective {
			return ErrBoardUnavailable
		}
		out, err = boardOperation(ctx, a, in.Ref, "wait", in.OperationID, in, func() (BoardWait, int64, error) {
			wait, err := waitBoardTx(ctx, a, in)
			return wait, in.Ref.Epoch, err
		})
		return err
	})
	if err != nil {
		return BoardWait{}, err
	}
	return out, nil
}

func waitBoardTx(ctx context.Context, a *boardAccess, in BoardWaitRequest) (BoardWait, error) {
	if err := a.requireOpen(in.Ref); err != nil {
		return BoardWait{}, err
	}
	deadline := in.ExpiresAt
	if in.TTL > 0 {
		deadline = a.now.Add(in.TTL)
	}
	if err := a.requireBoardExpiry(deadline); err != nil {
		return BoardWait{}, err
	}
	if !boardSubset(in.Scope, a.board.scopes) {
		return BoardWait{}, fmt.Errorf("%w: scope is not on this board", ErrBoardInvalid)
	}
	if in.Escalation == "" {
		in.Escalation = a.policy.Owner
	}
	for _, role := range []string{in.Unblocker, in.Escalation} {
		if _, err := requireBoardPeerTx(ctx, a, role); err != nil {
			return BoardWait{}, err
		}
	}
	// Settle the others first, so that none that is over counts below.
	if err := reconcileBoardWaitsTx(ctx, a); err != nil {
		return BoardWait{}, err
	}
	if err := a.requireRoom(); err != nil {
		return BoardWait{}, err
	}
	waits, err := boardWaitsTx(ctx, a.tx, a.board.Epoch, a.now)
	if err != nil {
		return BoardWait{}, err
	}
	evidence, err := boardEvidenceTx(ctx, a)
	if err != nil {
		return BoardWait{}, err
	}
	conditions := make([]string, len(in.Conditions))
	for i, c := range in.Conditions {
		conditions[i] = c.String()
	}
	var outdated BoardChange
	var live []BoardWait
	for _, w := range waits {
		if w.live() {
			live = append(live, w)
		}
		if w.item.RetiredBy != 0 || w.Role != a.role || w.NextAction != in.NextAction ||
			!slices.Equal(w.def.DependsOn, conditions) || !slices.Equal(w.Scope, in.Scope) {
			continue
		}
		switch w.State {
		case AwaitedFactStateWaiting:
			return w, nil
		case AwaitedFactStateSatisfied:
			if w.clearedBy(evidence) != nil {
				return w, nil
			}
			outdated = w.item
		}
	}
	if len(live) >= boardMaxItems {
		return BoardWait{}, fmt.Errorf("%w: the board already has %d open waits", ErrBoardConflict, boardMaxItems)
	}
	if boardWaitCycle(live, a.role, in.Unblocker, in.Scope) {
		return BoardWait{}, fmt.Errorf("%w: %s already waits for %s on this scope", ErrBoardConflict, in.Unblocker, a.role)
	}
	result, err := a.tx.ExecContext(ctx, `INSERT INTO awaited_facts(waiter_role, subject_kind, subject_key, deadline)
		VALUES (?, ?, ?, '')`, a.role, awaitedFactSubjectBoard, boardWakeSourceID(a.board.Epoch, a.board.lastSeq+1))
	if err != nil {
		return BoardWait{}, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return BoardWait{}, err
	}
	item, err := appendBoardChangeTx(ctx, a, BoardChange{Kind: BoardKindBlocked, Basis: BoardBasisObserved, Scope: in.Scope,
		Actor: a.role, Responsible: a.role, Recipient: in.Escalation, Unblocker: in.Unblocker, NextAction: in.NextAction,
		DependsOn: conditions, SourceKind: boardWaitSource, SourceID: strconv.FormatInt(id, 10), Replaces: outdated.EventID,
		ExpiresAt: deadline})
	if err != nil {
		return BoardWait{}, err
	}
	if outdated.Seq != 0 {
		if err := retireBoardChangeTx(ctx, a, outdated.Seq, item.Seq); err != nil {
			return BoardWait{}, err
		}
	}
	if err := reconcileBoardWaitsTx(ctx, a); err != nil {
		return BoardWait{}, err
	}
	return boardWaitTx(ctx, a, id)
}

// boardWaitCycle reports whether the unblocker is itself held up, directly or
// through others, by the waiter on the same scope. Then nobody could move.
func boardWaitCycle(live []BoardWait, waiter, unblocker string, scopes []string) bool {
	for _, scope := range scopes {
		path := []string{unblocker}
		for i := 0; i < len(path); i++ {
			if path[i] == waiter {
				return true
			}
			for _, w := range live {
				if w.Role == path[i] && slices.Contains(w.Scope, scope) && !slices.Contains(path, w.Unblocker) {
					path = append(path, w.Unblocker)
				}
			}
		}
	}
	return false
}

// BoardWaitCancel ends a wait whose wake has not been handed out yet.
type BoardWaitCancel struct {
	OperationID string
	Ref         BoardRef
	WaitID      int64
}

// CancelBoardWait ends a wait without waking anybody. Its waiter and the owner
// may.
func (s *Store) CancelBoardWait(ctx context.Context, p BoardPrincipal, in BoardWaitCancel, now time.Time) (BoardWait, error) {
	err := normalizeBoardOperation(&in.Ref, in.OperationID)
	if err != nil {
		return BoardWait{}, err
	}
	var out BoardWait
	err = s.withBoard(ctx, p, in.Ref, true, now, func(a *boardAccess) error {
		if a.member == nil {
			return ErrBoardUnavailable
		}
		out, err = boardOperation(ctx, a, in.Ref, "cancel_wait", in.OperationID, in, func() (BoardWait, int64, error) {
			if err := a.requireOpen(in.Ref); err != nil {
				return BoardWait{}, 0, err
			}
			w, err := boardWaitTx(ctx, a, in.WaitID)
			if err != nil {
				return BoardWait{}, 0, err
			}
			if w.Role != a.role && !a.isOwner() {
				return BoardWait{}, 0, fmt.Errorf("%w: only its waiter or the owner can cancel a wait", ErrBoardConflict)
			}
			if !w.live() {
				return BoardWait{}, 0, fmt.Errorf("%w: the wait is already over", ErrBoardConflict)
			}
			if err := moveBoardWaitTx(ctx, a, &w, BoardChange{Kind: BoardKindSuperseded, Actor: a.role},
				AwaitedFactStateSuperseded, "cancelled by "+a.role, ""); err != nil {
				return BoardWait{}, 0, err
			}
			w, err = boardWaitTx(ctx, a, in.WaitID)
			return w, in.Ref.Epoch, err
		})
		return err
	})
	if err != nil {
		return BoardWait{}, err
	}
	return out, nil
}

// BoardWaits lists the caller's waits, and for the owner everybody's, with what
// became of each and of its wake. Epoch 0 means the newest generation.
func (s *Store) BoardWaits(ctx context.Context, p BoardPrincipal, ref BoardRef, now time.Time) ([]BoardWait, error) {
	if err := ref.normalize(); err != nil {
		return nil, err
	}
	var out []BoardWait
	err := s.withBoard(ctx, p, ref, false, now, func(a *boardAccess) error {
		board, _, _, err := readableBoardTx(ctx, a, ref)
		if err != nil {
			return err
		}
		out, err = boardWaitsTx(ctx, a.tx, board.Epoch, a.now)
		if !a.isOwner() {
			out = slices.DeleteFunc(out, func(w BoardWait) bool { return w.Role != a.role })
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// boardWaitsTx returns every wait of a generation, oldest first.
func boardWaitsTx(ctx context.Context, tx *sql.Tx, epoch int64, now time.Time) ([]BoardWait, error) {
	rows, err := tx.QueryContext(ctx, `SELECT f.id, f.waiter_role, f.state, f.resolution_detail, c.seq,
			COALESCE(w.state = 'pending', 0), COALESCE(carrier.state, w.state, ''), COALESCE(carrier.last_error, w.last_error, '')
		FROM board_changes c
		JOIN awaited_facts f ON f.id = CAST(c.source_id AS INTEGER) AND f.subject_kind = ?
			AND f.subject_key = c.epoch || ':' || c.seq
		LEFT JOIN wake_outbox w ON w.source_kind = ? AND w.source_id = f.subject_key
		LEFT JOIN wake_outbox carrier ON carrier.id = w.coalesced_into AND w.state = 'superseded'
		WHERE c.epoch = ? AND c.source_kind = ? ORDER BY f.id`,
		awaitedFactSubjectBoard, WakeOutboxSourceBoard, epoch, boardWaitSource)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var waits []BoardWait
	for rows.Next() {
		var w BoardWait
		if err := rows.Scan(&w.WaitID, &w.Role, &w.State, &w.Detail, &w.item.Seq,
			&w.unsent, &w.Delivery, &w.DeliveryDetail); err != nil {
			return nil, err
		}
		waits = append(waits, w)
	}
	if err := rows.Err(); err != nil || len(waits) == 0 {
		return nil, err
	}
	items, err := queryBoardChanges(ctx, tx, now, `c.epoch = ? AND c.source_kind = ? ORDER BY c.seq`, epoch, boardWaitSource)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]BoardChange, len(items))
	for _, item := range items {
		byID[item.EventID] = item
	}
	for i := range waits {
		w := &waits[i]
		w.item = byID[boardEventID(epoch, w.item.Seq)]
		// Only the item that defines a wait has a deadline; the ones that
		// report on it lead back to it.
		w.def = w.item
		for w.def.ExpiresAt.IsZero() {
			previous, ok := byID[w.def.Replaces]
			if !ok {
				return nil, fmt.Errorf("board wait %d has no definition", w.WaitID)
			}
			w.def = previous
		}
		w.BoardRef, w.Revision, w.EventID = w.item.BoardRef, w.item.Revision, w.item.EventID
		w.Scope, w.NextAction, w.Deadline = w.def.Scope, w.def.NextAction, w.def.ExpiresAt
		w.Unblocker, w.Escalation = w.def.Unblocker, w.def.Recipient
		w.Conditions = make([]BoardCondition, len(w.def.DependsOn))
		for j, condition := range w.def.DependsOn {
			w.Conditions[j] = parseBoardCondition(condition)
		}
	}
	return waits, nil
}

func boardWaitTx(ctx context.Context, a *boardAccess, id int64) (BoardWait, error) {
	waits, err := boardWaitsTx(ctx, a.tx, a.board.Epoch, a.now)
	if err != nil {
		return BoardWait{}, err
	}
	i := slices.IndexFunc(waits, func(w BoardWait) bool { return w.WaitID == id })
	if i < 0 {
		return BoardWait{}, fmt.Errorf("%w: no wait has that ID", ErrBoardConflict)
	}
	return waits[i], nil
}

// boardEvidenceTx returns the current verified evidence by the condition it
// meets. What a wait writes is never evidence, so no wake can cause another.
func boardEvidenceTx(ctx context.Context, a *boardAccess) (map[string]BoardChange, error) {
	found, err := queryBoardChanges(ctx, a.tx, a.now, `c.epoch = ? AND c.retired_seq = 0
		AND (c.basis = 'verified' OR c.restored_from > 0)`, a.board.Epoch)
	if err != nil {
		return nil, err
	}
	evidence := make(map[string]BoardChange, len(found))
	for _, c := range found {
		evidence[BoardCondition{SourceKind: c.SourceKind, Subject: c.Subject, Outcome: c.Outcome}.String()] = c
	}
	return evidence, nil
}

// reconcileBoardWaitsTx brings every live wait of an open generation in line
// with its evidence, its deadline and its waiter's standing. Repeating it
// changes nothing. Like ending a claim it needs no room.
func reconcileBoardWaitsTx(ctx context.Context, a *boardAccess) error {
	// A wake that was claimed when its item was retired, and then returned.
	prefix := boardWakeSourceID(a.board.Epoch, 0)
	prefix = prefix[:len(prefix)-1]
	stamp := a.now.Format(time.RFC3339Nano)
	if _, err := a.tx.ExecContext(ctx, `UPDATE wake_outbox SET state = 'superseded', last_error = 'board item is no longer current',
			finished_at = ?, updated_at = ?
		WHERE state = 'pending' AND source_kind = ? AND source_id GLOB ? AND NOT EXISTS(SELECT 1 FROM board_changes
			WHERE epoch = ? AND seq = CAST(substr(wake_outbox.source_id, ?) AS INTEGER) AND retired_seq = 0)`,
		stamp, stamp, WakeOutboxSourceBoard, prefix+"*", a.board.Epoch, len(prefix)+1); err != nil {
		return err
	}
	waits, err := boardWaitsTx(ctx, a.tx, a.board.Epoch, a.now)
	if err != nil {
		return err
	}
	waits = slices.DeleteFunc(waits, func(w BoardWait) bool { return !w.live() })
	if len(waits) == 0 {
		return nil
	}
	evidence, err := boardEvidenceTx(ctx, a)
	if err != nil {
		return err
	}
	for i := range waits {
		if err := settleBoardWaitTx(ctx, a, &waits[i], evidence); err != nil {
			return err
		}
	}
	return nil
}

func settleBoardWaitTx(ctx context.Context, a *boardAccess, w *BoardWait, evidence map[string]BoardChange) error {
	peer, err := boardPeerTx(ctx, a, w.Role)
	if err != nil {
		return err
	}
	if peer == nil {
		return escalateBoardWaitTx(ctx, a, w, AwaitedFactStateSuperseded, w.Role+" is no longer an eligible member")
	}
	cleared := w.clearedBy(evidence)
	switch {
	case cleared != nil && w.State == AwaitedFactStateSatisfied:
		return nil
	case cleared != nil:
		ids := make([]string, len(cleared))
		for i, c := range cleared {
			ids[i] = c.EventID
		}
		detail, notify := "cleared by "+strings.Join(ids, ", "), w.Role
		if covered, err := boardWaitCoveredTx(ctx, a.tx, w.Role, cleared); err != nil {
			return err
		} else if covered {
			detail, notify = detail+"; the role's own review wait already woke it", ""
		}
		return moveBoardWaitTx(ctx, a, w, BoardChange{Kind: BoardKindReady, Responsible: w.Role, Recipient: w.Role,
			NextAction: w.NextAction, DependsOn: ids}, AwaitedFactStateSatisfied, detail, notify)
	case !a.now.Before(w.Deadline):
		return escalateBoardWaitTx(ctx, a, w, AwaitedFactStateExpired, "deadline expired")
	case w.State == AwaitedFactStateSatisfied:
		// Nobody was told yet, so the wait goes on instead of being lost.
		return moveBoardWaitTx(ctx, a, w, BoardChange{Kind: BoardKindBlocked, Responsible: w.Role, Recipient: w.Escalation,
			Unblocker: w.Unblocker, NextAction: w.NextAction, DependsOn: w.def.DependsOn, ExpiresAt: w.Deadline},
			AwaitedFactStateWaiting, "", "")
	}
	return nil
}

// boardWaitCoveredTx reports whether the role's ordinary review waits already
// told it of every verdict the board wait cleared on.
func boardWaitCoveredTx(ctx context.Context, tx *sql.Tx, role string, evidence []BoardChange) (bool, error) {
	for _, c := range evidence {
		covered := false
		if c.SourceKind == "review" {
			// As in reviewVerdictFact, which names the job that answered.
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM awaited_facts WHERE waiter_role = ? AND subject_kind = ?
				AND state = 'satisfied' AND instr(resolution_detail, ?) > 0)`, role, AwaitedFactSubjectReviewVerdict,
				" job "+c.SourceID+" at head ").Scan(&covered); err != nil {
				return false, err
			}
		}
		if !covered {
			return false, nil
		}
	}
	return true, nil
}

// escalateBoardWaitTx ends a wait nobody will act on and hands it to the
// escalation, or to the owner if that role is no longer eligible. The item stays
// current until somebody replaces it.
func escalateBoardWaitTx(ctx context.Context, a *boardAccess, w *BoardWait, state, detail string) error {
	target := ""
	for _, role := range []string{w.Escalation, a.policy.Owner} {
		peer, err := boardPeerTx(ctx, a, role)
		if err != nil {
			return err
		}
		if peer != nil {
			target = role
			break
		}
	}
	notify := target
	if target == a.role {
		notify = "" // its own operation ended the wait
	}
	return moveBoardWaitTx(ctx, a, w, BoardChange{Kind: BoardKindBlocked, Responsible: w.Role, Recipient: target,
		Unblocker: w.Unblocker, NextAction: "unblock", DependsOn: w.def.DependsOn}, state, detail, notify)
}

// moveBoardWaitTx replaces the wait's item with next, which also retires a wake
// for the old one that was not sent, and queues a wake for notify, if any.
func moveBoardWaitTx(ctx context.Context, a *boardAccess, w *BoardWait, next BoardChange, state, detail, notify string) error {
	next.Basis, next.Scope, next.Replaces = BoardBasisObserved, w.Scope, w.EventID
	next.SourceKind, next.SourceID = boardWaitSource, strconv.FormatInt(w.WaitID, 10)
	next, err := appendBoardChangeTx(ctx, a, next)
	if err != nil {
		return err
	}
	if err := retireBoardChangeTx(ctx, a, w.item.Seq, next.Seq); err != nil {
		return err
	}
	stamp := a.now.Format(time.RFC3339Nano)
	satisfied, expired := "", ""
	switch state {
	case AwaitedFactStateSatisfied:
		satisfied = stamp
	case AwaitedFactStateExpired:
		expired = stamp
	}
	source := boardWakeSourceID(next.Epoch, next.Seq)
	if _, err := a.tx.ExecContext(ctx, `UPDATE awaited_facts SET subject_key = ?, state = ?, resolution_detail = ?,
		satisfied_at = ?, expired_at = ?, updated_at = ? WHERE id = ?`,
		source, state, detail, satisfied, expired, stamp, w.WaitID); err != nil || notify == "" {
		return err
	}
	// Not insertWakeOutboxTx: that also files an ordinary inbox message, which
	// would outlive the board and reach the role without its checks. The key of
	// its own keeps ordinary mail out of a batch that may be refused.
	_, err = a.tx.ExecContext(ctx, `INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key)
		VALUES (?, ?, ?, ?)`, WakeOutboxSourceBoard, source, notify, WakeOutboxKindBoard+":"+notify)
	return err
}

func boardWakeSourceID(epoch, seq int64) string { return fmt.Sprintf("%d:%d", epoch, seq) }

// supersedeBoardWaitsTx ends the waits of a generation that ended. Their items
// stay among its unresolved work.
func supersedeBoardWaitsTx(ctx context.Context, tx *sql.Tx, epoch int64, detail string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE awaited_facts SET state = 'superseded', resolution_detail = ?, updated_at = ?
		WHERE state = 'waiting' AND subject_kind = ? AND subject_key GLOB ?`,
		detail, now.UTC().Format(time.RFC3339Nano), awaitedFactSubjectBoard, fmt.Sprintf("%d:*", epoch))
	return err
}

// requireNoBoardWaitTx refuses to replace the item of a wait that still waits:
// an answer by post must not end it before its evidence is there.
func requireNoBoardWaitTx(ctx context.Context, a *boardAccess, item BoardChange) error {
	var waiting bool
	if err := a.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM awaited_facts
		WHERE state = 'waiting' AND subject_kind = ? AND subject_key = ?)`,
		awaitedFactSubjectBoard, boardWakeSourceID(item.Epoch, item.Seq)).Scan(&waiting); err != nil {
		return err
	}
	if waiting {
		return fmt.Errorf("%w: %s is a wait; cancel it instead", ErrBoardConflict, item.EventID)
	}
	return nil
}

// requireBoardWaitClearTx checks a wait's ready item against the evidence once
// more. Only the store writes items without an actor.
func requireBoardWaitClearTx(ctx context.Context, a *boardAccess, item BoardChange) error {
	if item.Actor != "" || item.SourceKind != boardWaitSource || item.Kind != BoardKindReady {
		return nil
	}
	waits, err := boardWaitsTx(ctx, a.tx, a.board.Epoch, a.now)
	if err != nil {
		return err
	}
	evidence, err := boardEvidenceTx(ctx, a)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(waits, func(w BoardWait) bool {
		return w.item.Seq == item.Seq && w.State == AwaitedFactStateSatisfied && w.clearedBy(evidence) != nil
	}) {
		return fmt.Errorf("%w: the evidence behind %s no longer holds", ErrBoardConflict, item.EventID)
	}
	return nil
}

// AuthorizeBoardWake decides whether a queued board wake may be sent now, and
// returns the item it is about. It first reads the evidence again and settles
// the waits, and keeps that also when it refuses.
//
// Call it right before ClaimWakeOutbox, which fails if the wake was retired in
// between. ErrBoardUnavailable means not now: the board is off, or the role has
// no proven process. A wake that is still pending then waits for the next try.
// Any other board error means the wake is void: do not claim it. The store has
// retired it, or MaintainBoards does once it ends the board. If it is refused
// after the claim but before anything was sent, return it with
// FinishOrRetryWakeOutbox: only a pending wake can go back to waiting for its
// evidence.
func (s *Store) AuthorizeBoardWake(ctx context.Context, wakeID int64, now time.Time) (BoardChange, error) {
	var source, role string
	err := s.db.QueryRowContext(ctx, `SELECT source_id, target_role FROM wake_outbox WHERE id = ? AND source_kind = ?`,
		wakeID, WakeOutboxSourceBoard).Scan(&source, &role)
	epochText, seqText, _ := strings.Cut(source, ":")
	epoch, _ := strconv.ParseInt(epochText, 10, 64)
	seq, _ := strconv.ParseInt(seqText, 10, 64)
	ref := BoardRef{Epoch: epoch}
	if err == nil {
		err = s.db.QueryRowContext(ctx, `SELECT project, attempt FROM boards WHERE epoch = ?`, epoch).Scan(&ref.Project, &ref.Attempt)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return BoardChange{}, fmt.Errorf("%w: no such board wake", ErrBoardConflict)
	}
	if err != nil {
		return BoardChange{}, maskBoardError(err)
	}
	var item BoardChange
	var refused error
	err = s.withBoardTx(ctx, ref, true, now, func(a *boardAccess) error {
		if a.board == nil {
			return ErrBoardUnavailable
		}
		if err := a.requireOpen(ref); err != nil {
			return err
		}
		disposition, err := s.reconcileBoardEvidenceTx(ctx, a)
		if err != nil {
			return err
		}
		if disposition == boardEvidenceRolledBack {
			refused = ErrBoardClosed
			return nil
		}
		if err := reconcileBoardWaitsTx(ctx, a); err != nil {
			return err
		}
		var unsent bool
		if err := a.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM wake_outbox WHERE id = ? AND state IN ('pending', 'attempted'))`,
			wakeID).Scan(&unsent); err != nil {
			return err
		}
		if !unsent {
			refused = fmt.Errorf("%w: the wake is already settled", ErrBoardConflict)
			return nil
		}
		item, err = authorizeBoardDeliveryTx(ctx, a, BoardDelivery{Ref: ref, EventID: boardEventID(epoch, seq), Role: role, Wake: true})
		var storage *boardStorageError
		if errors.As(maskBoardError(err), &storage) {
			return err
		}
		refused = err
		return nil
	})
	if err = errors.Join(err, refused); err != nil {
		return BoardChange{}, err
	}
	return item, nil
}
