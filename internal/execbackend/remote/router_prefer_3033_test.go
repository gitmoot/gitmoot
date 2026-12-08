package remote

import (
	"context"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
)

// #3033: a backend built with a router preference sends it on the job
// sandbox's create request, and one built without sends no header at all, so
// cloud E2B never sees AnySandbox's routing header.
func TestRemoteProvisionSendsTheRouterPreferenceOnlyWhenSet(t *testing.T) {
	for _, prefer := range []string{"lizard,e2b", ""} {
		harness := newProviderHarness(t)
		client, err := e2b.NewClient("api-key-GITMOOT-IMPL", e2b.Options{BaseURL: harness.control.URL, HTTPClient: harness.control.Client()})
		if err != nil {
			t.Fatal(err)
		}
		backend, err := NewBackend(client, Options{
			TemplateID: "template-test",
			Envd: e2b.EnvdOptions{
				HTTPClient:       harness.envd.Client(),
				EndpointResolver: func(string, int) string { return harness.envd.URL },
			},
			RouterPrefer: prefer,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-1", TTL: time.Minute}); err != nil {
			t.Fatal(err)
		}
		if got := harness.lastCreate().RouterPrefer; got != prefer {
			t.Fatalf("create %s header = %q, want %q", e2b.RouterPreferHeader, got, prefer)
		}
	}
}
