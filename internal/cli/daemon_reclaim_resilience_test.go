package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	gitutil "github.com/gitmoot/gitmoot/internal/git"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func resetDelegationReclaimAccountingForTest(t *testing.T) {
	t.Helper()
	delegationReclaimAccounting.Lock()
	delegationReclaimAccounting.failures = map[string]delegationReclaimFailure{}
	delegationReclaimAccounting.Unlock()
}

func managedReclaimTestPath(t *testing.T, home, name string) string {
	t.Helper()
	path := filepath.Join(home, config.DirName, "worktrees", "owner--repo", "delegations", name, "pool-isolation")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func managedDelegationReclaimTestPath(t *testing.T, home, parentID, delegationID string) string {
	t.Helper()
	path, err := workflow.DelegationWorktreePath(filepath.Join(home, config.DirName), "owner/repo", parentID, delegationID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func seedReclaimResilienceCandidateForRepo(t *testing.T, store *db.Store, id string, repo string, path string, now time.Time, pendingMarker bool, badRunner bool) {
	t.Helper()
	payload := workflow.JobPayload{
		Repo: repo, WorktreePath: path, ReadOnlyWorktree: true,
		Result: &workflow.AgentResult{Decision: "approved", Summary: "retained terminal result"},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if badRunner {
		var envelope map[string]any
		if err := json.Unmarshal(encoded, &envelope); err != nil {
			t.Fatal(err)
		}
		envelope["exec_backend"] = ""
		encoded, err = json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
	}
	seedCLIJob(t, store, db.Job{
		ID: id, Agent: "reader", Type: "ask", State: string(workflow.JobSucceeded),
		Repo: repo, Payload: string(encoded),
	}, "seed reclaim resilience candidate")
	backdateJobUpdatedAt(t, store.DatabasePath(), id, now.Add(-73*time.Hour))
	if pendingMarker {
		if err := store.AddJobEvent(context.Background(), db.JobEvent{
			JobID: id, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved",
		}); err != nil {
			t.Fatal(err)
		}
	}
}

type selectiveReclaimManager struct {
	gitutil.Client
	removed  []string
	failPath string
	err      error
	calls    int
}

func (m *selectiveReclaimManager) RemoveWorktreeForce(ctx context.Context, path string) error {
	if strings.HasPrefix(filepath.Base(path), ".gitmoot-cleanup-trash-") {
		// The files of a worktree already moved aside (#2524); the move is
		// where removal is observed and failures are injected.
		return m.Client.RemoveWorktreeForce(ctx, path)
	}
	m.calls++
	if filepath.Clean(path) == filepath.Clean(m.failPath) {
		return m.err
	}
	if err := m.Client.RemoveWorktreeForce(ctx, path); err != nil {
		return err
	}
	m.removed = append(m.removed, path)
	return nil
}

// MoveWorktree is how cleanup removes a detached worktree from its path under
// the fence since #2524: record and fail it exactly like a removal.
func (m *selectiveReclaimManager) MoveWorktree(ctx context.Context, from, to string) error {
	m.calls++
	if filepath.Clean(from) == filepath.Clean(m.failPath) {
		return m.err
	}
	if err := m.Client.MoveWorktree(ctx, from, to); err != nil {
		return err
	}
	m.removed = append(m.removed, from)
	return nil
}

func newSelectiveReclaimManager(t *testing.T, paths ...string) (*selectiveReclaimManager, string) {
	t.Helper()
	checkout := createDaemonWorkerGitCheckout(t, "main")
	manager := &selectiveReclaimManager{Client: gitutil.NewHostClient(checkout)}
	for _, path := range paths {
		if err := manager.AddDetachedWorktree(context.Background(), path, "HEAD"); err != nil {
			t.Fatal(err)
		}
	}
	return manager, checkout
}

func reclaimFixtureEngine(worker jobWorker, checkout string, manager workflow.WorktreeManager) workflow.Engine {
	return workflow.Engine{
		Store: worker.Store, Home: worker.workflowHome(),
		DelegationCheckout: checkout, DelegationWorktrees: manager,
		WorktreeLiveness:              func(string) (bool, bool) { return false, true },
		BeforeReadOnlyWorktreeCleanup: askReviewDiffPrecleanupHookForRunner(worker.Store, subprocess.ExecRunner{}),
	}
}

func seedReclaimResilienceCandidate(t *testing.T, store *db.Store, id string, path string, now time.Time, pendingMarker bool, badRunner bool) {
	t.Helper()
	seedReclaimResilienceCandidateForRepo(t, store, id, "owner/repo", path, now, pendingMarker, badRunner)
}

func mutateReclaimCandidateColumn(t *testing.T, store *db.Store, statement string, args ...any) {
	t.Helper()
	raw, err := sql.Open("sqlite", store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(context.Background(), statement, args...); err != nil {
		t.Fatal(err)
	}
}

// TestDelegationReclaimPoisonPillContinues mutation-pins every candidate-local
// failure arm in both reclaim passes. Each subtest orders the poison candidate
// first and proves that the second candidate still reaches real cleanup.
func TestDelegationReclaimPoisonPillContinues(t *testing.T) {
	for _, mode := range []string{"aged", "skipped"} {
		for _, phase := range []string{"get_job", "runner", "reclaim"} {
			t.Run(mode+"/"+phase, func(t *testing.T) {
				resetDelegationReclaimAccountingForTest(t)
				ctx := context.Background()
				home := t.TempDir()
				store := openCLIJobStore(t, home)
				defer store.Close()
				now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
				poisonPath := managedReclaimTestPath(t, home, "a-poison")
				goodPath := managedReclaimTestPath(t, home, "b-good")
				seedReclaimResilienceCandidate(t, store, "a-poison", poisonPath, now, mode == "skipped", phase == "runner")
				seedReclaimResilienceCandidate(t, store, "b-good", goodPath, now, mode == "skipped", false)

				manager, checkout := newSelectiveReclaimManager(t, poisonPath, goodPath)
				if mode == "aged" && phase == "reclaim" {
					manager.failPath = poisonPath
					manager.err = errors.New("poison reclaim failure")
				}
				var output bytes.Buffer
				worker := defaultJobWorker(store, &output, home)
				if phase == "get_job" {
					worker.ReclaimJobLookup = func(ctx context.Context, jobID string) (db.Job, error) {
						if jobID == "a-poison" {
							return db.Job{}, errors.New("injected candidate row scan failure")
						}
						return store.GetJob(ctx, jobID)
					}
				}
				factoryCalls := 0
				worker.WorkflowFactory = func(string) workflow.Engine {
					factoryCalls++
					if mode == "skipped" && phase == "reclaim" && factoryCalls == 1 {
						mutateReclaimCandidateColumn(t, store, `UPDATE jobs SET payload = '{' WHERE id = ?`, "a-poison")
					}
					return reclaimFixtureEngine(worker, checkout, manager)
				}

				cand := newTickCandidates(store)
				var err error
				if mode == "aged" {
					err = reclaimAgedTerminalDelegationWorktrees(ctx, worker, "", "", nil, cand, now, 72*time.Hour)
				} else {
					err = reclaimSkippedDelegationWorktrees(ctx, worker, "", "", nil, cand, now)
				}
				if err != nil {
					t.Fatalf("%s reclaim returned poison error: %v", mode, err)
				}
				if len(manager.removed) != 1 || filepath.Clean(manager.removed[0]) != filepath.Clean(goodPath) {
					t.Fatalf("second candidate was not reclaimed after %s failure: removed=%v", phase, manager.removed)
				}
				if _, err := os.Stat(goodPath); !os.IsNotExist(err) {
					t.Fatalf("second resource was not physically removed: %v", err)
				}
				outcome, err := store.GetCleanupObligation(ctx, db.CleanupObligationResourceID("b-good", goodPath))
				if err != nil || outcome.State != db.CleanupObligationRemoved {
					t.Fatalf("second resource completion was not durable: %+v %v", outcome, err)
				}
				failure, err := store.GetCleanupObligation(ctx, db.CleanupObligationResourceID("a-poison", poisonPath))
				if err != nil || failure.AttemptCount != 1 {
					t.Fatalf("poison failure was not accounted: %+v %v", failure, err)
				}
			})
		}
	}
}

func TestDelegationReclaimRepeatedFailureStopsRelogging(t *testing.T) {
	resetDelegationReclaimAccountingForTest(t)
	path := filepath.Join(t.TempDir(), "a-poison")
	var output bytes.Buffer
	for attempt := 0; attempt < delegationReclaimFailureLogLimit+2; attempt++ {
		logDelegationReclaimFailure(&output, "aged", "reclaim", "a-poison", path, errors.New("persistent poison"))
	}
	if got := strings.Count(output.String(), "phase=reclaim"); got != delegationReclaimFailureLogLimit {
		t.Fatalf("failure log count = %d, want %d before suppression:\n%s", got, delegationReclaimFailureLogLimit, output.String())
	}
	if !strings.Contains(output.String(), "further identical-path failures are suppressed") {
		t.Fatalf("missing suppression notice: %s", output.String())
	}
	delegationReclaimAccounting.Lock()
	count := delegationReclaimAccounting.failures[filepath.Clean(path)].count
	delegationReclaimAccounting.Unlock()
	if count != delegationReclaimFailureLogLimit+2 {
		t.Fatalf("recorded path failure count = %d, want %d", count, delegationReclaimFailureLogLimit+2)
	}
}

func TestTerminalTaskReclaimRepeatedFailureStopsRelogging(t *testing.T) {
	resetDelegationReclaimAccountingForTest(t)
	path := filepath.Join(t.TempDir(), "task-poison")
	var output bytes.Buffer
	for range delegationReclaimFailureLogLimit + 2 {
		logTaskWorktreeReclaimFailure(&output, "task-poison", path, errors.New("persistent poison"))
	}
	if got := strings.Count(output.String(), "terminal task worktree reclaim failed"); got != delegationReclaimFailureLogLimit {
		t.Fatalf("failure log count = %d, want %d before suppression:\n%s", got, delegationReclaimFailureLogLimit, output.String())
	}
	if !strings.Contains(output.String(), "further identical-path failures are suppressed") {
		t.Fatalf("missing suppression notice: %s", output.String())
	}
}

func TestTerminalTaskRetentionStopsReloggingAndNamesMalformedOwner(t *testing.T) {
	resetDelegationReclaimAccountingForTest(t)
	path := filepath.Join(t.TempDir(), "task-retained")
	var output bytes.Buffer
	for range delegationReclaimFailureLogLimit + 2 {
		logTaskWorktreeRetention(&output, "task-retained", path, workflow.TaskWorktreeReclaimActiveOwner, "malformed-active")
	}
	if got := strings.Count(output.String(), "terminal task worktree retained"); got != delegationReclaimFailureLogLimit {
		t.Fatalf("retention log count = %d, want %d before suppression:\n%s", got, delegationReclaimFailureLogLimit, output.String())
	}
	if !strings.Contains(output.String(), "malformed_non_final_job=malformed-active") {
		t.Fatalf("retention log omitted malformed owner: %s", output.String())
	}
	if !strings.Contains(output.String(), "further identical retention messages are suppressed") {
		t.Fatalf("missing retention suppression notice: %s", output.String())
	}
}

func TestDelegationReclaimStoreFailureStillAborts(t *testing.T) {
	resetDelegationReclaimAccountingForTest(t)
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	seedReclaimResilienceCandidate(t, store, "a-candidate", t.TempDir(), now, false, false)
	cand := newTickCandidates(store)
	if _, err := cand.agedDelegationReclaimCandidates(ctx, now.Add(-72*time.Hour), ""); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	worker := defaultJobWorker(store, io.Discard, home)
	err := reclaimAgedTerminalDelegationWorktrees(ctx, worker, "", "", nil, cand, now, 72*time.Hour)
	if err == nil || !strings.Contains(err.Error(), "path lookup also failed") {
		t.Fatalf("store-wide failure = %v, want fatal path-lookup distinction", err)
	}
}

func TestAgedDelegationReclaimDestinationRemovesSecondDirectory(t *testing.T) {
	resetDelegationReclaimAccountingForTest(t)
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	defer store.Close()
	checkout := createDaemonWorkerGitCheckout(t, "main")
	client := gitutil.NewHostClient(checkout)
	firstPath := managedReclaimTestPath(t, home, "a-poison")
	secondPath := managedReclaimTestPath(t, home, "b-good")
	for _, path := range []string{firstPath, secondPath} {
		if err := client.AddDetachedWorktree(ctx, path, "HEAD"); err != nil {
			t.Fatalf("add detached worktree %s: %v", path, err)
		}
	}
	now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	seedReclaimResilienceCandidate(t, store, "a-poison", firstPath, now, false, false)
	seedReclaimResilienceCandidate(t, store, "b-good", secondPath, now, false, false)
	worker := defaultJobWorker(store, io.Discard, home)
	worker.WorkflowFactory = func(string) workflow.Engine {
		return reclaimFixtureEngine(worker, checkout, &selectiveReclaimManager{
			Client: client, failPath: firstPath, err: errors.New("injected unreclaimable first destination"),
		})
	}
	if err := reclaimAgedTerminalDelegationWorktrees(ctx, worker, "", "", nil, newTickCandidates(store), now, 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(firstPath); err != nil {
		t.Fatalf("unreclaimable first directory unexpectedly changed: %v", err)
	}
	if _, err := os.Stat(secondPath); !os.IsNotExist(err) {
		t.Fatalf("second directory still exists after destination reclaim: %v", err)
	}
}

// TestDelegationCleanupUnknownFailureQuarantinesAndSurvivesRestart is the
// durable-budget guard for #1572. Mutant killed: raising or removing
// delegationCleanupRetryBudget leaves the obligation retryable after the third
// unclassified failure, so it remains selectable and this test fails.
func TestDelegationCleanupUnknownFailureQuarantinesAndSurvivesRestart(t *testing.T) {
	const wantBudget = 3
	resetDelegationReclaimAccountingForTest(t)
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	dbPath := store.DatabasePath()
	path := managedReclaimTestPath(t, home, "unknown-poison")
	realNow := time.Now().UTC()
	seedReclaimResilienceCandidate(t, store, "unknown-poison", path, realNow, false, false)
	manager, checkout := newSelectiveReclaimManager(t, path)
	manager.failPath = path
	const secret = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	manager.err = errors.New("unclassified git worktree refusal: " + secret)
	worker := defaultJobWorker(store, io.Discard, home)
	worker.WorkflowFactory = func(string) workflow.Engine {
		return reclaimFixtureEngine(worker, checkout, manager)
	}

	// Keep each persisted next_attempt_at behind wall clock time while advancing
	// the logical attempt time. This exercises the production due-query without a
	// sleep or a test-only selector.
	for attempt := range wantBudget {
		now := realNow.Add(-10*time.Minute + time.Duration(attempt)*2*time.Minute)
		if err := reclaimAgedTerminalDelegationWorktrees(ctx, worker, "", "", nil, newTickCandidates(store), now, 72*time.Hour); err != nil {
			t.Fatalf("attempt %d: %v", attempt+1, err)
		}
	}

	resourceID := db.CleanupObligationResourceID("unknown-poison", path)
	obligation, err := store.GetCleanupObligation(ctx, resourceID)
	if err != nil {
		t.Fatal(err)
	}
	if obligation.State != db.CleanupObligationQuarantined || obligation.Reason != "unknown" || obligation.AttemptCount != wantBudget {
		t.Fatalf("obligation = %+v, want unknown quarantine at budget %d", obligation, wantBudget)
	}
	if strings.Contains(obligation.LastError, secret) || !strings.Contains(obligation.LastError, "[REDACTED]") {
		t.Fatalf("quarantined diagnostic exposed a credential: %q", obligation.LastError)
	}
	if ids, err := reclaimCandidateIDs(store.AgedDelegationReclaimCandidates(ctx, realNow.Add(-72*time.Hour))); err != nil {
		t.Fatal(err)
	} else if slices.Contains(ids, "unknown-poison") {
		t.Fatalf("quarantined job remained selectable: %v", ids)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = db.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer store.Close()
	worker.Store = store
	obligation, err = store.GetCleanupObligation(ctx, resourceID)
	if err != nil {
		t.Fatal(err)
	}
	if obligation.State != db.CleanupObligationQuarantined || obligation.AttemptCount != wantBudget {
		t.Fatalf("restarted obligation = %+v", obligation)
	}
	if manager.calls != wantBudget {
		t.Fatalf("cleanup calls = %d, want budget %d", manager.calls, wantBudget)
	}
	before := manager.calls
	if err := reclaimAgedTerminalDelegationWorktrees(ctx, worker, "", "", nil, newTickCandidates(store), realNow, 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	if manager.calls != before {
		t.Fatalf("quarantined cleanup retried after restart: before=%d after=%d", before, manager.calls)
	}
}

func TestDelegationCleanupSkippedFailureConsumesBudget(t *testing.T) {
	const wantBudget = 3
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	defer store.Close()
	path := managedReclaimTestPath(t, home, "skipped-poison")
	realNow := time.Now().UTC()
	seedReclaimResilienceCandidate(t, store, "skipped-poison", path, realNow, true, false)
	manager, checkout := newSelectiveReclaimManager(t, path)
	manager.failPath, manager.err = path, errors.New("unclassified skipped cleanup refusal")
	worker := defaultJobWorker(store, io.Discard, home)
	worker.WorkflowFactory = func(string) workflow.Engine {
		return reclaimFixtureEngine(worker, checkout, manager)
	}
	for attempt := range wantBudget {
		now := realNow.Add(-10*time.Minute + time.Duration(attempt)*2*time.Minute)
		if err := reclaimSkippedDelegationWorktrees(ctx, worker, "", "", nil, newTickCandidates(store), now); err != nil {
			t.Fatal(err)
		}
	}
	obligation, err := store.GetCleanupObligation(ctx, db.CleanupObligationResourceID("skipped-poison", path))
	if err != nil {
		t.Fatal(err)
	}
	if obligation.State != db.CleanupObligationQuarantined || obligation.AttemptCount != wantBudget || manager.calls != wantBudget {
		t.Fatalf("skipped cleanup obligation=%+v calls=%d", obligation, manager.calls)
	}
}

func TestDelegationCleanupRefusesUncontainedTarget(t *testing.T) {
	resetDelegationReclaimAccountingForTest(t)
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	defer store.Close()
	path := t.TempDir()
	realNow := time.Now().UTC()
	seedReclaimResilienceCandidate(t, store, "unsafe-target", path, realNow, false, false)
	manager, checkout := newSelectiveReclaimManager(t, path)
	worker := defaultJobWorker(store, io.Discard, home)
	worker.WorkflowFactory = func(string) workflow.Engine {
		return reclaimFixtureEngine(worker, checkout, manager)
	}
	for attempt := range delegationCleanupRetryBudget {
		now := realNow.Add(-10*time.Minute + time.Duration(attempt)*2*time.Minute)
		if err := reclaimAgedTerminalDelegationWorktrees(ctx, worker, "", "", nil, newTickCandidates(store), now, 72*time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if manager.calls != 0 {
		t.Fatalf("uncontained target reached remover %d times", manager.calls)
	}
	obligation, err := store.GetCleanupObligation(ctx, db.CleanupObligationResourceID("unsafe-target", path))
	if err != nil {
		t.Fatal(err)
	}
	if obligation.State != db.CleanupObligationQuarantined || obligation.Reason != "identity_or_containment" {
		t.Fatalf("unsafe obligation = %+v", obligation)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("uncontained target was changed: %v", err)
	}
}

// #2375: an outage of the configured [worktrees] mount defers cleanup of worktrees under it
// instead of spending the identity budget, so a mount blip never quarantines them; once the
// root is usable again the same worktree is reclaimed.
func TestDelegationCleanupDefersWhileWorktreeRootUnavailable(t *testing.T) {
	resetDelegationReclaimAccountingForTest(t)
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	defer store.Close()
	paths := config.PathsForHome(home)
	box := t.TempDir()
	root := filepath.Join(box, "worktrees")
	path := filepath.Join(root, "owner--repo", "delegations", "outage", "pool-isolation")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	base, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	setWorktrees := func(section string) {
		t.Helper()
		if err := os.WriteFile(paths.ConfigFile, append(append([]byte{}, base...), []byte("\n[worktrees]\n"+section)...), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// box is not a mount point, so the mount preflight fails exactly as for a stopped mount.
	setWorktrees(fmt.Sprintf("root = %q\nmount_point = %q\nmount_source = \"user@host:share\"\nmount_fstype = \"fuse.sshfs\"\n", root, box))
	realNow := time.Now().UTC()
	seedReclaimResilienceCandidate(t, store, "outage", path, realNow, false, false)
	manager, checkout := newSelectiveReclaimManager(t, path)
	worker := defaultJobWorker(store, io.Discard, home)
	worker.WorkflowFactory = func(string) workflow.Engine {
		return reclaimFixtureEngine(worker, checkout, manager)
	}
	resourceID := db.CleanupObligationResourceID("outage", path)
	for attempt := 0; attempt <= delegationCleanupRetryBudget; attempt++ {
		now := realNow.Add(-20*time.Minute + time.Duration(attempt)*2*time.Minute)
		if err := reclaimAgedTerminalDelegationWorktrees(ctx, worker, "", "", nil, newTickCandidates(store), now, 72*time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	obligation, err := store.GetCleanupObligation(ctx, resourceID)
	if err != nil {
		t.Fatal(err)
	}
	if manager.calls != 0 || obligation.State == db.CleanupObligationQuarantined || obligation.AttemptCount != 0 {
		t.Fatalf("mount outage spent the cleanup budget: calls=%d obligation=%+v", manager.calls, obligation)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("worktree changed during the outage: %v", err)
	}
	// The root is usable again (here: no mount keys); the deferred obligation is reclaimed.
	setWorktrees(fmt.Sprintf("root = %q\n", root))
	if err := reclaimAgedTerminalDelegationWorktrees(ctx, worker, "", "", nil, newTickCandidates(store), realNow.Add(2*time.Minute), 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	if len(manager.removed) != 1 || filepath.Clean(manager.removed[0]) != filepath.Clean(path) {
		t.Fatalf("worktree not reclaimed after the root came back: removed=%v", manager.removed)
	}
	if outcome, err := store.GetCleanupObligation(ctx, resourceID); err != nil || outcome.State != db.CleanupObligationRemoved {
		t.Fatalf("obligation after recovery = %+v %v", outcome, err)
	}
}

// #2763: after [worktrees] root moves, a worktree under the old root, listed as a
// [[worktrees.retired]] root, is still reclaimed; while that retired root fails its own
// preflight, cleanup defers instead of quarantining it as unmanaged.
func TestDelegationCleanupReclaimsUnderRetiredWorktreeRoot(t *testing.T) {
	resetDelegationReclaimAccountingForTest(t)
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	defer store.Close()
	paths := config.PathsForHome(home)
	box := t.TempDir()
	old := filepath.Join(box, "worktrees")
	current := filepath.Join(t.TempDir(), "worktrees")
	path := filepath.Join(old, "owner--repo", "delegations", "moved", "pool-isolation")
	for _, dir := range []string{filepath.Dir(path), current} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	base, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	setRetired := func(entry string) {
		t.Helper()
		section := fmt.Sprintf("\n[worktrees]\nroot = %q\n\n[[worktrees.retired]]\n%s", current, entry)
		if err := os.WriteFile(paths.ConfigFile, append(append([]byte{}, base...), []byte(section)...), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// box is not a mount point, so the retired root's mount preflight fails as for a stopped mount.
	setRetired(fmt.Sprintf("root = %q\nmount_point = %q\nmount_source = \"user@host:share\"\nmount_fstype = \"fuse.sshfs\"\n", old, box))
	realNow := time.Now().UTC()
	seedReclaimResilienceCandidate(t, store, "moved", path, realNow, false, false)
	manager, checkout := newSelectiveReclaimManager(t, path)
	worker := defaultJobWorker(store, io.Discard, home)
	worker.WorkflowFactory = func(string) workflow.Engine {
		return reclaimFixtureEngine(worker, checkout, manager)
	}
	resourceID := db.CleanupObligationResourceID("moved", path)
	for attempt := 0; attempt <= delegationCleanupRetryBudget; attempt++ {
		now := realNow.Add(-20*time.Minute + time.Duration(attempt)*2*time.Minute)
		if err := reclaimAgedTerminalDelegationWorktrees(ctx, worker, "", "", nil, newTickCandidates(store), now, 72*time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	obligation, err := store.GetCleanupObligation(ctx, resourceID)
	if err != nil {
		t.Fatal(err)
	}
	if manager.calls != 0 || obligation.State == db.CleanupObligationQuarantined || obligation.AttemptCount != 0 {
		t.Fatalf("unavailable retired root spent the cleanup budget: calls=%d obligation=%+v", manager.calls, obligation)
	}
	// The retired root is usable (here: no mount keys); the worktree under it is reclaimed.
	setRetired(fmt.Sprintf("root = %q\n", old))
	if err := reclaimAgedTerminalDelegationWorktrees(ctx, worker, "", "", nil, newTickCandidates(store), realNow.Add(2*time.Minute), 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	if len(manager.removed) != 1 || filepath.Clean(manager.removed[0]) != filepath.Clean(path) {
		t.Fatalf("worktree under the retired root not reclaimed: removed=%v", manager.removed)
	}
	if outcome, err := store.GetCleanupObligation(ctx, resourceID); err != nil || outcome.State != db.CleanupObligationRemoved {
		t.Fatalf("obligation after reclaim = %+v %v", outcome, err)
	}
}

// TestDelegationCleanupAccountingFailureFailsClosed kills the mutant that logs
// a cleanup-obligation persistence failure and reports a candidate-local skip.
func TestDelegationCleanupAccountingFailureFailsClosed(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	defer store.Close()
	path := managedReclaimTestPath(t, home, "accounting-failure")
	payload := workflow.JobPayload{Repo: "other/repo", WorktreePath: path, ReadOnlyWorktree: true}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	job := db.Job{ID: "accounting-failure", Type: "ask", Payload: string(encoded)}
	raw, err := sql.Open("sqlite", store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`
CREATE TRIGGER fail_cleanup_obligation_accounting
BEFORE UPDATE ON cleanup_obligations
BEGIN
  SELECT RAISE(ABORT, 'injected cleanup accounting failure');
END;`); err != nil {
		t.Fatal(err)
	}
	worker := defaultJobWorker(store, io.Discard, home)
	if _, _, err := prepareDelegationCleanup(ctx, worker, "aged", job, path, time.Now().UTC()); err == nil || !strings.Contains(err.Error(), "injected cleanup accounting failure") {
		t.Fatalf("prepareDelegationCleanup error = %v, want persisted accounting failure", err)
	}
}

func TestDelegationCleanupSkipsDegeneratePathBeforeObligation(t *testing.T) {
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	defer store.Close()
	job := db.Job{ID: "degenerate-cleanup", Type: "implement"}
	worker := defaultJobWorker(store, io.Discard, home)
	now := time.Now().UTC()

	obligation, ok, err := prepareDelegationCleanup(
		context.Background(), worker, "aged", job, ".", now)
	if err != nil {
		t.Fatalf("degenerate path became a reclaim-pass failure: %v", err)
	}
	if ok || obligation.ResourceID != "" {
		t.Fatalf("degenerate path created a cleanup obligation: ok=%v obligation=%+v", ok, obligation)
	}
	if err := deferDelegationCleanupSkip(
		context.Background(), worker, job.ID, ".", db.CleanupReasonTerminalDeferred, now); err != nil {
		t.Fatalf("filtered degenerate path became a cleanup deferral failure: %v", err)
	}
}

func TestAgedWorktreeReclaimFailureDoesNotBlockDispatch(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)

	checkout := createDaemonWorkerGitCheckout(t, "main")
	seedDaemonWorkerRepo(t, store, "owner/repo", checkout)
	seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "unused", []string{"ask"}, "owner/repo")

	now := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	worktreePath := managedReclaimTestPath(t, home, "aged-terminal")
	client := gitutil.NewHostClient(checkout)
	if err := client.AddDetachedWorktree(ctx, worktreePath, "HEAD"); err != nil {
		t.Fatal(err)
	}
	seedCLIJob(t, store, db.Job{
		ID: "aged-terminal", Agent: "reader", Type: "ask", State: string(workflow.JobSucceeded),
		Repo: "owner/repo",
		Payload: mustJobPayload(t, workflow.JobPayload{
			Repo: "owner/repo", WorktreePath: worktreePath, ReadOnlyWorktree: true,
			Result: &workflow.AgentResult{Decision: "approved", Summary: "retained terminal result"},
		}),
	}, "seed aged terminal delegation")
	backdateJobUpdatedAt(t, store.DatabasePath(), "aged-terminal", now.Add(-73*time.Hour))

	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: "queued-after-reclaim", Agent: "audit", Action: "ask",
		Repo: "owner/repo", Branch: "main", PullRequest: 1,
	})

	var stdout bytes.Buffer
	worker := defaultJobWorker(store, &stdout, home)
	worker.CheckoutValidator = func(context.Context, db.Job, workflow.JobPayload, runtime.Agent) (string, error) {
		return checkout, nil
	}
	adapter := newWedgeBlockingAdapter("queued-after-reclaim")
	worker.AdapterFactory = func(runtime.Agent, string) (workflow.DeliveryAdapter, error) {
		return adapter, nil
	}
	reclaimErr := errors.New("injected aged worktree reclaim failure")
	manager := &selectiveReclaimManager{Client: client, failPath: worktreePath, err: reclaimErr}
	baseWorkflowFactory := worker.defaultWorkflow
	worker.WorkflowFactory = func(parentCheckout string) workflow.Engine {
		engine := baseWorkflowFactory(parentCheckout)
		engine.DelegationCheckout = checkout
		engine.DelegationWorktrees = manager
		engine.WorktreeLiveness = func(string) (bool, bool) { return false, true }
		return engine
	}

	tracker := newInflightJobTracker(ctx)
	t.Cleanup(func() {
		close(adapter.release)
		tracker.drain(os.Stderr, 5*time.Second)
		if err := store.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
	})
	if err := runDaemonWorkerTickTracked(ctx, store, worker, 1, false, "owner/repo", "", &stdout, now, tracker, nil); err != nil {
		t.Fatalf("runDaemonWorkerTickTracked returned reclaim error before dispatch: %v", err)
	}
	if !waitForCondition(t, 5*time.Second, adapter.stillBlocked) {
		t.Fatalf("queued job was not admitted after reclaim failure; deliveries=%v log=%q", adapter.deliveredJobs(), stdout.String())
	}
	if !strings.Contains(stdout.String(), reclaimErr.Error()) {
		t.Fatalf("reclaim failure was not logged: %q", stdout.String())
	}
	if tracker.worktreeReclaimDue(now.Add(worktreeReclaimInterval - time.Nanosecond)) {
		t.Fatal("failed reclaim remained immediately due; want bounded retry cadence")
	}
	if !tracker.worktreeReclaimDue(now.Add(worktreeReclaimInterval)) {
		t.Fatal("failed reclaim was not eligible at the next bounded cadence")
	}
}

func TestForceRemoveWorktreeUsesOwningCheckout(t *testing.T) {
	ctx := context.Background()
	owner := createDaemonWorkerGitCheckout(t, "main")
	unrelated := createDaemonWorkerGitCheckout(t, "main")
	worktreePath := filepath.Join(t.TempDir(), "foreign-owner")
	if err := (gitutil.NewHostClient(owner)).AddDetachedWorktree(ctx, worktreePath, "HEAD"); err != nil {
		t.Fatalf("create owner worktree: %v", err)
	}

	cmd := exec.CommandContext(ctx, "git", "worktree", "remove", "--force", worktreePath)
	cmd.Dir = unrelated
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(strings.ToLower(string(output)), "is not a working tree") {
		t.Fatalf("unrelated-checkout control arm err=%v output=%q, want not-a-working-tree failure", err, output)
	}

	if err := (gitutil.NewHostClient(unrelated)).RemoveWorktreeForce(ctx, worktreePath); err != nil {
		t.Fatalf("force remove through owning checkout: %v", err)
	}
	if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
		t.Fatalf("foreign-owned worktree remains after recovery: stat err=%v", err)
	}
}

func TestReclaimTerminalTaskWorktreesRemovesCleanDismissedTask(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
	})
	checkout := createDaemonWorkerGitCheckout(t, "main")
	seedDaemonWorkerRepo(t, store, "owner/repo", checkout)
	worker := defaultJobWorker(store, io.Discard, home)
	livenessCalls := 0
	baseWorkflowFactory := worker.defaultWorkflow
	worker.WorkflowFactory = func(checkout string) workflow.Engine {
		engine := baseWorkflowFactory(checkout)
		engine.WorktreeLiveness = func(string) (bool, bool) {
			livenessCalls++
			return false, true
		}
		return engine
	}
	path, err := workflow.TaskWorktreePath(worker.workflowHome(), "owner/repo", "adhoc-finished")
	if err != nil {
		t.Fatalf("TaskWorktreePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll worktree parent: %v", err)
	}
	if err := (gitutil.NewHostClient(checkout)).AddWorktree(ctx, "adhoc-finished", path, "HEAD"); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "adhoc-finished",
		RepoFullName: "owner/repo",
		State:        string(workflow.TaskDismissed),
		Branch:       "adhoc-finished",
		WorktreePath: path,
	}); err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}

	if err := reclaimTerminalTaskWorktrees(ctx, worker, "owner/repo", "root-job", nil, newTickCandidates(store), io.Discard); err != nil {
		t.Fatalf("session-scoped reclaimTerminalTaskWorktrees: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("session-scoped daemon removed terminal task worktree: %v", err)
	}
	if livenessCalls != 0 {
		t.Fatalf("session-scoped daemon ran %d task worktree liveness checks, want 0", livenessCalls)
	}
	if err := reclaimTerminalTaskWorktrees(ctx, worker, "owner/repo", "", nil, newTickCandidates(store), io.Discard); err != nil {
		t.Fatalf("reclaimTerminalTaskWorktrees: %v", err)
	}
	if livenessCalls != 2 {
		t.Fatalf("worktree liveness checks = %d, want 2", livenessCalls)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("terminal task worktree remains: stat err=%v", err)
	}
	task, err := store.GetTask(ctx, "adhoc-finished")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.WorktreePath != "" || task.Branch != "adhoc-finished" {
		t.Fatalf("task after reclaim = %+v, want empty path and preserved branch", task)
	}
}

// The candidate list is host-wide, so every repo's pass walks all of it. A pass
// that completes for a small repo must not reset a large repo's rotation window,
// which is what a single shared resume marker did: repo A's tail never ran.
func TestTerminalTaskWorktreeReclaimResumeIsPerRepo(t *testing.T) {
	t.Cleanup(func() {
		setTerminalTaskWorktreeReclaimResume("owner/big", "")
		setTerminalTaskWorktreeReclaimResume("owner/small", "")
	})
	ids := []string{"a01", "a02", "a03", "b01"}

	setTerminalTaskWorktreeReclaimResume("owner/big", "a03")
	// The small repo's pass walks the whole list and completes, clearing only its
	// own marker.
	setTerminalTaskWorktreeReclaimResume("owner/small", "")

	rotated := rotateTerminalTaskWorktreeCandidates("owner/big", ids)
	if len(rotated) == 0 || rotated[0] != "a03" {
		t.Fatalf("big repo window = %v, want it to resume at a03", rotated)
	}
	if got := rotateTerminalTaskWorktreeCandidates("owner/small", ids); got[0] != "a01" {
		t.Fatalf("small repo window = %v, want it to start at a01", got)
	}
	// A completed pass for the big repo clears its own marker and starts over.
	setTerminalTaskWorktreeReclaimResume("owner/big", "")
	if got := rotateTerminalTaskWorktreeCandidates("owner/big", ids); got[0] != "a01" {
		t.Fatalf("big repo window after completion = %v, want it to start at a01", got)
	}
}

// A repo's reclaim is not starved by another repo's backlog of candidates.
func TestSkippedReclaimPersistsFairnessPastFilteredHostWindow(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	defer store.Close()
	worker := defaultJobWorker(store, io.Discard, home)
	now := time.Now().UTC()

	for i := 0; i < 256; i++ {
		id := fmt.Sprintf("a-disabled-%03d", i)
		path, err := workflow.DelegationWorktreePath(worker.workflowHome(), "owner/disabled", "parent", id, 0)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(workflow.JobPayload{
			Repo: "owner/disabled", DelegationID: id, WorktreePath: path, ReadOnlyWorktree: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		seedCLIJob(t, store, db.Job{
			ID: id, Agent: "reader", Type: "ask", State: string(workflow.JobFailed),
			Repo: "owner/disabled", ParentJobID: "parent", DelegationID: id, Payload: string(payload),
		}, "seed filtered reclaim candidate")
		if err := store.AddJobEvent(ctx, db.JobEvent{
			JobID: id, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved",
		}); err != nil {
			t.Fatal(err)
		}
	}
	targetID := "z-target"
	targetPath, err := workflow.DelegationWorktreePath(worker.workflowHome(), "owner/target", "parent", targetID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(targetPath, 0o755); err != nil {
		t.Fatal(err)
	}
	targetPayload, err := json.Marshal(workflow.JobPayload{
		Repo: "owner/target", DelegationID: targetID, WorktreePath: targetPath, ReadOnlyWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	seedCLIJob(t, store, db.Job{
		ID: targetID, Agent: "reader", Type: "ask", State: string(workflow.JobFailed),
		Repo: "owner/target", ParentJobID: "parent", DelegationID: targetID, Payload: string(targetPayload),
	}, "seed target reclaim candidate")
	if err := store.AddJobEvent(ctx, db.JobEvent{
		JobID: targetID, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved",
	}); err != nil {
		t.Fatal(err)
	}
	manager := &fakeReclaimWorktreeManager{branches: map[string]bool{}}
	worker.WorkflowFactory = func(string) workflow.Engine {
		return workflow.Engine{
			Store: store, Home: worker.workflowHome(), DelegationCheckout: t.TempDir(), DelegationWorktrees: manager,
		}
	}

	// Candidate windows are per repository (#2517): the 256 rows of another
	// repo can no longer hide the target, so its own repo's first pass
	// reaches it, without any other repo's row being touched to make room.
	if err := reclaimSkippedDelegationWorktrees(ctx, worker, "owner/target", "", nil, newTickCandidates(store), now); err != nil {
		t.Fatalf("first reclaim pass: %v", err)
	}
	obligations, err := store.ListCleanupObligations(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	reached := false
	for _, obligation := range obligations {
		if obligation.OwnerJobID != targetID {
			t.Fatalf("the target repo's pass touched another repo's row %s", obligation.OwnerJobID)
		}
		reached = true
	}
	if !reached {
		t.Fatal("the target repo's first pass did not reach its own row behind another repo's 256 rows")
	}
}

// Lock contention is not failure. Counting it spends the three-attempt retry
// budget and quarantines an obligation that would have succeeded once the lock
// cleared, so a contended pass must DEFER instead of recording a failure.
func TestDeferDelegationCleanupContentionKeepsRetryBudget(t *testing.T) {
	for _, mode := range []string{"aged", "skipped"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			home := t.TempDir()
			store := openCLIJobStore(t, home)
			t.Cleanup(func() { _ = store.Close() })
			const jobID = "job-contended"
			path := managedReclaimTestPath(t, home, jobID)
			realNow := time.Now().UTC()
			logicalNow := realNow.Add(-10 * time.Minute)
			seedReclaimResilienceCandidate(t, store, jobID, path, realNow, mode == "skipped", false)
			manager, checkout := newSelectiveReclaimManager(t, path)
			worker := defaultJobWorker(store, io.Discard, home)
			worker.WorkflowFactory = func(string) workflow.Engine {
				engine := reclaimFixtureEngine(worker, checkout, manager)
				// Keep retry scheduling and lock contention wait deterministic
				// without sleeping for 2 minutes per subtest.
				engine.Now = func() time.Time { return logicalNow }
				engine.CheckoutLockWait = 20 * time.Millisecond
				return engine
			}
			resourceID := db.CleanupObligationResourceID(jobID, path)
			mutateReclaimCandidateColumn(t, store,
				`UPDATE cleanup_obligations SET next_attempt_at = ? WHERE resource_id = ?`,
				logicalNow.Format(time.RFC3339Nano), resourceID)
			lock := db.ResourceLock{
				ResourceKey: "checkout-mutation:" + filepath.Clean(checkout),
				OwnerJobID:  "other-mutator", OwnerToken: "held-checkout",
				ExpiresAt: realNow.Add(30 * time.Minute).Format(time.RFC3339Nano),
			}
			acquired, err := store.AcquireResourceLock(ctx, lock, realNow)
			if err != nil || !acquired {
				t.Fatalf("could not establish real checkout contention: acquired=%v err=%v", acquired, err)
			}
			reclaim := func() error {
				if mode == "aged" {
					return reclaimAgedTerminalDelegationWorktrees(ctx, worker, "", "", nil, newTickCandidates(store), logicalNow, 72*time.Hour)
				}
				return reclaimSkippedDelegationWorktrees(ctx, worker, "", "", nil, newTickCandidates(store), logicalNow)
			}
			if err := reclaim(); err != nil {
				t.Fatal(err)
			}
			obligation, err := store.GetCleanupObligation(ctx, resourceID)
			if err != nil || obligation.State != db.CleanupObligationRetryable ||
				obligation.AttemptCount != 0 || obligation.Reason != db.CleanupReasonCheckoutLock {
				t.Fatalf("contended scheduler spent the failure budget: %+v %v", obligation, err)
			}
			if manager.calls != 0 {
				t.Fatal("contended scheduler reached physical removal")
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("contended resource changed: %v", err)
			}
			released, err := store.ReleaseResourceLock(ctx, lock.ResourceKey, lock.OwnerJobID, lock.OwnerToken)
			if err != nil || !released {
				t.Fatalf("release checkout contention: released=%v err=%v", released, err)
			}
			logicalNow = realNow
			if err := reclaim(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("eligible resource was not reclaimed after the lock cleared: %v", err)
			}
			obligation, err = store.GetCleanupObligation(ctx, resourceID)
			if err != nil || obligation.State != db.CleanupObligationRemoved || obligation.AttemptCount != 0 {
				t.Fatalf("post-contention cleanup did not complete durably: %+v %v", obligation, err)
			}
		})
	}
}

func TestReclaimTerminalTaskWorktreesNamesMalformedGlobalPin(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
	})
	checkout := createDaemonWorkerGitCheckout(t, "main")
	seedDaemonWorkerRepo(t, store, "owner/repo", checkout)
	worker := defaultJobWorker(store, io.Discard, home)
	path, err := workflow.TaskWorktreePath(worker.workflowHome(), "owner/repo", "globally-pinned")
	if err != nil {
		t.Fatalf("TaskWorktreePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll worktree parent: %v", err)
	}
	if err := (gitutil.NewHostClient(checkout)).AddWorktree(ctx, "globally-pinned", path, "HEAD"); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "globally-pinned",
		RepoFullName: "owner/repo",
		State:        string(workflow.TaskDismissed),
		Branch:       "globally-pinned",
		WorktreePath: path,
	}); err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID: "malformed-global-pin", Agent: "agent", Type: "implement", State: "queued", Payload: `not json`,
	}, db.JobEvent{Kind: "queued", Message: "seed"}); err != nil {
		t.Fatalf("CreateJobWithEvent malformed global pin: %v", err)
	}

	var output bytes.Buffer
	if err := reclaimTerminalTaskWorktrees(ctx, worker, "owner/repo", "", nil, newTickCandidates(store), &output); err != nil {
		t.Fatalf("reclaimTerminalTaskWorktrees: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("globally pinned worktree was removed: %v", err)
	}
	if !strings.Contains(output.String(), "classification=active_owner") ||
		!strings.Contains(output.String(), "malformed_non_final_job=malformed-global-pin") {
		t.Fatalf("malformed global pin was not explained: %s", output.String())
	}
}

func TestTerminalTaskReclaimMemoizesMalformedOwnerAcrossRepos(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
	})
	if err := store.UpsertTask(ctx, db.Task{
		ID: "cross-repo-candidate", RepoFullName: "owner/other", State: string(workflow.TaskDismissed), WorktreePath: "/worktrees/cross-repo-candidate",
	}); err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID: "cross-repo-malformed", Agent: "agent", Type: "implement", State: "queued", Payload: `not json`,
	}, db.JobEvent{Kind: "queued", Message: "seed"}); err != nil {
		t.Fatalf("CreateJobWithEvent: %v", err)
	}
	counter := &countingCandidateStore{inner: store}
	candidates := newTickCandidates(counter)
	worker := defaultJobWorker(store, io.Discard, home)
	for _, repo := range []string{"owner/one", "owner/two"} {
		if err := reclaimTerminalTaskWorktrees(ctx, worker, repo, "", nil, candidates, io.Discard); err != nil {
			t.Fatalf("reclaimTerminalTaskWorktrees(%s): %v", repo, err)
		}
	}
	if got := atomic.LoadInt32(&counter.taskReclaim); got != 1 {
		t.Fatalf("terminal task query ran %d times across repos, want 1", got)
	}
	if got := atomic.LoadInt32(&counter.malformedOwner); got != 1 {
		t.Fatalf("malformed owner query ran %d times across repos, want 1", got)
	}
}

func TestRemoveWorktreeUsesOwningCheckout(t *testing.T) {
	ctx := context.Background()
	owner := createDaemonWorkerGitCheckout(t, "main")
	unrelated := createDaemonWorkerGitCheckout(t, "main")
	worktreePath := filepath.Join(t.TempDir(), "foreign-owner-clean")
	if err := (gitutil.NewHostClient(owner)).AddDetachedWorktree(ctx, worktreePath, "HEAD"); err != nil {
		t.Fatalf("create owner worktree: %v", err)
	}

	cmd := exec.CommandContext(ctx, "git", "worktree", "remove", worktreePath)
	cmd.Dir = unrelated
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(strings.ToLower(string(output)), "is not a working tree") {
		t.Fatalf("unrelated-checkout control arm err=%v output=%q, want not-a-working-tree failure", err, output)
	}

	if err := (gitutil.NewHostClient(unrelated)).RemoveWorktree(ctx, worktreePath); err != nil {
		t.Fatalf("remove through owning checkout: %v", err)
	}
	if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
		t.Fatalf("foreign-owned worktree remains after recovery: stat err=%v", err)
	}
}

type fixedResultRunner struct {
	result subprocess.Result
	err    error
}

func (r fixedResultRunner) Run(context.Context, string, string, ...string) (subprocess.Result, error) {
	return r.result, r.err
}

func (fixedResultRunner) LookPath(string) (string, error) {
	return "", errors.New("not implemented")
}

func TestGitClientErrorIncludesBoundedStderr(t *testing.T) {
	const cause = "fatal: diagnostic root cause"
	runner := fixedResultRunner{
		result: subprocess.Result{Stderr: "\n  " + cause + strings.Repeat("x", 10_000) + "\n"},
		err:    errors.New("exit status 128"),
	}
	err := (gitutil.NewClient("/repo", runner)).RemoveWorktreeForce(context.Background(), "/worktree")
	if err == nil || !strings.Contains(err.Error(), cause) {
		t.Fatalf("git error = %v, want trimmed stderr cause", err)
	}
	if len(err.Error()) > 5000 {
		t.Fatalf("git error length = %d, want bounded stderr", len(err.Error()))
	}
}

// #2517: the reclaim pass's own deferral used the SWEEP's start time, so after
// a long sweep its one-minute retry was already past, and it overwrote a longer
// retry the engine had just chosen for a failed evidence capture, so the
// capture was retried on every sweep. It now keeps a later retry chosen during
// the attempt and otherwise retries one minute from the real clock (transient
// gates must be rechecked soon, #2518 review).
func TestDeferredWorktreeReclaimKeepsTheAttemptsLaterRetry(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	t.Cleanup(func() { _ = store.Close() })
	worker := defaultJobWorker(store, io.Discard, home)
	for _, tc := range []struct {
		name   string
		chosen time.Duration // retry the attempt itself recorded; 0 = none
		want   time.Duration
	}{
		{"capture failure chose 6 hours", 6 * time.Hour, 6 * time.Hour},
		{"transient gate chose nothing", 0, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slug := strings.ReplaceAll(tc.name, " ", "-")
			jobID := "parent/delegation/" + slug
			path := managedDelegationReclaimTestPath(t, home, "parent", slug)
			seedCLIJob(t, store, db.Job{ID: jobID, Agent: "reader", Type: "review", State: string(workflow.JobSucceeded), Repo: "owner/repo",
				Payload: mustJobPayload(t, workflow.JobPayload{Repo: "owner/repo", WorktreePath: path})}, "seed")
			created := time.Now().UTC().Add(-5 * 24 * time.Hour)
			obligation, err := store.EnsureCleanupObligation(ctx, jobID, path, created)
			if err != nil {
				t.Fatal(err)
			}
			if tc.chosen > 0 {
				now := time.Now().UTC()
				if _, err := store.DeferCleanupObligation(ctx, jobID, path, db.CleanupReasonTerminalDeferred, now, now.Add(tc.chosen)); err != nil {
					t.Fatal(err)
				}
			}
			before := time.Now().UTC()
			if err := finishDelegationCleanupAttempt(ctx, worker, jobID, path, false); err != nil {
				t.Fatal(err)
			}
			after, err := store.GetCleanupObligation(ctx, obligation.ResourceID)
			if err != nil {
				t.Fatal(err)
			}
			next, err := time.Parse(time.RFC3339Nano, after.NextAttemptAt)
			if err != nil {
				t.Fatal(err)
			}
			if got := next.Sub(before); got < tc.want-5*time.Second || got > tc.want+5*time.Second {
				t.Fatalf("next attempt %s after the reclaim pass, want about %s", got.Round(time.Second), tc.want)
			}
		})
	}
}

// reclaimCandidateIDs is the ids of reclaim candidates, in order.
func reclaimCandidateIDs(candidates []db.ReclaimCandidate, err error) ([]string, error) {
	return reclaimCandidateIDsFor(candidates, ""), err
}
