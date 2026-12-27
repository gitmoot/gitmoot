package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

type housekeepingDispatchHarness struct {
	ctx      context.Context
	home     string
	store    *db.Store
	checkout string
	worker   jobWorker
	adapter  *wedgeBlockingAdapter
	tracker  *inflightJobTracker
	stdout   bytes.Buffer
	now      time.Time
	queuedID string
}

func newHousekeepingDispatchHarness(t *testing.T, queuedID string) *housekeepingDispatchHarness {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	checkout := t.TempDir()
	seedDaemonWorkerRepo(t, store, "owner/repo", checkout)
	seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "unused", []string{"ask"}, "owner/repo")
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: queuedID, Agent: "audit", Action: "ask",
		Repo: "owner/repo", Branch: "main", PullRequest: 1,
	})

	h := &housekeepingDispatchHarness{
		ctx: ctx, home: home, store: store, checkout: checkout,
		now: time.Date(2026, 7, 30, 15, 0, 0, 0, time.UTC), queuedID: queuedID,
	}
	h.worker = defaultJobWorker(store, &h.stdout, home)
	h.worker.CheckoutValidator = func(context.Context, db.Job, workflow.JobPayload, runtime.Agent) (string, error) {
		return checkout, nil
	}
	h.adapter = newWedgeBlockingAdapter(queuedID)
	h.worker.AdapterFactory = func(runtime.Agent, string) (workflow.DeliveryAdapter, error) {
		return h.adapter, nil
	}
	h.tracker = newInflightJobTracker(ctx)
	t.Cleanup(func() {
		close(h.adapter.release)
		h.tracker.drain(os.Stderr, 5*time.Second)
		if err := store.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
	})
	return h
}

func (h *housekeepingDispatchHarness) runAndAssertDispatched(t *testing.T, repoFilter, wantLog string) {
	t.Helper()
	if err := runDaemonWorkerTickTracked(
		h.ctx, h.store, h.worker, 1, false, repoFilter, "", &h.stdout, h.now, h.tracker, nil,
	); err != nil {
		t.Fatalf("runDaemonWorkerTickTracked returned housekeeping error before dispatch: %v", err)
	}
	if !waitForCondition(t, 5*time.Second, h.adapter.stillBlocked) {
		t.Fatalf("queued job %s was not admitted; deliveries=%v log=%q", h.queuedID, h.adapter.deliveredJobs(), h.stdout.String())
	}
	if !strings.Contains(h.stdout.String(), wantLog) {
		t.Fatalf("housekeeping failure %q was not logged: %q", wantLog, h.stdout.String())
	}
}

func TestSkippedDelegationWorktreeReclaimFailureDoesNotBlockDispatch(t *testing.T) {
	h := newHousekeepingDispatchHarness(t, "queued-after-skipped-reclaim")
	const failedJobID = "parent/delegation/skipped"
	worktreePath := managedDelegationReclaimTestPath(t, h.home, "parent", "skipped")
	seedCLIJob(t, h.store, db.Job{
		ID: failedJobID, Agent: "reader", Type: "implement", State: string(workflow.JobFailed),
		Repo: "owner/repo", ParentJobID: "parent", DelegationID: "skipped",
		Payload: mustJobPayload(t, workflow.JobPayload{
			Repo: "owner/repo", ParentJobID: "parent", DelegationID: "skipped",
			WorktreePath: worktreePath, Branch: "gitmoot-delegation-skipped",
			Result: &workflow.AgentResult{Decision: "failed"},
		}),
	}, "seed skipped delegation")
	if err := h.store.AddJobEvent(h.ctx, db.JobEvent{
		JobID: failedJobID, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved",
	}); err != nil {
		t.Fatalf("add skipped cleanup marker: %v", err)
	}
	baseWorkflowFactory := h.worker.defaultWorkflow
	var factoryCalls atomic.Int32
	h.worker.WorkflowFactory = func(checkout string) workflow.Engine {
		// A nil store makes the selected item's real reclaim operation fail at
		// Engine validation without corrupting the scheduler's shared store. The
		// queued dispatch receives the normal engine on its later factory call.
		if factoryCalls.Add(1) == 1 {
			return workflow.Engine{}
		}
		return baseWorkflowFactory(checkout)
	}

	h.runAndAssertDispatched(t, "owner/repo", "store is required")
}

