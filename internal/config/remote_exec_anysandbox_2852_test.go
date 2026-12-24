package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func anySandboxTestConfig(t *testing.T, section string) string {
	t.Helper()
	key := filepath.Join(t.TempDir(), "anysandbox.key")
	if err := os.WriteFile(key, []byte("placeholder-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	e2bKey := filepath.Join(t.TempDir(), "e2b.key")
	if err := os.WriteFile(e2bKey, []byte("e2b-key-123456"), 0o600); err != nil {
		t.Fatal(err)
	}
	return "[remote_exec]\nbackend = \"local\"\n" +
		"e2b_api_key_file = \"" + e2bKey + "\"\ne2b_template = \"base\"\n" +
		"cost_max_reserved_usd = 90\ncost_per_attempt_usd = 4.5\n\n" +
		strings.ReplaceAll(section, "KEY", key)
}

const anySandboxSection = `[remote_exec.anysandbox]
api_key_file = "KEY"
template = "omp-review-v2"
omp_template = "omp-review-v2"
base_url = "http://127.0.0.1:7700/gitmoot/anysandbox/e2b"
domain = "anysandbox.app"
cost_max_reserved_usd = 5
cost_per_attempt_usd = 1
cost_max_concurrent = 2
`

// The AnySandbox view replaces the endpoint, key, templates, domain and caps,
// and the default E2B view keeps its own: a job only reaches AnySandbox, and
// spends its budget, by opting in.
func TestAnySandboxProviderViewIsItsOwnEndpointAndBudget2852(t *testing.T) {
	cfg, err := LoadRemoteExecConfig(remoteExecTestPaths(t, anySandboxTestConfig(t, anySandboxSection)))
	if err != nil {
		t.Fatalf("LoadRemoteExecConfig: %v", err)
	}
	view, err := cfg.ForProvider("anysandbox")
	if err != nil {
		t.Fatalf("ForProvider(anysandbox): %v", err)
	}
	if view.Provider != RemoteExecProviderAnySandbox ||
		view.E2BBaseURL != "http://127.0.0.1:7700/gitmoot/anysandbox/e2b" ||
		view.E2BDomain != "anysandbox.app" ||
		view.E2BTemplate != "omp-review-v2" || view.E2BOMPTemplate != "omp-review-v2" ||
		!strings.HasSuffix(view.E2BAPIKeyFile, "anysandbox.key") ||
		view.E2BEnvdBaseURL != "" || view.OMPLinuxFile != "" {
		t.Fatalf("anysandbox view = %+v", view)
	}
	if view.ExecBackendCost != (ExecBackendCostConfig{MaxReservedUSD: 5, PerAttemptUSD: 1, MaxConcurrent: 2, Section: "[remote_exec.anysandbox]"}) {
		t.Fatalf("anysandbox caps = %+v, want its own section's", view.ExecBackendCost)
	}
	// A limit that admits nothing is named where it is set (#3323).
	unset := view.ExecBackendCost
	unset.MaxReservedUSD = 0
	if admits, why := unset.Admits(); admits || !strings.Contains(why, "Set [remote_exec.anysandbox].cost_max_reserved_usd") {
		t.Fatalf("anysandbox without a ceiling: admits %v, %q; want its own section named", admits, why)
	}
	if err := view.ValidateE2BProvider(); err != nil {
		t.Fatalf("ValidateE2BProvider(anysandbox view): %v", err)
	}
	e2bView, err := cfg.ForProvider("")
	if err != nil {
		t.Fatal(err)
	}
	if e2bView.Provider != RemoteExecProviderE2B || e2bView.E2BTemplate != "base" || e2bView.E2BDomain != "" || e2bView.ExecBackendCost.MaxReservedUSD != 90 {
		t.Fatalf("default view changed by the anysandbox section: %+v", e2bView)
	}
}

func TestAnySandboxProviderRefusesUnsafeOrMissingSections2852(t *testing.T) {
	// Without a section the provider is refused, never served by E2B.
	cfg, err := LoadRemoteExecConfig(remoteExecTestPaths(t, anySandboxTestConfig(t, "")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ForProvider("anysandbox"); err == nil || !strings.Contains(err.Error(), "[remote_exec.anysandbox]") {
		t.Fatalf("ForProvider without a section = %v, want a refusal naming the section", err)
	}
	for name, section := range map[string]string{
		// Without a domain envd would be reached at E2B's domain with the
		// AnySandbox sandbox token.
		"missing domain":   strings.Replace(anySandboxSection, "domain = \"anysandbox.app\"\n", "", 1),
		"missing base_url": strings.Replace(anySandboxSection, "base_url = \"http://127.0.0.1:7700/gitmoot/anysandbox/e2b\"\n", "", 1),
		"declared twice":   anySandboxSection + "\n[remote_exec.\"anysandbox\"]\ntemplate = \"other\"\n",
		"negative cap":     anySandboxSection + "cost_per_hour_usd = -1\n",
	} {
		if _, err := LoadRemoteExecConfig(remoteExecTestPaths(t, anySandboxTestConfig(t, section))); err == nil {
			t.Fatalf("%s: LoadRemoteExecConfig accepted the section", name)
		}
	}
}
