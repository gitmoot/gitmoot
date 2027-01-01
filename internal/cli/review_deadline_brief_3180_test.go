package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/runtime"
)

type promptCapturingAdapter struct{ prompts []string }

func (a *promptCapturingAdapter) Deliver(_ context.Context, _ runtime.Agent, job runtime.Job) (runtime.Result, error) {
	a.prompts = append(a.prompts, job.Prompt)
	return runtime.Result{}, nil
}

// #3180: a remote reviewer is told when its run is stopped, so it can keep
// its checks inside the sandbox's lifetime instead of losing the verdict.
func TestReviewDeadlineBriefTellsTheReviewerItsBudget(t *testing.T) {
	now := time.Date(2026, 12, 12, 19, 10, 30, 0, time.UTC)
	brief := reviewDeadlineBrief(now.Add(51*time.Minute+40*time.Second), now)
	for _, want := range []string{"stopped at 20:02 UTC", "about 51 minutes from now", "records no verdict"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("brief %q does not contain %q", brief, want)
		}
	}
	if past := reviewDeadlineBrief(now.Add(-time.Minute), now); !strings.Contains(past, "about 0 minutes") {
		t.Fatalf("a passed deadline should read as 0 minutes left, got %q", past)
	}

	inner := &promptCapturingAdapter{}
	adapter := reviewDeadlineBriefAdapter{inner: inner}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(40*time.Minute))
	defer cancel()
	if _, err := adapter.Deliver(ctx, runtime.Agent{}, runtime.Job{Prompt: "review this\n"}); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Deliver(context.Background(), runtime.Agent{}, runtime.Job{Prompt: "no deadline"}); err != nil {
		t.Fatal(err)
	}
	if got := inner.prompts[0]; !strings.HasPrefix(got, "review this\n\nTime budget: ") || !strings.Contains(got, "about 39 minutes") && !strings.Contains(got, "about 40 minutes") {
		t.Fatalf("prompt with a run deadline = %q, want the time budget appended", got)
	}
	if got := inner.prompts[0]; !strings.Contains(got, "foreground") || !strings.Contains(got, "reap") || !strings.Contains(got, "cancellation") {
		t.Fatalf("remote prompt omits foreground supervision or cleanup on cancellation: %q", got)
	}
	if got := inner.prompts[1]; got != "no deadline" {
		t.Fatalf("prompt without a deadline = %q, want it unchanged", got)
	}
}
