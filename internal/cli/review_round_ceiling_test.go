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
	// A refused request never publishes a claim another requester could
	// attach to: a claim whose review ended without a verdict, which a
	// request creating a review would take over, stays as it was.
	deadPayload, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", PullRequest: 12, HeadSHA: head})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateJobWithEvent(ctx, db.Job{ID: "dead-review", Agent: "reviewer", Type: "review",
		State: string(workflow.JobFailed), Payload: string(deadPayload)}, db.JobEvent{Kind: string(workflow.JobFailed)}); err != nil {
		t.Fatal(err)
	}
	purpose := db.ReviewRequestPurpose("", false, "")
	subjectKey, err := db.ReviewRequestSubjectKey("owner/repo", 12, head, purpose)
	if err != nil {
		t.Fatal(err)
	}
	if _, won, err := store.ClaimReviewRequest(ctx, subjectKey, "dead-review", purpose, "other", db.ReviewRequestOwner{}); err != nil || !won {
		t.Fatalf("seed stale claim: won %v err %v", won, err)
	}
	if _, failure := runReviewRequestJSON(t, args...); !strings.Contains(failure, "--beyond-round-ceiling") {
		t.Fatalf("request over a stale claim = %q, want the ceiling refusal", failure)
	}
	if claim, err := store.GetReviewRequest(ctx, subjectKey); err != nil || claim.JobID != "dead-review" {
		t.Fatalf("stale claim after the refusal = %+v (err %v), want it untouched on dead-review", claim, err)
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

// #3115 r7: the round that decides the ceiling is taken at the pre-claim
// boundary, so a verdict that settles while the request fetches its related
// pull requests still counts: two prior rounds plus that one make this
// request round 4, past stop_round 1 + 2.
func TestReviewRequestCeilingCountsAVerdictSettledDuringRelatedFetch(t *testing.T) {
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
	settle := func(i int) {
		t.Helper()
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
	settle(1)
	settle(2)
	original := reviewRelatedPRsResolver
	t.Cleanup(func() { reviewRelatedPRsResolver = original })
	reviewRelatedPRsResolver = func(context.Context, string, string, []int) ([]workflow.ReviewRelatedPR, error) {
		settle(3)
		return []workflow.ReviewRelatedPR{{PR: 13, HeadSHA: strings.Repeat("c", 40), TreeSHA256: strings.Repeat("d", 64)}}, nil
	}
	args := []string{"--home", home, "--repo", "owner/repo", "--pr", "12", "--head", head, "--branch", "feature/review",
		"--role", "joltra", "--full", "--no-fix-target", "--related-pr", "13", "--json"}
	if _, failure := runReviewRequestJSON(t, args...); !strings.Contains(failure, "review round 4, past the ceiling of stop_round 1 + 2 = 3") {
		t.Fatalf("request whose third verdict settled during the related fetch = %q, want the round-4 ceiling refusal", failure)
	}
}
