package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/transcript"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const daemonRunningJobStaleAfter = 30 * time.Minute

const defaultDaemonRunningJobStaleAfter = daemonRunningJobStaleAfter

// daemonRunningJobStaleFloor is the smallest GITMOOT_STALE_RUNNING_AFTER we
// honor. The stale-running window is a CRASH BACKSTOP, not a job timeout: it is
// how long a job may sit in 'running' with no lease progress before the daemon
// considers the worker for the stricter same-boot liveness conjunction. A tiny
// value (e.g. 1s) would make the age leg meaningless, so sub-floor values are
// rejected in favor of the default (#560). Transcript progress and runtime
// process identity remain independent mandatory legs before any job is failed.
const daemonRunningJobStaleFloor = 1 * time.Minute

// runtimeLeaseTeardownGrace is added to a job's timeout when sizing its
// runtime-session lock lease so the lease strictly OUTLIVES the run-context
// deadline plus worst-case terminal teardown (runtime subprocess kill + worktree
// force-clean). run() arms the run context at exactly jobTimeout but holds the
// lease through that teardown, which happens AFTER the deadline fires. Without
// this margin the lease would expire in the window [t0+jobTimeout,
// t0+jobTimeout+teardown] while the worker is STILL ALIVE finishing — and
// recoverExpiredRuntimeSessionLocks + DeleteExpiredResourceLocks (runtime:%
// bypasses the not-running guard) would reap that live worker's lock and fail
// its still-'running' owner, starting a SECOND worker on the dirty in-flight
// worktree: the exact #536 clobber. With the grace a NORMALLY-terminating worker
// always releases its lease before it expires; only a genuinely stuck/crashed
// worker past jobTimeout+grace is reaped and failed with recovery evidence.
const runtimeLeaseTeardownGrace = 2 * time.Minute

const daemonJobCancelPollInterval = 250 * time.Millisecond

const daemonWorkerLoopInterval = 1 * time.Second

// foreignBootRecoveryInterval keeps the reboot fast-path comfortably inside
// the one-minute minimum crash-backstop window while avoiding a global DB scan
// on every supervisor iteration.
const foreignBootRecoveryInterval = 15 * time.Second

// worktreeReclaimInterval keeps terminal-task and aged-job candidate queries
// out of the daemon's one-second hot path.
const worktreeReclaimInterval = 5 * time.Minute

const (
	delegationReclaimFailureLogLimit  = 3
	delegationReclaimFailureMaxPaths  = 4096
	delegationReclaimFailureRetention = 24 * time.Hour
	delegationCleanupRetryBudget      = 3
	delegationCleanupRetryDelay       = time.Minute
)

// delegationCleanupPassError stops the current reclaim pass after a selected
// candidate cannot be durably accounted. The failure is already logged through
// the bounded per-path suppression seam; the outer worker tick continues
// ordinary dispatch. Candidate-query and other global store errors remain
// unwrapped and still abort the tick.
type delegationCleanupPassError struct {
	err error
}

func (e *delegationCleanupPassError) Error() string { return e.err.Error() }
func (e *delegationCleanupPassError) Unwrap() error { return e.err }

func stopDelegationCleanupPass(err error) error {
	if err == nil {
		return nil
	}
	return &delegationCleanupPassError{err: err}
}

type delegationReclaimFailure struct {
	count    int
	lastSeen time.Time
}

var delegationReclaimAccounting = struct {
	sync.Mutex
	failures map[string]delegationReclaimFailure
}{
	failures: map[string]delegationReclaimFailure{},
}

func delegationReclaimPath(jobID string, payload string) string {
	if parsed, err := workflow.ParseJobPayload(payload); err == nil {
		return canonicalDelegationReclaimPath(jobID, parsed.WorktreePath)
	}
	return canonicalDelegationReclaimPath(jobID, "")
}

func canonicalDelegationReclaimPath(jobID string, path string) string {
	if path = strings.TrimSpace(path); path != "" {
		return filepath.Clean(path)
	}
	return "job:" + strings.TrimSpace(jobID)
}

func delegationReclaimCandidateJob(ctx context.Context, worker jobWorker, jobID string) (db.Job, error) {
	if worker.ReclaimJobLookup != nil {
		return worker.ReclaimJobLookup(ctx, jobID)
	}
	return worker.Store.GetJob(ctx, jobID)
}

// recordDelegationReclaimFailure counts failures by worktree path and returns
// whether this attempt should be logged. A persistent poison pill therefore
// remains visible for its first few attempts without flooding every daemon tick.
func recordDelegationReclaimFailure(path string, now time.Time) (count int, log bool) {
	delegationReclaimAccounting.Lock()
	defer delegationReclaimAccounting.Unlock()
	entry := delegationReclaimAccounting.failures[path]
	entry.count++
	entry.lastSeen = now
	delegationReclaimAccounting.failures[path] = entry
	if len(delegationReclaimAccounting.failures) > delegationReclaimFailureMaxPaths {
		cutoff := now.Add(-delegationReclaimFailureRetention)
		for candidatePath, candidate := range delegationReclaimAccounting.failures {
			if candidate.lastSeen.Before(cutoff) {
				delete(delegationReclaimAccounting.failures, candidatePath)
			}
		}
		if len(delegationReclaimAccounting.failures) > delegationReclaimFailureMaxPaths {
			oldestPath := ""
			oldestSeen := now
			for candidatePath, candidate := range delegationReclaimAccounting.failures {
				if oldestPath == "" || candidate.lastSeen.Before(oldestSeen) {
					oldestPath = candidatePath
					oldestSeen = candidate.lastSeen
				}
			}
			delete(delegationReclaimAccounting.failures, oldestPath)
		}
	}
	return entry.count, entry.count <= delegationReclaimFailureLogLimit
}

func clearDelegationReclaimFailure(path string) {
	delegationReclaimAccounting.Lock()
	defer delegationReclaimAccounting.Unlock()
	delete(delegationReclaimAccounting.failures, path)
}

func logDelegationReclaimFailure(stdout io.Writer, mode string, phase string, jobID string, path string, err error) {
	count, shouldLog := recordDelegationReclaimFailure(path, time.Now().UTC())
	if !shouldLog {
		return
	}
	writeLine(stdout, "job %s %s delegation worktree reclaim failed path=%s phase=%s attempt=%d: %v", jobID, mode, path, phase, count, err)
	if count == delegationReclaimFailureLogLimit {
		writeLine(stdout, "job %s delegation worktree reclaim path=%s reached %d failures; further identical-path failures are suppressed", jobID, path, count)
	}
}
func logTaskWorktreeReclaimFailure(stdout io.Writer, taskID string, path string, err error) {
	path = filepath.Clean(path)
	count, shouldLog := recordDelegationReclaimFailure(path, time.Now().UTC())
	if !shouldLog {
		return
	}
	writeLine(stdout, "terminal task worktree reclaim failed task=%s path=%s attempt=%d: %v", taskID, path, count, err)
	if count == delegationReclaimFailureLogLimit {
		writeLine(stdout, "terminal task worktree reclaim task=%s path=%s reached %d failures; further identical-path failures are suppressed", taskID, path, count)
	}
}

func logTaskWorktreeRetention(stdout io.Writer, taskID string, path string, classification workflow.TaskWorktreeReclaimClassification, malformedJobID string) {
	if classification == "" {
		return
	}
	path = filepath.Clean(path)
	key := path + "|retained|" + string(classification)
	count, shouldLog := recordDelegationReclaimFailure(key, time.Now().UTC())
	if !shouldLog {
		return
	}
	detail := ""
	if classification == workflow.TaskWorktreeReclaimActiveOwner && strings.TrimSpace(malformedJobID) != "" {
		detail = " malformed_non_final_job=" + strings.TrimSpace(malformedJobID)
	}
	writeLine(stdout, "terminal task worktree retained task=%s path=%s classification=%s observation=%d%s", taskID, path, classification, count, detail)
	if count == delegationReclaimFailureLogLimit {
		writeLine(stdout, "terminal task worktree retention task=%s path=%s classification=%s reached %d observations; further identical retention messages are suppressed", taskID, path, classification, count)
	}
}

func recordDelegationCleanupFailure(ctx context.Context, worker jobWorker, mode, phase, jobID, path string, err error, now time.Time) (db.CleanupObligation, error) {
	reason := db.ClassifyCleanupObligationFailure(phase, err)
	var cause error
	if err != nil {
		cause = errors.New(workflow.RedactCommentText(err.Error()))
	}
	obligation, persistErr := worker.Store.RecordCleanupObligationFailure(
		context.WithoutCancel(ctx), jobID, path, reason, cause, now,
		now.Add(delegationCleanupRetryDelay), delegationCleanupRetryBudget,
	)
	if persistErr != nil {
		logDelegationReclaimFailure(worker.Stdout, mode, phase, jobID, path, fmt.Errorf("%w (persist cleanup obligation: %v)", err, persistErr))
		return db.CleanupObligation{}, fmt.Errorf("persist cleanup obligation for %s: %w", jobID, persistErr)
	}
	logDelegationReclaimFailure(worker.Stdout, mode, phase, jobID, path, err)
	if obligation.State == db.CleanupObligationQuarantined && obligation.AttemptCount == delegationCleanupRetryBudget {
		_ = worker.Store.AddJobEvent(context.WithoutCancel(ctx), db.JobEvent{
			JobID: jobID,
			Kind:  "delegation_worktree_cleanup_quarantined",
			Message: fmt.Sprintf("cleanup obligation %s quarantined after %d attempts: reason=%s path=%s",
				obligation.ResourceID, obligation.AttemptCount, obligation.Reason, obligation.ExpectedPath),
		})
	}
	return obligation, nil
}

// deferDelegationCleanupContention reschedules a candidate whose only problem was
// a busy checkout lock. Contention is not failure: counting it spends the
// three-attempt retry budget and quarantines an obligation that would have
// succeeded as soon as the lock cleared.
func deferDelegationCleanupContention(ctx context.Context, worker jobWorker, mode, jobID, path string, err error, now time.Time) error {
	if _, deferErr := worker.Store.DeferCleanupObligation(
		context.WithoutCancel(ctx), jobID, path, db.CleanupReasonCheckoutLock, now, now.Add(delegationCleanupRetryDelay),
	); deferErr != nil {
		logDelegationReclaimFailure(worker.Stdout, mode, "lock", jobID, path, fmt.Errorf("%w (persist cleanup obligation: %v)", err, deferErr))
		return fmt.Errorf("defer contended cleanup obligation for %s: %w", jobID, deferErr)
	}
	logDelegationReclaimFailure(worker.Stdout, mode, "lock", jobID, path, err)
	return nil
}

func delegationCleanupPathUnavailable(path string) bool {
	return filepath.Clean(strings.TrimSpace(path)) == "."
}

// deferDelegationCleanupSkip moves a selected-but-unattempted row behind the
// bounded host window. The durable next_attempt_at is the fairness cursor: repo
// filters, session filters, non-final state, and held checkouts must not leave the
// same 256 rows monopolizing every tick after a daemon restart.
// deferDelegationCleanupSkipHook runs before each skip deferral; tests use it
// to make these writes as slow as they are on the busy daemon.
var deferDelegationCleanupSkipHook = func() {}

func deferDelegationCleanupSkip(ctx context.Context, worker jobWorker, jobID, path string, reason db.CleanupObligationReason, now time.Time) error {
	deferDelegationCleanupSkipHook()
	if delegationCleanupPathUnavailable(path) {
		return nil
	}
	_, err := worker.Store.DeferCleanupObligation(
		context.WithoutCancel(ctx), jobID, path, reason, now, now.Add(delegationCleanupRetryDelay),
	)
	return err
}

func delegationCleanupContended(err error) bool {
	var blocked workflow.BlockedError
	return errors.As(err, &blocked)
}

func delegationCleanupTargetContained(worker jobWorker, job db.Job, obligation db.CleanupObligation) error {
	payload, err := workflow.DecodeJobPayload(job)
	if err != nil {
		return fmt.Errorf("parse cleanup owner payload: %w", err)
	}
	path := filepath.Clean(strings.TrimSpace(payload.WorktreePath))
	if path == "." || path == "" || !filepath.IsAbs(path) {
		return fmt.Errorf("cleanup path %q is not absolute", payload.WorktreePath)
	}
	if path != filepath.Clean(obligation.ExpectedPath) {
		return fmt.Errorf("cleanup path %q does not match obligation %q", path, obligation.ExpectedPath)
	}
	return workflow.ValidateDelegationCleanupTarget(worker.workflowHome(), job.ID, job.Type, payload)
}

func prepareDelegationCleanup(ctx context.Context, worker jobWorker, mode string, job db.Job, path string, now time.Time) (db.CleanupObligation, bool, error) {
	path = strings.TrimSpace(path)
	if delegationCleanupPathUnavailable(path) {
		// Candidate discovery is a text prefilter and can return whitespace or
		// relative spellings of no resource. Skip before obligation persistence:
		// EnsureCleanupObligation correctly rejects them, but that rejection is
		// not an operational failure and must not wedge the whole reclaim pass.
		return db.CleanupObligation{}, false, nil
	}
	obligation, err := worker.Store.EnsureCleanupObligation(context.WithoutCancel(ctx), job.ID, path, now)
	if err != nil {
		logDelegationReclaimFailure(worker.Stdout, mode, "obligation", job.ID, path, err)
		return db.CleanupObligation{}, false, err
	}
	if obligation.State == db.CleanupObligationQuarantined || obligation.State == db.CleanupObligationRemoved {
		return obligation, false, nil
	}
	if obligation.State != db.CleanupObligationPending && obligation.State != db.CleanupObligationRetryable {
		return obligation, false, fmt.Errorf("cleanup obligation %s has unsupported state %q", obligation.ResourceID, obligation.State)
	}
	if err := delegationCleanupTargetContained(worker, job, obligation); err != nil {
		// #2375: an unavailable [worktrees] mount is an availability condition, not an
		// identity or containment violation. Defer like checkout contention, without
		// spending the failure budget, so a mount outage can never quarantine cleanup.
		if errors.Is(err, workflow.ErrWorktreeRootUnavailable) {
			logDelegationReclaimFailure(worker.Stdout, mode, "worktree_root", job.ID, path, err)
			if deferErr := deferDelegationCleanupSkip(ctx, worker, job.ID, path, db.CleanupReasonTerminalDeferred, now); deferErr != nil {
				return obligation, false, deferErr
			}
			return obligation, false, nil
		}
		if _, persistErr := recordDelegationCleanupFailure(ctx, worker, mode, "identity", job.ID, path, err, now); persistErr != nil {
			return obligation, false, persistErr
		}
		return obligation, false, nil
	}
	return obligation, true, nil
}

// finishDelegationCleanupAttempt records a reclaim outcome. It reads the clock
// itself: the sweep's start time can be many minutes stale by now, and a retry
// deadline computed from it was often already past (#2517).
func finishDelegationCleanupAttempt(ctx context.Context, worker jobWorker, jobID, path string, reclaimed bool) error {
	now := time.Now().UTC()
	if reclaimed {
		if _, err := worker.Store.MarkCleanupObligationRemoved(context.WithoutCancel(ctx), jobID, path, now); err != nil {
			logDelegationReclaimFailure(worker.Stdout, "state", "removed", jobID, path, err)
			return err
		}
		clearDelegationReclaimFailure(path)
		return nil
	}
	// Retry after a minute, unless this attempt's own deferral already chose a
	// later time: a failed evidence capture backs off in the engine
	// (workflow.PreservationDeferredRetryDelay), and overwriting that with one
	// minute would retry it on every sweep again (#2517). The candidate was due
	// when picked, so a later time can only come from this attempt; transient
	// gates keep the minute.
	next := now.Add(delegationCleanupRetryDelay)
	resource := db.CleanupObligationResourceID(jobID, path)
	if current, err := worker.Store.GetCleanupObligation(context.WithoutCancel(ctx), resource); err == nil {
		if chosen, err := time.Parse(time.RFC3339Nano, current.NextAttemptAt); err == nil && chosen.After(next) {
			next = chosen
		}
	}
	if _, err := worker.Store.DeferCleanupObligation(context.WithoutCancel(ctx), jobID, path, db.CleanupReasonTerminalDeferred, now, next); err != nil {
		logDelegationReclaimFailure(worker.Stdout, "state", "deferred", jobID, path, err)
		return err
	}
	return nil
}

// daemonPollTimeout bounds a single repo's PollOnce / PollRecoveryCommandsOnce.
// The poll runs while HOLDING that repo's checkout lock, and both supervisors
// take each repo's lock SEQUENTIALLY, so a wedged (ctx-respecting-but-slow)
// poll on one repo freezes that repo's — and, in the multi-repo sweep, every
// later repo's — worker ticks until it returns (#555 / #536). It is therefore a
// hard STALL bound, not the expected poll duration: reusing
// daemonRunningJobStaleAfter (30 min) here left the sweep frozen for up to half
// an hour, largely defeating #555's anti-stall goal, so it is deliberately much
// tighter. A healthy poll finishes well inside this; exceeding it means the poll
// is wedged and cancelling it (the deferred checkout Unlock still runs, so no
// lock leak) is the correct recovery.
const daemonPollTimeout = 2 * time.Minute

var errRuntimeSessionBusy = errors.New("runtime session is busy")

// runtimeLockWaitEpisodes dedups the runtime_lock_wait job_event: a job that
// bounces busy every dispatcher pass records ONE event per wait EPISODE — the
// first busy since it last acquired its runtime lock, or since daemon start — not
// one per attempt. Before #598 a permanently-contended job wrote a runtime_lock_wait
// row on EVERY dispatch pass (~76k rows / 56% of the whole job_events table), which
// then bloated every per-job ListJobEvents scan the retry/recovery passes run.
//
// The map records, per job id, WHEN that job's episode event was last EMITTED. An
// episode is "open" (suppress further writes) while an entry exists AND is younger
// than runtimeLockWaitEpisodeTTL; the id is cleared outright when the job acquires
// its runtime lock, so the next wait re-emits immediately. For a job that stays
// contended longer than the TTL the episode re-opens and re-emits at most one event
// per TTL — a deliberate liveness signal that the wait is still ongoing, not a
// per-pass flood. Entries also expire: a job that terminates WITHOUT ever acquiring
// (so endRuntimeLockWaitEpisode never runs for it) leaves a stale entry that ages
// past the "open" window and is pruned once the map grows beyond
// runtimeLockWaitEpisodeMax, so terminal-without-acquire jobs can no longer grow the
// map unboundedly. In-memory ⇒ resets on daemon start (matching the "since daemon
// start" episode boundary). Mirrors the preflightWarnByRepo/preflightWarnMu throttle
// style above.
const (
	// runtimeLockWaitEpisodeTTL re-opens a still-contended job's wait episode after
	// this long, so a very long wait re-emits one liveness event per TTL rather than
	// staying silent forever.
	runtimeLockWaitEpisodeTTL = 15 * time.Minute
	// runtimeLockWaitEpisodeMax bounds the episode map: once it exceeds this many
	// entries, markRuntimeLockWaitEpisode prunes every entry older than the TTL
	// (terminal-without-acquire leftovers that endRuntimeLockWaitEpisode will never
	// clear).
	runtimeLockWaitEpisodeMax = 512
)

var (
	runtimeLockWaitMu       sync.Mutex
	runtimeLockWaitEpisodes = map[string]time.Time{}
)

// dispatchDeclineEpisodes dedups the dispatch_declined job_event exactly as
// runtimeLockWaitEpisodes dedups runtime_lock_wait, and for the same measured
// reason: selects runs EVERY SECOND, PER REPO, PER QUEUED JOB, so one row per
// decline would reproduce #598's flood (76k rows, 56% of job_events) on a
// different clause. The key is jobID + reason, so a job whose decline REASON
// CHANGES - limit today, contended runtime tomorrow - records the new reason
// immediately instead of being suppressed by the old one. That is the whole
// diagnostic value: the transition is the interesting event.
//
// Volume is bounded by construction: at most one row per (job, CLAUSE) per TTL,
// so a job stalled 46 minutes on one clause writes 4 rows, not 2760 - and the
// bound holds even though the recorded operands change between passes, because
// the key is the clause and only the message carries the values.
const (
	dispatchDeclineEpisodeTTL = 15 * time.Minute
	dispatchDeclineEpisodeMax = 512
)

var (
	dispatchDeclineMu       sync.Mutex
	dispatchDeclineEpisodes = map[string]time.Time{}
)

// dispatchDeclineEpisodeOpen is READ-ONLY, like runtimeLockWaitEpisodeOpen: a
// failed event write leaves the episode closed so the next pass re-attempts it.
func dispatchDeclineEpisodeOpen(key string) bool {
	dispatchDeclineMu.Lock()
	defer dispatchDeclineMu.Unlock()
	emitted, ok := dispatchDeclineEpisodes[key]
	if !ok {
		return false
	}
	return time.Since(emitted) < dispatchDeclineEpisodeTTL
}

func markDispatchDeclineEpisode(key string) {
	dispatchDeclineMu.Lock()
	defer dispatchDeclineMu.Unlock()
	dispatchDeclineEpisodes[key] = time.Now()
	if len(dispatchDeclineEpisodes) > dispatchDeclineEpisodeMax {
		for k, at := range dispatchDeclineEpisodes {
			if time.Since(at) >= dispatchDeclineEpisodeTTL {
				delete(dispatchDeclineEpisodes, k)
			}
		}
	}
}

// recordDispatchDecline writes ONE dispatch_declined event per (job, reason) per
// episode. detail MUST carry the value the clause tested, not just its name: a
// reason without its operand is another thing to investigate, which is the defect
// this instrumentation exists to remove.
func recordDispatchDecline(ctx context.Context, store *db.Store, job db.Job, clause string, detail string) {
	if store == nil || strings.TrimSpace(clause) == "" || strings.TrimSpace(detail) == "" {
		return
	}
	// KEY ON THE CLAUSE, NOT ON THE DETAIL. The detail carries operands that move
	// between passes - selected= changes with how many jobs were admitted earlier
	// in the same pass, active= changes as instances come and go - so keying on it
	// opens a NEW episode per distinct value and emits a row per operand change.
	// That is the #598 flood wearing a dedup key, and it would have silently
	// broken the bound this whole design exists to hold.
	key := job.ID + "\x00" + clause
	if dispatchDeclineEpisodeOpen(key) {
		return
	}
	if err := store.AddJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: "dispatch_declined", Message: detail}); err != nil {
		// A VISIBILITY FEATURE MUST NOT FAIL INVISIBLY. Retry-next-tick is the
		// intended design - the episode stays closed, so the next pass re-attempts -
		// but a SUSTAINED write failure would then retry forever per declining job
		// with no operator-visible signal at all, which is the exact blindness this
		// change exists to remove. Logged per failed attempt rather than deduped:
		// suppressing the log would recreate the invisibility, and a store that
		// cannot accept a job event is a fleet-level fault where this volume is the
		// least of the problems. Matches event_rule_sink.go's precedent for a
		// best-effort store write in a path with no stdout.
		slog.Warn("dispatch decline event write failed", "job_id", job.ID, "clause", clause, "error", err)
		return
	}
	markDispatchDeclineEpisode(key)
}

// runtimeLockWaitEpisodeOpen reports whether jobID currently has an open, already-
// emitted wait episode: an entry exists AND its event was emitted within the last
// runtimeLockWaitEpisodeTTL. It is READ-ONLY — it never mutates the map — so a
// failed event write (which skips markRuntimeLockWaitEpisode) leaves the episode
// closed and the next bounce re-attempts the write. Call it BEFORE writing; write
// the event iff it returns false.
func runtimeLockWaitEpisodeOpen(jobID string) bool {
	runtimeLockWaitMu.Lock()
	defer runtimeLockWaitMu.Unlock()
	emitted, ok := runtimeLockWaitEpisodes[jobID]
	if !ok {
		return false
	}
	return time.Since(emitted) < runtimeLockWaitEpisodeTTL
}

// markRuntimeLockWaitEpisode records that a runtime_lock_wait event was just emitted
// for jobID, opening (or refreshing) its wait episode. Call it ONLY AFTER AddJobEvent
// succeeds, so a failed write is retried on the next bounce instead of being
// suppressed. It also opportunistically bounds the map: once it exceeds
// runtimeLockWaitEpisodeMax entries, every entry older than the TTL is dropped (these
// are terminal-without-acquire leftovers past their liveness window — a live episode
// is refreshed on each re-emit and so never ages out here).
func markRuntimeLockWaitEpisode(jobID string) {
	runtimeLockWaitMu.Lock()
	defer runtimeLockWaitMu.Unlock()
	runtimeLockWaitEpisodes[jobID] = time.Now()
	if len(runtimeLockWaitEpisodes) > runtimeLockWaitEpisodeMax {
		for id, emitted := range runtimeLockWaitEpisodes {
			if time.Since(emitted) >= runtimeLockWaitEpisodeTTL {
				delete(runtimeLockWaitEpisodes, id)
			}
		}
	}
}

