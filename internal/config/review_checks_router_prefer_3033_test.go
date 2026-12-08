package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #3033: checks_router_prefer is normalized to the header value and accepted
// only on an AnySandbox route; anywhere else it is refused on that repository
// alone, never silently dropped or sent to another provider.
func TestReviewChecksRouterPreferIsAnAnySandboxOnlySetting(t *testing.T) {
	key := filepath.Join(t.TempDir(), "anysandbox.key")
	if err := os.WriteFile(key, []byte("anysandbox-test-key-0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths := writeReviewChecksConfig(t, `[remote_exec.anysandbox]
api_key_file = "`+key+`"
template = "omp-review-v2"
base_url = "https://anysandbox.example/e2b"
domain = "anysandbox.example"

[repos."o/lizard".review]
checks_backend = "remote"
checks_provider = "anysandbox"
checks_router_prefer = " lizard , e2b "

[repos."o/plain".review]
checks_backend = "remote"
checks_provider = "anysandbox"

[repos."o/e2b".review]
checks_backend = "remote"
checks_router_prefer = "lizard"

[repos."o/nobackend".review]
checks_provider = "anysandbox"
checks_router_prefer = "lizard"

[repos."o/empty".review]
checks_backend = "remote"
checks_provider = "anysandbox"
checks_router_prefer = ""

[repos."o/bad".review]
checks_backend = "remote"
checks_provider = "anysandbox"
checks_router_prefer = "lizard,,e2b"
`)
	cfg, err := LoadReviewConfig(paths)
	if err != nil {
		t.Fatalf("checks routing errors must stay per repository, got load error %v", err)
	}
	route, err := cfg.ChecksRoute("o/lizard")
	if err != nil || route.Provider != RemoteExecProviderAnySandbox || route.RouterPrefer != "lizard,e2b" {
		t.Fatalf("o/lizard route = %+v, %v; want anysandbox with router_prefer lizard,e2b", route, err)
	}
	if route, err := cfg.ChecksRoute("o/plain"); err != nil || route.RouterPrefer != "" {
		t.Fatalf("o/plain route = %+v, %v; want no router preference", route, err)
	}
	for repo, want := range map[string]string{
		"o/e2b":       `requires checks_provider = "anysandbox", not "e2b"`,
		"o/nobackend": "require checks_backend",
		"o/empty":     "must name at least one backend",
		"o/bad":       `backend "" must be a lowercase name`,
	} {
		if _, err := cfg.ChecksRoute(repo); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s route error = %v; want %q", repo, err, want)
		}
	}
}