// TestCleanupAccountingFailureDoesNotBlockDispatch kills the mutant that
// returns a selected candidate's cleanup-accounting failure from the worker
// tick before queued-job dispatch. The failed durable write must stop cleanup,
// while the unrelated queued job is still admitted.
func TestCleanupAccountingFailureDoesNotBlockDispatch(t *testing.T) {
	h := newHousekeepingDispatchHarness(t, "queued-after-cleanup-accounting")
	const failedJobID = "parent/delegation/accounting"
	worktreePath := managedDelegationReclaimTestPath(t, h.home, "parent", "accounting")
	seedCLIJob(t, h.store, db.Job{
		ID: failedJobID, Agent: "reader", Type: "implement", State: string(workflow.JobFailed),
		Repo: "owner/repo", ParentJobID: "parent", DelegationID: "accounting",
		Payload: mustJobPayload(t, workflow.JobPayload{
			Repo: "owner/repo", ParentJobID: "parent", DelegationID: "accounting",
			WorktreePath: worktreePath, Branch: "gitmoot-delegation-accounting",
			Result: &workflow.AgentResult{Decision: "failed"},
		}),
	}, "seed accounting-failure delegation")
	if err := h.store.AddJobEvent(h.ctx, db.JobEvent{
		JobID: failedJobID, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved",
	}); err != nil {
		t.Fatalf("add skipped cleanup marker: %v", err)
	}
	if _, err := h.store.EnsureCleanupObligation(h.ctx, failedJobID, worktreePath, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatalf("seed cleanup obligation: %v", err)
	}
	raw, err := sql.Open("sqlite", h.store.DatabasePath())
	if err != nil {
		t.Fatalf("open trigger connection: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	if _, err := raw.Exec(`
CREATE TRIGGER fail_tick_cleanup_accounting
BEFORE UPDATE ON cleanup_obligations
WHEN OLD.owner_job_id = 'parent/delegation/accounting'
BEGIN
  SELECT RAISE(ABORT, 'injected tick cleanup accounting failure');
END;`); err != nil {
		t.Fatalf("create cleanup accounting trigger: %v", err)
	}
	manager := &fakeReclaimWorktreeManager{branches: map[string]bool{"gitmoot-delegation-accounting": true}}
	h.worker.WorkflowFactory = func(string) workflow.Engine {
		return workflow.Engine{
			Store: h.store, Home: h.worker.workflowHome(), DelegationCheckout: h.checkout,
			DelegationWorktrees: manager,
		}
	}

	h.runAndAssertDispatched(t, "owner/repo", "injected tick cleanup accounting failure")
	if len(manager.removed) != 0 || len(manager.deleted) != 0 {
		t.Fatalf("unaccounted cleanup actuated: removed=%v deleted=%v", manager.removed, manager.deleted)
	}
	obligation, err := h.store.GetCleanupObligation(h.ctx, db.CleanupObligationResourceID(failedJobID, worktreePath))
	if err != nil {
		t.Fatal(err)
	}
	if obligation.State != db.CleanupObligationPending || obligation.AttemptCount != 0 {
		t.Fatalf("cleanup obligation changed despite failed accounting: %+v", obligation)
	}
}

func TestPendingJobAdvancementFailureDoesNotBlockDispatch(t *testing.T) {
	h := newHousekeepingDispatchHarness(t, "queued-after-advancement")
	const failedJobID = "pending-advancement"
	seedDaemonWorkerAgent(t, h.store, "reviewer", runtime.ShellRuntime, "unused", []string{"review"}, "owner/repo")
	seedCLIJob(t, h.store, db.Job{
		ID: failedJobID, Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded),
		Repo: "owner/repo",
		Payload: mustJobPayload(t, workflow.JobPayload{
			Repo: "owner/repo", Branch: "main", PullRequest: 7, TaskID: "task-advance",
			Result: &workflow.AgentResult{Decision: "approved", Summary: "approved"},
		}),
	}, "seed pending advancement")
	if err := h.store.AddJobEvent(h.ctx, db.JobEvent{
		JobID: failedJobID, Kind: "advance_started", Message: "pending",
	}); err != nil {
		t.Fatalf("add advancement marker: %v", err)
	}
	raw, err := sql.Open("sqlite", h.store.DatabasePath())
	if err != nil {
		t.Fatalf("open trigger connection: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	if _, err := raw.Exec(`
CREATE TRIGGER fail_pending_advancement_retry
BEFORE INSERT ON job_events
WHEN NEW.job_id = 'pending-advancement' AND NEW.kind = 'advance_retry'
BEGIN
  SELECT RAISE(ABORT, 'injected pending advancement failure');
END;`); err != nil {
		t.Fatalf("create advancement failure trigger: %v", err)
	}
	h.worker.WorkflowFactory = func(string) workflow.Engine {
		return workflow.Engine{
			Store: h.store,
			MergeGate: &cliWorkerFakeMergeGate{
				err: errors.New("force advancement retry marker"),
			},
		}
	}

	h.runAndAssertDispatched(t, "owner/repo", "injected pending advancement failure")
}

func TestPendingJobCommentFailureDoesNotBlockDispatch(t *testing.T) {
	h := newHousekeepingDispatchHarness(t, "queued-after-comment")
	const failedJobID = "pending-comment"
	seedCLIJob(t, h.store, db.Job{
		ID: failedJobID, Agent: "audit", Type: "ask", State: string(workflow.JobFailed),
		Payload: mustJobPayload(t, workflow.JobPayload{
			Repo: "malformed-repository", PullRequest: 9,
			Result: &workflow.AgentResult{Decision: "failed", Summary: "failed"},
		}),
	}, "seed pending comment")
	if err := h.store.AddJobEvent(h.ctx, db.JobEvent{
		JobID: failedJobID, Kind: "comment_post_failed", Message: "pending",
	}); err != nil {
		t.Fatalf("add comment retry marker: %v", err)
	}
	h.worker.CommenterFactory = func(string) github.Client {
		return &cliPollFakeGitHub{}
	}
	pinCommentRetryClock(t, time.Now().Add(commentRetryMaxDelay))

	h.runAndAssertDispatched(t, "", "repo must be owner/repo")
}

// #2517: worktree reclaim runs before dispatch in the sequential repo sweep.
// With slow cleanup (captures on an sshfs mount took up to two minutes each)
// a tick with a backlog of cleanup candidates held every queued job back for
// 8-36 minutes. The tick's reclaim budget must stop starting candidates once
// spent, so dispatch follows within about one candidate past the budget.
func TestSlowWorktreeReclaimBacklogDoesNotHoldDispatch(t *testing.T) {
	previous := reclaimTickBudget
	reclaimTickBudget = 300 * time.Millisecond
	t.Cleanup(func() { reclaimTickBudget = previous })
	h := newHousekeepingDispatchHarness(t, "queued-behind-reclaim-backlog")
	const backlog = 8
	for i := 0; i < backlog; i++ {
		id := fmt.Sprintf("parent/delegation/slow-%d", i)
		path := managedDelegationReclaimTestPath(t, h.home, "parent", fmt.Sprintf("slow-%d", i))
		seedCLIJob(t, h.store, db.Job{
			ID: id, Agent: "reader", Type: "implement", State: string(workflow.JobFailed),
			Repo: "owner/repo", ParentJobID: "parent", DelegationID: fmt.Sprintf("slow-%d", i),
			Payload: mustJobPayload(t, workflow.JobPayload{
				Repo: "owner/repo", ParentJobID: "parent", DelegationID: fmt.Sprintf("slow-%d", i),
				WorktreePath: path, Branch: fmt.Sprintf("gitmoot-delegation-slow-%d", i),
				Result: &workflow.AgentResult{Decision: "failed"},
			}),
		}, "seed slow reclaim candidate")
		if err := h.store.AddJobEvent(h.ctx, db.JobEvent{JobID: id, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved"}); err != nil {
			t.Fatal(err)
		}
	}
	// Every engine is slow, as a capture on the sshfs mount is. The tick makes
	// one engine per reclaim candidate it starts, then one for the dispatch.
	baseWorkflowFactory := h.worker.defaultWorkflow
	var engines atomic.Int32
	h.worker.WorkflowFactory = func(checkout string) workflow.Engine {
		engines.Add(1)
		time.Sleep(200 * time.Millisecond)
		return baseWorkflowFactory(checkout)
	}
	started := time.Now()
	if err := runDaemonWorkerTickTracked(h.ctx, h.store, h.worker, 1, false, "owner/repo", "", &h.stdout, h.now, h.tracker, nil); err != nil {
		t.Fatalf("worker tick: %v", err)
	}
	if !waitForCondition(t, 5*time.Second, h.adapter.stillBlocked) {
		t.Fatalf("queued job was not dispatched; log=%q", h.stdout.String())
	}
	// Budget 300ms, 200ms per candidate: two candidates start, then dispatch.
	// Without the budget all eight run first (nine engines, about 1.8s).
	if elapsed, made := time.Since(started), engines.Load(); made > 4 || elapsed > 1500*time.Millisecond {
		t.Fatalf("tick started %d engines (%d reclaim candidates of %d) over %s before dispatching; the reclaim budget must stop it", made, made-1, backlog, elapsed.Round(time.Millisecond))
	}
}

// #2518 review (P2): the repo sweep order is fixed, so with one shared budget
// the first repo whose cleanup candidates are slow took the whole budget on
// every tick and later repos never reclaimed anything. The first repo the
// budget turns away must go first on the next tick, and every repo must get a
// turn within a few ticks while the first repo still has slow candidates.
func TestReclaimBudgetRotatesAcrossReposWhenOneRepoIsSlow(t *testing.T) {
	previous := reclaimTickBudget
	reclaimTickBudget = 10 * time.Second
	t.Cleanup(func() { reclaimTickBudget = previous })
	tracker := &inflightJobTracker{}
	repos := []string{"owner/a", "owner/b", "owner/c", "owner/d"}
	// Every candidate takes 12s, longer than the whole budget; each repo
	// always has more.
	served := map[string][]int{}
	clock := time.Unix(1_800_000_000, 0)
	for tick := 1; tick <= 4; tick++ {
		cand := &tickCandidates{}
		cand.reclaimBudget.resume = tracker.reclaimResumeState()
		for _, repo := range repos {
			cand.reclaimPassStart(reclaimPassSkipped, repo)
			for cand.reclaimMayStart(reclaimPassSkipped, repo, clock) {
				served[repo] = append(served[repo], tick)
				clock = clock.Add(12 * time.Second)
			}
		}
		cand.finishReclaimTick()
	}
	for i, repo := range repos {
		if got := served[repo]; len(got) != 1 || got[0] != i+1 {
			t.Fatalf("repo %s served on ticks %v, want exactly tick %d (round robin); all: %v", repo, got, i+1, served)
		}
	}
}

// #2517 follow-up (seen live after the first deploy): the reclaim candidate
// list is shared by every repo in a sweep, and each repo's pass defers the
// rows of other repos. Those cheap skips were checked against the budget, so
// with a slow store the first repo used up the whole budget deferring other
// repos' rows, every owning repo was then turned away, and no worktree was
// reclaimed at all. Skipping another repo's candidate must not spend the
// budget: here a repo that owns none of many candidates goes first, and the
// owning repo must still get its attempt in the same tick.
func TestReclaimSkipsOfOtherReposRowsDoNotSpendTheBudget(t *testing.T) {
	previous := reclaimTickBudget
	reclaimTickBudget = 50 * time.Millisecond
	t.Cleanup(func() { reclaimTickBudget = previous })
	h := newHousekeepingDispatchHarness(t, "owner-gets-its-reclaim")
	const others = 30
	for i := 0; i < others+1; i++ {
		repo := "owner/other"
		if i == others {
			repo = "owner/repo"
		}
		id := fmt.Sprintf("parent/delegation/cand-%02d", i)
		path := managedDelegationReclaimTestPath(t, h.home, "parent", fmt.Sprintf("cand-%02d", i))
		seedCLIJob(t, h.store, db.Job{
			ID: id, Agent: "reader", Type: "implement", State: string(workflow.JobFailed),
			Repo: repo, ParentJobID: "parent", DelegationID: fmt.Sprintf("cand-%02d", i),
			Payload: mustJobPayload(t, workflow.JobPayload{
				Repo: repo, ParentJobID: "parent", DelegationID: fmt.Sprintf("cand-%02d", i),
				WorktreePath: path, Branch: fmt.Sprintf("gitmoot-delegation-cand-%02d", i),
				Result: &workflow.AgentResult{Decision: "failed"},
			}),
		}, "seed reclaim candidate")
		if err := h.store.AddJobEvent(h.ctx, db.JobEvent{JobID: id, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved"}); err != nil {
			t.Fatal(err)
		}
	}
	// A slow store: every skip of another repo's row costs time, as the
	// lifecycle-locked deferral writes do on the busy daemon.
	previousDefer := deferDelegationCleanupSkipHook
	deferDelegationCleanupSkipHook = func() { time.Sleep(20 * time.Millisecond) }
	t.Cleanup(func() { deferDelegationCleanupSkipHook = previousDefer })
	attempted := map[string]bool{}
	baseWorkflowFactory := h.worker.defaultWorkflow
	h.worker.WorkflowFactory = func(checkout string) workflow.Engine {
		attempted[checkout] = true
		return baseWorkflowFactory(checkout)
	}
	cand := newTickCandidates(h.store)
	cand.reclaimBudget.resume = h.tracker.reclaimResumeState()
	// The other repo's pass runs first in the sweep, then the owner's. Its
	// skip writes are bounded on their own (#2519 review): 31 writes of 20ms
	// each would take over 600ms; the bound stops writing after about 50ms.
	started := time.Now()
	if err := reclaimSkippedDelegationWorktrees(h.ctx, h.worker, "owner/other-without-rows", "", nil, cand, h.now); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 300*time.Millisecond {
		t.Fatalf("a repo owning none of the candidates spent %s deferring them before dispatch; skip writes must be bounded", elapsed.Round(time.Millisecond))
	}
	before := len(attempted)
	if err := reclaimSkippedDelegationWorktrees(h.ctx, h.worker, "owner/repo", "", nil, cand, h.now); err != nil {
		t.Fatal(err)
	}
	if len(attempted) == before {
		t.Fatalf("the owning repo got no reclaim attempt: the first repo's %d skips of other repos' rows used up the budget", others+1)
	}
}

// #2519 review: the candidate list is computed once per sweep, so a later
// repo still sees a row its owner just attempted. If the attempt kept the
// worktree with a later retry (a failed capture backs off up to six hours),
// the later repo's skip rewrote it to one minute, making it due again almost
// at once. A skip must leave a row that is not due alone.
func TestReclaimSkipOfAnotherReposRowKeepsItsLaterRetry(t *testing.T) {
	h := newHousekeepingDispatchHarness(t, "later-retry-kept")
	id := "parent/delegation/owned"
	path := managedDelegationReclaimTestPath(t, h.home, "parent", "owned")
	seedCLIJob(t, h.store, db.Job{
		ID: id, Agent: "reader", Type: "implement", State: string(workflow.JobFailed),
		Repo: "owner/repo", ParentJobID: "parent", DelegationID: "owned",
		Payload: mustJobPayload(t, workflow.JobPayload{
			Repo: "owner/repo", ParentJobID: "parent", DelegationID: "owned",
			WorktreePath: path, Branch: "gitmoot-delegation-owned",
			Result: &workflow.AgentResult{Decision: "failed"},
		}),
	}, "seed reclaim candidate")
	if err := h.store.AddJobEvent(h.ctx, db.JobEvent{JobID: id, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.EnsureCleanupObligation(h.ctx, id, path, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	cand := newTickCandidates(h.store)
	cand.reclaimBudget.resume = h.tracker.reclaimResumeState()
	// The sweep's candidate list is taken while the row is due ...
	if ids, err := cand.delegationReclaimCandidates(h.ctx, ""); err != nil || len(ids) == 0 {
		t.Fatalf("candidates = %v, %v; want the seeded row", ids, err)
	}
	// ... then its owner's attempt keeps the worktree for six hours.
	later := time.Now().UTC().Add(6 * time.Hour)
	if _, err := h.store.DeferCleanupObligation(h.ctx, id, path, db.CleanupReasonTerminalDeferred, time.Now().UTC(), later); err != nil {
		t.Fatal(err)
	}
	if err := reclaimSkippedDelegationWorktrees(h.ctx, h.worker, "owner/other", "", nil, cand, h.now); err != nil {
		t.Fatal(err)
	}
	obligation, err := h.store.GetCleanupObligation(h.ctx, db.CleanupObligationResourceID(id, path))
	if err != nil {
		t.Fatal(err)
	}
	next, err := time.Parse(time.RFC3339Nano, obligation.NextAttemptAt)
	if err != nil {
		t.Fatal(err)
	}
	if next.Before(later.Add(-time.Second)) {
		t.Fatalf("another repo's skip moved the retry from %s to %s", later.Format(time.RFC3339), next.Format(time.RFC3339))
	}
}

// #2519 review: skip writes had one budget for the skipped and aged passes.
// The skipped pass runs first, so once it spent that budget every aged skip
// wrote nothing and the aged pass's ordered window, full of other repos' rows,
// never advanced. Each pass kind's skip writes need their own budget.
func TestReclaimSkipWriteBudgetIsPerPassKind(t *testing.T) {
	previous := reclaimTickBudget
	reclaimTickBudget = 30 * time.Millisecond
	t.Cleanup(func() { reclaimTickBudget = previous })
	h := newHousekeepingDispatchHarness(t, "aged-skip-advances")
	cand := newTickCandidates(h.store)
	seed := func(name string) (string, string) {
		id := "parent/delegation/" + name
		path := managedDelegationReclaimTestPath(t, h.home, "parent", name)
		seedCLIJob(t, h.store, db.Job{ID: id, Agent: "reader", Type: "implement", State: string(workflow.JobFailed), Repo: "owner/other",
			Payload: mustJobPayload(t, workflow.JobPayload{Repo: "owner/other", WorktreePath: path})}, "seed")
		if _, err := h.store.EnsureCleanupObligation(h.ctx, id, path, time.Now().UTC().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		return id, path
	}
	// The skipped pass spends its whole skip-write budget.
	previousDefer := deferDelegationCleanupSkipHook
	deferDelegationCleanupSkipHook = func() { time.Sleep(40 * time.Millisecond) }
	t.Cleanup(func() { deferDelegationCleanupSkipHook = previousDefer })
	for i := 0; i < 2; i++ {
		id, path := seed(fmt.Sprintf("skipped-%d", i))
		if err := cand.deferReclaimSkip(h.ctx, h.worker, reclaimPassSkipped, id, path, db.CleanupReasonTerminalDeferred); err != nil {
			t.Fatal(err)
		}
	}
	// The aged pass's skip of another repo's row must still be written.
	id, path := seed("aged")
	if err := cand.deferReclaimSkip(h.ctx, h.worker, reclaimPassAged, id, path, db.CleanupReasonTerminalDeferred); err != nil {
		t.Fatal(err)
	}
	obligation, err := h.store.GetCleanupObligation(h.ctx, db.CleanupObligationResourceID(id, path))
	if err != nil {
		t.Fatal(err)
	}
	if next, err := time.Parse(time.RFC3339Nano, obligation.NextAttemptAt); err != nil || !next.After(time.Now().UTC()) {
		t.Fatalf("aged skip was not deferred after the skipped pass spent its budget: next attempt %q (%v)", obligation.NextAttemptAt, err)
	}
}

// #2517 follow-up, seen live after #2519: the reclaim candidate window was
// shared by every repo. An earlier repo's pass deferred another repo's due row
// by a minute, so when the owning repo reached it in the same sweep the
// cleanup refused itself as not due, and no worktree was removed; and rows of a
// repo that never reclaims could fill the shared window for everyone. Each
// repo now has its own window: a pass sees only its own repo's rows, never
// touches another repo's, and many due rows of one repo cannot hide another
// repo's row.
func TestReclaimCandidateWindowsArePerRepo(t *testing.T) {
	h := newHousekeepingDispatchHarness(t, "per-repo-windows")
	seed := func(repo, name string) (string, string) {
		id := "parent/delegation/" + name
		path := managedDelegationReclaimTestPath(t, h.home, "parent", name)
		seedCLIJob(t, h.store, db.Job{
			ID: id, Agent: "reader", Type: "implement", State: string(workflow.JobFailed),
			Repo: repo, ParentJobID: "parent", DelegationID: name,
			Payload: mustJobPayload(t, workflow.JobPayload{
				Repo: repo, ParentJobID: "parent", DelegationID: name,
				WorktreePath: path, Branch: "gitmoot-delegation-" + name,
				Result: &workflow.AgentResult{Decision: "failed"},
			}),
		}, "seed reclaim candidate")
		if err := h.store.AddJobEvent(h.ctx, db.JobEvent{JobID: id, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved"}); err != nil {
			t.Fatal(err)
		}
		return id, path
	}
	// More due rows of one repo than a whole window holds, all due earlier
	// than the other repo's single row.
	for i := 0; i < 70; i++ {
		id, path := seed("owner/crowded", fmt.Sprintf("crowded-%02d", i))
		if _, err := h.store.EnsureCleanupObligation(h.ctx, id, path, time.Now().UTC().Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	ownID, ownPath := seed("owner/later", "later-own")
	if _, err := h.store.EnsureCleanupObligation(h.ctx, ownID, ownPath, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	resource := db.CleanupObligationResourceID(ownID, ownPath)
	before, err := h.store.GetCleanupObligation(h.ctx, resource)
	if err != nil {
		t.Fatal(err)
	}
	cand := newTickCandidates(h.store)
	later, err := cand.delegationReclaimCandidates(h.ctx, "owner/later")
	if err != nil {
		t.Fatal(err)
	}
	if len(later) != 1 || later[0] != ownID {
		t.Fatalf("owner/later candidates = %v; its row must not be hidden behind owner/crowded's", later)
	}
	// Another repo's pass in the same sweep leaves the row untouched.
	if err := reclaimSkippedDelegationWorktrees(h.ctx, h.worker, "owner/crowded", "", nil, cand, h.now); err != nil {
		t.Fatal(err)
	}
	after, err := h.store.GetCleanupObligation(h.ctx, resource)
	if err != nil {
		t.Fatal(err)
	}
	if after.NextAttemptAt != before.NextAttemptAt {
		t.Fatalf("another repo's pass moved this row's retry from %s to %s; its owner would refuse it as not due", before.NextAttemptAt, after.NextAttemptAt)
	}
}

// #2517 step 3: a reclaim attempt on the background loop and a job starting
// on the same checkout must exclude each other atomically: the reservation is
// refused while a job holds a key, and a job is refused while the reservation
// is held. A check-then-act between two goroutines would let a job start in
// the registered checkout while the loop rewrites its worktree metadata.
func TestReclaimReservationAndJobStartExcludeEachOther(t *testing.T) {
	tracker := newInflightJobTracker(context.Background())
	release, ok := tracker.tryReserveCheckouts("worktree:/seat", "repo:owner/repo")
	if !ok {
		t.Fatal("reservation refused on free keys")
	}
	if admitted, _ := tracker.beginWithinLane(0, 0, "", "job-on-repo", queueOrder{}, "owner/repo", "repo:owner/repo", ""); admitted {
		t.Fatal("a job started on the registered checkout while reclaim held it")
	}
	if admitted, _ := tracker.beginWithinLane(0, 0, "", "job-elsewhere", queueOrder{}, "owner/repo", "worktree:/other", ""); !admitted {
		t.Fatal("a job on an unrelated checkout was refused")
	}
	if _, again := tracker.tryReserveCheckouts("repo:owner/repo"); again {
		t.Fatal("a second reclaim reserved a key already reserved")
	}
	if seeds, _ := tracker.seeds(); !seeds["repo:owner/repo"] {
		t.Fatal("the selector does not see the reserved key as held")
	}
	release()
	release() // idempotent
	if admitted, _ := tracker.beginWithinLane(0, 0, "", "job-on-repo", queueOrder{}, "owner/repo", "repo:owner/repo", ""); !admitted {
		t.Fatal("the job is still refused after the reservation was released")
	}
	if _, ok := tracker.tryReserveCheckouts("worktree:/x", "repo:owner/repo"); ok {
		t.Fatal("reclaim reserved the registered checkout while a job holds it")
	}
	if _, ok := tracker.tryReserveCheckouts("worktree:/x"); !ok {
		t.Fatal("a refused reservation leaked a partial hold on its other key")
	}
	tracker.end("job-on-repo")
	tracker.end("job-elsewhere")
}

// #2517 step 3: with the background reclaim loop running, the worker tick
// must not run the delegation reclaim passes itself: a backlog of slow
// candidates may not delay dispatch at all.
func TestWorkerTickLeavesDelegationReclaimToTheBackgroundLoop(t *testing.T) {
	h := newHousekeepingDispatchHarness(t, "queued-beside-reclaim-loop")
	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("slow-%d", i)
		id := "parent/delegation/" + name
		path := managedDelegationReclaimTestPath(t, h.home, "parent", name)
		seedCLIJob(t, h.store, db.Job{
			ID: id, Agent: "reader", Type: "implement", State: string(workflow.JobFailed),
			Repo: "owner/repo", ParentJobID: "parent", DelegationID: name,
			Payload: mustJobPayload(t, workflow.JobPayload{
				Repo: "owner/repo", ParentJobID: "parent", DelegationID: name,
				WorktreePath: path, Branch: "gitmoot-delegation-" + name,
				Result: &workflow.AgentResult{Decision: "failed"},
			}),
		}, "seed slow reclaim candidate")
		if err := h.store.AddJobEvent(h.ctx, db.JobEvent{JobID: id, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved"}); err != nil {
			t.Fatal(err)
		}
	}
	h.tracker.setReclaimLoopActive(true)
	baseWorkflowFactory := h.worker.defaultWorkflow
	var engines atomic.Int32
	h.worker.WorkflowFactory = func(checkout string) workflow.Engine {
		engines.Add(1)
		time.Sleep(200 * time.Millisecond)
		return baseWorkflowFactory(checkout)
	}
	if err := runDaemonWorkerTickTracked(h.ctx, h.store, h.worker, 1, false, "owner/repo", "", &h.stdout, h.now, h.tracker, nil); err != nil {
		t.Fatalf("worker tick: %v", err)
	}
	if !waitForCondition(t, 5*time.Second, h.adapter.stillBlocked) {
		t.Fatalf("queued job was not dispatched; log=%q", h.stdout.String())
	}
	if made := engines.Load(); made > 1 {
		t.Fatalf("the tick started %d engines; with the reclaim loop active it must start only the dispatch's", made)
	}
}

// #2517 step 3: the background loop pass reclaims a repo's candidate, and
// while its attempt runs no job can start on that repo's registered checkout;
// once the attempt ends the job can start.
func TestBackgroundReclaimPassHoldsTheRepoCheckoutOnlyDuringItsAttempt(t *testing.T) {
	h := newHousekeepingDispatchHarness(t, "background-reclaim-pass")
	id := "parent/delegation/bg"
	path := managedDelegationReclaimTestPath(t, h.home, "parent", "bg")
	seedCLIJob(t, h.store, db.Job{
		ID: id, Agent: "reader", Type: "implement", State: string(workflow.JobFailed),
		Repo: "owner/repo", ParentJobID: "parent", DelegationID: "bg",
		Payload: mustJobPayload(t, workflow.JobPayload{
			Repo: "owner/repo", ParentJobID: "parent", DelegationID: "bg",
			WorktreePath: path, Branch: "gitmoot-delegation-bg",
			Result: &workflow.AgentResult{Decision: "failed"},
		}),
	}, "seed reclaim candidate")
	if err := h.store.AddJobEvent(h.ctx, db.JobEvent{JobID: id, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved"}); err != nil {
		t.Fatal(err)
	}
	baseWorkflowFactory := h.worker.defaultWorkflow
	var engines atomic.Int32
	var startedDuringAttempt atomic.Bool
	h.worker.WorkflowFactory = func(checkout string) workflow.Engine {
		engines.Add(1)
		if admitted, _ := h.tracker.beginWithinLane(0, 0, "", "probe-during", queueOrder{}, "owner/repo", "repo:owner/repo", ""); admitted {
			startedDuringAttempt.Store(true)
			h.tracker.end("probe-during")
		}
		return baseWorkflowFactory(checkout)
	}
	repos := fixedReclaimRepos("owner/repo")
	runWorktreeReclaimLoopPass(h.ctx, h.store, h.worker, h.tracker, "", repos, &h.stdout, time.Now().UTC(), time.Time{})
	if engines.Load() == 0 {
		t.Fatalf("the loop pass made no reclaim attempt; log=%q", h.stdout.String())
	}
	if startedDuringAttempt.Load() {
		t.Fatal("a job started on the registered checkout during the reclaim attempt")
	}
	if admitted, _ := h.tracker.beginWithinLane(0, 0, "", "probe-after", queueOrder{}, "owner/repo", "repo:owner/repo", ""); !admitted {
		t.Fatal("the registered checkout stayed reserved after the attempt")
	}
	h.tracker.end("probe-after")
}

// #2523 review: a job whose worktree path is the registered checkout is keyed
// worktree:<path>, not repo:<repo>. The reclaim attempt must reserve that
// identity too, so such a job cannot start during the attempt.
func TestBackgroundReclaimReservesTheRegisteredCheckoutPathKey(t *testing.T) {
	h := newHousekeepingDispatchHarness(t, "registered-checkout-alias")
	id := "parent/delegation/alias"
	path := managedDelegationReclaimTestPath(t, h.home, "parent", "alias")
	seedCLIJob(t, h.store, db.Job{
		ID: id, Agent: "reader", Type: "implement", State: string(workflow.JobFailed),
		Repo: "owner/repo", ParentJobID: "parent", DelegationID: "alias",
		Payload: mustJobPayload(t, workflow.JobPayload{
			Repo: "owner/repo", ParentJobID: "parent", DelegationID: "alias",
			WorktreePath: path, Branch: "gitmoot-delegation-alias",
			Result: &workflow.AgentResult{Decision: "failed"},
		}),
	}, "seed reclaim candidate")
	if err := h.store.AddJobEvent(h.ctx, db.JobEvent{JobID: id, Kind: "delegation_worktree_cleanup_skipped", Message: "preserved"}); err != nil {
		t.Fatal(err)
	}
	job, err := h.store.GetJob(h.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	alias := registeredCheckoutWorktreeKey(delegationReclaimCheckout(h.ctx, h.worker, job, path).path)
	if alias == "" {
		t.Fatal("no worktree key for the registered checkout")
	}
	baseWorkflowFactory := h.worker.defaultWorkflow
	var engines atomic.Int32
	var aliasStarted atomic.Bool
	h.worker.WorkflowFactory = func(checkout string) workflow.Engine {
		engines.Add(1)
		if admitted, _ := h.tracker.beginWithinLane(0, 0, "", "alias-probe", queueOrder{}, "owner/repo", alias, ""); admitted {
			aliasStarted.Store(true)
			h.tracker.end("alias-probe")
		}
		return baseWorkflowFactory(checkout)
	}
	repos := fixedReclaimRepos("owner/repo")
	runWorktreeReclaimLoopPass(h.ctx, h.store, h.worker, h.tracker, "", repos, &h.stdout, time.Now().UTC(), time.Time{})
	if engines.Load() == 0 {
		t.Fatalf("the loop pass made no reclaim attempt; log=%q", h.stdout.String())
	}
	if aliasStarted.Load() {
		t.Fatalf("a job keyed %s started during the reclaim attempt", alias)
	}
}

// #2524: a trash directory whose deletion did not finish after its cleanup (a
// crash, a failed deletion) is deleted by the background loop's sweep, which
// reserves the repo's registered checkout while it does. #2526 review: the
// reservation is released even when an entry cannot be handled, and entries
// that cannot be handled do not hold back the others.
func TestReclaimLoopSweepsLeftoverCleanupTrash(t *testing.T) {
	h := newHousekeepingDispatchHarness(t, "sweep-leftover-trash")
	runGit(t, h.checkout, "init", "-q")
	runGit(t, h.checkout, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "base")
	busyCheckout := t.TempDir()
	runGit(t, busyCheckout, "init", "-q")
	runGit(t, busyCheckout, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "base")
	seedDaemonWorkerRepo(t, h.store, "owner/busy", busyCheckout)
	seed := func(name, repo string) db.PendingCleanupTrash {
		id := "trash-owner-" + name
		seat, err := workflow.DelegationWorktreePath(filepath.Join(h.home, config.DirName), repo, id, "readonly-seat", 0)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(filepath.Clean(seat)))
		trash := filepath.Join(filepath.Dir(seat), ".gitmoot-cleanup-trash-"+hex.EncodeToString(sum[:6])+"-1")
		if err := os.MkdirAll(filepath.Dir(trash), 0o755); err != nil {
			t.Fatal(err)
		}
		owner := h.checkout
		if repo != "owner/repo" && repo != "owner/old-name" {
			owner = busyCheckout
		}
		runGit(t, owner, "worktree", "add", "--detach", trash, "HEAD")
		seedCLIJob(t, h.store, db.Job{
			ID: id, Agent: "reader", Type: "ask", State: string(workflow.JobSucceeded), Repo: repo,
			Payload: mustJobPayload(t, workflow.JobPayload{Repo: repo, WorktreePath: seat, ReadOnlyWorktree: true}),
		}, "seed trash owner")
		resource := db.CleanupObligationResourceID(id, seat)
		if _, err := h.store.EnsureCleanupObligation(h.ctx, id, seat, time.Now()); err != nil {
			t.Fatal(err)
		}
		fenced, releaseFence, err := h.store.AcquireCleanupLifecycle(h.ctx)
		var receipt db.CleanupReceipt
		if err != nil {
			t.Fatal(err)
		}
		defer releaseFence()
		receipt, err = h.store.PrepareCleanupReceipt(fenced, db.CleanupReceipt{ResourceID: resource, OwnerJobID: id, ExpectedPath: seat, TerminalState: "succeeded", Evidence: "{}", EligibilityToken: "t-" + name}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.CompleteCleanupReceipt(fenced, resource, 0, receipt.ReceiptID, time.Now()); err != nil {
			t.Fatal(err)
		}
		releaseFence()
		pointer, err := os.ReadFile(filepath.Join(trash, ".git"))
		if err != nil {
			t.Fatal(err)
		}
		gitDir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(pointer)), "gitdir:"))
		nonce := fmt.Sprintf("%032x", len(name)*7919+int(name[len(name)-1]))
		if err := os.WriteFile(filepath.Join(gitDir, "gitmoot-cleanup-trash-nonce"), []byte(nonce), 0o600); err != nil {
			t.Fatal(err)
		}
		record := db.PendingCleanupTrash{JobID: id, Path: trash, ExpectedPath: seat, Generation: 0, GitDir: gitDir, Nonce: nonce}
		message, _ := json.Marshal(record)
		if err := h.store.AddJobEvent(h.ctx, db.JobEvent{JobID: id, Kind: workflow.CleanupTrashPendingEvent, Message: string(message)}); err != nil {
			t.Fatal(err)
		}
		return record
	}
	// Entries the sweep cannot handle come first, more than one window of
	// them: two whose repo is not registered, and 32 whose repo's checkout a
	// job holds for the whole test. The unregistered ones are disposed through
	// the checkout owning them (#2531), the busy one, so they stay unhandled.
	seed("orphan-a", "owner/gone")
	seed("orphan-b", "owner/gone")
	for i := 0; i < 32; i++ {
		seed(fmt.Sprintf("busy-%02d", i), "owner/busy")
	}
	if admitted, _ := h.tracker.beginWithinLane(0, 0, "", "busy-holder", queueOrder{}, "owner/busy", "repo:owner/busy", ""); !admitted {
		t.Fatal("could not start the busy holder job")
	}
	defer h.tracker.end("busy-holder")
	ours := seed("trash", "owner/repo")
	none := fixedReclaimRepos()
	// While a job holds the registered checkout, the sweep leaves our trash.
	if admitted, _ := h.tracker.beginWithinLane(0, 0, "", "holder", queueOrder{}, "owner/repo", "repo:owner/repo", ""); !admitted {
		t.Fatal("could not start the holder job")
	}
	runWorktreeReclaimLoopPass(h.ctx, h.store, h.worker, h.tracker, "", none, &h.stdout, time.Now().UTC(), time.Now().UTC())
	if _, err := os.Lstat(ours.Path); err != nil {
		t.Fatalf("the sweep deleted trash while a job held the registered checkout: %v", err)
	}
	h.tracker.end("holder")
	// #2531: the trash of a repo renamed since (no repos row under the name
	// its job ran under) is disposed through the checkout owning it.
	renamed := seed("renamed", "owner/old-name")
	// Busy and unhandled entries are skipped for a while once seen, so within
	// a few passes the sweep reaches ours behind them.
	disposed := false
	for pass := 0; pass < 3; pass++ {
		_, busy := runWorktreeReclaimLoopPass(h.ctx, h.store, h.worker, h.tracker, "", none, &h.stdout, time.Now().UTC(), time.Now().UTC())
		disposed = disposed || busy
	}
	if !disposed {
		t.Fatal("no pass that disposed of trash reported busy (#2913)")
	}
	for _, item := range []db.PendingCleanupTrash{ours, renamed} {
		if _, err := os.Lstat(item.Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the sweep never reached the trash %s behind a window of entries it cannot handle: %v; log=%q", item.Path, err, h.stdout.String())
		}
		if out := runGitOutput(t, h.checkout, "worktree", "list"); strings.Contains(out, filepath.Base(item.Path)) {
			t.Fatalf("git still lists the trash worktree:\n%s", out)
		}
	}
	if admitted, _ := h.tracker.beginWithinLane(0, 0, "", "after", queueOrder{}, "owner/repo", "repo:owner/repo", ""); !admitted {
		t.Fatal("a sweep reservation was left behind")
	}
	h.tracker.end("after")
}

func TestSweepCleanupTrashBoundsBrokenRows(t *testing.T) {
	h := newHousekeepingDispatchHarness(t, "sweep-trash-bounds")
	runGit(t, h.checkout, "init", "-q")
	runGit(t, h.checkout, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "base")

	seedTrash := func(name string, writeJob bool, writeNonce bool) (db.PendingCleanupTrash, string) {
		t.Helper()
		id := "trash-bound-" + name
		seat, err := workflow.DelegationWorktreePath(filepath.Join(h.home, config.DirName), "owner/repo", id, "readonly-seat", 0)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(filepath.Clean(seat)))
		trash := filepath.Join(filepath.Dir(seat), ".gitmoot-cleanup-trash-"+hex.EncodeToString(sum[:6])+"-1")
		if err := os.MkdirAll(filepath.Dir(trash), 0o755); err != nil {
			t.Fatal(err)
		}
		runGit(t, h.checkout, "worktree", "add", "--detach", trash, "HEAD")
		if writeJob {
			seedCLIJob(t, h.store, db.Job{
				ID: id, Agent: "reader", Type: "ask", State: string(workflow.JobSucceeded), Repo: "owner/repo",
				Payload: mustJobPayload(t, workflow.JobPayload{Repo: "owner/repo", WorktreePath: seat, ReadOnlyWorktree: true}),
			}, "seed trash owner")
		}
		pointer, err := os.ReadFile(filepath.Join(trash, ".git"))
		if err != nil {
			t.Fatal(err)
		}
		gitDir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(pointer)), "gitdir:"))
		nonce := fmt.Sprintf("%032x", len(name)*7919+int(name[len(name)-1]))
		noncePath := filepath.Join(gitDir, "gitmoot-cleanup-trash-nonce")
		if writeNonce {
			if err := os.WriteFile(noncePath, []byte(nonce), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		record := db.PendingCleanupTrash{JobID: id, Path: trash, ExpectedPath: seat, Generation: 0, GitDir: gitDir, Nonce: nonce}
		message, _ := json.Marshal(record)
		if err := h.store.AddJobEvent(h.ctx, db.JobEvent{JobID: id, Kind: workflow.CleanupTrashPendingEvent, Message: string(message)}); err != nil {
			t.Fatal(err)
		}
		return record, noncePath
	}

	// 1. Permanently broken: pruned/missing job row.
	missingJob, _ := seedTrash("missing-job", false, true)
	// 2. Permanently broken: missing nonce on disk (ownership proof always fails).
	badNonce, _ := seedTrash("bad-nonce", true, false)
	// 3. Temporarily broken: missing nonce on tick 1, restored before backoff elapses.
	transient, transientNoncePath := seedTrash("transient", true, false)
	// 4. Healthy row beside broken rows.
	healthy, _ := seedTrash("healthy", true, true)

	none := fixedReclaimRepos()
	now := time.Now().UTC().Add(time.Hour)

	// Tick 1: healthy is disposed; broken rows record attempt 1/5 and pause.
	runWorktreeReclaimLoopPass(h.ctx, h.store, h.worker, h.tracker, "", none, &h.stdout, now, now)
	// A second immediate pass reaches healthy if cleanupTrashSweepLimit=2 stopped at badNonce+transient.
	runWorktreeReclaimLoopPass(h.ctx, h.store, h.worker, h.tracker, "", none, &h.stdout, now.Add(time.Second), now.Add(time.Second))
	if _, err := os.Lstat(healthy.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("healthy trash was not disposed beside broken rows: err=%v, log=%q", err, h.stdout.String())
	}

	// Restore transient's nonce, verify it stays paused before backoff elapses.
	if err := os.WriteFile(transientNoncePath, []byte(transient.Nonce), 0o600); err != nil {
		t.Fatal(err)
	}
	h.stdout.Reset()
	runWorktreeReclaimLoopPass(h.ctx, h.store, h.worker, h.tracker, "", none, &h.stdout, now.Add(2*time.Minute), now.Add(2*time.Minute))
	if _, err := os.Lstat(transient.Path); err != nil {
		t.Fatalf("transient trash was retried before backoff elapsed: err=%v", err)
	}

	quarantines := func(item db.PendingCleanupTrash) int {
		t.Helper()
		events, err := h.store.ListJobEvents(h.ctx, item.JobID)
		if err != nil {
			t.Fatalf("ListJobEvents(%s): %v", item.JobID, err)
		}
		count := 0
		for _, ev := range events {
			if ev.Kind == workflow.CleanupTrashQuarantinedEvent && ev.Message == item.Path {
				count++
			}
		}
		return count
	}
	pass := func(steps int) {
		for step := 0; step < steps; step++ {
			now = now.Add(2 * time.Hour)
			runWorktreeReclaimLoopPass(h.ctx, h.store, h.worker, h.tracker, "", none, &h.stdout, now, now)
		}
	}

	// Well past the attempt cap but younger than the quarantine age: a mount
	// outage looks like this, so the rows stay selectable.
	pass(cleanupTrashMaxAttempts + 4)
	if _, err := os.Lstat(transient.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transient trash did not recover after its pause: err=%v, log=%q", err, h.stdout.String())
	}
	for _, broken := range []db.PendingCleanupTrash{missingJob, badNonce} {
		if got := quarantines(broken); got != 0 {
			t.Fatalf("%s quarantined before %s", broken.JobID, cleanupTrashQuarantineAge)
		}
	}
	pass(4)
	for _, broken := range []db.PendingCleanupTrash{missingJob, badNonce} {
		if got := quarantines(broken); got != 1 {
			t.Fatalf("%s quarantined events = %d, want 1, log=%q", broken.JobID, got, h.stdout.String())
		}
	}
	if pending, err := h.store.PendingCleanupTrashes(h.ctx, 32, now.Add(24*time.Hour)); err != nil || len(pending) != 0 {
		t.Fatalf("PendingCleanupTrashes after quarantine = %+v, err=%v; want empty", pending, err)
	}

	// Further ticks emit zero output for the quarantined rows.
	h.stdout.Reset()
	for step := 0; step < 3; step++ {
		now = now.Add(2 * time.Hour)
		runWorktreeReclaimLoopPass(h.ctx, h.store, h.worker, h.tracker, "", none, &h.stdout, now, now)
	}
	if h.stdout.Len() != 0 {
		t.Fatalf("quarantined rows still produced output on later ticks: %q", h.stdout.String())
	}

	// Busy checkout deferrals must NOT burn the quarantine cap.
	busyItem, _ := seedTrash("busy-safe", true, true)
	if admitted, _ := h.tracker.beginWithinLane(0, 0, "", "busy-holder", queueOrder{}, "owner/repo", "repo:owner/repo", ""); !admitted {
		t.Fatal("could not start busy holder")
	}
	for step := 0; step < cleanupTrashMaxAttempts+2; step++ {
		now = now.Add(2 * time.Hour)
		runWorktreeReclaimLoopPass(h.ctx, h.store, h.worker, h.tracker, "", none, &h.stdout, now, now)
	}
	h.tracker.end("busy-holder")
	now = now.Add(2 * time.Hour)
	runWorktreeReclaimLoopPass(h.ctx, h.store, h.worker, h.tracker, "", none, &h.stdout, now, now)
	if _, err := os.Lstat(busyItem.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("busy-deferred trash was quarantined instead of disposed after checkout freed: err=%v", err)
	}

	// An unavailable worktree mount must not quarantine either, however long it
	// lasts: the row is disposed once the mount is back.
	outage, _ := seedTrash("outage", true, true)
	configFile := config.PathsForHome(h.home).ConfigFile
	base, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(outage.Path))))
	down := fmt.Sprintf("\n[worktrees]\nroot = %q\nmount_point = %q\nmount_source = \"user@host:share\"\nmount_fstype = \"fuse.sshfs\"\n", root, root)
	if err := os.WriteFile(configFile, append(append([]byte{}, base...), down...), 0o600); err != nil {
		t.Fatal(err)
	}
	h.stdout.Reset()
	pass(24)
	if got := quarantines(outage); got != 0 || !strings.Contains(h.stdout.String(), workflow.ErrWorktreeRootUnavailable.Error()) {
		t.Fatalf("outage: quarantined %d times, want 0 and the unavailable root in the log=%q", got, h.stdout.String())
	}
	if err := os.WriteFile(configFile, base, 0o600); err != nil {
		t.Fatal(err)
	}
	pass(1)
	if _, err := os.Lstat(outage.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("trash was not disposed after the mount returned: err=%v, log=%q", err, h.stdout.String())
	}

	// Store-wide error (canceled context) must not quarantine a pending trash row.
	cancelItem, _ := seedTrash("cancel-safe", true, true)
	canceledCtx, cancel := context.WithCancel(h.ctx)
	cancel()
	for step := 0; step < cleanupTrashMaxAttempts+2; step++ {
		now = now.Add(2 * time.Hour)
		runWorktreeReclaimLoopPass(canceledCtx, h.store, h.worker, h.tracker, "", none, &h.stdout, now, now)
	}
	if pending, err := h.store.PendingCleanupTrashes(h.ctx, 32, now.Add(24*time.Hour)); err != nil || len(pending) != 1 || pending[0].JobID != cancelItem.JobID {
		t.Fatalf("store-wide error quarantined cancel-safe: pending=%+v, err=%v", pending, err)
	}
}

type fakeSQLiteError int

func (e fakeSQLiteError) Error() string { return "sqlite error" }
func (e fakeSQLiteError) Code() int     { return int(e) }

func TestCleanupTrashDeferred(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"database full", fmt.Errorf("add event: %w", fakeSQLiteError(13)), true},
		{"extended busy code", fakeSQLiteError(5 | 2<<8), true},
		{"closed store", errors.New("sql: database is closed"), true},
		{"checkout lock held elsewhere", fmt.Errorf("dispose: %w", workflow.BlockedError{Reason: "This checkout is already being mutated by another Gitmoot task. Run tasks sequentially or enable per-task worktrees for parallel implementation."}), true},
		{"constraint on this row", fakeSQLiteError(19), false},
		{"another block", workflow.BlockedError{Reason: "no registered checkout"}, false},
		{"not the recorded worktree", errors.New("nonce mismatch"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanupTrashDeferred(tc.err); got != tc.want {
				t.Fatalf("cleanupTrashDeferred(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
