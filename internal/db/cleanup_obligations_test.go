package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestCleanupObligationsMigrationFreshAndUpgrade(t *testing.T) {
	ctx := context.Background()
	fresh, err := openRealTestStore(t, filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatalf("open fresh store: %v", err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	if exists, err := fresh.HasTable(ctx, "cleanup_obligations"); err != nil || !exists {
		t.Fatalf("fresh cleanup_obligations exists=%v err=%v", exists, err)
	}

	path := filepath.Join(t.TempDir(), "upgrade.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	preMigration := &Store{db: raw}
	// Unique to the original migration: the rebuild that adds unpublished_commits
	// repeats every other line of this CREATE TABLE.
	for version, migration := range migrationsBefore(t, "'identity_or_containment', 'unknown'") {
		if err := preMigration.applyMigration(ctx, version+1, migration); err != nil {
			t.Fatalf("applyMigration(%d): %v", version+1, err)
		}
	}
	if exists, err := preMigration.HasTable(ctx, "cleanup_obligations"); err != nil || exists {
		t.Fatalf("pre-migration cleanup_obligations exists=%v err=%v", exists, err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close pre-migration store: %v", err)
	}

	upgraded, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatalf("open upgraded store: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	if exists, err := upgraded.HasTable(ctx, "cleanup_obligations"); err != nil || !exists {
		t.Fatalf("upgraded cleanup_obligations exists=%v err=%v", exists, err)
	}
}

// The rebuild that widened the reason CHECK must carry existing rows across.
// Applying migrations only up to the ORIGINAL create leaves the table empty, so
// this test seeds it at the pre-rebuild version and asserts the data survives.
func TestCleanupObligationsRebuildPreservesLegacyRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "rebuild.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	preRebuild := &Store{db: raw}
	// Unique to the rebuild: only that migration lists unpublished_commits.
	for version, migration := range migrationsBefore(t, "'identity_or_containment', 'unpublished_commits', 'unknown'") {
		if err := preRebuild.applyMigration(ctx, version+1, migration); err != nil {
			t.Fatalf("applyMigration(%d): %v", version+1, err)
		}
	}
	if exists, err := preRebuild.HasTable(ctx, "cleanup_obligations"); err != nil || !exists {
		t.Fatalf("pre-rebuild cleanup_obligations exists=%v err=%v", exists, err)
	}
	quarantinedID := CleanupObligationResourceID("job-q", "/tmp/managed/q")
	retryableID := CleanupObligationResourceID("job-r", "/tmp/managed/r")
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO cleanup_obligations (
			resource_id, resource_kind, owner_job_id, expected_path, state,
			reason, attempt_count, next_attempt_at, last_error, created_at, updated_at
		) VALUES
			(?, 'delegation_worktree', 'job-q', '/tmp/managed/q', 'quarantined',
				'identity_or_containment', 3, '2026-01-01T00:00:00Z', 'boom', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z'),
			(?, 'delegation_worktree', 'job-r', '/tmp/managed/r', 'retryable',
				'checkout_lock', 1, '2026-01-02T00:00:00Z', '', '2026-01-02T00:00:00Z', '2026-01-02T00:00:00Z')`,
		quarantinedID, retryableID); err != nil {
		t.Fatalf("seed pre-rebuild rows: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close pre-rebuild store: %v", err)
	}

	upgraded, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatalf("open upgraded store: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	for _, want := range []CleanupObligation{
		{ResourceID: quarantinedID, OwnerJobID: "job-q", ExpectedPath: "/tmp/managed/q", State: "quarantined", Reason: CleanupReasonIdentityOrContainment, AttemptCount: 3, LastError: "boom"},
		{ResourceID: retryableID, OwnerJobID: "job-r", ExpectedPath: "/tmp/managed/r", State: "retryable", Reason: CleanupReasonCheckoutLock, AttemptCount: 1},
	} {
		got, err := upgraded.GetCleanupObligation(ctx, want.ResourceID)
		if err != nil {
			t.Fatalf("GetCleanupObligation(%s): %v", want.ResourceID, err)
		}
		if got.OwnerJobID != want.OwnerJobID || got.ExpectedPath != want.ExpectedPath ||
			got.State != want.State || got.Reason != want.Reason ||
			got.AttemptCount != want.AttemptCount || got.LastError != want.LastError {
			t.Fatalf("row %s = %+v, want %+v", want.ResourceID, got, want)
		}
	}
	// The widened CHECK and both indexes must exist on the rebuilt table.
	if _, err := upgraded.DeferCleanupObligation(ctx, "job-r", "/tmp/managed/r", CleanupReasonUnpublishedCommits, time.Now().UTC(), time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatalf("DeferCleanupObligation with the widened reason: %v", err)
	}
	for _, index := range []string{"idx_cleanup_obligations_owner_path", "idx_cleanup_obligations_due"} {
		var name string
		if err := upgraded.db.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&name); err != nil {
			t.Fatalf("index %s missing after rebuild: %v", index, err)
		}
	}
}

// Upgrade a historical database through the real Open path. The fixture is a
// fixed released prefix, not a declaration that one migration must stay last.
func TestMigrationsUpgradeFromBeforeAutoFixRetirement(t *testing.T) {
	ctx := context.Background()
	released := migrationsBefore(t, "DROP TABLE IF EXISTS pull_request_auto_fix_policies")

	path := filepath.Join(t.TempDir(), "previous-release.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	previous := &Store{db: raw}
	for version, migration := range released {
		if err := previous.applyMigration(ctx, version+1, migration); err != nil {
			t.Fatalf("applyMigration(%d): %v", version+1, err)
		}
	}
	var applied int
	if err := raw.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("read applied version: %v", err)
	}
	if applied != len(released) {
		t.Fatalf("applied version = %d, want %d", applied, len(released))
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close previous-release store: %v", err)
	}

	upgraded, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatalf("upgrade a database at the previous released version: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	var final int
	if err := upgraded.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&final); err != nil {
		t.Fatalf("read upgraded version: %v", err)
	}
	if final != len(migrations) {
		t.Fatalf("upgraded version = %d, want %d", final, len(migrations))
	}
	var retiredTableCount int
	if err := upgraded.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('chat_meta','chat_threads','chat_messages','chat_mentions','chat_thread_meta')`,
	).Scan(&retiredTableCount); err != nil {
		t.Fatalf("inspect upgraded chat tables: %v", err)
	}
	if retiredTableCount != 0 {
		t.Fatalf("retired chat table count = %d, want 0", retiredTableCount)
	}
	now := time.Now().UTC()
	if _, err := upgraded.DeferCleanupObligation(ctx, "job-upgraded", "/tmp/managed/upgraded", CleanupReasonUnpublishedCommits, now, now.Add(time.Minute)); err != nil {
		t.Fatalf("widened reason after upgrade: %v", err)
	}
}

func TestCleanupObligationAcceptsUnpublishedCommitsReason(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	obligation, err := store.DeferCleanupObligation(ctx, "job-unpublished", "/tmp/managed/fix-clone", CleanupReasonUnpublishedCommits, now, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("DeferCleanupObligation: %v", err)
	}
	if obligation.Reason != CleanupReasonUnpublishedCommits {
		t.Fatalf("reason = %q, want %q", obligation.Reason, CleanupReasonUnpublishedCommits)
	}
	if obligation.State != "retryable" {
		t.Fatalf("state = %q, want retryable", obligation.State)
	}
}

func TestDeferCleanupObligationKeepsSpecificReasonOverTerminalDeferral(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	path := "/tmp/managed/fix-clone"
	if _, err := store.DeferCleanupObligation(ctx, "job-1", path, CleanupReasonUnpublishedCommits, now, now.Add(time.Minute)); err != nil {
		t.Fatalf("specific deferral: %v", err)
	}
	// The daemon stamps the generic deferral after every unfinished pass.
	obligation, err := store.DeferCleanupObligation(ctx, "job-1", path, CleanupReasonTerminalDeferred, now.Add(time.Minute), now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("generic deferral: %v", err)
	}
	if obligation.Reason != CleanupReasonUnpublishedCommits {
		t.Fatalf("reason = %q, want the specific diagnosis to survive", obligation.Reason)
	}
	if obligation.NextAttemptAt == "" || obligation.State != "retryable" {
		t.Fatalf("obligation = %+v, want a rescheduled retryable row", obligation)
	}
	// A different specific reason must still win.
	obligation, err = store.DeferCleanupObligation(ctx, "job-1", path, CleanupReasonCheckoutLock, now.Add(2*time.Minute), now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("second specific deferral: %v", err)
	}
	if obligation.Reason != CleanupReasonCheckoutLock {
		t.Fatalf("reason = %q, want checkout_lock", obligation.Reason)
	}
}

// #2761: only the non-blocking evidence-capture deferral records a capture
// back-off, other deferrals keep it, and a new lifecycle generation clears it so
// the re-run job's capture is not skipped.
func TestPreservationBackoffIsWrittenOnlyByCaptureDeferral(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateJob(ctx, Job{ID: "job-1", Agent: "w", Type: "review", State: "succeeded", Payload: "{}"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	path := "/tmp/managed/review-seat"
	obligation, err := store.DeferCleanupObligation(ctx, "job-1", path, CleanupReasonTerminalDeferred, now, now.Add(time.Minute))
	if err != nil || obligation.PreservationBackoffUntil != "" {
		t.Fatalf("plain deferral set a capture back-off: %+v %v", obligation, err)
	}
	generation := obligation.LifecycleGeneration
	if wrote, err := store.DeferCleanupObligationForPreservation(ctx, "job-1", path, generation, CleanupReasonUnknown, now, now.Add(time.Hour)); err != nil || !wrote {
		t.Fatalf("capture deferral wrote=%v err=%v", wrote, err)
	}
	obligation, err = store.GetCleanupObligation(ctx, obligation.ResourceID)
	if err != nil || obligation.PreservationBackoffUntil == "" || obligation.PreservationBackoffUntil != obligation.NextAttemptAt {
		t.Fatalf("capture deferral recorded no back-off: %+v %v", obligation, err)
	}
	backoff := obligation.PreservationBackoffUntil
	obligation, err = store.DeferCleanupObligation(ctx, "job-1", path, CleanupReasonTerminalDeferred, now, now.Add(time.Minute))
	if err != nil || obligation.PreservationBackoffUntil != backoff {
		t.Fatalf("a later plain deferral changed the capture back-off: %+v %v", obligation, err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET lifecycle_generation = lifecycle_generation + 1 WHERE id = 'job-1'`); err != nil {
		t.Fatal(err)
	}
	before, err := store.GetCleanupObligation(ctx, obligation.ResourceID)
	if err != nil {
		t.Fatal(err)
	}
	// The job moved on but the row is not refreshed yet: the old generation's
	// capture failure must still write nothing, or the next plain deferral
	// carries its deadline into the new generation.
	if wrote, err := store.DeferCleanupObligationForPreservation(ctx, "job-1", path, generation, CleanupReasonUnknown, now, now.Add(6*time.Hour)); err != nil || wrote {
		t.Fatalf("pre-refresh stale capture deferral wrote=%v err=%v, want no write", wrote, err)
	}
	if after, err := store.GetCleanupObligation(ctx, obligation.ResourceID); err != nil || after.NextAttemptAt != before.NextAttemptAt {
		t.Fatalf("pre-refresh stale capture moved next_attempt_at %q -> %q (%v)", before.NextAttemptAt, after.NextAttemptAt, err)
	}
	obligation, err = store.EnsureCleanupObligation(ctx, "job-1", path, now)
	if err != nil || obligation.PreservationBackoffUntil != "" {
		t.Fatalf("a new lifecycle generation kept the old capture back-off: %+v %v", obligation, err)
	}
	// A capture of the old generation that fails after the retry must not
	// back off the new generation's first capture.
	if wrote, err := store.DeferCleanupObligationForPreservation(ctx, "job-1", path, generation, CleanupReasonUnknown, now, now.Add(time.Hour)); err != nil || wrote {
		t.Fatalf("stale-generation capture deferral wrote=%v err=%v, want no write", wrote, err)
	}
	obligation, err = store.GetCleanupObligation(ctx, obligation.ResourceID)
	if err != nil || obligation.PreservationBackoffUntil != "" {
		t.Fatalf("stale capture backed off the new generation: %+v %v", obligation, err)
	}
}

func TestCleanupObligationTerminalStatesRequireExplicitReopen(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	path := "/tmp/managed/delegation"
	for attempt := 0; attempt < 3; attempt++ {
		if _, err := store.RecordCleanupObligationFailure(ctx, "job-1", path, CleanupReasonUnknown, errors.New("no typed match"), now, now.Add(time.Minute), 3); err != nil {
			t.Fatal(err)
		}
	}
	resourceID := CleanupObligationResourceID("job-1", path)
	obligation, err := store.EnsureCleanupObligation(ctx, "job-1", path, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if obligation.State != CleanupObligationQuarantined || obligation.AttemptCount != 3 {
		t.Fatalf("ensure reopened terminal obligation: %+v", obligation)
	}
	reopened, err := store.ReopenCleanupObligation(ctx, resourceID, now.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if reopened.State != CleanupObligationPending || reopened.AttemptCount != 0 || reopened.Reason != "operator_reopened" {
		t.Fatalf("reopened obligation = %+v", reopened)
	}
	removed, err := store.MarkCleanupObligationRemoved(ctx, "job-1", path, now.Add(3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if removed.State != CleanupObligationRemoved {
		t.Fatalf("removed obligation = %+v", removed)
	}
	if _, err := store.RecordCleanupObligationFailure(ctx, "job-1", path, CleanupReasonUnknown, errors.New("stale failure"), now, now.Add(time.Minute), 3); err != nil {
		t.Fatal(err)
	}
	final, err := store.GetCleanupObligation(ctx, resourceID)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != CleanupObligationRemoved {
		t.Fatalf("stale failure reopened removed obligation: %+v", final)
	}
}
