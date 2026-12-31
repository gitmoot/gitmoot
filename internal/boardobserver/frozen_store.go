// Package boardobserver implements offline close-time frozen sanitized
// measurement storage (#3476) and a strictly read-only, scoped, minimal
// aggregate-only observer export boundary (#3472).
//
// Design guarantees:
//   - Frozen records live outside SQLite so raw release-board metadata keeps
//     its strict 30-day retention and expiry without ever being extended.
//   - Each release attempt is frozen at most once (cross-instance/cross-process
//     locked, exclusive atomic link keyed by opaque attempt digest, tied to a
//     closed board and its authenticated owner) with zero raw event IDs, zero
//     role identifiers, zero raw project or attempt names, and zero message
//     bodies, prompts, credentials, or reviews on disk.
//   - Observer exports publish strictly disjoint, nonoverlapping batches over
//     one fixed cohort partition (arm, stratum, activity_band): published
//     attempt digests and the sealed batch are written together in one atomic
//     state file so a failed write never burns a batch and every attempt is
//     emitted in at most one batch ever.
//   - Purges honor live BoardPolicy.Preserve holds (failing closed on
//     unreadable policy), and PurgeExpired clears the sealed feed only once
//     the feed's own RetainUntil deadline has elapsed.
//   - The ReadOnlyObserver consumer has zero write, purge, routing, wake,
//     training, labeling, or inference paths.
package boardobserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardreplay"
	"github.com/gitmoot/gitmoot/internal/db"
)

const (
	// MaxAnalysisRetention bounds how long a frozen sanitized measurement record
	// may be retained for cohort analysis before through-analysis purge.
	MaxAnalysisRetention = 365 * 24 * time.Hour

	unitsSubdir       = "units"
	observerStateFile = "observer_state.json"
	scopeLockFile     = ".lock"
)

// ExportAuthorizer verifies direct authenticated owner export opt-in and
// closed-board freeze authority against live board policy (satisfied by *db.Store).
type ExportAuthorizer interface {
	AuthorizeBoardExport(ctx context.Context, p db.BoardPrincipal, project string, now time.Time) error
	AuthorizeBoardFreeze(ctx context.Context, p db.BoardPrincipal, ref db.BoardRef, now time.Time) (string, error)
}

// HoldResolver reads active preservation holds for a project from live policy
// (satisfied by *db.Store). Unreadable or unconfigured policies return an error
// so purges fail closed and erase nothing.
type HoldResolver interface {
	BoardPreservedAttempts(ctx context.Context, project string) ([]string, error)
}

// FrozenRecord is one restricted, immutable close-time measurement record
// stored independently of raw board metadata (#3476). It is keyed strictly by
// AttemptDigest (one record per release attempt regardless of epoch replacements)
// and binds opaque scope and owner digests with zero raw IDs on disk.
type FrozenRecord struct {
	ContractVersion string                      `json:"contract_version"`
	ScopeDigest     string                      `json:"scope_digest"`
	OwnerDigest     string                      `json:"owner_digest"`
	AttemptDigest   string                      `json:"attempt_digest"`
	ContentDigest   string                      `json:"content_digest"`
	FrozenDate      string                      `json:"frozen_date"`
	RetainUntil     time.Time                   `json:"retain_until"`
	Measurement     boardreplay.UnitMeasurement `json:"measurement"`
}

// FrozenReceipt acknowledges one frozen sanitized record without exposing raw
// identifiers.
type FrozenReceipt struct {
	AttemptDigest string    `json:"attempt_digest"`
	ContentDigest string    `json:"content_digest"`
	RetainUntil   time.Time `json:"retain_until"`
}

// PurgeResult summarizes what an explicit purge removed or preserved.
type PurgeResult struct {
	UnitsRemoved     int  `json:"units_removed"`
	SkippedPreserved int  `json:"skipped_preserved"`
	FeedCleared      bool `json:"feed_cleared"`
}

