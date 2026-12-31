package boardobserver

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardreplay"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
)

type observerTestHarness struct {
	t          *testing.T
	dbPath     string
	store      *db.Store
	mu         sync.Mutex
	policy     db.BoardPolicy
	polErr     error
	project    string
	activation int64
	opSeq      int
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
		t:          t,
		dbPath:     dbPath,
		store:      store,
		project:    "example/widget",
		activation: 1,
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
		h.mu.Lock()
		defer h.mu.Unlock()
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

func (h *observerTestHarness) nextOp(prefix string) string {
	h.opSeq++
	return fmt.Sprintf("%s-%d", prefix, h.opSeq)
}

func (h *observerTestHarness) authAs(role string) db.BoardPrincipal {
	h.t.Helper()
	h.mu.Lock()
	h.policy.LocalRole = role
	h.mu.Unlock()
	p, err := h.store.AuthenticateLocalBoard(context.Background(), h.project)
	if err != nil {
		h.t.Fatalf("AuthenticateLocalBoard(%q): %v", role, err)
	}
	return p
}

func (h *observerTestHarness) openAndCloseAttempt(attempt string, openAt, closeAt time.Time) (db.BoardPrincipal, db.BoardRef) {
	h.t.Helper()
	ctx := context.Background()
	h.mu.Lock()
	h.activation++
	h.policy.Activation = h.activation
	h.policy.Attempt = attempt
	ownerRole := h.policy.Owner
	h.mu.Unlock()
	owner := h.authAs(ownerRole)
	opened, err := h.store.OpenBoard(ctx, owner, db.BoardOpen{
		OperationID: h.nextOp("open"), Project: h.project, Attempt: attempt,
		Revision: strings.Repeat("b", 40), AssignmentBlock: "blk-1",
		Scopes: []string{"api"},
		Members: []db.BoardMemberInput{
			{Role: "lead-owner", Scopes: []string{"api"}},
			{Role: "builder-seat", Scopes: []string{"api"}},
			{Role: "qa-seat", Scopes: []string{"api"}},
		},
		TTL: 4 * time.Hour,
	}, openAt)
	if err != nil {
		h.t.Fatalf("OpenBoard(%s): %v", attempt, err)
	}
	if _, err := h.store.PostBoardChange(ctx, owner, db.BoardPost{
		OperationID: h.nextOp("find"), Ref: opened.Ref, Kind: db.BoardKindFinding,
		Basis: db.BoardBasisObserved, Scope: []string{"api"},
	}, openAt.Add(5*time.Minute)); err != nil {
		h.t.Fatalf("PostBoardChange(%s): %v", attempt, err)
	}
	if _, err := h.store.CloseBoard(ctx, owner, db.BoardClose{
		OperationID: h.nextOp("close"), Ref: opened.Ref,
	}, closeAt); err != nil {
		h.t.Fatalf("CloseBoard(%s): %v", attempt, err)
	}
	return owner, opened.Ref
}

func syntheticClosedUnit(attempt string, arm boardreplay.Arm, workload string, base time.Time, observerOn bool, delBytes, delLat, inTokens int64) boardreplay.UnitInput {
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
		Coverage: &boardreplay.SourceCoverage{
			Relays: bp(true), Wakes: bp(true), Claims: bp(true),
			Execution: bp(true), Queue: bp(true), Blocked: bp(true),
			Availability: bp(true), RoleTime: bp(true),
		},
		Events: []boardreplay.Event{
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 1, EventID: "secret-ev-1", Kind: boardreplay.KindScopeAccepted, Basis: boardreplay.BasisObserved, Actor: "lead-owner", OccurredAt: tPtr(base), ObservedAt: tPtr(base)},
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 2, EventID: "secret-ev-2", Kind: boardreplay.KindWake, Basis: boardreplay.BasisObserved, Actor: "lead-owner", WakeID: "wk-1", WakeCause: "verified_dependency", WakeClass: boardreplay.WakeActionable, DeliveryState: "delivered", DeliveryBytes: i64(delBytes), DeliveryLatencyMs: i64(delLat), ObserverEnabled: bp(observerOn), OccurredAt: tPtr(base.Add(2 * time.Minute)), ObservedAt: tPtr(base.Add(2 * time.Minute))},
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 3, EventID: "secret-ev-3", Kind: boardreplay.KindCost, Basis: boardreplay.BasisObserved, Actor: "builder-seat", InputTokens: i64(inTokens), OutputTokens: i64(100), CacheTokens: i64(50), RunnerSeconds: f64(30), OperatorMinutes: f64(1), OccurredAt: tPtr(base.Add(10 * time.Minute)), ObservedAt: tPtr(base.Add(10 * time.Minute))},
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 4, EventID: "secret-ev-4", Kind: boardreplay.KindOutcome, Basis: boardreplay.BasisVerified, TrustedEvidenceAdapter: true, SourceKind: "verification", SourceID: "live-1", Actor: "verifier", Outcome: boardreplay.OutcomeVerifiedLive, OccurredAt: tPtr(base.Add(15 * time.Minute)), ObservedAt: tPtr(base.Add(15 * time.Minute))},
		},
	}
}

