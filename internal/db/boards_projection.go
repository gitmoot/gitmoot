package db

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/gitmoot/gitmoot/internal/boardevidence"
	"github.com/gitmoot/gitmoot/internal/boardid"
)

// The source event and the logical slot are different identities. In
// particular two attempts of one workflow have different IDs, and a rollback
// replaces an installation even though their source kinds differ.
type boardFactKey struct {
	kind, id, subject string
	version           int64
}

var errBoardEvidenceConflict = errors.New("inconsistent evidence")
var errBoardEvidenceFull = errors.New("evidence capacity exceeded")

func applyBoardFactsTx(ctx context.Context, a *boardAccess, facts []boardevidence.Fact) error {
	known, err := queryBoardChanges(ctx, a.tx, a.now, `c.epoch=? AND c.basis='verified' ORDER BY c.seq`, a.board.Epoch)
	if err != nil {
		return err
	}
	index := make(map[boardFactKey]BoardChange, len(known))
	current := map[string]BoardChange{}
	for _, c := range known {
		index[boardFactKey{c.SourceKind, c.SourceID, c.Subject, c.SourceVersion}] = c
		if c.RetiredBy == 0 {
			current[c.Subject] = c
		}
	}
	// The projectors emit a deterministic history and at most one current
	// event per slot. Never overwrite an immutable occurrence on correction.
	wanted := map[string]boardFactKey{}
	for _, f := range facts {
		k := boardFactKey{f.SourceKind, f.SourceID, f.Subject, f.SourceVersion}
		old, exists := index[k]
		_, duplicate := wanted[f.Subject]
		if !boardid.ValidSource(f.SourceID) || !boardid.ValidSource(f.Subject) ||
			!slices.Contains(boardSourceKinds, f.SourceKind) || !slices.Contains(boardOutcomes, f.Outcome) ||
			f.SourceVersion <= 0 || f.OccurredAt.IsZero() || !f.Historical && duplicate ||
			exists && (old.Outcome != f.Outcome || !old.OccurredAt.Equal(f.OccurredAt)) {
			return errBoardEvidenceConflict
		}
		if !f.Historical {
			wanted[f.Subject] = k
		}
	}
	required := int64(0)
	for slot := range current {
		if _, ok := wanted[slot]; !ok {
			required++
		}
	}
	for _, f := range facts {
		c, ok := index[boardFactKey{f.SourceKind, f.SourceID, f.Subject, f.SourceVersion}]
		if !ok || !f.Historical && c.RetiredBy != 0 {
			required++
		}
	}
	if required > 0 && a.board.lastSeq+required > boardMaxChanges {
		return errBoardEvidenceFull
	}
	// A withdrawal or a gap may have no replacement event. Give it its own
	// sequence and cancel only pending board wakes, never mandatory notices.
	for _, slot := range slices.Sorted(maps.Keys(current)) {
		if _, ok := wanted[slot]; ok {
			continue
		}
		old := current[slot]
		marker, err := appendBoardChangeTx(ctx, a, BoardChange{Kind: BoardKindSuperseded, Basis: BoardBasisObserved,
			Subject: slot, Scope: old.Scope, Replaces: old.EventID})
		if err != nil {
			return err
		}
		if err := retireBoardChangeTx(ctx, a, old.Seq, marker.Seq); err != nil {
			return err
		}
	}
	for _, f := range facts {
		key := boardFactKey{f.SourceKind, f.SourceID, f.Subject, f.SourceVersion}
		prior, exists := index[key]
		if exists && (f.Historical || prior.RetiredBy == 0) {
			continue
		}
		c := BoardChange{Kind: BoardKindDone, Basis: BoardBasisVerified, Scope: a.board.scopes,
			SourceKind: f.SourceKind, SourceID: f.SourceID, SourceVersion: f.SourceVersion,
			Subject: f.Subject, Outcome: f.Outcome, OccurredAt: f.OccurredAt.UTC()}
		if f.SourceKind == "review" || f.SourceKind == "check" {
			c.Kind = BoardKindFinding
		}
		old := current[f.Subject]
		if f.Historical {
			c.RetiredBy = a.board.lastSeq + 1
		} else {
			c.Replaces = old.EventID
		}
		if exists {
			// A complete resync proves a previously withdrawn occurrence is
			// current again. Restore its identity, not a second source event.
			// The observation has a new cursor position, not a new verdict.
			if _, err := a.tx.ExecContext(ctx, `UPDATE board_changes SET retired_seq=0 WHERE epoch=? AND seq=?`, prior.Epoch, prior.Seq); err != nil {
				return err
			}
			c = BoardChange{Kind: BoardKindSuperseded, Basis: BoardBasisObserved, Scope: prior.Scope,
				Subject: prior.Subject, DependsOn: []string{prior.EventID}, Replaces: old.EventID}
		}
		added, err := appendBoardChangeTx(ctx, a, c)
		if err != nil {
			return err
		}
		if !f.Historical && old.Seq != 0 {
			if err := retireBoardChangeTx(ctx, a, old.Seq, added.Seq); err != nil {
				return err
			}
		}
	}
	return nil
}
