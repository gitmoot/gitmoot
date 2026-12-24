package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
)

func TestRemoteExecDoctorCheck(t *testing.T) {
	t.Run("section absent", func(t *testing.T) {
		paths := writeRemoteExecDoctorConfig(t, t.TempDir(), "[daemon]\nworkers = 1\n")
		check, ok := remoteExecDoctorCheck(paths)
		if !ok || !check.OK || !check.Required {
			t.Fatalf("check = %#v, ok = %v, want required pass", check, ok)
		}
	})

	t.Run("config file absent", func(t *testing.T) {
		check, ok := remoteExecDoctorCheck(config.PathsForHome(t.TempDir()))
		if !ok || !check.OK || !check.Required {
			t.Fatalf("check = %#v, ok = %v, want required pass", check, ok)
		}
	})

	t.Run("valid section", func(t *testing.T) {
		paths := writeRemoteExecDoctorConfig(t, t.TempDir(), `[remote_exec]
backend = "local"
local_uid = 1
local_gid = 1
local_root = "/tmp/gitmoot-execbackend"
`)
		check, ok := remoteExecDoctorCheck(paths)
		if !ok || !check.OK || !check.Required {
			t.Fatalf("check = %#v, ok = %v, want required pass", check, ok)
		}
	})

	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "uid without gid",
			body: "[remote_exec]\nlocal_uid = 1\n",
			want: "local_uid and [remote_exec].local_gid must be configured together",
		},
		{
			name: "relative local root",
			body: "[remote_exec]\nlocal_root = \"relative/instances\"\n",
			want: "local_root must be an absolute path",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := writeRemoteExecDoctorConfig(t, t.TempDir(), tc.body)
			_, loaderErr := config.LoadRemoteExecConfig(paths)
			if loaderErr == nil {
				t.Fatal("loader accepted invalid remote exec fixture")
			}
			check, ok := remoteExecDoctorCheck(paths)
			if !ok || check.OK || !check.Required {
				t.Fatalf("check = %#v, ok = %v, want required failure", check, ok)
			}
			if !strings.Contains(check.Detail, tc.want) {
				t.Fatalf("detail = %q, want loader error containing %q", check.Detail, tc.want)
			}
			if !strings.Contains(check.Detail, loaderErr.Error()) {
				t.Fatalf("detail = %q, want exact loader error %q", check.Detail, loaderErr)
			}
		})
	}
}

func TestDoctorHomeSelectsRemoteExecConfig(t *testing.T) {
	ambientHome := t.TempDir()
	ambientPaths := config.PathsForHome(ambientHome)
	if err := os.MkdirAll(ambientPaths.ConfigFile, 0o700); err != nil {
		t.Fatalf("create ambient config trap: %v", err)
	}
	t.Setenv("HOME", ambientHome)
	// Keep doctor's tool probes off host binaries.
	t.Setenv("PATH", t.TempDir())

	explicitHome := t.TempDir()
	explicitPaths := writeRemoteExecDoctorConfig(t, explicitHome, `[remote_exec]
backend = "local"
local_uid = 1
local_gid = 1
local_root = "/tmp/gitmoot-explicit-home"
`)
	var stdout, stderr bytes.Buffer
	Run([]string{"doctor", "--home", explicitHome, "--json", "--repo", t.TempDir()}, &stdout, &stderr)
	if strings.Contains(stderr.String(), "flag provided but not defined") {
		t.Fatalf("doctor rejected --home: %s", stderr.String())
	}
	var checks []map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &checks); err != nil {
		t.Fatalf("doctor --home JSON: %v\nstdout=%q\nstderr=%q", err, stdout.String(), stderr.String())
	}
	t.Logf("doctor --home returned %d checks", len(checks))
	check, ok := doctorJSONCheckByName(checks, remoteExecDoctorCheckName)
	if !ok {
		t.Fatalf("doctor --home omitted %q check", remoteExecDoctorCheckName)
	}
	if got, _ := check["ok"].(bool); !got {
		t.Fatalf("doctor read ambient config instead of %s: %#v", explicitPaths.ConfigFile, check)
	}
	if detail, _ := check["detail"].(string); strings.Contains(detail, ambientPaths.ConfigFile) {
		t.Fatalf("doctor read ambient config %s: %q", ambientPaths.ConfigFile, detail)
	}
}

