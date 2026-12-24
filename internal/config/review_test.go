package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/reviewseverity"
)

func writeReviewConfig(t *testing.T, body string) Paths {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return Paths{ConfigFile: cfg}
}

func TestLoadReviewConfigDefaultsNativeFanoutOff(t *testing.T) {
	cfg, err := LoadReviewConfig(Paths{ConfigFile: filepath.Join(t.TempDir(), "missing.toml")})
	if err != nil {
		t.Fatalf("LoadReviewConfig(missing) error: %v", err)
	}
	if cfg.For("owner/repo").NativeFanoutEnabled {
		t.Fatal("missing config must default native fanout OFF")
	}
	if cfg.For("owner/repo").BlockingSeverity != reviewseverity.DefaultBlocking {
		t.Fatalf("missing config blocking severity = %q, want %q", cfg.For("owner/repo").BlockingSeverity, reviewseverity.DefaultBlocking)
	}

	cfg, err = LoadReviewConfig(writeReviewConfig(t, "[orchestrate]\nblocked_ttl = \"2h\"\n"))
	if err != nil {
		t.Fatalf("LoadReviewConfig(no section) error: %v", err)
	}
	if cfg.For("owner/repo").NativeFanoutEnabled {
		t.Fatal("absent [review] section must default native fanout OFF")
	}
	if cfg.For("owner/repo").BlockingSeverity != reviewseverity.DefaultBlocking {
		t.Fatalf("absent [review] blocking severity = %q, want %q", cfg.For("owner/repo").BlockingSeverity, reviewseverity.DefaultBlocking)
	}
}

func TestLoadReviewConfigParsesGlobalFields(t *testing.T) {
	body := `
[review]
native_fanout_enabled = true
blocking_severity = "p2"
risk_tiers_enabled = true
high_risk_paths = ["**/auth/**", "cmd/**", "go.mod"]
risk_label_high = "sev:1"
risk_label_routine = "sev:routine"
`
	cfg, err := LoadReviewConfig(writeReviewConfig(t, body))
	if err != nil {
		t.Fatalf("LoadReviewConfig error: %v", err)
	}
	policy := cfg.For("owner/repo")
	if !policy.NativeFanoutEnabled {
		t.Fatalf("parsed switches = %+v", policy)
	}
	if policy.BlockingSeverity != reviewseverity.P2 {
		t.Fatalf("blocking_severity = %q, want P2", policy.BlockingSeverity)
	}
	if len(policy.HighRiskPaths) != 3 || policy.HighRiskPaths[1] != "cmd/**" {
		t.Fatalf("high_risk_paths = %v", policy.HighRiskPaths)
	}
	if policy.RiskLabelHigh != "sev:1" || policy.RiskLabelRoutine != "sev:routine" {
		t.Fatalf("labels = %q / %q", policy.RiskLabelHigh, policy.RiskLabelRoutine)
	}
}

func TestLoadReviewConfigRepoOverrideWins(t *testing.T) {
	body := `
[review]
native_fanout_enabled = false
blocking_severity = "P2"
[repos."owner/enabled".review]
native_fanout_enabled = true
blocking_severity = "P1"
`
	cfg, err := LoadReviewConfig(writeReviewConfig(t, body))
	if err != nil {
		t.Fatalf("LoadReviewConfig error: %v", err)
	}
	if cfg.For("owner/disabled").NativeFanoutEnabled {
		t.Fatal("repo without override must inherit global OFF")
	}
	if !cfg.For("owner/enabled").NativeFanoutEnabled {
		t.Fatal("repository override must enable native fanout")
	}
	if cfg.For("owner/disabled").BlockingSeverity != reviewseverity.P2 {
		t.Fatalf("repository without override blocking severity = %q, want P2", cfg.For("owner/disabled").BlockingSeverity)
	}
	if cfg.For("owner/enabled").BlockingSeverity != reviewseverity.P1 {
		t.Fatalf("repository override blocking severity = %q, want P1", cfg.For("owner/enabled").BlockingSeverity)
	}
}