type sealedFeed struct {
	ContractVersion string                   `json:"contract_version"`
	ScopeDigest     string                   `json:"scope_digest"`
	OwnerDigest     string                   `json:"owner_digest"`
	RetainUntil     time.Time                `json:"retain_until"`
	Feed            boardreplay.ObserverFeed `json:"feed"`
}

// observerState stores the opaque published-attempt digest ledger and the
// latest sealed feed in ONE atomic file so a failed publish write can never
// mark attempts published without publishing their feed.
type observerState struct {
	ContractVersion   string      `json:"contract_version"`
	PublishedAttempts []string    `json:"published_attempts,omitempty"`
	LatestFeed        *sealedFeed `json:"latest_feed,omitempty"`
}

// FrozenStore manages offline, project-scoped, immutable close-time frozen
// measurements and disjoint sealed observer batches on local disk (0700/0600).
// All mutations serialize across instances and processes via a scope flock.
type FrozenStore struct {
	root    string
	project string
}

// OpenFrozenStore opens or prepares a project-scoped offline frozen measurement
// store under dir. Project must be canonical owner/repo; raw project names are
// hashed for directory scoping and never written inside frozen records.
func OpenFrozenStore(dir, project string) (*FrozenStore, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("frozen store directory is required")
	}
	normProject, err := normalizeCanonicalProject(project)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(normProject))
	scopeRoot := filepath.Join(dir, hex.EncodeToString(sum[:8]))
	return &FrozenStore{
		root:    scopeRoot,
		project: normProject,
	}, nil
}

// ScopeRoot returns the project-scoped directory holding frozen artifacts.
func (s *FrozenStore) ScopeRoot() string { return s.root }

