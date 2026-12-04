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
// executed verdict holds one P2 finding; edit adjusts the stored payload.
func seedCarrySource(t *testing.T, store *db.Store, id string, edit func(*workflow.JobPayload)) {
	t.Helper()
	ctx := context.Background()
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: id, Agent: "audit", Action: "review", Repo: "owner/repo", PullRequest: 12, HeadSHA: carryTestHead})
	payload, err := workflow.ParseJobPayload(mustGetJob(t, store, id).Payload)
	if err != nil {
		t.Fatal(err)
	}
	payload.Result = &workflow.AgentResult{Decision: "changes_requested", Severity: "P2", Summary: "one follow-up",
		TestsRun: []string{"go test ./..."}, Evidence: workflow.EvidenceExecuted,
		Findings: []json.RawMessage{json.RawMessage(`{"severity":"P2","title":"retry without backoff","detail":"the loop spins"}`)}}
	if edit != nil {
		edit(&payload)
	}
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

func carryTestEvents(t *testing.T, store *db.Store, jobID string) map[string]string {
	t.Helper()
	events, err := store.ListJobEvents(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, event := range events {
		kinds[event.Kind] = event.Message
	}
	return kinds
}

// #2854: a post-merge review carrying the pre-merge verdict at the same head
// completes with that verdict without starting a runtime, and its findings
// still become post-merge follow-ups, because the merged head is the tree that
// verdict read. The stored result is settled as the engine's record, so an
// agent-only parser restriction cannot fail it, and the verdict's author need
// no longer be an eligible reviewer.
func TestCarriedPostMergeReviewCompletesWithThePreMergeVerdict(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "", []string{"review"}, "owner/repo")
	seedCarrySource(t, store, "pre", nil)
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: "post", Agent: "audit", Action: "review", Repo: "owner/repo", PullRequest: 12,
		HeadSHA: carryTestHead, PostMergeReview: true, ReviewCarriedFrom: "pre", ReviewRequester: "joltra"})
	if removed, err := store.RemoveAgent(ctx, "audit"); err != nil || !removed {
		t.Fatalf("RemoveAgent(audit) = %v, %v", removed, err)
	}
	var issues []workflow.FollowUpIssue
	if err := carryTestWorker(t, store, &issues).run(ctx, mustGetJob(t, store, "post")); err != nil {
		t.Fatal(err)
	}
	post := mustGetJob(t, store, "post")
	if post.State != string(workflow.JobSucceeded) {
		t.Fatalf("carried job state = %s (events %v), want succeeded", post.State, carryTestEvents(t, store, "post"))
	}
	payload, err := workflow.ParseJobPayload(post.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if payload.Result == nil || payload.Result.Decision != "changes_requested" || !strings.Contains(payload.Result.Summary, "Carried from review pre") ||
		len(payload.Result.TestsRun) != 1 || payload.Result.Evidence != workflow.EvidenceExecuted {
		t.Fatalf("carried result = %+v, want the pre-merge verdict naming its source", payload.Result)
	}
	if len(issues) != 1 || !strings.Contains(issues[0].Title, "retry without backoff") || !strings.Contains(issues[0].Body, "post") {
		t.Fatalf("post-merge follow-up issues = %+v, want the carried P2 filed once from the carried job", issues)
	}
	if _, ok := carryTestEvents(t, store, "post")[reviewVerdictCarriedEventKind]; !ok {
		t.Fatalf("events = %v, want %s", carryTestEvents(t, store, "post"), reviewVerdictCarriedEventKind)
	}
}

// When the source no longer answers the question (here a newer pre-merge
// review at the head is still running), the carried job fails with the reason
// instead of carrying a verdict that may be replaced, and starts nothing: it
// skipped the preparation a real review needs, so the requester asks again.
func TestCarriedPostMergeReviewFailsWhenTheSourceNoLongerQualifies(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "", []string{"review"}, "owner/repo")
	seedCarrySource(t, store, "pre", nil)
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: "pre-again", Agent: "audit", Action: "review", Repo: "owner/repo", PullRequest: 12, HeadSHA: carryTestHead})
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{ID: "post", Agent: "audit", Action: "review", Repo: "owner/repo", PullRequest: 12,
		HeadSHA: carryTestHead, PostMergeReview: true, ReviewCarriedFrom: "pre"})
	var issues []workflow.FollowUpIssue
	if err := carryTestWorker(t, store, &issues).run(ctx, mustGetJob(t, store, "post")); err != nil {
		t.Fatal(err)
	}
	if state := mustGetJob(t, store, "post").State; state != string(workflow.JobFailed) {
		t.Fatalf("carried job state = %s, want failed", state)
	}
	if message := carryTestEvents(t, store, "post")[reviewVerdictCarryRefusedEventKind]; !strings.Contains(message, "request the post-merge review again") {
		t.Fatalf("refusal event = %q, want the reason and the remedy", message)
	}
	if len(issues) != 0 {
		t.Fatalf("a refused carry filed follow-ups: %+v", issues)
	}
}

// The source choice: only a current, executed, round-cap-free, non-carried
// pre-merge verdict of the same purpose and part at exactly this head answers
// a post-merge request.
func TestPreMergeVerdictAtHeadPicksOnlyACarryableSource(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "", []string{"review"}, "owner/repo")
	seedCarrySource(t, store, "pre", nil)
	if got, err := preMergeVerdictAtHead(ctx, store, "owner/repo", 12, carryTestHead, "", ""); err != nil || got.ID != "pre" {
		t.Fatalf("source = %q, %v; want pre", got.ID, err)
	}
	for name, call := range map[string]func() (db.Job, error){
		"another head": func() (db.Job, error) {
			return preMergeVerdictAtHead(ctx, store, "owner/repo", 12, strings.Repeat("2", 40), "", "")
		},
		"another purpose": func() (db.Job, error) {
			return preMergeVerdictAtHead(ctx, store, "owner/repo", 12, carryTestHead, "security", "")
		},
		"one part": func() (db.Job, error) {
			return preMergeVerdictAtHead(ctx, store, "owner/repo", 12, carryTestHead, "", "tests")
		},
	} {
		if got, err := call(); err != nil || got.ID != "" {
			t.Fatalf("%s: source = %q, %v; want none", name, got.ID, err)
		}
	}
	for name, edit := range map[string]func(*workflow.JobPayload){
		"static-only evidence": func(p *workflow.JobPayload) { p.Result.Evidence = workflow.EvidenceStaticOnly },
		"no-execution seat":    func(p *workflow.JobPayload) { p.ReviewNoExecution = true },
		"round-cap split":      func(p *workflow.JobPayload) { p.Result.RoundCap = &workflow.ReviewRoundCap{} },
	} {
		t.Run(name, func(t *testing.T) {
			store := daemonWorkerStore(t)
			seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "", []string{"review"}, "owner/repo")
			seedCarrySource(t, store, "pre", edit)
			if got, err := preMergeVerdictAtHead(ctx, store, "owner/repo", 12, carryTestHead, "", ""); err != nil || got.ID != "" {
				t.Fatalf("source = %q, %v; want none", got.ID, err)
			}
		})
	}
}
