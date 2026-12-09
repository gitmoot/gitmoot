//go:build e2e

package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// appendReviewChecksConfig appends config to the fixture home's config file.
func appendReviewChecksConfig(t *testing.T, paths config.Paths, body string) {
	t.Helper()
	file, err := os.OpenFile(paths.ConfigFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := io.WriteString(file, body)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatal(err)
	}
}

// producerReviewFixture is a remote-review fixture whose review was enqueued
// the way every producer other than the dispatch verbs enqueues one (native PR
// fan-out, comment-triggered): a plain Mailbox request with
// no exec_backend, exec_provider or exec_template. It records the backend
// and provider view the worker provisioned with.
type producerReviewFixture struct {
	*remoteReviewAdmissionFixture
	backends []execbackend.Backend
	views    []config.RemoteExecConfig
}

func newProducerReviewFixture(t *testing.T, runtimeName, checksConfig string, request workflow.JobRequest) *producerReviewFixture {
	t.Helper()
	base := newRemoteReviewAdmissionFixture(t, runtimeName)
	appendReviewChecksConfig(t, base.paths, checksConfig)
	request.Agent = "remote-review-agent"
	request.Action = "review"
	request.Repo = "owner/repo"
	request.Instructions = "review the exact head"
	if request.PullRequest != 0 {
		request.HeadSHA = base.head
		request.Branch = "remote-review-admission"
		request.ReviewPurpose = db.DefaultReviewPurpose
	}
	job, err := workflow.NewMailbox(base.store).Enqueue(base.ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &producerReviewFixture{remoteReviewAdmissionFixture: base}
	// A routed review passes the CI gate since #3048: green CI keeps these
	// tests about routing.
	base.github.checks = []github.PullRequestCheck{{Name: "build", State: "success", Bucket: "pass"}}
	fixture.job = job
	fixture.worker.ExecutionBackendFactory = func(backend execbackend.Backend, cfg config.RemoteExecConfig) (execbackend.ExecutionBackend, error) {
		fixture.backends = append(fixture.backends, backend)
		fixture.views = append(fixture.views, cfg)
		return fixture.backend, nil
	}
	return fixture
}

// jobAndEvents returns the stored job, its payload as JSON fields (read by
// name so this test compiles against payloads without the #2316 fields) and
// its events.
func (f *producerReviewFixture) jobAndEvents(t *testing.T) (db.Job, map[string]any, []db.JobEvent) {
	t.Helper()
	job, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
		t.Fatal(err)
	}
	events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	return job, payload, events
}

func hasJobEvent(events []db.JobEvent, kind string, contains ...string) bool {
	for _, event := range events {
		if event.Kind != kind {
			continue
		}
		matched := true
		for _, want := range contains {
			matched = matched && strings.Contains(event.Message, want)
		}
		if matched {
			return true
		}
	}
	return false
}

const producerChecksE2B = "\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\nchecks_template = \"swift-tmpl\"\n"

// A review enqueued with no backend by a producer other than the dispatch
// verbs, of a repository with checks_backend = "remote", provisions remotely
// with checks_template. Before #2316's fix it was forced local.
func TestReviewChecksRoutingAppliesToReviewEnqueuedWithoutBackend(t *testing.T) {
	f := newProducerReviewFixture(t, runtime.ShellRuntime, producerChecksE2B, workflow.JobRequest{
		ID: "producer-review", PullRequest: 2238,
	})
	f.run(t)

	if len(f.backends) != 1 || f.backends[0] != execbackend.Remote {
		t.Fatalf("provisioned backends %v; want exactly one remote provision", f.backends)
	}
	view := f.views[0]
	if view.Provider != config.RemoteExecProviderE2B || view.E2BTemplate != "swift-tmpl" || view.E2BOMPTemplate != "swift-tmpl" {
		t.Fatalf("provider view provider=%q e2b_template=%q e2b_omp_template=%q; want e2b with swift-tmpl for every runtime",
			view.Provider, view.E2BTemplate, view.E2BOMPTemplate)
	}
	if f.backend.provisionCalls != 1 {
		t.Fatalf("Provision calls = %d; want 1", f.backend.provisionCalls)
	}
	_, payload, events := f.jobAndEvents(t)
	if payload["exec_backend"] != "remote" || payload["exec_template"] != "swift-tmpl" || payload["review_checks_routed"] != true {
		t.Fatalf("stored payload exec_backend=%v exec_template=%v review_checks_routed=%v; want remote, swift-tmpl, true",
			payload["exec_backend"], payload["exec_template"], payload["review_checks_routed"])
	}
	if provider, present := payload["exec_provider"]; present && provider != "" {
		t.Fatalf("e2b provider must be stored as absent, got %v", provider)
	}
	if !hasJobEvent(events, "review_backend_route_selected", "source=repo_checks", "template=swift-tmpl") {
		t.Fatalf("missing repo_checks route event: %+v", events)
	}
}

