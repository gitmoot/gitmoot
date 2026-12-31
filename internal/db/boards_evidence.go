package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardevidence"
	"github.com/gitmoot/gitmoot/internal/boardid"
)

// BoardEvidenceReader reads the authenticated local history for target at or
// beyond the last observed position. It runs under the board writer lock; use
// only tx, never the Store or a network client. Missing coverage, including a
// missing tail, must produce an incomplete snapshot. A full cut after downtime
// includes every intervening source event, not only the latest green result.
type BoardEvidenceReader func(ctx context.Context, tx *sql.Tx, target boardevidence.Target, position int64) (boardevidence.Snapshot, error)

// BoardApproval selects a proven independent approval from the store's jobs.
type BoardApproval func(jobs []Job, repo string, pr int, head, severity string) string

// SetBoardEvidenceReader is for daemon construction, never a participant.
// Without independently authenticated producers leave the reader unset.
func (s *Store) SetBoardEvidenceReader(read BoardEvidenceReader, approve BoardApproval) {
	s.boardEvidence, s.boardApproval = read, approve
}

// ReconcileBoardEvidence is the daemon's event path. Maintenance also runs
// this projection after restart. False means no complete cut was available or
// the board had no room for it and rolled back; either way earlier readiness
// has been withdrawn. No ordinary messages or waits change.
func (s *Store) ReconcileBoardEvidence(ctx context.Context, ref BoardRef, now time.Time) (bool, error) {
	if err := ref.normalize(); err != nil {
		return false, err
	}
	if s.boardEvidence == nil {
		return false, ErrBoardUnavailable
	}
	var disposition boardEvidenceDisposition
	err := s.withBoardTx(ctx, ref, true, now, func(a *boardAccess) error {
		if a.board == nil {
			return ErrBoardUnavailable
		}
		if err := a.requireOpen(ref); err != nil {
			return err
		}
		var err error
		disposition, err = s.reconcileBoardEvidenceTx(ctx, a)
		return err
	})
	return disposition == boardEvidenceCurrent && err == nil, err
}

// boardEvidenceDisposition is what one reconciliation did to its generation.
type boardEvidenceDisposition int

const (
	// boardEvidenceUnavailable: no complete, consistent cut, so no verified
	// item is current. The generation stays open.
	boardEvidenceUnavailable boardEvidenceDisposition = iota
	// boardEvidenceCurrent: the verified items are those of a complete cut.
	boardEvidenceCurrent
	// boardEvidenceRolledBack: the generation had no room for the change and
	// was ended, with its verified items in the history only.
	boardEvidenceRolledBack
)

// boardEvidenceCursor is the checkpoint of one generation, stored as JSON in
// boards.evidence_cursor. That is empty until the first cut has been read.
type boardEvidenceCursor struct {
	Position int64
	Digest   string
	Conflict bool
	Current  bool
}

// Reviews are read anew from SQLite even when the external cut did not move.
func (s *Store) reconcileBoardEvidenceTx(ctx context.Context, a *boardAccess) (boardEvidenceDisposition, error) {
	b := a.board
	target := boardevidence.Target{Project: b.Project, Attempt: b.Attempt, Epoch: b.Epoch, Revision: b.revision}
	var prior boardEvidenceCursor
	var raw string
	if err := a.tx.QueryRowContext(ctx, `SELECT evidence_cursor FROM boards WHERE epoch=?`, b.Epoch).Scan(&raw); err != nil {
		return boardEvidenceUnavailable, err
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &prior); err != nil {
			return boardEvidenceUnavailable, err
		}
	}
	if s.boardEvidence == nil && !prior.Current {
		return boardEvidenceUnavailable, nil
	}
	cut := boardevidence.Snapshot{Position: prior.Position}
	if s.boardEvidence != nil {
		candidate, readErr := s.boardEvidence(ctx, a.tx, target, prior.Position)
		if readErr == nil && candidate.Target == target && candidate.Position >= prior.Position && candidate.Position > 0 {
			cut = candidate
		}
	}
	facts, members, merged := cut.Facts()
	next := boardEvidenceCursor{Position: cut.Position, Current: cut.Complete}
	if cut.Complete {
		data, err := json.Marshal(struct {
			Facts   []boardevidence.Fact
			Members map[int]string
			Merges  map[int]boardevidence.Fact
		}{facts, members, merged})
		if err != nil {
			return boardEvidenceUnavailable, err
		}
		next.Digest = fmt.Sprintf("%x", sha256.Sum256(data))
	}
	// Never choose a winner for two different cuts at the same position.
	// Only a newer full snapshot can resolve that conflict. A simple gap
	// can be filled by the complete cut at the observed high-water mark.
	if next.Position == prior.Position {
		if prior.Conflict || next.Current && prior.Digest != "" && prior.Digest != next.Digest {
			next.Conflict, next.Current, facts, members = true, false, nil, nil
		}
		if !next.Current {
			next.Digest = prior.Digest
		}
	}
	if s.boardApproval != nil && len(members) != 0 {
		severity := s.blockingSeverityFor(b.Project)
		for _, pr := range slices.Sorted(maps.Keys(members)) {
			merge, asserted := merged[pr]
			if asserted && merge.OccurredAt.IsZero() {
				continue
			}
			fact, err := s.boardReviewTx(ctx, a, pr, members[pr], severity, merge.OccurredAt)
			if err != nil {
				return boardEvidenceUnavailable, err
			}
			if fact.SourceID != "" {
				facts = append(facts, fact)
			}
		}
	}
	err := applyBoardFactsTx(ctx, a, facts)
	if errors.Is(err, errBoardEvidenceConflict) {
		next.Conflict, next.Current = true, false
		err = applyBoardFactsTx(ctx, a, nil)
	}
	full := errors.Is(err, errBoardEvidenceFull)
	if full {
		next.Current = false
		err = rollBackBoardEvidenceTx(ctx, a)
	}
	if err != nil {
		return boardEvidenceUnavailable, err
	}
	if next != prior {
		data, err := json.Marshal(next)
		if err != nil {
			return boardEvidenceUnavailable, err
		}
		if _, err := a.tx.ExecContext(ctx, `UPDATE boards SET evidence_cursor=? WHERE epoch=?`, string(data), b.Epoch); err != nil {
			return boardEvidenceUnavailable, err
		}
	}
	switch {
	case full:
		return boardEvidenceRolledBack, nil
	case next.Current:
		return boardEvidenceCurrent, nil
	}
	return boardEvidenceUnavailable, nil
}

