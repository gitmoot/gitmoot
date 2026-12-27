package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

// This file is the #562 fix: job execution runs OFF the supervisor worker-tick /
// checkout-lock critical path, so one hung or multi-hour job can no longer wedge
// the whole daemon (queued jobs unclaimed, recovery scans stalled) while `daemon
// status` still reports running.
//
// The tick now CLAIMS runnable jobs and dispatches them to tracked goroutines,
// returning promptly so the loop keeps ticking. Correctness that inline
// execution used to provide by accident is preserved EXPLICITLY:
//
//   - same-repo serialization: an in-flight job's checkout/runtime keys are held
//     in the tracker and seeded into selectRunnableQueuedJobsSeeded, so a
//     same-repo no-worktree job is never dispatched beside the job occupying the
//     shared checkout (the barrier used to get this from one wg.Wait()).
//   - concurrency caps: dispatch slots are limit minus the repo's tracked
//     in-flight count, so --workers / per-repo max_parallel (#576) still bound
//     TOTAL in-flight jobs, not just per-batch ones — AND the shared tracker's
//     host-global count clamps the sum across repos, so a multi-repo daemon
//     never runs more than max(--workers, the repo's explicit override)
//     jobs host-wide (main's inline sweep gave this for free by blocking).
//   - poller exclusion: the poller only runs a full PollOnce when the tracker is
//     idle for the repo, so PollOnce never mutates a checkout under a running job
//     (previously guaranteed by the tick holding the checkout lock for the whole
//     run).
//   - maintenance exclusion: comment retries never touch a checkout and run
//     every tick (main's cadence); checkout-mutating maintenance (advancement
//     retries, worktree reclaims) is gated per candidate on the checkout key it
//     would mutate being free of in-flight holders — NOT on whole-repo
//     idleness, which a steady staggered backlog could prevent indefinitely,
//     starving merge retries forever. DB-only recovery scans keep running
//     every tick but skip jobs this process is itself running.
//   - #570 escalation: an async infra error (job-level failures already resolve
//     to nil inside worker.run) is recorded per repo and surfaced as the NEXT
//     tick's error, so a persistent store fault still trips the ceiling.
//   - graceful shutdown: every dispatched job runs on the tracker's runCtx,
//     which DELIBERATELY does not descend from the shutdown signal. drain()
//     waits (bounded) for in-flight jobs and only then cancels them.

// jobContext has TWO production consumers with OPPOSITE cancellation
// semantics, and nothing else in this file says so, so it is said here:
//
//   - job DELIVERY (the per-job goroutines below, and the two
//     runPoolJobRecovered sites in daemon_scheduler.go) MUST SURVIVE the
//     shutdown signal, or a job dies mid-flight the moment SIGTERM lands.
//   - the pool's ACCEPT/REQUERY loop MUST DIE with the signal, or a
//     shutting-down daemon keeps hunting for work. pool_requery_bound_test.go
//     pins that, with its own positive control.
//
// One context cannot serve both, so the pool pass takes the SIGNAL context and
// derives the delivery context from the tracker internally. The obvious
// three-line fix - re-parenting runCtx and handing it to the pool pass - makes
// the drain tests pass and breaks shutdown, so it looks correct.
//
// Re-ordering drain's cancel does NOT substitute for the parentage: the
// cancellation never came from drain. It came from runCtx's parent.

// daemonShutdownDrainTimeout bounds how long the daemon waits for in-flight
// dispatched jobs to FINISH on shutdown before abandoning them (a truly
// ctx-deaf subprocess must not block daemon stop forever).
//
// 900s buys p90 of measured daemon-dispatched in-flight duration (median 8s,
// p90 893s, p95 1383s, peak concurrency 3 over 14 days). It is NECESSARY AND
// NOT SUFFICIENT: systemd truncates it to TimeoutStopSec, and under
// KillMode=control-group the children are signalled at t=0 and this never runs
// at all. Both are operator changes.
const daemonShutdownDrainTimeout = 900 * time.Second

// drainCancelGrace bounds how long a TRUNCATED drain waits after cancelling,
// so an abandoned job's death is recorded rather than lost to process exit.
const drainCancelGrace = 5 * time.Second

// heldBackLogInterval throttles the per-job "held back" observability lines
// (#562 point 5): a job that stays excluded for the same reason re-logs at most
// once per interval instead of every ~1s tick.
const heldBackLogInterval = 5 * time.Minute

type inflightDispatch struct {
	repo        string
	checkoutKey string
	runtimeKey  string
	// lane is the remote lane the job was admitted on (#2470, #3048): the
	// cloud provider whose sandbox runs its runtime, so it is bounded by that
	// provider's cap instead of the host --workers cap. "" is the host lane.
	lane      string
	runCtx    context.Context
	cancelRun context.CancelFunc
}

// inflightJobTracker owns the cross-tick in-flight job accounting and
// process-lifetime maintenance cadence for a supervisor. All methods are
// nil-receiver safe (a nil tracker means "untracked / legacy inline path" and
// behaves as permanently idle with maintenance always due).
type inflightJobTracker struct {
	// reserved counts checkout keys held by the background worktree reclaim
	// loop (#2517 step 3) while it removes a worktree. beginWithinLane refuses
	// a job on a reserved key, and the reservation is refused while a job holds
	// the key, so the check and the claim are one step under mu on both sides.
	reserved map[string]int
	// reclaimLoop is set while the background reclaim loop runs; the worker
	// tick then leaves the delegation reclaim passes to it.
	reclaimLoop bool
	// reclaimResume is where each worktree reclaim pass kind resumes on the
	// next tick that runs it (#2517). It has its own lock.
	reclaimResume reclaimResume
	// missingCheckouts tracks open missing-checkout alert episodes across
	// periodic daemon sweeps (#2217). It has its own lock.
	missingCheckouts           repoCheckoutHealthState
	mu                         sync.Mutex
	wg                         sync.WaitGroup
	runCtx                     context.Context
	cancelRun                  context.CancelFunc
	draining                   bool // set once drain() starts: no new work may begin
	jobs                       map[string]inflightDispatch
	checkouts                  map[string]int // key -> holder count (counted to stay robust)
	runtimes                   map[string]int
	perRepo                    map[string]int
	poolRuns                   map[string]bool // repos with a background pool pass in flight
	errs                       map[string][]error
	foreignBootRecoveryAt      time.Time
	worktreeReclaimAttemptedAt time.Time
	wakeOutboxHealthLast       replyWakeOutboxHealth
	wakeOutboxHealthLogged     bool
	jobEvents                  jobEventCandidateCache
	advanceBackoff             advanceRetryBackoff
	cleanupTrashRetry          *sweepRowRetryTracker
	liveness                   *daemonLivenessSweep
	orphanedClaims             orphanedClaimSweep
	// remoteCaps (#2470, #3048) are the remote lanes' ceilings, one per cloud
	// provider: [remote_exec] cost_max_concurrent for E2B and
	// [remote_exec.anysandbox] cost_max_concurrent for AnySandbox, refreshed
	// each tick. A job whose payload pins one of those providers uses its lane
	// instead of the host --workers cap, because its runtime and memory live in
	// the provider sandbox. A provider without a positive cap has no lane, so
	// its jobs count against --workers exactly as before.
	remoteCaps remoteLanes
	// hostWaiters (#2827) is, per repo, the oldest queued job that repo could
	// run now but for a free host slot. beginWithinLane keeps a freed host slot
	// for an older waiter of another repo, so freed slots go to the oldest
	// waiting job across repos rather than to whichever pass looks first. An
	// entry stays after its waiter is cleared or lapses (see
	// clearHostWaiterLocked) until its job starts or repo names another job.
	hostWaiters map[string]hostSlotWaiter
	// hostHolds (#2827) is each nominated job's reservation clock, by job ID,
	// independent of which job its repo names now.
	hostHolds map[string]hostSlotHold
	// releaseSeq (#2892) counts host slots released: end() of a local job.
	// A pass that judged the host full marks it then; a free slot found after
	// a release since that mark freed after the judgement, so the waiter that
	// judgement names keeps it rather than being cleared (see
	// noteHostWaiterLocked).
	releaseSeq uint64
	// workers and repoConcurrency are the dispatch limits as of the latest
	// sweep's config read (setDispatchLimits): --workers and the
	// [repos."owner/repo"] overrides each repo tick resolves its limit from.
	// A waiter's ceilings are evaluated from them at admission time, never
	// stored with it, so a warm reload re-bounds every standing waiter at
	// once. workers <= 0 (no sweep yet) means unknown: a waiter keeps nothing.
	workers         int
	repoConcurrency []config.RepoConcurrency
}

