package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// fairnessAdapter holds every delivered job until the test releases it, so the
// test decides when a host slot frees.
type fairnessAdapter struct {
	mu        sync.Mutex
	release   map[string]chan struct{}
	delivered []string
	released  map[string]bool
	open      bool // every job, delivered or not, returns at once
}

func newFairnessAdapter() *fairnessAdapter {
	return &fairnessAdapter{release: map[string]chan struct{}{}, released: map[string]bool{}}
}

func (a *fairnessAdapter) gate(jobID string) chan struct{} {
	ch, ok := a.release[jobID]
	if !ok {
		ch = make(chan struct{})
		a.release[jobID] = ch
		if a.open {
			close(ch)
		}
	}
	return ch
}

func (a *fairnessAdapter) Name() string { return "fairness-fake" }

func (a *fairnessAdapter) Start(context.Context, runtime.StartRequest) (runtime.StartResult, error) {
	return runtime.StartResult{RuntimeRef: "550e8400-e29b-41d4-a716-446655440000"}, nil
}

func (a *fairnessAdapter) Validate(context.Context, runtime.Agent) error { return nil }

func (a *fairnessAdapter) Deliver(ctx context.Context, _ runtime.Agent, job runtime.Job) (runtime.Result, error) {
	a.mu.Lock()
	a.delivered = append(a.delivered, job.ID)
	ch := a.gate(job.ID)
	a.mu.Unlock()
	select {
	case <-ch:
		return runtime.Result{Raw: poolSchedulerAskResult}, nil
	case <-ctx.Done():
		return runtime.Result{}, ctx.Err()
	}
}

func (a *fairnessAdapter) Health(context.Context, runtime.Agent) error { return nil }

func (a *fairnessAdapter) Capabilities(context.Context) ([]string, error) { return nil, nil }

// releaseOldest lets the oldest delivered, unreleased job finish and returns
// its id ("" when none is held).
func (a *fairnessAdapter) releaseOldest() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, id := range a.delivered {
		if !a.released[id] {
			a.released[id] = true
			close(a.gate(id))
			return id
		}
	}
	return ""
}

// releaseID lets jobID finish (now, or at once when it is delivered).
func (a *fairnessAdapter) releaseID(jobID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.released[jobID] {
		a.released[jobID] = true
		close(a.gate(jobID))
	}
}

func (a *fairnessAdapter) wasDelivered(jobID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Contains(a.delivered, jobID)
}

func (a *fairnessAdapter) releaseAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open = true
	for id, ch := range a.release {
		if !a.released[id] {
			a.released[id] = true
			close(ch)
		}
	}
}

func deliveredSnapshot(a *fairnessAdapter) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.delivered)
}

// fairnessHarness is a daemon store with one "audit" agent allowed on every
// repo, driven by whole worker sweeps over a shared tracker.
type fairnessHarness struct {
	t       *testing.T
	ctx     context.Context
	store   *db.Store
	adapter *fairnessAdapter
	worker  jobWorker
	tracker *inflightJobTracker
	locks   *repoCheckoutLocks
	workers int
	base    time.Time
	pr      int
}

func newFairnessHarness(t *testing.T, usePool bool, workers int, repos ...string) *fairnessHarness {
	t.Helper()
	restore := poolRequeryInterval
	poolRequeryInterval = 20 * time.Millisecond
	t.Cleanup(func() { poolRequeryInterval = restore })
	ctx, cancel := context.WithCancel(context.Background())
	store := daemonWorkerStore(t)
	for _, repo := range repos {
		seedDaemonWorkerRepo(t, store, repo, t.TempDir())
	}
	seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "unused", []string{"ask"}, repos[0])
	for _, repo := range repos[1:] {
		if err := store.AllowAgentRepo(ctx, "audit", repo); err != nil {
			t.Fatalf("AllowAgentRepo: %v", err)
		}
	}
	adapter := newFairnessAdapter()
	h := &fairnessHarness{
		t: t, ctx: ctx, store: store, adapter: adapter,
		worker:  poolSchedulerWorker(t, store, adapter, usePool),
		tracker: newInflightJobTracker(ctx), locks: &repoCheckoutLocks{},
		workers: workers, base: time.Now().UTC().Add(-time.Minute),
	}
	t.Cleanup(func() {
		adapter.releaseAll()
		cancel()
		h.tracker.drain(io.Discard, 5*time.Second)
	})
	return h
}

