package cli

import (
	"sync"
	"time"
)

// remoteCapQueue serves the remote reviews waiting on one provider's cost or
// concurrency cap oldest first (#3079). Each waiter retries on its own timer,
// so without an order a freed slot went to whichever retried first: a
// release-blocking review waited 45 minutes while newer ones took slots.
//
// The queue is process-local because this daemon is the only process that
// waits on a cap: waitForRemoteReviewCapacity records a refusal here, the
// worker holds its job's place from claim to reservation, and the ledger's
// reservation counts and consumes places under the same lock. Order uses the
// first refusal's instant (kept in the payload, so it survives a restart);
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
}

var remoteCapWaiters = newRemoteCapQueue()

func newRemoteCapQueue() *remoteCapQueue {
	return &remoteCapQueue{waiters: map[string]map[string]*remoteCapWaiter{}}
}

// wait records a cap refusal of jobID on provider. The first refusal sets the
// place in line; later ones only renew it.
func (q *remoteCapQueue) wait(provider, jobID string, since, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	byJob := q.waiters[provider]
	if byJob == nil {
		byJob = map[string]*remoteCapWaiter{}
		q.waiters[provider] = byJob
	}
	waiter := byJob[jobID]
	if waiter == nil {
		waiter = &remoteCapWaiter{since: since}
		byJob[jobID] = waiter
	}
	waiter.lastRefusal = now
}

// claim holds jobID's place while its worker prepares the source and reaches
// the reservation, however long that takes; release ends the hold. A job
// with no place is unaffected.
func (q *remoteCapQueue) claim(provider, jobID string) (release func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	waiter := q.waiters[provider][jobID]
	if waiter == nil {
		return func() {}
	}
	waiter.claimed++
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if waiter.claimed > 0 {
			waiter.claimed--
		}
	}
}

// leave drops jobID's place: its wait ended without a reservation.
func (q *remoteCapQueue) leave(provider, jobID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.waiters[provider], jobID)
}

// reserve runs reserveFn, telling it how many places ahead of jobID it must
// leave free, and consumes jobID's place once it holds an attempt. Ahead are
// the live waiters that began waiting earlier, or all of them for a job that
// has not waited. A place is live while its job is claimed or within window of
// its last refusal; others are dropped. The lock spans reserveFn, so counting
// and reserving are one decision in this process.
func (q *remoteCapQueue) reserve(provider, jobID string, now time.Time, window time.Duration, reserveFn func(headroom int) error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	byJob := q.waiters[provider]
	mine := byJob[jobID]
	ahead := 0
	for id, waiter := range byJob {
		if id == jobID {
			continue
		}
		if waiter.claimed == 0 && now.Sub(waiter.lastRefusal) > window {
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
