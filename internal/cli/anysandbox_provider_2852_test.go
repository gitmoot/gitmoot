package cli

import (
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
)

// --exec-provider anysandbox is stored on the job and implies the remote
// backend, and the sandbox's envd (which receives its access token) is
// reached on the AnySandbox domain, not E2B's.
func TestAnySandboxOptInRoutesEnvdToItsDomain2852(t *testing.T) {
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
	options := remoteEnvdOptions(view, nil)
	if options.EndpointResolver == nil || options.FixedHostRouting {
		t.Fatalf("envd options = %+v, want a per-sandbox host resolver", options)
	}
	if got := options.EndpointResolver("sbx1", 49983); got != "https://49983-sbx1.anysandbox.app" {
		t.Fatalf("envd endpoint = %q, want https://49983-sbx1.anysandbox.app", got)
	}
}
