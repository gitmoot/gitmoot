package cli

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
)

// isStoreWideSweepError reports whether err is a failure of the store or the
// daemon (closed, locked, full, cancelled) rather than of one row. A sweep must
// not count it against the row it happened on (#1377).
func isStoreWideSweepError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || db.IsStoreWideError(err)
}

// sweepRowRetryTracker bounds per-row retries with exponential pause before a
// sweep parks or quarantines a persistently failing row (#1377).
type sweepRowRetryTracker struct {
	mu          sync.Mutex
	maxAttempts int
	basePause   time.Duration
	maxPause    time.Duration
	rows        map[string]sweepRowRetryState
}

type sweepRowRetryState struct {
	attempts    int
	nextAttempt time.Time
}

func newSweepRowRetryTracker(maxAttempts int, basePause, maxPause time.Duration) *sweepRowRetryTracker {
	return &sweepRowRetryTracker{
		maxAttempts: maxAttempts,
		basePause:   basePause,
		maxPause:    maxPause,
	}
}

// due reports whether key is eligible for an attempt at now.
func (t *sweepRowRetryTracker) due(key string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	state, ok := t.rows[key]
	return !ok || !now.Before(state.nextAttempt)
}

// forget drops key: it succeeded, or its terminal state is stored.
func (t *sweepRowRetryTracker) forget(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.rows, key)
}

// recordFailure advances key's attempt count and pauses it. exhausted is true
// from maxAttempts on: the caller then stores key's terminal state and forgets
// it. A caller that cannot store it yet gets the same answer after the pause.
func (t *sweepRowRetryTracker) recordFailure(key string, now time.Time) (attempts int, exhausted bool, nextAttempt time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.rows == nil {
		t.rows = map[string]sweepRowRetryState{}
	}
	state := t.rows[key]
	state.attempts++
	pause := t.basePause
	for i := 1; i < state.attempts && pause < t.maxPause; i++ {
		pause *= 2
	}
	if pause > t.maxPause {
		pause = t.maxPause
	}
	state.nextAttempt = now.Add(pause)
	t.rows[key] = state
	return state.attempts, state.attempts >= t.maxAttempts, state.nextAttempt
}

// retain drops keys that are no longer in the sweep's candidate set.
func (t *sweepRowRetryTracker) retain(keys []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.rows) == 0 {
		return
	}
	keep := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		keep[k] = struct{}{}
	}
	for k := range t.rows {
		if _, ok := keep[k]; !ok {
			delete(t.rows, k)
		}
	}
}
