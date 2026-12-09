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

const (
	routerPreferLine  = "checks_router_prefer = \"lizard\"\n"
	routerPreferRoute = "\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\nchecks_provider = \"anysandbox\"\n" + routerPreferLine
)

// newRouterPreferFixture is a producer review of owner/repo, routed to
// AnySandbox with checks_router_prefer = "lizard".
func newRouterPreferFixture(t *testing.T) *producerReviewFixture {
	t.Helper()
	key := filepath.Join(t.TempDir(), "anysandbox.key")
	if err := os.WriteFile(key, []byte("anysandbox-test-key-0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	checks := routerPreferRoute +
		"\n[remote_exec.anysandbox]\napi_key_file = \"" + key + "\"\ntemplate = \"omp-review-v2\"\nomp_template = \"omp-review-v2\"\nbase_url = \"https://anysandbox.example/e2b\"\ndomain = \"anysandbox.example\"\n"
	return newProducerReviewFixture(t, runtime.ShellRuntime, checks, workflow.JobRequest{ID: "producer-review", PullRequest: 3033})
}

// rewriteRouterPreferConfig replaces old with replacement in the fixture's
// config file.
func rewriteRouterPreferConfig(t *testing.T, f *producerReviewFixture, old, replacement string) {
	t.Helper()
	content, err := os.ReadFile(f.paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), old) {
		t.Fatalf("fixture config lacks %q", old)
	}
	if err := os.WriteFile(f.paths.ConfigFile, []byte(strings.Replace(string(content), old, replacement, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// #3033 review: removing the repository's whole route also takes the
// preference off a review routed under it while it is still queued, and
// leaves the backend and provider it was routed to.
func TestReviewChecksRouterPreferLeavesAQueuedReviewWhenTheRouteIsRemoved(t *testing.T) {
	f := newRouterPreferFixture(t)
	payload, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	job, payload, owned, err := f.worker.routeReviewChecks(f.ctx, f.job, payload)
	if err != nil || !owned || payload.ExecRouterPrefer != "lizard" {
		t.Fatalf("route: owned=%v err=%v router_prefer=%q; want lizard", owned, err, payload.ExecRouterPrefer)
	}
	// A route fixed at dispatch; a derived route is cleared whole instead
	// (TestDispatchScanClearsADerivedRouteWhenTheRouteIsRemoved).
	payload.ReviewChecksRouteDerived = false
	rewriteRouterPreferConfig(t, f, routerPreferRoute, "")
	if _, payload, owned, err = f.worker.routeReviewChecks(f.ctx, job, payload); err != nil || !owned || payload.ExecRouterPrefer != "" || payload.ExecProvider != config.RemoteExecProviderAnySandbox {
		t.Fatalf("after removing the route: owned=%v err=%v router_prefer=%q provider=%q; want the preference cleared, anysandbox kept", owned, err, payload.ExecRouterPrefer, payload.ExecProvider)
	}
	stored, storedPayload, events := f.jobAndEvents(t)
	if _, present := storedPayload["exec_router_prefer"]; present || storedPayload["exec_provider"] != config.RemoteExecProviderAnySandbox || !hasJobEvent(events, "review_backend_route_selected", "router_prefer cleared") {
		t.Fatalf("stored exec_router_prefer present=%v exec_provider=%v events=%+v; want it cleared and recorded", present, storedPayload["exec_provider"], events)
	}
	if view := providerSeenByProvision(t, f.worker, stored); view.Provider != config.RemoteExecProviderAnySandbox || view.RouterPrefer != "" {
		t.Fatalf("provision view provider=%q router_prefer=%q; want anysandbox without a preference", view.Provider, view.RouterPrefer)
	}
}

// #3033: a repository's checks_router_prefer rides the routed review's
// payload into the anysandbox provider view the sandbox is created from, and
// deleting the line takes it off a review that is still queued. A payload
// carrying a preference for any other provider is refused, not sent.
func TestReviewChecksRouterPreferReachesOnlyTheAnySandboxView(t *testing.T) {
	f := newRouterPreferFixture(t)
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

	rewriteRouterPreferConfig(t, f, routerPreferLine, "")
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

// #3033 review: the preference reaches the provider through the production
// backend factory (defaultExecutionBackend), not only through a substituted
// one, and a route without it sends no header.
func TestRemoteReviewSendsTheRouterPreferenceThroughTheBackendFactory(t *testing.T) {
	for _, prefer := range []string{"lizard,e2b", ""} {
		anySandbox := func(controlURL string) string {
			key := filepath.Join(t.TempDir(), "anysandbox.key")
			if err := os.WriteFile(key, []byte(remoteLifecycleAPIKey+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			route := "\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\nchecks_provider = \"anysandbox\"\n"
			if prefer != "" {
				route += "checks_router_prefer = \"" + prefer + "\"\n"
			}
			return route + "\n[remote_exec.anysandbox]\napi_key_file = \"" + key + "\"\ntemplate = \"template-GITMOOT-IMPL\"\nbase_url = \"" + controlURL + "\"\ndomain = \"anysandbox.example\"\ncost_max_reserved_usd = 25.0\ncost_per_attempt_usd = 0.5\n"
		}
		outcome := runRemoteReviewAgainstProviderWith(t, nil, anySandbox, nil)
		if len(outcome.createRequests) == 0 || len(outcome.attempts) == 0 || outcome.attempts[0].Provider != config.RemoteExecProviderAnySandbox {
			t.Fatalf("router_prefer %q: creates=%d attempts=%+v; want an anysandbox provision\nevents:\n%s", prefer, len(outcome.createRequests), outcome.attempts, outcome.trail())
		}
		for _, create := range outcome.createRequests {
			if create.RouterPrefer != prefer {
				t.Fatalf("create header %q, want %q\nevents:\n%s", create.RouterPrefer, prefer, outcome.trail())
			}
		}
	}
}