func fairnessMode(usePool bool) string {
	if usePool {
		return "Pool"
	}
	return "Barrier"
}

// enqueue queues an ask job of repo stamped created_at = base+offset. With
// worktree it runs in a worktree of its own (a checkout key no other job
// shares); without, it runs in the repo's registered checkout.
func (h *fairnessHarness) enqueue(id, repo string, offset time.Duration, worktree bool) {
	h.t.Helper()
	h.pr++
	request := workflow.JobRequest{ID: id, Agent: "audit", Action: "ask", Repo: repo, Branch: "main", PullRequest: h.pr}
	if worktree {
		request.WorktreePath = filepath.Join(h.t.TempDir(), "wt-"+id)
	}
	enqueueDaemonWorkerJob(h.t, h.store, request)
	if err := h.store.ExecForTest(h.ctx, "UPDATE jobs SET created_at = ? WHERE id = ?", h.base.Add(offset).Format("2006-01-02 15:04:05"), id); err != nil {
		h.t.Fatalf("stamp created_at: %v", err)
	}
}

func (h *fairnessHarness) sweep() {
	h.t.Helper()
	if err := runEnabledRepoWorkerTicksTracked(h.ctx, h.store, h.worker, h.workers, "", io.Discard, time.Now(), h.locks, h.tracker); err != nil {
		h.t.Fatalf("sweep: %v", err)
	}
}

func (h *fairnessHarness) delivered(ids ...string) bool {
	for _, id := range ids {
		if !h.adapter.wasDelivered(id) {
			return false
		}
	}
	return true
}

func (h *fairnessHarness) waitDelivered(ids ...string) {
	h.t.Helper()
	if !waitForCondition(h.t, 5*time.Second, func() bool { return h.delivered(ids...) }) {
		h.t.Fatalf("setup: delivered = %v, want %v running", deliveredSnapshot(h.adapter), ids)
	}
}

func (h *fairnessHarness) waiter(repo string) string {
	h.tracker.mu.Lock()
	defer h.tracker.mu.Unlock()
	return h.tracker.hostWaiters[repo].jobID
}

func (h *fairnessHarness) waitWaiter(repo, jobID string) {
	h.t.Helper()
	if !waitForCondition(h.t, 5*time.Second, func() bool { return h.waiter(repo) == jobID }) {
		h.t.Fatalf("setup: %s host-slot waiter = %q, want %q", repo, h.waiter(repo), jobID)
	}
}

func (h *fairnessHarness) release(jobID string) {
	h.t.Helper()
	h.adapter.releaseID(jobID)
	if !waitForCondition(h.t, 5*time.Second, func() bool { return !h.tracker.inflightJob(jobID) }) {
		h.t.Fatalf("%s still in flight after release", jobID)
	}
}

