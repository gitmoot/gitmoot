package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// fallbackFixture is diskGuardRemoteFixture with the review-only threshold set
// above the dispatch floor, a codex reviewer, and disk measured at freeGiB.
func fallbackFixture(t *testing.T, freeGiB uint64) (context.Context, *db.Store, jobWorker) {
	t.Helper()
	ctx, store, worker := diskGuardRemoteFixture(t, true, 4)
	paths, err := worker.configPaths()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(paths.ConfigFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A second [disk_guard] section would be a new table; the loader reads
	// key = value pairs under the most recent header, so re-open it.
	fmt.Fprintf(f, "\n[disk_guard]\nremote_reviews_below_bytes = %d\n", uint64(30)<<30)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAgent(ctx, db.Agent{Name: "rev-codex", Runtime: "codex"}); err != nil {
		t.Fatal(err)
	}
	replaceDiskGuardMeasurement(t, func(string) (diskFilesystemUsage, error) {
		return diskFilesystemUsage{TotalBytes: 100 << 30, FreeBytes: freeGiB << 30}, nil
	})
	return ctx, store, worker
}

func messagesTo(t *testing.T, ctx context.Context, store *db.Store, role string) []db.Message {
	t.Helper()
	msgs, err := store.ListMessages(ctx, role, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

func eventKinds(t *testing.T, ctx context.Context, store *db.Store, jobID string) []string {
	t.Helper()
	events, err := store.ListJobEvents(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

// TestReviewThresholdMovesReviewsRemoteButKeepsOtherJobsLocal: with free space
// between the review threshold and the dispatch floor, the review goes remote
// and other jobs still dispatch here; above the threshold nothing moves.
func TestReviewThresholdMovesReviewsRemoteButKeepsOtherJobsLocal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		freeGiB    uint64
		wantRemote bool
	}{
		{name: "below review threshold, above floor", freeGiB: 20, wantRemote: true},
		{name: "above review threshold", freeGiB: 40, wantRemote: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, store, worker := fallbackFixture(t, tc.freeGiB)
			queueDiskGuardJob(t, ctx, store, "review", "rev-omp", "review", `,"model":"anthropic/claude-sonnet-5-5"`)
			queueDiskGuardJob(t, ctx, store, "implement", "rev-omp", "implement", "")
			got := pendingIDs(t, ctx, worker)
			slices.Sort(got)
			if !slices.Equal(got, []string{"implement", "review"}) {
				t.Fatalf("pending = %v, want both: the implement job runs here, the review runs (remote or local)", got)
			}
			if gotRemote := storedBackend(t, ctx, store, "review") == "remote"; gotRemote != tc.wantRemote {
				t.Fatalf("review stored remote=%v, want %v", gotRemote, tc.wantRemote)
			}
			if b := storedBackend(t, ctx, store, "implement"); b == "remote" {
				t.Fatalf("a non-review job was moved to remote")
			}
		})
	}
}

// TestReviewThatCannotRunRemotelyWaitsAndAlertsWithReason: a review on a
// runtime that cannot run remotely (codex, a removed runtime) is never given a
// different runtime; it waits here and the requester is told why.
func TestReviewThatCannotRunRemotelyWaitsAndAlertsWithReason(t *testing.T) {
	ctx, store, worker := fallbackFixture(t, 20)
	queueDiskGuardJob(t, ctx, store, "codex-nomodel", "rev-codex", "review", `,"review_requester":"usmle-app"`)
	queueDiskGuardJob(t, ctx, store, "noexec", "rev-omp", "review", `,"model":"anthropic/claude-sonnet-5-5","review_no_execution":true,"acting_org_role":"gitmoot"`)
	for pass := 0; pass < 2; pass++ {
		if got := pendingIDs(t, ctx, worker); len(got) != 0 {
			t.Fatalf("pending = %v, want both reviews held off this host", got)
		}
	}
	for id, role := range map[string]string{"codex-nomodel": "usmle-app", "noexec": "gitmoot"} {
		p := storedPayload(t, ctx, store, id)
		if b, _ := p.ExecBackendOverride(); b == "remote" || p.RuntimeOverride != "" {
			t.Fatalf("%s was changed (backend %q runtime %q); it must wait unchanged", id, b, p.RuntimeOverride)
		}
		msgs := messagesTo(t, ctx, store, role)
		if len(msgs) != 1 || !strings.Contains(msgs[0].Body, id) || !strings.Contains(msgs[0].Body, "cannot run on the remote backend") {
			t.Fatalf("messages to %s = %+v, want one hold alert naming %s", role, msgs, id)
		}
	}
}

// TestUndoneRemoteRouteRestoresTheReviewsOwnRuntimeAndModel: the remote route
// is only for the remote run. When E2B refuses the run, the review goes back
// to waiting locally exactly as requested, and the requester is told once.
func TestUndoneRemoteRouteRestoresTheReviewsOwnRuntimeAndModel(t *testing.T) {
	ctx, store, worker := fallbackFixture(t, 20)
	queueDiskGuardJob(t, ctx, store, "omp-review", "rev-omp", "review", `,"model":"anthropic/claude-sonnet-5-5","review_requester":"usmle-app"`)
	pendingIDs(t, ctx, worker)
	if b, _ := storedPayload(t, ctx, store, "omp-review").ExecBackendOverride(); b != "remote" {
		t.Fatalf("precondition: review not routed remote (backend %q)", b)
	}
	job, err := store.GetJob(ctx, "omp-review")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		worker.undoDiskGuardRoute(ctx, job, workflow.JobFailed, false, errors.New("e2b refused the sandbox"))
	}
	p := storedPayload(t, ctx, store, "omp-review")
	if b, _ := p.ExecBackendOverride(); b == "remote" {
		t.Fatalf("still routed remote after undo")
	}
	if p.RuntimeOverride != "" || p.Model != "anthropic/claude-sonnet-5-5" {
		t.Fatalf("after undo runtime=%q model=%q, want the review's own (no override, anthropic/claude-sonnet-5-5)", p.RuntimeOverride, p.Model)
	}
	undo := 0
	for _, m := range messagesTo(t, ctx, store, "usmle-app") {
		if strings.Contains(m.Body, "did not start") {
			undo++
		}
	}
	if undo != 1 {
		t.Fatalf("undo alerts = %d, want exactly 1", undo)
	}
}

// TestBandHeldReviewIsNeverSilent (#2373 review, P3): a review in the review
// band that will not move remotely (here it was requested --exec-backend
// local) is held with a durable event and exactly one alert naming why.
func TestBandHeldReviewIsNeverSilent(t *testing.T) {
	ctx, store, worker := fallbackFixture(t, 20)
	queueDiskGuardJob(t, ctx, store, "local-review", "rev-omp", "review", `,"model":"anthropic/claude-sonnet-5-5","exec_backend":"local","review_requester":"usmle-app"`)
	for pass := 0; pass < 2; pass++ {
		if got := pendingIDs(t, ctx, worker); len(got) != 0 {
			t.Fatalf("pending = %v, want the review held in the band", got)
		}
	}
	if !slices.Contains(eventKinds(t, ctx, store, "local-review"), diskGuardReviewHeldEventKind) {
		t.Fatalf("no %s event for the held review", diskGuardReviewHeldEventKind)
	}
	msgs := messagesTo(t, ctx, store, "usmle-app")
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "--exec-backend local") {
		t.Fatalf("messages = %+v, want one alert naming --exec-backend local", msgs)
	}
}

