package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	// A job's created_at is its place in the queue, and a live pool pass may
	// read a job the moment it is inserted. Stamping it with an UPDATE after
	// the insert let a pass read the real insert time, later than every
	// stamped job, and order it last (#2890). The trigger writes the stamp in
	// the insert itself, so no reader ever sees an unstamped job.
	for _, statement := range []string{
		`CREATE TABLE fairness_stamps (id TEXT PRIMARY KEY, created_at TEXT NOT NULL)`,
		`CREATE TRIGGER fairness_stamp AFTER INSERT ON jobs
			WHEN EXISTS (SELECT 1 FROM fairness_stamps WHERE id = NEW.id)
			BEGIN
				UPDATE jobs SET created_at = (SELECT created_at FROM fairness_stamps WHERE id = NEW.id) WHERE id = NEW.id;
			END`,
	} {
		if err := store.ExecForTest(ctx, statement); err != nil {
			t.Fatalf("install created_at stamp: %v", err)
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

// stampNext makes the job id, inserted next, carry created_at = base+offset
// from its insert on.
func (h *fairnessHarness) stampNext(id string, offset time.Duration) {
	h.t.Helper()
	if err := h.store.ExecForTest(h.ctx, "INSERT INTO fairness_stamps (id, created_at) VALUES (?, ?)", id, h.base.Add(offset).Format("2006-01-02 15:04:05")); err != nil {
		h.t.Fatalf("stamp created_at: %v", err)
	}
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
	h.stampNext(id, offset)
	enqueueDaemonWorkerJob(h.t, h.store, request)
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

// waiter is repo's live host-slot waiter's job: "" when repo has none, or
// its entry was cleared or lapsed (it keeps no slot then).
func (h *fairnessHarness) waiter(repo string) string {
	h.tracker.mu.Lock()
	defer h.tracker.mu.Unlock()
	waiter := h.tracker.hostWaiters[repo]
	if time.Since(waiter.seen) > hostSlotWaiterTTL {
		return ""
	}
	return waiter.jobID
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

// TestPoolIsolationCandidateReservesAHostSlot2840: a job the pool would run
// out of its repo's held shared checkout in its own worktree waits for the
// host, not for that checkout, so its repo names it as the host-slot waiter.
// With three workers, repo-a holds its checkout with fair-a-1 and repo-b runs
// two jobs. Before the fix, waiter discovery declined fair-a-2 on repo-a's
// held checkout, so repo-a kept no slot and repo-b's live pool took every slot
// its jobs freed with newer work, for as long as repo-b had work queued.
func TestPoolIsolationCandidateReservesAHostSlot2840(t *testing.T) {
	var attempts atomic.Int64
	restore := poolIsolationAttemptObserver
	poolIsolationAttemptObserver = func(jobID string) {
		if jobID == "fair-a-2" {
			attempts.Add(1)
		}
	}
	t.Cleanup(func() { poolIsolationAttemptObserver = restore })
	h := newFairnessHarness(t, true, 3, "owner/repo-a", "owner/repo-b")
	h.worker.ConfigHome = t.TempDir() // enables isolation

	h.enqueue("fair-a-1", "owner/repo-a", 0, false)
	h.enqueue("fair-b-1", "owner/repo-b", 0, true)
	h.enqueue("fair-b-2", "owner/repo-b", 0, true)
	h.sweep()
	h.waitDelivered("fair-a-1", "fair-b-1", "fair-b-2")

	// fair-a-2 shares repo-a's checkout with fair-a-1, so only isolation runs
	// it, and it is older than any work repo-b queues from here on.
	h.enqueue("fair-a-2", "owner/repo-a", time.Second, false)
	h.sweep()
	h.waitWaiter("owner/repo-a", "fair-a-2")

	h.enqueue("fair-b-3", "owner/repo-b", 10*time.Second, true)
	h.release("fair-b-1")
	if !waitForCondition(t, 3*time.Second, func() bool { return attempts.Load() > 0 }) {
		t.Fatalf("no isolation attempt for fair-a-2 once repo-b freed a slot; repo-a waiter=%q, delivered=%v", h.waiter("owner/repo-a"), deliveredSnapshot(h.adapter))
	}
	if h.delivered("fair-b-3") {
		t.Fatalf("repo-b's newer fair-b-3 took the slot kept for older fair-a-2; delivered=%v", deliveredSnapshot(h.adapter))
	}
}

// TestBackedOffIsolationCandidateKeepsNoHostSlot2840 (#2883 review): a job
// whose isolation allocation failed is skipped by its pool pass until the
// backoff ends, so it must not be named the host-slot waiter meanwhile. Here
// the allocation fails (the harness checkout is no git repository) and the
// backoff is a minute: once the host fills again, the next slot repo-b frees
// is repo-b's, not kept idle for fair-a-2.
func TestBackedOffIsolationCandidateKeepsNoHostSlot2840(t *testing.T) {
	restoreBackoff := poolIsolationRetryBackoff
	poolIsolationRetryBackoff = time.Minute
	t.Cleanup(func() { poolIsolationRetryBackoff = restoreBackoff })
	var attempts atomic.Int64
	restore := poolIsolationAttemptObserver
	poolIsolationAttemptObserver = func(jobID string) {
		if jobID == "fair-a-2" {
			attempts.Add(1)
		}
	}
	t.Cleanup(func() { poolIsolationAttemptObserver = restore })
	var wakes atomic.Int64
	restoreWakes := poolRequeryObserver
	poolRequeryObserver = func() { wakes.Add(1) }
	t.Cleanup(func() { poolRequeryObserver = restoreWakes })
	h := newFairnessHarness(t, true, 3, "owner/repo-a", "owner/repo-b")
	h.worker.ConfigHome = t.TempDir() // enables isolation

	h.enqueue("fair-a-1", "owner/repo-a", 0, false)
	h.enqueue("fair-b-1", "owner/repo-b", 0, true)
	h.enqueue("fair-b-2", "owner/repo-b", 0, true)
	h.sweep()
	h.waitDelivered("fair-a-1", "fair-b-1", "fair-b-2")
	h.enqueue("fair-a-2", "owner/repo-a", time.Second, false)
	h.sweep()
	h.waitWaiter("owner/repo-a", "fair-a-2")

	h.enqueue("fair-b-3", "owner/repo-b", 10*time.Second, true)
	h.release("fair-b-1")
	if !waitForCondition(t, 3*time.Second, func() bool { return attempts.Load() > 0 }) {
		t.Fatal("setup: no isolation attempt for fair-a-2, so it never entered the backoff")
	}
	// The slot the failed isolation could not use goes to repo-b's ready job.
	h.waitDelivered("fair-b-3")
	// With the host full again, let both live pool passes look at the queue
	// on their bound: repo-a's pass must not name the backed-off fair-a-2.
	from := wakes.Load()
	if !waitForCondition(t, 3*time.Second, func() bool { return wakes.Load() >= from+6 }) {
		t.Fatal("setup: the pool passes stopped re-querying")
	}
	if waiter := h.waiter("owner/repo-a"); waiter == "fair-a-2" {
		t.Fatalf("repo-a named fair-a-2 its host-slot waiter while its isolation was backed off")
	}

	h.enqueue("fair-b-4", "owner/repo-b", 11*time.Second, true)
	h.release("fair-b-2")
	if !waitForCondition(t, 3*time.Second, func() bool { return h.delivered("fair-b-4") }) {
		t.Fatalf("repo-b's fair-b-4 did not get the freed slot while fair-a-2 was backed off; repo-a waiter=%q, delivered=%v", h.waiter("owner/repo-a"), deliveredSnapshot(h.adapter))
	}
}

// TestRuntimeLockedIsolationCandidateKeepsNoHostSlot2840 (#2883 review): the
// pool skips an isolation candidate whose runtime session a foreground run
// holds in the store, a lock the tracker never sees. Waiter discovery asks
// the pool's own isolation decision, so it must not name that job either:
// the slot repo-b frees is repo-b's, not kept for a job repo-a would skip.
func TestRuntimeLockedIsolationCandidateKeepsNoHostSlot2840(t *testing.T) {
	var wakes atomic.Int64
	restoreWakes := poolRequeryObserver
	poolRequeryObserver = func() { wakes.Add(1) }
	t.Cleanup(func() { poolRequeryObserver = restoreWakes })
	h := newFairnessHarness(t, true, 3, "owner/repo-a", "owner/repo-b")
	h.worker.ConfigHome = t.TempDir() // enables isolation

	h.enqueue("fair-a-1", "owner/repo-a", 0, false)
	h.enqueue("fair-b-1", "owner/repo-b", 0, true)
	h.enqueue("fair-b-2", "owner/repo-b", 0, true)
	h.sweep()
	h.waitDelivered("fair-a-1", "fair-b-1", "fair-b-2")
	// fair-a-2 runs on a runtime session of its own (a per-job override), and
	// a foreground run holds that session's lock in the store.
	h.pr++
	h.stampNext("fair-a-2", time.Second)
	enqueueDaemonWorkerJob(t, h.store, workflow.JobRequest{
		ID: "fair-a-2", Agent: "audit", Action: "ask", Repo: "owner/repo-a", Branch: "main", PullRequest: h.pr,
		RuntimeOverride: "omp", RuntimeOverrideRef: "fg-session",
	})
	job, err := h.store.GetJob(h.ctx, "fair-a-2")
	if err != nil {
		t.Fatal(err)
	}
	key := queuedJobRuntimeResourceKey(h.ctx, h.store, job)
	if key == "" {
		t.Fatal("setup: fair-a-2 has no runtime session key")
	}
	hostname, _ := os.Hostname()
	now := time.Now().UTC()
	if acquired, err := h.store.AcquireResourceLock(h.ctx, db.ResourceLock{
		ResourceKey: key, OwnerJobID: "foreground-ask", OwnerToken: "token-fg",
		OwnerPID: int64(os.Getpid()), OwnerHostname: hostname, ExpiresAt: now.Add(time.Hour).Format(time.RFC3339Nano),
	}, now); err != nil || !acquired {
		t.Fatalf("AcquireResourceLock acquired=%v err=%v", acquired, err)
	}
	h.sweep()
	from := wakes.Load()
	if !waitForCondition(t, 3*time.Second, func() bool { return wakes.Load() >= from+6 }) {
		t.Fatal("setup: the pool passes stopped re-querying")
	}
	if waiter := h.waiter("owner/repo-a"); waiter == "fair-a-2" {
		t.Fatal("repo-a named fair-a-2 its host-slot waiter while a foreground run held its runtime session")
	}

	h.enqueue("fair-b-3", "owner/repo-b", 10*time.Second, true)
	h.release("fair-b-1")
	if !waitForCondition(t, 3*time.Second, func() bool { return h.delivered("fair-b-3") }) {
		t.Fatalf("repo-b's fair-b-3 did not get the freed slot; repo-a waiter=%q, delivered=%v", h.waiter("owner/repo-a"), deliveredSnapshot(h.adapter))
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

// TestWaiterHoldIsBoundedFairness2827: a reservation its repo can never use
// costs bounded time whatever keeps it alive. repo-b's waiter is refreshed
// for as long as the test runs (here a stand-in for a live pool pass that
// never acts), so the refresh TTL never ends it. It keeps the freed slot for
// at most the max hold, then fair-a-2 competes as it did before #2827 and
// gets the slot. Once fair-b-1 starts, repo-b's next waiter keeps a slot
// again: the hold is bounded per job, not per repo.
func TestWaiterHoldIsBoundedFairness2827(t *testing.T) {
	h := newFairnessHarness(t, false, 1, "owner/repo-a", "owner/repo-b")
	h.enqueue("fair-a-1", "owner/repo-a", 0, true)
	h.sweep()
	h.waitDelivered("fair-a-1")
	h.enqueue("fair-b-1", "owner/repo-b", time.Second, true)
	h.sweep()
	h.waitWaiter("owner/repo-b", "fair-b-1")

	// repo-b's selection is owned by a "pool pass" that refreshes its waiter
	// on every look and never starts it: repo-b's sweep tick yields to it.
	if !h.tracker.tryBeginPool("owner/repo-b") {
		t.Fatal("setup: could not stand in for repo-b's pool pass")
	}
	var poolEnded atomic.Bool
	endPool := func() {
		if poolEnded.CompareAndSwap(false, true) {
			h.tracker.endPool("owner/repo-b")
		}
	}
	t.Cleanup(endPool)
	stopTouch := make(chan struct{})
	touchDone := make(chan struct{})
	go func() {
		defer close(touchDone)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopTouch:
				return
			case <-ticker.C:
				h.tracker.touchHostWaiter("owner/repo-b")
			}
		}
	}()
	var touchStopped atomic.Bool
	stopTouching := func() {
		if touchStopped.CompareAndSwap(false, true) {
			close(stopTouch)
			<-touchDone
		}
	}
	t.Cleanup(stopTouching)

	h.enqueue("fair-a-2", "owner/repo-a", 2*time.Second, true)
	h.release("fair-a-1")
	start := time.Now()
	h.sweep()
	if waitForCondition(t, 300*time.Millisecond, func() bool { return h.delivered("fair-a-2") }) {
		t.Fatalf("fair-a-2 took the slot repo-b's live waiter keeps; the scenario does not exercise the hold bound")
	}
	// The bound is fixed here, not read from hostSlotWaiterMaxHold, plus two
	// sweep intervals of slack: the hold starts on the release sweep and its
	// end is observed by a later one.
	const holdBound = 10 * time.Second
	deadline := start.Add(holdBound + 2*daemonWorkerLoopInterval)
	for time.Now().Before(deadline) && !h.delivered("fair-a-2") {
		h.sweep()
		time.Sleep(50 * time.Millisecond)
	}
	if !waitForCondition(t, 500*time.Millisecond, func() bool { return h.delivered("fair-a-2") }) {
		t.Fatalf("fair-a-2 not dispatched within %s of the slot freeing: repo-b's waiter %q, refreshed but never started, kept it; delivered=%v", holdBound, h.waiter("owner/repo-b"), deliveredSnapshot(h.adapter))
	}

	// repo-b's pass goes and fair-b-1 starts: its entry goes with it.
	stopTouching()
	endPool()
	h.release("fair-a-2")
	h.sweep()
	h.waitDelivered("fair-b-1")
	// repo-b's next waiter gets a fresh hold of its own.
	h.enqueue("fair-a-3", "owner/repo-a", 3*time.Second, true)
	h.release("fair-b-1")
	h.sweep()
	h.waitDelivered("fair-a-3")
	h.enqueue("fair-b-2", "owner/repo-b", 4*time.Second, true)
	h.sweep()
	h.waitWaiter("owner/repo-b", "fair-b-2")
	h.enqueue("fair-a-4", "owner/repo-a", 5*time.Second, true)
	h.release("fair-a-3")
	h.sweep()
	if !waitForCondition(t, 2*time.Second, func() bool { return h.delivered("fair-b-2") }) {
		t.Fatalf("fair-b-2 did not get the freed slot: repo-b's next waiter inherited fair-b-1's spent hold; delivered=%v", deliveredSnapshot(h.adapter))
	}
	if h.delivered("fair-a-4") {
		t.Fatalf("fair-a-4 started on a one-slot host ahead of older fair-b-2; delivered=%v", deliveredSnapshot(h.adapter))
	}
}

// TestPoolFollowsWarmWorkerIncreaseFairness2827: a live pool pass dispatches
// under the limits its waiter is judged by. With workers=2, repo-b and repo-c
// each run one job and repo-b's live pass names fair-b-2 its waiter. A warm
// reload raises workers to 3: the third slot is fair-b-2's, so the waiter
// keeps it from younger fair-a-1. A pass keeping the host cap it started with
// (2) never took it, and refreshed its waiter, so the slot idled.
func TestPoolFollowsWarmWorkerIncreaseFairness2827(t *testing.T) {
	h := newFairnessHarness(t, true, 2, "owner/repo-a", "owner/repo-b", "owner/repo-c")
	h.enqueue("fair-b-1", "owner/repo-b", 0, true)
	h.enqueue("fair-c-1", "owner/repo-c", 0, true)
	h.sweep()
	h.waitDelivered("fair-b-1", "fair-c-1")
	h.enqueue("fair-b-2", "owner/repo-b", time.Second, true)
	h.waitWaiter("owner/repo-b", "fair-b-2")

	h.enqueue("fair-a-1", "owner/repo-a", 2*time.Second, true)
	h.workers = 3
	h.sweep()
	if !waitForCondition(t, 2*time.Second, func() bool { return h.delivered("fair-b-2") }) {
		t.Fatalf("fair-b-2 not dispatched into the slot workers=3 added: repo-b's live pass kept host cap 2 while its waiter kept the slot; delivered=%v, repo-b waiter=%q", deliveredSnapshot(h.adapter), h.waiter("owner/repo-b"))
	}
	if h.delivered("fair-a-1") {
		t.Fatalf("fair-a-1 started past workers=3; delivered=%v", deliveredSnapshot(h.adapter))
	}
}

// TestWaiterKeepsTheLastSlotItsCapAllowsFairness2827: with workers=1,
// repo-a at max_parallel=2 has a host cap of 2 and repo-b one of 1. When the
// host's last job ends, repo-b's older waiter can start, but only if it starts
// first: once younger fair-a-2 runs, repo-b is at its cap again. So fair-a-2
// must wait for fair-b-1 and then runs beside it. Counting only whether a slot
// stayed for the asking repo handed it to repo-a, whose pass looks first, every
// time.
func TestWaiterKeepsTheLastSlotItsCapAllowsFairness2827(t *testing.T) {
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

			h.release("fair-a-1")
			if !waitForCondition(t, 2*time.Second, func() bool { return !h.tracker.poolRunning("owner/repo-a") }) {
				t.Fatal("setup: repo-a's pool pass did not end with its last job")
			}
			h.enqueue("fair-a-2", "owner/repo-a", 2*time.Second, true)
			// repo-a looks first. The sweep runs it first anyway, but a pool
			// pass selects on its own goroutine, so repo-b sits this sweep out
			// to make the order certain.
			if err := h.store.SetRepoEnabled(h.ctx, "owner/repo-b", false); err != nil {
				t.Fatalf("SetRepoEnabled: %v", err)
			}
			h.sweep()
			if !waitForCondition(t, 2*time.Second, func() bool {
				return h.tracker.inflightJob("fair-a-2") || !h.tracker.poolRunning("owner/repo-a")
			}) {
				t.Fatal("setup: repo-a's pass reached no decision on fair-a-2")
			}
			if err := h.store.SetRepoEnabled(h.ctx, "owner/repo-b", true); err != nil {
				t.Fatalf("SetRepoEnabled: %v", err)
			}
			h.sweep()
			if !waitForCondition(t, 2*time.Second, func() bool { return h.delivered("fair-b-1") }) {
				t.Fatalf("fair-b-1 (oldest queued) did not get the freed host: younger fair-a-2 started first and left repo-b at its cap of 1; delivered=%v", deliveredSnapshot(h.adapter))
			}
			h.sweep()
			if !waitForCondition(t, 2*time.Second, func() bool { return h.delivered("fair-a-2") }) {
				t.Fatalf("fair-a-2 not dispatched into repo-a's second slot beside fair-b-1; delivered=%v", deliveredSnapshot(h.adapter))
			}
		})
	}
}

// TestFailedWaiterReadKeepsPoolSelectingFairness2827: the zero-slot read a
// pool pass makes only to name its waiter is advisory. When it fails the pass
// names no waiter and keeps re-querying; it must not end selection, which left
// fair-a-2 queued until fair-a-1, however long, finished.
func TestFailedWaiterReadKeepsPoolSelectingFairness2827(t *testing.T) {
	var wakes atomic.Int64
	restoreObserver := poolRequeryObserver
	poolRequeryObserver = func() { wakes.Add(1) }
	t.Cleanup(func() { poolRequeryObserver = restoreObserver })
	h := newFairnessHarness(t, true, 2, "owner/repo-a")
	// No [remote_exec]: the remote lane is off, so a full host leaves the pass
	// no slot and it reads the queue only for its waiter.
	h.worker.ConfigHome = t.TempDir()
	// Another repo's job holds the second host slot.
	if !h.tracker.beginWithin(0, 0, "busy", queueOrder{}, "owner/other", "", "") {
		t.Fatal("setup: could not register the busy job")
	}
	t.Cleanup(func() { h.tracker.end("busy") })
	h.enqueue("fair-a-1", "owner/repo-a", 0, true)
	h.sweep()
	h.waitDelivered("fair-a-1")

	// A malformed incident row makes the role read fail: every queue read
	// with a job in scope fails, the waiter read included.
	now := time.Now().UTC()
	if err := h.store.UpsertOrgRoleUnavailableForRuntime(h.ctx, "review", "claude", "quota", now.Add(time.Hour), now); err != nil {
		t.Fatalf("seed incident: %v", err)
	}
	if err := h.store.ExecForTest(h.ctx, "UPDATE org_role_unavailable SET unavailable_until = 'not-a-time' WHERE role = 'review'"); err != nil {
		t.Fatalf("corrupt incident: %v", err)
	}
	h.enqueue("fair-a-2", "owner/repo-a", time.Second, true)
	baseline := wakes.Load()
	if !waitForCondition(t, 2*time.Second, func() bool { return wakes.Load() >= baseline+3 }) {
		t.Fatalf("repo-a's pool pass stopped re-querying after its waiter read failed (wakes %d -> %d); delivered=%v", baseline, wakes.Load(), deliveredSnapshot(h.adapter))
	}
	if got := h.waiter("owner/repo-a"); got != "" {
		t.Fatalf("a failed waiter read named waiter %q", got)
	}

	if err := h.store.ExecForTest(h.ctx, "DELETE FROM org_role_unavailable WHERE role = 'review'"); err != nil {
		t.Fatalf("repair incident: %v", err)
	}
	h.tracker.end("busy")
	if !waitForCondition(t, 2*time.Second, func() bool { return h.delivered("fair-a-2") }) {
		t.Fatalf("fair-a-2 not dispatched by repo-a's live pass once the store recovered and a slot freed; delivered=%v", deliveredSnapshot(h.adapter))
	}
	if !h.tracker.inflightJob("fair-a-1") {
		t.Fatal("fair-a-1 ended; the scenario needs the pass to still hold it")
	}
}

// TestPoolAdmissionFollowsMidAllocationDecreaseFairness2827: a live pool pass
// samples its limits before it allocates an isolation worktree, and a sweep
// may lower them while the allocation runs. Registration must honour the
// lower limit: with workers raised 1→2 the pass samples 2 and isolates
// fair-a-2 beside fair-a-1; a sweep publishes workers=1 during the
// allocation, so fair-a-2 must not start.
func TestPoolAdmissionFollowsMidAllocationDecreaseFairness2827(t *testing.T) {
	h := newFairnessHarness(t, true, 1, "owner/repo-a")
	h.worker.ConfigHome = t.TempDir() // enables isolation
	// A real checkout, so the allocation succeeds and admission decides.
	checkout := createDaemonWorkerGitCheckout(t, "main")
	seedDaemonWorkerRepo(t, h.store, "owner/repo-a", checkout)
	h.worker.CheckoutValidator = func(_ context.Context, _ db.Job, payload workflow.JobPayload, _ runtime.Agent) (string, error) {
		if isolated := strings.TrimSpace(payload.WorktreePath); payload.ReadOnlySeat && isolated != "" {
			return isolated, nil
		}
		return checkout, nil
	}
	var published atomic.Bool
	restore := poolIsolationAttemptObserver
	poolIsolationAttemptObserver = func(jobID string) {
		if jobID == "fair-a-2" && published.CompareAndSwap(false, true) {
			h.tracker.setDispatchLimits(1, nil)
		}
	}
	t.Cleanup(func() { poolIsolationAttemptObserver = restore })

	h.enqueue("fair-a-1", "owner/repo-a", 0, false)
	h.sweep()
	h.waitDelivered("fair-a-1")
	// fair-a-2 shares repo-a's checkout with fair-a-1: only isolation runs it.
	h.enqueue("fair-a-2", "owner/repo-a", time.Second, false)
	h.workers = 2
	h.sweep()
	if !waitForCondition(t, 3*time.Second, published.Load) {
		t.Fatal("no isolation attempt for fair-a-2 under workers=2; the scenario never reached the allocation")
	}
	if waitForCondition(t, 500*time.Millisecond, func() bool { return h.delivered("fair-a-2") }) {
		t.Fatalf("fair-a-2 started past workers=1, published while its worktree was allocated; delivered=%v", deliveredSnapshot(h.adapter))
	}
	if n := h.tracker.total(); n != 1 {
		t.Fatalf("%d local jobs in flight under workers=1", n)
	}
}

// TestWaiterHoldSurvivesRenominationFairness2827: a job's hold is bounded
// from the first time a slot was kept for it, whichever jobs its repo names
// in between. repo-b names fair-b-1, which keeps the freed slot; 5s later
// repo-b names fair-b-2 and then fair-b-1 again. fair-b-1's hold must still
// end hostSlotWaiterMaxHold after it began, not after the renomination.
func TestWaiterHoldSurvivesRenominationFairness2827(t *testing.T) {
	tracker := newInflightJobTracker(context.Background())
	tracker.setDispatchLimits(1, nil)
	t.Cleanup(func() { tracker.drain(io.Discard, time.Second) })
	b1 := hostSlotWaiter{jobID: "fair-b-1", order: queueOrder{createdAt: "2026-01-01 00:00:01", seq: 1}}
	b2 := hostSlotWaiter{jobID: "fair-b-2", order: queueOrder{createdAt: "2026-01-01 00:00:02", seq: 2}}
	a1 := queueOrder{createdAt: "2026-01-01 00:00:03", seq: 3}
	nominate := func(waiter hostSlotWaiter) {
		t.Helper()
		// The host must be full for a repo to name a waiter.
		if !tracker.beginWithin(1, 0, "busy", queueOrder{}, "owner/repo-c", "", "") {
			t.Fatal("setup: could not fill the host")
		}
		tracker.noteHostWaiter("owner/repo-b", 1, &waiter, false)
		tracker.end("busy")
		tracker.mu.Lock()
		got := tracker.hostWaiters["owner/repo-b"].jobID
		tracker.mu.Unlock()
		if got != waiter.jobID {
			t.Fatalf("setup: repo-b waiter = %q, want %q", got, waiter.jobID)
		}
	}
	probe := func() bool {
		if !tracker.beginWithin(1, 0, "fair-a-1", a1, "owner/repo-a", "", "") {
			return false
		}
		tracker.end("fair-a-1")
		return true
	}

	nominate(b1)
	start := time.Now()
	if probe() {
		t.Fatal("setup: younger fair-a-1 took the slot fair-b-1 keeps")
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { // repo-b's live pass refreshes its waiter on every look
		defer close(done)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				tracker.touchHostWaiter("owner/repo-b")
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })

	time.Sleep(hostSlotWaiterMaxHold / 2)
	nominate(b2)
	nominate(b1)
	time.Sleep(time.Until(start.Add(hostSlotWaiterMaxHold + 500*time.Millisecond)))
	if !probe() {
		t.Fatalf("fair-b-1 still kept the slot %s after its hold began: renaming it after fair-b-2 reset its hold", time.Since(start).Round(time.Millisecond))
	}
}

// TestWaiterKeptWhenItsSlotFreesMidPass2890: repo-a's pass samples its budget
// with the host full, and repo-b frees a slot while the pass reads its queue.
// Neither waiter discovery's free-slot check nor naming the same job may then
// clear repo-a's live reservation: clearing handed the slot it waited for to
// the first other repo to look (race flake of
// TestPoolIsolationCandidateReservesAHostSlot2840). A pass that was not
// host-starved (it had a slot and deferred the job, e.g. memory admission)
// still clears, and a cleared waiter is not revived by a starved naming.
func TestWaiterKeptWhenItsSlotFreesMidPass2890(t *testing.T) {
	tracker := newInflightJobTracker(context.Background())
	tracker.setDispatchLimits(1, nil)
	t.Cleanup(func() { tracker.drain(io.Discard, time.Second) })
	a2 := hostSlotWaiter{jobID: "fair-a-2", order: queueOrder{createdAt: "2026-01-01 00:00:01", seq: 1}, checkoutKey: isolatedWaiterKeyPrefix + "fair-a-2"}
	b3 := queueOrder{createdAt: "2026-01-01 00:00:10", seq: 2}
	probe := func() bool {
		if !tracker.beginWithin(1, 0, "fair-b-3", b3, "owner/repo-b", "", "") {
			return false
		}
		tracker.end("fair-b-3")
		return true
	}

	if !tracker.beginWithin(1, 0, "fair-b-1", queueOrder{}, "owner/repo-b", "", "") {
		t.Fatal("setup: could not fill the host")
	}
	tracker.noteHostWaiter("owner/repo-a", 1, &a2, false)
	tracker.end("fair-b-1") // repo-b frees the slot while repo-a's pass runs

	// Discovery runs after the release: the slot is free for repo-a.
	noteHostSlotWaiter(context.Background(), nil, tracker, 1, "owner/repo-a", 1, false, nil, nil, true)
	if probe() {
		t.Fatal("repo-b's newer fair-b-3 took the slot freed mid-pass: waiter discovery cleared repo-a's live reservation")
	}
	// Naming the same job into the free slot.
	tracker.noteHostWaiter("owner/repo-a", 1, &a2, true)
	if probe() {
		t.Fatal("repo-b's newer fair-b-3 took the slot freed mid-pass: naming repo-a's live waiter into it cleared the reservation")
	}

	tracker.noteHostWaiter("owner/repo-a", 1, &a2, false)
	if !probe() {
		t.Fatal("a pass that had a free slot and did not start its waiter kept the slot for it")
	}
	tracker.noteHostWaiter("owner/repo-a", 1, &a2, true)
	if !probe() {
		t.Fatal("naming a cleared waiter into a free slot revived its reservation")
	}
}