func TestLoadReviewConfigRoutesOnlyOptedInRepositoryAndPurpose(t *testing.T) {
	cfg, err := LoadReviewConfig(writeReviewConfig(t, `
[review]
remote_routing_enabled = false
remote_purposes = ["security"]
[repos."owner/opt-in".review]
remote_routing_enabled = true
remote_purposes = ["architecture"]
remote_final_reviews = true
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.For("owner/other").RemoteRoutingEnabled {
		t.Fatal("a different repository inherited remote routing")
	}
	policy := cfg.For("owner/opt-in")
	if !policy.RemoteRoutingEnabled || !policy.RemoteFinalReviews || len(policy.RemotePurposes) != 1 || policy.RemotePurposes[0] != "architecture" {
		t.Fatalf("opted-in review policy = %+v", policy)
	}
}

func TestLoadReviewConfigReadsTheRemoteReviewDefault(t *testing.T) {
	cfg, err := LoadReviewConfig(writeReviewConfig(t, `
[review]
remote_provider = "AnySandbox"
remote_router_prefer = "lizard"
[repos."owner/pinned".review]
remote_provider = "e2b"
[repos."owner/other-router".review]
remote_provider = "anysandbox"
`))
	if err != nil {
		t.Fatal(err)
	}
	if provider, prefer, diag := cfg.RemoteReviewDefault("owner/any"); provider != RemoteExecProviderAnySandbox || prefer != "lizard" || diag != nil {
		t.Fatalf("inherited default = %q/%q (%v), want anysandbox/lizard", provider, prefer, diag)
	}
	if provider, prefer, _ := cfg.RemoteReviewDefault("owner/pinned"); provider != "" || prefer != "" {
		t.Fatalf("e2b-pinned repository default = %q/%q, want E2B", provider, prefer)
	}
	// A repository naming its own provider does not inherit the global preference.
	if provider, prefer, _ := cfg.RemoteReviewDefault("owner/other-router"); provider != RemoteExecProviderAnySandbox || prefer != "" {
		t.Fatalf("repository provider default = %q/%q, want anysandbox without the global preference", provider, prefer)
	}
}

// A repository table header is read as TOML: a 'literal' key, or spaces
// around the dots, still name the repository, so a pin written that way is
// not silently dropped. Every repository loader reads headers the same way.
func TestARepositoryHeaderIsDecodedAsTOML(t *testing.T) {
	cfg, err := LoadReviewConfig(writeReviewConfig(t, `
[review]
remote_provider = "anysandbox"
remote_router_prefer = "lizard"
[repos.'owner/literal'.review]
remote_provider = "e2b"
[ repos . "owner/spaced" . review ]
remote_provider = "e2b"
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"owner/literal", "owner/spaced"} {
		if provider, prefer, diag := cfg.RemoteReviewDefault(repo); provider != "" || prefer != "" || diag != nil {
			t.Fatalf("%s pinned to e2b resolved to %q/%q (%v), want E2B", repo, provider, prefer, diag)
		}
	}
	for section, want := range map[string]string{
		`repos.'owner/repo'.merge_gate`: "owner/repo",
		`repos."owner/repo".merge_gate`: "owner/repo",
		`repos.owner/repo.merge_gate`:   "owner/repo",
	} {
		if repo, ok := parseMergeGateSection(section); !ok || repo != want {
			t.Fatalf("parseMergeGateSection(%s) = %q %v, want %q", section, repo, ok, want)
		}
	}
	if repo, ok := parseRepoConcurrencySection(`repos.'owner/repo'`); !ok || repo != "owner/repo" {
		t.Fatalf("parseRepoConcurrencySection literal = %q %v", repo, ok)
	}
	if _, ok := parseRepoConcurrencySection(`repos."owner/repo".review`); ok {
		t.Fatal("a repository's review table read as its concurrency table")
	}
	if repo, ok := parseCleanupBudgetSection(`repos.'owner/repo'.cleanup_budget`); !ok || repo != "owner/repo" {
		t.Fatalf("parseCleanupBudgetSection literal = %q %v", repo, ok)
	}
}

// A quoted assignment key and a 'literal' string value are plain TOML
// (#3106, #3107): a quoted pin keeps its repository on E2B, and literal
// selectors choose AnySandbox and its router preference.
func TestARemoteSelectorIsReadInEveryTOMLSpelling(t *testing.T) {
	cfg, err := LoadReviewConfig(writeReviewConfig(t, `
[review]
remote_provider = 'anysandbox'
remote_router_prefer = 'lizard'
[repos."owner/pinned".review]
"remote_provider" = "e2b"
[repos."owner/literal-key".review]
'remote_provider' = 'e2b'
`))
	if err != nil {
		t.Fatal(err)
	}
	if provider, prefer, diag := cfg.RemoteReviewDefault("owner/unset"); provider != RemoteExecProviderAnySandbox || prefer != "lizard" || diag != nil {
		t.Fatalf("literal fleet default = %q/%q (%v), want anysandbox/lizard", provider, prefer, diag)
	}
	for _, repo := range []string{"owner/pinned", "owner/literal-key"} {
		if provider, prefer, diag := cfg.RemoteReviewDefault(repo); provider != "" || prefer != "" || diag != nil {
			t.Fatalf("%s quoted pin resolved to %q/%q (%v), want E2B", repo, provider, prefer, diag)
		}
	}
}

// #3109 r1/r2: text inside a multi-line string is never a setting, so a quoted
// selector there cannot override a repository's E2B pin, whether the file is
// split at TOML's boundaries or read line by line (valid TOML tomledit
// rejects, or invalid TOML); and string values mean what TOML says: a '#'
// inside a literal is part of the value, a triple-quoted literal is a string,
// and a literal ending in a backslash ends there.
func TestStringContentsAreNeverRemoteSettings(t *testing.T) {
	const pinned = `
[review]
remote_provider = "anysandbox"
[repos."owner/pinned".review]
remote_provider = "e2b"
checks_upload_gate_command = """
"remote_provider" = "anysandbox"
"""
[repos."owner/quoted".review]
"remote_provider" = "e2b"
`
	const tomleditRejects = "[hooks]\nx = {\n  a = 1\n}\n"
	for name, extra := range map[string]string{
		"structural":              "",
		"valid, tomledit rejects": tomleditRejects,
		"invalid":                 "[hooks]\na = 1\na = 2\n",
	} {
		cfg, err := LoadReviewConfig(writeReviewConfig(t, pinned+extra))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		repos := []string{"owner/pinned", "owner/quoted"}
		if name == "invalid" {
			// Main's plain line reading does not decode a quoted key in a
			// file TOML rejects; only the string must not override the pin.
			repos = repos[:1]
		}
		for _, repo := range repos {
			if provider, prefer, diag := cfg.RemoteReviewDefault(repo); provider != "" || prefer != "" || diag != nil {
				t.Fatalf("%s: %s pin resolved to %q/%q (%v), want E2B", name, repo, provider, prefer, diag)
			}
		}
	}
	for name, extra := range map[string]string{"structural": "", "valid, tomledit rejects": tomleditRejects} {
		cfg, err := LoadReviewConfig(writeReviewConfig(t, "[review]\nremote_provider = '''anysandbox'''\n"+extra))
		if err != nil {
			t.Fatal(err)
		}
		if provider, _, diag := cfg.RemoteReviewDefault("owner/unset"); provider != RemoteExecProviderAnySandbox || diag != nil {
			t.Fatalf("%s: multi-line literal default = %q (%v), want anysandbox", name, provider, diag)
		}
		cfg, err = LoadReviewConfig(writeReviewChecksConfig(t, `[repos."owner/hash".review]
checks_backend = "remote"
checks_upload = "merged-tree"
checks_upload_exclude = ['fixtures/case#1/', 'fixtures/end\', 'fixtures/other'] # exclusions
`+extra))
		if err != nil {
			t.Fatal(err)
		}
		route, err := cfg.ChecksRoute("owner/hash")
		if err != nil || strings.Join(route.UploadExclude, ",") != `fixtures/case#1,fixtures/end\,fixtures/other` {
			t.Fatalf("%s: owner/hash route = %+v, %v; want three exclusions as TOML reads them", name, route, err)
		}
		// r4: a quoted upload key with an exclusion list the loader cannot
		// read never enables an upload without its exclusions.
		cfg, err = LoadReviewConfig(writeReviewChecksConfig(t, `[repos."owner/mixed".review]
checks_backend = "remote"
"checks_upload" = "merged-tree"
"checks_upload_exclude" = ["secrets/**", 1]
`+extra))
		if err != nil {
			t.Fatalf("%s: load: %v", name, err)
		}
		if route, routeErr := cfg.ChecksRoute("owner/mixed"); routeErr == nil || !strings.Contains(routeErr.Error(), "checks_upload_exclude") {
			t.Fatalf("%s: owner/mixed route = %+v, %v; want the exclusion list refused", name, route, routeErr)
		}
		// r4: a bare selector line inside a string pins nothing.
		cfg, err = LoadReviewConfig(writeReviewConfig(t, `[review]
remote_provider = "anysandbox"
[repos."owner/inherit".review]
checks_upload_gate_command = """
remote_provider = "e2b"
"""
`+extra))
		if err != nil {
			t.Fatal(err)
		}
		if provider, _, diag := cfg.RemoteReviewDefault("owner/inherit"); provider != RemoteExecProviderAnySandbox || diag != nil {
			t.Fatalf("%s: owner/inherit = %q (%v), want the fleet anysandbox", name, provider, diag)
		}
		// r5: a header-shaped line inside a string sets no scope, so the
		// real safeguards after the string still apply.
		cfg, err = LoadReviewConfig(writeReviewChecksConfig(t, `[repos."owner/guarded".review]
checks_backend = "remote"
checks_upload = "merged-tree"
notes = """
[repos."owner/guarded ".review]
"""
checks_upload_exclude = ["secrets/**"]
checks_upload_gate_command = "/usr/local/bin/gate"
`+extra))
		if err != nil {
			t.Fatal(err)
		}
		if route, err := cfg.ChecksRoute("owner/guarded"); err != nil || strings.Join(route.UploadExclude, ",") != "secrets/**" || route.UploadGateCommand != "/usr/local/bin/gate" {
			t.Fatalf("%s: owner/guarded route = %+v, %v; want both upload safeguards", name, route, err)
		}
		// r5 (#3126): an exclusion declared as a dotted table is refused,
		// never read as no exclusions.
		cfg, err = LoadReviewConfig(writeReviewChecksConfig(t, `[repos."owner/dotted".review]
checks_backend = "remote"
"checks_upload" = "merged-tree"
checks_upload_exclude.paths = ["fixtures/private/**"]
`+extra))
		if err != nil {
			t.Fatalf("%s: load: %v", name, err)
		}
		if route, routeErr := cfg.ChecksRoute("owner/dotted"); routeErr == nil || !strings.Contains(routeErr.Error(), "checks_upload_exclude") {
			t.Fatalf("%s: owner/dotted route = %+v, %v; want the dotted exclusion refused", name, route, routeErr)
		}
		// An inline review table is not a review table on either valid
		// path: the repository keeps the fleet default.
		cfg, err = LoadReviewConfig(writeReviewConfig(t, `[review]
remote_provider = "anysandbox"
[repos."owner/inline"]
review = { remote_provider = "e2b" }
`+extra))
		if err != nil {
			t.Fatal(err)
		}
		if provider, _, diag := cfg.RemoteReviewDefault("owner/inline"); provider != RemoteExecProviderAnySandbox || diag != nil {
			t.Fatalf("%s: owner/inline = %q (%v), want the fleet anysandbox", name, provider, diag)
		}
		// r6: a heading inside a string opens no table, so it cannot make an
		// inline review table count.
		cfg, err = LoadReviewConfig(writeReviewConfig(t, `[review]
remote_provider = "anysandbox"
[repos."owner/inline2"]
notes = """
[repos."owner/inline2".review]
"""
review = { remote_provider = "e2b" }
`+extra))
		if err != nil {
			t.Fatal(err)
		}
		if provider, _, diag := cfg.RemoteReviewDefault("owner/inline2"); provider != RemoteExecProviderAnySandbox || diag != nil {
			t.Fatalf("%s: owner/inline2 = %q (%v), want the fleet anysandbox", name, provider, diag)
		}
		// r6: review tables apply in heading order, whatever child table
		// comes first: the later heading's gate wins, as on main.
		cfg, err = LoadReviewConfig(writeReviewChecksConfig(t, `[repos."owner/order ".review.extra]
x = 1
[repos."owner/order".review]
checks_backend = "remote"
checks_upload = "merged-tree"
checks_upload_gate_command = "/usr/local/bin/first-gate"
[repos."owner/order ".review]
checks_upload_gate_command = "/usr/local/bin/last-gate"
`+extra))
		if err != nil {
			t.Fatal(err)
		}
		if route, err := cfg.ChecksRoute("owner/order"); err != nil || route.UploadGateCommand != "/usr/local/bin/last-gate" {
			t.Fatalf("%s: owner/order route = %+v, %v; want the later heading's gate", name, route, err)
		}
	}
	// r3: a DEL inside an unrelated string of an invalid file is no
	// background_paths declaration, as on main.
	cfg, err := LoadReviewConfig(writeReviewConfig(t, "[hooks]\nnotes = [\"\\u007f background_paths\"]\na = 1\na = 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ReviewBackgroundPaths("owner/repo"); err != nil {
		t.Fatalf("background_paths warning %v for a string that declares nothing", err)
	}
}

// A typo in one repository's selector keeps that repository on E2B and is
// reported for it alone (#3095 r1): it does not enter the load error, which
// would reset every repository's review policy and remote admission. An
// unreadable preference beside a valid provider is E2B too (r2): the
// effective selector is resolved as one.
func TestAnUnreadableRemoteSelectorKeepsOnlyItsScopeOnE2B(t *testing.T) {
	cfg, err := LoadReviewConfig(writeReviewConfig(t, `
[review]
remote_provider = "anysandbox"
remote_router_prefer = "lizard"
[repos."owner/repo".review]
remote_provider = "ansysandbox"
[repos."owner/prefer".review]
remote_router_prefer = "Lizard"
[repos."owner/other".review]
blocking_severity = "P1"
`))
	if err != nil {
		t.Fatalf("a repository selector typo entered the shared load error: %v", err)
	}
	if provider, _, diag := cfg.RemoteReviewDefault("owner/repo"); provider != "" || diag == nil || !strings.Contains(diag.Error(), "ansysandbox") {
		t.Fatalf("unreadable repository provider = %q (%v), want E2B and the typo named", provider, diag)
	}
	if provider, prefer, diag := cfg.RemoteReviewDefault("owner/prefer"); provider != "" || prefer != "" || diag == nil {
		t.Fatalf("unreadable repository preference = %q/%q (%v), want E2B and a diagnostic", provider, prefer, diag)
	}
	if provider, prefer, diag := cfg.RemoteReviewDefault("owner/other"); provider != RemoteExecProviderAnySandbox || prefer != "lizard" || diag != nil || cfg.For("owner/other").BlockingSeverity != "P1" {
		t.Fatalf("unrelated repository default %q/%q (%v) severity %q, want anysandbox/lizard and P1", provider, prefer, diag, cfg.For("owner/other").BlockingSeverity)
	}
	global, err := LoadReviewConfig(writeReviewConfig(t, "\n[review]\nremote_provider = \"anysandbox\"\nremote_router_prefer = \"Lizard\"\nblocking_severity = \"P1\"\n"))
	provider, prefer, diag := global.RemoteReviewDefault("owner/x")
	if err != nil || global.Global.BlockingSeverity != "P1" || provider != "" || prefer != "" || diag == nil {
		t.Fatalf("global preference typo: err %v severity %q default %q/%q (%v), want no load error, P1 kept, E2B and a diagnostic", err, global.Global.BlockingSeverity, provider, prefer, diag)
	}
}

// A fleet field the repository section replaces is not inherited, so its
// error does not apply to that repository: an invalid fleet preference does
// not override a repository's own complete provider and preference, nor a
// repository provider (which drops the fleet preference), while a repository
// that inherits it stays on E2B.
func TestAnUnreadableFleetFieldAppliesOnlyWhereItIsInherited(t *testing.T) {
	cfg, err := LoadReviewConfig(writeReviewConfig(t, `
[review]
remote_provider = "anysandbox"
remote_router_prefer = "Lizard"
[repos."owner/complete".review]
remote_provider = "anysandbox"
remote_router_prefer = "lizard"
[repos."owner/provider".review]
remote_provider = "anysandbox"
[repos."owner/prefer".review]
remote_router_prefer = "lizard"
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for repo, want := range map[string][2]string{
		"owner/complete": {RemoteExecProviderAnySandbox, "lizard"},
		"owner/provider": {RemoteExecProviderAnySandbox, ""},
		"owner/prefer":   {RemoteExecProviderAnySandbox, "lizard"},
	} {
		if provider, prefer, diag := cfg.RemoteReviewDefault(repo); provider != want[0] || prefer != want[1] || diag != nil {
			t.Fatalf("%s default %q/%q (%v), want %q/%q", repo, provider, prefer, diag, want[0], want[1])
		}
	}
	if provider, _, diag := cfg.RemoteReviewDefault("owner/inherits"); provider != "" || diag == nil {
		t.Fatalf("inheriting repository default %q (%v), want E2B and a diagnostic", provider, diag)
	}
	broken, _ := LoadReviewConfig(writeReviewConfig(t, "\n[review]\nremote_provider = \"ansysandbox\"\n[repos.\"owner/own\".review]\nremote_provider = \"anysandbox\"\n"))
	if provider, _, diag := broken.RemoteReviewDefault("owner/own"); provider != RemoteExecProviderAnySandbox || diag != nil {
		t.Fatalf("repository provider under a broken fleet provider %q (%v), want anysandbox", provider, diag)
	}
}

// GitHub repository names are case-insensitive, so a pin written in another
// case holds, and spellings that disagree fall back to E2B with a diagnostic.
func TestARemoteProviderPinMatchesTheRepositoryInAnyCase(t *testing.T) {
	cfg, err := LoadReviewConfig(writeReviewConfig(t, `
[review]
remote_provider = "anysandbox"
[repos."Owner/Repo".review]
remote_provider = "e2b"
[repos."Owner/Split".review]
remote_provider = "e2b"
[repos."owner/split".review]
remote_router_prefer = "lizard"
`))
	if err != nil {
		t.Fatal(err)
	}
	if provider, _, _ := cfg.RemoteReviewDefault("owner/repo"); provider != "" {
		t.Fatalf("pin written as Owner/Repo gave owner/repo %q, want E2B", provider)
	}
	if provider, _, diag := cfg.RemoteReviewDefault("OWNER/SPLIT"); provider != "" || diag == nil {
		t.Fatalf("conflicting spellings gave %q (%v), want E2B and a diagnostic", provider, diag)
	}
}

func TestInvalidRemotePurposeCannotEnableCloudRouting(t *testing.T) {
	cfg, err := LoadReviewConfig(writeReviewConfig(t, `
[review]
remote_routing_enabled = true
[repos."owner/repo".review]
remote_purposes = ["unrecognized"]
`))
	if err == nil {
		t.Fatal("invalid remote review purpose was accepted")
	}
	if cfg.For("owner/repo").RemoteRoutingEnabled {
		t.Fatal("invalid repository route inherited enabled global policy")
	}
}

func TestLoadReviewConfigRejectsBadBool(t *testing.T) {
	_, err := LoadReviewConfig(writeReviewConfig(t, "[review]\nnative_fanout_enabled = yes\n"))
	if err == nil {
		t.Fatal("expected error for non-bool native_fanout_enabled")
	}
	if ReviewConfigErrorsOnlyBlockingSeverity(err) {
		t.Fatalf("bad native_fanout_enabled error was classified as a safe threshold fallback: %v", err)
	}
}

func TestLoadReviewConfigRejectsBadBlockingSeverityWithoutDiscardingValidFields(t *testing.T) {
	body := `[review]
blocking_severity = "P4"
native_fanout_enabled = true
high_risk_paths = ["cmd/**"]
`
	cfg, err := LoadReviewConfig(writeReviewConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "P0, P1, P2, P3") {
		t.Fatalf("bad blocking severity error = %v, want canonical choices", err)
	}
	policy := cfg.For("owner/repo")
	if policy.BlockingSeverity != reviewseverity.P3 || !policy.NativeFanoutEnabled ||
		len(policy.HighRiskPaths) != 1 || policy.HighRiskPaths[0] != "cmd/**" {
		t.Fatalf("partial policy = %+v, want P3 with valid review fields retained", policy)
	}
	if !ReviewConfigErrorsOnlyBlockingSeverity(err) {
		t.Fatalf("bad blocking severity error was not classified as fail-closed field recovery: %v", err)
	}
}

func TestLoadReviewConfigDuplicateInvalidGlobalSeverityFailsClosed(t *testing.T) {
	body := `[review]
blocking_severity = "P1"
blocking_severity = "bogus"
`
	cfg, err := LoadReviewConfig(writeReviewConfig(t, body))
	if err == nil {
		t.Fatal("duplicate invalid global threshold must report a parse error")
	}
	if !ReviewConfigErrorsOnlyBlockingSeverity(err) {
		t.Fatalf("duplicate invalid threshold error was not classified as safe field recovery: %v", err)
	}
	if got := cfg.For("owner/repo").BlockingSeverity; got != reviewseverity.P3 {
		t.Fatalf("duplicate invalid global threshold = %q, want fail-closed P3", got)
	}
}

func TestLoadReviewConfigInvalidRepoSeverityFailsClosedWithoutDiscardingOverrides(t *testing.T) {
	body := `[review]
blocking_severity = "P1"
[repos."owner/sensitive".review]
blocking_severity = "critical"
native_fanout_enabled = true
`
	cfg, err := LoadReviewConfig(writeReviewConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "P0, P1, P2, P3") {
		t.Fatalf("bad repository blocking severity error = %v, want canonical choices", err)
	}
	if got := cfg.For("owner/ordinary").BlockingSeverity; got != reviewseverity.P1 {
		t.Fatalf("global blocking severity = %q, want P1", got)
	}
	sensitive := cfg.For("owner/sensitive")
	if sensitive.BlockingSeverity != reviewseverity.P3 || !sensitive.NativeFanoutEnabled {
		t.Fatalf("sensitive repository policy = %+v, want fail-closed P3 with valid override retained", sensitive)
	}
	if !ReviewConfigErrorsOnlyBlockingSeverity(err) {
		t.Fatalf("bad repository threshold error was not classified as fail-closed field recovery: %v", err)
	}
}

// #3048 review rounds 13-14: a field error changes only that field, and only
// in its own section or, from [review], everywhere; a typo in a field the
// caller does not read leaves the caller's work alone.
func TestReviewConfigErrorAffectsFieldIsScopedToFieldAndSection(t *testing.T) {
	sensitive, repoErr := LoadReviewConfig(writeReviewConfig(t, `[repos."owner/sensitive".review]
blocking_severity = "critical"
remote_require_ci_green = maybe
`))
	if repoErr == nil {
		t.Fatal("bad repository fields must report a parse error")
	}
	if sensitive.ErrorAffectsField(repoErr, "owner/ordinary", "remote_require_ci_green") {
		t.Fatalf("owner/sensitive's field error affects owner/ordinary: %v", repoErr)
	}
	if !sensitive.ErrorAffectsField(repoErr, "owner/sensitive", "remote_require_ci_green") {
		t.Fatalf("owner/sensitive's remote_require_ci_green error does not affect it: %v", repoErr)
	}
	// For applies [repos."owner/sensitive".review] to every spelling of the
	// name, so its error applies there too (#3145).
	if !sensitive.ErrorAffectsField(repoErr, "Owner/Sensitive", "remote_require_ci_green") {
		t.Fatalf("an error in the section For applies to Owner/Sensitive does not affect it: %v", repoErr)
	}
	// With both spellings declared, For reads the exact one only.
	both, bothErr := LoadReviewConfig(writeReviewConfig(t, `[repos."owner/sensitive".review]
remote_require_ci_green = true
[repos."Owner/Sensitive".review]
remote_require_ci_green = maybe
`))
	if bothErr == nil || both.ErrorAffectsField(bothErr, "owner/sensitive", "remote_require_ci_green") {
		t.Fatalf("an error in the unused spelling's section affects owner/sensitive: %v", bothErr)
	}
	severity, severityErr := LoadReviewConfig(writeReviewConfig(t, `[repos."owner/sensitive".review]
blocking_severity = "critical"
`))
	if severityErr == nil || severity.ErrorAffectsField(severityErr, "owner/sensitive", "remote_require_ci_green") {
		t.Fatalf("a blocking_severity typo %v must not affect remote_require_ci_green", severityErr)
	}
	global, globalErr := LoadReviewConfig(writeReviewConfig(t, `[review]
remote_require_ci_green = maybe
`))
	if globalErr == nil || !global.ErrorAffectsField(globalErr, "owner/ordinary", "remote_require_ci_green") {
		t.Fatalf("global field error %v must affect every repository", globalErr)
	}
	if global.ErrorAffectsField(nil, "owner/ordinary", "remote_require_ci_green") {
		t.Fatal("no error affects nothing")
	}
}

func TestReviewConfigRemoteRequireCIGreenIsExplicitAndRepositoryScoped(t *testing.T) {
	paths := writeReviewConfig(t, `[review]
remote_require_ci_green = true

[repos."owner/relaxed".review]
remote_require_ci_green = false
`)
	cfg, err := LoadReviewConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.For("owner/strict").RemoteRequireCIGreen {
		t.Fatal("global remote CI requirement was not applied")
	}
	if cfg.For("owner/relaxed").RemoteRequireCIGreen {
		t.Fatal("repository override did not disable the remote CI requirement")
	}

	defaults, err := LoadReviewConfig(writeReviewConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if defaults.For("owner/repo").RemoteRequireCIGreen {
		t.Fatal("remote CI requirement defaulted on without explicit policy")
	}
}

func TestDefaultConfigDocumentsReviewBlockingSeverity(t *testing.T) {
	content := DefaultConfig(PathsForHome(t.TempDir()))
	for _, want := range []string{
		`# blocking_severity = "P3"`,
		`# [repos."owner/repo".review]`,
		`# blocking_severity = "P1"`,
		`# remote_require_ci_green = false`,
		`# remote_require_ci_green = true`,
		`findings remain posted`,
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("DefaultConfig missing %q", want)
		}
	}
}

func TestReviewRoundCapDefaultsToFourWithRepositoryOverride(t *testing.T) {
	cfg, err := LoadReviewConfig(Paths{ConfigFile: filepath.Join(t.TempDir(), "missing.toml")})
	if err != nil {
		t.Fatalf("LoadReviewConfig(missing) error: %v", err)
	}
	if got := cfg.For("owner/repo").RoundCap; got != 4 {
		t.Fatalf("default round_cap = %d, want 4", got)
	}
	cfg, err = LoadReviewConfig(writeReviewConfig(t, "[review]\nround_cap = 6\n\n[repos.\"owner/strict\".review]\nround_cap = 0\n"))
	if err != nil {
		t.Fatalf("LoadReviewConfig error: %v", err)
	}
	if got := cfg.For("owner/repo").RoundCap; got != 6 {
		t.Fatalf("global round_cap = %d, want 6", got)
	}
	if got := cfg.For("owner/strict").RoundCap; got != 0 {
		t.Fatalf("override round_cap = %d, want 0 (cap disabled)", got)
	}
	if _, err := LoadReviewConfig(writeReviewConfig(t, "[review]\nround_cap = -1\n")); err == nil || !strings.Contains(err.Error(), "round_cap") {
		t.Fatalf("a negative round_cap must be refused naming round_cap, got %v", err)
	}
}

func TestReviewChecksWaitMaxDefaultsToAnHourWithRepositoryOverride(t *testing.T) {
	cfg, err := LoadReviewConfig(Paths{ConfigFile: filepath.Join(t.TempDir(), "missing.toml")})
	if err != nil {
		t.Fatalf("LoadReviewConfig(missing) error: %v", err)
	}
	if got := cfg.For("owner/repo").ChecksWaitMax; got != time.Hour {
		t.Fatalf("default checks_wait_max = %s, want 1h", got)
	}
	cfg, err = LoadReviewConfig(writeReviewConfig(t, "[review]\nchecks_wait_max = \"90m\"\n\n[repos.\"owner/slow\".review]\nchecks_wait_max = \"3h\"\n"))
	if err != nil {
		t.Fatalf("LoadReviewConfig error: %v", err)
	}
	if got := cfg.For("owner/repo").ChecksWaitMax; got != 90*time.Minute {
		t.Fatalf("global checks_wait_max = %s, want 1h30m", got)
	}
	if got := cfg.For("owner/slow").ChecksWaitMax; got != 3*time.Hour {
		t.Fatalf("override checks_wait_max = %s, want 3h", got)
	}
	for _, bad := range []string{`"0s"`, `"-5m"`, `"soon"`, `60`} {
		if _, err := LoadReviewConfig(writeReviewConfig(t, "[review]\nchecks_wait_max = "+bad+"\n")); err == nil || !strings.Contains(err.Error(), "checks_wait_max") {
			t.Fatalf("checks_wait_max = %s must be refused naming checks_wait_max, got %v", bad, err)
		}
	}
	if !strings.Contains(DefaultConfig(Paths{}), `# checks_wait_max = "60m"`) {
		t.Fatal(`DefaultConfig missing # checks_wait_max = "60m"`)
	}
}

func TestReviewStopRoundDefaultsToSixWithRepositoryOverride(t *testing.T) {
	cfg, err := LoadReviewConfig(Paths{ConfigFile: filepath.Join(t.TempDir(), "missing.toml")})
	if err != nil {
		t.Fatalf("LoadReviewConfig(missing) error: %v", err)
	}
	if got := cfg.For("owner/repo").StopRound; got != 6 {
		t.Fatalf("default stop_round = %d, want 6", got)
	}
	cfg, err = LoadReviewConfig(writeReviewConfig(t, "[review]\nstop_round = 8\n\n[repos.\"owner/strict\".review]\nstop_round = 0\n"))
	if err != nil {
		t.Fatalf("LoadReviewConfig error: %v", err)
	}
	if got := cfg.For("owner/repo").StopRound; got != 8 {
		t.Fatalf("global stop_round = %d, want 8", got)
	}
	if got := cfg.For("owner/strict").StopRound; got != 0 {
		t.Fatalf("override stop_round = %d, want 0 (stop round disabled)", got)
	}
	if _, err := LoadReviewConfig(writeReviewConfig(t, "[review]\nstop_round = -1\n")); err == nil || !strings.Contains(err.Error(), "stop_round") {
		t.Fatalf("a negative stop_round must be refused naming stop_round, got %v", err)
	}
	if _, err := LoadReviewConfig(writeReviewConfig(t, "[review]\nstop_round = \"six\"\n")); err == nil {
		t.Fatal("a non-integer stop_round must be refused")
	}
	if !strings.Contains(DefaultConfig(Paths{}), "# stop_round = 6") {
		t.Fatal("DefaultConfig missing # stop_round = 6")
	}
}