// #3313: a retry hold that ends while the pass runs is no reason to alert. The
// routing step skipped the review as held, and the next pass moves it.
func TestRetryHoldEndingDuringThePassIsNotReportedAsAHold3313(t *testing.T) {
	ctx, store, worker := fallbackFixture(t, 20)
	retryAt := time.Now().UTC().Add(2 * time.Second)
	queueDiskGuardJob(t, ctx, store, "due", "rev-omp", "review",
		fmt.Sprintf(`,"model":"anthropic/claude-sonnet-5-5","review_requester":"usmle-app","blocker_retry_at":%q`, retryAt.Format(time.RFC3339Nano)))
	queueDiskGuardJob(t, ctx, store, "ready", "rev-omp", "review", `,"model":"anthropic/claude-sonnet-5-5"`)
	var jobs []db.Job
	for _, id := range []string{"due", "ready"} {
		job, err := store.GetJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, job)
	}
	// Routing the second review outlasts the first one's hold.
	store.SetBeforeJobPayloadWriteForTest(func(string) { <-time.After(time.Until(retryAt) + 10*time.Millisecond) })
	t.Cleanup(func() { store.SetBeforeJobPayloadWriteForTest(nil) })
	if got := diskGuardQueuedDispatch(ctx, worker, jobs, nil); len(got) != 1 || got[0].ID != "ready" {
		t.Fatalf("dispatched %+v; want only the review without a hold", got)
	}
	if slices.Contains(eventKinds(t, ctx, store, "due"), diskGuardReviewHeldEventKind) {
		t.Fatal("a retry hold that had just ended was reported as a review that cannot move")
	}
	if got := diskGuardQueuedDispatch(ctx, worker, jobs[:1], nil); len(got) != 1 {
		t.Fatalf("next pass dispatched %+v; want the review moved", got)
	}
}

