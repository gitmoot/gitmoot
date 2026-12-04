package cli

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// fairnessAdapter holds every delivered job until the test releases it, so the
// test decides when a host slot frees.
type fairnessAdapter struct {
	mu        sync.Mutex
	release   map[string]chan struct{}
	delivered []string
	released  map[string]bool
	open      bool // every job, delivered or not, returns at once
}

func newFairnessAdapter() *fairnessAdapter {
	return &fairnessAdapter{release: map[string]chan struct{}{}, released: map[string]bool{}}
}

func (a *fairnessAdapter) gate(jobID string) chan struct{} {
	ch, ok := a.release[jobID]
	if !ok {
		ch = make(chan struct{})
		a.release[jobID] = ch
		if a.open {
			close(ch)
		}
	}
	return ch
}

func (a *fairnessAdapter) Name() string { return "fairness-fake" }

func (a *fairnessAdapter) Start(context.Context, runtime.StartRequest) (runtime.StartResult, error) {
	return runtime.StartResult{RuntimeRef: "550e8400-e29b-41d4-a716-446655440000"}, nil
}

func (a *fairnessAdapter) Validate(context.Context, runtime.Agent) error { return nil }

func (a *fairnessAdapter) Deliver(ctx context.Context, _ runtime.Agent, job runtime.Job) (runtime.Result, error) {
	a.mu.Lock()
	a.delivered = append(a.delivered, job.ID)
	ch := a.gate(job.ID)
	a.mu.Unlock()
	select {
	case <-ch:
		return runtime.Result{Raw: poolSchedulerAskResult}, nil
	case <-ctx.Done():
		return runtime.Result{}, ctx.Err()
	}
}

func (a *fairnessAdapter) Health(context.Context, runtime.Agent) error { return nil }

func (a *fairnessAdapter) Capabilities(context.Context) ([]string, error) { return nil, nil }

// releaseOldest lets the oldest delivered, unreleased job finish and returns
// its id ("" when none is held).
func (a *fairnessAdapter) releaseOldest() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, id := range a.delivered {
		if !a.released[id] {
			a.released[id] = true
			close(a.gate(id))
			return id
		}
	}
	return ""
}

func (a *fairnessAdapter) wasDelivered(jobID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Contains(a.delivered, jobID)
}

func (a *fairnessAdapter) releaseAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open = true
	for id, ch := range a.release {
		if !a.released[id] {
			a.released[id] = true
			close(ch)
		}
	}
}

