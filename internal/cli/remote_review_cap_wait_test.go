//go:build e2e

package cli

import (
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// markChecksRouted writes the #2316 payload keys as raw JSON, so this test
// compiles on main and fails there for the behaviour, not the build.
func markChecksRouted(t *testing.T, f *remoteReviewAdmissionFixture, template string) {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(f.job.Payload), &payload); err != nil {
		t.Fatal(err)
	}
	payload["review_checks_routed"] = true
	payload["exec_template"] = template
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}
	job, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.job = job
	// Checks-routed reviews pass the CI gate since #3048: green CI keeps
	// these tests about the provider cap.
	f.github.checks = []github.PullRequestCheck{{Name: "build", State: "success", Bucket: "pass"}}
}

func TestChecksRoutedReviewWaitsForFullCapThenIsAdmitted(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	markChecksRouted(t, f, "swift-tmpl")
	var templates []string
	f.worker.ExecutionBackendFactory = func(_ execbackend.Backend, cfg config.RemoteExecConfig) (execbackend.ExecutionBackend, error) {
		f.factoryCalls++
		templates = append(templates, cfg.E2BTemplate)
		return f.backend, nil
	}
	f.backend.provisionErr = &db.ExecBackendCapRefusal{Clause: "concurrency", LiveCount: 2, MaxConcurrent: 2}
	f.run(t)

	waiting, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if waiting.State != string(workflow.JobQueued) {
		t.Fatalf("cap-full checks-routed review state = %s; want queued (waiting), not failed", waiting.State)
	}
	if len(templates) != 1 || templates[0] != "swift-tmpl" {
		t.Fatalf("provisioned with templates %v; want the repository's checks_template", templates)
	}
	var held map[string]any
	if err := json.Unmarshal([]byte(waiting.Payload), &held); err != nil {
		t.Fatal(err)
	}
	if held["blocker_retry_at"] == nil || held["remote_cap_wait_since"] == nil {
		t.Fatalf("waiting payload has no hold: %v", held)
	}
	// The refusal takes a place in its provider's line, so a newcomer's
	// reservation there leaves it room (#3079).
	provider := ""
	remoteCapWaiters.mu.Lock()
	for name, byJob := range remoteCapWaiters.waiters {
		if byJob[f.job.ID] != nil {
			provider = name
		}
	}
	remoteCapWaiters.mu.Unlock()
	if provider == "" {
		t.Fatal("cap-refused review holds no place in any provider's line")
	}
	headroom := -1
	probe := errors.New("probe")
	_ = remoteCapWaiters.reserve(provider, "newcomer-probe", time.Now(), remoteReviewCapWaitLiveWindow(), nil, func(h int) error { headroom = h; return probe })
	if headroom < 1 {
		t.Fatalf("a newcomer on %s leaves %d places; want room for the cap-refused review", provider, headroom)
	}
	if !queuedJobBlockerHeld(waiting, time.Now()) {
		t.Fatal("waiting review is not held from the next scheduler tick")
	}
	events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	sawWaiting := false
	for _, event := range events {
		if event.Kind == "remote_review_cap_waiting" && strings.Contains(event.Message, "capacity") {
			sawWaiting = true
		}
	}
	if !sawWaiting {
		t.Fatalf("no visible waiting event: %+v", events)
	}

	// Still full: more refusals update the one waiting row instead of adding
	// three rows each (#3364).
	countKinds := func() map[string]int {
		counts := map[string]int{}
		for _, event := range events {
			counts[event.Kind]++
		}
		return counts
	}
	first := countKinds()
	if first["remote_review_cap_waiting"] != 1 || first["running"] != 1 || first["effective_runtime"]+first["runtime_override"] != 1 {
		t.Fatalf("first refusal rows = %v", first)
	}
	for range 3 {
		f.job = waiting
		f.run(t)
		if waiting, err = f.store.GetJob(f.ctx, f.job.ID); err != nil {
			t.Fatal(err)
		}
	}
	if events, err = f.store.ListJobEvents(f.ctx, f.job.ID); err != nil {
		t.Fatal(err)
	}
	if again := countKinds(); !maps.Equal(first, again) {
		t.Fatalf("rows after three more refusals = %v, want %v", again, first)
	}
	if last := events[len(events)-1]; last.Kind != "remote_review_cap_waiting" ||
		!strings.Contains(last.Message, remoteReviewCapWaitPermit(waiting.LifecycleGeneration)) {
		t.Fatalf("last row = %+v, want the newest refusal, permitting lifecycle %d", last, waiting.LifecycleGeneration)
	}

	// CI went back to pending once in between, then the review was refused for
	// capacity again: its running row must stay and end that checks wait.
	if err := f.store.AddJobEvent(f.ctx, db.JobEvent{JobID: f.job.ID, Kind: remoteReviewAvoidedEventPrefix + remoteReviewAvoidedCIPending, Message: "CI pending"}); err != nil {
		t.Fatal(err)
	}
	f.job = waiting
	f.run(t)
	if waiting, err = f.store.GetJob(f.ctx, f.job.ID); err != nil {
		t.Fatal(err)
	}
	if events, err = f.store.ListJobEvents(f.ctx, f.job.ID); err != nil {
		t.Fatal(err)
	}
	if window, open := reviewChecksWaitFromEvents(events); open {
		t.Fatalf("a review waiting for capacity still waits for its checks: %+v", window)
	}

	// The end of the wait is recorded on the running review.
	f.worker.clearRemoteReviewCapWait(f.ctx, waiting, "anysandbox")
	if events, err = f.store.ListJobEvents(f.ctx, f.job.ID); err != nil {
		t.Fatal(err)
	}
	if last := events[len(events)-1]; last.Kind != "remote_review_cap_admitted" || !strings.Contains(last.Message, "after waiting") {
		t.Fatalf("last row = %+v, want the end of the wait", last)
	}
	if waiting, err = f.store.GetJob(f.ctx, f.job.ID); err != nil {
		t.Fatal(err)
	}

	// A slot frees: the next tick (after the hold) admits it to provisioning
	// again instead of refusing it as a second cloud attempt.
	freed := errors.New("slot freed; probe stops after Provision")
	f.backend.provisionErr = freed
	f.job = waiting
	f.run(t)
	if f.backend.provisionCalls != 6 {
		t.Fatalf("provision calls = %d; want the waiting review admitted again", f.backend.provisionCalls)
	}
	// That retry failed for another reason and was not requeued for
	// capacity, so it must not keep holding a place (#3079 r6).
	remoteCapWaiters.mu.Lock()
	for name, byJob := range remoteCapWaiters.waiters {
		if byJob[f.job.ID] != nil {
			remoteCapWaiters.mu.Unlock()
			t.Fatalf("a review that failed without a capacity requeue still holds a place on %s", name)
		}
	}
	remoteCapWaiters.mu.Unlock()
	events, err = f.store.ListJobEvents(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.HasPrefix(event.Kind, "remote_review_admission_avoided_") && event.Message != "CI pending" {
			t.Fatalf("admitted retry was refused: %+v", event)
		}
	}
}

