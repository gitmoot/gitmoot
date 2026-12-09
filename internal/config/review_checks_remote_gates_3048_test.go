package config

import (
	"strings"
	"testing"
)

// #3048: a checks route keeps the remote stale-head and CI-green gates unless
// the repository opts out with checks_remote_gates = "skip"; any other value,
// or the key without a remote checks_backend, is refused on that repository.
func TestReviewChecksRemoteGatesIsAnExplicitPerRepositoryOptOut(t *testing.T) {
	paths := writeReviewChecksConfig(t, `[repos."o/gated".review]
checks_backend = "remote"

[repos."o/skip".review]
checks_backend = "remote"
checks_remote_gates = "skip"

[repos."o/bad".review]
checks_backend = "remote"
checks_remote_gates = "off"

[repos."o/nobackend".review]
checks_remote_gates = "skip"
`)
	cfg, err := LoadReviewConfig(paths)
	if err != nil {
		t.Fatalf("checks routing errors must stay per repository, got load error %v", err)
	}
	if route, err := cfg.ChecksRoute("o/gated"); err != nil || !route.Enabled() || route.SkipRemoteGates {
		t.Fatalf("o/gated route = %+v, %v; want a route that keeps the gates", route, err)
	}
	if route, err := cfg.ChecksRoute("o/skip"); err != nil || !route.Enabled() || !route.SkipRemoteGates {
		t.Fatalf("o/skip route = %+v, %v; want a route that skips the gates", route, err)
	}
	for repo, want := range map[string]string{
		"o/bad":       `unsupported checks_remote_gates "off"`,
		"o/nobackend": "require checks_backend",
	} {
		if _, err := cfg.ChecksRoute(repo); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s route error = %v; want %q", repo, err, want)
		}
	}
}
