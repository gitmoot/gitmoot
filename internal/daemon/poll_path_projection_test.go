package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// seedLargeNonReviewJob inserts a non-review job carrying a ~1MB payload — a stand
// in for the real multi-megabyte implement payloads whose per-poll materialization
// #619's ListJobsByType swap avoids. The poll paths must reach the same decision
// they did under ListJobs, without this row's type ever qualifying. The payload is
// a raw JSON blob (never unmarshaled by the poll paths, which skip non-review types
// before decoding), so it does not depend on any JobPayload field.
func seedLargeNonReviewJob(t *testing.T, store *db.Store) {
	t.Helper()
	blob := `{"blob":"` + strings.Repeat("x", 1<<20) + `"}`
	if err := store.CreateJob(context.Background(), db.Job{
		ID:      "implement-huge",
		Agent:   "coder",
		Type:    "implement",
		State:   string(workflow.JobRunning),
		Payload: blob,
	}); err != nil {
		t.Fatalf("CreateJob implement returned error: %v", err)
	}
}

func seedReviewJob(t *testing.T, store *db.Store, repo, id, headSHA string, state workflow.JobState, result *workflow.AgentResult) {
	t.Helper()
	// #2004: see the note in dbtest.SeedGateFixtureAgent - the merge gate now
	// needs a resolvable runtime family for the agents a fixture names.
	dbtest.SeedGateFixtureAgent(t, store, "audit")
	dbtest.SeedGateFixtureAgent(t, store, "lead")
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo,
		Branch:      "task-7",
		PullRequest: 7,
		HeadSHA:     headSHA,
		TaskID:      "task-007",
		TaskTitle:   "Task 7",
		LeadAgent:   "lead",
		Reviewers:   []string{"audit"},
		ReviewRound: id,
		Result:      result,
	})
	if err != nil {
		t.Fatalf("Marshal review payload returned error: %v", err)
	}
	if err := store.CreateJobWithEvent(context.Background(), db.Job{
		ID:      id,
		Agent:   "audit",
		Type:    "review",
		State:   string(state),
		Payload: string(payload),
	}, db.JobEvent{JobID: id, Kind: string(state), Message: "seeded review job"}); err != nil {
		t.Fatalf("CreateJobWithEvent review returned error: %v", err)
	}
}

func reviewPull(headSHA string) github.PullRequest {
	return github.PullRequest{
		Number:           7,
		Title:            "Task 7",
		State:            "open",
		URL:              "https://github.com/gitmoot/gitmoot/pull/7",
		HeadRef:          "task-7",
		HeadRepoFullName: "gitmoot/gitmoot",
		BaseRef:          "main",
		HeadSHA:          headSHA,
	}
}

// countingReviewLister wraps a real *db.Store and counts ListReviewJobsForPullPoll calls
// per pull request, delegating so the query still returns the real rows. It backs
// TestPollOnceFetchesReviewJobsOncePerPullPerPoll's proof that PollOnce's reviewJobsMemo
// fetches each PR's review-job list once per poll, not once per consumer.
type countingReviewLister struct {
	inner *db.Store
	mu    sync.Mutex
	calls map[int64]int
}

func (c *countingReviewLister) ListReviewJobsForPullPoll(ctx context.Context, repo string, pull int64) ([]db.Job, error) {
	c.mu.Lock()
	if c.calls == nil {
		c.calls = map[int64]int{}
	}
	c.calls[pull]++
	c.mu.Unlock()
	return c.inner.ListReviewJobsForPullPoll(ctx, repo, pull)
}

