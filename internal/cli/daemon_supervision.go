package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/daemon"
	"github.com/gitmoot/gitmoot/internal/db"
	gitutil "github.com/gitmoot/gitmoot/internal/git"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

var newForeignBootRecoveryTicker = func(interval time.Duration) (<-chan time.Time, func()) {
	ticker := time.NewTicker(interval)
	return ticker.C, ticker.Stop
}

// startForeignBootRecoveryLoop keeps cross-boot recovery independent from the
// operator-configurable repo-poll cadence. The eager startup pass retains the
// tracker-backed throttle; after that, this dedicated ticker owns the cadence
// directly, so even a poll loop sleeping for minutes still checks every 15s.
func startForeignBootRecoveryLoop(ctx context.Context, store *db.Store, stdout io.Writer) {
	ticks, stop := newForeignBootRecoveryTicker(foreignBootRecoveryInterval)
	go func() {
		defer stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticks:
				if err := recoverForeignBootRunnersForSweep(ctx, store, stdout); err != nil {
					writeLine(stdout, "foreign-boot runner recovery error: %s", err)
				}
			}
		}
	}()
}

func runRegisteredRepoSupervisor(ctx context.Context, home string, live *daemonReloadableConfig, dryRun bool, watchIssues bool, rootFilter string, stdout io.Writer) error {
	return withStoreAndPaths(home, func(paths config.Paths, store *db.Store) error {
		schedule := registeredRepoSchedule{
			NextPoll:    map[string]time.Time{},
			ErrorStreak: map[string]int{},
			IdleStreak:  map[string]int{},
		}
		_, initialWorkers, _ := live.snapshot()
		// rawHome (the function's own param) feeds the read-only policy loaders;
		// paths.Home (the resolved <home>/.gitmoot root) feeds the engine wiring (#459).
		poller := defaultRegisteredRepoPoller(store, initialWorkers, dryRun, stdout, home, paths.Home)
		poller.WatchIssues = watchIssues
		worker := executionBackendJobWorker(store, stdout, home)
		worker.CommenterFactory = worker.defaultCommenter
		worker.Admission = worker.loadAdmissionBudget()
		var stopJobScope func()
		worker.jobScope, stopJobScope = startJobScopeVerifier(ctx, store, worker.Stdout)
		defer stopJobScope()
		checkoutLocks := &repoCheckoutLocks{}
		poller.CheckoutLocks = checkoutLocks
		var workerErr <-chan error
		var tracker *inflightJobTracker
		if !dryRun {
			// The tracker also owns process-lifetime maintenance cadence. Create it
			// before startup recovery so the eager pass keeps its existing
			// tracker-backed success semantics; recurring recovery uses its own loop.
			tracker = newInflightJobTracker(ctx)
			defer tracker.drain(stdout, daemonShutdownDrainTimeout)
			startupNow := time.Now().UTC()
			if err := recoverExpiredRuntimeSessionLocks(ctx, store, stdout, startupNow); err != nil {
				return err
			}
			if err := runForeignBootRecoveryOnce(ctx, store, stdout, startupNow, tracker); err != nil {
				return err
			}
			if err := recoverCancelledRunningJobsForEnabledRepos(ctx, store, rootFilter, stdout); err != nil {
				return err
			}
			startForeignBootRecoveryLoop(ctx, store, stdout)
			// The in-flight tracker (#562) keeps one hung/long job on any repo
			// from wedging the whole sweep: ticks claim + dispatch async and
			// return promptly. The poller consults it so a repo with in-flight
			// jobs degrades to the recovery-only poll instead of mutating the
			// checkout under a running job. The deferred drain cancels + waits
			// (bounded) for in-flight jobs on exit.
			poller.Inflight = tracker
			workerErr = startSupervisorWorkerLoopRecovering(ctx, daemonWorkerLoopInterval, stdout, func(now time.Time) error {
				// Read the warm-reloadable worker count + scheduler mode each tick
				// (#577). The worker is copied per tick so setting UsePool is race-free
				// with the SIGHUP reload goroutine, and the pool is re-dispatched each
				// tick so a resize applies live without disturbing in-flight jobs.
				_, workers, usePool := live.snapshot()
				w := worker
				w.UsePool = usePool
				return runEnabledRepoWorkerTicksTracked(ctx, store, w, workers, rootFilter, stdout, now, checkoutLocks, tracker)
			})
			// Delegation worktree reclaim runs beside dispatch, not in front of
			// it (#2517 step 3). Stopped before the tracker drains.
			stopWorktreeReclaim := startWorktreeReclaimLoop(ctx, store, worker, tracker, rootFilter, fleetReclaimRepos, stdout)
			defer stopWorktreeReclaim()
			startBlockedRoleWakeLoop(ctx, store, paths.Home, stdout)
			// The wake outbox is store-global and drains on its own short loop,
			// not at the head of the repository sweep, so a review result is
			// not delayed by the whole fleet sweep.
			// Owner-addressed wakes go to Herdr Gram (owner decision 2026-10-08).
			// Only the daemon drainer is wired to send; tests inject a fake.
			drainWorker := worker
			drainWorker.OwnerGram = sendOwnerGramViaHerdr
			stopReplyWakeDrain := startReplyWakeDrainLoop(ctx, store, drainWorker, tracker, stdout)
			defer stopReplyWakeDrain()
			startTranscriptRetentionLoop(ctx, paths, store, stdout)
			startRuntimeCollectionLoop(ctx, paths, stdout)
		}
		workflowAutoSettle := newWorkflowAutoSettleRetries()
		sqliteMaintenance := &sqliteMaintenanceState{}
		designNotes := &designNotesSweepState{}
		var reviewDeferralsRun time.Time
		var boardSweep time.Time
		for {
			if err := receiveSupervisorWorkerError(workerErr); err != nil {
				return err
			}
			baseInterval := live.pollInterval()
			pollerForTick := poller
			pollerForTick.IdleGraceTicks, pollerForTick.IdleMaxMultiplier = live.idleCadence()
			now := time.Now().UTC()
			if !dryRun {
				runBoardMaintenance(ctx, store, now, &boardSweep, stdout)
			}
			wait, err := pollRegisteredReposWithPoller(ctx, pollerForTick, schedule, now, baseInterval)
			if err != nil {
				return err
			}
			// Per-repo idle decay gates GitHub calls only. Supervisor maintenance
			// still wakes at base cadence.
			if wait > baseInterval {
				wait = baseInterval
			}
			if !dryRun {
				if err := runWorkflowAutoSettleOnce(ctx, paths, store, time.Now().UTC(), workflowAutoSettle, stdout); err != nil {
					writeLine(stdout, "workflow auto-settle error: %s", err)
				}
				if err := runGhostSessionJobReaperOnce(ctx, paths, store, time.Now().UTC(), stdout); err != nil {
					writeLine(stdout, "ghost session-job reaper error: %s", err)
				}
				if err := runSQLiteIncrementalVacuumOnce(ctx, store, time.Now().UTC(), sqliteMaintenance); err != nil {
					writeLine(stdout, "incremental sqlite vacuum error: %s", err)
				}
				if err := runSQLiteWALCheckpointOnce(ctx, store, time.Now().UTC(), sqliteMaintenance); err != nil {
					writeLine(stdout, "sqlite WAL checkpoint error: %s", err)
				}
				if err := runDesignNotesSweepOnce(ctx, store, time.Now().UTC(), designNotes, stdout); err != nil {
					writeLine(stdout, "design notes sweep error: %s", err)
				}
				if err := runReviewDeferralFilingsOnce(ctx, store, "", time.Now().UTC(), &reviewDeferralsRun, stdout); err != nil {
					writeLine(stdout, "review deferral sweep error: %s", err)
				}
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case err := <-workerErr:
				timer.Stop()
				if err != nil {
					return err
				}
			case <-timer.C:
			}
		}
	})
}