// FreezeClosedUnit verifies that the release attempt's board is closed and
// owned by principal under an active AllowExport policy, replays its sanctioned
// metadata via boardreplay.Replay, and atomically writes an immutable sanitized
// record keyed strictly by (project, attempt).
//
// Write-once semantics hold across concurrent instances and processes:
//   - Re-freezing the exact same content and RetainUntil is idempotent.
//   - Re-freezing an existing attempt with changed measurements, epoch, or
//     RetainUntil fails with db.ErrBoardConflict.
//   - Re-freezing an attempt owned by a different owner fails with
//     db.ErrBoardUnavailable.
//   - Re-freezing an attempt already published in a prior batch fails with
//     db.ErrBoardConflict.
func (s *FrozenStore) FreezeClosedUnit(
	ctx context.Context,
	auth ExportAuthorizer,
	principal db.BoardPrincipal,
	unit boardreplay.UnitInput,
	window boardreplay.TimeWindow,
	classificationSource string,
	retainUntil time.Time,
	now time.Time,
) (FrozenReceipt, error) {
	if auth == nil {
		return FrozenReceipt{}, db.ErrBoardUnavailable
	}
	now = now.UTC()
	unitProject, err := normalizeCanonicalProject(unit.Project)
	if err != nil || unitProject != s.project {
		return FrozenReceipt{}, db.ErrBoardUnavailable
	}
	freezeOwner, err := auth.AuthorizeBoardFreeze(ctx, principal, db.BoardRef{
		Project: s.project,
		Attempt: unit.Attempt,
	}, now)
	if err != nil {
		return FrozenReceipt{}, db.ErrBoardUnavailable
	}
	if strings.ToLower(strings.TrimSpace(unit.Owner)) != freezeOwner {
		return FrozenReceipt{}, db.ErrBoardUnavailable
	}
	if unit.MetadataExpired {
		return FrozenReceipt{}, fmt.Errorf("%w: cannot freeze from already-expired metadata", db.ErrBoardInvalid)
	}
	if unit.Exclusion != nil {
		return FrozenReceipt{}, fmt.Errorf("%w: excluded units are not frozen as outcome measurements", db.ErrBoardInvalid)
	}
	retainUntil = retainUntil.UTC()
	if !retainUntil.After(now) || retainUntil.After(now.Add(MaxAnalysisRetention)) {
		return FrozenReceipt{}, fmt.Errorf("%w: retain_until must be in the future and within %s", db.ErrBoardInvalid, MaxAnalysisRetention)
	}

	report, err := boardreplay.Replay(boardreplay.Dataset{
		ContractVersion:      boardreplay.ContractVersion,
		ClassificationSource: classificationSource,
		ObservationWindow:    window,
		Units:                []boardreplay.UnitInput{unit},
	})
	if err != nil {
		return FrozenReceipt{}, fmt.Errorf("%w: %v", db.ErrBoardInvalid, err)
	}
	if len(report.UnitMeasurements) != 1 {
		return FrozenReceipt{}, fmt.Errorf("%w: expected 1 sanitized unit measurement, got %d", db.ErrBoardInvalid, len(report.UnitMeasurements))
	}
	m := report.UnitMeasurements[0]
	attemptDigest := computeAttemptDigest(s.project, unit.Attempt)
	m.UnitKey = "f-" + attemptDigest[:12]

	contentBytes, err := json.Marshal(m)
	if err != nil {
		return FrozenReceipt{}, err
	}
	contentSum := sha256.Sum256(contentBytes)
	contentDigest := hex.EncodeToString(contentSum[:])

	wantScope := computeScopeDigest(s.project)
	wantOwner := computeOwnerDigest(s.project, freezeOwner)

	unlock, err := s.lockScope(ctx)
	if err != nil {
		return FrozenReceipt{}, err
	}
	defer unlock()

	unitPath := filepath.Join(s.root, unitsSubdir, attemptDigest+".json")
	if receipt, found, err := checkExistingFrozenRecord(unitPath, wantScope, wantOwner, attemptDigest, contentDigest, retainUntil); err != nil {
		return FrozenReceipt{}, err
	} else if found {
		return receipt, nil
	}

	// Refuse re-freezing an attempt that was already published in a prior batch
	// (even if its restricted payload was later cleared by PurgeAnalysis).
	state, err := s.loadObserverStateLocked()
	if err != nil {
		return FrozenReceipt{}, err
	}
	if slices.Contains(state.PublishedAttempts, attemptDigest) {
		return FrozenReceipt{}, fmt.Errorf("%w: attempt was already published in a prior batch", db.ErrBoardConflict)
	}

	rec := FrozenRecord{
		ContractVersion: boardreplay.ContractVersion,
		ScopeDigest:     wantScope,
		OwnerDigest:     wantOwner,
		AttemptDigest:   attemptDigest,
		ContentDigest:   contentDigest,
		FrozenDate:      now.Format("2006-01-02"),
		RetainUntil:     retainUntil,
		Measurement:     m,
	}
	if err := s.ensureDirsLocked(); err != nil {
		return FrozenReceipt{}, err
	}
	if err := writePrivateJSONAtomic(unitPath, rec); err != nil {
		return FrozenReceipt{}, err
	}
	return FrozenReceipt{
		AttemptDigest: attemptDigest,
		ContentDigest: contentDigest,
		RetainUntil:   retainUntil,
	}, nil
}

func checkExistingFrozenRecord(unitPath, wantScope, wantOwner, attemptDigest, contentDigest string, retainUntil time.Time) (FrozenReceipt, bool, error) {
	var existing FrozenRecord
	err := readPrivateJSONStrict(unitPath, &existing)
	if errors.Is(err, os.ErrNotExist) {
		return FrozenReceipt{}, false, nil
	}
	if err != nil {
		return FrozenReceipt{}, false, err
	}
	if existing.ScopeDigest != wantScope || existing.OwnerDigest != wantOwner {
		return FrozenReceipt{}, false, db.ErrBoardUnavailable
	}
	if existing.ContentDigest == contentDigest && existing.RetainUntil.Equal(retainUntil) {
		return FrozenReceipt{
			AttemptDigest: attemptDigest,
			ContentDigest: contentDigest,
			RetainUntil:   existing.RetainUntil,
		}, true, nil
	}
	return FrozenReceipt{}, false, fmt.Errorf("%w: frozen unit already exists and is immutable", db.ErrBoardConflict)
}