// endRuntimeLockWaitEpisode clears jobID's wait episode once it acquires its
// runtime lock, so a later wait is recorded as a fresh episode.
func endRuntimeLockWaitEpisode(jobID string) {
	runtimeLockWaitMu.Lock()
	defer runtimeLockWaitMu.Unlock()
	delete(runtimeLockWaitEpisodes, jobID)
}

// staleFloorWarnOnce keeps the sub-floor warning from flooding the log: the
// recovery path that reads this runs once per worker-loop tick (~1s), so we warn
// at most once per daemon process.
var staleFloorWarnOnce sync.Once

// configuredDaemonRunningJobStaleAfter resolves the crash-backstop window from
// GITMOOT_STALE_RUNNING_AFTER, falling back to the default when unset, malformed,
// non-positive, OR below daemonRunningJobStaleFloor. This is a CRASH BACKSTOP,
// not a timeout: it bounds how long a job may sit 'running' with no lease
// progress before the daemon checks whether the worker crashed and fails it. A
// sub-floor value (e.g. 1s) would let the backstop fail live workers — most
// dangerously for non-resumable runtimes that hold no lease — so it is rejected
// with a one-time warning rather than honored (#560).
func configuredDaemonRunningJobStaleAfter(stdout io.Writer) time.Duration {
	raw := strings.TrimSpace(os.Getenv("GITMOOT_STALE_RUNNING_AFTER"))
	if raw == "" {
		return defaultDaemonRunningJobStaleAfter
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return defaultDaemonRunningJobStaleAfter
	}
	if d < daemonRunningJobStaleFloor {
		staleFloorWarnOnce.Do(func() {
			writeLine(stdout, "GITMOOT_STALE_RUNNING_AFTER=%s is below the %s crash-backstop floor; using default %s", raw, daemonRunningJobStaleFloor, defaultDaemonRunningJobStaleAfter)
		})
		return defaultDaemonRunningJobStaleAfter
	}
	return d
}

func recoverExpiredRuntimeSessionLocks(ctx context.Context, store *db.Store, stdout io.Writer, now time.Time) error {
	return recoverExpiredRuntimeSessionLocksSkipping(ctx, store, stdout, now, nil)
}

// recoverForeignBootRunners is the #651 cross-boot recovery pass, run eagerly at
// daemon startup and then on a throttled, once-per-supervisor-sweep cadence. When
// this host's boot id differs from the boot id recorded on a running job / held
// runtime-session lock, that owner was claimed on a PREVIOUS boot and its
// in-process worker died when the host rebooted — so it is recovered promptly,
// regardless of any runtime-session lease (which survives a reboot in the DB and
// would otherwise keep the job "held" until it expired: the AC2 gap #536's lease
// gate cannot close by itself).
//
// It fails the foreign-boot running jobs (this covers non-resumable/shell jobs
// too, which hold no lease at all) and reclaims their foreign-boot runtime-session
// locks. Work consumed before a daemon restart is never silently run twice; an
// operator can inspect the durable evidence and explicitly retry.
// It is a STRICT no-op off Linux (BootID()=="") — preserving today's age/lease
// behavior — and never touches a SAME-boot owner, so a live in-process worker is
// never double-run (the #536 protection is untouched).
func recoverForeignBootRunners(ctx context.Context, store *db.Store, stdout io.Writer) error {
	return recoverForeignBootRunnersWithGet(ctx, store, stdout, store.GetJob)
}

func recoverForeignBootRunnersWithGet(ctx context.Context, store *db.Store, stdout io.Writer, getJob func(context.Context, string) (db.Job, error)) error {
	bootID := db.BootID()
	if bootID == "" {
		return nil
	}
	ids, err := store.ListRunningJobIDsFromForeignBoot(ctx, bootID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		job, err := getJob(ctx, id)
		if err != nil {
			writeLine(stdout, "foreign-boot recovery: skipping candidate %s after row lookup failed: %v", id, err)
			continue
		}
		if _, err := failRecoveredRunningJob(ctx, store, stdout, time.Now().UTC(), job, "daemon restart: runner belonged to a previous host boot"); err != nil {
			return err
		}
	}
	released, err := store.ReleaseRuntimeSessionLocksFromForeignBoot(ctx, bootID)
	if err != nil {
		return err
	}
	if released > 0 {
		writeLine(stdout, "reclaimed %d runtime session lock(s) held on a previous boot", released)
	}
	return nil
}

// recoverForeignBootRunnersForSweep is a test seam for pinning the
// supervisor-level call frequency. Production never reassigns it.
var recoverForeignBootRunnersForSweep = recoverForeignBootRunners

func runForeignBootRecoveryOnce(ctx context.Context, store *db.Store, stdout io.Writer, now time.Time, tracker *inflightJobTracker) error {
	if !tracker.foreignBootRecoveryDue(now) {
		return nil
	}
	if err := recoverForeignBootRunnersForSweep(ctx, store, stdout); err != nil {
		return err
	}
	tracker.markForeignBootRecoverySuccessful(now)
	return nil
}

// recoverExpiredRuntimeSessionLocksSkipping is recoverExpiredRuntimeSessionLocks
// with an in-flight owner exclusion (#562): a lock whose owner job is currently
// being run BY THIS PROCESS is neither failed nor reaped even if its lease has
// expired — the owning goroutine is still alive (a ctx-deaf runtime overrunning
// its timeout), and releasing its lock would let a second run of the same
// session start beside it (the #536 hazard). A nil skip set is byte-identical
// to the unskipped recovery.
func recoverExpiredRuntimeSessionLocksSkipping(ctx context.Context, store *db.Store, stdout io.Writer, now time.Time, skipOwners map[string]bool) error {
	expiredRuntimeLocks, err := store.ListExpiredRuntimeSessionLocks(ctx, now)
	if err != nil {
		return err
	}
	// Fail owners BEFORE reaping the lock rows. An expired runtime lease means
	// the job's real timeout + teardown grace has elapsed, so a still-'running'
	// owner is genuinely stale (a normally-terminating worker releases its lock
	// before the grace-padded lease expires — see runtimeLeaseTeardownGrace).
	// Ordering fail-then-delete keeps the two durable: if a mid-loop DB error
	// aborts the sweep, the un-processed locks are still expired and get retried
	// next tick, instead of being deleted up front and losing the recovery signal
	// (which would strand those owners as 'running' until the coarse 30m window).
	preserveOwners := make(map[string]bool, len(skipOwners))
	for owner, skip := range skipOwners {
		if skip {
			preserveOwners[owner] = true
		}
	}
	for _, lock := range expiredRuntimeLocks {
		owner := strings.TrimSpace(lock.OwnerJobID)
		if owner == "" || skipOwners[owner] {
			if owner != "" {
				preserveOwners[owner] = true
			}
			continue
		}
		job, err := store.GetJob(ctx, owner)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		if db.IsSessionRecordedJob(job) && job.State == string(workflow.JobRunning) {
			preserveOwners[owner] = true
			continue
		}
		if _, err := failRecoveredRunningJob(ctx, store, stdout, now, job, "stale recovery: runtime session lock expired with no in-process worker"); err != nil {
			return err
		}
	}
	deleted, err := store.DeleteExpiredResourceLocksExcludingOwners(ctx, now, sortedStringSetKeys(preserveOwners))
	if err != nil {
		return err
	}
	if deleted > 0 {
		writeLine(stdout, "recovered %d expired runtime session locks", deleted)
	}
	return nil
}

// jobEventBlockedTTLExpired is the job_event kind the blocked_ttl sweep appends
// after it dismisses a blocked job (#631). It is DISTINCT from the bare
// "cancelled" event workflow.CancelJob writes so a job's history tells a TTL
// auto-expiry apart from an operator's explicit `job cancel`.
const jobEventBlockedTTLExpired = "blocked_ttl_expired"

// sweepExpiredBlockedJobs is the opt-in blocked-job TTL reaper (#631), mirroring
// recoverExpiredRuntimeSessionLocks's tick cadence. With ttl <= 0 — the DEFAULT,
// [orchestrate].blocked_ttl unset — it is an immediate no-op: a blocked job is
// paused awaiting a human, so it is NEVER auto-dismissed unless the operator opted
// in with a positive duration (so the default path is byte-identical).
//
// Otherwise it dismisses every blocked job whose last transition — updated_at,
// stamped by the blocked transition, falling back to created_at — is older than
// now-ttl. It routes each dismissal through workflow.CancelJob, the SAME single-row
// abandon verb an operator's `job cancel` uses, so the job's best-effort lock
// releases fire; it NEVER raw-writes the cancelled state, which would strand those
// locks. Each successful dismissal appends a distinct jobEventBlockedTTLExpired
// event naming the TTL.
//
// It is resilient: one job's cancel (or event-append) failure is logged and
// skipped so it can never abort the rest of the sweep. A job with no parseable
// timestamp is left alone rather than treated as infinitely old.
func sweepExpiredBlockedJobs(ctx context.Context, store *db.Store, ttl time.Duration, stdout io.Writer, now time.Time) error {
	if ttl <= 0 {
		return nil
	}
	jobs, err := store.ListJobsByState(ctx, string(workflow.JobBlocked))
	if err != nil {
		return err
	}
	cutoff := now.Add(-ttl).UnixMilli()
	swept := 0
	for _, job := range jobs {
		if job.State != string(workflow.JobBlocked) {
			continue
		}
		stamped := parseJobTimeMillis(job.UpdatedAt)
		if stamped == 0 {
			stamped = parseJobTimeMillis(job.CreatedAt)
		}
		if stamped == 0 || stamped >= cutoff {
			continue
		}
		if _, err := workflow.CancelJob(ctx, store, job.ID); err != nil {
			writeLine(stdout, "blocked_ttl sweep: cancel of blocked job %s failed: %v", job.ID, err)
			continue
		}
		// The cancel already succeeded; the history marker is best-effort (like
		// CancelJob's own lock-release events) so a failed append is logged but never
		// undoes the dismissal or aborts the rest of the sweep.
		if err := store.AddJobEvent(ctx, db.JobEvent{
			JobID:   job.ID,
			Kind:    jobEventBlockedTTLExpired,
			Message: fmt.Sprintf("dismissed after blocked_ttl %s elapsed", ttl),
		}); err != nil {
			writeLine(stdout, "blocked_ttl sweep: recording expiry event for job %s failed: %v", job.ID, err)
		}
		swept++
	}
	if swept > 0 {
		writeLine(stdout, "blocked_ttl sweep: dismissed %d blocked job(s) idle longer than %s", swept, ttl)
	}
	return nil
}

func runDaemonPollWithTimeout(ctx context.Context, timeout time.Duration, poll func(context.Context) error) error {
	if timeout <= 0 {
		return poll(ctx)
	}
	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return poll(pollCtx)
}

func recoverRunningJobsForRepo(ctx context.Context, store *db.Store, stdout io.Writer, repoFilter string, rootFilter string) error {
	now := time.Now().UTC()
	return recoverRunningJobsBeforeForRepo(ctx, store, stdout, now, now.Add(-configuredDaemonRunningJobStaleAfter(stdout)), repoFilter, rootFilter)
}

func recoverCancelledRunningJobsForEnabledRepos(ctx context.Context, store *db.Store, rootFilter string, stdout io.Writer) error {
	repos, err := store.ListRepos(ctx)
	if err != nil {
		return err
	}
	var enabled []string
	for _, repo := range repos {
		if repo.Enabled {
			enabled = append(enabled, repo.FullName())
		}
	}
	return recoverCancelledRunningJobs(ctx, store, stdout, enabled, rootFilter)
}

func recoverCancelledRunningJobsForRepo(ctx context.Context, store *db.Store, stdout io.Writer, repoFilter string, rootFilter string) error {
	return recoverCancelledRunningJobs(ctx, store, stdout, []string{repoFilter}, rootFilter)
}

// recoverCancelledRunningJobs settles the cancelled jobs of each repo in
// repoFilters that are in rootFilter's session: repo by repo in the given
// order, each repo's jobs in id order, as one whole-table read per repo used
// to (#2740). It reads the cancelled jobs once, through their index, and
// decodes each payload once. The repo and session checks are
// queuedJobMatchesRepo's and queuedJobMatchesSession's on that payload, not the
// projected columns: this runs at startup, before the job scope is verified.
func recoverCancelledRunningJobs(ctx context.Context, store *db.Store, stdout io.Writer, repoFilters []string, rootFilter string) error {
	if len(repoFilters) == 0 {
		return nil
	}
	jobs, err := store.ListCancelledJobs(ctx)
	if err != nil {
		return err
	}
	sortJobsByID(jobs)
	byRepo := make([][]string, len(repoFilters))
	for _, job := range jobs {
		payload, decodeErr := daemonJobPayload(job)
		if !queuedDecodedJobMatchesSession(job.ID, payload, decodeErr, rootFilter) {
			continue
		}
		for i, repoFilter := range repoFilters {
			if strings.TrimSpace(repoFilter) == "" || (decodeErr == nil && queuedPayloadMatchesRepo(payload, repoFilter)) {
				byRepo[i] = append(byRepo[i], job.ID)
			}
		}
	}
	for _, ids := range byRepo {
		for _, id := range ids {
			settled, err := workflow.SettleCancelledRunningJob(ctx, store, id, "cancelled job recovered after daemon restart")
			if err != nil {
				return err
			}
			if settled {
				writeLine(stdout, "settled cancelled running job %s", id)
			}
		}
	}
	return nil
}

// sortJobsByID puts jobs in Store.ListJobs's order (ORDER BY id: SQLite's
// binary collation, which is Go's string order), for a startup recovery that
// reads one state through its index but keeps the whole-table read's order.
func sortJobsByID(jobs []db.Job) {
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].ID < jobs[j].ID })
}

func recoverRunningJobsBeforeForRepo(ctx context.Context, store *db.Store, stdout io.Writer, now time.Time, before time.Time, repoFilter string, rootFilter string) error {
	return recoverRunningJobsBeforeForRepoSkipping(ctx, store, stdout, now, before, repoFilter, rootFilter, nil)
}

// recoverRunningJobsBeforeForRepoSkipping is recoverRunningJobsBeforeForRepo
// with an in-flight exclusion (#562): a job THIS process is currently running is
// never treated as crashed-stale, even past the coarse 30m backstop with no
// runtime lease (e.g. a long shell-runtime job holds no lease at all). Inline
// execution used to guarantee this by never scanning while a job ran; the async
// dispatcher must guarantee it explicitly. A nil skip set is byte-identical.
func recoverRunningJobsBeforeForRepoSkipping(ctx context.Context, store *db.Store, stdout io.Writer, now time.Time, before time.Time, repoFilter string, rootFilter string, skipJobs map[string]bool) error {
	return recoverRunningJobsBeforeForRepoSkippingWithGet(ctx, store, stdout, now, before, repoFilter, rootFilter, skipJobs, store.GetJob)
}

func recoverRunningJobsBeforeForRepoSkippingWithGet(ctx context.Context, store *db.Store, stdout io.Writer, now time.Time, before time.Time, repoFilter string, rootFilter string, skipJobs map[string]bool, getJob func(context.Context, string) (db.Job, error)) error {
	jobs, err := store.ListRunningJobsUpdatedBefore(ctx, before)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if skipJobs[job.ID] || db.IsSessionRecordedJob(job) {
			continue
		}
		if !queuedJobMatchesRepo(job, repoFilter) || !queuedJobMatchesSession(job, rootFilter) {
			continue
		}
		fresh, err := getJob(ctx, job.ID)
		if err != nil {
			writeLine(stdout, "stale-running recovery: skipping candidate %s after row lookup failed: %v", job.ID, err)
			continue
		}
		if err := recoverRunningJobIfLeaseExpired(ctx, store, stdout, now, fresh); err != nil {
			return err
		}
	}
	return nil
}

func recoverRunningJobIfLeaseExpired(ctx context.Context, store *db.Store, stdout io.Writer, now time.Time, job db.Job) error {
	// Liveness gate (#536): the coarse `updated_at < before` threshold (30m) is a
	// crash backstop, NOT a timeout. A long-running job (e.g. a 4h delegation)
	// holds a runtime-session lock whose LEASE reflects its real job timeout. If
	// that lease has not elapsed the job's timeout has not elapsed, so leave it
	// running — requeuing it would start a second copy that fails on the dirty
	// in-flight worktree and then force-cleans it out from under the live worker.
	//
	// This keys on the lease, NOT on the lock's owner PID: the recorded PID is the
	// gitmoot DAEMON's, not the spawned runtime worker's, so on a daemon restart it
	// is the dead prior daemon even while the reparented worker keeps running — the
	// exact path this recovery is named for. Honoring the lease is correct across a
	// restart (the lease survives in the DB) and immune to PID reuse. The trade-off:
	// a genuinely-crashed worker whose daemon also died is recovered only once its
	// lease expires (recoverExpiredRuntimeSessionLocks reclaims it, then a later
	// tick fails it) rather than at the 30m threshold — promptness traded for
	// never failing live work, the unattended-reliability goal of #536.
	leaseHeld, err := runtimeOwnerLeaseHeld(ctx, store, job.ID, now)
	if err != nil {
		return err
	}
	if leaseHeld {
		return nil
	}
	_, err = failRecoveredRunningJob(ctx, store, stdout, now, job, "daemon restart/stale recovery found no live runtime lease")
	return err
}

const jobRecoveryFailedEvent = "job_recovery_failed"

// failRecoveredRunningJob is the single terminal-write seam for daemon-owned
// crash recovery. It preserves a bounded, redacted transcript tail and elapsed
// time in both the payload and loud audit event, clears stale process identity,
// releases locks, and refuses to touch externally recorded session jobs.
func failRecoveredRunningJob(ctx context.Context, store *db.Store, stdout io.Writer, now time.Time, job db.Job, cause string) (bool, error) {
	return failRunningJob(ctx, store, stdout, now, job, nil, cause)
}

// failClaimedRunningJob is failRecoveredRunningJob for a run THIS process
// claimed: the write lands only while the row is still running at exactly
// generation under runner's claim, so a re-queued and reclaimed row, or one
// another process claimed, is left alone.
//
// A delegation child settled here also records advance_started in the same
// transaction. Its parent's DAG has not seen this failure, and that marker is
// what the advance-retry pass selects on, so the retry/failure_policy and
// continuation run there exactly as for a child whose own advancement failed.
func failClaimedRunningJob(ctx context.Context, store *db.Store, stdout io.Writer, now time.Time, job db.Job, generation int64, runner db.JobRunner, cause string) (bool, error) {
	return failRunningJob(ctx, store, stdout, now, job, &claimedRun{generation: generation, runner: runner}, cause)
}

// claimedRun anchors a settlement to one run this process claimed.
type claimedRun struct {
	generation int64
	runner     db.JobRunner
}

func failRunningJob(ctx context.Context, store *db.Store, stdout io.Writer, now time.Time, job db.Job, claimed *claimedRun, cause string) (bool, error) {
	if job.State != string(workflow.JobRunning) || db.IsSessionRecordedJob(job) {
		return false, nil
	}
	tail := recoveredJobLogTail(store, job.ID)
	elapsed := recoveredJobElapsed(now, job)
	cause = strings.TrimSpace(cause)
	message := fmt.Sprintf("daemon recovery failed running job: cause=%s; elapsed=%s", cause, elapsed)
	if tail != "" {
		message += "\nlast log tail:\n" + tail
	}

	encoded := job.Payload
	delegationChild := false
	var payload workflow.JobPayload
	if err := json.Unmarshal([]byte(job.Payload), &payload); err == nil {
		delegationChild = strings.TrimSpace(payload.ParentJobID) != ""
		payload.RuntimePID = 0
		payload.RuntimePIDStartTime = ""
		payload.RuntimePGID = 0
		payload.FailureDiagnostics = &workflow.FailureDiagnostics{Phase: workflow.FailurePhaseRecovery, StderrTail: tail}
		payload.Result = &workflow.AgentResult{
			Decision: "failed", Summary: fmt.Sprintf("daemon recovery: %s (elapsed %s)", cause, elapsed),
			Findings: []json.RawMessage{}, ChangesMade: []string{}, TestsRun: []string{}, Needs: []string{},
		}
		if b, err := json.Marshal(payload); err == nil {
			encoded = string(b)
		}
	}
	event := db.JobEvent{JobID: job.ID, Kind: jobRecoveryFailedEvent, Message: message}
	var transitioned bool
	var err error
	if claimed == nil {
		transitioned, err = store.TransitionJobStatePayloadWithEvent(ctx, job.ID, string(workflow.JobRunning), string(workflow.JobFailed), encoded, event)
	} else {
		var debt []db.JobEvent
		if delegationChild {
			debt = append(debt, db.JobEvent{JobID: job.ID, Kind: "advance_started", Message: "workflow advancement owed: the daemon failed this delegation child's unsettled run"})
		}
		transitioned, err = store.TransitionClaimedRunningJobPayloadWithEvent(ctx, job.ID, claimed.generation, claimed.runner, string(workflow.JobFailed), encoded, event, debt...)
	}
	if err != nil {
		return false, err
	}
	if transitioned {
		_, _ = store.DeleteResourceLocksByOwnerIfNotRunning(ctx, job.ID, time.Now().UTC())
		writeLine(stdout, "failed recovered running job %s: %s", job.ID, cause)
	}
	return transitioned, nil
}

func recoveredJobElapsed(now time.Time, job db.Job) string {
	// updated_at is the last durable row write, not an immutable claim timestamp.
	// Report a conservative recovery age from that evidence rather than presenting
	// it as total wall-clock execution time; created_at is only a legacy fallback.
	started := parseJobTimeMillis(job.UpdatedAt)
	if started == 0 {
		if parsed, err := time.Parse("2006-01-02 15:04:05 -0700 MST", strings.TrimSpace(job.UpdatedAt)); err == nil {
			started = parsed.UnixMilli()
		}
	}
	if started == 0 {
		started = parseJobTimeMillis(job.CreatedAt)
	}
	if started == 0 {
		return "unknown"
	}
	d := now.Sub(time.UnixMilli(started))
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}

func recoveredJobLogTail(store *db.Store, jobID string) string {
	logsDir := filepath.Join(filepath.Dir(store.DatabasePath()), config.LogsDir)
	// The tail is the END of the run, which a full head no longer holds; the
	// job log reader returns head and tail segments as one stream.
	log, err := transcript.OpenJobLog(transcript.ResolveJobLogPath(logsDir, jobID))
	if err != nil {
		return ""
	}
	defer log.Close()
	const scanBytes = 64 * 1024
	start := log.Size() - scanBytes
	if start < 0 {
		start = 0
	}
	buf := make([]byte, log.Size()-start)
	n, err := log.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	redacted := workflow.RedactCommentText(strings.TrimSpace(string(buf[:n])))
	if len(redacted) <= workflow.MaxStderrTailBytes {
		return redacted
	}
	cut := redacted[len(redacted)-workflow.MaxStderrTailBytes:]
	for len(cut) > 0 && !utf8.RuneStart(cut[0]) {
		cut = cut[1:]
	}
	return cut
}

// tickCandidates memoizes the five per-tick global candidate queries
// (advance retry, comment retry, delegation cleanup, aged job cleanup, and
// terminal task cleanup) so they run once per supervisor tick instead of once
// per enabled repo (#619). Each query takes no repo argument and returns a
// global candidate set that the per-repo pass filters in Go. Before the hoist,
// the multi-repo supervisor invoked each query once per enabled repo. The most
// expensive query materialized about 23.67 MiB of row fetches per call.
//
// Two memoization properties, both implemented once in candidateMemo.get:
//
//  1. SUCCESSES are computed once per tick and shared across every repo's pass, so
//     each query runs once per tick, not once per enabled repo. A job that begins
//     qualifying mid-sweep is therefore not observed until the next tick's fresh
//     carrier — a deliberate, bounded one-tick staleness that self-corrects on the
//     following tick. The carrier is created FRESH each tick (so a candidate that
//     stops qualifying next tick is re-evaluated) and MUST NOT be stored on the
//     long-lived tracker/worker.
//  2. ERRORS are NOT memoized. A failed query leaves the memo unset so the next
//     repo's pass RE-RUNS it. This preserves the per-repo fault isolation the
//     pre-#619 per-repo queries had: a transient store fault (e.g. a single
//     SQLITE_BUSY) fails only the repo that hit it and can self-heal for the rest
//     of the sweep, instead of being replayed to all 18 repos — which would make
//     failed==enabled, error the whole sweep, and feed the consecutive-tick daemon
//     self-exit streak #619 is closing.
//
// No mutex/sync.Once: it is consumed ONLY on the synchronous tick goroutine — the
// per-repo loop in runEnabledRepoWorkerTicksTracked is sequential, and dispatched
// jobs run on their own goroutines and never touch it.
//
// The store dependency is the narrow tickCandidateStore interface (satisfied by
// *db.Store) purely so a counting fake can pin the once-per-tick property in tests;
// production always threads the real *db.Store, so behavior is byte-identical.
type tickCandidateStore interface {
	JobIDsWithPendingAdvanceRetry(ctx context.Context) ([]string, error)
	JobIDsWithPendingCommentRetry(ctx context.Context) ([]string, error)
	AdvanceRetryChanges(ctx context.Context, after int64) (map[string]bool, error)
	CommentRetryChanges(ctx context.Context, after int64) (map[string]bool, error)
	DelegationReclaimCandidates(ctx context.Context) ([]db.ReclaimCandidate, error)
	AgedDelegationReclaimCandidates(ctx context.Context, cutoff time.Time) ([]db.ReclaimCandidate, error)
	TaskIDsWithTerminalWorktree(ctx context.Context) ([]string, error)
	FirstMalformedNonFinalJob(ctx context.Context) (string, error)
	MaxJobEventID(ctx context.Context) (int64, error)
	JobRepos(ctx context.Context, ids []string) (map[string]string, error)
	ListRunningJobsUpdatedBefore(ctx context.Context, before time.Time) ([]db.Job, error)
}