func runSingleRepoSupervisor(ctx context.Context, home string, d daemon.Daemon, store *db.Store, live *daemonReloadableConfig, rootFilter string, stdout io.Writer) error {
	// The tracker also owns process-lifetime maintenance cadence. Create it before
	// startup recovery so the eager pass keeps its existing tracker-backed success
	// semantics; recurring recovery uses its own loop.
	tracker := newInflightJobTracker(ctx)
	defer tracker.drain(stdout, daemonShutdownDrainTimeout)
	startupNow := time.Now().UTC()
	if err := recoverExpiredRuntimeSessionLocks(ctx, store, stdout, startupNow); err != nil {
		return err
	}
	if err := runForeignBootRecoveryOnce(ctx, store, stdout, startupNow, tracker); err != nil {
		return err
	}
	// Reconcile the cached default branch here too (#2145 review, F1).
	//
	// pollRepo does this for the fleet, but THIS supervisor never calls pollRepo -
	// single-repo mode runs startSingleRepoWorkerLoop instead - so without this a
	// `daemon run --repo owner/repo` deployment could never correct a wrong base
	// branch, and the claim that a wrong value is transient would be false for
	// exactly the mode an operator uses to debug one repository.
	//
	// Startup-only rather than per tick: this loop ticks far more often than the
	// fleet poll, the value changes about as often as a repository's default
	// branch does, and every store call here contends for the daemon's single
	// SQLite connection (#2145).
	if record, recErr := store.GetRepo(ctx, d.Repo.FullName()); recErr == nil && strings.TrimSpace(record.CheckoutPath) != "" {
		if branch, branchErr := gitutil.NewHostClient(record.CheckoutPath).RemoteDefaultBranch(ctx); branchErr == nil {
			if changed, updateErr := store.UpdateRepoDefaultBranch(ctx, d.Repo.FullName(), branch); updateErr != nil {
				writeLine(stdout, "%s: default branch reconcile failed: %v", d.Repo.FullName(), updateErr)
			} else if changed {
				writeLine(stdout, "%s: default branch reconciled to %s (was %s)", d.Repo.FullName(), branch, record.DefaultBranch)
			}
		}
	}
	if err := recoverRunningJobsForRepo(ctx, store, stdout, d.Repo.FullName(), rootFilter); err != nil {
		return err
	}
	if err := recoverCancelledRunningJobsForRepo(ctx, store, stdout, d.Repo.FullName(), rootFilter); err != nil {
		return err
	}
	startForeignBootRecoveryLoop(ctx, store, stdout)
	worker := executionBackendJobWorker(store, stdout, home)
	worker.CommenterFactory = worker.defaultCommenter
	worker.Admission = worker.loadAdmissionBudget()
	var stopJobScope func()
	worker.jobScope, stopJobScope = startJobScopeVerifier(ctx, store, worker.Stdout)
	defer stopJobScope()
	var checkoutLock sync.Mutex
	// The in-flight tracker (#562) is what keeps ONE hung/long job from wedging
	// this whole loop: ticks claim + dispatch async and return, while the tracker
	// preserves same-repo serialization, concurrency caps, and poller exclusion.
	// The deferred drain cancels + waits (bounded) for in-flight jobs on exit.
	workerErr := startSingleRepoWorkerLoop(ctx, daemonWorkerLoopInterval, store, worker, live, &checkoutLock, tracker, d.Repo.FullName(), rootFilter, stdout)
	// Delegation worktree reclaim runs beside dispatch (#2517 step 3).
	singleRepo := d.Repo.FullName()
	stopWorktreeReclaim := startWorktreeReclaimLoop(ctx, store, worker, tracker, rootFilter, fixedReclaimRepos(singleRepo), stdout)
	defer stopWorktreeReclaim()
	startBlockedRoleWakeLoop(ctx, store, home, stdout)
	drainWorker := worker
	drainWorker.OwnerGram = sendOwnerGramViaHerdr
	stopReplyWakeDrain := startReplyWakeDrainLoop(ctx, store, drainWorker, tracker, stdout)
	defer stopReplyWakeDrain()
	// A failure to resolve paths only disables the path-dependent housekeeping
	// (logged once); it never aborts the loop.
	paths, pathsErr := pathsFromFlag(home)
	if pathsErr != nil {
		writeLine(stdout, "path-dependent housekeeping disabled: %s", pathsErr)
	} else {
		startTranscriptRetentionLoop(ctx, paths, store, stdout)
		startRuntimeCollectionLoop(ctx, paths, stdout)
	}
	workflowAutoSettle := newWorkflowAutoSettleRetries()
	sqliteMaintenance := &sqliteMaintenanceState{}
	designNotes := &designNotesSweepState{}
	var reviewDeferralsRun time.Time
	var boardSweep time.Time
	// Bounds the poll-error diagnostics below. The poll interval has no minimum, so a
	// persistently failing poll would otherwise write an unbounded, perfectly repetitive
	// stream into the operator's one log -- a diagnostic that drowns the log is a different
	// way of being unobservable. Keyed on the CAUSE, so a NEW failure is never suppressed by
	// a running window.
	// One episode PER POLL MODE, with the routing owned by the reporters object rather than by
	// these call sites (#1381 review).
	pollErrors := newPollErrorReporters(pollErrorReportWindow)
	fullPollRunner, recoveryPollRunner := pollErrors.runners(d)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := receiveSupervisorWorkerError(workerErr); err != nil {
			return err
		}
		runBoardMaintenance(ctx, store, time.Now().UTC(), &boardSweep, stdout)
		// A full PollOnce may mutate the shared checkout (merge retries, task
		// reconciles), so it needs BOTH the checkout lock (excludes the tick, and
		// — because dispatch happens under that lock — excludes NEW jobs starting
		// mid-poll) AND an idle tracker (excludes already in-flight jobs, which
		// the tick no longer holds the lock for while they run, #562). Otherwise
		// fall back to the recovery-command-only poll, exactly as before.
		//
		// Both polls REPORT their error and keep looping, matching every other
		// housekeeping step in this loop (auto-settle, reaper) instead of
		// discarding it. Single-repo mode was the ONE supervisor where a PollOnce failure
		// produced no log line, no escalation note and no persisted LastError; the
		// registered-repo supervisor already surfaces and persists both. That gap only
		// became load-bearing when a CALLER DEFECT could reach here: #1381 made the merge
		// gate REFUSE a malformed gate miss rather than panic, so an unattended daemon
		// survives it -- and an unobservable refusal is that panic traded for silence,
		// which is the worse of the two. The task stays retryable and fails identically
		// every interval with nothing emitted anywhere.
		//
		// Each poll MODE owns its own episode. A single shared reporter meant a successful
		// FULL poll called recordSuccess and cleared every recorded cause, including the
		// recovery path's -- so recovery-fails-R, unrelated-full-succeeds, recovery-fails-R
		// re-emitted R as a fresh onset although recovery never succeeded, and repeated
		// busy/idle alternation walked around the global burst ceiling entirely. A success
		// may only end the episode it actually belongs to.
		polledFull := false
		if checkoutLock.TryLock() {
			if !tracker.busy(d.Repo.FullName()) {
				fullPollRunner.run(ctx, daemonPollTimeout, stdout)
				polledFull = true
			}
			checkoutLock.Unlock()
		}
		if !polledFull {
			recoveryPollRunner.run(ctx, daemonPollTimeout, stdout)
		}
		if pathsErr == nil {
			if err := runWorkflowAutoSettleOnce(ctx, paths, store, time.Now().UTC(), workflowAutoSettle, stdout); err != nil {
				writeLine(stdout, "workflow auto-settle error: %s", err)
			}
			if err := runGhostSessionJobReaperOnce(ctx, paths, store, time.Now().UTC(), stdout); err != nil {
				writeLine(stdout, "ghost session-job reaper error: %s", err)
			}
		}
		if err := runSQLiteIncrementalVacuumOnce(ctx, store, time.Now().UTC(), sqliteMaintenance); err != nil {
			writeLine(stdout, "incremental sqlite vacuum error: %s", err)
		}
		if err := runSQLiteWALCheckpointOnce(ctx, store, time.Now().UTC(), sqliteMaintenance); err != nil {
			writeLine(stdout, "sqlite WAL checkpoint error: %s", err)
		}
		if err := runDesignNotesSweepOnce(ctx, store, time.Now().UTC(), designNotes, stdout); err != nil {
			writeLine(stdout, "design notes sweep error: %s", err)
		}
		if err := runReviewDeferralFilingsOnce(ctx, store, d.Repo.FullName(), time.Now().UTC(), &reviewDeferralsRun, stdout); err != nil {
			writeLine(stdout, "review deferral sweep error: %s", err)
		}
		// Read the warm-reloadable poll interval each cycle (#577) so a SIGHUP
		// change takes effect on the next tick. Fall back to the historical 30s
		// default if it was somehow left non-positive.
		interval := live.pollInterval()
		if interval <= 0 {
			interval = 30 * time.Second
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case err := <-workerErr:
			timer.Stop()
			if err != nil {
				return err
			}
		case <-timer.C:
		}
	}
}