// TestPollOnceFetchesReviewJobsOncePerPullPerPoll pins FIX-F (#620 review), scoped per
// pull request by #3073: PollOnce fetches each open PR's review-job list AT MOST ONCE
// per poll and shares it across that PR's review-job consumers. A regression that
// dropped the per-poll memo fires the counting lister once per consumer and trips the
// assert.
func TestPollOnceFetchesReviewJobsOncePerPullPerPoll(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}

	// Three open PRs, each already stored with a matching head, so pullRequestChanged
	// takes the unchanged-head path that inspects the review-job list for staleness on
	// EVERY PR — exactly the per-PR fetch the memo collapses to one.
	var pulls []github.PullRequest
	for i := int64(1); i <= 3; i++ {
		pull := github.PullRequest{
			Number: i, Title: fmt.Sprintf("Task %d", i), State: "open",
			URL:     fmt.Sprintf("https://github.com/gitmoot/gitmoot/pull/%d", i),
			HeadRef: fmt.Sprintf("task-%d", i), BaseRef: "main", HeadSHA: fmt.Sprintf("head-%d", i),
		}
		pulls = append(pulls, pull)
		if err := store.UpsertPullRequest(ctx, db.PullRequest{
			RepoFullName: repo.FullName(), Number: pull.Number, HeadBranch: pull.HeadRef,
			BaseBranch: pull.BaseRef, HeadSHA: pull.HeadSHA, State: "open",
		}); err != nil {
			t.Fatalf("UpsertPullRequest(%d) returned error: %v", i, err)
		}
	}
	// A large non-review job the memo must never materialize, plus one review job that
	// matches none of the PRs (keeps the list non-empty without changing any routing).
	seedLargeNonReviewJob(t, store)
	seedReviewJob(t, store, repo.FullName(), "review-unrelated", "other-head", workflow.JobQueued, nil)

	counter := &countingReviewLister{inner: store}
	realNewReviewJobsMemo := newReviewJobsMemo
	newReviewJobsMemo = func(_ reviewJobLister, repo string) *reviewJobsMemo { return realNewReviewJobsMemo(counter, repo) }
	defer func() { newReviewJobsMemo = realNewReviewJobsMemo }()

	// seedReviewJob binds its job to PR 7, which is not among the three open PRs above.
	// The closed-PR sweep revalidates such a candidate against the forge before acting
	// (#1673), so this world must state #7's current state rather than leave it
	// undeclared - an undeclared PR is indistinguishable from a forge failure, and the
	// sweep correctly refuses to terminalize work it cannot prove is dead.
	client := &fakeGitHub{
		pulls:         pulls,
		pullsByNumber: map[int64]github.PullRequest{7: {Number: 7, State: "closed", HeadRef: "other-head", BaseRef: "main"}},
	}
	if err := (Daemon{Repo: repo, Store: store, GitHub: client}).PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce returned error: %v", err)
	}
	want := map[int64]int{}
	for _, pull := range pulls {
		want[pull.Number] = 1
	}
	counter.mu.Lock()
	defer counter.mu.Unlock()
	if !reflect.DeepEqual(counter.calls, want) {
		t.Fatalf("ListReviewJobsForPullPoll calls per PR = %v, want %v (memoized once per PR per poll)", counter.calls, want)
	}
}

// TestSupersedeStaleReviewJobsSkipsLargeNonReviewPayload proves the #619 projection
// swap did not change supersession behavior: a stale-head review job is still
// superseded even with a large non-review payload present that ListJobsByType now
// skips reading.
func TestSupersedeStaleReviewJobsSkipsLargeNonReviewPayload(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	seedLargeNonReviewJob(t, store)
	seedReviewJob(t, store, repo.FullName(), "review-stale", "old-head", workflow.JobQueued, nil)

	d := Daemon{Repo: repo, Store: store, Workflow: &workflow.Engine{Store: store}}
	if err := d.supersedeStaleReviewJobs(ctx, reviewPull("new-head"), nil); err != nil {
		t.Fatalf("supersedeStaleReviewJobs returned error: %v", err)
	}

	review, err := store.GetJob(ctx, "review-stale")
	if err != nil {
		t.Fatalf("GetJob review returned error: %v", err)
	}
	if review.State != string(workflow.JobCancelled) {
		t.Fatalf("stale review state = %q, want cancelled (superseded)", review.State)
	}
	events, err := store.ListJobEvents(ctx, "review-stale")
	if err != nil {
		t.Fatalf("ListJobEvents returned error: %v", err)
	}
	found := false
	for _, e := range events {
		if e.Kind == workflow.JobEventSupersededStaleHead {
			found = true
		}
	}
	if !found {
		t.Fatalf("stale review missing superseded_stale_head event: %+v", events)
	}
	// The large non-review job must be untouched.
	implement, err := store.GetJob(ctx, "implement-huge")
	if err != nil {
		t.Fatalf("GetJob implement returned error: %v", err)
	}
	if implement.State != string(workflow.JobRunning) {
		t.Fatalf("implement job state = %q, want running (untouched)", implement.State)
	}
}