// hostSlotWaiter is one repo's entry in inflightJobTracker.hostWaiters: facts
// about the job only (its place in the queue, its lane and the keys it would
// take). It carries no limit: whether it may keep a slot is decided live, from
// the tracker's current limits and in-flight state (see hostSlotFreeLocked).
type hostSlotWaiter struct {
	repo  string
	jobID string
	order queueOrder
	// lane is the remote lane the job's payload pins ("" for the host): it
	// needs no host slot whenever that lane is on.
	lane string
	// checkoutKey and runtimeKey are the keys the job would take.
	checkoutKey, runtimeKey string
	// seen is the waiter's last refresh; zero once cleared. It keeps a slot
	// only within hostSlotWaiterTTL of seen.
	seen time.Time
}

// hostSlotHold is one queued job's reservation clock (#2827), kept per job in
// inflightJobTracker.hostHolds rather than with a repo's waiter entry, so a
// repo naming another job and then this one again resumes its hold.
type hostSlotHold struct {
	// since is when a free host slot was first kept for the job (zero until
	// then, see hostSlotFreeLocked); the job's hold is bounded once by
	// hostSlotWaiterMaxHold.
	since time.Time
	// nominated is the last time a repo named or refreshed the job as its
	// waiter; setDispatchLimits prunes a hold idle for hostSlotHoldRetention.
	nominated time.Time
}

// hostSlotHoldRetention bounds hostHolds: a hold whose job no repo has named
// for this long is dropped by the sweep. A job started earlier drops its hold
// at registration.
const hostSlotHoldRetention = 10 * time.Minute

// queueOrder is a queued job's place in the queue: the order listQueuedJobsSQL
// reads it in (created_at, then rowid), except that a job a priority bump
// moved (#3012, orderBumpedQueuedJobs) takes the place of the slot it moved
// into, so its repo competes across repos at the same age as without the bump.
type queueOrder struct {
	createdAt string
	seq       int64
}

func jobQueueOrder(job db.Job) queueOrder {
	if job.QueueSlotSeq != 0 {
		return queueOrder{createdAt: job.QueueSlotCreatedAt, seq: job.QueueSlotSeq}
	}
	return queueOrder{createdAt: job.CreatedAt, seq: job.QueueSeq}
}

// before reports whether o comes before other in the queue.
func (o queueOrder) before(other queueOrder) bool {
	if o.createdAt != other.createdAt {
		return o.createdAt < other.createdAt
	}
	return o.seq < other.seq
}

// hostSlotWaiterTTL bounds what a waiter its repo stopped refreshing can cost:
// the slot it keeps idles for at most this long. Every look at a repo with a
// standing waiter refreshes it: each sweep (daemonWorkerLoopInterval, 1s) and,
// while its pool pass is live, each requery (poolRequeryDefaultInterval, 2s).
// Two missed requeries plus a sweep of slack (5s), so a live waiter never
// expires between refreshes while a stale one (repo disabled, tick failing
// before dispatch, a pass that stopped selecting without dropping it) frees
// its slot within a few seconds. A sweep slower than this only lets waiters
// lapse, which degrades to first-look dispatch, never to an idle slot.
const hostSlotWaiterTTL = 2*poolRequeryDefaultInterval + daemonWorkerLoopInterval

// hostSlotWaiterMaxHold is the class-level fail-safe for reservations: a
// waiter keeps a free host slot for at most this long after the first time it
// kept one, however often its repo refreshes it. A repo takes a slot kept for
// its waiter on its next look: a sweep (daemonWorkerLoopInterval, 1s) or,
// while its pool pass is live, a requery (poolRequeryDefaultInterval, 2s). So
// a usable reservation is spent within about 2s, and twice the refresh TTL
// (2 × (2 requeries + 1 sweep) = 10s) allows several looks. A waiter still
// kept after that is one its repo cannot start, whatever the reason (a limit
// or state the reservation misjudges), and from then on its job competes for
// host slots as it did before #2827 until it starts. Whatever makes a
// reservation unusable then idles a slot for seconds per job, never longer.
const hostSlotWaiterMaxHold = 2 * hostSlotWaiterTTL

// newInflightJobTracker takes the SUPERVISOR context, which is cancelled by
// SIGINT/SIGTERM, and deliberately does NOT derive the job run context from
// it. WithoutCancel (not context.Background) so every VALUE carried on the
// supervisor context - loggers, tracing, config handles, store references -
// still reaches in-flight jobs; only the cancellation is dropped.
//
// The supervisor context keeps its own job, which is to stop the accept loops,
// so no new work begins once it is done. That is what makes drain's wait
// finite.
func newInflightJobTracker(ctx context.Context) *inflightJobTracker {
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	tracker := &inflightJobTracker{
		runCtx:      runCtx,
		cancelRun:   cancel,
		jobs:        map[string]inflightDispatch{},
		checkouts:   map[string]int{},
		runtimes:    map[string]int{},
		perRepo:     map[string]int{},
		poolRuns:    map[string]bool{},
		reserved:    map[string]int{},
		errs:        map[string][]error{},
		hostWaiters: map[string]hostSlotWaiter{},
		hostHolds:   map[string]hostSlotHold{},
	}
	tracker.liveness = newDaemonLivenessSweep()
	tracker.liveness.cancelJob = tracker.cancelJob
	return tracker
}

// jobContext returns the context dispatched jobs must run on: cancelled ONLY
// when drain() spends its budget, never by the shutdown signal itself. A nil
// tracker falls back to the caller's context, which is what keeps
// runQueuedJobsForRepoPool byte-identical to the historical pool.
func (t *inflightJobTracker) jobContext(fallback context.Context) context.Context {
	if t == nil {
		return fallback
	}
	return t.runCtx
}