// candidateMemo lazily runs one per-tick candidate query and shares its RESULT
// across the tick's repos, memoizing ONLY a success: get caches the ids on the first
// successful fetch and returns them on every later call, but on a query error it
// returns the error and leaves the memo unset so the next call RE-RUNS fetch
// (retry-on-error — see tickCandidates for why per-repo fault isolation matters). It
// is consumed only on the synchronous tick goroutine, so it needs no synchronization.
type candidateMemo struct {
	attempted bool
	done      bool
	ids       []string
}

// reclaimCandidateMemo is candidateMemo for reclaim candidates, which carry
// their repo (#2517).
type reclaimCandidateMemo struct {
	attempted  bool
	done       bool
	candidates []db.ReclaimCandidate
}

func (m *reclaimCandidateMemo) get(fetch func() ([]db.ReclaimCandidate, error)) ([]db.ReclaimCandidate, error) {
	m.attempted = true
	if m.done {
		return m.candidates, nil
	}
	candidates, err := fetch()
	if err != nil {
		return nil, err
	}
	m.candidates, m.done = candidates, true
	return m.candidates, nil
}

// reclaimCandidateIDsFor returns, in order, the ids of the candidates owned by
// repo (all of them when repo is empty). A repo's pass looks only at its own
// rows, so it never has to touch another repo's (#2517).
func reclaimCandidateIDsFor(candidates []db.ReclaimCandidate, repo string) []string {
	repo = strings.TrimSpace(repo)
	var ids []string
	for _, candidate := range candidates {
		if repo == "" || candidate.Repo == repo {
			ids = append(ids, candidate.JobID)
		}
	}
	return ids
}

func (m *candidateMemo) get(fetch func() ([]string, error)) ([]string, error) {
	m.attempted = true
	if m.done {
		return m.ids, nil
	}
	ids, err := fetch()
	if err != nil {
		return nil, err
	}
	m.ids = ids
	m.done = true
	return m.ids, nil
}

type tickCandidates struct {
	store tickCandidateStore
	// config carries the tick's config.toml memo (#1758). It rides the candidate
	// carrier for the same reason the candidate sets do: the carrier is created
	// once per tick and consumed by every repo in the sweep, so a value resolved
	// here is resolved exactly once per tick instead of once per repo.
	config             tickConfigCache
	advance            candidateMemo
	comment            candidateMemo
	reclaim            reclaimCandidateMemo
	agedReclaim        reclaimCandidateMemo
	taskReclaim        candidateMemo
	malformedOwnerDone bool
	malformedOwnerID   string
	skipAgedReclaim    bool
	// reclaimBudget is this tick's worktree reclaim budget state (#2517).
	reclaimBudget reclaimTickState
	// reclaimAttempts counts the reclaim attempts this carrier reserved
	// checkouts for and started; the background loop reads it to choose its
	// next pause (#2913).
	reclaimAttempts int
	// reserve claims checkout keys for a reclaim attempt; nil reserves
	// nothing (a tick that runs reclaim itself holds the dispatch goroutine).
	reserve func(keys ...string) (func(), bool)
	// events is the supervisor's CROSS-tick job_events cursor cache (#1758). It
	// outlives the carrier (it hangs off the tracker), which is exactly why it is
	// a pointer while config is a value: the config memo must die with the tick,
	// the cursor must survive it. nil disables cursor gating entirely.
	events *jobEventCandidateCache
	// stdout gets one line when events could not be used because a read failed
	// (#3367); nil logs nothing.
	stdout io.Writer
	// advanceByRepo and commentByRepo are this tick's retry candidates sorted
	// by owning repo; see retryCandidatesByRepo.
	advanceByRepo retryCandidatesByRepo
	commentByRepo retryCandidatesByRepo
	// running holds the liveness sweep's shared running-jobs query.
	running runningJobsMemo
	// These host-wide steps already ran successfully this tick.
	blockedTTLSwept      bool
	runtimeLocksSwept    bool
	execInventoryChecked bool
	// blockedSince memoizes the tick's blocked-since event-rule guard.
	blockedSince blockedSinceSinkMemo
	// worktreeRefs is the reclaim attempts' shared path_referenced index
	// (#2691), so a pass reads every job's worktree_path once instead of once
	// per candidate. See worktreeRefIndex.
	worktreeRefs *workflow.WorktreeRefIndex
	// advanceBackoff is the supervisor's CROSS-tick retry schedule for
	// post-delivery advancements that keep failing (#2974). Like events it
	// hangs off the tracker; nil retries every candidate every tick.
	advanceBackoff *advanceRetryBackoff
}

type blockedSinceSinkMemo struct {
	done bool
	home string
	sink events.Sink
}

// blockedSinceEventSink is enabledBlockedSinceEventSink resolved once per tick
// (#2530). It lists every event rule, and the repo sweep asked it once per
// enabled repo every second. Only a success is memoized, so a failed read is
// retried by the next repo, as it was before.
func (c *tickCandidates) blockedSinceEventSink(ctx context.Context, store *db.Store, home string) (events.Sink, error) {
	if c.blockedSince.done && c.blockedSince.home == home {
		return c.blockedSince.sink, nil
	}
	sink, err := enabledBlockedSinceEventSink(ctx, store, home)
	if err != nil {
		return nil, err
	}
	c.blockedSince = blockedSinceSinkMemo{done: true, home: home, sink: sink}
	return sink, nil
}

// reclaimTickBudget bounds the wall time one worker tick spends starting
// worktree reclaim candidates of one reclaim pass kind, across all repos
// (#2517). Housekeeping runs before dispatch in the sequential repo sweep, so
// unbounded reclaim on a slow worktree mount stalled job dispatch fleet-wide
// for 8-36 minutes. A candidate already started finishes; no new one starts
// once the budget is spent. Each pass kind has its own budget, so the
// every-tick skipped pass cannot starve the aged and task passes. A var only
// so tests can shorten it.
var reclaimTickBudget = 10 * time.Second

// Reclaim pass kinds, each with its own budget and resume position.
const (
	reclaimPassSkipped = "skipped_delegation"
	reclaimPassAged    = "aged_delegation"
	reclaimPassTask    = "terminal_task"
)

// reclaimTickState is one tick's reclaim budget use per pass kind.
type reclaimTickState struct {
	// skipWritesStarted is, per pass kind, when this tick first deferred a
	// candidate it skipped (another repo's row, not final, checkout held);
	// each kind's skip writes get their own reclaimTickBudget (#2519 review),
	// so one kind's skips can never stop another kind's window advancing.
	skipWritesStarted map[string]time.Time
	started           map[string]time.Time
	serving           map[string]string
	ran               map[string]bool
	resumeSeen        map[string]bool
	denied            map[string]string
	resume            *reclaimResume
}

// reclaimResume carries, across ticks, the repo whose reclaim pass of each
// kind was the first cut off by the budget (#2517 review). The repo sweep
// order is fixed, so without it the first repo with slow candidates would take
// the whole budget on every tick and the later repos would never get one. The
// next tick that runs that kind skips repos before the resume repo, starts
// there, and then continues in order; it lives on the tracker.
type reclaimResume struct {
	mu   sync.Mutex
	repo map[string]string
}

func (r *reclaimResume) get(kind string) string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.repo[kind]
}

func (r *reclaimResume) set(kind, repo string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.repo == nil {
		r.repo = map[string]string{}
	}
	if repo == "" {
		delete(r.repo, kind)
		return
	}
	r.repo[kind] = repo
}

// reclaimPassStart records that a reclaim pass of kind runs for repo in this
// tick, so the resume position is consumed once that repo's turn comes, even
// when the repo has no candidate left.
func (c *tickCandidates) reclaimPassStart(kind, repo string) {
	if c == nil {
		return
	}
	state := &c.reclaimBudget
	if state.ran == nil {
		state.ran, state.resumeSeen = map[string]bool{}, map[string]bool{}
	}
	state.ran[kind] = true
	if resume := state.resume.get(kind); resume != "" && resume == repo {
		state.resumeSeen[kind] = true
	}
}

// reclaimMayStart reports whether a reclaim pass of kind may start another
// candidate for repo now. A repo before the resume position (this kind's
// resume repo not reached yet in this tick) waits; otherwise the kind's budget
// decides, and the first repo it turns away becomes the next resume position.
// A nil carrier never limits.
func (c *tickCandidates) reclaimMayStart(kind, repo string, now time.Time) bool {
	if c == nil {
		return true
	}
	state := &c.reclaimBudget
	if resume := state.resume.get(kind); resume != "" && !state.resumeSeen[kind] {
		return false
	}
	if state.started == nil {
		state.started, state.denied, state.serving = map[string]time.Time{}, map[string]string{}, map[string]string{}
	}
	started, ok := state.started[kind]
	if !ok {
		state.started[kind] = now
	} else if now.Sub(started) >= reclaimTickBudget {
		// The repo the budget ran out in had its turn; the next one to be
		// turned away goes first next time.
		if state.denied[kind] == "" && state.serving[kind] != repo {
			state.denied[kind] = repo
		}
		return false
	}
	state.serving[kind] = repo
	return true
}

// reserveCheckouts claims keys through c.reserve; without one it always
// succeeds and reserves nothing.
func (c *tickCandidates) reserveCheckouts(keys ...string) (func(), bool) {
	if c == nil || c.reserve == nil {
		return func() {}, true
	}
	return c.reserve(keys...)
}

// deferReclaimSkip defers a reclaim candidate this pass skipped without
// attempting it (#2519 review). The candidate list is shared by every repo in
// the sweep, so without care each repo rewrote every other repo's rows:
//   - a row that is not due is left alone: it was already deferred in this
//     sweep, possibly by its own repo's attempt with a much later retry (a
//     failed capture backs off up to six hours), which must not be shortened;
//   - skip writes take a lifecycle lock each, so they have their own time
//     budget per tick; once it is spent, skips write nothing (the row stays
//     due and a later tick defers it).
//
// The new deadline is taken from the real clock, not the sweep's start.
func (c *tickCandidates) deferReclaimSkip(ctx context.Context, worker jobWorker, kind, jobID, path string, reason db.CleanupObligationReason) error {
	return c.deferReclaimSkipUntil(ctx, worker, kind, jobID, path, reason, time.Time{})
}

// deferReclaimSkipUntil is deferReclaimSkip to the deadline until; zero is
// the usual short retry.
func (c *tickCandidates) deferReclaimSkipUntil(ctx context.Context, worker jobWorker, kind, jobID, path string, reason db.CleanupObligationReason, until time.Time) error {
	now := time.Now().UTC()
	if current, err := worker.Store.GetCleanupObligation(ctx, db.CleanupObligationResourceID(jobID, path)); err == nil {
		if next, err := time.Parse(time.RFC3339Nano, current.NextAttemptAt); err == nil && next.After(now) {
			return nil
		}
	}
	if c != nil {
		state := &c.reclaimBudget
		if state.skipWritesStarted == nil {
			state.skipWritesStarted = map[string]time.Time{}
		}
		if started, ok := state.skipWritesStarted[kind]; !ok {
			state.skipWritesStarted[kind] = now
		} else if now.Sub(started) >= reclaimTickBudget {
			return nil
		}
	}
	if until.IsZero() {
		return deferDelegationCleanupSkip(ctx, worker, jobID, path, reason, now)
	}
	deferDelegationCleanupSkipHook()
	if delegationCleanupPathUnavailable(path) {
		return nil
	}
	_, err := worker.Store.DeferCleanupObligation(context.WithoutCancel(ctx), jobID, path, reason, now, until)
	return err
}

// leaveSkippedReclaimToAged handles, in the skipped pass, a candidate only
// aged cleanup can remove (workflow.CleanupRemovableOnlyWhenAged). The
// skipped pass used to attempt it: ordinary cleanup refused it and the pass
// pushed the deadline the aged pass shares a minute out, on every loop pass,
// without counting an attempt. The aged pass runs after it in the same loop
// pass and selects only due rows, so it never found the row due and the
// worktree was never reclaimed (#2531: the live herdrup and reframekit
// reviews). Now the skipped pass does not attempt it: before the aged TTL
// has passed it defers the row to the moment the aged pass can take it;
// after, it leaves the row due for the aged pass, whose failures are counted
// and back off. With the aged pass disabled nothing can remove it, so it
// backs off like any stable refusal.
func leaveSkippedReclaimToAged(ctx context.Context, worker jobWorker, cand *tickCandidates, job db.Job, path string) error {
	now := time.Now().UTC()
	var obligation *db.CleanupObligation
	if current, err := worker.Store.GetCleanupObligation(ctx, db.CleanupObligationResourceID(job.ID, path)); err == nil {
		obligation = &current
	}
	ttl, err := cand.config.delegationWorktreeTTL(filepath.Dir(worker.Store.DatabasePath()))
	if err != nil || ttl <= 0 {
		created := ""
		if obligation != nil {
			created = obligation.CreatedAt
		}
		return cand.deferReclaimSkipUntil(ctx, worker, reclaimPassSkipped, job.ID, path, db.CleanupReasonTerminalDeferred,
			now.Add(workflow.PreservationDeferredRetryDelay(created, now)))
	}
	terminal, known := workflow.CleanupTerminalTime(job, obligation)
	if !known {
		return nil
	}
	if eligible := terminal.Add(ttl); eligible.After(now) {
		return cand.deferReclaimSkipUntil(ctx, worker, reclaimPassSkipped, job.ID, path, db.CleanupReasonTerminalDeferred, eligible)
	}
	return nil
}

// finishReclaimTick moves each kind that ran this tick to its next resume
// position: the first repo the budget turned away, or none (back to the start
// of the sweep order). A resume repo that never came up this tick is dropped,
// so a removed repo cannot hold the others back.
func (c *tickCandidates) finishReclaimTick() {
	if c == nil {
		return
	}
	for kind := range c.reclaimBudget.ran {
		c.reclaimBudget.resume.set(kind, c.reclaimBudget.denied[kind])
	}
}

// newTickCandidates is a package var (not a plain func) only so the once-per-tick
// regression test can substitute a carrier backed by a counting store; production
// never reassigns it.
var newTickCandidates = func(store tickCandidateStore) *tickCandidates {
	return &tickCandidates{store: store}
}

// worktreeRefIndex returns the carrier's path_referenced index, created on
// first use; the index itself reads the jobs table only when first asked.
// A nil carrier returns nil, which leaves each cleanup its own index.
func (c *tickCandidates) worktreeRefIndex() *workflow.WorktreeRefIndex {
	if c == nil {
		return nil
	}
	if c.worktreeRefs == nil {
		c.worktreeRefs = &workflow.WorktreeRefIndex{}
	}
	return c.worktreeRefs
}

// runningJobsMemo is one tick's ListRunningJobsUpdatedBefore result.
type runningJobsMemo struct {
	done   bool
	before time.Time
	jobs   []db.Job
}

// runningJobsUpdatedBefore is the store query of the same name, run once per
// tick for every repo. Its rows age while the tick runs, so a caller re-reads a
// job before acting on it. Only success is memoized, as in candidateMemo.
func (c *tickCandidates) runningJobsUpdatedBefore(ctx context.Context, before time.Time) ([]db.Job, error) {
	if c.running.done && c.running.before.Equal(before) {
		return c.running.jobs, nil
	}
	jobs, err := c.store.ListRunningJobsUpdatedBefore(ctx, before)
	if err != nil {
		return nil, err
	}
	c.running = runningJobsMemo{done: true, before: before, jobs: jobs}
	return jobs, nil
}

// retryCandidatesByRepo holds one retry pass's candidates by owning repo, each
// repo's in candidate order. nil until the tick's first repo sorted them.
type retryCandidatesByRepo map[string][]string

// ownedBy returns the candidates that repoFilter's pass must look at (all of
// them when it is empty). The candidate sets are host-wide and the retry passes
// run once per enabled repo, so the first repo lists and sorts them for the
// whole tick (#2530, #3340).
//
// A pass still re-reads its own candidates fresh and re-runs every original
// predicate on that row, so this can never make a pass act on a job it would
// have skipped. It can make a pass miss one: jobs.repo is trusted when it is
// filled, and the startup repair of that column skips finished jobs, so a
// finished job whose column names another repo than its payload is not retried.
// Every payload writer keeps the two equal. Like candidateMemo it memoizes only
// success.
func (r *retryCandidatesByRepo) ownedBy(ctx context.Context, store tickCandidateStore, list func(context.Context) ([]string, error), repoFilter string) ([]string, error) {
	repoFilter = strings.TrimSpace(repoFilter)
	if repoFilter == "" {
		return list(ctx)
	}
	if *r == nil {
		ids, err := list(ctx)
		if err != nil {
			return nil, err
		}
		repos, err := store.JobRepos(ctx, ids)
		if err != nil {
			return nil, err
		}
		byRepo := retryCandidatesByRepo{}
		for _, id := range ids {
			if repo := repos[id]; repo != "" {
				byRepo[repo] = append(byRepo[repo], id)
			}
		}
		*r = byRepo
	}
	return (*r)[repoFilter], nil
}

// jobEventCandidateKind indexes the candidate sets whose value is a pure function
// of job_events and can therefore be gated on that table's change cursor.
type jobEventCandidateKind int

const (
	jobEventCandidateAdvance jobEventCandidateKind = iota
	jobEventCandidateComment
	jobEventCandidateKindCount
)

// jobEventCandidateCache carries the advance- and comment-retry candidate sets
// ACROSS ticks, keyed by db.MaxJobEventID. Both queries GROUP BY job_id over the
// whole of job_events (1.6M rows on the affected host and growing without bound)
// and ran every ~2.5s whether or not a single event had been written (#1758).
// While the cursor stands still the set is reused; when it moved, only the
// events written since are read and applied to it (#3358). The whole table is
// searched on the first tick, and whenever the cursor cannot be trusted: it
// could not be read, it went back, or reading the new events failed.
//
// Two properties make that safe, and the second is the one worth guarding:
//
//  1. Soundness of the key: see db.MaxJobEventID. Both gated queries read only
//     (id, kind, job_id), which no production write mutates in place, and rows are
//     otherwise append-only — so an unmoved maximum means an unchanged result.
//  2. Ordering: the cursor is read BEFORE the query it guards. An event written
//     between the two is then either seen by the query (fine) or not — but either
//     way the RECORDED cursor pre-dates it, so the next tick sees a moved cursor
//     and reads it. Recording the cursor after the query would let exactly that
//     event be skipped forever. The worst case is therefore a candidate deferred
//     by one tick, never dropped. An event read twice gives the same answer.
//
// It is guarded by a mutex rather than relying on the tick goroutine: the carrier
// is per-tick and single-threaded, but this cache is shared by every carrier the
// supervisor makes, and the single-repo and fleet loops both reach it.
type jobEventCandidateCache struct {
	mu      sync.Mutex
	entries [jobEventCandidateKindCount]jobEventCandidateEntry
}

type jobEventCandidateEntry struct {
	cursor int64
	valid  bool
	ids    []string
}

func (c *jobEventCandidateCache) last(kind jobEventCandidateKind) jobEventCandidateEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries[kind]
}

func (c *jobEventCandidateCache) remember(kind jobEventCandidateKind, cursor int64, ids []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[kind] = jobEventCandidateEntry{cursor: cursor, valid: true, ids: ids}
}

// jobEventCandidates returns one job_events-derived candidate set: the last
// tick's, brought up to date by changes, or searched for in full by fetch when
// there is no last set or its cursor cannot be trusted. The cache may only ever
// remove redundant work, so every doubt degrades to fetch, not to a skip. A
// failed read is logged: if it kept failing, every pass would be a slow full
// search and nothing would say why (#3367).
func (c *tickCandidates) jobEventCandidates(ctx context.Context, kind jobEventCandidateKind, fetch func(context.Context) ([]string, error), changes func(context.Context, int64) (map[string]bool, error)) ([]string, error) {
	if c.events == nil {
		return fetch(ctx)
	}
	cursor, err := c.store.MaxJobEventID(ctx)
	if err != nil {
		c.logFullSearch(err)
		return fetch(ctx)
	}
	last := c.events.last(kind)
	if last.valid && last.cursor == cursor {
		return last.ids, nil
	}
	if last.valid && last.cursor < cursor {
		changed, err := changes(ctx, last.cursor)
		if err == nil {
			ids := applyCandidateChanges(last.ids, changed)
			c.events.remember(kind, cursor, ids)
			return ids, nil
		}
		c.logFullSearch(err)
	}
	ids, err := fetch(ctx)
	if err != nil {
		return nil, err
	}
	c.events.remember(kind, cursor, ids)
	return ids, nil
}

func (c *tickCandidates) logFullSearch(err error) {
	if c.stdout != nil {
		writeLine(c.stdout, "reading the new run events failed, searching all of them for pending retries: %v", err)
	}
}

// applyCandidateChanges returns ids, in order, with each changed job added or
// removed. ids is shared with earlier ticks and stays as it is.
func applyCandidateChanges(ids []string, changed map[string]bool) []string {
	if len(changed) == 0 {
		return ids
	}
	updated := make([]string, 0, len(ids)+len(changed))
	for _, id := range ids {
		if _, ok := changed[id]; !ok {
			updated = append(updated, id)
		}
	}
	for id, pending := range changed {
		if pending {
			updated = append(updated, id)
		}
	}
	slices.Sort(updated)
	return updated
}

func (c *tickCandidates) advanceRetryCandidates(ctx context.Context) ([]string, error) {
	return c.advance.get(func() ([]string, error) {
		ids, err := c.jobEventCandidates(ctx, jobEventCandidateAdvance, c.store.JobIDsWithPendingAdvanceRetry, c.store.AdvanceRetryChanges)
		if err == nil {
			c.advanceBackoff.retain(ids)
		}
		return ids, err
	})
}

func (c *tickCandidates) commentRetryCandidates(ctx context.Context) ([]string, error) {
	return c.comment.get(func() ([]string, error) {
		return c.jobEventCandidates(ctx, jobEventCandidateComment, c.store.JobIDsWithPendingCommentRetry, c.store.CommentRetryChanges)
	})
}

// delegationReclaimCandidates returns the skipped-delegation reclaim
// candidates owned by repo (every repo's when empty), from the tick's one
// shared query.
func (c *tickCandidates) delegationReclaimCandidates(ctx context.Context, repo string) ([]string, error) {
	candidates, err := c.skippedReclaimRows(ctx)
	if err != nil {
		return nil, err
	}
	return reclaimCandidateIDsFor(candidates, repo), nil
}

// agedDelegationReclaimCandidates is delegationReclaimCandidates for the aged
// pass.
func (c *tickCandidates) agedDelegationReclaimCandidates(ctx context.Context, cutoff time.Time, repo string) ([]string, error) {
	candidates, err := c.agedReclaimRows(ctx, cutoff)
	if err != nil {
		return nil, err
	}
	return reclaimCandidateIDsFor(candidates, repo), nil
}

func (c *tickCandidates) skippedReclaimRows(ctx context.Context) ([]db.ReclaimCandidate, error) {
	return c.reclaim.get(func() ([]db.ReclaimCandidate, error) {
		return c.store.DelegationReclaimCandidates(ctx)
	})
}

func (c *tickCandidates) agedReclaimRows(ctx context.Context, cutoff time.Time) ([]db.ReclaimCandidate, error) {
	if c.skipAgedReclaim {
		return nil, nil
	}
	return c.agedReclaim.get(func() ([]db.ReclaimCandidate, error) {
		return c.store.AgedDelegationReclaimCandidates(ctx, cutoff)
	})
}

// reclaimCandidateRepos returns, sorted, the repos owning this tick's skipped
// reclaim candidates and, with a positive ttl, its aged ones, from the same
// shared queries the passes read.
func (c *tickCandidates) reclaimCandidateRepos(ctx context.Context, now time.Time, ttl time.Duration) ([]string, error) {
	candidates, err := c.skippedReclaimRows(ctx)
	if err != nil {
		return nil, err
	}
	if ttl > 0 {
		aged, err := c.agedReclaimRows(ctx, now.Add(-ttl))
		if err != nil {
			return nil, err
		}
		candidates = append(candidates[:len(candidates):len(candidates)], aged...)
	}
	seen := map[string]bool{}
	var repos []string
	for _, candidate := range candidates {
		if repo := strings.TrimSpace(candidate.Repo); repo != "" && !seen[repo] {
			seen[repo] = true
			repos = append(repos, repo)
		}
	}
	sort.Strings(repos)
	return repos, nil
}

