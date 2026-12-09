package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #2470. E2B jobs run in a provider sandbox, so they are bounded by
// [remote_exec] cost_max_concurrent, not by --workers. With every host slot
// taken by local work, queued E2B jobs must still be selected and admitted up
// to the remote cap, while further local jobs keep waiting for a host slot.
func TestRemoteLaneAdmitsE2BJobsWhileHostIsFull(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerRepo(t, store, "owner/repo", t.TempDir())
	for _, agent := range []string{"local-a", "local-b", "remote-a", "remote-b", "remote-c", "sandboxd-a"} {
		seedDaemonWorkerAgent(t, store, agent, runtime.ShellRuntime, "unused", []string{"ask", "review"}, "owner/repo")
	}
	remote := "remote"
	enqueue := func(id, agent string, backend *string, provider string) db.Job {
		t.Helper()
		// Review jobs at an exact head get a per-job checkout key, as production
		// E2B reviews do, so the lane split is the only thing under test.
		enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: id, Agent: agent, Action: "review", Repo: "owner/repo", Branch: "main", PullRequest: 1, HeadSHA: "0123456789abcdef0123456789abcdef01234567", ExecBackend: backend, ExecProvider: provider})
		job, err := store.GetJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	pending := []db.Job{
		enqueue("local-1", "local-a", nil, ""),
		enqueue("remote-1", "remote-a", &remote, ""),
		enqueue("local-2", "local-b", nil, ""),
		enqueue("remote-2", "remote-b", &remote, ""),
		enqueue("sandboxd-1", "sandboxd-a", &remote, "sandboxd-linux"),
		enqueue("remote-3", "remote-c", &remote, ""),
	}

	const hostCap = 1
	const repoLimit = 1
	tracker := newInflightJobTracker(ctx)
	defer tracker.drain(io.Discard, 5*time.Second)
	tracker.setRemoteCaps(remoteLanes{"e2b": 2})
	// The host is full: one local job already in flight on another checkout.
	if !tracker.beginWithin(hostCap, 0, "busy-local", queueOrder{}, "owner/other", "repo:owner/other", "") {
		t.Fatal("could not seed the in-flight local job")
	}
	defer tracker.end("busy-local")

	// Budgets come from the same helper the pool and barrier passes use, with
	// the repo's LOCAL remainder.
	local, remoteRoom, laneOn := laneBudgets(repoLimit-tracker.inflightLocal("owner/repo"), hostCap, tracker)
	if local != 0 || remoteRoom["e2b"] != 2 || len(remoteRoom) != 1 || !laneOn {
		t.Fatalf("budgets local=%d remote=%v laneOn=%v, want 0/{e2b:2}/true", local, remoteRoom, laneOn)
	}
	queued, _ := selectRunnableByLane(ctx, store, pending, local, remoteRoom, laneOn, nil, nil)
	var ids []string
	for _, job := range queued {
		ids = append(ids, job.ID)
	}
	if want := []string{"remote-1", "remote-2"}; !slices.Equal(ids, want) {
		t.Fatalf("selected %v with the host full, want the first two E2B jobs %v (sandboxd stays on the host lane)", ids, want)
	}
	for _, job := range queued {
		admitted, onRemote := tracker.beginWithinLane(hostCap, 0, queuedJobRemoteLane(job), job.ID, queueOrder{}, "owner/repo", "", "")
		if !admitted || !onRemote {
			t.Fatalf("remote lane refused %s below its cap (admitted=%v onRemote=%v)", job.ID, admitted, onRemote)
		}
		defer tracker.end(job.ID)
	}
	if admitted, _ := tracker.beginWithinLane(hostCap, 0, "e2b", "remote-3", queueOrder{}, "owner/repo", "", ""); admitted {
		t.Fatal("remote lane admitted a job past cost_max_concurrent")
	}
	if admitted, _ := tracker.beginWithinLane(hostCap, 0, "", "local-1", queueOrder{}, "owner/repo", "", ""); admitted {
		t.Fatal("a local job was admitted past --workers because remote jobs were in flight")
	}
	if got := tracker.total(); got != 1 {
		t.Fatalf("host in-flight total = %d, want 1: E2B jobs must not consume host slots", got)
	}
	// Two remote jobs of owner/repo are in flight, yet the per-repo limit (1)
	// bounds host work only: the repo's local budget is still its full limit.
	if got := tracker.inflightLocal("owner/repo"); got != 0 {
		t.Fatalf("inflightLocal(owner/repo) = %d, want 0 with only remote jobs in flight", got)
	}
	tracker.end("busy-local")
	if local, _, _ := laneBudgets(repoLimit-tracker.inflightLocal("owner/repo"), hostCap, tracker); local != 1 {
		t.Fatalf("local budget = %d with an idle host and only remote jobs in flight, want the repo limit 1", local)
	}

	// An E2B job is never isolation-dispatched onto the host lane.
	for _, job := range pending {
		payload, err := daemonJobPayload(job)
		if err != nil {
			t.Fatal(err)
		}
		if queuedJobRemoteLane(job) != "" && poolIsolationCandidate(job, payload) {
			t.Fatalf("E2B job %s is an isolation candidate; isolation takes a host slot", job.ID)
		}
	}

	// With the lane off (no cost_max_concurrent), E2B jobs share --workers as before.
	tracker.setRemoteCaps(nil)
	if !tracker.beginWithin(hostCap, 0, "busy-local-2", queueOrder{}, "owner/other", "repo:owner/other", "") {
		t.Fatal("could not refill the host")
	}
	defer tracker.end("busy-local-2")
	if admitted, _ := tracker.beginWithinLane(hostCap, 0, "e2b", "remote-3", queueOrder{}, "owner/repo", "", ""); admitted {
		t.Fatal("with the remote lane off an E2B job bypassed the full host cap")
	}
}

