package config

import (
	"os"
	"path/filepath"
	"testing"
)

// #3133 r1, r2, r3: checks_remote_gates = "skip" turns the remote gates off,
// so in a file TOML rejects only TOML's own boundaries decide it: the
// repository's review table must assign it as its own field, and that
// assignment's value is the one taken. A sample line inside a multi-line
// string, or a nested key of the same name, neither sets it nor overrides a
// real assignment, whatever the line-by-line reading finds.
func TestInvalidConfigTakesTheGateSkipOnlyFromAnAssignment(t *testing.T) {
	// The repeated key makes the file invalid TOML elsewhere in the table.
	const invalid = "remote_require_ci_green = true\nremote_require_ci_green = true\n"
	sample := func(value string) string {
		return "notes = \"\"\"\nchecks_remote_gates = \"" + value + "\"\n\"\"\"\n"
	}
	for name, tc := range map[string]struct {
		table   string
		skip    bool
		invalid bool // the route itself is refused
	}{
		"a sample inside a multi-line string is not a skip": {table: sample("skip") + invalid},
		"an assignment still skips":                         {table: "checks_remote_gates = \"skip\"\n" + invalid, skip: true},
		"a skip sample does not replace a real value":       {table: "\"checks_remote_gates\" = \"off\"\n" + sample("skip") + invalid, invalid: true},
		"another sample does not replace a real skip":       {table: "checks_remote_gates = \"skip\"\n" + sample("off") + invalid, skip: true},
		"a nested key of the same name is not a skip":       {table: "examples.checks_remote_gates = \"skip\"\n" + invalid},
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
			if file := parseReviewTOML([]byte(content)); file.err == nil || file.lenient == nil {
				t.Fatalf("parse err=%v lenient=%v; the test needs a file TOML rejects and tomledit still parses", file.err, file.lenient != nil)
			}
			cfg, _ := LoadReviewConfig(Paths{ConfigFile: path})
			route, routeErr := cfg.ChecksRoute("owner/repo")
			if tc.invalid {
				if routeErr == nil || route.SkipRemoteGates {
					t.Fatalf("route = %+v, %v; want the real invalid value refused, not the sample's skip", route, routeErr)
				}
				return
			}
			if routeErr != nil || !route.Enabled() {
				t.Fatalf("route = %+v, %v; want the checks route to load past the parse error", route, routeErr)
			}
			if route.SkipRemoteGates != tc.skip {
				t.Fatalf("SkipRemoteGates = %v, want %v", route.SkipRemoteGates, tc.skip)
			}
		})
	}
}