func (c *tickCandidates) terminalTaskWorktreeCandidates(ctx context.Context) ([]string, error) {
	if c.skipAgedReclaim {
		return nil, nil
	}
	return c.taskReclaim.get(func() ([]string, error) {
		return c.store.TaskIDsWithTerminalWorktree(ctx)
	})
}

func (c *tickCandidates) firstMalformedNonFinalJob(ctx context.Context) (string, error) {
	if c.malformedOwnerDone {
		return c.malformedOwnerID, nil
	}
	id, err := c.store.FirstMalformedNonFinalJob(ctx)
	if err != nil {
		return "", err
	}
	c.malformedOwnerID = id
	c.malformedOwnerDone = true
	return id, nil
}

// retryPendingJobAdvancements re-fires the post-delivery advancement for any
// terminal job whose latest advancement event is still an unreconciled attempt
// marker (advance_started/advance_retry). It is BOUNDED, not a full-table scan
// (#598): rather than list EVERY job and re-read each terminal job's full event
// history (ListJobEvents) on every 1s worker tick — O(jobs × events), which burned
// a core once a few hundred terminal jobs had accumulated — it asks the store for
// ONLY the (small) set of jobs whose latest tracked advancement event is a pending
// marker, and GetJob's just those. Each candidate is then re-verified with the Go
// predicate jobNeedsAdvanceRetry, so behavior is identical to the old per-job walk;
// the state/repo/session filters and the checkoutHeld gate are preserved verbatim.
// The candidate set comes from the per-tick tickCandidates carrier (#619) so the
// underlying GROUP BY query runs once per tick, not once per enabled repo.
//
// checkoutHeld (nil ⇒ no gate, the legacy inline-tick behavior) reports whether an
// in-flight dispatched job currently holds a checkout key: a candidate whose own
// checkout key is held is skipped this tick (#562 review) — advancement mutates that
// checkout, and the live path only ever runs it under the job's own key — and
// retried on a later tick once the key frees, instead of gating ALL retries on
// whole-repo idleness (which a steady backlog can prevent indefinitely, freezing
// merge retries).
func retryPendingJobAdvancements(ctx context.Context, worker jobWorker, repoFilter string, rootFilter string, checkoutHeld func(string) bool, cand *tickCandidates) error {
	jobIDs, err := cand.advanceByRepo.ownedBy(ctx, cand.store, cand.advanceRetryCandidates, repoFilter)
	if err != nil {
		return err
	}
	for _, jobID := range jobIDs {
		// Checked first because it is free: a job still backing off skips
		// every lookup below (#2974).
		if !cand.advanceBackoff.due(jobID) {
			continue
		}
		job, err := worker.Store.GetJob(ctx, jobID)
		if errors.Is(err, sql.ErrNoRows) {
			// A marker event with no surviving job row (e.g. a pruned job): nothing
			// to advance, and erroring here would abort the whole tick.
			continue
		}
		if err != nil {
			return err
		}
		if !jobStateCanRetryAdvancement(job.State) || !queuedJobMatchesRepo(job, repoFilter) || !queuedJobMatchesSession(job, rootFilter) {
			continue
		}
		needsRetry, err := worker.jobNeedsAdvanceRetry(ctx, job.ID)
		if err != nil {
			return err
		}
		if !needsRetry {
			continue
		}
		if checkoutHeld != nil && checkoutHeld(pendingAdvancementCheckoutKey(ctx, worker.Store, job)) {
			continue
		}
		advanceErr := worker.advanceJob(ctx, job)
		if advanceErr != nil {
			writeLine(worker.Stdout, "job %s pending advancement retry failed: %v", job.ID, advanceErr)
		}
		if cand.advanceBackoff != nil {
			pending, checkErr := worker.jobNeedsAdvanceRetry(ctx, job.ID)
			if advanceErr != nil || checkErr != nil || pending {
				cand.advanceBackoff.failed(job.ID)
			} else {
				cand.advanceBackoff.settled(job.ID)
			}
		}
	}
	return nil
}

// reclaimSkippedDelegationWorktrees re-fires the terminal worktree cleanup for any
// terminal delegation child whose cleanup was previously SKIPPED because a foreign
// runtime owner was still active (#536). The cleanup is idempotent and itself
// liveness-gated, so this is a no-op while the owner remains active; once the
// owner's lock releases or its lease expires (recoverExpiredRuntimeSessionLocks
// runs earlier in the tick), the preserved worktree+branch are reclaimed rather
// than leaked forever.
//
// It is BOUNDED, not a full-table scan (#549): rather than list every job and
// re-read each terminal job's full event history (ListJobEvents) on every 1s
// supervisor tick — O(jobs × events), which burned a core once a few hundred
// terminal jobs had accumulated — it asks the store for ONLY the (small) set of
// jobs whose latest cleanup outcome is still an unreconciled preserve marker, and
// reads just those. Correctness is unchanged: a worktree that genuinely needs
// reclaiming still carries that marker and is still reclaimed; once reclaimed it
// emits delegation_worktree_removed and drops out of the candidate set.
// checkoutHeld (nil ⇒ no gate, the legacy inline-tick behavior) skips a
// candidate while an in-flight job holds either the terminal child's own
// worktree key (someone is running in the worktree being reclaimed — e.g. a
// continuation reusing it) or the repo's shared checkout key (the reclaim's git
// commands run from the parent checkout). Skipped candidates keep their pending
// marker and are reclaimed on a later tick, so under a steady backlog preserved
// worktrees are still reclaimed instead of leaking until full idleness (#562
// review).
func reclaimSkippedDelegationWorktrees(ctx context.Context, worker jobWorker, repoFilter string, rootFilter string, checkoutHeld func(string) bool, cand *tickCandidates, now time.Time) error {
	jobIDs, err := cand.delegationReclaimCandidates(ctx, repoFilter)
	if err != nil {
		return err
	}
	cand.reclaimPassStart(reclaimPassSkipped, repoFilter)
	for _, jobID := range jobIDs {
		job, err := delegationReclaimCandidateJob(ctx, worker, jobID)
		if errors.Is(err, sql.ErrNoRows) {
			// A cleanup-marker event with no surviving job row (e.g. a pruned job):
			// nothing to reclaim, and erroring here would abort the whole tick.
			continue
		}
		if err != nil {
			path, pathErr := worker.Store.JobWorktreePath(ctx, jobID)
			if errors.Is(pathErr, sql.ErrNoRows) {
				continue
			}
			if pathErr != nil {
				return fmt.Errorf("get skipped reclaim candidate %s: %w (path lookup also failed: %v)", jobID, err, pathErr)
			}
			path = canonicalDelegationReclaimPath(jobID, path)
			if _, persistErr := recordDelegationCleanupFailure(ctx, worker, "skipped", "get_job", jobID, path, err, now); persistErr != nil {
				return stopDelegationCleanupPass(persistErr)
			}
			continue
		}
		path := delegationReclaimPath(job.ID, job.Payload)
		if !queuedJobMatchesRepo(job, repoFilter) || !queuedJobMatchesSession(job, rootFilter) {
			if err := cand.deferReclaimSkip(ctx, worker, reclaimPassSkipped, job.ID, path, db.CleanupReasonTerminalDeferred); err != nil {
				return stopDelegationCleanupPass(err)
			}
			continue
		}
		if !jobStateEligibleForWorktreeReclaim(job.State) {
			if err := cand.deferReclaimSkip(ctx, worker, reclaimPassSkipped, job.ID, path, db.CleanupReasonTerminalDeferred); err != nil {
				return stopDelegationCleanupPass(err)
			}
			continue
		}
		if checkoutHeld != nil && (checkoutHeld(queuedJobCheckoutKey(ctx, worker.Store, job)) ||
			(repoFilter != "" && checkoutHeld("repo:"+repoFilter))) {
			if err := cand.deferReclaimSkip(ctx, worker, reclaimPassSkipped, job.ID, path, db.CleanupReasonCheckoutLock); err != nil {
				return stopDelegationCleanupPass(err)
			}
			continue
		}
		if payload, err := daemonJobPayload(job); err == nil && workflow.CleanupRemovableOnlyWhenAged(job, payload) {
			if err := leaveSkippedReclaimToAged(ctx, worker, cand, job, path); err != nil {
				return stopDelegationCleanupPass(err)
			}
			continue
		}
		// Only an actual attempt spends the budget (#2517 follow-up): the
		// candidate list is shared by every repo in the sweep, and each repo
		// defers the other repos' rows above, which must not use up the budget
		// before the owning repo reaches its own.
		if !cand.reclaimMayStart(reclaimPassSkipped, repoFilter, time.Now()) {
			break
		}
		if _, err := attemptDelegationReclaim(ctx, worker, cand, reclaimPassSkipped, "skipped", job, path, repoFilter, now, func(engine workflow.Engine) (bool, error) {
			return engine.ReclaimTerminalDelegationWorktreeOutcome(ctx, jobID)
		}); err != nil {
			return err
		}
	}
	return nil
}

// registeredCheckoutWorktreeKey is the worktree:<path> checkout key a job gets
// when its worktree path is the registered checkout; "" when unknown.
func registeredCheckoutWorktreeKey(checkout string) string {
	if strings.TrimSpace(checkout) == "" {
		return ""
	}
	normalized, err := normalizeTaskWorktreePath(checkout)
	if err != nil || normalized == "" {
		return ""
	}
	return "worktree:" + normalized
}

// cleanupCheckout is the checkout a delegation worktree's cleanup runs git in.
type cleanupCheckout struct {
	path string
	// unregistered is set when the job's repo has no repos row (removed, or
	// renamed: a job keeps the repo name it ran under, #2531). path is then
	// the checkout owning the worktree, read from its .git pointer as the
	// trash disposal does (#2526), and ownerErr is why none was found;
	// workflow.ErrCleanupWorktreeAbsent when the worktree is gone.
	unregistered bool
	ownerErr     error
}

// resolveCleanupCheckout finds the checkout for the cleanup of the worktree
// of a job of repo. The owning checkout of an unregistered repo is only where
// the cleanup looks: the engine bound to it still has git there list the
// worktree as a linked one before it removes anything, exactly as with a
// registered checkout.
func resolveCleanupCheckout(ctx context.Context, store *db.Store, repo, worktree string) (cleanupCheckout, error) {
	record, err := store.GetRepo(ctx, strings.TrimSpace(repo))
	if err == nil {
		return cleanupCheckout{path: strings.TrimSpace(record.CheckoutPath)}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return cleanupCheckout{}, err
	}
	worktree = strings.TrimSpace(worktree)
	if !filepath.IsAbs(worktree) {
		return cleanupCheckout{unregistered: true, ownerErr: fmt.Errorf("worktree path %q is not absolute", worktree)}, nil
	}
	owner, ownerErr := workflow.WorktreeOwnerCheckout(filepath.Clean(worktree))
	return cleanupCheckout{path: owner, unregistered: true, ownerErr: ownerErr}, nil
}

// delegationReclaimCheckout is resolveCleanupCheckout for a reclaim attempt.
// A failed repo lookup leaves the checkout unknown, as before, and the engine
// refuses (checkout_identity_unknown).
func delegationReclaimCheckout(ctx context.Context, worker jobWorker, job db.Job, path string) cleanupCheckout {
	payload, err := daemonJobPayload(job)
	if err != nil {
		return cleanupCheckout{}
	}
	checkout, err := resolveCleanupCheckout(ctx, worker.Store, payload.Repo, path)
	if err != nil {
		return cleanupCheckout{}
	}
	return checkout
}

// checkoutRepoKeys returns the repo:<name> keys of the registered repos whose
// checkout is checkout. Jobs of those repos run there under their repo's key,
// so a reclaim through that checkout for another (unregistered) repo reserves
// them too.
func checkoutRepoKeys(ctx context.Context, store *db.Store, checkout string) ([]string, error) {
	want, err := normalizeTaskWorktreePath(checkout)
	if err != nil || want == "" {
		return nil, err
	}
	repos, err := store.ListRepos(ctx)
	if err != nil {
		return nil, fmt.Errorf("list repos: %w", err)
	}
	var keys []string
	for _, repo := range repos {
		for _, path := range []string{repo.CheckoutPath, repo.PrimaryCheckoutPath} {
			if normalized, err := normalizeTaskWorktreePath(path); err == nil && normalized != "" && normalized == want {
				keys = append(keys, "repo:"+repo.FullName())
				break
			}
		}
	}
	return keys, nil
}

// attemptDelegationReclaim runs one delegation reclaim attempt: reserve the
// candidate's checkout keys, preserve, then remove (#2517 step 3). The
// reservation is what lets this run on the background reclaim loop beside job
// dispatch: while it is held no job can start on the candidate's checkout or
// on the checkout whose worktree metadata the removal rewrites (the repo's
// registered checkout, or the owning one of a repo no longer registered,
// #2531); when a job already holds either, the candidate is deferred like a
// held checkout. attempted reports whether the engine was called. A non-nil
// error ends the pass.
func attemptDelegationReclaim(ctx context.Context, worker jobWorker, cand *tickCandidates, kind, label string, job db.Job, path, repo string, now time.Time, reclaim func(workflow.Engine) (bool, error)) (attempted bool, err error) {
	checkout := delegationReclaimCheckout(ctx, worker, job, path)
	keys := []string{queuedJobCheckoutKey(ctx, worker.Store, job)}
	if repo != "" {
		keys = append(keys, "repo:"+repo)
	}
	// A job running in the registered checkout is keyed worktree:<path> when
	// its payload or task names that path, not repo:<repo> (#2523 review), so
	// reserve that identity too.
	keys = append(keys, registeredCheckoutWorktreeKey(checkout.path))
	if checkout.unregistered && checkout.path != "" {
		// The owning checkout can be another registered repo's (a renamed
		// repo's new name), whose jobs there are keyed by that repo.
		owners, err := checkoutRepoKeys(ctx, worker.Store, checkout.path)
		if err != nil {
			logDelegationReclaimFailure(worker.Stdout, label, "lock", job.ID, path, err)
			if err := cand.deferReclaimSkip(ctx, worker, kind, job.ID, path, db.CleanupReasonCheckoutLock); err != nil {
				return false, stopDelegationCleanupPass(err)
			}
			return false, nil
		}
		keys = append(keys, owners...)
	}
	release, reserved := cand.reserveCheckouts(keys...)
	if !reserved {
		if err := cand.deferReclaimSkip(ctx, worker, kind, job.ID, path, db.CleanupReasonCheckoutLock); err != nil {
			return false, stopDelegationCleanupPass(err)
		}
		return false, nil
	}
	defer release()
	if cand != nil {
		cand.reclaimAttempts++
	}
	_, ok, err := prepareDelegationCleanup(ctx, worker, label, job, path, now)
	if err != nil {
		return false, stopDelegationCleanupPass(err)
	}
	if !ok {
		return false, nil
	}
	if checkout.unregistered {
		switch {
		case errors.Is(checkout.ownerErr, workflow.ErrCleanupWorktreeAbsent):
			// Nothing left to remove, and nothing to remove it through.
			policy := workflow.CleanupPolicy{Mode: "ordinary"}
			if kind == reclaimPassAged {
				policy.Mode = "aged"
			}
			reclaim = func(engine workflow.Engine) (bool, error) {
				// An engine binds its home only with a checkout; the
				// containment check still needs it.
				engine.Home = worker.workflowHome()
				return engine.ReclaimAbsentWorktreeOutcome(ctx, job.ID, policy)
			}
		case checkout.ownerErr != nil:
			// Counted like any identity failure: quarantined, with this
			// reason, once the retry budget is spent.
			cause := fmt.Errorf("repo is not registered and no checkout owning %s can be proven: %w", path, checkout.ownerErr)
			if _, persistErr := recordDelegationCleanupFailure(ctx, worker, label, "identity", job.ID, path, cause, now); persistErr != nil {
				return false, stopDelegationCleanupPass(persistErr)
			}
			return false, nil
		}
	}
	runner, err := worker.subprocessRunnerForJob(job)
	if err != nil {
		if _, persistErr := recordDelegationCleanupFailure(ctx, worker, label, "runner", job.ID, path, err, now); persistErr != nil {
			return false, stopDelegationCleanupPass(persistErr)
		}
		return false, nil
	}
	engine := worker.workflowForJob(checkout.path, runner)
	engine.WorktreeRefs = cand.worktreeRefIndex()
	reclaimed, err := reclaim(engine)
	if err != nil {
		if delegationCleanupContended(err) {
			if deferErr := deferDelegationCleanupContention(ctx, worker, label, job.ID, path, err, now); deferErr != nil {
				return true, stopDelegationCleanupPass(deferErr)
			}
			return true, nil
		}
		if _, persistErr := recordDelegationCleanupFailure(ctx, worker, label, "reclaim", job.ID, path, err, now); persistErr != nil {
			return true, stopDelegationCleanupPass(persistErr)
		}
		return true, nil
	}
	if err := finishDelegationCleanupAttempt(ctx, worker, job.ID, path, reclaimed); err != nil {
		return true, stopDelegationCleanupPass(err)
	}
	return true, nil
}

