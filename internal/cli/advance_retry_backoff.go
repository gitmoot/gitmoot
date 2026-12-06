package cli

import (
	"sync"
	"time"
)

// advanceRetryBackoff spaces out the retries of a post-delivery advancement
// that keeps failing (#2974). Without it, a terminal job whose advancement can
// never succeed (a pruned row, an unusable checkout, an approval bound to a
// superseded head) re-ran the whole advancement on every ~1s worker tick for as
// long as the daemon lived; 35 such jobs cost 8.7-12.6s of CPU per 120s on the
// live daemon.
//
// The schedule is per job and in memory: the first retry after a failure
// waits advanceRetryBackoffBase, each further failure doubles the wait, and it
// never exceeds advanceRetryBackoffCap, so a job whose blocker clears (a PR
// head observed, a checkout repaired) still advances within the cap. A restart
// starts every job afresh with one immediate attempt, which is the old
// behavior once. A job that settles, or leaves the candidate set, is
// forgotten. A nil backoff (untracked ticks, tests) retries every tick, as
// before.
type advanceRetryBackoff struct {
	mu   sync.Mutex
	jobs map[string]advanceRetryWait
	// now is a test seam; nil means time.Now.
	now func() time.Time
}

type advanceRetryWait struct {
	failures int
	next     time.Time
}

const (
	advanceRetryBackoffBase = 2 * time.Second
	advanceRetryBackoffCap  = 5 * time.Minute
)

func (b *advanceRetryBackoff) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// due reports whether jobID may be attempted now.
func (b *advanceRetryBackoff) due(jobID string) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	w, ok := b.jobs[jobID]
	return !ok || !b.clock().Before(w.next)
}

// failed records an attempt that left jobID still pending and schedules the
// next one.
func (b *advanceRetryBackoff) failed(jobID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.jobs == nil {
		b.jobs = map[string]advanceRetryWait{}
	}
	w := b.jobs[jobID]
	wait := advanceRetryBackoffCap
	if w.failures < 32 {
		if d := advanceRetryBackoffBase << w.failures; d > 0 && d < advanceRetryBackoffCap {
			wait = d
		}
	}
	w.failures++
	w.next = b.clock().Add(wait)
	b.jobs[jobID] = w
}

// settled forgets jobID: its advancement no longer needs a retry.
func (b *advanceRetryBackoff) settled(jobID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.jobs, jobID)
}

// retain forgets every job that is no longer a retry candidate, so the map
// cannot outgrow the candidate set.
func (b *advanceRetryBackoff) retain(candidates []string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.jobs) == 0 {
		return
	}
	keep := make(map[string]struct{}, len(candidates))
	for _, id := range candidates {
		keep[id] = struct{}{}
	}
	for id := range b.jobs {
		if _, ok := keep[id]; !ok {
			delete(b.jobs, id)
		}
	}
}
