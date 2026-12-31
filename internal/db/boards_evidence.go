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
	Receipts map[string]string `json:",omitempty"`
}

// A complete cut includes both logs from their first receipt, not just
// events matching this release. Pin their identities before projection.
// Never replace a fingerprint or forget one across gaps or contradictions.
func (c *boardEvidenceCursor) observeReceipts(project string, h boardevidence.InstallHistory) error {
	remaining := len(c.Receipts)
	seen := make(map[string]bool)
	conflict := false
	for _, log := range []struct {
		prefix, producer string
		events           []boardevidence.InstallReceipt
	}{{"i:", h.Installer, h.Installations}, {"v:", h.Verifier, h.Verifications}} {
		for _, r := range log.events {
			if r.Repo != project || r.Producer != log.producer || !boardid.ValidSource(r.ID) {
				continue
			}
			key := log.prefix + r.ID
			digest := r.Digest()
			if old, ok := c.Receipts[key]; ok {
				if !seen[key] {
					remaining--
				}
				if old != digest {
					conflict = true
				}
			} else {
				if len(c.Receipts) >= boardMaxChanges {
					return errBoardEvidenceFull
				}
				if c.Receipts == nil {
					c.Receipts = make(map[string]string)
				}
				c.Receipts[key] = digest
			}
			seen[key] = true
		}
	}
	if conflict || remaining != 0 {
		return errBoardEvidenceConflict
	}
	return nil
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
	next := boardEvidenceCursor{Position: cut.Position, Current: cut.Complete, Receipts: prior.Receipts}
	oldCount := len(prior.Receipts)
	var err error
	if cut.Complete {
		err = next.observeReceipts(b.Project, cut.Install)
		if err != nil {
			cut.Complete, next.Current, next.Conflict = false, false, true
		}
	}
	facts, members, merged := cut.Facts()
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
		if prior.Conflict || next.Current && prior.Digest != "" && (prior.Digest != next.Digest || oldCount != len(next.Receipts)) {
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
	if err == nil {
		err = applyBoardFactsTx(ctx, a, facts)
	}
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
	if next.Position != prior.Position || next.Current != prior.Current || next.Conflict != prior.Conflict ||
		next.Digest != prior.Digest || oldCount != len(next.Receipts) {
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
	rows, err := a.tx.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE lower(repo)=? AND pull_request=? AND type IN ('review','implement')
		ORDER BY created_at DESC, id DESC`, repo, pr)
	if err != nil {
		return boardevidence.Fact{}, err
	}
	jobs, err := scanJobs(rows)
	if err != nil {
		return boardevidence.Fact{}, err
	}
	// Terminal transition and verdict are written together. updated_at can
	// change later, so absence of this event means unknown source time.
	type completion struct {
		event int64
		at    time.Time
	}
	completed := make(map[string]completion, len(jobs))
	// CROSS JOIN keeps the indexed job lookup outermost.
	rows, err = a.tx.QueryContext(ctx, `SELECT e.job_id, e.id, e.created_at
		FROM jobs j CROSS JOIN job_events e ON e.job_id=j.id AND e.kind='succeeded'
		WHERE lower(j.repo)=? AND j.pull_request=? AND j.type IN ('review','implement')`, repo, pr)
	if err != nil {
		return boardevidence.Fact{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, stamp string
		var event int64
		if err := rows.Scan(&id, &event, &stamp); err != nil {
			return boardevidence.Fact{}, err
		}
		if event > completed[id].event {
			at, _ := time.Parse(time.DateTime, stamp) // zero is undated
			completed[id] = completion{event, at}
		}
	}
	if err := rows.Err(); err != nil {
		return boardevidence.Fact{}, err
	}

	// Stored times name a whole second, so one in the second of the merge
	// proves neither order.
	mergeSecond := mergedAt.Truncate(time.Second)
	afterMerge := func(at time.Time) bool {
		return !mergedAt.IsZero() && !at.Before(mergeSecond.Add(time.Second))
	}
	proven := jobs[:0]
	var uncertain []Job
	for _, job := range jobs {
		// Authorship recorded later still counts against independence.
		if job.Type != "review" {
			proven = append(proven, job)
			continue
		}
		created, _ := time.Parse(time.DateTime, job.CreatedAt)
		if job.State != "succeeded" {
			if !afterMerge(created) {
				proven = append(proven, job)
			}
			continue
		}
		done := completed[job.ID].at
		switch {
		case afterMerge(done) || done.IsZero() && afterMerge(created):
			// It cannot have stood at the merge.
		case done.IsZero() || done.Before(created) || !mergedAt.IsZero() && !done.Before(mergeSecond):
			uncertain = append(uncertain, job)
		default:
			proven = append(proven, job)
		}
	}
	id := s.boardApproval(proven, repo, pr, head, severity)
	done := completed[id]
	if !boardid.ValidSource(id) || done.at.IsZero() {
		return boardevidence.Fact{}, nil
	}
	// A verdict of uncertain time is never cited and never clears an
	// objection, but its own objection leaves the approval unknown. Add each
	// one alone, so that one cannot clear another.
	for _, job := range uncertain {
		if s.boardApproval(append(proven, job), repo, pr, head, severity) == "" {
			return boardevidence.Fact{}, nil
		}
	}
	return boardevidence.Fact{SourceKind: "review", SourceID: id, SourceVersion: done.event,
		Subject: fmt.Sprintf("pr:%d:%s:review:%s", pr, head, DefaultReviewPurpose), Outcome: "approved", OccurredAt: done.at}, nil
}