// reclaimAgedTerminalDelegationWorktrees closes the cleanup crash window that
// has no _cleanup_skipped marker. The bounded store query selects only FINAL
// owners older than the configured TTL. Re-verification happens both here and
// in Engine.ReclaimAgedTerminalDelegationWorktreeOutcome; blocked/queued/running jobs
// are never force-removed.
func reclaimAgedTerminalDelegationWorktrees(ctx context.Context, worker jobWorker, repoFilter string, rootFilter string, checkoutHeld func(string) bool, cand *tickCandidates, now time.Time, ttl time.Duration) error {
	if ttl <= 0 {
		return nil
	}
	jobIDs, err := cand.agedDelegationReclaimCandidates(ctx, now.Add(-ttl), repoFilter)
	if err != nil {
		return err
	}
	cand.reclaimPassStart(reclaimPassAged, repoFilter)
	attempts := 0
	for _, jobID := range jobIDs {
		// Each attempt can run a remote fetch under a two-minute deadline and a
		// full-clone removal, so the pass is bounded per tick. Every attempted or
		// skipped row persists a later next_attempt_at; the ordered SQL window
		// therefore advances without an in-memory rotation cursor.
		if attempts >= terminalTaskWorktreeReclaimPassBudget {
			break
		}
		job, err := delegationReclaimCandidateJob(ctx, worker, jobID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			path, pathErr := worker.Store.JobWorktreePath(ctx, jobID)
			if errors.Is(pathErr, sql.ErrNoRows) {
				continue
			}
			if pathErr != nil {
				return fmt.Errorf("get aged reclaim candidate %s: %w (path lookup also failed: %v)", jobID, err, pathErr)
			}
			path = canonicalDelegationReclaimPath(jobID, path)
			if _, persistErr := recordDelegationCleanupFailure(ctx, worker, "aged", "get_job", jobID, path, err, now); persistErr != nil {
				return stopDelegationCleanupPass(persistErr)
			}
			continue
		}
		path := delegationReclaimPath(job.ID, job.Payload)
		if !queuedJobMatchesRepo(job, repoFilter) || !queuedJobMatchesSession(job, rootFilter) {
			if err := cand.deferReclaimSkip(ctx, worker, reclaimPassAged, job.ID, path, db.CleanupReasonTerminalDeferred); err != nil {
				return stopDelegationCleanupPass(err)
			}
			continue
		}
		if !workflow.IsFinalJobState(job.State) {
			if err := cand.deferReclaimSkip(ctx, worker, reclaimPassAged, job.ID, path, db.CleanupReasonTerminalDeferred); err != nil {
				return stopDelegationCleanupPass(err)
			}
			continue
		}
		if checkoutHeld != nil && (checkoutHeld(queuedJobCheckoutKey(ctx, worker.Store, job)) ||
			(repoFilter != "" && checkoutHeld("repo:"+repoFilter))) {
			if err := cand.deferReclaimSkip(ctx, worker, reclaimPassAged, job.ID, path, db.CleanupReasonCheckoutLock); err != nil {
				return stopDelegationCleanupPass(err)
			}
			continue
		}
		// Only an actual attempt spends the budget (see the skipped pass).
		if !cand.reclaimMayStart(reclaimPassAged, repoFilter, time.Now()) {
			break
		}
		attempted, err := attemptDelegationReclaim(ctx, worker, cand, reclaimPassAged, "aged", job, path, repoFilter, now, func(engine workflow.Engine) (bool, error) {
			return engine.ReclaimAgedTerminalDelegationWorktreeOutcome(ctx, jobID, now.Add(-ttl))
		})
		if attempted {
			attempts++
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// terminalTaskWorktreeReclaimPassBudget caps how many candidates enter the
// engine's safety proof per tick. Each one takes the checkout mutation lock with
// the package's two-minute wait budget and runs two `git status --ignored`
// scans, and the candidate list has no age filter, so a host that accumulates
// permanently retained worktrees would otherwise spend the whole tick here
// ahead of dispatch.
const terminalTaskWorktreeReclaimPassBudget = 8

// terminalTaskWorktreeReclaimResume rotates the bounded window so a candidate
// that can never be reclaimed cannot starve the ones behind it: the pass resumes
// at the first id at or after the last pass's unreached candidate.
// The marker is keyed by repo filter. The candidate list is host-wide and every
// repo's pass walks all of it, skipping other repos' candidates for free, so one
// shared marker let a small repo's completed pass reset a large repo's window to
// the start on every tick and starve its tail forever.
var terminalTaskWorktreeReclaimResume = struct {
	sync.Mutex
	taskIDByRepo map[string]string
}{taskIDByRepo: map[string]string{}}

func rotateTerminalTaskWorktreeCandidates(repoFilter string, ids []string) []string {
	terminalTaskWorktreeReclaimResume.Lock()
	resume := terminalTaskWorktreeReclaimResume.taskIDByRepo[repoFilter]
	terminalTaskWorktreeReclaimResume.Unlock()
	if resume == "" || len(ids) == 0 {
		return ids
	}
	for i, id := range ids {
		if id >= resume {
			if i == 0 {
				return ids
			}
			rotated := make([]string, 0, len(ids))
			return append(append(rotated, ids[i:]...), ids[:i]...)
		}
	}
	return ids
}

func setTerminalTaskWorktreeReclaimResume(repoFilter string, taskID string) {
	terminalTaskWorktreeReclaimResume.Lock()
	defer terminalTaskWorktreeReclaimResume.Unlock()
	if taskID == "" {
		delete(terminalTaskWorktreeReclaimResume.taskIDByRepo, repoFilter)
		return
	}
	terminalTaskWorktreeReclaimResume.taskIDByRepo[repoFilter] = taskID
}

// reclaimTerminalTaskWorktrees removes task-owned worktrees based on terminal
// lifecycle state, never age. Each candidate is independently safety-checked by
// the workflow engine; item failures are logged and left for the next bounded
// pass so maintenance cannot suppress dispatch.
func reclaimTerminalTaskWorktrees(ctx context.Context, worker jobWorker, repoFilter string, rootFilter string, checkoutHeld func(string) bool, cand *tickCandidates, stdout io.Writer) error {
	if strings.TrimSpace(rootFilter) != "" {
		return nil
	}
	taskIDs, err := cand.terminalTaskWorktreeCandidates(ctx)
	if err != nil {
		return err
	}
	if len(taskIDs) == 0 {
		return nil
	}
	home := worker.workflowHome()
	if strings.TrimSpace(home) == "" {
		return errors.New("resolve Gitmoot home for terminal task worktree reclaim")
	}
	malformedJobID, malformedErr := cand.firstMalformedNonFinalJob(ctx)
	if malformedErr != nil {
		writeLine(stdout, "terminal task worktree reclaim could not identify malformed non-final owner: %v", malformedErr)
	}
	rotated := rotateTerminalTaskWorktreeCandidates(repoFilter, taskIDs)
	cand.reclaimPassStart(reclaimPassTask, repoFilter)
	attempts := 0
	resume := ""
	for i, taskID := range rotated {
		if attempts >= terminalTaskWorktreeReclaimPassBudget {
			resume = rotated[i]
			break
		}
		task, err := worker.Store.GetTask(ctx, taskID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			writeLine(stdout, "terminal task worktree reclaim candidate %s skipped: %v", taskID, err)
			continue
		}
		if repoFilter != "" && task.RepoFullName != repoFilter {
			continue
		}
		path := strings.TrimSpace(task.WorktreePath)
		if checkoutHeld != nil && (checkoutHeld("worktree:"+filepath.Clean(path)) || checkoutHeld("repo:"+task.RepoFullName)) {
			continue
		}
		repo, err := worker.Store.GetRepo(ctx, task.RepoFullName)
		if err != nil {
			writeLine(stdout, "terminal task worktree reclaim candidate %s has no registered repo checkout: %v", task.ID, err)
			continue
		}
		checkout := strings.TrimSpace(repo.CheckoutPath)
		if checkout == "" {
			writeLine(stdout, "terminal task worktree reclaim candidate %s has an empty registered repo checkout", task.ID)
			continue
		}
		engine := worker.workflowForHost(checkout)
		manager, ok := engine.DelegationWorktrees.(workflow.WritableWorktreeLineageManager)
		if !ok || manager == nil {
			writeLine(stdout, "terminal task worktree reclaim candidate %s has no writable worktree manager", task.ID)
			continue
		}
		// Only an actual attempt spends the budget (see the skipped pass).
		if !cand.reclaimMayStart(reclaimPassTask, repoFilter, time.Now()) {
			resume = rotated[i]
			break
		}
		attempts++
		outcome, err := engine.ReclaimTerminalTaskWorktreeOutcome(ctx, home, checkout, task.ID, manager)
		if err != nil {
			logTaskWorktreeReclaimFailure(stdout, task.ID, path, err)
			continue
		}
		clearDelegationReclaimFailure(filepath.Clean(path))
		switch {
		case outcome.Reclaimed:
			writeLine(stdout, "terminal task worktree reclaimed: task=%s path=%s classification=%s", task.ID, outcome.Path, outcome.Classification)
		case outcome.Classification == workflow.TaskWorktreeReclaimUnremovable || outcome.Classification == workflow.TaskWorktreeReclaimPathMismatch:
			writeLine(stdout, "terminal task worktree classified: task=%s path=%s classification=%s", task.ID, outcome.Path, outcome.Classification)
		default:
			logTaskWorktreeRetention(stdout, task.ID, outcome.Path, outcome.Classification, malformedJobID)
		}
	}
	setTerminalTaskWorktreeReclaimResume(repoFilter, resume)
	return nil
}

// runDaemonWorkerTickTracked is the per-tick worker pass. With a nil tracker it
// follows the historical synchronous tick behavior: maintenance scans,
// then a BLOCKING runQueuedJobsForRepo dispatch. The supervisors pass a live
// tracker (#562), which changes the tick to claim-and-dispatch-async:
//
//   - same-boot stale-job detection requires age, two frozen transcript samples,
//     and dead runtime identity; a recorded live PID absolutely vetoes settlement,
//     including for an in-flight >30m shell-runtime job with no runtime lease;
//   - the expired runtime-lock reaper likewise skips locks owned by in-flight
//     jobs (their goroutine is alive; releasing the lock could double-run the
//     session);
//   - comment retries (no checkout touched) run every tick; checkout-mutating
//     maintenance (advancement retries, delegation worktree reclaims) skips any
//     candidate whose checkout key an in-flight job holds — so it never mutates
//     a checkout under a running job, without being starved forever by a repo
//     that always has SOMETHING in flight;
//   - dispatch goes through dispatchQueuedJobsTracked, which returns promptly
//     and bounds in-flight jobs by both the repo limit and the host-global
//     --workers cap.
func runDaemonWorkerTickTracked(ctx context.Context, store *db.Store, worker jobWorker, workers int, dryRun bool, repoFilter string, rootFilter string, stdout io.Writer, now time.Time, tracker *inflightJobTracker, cand *tickCandidates) error {
	if dryRun {
		return nil
	}
	ownsCandidates := cand == nil
	// A nil carrier means this is a standalone tick (single-repo supervisor or
	// direct caller): compute the shared candidate sets once for this tick. The
	// multi-repo supervisor passes a carrier it created once per tick, so the
	// five global candidate queries run once rather than once per enabled repo.
	if cand == nil {
		cand = newTickCandidates(worker.Store)
		cand.events = tracker.jobEventCandidateCache()
		cand.stdout = worker.Stdout
		cand.advanceBackoff = tracker.advanceRetryBackoff()
		cand.reclaimBudget.resume = tracker.reclaimResumeState()
		defer cand.finishReclaimTick()
		defer func() {
			cand.prStalledTick(ctx, store, worker.workflowHome(), []string{repoFilter}, stdout, now)
		}()
		runWorktreeReclaim := tracker.worktreeReclaimDue(now)
		cand.skipAgedReclaim = !runWorktreeReclaim
		if runWorktreeReclaim {
			defer func() {
				if cand.taskReclaim.attempted || cand.agedReclaim.attempted {
					tracker.markWorktreeReclaimAttempted(now)
				}
			}()
		}
	}
	if ownsCandidates {
		refreshRemoteLaneCap(worker, tracker)
	}
	paths, pathsErr := worker.configPaths()
	if pathsErr != nil {
		return pathsErr
	}
	staleAfter := configuredDaemonRunningJobStaleAfter(stdout)
	quietAfter := cand.config.quietKillAfter(worker.ConfigHome, stdout)
	liveness := newDaemonLivenessSweep()
	if tracker != nil && tracker.liveness != nil {
		liveness = tracker.liveness
	}
	if err := liveness.sweepRunningJobLiveness(ctx, store, stdout, paths, now, staleAfter, quietAfter, repoFilter, rootFilter, worker.jobScope.trusted(), cand); err != nil {
		return err
	}
	tracker.orphanedClaimSweep().sweep(ctx, store, stdout, now)
	// Host-wide like the blocked_ttl reaper below, so once per tick (#3340).
	if !cand.runtimeLocksSwept {
		if err := recoverExpiredRuntimeSessionLocksSkipping(ctx, store, stdout, now, tracker.inflightIDs()); err != nil {
			return err
		}
		cand.runtimeLocksSwept = true
	}
	// Opt-in blocked-job TTL reaper (#631): dismiss blocked jobs (paused awaiting a
	// human) idle longer than [orchestrate].blocked_ttl. Disabled by default (ttl 0
	// ⇒ immediate no-op), so the default path is byte-identical. A sweep fault is
	// LOGGED, not returned: this optional housekeeping reaper must never abort the
	// tick's dispatch or escalate the daemon the way the store-fault recovery scans
	// above (deliberately) do. Resolved per tick, so the TTL is live-tunable like the
	// per-repo scheduler override below.
	workflowHome := worker.workflowHome()
	// The reaper is host-wide (it takes no repo), so it runs once per tick, not
	// once per enabled repo (#2530); a failed sweep is retried by the next repo.
	if !cand.blockedTTLSwept {
		if err := sweepExpiredBlockedJobs(ctx, store, cand.config.blockedJobTTL(workflowHome), stdout, now); err != nil {
			writeLine(stdout, "blocked_ttl sweep failed: %v", err)
		} else {
			cand.blockedTTLSwept = true
		}
	}
	// Opt-in blocked-since source (#1060): stale BLOCKED tasks synthesize one
	// blocked event per continuous episode for the existing event-rule engine.
	// Like blocked_ttl, every failure is logged and swallowed so this optional
	// evaluator can never fail the repo tick. The wake threshold and the
	// event-rule guard are host-wide and resolved once per tick; only the
	// blocked-task evaluation is per repo.
	if wakeAfter := cand.config.blockedRoleWakeAfter(workflowHome); wakeAfter > 0 {
		if sink, err := cand.blockedSinceEventSink(ctx, store, workflowHome); err != nil {
			writeLine(stdout, "blocked_since task sweep failed: %v", err)
		} else if err := evaluateBlockedTaskEpisodes(ctx, store, sink, repoFilter, wakeAfter, stdout, now); err != nil {
			writeLine(stdout, "blocked_since task sweep failed: %v", err)
		}
	}
	// Periodic off-box reconciliation (#1539). Before this, reconciliation ran
	// ONCE PER PROCESS at backend construction, so an instance orphaned while a
	// long-lived daemon kept running was not reconciled until the next restart -
	// an unbounded window with only the provider-side TTL underneath it. Failure
	// is LOGGED AND SWALLOWED like the sweeps above, and the pass carries its own
	// advance-on-success back-off so a failing provider is polled less rather
	// than every tick. The construction-time reap stays FAIL-CLOSED on purpose;
	// the reason is recorded in execbackend_reconcile.go.
	// It takes no repo either: once per tick is enough.
	if !cand.execInventoryChecked {
		if err := reconcileExecBackendInventory(ctx, worker, stdout, now); err != nil {
			writeLine(stdout, "execution backend reconciliation failed: %v", err)
		} else {
			cand.execInventoryChecked = true
		}
	}
	// Remote workspaces (#2678): renew, settle and close them. Global, so it
	// runs once per interval however many repos tick; logged, never fatal.
	sweepWorkspacesTick(ctx, worker, stdout, now)
	// Checkout-mutating maintenance (advancement/merge retries, delegation
	// worktree reclaims) is gated on the ACTUAL mutation hazard — each
	// candidate is skipped while an in-flight job holds the checkout key the
	// retry would touch — not on whole-repo idleness, which a steady staggered
	// backlog can prevent indefinitely (main's blocking barrier guaranteed an
	// idle point between batches; tracked dispatch does not). The per-key gate
	// mirrors the live path: a finishing job runs this same advancement inline
	// under its own key while other keys stay busy. It is race-free on the
	// barrier because begin() only ever runs on THIS goroutine (in the dispatch
	// below) and end() only frees keys; a live background POOL pass begins jobs
	// on its own goroutine, so it still defers the whole block (matching main,
	// where a live pool pass blocked the tick entirely).
	if !tracker.poolRunning(repoFilter) {
		// Boundary: candidate scans and store/global faults still return through
		// these helpers and feed #555 escalation. Once a candidate is selected,
		// its optional housekeeping operation logs and continues so one bad item
		// can never prevent the dispatch below.
		if err := retryPendingJobAdvancements(ctx, worker, repoFilter, rootFilter, tracker.checkoutHeld, cand); err != nil {
			return err
		}
		// The background reclaim loop (#2517 step 3) owns the delegation
		// passes while it runs, so their slow captures and removals on the
		// worktree mount never sit in front of dispatch.
		if !tracker.reclaimLoopActive() {
			if err := runDelegationReclaimPasses(ctx, store, worker, repoFilter, rootFilter, tracker.checkoutHeld, cand, stdout, now); err != nil {
				return err
			}
		}
		if err := reclaimTerminalTaskWorktrees(ctx, worker, repoFilter, rootFilter, tracker.checkoutHeld, cand, stdout); err != nil {
			writeLine(stdout, "terminal task worktree reclaim failed: %v", err)
		}
	}
	// Comment retries only post PR comments through the commenter — they never
	// touch a checkout — so they run EVERY tick regardless of in-flight work,
	// exactly main's cadence (and main's advancements→reclaims→comments order).
	// Gating them on an idle repo would let one multi-hour in-flight job delay a
	// transiently-failed result comment (and any downstream automation waiting
	// on it) for the job's whole duration.
	if err := retryPendingJobComments(ctx, worker, repoFilter, rootFilter, cand); err != nil {
		return err
	}
	// Per-repo concurrency override (#576): a [repos."owner/repo"] section caps
	// THIS repo's in-flight concurrency (and may flip its scheduler) without a
	// global daemon restart. With no matching section this returns (workers,
	// worker.UsePool) unchanged, so the run path is byte-identical to today. The
	// override is re-read here every tick, which is precisely what makes it
	// tunable live. worker is passed by value, so the per-repo UsePool flip is
	// local to this tick's dispatch and never leaks to sibling repos.
	limit, usePool := worker.resolveRepoScheduler(repoFilter, workers)
	worker.UsePool = usePool
	var err error
	if tracker == nil {
		err = runQueuedJobsForRepo(ctx, worker, limit, repoFilter, rootFilter)
	} else {
		err = dispatchQueuedJobsTracked(ctx, worker, limit, workers, repoFilter, rootFilter, tracker)
	}
	if err != nil {
		return err
	}
	return nil
}

// runDelegationReclaimPasses runs the skipped and aged delegation worktree
// reclaim passes for one repo. A candidate-level pass failure is logged; a
// store or scan fault is returned for #555 escalation.
func runDelegationReclaimPasses(ctx context.Context, store *db.Store, worker jobWorker, repoFilter, rootFilter string, checkoutHeld func(string) bool, cand *tickCandidates, stdout io.Writer, now time.Time) error {
	if err := reclaimSkippedDelegationWorktrees(ctx, worker, repoFilter, rootFilter, checkoutHeld, cand, now); err != nil {
		var passErr *delegationCleanupPassError
		if !errors.As(err, &passErr) {
			return err
		}
	}
	// The store path is already the resolved Gitmoot root. Using it keeps this
	// hot-read on the daemon's actual home and prevents the raw/resolved
	// double-resolution bug class.
	if ttl, err := cand.config.delegationWorktreeTTL(filepath.Dir(store.DatabasePath())); err != nil {
		writeLine(stdout, "delegation_worktree_ttl reclaim skipped: %v", err)
	} else if err := reclaimAgedTerminalDelegationWorktrees(ctx, worker, repoFilter, rootFilter, checkoutHeld, cand, now, ttl); err != nil {
		writeLine(stdout, "delegation_worktree_ttl reclaim failed: %v", err)
	}
	return nil
}

const repoCheckoutMissingCause = "repo_checkout_missing"

// statRegisteredRepoCheckout is the filesystem probe for enabled repository
// checkouts (#2217): cheap os.Stat, no git subprocess.
var statRegisteredRepoCheckout = os.Stat

// repoCheckoutHealthState tracks which enabled repositories currently have an
// open missing-checkout alert episode so each disappearance emits one
// needs-attention alert rather than repeating every tick (#2217).
type repoCheckoutHealthState struct {
	mu      sync.Mutex
	missing map[string]bool
}

func (s *repoCheckoutHealthState) sweep(ctx context.Context, repos []db.Repo, sink events.Sink, stdout io.Writer, now time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.missing == nil {
		s.missing = make(map[string]bool)
	}
	seenEnabled := make(map[string]bool, len(repos))
	for _, repo := range repos {
		if !repo.Enabled {
			continue
		}
		fullName := strings.TrimSpace(repo.FullName())
		checkout := strings.TrimSpace(repo.CheckoutPath)
		if fullName == "" || checkout == "" {
			continue
		}
		seenEnabled[fullName] = true
		_, err := statRegisteredRepoCheckout(checkout)
		switch {
		case err == nil:
			delete(s.missing, fullName)
		case errors.Is(err, os.ErrNotExist):
			if s.missing[fullName] {
				continue
			}
			s.missing[fullName] = true
			detail := fmt.Sprintf("registered checkout %s for %s is missing", checkout, fullName)
			writeLine(stdout, "registered checkout missing: %s", detail)
			ev := events.NewEvent(
				events.EventJobNeedsAttention,
				"repo-checkout-missing:"+fullName,
				"repo-checkout-missing:"+fullName,
				fullName,
				"missing",
				detail,
				now,
				workflow.RedactCommentText,
			)
			ev.Cause = repoCheckoutMissingCause
			events.EmitEvent(ctx, sink, ev)
		default:
			// Permission or I/O errors are not "missing" (#2217).
		}
	}
	for repo := range s.missing {
		if !seenEnabled[repo] {
			delete(s.missing, repo)
		}
	}
}

func runEnabledRepoWorkerTicksTracked(ctx context.Context, store *db.Store, worker jobWorker, workers int, rootFilter string, stdout io.Writer, now time.Time, locks *repoCheckoutLocks, tracker *inflightJobTracker) error {
	repos, err := store.ListRepos(ctx)
	if err != nil {
		return err
	}
	tracker.missingCheckoutState().sweep(ctx, repos, worker.eventSink(), stdout, now)
	// Compute the shared per-tick candidate sets once for this whole sweep and
	// pass the carrier into every enabled repo's tick (#619). The five global
	// queries take no repo argument. Each repo's retry pass filters in Go, so
	// hoisting them here collapses 18 calls per query to one on the affected
	// multi-repo daemon. Fresh each sweep; never retained.
	cand := newTickCandidates(worker.Store)
	// The cursor cache is the one piece of candidate state that DOES span ticks:
	// it hangs off the tracker, and the fresh carrier borrows it for this sweep.
	cand.events = tracker.jobEventCandidateCache()
	cand.stdout = worker.Stdout
	cand.advanceBackoff = tracker.advanceRetryBackoff()
	// So does the reclaim resume position (#2517): the sweep's last repo is
	// known only once the loop below ends.
	cand.reclaimBudget.resume = tracker.reclaimResumeState()
	defer cand.finishReclaimTick()
	// Over every enabled repo, also one whose own tick is skipped or fails: the
	// sweep needs no checkout, and the digest waits for every repo (#3271).
	defer func() {
		var names []string
		for _, repo := range repos {
			if repo.Enabled {
				names = append(names, repo.FullName())
			}
		}
		cand.prStalledTick(ctx, store, worker.workflowHome(), names, stdout, now)
	}()
	runAgedReclaim := tracker.worktreeReclaimDue(now)
	cand.skipAgedReclaim = !runAgedReclaim
	// Scope tick faults per repo (#555 follow-up): the recovering supervisor
	// treats a returned error as one fleet-wide failure unit and, after a bounded
	// streak, exits the WHOLE daemon. Returning on the first repo's error would
	// let a single repo-local fault (e.g. a broken/permission-denied checkout
	// dir) both starve every later repo in ListRepos order AND escalate/kill the
	// healthy repos' daemon with it. So log a single repo's tick error and keep
	// sweeping; only a fault hitting EVERY enabled repo — a shared/store-level
	// fault such as locked/corrupt SQLite or disk-full, the genuine global fault
	// #555's escalation targets — is returned so the supervisor can escalate.
	enabled := 0
	failed := 0
	var lastErr error
	// Repos whose consecutive-skip streak has earned a GUARANTEED turn. They are
	// collected during the sweep and served after it, so a blocking acquisition
	// never sits in front of a repo that could have dispatched immediately.
	var forced []db.Repo
	refreshRemoteLaneCap(worker, tracker)
	refreshDispatchLimits(worker, tracker, workers)
	for _, repo := range repos {
		if !repo.Enabled {
			continue
		}
		enabled++
		// SYMMETRIC ACQUISITION (#2135). The poller takes this same per-repo lock
		// with TryLock and degrades to a recovery-only poll rather than waiting
		// (daemon_supervision.go:1289). This loop used a BLOCKING Lock(), so the
		// politeness was one-directional: a poll in progress on repo A stalled this
		// SEQUENTIAL sweep at A, and every repo behind A got no dispatch at all -
		// their queued jobs emitted no dispatch_declined event either, because the
		// selector was never reached.
		//
		// Bounding the poll is NOT the remedy and was already tried: #555 bounds it
		// at daemonPollTimeout (2m) and documents this exact stall. 35 repos x 2m
		// sequential is ~70 minutes, so shrinking the bound only moves the number.
		//
		// The lock's invariant is unchanged - whoever holds it still has exclusive
		// access to that checkout. What changes is that a LOSER SKIPS instead of
		// waiting, so contention costs one repo one sweep instead of costing every
		// repo behind it.
		lock := locks.For(repo.FullName())
		held := false
		if lock != nil {
			if skippedRepoTickNeedsLock(repo.FullName()) {
				// STARVATION VALVE, DEFERRED RATHER THAN IN PLACE. A repo that loses
				// the race every sweep would be silently late forever while the fleet
				// looked healthy - worse than the visible lateness this fix removes,
				// because today's version is at least reproducible. So after
				// repoTickSkipForceAfter consecutive skips the repo gets a GUARANTEED
				// turn with a blocking acquisition.
				//
				// Taking that block HERE would reintroduce head-of-line blocking at a
				// 1-in-N duty cycle: every repo behind this one would wait exactly as
				// it does today, once every Nth contended sweep. Deferring it to the
				// end of the sweep keeps the guarantee and removes the residual
				// entirely - every other repo dispatches first, then the starved repo
				// waits as long as it must.
				forced = append(forced, repo)
				continue
			}
			if lock.TryLock() {
				held = true
			}
		}
		if lock != nil && !held {
			skipped := recordRepoTickSkip(repo.FullName())
			writeLine(stdout, "%s: worker tick skipped, checkout busy (consecutive skips %d of %d before a forced turn)", repo.FullName(), skipped, repoTickSkipForceAfter)
			continue
		}
		clearRepoTickSkip(repo.FullName())
		tickErr := runDaemonWorkerTickTracked(ctx, store, worker, workers, false, repo.FullName(), rootFilter, stdout, now, tracker, cand)
		if lock != nil && held {
			lock.Unlock()
		}
		if tickErr != nil {
			// A cancellation observed mid-sweep is a clean shutdown, not a repo
			// fault: propagate it immediately so the supervisor treats it as such
			// (and it never counts toward or masks the escalation streak).
			if errors.Is(tickErr, context.Canceled) || ctx.Err() != nil {
				return tickErr
			}
			failed++
			lastErr = tickErr
			writeLine(stdout, "%s: worker tick error: %v", repo.FullName(), tickErr)
		}
	}
	// THE DEFERRED FORCED TURNS. Served only after every other repo has had its
	// chance, so the blocking acquisition below can delay nothing but itself.
	for _, repo := range forced {
		lock := locks.For(repo.FullName())
		if lock != nil {
			lock.Lock()
		}
		writeLine(stdout, "%s: worker tick taking a forced turn after %d consecutive skips", repo.FullName(), repoTickSkipForceAfter)
		clearRepoTickSkip(repo.FullName())
		tickErr := runDaemonWorkerTickTracked(ctx, store, worker, workers, false, repo.FullName(), rootFilter, stdout, now, tracker, cand)
		if lock != nil {
			lock.Unlock()
		}
		if tickErr != nil {
			if errors.Is(tickErr, context.Canceled) || ctx.Err() != nil {
				return tickErr
			}
			failed++
			lastErr = tickErr
			writeLine(stdout, "%s: worker tick error: %v", repo.FullName(), tickErr)
		}
	}
	if runAgedReclaim && (cand.taskReclaim.attempted || cand.agedReclaim.attempted) {
		tracker.markWorktreeReclaimAttempted(now)
	}
	// Every enabled repo failing is the global-fault signal: return it so the
	// recovering supervisor's streak can trip and escalate. A single-repo daemon
	// (enabled==1) still escalates on its own persistent fault, matching the
	// single-repo supervisor.
	if enabled > 0 && failed == enabled {
		return lastErr
	}
	return nil
}

func drainFleetReplyWakeOutbox(ctx context.Context, store *db.Store, worker jobWorker, now time.Time) (replyWakeOutboxHealth, error) {
	noticeStalledHubMail(ctx, store, worker.replyWakeDelivery, hubMailWatchStart, now)
	noticeNoTurnMessages(withOrgSnapshotMemo(ctx, &orgSnapshotMemo{}), store, now, worker.replyWakeDelivery, worker.noTurnCheck)
	health, err := drainReplyWakeOutboxWithHealth(ctx, store, now, replyWakeCoalescingWindow, worker.replyWakeDelivery)
	if err != nil {
		return health, fmt.Errorf("reply wake outbox drain failed: %w", err)
	}
	return health, nil
}

func jobStateCanRetryAdvancement(state string) bool {
	switch state {
	case string(workflow.JobSucceeded), string(workflow.JobFailed), string(workflow.JobBlocked):
		return true
	default:
		return false
	}
}

// jobStateEligibleForWorktreeReclaim gates the delegation/read-only worktree
// reclaim pass on FINAL states. Cancelled is included because an abort can leave
// a dispatch-allocated read-only worktree, while blocked is excluded because it
// is resumable and still owns its worktree. Cancelled remains intentionally out
// of jobStateCanRetryAdvancement: its resources may be reclaimed, but the job
// itself must never re-advance.
func jobStateEligibleForWorktreeReclaim(state string) bool {
	return workflow.IsFinalJobState(state)
}

// retryPendingJobComments re-posts the result comment for any terminal job whose
// latest comment event is comment_post_failed. Like retryPendingJobAdvancements it
// is BOUNDED (#598): it asks the store for ONLY the jobs whose latest comment event
// is a failure marker instead of listing EVERY job and re-reading each terminal
// job's full event history on every 1s worker tick. Each candidate is re-verified
// with jobNeedsCommentRetry, which also holds it until its backoff has elapsed and
// abandons it at the attempt cap (#2688). Comment retries never touch a checkout,
// so (unlike advancements) they take no checkoutHeld gate.
func retryPendingJobComments(ctx context.Context, worker jobWorker, repoFilter string, rootFilter string, cand *tickCandidates) error {
	jobIDs, err := cand.commentByRepo.ownedBy(ctx, cand.store, cand.commentRetryCandidates, repoFilter)
	if err != nil {
		return err
	}
	for _, jobID := range jobIDs {
		job, err := worker.Store.GetJob(ctx, jobID)
		if errors.Is(err, sql.ErrNoRows) {
			// A marker event with no surviving job row (e.g. a pruned job): skip
			// rather than abort the tick.
			continue
		}
		if err != nil {
			return err
		}
		if !jobStateCanRetryComment(job.State) || !queuedJobMatchesRepo(job, repoFilter) || !queuedJobMatchesSession(job, rootFilter) {
			continue
		}
		needsRetry, err := worker.jobNeedsCommentRetry(ctx, job.ID)
		if err != nil {
			return err
		}
		if !needsRetry {
			continue
		}
		agent := runtime.Agent{Name: job.Agent}
		if dbAgent, err := worker.Store.GetAgent(ctx, job.Agent); err == nil {
			agent = runtimeAgent(dbAgent)
		}
		if err := worker.postJobResultComment(ctx, job.ID, agent, "", nil); err != nil {
			writeLine(worker.Stdout, "job %s pending result comment retry failed: %v", job.ID, err)
		}
	}
	return nil
}

func jobStateCanRetryComment(state string) bool {
	switch state {
	case string(workflow.JobSucceeded), string(workflow.JobFailed), string(workflow.JobBlocked):
		return true
	default:
		return false
	}
}

// dispatchLimitObserver, when non-nil, is invoked with the concurrency limit that
// each repo dispatch pass actually uses, at the exact point production dispatch
// reads it. Test-only seam (#577): it lets a warm-reload E2E prove a SIGHUP change
// to the live worker count is what the RUNNING dispatch reads on its next pass,
// without a restart. It is nil in production, so the dispatch path is byte-identical.
var dispatchLimitObserver func(limit int)

func runQueuedJobsForRepo(ctx context.Context, worker jobWorker, limit int, repoFilter string, rootFilter string) error {
	if obs := dispatchLimitObserver; obs != nil {
		obs(limit)
	}
	if limit <= 0 {
		return nil
	}
	// Preflight (#444): if the config can't actually run same-repo jobs in
	// parallel (single worker, or the per-tick barrier scheduler) yet ≥2
	// parallelizable jobs are queued, surface the exact relaunch command instead
	// of silently serializing them. "Parallelizable" = the jobs one pool
	// selection would start at once (parallelizableSerialJobs): same-session jobs
	// serialize on the runtime session lock even under pool, so counting raw
	// same-repo jobs would over-warn.
	if serializingConfig(worker.UsePool, limit) {
		warnSerializedParallelJobs(ctx, worker, limit, repoFilter, rootFilter)
	}
	if worker.UsePool {
		return runQueuedJobsForRepoPool(ctx, worker, limit, repoFilter, rootFilter)
	}
	pending, err := listPendingQueuedJobs(ctx, worker, repoFilter, rootFilter, true)
	if err != nil {
		return err
	}
	listed := true
	for len(pending) > 0 {
		// #2359: this loop keeps the list it started with while earlier batches
		// run, which can take a long time; re-ask janitor before each later batch
		// so a hold that began meanwhile stops new preparation.
		if !listed {
			// A later batch reads the configuration afresh: time has passed.
			if pending = janitorPressureQueuedDispatch(ctx, worker, pending, nil); len(pending) == 0 {
				return nil
			}
		}
		listed = false
		queued, remaining := selectRunnableQueuedJobs(ctx, worker.Store, pending, limit)
		if len(queued) == 0 {
			return nil
		}
		pending = remaining

		// Host-global admission gate (#365): reserve a session slot + RAM estimate
		// for each selected job BEFORE dispatching it. A job that does not fit the
		// budget is left queued — defer it back to `pending` so it is retried on the
		// next loop iteration once this batch's reservations are released in the
		// goroutine defers (worker.Admission is nil ⇒ Reserve always admits, so the
		// default path is byte-identical). If nothing was admitted this pass we
		// return: the deferred jobs stay queued in the DB for the next daemon tick,
		// when a freed slot can admit them (avoids spinning on an unfittable job).
		admitted := make([]db.Job, 0, len(queued))
		for _, job := range queued {
			job := job
			if worker.Admission.Reserve(job.ID, func() admissionEstimate { return worker.admissionEstimate(ctx, job) }) {
				admitted = append(admitted, job)
				continue
			}
			pending = append([]db.Job{job}, pending...)
		}
		if len(admitted) == 0 {
			return nil
		}

		errs := make(chan error, len(admitted))
		var wg sync.WaitGroup
		for _, job := range admitted {
			job := job
			wg.Add(1)
			// #2726: a dispatched review holds the other heads of its pull
			// request from here until this goroutine returns.
			worker.dispatchedReviews.register(job)
			go func() {
				defer wg.Done()
				defer worker.dispatchedReviews.release(job.ID)
				defer worker.Admission.Release(job.ID)
				errs <- worker.run(withSchedulerLaneAdmission(ctx), job)
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if laneReturnReported(err) {
				return err
			}
		}
	}
	return nil
}

// serializingConfig reports whether the daemon's scheduler config cannot run
// same-repo jobs in parallel (#444): a single worker, or the per-tick barrier
// scheduler (which serializes same-repo jobs on one wg.Wait() + checkout lock).
func serializingConfig(usePool bool, limit int) bool {
	return limit <= 1 || !usePool
}

// parallelizableSerialJobs counts the queued jobs for this repo/session filter
// that could run concurrently but won't under a serializing config (#444): the
// jobs one pool selection would start at once, with no dispatch limit. It walks
// the pending jobs through the selector's read-only resource admission, so a
// job counts only if the selector admits it and only an admitted job takes a
// checkout, a runtime session or its pull request's review head (#2746). One
// exception models what the pool adds to the selector: a job the pool would
// isolate (#394) out of a taken same-repo checkout runs in its own worktree, so
// that checkout does not decline it. Same-repo serialization of such jobs is
// what the warning reports; a checkout the pool cannot sidestep (a shared task
// or review worktree) serializes under any config and is not counted. Jobs
// with no resolvable runtime session key are counted individually (each is its
// own would-be parallel slot). The count is what the preflight warns on (≥2).
// The returned signature uniquely identifies the parallelizable session set so
// the preflight can de-duplicate an unchanged backlog across ticks.
func parallelizableSerialJobs(ctx context.Context, worker jobWorker, repoFilter string, rootFilter string) (int, string) {
	// forDispatch=false: this is a preflight COUNT for the serialization warning, not
	// a dispatch. It must stay a pure read — no live auth probe (`claude -p`
	// subprocess) and no payload mutation — so the warning path keeps its documented
	// off-hot-path contract (#532).
	pending, err := listPendingQueuedJobs(ctx, worker, repoFilter, rootFilter, false)
	if err != nil {
		return 0, ""
	}
	// Cheap short-circuit: with fewer than 2 pending same-repo jobs there can
	// never be ≥2 parallelizable slots, so skip the per-job session lookups
	// (queuedJobRuntimeResourceKey → Store.GetAgent) entirely. This keeps the
	// common-case (default single-worker, empty/small backlog) off the DB hot
	// path beyond the single ListQueuedJobs the listing already performs.
	if len(pending) < 2 {
		return 0, ""
	}
	selection := queuedJobResourceSelector{checkouts: map[string]bool{}, runtimes: map[string]bool{}, reviews: map[string]string{}}
	sessions := map[string]bool{}
	for _, job := range pending {
		claim := queuedJobResourceClaimFor(ctx, worker.Store, job)
		if selection.checkouts[claim.checkoutKey] && poolIsolatesFromCheckout(job, claim.checkoutKey) {
			claim.checkoutKey = "isolated:" + job.ID
		}
		if clause, _ := selection.resourceDecline(claim); clause != "" {
			continue
		}
		selection.take(claim)
		// Each session-less job is its own parallel slot; key it by job ID so
		// the dedup signature still reflects backlog changes.
		key := claim.runtimeKey
		if key == "" {
			key = "job:" + job.ID
		}
		sessions[key] = true
	}
	count := len(sessions)
	if count < 2 {
		return count, ""
	}
	keys := make([]string, 0, len(sessions))
	for k := range sessions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return count, strings.Join(keys, "\n")
}

// preflightWarnThrottle de-duplicates the serializing-config preflight warning
// (#444) across worker ticks. runQueuedJobsForRepo is called once per poll
// (default 30s), so a steady backlog under a serializing config would otherwise
// re-log the identical line every tick. We re-emit only when the parallelizable
// session set changes or a quiet interval has elapsed, keyed by repo filter.
type preflightWarnState struct {
	signature string
	at        time.Time
}

var (
	preflightWarnMu     sync.Mutex
	preflightWarnByRepo = map[string]preflightWarnState{}
	preflightWarnReWarn = 30 * time.Minute
)

// shouldEmitPreflightWarn reports whether the warning for this repo/signature
// should be emitted now, recording the decision so an unchanged backlog stays
// quiet until either the session set changes or preflightWarnReWarn elapses.
func shouldEmitPreflightWarn(repoKey string, signature string, now time.Time) bool {
	preflightWarnMu.Lock()
	defer preflightWarnMu.Unlock()
	prev, ok := preflightWarnByRepo[repoKey]
	if ok && prev.signature == signature && now.Sub(prev.at) < preflightWarnReWarn {
		return false
	}
	preflightWarnByRepo[repoKey] = preflightWarnState{signature: signature, at: now}
	return true
}

// warnSerializedParallelJobs emits an actionable preflight warning when ≥2
// parallelizable jobs are queued under a serializing config (#444), printing the
// exact relaunch command. It is best-effort and never blocks the tick, and is
// rate-limited so an unchanged backlog does not re-log every poll.
func warnSerializedParallelJobs(ctx context.Context, worker jobWorker, limit int, repoFilter string, rootFilter string) {
	count, signature := parallelizableSerialJobs(ctx, worker, repoFilter, rootFilter)
	if count < 2 {
		return
	}
	repo := strings.TrimSpace(repoFilter)
	target := "the daemon"
	repoKey := "*"
	if repo != "" {
		target = repo
		repoKey = repo
	}
	if !shouldEmitPreflightWarn(repoKey, signature, time.Now()) {
		return
	}
	workers := limit
	if workers < count {
		workers = count
	}
	writeLine(worker.Stdout, "warning: %d parallelizable jobs queued for %s will run serially under the current scheduler config; relaunch with: gitmoot daemon restart --parallel %d", count, target, workers)
	writeLine(worker.Stdout, "         %s", daemonRestartEnvCaveat)
}

// daemonRestartEnvCaveat is appended to the serialized-jobs relaunch hint.
// Runtime auth reloads per delivery; only scheduler state is restart-sensitive.
const daemonRestartEnvCaveat = "note: Claude runtime auth is read per delivery from runtime-auth.env and does not require a restart; a restart resets in-flight scheduler state."

// listPendingQueuedJobs returns the queued jobs eligible to run for this
// repo/session filter, dropping children of a killed root.
//
// Operator kill switch (#341): once a tree's root is killed, do not start any of
// its queued children. The coordinator's own continuation still runs so the
// engine can route through the graceful finalize path; in-flight children finish
// normally. Only children (payload.RootJobID points at another root) are skipped
// here — the root job itself is never skipped.
//
// forDispatch (#532 slice B) gates the LIVE runtime_auth credential probe: only a
// caller that is actually about to dispatch jobs runs it. The preflight
// serialization-warning path (parallelizableSerialJobs) passes false so counting
// queued jobs stays a pure read — no `claude -p` subprocess, no job-payload
// mutation — keeping that path off the DB/subprocess hot path as its contract
// promises. A within-pass cache dedupes the probe across auth-held jobs of the same
// runtime so one outage costs at most one live probe per pass.
func listPendingQueuedJobs(ctx context.Context, worker jobWorker, repoFilter string, rootFilter string, forDispatch bool) ([]db.Job, error) {
	// #2735: read only this pass's repo and session, exactly (see
	// listQueuedJobsForPass). Every step below sees exactly the in-scope queued
	// jobs, so the disk guard and janitor need no scope check of their own.
	jobs, err := listQueuedJobsForPass(ctx, worker, repoFilter, rootFilter)
	if err != nil {
		return nil, err
	}
	// #2726: a review waits while another review of the same (repo, PR) at a
	// different head is running, or dispatched by this process and not yet
	// reaped, so its prior-verdict list, rendered at dispatch, has that
	// review's verdict. Only those hold, so the hold depends on nothing decided
	// later, and it runs first: a held review is never routed to remote or
	// given a lane, and takes no checkout or runtime lock, no reservation and
	// no spend. It cancels nothing. Only the dispatch path records events and
	// prunes the hold log, on every call, before any early return below; the
	// preflight count gets the same filtering read-only.
	jobs, err = holdOverlappingReviews(ctx, worker.Store, worker.reviewHolds, worker.dispatchedReviews, jobs, repoFilter, rootFilter, forDispatch)
	if err != nil {
		return nil, err
	}
	// Both barrier and pool schedulers (including every continuous-pool re-query)
	// pass through this exact forDispatch path immediately before selecting work.
	// Returning an empty eligible set pauses dispatch without changing job state,
	// so low disk is retriable and queued work resumes automatically once healthy.
	// #1207 (bounded half): A DRAINING DAEMON STOPS CLAIMING AND LOSES NOTHING.
	//
	// Placed beside the disk guard because it is the same shape and the same
	// choke point: every scheduler, barrier and continuous-pool alike, passes
	// through this call immediately before selecting work, and returning an empty
	// eligible set pauses dispatch WITHOUT changing job state. Queued work stays
	// queued and resumes by itself when drain clears.
	//
	// This is deliberately NOT the re-exec handoff the issue also describes. Drain
	// makes the existing "restart at idle" precondition satisfiable by
	// construction - an operator can stop the intake, watch in-flight work finish,
	// and restart into a real idle window - which is the half that needs no FD
	// preservation and no owner-scale design decision.
	// One reading of the review configuration serves the routing scan and
	// the checks-wait filter below (#3145).
	reviewConfig := &reviewConfigSnapshot{}
	if forDispatch {
		draining, err := daemonDrainActive(worker.DrainSentinelPath)
		if err != nil {
			return nil, err
		}
		if draining {
			return nil, nil
		}
		// #3048: a repository's checks route decides a review's lane, so it is
		// applied before the lanes are chosen. Native fan-out enqueues reviews
		// with no backend, and without this an AnySandbox-routed review waited
		// for, and was charged to, a host slot. It also goes before the disk
		// guard, which then passes a routed review through unchanged.
		jobs = routeQueuedReviewChecks(ctx, worker, jobs, reviewConfig)
		// Below the hard floor nothing new dispatches, reviews included. In the
		// review warning band ([disk_guard] remote_reviews) reviews move to E2B
		// and every other job keeps dispatching. This runs after the drain check,
		// because switching a review is a durable change that
		// must not happen while dispatch is off.
		jobs = diskGuardQueuedDispatch(ctx, worker, jobs, reviewConfig)
		if len(jobs) == 0 {
			return nil, nil
		}
		// #2359: default-off janitor pressure admission, after the disk guard so
		// its own floors still decide first. Off = no janitor process at all.
		jobs = janitorPressureQueuedDispatch(ctx, worker, jobs, reviewConfig)
		if len(jobs) == 0 {
			return nil, nil
		}
	}
	// #3048: a checks-routed review waiting on its pending or unreadable CI
	// stays queued unchanged; this daemon leaves it out until its retry time,
	// or until its route, generation or gate policy changes. It runs after
	// the dispatch scan above, so a route that scan just moved or removed
	// ends the wait on this same pass.
	jobs = worker.filterChecksGateWaits(jobs, reviewConfig)
	// Nothing in scope: the role read below would go unused.
	if len(jobs) == 0 {
		return nil, nil
	}
	unavailableRows, err := worker.Store.ListActiveOrgRolesUnavailable(ctx, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	unavailableRoles := make(map[string]db.OrgRoleUnavailable, len(unavailableRows))
	for _, row := range unavailableRows {
		unavailableRoles[row.Role] = row
	}
	pending := make([]db.Job, 0, len(jobs))
	for _, job := range jobs {
		// One decode per job for every check below (it was decoded up to four
		// times here before #2726).
		payload, payloadErr := daemonJobPayload(job)
		if strings.TrimSpace(repoFilter) != "" && (payloadErr != nil || !queuedPayloadMatchesRepo(payload, repoFilter)) {
			continue
		}
		if !queuedDecodedJobMatchesSession(job.ID, payload, payloadErr, rootFilter) {
			continue
		}
		if payloadErr != nil {
			pending = append(pending, job)
			continue
		}
		// Operational-blocker hold (#532): a job deferred behind a classified
		// blocker is not eligible until its earliest-retry-at passes. Both
		// schedulers (barrier and pool) funnel through this listing, so the hold
		// is honored everywhere; jobs without the payload field are unaffected.
		if queuedPayloadBlockerHeld(payload, time.Now().UTC()) {
			continue
		}
		// Provider-declared role unavailability (#1136): queued work attributed to
		// that role is held until the reset boundary. ListActive... excludes
		// expired rows (the one-minute sweep removes them), so stale incidents
		// never suppress dispatch.
		//
		// #1641: the hold is runtime-scoped. This is the LIVE half of that defect —
		// a claude quota row held every queued job of the role, including codex and
		// kimi work that had no wall. The agent lookup runs only for a job whose
		// role is actually walled, so the common path stays the map lookup it was.
		if row, unavailable := unavailableRoles[strings.ToLower(strings.TrimSpace(payload.ActingOrgRole))]; unavailable {
			if orgRoleUnavailableRefusesRuntime(row, selectedJobDispatchRuntime(ctx, worker.Store, job, payload)) {
				continue
			}
		}
		pending = append(pending, job)
	}
	// #3012: bumps reorder only the eligible jobs, so a bumped job a filter above
	// held takes no slot from its repo's eligible work.
	return orderBumpedQueuedJobs(ctx, worker.Store, pending)
}

// runQueuedJobsForRepoPool is the opt-in (--scheduler=pool) continuous scheduler
// for #394. Unlike the per-tick barrier it never blocks the tick on a whole
// batch: it keeps up to `limit` workers busy and RE-QUERIES the queue as each
// worker frees, so a job queued *after* dispatch began (e.g. a running job that
// kicks off a follow-up same-repo job and polls it) is picked up without waiting
// for the in-flight batch to drain (layer 1).
//
// Working-tree safety is preserved by live in-flight checkout accounting: a job
// whose checkout key is already held by a running job is never dispatched
// concurrently (layer 2). Same-repo no-worktree jobs therefore still serialize;
// only distinct checkout keys (e.g. isolated worktrees) run in parallel — a
// follow-up PR makes the awaited follow-up carry one so the chain can complete.
//
// inflightCheckouts/inflightRuntimes/running/firstErr are owned solely by this
// dispatcher goroutine; worker goroutines communicate only via the done channel,
// so no lock is required.
func runQueuedJobsForRepoPool(ctx context.Context, worker jobWorker, limit int, repoFilter string, rootFilter string) error {
	return runQueuedJobsForRepoPoolTracked(ctx, worker, limit, limit, repoFilter, rootFilter, nil)
}

// poolRequeryInterval bounds how long a LIVE pool pass may wait on a job
// completion before looking at the queue again. It exists because a pass that
// only wakes on completions cannot see work enqueued after it parked, and the
// single-flight guard forbids a replacement pass while it lives.
//
// Two seconds: a queued job's worst-case invisibility becomes a bound the
// operator can state instead of "however long the longest running job takes"
// (measured starvation before the bound: 22m42s and 27m40s).
//
// Cost, stated precisely because the first two versions of this comment were
// wrong: per interval, per repo that has a job IN FLIGHT and nothing
// dispatchable, the pass re-pays the WHOLE top of the loop, not just one query.
// That is one listPendingQueuedJobs store scan, the admission estimate for every
// job the selector considers, AND one allocatePoolIsolationWorktree attempt per
// isolation-eligible blocked job — each of which can spend up to
// workflow.ReadOnlyWorktreeDispatchLockWaitBudget waiting on the checkout
// mutation lock. The isolation retries are therefore paced by
// poolIsolationRetryBackoff rather than by this interval; without that backoff a
// 2s interval and a 5s lock budget compose into a permanent lock-wait spin on a
// job that can never isolate. An EMPTY QUEUE does reach this seam whenever
// something is running — that is exactly what
// TestPoolRequeryBoundIsPacedAndDispatchesNothingWhenIdle constructs. What
// returns above is `running == 0 && dispatched == 0`, i.e. nothing running AND
// nothing dispatchable, so a fully idle daemon never re-queries. The store scan's
// cost grows with the queue, not an O(1) probe, and it is skipped entirely when
// the repo has no dispatch slots; the bound caps its FREQUENCY, not its size.
//
// A var, not a const, so tests can shorten it; production never reassigns it.
var poolRequeryInterval = poolRequeryDefaultInterval

// poolRequeryDefaultInterval is poolRequeryInterval's production value.
const poolRequeryDefaultInterval = 2 * time.Second

// poolIsolationRetryBackoff / poolIsolationRetryBackoffMax pace a FAILING
// allocatePoolIsolationWorktree retry inside one live pass. The retry cost is
// not the 2s re-query it rides on: each attempt can spend up to
// workflow.ReadOnlyWorktreeDispatchLockWaitBudget (5s) waiting on the checkout
// mutation lock, on the dispatcher goroutine, so an unpaced retry both exceeds
// the interval it is supposed to obey and keeps a lock the merge gate wants
// under permanent contention. The delay doubles from the first value to the max
// per consecutive failure of the SAME job, and is dropped as soon as that job
// leaves the pending set (allocated, dispatched, reaped, or gone), so a
// transient failure recovers on the next re-query while a job that can never
// isolate settles at one attempt per max interval.
//
// Vars, not consts, so tests can shorten them; production never reassigns them.
var (
	poolIsolationRetryBackoff    = 2 * time.Second
	poolIsolationRetryBackoffMax = 30 * time.Second
)

// poolRequeryObserver is a test hook fired when the bound (rather than a job
// completion) wakes the pass. nil in production. It lets a test distinguish
// "re-queries on the bound" from "re-queries in a tight loop", which a
// wall-clock assertion cannot.
var poolRequeryObserver func()

// poolIsolationAttemptObserver is a test hook fired immediately before each
// allocatePoolIsolationWorktree ATTEMPT. nil in production. It exists because
// the retry cost this backoff bounds is otherwise unobservable: the skip EVENT
// is throttled to one row per job, so an event count cannot distinguish "retried
// once" from "retried every re-query" — the two behaviours the backoff separates.
var poolIsolationAttemptObserver func(jobID string)

// poolIsolationCandidate is poolIsolationEligible restricted to the host lane
// (#2470): isolation allocates a HOST worktree and takes a host slot, so a job
// pinned to a remote lane (E2B or AnySandbox, #3048) is never isolated; it
// waits for that lane's headroom.
func poolIsolationCandidate(job db.Job, payload workflow.JobPayload) bool {
	return poolIsolationEligible(job, payload) && queuedJobRemoteLane(job) == ""
}

// poolIsolatesFromCheckout reports whether the pool's isolation pass (#394)
// would run job, declined on the taken checkoutKey, in its own worktree: an
// isolation candidate keyed on its repository's shared checkout, the gate the
// isolation loop of runQueuedJobsForRepoPoolTracked applies before allocating.
func poolIsolatesFromCheckout(job db.Job, checkoutKey string) bool {
	payload, err := daemonJobPayload(job)
	return err == nil && poolIsolationCandidate(job, payload) && checkoutKey == "repo:"+payload.Repo
}

// poolIsolationWouldAttempt reports whether the pool's isolation pass would
// try to allocate job's own worktree now: job is an isolation candidate, the
// pass is not backing off its failing allocation (retryNext), its only
// contention is its repository's shared checkout (checkoutHeld), and its
// runtime session is free, both of the pass's own jobs (runtimeHeld) and of a
// foreground run holding the session lock in the store. The isolation loop of
// runQueuedJobsForRepoPoolTracked and host-slot waiter discovery (#2840) both
// decide with it, so discovery cannot keep a host slot for a job the loop
// would skip. Memory admission is not part of it: the loop reserves that only
// once it allocates, and waiter discovery never models it for any job.
//
// The checks run cheapest first. daemonJobPayload and poolIsolationCandidate
// are pure functions of the row in hand and the backoff gate is a map read;
// everything after them reads the store. A review measured the earlier order:
// a backed-off job re-tested 19 times over 400ms still paid the checkout and
// runtime key reads and an admission estimate each time, so being backed off
// cost almost as much as attempting. It reads the store: never call it while
// holding the tracker mutex.
func poolIsolationWouldAttempt(ctx context.Context, store *db.Store, job db.Job, retryNext map[string]time.Time, checkoutHeld, runtimeHeld func(key string) bool) bool {
	payload, err := daemonJobPayload(job)
	if err != nil || !poolIsolationCandidate(job, payload) {
		return false
	}
	if next, ok := retryNext[job.ID]; ok && time.Now().Before(next) {
		return false
	}
	shared := "repo:" + payload.Repo
	if queuedJobCheckoutKey(ctx, store, job) != shared || !checkoutHeld(shared) {
		return false // not blocked by a contended same-repo checkout
	}
	runtimeKey := queuedJobRuntimeResourceKey(ctx, store, job)
	// Also runtime-contended: left to the runtime-lock path.
	return runtimeKey == "" || !(runtimeHeld(runtimeKey) || runtimeResourceLocked(ctx, store, runtimeKey))
}

// runQueuedJobsForRepoPoolTracked is the pool pass with the supervisor's
// in-flight tracker mirrored in (#562): each dispatched job is registered so the
// poller/maintenance gates and the shutdown drain see pool work, the tracker's
// keys are unioned into the selection seeds so a pool pass never dispatches
// beside a tracked non-pool job holding the same checkout/runtime key (a warm
// scheduler flip mid-run), and jobs already in flight are filtered out. hostCap
// additionally clamps each dispatch by the tracker's HOST-global in-flight
// count, so concurrent per-repo pool passes cannot multiply --workers by the
// number of enabled repos. A nil tracker (hostCap == limit, total() == 0) is
// byte-identical to the historical pool.
func runQueuedJobsForRepoPoolTracked(ctx context.Context, worker jobWorker, limit int, hostCap int, repoFilter string, rootFilter string, tracker *inflightJobTracker) error {
	if limit <= 0 {
		return nil
	}
	// ctx is the SIGNAL context and governs this pass's own accept/requery loop:
	// on shutdown it must stop selecting, querying and dispatching promptly.
	//
	// Each dispatched job gets a child of the tracker's shutdown-surviving
	// context after admission. That lets the liveness reaper interrupt one dead
	// runtime without cancelling healthy siblings. A nil tracker falls back to
	// ctx, preserving the historical untracked pool path.

	type finished struct {
		jobID        string
		checkoutKey  string
		runtimeKey   string
		worktreePath string
		repoCheckout string
		runner       subprocess.Runner
		// payloadBeforeIsolation is the job's payload as it was before an
		// isolation worktree was allocated and written into it; non-empty only
		// for isolation-dispatched jobs.
		payloadBeforeIsolation string
		err                    error
		// remote is true for a job admitted on the remote lane (#2470): it never
		// counted toward this pass's per-repo `running` (host work only).
		remote bool
	}
	inflightCheckouts := map[string]bool{}
	inflightRuntimes := map[string]bool{}
	// running is this pass's per-repo HOST count, the budget input (#2470).
	// inflight is every job this pass admitted on either lane and has not yet
	// reaped: it alone decides when the pass may return, because reap is the
	// only place tracker.end runs. Exiting with a remote job still in flight
	// would leak its tracker registration and wedge the repo (tryBeginPool
	// refuses while perRepo > 0).
	running := 0
	inflight := 0
	// bouncedBusy / bouncedBusyRuntimes track jobs (and their runtime-session keys)
	// that returned errRuntimeSessionBusy earlier in THIS pool invocation (#598).
	// A busy job re-queues immediately once reaped, so without this it was
	// re-selected and re-dispatched every pass in a tight spin (~36 attempts/s,
	// poisoning job_events with runtime_lock_wait rows). Dispatcher-goroutine-owned
	// (like inflightCheckouts), so no lock; reset each invocation, so a bounced job
	// is retried on a later worker tick.
	bouncedBusy := map[string]bool{}
	bouncedBusyRuntimes := map[string]bool{}
	// isolationSkipLogged bounds the pool_isolation_skipped event to once per job
	// per invocation. The skip branch is reached on every re-query, and re-queries
	// are now paced by poolRequeryInterval instead of by completions, so writing it
	// unthrottled turned one row per completion into one row every two seconds for
	// as long as a job stayed blocked. Dispatcher-goroutine-owned like the sets
	// above, so no lock; reset each invocation, so a later pass reports the skip
	// again for a job that is still serialized.
	isolationSkipLogged := map[string]bool{}
	// isolationRetryNext / isolationRetryDelay pace a FAILING isolation allocation
	// for one job across the re-queries of THIS pass (see poolIsolationRetryBackoff).
	// Both are keyed by job id, pruned to the live pending set on every pass so a
	// long-lived pass cannot accumulate entries for jobs that have left the queue,
	// and dispatcher-goroutine-owned like the sets above, so no lock.
	isolationRetryNext := map[string]time.Time{}
	isolationRetryDelay := map[string]time.Duration{}
	// isolationWouldAttempt is poolIsolationWouldAttempt under this pass's
	// backoff. The isolation loop below and host-slot waiter discovery both
	// decide with it (#2840), so a slot is never kept for a job the loop would
	// skip. Dispatcher-goroutine-owned like the maps it reads.
	isolationWouldAttempt := func(job db.Job, checkoutHeld, runtimeHeld func(key string) bool) bool {
		return poolIsolationWouldAttempt(ctx, worker.Store, job, isolationRetryNext, checkoutHeld, runtimeHeld)
	}
	// runtimeKeyMemo caches queuedJobRuntimeResourceKey per job id for the lifetime of
	// this dispatcher invocation (#615 review). excludeBouncedBusy re-derives the key
	// for every still-pending job on every dispatch pass, and each miss is a GetAgent
	// read, so a job that stays pending across N passes otherwise costs N GetAgent
	// reads. The key is stable while a job sits queued (it depends only on the job's
	// agent + payload runtime override), so caching it bounds the cost at one read per
	// job per invocation. Dispatcher-goroutine-owned like the sets above.
	runtimeKeyMemo := map[string]string{}
	done := make(chan finished, limit)
	var firstErr error
	// selectionStopped is set once firstErr ends selection for this pass.
	selectionStopped := false
	// laneReselects counts each review's returns to lane selection in this
	// invocation (#3048), and laneReselectHeld the time until which one that
	// keeps moving is left out of selection. Dispatcher-goroutine-owned like
	// the sets above.
	laneReselects := map[string]int{}
	laneReselectHeld := map[string]time.Time{}

	reap := func(f finished) {
		delete(inflightCheckouts, f.checkoutKey)
		worker.dispatchedReviews.release(f.jobID)
		if f.runtimeKey != "" {
			delete(inflightRuntimes, f.runtimeKey)
		}
		// An isolation-dispatched job that bounced errRuntimeSessionBusy was never
		// claimed and stays queued — but its payload was rewritten to point at the
		// isolation worktree this reap is about to delete. Restore the
		// pre-isolation payload (best-effort, non-cancellable like the worktree
		// removal) so its next dispatch re-evaluates cleanly instead of
		// preflight-failing terminally on a reaped path. Done before tracker.end
		// so no other selector can re-dispatch it mid-restore.
		// A review returned to lane selection (#3048) is restored the same
		// way; the next scan derives its route again from the configuration.
		//
		// The restore is fenced: it writes only the pool-owned fields, and
		// only on the still-queued generation whose row references this
		// worktree. The worktree is removed only when the row no longer
		// references it; a failed or lost restore keeps it, and a failed one
		// ends the pass, instead of deleting a checkout a job still uses.
		keepWorktree := false
		if f.payloadBeforeIsolation != "" && (errors.Is(f.err, errRuntimeSessionBusy) || errors.Is(f.err, errReviewLaneReselect)) {
			removable, err := restoreQueuedPoolIsolation(context.WithoutCancel(ctx), worker.Store, f.jobID, f.worktreePath, f.repoCheckout, f.payloadBeforeIsolation)
			keepWorktree = !removable
			if err != nil && firstErr == nil {
				firstErr = fmt.Errorf("restore pre-isolation payload of job %s; its isolation worktree %s is kept: %w", f.jobID, f.worktreePath, err)
			}
		} else if f.payloadBeforeIsolation != "" {
			// Operational-blocker deferral (#532) × pool isolation: a deferred job
			// is queued again but its payload still points at the isolation
			// worktree this reap is about to delete. Restore the pre-isolation
			// payload (carrying the blocker hold fields over) so its re-dispatch
			// after the hold re-evaluates cleanly instead of preflight-failing on
			// a reaped path. No-op for any job that is not queued with a blocker
			// hold, so terminal outcomes are byte-identical.
			restorePreIsolationPayloadForDeferredJob(context.WithoutCancel(ctx), worker.Store, f.jobID, f.repoCheckout, f.payloadBeforeIsolation)
		}
		tracker.end(f.jobID)
		// Release the host-global admission reservation (#365) keyed by job ID,
		// alongside the checkout/runtime release. Release is idempotent and a nil
		// budget is a no-op, so this is safe on every reap path incl. panic
		// recovery and shutdown (mirrors the worktree cleanup discipline).
		worker.Admission.Release(f.jobID)
		if !f.remote {
			running--
		}
		inflight--
		// Dispose an auto-created isolation worktree (#394 part 2). Best-effort and
		// on a non-cancellable context so it still runs during daemon shutdown; both
		// the add (in allocatePoolIsolationWorktree) and this remove run on the
		// dispatcher goroutine under the tick's per-repo lock, so they never race.
		if f.worktreePath != "" && f.repoCheckout != "" && !keepWorktree {
			_ = jobGitClient(f.repoCheckout, f.runner).RemoveWorktreeForce(context.WithoutCancel(ctx), f.worktreePath)
		}
		if firstErr == nil && laneReturnReported(f.err) {
			firstErr = f.err
		}
		// A job that bounced busy must not be re-selected/re-dispatched again in
		// THIS invocation — by id, and by runtime-session key so every sibling
		// contending the same busy session is held back too (#598). It stays queued
		// and is retried on a later worker tick (a fresh invocation with fresh sets).
		if errors.Is(f.err, errRuntimeSessionBusy) {
			bouncedBusy[f.jobID] = true
			if f.runtimeKey != "" {
				bouncedBusyRuntimes[f.runtimeKey] = true
			}
		}
		// A review returned to lane selection (#3048) is re-admitted by the
		// next pass's scan once this reap has released its old reservation. A
		// route that keeps moving it is left out of selection for a cooldown
		// after reviewLaneReselectLimit returns, without holding back
		// siblings; the cooldown expires inside this invocation. A review
		// waiting for its checks did not move and is not counted: its own
		// wait keeps it out of selection.
		if countsAsLaneReselect(f.err) {
			laneReselects[f.jobID]++
			if laneReselects[f.jobID] >= reviewLaneReselectLimit {
				laneReselectHeld[f.jobID] = time.Now().Add(reviewLaneReselectCooldown)
			}
		}
	}

	for {
		// Reap finished workers (non-blocking) so freed checkout keys and slots are
		// visible to this dispatch pass.
		for reaping := true; reaping; {
			select {
			case f := <-done:
				reap(f)
			default:
				reaping = false
			}
		}

		// Stop dispatching promptly on cancellation rather than relying on the next
		// store query to observe it. In-flight workers do NOT return here: they run
		// on deliveryCtx, which survives the signal, so this loop stops accepting
		// and then waits for them below while the tracker's drain bounds the wait.
		if firstErr == nil && ctx.Err() != nil {
			firstErr = ctx.Err()
		}

		dispatched := 0
		if firstErr == nil {
			// #2827: dispatch under the latest sweep's limits, the ones this
			// repo's waiter is judged by. A pass outlives sweeps, and with the
			// limits it started under a warm --workers increase let its waiter
			// keep a slot its own captured host cap never let it take.
			limit, hostCap = tracker.dispatchLimits(repoFilter, limit, hostCap)
			// Ask for the budget BEFORE the scan. A saturated repo (every slot taken,
			// or the host-global remainder exhausted) cannot dispatch anything this
			// pass, and the old order paid a full listPendingQueuedJobs store scan
			// every poolRequeryInterval only to discard the result at the `slots > 0`
			// test. The wake still happens — the pass must stay alive to reap — it
			// just no longer re-scans a queue it is not allowed to draw from.
			// #2892: the release mark goes before the budget read, so a slot
			// released while the side scan below reads the queue keeps its
			// waiter rather than clearing it for the next pass to take.
			fullMark := tracker.hostFullMark()
			localBudget, remoteBudget, laneOn := laneBudgets(limit-running, hostCap, tracker)
			slots := localBudget + remoteBudget.total()
			// #2827: the exception is a repo with room of its own and none on the
			// host. It reads the queue once more to name the job it waits with
			// (see noteHostSlotWaiter), so a freed host slot is kept for that job
			// when it is the oldest waiting; while the waiter stands, a look only
			// refreshes it. Without the waiter, the pass of a repo with work in
			// flight took every freed slot first, and an idle repo's queued job,
			// which this pass sees once per sweep, waited for hours. The read
			// changes nothing (forDispatch=false): no host slot is free, so no
			// job is routed, rewritten or isolated here; the pass that gets the
			// slot applies routing on its dispatch scan. It is advisory, so a
			// failed read names no waiter and leaves the pass running: the next
			// look reads again, and a store that stays broken fails the pass on
			// its dispatch scan once a slot frees.
			if slots == 0 && limit-running > 0 && !tracker.touchHostWaiter(repoFilter) {
				if waiting, err := listPendingQueuedJobs(ctx, worker, repoFilter, rootFilter, false); err == nil {
					waiting = excludeBouncedBusy(ctx, worker, waiting, bouncedBusy, bouncedBusyRuntimes, runtimeKeyMemo)
					waiting = excludeLaneReselectHeld(waiting, laneReselectHeld, time.Now())
					noteHostSlotWaiter(ctx, worker.Store, tracker, hostCap, repoFilter, limit, isolationWouldAttempt, waiting, &fullMark)
				}
			}
			pending := []db.Job(nil)
			if slots > 0 {
				scanned, err := listPendingQueuedJobs(ctx, worker, repoFilter, rootFilter, true)
				if err != nil {
					firstErr = err
				} else {
					pending = scanned
				}
			}
			if firstErr == nil && slots > 0 {
				// Prune the isolation retry/skip state to the jobs still queued, BEFORE
				// excludeBouncedBusy and against the freshly scanned queue. This pass can
				// outlive many jobs (it holds poolRuns[repo] for as long as anything
				// runs), so without pruning the three maps would grow with every job id
				// the pass ever saw. Dropping a job also drops its backoff, which is the
				// intended semantics: a job that leaves the QUEUE and returns is a fresh
				// isolation attempt, not a continuation of an old penalty.
				//
				// The ORDER is load-bearing and the first version had it backwards. A job
				// that bounced runtime-busy this pass is REMOVED from pending, so pruning
				// against the post-exclusion list deleted that job's isolation penalty
				// even though it never waited the penalty out — and it would then re-pay
				// the 5s-lock-budget allocation immediately on its next appearance, which
				// is the spin the backoff exists to stop. A busy bounce and an isolation
				// failure are independent facts about a job; neither may clear the other.
				live := make(map[string]bool, len(pending))
				for _, job := range pending {
					live[job.ID] = true
				}
				for id := range isolationRetryNext {
					if !live[id] {
						delete(isolationRetryNext, id)
						delete(isolationRetryDelay, id)
					}
				}
				for id := range isolationSkipLogged {
					if !live[id] {
						delete(isolationSkipLogged, id)
					}
				}
				// Drop jobs that already bounced busy this invocation before ANY
				// selection (#598). pending is fresh each pass and feeds BOTH the
				// primary selection and the isolation `remaining` loop below, so
				// filtering it here excludes bounced jobs from both. A bounced job
				// removed from pending is never re-selected, so dispatched is not
				// re-incremented for it: once every remaining pending job is
				// busy-excluded the loop reaches dispatched==0 && running==0 and
				// returns, so "busy must not count as progress" holds structurally.
				pending = excludeBouncedBusy(ctx, worker, pending, bouncedBusy, bouncedBusyRuntimes, runtimeKeyMemo)
				pending = excludeLaneReselectHeld(pending, laneReselectHeld, time.Now())
				// Union in the supervisor tracker's in-flight keys (#562): a tracked
				// non-pool job (e.g. dispatched before a warm scheduler flip) must
				// block same-key pool dispatch exactly like a pool-local one. Jobs
				// already in flight anywhere in this process are filtered by ID.
				// The union is a fresh per-pass COPY: the pool's own maps stay
				// reap-owned, so a foreign key never lingers after its job ends.
				seedCheckouts, seedRuntimes := inflightCheckouts, inflightRuntimes
				if tracker != nil {
					trackerCheckouts, trackerRuntimes := tracker.seeds()
					eligible := pending[:0]
					for _, job := range pending {
						if !tracker.inflightJob(job.ID) {
							eligible = append(eligible, job)
						}
					}
					pending = eligible
					seedCheckouts = unionStringSets(inflightCheckouts, trackerCheckouts)
					seedRuntimes = unionStringSets(inflightRuntimes, trackerRuntimes)
				}
				queued, remaining := selectRunnableByLane(ctx, worker.Store, pending, localBudget, remoteBudget, laneOn, seedCheckouts, seedRuntimes)
				for _, job := range queued {
					job := job
					// Host-global admission gate (#365): reserve a session slot + RAM
					// estimate before claiming any checkout/runtime key or a worker slot.
					// A job that does not fit the budget is skipped (left queued) and the
					// pool re-queries on the next pass once a reap frees a slot — never
					// failed/dropped. A nil budget always admits ⇒ byte-identical default.
					if !worker.Admission.Reserve(job.ID, func() admissionEstimate { return worker.admissionEstimate(ctx, job) }) {
						if tracker != nil {
							warnJobHeldBack(ctx, worker.Store, worker.Stdout, job.ID, admissionSkipReason(worker.Admission, worker.admissionEstimate(ctx, job)))
						}
						continue
					}
					checkoutKey := queuedJobCheckoutKey(ctx, worker.Store, job)
					runtimeKey := queuedJobRuntimeResourceKey(ctx, worker.Store, job)
					// beginWithin re-checks the host-global cap atomically with
					// registration: a concurrent pass for another repo may have consumed
					// the headroom this pass's slot computation saw.
					admitted, onRemote := tracker.beginWithinLane(hostCap, limit, queuedJobRemoteLane(job), job.ID, jobQueueOrder(job), repoFilter, checkoutKey, runtimeKey)
					if !admitted {
						worker.Admission.Release(job.ID)
						continue
					}
					deliveryCtx := tracker.trackedJobContext(job.ID, ctx)
					inflightCheckouts[checkoutKey] = true
					// #2726: held for the other heads of its pull request until
					// reap releases it, whatever the outcome.
					worker.dispatchedReviews.register(job)
					if runtimeKey != "" {
						inflightRuntimes[runtimeKey] = true
					}
					// `running` is this pass's per-repo HOST count (#2470): a remote
					// job is bounded by the remote lane instead.
					if !onRemote {
						running++
					}
					inflight++
					dispatched++
					go func() {
						done <- finished{jobID: job.ID, checkoutKey: checkoutKey, runtimeKey: runtimeKey, remote: onRemote, err: poolJobRunner(deliveryCtx, worker, job)}
					}()
				}
				// #394 part 2: a read-only job left blocked ONLY by a contended same-repo
				// checkout (its repo:<repo> key is held by an in-flight job) can run beside
				// the holder in an auto-created detached worktree — the distinct
				// worktree:<path> key is safe to parallelize. This is what lets an awaited
				// same-repo follow-up (the #394 deadlock) make progress.
				// The checks below consult the LIVE inflightCheckouts/inflightRuntimes
				// maps as well as the seed unions: seedCheckouts/seedRuntimes are
				// per-pass COPIES when a tracker is present, so a job dispatched by the
				// loop above (which mutates only the live maps) would otherwise be
				// invisible here — letting a same-runtime-session job be
				// isolation-dispatched beside its just-started sibling. The loser of
				// that session-lock race would bounce busy AFTER its payload was
				// rewritten to the isolation worktree, which reap() then deletes,
				// leaving a queued job pointing at a reaped path that terminally fails
				// on its next run. With a nil tracker the seed and live maps are the
				// same object, so this is byte-identical to the historical pool.
				for _, job := range remaining {
					// #2827: the admission predicate, before a worktree is allocated
					// or the payload rewritten for a job beginWithin would refuse.
					if running >= limit || !tracker.hostSlotFor(hostCap, repoFilter, job) {
						break
					}
					// The loop consults its LIVE maps as well as the seed unions (see
					// above), and backs off, exactly as waiter discovery asks.
					if !isolationWouldAttempt(job,
						func(key string) bool { return inflightCheckouts[key] || seedCheckouts[key] },
						func(key string) bool { return inflightRuntimes[key] || seedRuntimes[key] }) {
						continue
					}
					payload, _ := daemonJobPayload(job) // parsed by isolationWouldAttempt
					// Host-global admission gate (#365): reserve before creating the
					// isolation worktree so a deferred job leaves no orphan worktree behind.
					if !worker.Admission.Reserve(job.ID, func() admissionEstimate { return worker.admissionEstimate(ctx, job) }) {
						if tracker != nil {
							warnJobHeldBack(ctx, worker.Store, worker.Stdout, job.ID, admissionSkipReason(worker.Admission, worker.admissionEstimate(ctx, job)))
						}
						continue
					}
					payloadBeforeIsolation := job.Payload
					if poolIsolationAttemptObserver != nil {
						poolIsolationAttemptObserver(job.ID)
					}
					iso, ok, allocErr := worker.allocatePoolIsolationWorktree(ctx, job, payload)
					if !ok {
						worker.Admission.Release(job.ID)
						// #739: the reactive isolation was silent on failure — the exact
						// reason #739 was hard to diagnose (a seat went queued→running with no
						// worktree event and serialized on the shared checkout). Emit a loud
						// skip event so a lost-parallelism serialize is observable. A nil
						// allocErr means the job was simply not isolable (no home/checkout) —
						// not a failure — so stay quiet there.
						// Throttled to once per job per pass invocation: this branch is
						// reached on every retry, so an unthrottled write turned one event
						// per completion into one row per retry for as long as the job
						// stayed blocked. The flag MUST be set here — reading it without
						// ever writing it is a throttle that throttles nothing, which is
						// what the first version of this branch shipped.
						if allocErr != nil && !isolationSkipLogged[job.ID] {
							isolationSkipLogged[job.ID] = true
							_ = worker.Store.AddJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: "pool_isolation_skipped", Message: fmt.Sprintf("pool read-only isolation skipped (#739); job stays serialized in the shared checkout: %v", allocErr)})
						}
						// Arm the backoff on EITHER outcome, and my earlier claim here was
						// wrong: I wrote that allocErr == nil ("not isolable") was "cheap
						// and stateless to re-test", and the reviewer measured otherwise —
						// 19 attempts over 400ms, each reaching this point only after two
						// or three store reads and an admission reserve/release pair.
						// Nothing about that is cheap, and the not-isolable verdict is a
						// stable property of the job and its repo, so re-testing it every
						// re-query buys nothing. A real FAILURE additionally paid the lock
						// wait, so it keeps the doubling curve; a not-isolable job is held
						// flat at the first interval, which stops the spin without
						// delaying a job whose repo config might legitimately change.
						delay := isolationRetryDelay[job.ID]
						switch {
						case allocErr == nil:
							delay = poolIsolationRetryBackoff
						case delay <= 0:
							delay = poolIsolationRetryBackoff
						case delay < poolIsolationRetryBackoffMax:
							delay *= 2
							if delay > poolIsolationRetryBackoffMax {
								delay = poolIsolationRetryBackoffMax
							}
						}
						isolationRetryDelay[job.ID] = delay
						isolationRetryNext[job.ID] = time.Now().Add(delay)
						continue
					}
					// Allocation succeeded: drop this job's backoff and skip-throttle so a
					// later blocked spell starts from a clean slate rather than inheriting
					// the penalty of an earlier one.
					delete(isolationRetryNext, job.ID)
					delete(isolationRetryDelay, job.ID)
					delete(isolationSkipLogged, job.ID)
					if !tracker.beginWithin(hostCap, limit, iso.job.ID, jobQueueOrder(iso.job), repoFilter, iso.checkoutKey, iso.runtimeKey) {
						worker.Admission.Release(iso.job.ID)
						// Undo only the pool-isolation fields via CAS (#3050/#3071) so any
						// concurrent writer's fields survive, and remove the worktree only
						// once the stored row no longer references it.
						removable, _ := restoreQueuedPoolIsolation(context.WithoutCancel(ctx), worker.Store, iso.job.ID, iso.worktreePath, iso.repoCheckout, payloadBeforeIsolation)
						if removable {
							_ = jobGitClient(iso.repoCheckout, iso.runner).RemoveWorktreeForce(context.WithoutCancel(ctx), iso.worktreePath)
						}
						continue
					}
					deliveryCtx := tracker.trackedJobContext(iso.job.ID, ctx)
					inflightCheckouts[iso.checkoutKey] = true
					if iso.runtimeKey != "" {
						inflightRuntimes[iso.runtimeKey] = true
					}
					// #739: make the reactive isolation observable on SUCCESS too (it was
					// silent both ways). Emitted only past the host-cap/double-dispatch gate
					// above, so the event means the job is truly dispatched in its own
					// worktree:<path> key — running beside the same-repo checkout holder,
					// not serialized behind it.
					_ = worker.Store.AddJobEvent(ctx, db.JobEvent{JobID: iso.job.ID, Kind: "pool_isolation_worktree_allocated", Message: fmt.Sprintf("read-only pool-isolation worktree %s allocated (#739); job keyed %s to run beside the same-repo checkout holder", iso.worktreePath, iso.checkoutKey)})
					running++
					inflight++
					dispatched++
					go func() {
						done <- finished{jobID: iso.job.ID, checkoutKey: iso.checkoutKey, runtimeKey: iso.runtimeKey, worktreePath: iso.worktreePath, repoCheckout: iso.repoCheckout, runner: iso.runner, payloadBeforeIsolation: payloadBeforeIsolation, err: poolJobRunner(deliveryCtx, worker, iso.job)}
					}()
				}
				// #3048: a pass that found no host slot and started nothing
				// scanned only because a remote lane had room; its queue list is
				// as fresh as the side scan's above, so it keeps that scan's
				// host-full evidence and a host slot freed during the scan stays
				// with the waiter. A pass that started a job keeps the
				// clear-on-free rule (#2895): its list may name what admission
				// would now refuse for that start.
				var hostFull *uint64
				if localBudget == 0 && dispatched == 0 {
					hostFull = &fullMark
				}
				noteHostSlotWaiter(ctx, worker.Store, tracker, hostCap, repoFilter, limit, isolationWouldAttempt, pending, hostFull)
			}
		}
		if firstErr != nil && !selectionStopped {
			// #2827: from here on this pass only drains its workers and selects
			// nothing, so its waiter would keep a slot no job of this repo takes
			// (the repo gets no new pass while this one holds poolRuns). Drop it
			// now, not when the last worker finishes.
			selectionStopped = true
			tracker.dropHostWaiter(repoFilter)
		}

		if inflight == 0 {
			// Nothing running: if we also dispatched nothing this pass the queue is
			// drained (or everything left is un-runnable for now) — return, surfacing
			// any worker error. On firstErr we reach here once inflight has drained.
			if dispatched == 0 {
				return firstErr
			}
			continue
		}
		if dispatched == 0 {
			// A job newly enqueued for this repo is progress that IS possible, and
			// a pass parked on `done` cannot see it: the old blind receive only
			// woke on a COMPLETION. That starved every later arrival for the
			// running job's remaining lifetime (measured: 22m42s and 27m40s waits
			// for a 3-second stage), and no replacement pass can cover for it
			// because this one still holds poolRuns[repo] via tryBeginPool while
			// the `running == 0` return above keeps it alive. So wake on a
			// completion OR the re-query bound,
			// whichever comes first, and let the top of the loop re-query.
			//
			// Single-flight is untouched: the same dispatcher goroutine simply
			// looks again sooner, so no second selector exists and no two jobs
			// can be dispatched onto one checkout key.
			timer := time.NewTimer(poolRequeryInterval)
			select {
			case f := <-done:
				timer.Stop()
				reap(f)
			case <-timer.C:
				// Fire the observer ONLY when a re-query will actually follow. Once
				// firstErr is set (including a cancelled ctx) the top of the loop skips
				// the whole dispatch block and the pass is just draining in-flight
				// workers, so a wake here re-queries nothing. A test that counts these
				// wakes as re-queries would otherwise credit the bound with work it did
				// not do — the same class of false positive as an unwritten throttle.
				if firstErr == nil && ctx.Err() == nil && poolRequeryObserver != nil {
					poolRequeryObserver()
				}
			}
		}
	}
}

// poolJobRunner runs one job the pool pass admitted. A variable only so a
// test can observe the pass's own accounting without provisioning a real
// execution backend; production never reassigns it.
var poolJobRunner = runPoolJobRecovered

// runPoolJobRecovered runs a pool job and converts a panic into an error so the
// worker goroutine ALWAYS sends its result to the done channel. This keeps the
// pool's resource accounting and worktree cleanup (in reap) intact even on a
// panicking job, and prevents one bad job from crashing an unattended daemon.
func runPoolJobRecovered(ctx context.Context, worker jobWorker, job db.Job) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("pool worker panicked on job %s: %v", job.ID, r)
		}
	}()
	return worker.run(withSchedulerLaneAdmission(ctx), job)
}