// A relay base_url may embed HTTP Basic credentials; doctor must name the
// endpoint without them, in a passing check and in a parse failure (#2930).
func TestRemoteExecDoctorHidesBaseURLCredentials2930(t *testing.T) {
	dir := t.TempDir()
	key, e2bKey := filepath.Join(dir, "anysandbox.key"), filepath.Join(dir, "e2b.key")
	for _, file := range []string{key, e2bKey} {
		if err := os.WriteFile(file, []byte("placeholder-key-123456"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	config := func(baseURL string) string {
		return "[remote_exec]\nbackend = \"local\"\ne2b_api_key_file = \"" + e2bKey + "\"\ne2b_template = \"base\"\n" +
			"cost_max_reserved_usd = 90\ncost_per_attempt_usd = 4.5\n\n" +
			"[remote_exec.anysandbox]\napi_key_file = \"" + key + "\"\ntemplate = \"omp-review-v2\"\nomp_template = \"omp-review-v2\"\n" +
			"base_url = \"" + baseURL + "\"\ndomain = \"anysandbox.app\"\n" +
			"cost_max_reserved_usd = 5\ncost_per_attempt_usd = 1\ncost_max_concurrent = 2\n"
	}
	for _, tc := range []struct {
		name, baseURL, want string
		ok                  bool
	}{
		{"valid relay URL", "http://relayuser:relay-secret@127.0.0.1:7700/gitmoot/anysandbox/e2b", "http://127.0.0.1:7700/gitmoot/anysandbox/e2b (credentials hidden)", true},
		{"token as username", "https://relay-secret@relay.example/e2b", "https://relay.example/e2b (credentials hidden)", true},
		{"malformed URL", "http://relayuser:relay-secret@127.0.0.1:7700/%zz", "is not a valid URL", false},
		// #2935: an unencoded '/' ends the authority early, so the secret
		// lands in the host or path where userinfo redaction cannot see it.
		// The endpoint stays usable; only its diagnostic rendering is withheld.
		{"slash in a username token", "https://relayuser/relay-secret@relay.example/e2b", "<URL withheld", true},
		{"slash in a password", "http://relayuser:12/relay-secret@relay.example/e2b", "<URL withheld", true},
		{"password read as a port", "http://relayuser:relay-secret/x@relay.example/e2b", "details withheld", false},
		// A literal '@' in a path is a valid relay route and must keep working.
		{"tenant-qualified relay route", "https://relay.example/tenant@team/anysandbox/e2b", "<URL withheld", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check, _ := remoteExecDoctorCheck(writeRemoteExecDoctorConfig(t, t.TempDir(), config(tc.baseURL)))
			if check.OK != tc.ok || !strings.Contains(check.Detail, tc.want) {
				t.Fatalf("check ok=%v detail %q, want ok=%v containing %q", check.OK, check.Detail, tc.ok, tc.want)
			}
			if strings.Contains(check.Detail, "relay-secret") || strings.Contains(check.Detail, "relayuser") {
				t.Fatalf("doctor detail exposes the base_url credentials: %q", check.Detail)
			}
		})
	}
}

func writeRemoteExecDoctorConfig(t *testing.T, home, body string) config.Paths {
	t.Helper()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestRemoteExecCostWarningDoctorCheck2144(t *testing.T) {
	// cost_per_attempt_usd = 1.00 is below (8h + 2m) * $0.25/h = $2.0083 -> doctor warns, config still loads.
	lowCfg := `[remote_exec]
backend = "local"
cost_max_reserved_usd = 3.0
cost_per_attempt_usd = 1.0
cost_per_hour_usd = 0.25
`
	lowPaths := writeRemoteExecDoctorConfig(t, t.TempDir(), lowCfg)
	if _, err := config.LoadRemoteExecConfig(lowPaths); err != nil {
		t.Fatalf("LoadRemoteExecConfig refused low limit: %v", err)
	}
	check, ok := remoteExecCostWarningDoctorCheck(lowPaths)
	if !ok || check.OK || check.Required {
		t.Fatalf("low cost_per_attempt_usd: ok=%v check=%#v, want non-required warning", ok, check)
	}
	if !strings.Contains(check.Detail, "$1.0000") || !strings.Contains(check.Detail, "$2.0083") {
		t.Fatalf("detail = %q, want both $1.0000 and $2.0083", check.Detail)
	}
	// Sufficient cost_per_attempt_usd stays silent.
	okCfg := `[remote_exec]
backend = "local"
cost_max_reserved_usd = 10.0
cost_per_attempt_usd = 2.5
cost_per_hour_usd = 0.25
`
	if check, ok := remoteExecCostWarningDoctorCheck(writeRemoteExecDoctorConfig(t, t.TempDir(), okCfg)); ok {
		t.Fatalf("sufficient cost_per_attempt_usd warned: %#v", check)
	}
}