// startSingleRepoWorkerLoop wires the single-repo supervisor's per-tick worker
// closure — the checkout-lock discipline, the warm-reloadable worker/scheduler
// snapshot (#577), and the tracked worker tick (#562) — and starts it on the
// recovering loop. It is the ONE production wiring runSingleRepoSupervisor
// uses; the #562 wedge E2E drives this exact function so the tested loop can
// never drift from the deployed one.
func startSingleRepoWorkerLoop(ctx context.Context, interval time.Duration, store *db.Store, worker jobWorker, live *daemonReloadableConfig, checkoutLock *sync.Mutex, tracker *inflightJobTracker, repo string, rootFilter string, stdout io.Writer) <-chan error {
	return startSupervisorWorkerLoopRecovering(ctx, interval, stdout, func(now time.Time) error {
		// The checkout lock now guards the TICK (maintenance + claim/dispatch),
		// not whole job runs: dispatched jobs execute on their own goroutines
		// after this returns, tracked by the in-flight tracker (#562). Holding it
		// across dispatch is still what makes the poller's full-PollOnce gate
		// race-free (no new checkout-occupying job can start mid-poll).
		checkoutLock.Lock()
		defer checkoutLock.Unlock()
		// Read the warm-reloadable worker count + scheduler mode each tick (#577);
		// the worker is copied per tick so UsePool is race-free with the SIGHUP
		// reload goroutine.
		_, workers, usePool := live.snapshot()
		w := worker
		w.UsePool = usePool
		// nil carrier: this single-repo supervisor tick self-computes the shared
		// candidate sets once for its own tick (#619).
		return runDaemonWorkerTickTracked(ctx, store, w, workers, false, repo, rootFilter, stdout, now, tracker, nil)
	})
}

func startSupervisorWorkerLoopRecovering(ctx context.Context, interval time.Duration, stdout io.Writer, run func(time.Time) error) <-chan error {
	return startSupervisorWorkerLoopInternal(ctx, interval, stdout, run, true)
}

// maxConsecutiveWorkerTickFailures bounds how many CONSECUTIVE recovering
// worker-tick failures the supervisor tolerates before it stops retrying and
// surfaces the error on its channel so the caller (the daemon) exits and
// systemd restarts/alerts. gaijinjoe's #555 made a single transient tick error
// survivable (the daemon no longer wedges), but retry-forever turned a
// PERMANENT infra fault — job-level failures already return nil, so what bubbles
// up here is disk-full / corrupt-or-locked SQLite / a failed migration — into a
// silent false-green daemon: status still "running", zero progress, ~86k log
// lines/day. The streak resets to 0 on any successful tick, so only a genuinely
// stuck daemon escalates. At the capped backoff below this spans a few minutes
// before escalating (1+2+4+8+16 then 30s each ≈ 4m for a 1s base interval).
const maxConsecutiveWorkerTickFailures = 12

// maxWorkerTickBackoff caps the exponential retry sleep applied to a persistent
// recovering-loop fault, so a permanent error backs off to the poll cadence
// instead of spinning at the 1s base interval and flooding the journal.
const maxWorkerTickBackoff = 30 * time.Second

func startSupervisorWorkerLoopInternal(ctx context.Context, interval time.Duration, stdout io.Writer, run func(time.Time) error, recoverErrors bool) <-chan error {
	errCh := make(chan error, 1)
	if interval <= 0 {
		interval = daemonWorkerLoopInterval
	}
	go func() {
		defer close(errCh)
		consecutiveFailures := 0
		for {
			if err := ctx.Err(); err != nil {
				return
			}
			if err := run(time.Now().UTC()); err != nil {
				// A cancellation observed mid-tick is a clean shutdown, never a
				// fault: return WITHOUT logging or counting it toward the
				// escalation streak, so graceful shutdown stays quiet and never
				// pushes context.Canceled onto errCh.
				if errors.Is(err, context.Canceled) || ctx.Err() != nil {
					return
				}
				if !recoverErrors {
					errCh <- err
					return
				}
				consecutiveFailures++
				// A PERSISTENT fault (a bounded streak of consecutive tick
				// errors) is infra-level, not a transient blip: escalate it so
				// the daemon exits instead of spinning silently forever.
				if consecutiveFailures >= maxConsecutiveWorkerTickFailures {
					writeLine(stdout, "daemon worker tick error: %v; %d consecutive failures, escalating", err, consecutiveFailures)
					errCh <- err
					return
				}
				writeLine(stdout, "daemon worker tick error: %v; retrying (%d/%d)", err, consecutiveFailures, maxConsecutiveWorkerTickFailures)
				if sleepErr := sleepSupervisorWorkerLoop(ctx, workerTickBackoff(interval, consecutiveFailures)); sleepErr != nil {
					return
				}
				continue
			}
			// A successful tick clears the streak: only CONSECUTIVE failures
			// escalate, so one bad pass between good ones never trips the ceiling.
			consecutiveFailures = 0
			if err := sleepSupervisorWorkerLoop(ctx, interval); err != nil {
				return
			}
		}
	}()
	return errCh
}

