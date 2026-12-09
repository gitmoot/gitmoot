package cli

import (
	"sync"

	"github.com/gitmoot/gitmoot/internal/db"
)

// execBackendAttemptSet is the set of attempts whose owner's teardown is in
// flight in this process (#3079). Ledgered backends are built per job and per
// reap pass, so the set is shared by all of them; a count per key lets two
// teardowns of one attempt overlap.
type execBackendAttemptSet struct {
	mu   sync.Mutex
	keys map[db.ExecBackendAttemptKey]int
}

var execBackendTeardowns = &execBackendAttemptSet{keys: map[db.ExecBackendAttemptKey]int{}}

func (s *execBackendAttemptSet) add(key db.ExecBackendAttemptKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys[key]++
}

func (s *execBackendAttemptSet) remove(key db.ExecBackendAttemptKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keys[key] <= 1 {
		delete(s.keys, key)
		return
	}
	s.keys[key]--
}

func (s *execBackendAttemptSet) has(key db.ExecBackendAttemptKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys[key] > 0
}

// tryAdd adds key only when no teardown of it is in flight, and reports
// whether it did: the reaper's claim on retrying a failed teardown.
func (s *execBackendAttemptSet) tryAdd(key db.ExecBackendAttemptKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keys[key] > 0 {
		return false
	}
	s.keys[key] = 1
	return true
}
