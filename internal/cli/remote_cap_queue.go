package cli

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// remoteCapWaiterCompetes reports whether jobID still competes for provider's
// slots: it is queued or running and its payload pins provider's lane. A job
// that ended, or that a route change moved to another lane, does not, however
// its place got there. A read that fails keeps the place, as before the check.
// The read takes the provisioning context, because reserve holds the queue
// lock across it: a cancelled provision stops reading and evicts no one.
func remoteCapWaiterCompetes(ctx context.Context, store *db.Store, jobID, provider string) bool {
	if ctx.Err() != nil {
		return true
	}
	job, err := store.GetJob(ctx, jobID)
	if err != nil {
		return true
	}
	if state := strings.TrimSpace(job.State); state != string(workflow.JobQueued) && state != string(workflow.JobRunning) {
		return false
	}
	return queuedJobRemoteLane(job) == provider
}

// remoteCapQueue serves the remote reviews waiting on one provider's cost or
// concurrency cap oldest first (#3079). Each waiter retries on its own timer,
// so without an order a freed slot went to whichever retried first: a
// release-blocking review waited 45 minutes while newer ones took slots.
//
// The queue is process-local because this daemon is the only process that
// waits on a cap: waitForRemoteReviewCapacity records a refusal here, the
// worker holds its job's place from claim to reservation, and the ledger's
// reservation counts and consumes places under the same lock. Order uses the
// first refusal's instant on that provider in this process; a restart starts
// the line afresh, as before the queue existed;
// freshness uses only cap refusals, so no other retry or blocker can renew a
// place. It orders dollar-capped cloud providers only, whose waiters can all
// use any free slot.
type remoteCapQueue struct {
	mu      sync.Mutex
	waiters map[string]map[string]*remoteCapWaiter // provider -> job ID
}

type remoteCapWaiter struct {
	since       time.Time // first cap refusal: the place in line
	lastRefusal time.Time // freshness of an idle place
	claimed     int       // workers between this job's claim and its reservation
	claimedAt   time.Time // the latest claim, which bounds a claimed place
}

// remoteCapClaimHoldBound is how long a claimed place stays live without a
// refusal: long enough for a worker to prepare a large source, short enough
// that a stalled worker cannot hold a free slot from every later review.
const remoteCapClaimHoldBound = 10 * time.Minute

func (w *remoteCapWaiter) live(now time.Time, window time.Duration) bool {
	return now.Sub(w.lastRefusal) <= window || (w.claimed > 0 && now.Sub(w.claimedAt) <= remoteCapClaimHoldBound)
}

var remoteCapWaiters = newRemoteCapQueue()

func newRemoteCapQueue() *remoteCapQueue {
	return &remoteCapQueue{waiters: map[string]map[string]*remoteCapWaiter{}}
}

// wait records a cap refusal of jobID on provider at the given instant. The
// first refusal on provider sets the place in line; later ones only renew it.
// A job waits in one line: a place it held on another provider is dropped,
// since it no longer competes there.
func (q *remoteCapQueue) wait(provider, jobID string, at time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dropOtherProvidersLocked(provider, jobID)
	byJob := q.waiters[provider]
	if byJob == nil {
		byJob = map[string]*remoteCapWaiter{}
		q.waiters[provider] = byJob
	}
	waiter := byJob[jobID]
	if waiter == nil {
		waiter = &remoteCapWaiter{since: at}
		byJob[jobID] = waiter
	}
	waiter.lastRefusal = at
}

// dropOtherProvidersLocked keeps jobID in at most provider's line: a job
// waits on one provider at a time. q.mu must be held.
func (q *remoteCapQueue) dropOtherProvidersLocked(provider, jobID string) {
	for other, byJob := range q.waiters {
		if other != provider {
			delete(byJob, jobID)
		}
	}
}

// keepOnly drops jobID's places on every provider but provider, all of them
// when provider is "": a committed route change moved the queued job to
// another line, or off the cloud lanes, so a place elsewhere would hold a
// slot for a review that no longer competes there (#3079 r9).
func (q *remoteCapQueue) keepOnly(provider, jobID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dropOtherProvidersLocked(provider, jobID)
}

// claim holds jobID's place while its worker prepares the source and reaches
// the reservation, up to remoteCapClaimHoldBound; release ends the hold. A job
// with no live place is unaffected, and an expired place is dropped rather
// than reclaimed. The claim is where a rerouted review's new provider takes
// effect, so its places on every other provider are dropped here.
func (q *remoteCapQueue) claim(provider, jobID string, now time.Time, window time.Duration) (release func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dropOtherProvidersLocked(provider, jobID)
	waiter := q.waiters[provider][jobID]
	if waiter == nil {
		return func() {}
	}
	if !waiter.live(now, window) {
		delete(q.waiters[provider], jobID)
		return func() {}
	}
	waiter.claimed++
	waiter.claimedAt = now
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if waiter.claimed > 0 {
			waiter.claimed--
		}
	}
}

// leaveAll drops jobID's place on every provider: its wait ended without a
// reservation, or it no longer waits in a cloud line.
func (q *remoteCapQueue) leaveAll(jobID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, byJob := range q.waiters {
		delete(byJob, jobID)
	}
}

// reserve runs reserveFn, telling it how many places ahead of jobID it must
// leave free, and consumes jobID's place once it holds an attempt. Ahead are
// the live waiters that began waiting earlier, or all of them for a job that
// has no live place. A place is live within window of its last refusal, or
// while its job is claimed for at most remoteCapClaimHoldBound; others,
// jobID's own included, are dropped. The lock spans reserveFn, so counting
// and reserving are one decision in this process.
//
// competing, when set, is asked about every live place ahead before it is
// counted, and a place whose job no longer competes on provider is dropped.
// The hooks that drop places on a route change or a refusal race the worker
// that records a refusal (#3079 r9, r10), so the count does not trust them:
// it reads what the job is now.
func (q *remoteCapQueue) reserve(provider, jobID string, now time.Time, window time.Duration, competing func(jobID string) bool, reserveFn func(headroom int) error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	byJob := q.waiters[provider]
	mine := byJob[jobID]
	if mine != nil && !mine.live(now, window) {
		delete(byJob, jobID)
		mine = nil
	}
	ahead := 0
	for id, waiter := range byJob {
		if id == jobID {
			continue
		}
		if !waiter.live(now, window) || (competing != nil && !competing(id)) {
			delete(byJob, id)
			continue
		}
		if mine == nil || waiter.since.Before(mine.since) {
			ahead++
		}
	}
	if err := reserveFn(ahead); err != nil {
		return err
	}
	delete(byJob, jobID)
	return nil
}