func treeDigest(t *testing.T, roots ...string) string {
	t.Helper()
	var lines []string
	for _, root := range roots {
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

func countFrozenUnitFiles(t *testing.T, scopeRoot string) int {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(scopeRoot, unitsSubdir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return len(matches)
}

// TestFrozenMeasurementSurvivesEarlyRawBoardExpiryAndPurgesCleanly proves #3476
// item 2 plus R1 #12/#16 and R2 #3 (unrelated expiry preserves valid feed) &
// #4 (freeze-time preservation hold is NOT sticky once lifted in live policy).
func TestFrozenMeasurementSurvivesEarlyRawBoardExpiryAndPurgesCleanly(t *testing.T) {
	ctx := context.Background()
	h := newObserverHarness(t, "r1")
	h.policy.AllowExport = true
	fsStore, err := OpenFrozenStore(t.TempDir(), h.project)
	if err != nil {
		t.Fatal(err)
	}

	day0 := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	closeAt := day0.Add(time.Hour)
	retainUntil := day0.Add(90 * 24 * time.Hour)

	// R2 Finding #4: Freeze r1 WHILE policy.Preserve=[r1] is active!
	h.policy.Preserve = []string{"r1"}
	owner1, ref1 := h.openAndCloseAttempt("r1", day0, closeAt)
	u1 := syntheticClosedUnit("r1", boardreplay.ArmB, "normal", day0, false, 180, 18, 800)
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner1, u1, u1.Window, "sanctioned_metadata_v1", retainUntil, closeAt); err != nil {
		t.Fatalf("FreezeClosedUnit(r1): %v", err)
	}

	// Verify frozen file on disk contains ZERO raw event, role, attempt, or project IDs.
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

	// Advance past BoardRetention (30d): MaintainBoards purges raw Board 1 only once hold is lifted,
	// so clear r1 from Preserve before MaintainBoards to verify raw expiry without extension.
	h.policy.Preserve = nil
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
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM board_changes WHERE epoch = ?`, ref1.Epoch).Scan(&remainingChanges); err != nil {
		t.Fatal(err)
	}
	if remainingChanges != 0 {
		t.Fatalf("raw board_changes were not purged: count=%d", remainingChanges)
	}

	// Units r2 and r3 open, close, and freeze later with 90d retention.
	var owner3 db.BoardPrincipal
	for i, att := range []string{"r2", "r3"} {
		ts := day32.Add(time.Duration(i+1) * 24 * time.Hour)
		owner3, _ = h.openAndCloseAttempt(att, ts, ts.Add(time.Hour))
		u := syntheticClosedUnit(att, boardreplay.ArmB, "normal", ts, true, 240, 26, 900)
		if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner3, u, u.Window, "sanctioned_metadata_v1", retainUntil, ts.Add(time.Hour)); err != nil {
			t.Fatalf("FreezeClosedUnit(%s): %v", att, err)
		}
	}

	// Publish & read disjoint 3-unit batch at day 35 (valid until retainUntil = day 90).
	day35 := day32.Add(3 * 24 * time.Hour)
	pubFeed, err := fsStore.PublishObserverBatch(ctx, h.store, owner3, boardreplay.DefaultMinCohortSize, day35)
	if err != nil || pubFeed.Suppressed || pubFeed.Coverage == nil || pubFeed.Coverage.PublishedUnits != 3 || pubFeed.BatchID == "" {
		t.Fatalf("expected unsuppressed 3-unit batch surviving r1 expiry, got %+v, err=%v", pubFeed, err)
	}
	obs, err := NewReadOnlyObserver(fsStore, h.store)
	if err != nil {
		t.Fatal(err)
	}

	// R2 Finding #3: Keep 1 unrelated short-retention pending Arm A unit (expires at day 37).
	// Running PurgeExpired at day 38 MUST remove that unrelated unit WITHOUT clearing the
	// still-valid Arm B feed (which expires at day 90)!
	ownerPend, _ := h.openAndCloseAttempt("pend-short", day35, day35.Add(time.Hour))
	uPend := syntheticClosedUnit("pend-short", boardreplay.ArmA, "normal", day35, false, 150, 15, 400)
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, ownerPend, uPend, uPend.Window, "sanctioned_metadata_v1", day35.Add(48*time.Hour), day35.Add(time.Hour)); err != nil {
		t.Fatalf("FreezeClosedUnit(pend-short): %v", err)
	}
	day38 := day35.Add(72 * time.Hour)
	unrelatedPurge, err := fsStore.PurgeExpired(ctx, h.store, day38)
	if err != nil || unrelatedPurge.UnitsRemoved != 1 || unrelatedPurge.FeedCleared {
		t.Fatalf("unrelated unit expiry must NOT clear still-valid feed, got %+v, err=%v", unrelatedPurge, err)
	}
	stillValid, err := obs.ReadFeed(ctx, ownerPend, day38)
	if err != nil || stillValid.Suppressed || stillValid.BatchID != pubFeed.BatchID || stillValid.Coverage.PublishedUnits != 3 {
		t.Fatalf("valid feed was lost after unrelated unit expiry: %+v, err=%v", stillValid, err)
	}

	// Past RetainUntil: ReadFeed refuses stale analysis even BEFORE PurgeExpired runs.
	afterHorizon := retainUntil.Add(time.Hour)
	expiredFeed, err := obs.ReadFeed(ctx, ownerPend, afterHorizon)
	if err != nil || !expiredFeed.Suppressed || expiredFeed.SuppressionReason != "no_eligible_units" {
		t.Fatalf("expired analysis must not be served past RetainUntil, got %+v, %v", expiredFeed, err)
	}

	// Unreadable policy fails closed without erasing anything.
	h.polErr = errors.New("policy unreadable")
	if _, err := fsStore.PurgeExpired(ctx, h.store, afterHorizon); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("unreadable policy must fail closed on PurgeExpired, got %v", err)
	}
	h.polErr = nil

	// Active live hold protects r1 on BOTH PurgeExpired and PurgeAnalysis.
	h.policy.Preserve = []string{"r1"}
	expRes, err := fsStore.PurgeExpired(ctx, h.store, afterHorizon)
	if err != nil || expRes.UnitsRemoved != 2 || expRes.SkippedPreserved != 1 || !expRes.FeedCleared {
		t.Fatalf("PurgeExpired with Preserve=[r1] = %+v, %v; want removed=2 skipped=1 feedCleared=true", expRes, err)
	}
	heldRes, err := fsStore.PurgeAnalysis(ctx, h.store)
	if err != nil || heldRes.UnitsRemoved != 0 || heldRes.SkippedPreserved != 1 {
		t.Fatalf("PurgeAnalysis with Preserve=[r1] = %+v, %v; want removed=0 skipped=1", heldRes, err)
	}

	// R2 Finding #4: Once live hold is lifted (even though r1 was frozen while Preserve=[r1]!),
	// BOTH PurgeExpired (after RetainUntil) and PurgeAnalysis MUST purge r1 cleanly!
	h.policy.Preserve = nil
	liftedExp, err := fsStore.PurgeExpired(ctx, h.store, afterHorizon.Add(time.Hour))
	if err != nil || liftedExp.UnitsRemoved != 1 || liftedExp.SkippedPreserved != 0 {
		t.Fatalf("lifting freeze-time hold must allow PurgeExpired to remove r1, got %+v, %v", liftedExp, err)
	}
	if cnt := countFrozenUnitFiles(t, fsStore.ScopeRoot()); cnt != 0 {
		t.Fatalf("expected 0 frozen unit files after purge, got %d", cnt)
	}

	// Even AFTER PurgeExpired/PurgeAnalysis, re-freezing an already-published attempt (r3) is refused!
	h.policy.Attempt = "r3"
	owner3 = h.authAs("lead-owner")
	u3 := syntheticClosedUnit("r3", boardreplay.ArmB, "normal", day35, true, 240, 26, 900)
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner3, u3, u3.Window, "sanctioned_metadata_v1", day35.Add(10*24*time.Hour), day35); !errors.Is(err, db.ErrBoardConflict) {
		t.Fatalf("re-freezing already-published attempt after purge must conflict, got %v", err)
	}
}

// TestObserverDisjointPartitionsImmutableFreezeAndNegativePaths proves ALL
// disclosure, lifecycle, concurrency, and atomic-recovery negative paths
// (R1 #1, #2, #3, #4, #11, #12 and R2 #5, #7, #8).
func TestObserverDisjointPartitionsImmutableFreezeAndNegativePaths(t *testing.T) {
	ctx := context.Background()
	h := newObserverHarness(t, "a0")
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	retainUntil := now.Add(30 * 24 * time.Hour)

	storeDir := t.TempDir()
	fsStore, err := OpenFrozenStore(storeDir, h.project)
	if err != nil {
		t.Fatal(err)
	}
	obs, err := NewReadOnlyObserver(fsStore, h.store)
	if err != nil {
		t.Fatal(err)
	}

	// Cannot freeze an OPEN board (even with AllowExport=true).
	h.policy.AllowExport = true
	owner := h.authAs("lead-owner")
	openedOpen, err := h.store.OpenBoard(ctx, owner, db.BoardOpen{
		OperationID: h.nextOp("open"), Project: h.project, Attempt: "a0",
		Revision: strings.Repeat("b", 40), AssignmentBlock: "blk-1",
		Scopes:  []string{"api"},
		Members: []db.BoardMemberInput{{Role: "lead-owner", Scopes: []string{"api"}}},
		TTL:     4 * time.Hour,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	uOpen := syntheticClosedUnit("a0", boardreplay.ArmA, "normal", now, false, 100, 10, 500)
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner, uOpen, uOpen.Window, "sanctioned_metadata_v1", retainUntil, now); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("freezing an OPEN board must fail unavailable, got %v", err)
	}
	if _, err := h.store.CloseBoard(ctx, owner, db.BoardClose{OperationID: h.nextOp("close"), Ref: openedOpen.Ref}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Cannot freeze a unit whose Owner != authenticated board owner.
	uWrongOwner := uOpen
	uWrongOwner.Owner = "builder-seat"
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner, uWrongOwner, uWrongOwner.Window, "sanctioned_metadata_v1", retainUntil, now.Add(time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("freezing a unit owned by another role must fail unavailable, got %v", err)
	}

	// Freeze a0 once cleanly; verify idempotency + write-once immutability on cost/retain/epoch.
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner, uOpen, uOpen.Window, "sanctioned_metadata_v1", retainUntil, now.Add(time.Minute)); err != nil {
		t.Fatalf("initial freeze a0: %v", err)
	}
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner, uOpen, uOpen.Window, "sanctioned_metadata_v1", retainUntil, now.Add(time.Minute)); err != nil {
		t.Fatalf("idempotent re-freeze a0 failed: %v", err)
	}
	uChangedCost := syntheticClosedUnit("a0", boardreplay.ArmA, "normal", now, false, 100, 10, 7777)
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner, uChangedCost, uChangedCost.Window, "sanctioned_metadata_v1", retainUntil, now.Add(time.Minute)); !errors.Is(err, db.ErrBoardConflict) {
		t.Fatalf("re-freezing a0 with changed cost must conflict, got %v", err)
	}
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner, uOpen, uOpen.Window, "sanctioned_metadata_v1", now.Add(24*time.Hour), now.Add(time.Minute)); !errors.Is(err, db.ErrBoardConflict) {
		t.Fatalf("re-freezing a0 with shortened retain_until must conflict, got %v", err)
	}
	uEp2 := uOpen
	uEp2.Events = append([]boardreplay.Event{}, uOpen.Events...)
	uEp2.Events[0].Epoch = 2
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner, uEp2, uEp2.Window, "sanctioned_metadata_v1", retainUntil, now.Add(time.Minute)); !errors.Is(err, db.ErrBoardConflict) {
		t.Fatalf("re-freezing same attempt a0 at another epoch must conflict, got %v", err)
	}

	// R2 Finding #8: While lead-owner has 1 UNEXPIRED unpublished unit (a0), a new owner
	// (builder-seat) freezing 3 units of its own MUST NOT be blocked from publishing
	// AND must NEVER include lead-owner's pending unit!
	h.policy.Owner = "builder-seat"
	var newOwner db.BoardPrincipal
	for _, att := range []string{"own2-0", "own2-1", "own2-2"} {
		newOwner, _ = h.openAndCloseAttempt(att, now, now.Add(10*time.Minute))
		u := syntheticClosedUnit(att, boardreplay.ArmA, "normal", now, false, 150, 15, 500)
		u.Owner = "builder-seat"
		if _, err := fsStore.FreezeClosedUnit(ctx, h.store, newOwner, u, u.Window, "sanctioned_metadata_v1", retainUntil, now.Add(10*time.Minute)); err != nil {
			t.Fatalf("new owner freeze %s: %v", att, err)
		}
	}
	bOwner2, err := fsStore.PublishObserverBatch(ctx, h.store, newOwner, 3, now.Add(11*time.Minute))
	if err != nil || bOwner2.Suppressed || bOwner2.Coverage == nil || bOwner2.Coverage.PublishedUnits != 3 {
		t.Fatalf("unexpired prior-owner pending unit must NOT block new owner batch (want 3 units), got %+v, err=%v", bOwner2, err)
	}
	// Prior owner cannot read new owner's latest feed.
	h.policy.Owner = "lead-owner"
	owner = h.authAs("lead-owner")
	if _, err := obs.ReadFeed(ctx, owner, now.Add(11*time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("lead-owner must not read builder-seat's sealed feed, got %v", err)
	}

	freezeAttempt := func(att string, arm boardreplay.Arm, tok int64, ret time.Time) db.BoardPrincipal {
		t.Helper()
		p, _ := h.openAndCloseAttempt(att, now, now.Add(10*time.Minute))
		u := syntheticClosedUnit(att, arm, "normal", now, false, 150, 15, tok)
		if _, err := fsStore.FreezeClosedUnit(ctx, h.store, p, u, u.Window, "sanctioned_metadata_v1", ret, now.Add(10*time.Minute)); err != nil {
			t.Fatalf("freeze %s: %v", att, err)
		}
		return p
	}
	freezeAttempt("a1", boardreplay.ArmA, 600, retainUntil)
	owner = freezeAttempt("a2", boardreplay.ArmA, 700, retainUntil)

	// R2 Finding #5: Obstruct observer_state.json so the atomic state rename fails once;
	// verify the batch is NOT burned and succeeds cleanly on retry once the obstacle clears!
	statePath := filepath.Join(fsStore.ScopeRoot(), observerStateFile)
	savedState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(statePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := fsStore.PublishObserverBatch(ctx, h.store, owner, 3, now.Add(12*time.Minute)); err == nil {
		t.Fatal("expected PublishObserverBatch to fail when observer_state.json is obstructed by a directory")
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, savedState, 0o600); err != nil {
		t.Fatal(err)
	}
	batch1, err := fsStore.PublishObserverBatch(ctx, h.store, owner, 3, now.Add(12*time.Minute))
	if err != nil || batch1.Suppressed || len(batch1.Cells) != 1 || batch1.Cells[0].Arm != boardreplay.ArmA || batch1.Cells[0].UnitCount != 3 {
		t.Fatalf("retry after failed state write must publish all 3 Arm A units (not burn batch), got %+v, err=%v", batch1, err)
	}

	// Prove ReadOnlyObserver writes zero bytes to disk or SQLite.
	beforeRead := treeDigest(t, h.dbPath, fsStore.ScopeRoot())
	read1, err := obs.ReadFeed(ctx, owner, now.Add(12*time.Minute))
	if err != nil || read1.BatchID != batch1.BatchID || read1.Coverage.PublishedUnits != 3 {
		t.Fatalf("ReadFeed 1 failed: %+v, %v", read1, err)
	}
	if afterRead := treeDigest(t, h.dbPath, fsStore.ScopeRoot()); afterRead != beforeRead {
		t.Fatal("ReadOnlyObserver.ReadFeed mutated SQLite or FrozenStore bytes")
	}

	// Cohort A grows by 1 (a3) while Cohort B grows by 3 -> Batch 2 publishes ONLY Arm B, holding a3 unpublished.
	freezeAttempt("a3", boardreplay.ArmA, 7777, retainUntil)
	freezeAttempt("b1", boardreplay.ArmB, 400, retainUntil)
	freezeAttempt("b2", boardreplay.ArmB, 500, retainUntil)
	owner = freezeAttempt("b3", boardreplay.ArmB, 600, retainUntil)

	batch2, err := fsStore.PublishObserverBatch(ctx, h.store, owner, 3, now.Add(13*time.Minute))
	if err != nil || batch2.Suppressed || len(batch2.Cells) != 1 || batch2.Cells[0].Arm != boardreplay.ArmB || batch2.Cells[0].UnitCount != 3 {
		t.Fatalf("batch 2 must publish ONLY disjoint Arm B (holding singleton a3 unpublished), got %+v, err=%v", batch2, err)
	}
	if batch2.BatchID == batch1.BatchID {
		t.Fatalf("disjoint batch 2 must get a distinct BatchID from batch 1")
	}

	// Three-feed expiry combination S1={c0..c3}, S2={c4..c6}, expire {c0..c2}, attempt S3 -> suppressed (disjoint!).
	shortRetain := now.Add(48 * time.Hour)
	longRetain := now.Add(90 * 24 * time.Hour)
	freezeAttempt("c0", boardreplay.ArmC, 100, shortRetain)
	freezeAttempt("c1", boardreplay.ArmC, 200, shortRetain)
	freezeAttempt("c2", boardreplay.ArmC, 300, shortRetain)
	owner = freezeAttempt("c3", boardreplay.ArmC, 7777, longRetain)
	bC1, err := fsStore.PublishObserverBatch(ctx, h.store, owner, 3, now.Add(14*time.Minute))
	if err != nil || bC1.Suppressed || bC1.Coverage.PublishedUnits != 4 {
		t.Fatalf("batch C1 (4 units) failed: %+v, %v", bC1, err)
	}
	freezeAttempt("c4", boardreplay.ArmC, 400, longRetain)
	freezeAttempt("c5", boardreplay.ArmC, 500, longRetain)
	owner = freezeAttempt("c6", boardreplay.ArmC, 600, longRetain)
	bC2, err := fsStore.PublishObserverBatch(ctx, h.store, owner, 3, now.Add(15*time.Minute))
	if err != nil || bC2.Suppressed || bC2.Coverage.PublishedUnits != 3 {
		t.Fatalf("batch C2 must contain ONLY disjoint {c4,c5,c6} (3 units), got %+v, %v", bC2, err)
	}
	afterShort := shortRetain.Add(time.Hour)
	if _, err := fsStore.PurgeExpired(ctx, h.store, afterShort); err != nil {
		t.Fatalf("PurgeExpired(afterShort): %v", err)
	}
	// R2 Finding #3 verification: bC2 (longRetain=90d) MUST still be readable after c0..c2 expired!
	if bC2Read, err := obs.ReadFeed(ctx, owner, afterShort); err != nil || bC2Read.Suppressed || bC2Read.BatchID != bC2.BatchID {
		t.Fatalf("bC2 (longRetain) must remain readable after earlier batch c0..c2 expired, got %+v, %v", bC2Read, err)
	}
	bC3, err := fsStore.PublishObserverBatch(ctx, h.store, owner, 3, afterShort)
	if err != nil || !bC3.Suppressed {
		t.Fatalf("after c0..c2 expire, no overlapping batch with c3..c6 may be emitted, got %+v, %v", bC3, err)
	}

	// R2 Finding #7: Two SEPARATE OpenFrozenStore instances concurrently freezing the same
	// attempt with DIFFERENT input_tokens MUST serialize across instances: exactly 1 succeeds
	// and the other returns db.ErrBoardConflict across repeated trials!
	for trial := range 40 {
		att := fmt.Sprintf("race-%d", trial)
		p, _ := h.openAndCloseAttempt(att, now, now.Add(10*time.Minute))
		s1, err := OpenFrozenStore(storeDir, h.project)
		if err != nil {
			t.Fatal(err)
		}
		s2, err := OpenFrozenStore(storeDir, h.project)
		if err != nil {
			t.Fatal(err)
		}
		uA := syntheticClosedUnit(att, boardreplay.ArmA, "normal", now, false, 150, 15, 1111)
		uB := syntheticClosedUnit(att, boardreplay.ArmA, "normal", now, false, 150, 15, 9999)
		startCh := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startCh
			_, errs[0] = s1.FreezeClosedUnit(ctx, h.store, p, uA, uA.Window, "sanctioned_metadata_v1", retainUntil, now.Add(10*time.Minute))
		}()
		go func() {
			defer wg.Done()
			<-startCh
			_, errs[1] = s2.FreezeClosedUnit(ctx, h.store, p, uB, uB.Window, "sanctioned_metadata_v1", retainUntil, now.Add(10*time.Minute))
		}()
		close(startCh)
		wg.Wait()
		okCount := 0
		conflictCount := 0
		for _, e := range errs {
			if e == nil {
				okCount++
			} else if errors.Is(e, db.ErrBoardConflict) {
				conflictCount++
			}
		}
		if okCount != 1 || conflictCount != 1 {
			t.Fatalf("trial %d: two-instance concurrent freeze with different costs: errs=%v (want 1 nil + 1 ErrBoardConflict)", trial, errs)
		}
	}

	// R3 Findings #2 & #3:
	// (a) Crash-leftover temp files (.tmp-*.json complete copy AND empty .tmp-*.partial)
	//     must NEVER inflate 2 units into a 3-unit cohort, must NEVER fail publish/purge
	//     with EOF, and must be removed under the scope lock.
	// (b) Canonical digest-named file whose internal AttemptDigest mismatches filename fails closed.
	// (c) Context cancellation interrupts lockScope wait, and holds added while a purge
	//     waits for the scope lock are resolved AFTER acquiring the lock so the record is kept.
	remStore, err := OpenFrozenStore(t.TempDir(), h.project)
	if err != nil {
		t.Fatal(err)
	}
	h.policy.AllowExport = true
	h.policy.Mode = db.BoardModeShared
	h.policy.Owner = "lead-owner"
	var remOwner db.BoardPrincipal
	var rec0Digest string
	for i, att := range []string{"rem-0", "rem-1"} {
		remOwner, _ = h.openAndCloseAttempt(att, now, now.Add(10*time.Minute))
		u := syntheticClosedUnit(att, boardreplay.ArmA, "normal", now, false, 150, 15, 500)
		rcpt, err := remStore.FreezeClosedUnit(ctx, h.store, remOwner, u, u.Window, "sanctioned_metadata_v1", retainUntil, now.Add(10*time.Minute))
		if err != nil {
			t.Fatalf("freeze %s: %v", att, err)
		}
		if i == 0 {
			rec0Digest = rcpt.AttemptDigest
		}
	}
	unitDir := filepath.Join(remStore.ScopeRoot(), unitsSubdir)
	rec0Bytes, err := os.ReadFile(filepath.Join(unitDir, rec0Digest+".json"))
	if err != nil {
		t.Fatal(err)
	}
	// Plant complete .tmp-123.json copy + empty truncated .tmp-9.partial + root temp remnant.
	if err := os.WriteFile(filepath.Join(unitDir, ".tmp-123.json"), rec0Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, ".tmp-9.partial"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remStore.ScopeRoot(), ".tmp-state.partial"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	remFeed, err := remStore.PublishObserverBatch(ctx, h.store, remOwner, 3, now.Add(11*time.Minute))
	if err != nil || !remFeed.Suppressed || remFeed.SuppressionReason != "small_cohort" {
		t.Fatalf("2 real units + leftover .tmp copy must stay suppressed (small_cohort), got %+v, err=%v", remFeed, err)
	}
	for _, gone := range []string{
		filepath.Join(unitDir, ".tmp-123.json"),
		filepath.Join(unitDir, ".tmp-9.partial"),
		filepath.Join(remStore.ScopeRoot(), ".tmp-state.partial"),
	} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected stale temp file %s to be cleaned under lock, stat err=%v", gone, err)
		}
	}
	// Mismatched canonical digest filename must fail closed.
	bogusName := filepath.Join(unitDir, strings.Repeat("0", 64)+".json")
	if err := os.WriteFile(bogusName, rec0Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := remStore.PublishObserverBatch(ctx, h.store, remOwner, 3, now.Add(11*time.Minute)); err == nil {
		t.Fatal("mismatched canonical filename vs AttemptDigest must fail closed")
	}
	if err := os.Remove(bogusName); err != nil {
		t.Fatal(err)
	}

	// Lock wait + context cancellation + hold added while waiting for lock!
	holder, err := OpenFrozenStore(filepath.Dir(remStore.ScopeRoot()), h.project)
	if err != nil {
		t.Fatal(err)
	}
	unlockHeld, err := holder.lockScope(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if _, err := remStore.PurgeAnalysis(cancelCtx, h.store); !errors.Is(err, context.DeadlineExceeded) {
		unlockHeld()
		t.Fatalf("PurgeAnalysis waiting on scope lock must honor ctx cancellation, got %v", err)
	}
	// Now start PurgeAnalysis waiting on the lock, add Preserve=[rem-0, rem-1] BEFORE
	// releasing the lock, then release: PurgeAnalysis must resolve holds AFTER acquiring lock!
	purgeDone := make(chan struct {
		res PurgeResult
		err error
	}, 1)
	go func() {
		r, e := remStore.PurgeAnalysis(ctx, h.store)
		purgeDone <- struct {
			res PurgeResult
			err error
		}{r, e}
	}()
	time.Sleep(25 * time.Millisecond)
	h.mu.Lock()
	h.policy.Preserve = []string{"rem-0", "rem-1"}
	h.mu.Unlock()
	unlockHeld()
	gotPurge := <-purgeDone
	if gotPurge.err != nil || gotPurge.res.UnitsRemoved != 0 || gotPurge.res.SkippedPreserved != 2 {
		t.Fatalf("hold added while waiting for scope lock must protect records, got %+v, err=%v", gotPurge.res, gotPurge.err)
	}
	// Re-plant crash leftovers, lift holds, verify PurgeAnalysis cleans both real records AND temp remnants.
	if err := os.WriteFile(filepath.Join(unitDir, ".tmp-777.json"), rec0Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, ".tmp-888.partial"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.policy.Preserve = nil
	h.mu.Unlock()
	cleanRes, err := remStore.PurgeAnalysis(ctx, h.store)
	if err != nil || cleanRes.UnitsRemoved != 2 || cleanRes.SkippedPreserved != 0 {
		t.Fatalf("PurgeAnalysis with temp leftovers = %+v, err=%v; want removed=2 skipped=0", cleanRes, err)
	}
	if entries, err := os.ReadDir(unitDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected units/ completely empty after PurgeAnalysis (including .tmp remnants), got %v, err=%v", entries, err)
	}

	// Verify AllowExport=false, non-owner, reviewer, and off mode deny ReadFeed.
	h.policy.AllowExport = false
	if _, err := obs.ReadFeed(ctx, owner, now.Add(15*time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("AllowExport=false must deny ReadFeed, got %v", err)
	}
	h.policy.AllowExport = true
	member := h.authAs("builder-seat")
	if _, err := obs.ReadFeed(ctx, member, now.Add(15*time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("non-owner must be denied, got %v", err)
	}
	owner = h.authAs("lead-owner")
	h.policy.Reviewers = []string{"lead-owner"}
	if _, err := obs.ReadFeed(ctx, owner, now.Add(15*time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("reviewing owner must be denied, got %v", err)
	}
	h.policy.Reviewers = nil
	h.policy.Mode = db.BoardModeOff
	if _, err := obs.ReadFeed(ctx, owner, now.Add(15*time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("mode=off must deny ReadFeed, got %v", err)
	}
}

// TestBoardObserverHasNoNetworkExecOrInferenceImports structurally enforces
// that internal/boardobserver cannot make network calls, launch processes,
// access SQL directly, or invoke any model/inference/wake/routing package.
// syscall is permitted strictly for advisory file locking (Flock/LOCK_EX/LOCK_UN/EINTR).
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
		"strings":       true,
		"syscall":       true,
		"time":          true,
		"github.com/gitmoot/gitmoot/internal/boardreplay": true,
		"github.com/gitmoot/gitmoot/internal/db":          true,
	}
	allowedSyscall := map[string]bool{
		"Flock":       true,
		"LOCK_EX":     true,
		"LOCK_NB":     true,
		"LOCK_UN":     true,
		"EINTR":       true,
		"EWOULDBLOCK": true,
		"EAGAIN":      true,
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
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range file.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if !allowed[path] {
				t.Fatalf("%s imports non-allowlisted package %q", name, path)
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := sel.X.(*ast.Ident)
			if ok && id.Name == "syscall" && !allowedSyscall[sel.Sel.Name] {
				t.Fatalf("%s uses forbidden syscall.%s (only Flock/LOCK_EX/LOCK_UN/EINTR allowed)", name, sel.Sel.Name)
			}
			return true
		})
	}
	if checked == 0 {
		t.Fatal("no production files checked")
	}
}