func TestSupersedeStaleReviewJobsIncludesDeliberateReviewRoots(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo.FullName(),
		Branch:      "task-7",
		PullRequest: 7,
		HeadSHA:     "old-head",
		TaskID:      "task-007",
	})
	if err != nil {
		t.Fatalf("Marshal review payload returned error: %v", err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID:      "deliberate-review-stale",
		Agent:   "audit",
		Type:    "review",
		State:   string(workflow.JobQueued),
		Payload: string(payload),
	}, db.JobEvent{JobID: "deliberate-review-stale", Kind: string(workflow.JobQueued)}); err != nil {
		t.Fatalf("CreateJobWithEvent returned error: %v", err)
	}

	d := Daemon{Repo: repo, Store: store, Workflow: &workflow.Engine{Store: store}}
	if err := d.supersedeStaleReviewJobs(ctx, reviewPull("new-head"), nil); err != nil {
		t.Fatalf("supersedeStaleReviewJobs returned error: %v", err)
	}
	job, err := store.GetJob(ctx, "deliberate-review-stale")
	if err != nil {
		t.Fatalf("GetJob returned error: %v", err)
	}
	if job.State != string(workflow.JobCancelled) {
		t.Fatalf("stale deliberate review state = %q, want cancelled", job.State)
	}
}

// TestPullRequestWorkflowRoutingStaleAmongLargeNonReviewPayload proves routing's
// stale detection is unchanged by the projection swap.
func TestPullRequestWorkflowRoutingStaleAmongLargeNonReviewPayload(t *testing.T) {
	ctx := context.Background()
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}

	t.Run("stale head routes stale", func(t *testing.T) {
		store := testStore(t)
		seedLargeNonReviewJob(t, store)
		seedReviewJob(t, store, repo.FullName(), "review-stale", "old-head", workflow.JobQueued, nil)
		d := Daemon{Repo: repo, Store: store, Workflow: &workflow.Engine{Store: store}}
		routing, err := d.pullRequestWorkflowRouting(ctx, reviewPull("new-head"), nil)
		if err != nil {
			t.Fatalf("pullRequestWorkflowRouting returned error: %v", err)
		}
		if !routing.stale {
			t.Fatalf("routing.stale = false, want true for a stale-head review")
		}
	})

	t.Run("current head routes not stale", func(t *testing.T) {
		store := testStore(t)
		seedLargeNonReviewJob(t, store)
		seedReviewJob(t, store, repo.FullName(), "review-current", "cur-head", workflow.JobQueued, nil)
		d := Daemon{Repo: repo, Store: store, Workflow: &workflow.Engine{Store: store}}
		routing, err := d.pullRequestWorkflowRouting(ctx, reviewPull("cur-head"), nil)
		if err != nil {
			t.Fatalf("pullRequestWorkflowRouting returned error: %v", err)
		}
		if routing.stale {
			t.Fatalf("routing.stale = true, want false when the review matches the current head")
		}
	})
}

