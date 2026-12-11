package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #3070: a review that fell back across models reports each abandoned model
// with its own failure class, in order, and names the first one's class as
// the primary cause. The payload's blocker_class is only the latest, so a
// quota on the second model must not stand for the whole review. The review
// is a direct one: it pins no model and runs on the registered reviewer's,
// whose selector carries interior whitespace. Each failure comes out of a real
// delivery, so the first attempt names the model that delivery recorded and
// still parses back.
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
	state := t.TempDir()
	failures := []string{filepath.Join(state, "1"), filepath.Join(state, "2")}
	for i, failure := range []string{notFound, xaiCreditsExhausted} {
		if err := os.WriteFile(failures[i], []byte(failure), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Delivery N prints failure N and exits non-zero.
	script := fmt.Sprintf(`n=$(cat %[1]q 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > %[1]q; cat %[2]q/"$n" 1>&2; exit 1`,
		filepath.Join(state, "count"), state)
	seedDaemonWorkerAgent(t, store, "script-reviewer", runtime.ShellRuntime, script, []string{"review"}, "owner/repo")
	const reviewerModel = "openai-codex/gpt-6 sol"
	agent, err := store.GetAgent(ctx, "script-reviewer")
	if err != nil {
		t.Fatal(err)
	}
	agent.Model = reviewerModel
	if err := store.UpsertAgent(ctx, agent); err != nil {
		t.Fatal(err)
	}
	request := poolReviewRequest("job-3070", "script-reviewer")
	request.ReviewModelPool = []string{"xai-oauth/grok-4.7", "anthropic/claude-opus-5-5"}
	enqueueDaemonWorkerJob(t, store, request)
	worker := blockerE2EWorker(store, home, checkout)
	for range failures {
		if err := runQueuedJobsForRepo(ctx, worker, 1, "", ""); err != nil {
			t.Fatalf("dispatch: %v", err)
		}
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