// trackedJobContext returns one job's child context. The liveness reaper can
// cancel this context without interrupting healthy siblings; drain still
// cancels their shared parent when its shutdown budget expires.
func (t *inflightJobTracker) trackedJobContext(jobID string, fallback context.Context) context.Context {
	if t == nil {
		return fallback
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if dispatch, ok := t.jobs[jobID]; ok && dispatch.runCtx != nil {
		return dispatch.runCtx
	}
	return t.runCtx
}

// beginWithin is begin with an ATOMIC host-global admission check: when
// hostCap > 0 it refuses (registering nothing) if the tracker already has
// hostCap local jobs in flight across all repos. The check must live under the
// same mutex as the registration: concurrent per-repo pool passes each compute
// their slot budgets from a snapshot, so two passes could both see one slot of
// host headroom and both dispatch past the cap if the check were external.
// hostCap <= 0 means unbounded (plain begin). repoLimit > 0 refuses a local
// job once repo has that many local jobs in flight; <= 0 leaves the repo
// bound to the caller. Both are lowered to the limits the latest sweep
// published (repoCeilingsLocked) when those are lower, so a decrease that
// lands while the caller prepares the job binds at registration. queued is
// the job's place in the queue: a free host slot is kept for an older
// host-slot waiter of another repo that could take it (#2827, see
// hostSlotFreeLocked).
func (t *inflightJobTracker) beginWithin(hostCap, repoLimit int, jobID string, queued queueOrder, repo, checkoutKey, runtimeKey string) bool {
	admitted, _ := t.beginWithinLane(hostCap, repoLimit, "", jobID, queued, repo, checkoutKey, runtimeKey)
	return admitted
}

// beginWithinLane is beginWithin for a job that may run on a remote lane
// (#2470, #3048). With its lane enabled a remote job is admitted against that
// lane's cap and never consumes a host slot; a local job is admitted against
// hostCap and never consumes a remote slot. A job whose lane is disabled is
// local. onRemote reports whether the job was registered on a remote lane, so
// a caller keeping its own per-lane counters charges the right one.
func (t *inflightJobTracker) beginWithinLane(hostCap, repoLimit int, lane string, jobID string, queued queueOrder, repo, checkoutKey, runtimeKey string) (admitted, onRemote bool) {
	if t == nil {
		return true, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.draining {
		return false, false
	}
	if _, exists := t.jobs[jobID]; exists {
		return false, false
	}
	if checkoutKey != "" && t.reserved[checkoutKey] > 0 {
		// The background reclaim loop is removing a worktree under this key;
		// the job stays queued for a later pass (#2517 step 3).
		return false, false
	}
	if !t.remoteLaneOnLocked(lane) {
		lane = ""
	}
	remote := lane != ""
	if !remote {
		// A sweep may have lowered the limits since the caller sampled them
		// (a pool pass samples them before a slow isolation allocation): the
		// lower of the two binds here, under the lock that registers.
		if liveLimit, liveHostCap, known := t.repoCeilingsLocked(repo); known {
			if hostCap > 0 && liveHostCap < hostCap {
				hostCap = liveHostCap
			}
			if repoLimit > 0 && liveLimit < repoLimit {
				repoLimit = liveLimit
			}
		}
		if repoLimit > 0 && t.inflightLocalLocked(repo) >= repoLimit {
			return false, false
		}
	}
	switch {
	case remote:
		if t.remoteInFlightLocked(lane) >= t.remoteCaps[lane] {
			return false, false
		}
	case hostCap > 0:
		// #2827: a free host slot goes to the oldest waiting job across repos.
		if !t.hostSlotFreeLocked(hostCap, repo, &queued, time.Now()) {
			return false, false
		}
	}
	jobCtx, cancelJob := context.WithCancel(t.runCtx)
	t.jobs[jobID] = inflightDispatch{repo: repo, checkoutKey: checkoutKey, runtimeKey: runtimeKey, lane: lane, runCtx: jobCtx, cancelRun: cancelJob}
	if checkoutKey != "" {
		t.checkouts[checkoutKey]++
	}
	if runtimeKey != "" {
		t.runtimes[runtimeKey]++
	}
	t.perRepo[repo]++
	if waiter, ok := t.hostWaiters[repo]; ok && waiter.jobID == jobID {
		delete(t.hostWaiters, repo)
	}
	delete(t.hostHolds, jobID)
	t.wg.Add(1)
	return true, remote
}

// hostSlotFreeLocked is the host-slot admission predicate (#2827): whether a
// local job of repo, at queued in the queue, may take one of hostCap host
// slots. Each local job in flight holds a slot. So does each live waiter of
// another repo queued before it, but only a waiter that could take a slot
// itself: walked oldest first, a waiter keeps a slot while the slots held so
// far are below its repo's host cap and waiterCanStartLocked holds, both
// evaluated now from the tracker's current limits. A waiter that could not
// start keeps nothing, so a kept slot never idles the host while a job that
// could use it waits. A waiter whose kept slot is the last one its own host
// cap allows keeps the host: any job started before it would leave it none,
// so a repo with a larger cap would otherwise take every freed slot first.
// A waiter keeps slots for hostSlotWaiterMaxHold at most: the first time it
// keeps one is recorded here in its job's hostHolds entry. A nil queued counts every live
// waiter of another repo, the most a job of repo can face. Caller holds t.mu.
func (t *inflightJobTracker) hostSlotFreeLocked(hostCap int, repo string, queued *queueOrder, now time.Time) bool {
	if hostCap <= 0 {
		return true
	}
	held := t.localInFlightLocked()
	if held >= hostCap {
		return false
	}
	var older []hostSlotWaiter
	for waiterRepo, waiter := range t.hostWaiters {
		if waiterRepo == repo || now.Sub(waiter.seen) > hostSlotWaiterTTL {
			continue
		}
		if since := t.hostHolds[waiter.jobID].since; !since.IsZero() && now.Sub(since) > hostSlotWaiterMaxHold {
			continue
		}
		if queued == nil || waiter.order.before(*queued) {
			older = append(older, waiter)
		}
	}
	sort.Slice(older, func(i, j int) bool { return older[i].order.before(older[j].order) })
	for _, waiter := range older {
		repoLimit, waiterHostCap, known := t.repoCeilingsLocked(waiter.repo)
		if !known || held >= waiterHostCap || !t.waiterCanStartLocked(waiter, repoLimit) {
			continue
		}
		if t.hostHolds[waiter.jobID].since.IsZero() {
			t.noteHostHoldLocked(waiter.jobID, waiter.seen)
			hold := t.hostHolds[waiter.jobID]
			hold.since = now
			t.hostHolds[waiter.jobID] = hold
		}
		held++
		if held >= waiterHostCap {
			return false
		}
	}
	return held < hostCap
}

// repoCeilingsLocked is repo's current local limit and host cap, resolved
// exactly as its tick resolves them for dispatch (resolveRepoScheduler, then
// dispatchQueuedJobsTracked's max(--workers, limit)), from the latest sweep's
// limits. known is false before any sweep set them. Caller holds t.mu.
func (t *inflightJobTracker) repoCeilingsLocked(repo string) (limit, hostCap int, known bool) {
	if t.workers <= 0 {
		return 0, 0, false
	}
	limit, _ = repoSchedulerFrom(t.repoConcurrency, repo, t.workers, false)
	return limit, max(t.workers, limit), true
}

// setDispatchLimits records the sweep's --workers and per-repo overrides, the
// limits every repo tick of the sweep dispatches under (see repoCeilingsLocked).
func (t *inflightJobTracker) setDispatchLimits(workers int, repoConcurrency []config.RepoConcurrency) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.workers, t.repoConcurrency = workers, repoConcurrency
	now := time.Now()
	for jobID, hold := range t.hostHolds {
		if now.Sub(hold.nominated) > hostSlotHoldRetention {
			delete(t.hostHolds, jobID)
		}
	}
}

// noteHostHoldLocked records that a repo named or refreshed jobID as its
// waiter at now, keeping the job's hold clock. Caller holds t.mu.
func (t *inflightJobTracker) noteHostHoldLocked(jobID string, now time.Time) {
	if t.hostHolds == nil {
		t.hostHolds = map[string]hostSlotHold{}
	}
	hold := t.hostHolds[jobID]
	hold.nominated = now
	t.hostHolds[jobID] = hold
}

// dispatchLimits is repo's local limit and host cap under the latest sweep's
// limits (repoCeilingsLocked), or limit and hostCap unchanged before any sweep
// set them. A live pool pass reads its limits here on every look (#2827), so
// it dispatches under exactly the ceilings its waiter is judged by: a pass
// keeping the limits it started with refreshed a waiter for a slot a warm
// workers increase gave it but its own captured cap never let it take.
func (t *inflightJobTracker) dispatchLimits(repo string, limit, hostCap int) (int, int) {
	if t == nil {
		return limit, hostCap
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if liveLimit, liveHostCap, known := t.repoCeilingsLocked(repo); known {
		return liveLimit, liveHostCap
	}
	return limit, hostCap
}

// waiterCanStartLocked reports whether waiter's repo could start it now but
// for the host: it needs a host slot (its remote lane is off or the job is
// local), the repo runs fewer local jobs than repoLimit, and the job's
// checkout and runtime session are free. Caller holds t.mu.
func (t *inflightJobTracker) waiterCanStartLocked(waiter hostSlotWaiter, repoLimit int) bool {
	if t.remoteLaneOnLocked(waiter.lane) {
		return false
	}
	if waiter.checkoutKey != "" && (t.checkouts[waiter.checkoutKey] > 0 || t.reserved[waiter.checkoutKey] > 0) {
		return false
	}
	if waiter.runtimeKey != "" && t.runtimes[waiter.runtimeKey] > 0 {
		return false
	}
	return t.inflightLocalLocked(waiter.repo) < repoLimit
}

// hostSlotFor reports whether a host slot is free for job of repo under
// beginWithinLane's admission predicate, so a pass can skip costly work for a
// job admission would refuse. beginWithin still decides, atomically.
func (t *inflightJobTracker) hostSlotFor(hostCap int, repo string, job db.Job) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	queued := jobQueueOrder(job)
	return t.hostSlotFreeLocked(hostCap, repo, &queued, time.Now())
}

// hostSlotsHeldSince reports whether a job of repo must wait for a host slot
// (#2892): only when the host's local slots are all in flight or kept for
// live waiters of other repos, or, when mark is non-nil, a slot was released
// since the caller judged the host full at mark (before its budget read):
// that slot freed after the judgement, mid-pass.
func (t *inflightJobTracker) hostSlotsHeldSince(hostCap int, repo string, mark *uint64) bool {
	if t == nil || hostCap <= 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if mark != nil && t.releaseSeq != *mark {
		return true
	}
	return !t.hostSlotFreeLocked(hostCap, repo, nil, time.Now())
}

// hostFullMark is the release count now: a pass takes it before the budget
// read that finds no host slot, so hostSlotsHeldSince can tell a slot that
// freed after that read from one that was free all along (#2892).
func (t *inflightJobTracker) hostFullMark() uint64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.releaseSeq
}

// touchHostWaiter refreshes repo's host-slot waiter, reporting whether repo
// has a live one. A pass that finds no host slot refreshes its standing
// waiter this way instead of rescanning the queue to name it again. A lapsed
// or cleared waiter is not renewed here: only a fresh look at the queue may
// name it again. Nor is a waiter named for isolation (#2840): whether the pool
// would still attempt that job (its backoff, a foreground run taking its
// runtime session) is a store read this mutex must not wait on, so the pass
// rescans, and discovery asks again, on every look while one stands.
func (t *inflightJobTracker) touchHostWaiter(repo string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	waiter, ok := t.hostWaiters[repo]
	now := time.Now()
	if !ok || now.Sub(waiter.seen) > hostSlotWaiterTTL || strings.HasPrefix(waiter.checkoutKey, isolatedWaiterKeyPrefix) {
		return false
	}
	waiter.seen = now
	t.hostWaiters[repo] = waiter
	t.noteHostHoldLocked(waiter.jobID, now)
	return true
}

// noteHostWaiter makes waiter repo's host-slot waiter when no host slot is
// free for it under hostCap (the cap repo's pass admits against), and clears
// repo's waiter otherwise. A nil waiter clears it. The job's hold clock is
// kept per job in hostHolds, whichever jobs repo named in between.
func (t *inflightJobTracker) noteHostWaiter(repo string, hostCap int, waiter *hostSlotWaiter) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.noteHostWaiterLocked(repo, hostCap, waiter, t.releaseSeq)
}