// poolIsolationEligible reports whether a queued job blocked by a contended
// same-repo checkout key may be safely run in an ephemeral detached worktree
// (#394 part 2). Scope: read-only actions (ask/review) with no existing worktree.
// implement jobs are excluded — they either already carry a task worktree
// (already keyed) or must not run detached without the finalize/merge wiring.
func poolIsolationEligible(job db.Job, payload workflow.JobPayload) bool {
	switch strings.TrimSpace(job.Type) {
	case "ask", "review":
	default:
		return false
	}
	return strings.TrimSpace(payload.WorktreePath) == "" && strings.TrimSpace(payload.TaskID) == ""
}

type poolIsolatedDispatch struct {
	job          db.Job
	checkoutKey  string
	runtimeKey   string
	worktreePath string
	repoCheckout string
	runner       subprocess.Runner
}

// allocatePoolIsolationWorktree creates a detached read-only worktree for a
// read-capable job otherwise blocked behind a contended same-repo checkout,
// rewrites the job's payload to run in it (so its checkout key becomes
// worktree:<path>), and returns the dispatch handle incl. cleanup info. ok=false
// means the job is not isolable or the worktree could not be created — the caller
// then leaves it queued to serialize as before (graceful, no deadlock-for-safety
// trade). Runs on the dispatcher goroutine under the tick's per-repo lock.
func (w jobWorker) allocatePoolIsolationWorktree(ctx context.Context, job db.Job, payload workflow.JobPayload) (poolIsolatedDispatch, bool, error) {
	if strings.TrimSpace(w.ConfigHome) == "" {
		return poolIsolatedDispatch{}, false, nil
	}
	ctx, releaseLifecycle, err := w.Store.AcquireJobLifecycle(ctx)
	if err != nil {
		return poolIsolatedDispatch{}, false, err
	}
	defer releaseLifecycle()
	current, err := w.Store.GetJob(ctx, job.ID)
	if err != nil {
		return poolIsolatedDispatch{}, false, err
	}
	if current.LifecycleGeneration != job.LifecycleGeneration || current.State != job.State || current.Payload != job.Payload {
		return poolIsolatedDispatch{}, false, errors.New("pool isolation lifecycle changed before worktree preparation")
	}
	repoRecord, err := w.Store.GetRepo(ctx, payload.Repo)
	if err != nil || strings.TrimSpace(repoRecord.CheckoutPath) == "" {
		return poolIsolatedDispatch{}, false, err
	}
	runner, err := w.subprocessRunnerForJob(job)
	if err != nil {
		return poolIsolatedDispatch{}, false, err
	}
	client := jobGitClient(repoRecord.CheckoutPath, runner)
	// An ask reads the last known tip of origin's default branch, like one that
	// got its worktree at dispatch (#1249), but without a fetch: this runs on the
	// repo's dispatch loop. Without that ref the allocator takes HEAD.
	baseRef := ""
	if strings.TrimSpace(job.Type) == "ask" {
		baseRef = askBaseRef(ctx, w.Store, payload.Repo, client)
	}
	// #739: route through the shared read-only allocator so this reactive top-level
	// isolation path resolves the ref to a committed tip, holds the
	// checkout mutation lock, and returns errors LOUDLY. This keeps it behaviorally
	// aligned with the read-only delegation fan-out and the dispatch-time allocation,
	// and turns the previously-silent worktree-add failure into a returned error the
	// caller emits as a pool_isolation_skipped event. It runs SYNCHRONOUSLY on the
	// per-repo dispatch loop, so it passes the short ReadOnlyWorktreeDispatchLockWaitBudget
	// (not the 2-minute default) to fail open fast under merge-gate lock contention
	// rather than freezing this repo's dispatch+reap loop.
	// The RESOLVED home (#2375): it is where config.toml, and so [worktrees], lives, and it is
	// the home the cleanup validator derives this path from (workflowHome).
	path, err := workflow.AllocateReadOnlyWorktree(ctx, w.Store, w.workflowHome(), payload.Repo, repoRecord.CheckoutPath, job.ID, workflow.PoolIsolationSegment(job.ID), 0, baseRef, workflow.ReadOnlyWorktreeDispatchLockWaitBudget, client)
	if err != nil {
		return poolIsolatedDispatch{}, false, err
	}
	if strings.TrimSpace(path) == "" {
		return poolIsolatedDispatch{}, false, nil
	}
	note := workflow.ReadOnlyWorktreeContextNote(repoRecord.CheckoutPath)
	markReadOnlySeat := strings.TrimSpace(job.Type) == "ask" || strings.TrimSpace(job.Type) == "review"
	var writtenPayload string
	if _, err := w.Store.ModifyJobPayload(ctx, job.ID, db.ModifyJobPayloadOptions{}, func(current db.Job) (string, bool, error) {
		p, err := workflow.DecodeJobPayload(current)
		if err != nil {
			return "", false, err
		}
		p.WorktreePath = path
		if markReadOnlySeat {
			p.ReadOnlySeat = true
		}
		// The detached worktree is the COMMITTED TIP of the base ref, so it omits
		// gitignored paths (e.g. vendored repos/**) and uncommitted working-tree
		// changes. Point the isolated read-only job at the canonical repo checkout so an
		// analysis task does not silently report working-tree state as missing (#654),
		// exactly as read-only delegation fan-out does (engine.go, #394 part 2). Append
		// to Instructions so the note is carried in the delivered prompt; the reap path
		// restores the pool-owned fields on a bounce/defer, reverting this too. A blank
		// checkout path yields "" ⇒ byte-identical (no note).
		if note != "" {
			p.Instructions += note
		}
		encoded, err := json.Marshal(p)
		if err != nil {
			return "", false, err
		}
		writtenPayload = string(encoded)
		return writtenPayload, true, nil
	}); err != nil {
		_ = client.RemoveWorktreeForce(context.WithoutCancel(ctx), path)
		return poolIsolatedDispatch{}, false, err
	}
	job.Payload = writtenPayload
	return poolIsolatedDispatch{
		job:          job,
		checkoutKey:  queuedJobCheckoutKey(ctx, w.Store, job),
		runtimeKey:   queuedJobRuntimeResourceKey(ctx, w.Store, job),
		worktreePath: path,
		repoCheckout: repoRecord.CheckoutPath,
		runner:       runner,
	}, true, nil
}