// rollBackBoardEvidenceTx ends a generation that has no room to record a
// change of its evidence. There is no sequence left for a marker, so each
// verified item is retired by its own, like one that was history on arrival.
func rollBackBoardEvidenceTx(ctx context.Context, a *boardAccess) error {
	if _, err := a.tx.ExecContext(ctx, `UPDATE board_changes SET retired_seq=seq
		WHERE epoch=? AND (basis='verified' OR restored_from>0) AND retired_seq=0`, a.board.Epoch); err != nil {
		return err
	}
	return endBoardTx(ctx, a.tx, a.board.Epoch, BoardStateRolledBack, a.now)
}

func (s *Store) boardReviewTx(ctx context.Context, a *boardAccess, pr int, head, severity string, mergedAt time.Time) (boardevidence.Fact, error) {
	repo := a.board.Project
	// A verdict completed after merge cannot witness approval or supersede
	// an earlier objection. Use the same terminal event as the citation.
	before := ""
	if !mergedAt.IsZero() {
		before = mergedAt.UTC().Format(time.DateTime + ".999999999")
	}
	rows, err := a.tx.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE lower(repo)=? AND pull_request=? AND type IN ('review','implement')
		AND (type!='review' OR state!='succeeded' OR ?='' OR
			coalesce((SELECT created_at FROM job_events WHERE job_id=jobs.id AND kind='succeeded' ORDER BY id DESC LIMIT 1), '') < ?)
		ORDER BY created_at DESC, id DESC`, repo, pr, before, before)
	if err != nil {
		return boardevidence.Fact{}, err
	}
	jobs, err := scanJobs(rows)
	if err != nil {
		return boardevidence.Fact{}, err
	}
	id := s.boardApproval(jobs, repo, pr, head, severity)
	if !boardid.ValidSource(id) {
		return boardevidence.Fact{}, nil
	}
	// Terminal transition and verdict are written together. updated_at can
	// change later, so absence of this event means unknown source time.
	var event int64
	var stamp string
	err = a.tx.QueryRowContext(ctx, `SELECT id, created_at FROM job_events WHERE job_id=? AND kind='succeeded' ORDER BY id DESC LIMIT 1`, id).Scan(&event, &stamp)
	if errors.Is(err, sql.ErrNoRows) {
		return boardevidence.Fact{}, nil
	}
	if err != nil {
		return boardevidence.Fact{}, err
	}
	at, err := time.Parse(time.DateTime, stamp)
	if err != nil || at.IsZero() || !mergedAt.IsZero() && !at.Before(mergedAt) {
		return boardevidence.Fact{}, nil
	}
	return boardevidence.Fact{SourceKind: "review", SourceID: id, SourceVersion: event,
		Subject: fmt.Sprintf("pr:%d:%s:review:%s", pr, head, DefaultReviewPurpose), Outcome: "approved", OccurredAt: at}, nil
}
