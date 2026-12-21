package config

import (
	"os"
	"path/filepath"
	"testing"
)

// #3253: policy_refusal is a repository setting. "stop" and anything that
// cannot be read stop; undeclared and "fallback" keep the fleet default; a
// global declaration is refused as misplaced.
func TestReviewPolicyRefusalConfig3253(t *testing.T) {
	load := func(t *testing.T, content string) (ReviewConfig, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadReviewConfig(Paths{ConfigFile: path})
	}
	cfg, err := load(t, `
[repos."jerryfane/evolver".review]
policy_refusal = "stop"

[repos."gitmoot/gitmoot".review]
policy_refusal = "fallback"

[repos."owner/typo".review]
policy_refusal = "never"
`)
	if err != nil {
		t.Fatalf("LoadReviewConfig: %v", err)
	}
	for repo, want := range map[string]string{
		"jerryfane/evolver": ReviewPolicyRefusalStop,
		"gitmoot/gitmoot":   ReviewPolicyRefusalFallback,
		"owner/typo":        ReviewPolicyRefusalStop,
		"owner/undeclared":  ReviewPolicyRefusalFallback,
	} {
		got, err := cfg.ReviewPolicyRefusal(repo)
		if got != want || (err != nil) != (repo == "owner/typo") {
			t.Errorf("ReviewPolicyRefusal(%q) = %q, %v; want %q with an error only for the unreadable value", repo, got, err, want)
		}
	}
	if _, err := load(t, "[review]\npolicy_refusal = \"stop\"\n"); err == nil {
		t.Fatal("a global policy_refusal loaded without error, want it refused as repository-scoped")
	}
}
