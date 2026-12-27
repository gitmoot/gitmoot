package cli

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
)

// cursorScriptStore is the real store with three things a test can bend: what
// happens right after each read, a cursor that went back, and a failing read of
// the new events. It counts the full searches.
type cursorScriptStore struct {
	*db.Store
	afterRead    func()
	cursorBack   int64
	failChanges  bool
	fullSearches int
}

func (s *cursorScriptStore) landEvents() {
	if s.afterRead != nil {
		s.afterRead()
	}
}

func (s *cursorScriptStore) MaxJobEventID(ctx context.Context) (int64, error) {
	cursor, err := s.Store.MaxJobEventID(ctx)
	s.landEvents()
	return cursor - s.cursorBack, err
}

func (s *cursorScriptStore) JobIDsWithPendingAdvanceRetry(ctx context.Context) ([]string, error) {
	s.fullSearches++
	return s.Store.JobIDsWithPendingAdvanceRetry(ctx)
}

func (s *cursorScriptStore) JobIDsWithPendingCommentRetry(ctx context.Context) ([]string, error) {
	s.fullSearches++
	return s.Store.JobIDsWithPendingCommentRetry(ctx)
}

func (s *cursorScriptStore) AdvanceRetryChanges(ctx context.Context, after int64) (map[string]bool, error) {
	if s.failChanges {
		return nil, errCandidateTransient
	}
	changed, err := s.Store.AdvanceRetryChanges(ctx, after)
	s.landEvents()
	return changed, err
}

func (s *cursorScriptStore) CommentRetryChanges(ctx context.Context, after int64) (map[string]bool, error) {
	if s.failChanges {
		return nil, errCandidateTransient
	}
	changed, err := s.Store.CommentRetryChanges(ctx, after)
	s.landEvents()
	return changed, err
}

// #3358. Over a random run history, the retry candidates a tick keeps up to
// date from the new events alone must be the ones a full search finds, for both
// kinds and in the same order, also when events arrive while a tick reads.
func TestRetryCandidatesFromNewEventsMatchAFullSearch(t *testing.T) {
	kinds := []string{
		"advance_started", "advance_retry", "advance_completed", "advance_retried", "advance_blocked",
		"advance_retry_skipped", "retry_queued", "review_loop_detected",
		"comment_post_failed", "comment_posted", "comment_post_abandoned",
		"running", "progress",
	}
	for seed := uint64(1); seed <= 5; seed++ {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			ctx := context.Background()
			random := rand.New(rand.NewPCG(seed, 0))
			real := daemonWorkerStore(t)
			write := func(count int) {
				for range count {
					event := db.JobEvent{JobID: fmt.Sprintf("job-%d", random.IntN(25)), Kind: kinds[random.IntN(len(kinds))], Message: "m"}
					if err := real.AddJobEvent(ctx, event); err != nil {
						t.Fatal(err)
					}
				}
			}
			store := &cursorScriptStore{Store: real}
			cache := &jobEventCandidateCache{}
			tick := func() (advance, comment []string) {
				cand := newTickCandidates(store)
				cand.events = cache
				advance, err := cand.advanceRetryCandidates(ctx)
				if err != nil {
					t.Fatal(err)
				}
				comment, err = cand.commentRetryCandidates(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return advance, comment
			}
			write(60)
			added, removed := 0, 0
			var before []string
			for step := range 80 {
				if random.IntN(3) == 0 {
					// Events land right after each of a tick's reads. That tick
					// may miss them; the quiet one after it may not.
					store.afterRead = func() { write(random.IntN(3)) }
					tick()
					store.afterRead = nil
				}
				write(random.IntN(6))
				advance, comment := tick()
				wantAdvance, err := real.JobIDsWithPendingAdvanceRetry(ctx)
				if err != nil {
					t.Fatal(err)
				}
				wantComment, err := real.JobIDsWithPendingCommentRetry(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(advance, wantAdvance) || !slices.Equal(comment, wantComment) {
					t.Fatalf("step %d: from new events advance=%v comment=%v, full search advance=%v comment=%v", step, advance, comment, wantAdvance, wantComment)
				}
				for _, id := range advance {
					if !slices.Contains(before, id) {
						added++
					}
				}
				for _, id := range before {
					if !slices.Contains(advance, id) {
						removed++
					}
				}
				before = advance
			}
			if added == 0 || removed == 0 {
				t.Fatalf("history never moved a candidate both ways: added=%d removed=%d", added, removed)
			}
			if store.fullSearches != 2 {
				t.Fatalf("full searches = %d, want 2 (the first tick, once per kind)", store.fullSearches)
			}
		})
	}
}

// Whenever the cursor cannot be trusted the tick searches everything again.
func TestRetryCandidatesSearchEverythingWhenTheCursorIsNotTrusted(t *testing.T) {
	ctx := context.Background()
	real := daemonWorkerStore(t)
	write := func(job, kind string) {
		if err := real.AddJobEvent(ctx, db.JobEvent{JobID: job, Kind: kind, Message: "m"}); err != nil {
			t.Fatal(err)
		}
	}
	store := &cursorScriptStore{Store: real}
	cache := &jobEventCandidateCache{}
	tick := func() []string {
		cand := newTickCandidates(store)
		cand.events = cache
		ids, err := cand.advanceRetryCandidates(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	write("job-a", "advance_started")
	write("job-b", "advance_started")
	tick()
	write("job-a", "advance_completed")
	store.cursorBack = 2
	if got := tick(); !slices.Equal(got, []string{"job-b"}) || store.fullSearches != 2 {
		t.Fatalf("candidates = %v after %d full searches, want [job-b] after 2", got, store.fullSearches)
	}
}

// #3367: a failed read of new events returns the error instead of silently
// running a full search; the next call retries from the same cursor.
func TestRetryCandidatesReturnErrorWhenNewEventsFail(t *testing.T) {
	ctx := context.Background()
	real := daemonWorkerStore(t)
	write := func(job, kind string) {
		if err := real.AddJobEvent(ctx, db.JobEvent{JobID: job, Kind: kind, Message: "m"}); err != nil {
			t.Fatal(err)
		}
	}
	store := &cursorScriptStore{Store: real}
	cache := &jobEventCandidateCache{}
	tick := func() ([]string, error) {
		cand := newTickCandidates(store)
		cand.events = cache
		return cand.advanceRetryCandidates(ctx)
	}
	write("job-a", "advance_started")
	write("job-b", "advance_started")
	if _, err := tick(); err != nil {
		t.Fatal(err)
	}
	write("job-a", "advance_completed")
	store.failChanges = true
	if _, err := tick(); !errors.Is(err, errCandidateTransient) {
		t.Fatalf("err = %v, want %v", err, errCandidateTransient)
	}
	if store.fullSearches != 1 {
		t.Fatalf("full searches = %d after failed change read, want 1", store.fullSearches)
	}
	store.failChanges = false
	got, err := tick()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"job-b"}) || store.fullSearches != 1 {
		t.Fatalf("candidates = %v after %d full searches, want [job-b] after 1", got, store.fullSearches)
	}
}