// TestDispatchFairnessAcrossRepos2827 pins #2827: a queued job of a repo late
// in the sweep's (alphabetical) repo order must get a freed host slot while
// earlier repos keep a steady stream of NEWER work queued. Before the fix the
// sweep walked repos in fixed order and the first repo to look took every freed
// slot (in pool mode the live pass of the repo whose job finished took it at
// once), so the late repo's job was declined with "no dispatch slots: limit=0"
// for as long as the stream lasted.
func TestDispatchFairnessAcrossRepos2827(t *testing.T) {
	for _, usePool := range []bool{false, true} {
		t.Run(fairnessMode(usePool), func(t *testing.T) {
			const workers = 2
			h := newFairnessHarness(t, usePool, workers, "owner/repo-a", "owner/repo-b", "owner/repo-c")

			// repo-a fills both host slots.
			h.enqueue("fair-a-1", "owner/repo-a", 0, true)
			h.enqueue("fair-a-2", "owner/repo-a", time.Second, true)
			h.sweep()
			h.waitDelivered("fair-a-1", "fair-a-2")
			// repo-c's job is now the oldest queued job on the host; repo-a and
			// repo-b each have newer work queued.
			const late = "fair-c-1"
			h.enqueue(late, "owner/repo-c", 2*time.Second, true)
			h.enqueue("fair-a-3", "owner/repo-a", 10*time.Second, true)
			h.enqueue("fair-b-1", "owner/repo-b", 10*time.Second, true)
			h.sweep()

			dispatched := func() bool { return h.tracker.inflightJob(late) || h.adapter.wasDelivered(late) }
			const maxTicks = 3
			for tick := 1; tick <= maxTicks; tick++ {
				var freed string
				if !waitForCondition(t, 5*time.Second, func() bool { freed = h.adapter.releaseOldest(); return freed != "" }) {
					t.Fatalf("tick %d: no in-flight job to release", tick)
				}
				if !waitForCondition(t, 5*time.Second, func() bool { return !h.tracker.inflightJob(freed) }) {
					t.Fatalf("tick %d: %s still in flight after release", tick, freed)
				}
				// Let a live pool pass refill the freed slot if it is going to.
				waitForCondition(t, 300*time.Millisecond, func() bool { return h.tracker.total() == workers })
				// The steady stream: newer work for the earlier repos every tick.
				h.enqueue(fmt.Sprintf("fair-a-%d", tick+3), "owner/repo-a", time.Duration(10+tick)*time.Second, true)
				h.enqueue(fmt.Sprintf("fair-b-%d", tick+1), "owner/repo-b", time.Duration(10+tick)*time.Second, true)
				h.sweep()
				if waitForCondition(t, time.Second, dispatched) {
					return
				}
			}
			job, err := h.store.GetJob(h.ctx, late)
			state := "<unknown>"
			if err == nil {
				state = job.State
			}
			t.Fatalf("%s (oldest queued job, repo late in sweep order) not dispatched within %d freed host slots; state=%s, delivered=%v", late, maxTicks, state, deliveredSnapshot(h.adapter))
		})
	}
}

// TestWaiterKeepsNoSlotItsRepoCannotUseFairness2827: a waiter keeps a host
// slot only if its own repo could take it. With workers=1, repo-a at
// max_parallel=2 has a host cap of 2 and repo-b one of 1. While a job of
// repo-a runs, repo-b's older waiter cannot start under its own cap, so the
// second slot belongs to repo-a's next job. Counting the waiter against it
// idled that slot for as long as the first job ran.
func TestWaiterKeepsNoSlotItsRepoCannotUseFairness2827(t *testing.T) {
	for _, usePool := range []bool{false, true} {
		t.Run(fairnessMode(usePool), func(t *testing.T) {
			h := newFairnessHarness(t, usePool, 1, "owner/repo-a", "owner/repo-b")
			h.worker.ConfigHome = writeRepoConcurrencyConfigHome(t, "\n[repos.\"owner/repo-a\"]\nmax_parallel = 2\n")
			h.worker.ConfigHomeExplicit = true

			h.enqueue("fair-a-1", "owner/repo-a", 0, true)
			h.sweep()
			h.waitDelivered("fair-a-1")
			h.enqueue("fair-b-1", "owner/repo-b", time.Second, true)
			h.sweep()
			h.waitWaiter("owner/repo-b", "fair-b-1")

			h.enqueue("fair-a-2", "owner/repo-a", 2*time.Second, true)
			h.sweep()
			if !waitForCondition(t, 2*time.Second, func() bool { return h.delivered("fair-a-2") }) {
				t.Fatalf("fair-a-2 not dispatched into repo-a's second slot: a waiter repo-b cannot start kept it; delivered=%v, repo-b waiter=%q", deliveredSnapshot(h.adapter), h.waiter("owner/repo-b"))
			}
			if h.delivered("fair-b-1") {
				t.Fatalf("fair-b-1 started past repo-b's host cap of 1; delivered=%v", deliveredSnapshot(h.adapter))
			}
		})
	}
}

