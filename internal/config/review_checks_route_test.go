package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeReviewChecksConfig(t *testing.T, body string) Paths {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "e2b.key")
	if err := os.WriteFile(key, []byte("e2b-test-key-0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	content := "[remote_exec]\ne2b_api_key_file = \"" + key + "\"\ne2b_template = \"base\"\n\n" + body
	file := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return Paths{ConfigFile: file}
}

func TestReviewChecksRouteLoadsAndValidates(t *testing.T) {
	paths := writeReviewChecksConfig(t, `[repos."o/ok".review]
checks_backend = "remote"
checks_template = "swift-tmpl"
remote_routing_enabled = true

[repos."o/unknown".review]
checks_backend = "remote"
checks_provider = "gcp"

[repos."o/sandboxd".review]
checks_backend = "remote"
checks_provider = "sandboxd"

[repos."o/mac".review]
checks_backend = "remote"
checks_provider = "mac"

[repos."o/nobackend".review]
checks_template = "x"
`)
	cfg, err := LoadReviewConfig(paths)
	if err != nil {
		t.Fatalf("checks routing errors must stay per repository, got load error %v", err)
	}
	route, err := cfg.ChecksRoute("o/ok")
	if err != nil || !route.Enabled() || route.Provider != RemoteExecProviderE2B || route.Template != "swift-tmpl" {
		t.Fatalf("o/ok route = %+v, %v", route, err)
	}
	if !cfg.For("o/ok").RemoteRoutingEnabled {
		t.Fatal("checks keys must not disturb the repository's other review fields")
	}
	for repo, want := range map[string]string{
		"o/unknown":   "unknown checks_provider",
		"o/sandboxd":  "[remote_exec.sandboxd]",
		"o/mac":       `unknown checks_provider "mac": the provider was renamed "sandboxd"`,
		"o/nobackend": "require checks_backend",
	} {
		if _, err := cfg.ChecksRoute(repo); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s route error = %v; want %q", repo, err, want)
		}
	}
	if route, err := cfg.ChecksRoute("o/unconfigured"); err != nil || route.Enabled() {
		t.Fatalf("unconfigured repo route = %+v, %v", route, err)
	}
}

// checks_provider accepts the Linux gateway: a repository routed to
// "sandboxd-linux" resolves against [remote_exec."sandboxd-linux"], and a home
// that does not declare it refuses that repository by naming the section.
func TestReviewChecksRouteAcceptsSandboxdLinuxProvider(t *testing.T) {
	routes := `[repos."o/linux".review]
checks_backend = "remote"
checks_provider = "sandboxd-linux"
`
	if _, err := mustLoadReviewChecksRoute(t, writeReviewChecksConfig(t, routes), "o/linux"); err == nil || !strings.Contains(err.Error(), "[remote_exec.sandboxd-linux]") {
		t.Fatalf("undeclared sandboxd-linux route error = %v; want one naming the section", err)
	}
	key := filepath.Join(t.TempDir(), "sandboxd-linux.key")
	if err := os.WriteFile(key, []byte("sandboxd-linux-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	section := `[remote_exec."sandboxd-linux"]
api_key_file = "` + key + `"
template = "review-amd64"
base_url = "http://127.0.0.1:43190"
envd_base_url = "http://127.0.0.1:43190"

`
	route, err := mustLoadReviewChecksRoute(t, writeReviewChecksConfig(t, section+routes), "o/linux")
	if err != nil || route.Provider != RemoteExecProviderSandboxdLinux || !route.Enabled() {
		t.Fatalf("sandboxd-linux route = %+v, %v", route, err)
	}
}

func mustLoadReviewChecksRoute(t *testing.T, paths Paths, repo string) (ReviewChecksRoute, error) {
	t.Helper()
	cfg, err := LoadReviewConfig(paths)
	if err != nil {
		t.Fatalf("load review config: %v", err)
	}
	return cfg.ChecksRoute(repo)
}

func TestReviewChecksKeysAreRepositoryScoped(t *testing.T) {
	paths := writeReviewChecksConfig(t, "[review]\nchecks_backend = \"remote\"\n")
	if _, err := LoadReviewConfig(paths); err == nil || !strings.Contains(err.Error(), "repository-scoped") {
		t.Fatalf("global checks_backend error = %v", err)
	}
}

// #2861: the merged-tree upload and its exclude and gate keys, and every way
// a repository can declare them wrongly (each refused on that repository).
func TestReviewChecksMergedTreeUpload(t *testing.T) {
	paths := writeReviewChecksConfig(t, `[repos."o/efm".review]
checks_backend = "remote"
checks_upload = "merged-tree"
checks_upload_exclude = ["output/", "data//raw/", " padded ",]
checks_upload_gate_command = "/opt/gate.sh"

[repos."o/badvalue".review]
checks_backend = "remote"
checks_upload = "tarball"

[repos."o/noupload".review]
checks_backend = "remote"
checks_upload_exclude = ["output/"]

[repos."o/escape".review]
checks_backend = "remote"
checks_upload = "merged-tree"
checks_upload_exclude = ["../x"]

[repos."o/relgate".review]
checks_backend = "remote"
checks_upload = "merged-tree"
checks_upload_gate_command = "gate.sh"

[repos."o/blank".review]
checks_backend = "remote"
checks_upload = "merged-tree"
checks_upload_exclude = ["output/", ""]

[repos."o/spacedgate".review]
checks_backend = "remote"
checks_upload = "merged-tree"
checks_upload_gate_command = "/opt/gate.sh "

[repos."o/nobackend".review]
checks_upload = "merged-tree"
`)
	cfg, err := LoadReviewConfig(paths)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	route, err := cfg.ChecksRoute("o/efm")
	if err != nil || route.Upload != ReviewChecksUploadMergedTree || strings.Join(route.UploadExclude, ",") != "output,data/raw, padded " || route.UploadGateCommand != "/opt/gate.sh" {
		t.Fatalf("o/efm route = %+v, %v", route, err)
	}
	// An executable path is taken as written: "/opt/gate.sh " is a valid
	// Linux file name, and trimming it would run its unspaced sibling.
	if route, err := cfg.ChecksRoute("o/spacedgate"); err != nil || route.UploadGateCommand != "/opt/gate.sh " {
		t.Fatalf("o/spacedgate gate = %q, %v; want the configured path untrimmed", route.UploadGateCommand, err)
	}
	for repo, want := range map[string]string{
		"o/badvalue":  `unsupported checks_upload "tarball"`,
		"o/noupload":  "require checks_upload",
		"o/escape":    "inside the repository",
		"o/relgate":   "absolute path",
		"o/nobackend": "require checks_backend",
		"o/blank":     "empty exclude path",
	} {
		if _, err := cfg.ChecksRoute(repo); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s route error = %v; want %q", repo, err, want)
		}
	}
	if _, err := LoadReviewConfig(writeReviewChecksConfig(t, "[review]\nchecks_upload = \"merged-tree\"\n")); err == nil || !strings.Contains(err.Error(), "repository-scoped") {
		t.Fatalf("global checks_upload error = %v", err)
	}
}

func TestRemoteExecCostPerHourParses(t *testing.T) {
	paths := writeReviewChecksConfig(t, "")
	content, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	content = []byte(strings.Replace(string(content), "[remote_exec]\n", "[remote_exec]\ncost_per_hour_usd = 0.166\n", 1))
	if err := os.WriteFile(paths.ConfigFile, content, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRemoteExecConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ExecBackendCost.PerHourUSD != 0.166 {
		t.Fatalf("PerHourUSD = %v", cfg.ExecBackendCost.PerHourUSD)
	}
}