// #3048. AnySandbox runs the runtime in a cloud sandbox like E2B, so its jobs
// take its own lane, bounded only by [remote_exec.anysandbox]
// cost_max_concurrent: never a host slot, and never E2B's cap either way.
func TestRemoteLaneAdmitsAnySandboxJobsOnItsOwnCap(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerRepo(t, store, "owner/repo", t.TempDir())
	remote := "remote"
	enqueue := func(id, provider string) db.Job {
		t.Helper()
		seedDaemonWorkerAgent(t, store, "agent-"+id, runtime.ShellRuntime, "unused", []string{"review"}, "owner/repo")
		enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: id, Agent: "agent-" + id, Action: "review", Repo: "owner/repo", Branch: "main", PullRequest: 1, HeadSHA: "0123456789abcdef0123456789abcdef01234567", ExecBackend: &remote, ExecProvider: provider})
		job, err := store.GetJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	pending := []db.Job{
		enqueue("any-1", "anysandbox"),
		enqueue("any-2", "anysandbox"),
		enqueue("any-3", "anysandbox"),
		enqueue("e2b-1", ""),
		enqueue("e2b-2", "e2b"),
	}

	const hostCap = 1
	tracker := newInflightJobTracker(ctx)
	defer tracker.drain(io.Discard, 5*time.Second)
	tracker.setRemoteCaps(remoteLanes{"e2b": 1, "anysandbox": 2})
	if !tracker.beginWithin(hostCap, 0, "busy-local", queueOrder{}, "owner/other", "repo:owner/other", "") {
		t.Fatal("could not seed the in-flight local job")
	}
	defer tracker.end("busy-local")

	local, room, laneOn := laneBudgets(1, hostCap, tracker)
	if local != 0 || room["anysandbox"] != 2 || room["e2b"] != 1 || !laneOn {
		t.Fatalf("budgets local=%d remote=%v laneOn=%v, want 0/{anysandbox:2 e2b:1}/true", local, room, laneOn)
	}
	queued, _ := selectRunnableByLane(ctx, store, pending, local, room, laneOn, nil, nil)
	var ids []string
	for _, job := range queued {
		ids = append(ids, job.ID)
	}
	slices.Sort(ids)
	if want := []string{"any-1", "any-2", "e2b-1"}; !slices.Equal(ids, want) {
		t.Fatalf("selected %v with the host full, want %v: each lane up to its own cap", ids, want)
	}
	for _, job := range queued {
		admitted, onRemote := tracker.beginWithinLane(hostCap, 0, queuedJobRemoteLane(job), job.ID, queueOrder{}, "owner/repo", "", "")
		if !admitted || !onRemote {
			t.Fatalf("remote lane refused %s below its cap (admitted=%v onRemote=%v)", job.ID, admitted, onRemote)
		}
		defer tracker.end(job.ID)
	}
	if admitted, _ := tracker.beginWithinLane(hostCap, 0, "anysandbox", "any-3", queueOrder{}, "owner/repo", "", ""); admitted {
		t.Fatal("AnySandbox lane admitted a job past its cost_max_concurrent")
	}
	if admitted, _ := tracker.beginWithinLane(hostCap, 0, "e2b", "e2b-2", queueOrder{}, "owner/repo", "", ""); admitted {
		t.Fatal("E2B lane admitted a job past its cap while the AnySandbox lane had room")
	}
	if got := tracker.total(); got != 1 {
		t.Fatalf("host in-flight total = %d, want 1: AnySandbox jobs must not consume host slots", got)
	}
	for _, job := range pending {
		payload, err := daemonJobPayload(job)
		if err != nil {
			t.Fatal(err)
		}
		if poolIsolationCandidate(job, payload) {
			t.Fatalf("remote job %s is an isolation candidate; isolation takes a host slot", job.ID)
		}
	}

	// Without an AnySandbox cap its jobs share --workers as before #3048.
	tracker.setRemoteCaps(remoteLanes{"e2b": 1})
	if admitted, _ := tracker.beginWithinLane(hostCap, 0, "anysandbox", "any-3", queueOrder{}, "owner/repo", "", ""); admitted {
		t.Fatal("with the AnySandbox lane off its job bypassed the full host cap")
	}
}