// TestSameSecondWaitersFollowQueueOrderFairness2827: waiters queued in the
// same second take a freed host slot in the queue's own order, created_at then
// rowid, not job id. fair-z is inserted before fair-a in the same second, so
// the queue runs fair-z first; ordering by id handed the slot to fair-a.
func TestSameSecondWaitersFollowQueueOrderFairness2827(t *testing.T) {
	for _, usePool := range []bool{false, true} {
		t.Run(fairnessMode(usePool), func(t *testing.T) {
			h := newFairnessHarness(t, usePool, 1, "owner/repo-a", "owner/repo-b", "owner/repo-c")

			h.enqueue("fair-x-1", "owner/repo-a", 0, true)
			h.sweep()
			h.waitDelivered("fair-x-1")
			h.enqueue("fair-z", "owner/repo-b", time.Second, true)
			h.enqueue("fair-a", "owner/repo-c", time.Second, true)
			h.sweep()
			h.waitWaiter("owner/repo-b", "fair-z")
			h.waitWaiter("owner/repo-c", "fair-a")

			h.release("fair-x-1")
			h.sweep()
			if !waitForCondition(t, 2*time.Second, func() bool { return h.delivered("fair-z") }) {
				t.Fatalf("fair-z (first in queue order) did not get the freed slot; delivered=%v", deliveredSnapshot(h.adapter))
			}
			if h.delivered("fair-a") {
				t.Fatalf("fair-a (queued after fair-z in the same second) started on a one-slot host; delivered=%v", deliveredSnapshot(h.adapter))
			}
		})
	}
}

// TestHostStarvedPoolPassRoutesNothingFairness2827: a pool pass with no host
// slot reads the queue only to name its waiter. It must not run the dispatch
// preflight, which in the disk guard's warning band persists a remote route on
// a queued review: the route would stand even if disk recovered before a slot
// freed.
func TestHostStarvedPoolPassRoutesNothingFairness2827(t *testing.T) {
	ctx, store, worker := diskGuardRemoteFixture(t, true, 4)
	queueDiskGuardJob(t, ctx, store, "auto-review", "rev-omp", "review", "")
	tracker := newInflightJobTracker(ctx)
	// Another repo's job holds the host's only slot.
	tracker.mu.Lock()
	tracker.jobs["busy"] = inflightDispatch{repo: "owner/other"}
	tracker.perRepo["owner/other"]++
	tracker.mu.Unlock()

	if err := runQueuedJobsForRepoPoolTracked(ctx, worker, 1, 1, "owner/repo", "", tracker); err != nil {
		t.Fatalf("pool pass: %v", err)
	}
	if got := storedBackend(t, ctx, store, "auto-review"); got == "remote" {
		t.Fatal("a pool pass with no host slot persisted a remote route on a queued review")
	}
	tracker.mu.Lock()
	waiter := tracker.hostWaiters["owner/repo"].jobID
	tracker.mu.Unlock()
	if waiter != "auto-review" {
		t.Fatalf("host-slot waiter = %q, want auto-review: the starved pass must still name it", waiter)
	}
	// Control: the fixture is in the warning band, so a dispatch scan routes it.
	pendingIDs(t, ctx, worker)
	if got := storedBackend(t, ctx, store, "auto-review"); got != "remote" {
		t.Fatalf("control: a dispatch scan left auto-review on %q, want remote; the fixture is not in the warning band", got)
	}
}

// TestPoolHandoffDropsBlockedRepoWaiterFairness2827: a warm switch to pool
// keeps a repo from dispatching while its tracked barrier jobs still run
// (tryBeginPool refuses). Its waiter must go with it, or it keeps a slot from
// every other repo's newer job until it expires.
func TestPoolHandoffDropsBlockedRepoWaiterFairness2827(t *testing.T) {
	h := newFairnessHarness(t, false, 2, "owner/repo-a", "owner/repo-b")
	h.enqueue("fair-a-1", "owner/repo-a", 0, true)
	h.enqueue("fair-b-1", "owner/repo-b", 0, true)
	h.sweep()
	h.waitDelivered("fair-a-1", "fair-b-1")
	h.enqueue("fair-b-2", "owner/repo-b", time.Second, true)
	h.sweep()
	h.waitWaiter("owner/repo-b", "fair-b-2")

	h.worker.UsePool = true
	h.release("fair-a-1")
	h.enqueue("fair-a-2", "owner/repo-a", 2*time.Second, true)
	for sweep := 0; sweep < 3 && !h.delivered("fair-a-2"); sweep++ {
		h.sweep()
		waitForCondition(t, 500*time.Millisecond, func() bool { return h.delivered("fair-a-2") })
	}
	if !h.delivered("fair-a-2") {
		t.Fatalf("fair-a-2 never got the free slot: repo-b, which cannot dispatch until its barrier job ends, kept waiter %q; delivered=%v", h.waiter("owner/repo-b"), deliveredSnapshot(h.adapter))
	}
}