func TestChecksRoutedReviewCapWaitIsBounded(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	markChecksRouted(t, f, "")
	f.backend.provisionErr = &db.ExecBackendCapRefusal{Clause: "concurrency", LiveCount: 2, MaxConcurrent: 2}
	f.run(t)
	waiting, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if waiting.State != string(workflow.JobQueued) {
		t.Fatalf("first refusal state = %s; want queued", waiting.State)
	}
	// Start the wait two days ago: far past any job timeout.
	var aged map[string]any
	if err := json.Unmarshal([]byte(waiting.Payload), &aged); err != nil {
		t.Fatal(err)
	}
	aged["remote_cap_wait_since"] = time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339Nano)
	encoded, err := json.Marshal(aged)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}
	if waiting, err = f.store.GetJob(f.ctx, f.job.ID); err != nil {
		t.Fatal(err)
	}
	f.job = waiting
	f.run(t)
	failed, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != string(workflow.JobFailed) {
		t.Fatalf("expired wait state = %s; want failed", failed.State)
	}
	events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Kind == "failed" && strings.Contains(event.Message, "still full") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expired wait has no clear failure reason: %+v", events)
	}
}

// #2439: a remote review that was NOT checks-routed (an agent or dispatch that
// runs reviews remotely, e.g. a repository whose reviews must not run on the
// host) also waits on a full cap instead of failing with a PR comment for a
// review that never ran.
func TestExplicitRemoteReviewWaitsForFullCap(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	f.backend.provisionErr = &db.ExecBackendCapRefusal{Clause: "concurrency", LiveCount: 4, MaxConcurrent: 4}
	f.run(t)
	waiting, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if waiting.State != string(workflow.JobQueued) || !queuedJobBlockerHeld(waiting, time.Now()) {
		t.Fatalf("cap-full remote review state = %s (held=%v); want queued and held", waiting.State, queuedJobBlockerHeld(waiting, time.Now()))
	}
	// A slot frees: the next tick admits it to provisioning again instead of
	// refusing it as a second cloud attempt, as for the checks-routed review.
	f.backend.provisionErr = errors.New("slot freed; probe stops after Provision")
	f.job = waiting
	f.run(t)
	if f.backend.provisionCalls != 2 {
		t.Fatalf("provision calls = %d; want the waiting review admitted again", f.backend.provisionCalls)
	}
	events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.HasPrefix(event.Kind, "remote_review_admission_avoided_") {
			t.Fatalf("admitted retry was refused: %+v", event)
		}
	}
	// An unconfigured cap never frees, so it still fails at once.
	g := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	g.backend.provisionErr = &db.ExecBackendCapRefusal{Clause: "unconfigured"}
	g.run(t)
	failed, err := g.store.GetJob(g.ctx, g.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != string(workflow.JobFailed) {
		t.Fatalf("unconfigured-cap review state = %s; want failed", failed.State)
	}
}
