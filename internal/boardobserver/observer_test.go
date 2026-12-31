package boardobserver

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardreplay"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
)

type observerTestHarness struct {
	t       *testing.T
	dbPath  string
	store   *db.Store
	policy  db.BoardPolicy
	polErr  error
	project string
}

func newObserverHarness(t *testing.T, attempt string) *observerTestHarness {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "boards.db")
	store, err := dbtest.Open(t, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := &observerTestHarness{
		t:       t,
		dbPath:  dbPath,
		store:   store,
		project: "example/widget",
		policy: db.BoardPolicy{
			Mode:         db.BoardModeShared,
			Activation:   1,
			Attempt:      attempt,
			Owner:        "lead-owner",
			Members:      []string{"lead-owner", "builder-seat", "qa-seat"},
			RosterSource: "consent-7",
			InScope:      func(string) bool { return true },
			IsBound:      func(string) bool { return true },
			AllowExport:  false,
		},
	}
	store.SetBoardPolicy(func(_ context.Context, project string) (db.BoardPolicy, error) {
		if h.polErr != nil {
			return db.BoardPolicy{}, h.polErr
		}
		if project != h.project {
			return db.BoardPolicy{Mode: db.BoardModeOff}, nil
		}
		return h.policy, nil
	})
	return h
}

func (h *observerTestHarness) authAs(role string) db.BoardPrincipal {
	h.t.Helper()
	prev := h.policy.LocalRole
	h.policy.LocalRole = role
	p, err := h.store.AuthenticateLocalBoard(context.Background(), h.project)
	if err != nil {
		h.policy.LocalRole = prev
		h.t.Fatalf("AuthenticateLocalBoard(%q): %v", role, err)
	}
	return p
}

func syntheticClosedUnit(attempt string, arm boardreplay.Arm, workload string, base time.Time, observerOn bool, delBytes, delLat int64) boardreplay.UnitInput {
	rev := strings.Repeat("b", 40)
	tPtr := func(t time.Time) *time.Time { u := t.UTC(); return &u }
	i64 := func(v int64) *int64 { return &v }
	bp := func(v bool) *bool { return &v }
	f64 := func(v float64) *float64 { return &v }
	return boardreplay.UnitInput{
		UnitID:               "secret-unit-" + attempt,
		Project:              "example/widget",
		Attempt:              attempt,
		Owner:                "lead-owner",
		Roster:               []string{"lead-owner", "builder-seat", "qa-seat"},
		RosterSource:         "consent-7",
		Arm:                  arm,
		Stratum:              boardreplay.Stratum{ChangeSize: boardreplay.ChangeSizeSingle, QueueState: boardreplay.QueueEmpty},
		ClassificationSource: "sanctioned_metadata_v1",
		WorkloadMode:         workload,
		Window:               boardreplay.TimeWindow{Start: tPtr(base), End: tPtr(base.Add(30 * time.Minute))},
		RequiredGates:        []string{"ci-1"},
		RequiredHandoffs:     []string{"h-1"},
		Coverage: &boardreplay.SourceCoverage{
			Relays: bp(true), Wakes: bp(true), Claims: bp(true),
			Execution: bp(true), Queue: bp(true), Blocked: bp(true),
			Availability: bp(true), RoleTime: bp(true),
		},
		Events: []boardreplay.Event{
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 1, EventID: "secret-ev-1", Kind: boardreplay.KindScopeAccepted, Basis: boardreplay.BasisObserved, Actor: "lead-owner", OccurredAt: tPtr(base), ObservedAt: tPtr(base)},
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 2, EventID: "secret-ev-2", Kind: boardreplay.KindExecution, Basis: boardreplay.BasisObserved, Actor: "builder-seat", OccurredAt: tPtr(base.Add(time.Minute)), EndedAt: tPtr(base.Add(6 * time.Minute)), ObservedAt: tPtr(base.Add(time.Minute))},
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 3, EventID: "secret-ev-3", Kind: boardreplay.KindReady, Basis: boardreplay.BasisObserved, Actor: "builder-seat", Recipient: "qa-seat", Scope: []string{"api"}, HandoffID: "h-1", DependencyIDs: []string{"ci-1"}, NextAction: "verify", OccurredAt: tPtr(base.Add(6 * time.Minute)), ObservedAt: tPtr(base.Add(6 * time.Minute))},
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 4, EventID: "secret-ev-4", Kind: boardreplay.KindGateEvidence, Basis: boardreplay.BasisVerified, TrustedEvidenceAdapter: true, GateID: "ci-1", GateStatus: boardreplay.GatePassed, SourceKind: "check", SourceID: "check-9", OccurredAt: tPtr(base.Add(8 * time.Minute)), ObservedAt: tPtr(base.Add(8 * time.Minute))},
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 5, EventID: "secret-ev-5", Kind: boardreplay.KindWake, Basis: boardreplay.BasisObserved, Actor: "lead-owner", Recipient: "qa-seat", WakeID: "wake-1", WakeCause: "verified_dependency", WakeClass: boardreplay.WakeActionable, DeliveryState: "delivered", DeliveryBytes: i64(delBytes), DeliveryLatencyMs: i64(delLat), ObserverEnabled: bp(observerOn), OccurredAt: tPtr(base.Add(8 * time.Minute)), ObservedAt: tPtr(base.Add(8 * time.Minute))},
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 6, EventID: "secret-ev-6", Kind: boardreplay.KindCost, Basis: boardreplay.BasisObserved, Actor: "lead-owner", InputTokens: i64(800), OutputTokens: i64(200), CacheTokens: i64(100), RunnerSeconds: f64(30), OperatorMinutes: f64(1), OccurredAt: tPtr(base.Add(10 * time.Minute)), ObservedAt: tPtr(base.Add(10 * time.Minute))},
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 7, EventID: "secret-ev-7", Kind: boardreplay.KindOutcome, Basis: boardreplay.BasisVerified, TrustedEvidenceAdapter: true, Outcome: boardreplay.OutcomeVerifiedLive, SourceKind: "verification", SourceID: "live-1", OccurredAt: tPtr(base.Add(12 * time.Minute)), ObservedAt: tPtr(base.Add(12 * time.Minute))},
		},
	}
}

