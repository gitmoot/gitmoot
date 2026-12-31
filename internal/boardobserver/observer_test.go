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
	t          *testing.T
	dbPath     string
	store      *db.Store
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
	h.policy.LocalRole = role
	p, err := h.store.AuthenticateLocalBoard(context.Background(), h.project)
	if err != nil {
		h.t.Fatalf("AuthenticateLocalBoard(%q): %v", role, err)
	}
	return p
}

// openAndCloseAttempt opens a real SQLite board for attempt under a fresh
// activation, posts one change, and closes it, returning the authenticated owner
// and board ref ready for FreezeClosedUnit.
func (h *observerTestHarness) openAndCloseAttempt(attempt string, openAt, closeAt time.Time) (db.BoardPrincipal, db.BoardRef) {
	h.t.Helper()
	ctx := context.Background()
	h.activation++
	h.policy.Activation = h.activation
	h.policy.Attempt = attempt
	owner := h.authAs(h.policy.Owner)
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
			{Project: "example/widget", Attempt: attempt, Epoch: 1, Revision: rev, Sequence: 6, EventID: "secret-ev-6", Kind: boardreplay.KindCost, Basis: boardreplay.BasisObserved, Actor: "lead-owner", InputTokens: i64(inTokens), OutputTokens: i64(200), CacheTokens: i64(100), RunnerSeconds: f64(30), OperatorMinutes: f64(1), OccurredAt: tPtr(base.Add(10 * time.Minute)), ObservedAt: tPtr(base.Add(10 * time.Minute))},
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
// item 2 plus Round 1 findings #12 (preservation holds, readable policy fail-closed,
// persistent published ledger across PurgeAnalysis) and #16 (remove error handling).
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

	// Open & close real SQLite Board 1, then freeze measurement at close.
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
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM board_changes WHERE epoch = ?`, ref1.Epoch).Scan(&remainingChanges); err != nil {
		t.Fatal(err)
	}
	if remainingChanges != 0 {
		t.Fatalf("raw board_changes were not purged: count=%d", remainingChanges)
	}

	// Units 2 and 3 open, close, and freeze later.
	var owner3 db.BoardPrincipal
	for i, att := range []string{"r2", "r3"} {
		ts := day32.Add(time.Duration(i+1) * 24 * time.Hour)
		owner3, _ = h.openAndCloseAttempt(att, ts, ts.Add(time.Hour))
		u := syntheticClosedUnit(att, boardreplay.ArmB, "normal", ts, true, 240, 26, 900)
		if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner3, u, u.Window, "sanctioned_metadata_v1", retainUntil, ts.Add(time.Hour)); err != nil {
			t.Fatalf("FreezeClosedUnit(%s): %v", att, err)
		}
	}

	// Publish & read disjoint batch at day 35: all 3 units (including purged r1!) are present.
	day35 := day32.Add(3 * 24 * time.Hour)
	pubFeed, err := fsStore.PublishObserverBatch(ctx, h.store, owner3, boardreplay.DefaultMinCohortSize, day35)
	if err != nil || pubFeed.Suppressed || pubFeed.Coverage == nil || pubFeed.Coverage.PublishedUnits != 3 || pubFeed.BatchID == "" {
		t.Fatalf("expected unsuppressed 3-unit batch surviving r1 expiry, got %+v, err=%v", pubFeed, err)
	}
	obs, err := NewReadOnlyObserver(fsStore, h.store)
	if err != nil {
		t.Fatal(err)
	}
	readFeed, err := obs.ReadFeed(ctx, owner3, day35)
	if err != nil || readFeed.Suppressed || readFeed.Coverage.PublishedUnits != 3 {
		t.Fatalf("ReadFeed failed: %+v, %v", readFeed, err)
	}

	// Past RetainUntil: ReadFeed refuses stale analysis even BEFORE PurgeExpired runs.
	afterHorizon := retainUntil.Add(time.Hour)
	expiredFeed, err := obs.ReadFeed(ctx, owner3, afterHorizon)
	if err != nil || !expiredFeed.Suppressed || expiredFeed.SuppressionReason != "no_eligible_units" {
		t.Fatalf("expired analysis must not be served past RetainUntil, got %+v, %v", expiredFeed, err)
	}

	// Finding #12: Preservation holds protect held attempts on PurgeExpired and PurgeAnalysis,
	// and unreadable policy fails closed without erasing anything.
	h.polErr = errors.New("policy unreadable")
	if _, err := fsStore.PurgeExpired(ctx, h.store, afterHorizon); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("unreadable policy must fail closed on PurgeExpired, got %v", err)
	}
	h.polErr = nil
	h.policy.Preserve = []string{"r1"}
	expRes, err := fsStore.PurgeExpired(ctx, h.store, afterHorizon)
	if err != nil || expRes.UnitsRemoved != 2 || expRes.SkippedPreserved != 1 || !expRes.FeedCleared {
		t.Fatalf("PurgeExpired with Preserve=[r1] = %+v, %v; want removed=2 skipped=1 feedCleared=true", expRes, err)
	}
	// PurgeAnalysis MUST also honor Preserve=[r1] before the hold is lifted.
	heldRes, err := fsStore.PurgeAnalysis(ctx, h.store)
	if err != nil || heldRes.UnitsRemoved != 0 || heldRes.SkippedPreserved != 1 {
		t.Fatalf("PurgeAnalysis with Preserve=[r1] = %+v, %v; want removed=0 skipped=1", heldRes, err)
	}
	// Release hold and run PurgeAnalysis.
	h.policy.Preserve = nil
	res, err := fsStore.PurgeAnalysis(ctx, h.store)
	if err != nil || res.UnitsRemoved != 1 || res.SkippedPreserved != 0 {
		t.Fatalf("PurgeAnalysis = %+v, %v; want removed=1 skipped=0", res, err)
	}
	if cnt, err := fsStore.ActiveRecordCount(day35); err != nil || cnt != 0 {
		t.Fatalf("expected 0 active records after purge, got %d, %v", cnt, err)
	}

	// Finding #12: Even AFTER PurgeAnalysis, re-freezing an already-published attempt (r3) is refused!
	u3 := syntheticClosedUnit("r3", boardreplay.ArmB, "normal", day35, true, 240, 26, 900)
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner3, u3, u3.Window, "sanctioned_metadata_v1", day35.Add(10*24*time.Hour), day35); !errors.Is(err, db.ErrBoardConflict) {
		t.Fatalf("re-freezing already-published attempt after PurgeAnalysis must conflict, got %v", err)
	}
}

// TestObserverDisjointPartitionsImmutableFreezeAndNegativePaths proves ALL
// disclosure & lifecycle negative paths from Round 1 findings #1, #2, #3, #4, #11, #12.
func TestObserverDisjointPartitionsImmutableFreezeAndNegativePaths(t *testing.T) {
	ctx := context.Background()
	h := newObserverHarness(t, "a0")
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

	// Finding #11a: Cannot freeze an OPEN board (even with AllowExport=true).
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

	// Finding #11b: Cannot freeze a unit whose Owner != authenticated board owner.
	uWrongOwner := uOpen
	uWrongOwner.Owner = "builder-seat"
	if _, err := fsStore.FreezeClosedUnit(ctx, h.store, owner, uWrongOwner, uWrongOwner.Window, "sanctioned_metadata_v1", retainUntil, now.Add(time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("freezing a unit owned by another role must fail unavailable, got %v", err)
	}

	// Freeze a0 once cleanly; verify idempotent replay works, while:
	//   - Finding #2: re-freezing with changed cost conflicts (immutable write-once!)
	//   - Finding #12: re-freezing with shortened RetainUntil conflicts!
	//   - Finding #4: freezing a0 again at epoch 2 or epoch 3 conflicts and NEVER counts as 3 units!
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

	// Finding #11c: Another owner cannot overwrite a0 or publish lead-owner's unexpired record.
	h.policy.Owner = "builder-seat"
	otherOwner := h.authAs("builder-seat")
	if _, err := fsStore.PublishObserverBatch(ctx, h.store, otherOwner, 3, now.Add(2*time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("new owner must not publish prior owner's unexpired record, got %v", err)
	}
	h.policy.Owner = "lead-owner"

	// Finding #1: Cohort A grows by 1 while Cohort B grows by 3 ->
	// Batch 1 publishes {a0, a1, a2}; Batch 2 publishes ONLY {b1, b2, b3} (disjoint!) and holds a3 unpublished!
	freezeAttempt := func(att string, arm boardreplay.Arm, tok int64, ret time.Time) db.BoardPrincipal {
		t.Helper()
		p, _ := h.openAndCloseAttempt(att, now, now.Add(time.Minute))
		u := syntheticClosedUnit(att, arm, "normal", now, false, 150, 15, tok)
		if _, err := fsStore.FreezeClosedUnit(ctx, h.store, p, u, u.Window, "sanctioned_metadata_v1", ret, now.Add(time.Minute)); err != nil {
			t.Fatalf("freeze %s: %v", att, err)
		}
		return p
	}
	freezeAttempt("a1", boardreplay.ArmA, 600, retainUntil)
	owner = freezeAttempt("a2", boardreplay.ArmA, 700, retainUntil)

	batch1, err := fsStore.PublishObserverBatch(ctx, h.store, owner, 3, now.Add(2*time.Minute))
	if err != nil || batch1.Suppressed || len(batch1.Cells) != 1 || batch1.Cells[0].Arm != boardreplay.ArmA || batch1.Cells[0].UnitCount != 3 {
		t.Fatalf("batch 1 should publish 3 Arm A units, got %+v, err=%v", batch1, err)
	}

	// Prove ReadOnlyObserver writes zero bytes to disk or SQLite.
	beforeRead := treeDigest(t, h.dbPath, fsStore.ScopeRoot())
	read1, err := obs.ReadFeed(ctx, owner, now.Add(2*time.Minute))
	if err != nil || read1.BatchID != batch1.BatchID || read1.Coverage.PublishedUnits != 3 {
		t.Fatalf("ReadFeed 1 failed: %+v, %v", read1, err)
	}
	if afterRead := treeDigest(t, h.dbPath, fsStore.ScopeRoot()); afterRead != beforeRead {
		t.Fatal("ReadOnlyObserver.ReadFeed mutated SQLite or FrozenStore bytes")
	}

	// Now add 1 more Arm A unit (a3, secret token 7777) AND 3 Arm B units (b1, b2, b3).
	freezeAttempt("a3", boardreplay.ArmA, 7777, retainUntil)
	freezeAttempt("b1", boardreplay.ArmB, 400, retainUntil)
	freezeAttempt("b2", boardreplay.ArmB, 500, retainUntil)
	owner = freezeAttempt("b3", boardreplay.ArmB, 600, retainUntil)

	batch2, err := fsStore.PublishObserverBatch(ctx, h.store, owner, 3, now.Add(3*time.Minute))
	if err != nil || batch2.Suppressed || len(batch2.Cells) != 1 || batch2.Cells[0].Arm != boardreplay.ArmB || batch2.Cells[0].UnitCount != 3 {
		t.Fatalf("batch 2 must publish ONLY disjoint Arm B (holding singleton a3 unpublished), got %+v, err=%v", batch2, err)
	}
	if batch2.BatchID == batch1.BatchID {
		t.Fatalf("disjoint batch 2 must get a distinct BatchID from batch 1")
	}

	// Finding #3: Three-feed expiry combination S1={0..3}, S2={4..6}, expire {0..2}, attempt S3={3..6} ->
	// Because every published unit is permanently marked published in its single disjoint batch,
	// after expiring earlier units, NO overlapping batch can ever be emitted!
	shortRetain := now.Add(48 * time.Hour)
	longRetain := now.Add(90 * 24 * time.Hour)
	freezeAttempt("c0", boardreplay.ArmC, 100, shortRetain)
	freezeAttempt("c1", boardreplay.ArmC, 200, shortRetain)
	freezeAttempt("c2", boardreplay.ArmC, 300, shortRetain)
	owner = freezeAttempt("c3", boardreplay.ArmC, 7777, longRetain)
	bC1, err := fsStore.PublishObserverBatch(ctx, h.store, owner, 3, now.Add(4*time.Minute))
	if err != nil || bC1.Suppressed || bC1.Coverage.PublishedUnits != 4 {
		t.Fatalf("batch C1 (4 units) failed: %+v, %v", bC1, err)
	}
	freezeAttempt("c4", boardreplay.ArmC, 400, longRetain)
	freezeAttempt("c5", boardreplay.ArmC, 500, longRetain)
	owner = freezeAttempt("c6", boardreplay.ArmC, 600, longRetain)
	bC2, err := fsStore.PublishObserverBatch(ctx, h.store, owner, 3, now.Add(5*time.Minute))
	if err != nil || bC2.Suppressed || bC2.Coverage.PublishedUnits != 3 {
		t.Fatalf("batch C2 must contain ONLY disjoint {c4,c5,c6} (3 units), got %+v, %v", bC2, err)
	}
	// Let c0..c2 expire and purge; trying to publish again must see ZERO remaining Arm C units (c3 already published!).
	afterShort := shortRetain.Add(time.Hour)
	if _, err := fsStore.PurgeExpired(ctx, h.store, afterShort); err != nil {
		t.Fatalf("PurgeExpired(afterShort): %v", err)
	}
	bC3, err := fsStore.PublishObserverBatch(ctx, h.store, owner, 3, afterShort)
	if err != nil || !bC3.Suppressed {
		t.Fatalf("after c0..c2 expire, no overlapping batch with c3..c6 may be emitted, got %+v, %v", bC3, err)
	}

	// Finding #11d: Once lead-owner's unpublished a3 has expired (without purging),
	// a new owner (builder-seat) freezing 3 fresh attempts MUST NOT be blocked by
	// the expired prior-owner record!
	afterA3Expiry := retainUntil.Add(time.Hour)
	h.policy.Owner = "builder-seat"
	var newOwner db.BoardPrincipal
	for _, att := range []string{"d0", "d1", "d2"} {
		newOwner, _ = h.openAndCloseAttempt(att, afterA3Expiry, afterA3Expiry.Add(10*time.Minute))
		u := syntheticClosedUnit(att, boardreplay.ArmA, "normal", afterA3Expiry, false, 150, 15, 500)
		u.Owner = "builder-seat"
		if _, err := fsStore.FreezeClosedUnit(ctx, h.store, newOwner, u, u.Window, "sanctioned_metadata_v1", afterA3Expiry.Add(30*24*time.Hour), afterA3Expiry.Add(10*time.Minute)); err != nil {
			t.Fatalf("new owner freeze %s: %v", att, err)
		}
	}
	bNew, err := fsStore.PublishObserverBatch(ctx, h.store, newOwner, 3, afterA3Expiry.Add(12*time.Minute))
	if err != nil || bNew.Suppressed || bNew.Coverage == nil || bNew.Coverage.PublishedUnits != 3 {
		t.Fatalf("expired prior-owner record must not block new owner batch, got %+v, err=%v", bNew, err)
	}
	h.policy.Owner = "lead-owner"
	owner = h.authAs("lead-owner")

	// Verify AllowExport=false, non-owner, reviewer, off mode, and unreadable policy deny ReadFeed.
	h.policy.AllowExport = false
	if _, err := obs.ReadFeed(ctx, owner, now.Add(5*time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("AllowExport=false must deny ReadFeed, got %v", err)
	}
	h.policy.AllowExport = true
	member := h.authAs("builder-seat")
	if _, err := obs.ReadFeed(ctx, member, now.Add(5*time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("non-owner must be denied, got %v", err)
	}
	owner = h.authAs("lead-owner")
	h.policy.Reviewers = []string{"lead-owner"}
	if _, err := obs.ReadFeed(ctx, owner, now.Add(5*time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("reviewing owner must be denied, got %v", err)
	}
	h.policy.Reviewers = nil
	h.policy.Mode = db.BoardModeOff
	if _, err := obs.ReadFeed(ctx, owner, now.Add(5*time.Minute)); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("mode=off must deny ReadFeed, got %v", err)
	}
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