// PurgeExpired removes frozen measurements whose analysis retention deadline
// has passed (now >= RetainUntil), honoring live BoardPolicy.Preserve holds.
// Fails closed without deleting anything when policy holds cannot be read.
// The latest sealed feed is cleared ONLY when its own RetainUntil deadline has
// elapsed, never when an unrelated unit expires.
func (s *FrozenStore) PurgeExpired(ctx context.Context, holds HoldResolver, now time.Time) (PurgeResult, error) {
	if holds == nil {
		return PurgeResult{}, db.ErrBoardUnavailable
	}
	if _, err := os.Stat(s.root); errors.Is(err, os.ErrNotExist) {
		if _, err := s.resolveHeldDigests(ctx, holds); err != nil {
			return PurgeResult{}, err
		}
		return PurgeResult{}, nil
	}
	now = now.UTC()

	unlock, err := s.lockScope(ctx)
	if err != nil {
		return PurgeResult{}, err
	}
	defer unlock()

	heldDigests, err := s.resolveHeldDigests(ctx, holds)
	if err != nil {
		return PurgeResult{}, err
	}

	records, err := s.loadRecordsLocked()
	if err != nil {
		return PurgeResult{}, err
	}
	var res PurgeResult
	for _, rec := range records {
		if now.Before(rec.RetainUntil) {
			continue
		}
		if heldDigests[rec.AttemptDigest] {
			res.SkippedPreserved++
			continue
		}
		path := filepath.Join(s.root, unitsSubdir, rec.AttemptDigest+".json")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
		res.UnitsRemoved++
	}

	state, err := s.loadObserverStateLocked()
	if err != nil {
		return res, err
	}
	if state.LatestFeed != nil && (state.LatestFeed.RetainUntil.IsZero() || !now.Before(state.LatestFeed.RetainUntil)) {
		state.LatestFeed = nil
		if err := writePrivateJSONAtomic(filepath.Join(s.root, observerStateFile), state); err != nil {
			return res, err
		}
		res.FeedCleared = true
	}
	return res, nil
}

// PurgeAnalysis removes restricted frozen unit records and clears the latest
// sealed feed once analysis finishes (#3476), honoring live BoardPolicy.Preserve
// holds. The opaque published_attempts digest ledger (zero raw IDs, zero
// measurements) is preserved in observer_state.json so previously published
// attempts can never be re-frozen and re-published in an overlapping batch.
func (s *FrozenStore) PurgeAnalysis(ctx context.Context, holds HoldResolver) (PurgeResult, error) {
	if holds == nil {
		return PurgeResult{}, db.ErrBoardUnavailable
	}
	if _, err := os.Stat(s.root); errors.Is(err, os.ErrNotExist) {
		if _, err := s.resolveHeldDigests(ctx, holds); err != nil {
			return PurgeResult{}, err
		}
		return PurgeResult{}, nil
	}

	unlock, err := s.lockScope(ctx)
	if err != nil {
		return PurgeResult{}, err
	}
	defer unlock()

	heldDigests, err := s.resolveHeldDigests(ctx, holds)
	if err != nil {
		return PurgeResult{}, err
	}

	records, err := s.loadRecordsLocked()
	if err != nil {
		return PurgeResult{}, err
	}
	var res PurgeResult
	for _, rec := range records {
		if heldDigests[rec.AttemptDigest] {
			res.SkippedPreserved++
			continue
		}
		path := filepath.Join(s.root, unitsSubdir, rec.AttemptDigest+".json")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
		res.UnitsRemoved++
	}

	state, err := s.loadObserverStateLocked()
	if err != nil {
		return res, err
	}
	if state.LatestFeed != nil {
		state.LatestFeed = nil
		if err := writePrivateJSONAtomic(filepath.Join(s.root, observerStateFile), state); err != nil {
			return res, err
		}
		res.FeedCleared = true
	}
	return res, nil
}