// noteHostWaiterSince is noteHostWaiter for a waiter named on a judgement
// that the host was full at release mark (hostSlotsHeldSince).
func (t *inflightJobTracker) noteHostWaiterSince(repo string, hostCap int, waiter *hostSlotWaiter, mark uint64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.noteHostWaiterLocked(repo, hostCap, waiter, mark)
}

// noteHostWaiterLocked names waiter, or clears repo's waiter, on a judgement
// that the host was full at release mark. A slot free for it with no release
// since mark means something other than the host held it (memory admission,
// a lost race), and keeping a slot for it would only idle that slot, so the
// waiter is cleared. A slot free after a release since mark freed while the
// pass read the queue (#2892): clearing then handed it to whichever pass
// looked next, usually the releasing repo's with younger work, so the waiter
// is named and hostSlotFreeLocked keeps the slot for it while it is the
// oldest that could start. Should memory admission then refuse it, its
// repo's next look clears it unless another release lands mid-scan again;
// its hold clock (hostSlotWaiterMaxHold) bounds that either way. Caller
// holds t.mu.
func (t *inflightJobTracker) noteHostWaiterLocked(repo string, hostCap int, waiter *hostSlotWaiter, mark uint64) {
	now := time.Now()
	if waiter == nil || hostCap <= 0 {
		t.clearHostWaiterLocked(repo)
		return
	}
	if t.releaseSeq == mark && t.hostSlotFreeLocked(hostCap, repo, &waiter.order, now) {
		t.clearHostWaiterLocked(repo)
		return
	}
	waiter.repo, waiter.seen = repo, now
	t.hostWaiters[repo] = *waiter
	t.noteHostHoldLocked(waiter.jobID, now)
}

// clearHostWaiterLocked makes repo's host-slot waiter keep no slot. The entry
// itself stays until that job starts or repo names another job; the job's
// hold clock lives in hostHolds either way, so naming it again (after this
// job or another) resumes its hold rather than opening a fresh one, and no
// cycle of clearing and naming jobs can keep a slot past
// hostSlotWaiterMaxHold. Caller holds t.mu.
func (t *inflightJobTracker) clearHostWaiterLocked(repo string) {
	if waiter, ok := t.hostWaiters[repo]; ok {
		waiter.seen = time.Time{}
		t.hostWaiters[repo] = waiter
	}
}

// dropHostWaiter clears repo's host-slot waiter (#2827). A pass that stops
// selecting work for repo calls it at that point: a waiter nobody will start
// must not keep a slot from other repos while the pass drains its workers.
func (t *inflightJobTracker) dropHostWaiter(repo string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.clearHostWaiterLocked(repo)
}

// dropHostWaiterUnlessPool clears repo's host-slot waiter unless a live pool
// pass owns repo's selection (#2827). A scheduler handoff that keeps repo from
// dispatching (a switch to pool while tracked barrier jobs still run) leaves
// no selector to take the slot the waiter keeps; a live pool pass refreshes
// its own waiter, so that one stays.
func (t *inflightJobTracker) dropHostWaiterUnlessPool(repo string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.poolRuns[repo] {
		t.clearHostWaiterLocked(repo)
	}
}

// isolatedWaiterKeyPrefix keys a waiter the pool would run in a worktree of
// its own (#2840): no other job holds that key.
const isolatedWaiterKeyPrefix = "isolated:"

// noteHostSlotWaiter records, after a pass of repo, the job that waits for a
// host slot (#2827): the first job of pending, in queue order, that is not in
// flight, would take a host slot, and whose checkout and runtime session are
// free, so it could start now but for the host. repoLimit is the repo's own
// local limit; a repo at it waits for itself, not for the host, and keeps no
// slot. canIsolate is non-nil only for a pool pass, which runs a read-only job
// out of its repo's held shared checkout in its own worktree (#394): it is the
// pass's own isolation decision (poolIsolationWouldAttempt), asked with the
// host's held checkouts and runtime sessions. A job it would isolate does not
// wait for that checkout, so it may wait for the host keyed on its own
// worktree (#2840). Without that, a repo whose checkout another of its jobs
// holds could never name the follow-up as its waiter, and the repos with work
// in flight took every freed slot first, indefinitely. Because the pass asks
// the same question before it allocates, a slot is never kept for a job it
// would skip. Discovery allocates nothing, and runs outside the tracker mutex.
// fullMark is the release mark (hostFullMark) a starved pass took before
// the budget read that found no host slot, then read a fresh queue and
// started nothing (#2892): a slot released since then freed while this
// discovery read that queue, and the waiter it names keeps it. Every other
// caller passes nil and keeps the clear-on-free rule: a pass that has just
// started jobs sees a queue list some of which admission would now refuse
// for its own starts (a finished started job, another head of a review it
// started), and keeping a slot for one of them would idle it.
func noteHostSlotWaiter(ctx context.Context, store *db.Store, tracker *inflightJobTracker, hostCap int, repo string, repoLimit int, canIsolate func(job db.Job, checkoutHeld, runtimeHeld func(key string) bool) bool, pending []db.Job, fullMark *uint64) {
	if tracker == nil || hostCap <= 0 {
		return
	}
	if repoLimit-tracker.inflightLocal(repo) <= 0 || !tracker.hostSlotsHeldSince(hostCap, repo, fullMark) {
		tracker.noteHostWaiter(repo, hostCap, nil)
		return
	}
	checkouts, runtimes := tracker.seeds()
	selector := queuedJobResourceSelector{checkouts: checkouts, runtimes: runtimes, reviews: map[string]string{}}
	checkoutHeld := func(key string) bool { return checkouts[key] }
	runtimeHeld := func(key string) bool { return runtimes[key] }
	for i := range pending {
		job := &pending[i]
		lane := queuedJobRemoteLane(*job)
		if tracker.inflightJob(job.ID) || tracker.remoteLaneOn(lane) {
			continue
		}
		claim := queuedJobResourceClaimFor(ctx, store, *job)
		if canIsolate != nil && selector.checkouts[claim.checkoutKey] && canIsolate(*job, checkoutHeld, runtimeHeld) {
			claim.checkoutKey = isolatedWaiterKeyPrefix + job.ID
		}
		if clause, _ := selector.resourceDecline(claim); clause == "" {
			if hook := hostWaiterNamingHook; hook != nil {
				hook(repo, job.ID)
			}
			waiter := &hostSlotWaiter{
				jobID: job.ID, order: jobQueueOrder(*job), lane: lane,
				checkoutKey: claim.checkoutKey, runtimeKey: claim.runtimeKey,
			}
			if fullMark != nil {
				tracker.noteHostWaiterSince(repo, hostCap, waiter, *fullMark)
			} else {
				tracker.noteHostWaiter(repo, hostCap, waiter)
			}
			return
		}
	}
	tracker.noteHostWaiter(repo, hostCap, nil)
}

// hostWaiterNamingHook, nil in production, runs after discovery picks its
// waiter and before naming it, so a test can land a slot release mid-scan
// deterministically (#2892).
var hostWaiterNamingHook func(repo, jobID string)

// remoteLanes maps a remote lane, named by its cloud provider as
// queuedJobRemoteLane returns it, to a count: a cap, or headroom (#3048).
type remoteLanes map[string]int

func (r remoteLanes) total() int {
	n := 0
	for _, count := range r {
		n += count
	}
	return n
}

// localInFlightLocked counts in-flight jobs on the host lane. Caller holds t.mu.
func (t *inflightJobTracker) localInFlightLocked() int {
	n := 0
	for _, dispatch := range t.jobs {
		if dispatch.lane == "" {
			n++
		}
	}
	return n
}

// remoteInFlightLocked counts in-flight jobs on one remote lane. Caller holds
// t.mu.
func (t *inflightJobTracker) remoteInFlightLocked(lane string) int {
	n := 0
	for _, dispatch := range t.jobs {
		if dispatch.lane == lane {
			n++
		}
	}
	return n
}

// remoteLaneOnLocked reports whether lane is a remote lane with a positive
// cap. Caller holds t.mu.
func (t *inflightJobTracker) remoteLaneOnLocked(lane string) bool {
	return lane != "" && t.remoteCaps[lane] > 0
}

// remoteLaneOn is remoteLaneOnLocked for a caller not holding t.mu.
func (t *inflightJobTracker) remoteLaneOn(lane string) bool {
	if t == nil || lane == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.remoteLaneOnLocked(lane)
}

// setRemoteCaps refreshes the remote lane ceilings from the tick's config
// read. Lowering one never evicts running jobs; it only stops new admissions
// on that lane.
func (t *inflightJobTracker) setRemoteCaps(caps remoteLanes) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.remoteCaps = caps
}