// TestPoolIsolationWaitsForHostSlotFairness2827: the pool isolates a job only
// when admission would take it. While an older waiter of another repo keeps
// the only free host slot, a job blocked on its repo's checkout must not get a
// worktree allocated (and its payload rewritten) only to be refused.
func TestPoolIsolationWaitsForHostSlotFairness2827(t *testing.T) {
	var attempts atomic.Int64
	restore := poolIsolationAttemptObserver
	poolIsolationAttemptObserver = func(jobID string) {
		if jobID == "fair-a-2" {
			attempts.Add(1)
		}
	}
	t.Cleanup(func() { poolIsolationAttemptObserver = restore })
	h := newFairnessHarness(t, true, 2, "owner/repo-a", "owner/repo-b", "owner/repo-c")
	h.worker.ConfigHome = t.TempDir() // enables isolation

	h.enqueue("fair-a-1", "owner/repo-a", 0, false)
	h.enqueue("fair-c-1", "owner/repo-c", 0, true)
	h.sweep()
	h.waitDelivered("fair-a-1", "fair-c-1")
	h.enqueue("fair-b-1", "owner/repo-b", time.Second, false)
	h.sweep()
	h.waitWaiter("owner/repo-b", "fair-b-1")

	// fair-a-2 shares repo-a's checkout with fair-a-1, so only isolation could
	// run it; the slot fair-c-1 frees is fair-b-1's.
	h.enqueue("fair-a-2", "owner/repo-a", 2*time.Second, false)
	h.release("fair-c-1")
	time.Sleep(300 * time.Millisecond)
	if n := attempts.Load(); n != 0 {
		t.Fatalf("fair-a-2 was isolated %d times while the only free host slot was kept for older fair-b-1", n)
	}

	h.sweep()
	h.waitDelivered("fair-b-1")
	h.release("fair-b-1")
	if !waitForCondition(t, 3*time.Second, func() bool { return attempts.Load() > 0 }) {
		t.Fatal("no isolation attempt for fair-a-2 once a host slot was free for it; the scenario never reached the isolation path")
	}
}

// TestWaiterFollowsWarmWorkerDecreaseFairness2827: a waiter's ceilings are
// read live, not stored with it. With workers=2 and repo-a at max_parallel=2,
// repo-b names a waiter while repo-a fills both slots. A warm reload lowers
// workers to 1: repo-b's cap is now 1 and the one job still running fills it,
// so the slot repo-a's finished job frees is repo-a's. A waiter keeping the cap
// it was named under (2) kept that slot idle for as long as it stood.
func TestWaiterFollowsWarmWorkerDecreaseFairness2827(t *testing.T) {
	for _, usePool := range []bool{false, true} {
		t.Run(fairnessMode(usePool), func(t *testing.T) {
			h := newFairnessHarness(t, usePool, 2, "owner/repo-a", "owner/repo-b")
			h.worker.ConfigHome = writeRepoConcurrencyConfigHome(t, "\n[repos.\"owner/repo-a\"]\nmax_parallel = 2\n")
			h.worker.ConfigHomeExplicit = true

			h.enqueue("fair-a-1", "owner/repo-a", 0, true)
			h.enqueue("fair-a-2", "owner/repo-a", time.Second, true)
			h.sweep()
			h.waitDelivered("fair-a-1", "fair-a-2")
			h.enqueue("fair-b-1", "owner/repo-b", 2*time.Second, true)
			h.sweep()
			h.waitWaiter("owner/repo-b", "fair-b-1")

			h.enqueue("fair-a-3", "owner/repo-a", 3*time.Second, true)
			h.workers = 1
			h.release("fair-a-1")
			h.sweep()
			if !waitForCondition(t, 2*time.Second, func() bool { return h.delivered("fair-a-3") }) {
				t.Fatalf("fair-a-3 not dispatched into repo-a's freed slot after workers dropped to 1: repo-b's waiter kept a slot repo-b can no longer use; delivered=%v, repo-b waiter=%q", deliveredSnapshot(h.adapter), h.waiter("owner/repo-b"))
			}
			if h.delivered("fair-b-1") {
				t.Fatalf("fair-b-1 started past repo-b's host cap of 1; delivered=%v", deliveredSnapshot(h.adapter))
			}
		})
	}
}