// seedRoutingReviewJob inserts a review job bound to PR number at headSHA.
func seedRoutingReviewJob(t *testing.T, store *db.Store, repo string, number int, id, headSHA string) {
	t.Helper()
	payload, err := json.Marshal(workflow.JobPayload{
		Repo:        repo,
		Branch:      fmt.Sprintf("task-%d", number),
		PullRequest: number,
		HeadSHA:     headSHA,
		TaskID:      fmt.Sprintf("task-%03d", number),
		LeadAgent:   "lead",
		Reviewers:   []string{"audit"},
		ReviewRound: id,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateJobWithEvent(context.Background(), db.Job{
		ID: id, Agent: "audit", Type: "review", State: string(workflow.JobQueued), Payload: string(payload),
	}, db.JobEvent{JobID: id, Kind: string(workflow.JobQueued), Message: "seeded review job"}); err != nil {
		t.Fatal(err)
	}
}

func routingPull(number int64, headSHA string) github.PullRequest {
	return github.PullRequest{
		Number: number, State: "open", HeadRef: fmt.Sprintf("task-%d", number), BaseRef: "main", HeadSHA: headSHA,
	}
}

// One poll's review consumers must decode each review payload ONCE per PR, not
// once per consumer (#2530, #3194). Both pullRequestWorkflowRouting and
// supersedeStaleReviewJobs inspect a PR's review jobs during the same poll.
//
// Observed as allocations because a decode is nothing else a test can see:
// after the first consumer warms the poll's memo for a PR, a second consumer
// on that same PR must allocate far less than one object per review job.
// Re-decoding allocates many per job and fails by orders of magnitude, not by
// noise.
func TestPollReviewConsumersDecodeEachPayloadOncePerPoll(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	const reviewJobs = 200
	pull := routingPull(2, "head-2")
	for i := range reviewJobs {
		// Seeded on the measured PR at its current head so every job is in
		// scope and nothing is superseded.
		seedRoutingReviewJob(t, store, repo.FullName(), int(pull.Number), fmt.Sprintf("review-%03d", i), pull.HeadSHA)
	}
	d := Daemon{Repo: repo, Store: store, Workflow: &workflow.Engine{Store: store}}
	// Confirm the unmemoized path actually decodes the seeded jobs so the
	// warmed assertion below cannot pass vacuously.
	unwarmed := testing.AllocsPerRun(1, func() {
		if _, err := d.pullRequestWorkflowRouting(ctx, pull, nil); err != nil {
			t.Fatal(err)
		}
	})
	if unwarmed < reviewJobs {
		t.Fatalf("unwarmed routing allocated only %.0f objects over %d review jobs; test setup is vacuous", unwarmed, reviewJobs)
	}
	memo := newReviewJobsMemo(store, repo.FullName())
	if _, err := d.pullRequestWorkflowRouting(ctx, pull, memo); err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(5, func() {
		if _, err := d.pullRequestWorkflowRouting(ctx, pull, memo); err != nil {
			t.Fatal(err)
		}
		if err := d.supersedeStaleReviewJobs(ctx, pull, memo); err != nil {
			t.Fatal(err)
		}
	})
	if allocs >= reviewJobs {
		t.Fatalf("a warmed poll allocated %.0f objects across review consumers over %d review jobs: payloads are re-decoded per consumer", allocs, reviewJobs)
	}
}

// Sharing decoded payloads across a poll must not change any PR's routing: each PR
// routed through one shared memo gets the answer it gets from a fresh fetch, and a
// malformed payload fails every consumer that reaches it, not just the first.
func TestPullRequestWorkflowRoutingSharedMemoMatchesFreshFetch(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	seedRoutingReviewJob(t, store, repo.FullName(), 1, "review-1-old", "old-1")
	seedRoutingReviewJob(t, store, repo.FullName(), 2, "review-2-old", "old-2")
	seedRoutingReviewJob(t, store, repo.FullName(), 2, "review-2-cur", "cur-2")
	d := Daemon{Repo: repo, Store: store, Workflow: &workflow.Engine{Store: store}}
	pulls := []struct {
		pull  github.PullRequest
		stale bool
	}{
		{routingPull(1, "new-1"), true},  // only an old-head review exists
		{routingPull(2, "cur-2"), false}, // a review at this head exists
		{routingPull(3, "cur-3"), false}, // no review targets it
		{routingPull(1, "new-1"), true},  // repeated: the cached decode answers the same
	}
	memo := newReviewJobsMemo(store, repo.FullName())
	for _, test := range pulls {
		fresh, err := d.pullRequestWorkflowRouting(ctx, test.pull, nil)
		if err != nil {
			t.Fatal(err)
		}
		shared, err := d.pullRequestWorkflowRouting(ctx, test.pull, memo)
		if err != nil {
			t.Fatal(err)
		}
		if shared != fresh || shared.stale != test.stale {
			t.Fatalf("PR #%d at %s routed %+v through the shared memo, %+v from a fresh fetch; want stale=%v",
				test.pull.Number, test.pull.HeadSHA, shared, fresh, test.stale)
		}
	}

	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID: "review-malformed", Agent: "audit", Type: "review", State: string(workflow.JobQueued), Payload: "{not json",
	}, db.JobEvent{JobID: "review-malformed", Kind: string(workflow.JobQueued), Message: "seeded"}); err != nil {
		t.Fatal(err)
	}
	broken := newReviewJobsMemo(store, repo.FullName())
	for attempt := range 2 {
		if _, err := d.pullRequestWorkflowRouting(ctx, routingPull(3, "cur-3"), broken); err == nil || !strings.Contains(err.Error(), `parse job payload "review-malformed"`) {
			t.Fatalf("attempt %d: routing over a malformed payload returned %v, want its parse error", attempt, err)
		}
	}
}

