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
		// diagnosed: the dropped line is reported (#3145); a valid file
		// reports nothing.
		diagnosed bool
	}{
		"a valid assignment skips":                     {table: "checks_remote_gates = \"skip\"\n", skip: true},
		"an assignment in an invalid file":             {table: "checks_remote_gates = \"skip\"\n" + invalid, diagnosed: true},
		"a sample inside a multi-line string":          {table: sample("checks_remote_gates = \"skip\"") + invalid},
		"a nested key of the same name":                {table: "examples.checks_remote_gates = \"skip\"\n" + invalid},
		"a duplicate declaration ending in skip":       {table: "checks_remote_gates = \"typo\"\n\"checks_remote_gates\" = \"skip\"\n", diagnosed: true},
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
			ignored := cfg.ChecksRemoteGatesIgnored("owner/repo")
			if tc.skip && ignored != nil {
				t.Fatalf("a valid file reports an ignored opt-out: %v", ignored)
			}
			if tc.diagnosed && (ignored == nil || !strings.Contains(ignored.Error(), "remote gates stay on")) {
				t.Fatalf("ChecksRemoteGatesIgnored = %v; want the dropped checks_remote_gates reported", ignored)
			}
			// The diagnostic is not a load error: one would reset the review
			// policy of every LoadReviewConfig caller (#3145).
			if tc.diagnosed && loadErr != nil {
				t.Fatalf("LoadReviewConfig error = %v; the dropped opt-out must stay a diagnostic", loadErr)
			}
		})
	}
}