type queuedJobResourceSelector struct {
	limit     int
	checkouts map[string]bool
	runtimes  map[string]bool
	// reviews maps a pull request (reviewOverlapKey) to the head of the review
	// of it this selection admitted (#2726).
	reviews map[string]string
}

func selectRunnableQueuedJobs(ctx context.Context, store *db.Store, pending []db.Job, limit int) ([]db.Job, []db.Job) {
	return selectRunnableQueuedJobsSeeded(ctx, store, pending, limit, nil, nil, nil)
}

// selectRunnableQueuedJobsSeeded is selectRunnableQueuedJobs with the
// checkout/runtime resource sets pre-seeded from already-running jobs. The
// barrier path passes nil seeds (empty, == the original behavior); the pool path
// (#394) seeds the live in-flight keys so a job whose checkout key is already
// held by a running job is not selected. seedReviews carries the review heads
// an earlier selection of the same pass admitted (the local lane, for the
// remote one). The seed maps are copied, never mutated.
func selectRunnableQueuedJobsSeeded(ctx context.Context, store *db.Store, pending []db.Job, limit int, seedCheckouts map[string]bool, seedRuntimes map[string]bool, seedReviews map[string]string) ([]db.Job, []db.Job) {
	if limit <= 0 {
		// A FOURTH DECLINE POINT, outside selects and not in the issue's list: with
		// no slots every queued job is declined and nothing recorded why. A repo
		// whose scheduler resolves to zero looks identical to an idle one.
		for _, job := range pending {
			recordDispatchDecline(ctx, store, job, "slots", fmt.Sprintf("no dispatch slots: limit=%d", limit))
		}
		return nil, pending
	}
	selector := queuedJobResourceSelector{
		limit:     limit,
		checkouts: copyStringSet(seedCheckouts),
		runtimes:  copyStringSet(seedRuntimes),
		reviews:   make(map[string]string, len(seedReviews)),
	}
	maps.Copy(selector.reviews, seedReviews)
	queued := make([]db.Job, 0, min(limit, len(pending)))
	remaining := make([]db.Job, 0, len(pending))
	for _, job := range pending {
		admitted, clause, detail := selector.selects(ctx, store, job, len(queued))
		if admitted {
			queued = append(queued, job)
			continue
		}
		recordDispatchDecline(ctx, store, job, clause, detail)
		remaining = append(remaining, job)
	}
	return queued, remaining
}

