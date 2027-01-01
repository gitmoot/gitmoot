package cli

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
)

// Recheck pending work even without inserts: a recipient becoming idle releases
// its held batch. Empty outboxes return before any runtime probes.
const replyWakeDrainInterval = 5 * time.Second

// replyWakeDrainLoop is the daemon's ONLY wake outbox drainer. The drain used to
// run at the head of every repository sweep, so a wake waited for the whole
// fleet sweep (one to two minutes on this fleet) before it could be claimed.
// It now runs on its own goroutine: one per daemon, ticks never overlap, and
// ClaimWakeOutbox's compare-and-set still guards against any other process.
type replyWakeDrainLoop struct {
	store   *db.Store
	worker  jobWorker
	tracker *inflightJobTracker
	stdout  io.Writer
	// fresh is the watch of the fresh steps the loop runs between full
	// passes (#2830). Full passes only move it.
	fresh replyWakeFreshWatch
}

func newReplyWakeDrainLoop(store *db.Store, worker jobWorker, tracker *inflightJobTracker, stdout io.Writer) *replyWakeDrainLoop {
	worker.massMail = newMassMailPacer(store)
	worker.noTurnCheck = &noTurnCheckGate{}
	return &replyWakeDrainLoop{
		store:   store,
		worker:  worker,
		tracker: tracker,
		stdout:  stdout,
		fresh:   replyWakeFreshWatch{interval: replyWakeFreshInterval},
	}
}

// tick observes recipient activity on every tick, not just after a new row.
// It marks the fresh watch before it reads the clock: a row queued after the
// mark is the next fresh step's, and every row before it was created no later
// than the pass's now, so the pass's hold cannot strand a row the watch
// already counts as read. A zero now is the current time.
func (l *replyWakeDrainLoop) tick(ctx context.Context, now time.Time) {
	l.fresh.mark(ctx, l.store)
	if now.IsZero() {
		now = time.Now().UTC()
	}
	runReplyWakeOutboxDrainOnce(ctx, l.store, l.worker, l.stdout, now, l.tracker)
}

// freshTick drains only wakes queued since the last pass or step looked. It
// records no health: a fresh step reads a slice of the outbox, so only full
// passes may say whether the outbox is healthy. Its errors are only logged.
func (l *replyWakeDrainLoop) freshTick(ctx context.Context) {
	if err := drainFreshReplyWakeOutbox(ctx, l.store, replyWakeCoalescingWindow, l.worker.replyWakeDelivery, &l.fresh); err != nil {
		writeLine(l.stdout, "reply wake outbox fresh drain failed: %v", err)
	}
}

// startReplyWakeDrainLoop starts the single drain goroutine. It drains once
// immediately so startup does not wait an interval.
//
// The returned stop function is the supervisor's shutdown: it cancels the loop
// and waits for an in-flight drain to record its outcome, so the supervisor
// cannot close the store under a claimed batch (post-claim delivery runs
// without cancellation). The wait is bounded by daemonShutdownDrainTimeout,
// the same bound the in-flight job tracker uses.
func startReplyWakeDrainLoop(ctx context.Context, store *db.Store, worker jobWorker, tracker *inflightJobTracker, stdout io.Writer) (stop func()) {
	return newReplyWakeDrainLoop(store, worker, tracker, stdout).start(ctx, replyWakeDrainInterval)
}

// start runs full passes every interval and fresh checks every
// l.fresh.interval on one goroutine, so they never overlap. Mailbox delivery
// runs beside it on its own goroutines; stop waits for both.
func (l *replyWakeDrainLoop) start(ctx context.Context, interval time.Duration) (stop func()) {
	loopCtx, cancel := context.WithCancel(ctx)
	var loops sync.WaitGroup
	loops.Go(func() { newMailboxDelivery(l.store, l.worker.ConfigHome, l.stdout).run(loopCtx) })
	loops.Go(func() {
		l.tick(loopCtx, time.Time{})
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		freshTicker := time.NewTicker(l.fresh.interval)
		defer freshTicker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				l.tick(loopCtx, time.Time{})
			case <-freshTicker.C:
				l.freshTick(loopCtx)
			}
		}
	})
	done := make(chan struct{})
	go func() {
		loops.Wait()
		close(done)
	}()
	return func() {
		cancel()
		timer := time.NewTimer(daemonShutdownDrainTimeout)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			reportStopOverrun("reply wake outbox drain", daemonShutdownDrainTimeout)
		}
	}
}

// runReplyWakeOutboxDrainOnce drains the store-global wake outbox and logs its
// health. A drain failure is logged, never returned: it must not stop delivery
// on the next tick or any repository work.
func runReplyWakeOutboxDrainOnce(ctx context.Context, store *db.Store, worker jobWorker, stdout io.Writer, now time.Time, tracker *inflightJobTracker) {
	health, err := drainFleetReplyWakeOutbox(ctx, store, worker, now)
	switch {
	case err != nil:
		if health.blocked > 0 {
			if !tracker.replyWakeOutboxHealthChanged(health) {
				break
			}
		} else {
			tracker.forgetReplyWakeOutboxHealth()
		}
		writeLine(stdout, "reply wake outbox drain unhealthy: %v", err)
	case health.inert > 0:
		// Log on CHANGE only (#1758): inert obligations persist until an
		// operator adds a matching rule, so the unchanged line is pure noise.
		if tracker.replyWakeOutboxHealthChanged(health) {
			writeLine(stdout, "reply wake outbox drain health: %s", health)
		}
	default:
		tracker.forgetReplyWakeOutboxHealth()
	}
}