// laneHeadroom reports how many more local (bounded by hostCap) jobs may
// begin, and per enabled remote lane how many more jobs that lane admits. A
// lane without a positive cap is absent from remote; laneOn reports whether
// any is present. hostCap <= 0 means the local lane is unbounded within this
// pass's limit.
func (t *inflightJobTracker) laneHeadroom(hostCap int) (local int, remote remoteLanes, laneOn bool) {
	if hostCap <= 0 {
		hostCap = math.MaxInt32 // unbounded local lane, as beginWithin treats it
	}
	if t == nil {
		return hostCap, nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	local = hostCap - t.localInFlightLocked()
	for lane, laneCap := range t.remoteCaps {
		if laneCap <= 0 {
			continue
		}
		if remote == nil {
			remote = remoteLanes{}
		}
		remote[lane] = max(laneCap-t.remoteInFlightLocked(lane), 0)
	}
	return max(local, 0), remote, len(remote) > 0
}

// cancelJob interrupts one tracked delivery after the durable liveness
// transition wins. It does not release accounting: the worker's normal defer
// owns that cleanup once cancellation unwinds the runtime and worktree.
func (t *inflightJobTracker) cancelJob(jobID string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	dispatch, exists := t.jobs[jobID]
	t.mu.Unlock()
	if !exists || dispatch.cancelRun == nil {
		return false
	}
	dispatch.cancelRun()
	return true
}

// end releases everything begin registered for jobID. Idempotent.
func (t *inflightJobTracker) end(jobID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	dispatch, exists := t.jobs[jobID]
	if !exists {
		return
	}
	delete(t.jobs, jobID)
	if dispatch.lane == "" {
		t.releaseSeq++
	}
	if dispatch.cancelRun != nil {
		dispatch.cancelRun()
	}
	decrementCount(t.checkouts, dispatch.checkoutKey)
	decrementCount(t.runtimes, dispatch.runtimeKey)
	decrementCount(t.perRepo, dispatch.repo)
	t.wg.Done()
}

// unionStringSets returns a fresh set containing every true key of a and b;
// neither input is mutated.
func unionStringSets(a, b map[string]bool) map[string]bool {
	out := make(map[string]bool, len(a)+len(b))
	for key, held := range a {
		if held {
			out[key] = true
		}
	}
	for key, held := range b {
		if held {
			out[key] = true
		}
	}
	return out
}

// sortedStringSetKeys returns the set's keys sorted (nil for an empty set), for
// deterministic SQL exclusion lists and log lines.
func sortedStringSetKeys(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func decrementCount(m map[string]int, key string) {
	if key == "" {
		return
	}
	if m[key] <= 1 {
		delete(m, key)
		return
	}
	m[key]--
}

func (t *inflightJobTracker) inflightJob(jobID string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, exists := t.jobs[jobID]
	return exists
}

// inflightIDs snapshots the in-flight job IDs (jobs THIS process is running),
// used to keep the tick's recovery scans away from live work.
func (t *inflightJobTracker) inflightIDs() map[string]bool {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.jobs) == 0 {
		return nil
	}
	ids := make(map[string]bool, len(t.jobs))
	for id := range t.jobs {
		ids[id] = true
	}
	return ids
}

// inflight counts this repo's in-flight jobs on both lanes. busy/tryBeginPool
// keep using every job (single-selector invariants); dispatch BUDGETS use
// inflightLocal, because the per-repo limit bounds host work only (#2470).
func (t *inflightJobTracker) inflight(repo string) int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.perRepo[repo]
}

// inflightLocal counts this repo's in-flight jobs on the host lane only.
func (t *inflightJobTracker) inflightLocal(repo string) int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inflightLocalLocked(repo)
}

// inflightLocalLocked is inflightLocal for a caller holding t.mu.
func (t *inflightJobTracker) inflightLocalLocked(repo string) int {
	n := 0
	for _, dispatch := range t.jobs {
		if dispatch.repo == repo && dispatch.lane == "" {
			n++
		}
	}
	return n
}

// total reports the in-flight LOCAL dispatched jobs across ALL repos — the
// host-global counterpart of inflight(repo). The registered-repo supervisor
// shares one tracker across every enabled repo, and clamping dispatch by this
// keeps --workers a HOST-wide bound: without it, per-repo async dispatch would
// multiply the cap by the number of enabled repos (main's inline sweep ran one
// repo's batch at a time, so at most `workers` jobs ever ran host-wide). Jobs on
// the remote lanes (#2470, #3048) are excluded: their caps bound them instead.
func (t *inflightJobTracker) total() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.localInFlightLocked()
}

// refreshRemoteLaneCap re-reads each cloud provider's cost_max_concurrent once
// per tick so the remote lanes (#2470, #3048) follow live config edits like
// --workers does. An unreadable config turns every lane off, the conservative
// fallback: remote jobs then count against --workers exactly as before #2470.
// The execution backend's own reservation still enforces each provider's cost
// cap at provisioning.
func refreshRemoteLaneCap(worker jobWorker, tracker *inflightJobTracker) {
	if tracker == nil {
		return
	}
	var caps remoteLanes
	if paths, err := worker.configPaths(); err == nil {
		if cfg, err := config.LoadRemoteExecConfig(paths); err == nil {
			caps = remoteLaneCaps(cfg)
		}
	}
	tracker.setRemoteCaps(caps)
}

// remoteLaneCaps is each cloud provider's lane cap in cfg. sandboxd providers
// have no lane: see queuedJobRemoteLane.
func remoteLaneCaps(cfg config.RemoteExecConfig) remoteLanes {
	caps := remoteLanes{config.RemoteExecProviderE2B: max(cfg.ExecBackendCost.MaxConcurrent, 0)}
	if cfg.AnySandbox != nil {
		caps[config.RemoteExecProviderAnySandbox] = max(cfg.AnySandbox.Cost.MaxConcurrent, 0)
	}
	return caps
}

// queuedJobRemoteLane is the remote lane a queued job's persisted payload pins
// (#2470, #3048): its cloud provider when the payload overrides the backend to
// remote, else "" (the host lane). Only the persisted override counts: it is
// what the worker will honor, and routing (the review router, disk-guard
// switch, a repository checks route) writes it before dispatch. E2B and
// AnySandbox run the runtime in a provider sandbox and use no host worker.
// sandboxd providers stay on the host lane: the Linux one runs its
// Firecracker guests on this host, and both already enforce their own small
// caps. An unreadable payload is treated as local, the conservative lane.
func queuedJobRemoteLane(job db.Job) string {
	payload, err := daemonJobPayload(job)
	if err != nil {
		return ""
	}
	backend, present := payload.ExecBackendOverride()
	if !present || !strings.EqualFold(strings.TrimSpace(backend), "remote") {
		return ""
	}
	switch provider := strings.ToLower(strings.TrimSpace(payload.ExecProvider)); provider {
	case "", config.RemoteExecProviderE2B:
		return config.RemoteExecProviderE2B
	case config.RemoteExecProviderAnySandbox:
		return config.RemoteExecProviderAnySandbox
	default:
		return ""
	}
}

// laneBudgets is a pass's dispatch budget per lane (#2470). The per-repo limit
// bounds host work only, so the local budget is the repo's LOCAL remainder
// clamped by host headroom, and each remote budget is that lane's headroom
// alone: remote jobs neither consume nor are bounded by per-repo slots. With
// every lane off every job is local, exactly the pre-#2470 budget.
func laneBudgets(repoLocalSlots, hostCap int, tracker *inflightJobTracker) (local int, remote remoteLanes, laneOn bool) {
	hostLocal, remote, laneOn := tracker.laneHeadroom(hostCap)
	return max(min(repoLocalSlots, hostLocal), 0), remote, laneOn
}

// selectRunnableByLane is selectRunnableQueuedJobsSeeded with the remote lanes
// (#2470, #3048): local jobs are selected against the local budget and each
// remote lane's jobs against that lane's budget, each in FIFO order, so a
// backlog on one lane never consumes slots another lane's job could use. Each
// later selection is seeded with the keys the earlier ones just selected, so
// no two picks share a checkout or runtime session, or are reviews of one
// pull request at different heads (#2726). A job whose lane has no budget
// entry (lane off) is local. With every lane off this is exactly the single
// selection used before #2470.
func selectRunnableByLane(ctx context.Context, store *db.Store, pending []db.Job, local int, remote remoteLanes, laneOn bool, seedCheckouts, seedRuntimes map[string]bool) ([]db.Job, []db.Job) {
	if !laneOn {
		return selectRunnableQueuedJobsSeeded(ctx, store, pending, local, seedCheckouts, seedRuntimes, nil)
	}
	var localJobs []db.Job
	laneJobs := map[string][]db.Job{}
	for _, job := range pending {
		if lane := queuedJobRemoteLane(job); lane != "" {
			if _, on := remote[lane]; on {
				laneJobs[lane] = append(laneJobs[lane], job)
				continue
			}
		}
		localJobs = append(localJobs, job)
	}
	queued, remaining := selectRunnableQueuedJobsSeeded(ctx, store, localJobs, local, seedCheckouts, seedRuntimes, nil)
	if len(laneJobs) == 0 {
		return queued, remaining
	}
	checkouts := copyStringSet(seedCheckouts)
	runtimes := copyStringSet(seedRuntimes)
	reviews := map[string]string{}
	seed := func(selected []db.Job) {
		for _, job := range selected {
			if key := queuedJobCheckoutKey(ctx, store, job); key != "" {
				checkouts[key] = true
			}
			if key := queuedJobRuntimeResourceKey(ctx, store, job); key != "" {
				runtimes[key] = true
			}
			if key, head, ok := queuedJobReviewOverlap(job); ok {
				reviews[key] = head
			}
		}
	}
	seed(queued)
	lanes := make([]string, 0, len(laneJobs))
	for lane := range laneJobs {
		lanes = append(lanes, lane)
	}
	slices.Sort(lanes)
	for _, lane := range lanes {
		laneQueued, laneRemaining := selectRunnableQueuedJobsSeeded(ctx, store, laneJobs[lane], remote[lane], checkouts, runtimes, reviews)
		seed(laneQueued)
		queued = append(queued, laneQueued...)
		remaining = append(remaining, laneRemaining...)
	}
	return queued, remaining
}