// #2861: a merged-tree route persists the workspace notice onto the queued
// review exactly once, and a review routed before checks_upload was set is
// re-routed to gain it, so no merged-tree reviewer reads its synthetic HEAD
// as a defect.
func TestReviewChecksRoutingMergedTreeAddsWorkspaceNoticeOnce(t *testing.T) {
	f := newProducerReviewFixture(t, runtime.ShellRuntime, producerChecksE2B, workflow.JobRequest{
		ID: "producer-review", PullRequest: 2238,
	})
	payload, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	job, payload, owned, err := f.worker.routeReviewChecks(f.ctx, f.job, payload)
	if err != nil || !owned || strings.Contains(payload.Instructions, mergedTreeReviewNotice) {
		t.Fatalf("plain route: owned=%v err=%v notice present=%v", owned, err, strings.Contains(payload.Instructions, mergedTreeReviewNotice))
	}
	appendReviewChecksConfig(t, f.paths, "checks_upload = \"merged-tree\"\n")
	for range 2 {
		job, payload, owned, err = f.worker.routeReviewChecks(f.ctx, job, payload)
		if err != nil || !owned {
			t.Fatalf("merged-tree route: owned=%v err=%v", owned, err)
		}
	}
	stored, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	storedPayload, err := daemonJobPayload(stored)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(storedPayload.Instructions, mergedTreeReviewNotice); got != 1 || !strings.HasPrefix(storedPayload.Instructions, "review the exact head") {
		t.Fatalf("stored instructions carry the notice %d times, want once after the original brief:\n%s", got, storedPayload.Instructions)
	}
	if storedPayload.ReviewChecksUpload != config.ReviewChecksUploadMergedTree {
		t.Fatalf("stored review_checks_upload = %q, want %q", storedPayload.ReviewChecksUpload, config.ReviewChecksUploadMergedTree)
	}
}

// #2861 review: a review routed as a merged-tree upload whose repository no
// longer sets checks_upload is refused at provisioning, never given a
// GitHub-fetching source in its place.
func TestMergedTreeReviewRefusedWhenConfigurationNoLongerSetsIt(t *testing.T) {
	f := newProducerReviewFixture(t, runtime.ShellRuntime, producerChecksE2B, workflow.JobRequest{
		ID: "producer-review", PullRequest: 2238,
	})
	payload, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	job := f.job
	if source, _, err := f.worker.mergedTreeReviewSourceFor(f.ctx, job); source != nil || err != nil {
		t.Fatalf("unrouted review: source=%v err=%v; want neither", source, err)
	}
	payload.ReviewChecksUpload = config.ReviewChecksUploadMergedTree
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	job.Payload = string(encoded)
	source, _, err := f.worker.mergedTreeReviewSourceFor(f.ctx, job)
	if source != nil || err == nil || !strings.Contains(err.Error(), "no longer sets") {
		t.Fatalf("source=%v err=%v; want a refusal naming the missing checks_upload", source, err)
	}
}

