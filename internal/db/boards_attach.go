package db

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	boardTurnItems = 8
	boardTurnBytes = 2048
	// Outside the participant operation-ID grammar. One durable claim per
	// recipient and event, purged with the generation, not a read receipt.
	boardAttachmentPrefix = "@attach:"
)

// A turn is optional. Its absence must not move any ordinary inbox cursor.
// A claim without a delivery receipt may have reached the pipe: never repeat
// it automatically. All unread items remain available to an explicit read.
type boardAttachment struct {
	Sequence int64  `json:"sequence"`
	QueuedAt string `json:"queued_at"`
	Cause    string `json:"cause"`
	Bytes    int    `json:"bytes"`
}

// AttachBoardTurn writes one optional addition to an already-starting local
// turn. The clock is sampled again after waiting for the writer lock and at
// handoff. No external I/O runs under a database transaction.
func (s *Store) AttachBoardTurn(ctx context.Context, p BoardPrincipal, dst io.Writer, clock func() time.Time) error {
	ref := BoardRef{Project: p.project, Attempt: p.attempt}
	var text string
	var ids []string
	var seqs []int64
	err := s.withBoard(ctx, p, ref, true, clock(), func(a *boardAccess) error {
		a.now = clock().UTC()
		if err := a.mayAttach(); err != nil {
			return err
		}
		ref = a.board.BoardRef
		items, err := attachmentCandidates(ctx, a, nil)
		if err != nil || len(items) == 0 {
			return err
		}
		var lines []string
		text, lines = renderBoardTurn(ref, p.role, items)
		for i, line := range lines {
			c := items[i]
			claim := boardAttachment{Sequence: c.Seq, QueuedAt: formatWorkspaceTime(a.now), Cause: c.Kind, Bytes: len(line)}
			if i == 0 {
				claim.Bytes = len(text)
				for _, other := range lines[1:] {
					claim.Bytes -= len(other)
				}
			}
			_, err := boardOperation(ctx, a, ref, "attach", boardAttachmentPrefix+c.EventID, c.EventID, func() (boardAttachment, int64, error) {
				return claim, ref.Epoch, nil
			})
			if err != nil {
				return err
			}
			ids = append(ids, c.EventID)
			seqs = append(seqs, c.Seq)
		}
		return nil
	})
	if err != nil || len(ids) == 0 {
		return err
	}
	// Reopen on the pinned epoch. In particular a revoked subscription,
	// retired event or released claim cannot authorize a stale attachment.
	err = s.withBoard(ctx, p, ref, false, clock(), func(a *boardAccess) error {
		if err := a.mayAttach(); err != nil || a.board.Epoch != ref.Epoch {
			return ErrBoardUnavailable
		}
		_, err := attachmentCandidates(ctx, a, seqs)
		return err
	})
	if err != nil {
		return err
	}
	if n, err := io.WriteString(dst, text); err != nil {
		return err
	} else if n != len(text) {
		return io.ErrShortWrite
	}
	return s.ConfirmBoardChanges(ctx, p, BoardConfirm{Ref: ref, Stage: BoardStageDelivered, EventIDs: ids}, clock())
}

func (a *boardAccess) mayAttach() error {
	if a.board == nil || a.member == nil || !a.member.subscribed ||
		(a.policy.Mode != BoardModeShared && a.policy.Mode != BoardModeSelective) ||
		a.policy.IsBound == nil || !a.policy.IsBound(a.role) ||
		a.board.effectiveState(a.policy, a.now) != BoardStateOpen {
		return ErrBoardUnavailable
	}
	return nil
}

