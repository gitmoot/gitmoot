package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// The command and the dispatch choke point together: a prioritized review
// moves ahead of its own repo's queue, first-moved first, while the other
// repo keeps the slots it had.
func TestReviewPrioritizeMovesAReviewAheadWithinItsRepoOnly(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seed := []struct{ id, repo, typ string }{
		{"a1", "owner/a", "review"},
		{"b1", "owner/b", "review"},
		{"a2", "owner/a", "review"},
		{"b2", "owner/b", "review"},
		{"a3", "owner/a", "review"},
		{"ask1", "owner/a", "ask"},
	}
	for _, s := range seed {
		if err := store.CreateJobWithEvent(ctx, db.Job{
			ID: s.id, Agent: "worker", Type: s.typ, State: string(workflow.JobQueued),
			Repo: s.repo, Payload: `{"repo":"` + s.repo + `"}`,
		}, db.JobEvent{Kind: string(workflow.JobQueued), Message: "seed"}); err != nil {
			t.Fatalf("seed %s: %v", s.id, err)
		}
	}
	prioritize := func(id string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := Run([]string{"review", "prioritize", id, "--home", home, "--role", "jarvis"}, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	order := func() string {
		t.Helper()
		pending, err := listPendingQueuedJobs(ctx, defaultJobWorker(store, io.Discard, home), "", "", true)
		if err != nil {
			t.Fatalf("listPendingQueuedJobs: %v", err)
		}
		ids := make([]string, 0, len(pending))
		for _, job := range pending {
			ids = append(ids, job.ID)
		}
		return strings.Join(ids, ",")
	}

	if got, want := order(), "a1,b1,a2,b2,a3,ask1"; got != want {
		t.Fatalf("queue order before any bump = %s, want %s", got, want)
	}
	if code, out, errOut := prioritize("a3"); code != 0 || !strings.Contains(out, "moved review a3 ahead") {
		t.Fatalf("prioritize a3: code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	if code, _, errOut := prioritize("a2"); code != 0 {
		t.Fatalf("prioritize a2: code=%d stderr=%q", code, errOut)
	}
	// Re-bumping a3 keeps its first bump, so it stays ahead of a2.
	if code, out, _ := prioritize("a3"); code != 0 || !strings.Contains(out, "already moved") {
		t.Fatalf("second prioritize a3: code=%d stdout=%q", code, out)
	}
	// owner/b keeps slots 2 and 4; owner/a's bumped jobs fill its earliest slots.
	if got, want := order(), "a3,b1,a2,b2,a1,ask1"; got != want {
		t.Fatalf("queue order after bumps = %s, want %s", got, want)
	}

	events, err := store.ListJobEvents(ctx, "a3")
	if err != nil {
		t.Fatalf("ListJobEvents: %v", err)
	}
	bumps := 0
	for _, event := range events {
		if event.Kind == db.JobPriorityBumpedEvent {
			bumps++
			if !strings.Contains(event.Message, "jarvis") {
				t.Fatalf("bump event %q does not name who moved it", event.Message)
			}
		}
	}
	if bumps != 1 {
		t.Fatalf("a3 has %d priority_bumped events, want 1", bumps)
	}

	if code, _, errOut := prioritize("ask1"); code == 0 || !strings.Contains(errOut, "only queued reviews can be prioritized") || strings.Contains(errOut, "gitmoot run") {
		t.Fatalf("prioritize of a non-review: code=%d stderr=%q, want a refusal naming no run twin", code, errOut)
	}
	if err := store.UpdateJobState(ctx, "a1", string(workflow.JobRunning)); err != nil {
		t.Fatalf("UpdateJobState: %v", err)
	}
	if code, _, errOut := prioritize("a1"); code == 0 || !strings.Contains(errOut, "not queued") {
		t.Fatalf("prioritize of a running review: code=%d stderr=%q, want a refusal", code, errOut)
	}

	// A bump lasts one stay in the queue: a3 claimed and later requeued waits
	// its normal turn again.
	for _, state := range []workflow.JobState{workflow.JobRunning, workflow.JobQueued} {
		if err := store.UpdateJobState(ctx, "a3", string(state)); err != nil {
			t.Fatalf("UpdateJobState a3 %s: %v", state, err)
		}
	}
	if got, want := order(), "b1,a2,b2,a3,ask1"; got != want {
		t.Fatalf("queue order after a3 was requeued = %s, want %s", got, want)
	}

	// A bumped job a later filter holds (here a blocker retry in the future)
	// takes no slot: its repo's eligible job keeps its own queue position.
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	for _, s := range []struct{ id, payload string }{
		{"c1", `{"repo":"owner/c"}`},
		{"c2", `{"repo":"owner/c","blocker_retry_at":"` + future + `"}`},
	} {
		if err := store.CreateJobWithEvent(ctx, db.Job{
			ID: s.id, Agent: "worker", Type: "review", State: string(workflow.JobQueued),
			Repo: "owner/c", Payload: s.payload,
		}, db.JobEvent{Kind: string(workflow.JobQueued), Message: "seed"}); err != nil {
			t.Fatalf("seed %s: %v", s.id, err)
		}
	}
	if code, _, errOut := prioritize("c2"); code != 0 {
		t.Fatalf("prioritize c2: code=%d stderr=%q", code, errOut)
	}
	pending, err := listPendingQueuedJobs(ctx, defaultJobWorker(store, io.Discard, home), "owner/c", "", true)
	if err != nil {
		t.Fatalf("listPendingQueuedJobs: %v", err)
	}
	if len(pending) != 1 || pending[0].ID != "c1" || pending[0].QueueSlotSeq != 0 {
		t.Fatalf("eligible owner/c work = %+v, want c1 alone at its own queue position", pending)
	}
}

// A moved job dispatches at the queue position of the slot it moved into, so
// its repo meets other repos at host-slot arbitration at the same age as
// without the bump.
func TestBumpedJobTakesItsSlotsQueueOrder(t *testing.T) {
	jobs := []db.Job{
		{ID: "b1", Repo: "owner/b", CreatedAt: "2026-12-08 10:00:01", QueueSeq: 1},
		{ID: "a2", Repo: "owner/a", CreatedAt: "2026-12-08 10:00:02", QueueSeq: 2},
		{ID: "b3", Repo: "owner/b", CreatedAt: "2026-12-08 10:00:03", QueueSeq: 3},
	}
	out := orderBumpedFirstWithinRepo(jobs, map[string]time.Time{"b3": time.Unix(1, 0)})
	if out[0].ID != "b3" || out[2].ID != "b1" {
		t.Fatalf("order = %s,%s,%s, want b3 first and b1 last", out[0].ID, out[1].ID, out[2].ID)
	}
	for i := range jobs {
		if jobQueueOrder(out[i]) != jobQueueOrder(jobs[i]) {
			t.Fatalf("slot %d: %s dispatches at %+v, want the slot's %+v", i, out[i].ID, jobQueueOrder(out[i]), jobQueueOrder(jobs[i]))
		}
	}
	if !jobQueueOrder(out[0]).before(jobQueueOrder(jobs[1])) {
		t.Fatalf("bumped repo b lost its age against repo a's a2")
	}
}
