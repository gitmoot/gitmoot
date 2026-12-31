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

type sealedFeed struct {
	ContractVersion string                   `json:"contract_version"`
	ScopeDigest     string                   `json:"scope_digest"`
	OwnerDigest     string                   `json:"owner_digest"`
	RetainUntil     time.Time                `json:"retain_until"`
	Feed            boardreplay.ObserverFeed `json:"feed"`
}

// PublishObserverBatch seals ONE strictly disjoint, nonoverlapping cohort batch
// from active, unpublished frozen measurements owned by principal.
//
// Each attempt may be published into at most one cell of one batch ever:
//   - Expired records are skipped before owner verification.
//   - Unpublished active records are partitioned by the fixed partition key
//     (arm, stratum, activity_band).
//   - Only cells with at least minCohortSize unpublished units are emitted;
//     smaller cells remain unpublished in the pending pool without leaking any
//     counts into the emitted batch.
//   - Every emitted attempt is recorded in the persistent opaque
//     published_attempts ledger so no overlap or multi-feed differencing can
//     occur across arms, epochs, or expiry.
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

	s.mu.Lock()
	defer s.mu.Unlock()

	records, err := s.loadRecordsLocked()
	if err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	ledger, err := s.loadPublishedLedgerLocked()
	if err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	published := make(map[string]bool, len(ledger.Attempts))
	for _, d := range ledger.Attempts {
		published[d] = true
	}

	wantScope := computeScopeDigest(s.project)
	wantOwner := computeOwnerDigest(s.project, principal.Role())

	byCell := map[string][]FrozenRecord{}
	var cellKeys []string
	unpublishedCount := 0
	for _, rec := range records {
		// Skip expired records before checking owner so expired prior-owner
		// records never block a subsequent owner.
		if !now.Before(rec.RetainUntil) {
			continue
		}
		if published[rec.AttemptDigest] {
			continue
		}
		if rec.ScopeDigest != wantScope || rec.OwnerDigest != wantOwner {
			return boardreplay.ObserverFeed{}, db.ErrBoardUnavailable
		}
		unpublishedCount++
		k := boardreplay.PartitionKey(rec.Measurement)
		if _, ok := byCell[k]; !ok {
			cellKeys = append(cellKeys, k)
		}
		byCell[k] = append(byCell[k], rec)
	}
	if unpublishedCount == 0 {
		return boardreplay.ObserverFeed{
			ContractVersion:   boardreplay.ContractVersion,
			MinCohortSize:     minCohortSize,
			Suppressed:        true,
			SuppressionReason: "no_eligible_units",
		}, nil
	}

	sort.Strings(cellKeys)
	var qualifyingDigests []string
	var qualifyingMeasurements []boardreplay.UnitMeasurement
	var minRetainUntil time.Time
	for _, k := range cellKeys {
		cellRecs := byCell[k]
		if len(cellRecs) < minCohortSize {
			continue
		}
		for _, rec := range cellRecs {
			qualifyingDigests = append(qualifyingDigests, rec.AttemptDigest)
			qualifyingMeasurements = append(qualifyingMeasurements, rec.Measurement)
			if minRetainUntil.IsZero() || rec.RetainUntil.Before(minRetainUntil) {
				minRetainUntil = rec.RetainUntil
			}
		}
	}
	if len(qualifyingMeasurements) == 0 {
		return boardreplay.ObserverFeed{
			ContractVersion:   boardreplay.ContractVersion,
			MinCohortSize:     minCohortSize,
			Suppressed:        true,
			SuppressionReason: "small_cohort",
		}, nil
	}

	sort.Strings(qualifyingDigests)
	batchHash := sha256.Sum256([]byte(strings.Join(qualifyingDigests, "\x00")))

	feed := boardreplay.BuildObserverFeed(qualifyingMeasurements, minCohortSize)
	if feed.Suppressed {
		return feed, nil
	}
	feed.BatchID = "batch-" + hex.EncodeToString(batchHash[:6])

	ledger.Attempts = append(ledger.Attempts, qualifyingDigests...)
	sort.Strings(ledger.Attempts)
	ledger.Attempts = slices.Compact(ledger.Attempts)

	if err := s.ensureDirsLocked(); err != nil {
		return boardreplay.ObserverFeed{}, err
	}
	if err := writePrivateJSONAtomic(filepath.Join(s.root, publishedLedgerFile), ledger); err != nil {
		return boardreplay.ObserverFeed{}, err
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
// sealed aggregate ObserverFeed without modifying any state.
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