// checkoutHeld reports whether an in-flight dispatched job currently holds the
// given checkout key. Nil-receiver safe (a nil tracker never holds anything),
// so a method value taken from a nil tracker is a valid always-false predicate.
func (t *inflightJobTracker) checkoutHeld(key string) bool {
	if t == nil || key == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.checkouts[key] > 0
}

// busy reports whether the repo has any in-flight dispatched job or a live
// background pool pass — the gate for checkout-mutating maintenance and for the
// poller's full PollOnce.
func (t *inflightJobTracker) busy(repo string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.perRepo[repo] > 0 || t.poolRuns[repo]
}

// poolRunning reports whether a background pool pass is live for repo.
func (t *inflightJobTracker) poolRunning(repo string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.poolRuns[repo]
}

func maintenancePassDue(lastRun time.Time, now time.Time, interval time.Duration) bool {
	return lastRun.IsZero() || !now.Before(lastRun.Add(interval))
}

// foreignBootRecoveryDue reports whether the supervisor-scoped cross-boot
// recovery pass should run. The zero value is deliberately due so a fresh daemon
// checks eagerly; markForeignBootRecoverySuccessful advances the cadence only
// after both recovery operations succeed.
func (t *inflightJobTracker) foreignBootRecoveryDue(now time.Time) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return maintenancePassDue(t.foreignBootRecoveryAt, now, foreignBootRecoveryInterval)
}

func (t *inflightJobTracker) markForeignBootRecoverySuccessful(now time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.foreignBootRecoveryAt = now
}

// worktreeReclaimDue gates the low-frequency destructive worktree maintenance
// pass. Its zero value is due so daemon start still performs an eager pass.
func (t *inflightJobTracker) worktreeReclaimDue(now time.Time) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return maintenancePassDue(t.worktreeReclaimAttemptedAt, now, worktreeReclaimInterval)
}

// markWorktreeReclaimAttempted advances on every bounded pass attempt, including
// passes with local failures, so a bad candidate cannot make itself hot-loop.
func (t *inflightJobTracker) markWorktreeReclaimAttempted(now time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.worktreeReclaimAttemptedAt = now
}

// replyWakeOutboxHealthChanged reports whether health differs from the last
// wake-outbox health line this supervisor logged, and remembers it when it
// does. An `inert` obligation — a pending row with no matching wake rule — is a
// PERMANENT state until an operator adds a rule, so re-logging the identical
// line every tick produced ~12.8k identical lines/day carrying no new
// information (#1758). A nil tracker (the untracked/legacy path) always reports
// changed, so its logging stays exactly as it was.
func (t *inflightJobTracker) replyWakeOutboxHealthChanged(health replyWakeOutboxHealth) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.wakeOutboxHealthLogged && t.wakeOutboxHealthLast == health {
		return false
	}
	t.wakeOutboxHealthLast = health
	t.wakeOutboxHealthLogged = true
	return true
}

// forgetReplyWakeOutboxHealth drops the remembered line so the next health line
// logs even when it repeats the last one. Clean drains and unreadable-store
// errors clear the memory; stable blocked or unrouted work logs on change.
func (t *inflightJobTracker) forgetReplyWakeOutboxHealth() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.wakeOutboxHealthLast = replyWakeOutboxHealth{}
	t.wakeOutboxHealthLogged = false
}

// jobEventCandidateCache returns the supervisor's cross-tick job_events cursor
// cache (#1758). Its lifetime is the supervisor's, not the tick's, which is the
// whole point: the per-tick candidate carrier consults it to skip a candidate
// query whose inputs have not changed since the previous tick. A nil tracker
// returns nil, which disables the gating and runs every query, so untracked and
// legacy paths keep today's behavior.
func (t *inflightJobTracker) jobEventCandidateCache() *jobEventCandidateCache {
	if t == nil {
		return nil
	}
	return &t.jobEvents
}

// advanceRetryBackoff returns the supervisor's retry schedule for failing
// post-delivery advancements (#2974). A nil tracker returns nil, which retries
// every candidate every tick, as untracked paths always have.
func (t *inflightJobTracker) advanceRetryBackoff() *advanceRetryBackoff {
	if t == nil {
		return nil
	}
	return &t.advanceBackoff
}

// cleanupTrashRetryTracker returns the supervisor's bounded retry tracker for
// leftover cleanup trash disposal (#1377).
func (t *inflightJobTracker) cleanupTrashRetryTracker() *sweepRowRetryTracker {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cleanupTrashRetry == nil {
		t.cleanupTrashRetry = newSweepRowRetryTracker(cleanupTrashMaxAttempts, cleanupTrashRetryAfter, cleanupTrashRetryAfter)
	}
	return t.cleanupTrashRetry
}

// orphanedClaimSweep returns the supervisor's #2618 orphaned-claim sweep. A nil
// tracker returns nil, whose sweep is a no-op: only a supervisor outlives the
// workers whose claims it would settle.
func (t *inflightJobTracker) orphanedClaimSweep() *orphanedClaimSweep {
	if t == nil {
		return nil
	}
	return &t.orphanedClaims
}

// holderOf returns the job ID currently holding checkoutKey, if any.
func (t *inflightJobTracker) holderOf(checkoutKey string) string {
	if t == nil || checkoutKey == "" {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, dispatch := range t.jobs {
		if dispatch.checkoutKey == checkoutKey {
			return id
		}
	}
	return ""
}

// seeds snapshots the in-flight checkout/runtime key sets in the shape
// selectRunnableQueuedJobsSeeded consumes.
func (t *inflightJobTracker) seeds() (map[string]bool, map[string]bool) {
	if t == nil {
		return nil, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	checkouts := make(map[string]bool, len(t.checkouts)+len(t.reserved))
	for key := range t.checkouts {
		checkouts[key] = true
	}
	for key, n := range t.reserved {
		if n > 0 {
			checkouts[key] = true
		}
	}
	runtimes := make(map[string]bool, len(t.runtimes))
	for key := range t.runtimes {
		runtimes[key] = true
	}
	return checkouts, runtimes
}

// tryBeginPool marks a background pool pass in flight for repo. Single-flight:
// it refuses while a pass is already running, and also while tracked non-pool
// jobs are still in flight (a scheduler flip mid-run must not start a pool pass
// whose fresh accounting could double-dispatch beside them).
func (t *inflightJobTracker) tryBeginPool(repo string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.draining || t.poolRuns[repo] || t.perRepo[repo] > 0 {
		return false
	}
	t.poolRuns[repo] = true
	t.wg.Add(1)
	return true
}

func (t *inflightJobTracker) endPool(repo string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.poolRuns[repo] {
		return
	}
	delete(t.poolRuns, repo)
	t.wg.Done()
}

// recordErr stores an async infra error for the repo so the NEXT tick can
// surface it to the recovering supervisor (#570 escalation still sees it).
func (t *inflightJobTracker) recordErr(repo string, err error) {
	if t == nil || err == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.errs[repo] = append(t.errs[repo], err)
}

// takeErr drains one recorded async error for the repo (oldest first).
func (t *inflightJobTracker) takeErr(repo string) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	pending := t.errs[repo]
	if len(pending) == 0 {
		return nil
	}
	err := pending[0]
	if len(pending) == 1 {
		delete(t.errs, repo)
	} else {
		t.errs[repo] = pending[1:]
	}
	return err
}

// drain waits (bounded) for in-flight dispatched jobs to FINISH, then cancels
// them unconditionally. Called on supervisor exit, so daemon stop lets live
// work COMPLETE instead of killing it. From the moment drain starts,
// begin/tryBeginPool refuse new work, so a worker tick racing the shutdown
// cannot spawn a job the drain would never see, which is what bounds the wait.
//
// Order matters and the old order was the defect's twin: cancelling first
// killed exactly the work this exists to preserve. The cancel still happens on
// EVERY path out, because an abandoned job that keeps running past daemon
// death orphans a runtime child holding a worktree.
//
// The post-cancel grace is not decoration. Without it drain returns while the
// cancellation is still propagating, and the caller (a deferred call at
// supervisor exit) lets the process die out from under jobs that were about to
// unwind cleanly - a smaller version of the bug being fixed here.
//
// What a truncated drain leaves behind is a KILLED row, never a silent one:
// the cancel kills the subprocess, delivery fails on the signal, and #1726's
// classifier records delivery_signal_killed so `job list --killed` finds
// exactly what this abandoned.
func (t *inflightJobTracker) drain(stdout io.Writer, timeout time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.draining = true
	t.mu.Unlock()
	done := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(done)
	}()
	// The grace comes OUT of the caller's budget, never on top of it: drain's
	// total wall time is <= timeout on every path, so one number bounds daemon
	// stop and an operator's TimeoutStopSec has a single thing to exceed.
	grace := drainCancelGrace
	if reserved := timeout / 10; reserved < grace {
		grace = reserved
	}
	timer := time.NewTimer(timeout - grace)
	defer timer.Stop()
	select {
	case <-done:
		t.cancelRun()
		return
	case <-timer.C:
	}
	t.mu.Lock()
	remaining := len(t.jobs)
	t.mu.Unlock()
	writeLine(stdout, "daemon shutdown: abandoning %d in-flight job(s) still running after %s drain; they are recorded as killed", remaining, timeout)
	t.cancelRun()
	// Let the cancellation reach the subprocesses so their deaths are RECORDED
	// before the process exits. This is unwind time, not more work time.
	graceTimer := time.NewTimer(grace)
	defer graceTimer.Stop()
	select {
	case <-done:
	case <-graceTimer.C:
	}
}