// TestErroredPoolDropsItsWaiterFairness2827: a pool pass whose worker failed
// stops selecting and only drains its other workers. Its waiter must go at
// that point: repo-a's pass errors on fair-a-1 while fair-a-2 still runs, and
// the slot fair-a-1 freed belongs to repo-b's job, not to repo-a's waiter
// nobody will start until fair-a-2 finishes (or the waiter expires).
func TestErroredPoolDropsItsWaiterFairness2827(t *testing.T) {
	h := newFairnessHarness(t, true, 3, "owner/repo-a", "owner/repo-b", "owner/repo-c")
	previous := poolJobRunner
	poolJobRunner = func(ctx context.Context, worker jobWorker, job db.Job) error {
		err := previous(ctx, worker, job)
		if job.ID == "fair-a-1" {
			return errors.New("fairness probe: worker failed")
		}
		return err
	}
	t.Cleanup(func() { poolJobRunner = previous })

	h.enqueue("fair-a-1", "owner/repo-a", 0, true)
	h.enqueue("fair-a-2", "owner/repo-a", time.Second, true)
	h.enqueue("fair-c-1", "owner/repo-c", 2*time.Second, true)
	h.sweep()
	h.waitDelivered("fair-a-1", "fair-a-2", "fair-c-1")
	h.enqueue("fair-a-3", "owner/repo-a", 3*time.Second, true)
	h.waitWaiter("owner/repo-a", "fair-a-3")
	h.enqueue("fair-b-1", "owner/repo-b", 4*time.Second, true)

	h.release("fair-a-1")
	if !waitForCondition(t, 2*time.Second, func() bool {
		h.sweep()
		return h.delivered("fair-b-1")
	}) {
		t.Fatalf("fair-b-1 not dispatched into the slot fair-a-1 freed: the errored repo-a pass kept its waiter; delivered=%v, repo-a waiter=%q", deliveredSnapshot(h.adapter), h.waiter("owner/repo-a"))
	}
	if h.delivered("fair-a-3") {
		t.Fatalf("the errored repo-a pass selected fair-a-3; delivered=%v", deliveredSnapshot(h.adapter))
	}
}

// TestUnrefreshedWaiterExpiresFairness2827: a waiter its repo stops
// refreshing (here repo-b is disabled, so no sweep looks at it) keeps its slot
// for at most hostSlotWaiterTTL after its last refresh, then the slot goes to
// the next job.
func TestUnrefreshedWaiterExpiresFairness2827(t *testing.T) {
	h := newFairnessHarness(t, false, 1, "owner/repo-a", "owner/repo-b")
	h.enqueue("fair-a-1", "owner/repo-a", 0, true)
	h.sweep()
	h.waitDelivered("fair-a-1")
	h.enqueue("fair-b-1", "owner/repo-b", time.Second, true)
	h.sweep()
	h.waitWaiter("owner/repo-b", "fair-b-1")
	h.tracker.mu.Lock()
	lastRefresh := h.tracker.hostWaiters["owner/repo-b"].seen
	h.tracker.mu.Unlock()
	if err := h.store.SetRepoEnabled(h.ctx, "owner/repo-b", false); err != nil {
		t.Fatalf("SetRepoEnabled: %v", err)
	}

	h.enqueue("fair-a-2", "owner/repo-a", 2*time.Second, true)
	h.release("fair-a-1")
	h.sweep()
	if h.delivered("fair-a-2") {
		t.Fatalf("fair-a-2 took the slot repo-b's live waiter keeps; the scenario does not exercise expiry")
	}
	// A stale waiter may idle a slot for a few seconds, never minutes: the
	// bound is fixed here, not read from hostSlotWaiterTTL, plus one sweep
	// interval of slack because expiry is observed by a sweep.
	const staleBound = 5 * time.Second
	deadline := lastRefresh.Add(staleBound + daemonWorkerLoopInterval)
	for time.Now().Before(deadline) && !h.delivered("fair-a-2") {
		h.sweep()
		time.Sleep(50 * time.Millisecond)
	}
	if !waitForCondition(t, 500*time.Millisecond, func() bool { return h.delivered("fair-a-2") }) {
		t.Fatalf("fair-a-2 not dispatched within %s of repo-b's waiter's last refresh; repo-b waiter=%q", staleBound, h.waiter("owner/repo-b"))
	}
	if h.delivered("fair-b-1") {
		t.Fatalf("fair-b-1 of the disabled repo-b started; delivered=%v", deliveredSnapshot(h.adapter))
	}
}
