package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	_, repoErr := LoadReviewConfig(writeReviewConfig(t, `[repos."owner/sensitive".review]
blocking_severity = "critical"
remote_require_ci_green = maybe
`))
	if repoErr == nil {
		t.Fatal("bad repository fields must report a parse error")
	}
	if ReviewConfigErrorAffectsField(repoErr, "owner/ordinary", "remote_require_ci_green") {
		t.Fatalf("owner/sensitive's field error affects owner/ordinary: %v", repoErr)
	}
	if !ReviewConfigErrorAffectsField(repoErr, "Owner/Sensitive", "remote_require_ci_green") {
		t.Fatalf("owner/sensitive's remote_require_ci_green error does not affect it: %v", repoErr)
	}
	_, severityErr := LoadReviewConfig(writeReviewConfig(t, `[repos."owner/sensitive".review]
blocking_severity = "critical"
`))
	if severityErr == nil || ReviewConfigErrorAffectsField(severityErr, "owner/sensitive", "remote_require_ci_green") {
		t.Fatalf("a blocking_severity typo %v must not affect remote_require_ci_green", severityErr)
	}
	_, globalErr := LoadReviewConfig(writeReviewConfig(t, `[review]
remote_require_ci_green = maybe
`))
	if globalErr == nil || !ReviewConfigErrorAffectsField(globalErr, "owner/ordinary", "remote_require_ci_green") {
		t.Fatalf("global field error %v must affect every repository", globalErr)
	}
	if ReviewConfigErrorAffectsField(nil, "owner/ordinary", "remote_require_ci_green") {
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