// heldBackWarnState throttles the per-job held-back observability lines. Keyed
// by job ID; an unchanged reason stays quiet for heldBackLogInterval.
type heldBackWarnState struct {
	reason string
	at     time.Time
}

var (
	heldBackWarnMu    sync.Mutex
	heldBackWarnByJob = map[string]heldBackWarnState{}
)

// warnJobHeldBack emits ONE throttled line explaining why a queued job was not
// dispatched this tick (#562 point 5: these exclusions used to be silent). The
// wording reuses the #552 why-stuck vocabulary where it applies.
// warnJobHeldBack records that a queued job could not be claimed, and why.
//
// IT WRITES TO job_events AS WELL AS THE LOG (#1553). A job that is
// queued-and-unclaimable was indistinguishable from one that is
// queued-and-about-to-run: measured on jobs since 2026-08-15, 395 waited more
// than ten minutes between being queued and starting, 99 waited more than
// thirty, and the worst waited 120.2 minutes. 366 of the 395 carried no event of
// any deferral, refusal, quota or admission kind, so nothing an operator can
// read said why.
//
// The reason existed the whole time and went only to daemon stdout, which is not
// where anyone looks: `gitmoot job events <id>` showed the four-to-eight rows
// written at the instant of dispatch and nothing about the interval before it.
// So this is not new instrumentation, it is the existing reason reaching the
// record. The engine already proves the shape is wanted - runtime_lock_wait and
// dispatch_refused_disk_guard both record a wait against the job that is waiting.
//
// THE THROTTLE IS THE EXISTING ONE, DELIBERATELY. The event is written only past
// the same job+reason guard that gates the log line, so its volume equals the
// log's: at most one row per job per distinct reason per heldBackLogInterval,
// five minutes. Writing it unthrottled is the mistake the pool's own comments
// already record twice - an unbounded skip row became one every two seconds per
// blocked job, and job_events reached ~1.8M rows.
//
// Recording is best-effort: a job held back is already a degraded path and
// failing to describe it must not change the dispatch decision.
func warnJobHeldBack(ctx context.Context, store *db.Store, stdout io.Writer, jobID string, reason string) {
	if strings.TrimSpace(reason) == "" {
		return
	}
	now := time.Now()
	heldBackWarnMu.Lock()
	prev, seen := heldBackWarnByJob[jobID]
	if seen && prev.reason == reason && now.Sub(prev.at) < heldBackLogInterval {
		heldBackWarnMu.Unlock()
		return
	}
	// Bound the throttle map for a long-lived daemon: entries for jobs that
	// stopped being held back (ran or were cancelled) are dead weight, so once
	// the map grows past a small cap, sweep everything past its re-log window.
	if len(heldBackWarnByJob) > 1024 {
		for id, state := range heldBackWarnByJob {
			if now.Sub(state.at) >= heldBackLogInterval {
				delete(heldBackWarnByJob, id)
			}
		}
	}
	heldBackWarnByJob[jobID] = heldBackWarnState{reason: reason, at: now}
	heldBackWarnMu.Unlock()
	writeLine(stdout, "job %s held back: %s", jobID, reason)
	if store != nil && strings.TrimSpace(jobID) != "" {
		_ = store.AddJobEvent(ctx, db.JobEvent{
			JobID:   jobID,
			Kind:    dispatchHeldBackEventKind,
			Message: reason,
		})
	}
}

// dispatchHeldBackEventKind marks a queued job the dispatcher looked at and
// could not claim. Its presence is what distinguishes a job that is waiting from
// one that is about to run.
const dispatchHeldBackEventKind = "dispatch_held_back"

// admissionSkipReason describes an admission-budget refusal (#365) for the
// held-back log, distinguishing a transient "does not fit right now" from a
// configuration never-fit (the job alone exceeds the configured cap, so waiting
// can never admit it).
func admissionSkipReason(budget *admissionBudget, est admissionEstimate) string {
	if budget == nil {
		return ""
	}
	reservedCount, reservedMemGB, maxSessions, maxMemoryGB := budget.snapshot()
	if maxMemoryGB > 0 && est.memGB > maxMemoryGB {
		return fmt.Sprintf("admission budget can NEVER fit it (estimated %.1f GB > max_memory_gb %.1f); raise [admission].max_memory_gb or lower the runtime's estimate", est.memGB, maxMemoryGB)
	}
	return fmt.Sprintf("waiting on admission budget (%d/%d sessions, %.1f/%.1f GB reserved)", reservedCount, maxSessions, reservedMemGB, maxMemoryGB)
}

// explainHeldBackJobs logs (throttled) why each still-queued job was excluded
// from this dispatch pass: a checkout key held by an in-flight job, or a held /
// stranded runtime-session resource lock. Best-effort observability only.
func explainHeldBackJobs(ctx context.Context, worker jobWorker, tracker *inflightJobTracker, remaining []db.Job) {
	for _, job := range remaining {
		checkoutKey := queuedJobCheckoutKey(ctx, worker.Store, job)
		if holder := tracker.holderOf(checkoutKey); holder != "" && holder != job.ID {
			warnJobHeldBack(ctx, worker.Store, worker.Stdout, job.ID, fmt.Sprintf("waiting on checkout %s (held by in-flight job %s)", checkoutKey, holder))
			continue
		}
		runtimeKey := queuedJobRuntimeResourceKey(ctx, worker.Store, job)
		if lock, err := worker.Store.GetResourceLock(ctx, runtimeKey); runtimeKey != "" && err == nil {
			reason := fmt.Sprintf("waiting on runtime session lock %s", runtimeKey)
			if owner := strings.TrimSpace(lock.OwnerJobID); owner != "" && owner != job.ID {
				reason += fmt.Sprintf(" (held by job %s)", owner)
			}
			if expires := strings.TrimSpace(lock.ExpiresAt); expires != "" {
				reason += fmt.Sprintf(", lease expires %s", expires)
			}
			warnJobHeldBack(ctx, worker.Store, worker.Stdout, job.ID, reason)
			continue
		}
		// THE TWO BARE `continue`s THIS REPLACES ARE #1553 (no runtime key at all,
		// and a runtime key with no readable lock row). Both left a job that the
		// selector had just declined with nothing recorded anywhere, which is the
		// silence the issue is about: measured on jobs since 2026-08-15, 398 waited
		// over ten minutes between enqueue and first `running`, 99 over thirty, worst
		// 120.2, and 363 of the 398 carried no event of any deferral, refusal, quota,
		// admission or wait kind.
		//
		// A job reaching here is still queued after a pass that examined it, so the
		// fact of the wait is certain even when the cause is not. Saying that beats
		// saying nothing: the reader's question is "is this job waiting or about to
		// run", and only the specific cause was ever missing, not the answer.
		warnJobHeldBack(ctx, worker.Store, worker.Stdout, job.ID, "queued and not selected this dispatch pass (no checkout or runtime holder identified)")
	}
}

