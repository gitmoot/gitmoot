package boardobserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardreplay"
	"github.com/gitmoot/gitmoot/internal/db"
)

// PublishObserverBatch seals ONE strictly disjoint, nonoverlapping cohort batch
// from active, unpublished frozen measurements owned by principal.
//
// Each attempt may be published into at most one cell of one batch ever:
//   - Expired records and foreign-owner records are skipped (never published
//     by another owner and never blocking a new owner's batches), while
//     mismatched project scope digests fail closed.
//   - Partitioning and minCohortSize cell selection are performed once by
//     boardreplay.BuildObserverBatch so only cells meeting minCohortSize emit.
//   - Published attempt digests and the sealed feed are written together in ONE
//     atomic observer_state.json rename so a failed write never burns a batch.
//   - Latest-only retention: observer_state.json retains only the latest sealed
//     batch. Observers must collect each published batch via ReadFeed before
//     the next PublishObserverBatch overwrites it, because previously published
//     attempts cannot be republished.
func (s *FrozenStore) PublishObserverBatch(
	ctx context.Context,
	auth ExportAuthorizer,
	principal db.BoardPrincipal,
	minCohortSize int,
	now time.Time,
) (boardreplay.ObserverFeed, error) {
	if auth == nil {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	now = now.UTC()
	if err := auth.AuthorizeBoardExport(ctx, principal, s.project, now); err != nil {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	if minCohortSize < boardreplay.DefaultMinCohortSize {
		minCohortSize = boardreplay.DefaultMinCohortSize
	}

	unlock, err := s.lockScope(ctx)
	if err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	defer unlock()

	records, err := s.loadRecordsLocked()
	if err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	state, err := s.loadObserverStateLocked()
	if err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	published := make(map[string]bool, len(state.PublishedAttempts))
	for _, d := range state.PublishedAttempts {
		published[d] = true
	}

	wantScope := computeScopeDigest(s.project)
	wantOwner := computeOwnerDigest(s.project, principal.Role())

	var pendingRecords []FrozenRecord
	var pendingMeasurements []boardreplay.UnitMeasurement
	for _, rec := range records {
		if !now.Before(rec.RetainUntil) {
			continue
		}
		if published[rec.AttemptDigest] {
			continue
		}
		if rec.ScopeDigest != wantScope {
			return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
		}
		if rec.OwnerDigest != wantOwner {
			continue
		}
		pendingRecords = append(pendingRecords, rec)
		pendingMeasurements = append(pendingMeasurements, rec.Measurement)
	}

	batch := boardreplay.BuildObserverBatch(pendingMeasurements, minCohortSize)
	if batch.Feed.Suppressed || len(batch.PublishedIndices) == 0 {
		return batch.Feed, nil
	}

	qualifyingDigests := make([]string, 0, len(batch.PublishedIndices))
	var minRetainUntil time.Time
	for _, idx := range batch.PublishedIndices {
		rec := pendingRecords[idx]
		qualifyingDigests = append(qualifyingDigests, rec.AttemptDigest)
		if minRetainUntil.IsZero() || rec.RetainUntil.Before(minRetainUntil) {
			minRetainUntil = rec.RetainUntil
		}
	}
	sort.Strings(qualifyingDigests)
	batchHash := sha256.Sum256([]byte(strings.Join(qualifyingDigests, "\x00")))

	feed := batch.Feed
	feed.BatchID = "batch-" + hex.EncodeToString(batchHash[:6])

	state.PublishedAttempts = append(state.PublishedAttempts, qualifyingDigests...)
	sort.Strings(state.PublishedAttempts)
	state.PublishedAttempts = slices.Compact(state.PublishedAttempts)
	state.LatestFeed = &sealedFeed{
		ContractVersion: boardreplay.ContractVersion,
		ScopeDigest:     wantScope,
		OwnerDigest:     wantOwner,
		RetainUntil:     minRetainUntil,
		Feed:            feed,
	}

	if err := s.ensureDirsLocked(); err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	if err := writePrivateJSONAtomic(filepath.Join(s.root, observerStateFile), state); err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	return feed, nil
}

// ReadOnlyObserver exposes ONLY read-only, scoped, aggregate observer access.
// By construction it has no write, purge, training, routing, wake, or inference
// methods and writes zero bytes to disk or SQLite.
type ReadOnlyObserver struct {
	root    string
	project string
	auth    ExportAuthorizer
}

// NewReadOnlyObserver binds a strictly read-only observer consumer to a
// project-scoped frozen store and live export authorizer.
func NewReadOnlyObserver(store *FrozenStore, auth ExportAuthorizer) (*ReadOnlyObserver, error) {
	if store == nil || auth == nil {
		return nil, db.ErrBoardUnavailable
	}
	return &ReadOnlyObserver{
		root:    store.root,
		project: store.project,
		auth:    auth,
	}, nil
}

// ReadFeed re-authorizes the caller on every read via BoardPolicy.AllowExport
// and direct authenticated owner identity, then decodes and returns the latest
// sealed aggregate ObserverFeed without modifying any state. Only the latest
// published batch is retained; observers must read each batch before the next
// PublishObserverBatch replaces it.
func (o *ReadOnlyObserver) ReadFeed(ctx context.Context, principal db.BoardPrincipal, now time.Time) (boardreplay.ObserverFeed, error) {
	if o == nil || o.auth == nil {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	now = now.UTC()
	if err := o.auth.AuthorizeBoardExport(ctx, principal, o.project, now); err != nil {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	var state observerState
	err := readPrivateJSONStrict(filepath.Join(o.root, observerStateFile), &state)
	if errors.Is(err, os.ErrNotExist) {
		return boardreplay.ObserverFeed{
			ContractVersion:   boardreplay.ContractVersion,
			MinCohortSize:     boardreplay.DefaultMinCohortSize,
			Suppressed:        true,
			SuppressionReason: "no_eligible_units",
		}, nil
	}
	if err != nil {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	if state.ContractVersion != boardreplay.ContractVersion {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	if state.LatestFeed == nil {
		return boardreplay.ObserverFeed{
			ContractVersion:   boardreplay.ContractVersion,
			MinCohortSize:     boardreplay.DefaultMinCohortSize,
			Suppressed:        true,
			SuppressionReason: "no_eligible_units",
		}, nil
	}
	sealed := state.LatestFeed
	if sealed.ContractVersion != boardreplay.ContractVersion || sealed.Feed.ContractVersion != boardreplay.ContractVersion {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	if sealed.ScopeDigest != computeScopeDigest(o.project) || sealed.OwnerDigest != computeOwnerDigest(o.project, principal.Role()) {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	if sealed.RetainUntil.IsZero() {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	if !now.Before(sealed.RetainUntil) {
		return boardreplay.ObserverFeed{
			ContractVersion:   boardreplay.ContractVersion,
			MinCohortSize:     sealed.Feed.MinCohortSize,
			Suppressed:        true,
			SuppressionReason: "no_eligible_units",
		}, nil
	}
	return sealed.Feed, nil
}
