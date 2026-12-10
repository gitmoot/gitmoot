package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestLaterRoundsModelConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	content := `
[repos."jerryfane/energy-finance-map".review]
later_rounds_model = "anthropic/claude-opus-5-5"
later_rounds_model_until = "2026-12-17"

[repos."themartianapp/tandem".review]
later_rounds_model = "anthropic/claude-opus-5-5"
later_rounds_model_until = "2026-12-17T12:00:00Z"

[repos."owner/bad-model".review]
later_rounds_model = "not-provider-qualified"

[repos."owner/bad-date".review]
later_rounds_model = "anthropic/claude-opus-5-5"
later_rounds_model_until = "not-a-date"
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	paths := Paths{ConfigFile: cfgPath}

	// Active on trial repo (case-insensitive) through end of UTC day 2026-12-17.
	activeAt := time.Date(2026, 12, 17, 23, 59, 59, 0, time.UTC)
	got, err := LoadLaterRoundsModel(paths, "JerryFane/Energy-Finance-Map", activeAt)
	if err != nil {
		t.Fatalf("active repo err = %v", err)
	}
	if got != "anthropic/claude-opus-5-5" {
		t.Fatalf("active repo model = %q, want anthropic/claude-opus-5-5", got)
	}

	// Expired on 2026-12-18T00:00:00Z.
	expiredAt := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	got, err = LoadLaterRoundsModel(paths, "jerryfane/energy-finance-map", expiredAt)
	if err != nil {
		t.Fatalf("expired repo err = %v", err)
	}
	if got != "" {
		t.Fatalf("expired repo model = %q, want empty", got)
	}

	// RFC3339 expiry boundary: active before, expired at exact instant.
	got, err = LoadLaterRoundsModel(paths, "themartianapp/tandem", time.Date(2026, 12, 17, 11, 59, 59, 0, time.UTC))
	if err != nil || got != "anthropic/claude-opus-5-5" {
		t.Fatalf("before RFC3339 cutoff = (%q, %v), want (anthropic/claude-opus-5-5, nil)", got, err)
	}
	got, err = LoadLaterRoundsModel(paths, "themartianapp/tandem", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC))
	if err != nil || got != "" {
		t.Fatalf("at RFC3339 cutoff = (%q, %v), want (\"\", nil)", got, err)
	}

	// Unconfigured repository stays empty with no error.
	got, err = LoadLaterRoundsModel(paths, "other/repo", activeAt)
	if err != nil || got != "" {
		t.Fatalf("other repo = (%q, %v), want (\"\", nil)", got, err)
	}

	// Invalid model is a per-repo error (does not break valid repos above).
	if got, err := LoadLaterRoundsModel(paths, "owner/bad-model", activeAt); err == nil || got != "" {
		t.Fatalf("bad model = (%q, %v), want error and empty model", got, err)
	}

	// Invalid expiry is also a per-repo error (fail safe: never runs forever).
	if got, err := LoadLaterRoundsModel(paths, "owner/bad-date", activeAt); err == nil || got != "" {
		t.Fatalf("bad date = (%q, %v), want error and empty model", got, err)
	}
}

func TestLaterRoundsModelMisplacedInGlobalReviewErrors(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[review]\nlater_rounds_model = \"anthropic/claude-opus-5-5\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if _, err := LoadLaterRoundsModel(Paths{ConfigFile: cfgPath}, "owner/repo", time.Now().UTC()); err == nil {
		t.Fatal("expected error when later_rounds_model is placed in global [review]")
	}
}

func TestPrependReviewModel(t *testing.T) {
	base := []string{"openai-codex/gpt-6.2-sol", "devin/swe-2"}
	if got := PrependReviewModel(base, ""); !slices.Equal(got, base) {
		t.Fatalf("empty prepend = %v, want %v", got, base)
	}
	want := []string{"anthropic/claude-opus-5-5", "openai-codex/gpt-6.2-sol", "devin/swe-2"}
	if got := PrependReviewModel(base, "anthropic/claude-opus-5-5"); !slices.Equal(got, want) {
		t.Fatalf("prepend new = %v, want %v", got, want)
	}
	wantDedup := []string{"devin/swe-2", "openai-codex/gpt-6.2-sol"}
	if got := PrependReviewModel(base, "devin/swe-2"); !slices.Equal(got, wantDedup) {
		t.Fatalf("prepend existing = %v, want %v", got, wantDedup)
	}
}
