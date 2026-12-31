package boardobserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardreplay"
	"github.com/gitmoot/gitmoot/internal/db"
)

type sealedFeed struct {
	ContractVersion string                   `json:"contract_version"`
	ScopeDigest     string                   `json:"scope_digest"`
	OwnerDigest     string                   `json:"owner_digest"`
	RetainUntil     time.Time                `json:"retain_until"`
	Feed            boardreplay.ObserverFeed `json:"feed"`
}

// PublishObserverSnapshot seals and persists a privacy-safe, aggregate-only
// ObserverFeed from the project's non-expired frozen measurements.
//
// Access requires an authenticated, opt-in release owner (BoardPolicy.AllowExport).
// Small cohorts (< minCohortSize) and snapshots that would allow differencing
// against any previously released snapshot are suppressed without recording a
// release or exposing counts.
func (s *FrozenStore) PublishObserverSnapshot(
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

	s.mu.Lock()
	defer s.mu.Unlock()

	records, err := s.loadRecordsLocked()
	if err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	wantScope := computeScopeDigest(s.project)
	wantOwner := computeOwnerDigest(s.project, principal.Role())
	digests := make([]string, 0, len(records))
	measurements := make([]boardreplay.UnitMeasurement, 0, len(records))
	var minRetainUntil time.Time
	for _, rec := range records {
		if rec.ScopeDigest != wantScope || rec.OwnerDigest != wantOwner {
			return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
		}
		if now.Before(rec.RetainUntil) {
			digests = append(digests, rec.RecordDigest)
			measurements = append(measurements, rec.Measurement)
			if minRetainUntil.IsZero() || rec.RetainUntil.Before(minRetainUntil) {
				minRetainUntil = rec.RetainUntil
			}
		}
	}
	sort.Strings(digests)

	ledger, err := s.loadLedgerLocked()
	if err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	allowed, reason := boardreplay.CheckSnapshotDifferencing(digests, ledger.Snapshots, minCohortSize)
	if !allowed {
		return boardreplay.ObserverFeed{
			ContractVersion:   boardreplay.ContractVersion,
			MinCohortSize:     minCohortSize,
			Suppressed:        true,
			SuppressionReason: reason,
		}, nil
	}

	feed := boardreplay.BuildObserverFeed(measurements, minCohortSize)
	if feed.Suppressed {
		return feed, nil
	}

	alreadyRecorded := false
	for _, prior := range ledger.Snapshots {
		if equalStringSlices(prior, digests) {
			alreadyRecorded = true
			break
		}
	}
	if err := s.ensureDirsLocked(); err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	if !alreadyRecorded {
		ledger.Snapshots = append(ledger.Snapshots, digests)
		if err := writePrivateJSONAtomic(filepath.Join(s.root, releasesFileName), ledger); err != nil {
			return boardreplay.ObserverFeed{}, err
		}
	}
	if err := writePrivateJSONAtomic(filepath.Join(s.root, latestFeedFile), sealedFeed{
		ContractVersion: boardreplay.ContractVersion,
		ScopeDigest:     wantScope,
		OwnerDigest:     wantOwner,
		RetainUntil:     minRetainUntil,
		Feed:            feed,
	}); err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	return feed.Clone(), nil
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
// and direct authenticated owner identity, then returns a deep copy of the
// latest sealed aggregate ObserverFeed without modifying any state.
func (o *ReadOnlyObserver) ReadFeed(ctx context.Context, principal db.BoardPrincipal, now time.Time) (boardreplay.ObserverFeed, error) {
	if o == nil || o.auth == nil {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	now = now.UTC()
	if err := o.auth.AuthorizeBoardExport(ctx, principal, o.project, now); err != nil {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	var sealed sealedFeed
	err := readPrivateJSONStrict(filepath.Join(o.root, latestFeedFile), &sealed)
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
	if sealed.ContractVersion != boardreplay.ContractVersion || sealed.Feed.ContractVersion != boardreplay.ContractVersion {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	if sealed.ScopeDigest != computeScopeDigest(o.project) || sealed.OwnerDigest != computeOwnerDigest(o.project, principal.Role()) {
		return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
	}
	if !sealed.RetainUntil.IsZero() && !now.Before(sealed.RetainUntil) {
		return boardreplay.ObserverFeed{
			ContractVersion:   boardreplay.ContractVersion,
			MinCohortSize:     sealed.Feed.MinCohortSize,
			Suppressed:        true,
			SuppressionReason: "no_eligible_units",
		}, nil
	}
	return sealed.Feed.Clone(), nil
}