// #2861 round 2: a review a dispatch verb routed keeps its upload policy.
// Rerouting after the configured exclusions change, or after checks_upload
// is removed while checks_backend stays, refuses it instead of overwriting
// the policy; provisioning refuses a payload whose policy the configuration
// does not set exactly.
func TestMergedTreeReviewKeepsItsRoutedUploadPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, f *producerReviewFixture)
	}{
		{"exclusions added", func(t *testing.T, f *producerReviewFixture) {
			appendReviewChecksConfig(t, f.paths, "checks_upload_exclude = [\"output/\"]\n")
		}},
		{"checks_upload removed", func(t *testing.T, f *producerReviewFixture) {
			raw, err := os.ReadFile(f.paths.ConfigFile)
			if err != nil {
				t.Fatal(err)
			}
			without := strings.Replace(string(raw), "checks_upload = \"merged-tree\"\n", "", 1)
			if without == string(raw) {
				t.Fatal("fixture configuration does not set checks_upload")
			}
			if err := os.WriteFile(f.paths.ConfigFile, []byte(without), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProducerReviewFixture(t, runtime.ShellRuntime, producerChecksE2B, workflow.JobRequest{
				ID: "producer-review", PullRequest: 2238,
			})
			appendReviewChecksConfig(t, f.paths, "checks_upload = \"merged-tree\"\n")
			payload, err := daemonJobPayload(f.job)
			if err != nil {
				t.Fatal(err)
			}
			job, payload, owned, err := f.worker.routeReviewChecks(f.ctx, f.job, payload)
			if err != nil || !owned || payload.ReviewChecksUpload != config.ReviewChecksUploadMergedTree {
				t.Fatalf("first route: owned=%v err=%v upload=%q", owned, err, payload.ReviewChecksUpload)
			}
			tc.change(t, f)
			// A dispatch verb's route is pinned; a derived one follows the
			// configuration while queued (#3048,
			// TestDispatchScanReroutesADerivedRouteWhenTheProviderChanges).
			payload.ReviewChecksRouteDerived = false
			_, rerouted, _, err := f.worker.routeReviewChecks(f.ctx, job, payload)
			if err == nil || !strings.Contains(err.Error(), "no longer sets") {
				t.Fatalf("reroute err = %v, want the routed policy kept and the review refused", err)
			}
			if !uploadPolicyMatches(rerouted, config.ReviewChecksRoute{Upload: config.ReviewChecksUploadMergedTree}) {
				t.Fatalf("reroute rewrote the policy to %q %v %q", rerouted.ReviewChecksUpload, rerouted.ReviewChecksUploadExclude, rerouted.ReviewChecksUploadGate)
			}
			stored, err := f.store.GetJob(f.ctx, f.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if source, _, err := f.worker.mergedTreeReviewSourceFor(f.ctx, stored); source != nil || err == nil || !strings.Contains(err.Error(), "no longer sets") {
				t.Fatalf("provisioning source=%v err=%v; want a refusal", source, err)
			}
		})
	}
}

// checks_provider = "sandboxd" is adopted by a review that names no provider.
func TestReviewChecksRoutingProducerReviewAdoptsSandboxdProvider(t *testing.T) {
	sandboxdKey := t.TempDir() + "/sandboxd.key"
	if err := os.WriteFile(sandboxdKey, []byte("sandboxd-test-key-0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	checks := "\n[remote_exec.sandboxd]\napi_key_file = \"" + sandboxdKey + "\"\ntemplate = \"review-arm64\"\nbase_url = \"https://sandboxd.example:8443\"\nenvd_base_url = \"https://sandboxd.example:8443\"\nmax_concurrent = 1\ncost_max_reserved_usd = 5.0\ncost_per_attempt_usd = 0.5\n" +
		"\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\nchecks_provider = \"sandboxd\"\nchecks_template = \"swift-arm64\"\n"
	f := newProducerReviewFixture(t, runtime.ShellRuntime, checks, workflow.JobRequest{
		ID: "producer-review-sandboxd", PullRequest: 2238,
	})
	f.run(t)

	if len(f.views) != 1 || f.backends[0] != execbackend.Remote {
		t.Fatalf("provisioned backends %v; want exactly one remote provision", f.backends)
	}
	if view := f.views[0]; view.Provider != "sandboxd" || view.E2BTemplate != "swift-arm64" {
		t.Fatalf("provider view provider=%q e2b_template=%q; want sandboxd with swift-arm64", view.Provider, view.E2BTemplate)
	}
	if _, payload, _ := f.jobAndEvents(t); payload["exec_provider"] != "sandboxd" || payload["exec_template"] != "swift-arm64" {
		t.Fatalf("stored payload exec_provider=%v exec_template=%v; want sandboxd, swift-arm64", payload["exec_provider"], payload["exec_template"])
	}
}

// A review that pins itself local is refused with the setting named, never run
// locally and never provisioned.
func TestReviewChecksRoutingRefusesProducerReviewPinnedLocal(t *testing.T) {
	local := string(execbackend.Local)
	f := newProducerReviewFixture(t, runtime.ShellRuntime, producerChecksE2B, workflow.JobRequest{
		ID: "producer-review-local", PullRequest: 2238, ExecBackend: &local,
	})
	f.run(t)

	if len(f.backends) != 0 {
		t.Fatalf("a review pinned local on a checks-routed repo reached the backend factory: %v", f.backends)
	}
	job, _, events := f.jobAndEvents(t)
	if job.State != string(workflow.JobFailed) {
		t.Fatalf("job state %q; want failed", job.State)
	}
	if !hasJobEvent(events, string(workflow.JobFailed), "exec_backend local refused", "checks_backend") {
		t.Fatalf("failure does not explain the checks_backend setting: %+v", events)
	}
}

// Without checks_template an omp review provisions e2b_omp_template; the
// fixture's provider sets only e2b_template, so the worker refuses the omp
// review naming the gap instead of failing at provisioning.
func TestReviewChecksRoutingRefusesProducerReviewWithoutRuntimeTemplate(t *testing.T) {
	f := newProducerReviewFixture(t, runtime.OmpRuntime,
		"\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\n",
		workflow.JobRequest{ID: "producer-review-template", PullRequest: 2238})
	f.run(t)

	if len(f.backends) != 0 {
		t.Fatalf("an omp review with no omp template reached the backend factory: %v", f.backends)
	}
	job, _, events := f.jobAndEvents(t)
	if job.State != string(workflow.JobFailed) {
		t.Fatalf("job state %q; want failed", job.State)
	}
	if !hasJobEvent(events, string(workflow.JobFailed), "owner/repo", `"omp"`, "no e2b_omp_template", "checks_template is unset") {
		t.Fatalf("failure does not name the runtime-dependent template gap: %+v", events)
	}
}