// TestReconcileReviewingPullRequestAdvancesAmongLargeNonReviewPayload proves the
// reconcile advance decision is unchanged by the projection swap: an approved
// current-head review still advances the reviewing task to ready_to_merge with the
// large non-review payload present.
func TestReconcileReviewingPullRequestAdvancesAmongLargeNonReviewPayload(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name: "lead", Role: "lead", Runtime: "codex", RuntimeRef: "last",
		RepoScope: repo.FullName(), Capabilities: []string{"implement"},
		AutonomyPolicy: "workspace-write", HealthStatus: "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent lead returned error: %v", err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{
		Name: "audit", Role: "reviewer", Runtime: "codex", RuntimeRef: "last",
		RepoScope: repo.FullName(), Capabilities: []string{"review"},
		AutonomyPolicy: "auto", HealthStatus: "ok",
	}); err != nil {
		t.Fatalf("UpsertAgent audit returned error: %v", err)
	}
	if err := store.UpsertTask(ctx, db.Task{
		ID: "task-007", RepoFullName: repo.FullName(), GoalID: "goal-1",
		Title: "Task 7", State: string(workflow.TaskReviewing), Branch: "task-7",
	}); err != nil {
		t.Fatalf("UpsertTask returned error: %v", err)
	}
	seedLargeNonReviewJob(t, store)
	seedReviewJob(t, store, repo.FullName(), "review-audit-task-007-review-1", "abc123", workflow.JobSucceeded, &workflow.AgentResult{Decision: "approved", Summary: "approved", TestsRun: []string{"go test ./... -> ok"}})
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo.FullName(), Number: 7, HeadBranch: "task-7",
		BaseBranch: "main", HeadSHA: "abc123", State: "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest returned error: %v", err)
	}

	gate := &fakeWorkflowMergeGate{decision: workflow.MergeDecision{Ready: true}}
	engine := workflow.Engine{Store: store, MergeGate: gate}
	resolvedJobID := ""
	d := Daemon{
		Repo: repo, Store: store, Workflow: &engine,
		WorkflowForJob: func(_ context.Context, job db.Job) (*workflow.Engine, error) {
			resolvedJobID = job.ID
			return &engine, nil
		},
	}

	if err := d.reconcileReviewingPullRequest(ctx, reviewPull("abc123"), nil); err != nil {
		t.Fatalf("reconcileReviewingPullRequest returned error: %v", err)
	}
	task, err := store.GetTask(ctx, "task-007")
	if err != nil {
		t.Fatalf("GetTask returned error: %v", err)
	}
	if task.State != string(workflow.TaskReadyToMerge) {
		t.Fatalf("task state = %q, want ready_to_merge (review advanced despite large non-review payload)", task.State)
	}
	if resolvedJobID != "review-audit-task-007-review-1" {
		t.Fatalf("workflow resolved for job %q, want completed review job", resolvedJobID)
	}
	if len(gate.requests) != 1 || gate.requests[0].HeadSHA != "abc123" {
		t.Fatalf("merge gate requests = %+v, want one for head abc123", gate.requests)
	}
}
