package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #3086: with stop_round 1 the ceiling is round 3. A request for round 4 is
// refused before any claim, naming the way out, and goes ahead only with a
// reason, which the review records.
func TestReviewRequestPastTheRoundCeilingNeedsAReason(t *testing.T) {
	home, store, head := reviewRouterHome(t)
	paths := config.PathsForHome(home)
	contents, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), "\n[review]\n") {
		contents = []byte(strings.Replace(string(contents), "\n[review]\n", "\n[review]\nstop_round = 1\n", 1))
	} else {
		contents = append(contents, []byte("\n[review]\nstop_round = 1\n")...)
	}
	if err := os.WriteFile(paths.ConfigFile, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		payload, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", PullRequest: 12, HeadSHA: fmt.Sprintf("%040d", i),
			Result: &workflow.AgentResult{Decision: "changes_requested", Severity: "P1", Summary: "prior round"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateJobWithEvent(ctx, db.Job{ID: fmt.Sprintf("prior-%d", i), Agent: "reviewer", Type: "review",
			State: string(workflow.JobSucceeded), Payload: string(payload)}, db.JobEvent{Kind: string(workflow.JobSucceeded)}); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"--home", home, "--repo", "owner/repo", "--pr", "12", "--head", head, "--branch", "feature/review",
		"--role", "joltra", "--full", "--no-fix-target", "--json"}
	if _, failure := runReviewRequestJSON(t, args...); !strings.Contains(failure, "review round 4, past the ceiling of stop_round 1 + 2 = 3") ||
		!strings.Contains(failure, "--beyond-round-ceiling") {
		t.Fatalf("round-4 request failure = %q, want the ceiling refusal naming --beyond-round-ceiling", failure)
	}
	if jobs, err := store.ListJobs(ctx); err != nil || len(jobs) != 3 {
		t.Fatalf("jobs after the refusal = %d (err %v), want only the 3 prior reviews", len(jobs), err)
	}
	output, failure := runReviewRequestJSON(t, append(args, "--beyond-round-ceiling", "redesigned the parser")...)
	if failure != "" {
		t.Fatal(failure)
	}
	// A second requester attaches to the review already queued past the
	// ceiling: that creates no review job, so it needs no reason of its own.
	attached, failure := runReviewRequestJSON(t, args...)
	if failure != "" || attached.JobID != output.JobID {
		t.Fatalf("plain request after the override = job %q failure %q, want it attached to %s", attached.JobID, failure, output.JobID)
	}
	events, err := store.ListJobEvents(ctx, output.JobID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == workflow.ReviewRoundCeilingOverriddenEventKind && strings.Contains(event.Message, "redesigned the parser") {
			return
		}
	}
	t.Fatalf("review %s events %+v: want the round-ceiling override and its reason", output.JobID, events)
}
