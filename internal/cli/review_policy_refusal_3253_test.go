package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// refusalSeamRun delivers a content refusal to a running routed review and
// returns what the pre-terminal seam decided. repoReview, when non-empty, is
// the body of the repository's [repos."owner/repo".review] table.
func refusalSeamRun(t *testing.T, current string, pool []string, repoReview string) (store *db.Store, jobID string, deferred bool) {
	t.Helper()
	return refusalSeamRunAfter(t, current, pool, repoReview, 0)
}

// refusalSeamRunAfter is refusalSeamRun on a review that has already spent
// priorAttempts of the shared blocker budget.
func refusalSeamRunAfter(t *testing.T, current string, pool []string, repoReview string, priorAttempts int) (store *db.Store, jobID string, deferred bool) {
	t.Helper()
	ctx := context.Background()
	store, home := blockerE2EHome(t)
	if repoReview != "" {
		file, err := os.OpenFile(config.PathsForHome(home).ConfigFile, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString("\n[repos.\"owner/repo\".review]\n" + repoReview + "\n"); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	checkout := t.TempDir()
	seedDaemonWorkerRepo(t, store, "owner/repo", checkout)
	seedDaemonWorkerAgent(t, store, "omp-reviewer", runtime.OmpRuntime, "true", []string{"review"}, "owner/repo")
	request := poolReviewRequest("job-refused", "omp-reviewer")
	request.ReviewModelPool = pool
	request.Model = current
	remote := "remote"
	request.ExecBackend = &remote
	enqueueDaemonWorkerJob(t, store, request)
	if priorAttempts > 0 {
		job, payload := blockerE2EJobPayload(t, store, request.ID)
		payload.BlockerAttempts = priorAttempts
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateJobPayload(ctx, job.ID, string(encoded)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.TransitionJobState(ctx, request.ID, string(workflow.JobQueued), string(workflow.JobRunning)); err != nil {
		t.Fatalf("TransitionJobState: %v", err)
	}
	deferred, err := blockerE2EWorker(store, home, checkout).deferOperationalBlockerPreTerminal(ctx, request.ID, workflow.DeliveryError{Err: errors.New(codexCyberPolicyRefusal)})
	if err != nil {
		t.Fatalf("deferOperationalBlockerPreTerminal: %v", err)
	}
	return store, request.ID, deferred
}

// #3253, owner decision via jarvis 706962: a content refusal keeps the #2750
// forward fallback but the verdict must say so; with no model left, or on a
// repository that stops on refusals, the review ends as a policy refusal with
// no verdict and the requester's wake carries the supported re-request.
func TestContentRefusalFallbackIsNamedOrEndsAsPolicyRefusal3253(t *testing.T) {
	head := strings.Repeat("d", 40)
	t.Run("fallback records the switch", func(t *testing.T) {
		store, id, deferred := refusalSeamRun(t, "openai-codex/gpt-6.1-sol", []string{"openai-codex/gpt-6.1-sol", "kimi-code/k3"}, "")
		_, payload := blockerE2EJobPayload(t, store, id)
		want := "model fallback after openai-codex cyber_policy refusal: openai-codex/gpt-6.1-sol -> kimi-code/k3"
		if !deferred || payload.Model != "kimi-code/k3" || len(payload.ReviewRefusalFallbacks) != 1 || payload.ReviewRefusalFallbacks[0] != want || payload.ReviewPolicyRefusal != nil {
			t.Fatalf("deferred=%t model=%q fallbacks=%q refusal=%+v, want queued on kimi-code/k3 with %q", deferred, payload.Model, payload.ReviewRefusalFallbacks, payload.ReviewPolicyRefusal, want)
		}
		payload.Result = &workflow.AgentResult{Decision: "approved", Summary: "ok", TestsRun: []string{"go test ./..."}}
		comment := workflow.RenderJobResultComment(workflow.JobResultComment{JobID: id, JobType: "review", JobState: "succeeded", Payload: payload, Result: payload.Result})
		if !strings.Contains(comment, "**Model Fallbacks**\n- "+want) {
			t.Fatalf("verdict comment = %q, want it to name the fallback", comment)
		}
	})
	for _, tc := range []struct {
		name, repoReview string
		pool             []string
		stopped          bool
	}{
		{"last pool model", "", []string{"kimi-code/k3", "openai-codex/gpt-6.1-sol"}, false},
		{"repository stops", `policy_refusal = "stop"`, []string{"openai-codex/gpt-6.1-sol", "kimi-code/k3"}, true},
		{"unreadable repository policy stops", `policy_refusal = "sometimes"`, []string{"openai-codex/gpt-6.1-sol", "kimi-code/k3"}, true},
	} {
		t.Run(tc.name+" ends as a policy refusal", func(t *testing.T) {
			ctx := context.Background()
			store, id, deferred := refusalSeamRun(t, "openai-codex/gpt-6.1-sol", tc.pool, tc.repoReview)
			key, err := db.ReviewVerdictSubjectKey("owner/repo", 1, head)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.SubscribeAwaitedFact(ctx, db.AwaitedFactSubscription{
				WaiterRole: "lane", SubjectKind: db.AwaitedFactSubjectReviewVerdict, SubjectKey: key, Deadline: time.Now().UTC().Add(time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
			job, payload := blockerE2EJobPayload(t, store, id)
			wantCommand := "gitmoot review request --repo owner/repo --pr 1 --head-sha " + head + " --model kimi-code/k3"
			refusal := payload.ReviewPolicyRefusal
			if deferred || payload.Model != "openai-codex/gpt-6.1-sol" || refusal == nil || refusal.Stopped != tc.stopped || refusal.Rerequest != wantCommand {
				t.Fatalf("deferred=%t model=%q refusal=%+v, want terminal on sol, stopped=%t, re-request %q", deferred, payload.Model, refusal, tc.stopped, wantCommand)
			}
			// The terminal path fails the job with the stored payload, as
			// Mailbox.fail does.
			if changed, err := store.TransitionJobStatePayloadWithEvent(ctx, id, "running", "failed", job.Payload, db.JobEvent{Kind: "failed", Message: "delivery failed"}); err != nil || !changed {
				t.Fatalf("failed transition changed=%t err=%v", changed, err)
			}
			outbox, err := store.ListWakeOutbox(ctx, db.WakeOutboxStatePending)
			if err != nil || len(outbox) != 1 {
				t.Fatalf("wake outbox = %+v err=%v, want one wake", outbox, err)
			}
			var wake db.AwaitedFactWakePayload
			if err := json.Unmarshal([]byte(outbox[0].SourceID), &wake); err != nil {
				t.Fatal(err)
			}
			if wake.State != db.ReviewPolicyRefusedNoticeState {
				t.Fatalf("wake state = %q, want %q", wake.State, db.ReviewPolicyRefusedNoticeState)
			}
			event, err := wakeOutboxEvent([]db.WakeOutboxObligation{{
				ID: outbox[0].ID, SourceKind: outbox[0].SourceKind, SourceID: outbox[0].SourceID,
				TargetRole: outbox[0].TargetRole, CoalesceKey: outbox[0].CoalesceKey, CreatedAt: outbox[0].CreatedAt,
			}}, time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			prompt := eventRuleWakePrompt("fact", event)
			if !strings.Contains(prompt, wantCommand) || !strings.Contains(prompt, workflow.ReviewPolicyRefusalLabel) || strings.Contains(prompt, "Retry the exact-head review") {
				t.Fatalf("wake prompt = %q, want the policy refusal and its re-request command, not a retry", prompt)
			}
			comment := workflow.RenderJobResultComment(workflow.JobResultComment{JobID: id, JobType: "review", JobState: "failed", Payload: payload, Diagnostic: "delivery failed"})
			if !strings.Contains(comment, "**Decision:** `"+workflow.ReviewPolicyRefusalLabel+"`") || !strings.Contains(comment, wantCommand) {
				t.Fatalf("verdict comment = %q, want the policy refusal decision and re-request", comment)
			}
		})
	}
}

// Review of #3254: a refusal that spends the shared blocker budget is still a
// policy refusal, and a job that is not a pull-request review is never
// labelled one.
func TestPolicyRefusalCoversSpentBudgetAndOnlyReviews3253(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, repoReview, why string
		stopped               bool
	}{
		{"spent budget", "", "spent its 3 automatic blocker retries", false},
		{"spent budget on a stopping repository", `policy_refusal = "stop"`, `policy_refusal = "stop"`, true},
	} {
		store, id, deferred := refusalSeamRunAfter(t, "openai-codex/gpt-6.1-sol", []string{"openai-codex/gpt-6.1-sol", "kimi-code/k3"}, tc.repoReview, maxOperationalBlockerRetries)
		_, payload := blockerE2EJobPayload(t, store, id)
		if refusal := payload.ReviewPolicyRefusal; deferred || refusal == nil || refusal.Stopped != tc.stopped || !strings.Contains(refusal.Summary, tc.why) || strings.Contains(refusal.Summary, "no review model of the pool was left") {
			t.Fatalf("%s: deferred=%t refusal=%+v, want a policy refusal saying %q, stopped=%t", tc.name, deferred, refusal, tc.why, tc.stopped)
		}
	}
	store, _ := blockerE2EHome(t)

	payload := workflow.JobPayload{Repo: "owner/repo", PullRequest: 7, HeadSHA: strings.Repeat("e", 40), Model: "openai-codex/gpt-6.1-sol"}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	job := db.Job{ID: "implement-refused", Agent: "builder", Type: "implement", State: string(workflow.JobRunning), Payload: string(encoded)}
	if err := store.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	refused := blockerClassification{Class: blockerClassModelRefused, Detail: codexCyberPolicyRefusal}
	if err := (jobWorker{Store: store}).recordReviewPolicyRefusal(ctx, job, payload, payload.Model, refused, false, "no pool model left", nil); err != nil {
		t.Fatal(err)
	}
	if _, stored := blockerE2EJobPayload(t, store, job.ID); stored.ReviewPolicyRefusal != nil {
		t.Fatalf("implement job marked %+v, want no policy refusal", stored.ReviewPolicyRefusal)
	}
	refusal := workflow.NewReviewPolicyRefusal("openai-codex", "cyber_policy", payload.Model, false, "no pool model left", "gitmoot review request ...")
	payload.ReviewPolicyRefusal = &refusal
	if comment := workflow.RenderJobResultComment(workflow.JobResultComment{JobID: job.ID, JobType: "implement", JobState: "failed", Payload: payload, Diagnostic: "delivery failed"}); strings.Contains(comment, workflow.ReviewPolicyRefusalLabel) {
		t.Fatalf("implement comment = %q, want no policy refusal label", comment)
	}
}

// #3253: an approval reached after a content refusal names the switch in
// gitmoot/review-level, within GitHub's description limit; a policy refusal
// holds the head under its own name.
func TestReviewLevelStatusNamesRefusalFallback3253(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	ctx := context.Background()
	store, home := blockerE2EHome(t)
	note := "model fallback after openai-codex cyber_policy refusal: openai-codex/gpt-6.2-sol -> anthropic/claude-opus-5-5"
	put := func(id, state string, payload workflow.JobPayload) {
		t.Helper()
		payload.Repo, payload.PullRequest, payload.HeadSHA = "gitmoot/gitmoot", 7, head
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateJob(ctx, db.Job{ID: id, Agent: "reviewer", Type: "review", State: state, Payload: string(encoded)}); err != nil {
			t.Fatal(err)
		}
	}
	decision := reviewlevel.Decision{Level: reviewlevel.LevelRequired, HeadSHA: head, Source: reviewlevel.SourceConfig}
	put("local-review-review-router-18f340696933dbb6-1", string(workflow.JobSucceeded), workflow.JobPayload{
		Result:                 &workflow.AgentResult{Decision: "approved", TestsRun: []string{"go test ./..."}},
		ReviewRefusalFallbacks: []string{note},
	})
	state, description := reviewLevelStatusFromStore(ctx, store, home, "gitmoot/gitmoot", 7, decision)
	if state != "success" || !strings.Contains(description, note) || !strings.Contains(description, "approved") || len(description) > statusDescriptionLimit {
		t.Fatalf("status = %s %q (%d bytes), want success naming %q within %d bytes", state, description, len(description), note, statusDescriptionLimit)
	}
	refusal := workflow.NewReviewPolicyRefusal("openai-codex", "cyber_policy", "openai-codex/gpt-6.2-sol", false, "no pool model left", "gitmoot review request ...")
	put("review-refused", string(workflow.JobFailed), workflow.JobPayload{ReviewPolicyRefusal: &refusal})
	state, description = reviewLevelStatusFromStore(ctx, store, home, "gitmoot/gitmoot", 7, decision)
	if state != "pending" || !strings.Contains(description, workflow.ReviewPolicyRefusalLabel) {
		t.Fatalf("status = %s %q, want pending naming the policy refusal", state, description)
	}
}
