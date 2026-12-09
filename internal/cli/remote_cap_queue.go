package cli

import (
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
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
	mu             sync.Mutex
	waiters        map[string]map[string]*remoteCapWaiter // provider -> job ID
	restoredScopes map[string]struct{}                    // dispatch scopes already restored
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
	return &remoteCapQueue{waiters: map[string]map[string]*remoteCapWaiter{}, restoredScopes: map[string]struct{}{}}
}

// wait records a cap refusal of jobID on provider. The first refusal on
// provider sets the place in line; later ones only renew it. A job waits in
// one line: a place it held on another provider is dropped, since it no
// longer competes there.
func (q *remoteCapQueue) wait(provider, jobID string, since, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waitLocked(provider, jobID, since, now)
}

func (q *remoteCapQueue) waitLocked(provider, jobID string, since, now time.Time) {
	for other, byJob := range q.waiters {
		if other != provider {
			delete(byJob, jobID)
		}
	}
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

// restoreScope gives back, once per dispatch scope, the places of the
// scope's queued reviews that a previous daemon process left waiting on a
// cloud cap. The dispatch scan calls it with exactly the jobs it may
// dispatch, before it selects any, so a newcomer cannot take the next slot
// while an older review's retry hold runs out, and a review this process
// cannot run (another repository or session) holds no place. A restored
// place counts as refused at now, so it expires like any other if its review
// never retries.
func (q *remoteCapQueue) restoreScope(scope string, jobs []db.Job, now time.Time) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, done := q.restoredScopes[scope]; done {
		return 0
	}
	q.restoredScopes[scope] = struct{}{}
	restored := 0
	for _, job := range jobs {
		// Only a waiter's payload carries the key; the scan's other jobs are
		// not decoded a second time.
		if !strings.Contains(job.Payload, `"remote_cap_wait_provider"`) {
			continue
		}
		payload, err := daemonJobPayload(job)
		if err != nil {
			continue
		}
		provider := strings.TrimSpace(payload.RemoteCapWaitProvider)
		since, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(payload.RemoteCapQueueSince))
		if provider == "" || err != nil || config.IsSandboxdProvider(provider) {
			continue
		}
		if _, held := q.waiters[provider][job.ID]; held {
			continue
		}
		q.waitLocked(provider, job.ID, since, now)
		restored++
	}
	return restored
}

// claim holds jobID's place while its worker prepares the source and reaches
// the reservation, up to remoteCapClaimHoldBound; release ends the hold. A job
// with no live place is unaffected, and an expired place is dropped rather
// than reclaimed.
func (q *remoteCapQueue) claim(provider, jobID string, now time.Time, window time.Duration) (release func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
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
func (q *remoteCapQueue) reserve(provider, jobID string, now time.Time, window time.Duration, reserveFn func(headroom int) error) error {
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
		if !waiter.live(now, window) {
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