// TestDispatchFairnessAcrossRepos2827 pins #2827: a queued job of a repo late
// in the sweep's (alphabetical) repo order must get a freed host slot while
// earlier repos keep a steady stream of NEWER work queued. Before the fix the
// sweep walked repos in fixed order and the first repo to look took every freed
// slot (in pool mode the live pass of the repo whose job finished took it at
// once), so the late repo's job was declined with "no dispatch slots: limit=0"
// for as long as the stream lasted.
func TestDispatchFairnessAcrossRepos2827(t *testing.T) {
	for _, usePool := range []bool{false, true} {
		name := "Barrier"
		if usePool {
			name = "Pool"
		}
		t.Run(name, func(t *testing.T) {
			if usePool {
				restore := poolRequeryInterval
				poolRequeryInterval = 20 * time.Millisecond
				t.Cleanup(func() { poolRequeryInterval = restore })
			}
			ctx, cancel := context.WithCancel(context.Background())
			store := daemonWorkerStore(t)
			for _, repo := range []string{"owner/repo-a", "owner/repo-b", "owner/repo-c"} {
				seedDaemonWorkerRepo(t, store, repo, t.TempDir())
			}
			seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "unused", []string{"ask"}, "owner/repo-a")
			for _, repo := range []string{"owner/repo-b", "owner/repo-c"} {
				if err := store.AllowAgentRepo(ctx, "audit", repo); err != nil {
					t.Fatalf("AllowAgentRepo: %v", err)
				}
			}
			adapter := newFairnessAdapter()
			worker := poolSchedulerWorker(t, store, adapter, usePool)
			tracker := newInflightJobTracker(ctx)
			locks := &repoCheckoutLocks{}
			const workers = 2
			defer func() {
				adapter.releaseAll()
				cancel()
				tracker.drain(io.Discard, 5*time.Second)
			}()

			base := time.Now().UTC().Add(-time.Minute)
			pr := 0
			enqueue := func(id, repo string, queuedAt time.Time) {
				t.Helper()
				pr++
				enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: id, Agent: "audit", Action: "ask", Repo: repo, Branch: "main", PullRequest: pr, WorktreePath: filepath.Join(t.TempDir(), "wt-"+id)})
				if err := store.ExecForTest(ctx, "UPDATE jobs SET created_at = ? WHERE id = ?", queuedAt.Format("2006-01-02 15:04:05"), id); err != nil {
					t.Fatalf("stamp created_at: %v", err)
				}
			}
			sweep := func() {
				t.Helper()
				if err := runEnabledRepoWorkerTicksTracked(ctx, store, worker, workers, "", io.Discard, time.Now(), locks, tracker); err != nil {
					t.Fatalf("sweep: %v", err)
				}
			}
			waitFor := func(timeout time.Duration, cond func() bool) bool {
				deadline := time.Now().Add(timeout)
				for !cond() {
					if time.Now().After(deadline) {
						return false
					}
					time.Sleep(5 * time.Millisecond)
				}
				return true
			}

			// repo-a fills both host slots.
			enqueue("fair-a-1", "owner/repo-a", base)
			enqueue("fair-a-2", "owner/repo-a", base.Add(time.Second))
			sweep()
			if !waitFor(5*time.Second, func() bool { return adapter.wasDelivered("fair-a-1") && adapter.wasDelivered("fair-a-2") }) {
				t.Fatalf("setup: delivered = %v, want fair-a-1 and fair-a-2 running", deliveredSnapshot(adapter))
			}
			// repo-c's job is now the oldest queued job on the host; repo-a and
			// repo-b each have newer work queued.
			const late = "fair-c-1"
			enqueue(late, "owner/repo-c", base.Add(2*time.Second))
			enqueue("fair-a-3", "owner/repo-a", base.Add(10*time.Second))
			enqueue("fair-b-1", "owner/repo-b", base.Add(10*time.Second))
			sweep()

			dispatched := func() bool { return tracker.inflightJob(late) || adapter.wasDelivered(late) }
			const maxTicks = 3
			for tick := 1; tick <= maxTicks; tick++ {
				var freed string
				if !waitFor(5*time.Second, func() bool { freed = adapter.releaseOldest(); return freed != "" }) {
					t.Fatalf("tick %d: no in-flight job to release", tick)
				}
				if !waitFor(5*time.Second, func() bool { return !tracker.inflightJob(freed) }) {
					t.Fatalf("tick %d: %s still in flight after release", tick, freed)
				}
				// Let a live pool pass refill the freed slot if it is going to.
				waitFor(300*time.Millisecond, func() bool { return tracker.total() == workers })
				// The steady stream: newer work for the earlier repos every tick.
				enqueue(fmt.Sprintf("fair-a-%d", tick+3), "owner/repo-a", base.Add(time.Duration(10+tick)*time.Second))
				enqueue(fmt.Sprintf("fair-b-%d", tick+1), "owner/repo-b", base.Add(time.Duration(10+tick)*time.Second))
				sweep()
				if waitFor(time.Second, dispatched) {
					return
				}
			}
			job, err := store.GetJob(ctx, late)
			state := "<unknown>"
			if err == nil {
				state = job.State
			}
			t.Fatalf("%s (oldest queued job, repo late in sweep order) not dispatched within %d freed host slots; state=%s, delivered=%v", late, maxTicks, state, deliveredSnapshot(adapter))
		})
	}
}

func deliveredSnapshot(a *fairnessAdapter) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.delivered)
}
