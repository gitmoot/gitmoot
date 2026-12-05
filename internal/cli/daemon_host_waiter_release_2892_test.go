package cli

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// releaseFixture2892 is a one-slot host held by repo-c's "busy" job, with
// repo-b's fair-b-1 queued before repo-a's fair-a-1. Neither test here runs
// in parallel: hostWaiterNamingHook is package state.
type releaseFixture2892 struct {
	tracker *inflightJobTracker
	b1      db.Job
	a1      queueOrder
}

func newReleaseFixture2892(t *testing.T) releaseFixture2892 {
	t.Helper()
	tracker := newInflightJobTracker(context.Background())
	tracker.setDispatchLimits(1, nil)
	t.Cleanup(func() { tracker.drain(io.Discard, time.Second) })
	if !tracker.beginWithin(1, 0, "busy", queueOrder{}, "owner/repo-c", "", "") {
		t.Fatal("setup: could not fill the host")
	}
	return releaseFixture2892{
		tracker: tracker,
		b1:      db.Job{ID: "fair-b-1", CreatedAt: "2026-01-01 00:00:01", QueueSeq: 1},
		a1:      queueOrder{createdAt: "2026-01-01 00:00:02", seq: 2},
	}
}

// waiterStanding reports repo-b's live waiter, "" when it keeps no slot.
func (f releaseFixture2892) waiterStanding() string {
	f.tracker.mu.Lock()
	defer f.tracker.mu.Unlock()
	waiter, ok := f.tracker.hostWaiters["owner/repo-b"]
	if !ok || waiter.seen.IsZero() {
		return ""
	}
	return waiter.jobID
}

// youngerTakesSlot reports whether repo-a's younger fair-a-1 is admitted to
// the host slot, releasing it again when it is.
func (f releaseFixture2892) youngerTakesSlot() bool {
	if !f.tracker.beginWithin(1, 0, "fair-a-1", f.a1, "owner/repo-a", "", "") {
		return false
	}
	f.tracker.end("fair-a-1")
	return true
}

func setNamingHook2892(t *testing.T, hook func(repo, jobID string)) {
	t.Helper()
	restore := hostWaiterNamingHook
	hostWaiterNamingHook = hook
	t.Cleanup(func() { hostWaiterNamingHook = restore })
}

// TestWaiterKeptWhenItsSlotFreesMidScan2892: discovery judges the host full,
// and repo-c's job ends while discovery reads the queue. The freed slot is
// fair-b-1's, the oldest waiting, not repo-a's younger job's. Before #2892
// the naming re-check found the slot free and cleared the waiter, and the
// next pass to look took it. A later look with no release since, finding
// the slot still free (fair-b-1 never started, e.g. memory admission refused
// it), clears the waiter as before.
func TestWaiterKeptWhenItsSlotFreesMidScan2892(t *testing.T) {
	f := newReleaseFixture2892(t)
	setNamingHook2892(t, func(repo, jobID string) {
		if jobID == f.b1.ID {
			f.tracker.end("busy")
		}
	})

	noteHostSlotWaiter(context.Background(), nil, f.tracker, 1, "owner/repo-b", 1, false, nil, []db.Job{f.b1}, nil, nil)

	if got := f.waiterStanding(); got != f.b1.ID {
		t.Fatalf("repo-b waiter after a mid-scan release = %q, want %q", got, f.b1.ID)
	}
	if f.youngerTakesSlot() {
		t.Fatal("younger fair-a-1 took the slot freed mid-scan for fair-b-1")
	}

	hostWaiterNamingHook = nil
	noteHostSlotWaiter(context.Background(), nil, f.tracker, 1, "owner/repo-b", 1, false, nil, []db.Job{f.b1}, nil, nil)
	if got := f.waiterStanding(); got != "" {
		t.Fatalf("repo-b waiter %q still keeps a slot that stayed free with no release since", got)
	}
	if !f.youngerTakesSlot() {
		t.Fatal("fair-a-1 could not take the slot after repo-b's waiter cleared")
	}
}

// TestStarvedPassWaiterKeptWhenSlotFreesBeforeGate2892: a pool pass marks the
// release count before the budget read that finds no host slot, and the slot
// frees before discovery's own host check. That check alone sees a free slot;
// with the pass's mark it knows the slot freed after the pass judged the host
// full, so fair-b-1 is named instead of cleared.
func TestStarvedPassWaiterKeptWhenSlotFreesBeforeGate2892(t *testing.T) {
	f := newReleaseFixture2892(t)
	mark := f.tracker.hostFullMark()
	f.tracker.end("busy")

	noteHostSlotWaiter(context.Background(), nil, f.tracker, 1, "owner/repo-b", 1, false, nil, []db.Job{f.b1}, &mark, nil)

	if got := f.waiterStanding(); got != f.b1.ID {
		t.Fatalf("repo-b waiter after a release past the pass's mark = %q, want %q", got, f.b1.ID)
	}
	if f.youngerTakesSlot() {
		t.Fatal("younger fair-a-1 took the slot freed after repo-b's pass judged the host full")
	}
}

