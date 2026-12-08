//go:build e2e

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #3033: a repository's checks_router_prefer rides the routed review's
// payload into the anysandbox provider view the sandbox is created from, and
// deleting the line takes it off a review that is still queued. A payload
// carrying a preference for any other provider is refused, not sent.
func TestReviewChecksRouterPreferReachesOnlyTheAnySandboxView(t *testing.T) {
	key := filepath.Join(t.TempDir(), "anysandbox.key")
	if err := os.WriteFile(key, []byte("anysandbox-test-key-0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	const preferLine = "checks_router_prefer = \"lizard\"\n"
	checks := "\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\nchecks_provider = \"anysandbox\"\n" + preferLine +
		"\n[remote_exec.anysandbox]\napi_key_file = \"" + key + "\"\ntemplate = \"omp-review-v2\"\nomp_template = \"omp-review-v2\"\nbase_url = \"https://anysandbox.example/e2b\"\ndomain = \"anysandbox.example\"\n"
	f := newProducerReviewFixture(t, runtime.ShellRuntime, checks, workflow.JobRequest{ID: "producer-review", PullRequest: 3033})
	payload, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	job, payload, owned, err := f.worker.routeReviewChecks(f.ctx, f.job, payload)
	if err != nil || !owned || payload.ExecProvider != config.RemoteExecProviderAnySandbox || payload.ExecRouterPrefer != "lizard" {
		t.Fatalf("route: owned=%v err=%v provider=%q router_prefer=%q; want anysandbox with lizard", owned, err, payload.ExecProvider, payload.ExecRouterPrefer)
	}
	stored, storedPayload, events := f.jobAndEvents(t)
	if storedPayload["exec_router_prefer"] != "lizard" || !hasJobEvent(events, "review_backend_route_selected", "provider=anysandbox", "router_prefer=lizard") {
		t.Fatalf("stored exec_router_prefer=%v events=%+v; want lizard persisted and named in the route event", storedPayload["exec_router_prefer"], events)
	}
	if view := providerSeenByProvision(t, f.worker, stored); view.Provider != config.RemoteExecProviderAnySandbox || view.RouterPrefer != "lizard" {
		t.Fatalf("provision view provider=%q router_prefer=%q; want anysandbox with lizard", view.Provider, view.RouterPrefer)
	}

	content, err := os.ReadFile(f.paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), preferLine) {
		t.Fatal("fixture config lost the router preference line")
	}
	if err := os.WriteFile(f.paths.ConfigFile, []byte(strings.Replace(string(content), preferLine, "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, payload, owned, err = f.worker.routeReviewChecks(f.ctx, job, payload); err != nil || !owned || payload.ExecRouterPrefer != "" {
		t.Fatalf("route after removing the line: owned=%v err=%v router_prefer=%q; want it cleared", owned, err, payload.ExecRouterPrefer)
	}
	stored, _, _ = f.jobAndEvents(t)
	if view := providerSeenByProvision(t, f.worker, stored); view.Provider != config.RemoteExecProviderAnySandbox || view.RouterPrefer != "" {
		t.Fatalf("provision view after removal provider=%q router_prefer=%q; want anysandbox without a preference", view.Provider, view.RouterPrefer)
	}

	misrouted := payload
	misrouted.ExecProvider = ""
	misrouted.ExecRouterPrefer = "lizard"
	if _, _, err := f.worker.resolveExecutionBackendForJob(stored, misrouted); err == nil || !strings.Contains(err.Error(), `requires provider "anysandbox"`) {
		t.Fatalf("e2b job with a router preference resolved: %v; want refusal", err)
	}
}