func copyStringSet(src map[string]bool) map[string]bool {
	dst := make(map[string]bool, len(src))
	for k, v := range src {
		if v {
			dst[k] = true
		}
	}
	return dst
}

// excludeBouncedBusy drops queued jobs that already bounced errRuntimeSessionBusy
// earlier in THIS pool invocation — by job id, and by runtime-session key so every
// job contending the same busy session is held back too (#598). They stay queued
// and are retried on a later worker tick (a fresh invocation, fresh sets), instead
// of being re-selected every pass in a tight, event-table-poisoning spin. Empty
// sets ⇒ pending is returned unchanged, so the no-busy common case pays nothing.
//
// runtimeKeyMemo caches queuedJobRuntimeResourceKey across the invocation's dispatch
// passes so each still-pending job costs at most one GetAgent read per invocation
// (#615 review) rather than one per pass; a nil memo disables caching.
func excludeBouncedBusy(ctx context.Context, worker jobWorker, pending []db.Job, bouncedIDs, bouncedRuntimes map[string]bool, runtimeKeyMemo map[string]string) []db.Job {
	if len(bouncedIDs) == 0 && len(bouncedRuntimes) == 0 {
		return pending
	}
	kept := pending[:0]
	for _, job := range pending {
		if bouncedIDs[job.ID] {
			continue
		}
		if len(bouncedRuntimes) > 0 {
			if rk := memoizedRuntimeResourceKey(ctx, worker.Store, job, runtimeKeyMemo); rk != "" && bouncedRuntimes[rk] {
				continue
			}
		}
		kept = append(kept, job)
	}
	return kept
}

// memoizedRuntimeResourceKey returns queuedJobRuntimeResourceKey for job, caching the
// result in memo keyed by job id so repeated lookups for the same job across a
// dispatcher invocation's passes reuse the single GetAgent read. A nil memo bypasses
// the cache and calls through directly.
func memoizedRuntimeResourceKey(ctx context.Context, store *db.Store, job db.Job, memo map[string]string) string {
	if memo == nil {
		return queuedJobRuntimeResourceKey(ctx, store, job)
	}
	if key, ok := memo[job.ID]; ok {
		return key
	}
	key := queuedJobRuntimeResourceKey(ctx, store, job)
	memo[job.ID] = key
	return key
}

// selects reports whether the job is admitted, and when it is NOT, returns the
// clause that declined it WITH THE VALUE THAT CLAUSE TESTED (#2117). The detail is
// the product: "declined: limit" is nearly worthless, "selected=32 limit=32"
// answers the question in one line. Admission behaviour is unchanged - every
// return value is the same bool as before.
func (s queuedJobResourceSelector) selects(ctx context.Context, store *db.Store, job db.Job, selected int) (admitted bool, clause string, detail string) {
	if selected >= s.limit {
		return false, "limit", fmt.Sprintf("dispatch limit reached: selected=%d limit=%d", selected, s.limit)
	}
	claim := queuedJobResourceClaimFor(ctx, store, job)
	if clause, detail := s.resourceDecline(claim); clause != "" {
		return false, clause, detail
	}
	s.take(claim)
	return true, "", ""
}

// queuedJobResourceClaim is what a queued job takes from a selection when it
// is admitted: its checkout, its runtime session (if any) and, for a review,
// the head of its pull request.
type queuedJobResourceClaim struct {
	checkoutKey, runtimeKey string
	reviewKey, reviewHead   string
	isReview                bool
}

func queuedJobResourceClaimFor(ctx context.Context, store *db.Store, job db.Job) queuedJobResourceClaim {
	claim := queuedJobResourceClaim{
		checkoutKey: queuedJobCheckoutKey(ctx, store, job),
		runtimeKey:  queuedJobRuntimeResourceKey(ctx, store, job),
	}
	claim.reviewKey, claim.reviewHead, claim.isReview = queuedJobReviewOverlap(job)
	return claim
}

// resourceDecline is the selector's resource admission, read only: the clause
// that declines claim against what this selection has taken, with the value it
// tested, or "" when claim fits. The dispatch caller records the decline; the
// serialization preflight (#444) counts with it and records nothing.
func (s queuedJobResourceSelector) resourceDecline(claim queuedJobResourceClaim) (clause string, detail string) {
	if s.checkouts[claim.checkoutKey] {
		return "checkout", fmt.Sprintf("checkout already taken this pass: checkout=%s", claim.checkoutKey)
	}
	if claim.runtimeKey != "" && s.runtimes[claim.runtimeKey] {
		return "runtime", fmt.Sprintf("runtime already taken this pass: runtime=%s", claim.runtimeKey)
	}
	// #2726: reviews of one pull request at different heads never start in the
	// same selection. The overlap hold only sees running reviews, so two
	// waiting heads released together by their holder would otherwise start
	// side by side, and the later one would miss the earlier one's verdict. The
	// first admitted one runs, and holds the rest once it is running.
	if claim.isReview {
		if head, taken := s.reviews[claim.reviewKey]; taken && head != claim.reviewHead {
			return "review_overlap", fmt.Sprintf("a review of %s at head %s was selected this pass; this one at head %s waits for its verdict", claim.reviewKey, shortReviewHead(head), shortReviewHead(claim.reviewHead))
		}
	}
	return "", ""
}

// take records an admitted claim in the selection.
func (s queuedJobResourceSelector) take(claim queuedJobResourceClaim) {
	s.checkouts[claim.checkoutKey] = true
	if claim.runtimeKey != "" {
		s.runtimes[claim.runtimeKey] = true
	}
	if claim.isReview {
		s.reviews[claim.reviewKey] = claim.reviewHead
	}
}

func runtimeResourceLocked(ctx context.Context, store *db.Store, runtimeKey string) bool {
	if store == nil || strings.TrimSpace(runtimeKey) == "" {
		return false
	}
	_, err := store.GetResourceLock(ctx, runtimeKey)
	return err == nil
}

func queuedJobMatchesRepo(job db.Job, repoFilter string) bool {
	repoFilter = strings.TrimSpace(repoFilter)
	if repoFilter == "" {
		return true
	}
	payload, err := daemonJobPayload(job)
	return err == nil && queuedPayloadMatchesRepo(payload, repoFilter)
}

// queuedPayloadMatchesRepo is queuedJobMatchesRepo for a caller that already
// decoded the payload.
func queuedPayloadMatchesRepo(payload workflow.JobPayload, repoFilter string) bool {
	repoFilter = strings.TrimSpace(repoFilter)
	return repoFilter == "" || payload.Repo == repoFilter
}

// queuedJobMatchesSession reports whether a job is in scope for the daemon's
// --session filter. An empty filter matches everything (the default daemon
// behavior). Otherwise a job matches iff it is the named job itself
// (job.ID == rootFilter) or carries that id as payload.RootJobID.
func queuedJobMatchesSession(job db.Job, rootFilter string) bool {
	rootFilter = strings.TrimSpace(rootFilter)
	if rootFilter == "" || job.ID == rootFilter {
		return true
	}
	payload, err := daemonJobPayload(job)
	return queuedDecodedJobMatchesSession(job.ID, payload, err, rootFilter)
}

// queuedDecodedJobMatchesSession is queuedJobMatchesSession for a caller that
// already decoded the payload; decodeErr is that decode's error.
func queuedDecodedJobMatchesSession(jobID string, payload workflow.JobPayload, decodeErr error, rootFilter string) bool {
	rootFilter = strings.TrimSpace(rootFilter)
	if rootFilter == "" || jobID == rootFilter {
		return true
	}
	return decodeErr == nil && payload.RootJobID == rootFilter
}

// queuedJobsInScope finishes Store.ListQueuedJobsInScope's scoping exactly. A
// row it returned with a non-empty repo column has that column equal to the
// filter, and with a non-empty root_id column has the job or its root equal to
// the session filter, which is queuedJobMatchesRepo/Session's answer without a
// decode (the columns are projected from the same payload). Only a row whose
// column is empty, which the query keeps so it can be settled here, is decoded
// and checked as those functions would. jobs is filtered in place.
func queuedJobsInScope(jobs []db.Job, repoFilter, rootFilter string) []db.Job {
	repoFilter, rootFilter = strings.TrimSpace(repoFilter), strings.TrimSpace(rootFilter)
	if repoFilter == "" && rootFilter == "" {
		return jobs
	}
	kept := jobs[:0]
	for _, job := range jobs {
		repoUnknown := repoFilter != "" && job.Repo == ""
		rootUnknown := rootFilter != "" && job.RootID == "" && job.ID != rootFilter
		if repoUnknown || rootUnknown {
			payload, err := daemonJobPayload(job)
			if repoUnknown && (err != nil || !queuedPayloadMatchesRepo(payload, repoFilter)) {
				continue
			}
			if rootUnknown && !queuedDecodedJobMatchesSession(job.ID, payload, err, rootFilter) {
				continue
			}
		}
		kept = append(kept, job)
	}
	return kept
}

// listQueuedJobsForPass lists the queued jobs in one pass's repo and session
// scope, as queuedJobMatchesRepo and queuedJobMatchesSession decide. Once this
// process's startup repair has verified the projected repo and root_id
// columns (worker.jobScope), SQL scopes the read and queuedJobsInScope
// settles the rows it could not (#2735). Until then the whole queue is read
// and scoped by payload, as before, so a column the repair has not yet
// corrected can never hide a job from its pass.
func listQueuedJobsForPass(ctx context.Context, worker jobWorker, repoFilter, rootFilter string) ([]db.Job, error) {
	if worker.jobScope.trusted() {
		jobs, err := worker.Store.ListQueuedJobsInScope(ctx, repoFilter, rootFilter)
		if err != nil {
			return nil, err
		}
		return queuedJobsInScope(jobs, repoFilter, rootFilter), nil
	}
	jobs, err := worker.Store.ListQueuedJobs(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(repoFilter) == "" && strings.TrimSpace(rootFilter) == "" {
		return jobs, nil
	}
	kept := jobs[:0]
	for _, job := range jobs {
		if queuedJobMatchesRepo(job, repoFilter) && queuedJobMatchesSession(job, rootFilter) {
			kept = append(kept, job)
		}
	}
	return kept, nil
}

func queuedJobCheckoutKey(ctx context.Context, store *db.Store, job db.Job) string {
	payload, err := daemonJobPayload(job)
	if err != nil || strings.TrimSpace(payload.Repo) == "" {
		return "job:" + job.ID
	}
	// A PR review's TaskID names the owning implementation task. Its task-table
	// worktree may therefore be the registered implementation checkout, never the
	// exact review head. Normal native and local review dispatches are born with an
	// owned payload WorktreePath; a legacy or misconfigured pathless review gets a
	// job-local scheduler key until the worker allocates that exact-head worktree.
	// It must not inherit either the task checkout key or repo:<repo>.
	if job.Type == "review" && payload.PullRequest > 0 && strings.TrimSpace(payload.HeadSHA) != "" {
		if path := strings.TrimSpace(payload.WorktreePath); path != "" {
			normalized, normalizeErr := normalizeTaskWorktreePath(path)
			if normalizeErr == nil && normalized != "" {
				return "worktree:" + normalized
			}
		}
		return "job:" + job.ID
	}
	if path, ok := queuedJobTaskWorktreePath(ctx, store, payload); ok {
		return "worktree:" + path
	}
	return "repo:" + payload.Repo
}

// pendingAdvancementCheckoutKey matches checkoutForPostDeliveryAdvance. Live
// review delivery stays isolated under worktree:<path>; after delivery, an
// ordinary review advances through the registered checkout and must serialize
// against other users of that shared repository.
func pendingAdvancementCheckoutKey(ctx context.Context, store *db.Store, job db.Job) string {
	payload, err := daemonJobPayload(job)
	if err == nil && strings.TrimSpace(payload.Repo) != "" && reviewAdvanceUsesRegisteredCheckout(job) {
		return "repo:" + payload.Repo
	}
	return queuedJobCheckoutKey(ctx, store, job)
}

func queuedJobTaskWorktreePath(ctx context.Context, store *db.Store, payload workflow.JobPayload) (string, bool) {
	// Sibling delegations share a task id but run in distinct per-delegation
	// worktrees; key off the payload worktree path so they schedule as separate
	// checkout keys and can run in parallel.
	if delegationPath := strings.TrimSpace(payload.WorktreePath); delegationPath != "" {
		path, err := normalizeTaskWorktreePath(delegationPath)
		return path, err == nil && path != ""
	}
	if store == nil || strings.TrimSpace(payload.TaskID) == "" {
		return "", false
	}
	task, err := store.GetTask(ctx, payload.TaskID)
	if err != nil {
		return "", false
	}
	if strings.TrimSpace(task.RepoFullName) != "" && task.RepoFullName != payload.Repo {
		return "", false
	}
	path, err := normalizeTaskWorktreePath(task.WorktreePath)
	return path, err == nil && path != ""
}

func queuedJobRuntimeResourceKey(ctx context.Context, store *db.Store, job db.Job) string {
	if store == nil {
		return ""
	}
	// A per-job runtime override (#531) runs on ITS OWN session key, so schedule
	// it under that key (fully payload-derived — no GetAgent needed) rather than
	// the agent's default-runtime session it will never take.
	if payload, err := daemonJobPayload(job); err == nil && strings.TrimSpace(payload.RuntimeOverride) != "" {
		// An isolated shell stage keys by job id so identical-command isolated
		// forks don't serialize (#1034). The worker's lock acquisition uses the
		// SAME helper, so the gate and the lock can never disagree.
		if key, ok := isolatedShellStageRuntimeSessionKey(payload, job.ID); ok {
			return key
		}
		key, ok := overrideRuntimeSessionResourceKey(applyJobRuntimeOverride(runtime.Agent{}, payload))
		if !ok {
			return ""
		}
		return key
	}
	agent, err := store.GetAgent(ctx, job.Agent)
	if err != nil {
		return ""
	}
	key, ok := runtimeSessionResourceKey(runtimeAgent(agent))
	if !ok {
		return ""
	}
	return key
}
