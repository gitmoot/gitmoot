package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const carryTestHead = "1111111111111111111111111111111111111111"

// seedCarrySource saves a succeeded pre-merge review at carryTestHead whose
// verdict holds one P2 finding.
func seedCarrySource(t *testing.T, store *db.Store, id string) {
	t.Helper()
	ctx := context.Background()
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: id, Agent: "audit", Action: "review", Repo: "owner/repo", PullRequest: 12, HeadSHA: carryTestHead})
	payload, err := workflow.ParseJobPayload(mustGetJob(t, store, id).Payload)
	if err != nil {
		t.Fatal(err)
	}
	payload.Result = &workflow.AgentResult{Decision: "changes_requested", Severity: "P2", Summary: "one follow-up",
		TestsRun: []string{"go test ./..."}, Evidence: "executed",
		Findings: []json.RawMessage{json.RawMessage(`{"severity":"P2","title":"retry without backoff","detail":"the loop spins"}`)}}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.TransitionJobStatePayloadWithEvent(ctx, id, string(workflow.JobQueued), string(workflow.JobSucceeded), string(encoded),
		db.JobEvent{JobID: id, Kind: "succeeded", Message: "job succeeded"}); err != nil {
		t.Fatal(err)
	}
}

type refusingAdapter struct{}

func (refusingAdapter) Deliver(context.Context, runtime.Agent, runtime.Job) (runtime.Result, error) {
	return runtime.Result{}, errors.New("a carried review must not start a runtime")
}

func carryTestWorker(t *testing.T, store *db.Store, issues *[]workflow.FollowUpIssue) jobWorker {
	t.Helper()
	worker := defaultJobWorker(store, io.Discard)
	worker.AdapterFactory = func(runtime.Agent, string) (workflow.DeliveryAdapter, error) {
		t.Error("a carried review built a runtime adapter")
		return refusingAdapter{}, nil
	}
	base := worker
	worker.WorkflowFactory = func(checkout string) workflow.Engine {
		engine := base.defaultWorkflowForRunner(checkout, subprocess.ExecRunner{})
		engine.PostMergeFollowUpIssue = func(_ context.Context, issue workflow.FollowUpIssue) (string, error) {
			*issues = append(*issues, issue)
			return "https://example.invalid/issues/1", nil
		}
		return engine
	}
	return worker
}

// #2854: a post-merge review carrying the pre-merge verdict at the same head
// completes with that verdict without starting a runtime, and its findings
// still become post-merge follow-ups, because the merged head is the tree that
// verdict read.
func TestCarriedPostMergeReviewCompletesWithThePreMergeVerdict(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "", []string{"review"}, "owner/repo")
	seedCarrySource(t, store, "pre")
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: "post", Agent: "audit", Action: "review", Repo: "owner/repo", PullRequest: 12,
		HeadSHA: carryTestHead, PostMergeReview: true, ReviewCarriedFrom: "pre", ReviewRequester: "joltra"})
	var issues []workflow.FollowUpIssue
	worker := carryTestWorker(t, store, &issues)
	if err := worker.run(ctx, mustGetJob(t, store, "post")); err != nil {
		t.Fatal(err)
	}
	post := mustGetJob(t, store, "post")
	if post.State != string(workflow.JobSucceeded) {
		t.Fatalf("carried job state = %s, want succeeded", post.State)
	}
	payload, err := workflow.ParseJobPayload(post.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if payload.Result == nil || payload.Result.Decision != "changes_requested" || !strings.Contains(payload.Result.Summary, "Carried from review pre") ||
		len(payload.Result.TestsRun) != 1 {
		t.Fatalf("carried result = %+v, want the pre-merge verdict naming its source", payload.Result)
	}
	if len(issues) != 1 || !strings.Contains(issues[0].Title, "retry without backoff") || !strings.Contains(issues[0].Body, "post") {
		t.Fatalf("post-merge follow-up issues = %+v, want the carried P2 filed once from the carried job", issues)
	}
	events, err := store.ListJobEvents(ctx, "post")
	if err != nil {
		t.Fatal(err)
	}
	carried := false
	for _, event := range events {
		carried = carried || event.Kind == reviewVerdictCarriedEventKind
	}
	if !carried {
		t.Fatalf("events = %+v, want %s", events, reviewVerdictCarriedEventKind)
	}
}

// When the source no longer answers the question (here a newer pre-merge
// review at the head is still running), the worker clears the link and runs
// a real review instead of carrying a verdict that may be replaced.
func TestCarriedPostMergeReviewRunsWhenTheSourceNoLongerQualifies(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "", []string{"review"}, "owner/repo")
	seedCarrySource(t, store, "pre")
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: "pre-again", Agent: "audit", Action: "review", Repo: "owner/repo", PullRequest: 12, HeadSHA: carryTestHead})
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: "post", Agent: "audit", Action: "review", Repo: "owner/repo", PullRequest: 12,
		HeadSHA: carryTestHead, PostMergeReview: true, ReviewCarriedFrom: "pre"})
	job := mustGetJob(t, store, "post")
	payload, err := workflow.ParseJobPayload(job.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var issues []workflow.FollowUpIssue
	_, payload, handled, err := carryTestWorker(t, store, &issues).runCarriedReview(ctx, job, payload)
	if err != nil || handled {
		t.Fatalf("runCarriedReview handled=%v err=%v, want a fall-through to a real review", handled, err)
	}
	stored, err := workflow.ParseJobPayload(mustGetJob(t, store, "post").Payload)
	if err != nil {
		t.Fatal(err)
	}
	if payload.ReviewCarriedFrom != "" || stored.ReviewCarriedFrom != "" {
		t.Fatalf("carry link kept (returned %q, stored %q), want it cleared", payload.ReviewCarriedFrom, stored.ReviewCarriedFrom)
	}
	if mustGetJob(t, store, "post").State != string(workflow.JobQueued) {
		t.Fatal("a refused carry changed the job's state")
	}
}

// The source choice: only a current, executed, non-carried pre-merge verdict
// of the same purpose and part at exactly this head answers a post-merge
// request.
func TestPreMergeVerdictAtHeadPicksOnlyACurrentSource(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "", []string{"review"}, "owner/repo")
	seedCarrySource(t, store, "pre")
	got, err := preMergeVerdictAtHead(ctx, store, "owner/repo", 12, carryTestHead, "", "", false)
	if err != nil || got.ID != "pre" {
		t.Fatalf("source = %q, %v; want pre", got.ID, err)
	}
	for name, call := range map[string]func() (db.Job, error){
		"another head": func() (db.Job, error) {
			return preMergeVerdictAtHead(ctx, store, "owner/repo", 12, strings.Repeat("2", 40), "", "", false)
		},
		"another purpose": func() (db.Job, error) {
			return preMergeVerdictAtHead(ctx, store, "owner/repo", 12, carryTestHead, "security", "", false)
		},
		"one part": func() (db.Job, error) {
			return preMergeVerdictAtHead(ctx, store, "owner/repo", 12, carryTestHead, "", "tests", false)
		},
	} {
		if got, err := call(); err != nil || got.ID != "" {
			t.Fatalf("%s: source = %q, %v; want none", name, got.ID, err)
		}
	}
}