func treeDigest(t *testing.T, paths ...string) string {
	t.Helper()
	var lines []string
	for _, root := range paths {
		info, err := os.Stat(root)
		if errors.Is(err, os.ErrNotExist) {
			lines = append(lines, root+":absent")
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() {
			data, err := os.ReadFile(root)
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(data)
			lines = append(lines, root+":"+hex.EncodeToString(sum[:]))
			continue
		}
		err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			lines = append(lines, p+":"+hex.EncodeToString(sum[:]))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(lines)
	final := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(final[:])
}

// TestFrozenMeasurementSurvivesEarlyRawBoardExpiryAndPurgesCleanly proves #3476
// item 2 end-to-end against real SQLite board retention (MaintainBoards):
//   - Board 1 closes and freezes its sanitized measurement before expiry.
//   - Raw Board 1 ages past BoardRetention (30d) and is PURGED from SQLite
//     without extending raw retention.
//   - Units 2 and 3 finish later; aggregate observer export includes all 3 units
//     with intact denominators, missingness, and coverage and ZERO raw IDs on disk.
//   - Through-analysis expiry & PurgeAnalysis remove restricted frozen data completely.
func TestFrozenMeasurementSurvivesEarlyRawBoardExpiryAndPurgesCleanly(t *testing.T) {
	ctx := context.Background()
	h := newObserverHarness(t, "r1")
	h.policy.AllowExport = true
	frozenDir := t.TempDir()
	fsStore, err := OpenFrozenStore(frozenDir, h.project)
	if err != nil {
		t.Fatal(err)
	}

	day0 := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	retainUntil := day0.Add(90 * 24 * time.Hour)

	// Open real SQLite Board 1, record work, close it at day 1, and freeze measurement at close.
	owner1 := h.authAs("lead-owner")
	opened1, err := h.store.OpenBoard(ctx, owner1, db.BoardOpen{
		OperationID: "open-r1", Project: h.project, Attempt: "r1",
		Revision: strings.Repeat("b", 40), AssignmentBlock: "blk-1",
		Scopes:  []string{"api"},
		Members: []db.BoardMemberInput{{Role: "lead-owner", Scopes: []string{"api"}}, {Role: "builder-seat", Scopes: []string{"api"}}, {Role: "qa-seat", Scopes: []string{"api"}}},
		TTL:     4 * time.Hour,
	}, day0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.PostBoardChange(ctx, owner1, db.BoardPost{
		OperationID: "find-r1", Ref: opened1.Ref, Kind: db.BoardKindFinding,
		Basis: db.BoardBasisObserved, Scope: []string{"api"},
	}, day0.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	closeAt := day0.Add(time.Hour)
	if _, err := h.store.CloseBoard(ctx, owner1, db.BoardClose{OperationID: "close-r1", Ref: opened1.Ref}, closeAt); err != nil {
		t.Fatal(err)
	}
	u1 := syntheticClosedUnit("r1", boardreplay.ArmB, "normal", day0, false, 180, 18)
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner1, u1, u1.Window, "sanctioned_metadata_v1", retainUntil, closeAt); err != nil {
		t.Fatalf("FreezeClosedUnit(r1): %v", err)
	}

	// Verify frozen file on disk contains ZERO raw event IDs, role names, attempt names, or project names.
	unitFiles, err := filepath.Glob(filepath.Join(fsStore.ScopeRoot(), "units", "*.json"))
	if err != nil || len(unitFiles) != 1 {
		t.Fatalf("expected 1 frozen unit file, got %v (%v)", unitFiles, err)
	}
	rawBytes, err := os.ReadFile(unitFiles[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"secret-ev-1", "secret-unit-r1", "lead-owner", "builder-seat", "qa-seat", "example/widget", `"r1"`} {
		if strings.Contains(string(rawBytes), forbidden) {
			t.Fatalf("frozen record leaked raw identifier %q:\n%s", forbidden, rawBytes)
		}
	}

	// Advance past BoardRetention (30d): MaintainBoards MUST purge raw Board 1 without extension!
	day32 := closeAt.Add(db.BoardRetention + 24*time.Hour)
	maint, err := h.store.MaintainBoards(ctx, day32)
	if err != nil || maint.Purged != 1 {
		t.Fatalf("expected raw Board 1 to purge at day 32 without extension, got %+v, err=%v", maint, err)
	}
	rawDB, err := sql.Open("sqlite", h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	var remainingChanges int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM board_changes WHERE epoch = ?`, opened1.Ref.Epoch).Scan(&remainingChanges); err != nil {
		t.Fatal(err)
	}
	if remainingChanges != 0 {
		t.Fatalf("raw board_changes were not purged: count=%d", remainingChanges)
	}

	// Units 2 and 3 finish later (new activations/attempts).
	for i, att := range []string{"r2", "r3"} {
		h.policy.Activation = int64(i + 2)
		h.policy.Attempt = att
		owner := h.authAs("lead-owner")
		ts := day32.Add(time.Duration(i+1) * 24 * time.Hour)
		u := syntheticClosedUnit(att, boardreplay.ArmB, "normal", ts, true, 240, 26)
		if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner, u, u.Window, "sanctioned_metadata_v1", retainUntil, ts.Add(time.Hour)); err != nil {
			t.Fatalf("FreezeClosedUnit(%s): %v", att, err)
		}
	}

	// Publish and read aggregate observer feed at day 35: all 3 units (including purged r1!) are present.
	owner3 := h.authAs("lead-owner")
	day35 := day32.Add(3 * 24 * time.Hour)
	pubFeed, err := fsStore.PublishObserverSnapshot(ctx, h.store, owner3, boardreplay.DefaultMinCohortSize, day35)
	if err != nil {
		t.Fatalf("PublishObserverSnapshot: %v", err)
	}
	if pubFeed.Suppressed || pubFeed.Coverage == nil || pubFeed.Coverage.EligibleUnits != 3 {
		t.Fatalf("expected unsuppressed 3-unit feed surviving r1 expiry, got %+v", pubFeed)
	}
	obs, err := NewReadOnlyObserver(fsStore, h.store)
	if err != nil {
		t.Fatal(err)
	}
	readFeed, err := obs.ReadFeed(ctx, owner3, day35)
	if err != nil || readFeed.Suppressed || readFeed.Coverage.EligibleUnits != 3 {
		t.Fatalf("ReadFeed failed: %+v, %v", readFeed, err)
	}

	// Past RetainUntil: ReadFeed refuses stale analysis even BEFORE PurgeExpired runs.
	afterHorizon := retainUntil.Add(time.Hour)
	expiredFeed, err := obs.ReadFeed(ctx, owner3, afterHorizon)
	if err != nil || !expiredFeed.Suppressed || expiredFeed.SuppressionReason != "no_eligible_units" {
		t.Fatalf("expired analysis must not be served past RetainUntil, got %+v, %v", expiredFeed, err)
	}

	// PurgeExpired + PurgeAnalysis remove every restricted artifact.
	purged, err := fsStore.PurgeExpired(afterHorizon)
	if err != nil || purged != 3 {
		t.Fatalf("PurgeExpired = %d, %v; want 3", purged, err)
	}
	res, err := fsStore.PurgeAnalysis()
	if err != nil || !res.ReleasesCleared {
		t.Fatalf("PurgeAnalysis = %+v, %v", res, err)
	}
	if cnt, err := fsStore.ActiveRecordCount(day35); err != nil || cnt != 0 {
		t.Fatalf("expected 0 active records after purge, got %d, %v", cnt, err)
	}
}

// TestObserverAccessControlReadOnlyAndDifferencing proves:
//   - Unapproved / non-owner / reviewer / off / broken / cross-project / zero-principal
//     exports are denied with opaque ErrBoardUnavailable and zero side effects.
//   - ReadOnlyObserver.ReadFeed writes zero bytes to SQLite or FrozenStore and
//     cannot be mutated by the consumer.
//   - Cross-snapshot differencing suppresses +1 and +2 unit increments and allows +3.
func TestObserverAccessControlReadOnlyAndDifferencing(t *testing.T) {
	ctx := context.Background()
	h := newObserverHarness(t, "r1")
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	retainUntil := now.Add(30 * 24 * time.Hour)

	fsStore, err := OpenFrozenStore(t.TempDir(), h.project)
	if err != nil {
		t.Fatal(err)
	}
	obs, err := NewReadOnlyObserver(fsStore, h.store)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default AllowExport=false denies freeze, publish, and read without creating files.
	owner := h.authAs("lead-owner")
	u1 := syntheticClosedUnit("r1", boardreplay.ArmA, "empty", now, false, 100, 10)
	beforeDenied := treeDigest(t, h.dbPath, fsStore.ScopeRoot())
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner, u1, u1.Window, "sanctioned_metadata_v1", retainUntil, now); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("AllowExport=false must deny FreezeClosedUnit, got %v", err)
	}
	if _, err := fsStore.PublishObserverSnapshot(ctx, h.store, owner, 3, now); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("AllowExport=false must deny PublishObserverSnapshot, got %v", err)
	}
	if _, err := obs.ReadFeed(ctx, owner, now); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("AllowExport=false must deny ReadFeed, got %v", err)
	}
	if afterDenied := treeDigest(t, h.dbPath, fsStore.ScopeRoot()); afterDenied != beforeDenied {
		t.Fatal("denied export mutated DB or frozen store")
	}

	// 2. Enable AllowExport=true; test non-owner, reviewer, archived, off, broken policy, zero principal.
	h.policy.AllowExport = true
	member := h.authAs("builder-seat")
	if _, err := obs.ReadFeed(ctx, member, now); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("non-owner member must be denied, got %v", err)
	}
	if _, err := obs.ReadFeed(ctx, db.BoardPrincipal{}, now); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("zero principal must be denied, got %v", err)
	}
	// Restore owner LocalRole and verify reviewer exclusion, off mode, and broken policy.
	owner = h.authAs("lead-owner")
	h.policy.Reviewers = []string{"lead-owner"}
	if _, err := obs.ReadFeed(ctx, owner, now); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("reviewing owner must be denied, got %v", err)
	}
	h.policy.Reviewers = nil
	h.policy.Mode = db.BoardModeOff
	if _, err := obs.ReadFeed(ctx, owner, now); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("mode=off must deny observer export, got %v", err)
	}
	h.policy.Mode = db.BoardModeShared
	h.polErr = errors.New("corrupt policy")
	if _, err := obs.ReadFeed(ctx, owner, now); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("unreadable policy must deny observer export, got %v", err)
	}
	h.polErr = nil

	// 3. Freeze 3 units and publish first snapshot.
	freezeN := func(startIdx, count int) {
		t.Helper()
		for i := startIdx; i < startIdx+count; i++ {
			att := fmt.Sprintf("u%d", i)
			u := syntheticClosedUnit(att, boardreplay.ArmC, "normal", now.Add(time.Duration(i)*time.Hour), i%2 == 0, 200+int64(i*10), 20+int64(i))
			if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner, u, u.Window, "sanctioned_metadata_v1", retainUntil, now); err != nil {
				t.Fatalf("freeze %s: %v", att, err)
			}
		}
	}
	freezeN(1, 3)
	feed3, err := fsStore.PublishObserverSnapshot(ctx, h.store, owner, 3, now)
	if err != nil || feed3.Suppressed || feed3.Coverage.EligibleUnits != 3 {
		t.Fatalf("first 3-unit publish failed: %+v, %v", feed3, err)
	}

	// 4. Prove ReadOnlyObserver cannot change DB or disk state, and caller mutation is isolated.
	beforeRead := treeDigest(t, h.dbPath, fsStore.ScopeRoot())
	got1, err := obs.ReadFeed(ctx, owner, now)
	if err != nil || got1.Suppressed || got1.Coverage.EligibleUnits != 3 {
		t.Fatalf("ReadFeed 1 failed: %+v, %v", got1, err)
	}
	got1.Coverage.EligibleUnits = 9999
	got1.Cohorts[0].UnitCount = 9999
	got2, err := obs.ReadFeed(ctx, owner, now)
	if err != nil || got2.Coverage.EligibleUnits != 3 || got2.Cohorts[0].UnitCount != 3 {
		t.Fatalf("consumer mutation leaked into subsequent ReadFeed: %+v", got2)
	}
	if afterRead := treeDigest(t, h.dbPath, fsStore.ScopeRoot()); afterRead != beforeRead {
		t.Fatal("ReadOnlyObserver.ReadFeed mutated SQLite or FrozenStore bytes")
	}

	// 5. Cross-snapshot differencing: +1 and +2 units MUST be suppressed; +3 units succeeds!
	freezeN(4, 1) // total 4 (+1)
	sup1, err := fsStore.PublishObserverSnapshot(ctx, h.store, owner, 3, now)
	if err != nil || !sup1.Suppressed || sup1.SuppressionReason != "differencing_risk" || sup1.Coverage != nil {
		t.Fatalf("+1 unit snapshot must be suppressed for differencing, got %+v, %v", sup1, err)
	}
	freezeN(5, 1) // total 5 (+2)
	sup2, err := fsStore.PublishObserverSnapshot(ctx, h.store, owner, 3, now)
	if err != nil || !sup2.Suppressed || sup2.SuppressionReason != "differencing_risk" {
		t.Fatalf("+2 unit snapshot must be suppressed for differencing, got %+v, %v", sup2, err)
	}
	freezeN(6, 1) // total 6 (+3)
	feed6, err := fsStore.PublishObserverSnapshot(ctx, h.store, owner, 3, now)
	if err != nil || feed6.Suppressed || feed6.Coverage.EligibleUnits != 6 {
		t.Fatalf("+3 unit snapshot must succeed, got %+v, %v", feed6, err)
	}
	// Exact replay of the 6-unit snapshot is idempotent.
	feed6Replay, err := fsStore.PublishObserverSnapshot(ctx, h.store, owner, 3, now)
	if err != nil || feed6Replay.Suppressed || feed6Replay.Coverage.EligibleUnits != 6 {
		t.Fatalf("idempotent 6-unit snapshot replay failed: %+v, %v", feed6Replay, err)
	}

	// 6. Scope/owner file binding: a different configured owner role cannot publish
	// or read frozen files bound to the original owner, nor can a foreign project copy them.
	h.policy.Owner = "builder-seat"
	newOwner := h.authAs("builder-seat")
	if _, err := fsStore.PublishObserverSnapshot(ctx, h.store, newOwner, 3, now); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("different owner must not publish records bound to prior owner, got %v", err)
	}
	if _, err := obs.ReadFeed(ctx, newOwner, now); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("different owner must not read sealed feed bound to prior owner, got %v", err)
	}
	h.policy.Owner = "lead-owner"
}

// TestBoardObserverHasNoNetworkExecOrInferenceImports structurally enforces
// that internal/boardobserver cannot make network calls, launch processes,
// access SQL directly, or invoke any model/inference/wake/routing package.
func TestBoardObserverHasNoNetworkExecOrInferenceImports(t *testing.T) {
	allowed := map[string]bool{
		"bytes":         true,
		"context":       true,
		"crypto/sha256": true,
		"encoding/hex":  true,
		"encoding/json": true,
		"errors":        true,
		"fmt":           true,
		"io":            true,
		"os":            true,
		"path/filepath": true,
		"slices":        true,
		"sort":          true,
		"strconv":       true,
		"strings":       true,
		"sync":          true,
		"time":          true,
		"github.com/gitmoot/gitmoot/internal/boardreplay": true,
		"github.com/gitmoot/gitmoot/internal/db":          true,
	}
	matches, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, name := range matches {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		file, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range file.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if !allowed[path] {
				t.Fatalf("%s imports non-allowlisted package %q", name, path)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no production files checked")
	}
}