// dispatchQueuedJobsTracked is the daemon's non-blocking dispatch pass (#562).
// It claims runnable queued jobs and hands them to tracked goroutines, then
// returns promptly (surfacing any async error a previously dispatched job
// recorded) so the supervisor worker loop keeps ticking while jobs run.
//
// limit is the repo's resolved concurrency (global --workers or a per-repo
// max_parallel override, #576); globalLimit is the daemon-wide --workers count.
// Dispatch is clamped by BOTH the per-repo limit and the host-global remainder
// max(globalLimit, limit) − tracker.total(): the registered-repo supervisor
// runs this pass for every enabled repo with a shared tracker, and without the
// global clamp each repo would independently fill `limit` slots — up to
// workers × repos in-flight runtime subprocesses where main's inline sweep
// never exceeded `workers` host-wide. Taking the max keeps an EXPLICIT
// per-repo override able to raise its own repo's share (main's inline batch
// honored it); with no override the host cap is exactly `workers`.
//
// Pool mode starts runQueuedJobsForRepoPool as a SINGLE-FLIGHT background pass
// per repo: the pool already re-queries continuously and does its own in-flight
// accounting (which it mirrors into the tracker for poller/maintenance gating),
// so one live pass is both necessary and sufficient.
func dispatchQueuedJobsTracked(ctx context.Context, worker jobWorker, limit int, globalLimit int, repoFilter string, rootFilter string, tracker *inflightJobTracker) error {
	if obs := dispatchLimitObserver; obs != nil {
		obs(limit)
	}
	if limit <= 0 {
		return tracker.takeErr(repoFilter)
	}
	hostCap := globalLimit
	if limit > hostCap {
		hostCap = limit
	}
	if serializingConfig(worker.UsePool, limit) {
		warnSerializedParallelJobs(ctx, worker, limit, repoFilter, rootFilter)
	}
	if worker.UsePool {
		if tracker.tryBeginPool(repoFilter) {
			// The SIGNAL context, deliberately: the pool pass's accept/requery
			// loop must stop when the daemon is shutting down. It derives its
			// own delivery context from the tracker for the jobs it dispatches.
			// Handing it the surviving context instead keeps a shutting-down
			// daemon querying for work (pool_requery_bound_test.go).
			go func() {
				defer tracker.endPool(repoFilter)
				err := runQueuedJobsForRepoPoolTracked(ctx, worker, limit, hostCap, repoFilter, rootFilter, tracker)
				if err != nil && !errors.Is(err, context.Canceled) {
					tracker.recordErr(repoFilter, err)
				}
			}()
		} else {
			// #2827: no pass starts. A live pool pass owns this repo's selection
			// and keeps its waiter; otherwise (a switch to pool while tracked
			// barrier jobs still run, or a drain) nothing of this repo can take
			// the slot its waiter keeps, so drop it.
			tracker.dropHostWaiterUnlessPool(repoFilter)
		}
		return tracker.takeErr(repoFilter)
	}

	// Single-selector invariant: a still-live background pool pass (a warm
	// pool->barrier scheduler flip mid-run, #577) keeps OWNING dispatch for this
	// repo until it drains. Two concurrent selectors could each snapshot seeds
	// before the other's begin() and dispatch two jobs onto one checkout key,
	// breaking same-repo serialization. Symmetric to tryBeginPool refusing while
	// tracked non-pool jobs are in flight; queued jobs simply wait a tick.
	if tracker.poolRunning(repoFilter) {
		return tracker.takeErr(repoFilter)
	}

	pending, err := listPendingQueuedJobs(ctx, worker, repoFilter, rootFilter, true)
	if err != nil {
		// #2827: this pass selects nothing, so its waiter must not keep a slot.
		tracker.dropHostWaiter(repoFilter)
		return err
	}
	// Drop jobs this process is already running: a freshly dispatched job stays
	// 'queued' in the DB until engine.RunJob claims it, and that window must not
	// double-dispatch it.
	eligible := pending[:0]
	for _, job := range pending {
		if !tracker.inflightJob(job.ID) {
			eligible = append(eligible, job)
		}
	}
	// Host-global clamp: never dispatch past the daemon-wide in-flight budget,
	// whatever this repo's own remainder is (see the function comment). Remote
	// jobs draw on their own lane (#2470) instead of the host budget.
	// One budget read per pass: the selection below uses exactly these values,
	// and beginWithinLane re-checks the host/remote caps under the tracker lock.
	fullMark := tracker.hostFullMark()
	room := limit - tracker.inflightLocal(repoFilter)
	localBudget, remoteBudget, laneOn := laneBudgets(room, hostCap, tracker)
	if localBudget+remoteBudget.total() <= 0 || len(eligible) == 0 {
		// #2892: only a read that left this repo room and the host none
		// judged the host full; any other zero budget lets discovery judge.
		var judged *uint64
		if room > 0 && localBudget == 0 {
			judged = &fullMark
		}
		noteHostSlotWaiter(ctx, worker.Store, tracker, hostCap, repoFilter, limit, nil, eligible, judged)
		return tracker.takeErr(repoFilter)
	}
	seedCheckouts, seedRuntimes := tracker.seeds()
	queued, remaining := selectRunnableByLane(ctx, worker.Store, eligible, localBudget, remoteBudget, laneOn, seedCheckouts, seedRuntimes)
	explainHeldBackJobs(ctx, worker, tracker, remaining)
	started := 0
	for _, job := range queued {
		job := job
		if !worker.Admission.Reserve(job.ID, func() admissionEstimate { return worker.admissionEstimate(ctx, job) }) {
			warnJobHeldBack(ctx, worker.Store, worker.Stdout, job.ID, admissionSkipReason(worker.Admission, worker.admissionEstimate(ctx, job)))
			continue
		}
		checkoutKey := queuedJobCheckoutKey(ctx, worker.Store, job)
		runtimeKey := queuedJobRuntimeResourceKey(ctx, worker.Store, job)
		// beginWithin re-checks the host-global cap atomically with registration:
		// a concurrent pool pass for another repo may have consumed the headroom
		// this pass's slot computation saw.
		if admitted, _ := tracker.beginWithinLane(hostCap, limit, queuedJobRemoteLane(job), job.ID, jobQueueOrder(job), repoFilter, checkoutKey, runtimeKey); !admitted {
			worker.Admission.Release(job.ID)
			continue
		}
		// #2726: held for the other heads of its pull request until this
		// goroutine returns, whatever the outcome (runPoolJobRecovered turns a
		// panic into an error, and the defers run either way).
		worker.dispatchedReviews.register(job)
		started++
		runCtx := tracker.trackedJobContext(job.ID, ctx)
		go func() {
			defer tracker.end(job.ID)
			defer worker.dispatchedReviews.release(job.ID)
			defer worker.Admission.Release(job.ID)
			err := runPoolJobRecovered(runCtx, worker, job)
			if laneReturnReported(err) && !errors.Is(err, context.Canceled) {
				tracker.recordErr(repoFilter, err)
			}
		}()
	}
	// #2827: name the job this repo waits with for a host slot, so the next
	// freed slot is kept for it when it is the oldest waiting. Without it the
	// sweep's fixed repo order gave every freed slot to the first repo with
	// queued work. #3048: a pass that left this repo room, found the host
	// full and started nothing selected only because a remote lane had room;
	// it keeps the host-full judgement the early return above would have, so
	// a host slot freed meanwhile stays with the waiter.
	var judged *uint64
	if room > 0 && localBudget == 0 && started == 0 {
		judged = &fullMark
	}
	noteHostSlotWaiter(ctx, worker.Store, tracker, hostCap, repoFilter, limit, nil, eligible, judged)
	return tracker.takeErr(repoFilter)
}

// reclaimResumeState returns the tracker's cross-tick reclaim resume state;
// nil for a nil tracker (then every tick starts reclaim at the first repo).
func (t *inflightJobTracker) reclaimResumeState() *reclaimResume {
	if t == nil {
		return nil
	}
	return &t.reclaimResume
}

// missingCheckoutState returns the tracker's cross-tick missing-checkout episode
// state (#2217).
func (t *inflightJobTracker) missingCheckoutState() *repoCheckoutHealthState {
	if t == nil {
		return nil
	}
	return &t.missingCheckouts
}

// tryReserveCheckouts reserves checkout keys for a worktree reclaim attempt
// (#2517 step 3). It refuses when the tracker is draining, when an in-flight
// job holds any of the keys, or when another reclaim already reserved one.
// The returned release must be called exactly once. Empty keys are ignored. A
// nil tracker reserves nothing and always succeeds.
func (t *inflightJobTracker) tryReserveCheckouts(keys ...string) (release func(), ok bool) {
	if t == nil {
		return func() {}, true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.draining {
		return nil, false
	}
	held := make([]string, 0, len(keys))
	for _, key := range keys {
		if key == "" {
			continue
		}
		if t.checkouts[key] > 0 || t.reserved[key] > 0 {
			return nil, false
		}
		held = append(held, key)
	}
	for _, key := range held {
		t.reserved[key]++
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			for _, key := range held {
				if t.reserved[key]--; t.reserved[key] <= 0 {
					delete(t.reserved, key)
				}
			}
		})
	}, true
}

// setReclaimLoopActive records whether the background reclaim loop is running.
func (t *inflightJobTracker) setReclaimLoopActive(active bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reclaimLoop = active
}

// reclaimLoopActive reports whether the background reclaim loop owns the
// delegation reclaim passes.
func (t *inflightJobTracker) reclaimLoopActive() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.reclaimLoop
}