// TestWaiterClearedWhenSlotFreesWithoutRelease2892 guards the other side: a
// slot that frees mid-scan because an older waiter of repo-d stopped keeping
// it, with no job released, was free for a reason other than a release
// racing the scan, and clearing keeps it from idling. The epoch must not turn
// every free slot into a kept one.
func TestWaiterClearedWhenSlotFreesWithoutRelease2892(t *testing.T) {
	f := newReleaseFixture2892(t)
	f.tracker.setDispatchLimits(2, nil)
	if !f.tracker.beginWithin(2, 0, "busy-2", queueOrder{}, "owner/repo-c", "", "") {
		t.Fatal("setup: could not fill the second host slot")
	}
	d0 := hostSlotWaiter{jobID: "fair-d-0", order: queueOrder{createdAt: "2026-01-01 00:00:00"}}
	f.tracker.noteHostWaiter("owner/repo-d", 2, &d0)
	f.tracker.end("busy-2")
	f.tracker.mu.Lock()
	keeps := !f.tracker.hostSlotFreeLocked(2, "owner/repo-b", nil, time.Now())
	f.tracker.mu.Unlock()
	if !keeps {
		t.Fatal("setup: repo-d's older waiter does not keep the second slot")
	}
	ran := false
	setNamingHook2892(t, func(repo, jobID string) {
		if jobID == f.b1.ID {
			ran = true
			f.tracker.dropHostWaiter("owner/repo-d")
		}
	})

	noteHostSlotWaiter(context.Background(), nil, f.tracker, 2, "owner/repo-b", 2, false, nil, []db.Job{f.b1}, nil, nil)

	if !ran {
		t.Fatal("setup: discovery judged the host free and never reached naming")
	}
	if got := f.waiterStanding(); got != "" {
		t.Fatalf("repo-b waiter %q keeps a slot freed by a dropped waiter, not a release", got)
	}
}

// TestFinishedStartedJobKeepsNoSlot2892 (#2895 review): repo-b's pass starts
// fair-b-1, which fills the host, and the host is judged full; fair-b-1 then
// finishes before discovery scans the pass's queue list, where it still
// sits. Its own release must not let it keep the slot it just freed: the
// pass excludes the jobs it started, and repo-a's job takes the slot. The
// explicit mark lands the judgement before the release, as the post-dispatch
// gate's own observation would.
func TestFinishedStartedJobKeepsNoSlot2892(t *testing.T) {
	f := newReleaseFixture2892(t)
	f.tracker.end("busy")
	if !f.tracker.beginWithin(1, 0, f.b1.ID, jobQueueOrder(f.b1), "owner/repo-b", "", "") {
		t.Fatal("setup: repo-b could not start fair-b-1")
	}
	mark := f.tracker.hostFullMark()
	f.tracker.end(f.b1.ID)

	noteHostSlotWaiter(context.Background(), nil, f.tracker, 1, "owner/repo-b", 1, false, nil, []db.Job{f.b1}, &mark, map[string]bool{f.b1.ID: true})

	if got := f.waiterStanding(); got != "" {
		t.Fatalf("repo-b waiter %q keeps the slot its own finished job freed", got)
	}
	if !f.youngerTakesSlot() {
		t.Fatal("repo-a could not take the slot fair-b-1 freed")
	}
}

// TestReviewHeldByStartedHeadKeepsNoSlot2892 (#2895 review): repo-b's pass
// starts a review of PR 7 at one head, filling the host; its queue list also
// holds a review of PR 7 at another head, which admission refuses while the
// first runs (#2726). If a slot frees mid-scan, discovery must not name that
// second head: it cannot start, so the slot would idle while repo-a's job
// waits.
func TestReviewHeldByStartedHeadKeepsNoSlot2892(t *testing.T) {
	f := newReleaseFixture2892(t)
	f.tracker.setDispatchLimits(2, nil)
	review := func(id, head string, seq int64) db.Job {
		t.Helper()
		payload, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo-b", PullRequest: 7, HeadSHA: head})
		if err != nil {
			t.Fatal(err)
		}
		return db.Job{ID: id, Type: "review", Payload: string(payload), CreatedAt: "2026-01-01 00:00:01", QueueSeq: seq}
	}
	b1 := review("review-b-1", "1111111111111111111111111111111111111111", 1)
	b2 := review("review-b-2", "2222222222222222222222222222222222222222", 3)
	if !f.tracker.beginWithin(2, 0, b1.ID, jobQueueOrder(b1), "owner/repo-b", "job:"+b1.ID, "") {
		t.Fatal("setup: repo-b could not start the first review")
	}
	setNamingHook2892(t, func(repo, jobID string) {
		if jobID == b2.ID {
			f.tracker.end("busy")
		}
	})

	noteHostSlotWaiter(context.Background(), nil, f.tracker, 2, "owner/repo-b", 2, false, nil, []db.Job{b1, b2}, nil, map[string]bool{b1.ID: true})
	f.tracker.end("busy")

	if got := f.waiterStanding(); got != "" {
		t.Fatalf("repo-b waiter %q keeps a slot for a review its own running head holds back", got)
	}
	if !f.tracker.beginWithin(2, 0, "fair-a-1", f.a1, "owner/repo-a", "", "") {
		t.Fatal("repo-a could not take the slot freed while repo-b's held review was named")
	}
}
