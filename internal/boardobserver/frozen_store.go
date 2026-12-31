// Package boardobserver implements offline close-time frozen sanitized
// measurement storage (#3476) and a strictly read-only, scoped, aggregate-only
// observer export boundary (#3472).
//
// Frozen records live outside SQLite so raw release-board metadata keeps its
// strict 30-day retention and expiry without ever being extended. Records store
// zero raw event IDs, zero role identifiers, zero raw project or attempt IDs,
// and zero message bodies, prompts, credentials, or review content.
//
// The observer consumer interface is read-only and performs no writes, no
// routing, no wakes, no training/labeling, and no additional inference.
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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardreplay"
	"github.com/gitmoot/gitmoot/internal/db"
)

const (
	// MaxAnalysisRetention bounds how long a frozen sanitized measurement record
	// may be retained for cohort analysis before through-analysis purge.
	MaxAnalysisRetention = 365 * 24 * time.Hour

	unitsSubdir      = "units"
	releasesFileName = "releases.json"
	latestFeedFile   = "latest_feed.json"
)

// ExportAuthorizer verifies direct authenticated owner export opt-in against
// live board policy (satisfied by *db.Store).
type ExportAuthorizer interface {
	AuthorizeBoardExport(ctx context.Context, p db.BoardPrincipal, project string, now time.Time) error
}

// FrozenRecord is one restricted, sanitized close-time measurement record
// stored independently of raw board metadata (#3476). It binds opaque scope
// and owner digests (zero raw event IDs, zero role identifiers, and zero raw
// project or attempt names).
type FrozenRecord struct {
	ContractVersion string                      `json:"contract_version"`
	ScopeDigest     string                      `json:"scope_digest"`
	OwnerDigest     string                      `json:"owner_digest"`
	RecordDigest    string                      `json:"record_digest"`
	FrozenDate      string                      `json:"frozen_date"`
	RetainUntil     time.Time                   `json:"retain_until"`
	Measurement     boardreplay.UnitMeasurement `json:"measurement"`
}

// FrozenReceipt acknowledges one frozen sanitized record without exposing raw
// identifiers.
type FrozenReceipt struct {
	RecordDigest string    `json:"record_digest"`
	RetainUntil  time.Time `json:"retain_until"`
}

// PurgeResult summarizes what an explicit purge removed from frozen storage.
type PurgeResult struct {
	UnitsRemoved    int  `json:"units_removed"`
	ReleasesCleared bool `json:"releases_cleared"`
	FeedCleared     bool `json:"feed_cleared"`
}

type releaseLedger struct {
	ContractVersion string     `json:"contract_version"`
	Snapshots       [][]string `json:"snapshots"`
}

