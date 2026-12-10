package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #3133 r2-r4: checks_remote_gates = "skip" turns the remote gates off, and
// no reading of a file TOML rejects can tell a real assignment from a sample
// in a string, a nested key, a duplicate, or a line a sample header moved to
// another table. So a broken file never sets the opt-out: the gates stay on
// while the rest of the route still loads, and a valid file skips them.
func TestInvalidConfigNeverTurnsTheRemoteGatesOff(t *testing.T) {
	// The repeated key makes the file invalid TOML elsewhere in the table.
	const invalid = "remote_require_ci_green = true\nremote_require_ci_green = true\n"
	sample := func(text string) string {
		return "notes = \"\"\"\n" + text + "\n\"\"\"\n"
	}
	for name, tc := range map[string]struct {
		table string
		skip  bool
	}{
		"a valid assignment skips":                     {table: "checks_remote_gates = \"skip\"\n", skip: true},
		"an assignment in an invalid file":             {table: "checks_remote_gates = \"skip\"\n" + invalid},
		"a sample inside a multi-line string":          {table: sample("checks_remote_gates = \"skip\"") + invalid},
		"a nested key of the same name":                {table: "examples.checks_remote_gates = \"skip\"\n" + invalid},
		"a duplicate declaration ending in skip":       {table: "checks_remote_gates = \"typo\"\n\"checks_remote_gates\" = \"skip\"\n"},
		"a real skip after a sample table header":      {table: sample("[review]") + "checks_remote_gates = \"skip\"\n" + invalid},
		"a skip sample beside a real non-skip setting": {table: "checks_remote_gates = \"off\"\n" + sample("checks_remote_gates = \"skip\"") + invalid},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			key := filepath.Join(dir, "e2b.key")
			if err := os.WriteFile(key, []byte("test-key\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "config.toml")
			content := "[remote_exec]\ne2b_api_key_file = \"" + key + "\"\ne2b_template = \"review\"\n\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\n" + tc.table
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if file := parseReviewTOML([]byte(content)); (file.err == nil) != tc.skip {
				t.Fatalf("parse err=%v; the test needs this file to be %s TOML", file.err, map[bool]string{true: "valid", false: "invalid"}[tc.skip])
			}
			cfg, loadErr := LoadReviewConfig(Paths{ConfigFile: path})
			route, routeErr := cfg.ChecksRoute("owner/repo")
			if routeErr != nil || !route.Enabled() {
				t.Fatalf("route = %+v, %v; want the checks route to load", route, routeErr)
			}
			if route.SkipRemoteGates != tc.skip {
				t.Fatalf("SkipRemoteGates = %v, want %v", route.SkipRemoteGates, tc.skip)
			}
			// #3145: an invalid file says why no skip applies, naming the
			// file rather than guessing which line was a real setting, and
			// stays out of the load error, which would reset the review
			// policy of every LoadReviewConfig caller.
			unreadable := cfg.ChecksRemoteGatesUnreadable()
			if tc.skip != (unreadable == nil) {
				t.Fatalf("ChecksRemoteGatesUnreadable = %v; want it reported exactly when the file is invalid", unreadable)
			}
			if unreadable != nil && !strings.Contains(unreadable.Error(), "not valid TOML") {
				t.Fatalf("ChecksRemoteGatesUnreadable = %v; want it to name the invalid file", unreadable)
			}
			if loadErr != nil && strings.Contains(loadErr.Error(), "remote gates stay on") {
				t.Fatalf("LoadReviewConfig error = %v; the diagnostic must stay out of it", loadErr)
			}
		})
	}
}

// #3145: a malformed review header still fails the load and applies no
// policy, but the config it returns keeps saying why no skip applies, so a
// checks-routed review waiting at the gates reports the broken file.
func TestMalformedReviewHeaderKeepsTheGateDiagnostic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := "[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\nchecks_remote_gates = \"skip\"\n[review\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadReviewConfig(Paths{ConfigFile: path})
	if err == nil {
		t.Fatal("a malformed review header must still fail the load")
	}
	if route, routeErr := cfg.ChecksRoute("owner/repo"); routeErr != nil || route.Enabled() || route.SkipRemoteGates {
		t.Fatalf("route = %+v, %v; a failed load applies no routing", route, routeErr)
	}
	if unreadable := cfg.ChecksRemoteGatesUnreadable(); unreadable == nil || !strings.Contains(unreadable.Error(), "not valid TOML") {
		t.Fatalf("ChecksRemoteGatesUnreadable = %v; want the broken file reported", unreadable)
	}
}