// workerTickBackoff returns the retry sleep for the Nth consecutive recovering
// worker-tick failure: the base interval doubled per failure, capped at
// maxWorkerTickBackoff. consecutiveFailures==1 returns the base interval (his
// original single-transient-error cadence is preserved).
func workerTickBackoff(base time.Duration, consecutiveFailures int) time.Duration {
	if base <= 0 {
		base = daemonWorkerLoopInterval
	}
	backoff := base
	for i := 1; i < consecutiveFailures; i++ {
		if backoff >= maxWorkerTickBackoff {
			return maxWorkerTickBackoff
		}
		backoff *= 2
	}
	if backoff > maxWorkerTickBackoff {
		return maxWorkerTickBackoff
	}
	return backoff
}

func sleepSupervisorWorkerLoop(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func receiveSupervisorWorkerError(errCh <-chan error) error {
	if errCh == nil {
		return nil
	}
	select {
	case err := <-errCh:
		return err
	default:
		return nil
	}
}

type repoCheckoutLocks struct {
	locks sync.Map
}

func (l *repoCheckoutLocks) For(repo string) *sync.Mutex {
	if l == nil {
		return nil
	}
	value, _ := l.locks.LoadOrStore(repo, &sync.Mutex{})
	return value.(*sync.Mutex)
}

type registeredRepoSchedule struct {
	NextPoll    map[string]time.Time
	ErrorStreak map[string]int
	IdleStreak  map[string]int
}

func (s registeredRepoSchedule) ensure() registeredRepoSchedule {
	if s.NextPoll == nil {
		s.NextPoll = map[string]time.Time{}
	}
	if s.ErrorStreak == nil {
		s.ErrorStreak = map[string]int{}
	}
	if s.IdleStreak == nil {
		s.IdleStreak = map[string]int{}
	}
	return s
}

type registeredRepoPoller struct {
	Store            *db.Store
	Workers          int
	DryRun           bool
	Stdout           io.Writer
	RecoveryOnly     bool
	WatchIssues      bool
	AutoMergeEnabled func(repo string) bool
	FilterReviewText func(ctx context.Context, repo, text string) (string, []db.JobEvent, error)
	CheckoutLocks    *repoCheckoutLocks
	// Inflight is the supervisor's in-flight job tracker (#562). A repo with
	// dispatched jobs still running gets the recovery-command-only poll: a full
	// PollOnce may mutate the shared checkout, which used to be excluded by the
	// per-repo lock being held for entire job runs. nil (legacy/test callers)
	// behaves as always-idle.
	Inflight           *inflightJobTracker
	IdleGraceTicks     int
	IdleMaxMultiplier  int
	GitHubClient       func(checkout string) github.Client
	WorkflowFactory    func(store *db.Store, gh github.Client, checkout string) *workflow.Engine
	JobWorkflowFactory func(context.Context, *db.Store, github.Client, string, db.Job) (*workflow.Engine, error)
	// ConfigCache is the per-poll-pass config.toml memo (#1758). The
	// WorkflowFactory closure below captures the same pointer; the pass resets it
	// so the reads stay per-tick. nil (legacy/test callers) resolves directly.
	ConfigCache *tickConfigCache
	// WorkspaceReconciler builds the per-repo remote workspace reconciler
	// (#2678) a full poll hands its open pull requests to. Nil skips it.
	WorkspaceReconciler func(gh github.Client, repo github.Repository) func(context.Context, []github.PullRequest) error
}

// defaultRegisteredRepoPoller wires the registered-repo supervisor's per-tick
// poller. It takes TWO home values with DISTINCT, documented shapes (#459):
//
//   - rawHome: the RAW --home (NOT <home>/.gitmoot). It feeds the READ-ONLY policy
//     loaders — autoMergeEnabledResolver and jobWorker.ConfigHome — each of which
//     resolves it to the config.toml exactly once. Passing a resolved root here
//     would re-append ".gitmoot" inside those loaders and create the phantom
//     <home>/.gitmoot/.gitmoot.
//   - resolvedRoot: the already-resolved <home>/.gitmoot root (config.Paths.Home).
//     It feeds the engine wiring — daemonWorkflowEngine's Home and
//     daemonEventSink — which expect the resolved root and do NOT re-resolve.
//
// The direct pollRegisteredReposWithPoller caller passes "" for both, which is a
// no-op: daemonWorkflowEngine("") leaves Home/EventSink unset.
func defaultRegisteredRepoPoller(store *db.Store, workers int, dryRun bool, stdout io.Writer, rawHome, resolvedRoot string) registeredRepoPoller {
	configCache := &tickConfigCache{}
	return registeredRepoPoller{
		ConfigCache:      configCache,
		Store:            store,
		Workers:          workers,
		DryRun:           dryRun,
		Stdout:           stdout,
		AutoMergeEnabled: autoMergeEnabledResolver(rawHome),
		FilterReviewText: reviewTextFilter(rootConfigFile(resolvedRoot)),
		WorkspaceReconciler: func(gh github.Client, repo github.Repository) func(context.Context, []github.PullRequest) error {
			return workspacePullRequestReconciler(store, rawHome, gh, repo, stdout)
		},
		IdleGraceTicks:    config.DefaultDaemonIdleGraceTicks,
		IdleMaxMultiplier: config.DefaultDaemonIdleMaxMultiplier,
		GitHubClient:      func(checkout string) github.Client { return github.NewClient(checkout) },
		WorkflowFactory: func(store *db.Store, gh github.Client, checkout string) *workflow.Engine {
			engine := daemonWorkflowEngineCached(store, gh, checkout, resolvedRoot, configCache)
			return &engine
		},
		JobWorkflowFactory: func(_ context.Context, store *db.Store, gh github.Client, checkout string, job db.Job) (*workflow.Engine, error) {
			runner, err := defaultJobWorker(store, stdout, rawHome).subprocessRunnerForJob(job)
			if err != nil {
				return nil, err
			}
			engine := daemonWorkflowEngineForRunner(store, gh, checkout, resolvedRoot, runner, nil)
			return &engine, nil
		},
	}
}

// resolveBlockedTTL reads the [orchestrate].blocked_ttl policy (#631) and returns
// the blocked-job sweep window, or 0 when the sweep is DISABLED. It has NO
// default fallback: an unset/empty (or zero, or unparseable) value resolves to 0
// so the sweep stays OFF by default — a blocked job is a human-awaiting decision
// and is never auto-dismissed unless the operator opted in with a positive
// duration. Its config resolution is read-only and shape-tolerant
// (resolveConfigFile + LoadOrchestratePolicy, never config.Initialize) so it is
// phantom-free for either a raw --home or an already-resolved <home>/.gitmoot root.
func resolveBlockedTTL(home string) time.Duration {
	policy := config.DefaultOrchestratePolicy()
	if cfg := resolveConfigFile(home); cfg != "" {
		if loaded, err := config.LoadOrchestratePolicy(config.Paths{ConfigFile: cfg}); err == nil {
			policy = loaded
		}
	}
	raw := strings.TrimSpace(policy.BlockedTTL)
	if raw == "" {
		return 0
	}
	ttl, err := time.ParseDuration(raw)
	if err != nil || ttl <= 0 {
		return 0
	}
	return ttl
}

// resolveBlockedRoleWakeAfter reads the opt-in blocked-since threshold. It is
// read-only and shape-tolerant like resolveBlockedTTL: either a raw --home or an
// already-resolved <home>/.gitmoot root is accepted without initializing or
// re-resolving the home. Zero, missing, or invalid values keep both evaluators
// disabled.
func resolveBlockedRoleWakeAfter(home string) time.Duration {
	policy := config.DefaultOrchestratePolicy()
	if cfg := resolveConfigFile(home); cfg != "" {
		if loaded, err := config.LoadOrchestratePolicy(config.Paths{ConfigFile: cfg}); err == nil {
			policy = loaded
		}
	}
	if policy.BlockedRoleWakeAfter <= 0 {
		return 0
	}
	return policy.BlockedRoleWakeAfter
}

// resolveDelegationWorktreeTTL reads the default-on terminal worktree retention
// policy without initializing or re-resolving the daemon home. Parse errors are
// returned so the caller can surface the skipped housekeeping pass instead of
// silently falling back to destructive defaults.
func resolveDelegationWorktreeTTL(home string) (time.Duration, error) {
	return config.LoadDelegationWorktreeTTL(config.Paths{ConfigFile: resolveConfigFile(home)})
}

// tickConfigCache memoizes the daemon's hot config.toml reads for the span of
// ONE tick (a worker sweep or a poll pass). resolveBlockedTTL,
// resolveBlockedRoleWakeAfter and resolveDelegationWorktreeTTL are each a pure
// function of <home>/config.toml, and each was re-read AND re-parsed once per
// ENABLED REPO per tick: at 45 repos that is 135 opens/tick for the three
// durations (#1758).
//
// It is created FRESH each tick and never retained, so config.toml keeps exactly
// the live tunability it had — one re-read per tick — and only the per-REPO
// repetition disappears. Entries are keyed by their home so a caller passing a
// different one always re-resolves rather than silently reading another home's
// policy. Only SUCCESSES are memoized, matching candidateMemo: a transient read
// failure is retried by the next repo in the sweep instead of being replayed to
// all of them.
//
// Like candidateMemo it carries no mutex because it is consumed only on the
// synchronous tick goroutine — the worker sweep's per-repo loop and the poll
// pass's per-repo loop are both sequential, and neither dispatched jobs nor the
// per-job engine factory touch it. A nil receiver resolves directly, so every
// non-daemon caller and every existing test path stays byte-identical.
type tickConfigCache struct {
	blocked    durationMemo
	delegation durationMemo
	wake       durationMemo
	quietKill  durationMemo
}

type durationMemo struct {
	home  string
	value time.Duration
	done  bool
}

func (m *durationMemo) get(home string, resolve func(string) (time.Duration, error)) (time.Duration, error) {
	if m.done && m.home == home {
		return m.value, nil
	}
	value, err := resolve(home)
	if err != nil {
		return 0, err
	}
	m.home, m.value, m.done = home, value, true
	return value, nil
}

// reset drops every memoized value so the next tick re-reads config.toml. The
// poll pass reuses one cache across passes (the factory closure captures it), so
// this is what keeps its reads per-TICK rather than per-process.
func (c *tickConfigCache) reset() {
	if c == nil {
		return
	}
	*c = tickConfigCache{}
}

func (c *tickConfigCache) blockedJobTTL(home string) time.Duration {
	if c == nil {
		return resolveBlockedTTL(home)
	}
	ttl, _ := c.blocked.get(home, func(h string) (time.Duration, error) { return resolveBlockedTTL(h), nil })
	return ttl
}

func (c *tickConfigCache) quietKillAfter(home string, stdout io.Writer) time.Duration {
	quietAfter, err := c.quietKill.get(home, configuredDaemonQuietKillAfter)
	if err != nil {
		writeLine(stdout, "quiet_kill_after config invalid; using default %s: %v", config.DefaultDaemonQuietKillAfter, err)
		return config.DefaultDaemonQuietKillAfter
	}
	return quietAfter
}

func (c *tickConfigCache) blockedRoleWakeAfter(home string) time.Duration {
	if c == nil {
		return resolveBlockedRoleWakeAfter(home)
	}
	wakeAfter, _ := c.wake.get(home, func(h string) (time.Duration, error) { return resolveBlockedRoleWakeAfter(h), nil })
	return wakeAfter
}

func (c *tickConfigCache) delegationWorktreeTTL(home string) (time.Duration, error) {
	if c == nil {
		return resolveDelegationWorktreeTTL(home)
	}
	return c.delegation.get(home, resolveDelegationWorktreeTTL)
}

func pollRegisteredReposWithPoller(ctx context.Context, poller registeredRepoPoller, schedule registeredRepoSchedule, now time.Time, fallbackPoll time.Duration) (time.Duration, error) {
	schedule = schedule.ensure()
	// Fresh config reads for THIS pass: the factory closure holds the same cache
	// across passes, so resetting here is what keeps the poller's config.toml
	// reads per-tick instead of per-process (#1758).
	poller.ConfigCache.reset()
	repos, err := poller.Store.ListRepos(ctx)
	if err != nil {
		return fallbackPoll, err
	}
	enabled := 0
	polled := 0
	decayed := 0
	wait := fallbackPoll
	waitSet := false
	for _, repoRecord := range repos {
		if !repoRecord.Enabled {
			// Drop any idle streak so a disabled repo re-earns its grace ticks
			// when re-enabled instead of resuming a stale decayed cadence.
			delete(schedule.IdleStreak, repoRecord.FullName())
			continue
		}
		enabled++
		fullName := repoRecord.FullName()
		interval := repoPollInterval(repoRecord.PollInterval, fallbackPoll)
		// Local promotion is a ONE-SHOT exit from idle decay: it applies only
		// to a repo that actually decayed (IdleStreak > 0) and is not in error
		// backoff. Without the streak guard a busy repo would re-poll on every
		// supervisor tick instead of at its configured interval, and without
		// the error guard queued local jobs would override repoBackoffInterval
		// and hammer a failing API at base cadence.
		promoted := false
		if schedule.IdleStreak[fullName] > 0 && schedule.ErrorStreak[fullName] == 0 {
			queued, err := poller.Store.CountQueuedJobsForRepo(ctx, fullName)
			if err != nil {
				return wait, err
			}
			if queued > 0 || poller.Inflight.busy(fullName) {
				promoted = true
				delete(schedule.IdleStreak, fullName)
			}
		}
		dueAt := schedule.NextPoll[fullName]
		if !promoted && !dueAt.IsZero() && dueAt.After(now) {
			if repoIdleMultiplier(schedule.IdleStreak[fullName], poller.IdleGraceTicks, poller.IdleMaxMultiplier) > 1 {
				decayed++
			}
			wait = shorterWait(wait, dueAt.Sub(now), &waitSet)
			continue
		}
		polled++
		result, err := poller.pollRepo(ctx, repoRecord, now)
		if errors.Is(err, db.ErrRepoNotFound) {
			// #2449: `repo remove` ran after this pass listed the repo. That is an
			// operator action, not a daemon failure: forget its schedule and keep
			// polling the rest instead of ending the daemon run.
			writeLine(poller.Stdout, "%s: removed during this poll pass; skipped", fullName)
			delete(schedule.NextPoll, fullName)
			delete(schedule.IdleStreak, fullName)
			delete(schedule.ErrorStreak, fullName)
			continue
		}
		if err != nil {
			return wait, err
		}
		nextInterval := interval
		if result.LastError != "" {
			schedule.ErrorStreak[fullName]++
			delete(schedule.IdleStreak, fullName)
			nextInterval = repoBackoffInterval(interval, schedule.ErrorStreak[fullName])
		} else {
			delete(schedule.ErrorStreak, fullName)
			queued, err := poller.Store.CountQueuedJobsForRepo(ctx, fullName)
			if err != nil {
				return wait, err
			}
			// A repo with open PRs keeps the base cadence: before the PR comment
			// feed (#2791) every open PR cost an unconditional comment read, which
			// kept such a repo from ever counting as idle.
			idle := result.Conditional.Calls > 0 && result.Conditional.Misses == 0 &&
				result.OpenPullRequests == 0 && !poller.Inflight.busy(fullName) && queued == 0
			if idle {
				schedule.IdleStreak[fullName]++
			} else {
				delete(schedule.IdleStreak, fullName)
			}
			multiplier := repoIdleMultiplier(schedule.IdleStreak[fullName], poller.IdleGraceTicks, poller.IdleMaxMultiplier)
			if multiplier > 1 {
				decayed++
				nextInterval = interval * time.Duration(multiplier)
			}
		}
		schedule.NextPoll[fullName] = now.Add(nextInterval)
		wait = shorterWait(wait, nextInterval, &waitSet)
	}
	writeLine(poller.Stdout, "supervised %d enabled repos, polled %d, decayed %d", enabled, polled, decayed)
	if wait <= 0 {
		wait = fallbackPoll
	}
	return wait, nil
}

type registeredRepoPollResult struct {
	LastError   string
	Conditional github.ConditionalRequestStats
	// OpenPullRequests is the open-PR count the poll's listing returned.
	OpenPullRequests int
}

type conditionalRequestStatsProvider interface {
	ConditionalRequestStats() github.ConditionalRequestStats
}

func (p registeredRepoPoller) pollRepo(ctx context.Context, repoRecord db.Repo, now time.Time) (registeredRepoPollResult, error) {
	store := p.Store
	repo, err := github.ParseRepository(repoRecord.FullName())
	if err != nil {
		lastError := err.Error()
		writeLine(p.Stdout, "%s: %s", repoRecord.FullName(), lastError)
		return registeredRepoPollResult{LastError: lastError}, store.UpdateRepoPollResult(ctx, repoRecord.FullName(), now.Format(time.RFC3339), lastError)
	}
	lastPollAt := now.Format(time.RFC3339)
	if strings.TrimSpace(repoRecord.CheckoutPath) == "" {
		message := "registered repo has no checkout path"
		if repoRecord.Enabled && repoRecord.PrimaryCheckoutPath == "" && !p.DryRun && !p.RecoveryOnly {
			err := runDaemonPollWithTimeout(ctx, daemonPollTimeout, func(ctx context.Context) error {
				return p.pollCheckoutlessReviews(ctx, repo)
			})
			if err != nil {
				// Don't put raw forge output in the registry or daemon log.
				message += "; review reconciliation incomplete"
			}
		}
		writeLine(p.Stdout, "%s: %s", repoRecord.FullName(), message)
		return registeredRepoPollResult{LastError: message}, store.UpdateRepoPollResult(ctx, repoRecord.FullName(), lastPollAt, message)
	}
	// A registered repo whose checkout directory is gone (moved, unmounted, or
	// deleted out from under the daemon) cannot be polled, but without this
	// guard it still paid for engine construction, two DB passes, a config
	// parse and a `gh` exec that fails on chdir — every tick, forever (#1758).
	// Same early return as the empty-path case above so the operator-visible
	// signal (log line + repos.last_error) keeps its existing shape.
	if info, err := os.Stat(repoRecord.CheckoutPath); err != nil || !info.IsDir() {
		message := fmt.Sprintf("registered repo checkout path is unavailable: %s", repoRecord.CheckoutPath)
		writeLine(p.Stdout, "%s: %s", repoRecord.FullName(), message)
		return registeredRepoPollResult{LastError: message}, store.UpdateRepoPollResult(ctx, repoRecord.FullName(), lastPollAt, message)
	}
	// Self-heal the cached default branch (#2145). The stored value is consumed
	// as the BASE BRANCH, and it was previously written from the worktree's
	// CURRENT branch, so existing records can name a feature branch that no
	// amount of correct writing afterwards would fix - the bad value is already
	// durable. Reconciling here means a wrong record corrects itself on the next
	// successful poll instead of requiring a manual store edit.
	//
	// Deliberately BEFORE the dry-run return and OUTSIDE the checkout lock: it
	// only reads a symbolic ref and writes one column, so it must not wait on a
	// lock held by a running job, and a dry run should still not be silently
	// operating against a base branch it knows is wrong.
	if branch, branchErr := gitutil.NewHostClient(repoRecord.CheckoutPath).RemoteDefaultBranch(ctx); branchErr == nil {
		if changed, updateErr := store.UpdateRepoDefaultBranch(ctx, repoRecord.FullName(), branch); updateErr != nil {
			writeLine(p.Stdout, "%s: default branch reconcile failed: %v", repoRecord.FullName(), updateErr)
		} else if changed {
			writeLine(p.Stdout, "%s: default branch reconciled to %s (was %s)", repoRecord.FullName(), branch, repoRecord.DefaultBranch)
			repoRecord.DefaultBranch = branch
		}
	}
	// `Workers` is a fleet-wide flag echoed here, not a per-repo pool: no such
	// pool exists, so printing it as one only misleads (#1758).
	writeLine(p.Stdout, "polling %s dry_run=%t", repoRecord.FullName(), p.DryRun)
	if p.DryRun {
		return registeredRepoPollResult{}, store.UpdateRepoPollResult(ctx, repoRecord.FullName(), lastPollAt, "")
	}
	gh := p.GitHubClient(repoRecord.CheckoutPath)
	engine := p.WorkflowFactory(store, gh, repoRecord.CheckoutPath)
	recoveryOnly := p.RecoveryOnly
	if lock := p.CheckoutLocks.For(repoRecord.FullName()); lock != nil {
		if lock.TryLock() {
			defer lock.Unlock()
		} else {
			recoveryOnly = true
		}
	}
	// In-flight gate (#562): jobs no longer run under the per-repo lock, so a
	// held lock alone can't prove the checkout is quiet. While this repo has
	// dispatched jobs still running, degrade to the recovery-only poll — the
	// same exclusion inline execution used to give. Checked AFTER TryLock: new
	// checkout-occupying jobs dispatch only under the lock we now hold, so an
	// idle verdict cannot be raced by a fresh dispatch mid-poll.
	if p.Inflight.busy(repoRecord.FullName()) {
		recoveryOnly = true
	}
	d := daemon.Daemon{
		Repo:     repo,
		Store:    store,
		GitHub:   gh,
		Workflow: engine,
		WorkflowForJob: func(ctx context.Context, job db.Job) (*workflow.Engine, error) {
			if p.JobWorkflowFactory == nil {
				return engine, nil
			}
			return p.JobWorkflowFactory(ctx, store, gh, repoRecord.CheckoutPath, job)
		},
		WatchIssues:      p.WatchIssues,
		AutoMergeEnabled: p.AutoMergeEnabled,
		FilterReviewText: p.FilterReviewText,
	}
	if p.WorkspaceReconciler != nil {
		d.ReconcileOpenPullRequests = p.WorkspaceReconciler(gh, repo)
	}
	// runDaemonPollWithTimeout runs the poll inline, so the callback has returned
	// before the count is read below.
	openPullRequests := 0
	d.OnOpenPullRequests = func(n int) { openPullRequests = n }
	// Bound the poll the same way the single-repo supervisor does (#555 / #536):
	// this call runs while HOLDING the per-repo checkout lock (deferred Unlock
	// above), so a wedged PollOnce would hold that lock forever and freeze this
	// repo's worker ticks — the exact stall #555 targets. The timeout only
	// bounds the poll; the lock's per-repo checkout semantics are unchanged
	// because Unlock still runs via defer once the (now-bounded) poll returns.
	if recoveryOnly {
		err = runDaemonPollWithTimeout(ctx, daemonPollTimeout, d.PollRecoveryCommandsOnce)
	} else {
		err = runDaemonPollWithTimeout(ctx, daemonPollTimeout, d.PollOnce)
	}
	lastError := ""
	if err != nil {
		lastError = err.Error()
		writeLine(p.Stdout, "%s: %s", repoRecord.FullName(), lastError)
	}
	result := registeredRepoPollResult{LastError: lastError, OpenPullRequests: openPullRequests}
	if provider, ok := gh.(conditionalRequestStatsProvider); ok {
		result.Conditional = provider.ConditionalRequestStats()
	}
	return result, store.UpdateRepoPollResult(ctx, repoRecord.FullName(), lastPollAt, lastError)
}

func repoIdleMultiplier(streak, graceTicks, maxMultiplier int) int {
	if maxMultiplier <= 0 {
		maxMultiplier = config.DefaultDaemonIdleMaxMultiplier
	}
	if maxMultiplier <= 1 {
		return 1
	}
	if graceTicks <= 0 {
		graceTicks = config.DefaultDaemonIdleGraceTicks
	}
	if streak < graceTicks {
		return 1
	}
	if streak == graceTicks {
		if maxMultiplier < 2 {
			return maxMultiplier
		}
		return 2
	}
	return maxMultiplier
}

func repoBackoffInterval(base time.Duration, streak int) time.Duration {
	if streak <= 0 {
		return base
	}
	maxBackoff := base * 8
	if maxBackoff < 5*time.Minute {
		maxBackoff = 5 * time.Minute
	}
	backoff := base
	for i := 0; i < streak; i++ {
		if backoff >= maxBackoff/2 {
			return maxBackoff
		}
		backoff *= 2
	}
	if backoff > maxBackoff {
		return maxBackoff
	}
	return backoff
}

func repoPollInterval(value string, fallback time.Duration) time.Duration {
	interval, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || interval <= 0 {
		return fallback
	}
	return interval
}

func shorterWait(current time.Duration, candidate time.Duration, set *bool) time.Duration {
	if candidate <= 0 {
		return current
	}
	if !*set || candidate < current {
		*set = true
		return candidate
	}
	return current
}

// pollErrorReportWindow bounds how often an IDENTICAL poll failure is written to the
// operator's log. It is long relative to any sane poll interval and short relative to how long
// an operator would tolerate silence about an ongoing fault.
const pollErrorReportWindow = 5 * time.Minute

// pollErrorReporterTrackedCauses caps how many distinct causes are remembered, so a cause whose
// text varies on every occurrence cannot grow this map without bound.
const pollErrorReporterTrackedCauses = 32

// pollErrorReporterBurst is the hard ceiling on emissions per window ACROSS ALL causes. Keying
// per cause bounds each cause; it does not bound their number. An error whose text embeds a
// timestamp or SHA makes every occurrence a new key, so per-cause limiting alone degrades to no
// limiting at all -- which is the flood this exists to stop.
const pollErrorReporterBurst = 6

// pollErrorReporter rate-limits repeated poll diagnostics.
//
// The first version remembered only the IMMEDIATELY PREVIOUS cause, which failed three ways
// review demonstrated: A/B/A/B emitted every occurrence despite a stated once-per-cause window;
// dynamic error text was unbounded for the same reason; and A/success/A SUPPRESSED the onset of
// a genuinely new incident, because a single slot cannot distinguish "still failing" from
// "failed, recovered, failed again". The third is the serious one -- a limiter added to stop a
// flood was hiding an onset, the exact failure it claimed to be designed against.
//
// Three mechanisms, because the three failures are independent:
//
//	PER-CAUSE WINDOW - each distinct cause reports at most once per window, so alternating
//	                   causes no longer defeat the limit.
//	RESET ON SUCCESS - a successful poll clears the episode, so a recurrence AFTER recovery is
//	                   a new incident and reports immediately. Silence must never outlive the
//	                   failure that justified it.
//	GLOBAL BURST     - a ceiling across all causes per window, because per-cause keying cannot
//	                   bound a cause whose text is different every time.
//
// It is not safe for concurrent use and does not need to be: it is owned by one supervisor
// loop, which polls sequentially.
type pollErrorReporter struct {
	window      time.Duration
	seen        map[string]time.Time
	windowStart time.Time
	emitted     int
}

func newPollErrorReporter(window time.Duration) *pollErrorReporter {
	if window <= 0 {
		window = pollErrorReportWindow
	}
	return &pollErrorReporter{window: window, seen: make(map[string]time.Time)}
}

// recordSuccess clears the episode. A cause seen before a success and again after it describes
// a NEW incident, and reporting only the first would tell an operator the fault ended when it
// did not.
func (r *pollErrorReporter) recordSuccess() {
	if r == nil {
		return
	}
	r.seen = make(map[string]time.Time)
	r.emitted = 0
	r.windowStart = time.Time{}
}

// pollMode names which poll produced a diagnostic. The full poll and the recovery poll fail for
// different reasons and recover independently, so they are separate episodes.
type pollMode int

const (
	fullPoll pollMode = iota
	recoveryPoll
)

// pollErrorReporters owns one reporter per mode AND the routing between them.
//
// It exists because review found a WIRING defect, not a type defect: a single shared reporter
// meant a successful full poll cleared the recovery path's episode, so recovery-fails-R,
// full-succeeds, recovery-fails-R re-emitted R as a fresh onset although recovery never
// succeeded. The reporters were individually correct the whole time.
//
// Keeping the routing inside one testable object is deliberate. Two loose reporters in the
// supervisor put the decision in the call site, where a test that drives the reporters directly
// cannot observe it -- which is exactly how the first attempt to guard this passed against the
// defect it was written for.
type pollErrorReporters struct {
	byMode map[pollMode]*pollErrorReporter
}

func newPollErrorReporters(window time.Duration) *pollErrorReporters {
	return &pollErrorReporters{byMode: map[pollMode]*pollErrorReporter{
		fullPoll:     newPollErrorReporter(window),
		recoveryPoll: newPollErrorReporter(window),
	}}
}

func (r *pollErrorReporters) shouldReport(mode pollMode, cause string, now time.Time) bool {
	if r == nil {
		return true
	}
	return r.byMode[mode].shouldReport(cause, now)
}

// boundPoll pairs a poll MODE with the poll function and label that belong to it, so a caller
// cannot combine them wrongly.
//
// Four rounds of this PR tried to guard the wiring and failed. Round 3 guarded daemon.Run, which
// has no production callers. Round 4 guarded reporters the test itself constructed. Round 5
// collapsed shouldReport/recordSuccess into one call so the mode was supplied once -- and review
// showed that was still not enough: changing ONLY the recovery call site's mode to fullPoll
// compiled and survived every guard. My comment then called that "a consistent misattribution
// rather than a silent cross-mode reset". THAT WAS WRONG, and review said so: recovery failures
// then share the FULL reporter, so an unrelated successful full poll clears the ongoing recovery
// episode -- exactly the original defect, reached by a different route.
//
// So the mode no longer selects anything at the call site. It selects EVERYTHING, here, once:
// the poll function, the label and the episode are all derived from it. A mutant that changes a
// call site's mode now changes WHICH POLL RUNS, which is directly observable.
type boundPoll struct {
	mode      pollMode
	poll      func(context.Context) error
	label     string
	reporters *pollErrorReporters
}

// bind derives the poll function and label from the mode. This switch is the ONLY place the
// three are associated, so they cannot drift apart at a call site.
func (r *pollErrorReporters) bind(mode pollMode, d daemon.Daemon) boundPoll {
	switch mode {
	case recoveryPoll:
		return boundPoll{mode: mode, poll: d.PollRecoveryCommandsOnce, label: "recovery poll error", reporters: r}
	default:
		return boundPoll{mode: fullPoll, poll: d.PollOnce, label: "poll error", reporters: r}
	}
}

// runners returns the full and recovery runners, in that order.
//
// It exists so the binding is made in ONE place a test can drive. Review defeated the previous
// shape by changing only the recovery call site's bind(recoveryPoll, d) to bind(fullPoll, d):
// that compiled, recovery failures then shared the FULL reporter, and an unrelated successful
// full poll cleared the ongoing recovery episode -- the original defect by another route.
//
// RESIDUAL. I have now stated this limit wrongly TWICE, so it is written narrowly and only
// covers what is actually tested.
//
// First I claimed a wrong call-site mode was "consistent misattribution"; review showed it
// re-shares the full reporter and recreates the original defect. Then I claimed the untested
// surface was "one line -- the destructuring -- and no external test can observe it"; review
// showed swapping it makes the IDLE branch run the recovery poll and silently skip PollOnce and
// all full reconciliation, which IS observable. TestSupervisorIdleBranchRunsTheFullPoll now
// observes it, via WatchIssues: only PollOnce reaches ListIssues.
//
// THE REACHABILITY CLAIM THAT USED TO BE HERE WAS FALSE. It said the branch is unreachable from
// an external test because the checkout lock and in-flight tracker are function-local. Review
// disproved it by seeding a long-running shell job to make the tracker busy, reaching the
// fallback 5/5 times, and killing a mutant every guard in this package survived.
//
// That is the THIRD residual claim I have written here and had disproved -- after "consistent
// misattribution" and "only the destructuring line is untested". The pattern is not that the
// claims were unlucky; it is that I asserted the limits of my own guards without testing them.
// TestSupervisorBusyBranchRunsTheRecoveryPoll reaches the fallback by making the tracker busy
// with a live shell job and kills a mutant that points that branch at the full runner.
func (r *pollErrorReporters) runners(d daemon.Daemon) (full boundPoll, recovery boundPoll) {
	return r.bind(fullPoll, d), r.bind(recoveryPoll, d)
}

// run executes the bound poll and routes its outcome to that mode's episode.
func (b boundPoll) run(ctx context.Context, timeout time.Duration, stdout io.Writer) {
	if err := runDaemonPollWithTimeout(ctx, timeout, b.poll); err != nil {
		if b.reporters.shouldReport(b.mode, err.Error(), time.Now().UTC()) {
			writeLine(stdout, "%s: %s", b.label, err)
		}
		return
	}
	// A clean poll ENDS this mode's episode. Without it a fault that recovers and returns is
	// reported once and then suppressed, which is worse than the unbounded stream it replaced.
	b.reporters.recordSuccess(b.mode)
}

// recordSuccess ends ONLY the episode of the mode that succeeded.
func (r *pollErrorReporters) recordSuccess(mode pollMode) {
	if r == nil {
		return
	}
	r.byMode[mode].recordSuccess()
}

func (r *pollErrorReporter) shouldReport(cause string, now time.Time) bool {
	if r == nil {
		return true
	}
	if r.windowStart.IsZero() || now.Sub(r.windowStart) >= r.window {
		r.windowStart = now
		r.emitted = 0
	}
	if last, ok := r.seen[cause]; ok && now.Sub(last) < r.window {
		return false
	}
	if r.emitted >= pollErrorReporterBurst {
		// Bounded even for ever-changing text. Deliberately silent rather than emitting a
		// "suppressed N" line: that line is itself per-window output and would reintroduce
		// the unbounded stream in a thinner disguise.
		return false
	}
	if len(r.seen) >= pollErrorReporterTrackedCauses {
		r.evictOldest()
	}
	r.seen[cause] = now
	r.emitted++
	return true
}

func (r *pollErrorReporter) evictOldest() {
	oldestKey := ""
	var oldest time.Time
	for k, v := range r.seen {
		if oldestKey == "" || v.Before(oldest) {
			oldestKey, oldest = k, v
		}
	}
	if oldestKey != "" {
		delete(r.seen, oldestKey)
	}
}