// #3313: a remote limit that admits no run at all is named, not promised as a
// wait that ends by itself.
func TestReviewUnderAnImpossibleRemoteLimitNamesIt3313(t *testing.T) {
	for limit, want := range map[string]string{
		"cost_max_reserved_usd = 0\n":   "no compute-dollar ceiling is set",
		"cost_max_reserved_usd = 0.5\n": "one run reserves $1.00, more than its remote provider's whole limit of $0.50",
	} {
		ctx, store, worker := fallbackFixture(t, 20)
		paths, err := worker.configPaths()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(paths.ConfigFile)
		if err != nil {
			t.Fatal(err)
		}
		changed := strings.Replace(string(raw), "cost_max_reserved_usd = 100\n", limit, 1)
		if changed == string(raw) {
			t.Fatal("the fixture's limit was not found")
		}
		if err := os.WriteFile(paths.ConfigFile, []byte(changed), 0o600); err != nil {
			t.Fatal(err)
		}
		queueDiskGuardJob(t, ctx, store, "review", "rev-omp", "review", `,"model":"anthropic/claude-sonnet-5-5","review_requester":"usmle-app"`)
		if got := pendingIDs(t, ctx, worker); len(got) != 0 {
			t.Fatalf("pending = %v, want the review held", got)
		}
		msgs := messagesTo(t, ctx, store, "usmle-app")
		if len(msgs) != 1 || !strings.Contains(msgs[0].Body, want) || strings.Contains(msgs[0].Body, "by itself") {
			t.Fatalf("messages = %+v, want one naming %q", msgs, want)
		}
	}
}

// #3313: a review that may move but finds the remote budget full is told so,
// not that it is not eligible.
func TestReviewWaitingForRemoteBudgetSaysSo3313(t *testing.T) {
	ctx, store, worker := fallbackFixture(t, 20)
	var jobs []db.Job
	for i := range 5 {
		id := fmt.Sprintf("review-%d", i)
		queueDiskGuardJob(t, ctx, store, id, "rev-omp", "review", `,"model":"anthropic/claude-sonnet-5-5","review_requester":"usmle-app"`)
		job, err := store.GetJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, job)
	}
	if got := diskGuardQueuedDispatch(ctx, worker, jobs, nil); len(got) != 4 {
		t.Fatalf("dispatched %d reviews; want the 4 the budget has room for", len(got))
	}
	var held []string
	for _, m := range messagesTo(t, ctx, store, "usmle-app") {
		if strings.Contains(m.Body, "review-4") {
			held = append(held, m.Body)
		}
	}
	if len(held) != 1 || !strings.Contains(held[0], "waits for a free place in the remote provider's budget") {
		t.Fatalf("alerts for the waiting review = %q; want one naming the budget", held)
	}
	if slices.Contains(eventKinds(t, ctx, store, "review-4"), diskGuardReviewHeldEventKind) {
		t.Fatal("the budget wait used up the alert of a hold that does not end by itself")
	}
}