// #2470. The lane cap follows live [remote_exec] cost_max_concurrent and turns
// the lane off when the config cannot be read.
func TestRefreshRemoteLaneCapFollowsConfig(t *testing.T) {
	home := t.TempDir()
	store := daemonWorkerStore(t)
	worker := defaultJobWorker(store, io.Discard, home)
	paths, err := worker.configPaths()
	if err != nil {
		t.Fatal(err)
	}
	tracker := newInflightJobTracker(context.Background())
	defer tracker.drain(io.Discard, time.Second)
	write := func(body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	capsNow := func() remoteLanes { tracker.mu.Lock(); defer tracker.mu.Unlock(); return tracker.remoteCaps }
	key := filepath.Join(home, "anysandbox.key")
	if err := os.WriteFile(key, []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	anySandbox := "[remote_exec.anysandbox]\napi_key_file = \"" + key + "\"\ntemplate = \"omp-review-v2\"\nomp_template = \"omp-review-v2\"\n" +
		"base_url = \"https://anysandbox.example/e2b\"\ndomain = \"anysandbox.example\"\ncost_max_reserved_usd = 12\ncost_per_attempt_usd = 1\ncost_max_concurrent = 10\n"
	write("[remote_exec]\ncost_max_reserved_usd = 90.0\ncost_per_attempt_usd = 4.5\ncost_max_concurrent = 20\n")
	refreshRemoteLaneCap(worker, tracker)
	if got := capsNow(); got["e2b"] != 20 || got["anysandbox"] != 0 {
		t.Fatalf("remote caps = %v, want e2b 20 from config and no AnySandbox lane without its section", got)
	}
	write("[remote_exec]\ncost_max_reserved_usd = 90.0\ncost_per_attempt_usd = 4.5\ncost_max_concurrent = 20\n" + anySandbox)
	refreshRemoteLaneCap(worker, tracker)
	if got := capsNow(); got["e2b"] != 20 || got["anysandbox"] != 10 {
		t.Fatalf("remote caps = %v, want e2b 20 and anysandbox 10 from config", got)
	}
	write("[remote_exec]\ncost_max_concurrent = \"not a number\"\n")
	refreshRemoteLaneCap(worker, tracker)
	if got := capsNow(); got.total() != 0 {
		t.Fatalf("remote caps = %v after an unreadable config, want none (lanes off)", got)
	}
}

// #2470 review (P1). The pool pass reaps jobs (tracker.end) only while it is
// alive. A pass whose queue holds only E2B jobs must therefore stay up until
// those jobs finish, release their tracker registration, and leave the repo
// dispatchable; returning early would wedge the repo (tryBeginPool refuses
// while perRepo > 0) and leak remote-cap slots until restart.
func TestPoolPassStaysAliveUntilRemoteLaneJobsAreReaped(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerRepo(t, store, "owner/repo", t.TempDir())
	seedDaemonWorkerAgent(t, store, "remote-a", runtime.ShellRuntime, "unused", []string{"review"}, "owner/repo")
	seedDaemonWorkerAgent(t, store, "remote-b", runtime.ShellRuntime, "unused", []string{"review"}, "owner/repo")
	remote := "remote"
	for _, job := range []struct{ id, agent string }{{"remote-1", "remote-a"}, {"remote-2", "remote-b"}} {
		enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: job.id, Agent: job.agent, Action: "review", Repo: "owner/repo", Branch: "main", PullRequest: 1, HeadSHA: "0123456789abcdef0123456789abcdef01234567", ExecBackend: &remote})
	}

	release := make(chan struct{})
	started := make(chan string, 2)
	previous := poolJobRunner
	poolJobRunner = func(ctx context.Context, worker jobWorker, job db.Job) error {
		started <- job.ID
		<-release
		return worker.Store.UpdateJobState(context.Background(), job.ID, string(workflow.JobSucceeded))
	}
	t.Cleanup(func() { poolJobRunner = previous })

	worker := poolSchedulerWorker(t, store, &cliWorkerFakeAdapter{output: poolSchedulerAskResult}, true)
	tracker := newInflightJobTracker(ctx)
	defer tracker.drain(io.Discard, 5*time.Second)
	tracker.setRemoteCaps(remoteLanes{"e2b": 2})
	if !tracker.tryBeginPool("owner/repo") {
		t.Fatal("could not begin the pool pass")
	}
	passDone := make(chan error, 1)
	go func() {
		// End the pass BEFORE reporting it done: a deferred endPool ran after
		// the send and raced the tryBeginPool re-check below.
		err := runQueuedJobsForRepoPoolTracked(ctx, worker, 1, 1, "owner/repo", "", tracker)
		tracker.endPool("owner/repo")
		passDone <- err
	}()
	for range 2 {
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("the E2B jobs were not dispatched")
		}
	}
	select {
	case err := <-passDone:
		t.Fatalf("pool pass returned (%v) while E2B jobs were still in flight; nothing would reap them", err)
	case <-time.After(1500 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-passDone:
		if err != nil {
			t.Fatalf("pool pass: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("pool pass did not finish after its E2B jobs completed")
	}
	if n := tracker.inflight("owner/repo"); n != 0 {
		t.Fatalf("tracker still holds %d jobs for the repo after the pass ended", n)
	}
	if !tracker.tryBeginPool("owner/repo") {
		t.Fatal("repo stays wedged: a new pool pass cannot start")
	}
	tracker.endPool("owner/repo")
}
