package cli

import (
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
)

// --exec-provider anysandbox is stored on the job and implies the remote
// backend. The configured AnySandbox domain reaches the client only as the
// fallback envd domain: nothing here may install a resolver that overrides
// the domain a create response names, because AnySandbox answers e2b.app for
// a sandbox E2B runs (#2917).
func TestAnySandboxOptInKeepsTheResponseDomain2852(t *testing.T) {
	provider, backend, err := requestExecProvider("anysandbox", nil)
	if err != nil {
		t.Fatalf("requestExecProvider(anysandbox): %v", err)
	}
	if provider != config.RemoteExecProviderAnySandbox || backend == nil || *backend != "remote" {
		t.Fatalf("requestExecProvider(anysandbox) = %q, %v; want anysandbox on the remote backend", provider, backend)
	}
	cfg := config.RemoteExecConfig{AnySandbox: &config.AnySandboxProviderConfig{
		APIKeyFile: "/k", Template: "t", BaseURL: "http://127.0.0.1:7700/gitmoot/anysandbox/e2b", Domain: "anysandbox.app",
	}}
	view, err := cfg.ForProvider(provider)
	if err != nil {
		t.Fatal(err)
	}
	if view.E2BDomain != "anysandbox.app" {
		t.Fatalf("view.E2BDomain = %q, want the anysandbox.app fallback", view.E2BDomain)
	}
	if options := remoteEnvdOptions(view, nil); options.EndpointResolver != nil || options.FixedHostRouting {
		t.Fatalf("envd options = %+v, want no resolver so the response's domain is used", options)
	}
}
