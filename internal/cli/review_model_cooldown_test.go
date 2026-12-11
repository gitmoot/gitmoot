package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #3013: a runtime_quota on one review cools its model down for the whole
// pool until the provider's reset, so a second review queued on that model
// starts on the next pool entry instead of spending an attempt on it. Both
// run through the daemon's real delivery path.
func TestReviewModelQuotaCooldownMovesOtherQueuedReviews(t *testing.T) {
	ctx := context.Background()
	store, home := blockerE2EHome(t)
	checkout := t.TempDir()
	seedDaemonWorkerRepo(t, store, "owner/repo", checkout)
	countFile := filepath.Join(t.TempDir(), "count")
	replaceDiskGuardMeasurement(t, func(string) (diskFilesystemUsage, error) {
		return diskFilesystemUsage{TotalBytes: 20 << 30, FreeBytes: 10 << 30}, nil
	})
	script := fmt.Sprintf(`printf x >> %q
echo "HTTP 429 Too Many Requests: rate limit reached; try again in 600 seconds" 1>&2
exit 1`, countFile)
	seedDaemonWorkerAgent(t, store, "router-reviewer", runtime.ShellRuntime, script, []string{"review"}, "owner/repo")
	pool := []string{"sentinel/router-a", "sentinel/router-b", "sentinel/router-c"}
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: "job-first", Agent: "router-reviewer", Action: "review", Repo: "owner/repo",
		Branch: "main", PullRequest: 1, HeadSHA: strings.Repeat("a", 40),
		Model: pool[0], ReviewModelPool: pool, ReviewPurpose: "code",
	})
	worker := blockerE2EWorker(store, home, checkout)
	if err := runQueuedJobsForRepo(ctx, worker, 1, "", ""); err != nil {
		t.Fatalf("first dispatch: %v", err)
	}
	before := time.Now().UTC()
	cooldowns, err := store.ActiveReviewModelCooldowns(ctx, before)
	if err != nil {
		t.Fatal(err)
	}
	cooldown, ok := cooldowns[pool[0]]
	if !ok || cooldown.JobID != "job-first" || cooldown.Until.Before(before.Add(9*time.Minute)) || cooldown.Until.After(before.Add(11*time.Minute)) {
		t.Fatalf("cooldowns after the quota = %+v, want %s cooling ~10m from job-first", cooldowns, pool[0])
	}
	if _, payload := blockerE2EJobPayload(t, store, "job-first"); payload.Model != pool[1] {
		t.Fatalf("first review model after fallback = %q, want %q", payload.Model, pool[1])
	}

	// A review queued later on the cooled model never runs on it. The first
	// review is cancelled so the next dispatch can only take the second.
	if moved, err := store.TransitionJobState(ctx, "job-first", string(workflow.JobQueued), string(workflow.JobCancelled)); err != nil || !moved {
		t.Fatalf("cancel first review: moved=%v err=%v", moved, err)
	}
	enqueueDaemonWorkerJob(t, store, workflow.JobRequest{
		ID: "job-second", Agent: "router-reviewer", Action: "review", Repo: "owner/repo",
		Branch: "main", PullRequest: 2, HeadSHA: strings.Repeat("b", 40),
		Model: pool[0], ReviewModelPool: pool, ReviewPurpose: "code",
	})
	if err := runQueuedJobsForRepo(ctx, worker, 1, "", ""); err != nil {
		t.Fatalf("second dispatch: %v", err)
	}
	if !blockerE2EHasEventKind(t, store, "job-second", reviewModelCooldownSkipEventKind) {
		t.Fatalf("missing %s event", reviewModelCooldownSkipEventKind)
	}
	events, err := store.ListJobEvents(ctx, "job-second")
	if err != nil {
		t.Fatal(err)
	}
	ranOn := ""
	for _, event := range events {
		if event.Kind == reviewModelFallbackEventKind {
			ranOn = event.Message
		}
	}
	// It started on router-b (its 429 now cools b too), never on the cooled a,
	// and its fallback passed over nothing it had not tried: next is router-c.
	// A shell script reports no model, so the event names the next model only;
	// c follows b alone in the pool.
	if !strings.Contains(ranOn, "; falling back to review model "+pool[2]+" ") {
		t.Fatalf("second review fallback = %q, want it to fall back from %s to %s", ranOn, pool[1], pool[2])
	}
	if data, err := os.ReadFile(countFile); err != nil || strings.Count(string(data), "x") != 2 {
		t.Fatalf("deliveries = %q (%v), want one per review", data, err)
	}
}

// #3013: a fallback passes over pool entries that are cooling down, and a pool
// whose every remaining entry is cooling down falls back to nothing, so the job
// takes its timed hold instead of spending attempts on exhausted models.
func TestNextReviewPoolModelPassesOverCooledModels(t *testing.T) {
	quota := blockerClassification{Class: blockerClassRuntimeQuota}
	payload := workflow.JobPayload{Model: "p/a", ReviewModelPool: []string{"p/a", "p/b", "p/c"}}
	cooling := map[string]bool{"p/b": true}
	cooled := func(model string) bool { return cooling[model] }
	if model, skipped, ok := nextReviewPoolModel(payload, quota, nil, cooled); !ok || model != "p/c" || len(skipped) != 0 {
		t.Fatalf("next = (%q, %v, %v), want p/c with nothing reported skipped", model, skipped, ok)
	}
	cooling["p/c"] = true
	if model, _, ok := nextReviewPoolModel(payload, quota, nil, cooled); ok {
		t.Fatalf("next = %q, want none when every later entry is cooling down", model)
	}
}