func (s *FrozenStore) resolveHeldDigests(ctx context.Context, holds HoldResolver) (map[string]bool, error) {
	attempts, err := holds.BoardPreservedAttempts(ctx, s.project)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(attempts))
	for _, att := range attempts {
		out[computeAttemptDigest(s.project, att)] = true
	}
	return out, nil
}

func (s *FrozenStore) ensureDirsLocked() error {
	for _, d := range []string{s.root, filepath.Join(s.root, unitsSubdir)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// lockScope acquires an exclusive advisory flock on the project scope directory
// while honoring ctx cancellation so concurrent FrozenStore instances and
// separate processes serialize freeze, publish, and purge operations cleanly.
func (s *FrozenStore) lockScope(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(s.root, 0o700); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(s.root, scopeLockFile)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open observer scope lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			timer := time.NewTimer(5 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				_ = f.Close()
				return nil, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		_ = f.Close()
		return nil, fmt.Errorf("lock observer scope: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func cleanupStaleTempFilesLocked(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), ".tmp-") {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func isCanonicalUnitFilename(name string) bool {
	if len(name) != 64+len(".json") || !strings.HasSuffix(name, ".json") {
		return false
	}
	for i := range 64 {
		c := name[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (s *FrozenStore) loadRecordsLocked() ([]FrozenRecord, error) {
	if err := cleanupStaleTempFilesLocked(s.root); err != nil {
		return nil, err
	}
	unitDir := filepath.Join(s.root, unitsSubdir)
	if err := cleanupStaleTempFilesLocked(unitDir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(unitDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && isCanonicalUnitFilename(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	records := make([]FrozenRecord, 0, len(names))
	for _, name := range names {
		var rec FrozenRecord
		if err := readPrivateJSONStrict(filepath.Join(unitDir, name), &rec); err != nil {
			return nil, err
		}
		if rec.ContractVersion != boardreplay.ContractVersion || rec.AttemptDigest == "" ||
			rec.ContentDigest == "" || rec.ScopeDigest == "" || rec.OwnerDigest == "" ||
			rec.AttemptDigest+".json" != name {
			return nil, errors.New("invalid frozen measurement record")
		}
		records = append(records, rec)
	}
	return records, nil
}

func (s *FrozenStore) loadObserverStateLocked() (observerState, error) {
	path := filepath.Join(s.root, observerStateFile)
	var state observerState
	err := readPrivateJSONStrict(path, &state)
	if errors.Is(err, os.ErrNotExist) {
		return observerState{ContractVersion: boardreplay.ContractVersion}, nil
	}
	if err != nil {
		return observerState{}, err
	}
	if state.ContractVersion != boardreplay.ContractVersion {
		return observerState{}, errors.New("unsupported observer state version")
	}
	return state, nil
}

func computeScopeDigest(project string) string {
	h := sha256.Sum256([]byte("scope\x00" + project))
	return hex.EncodeToString(h[:])
}

func computeOwnerDigest(project, ownerRole string) string {
	h := sha256.Sum256([]byte("owner\x00" + project + "\x00" + strings.ToLower(strings.TrimSpace(ownerRole))))
	return hex.EncodeToString(h[:])
}

func computeAttemptDigest(project, attempt string) string {
	h := sha256.Sum256([]byte("attempt\x00" + project + "\x00" + strings.TrimSpace(attempt)))
	return hex.EncodeToString(h[:])
}

func normalizeCanonicalProject(project string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(project))
	parts := strings.Split(p, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(p, " \t\r\n") {
		return "", fmt.Errorf("%w: invalid canonical project", db.ErrBoardInvalid)
	}
	return p, nil
}

func readPrivateJSONStrict(path string, dst any) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 {
		return db.ErrBoardUnavailable
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("trailing data after JSON object")
	}
	return nil
}

func writePrivateTempJSON(dir string, v any) (string, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".tmp-*.partial")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return tmpName, nil
}

func writePrivateJSONAtomic(path string, v any) error {
	tmpName, err := writePrivateTempJSON(filepath.Dir(path), v)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