// FrozenStore manages offline, project-scoped, close-time frozen measurements
// and sealed aggregate snapshots on local disk (0700 dirs, 0600 files).
type FrozenStore struct {
	mu      sync.Mutex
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

// FreezeClosedUnit replays one closed unit's sanctioned metadata via
// boardreplay.Replay before raw board expiry and persists ONLY the sanitized
// measurement, denominators, missingness, and coverage. Raw retention in SQLite
// is never extended.
//
// Requires an authenticated, opt-in release owner (BoardPolicy.AllowExport).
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
	if err := auth.AuthorizeBoardExport(ctx, principal, s.project, now); err != nil {
		return FrozenReceipt{}, db.ErrBoardUnavailable
	}
	unitProject, err := normalizeCanonicalProject(unit.Project)
	if err != nil || unitProject != s.project {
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
	digest := computeFrozenDigest(s.project, unit.Attempt, m.LatestEpoch)
	m.UnitKey = "f-" + digest[:12]

	rec := FrozenRecord{
		ContractVersion: boardreplay.ContractVersion,
		ScopeDigest:     computeScopeDigest(s.project),
		OwnerDigest:     computeOwnerDigest(s.project, principal.Role()),
		RecordDigest:    digest,
		FrozenDate:      now.Format("2006-01-02"),
		RetainUntil:     retainUntil,
		Measurement:     m,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureDirsLocked(); err != nil {
		return FrozenReceipt{}, err
	}
	unitPath := filepath.Join(s.root, unitsSubdir, digest+".json")
	if err := writePrivateJSONAtomic(unitPath, rec); err != nil {
		return FrozenReceipt{}, err
	}
	return FrozenReceipt{
		RecordDigest: digest,
		RetainUntil:  retainUntil,
	}, nil
}

// PurgeExpired removes any frozen measurement whose analysis retention deadline
// has passed (now >= RetainUntil). If any record is purged, the cached latest
// observer feed is cleared so expired units are never served stale.
func (s *FrozenStore) PurgeExpired(now time.Time) (int, error) {
	now = now.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()

	records, err := s.loadRecordsLocked()
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, rec := range records {
		if !now.Before(rec.RetainUntil) {
			path := filepath.Join(s.root, unitsSubdir, rec.RecordDigest+".json")
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return removed, err
			}
			removed++
		}
	}
	if removed > 0 {
		_ = os.Remove(filepath.Join(s.root, latestFeedFile))
	}
	return removed, nil
}

// PurgeAnalysis removes all restricted frozen unit records, release ledgers,
// and cached observer feeds for this project once analysis finishes (#3476).
func (s *FrozenStore) PurgeAnalysis() (PurgeResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var res PurgeResult
	entries, err := os.ReadDir(filepath.Join(s.root, unitsSubdir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if err := os.Remove(filepath.Join(s.root, unitsSubdir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
		res.UnitsRemoved++
	}
	if err := os.Remove(filepath.Join(s.root, releasesFileName)); err == nil {
		res.ReleasesCleared = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	if err := os.Remove(filepath.Join(s.root, latestFeedFile)); err == nil {
		res.FeedCleared = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	return res, nil
}

// ActiveRecordCount returns the number of non-expired frozen records currently
// stored (for test/audit inspection; never exposed to unapproved observers).
func (s *FrozenStore) ActiveRecordCount(now time.Time) (int, error) {
	now = now.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	records, err := s.loadRecordsLocked()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, rec := range records {
		if now.Before(rec.RetainUntil) {
			n++
		}
	}
	return n, nil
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

func (s *FrozenStore) loadRecordsLocked() ([]FrozenRecord, error) {
	unitDir := filepath.Join(s.root, unitsSubdir)
	entries, err := os.ReadDir(unitDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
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
		if rec.ContractVersion != boardreplay.ContractVersion || rec.RecordDigest == "" || rec.ScopeDigest == "" || rec.OwnerDigest == "" {
			return nil, errors.New("invalid frozen measurement record")
		}
		records = append(records, rec)
	}
	return records, nil
}

func (s *FrozenStore) loadLedgerLocked() (releaseLedger, error) {
	path := filepath.Join(s.root, releasesFileName)
	var ledger releaseLedger
	err := readPrivateJSONStrict(path, &ledger)
	if errors.Is(err, os.ErrNotExist) {
		return releaseLedger{ContractVersion: boardreplay.ContractVersion}, nil
	}
	if err != nil {
		return releaseLedger{}, err
	}
	if ledger.ContractVersion != boardreplay.ContractVersion {
		return releaseLedger{}, errors.New("unsupported observer release ledger version")
	}
	return ledger, nil
}

func computeScopeDigest(project string) string {
	h := sha256.Sum256([]byte("scope\x00" + project))
	return hex.EncodeToString(h[:])
}

func computeOwnerDigest(project, ownerRole string) string {
	h := sha256.Sum256([]byte("owner\x00" + project + "\x00" + strings.ToLower(strings.TrimSpace(ownerRole))))
	return hex.EncodeToString(h[:])
}

func computeFrozenDigest(project, attempt string, latestEpoch int) string {
	h := sha256.Sum256([]byte(project + "\x00" + strings.TrimSpace(attempt) + "\x00" + strconv.Itoa(latestEpoch)))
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

func writePrivateJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func equalStringSlices(a, b []string) bool {
	return slices.Equal(a, b)
}
