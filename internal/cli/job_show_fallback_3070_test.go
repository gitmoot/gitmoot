package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// modelReportingAdapter fails each delivery with the next scripted error and,
// like OmpAdapter, reports the selector it would have handed its runtime.
type modelReportingAdapter struct {
	failures []string
	calls    int
}

func (a *modelReportingAdapter) Deliver(_ context.Context, agent runtime.Agent, job runtime.Job) (runtime.Result, error) {
	failure := a.failures[a.calls]
	a.calls++
	return runtime.Result{RequestedModel: runtime.EffectiveModel(agent, job)}, errors.New(failure)
}

// #3070: a review that fell back across models reports each abandoned model
// with its own failure class, in order, and names the first one's class as
// the primary cause. The payload's blocker_class is only the latest, so a
// quota on the second model must not stand for the whole review. The review
// is a direct one: it pins no model and runs on the registered reviewer's,
// whose selector carries interior whitespace. Each attempt names the model
// its adapter reported asking for, and still parses back.
func TestRunShowListsEachReviewFallbackAttemptAndTheFirstCause3070(t *testing.T) {
	const notFound = "omp turn failed (stopReason error): Codex error event: The 'gpt-6-sol' model is not supported when using Codex with a ChatGPT account. (code=model_not_found)"
	quota, ok := classifyOperationalBlocker(workflow.DeliveryError{Err: errors.New(xaiCreditsExhausted)}, time.Now())
	if !ok || quota.Class == blockerClassModelUnavailable {
		t.Fatalf("fixture: credits failure classified %+v, %v", quota, ok)
	}

	ctx := context.Background()
	store, home := blockerE2EHome(t)
	checkout := t.TempDir()
	seedDaemonWorkerRepo(t, store, "owner/repo", checkout)
	seedDaemonWorkerAgent(t, store, "reviewer", runtime.ShellRuntime, "unused", []string{"review"}, "owner/repo")
	const reviewerModel = "openai-codex/gpt-6 sol"
	agent, err := store.GetAgent(ctx, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	agent.Model = reviewerModel
	if err := store.UpsertAgent(ctx, agent); err != nil {
		t.Fatal(err)
	}
	request := poolReviewRequest("job-3070", "reviewer")
	request.ReviewModelPool = []string{"xai-oauth/grok-4.7", "anthropic/claude-opus-5-5"}
	enqueueDaemonWorkerJob(t, store, request)
	worker := blockerE2EWorker(store, home, checkout)
	adapter := &modelReportingAdapter{failures: []string{notFound, xaiCreditsExhausted}}
	worker.AdapterFactory = func(runtime.Agent, string) (workflow.DeliveryAdapter, error) { return adapter, nil }
	for range adapter.failures {
		if err := runQueuedJobsForRepo(ctx, worker, 1, "", ""); err != nil {
			t.Fatalf("dispatch: %v", err)
		}
	}
	if adapter.calls != 2 {
		t.Fatalf("deliveries = %d, want 2", adapter.calls)
	}
	if _, payload := blockerE2EJobPayload(t, store, request.ID); payload.BlockerClass != string(quota.Class) {
		t.Fatalf("payload blocker_class = %q, want the latest class %q", payload.BlockerClass, quota.Class)
	}

	var text, stderr bytes.Buffer
	if code := runJobShow([]string{request.ID, "--home", home}, &text, &stderr); code != 0 {
		t.Fatalf("run show exit %d: %s", code, stderr.String())
	}
	want := "primary_cause: " + string(blockerClassModelUnavailable) + "\nfallback_attempts:\n" +
		"  1. " + reviewerModel + ": " + string(blockerClassModelUnavailable) + "\n" +
		"  2. xai-oauth/grok-4.7: " + string(quota.Class) + "\n"
	if !strings.Contains(text.String(), want) {
		t.Fatalf("run show text lacks the attempts in order:\n%s\nwant:\n%s", text.String(), want)
	}

	var raw bytes.Buffer
	if code := runJobShow([]string{request.ID, "--home", home, "--json"}, &raw, &stderr); code != 0 {
		t.Fatalf("run show --json exit %d: %s", code, stderr.String())
	}
	// Decoded into a test-local wire shape so a renamed JSON key fails here.
	var out struct {
		PrimaryCause     string `json:"primary_cause"`
		FallbackAttempts []struct {
			Model string `json:"model"`
			Class string `json:"class"`
		} `json:"fallback_attempts"`
	}
	if err := json.Unmarshal(raw.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(out.FallbackAttempts))
	for _, attempt := range out.FallbackAttempts {
		got = append(got, attempt.Model+"="+attempt.Class)
	}
	wantAttempts := []string{reviewerModel + "=" + string(blockerClassModelUnavailable), "xai-oauth/grok-4.7=" + string(quota.Class)}
	if out.PrimaryCause != string(blockerClassModelUnavailable) || strings.Join(got, "\n") != strings.Join(wantAttempts, "\n") {
		t.Fatalf("run show --json primary_cause=%q attempts=%q; want %q and %q", out.PrimaryCause, got, blockerClassModelUnavailable, wantAttempts)
	}
}

// #3070: a selector the parser cannot delimit by eye (a newline, or the
// separator itself) still reads back whole from a new message; a message
// stored before the marker still parses, whatever its bare selector holds
// (literal quotes, a "model=" or "v2" lookalike, a line break); and the text
// view keeps one line per attempt whatever the selector holds.
func TestReviewModelFallbackMessageRoundTrips3070(t *testing.T) {
	for _, model := range []string{"provider/model\nstate: succeeded", "a" + reviewModelFallbackSeparator + "b", "", `quote"d`, `"provider/literal"`, "v2: x"} {
		message := reviewModelFallbackMessage(blockerClassModelUnavailable, model, "next/model", "omp", 1, 3, 2, "detail")
		class, got, ok := parseReviewModelFallbackMessage(message)
		if !ok || class != string(blockerClassModelUnavailable) || got != model {
			t.Fatalf("parse(%q) = %q, %q, %v; want %q", message, class, got, ok, model)
		}
	}
	const legacyTail = "; falling back to review model devin/swe-2 on runtime omp (attempt 1/3) lifecycle_generation=1: seeded"
	for _, model := range []string{"anthropic/claude-opus-5", `"provider/literal"`, `model="provider/literal"`, "model=provider/literal", "provider/model\nvariant", `v2: "x"`} {
		message := "runtime_quota on " + model + legacyTail
		if class, got, ok := parseReviewModelFallbackMessage(message); !ok || class != "runtime_quota" || got != model {
			t.Fatalf("legacy parse(%q) = %q, %q, %v; want %q", message, class, got, ok, model)
		}
	}

	for _, model := range []string{"provider/model\nstate: succeeded", "provider/literal\u2028state: succeeded"} {
		var text bytes.Buffer
		printJob(&text, db.Job{ID: "job", Type: "review", State: "failed"}, workflow.JobPayload{}, stuckReason{}, false, reviewStatusDisplay{},
			[]reviewFallbackAttempt{{Model: model, Class: string(blockerClassModelUnavailable)}})
		want := "  1. " + strconv.Quote(model) + ": " + string(blockerClassModelUnavailable) + "\n"
		if !strings.Contains(text.String(), want) {
			t.Fatalf("run show text = %q, want the attempt on one line as %q", text.String(), want)
		}
	}
}