// Only the first pass ranks and claims candidates. At handoff, recheck the
// exact claimed set. A wake in ANY state owns that channel for this event,
// including a completed wake that is no longer an outbox obligation.
func attachmentCandidates(ctx context.Context, a *boardAccess, claimed []int64) ([]BoardChange, error) {
	stamp := formatWorkspaceTime(a.now)
	where := `c.epoch=? AND c.retired_seq=0 AND c.actor!=? AND (c.expires_at='' OR c.expires_at>?) AND ` + boardActionable + `
		AND NOT EXISTS(SELECT 1 FROM board_receipts r WHERE r.epoch=c.epoch AND r.seq=c.seq AND r.role=?)
		AND NOT EXISTS(SELECT 1 FROM wake_outbox w WHERE w.source_kind='board_change'
			AND w.source_id=c.epoch||':'||c.seq AND w.target_role=?)`
	args := []any{a.board.Epoch, a.role, stamp, stamp, stamp, a.role, a.role}
	if a.policy.Mode == BoardModeSelective {
		// Form the role's dependency and scope sets once, not once per
		// candidate. Being on the team alone does not establish relevance.
		where += ` AND (? IN (c.recipient,c.responsible,c.unblocker)
			OR 'b'||c.epoch||'-'||c.seq IN (
				SELECT d.value FROM board_changes owned, json_each(owned.depends_on) d
				WHERE owned.epoch=? AND owned.retired_seq=0 AND (owned.expires_at='' OR owned.expires_at>?)
				AND ? IN (owned.responsible,owned.recipient))
			OR EXISTS(SELECT 1 FROM json_each(c.scope) item WHERE item.value IN (
				SELECT scope.value FROM board_changes held, json_each(held.scope) scope
				WHERE held.epoch=? AND held.retired_seq=0 AND held.kind='claim'
				AND held.claim_action IN ('reserve','transfer') AND held.responsible=?
				AND (held.expires_at='' OR held.expires_at>?))))`
		args = append(args, a.role, a.board.Epoch, stamp, a.role, a.board.Epoch, a.role, stamp)
	}
	if claimed != nil {
		encoded, err := json.Marshal(claimed)
		if err != nil {
			return nil, err
		}
		var count int
		if err := a.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM board_changes c WHERE `+where+
			` AND c.seq IN (SELECT value FROM json_each(?))`, append(args, string(encoded))...).Scan(&count); err != nil {
			return nil, err
		}
		if count != len(claimed) {
			return nil, ErrBoardUnavailable
		}
		return nil, nil
	}
	where += ` AND NOT EXISTS(SELECT 1 FROM board_operations o WHERE o.project=b.project AND o.attempt=b.attempt
		AND o.actor=? AND o.operation_id=?||'b'||c.epoch||'-'||c.seq)`
	args = append(args, a.role, boardAttachmentPrefix)
	where += ` ORDER BY CASE WHEN ? IN (c.recipient,c.unblocker,c.responsible) THEN 0
		WHEN c.kind IN ('warning','blocked') THEN 1 ELSE 2 END,c.seq LIMIT ?`
	return queryBoardChanges(ctx, a.tx, a.now, where, append(args, a.role, boardTurnItems)...)
}

func renderBoardTurn(ref BoardRef, role string, items []BoardChange) (string, []string) {
	// Rank is not sequence order. A continuation at the last displayed item
	// could skip older routine changes. Explicit unread starts at the beginning
	// of this generation and skips only the reader's own confirmations.
	header := fmt.Sprintf("Board %s %s @%d %s — context only, no reply required.\n", ref.Project, ref.Attempt, ref.Epoch, items[0].Revision)
	footer := fmt.Sprintf("Unread: gitmoot board changes --project %s --attempt %s --epoch %d --unread --cursor %s\n", ref.Project, ref.Attempt, ref.Epoch, boardCursor(ref, role, boardStreamUnread, 0))
	used := len(header) + len(footer)
	var lines []string
	for _, item := range items {
		basis := item.Basis
		if item.RestoredFrom != 0 {
			basis = BoardBasisVerified
		}
		line := item.EventID + " " + item.Kind + " " + basis
		if role == item.Recipient || role == item.Responsible || role == item.Unblocker {
			line += " for:you"
		}
		if item.SourceID != "" {
			line += fmt.Sprintf(" %s:%s v%d", item.SourceKind, item.SourceID, item.SourceVersion)
		}
		for _, value := range []string{item.Outcome, item.ClaimAction, item.NextAction} {
			if value != "" {
				line += " " + value
			}
		}
		line += "\n"
		if used+len(line) > boardTurnBytes {
			break
		}
		lines = append(lines, line)
		used += len(line)
	}
	return header + strings.Join(lines, "") + footer, lines
}
