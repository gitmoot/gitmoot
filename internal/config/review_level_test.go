package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadReviewLevel pins the configured review level: only a repository
// section sets it, it binds only that repository, it is refused for a
// repository that always requires review, and an unreadable value is an error
// so the caller keeps the normal rules.
func TestLoadReviewLevel(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		repo    string
		want    string
		wantErr string
	}{
		{name: "missing config sets nothing", body: "", repo: "o/r", want: ""},
		{name: "undeclared repo sets nothing", body: "[repos.\"o/other\".review]\nlevel = \"level2_background\"\n", repo: "o/r", want: ""},
		{name: "declared level binds its repo", body: "[repos.\"o/r\".review]\nlevel = \"level2_background\"\n", repo: "o/r", want: "level2_background"},
		{name: "unrelated bad field does not change the answer", body: "[repos.\"o/r\".review]\nlevel = \"level1_no_review\"\nnative_fanout_enabled = maybe\n", repo: "o/r", want: "level1_no_review"},
		{name: "invalid value is an error", body: "[repos.\"o/r\".review]\nlevel = \"level2\"\n", repo: "o/r", wantErr: "unsupported level"},
		{name: "invalid value leaves other repos alone", body: "[repos.\"o/r\".review]\nlevel = \"level2\"\n", repo: "o/other", want: ""},
		{name: "global key is refused", body: "[review]\nlevel = \"level2_background\"\n", repo: "o/r", wantErr: "repository-scoped"},
		{name: "always-reviewed repo is refused", body: "[repos.\"gitmoot/gitmoot\".review]\nlevel = \"level2_background\"\n", repo: "gitmoot/gitmoot", wantErr: "always requires review"},
		{name: "always-reviewed repo in other casing is refused", body: "[repos.\"GitMoot/GitMoot\".review]\nlevel = \"level2_background\"\n", repo: "gitmoot/gitmoot", wantErr: "always requires review"},
		{name: "repository name matches case-insensitively", body: "[repos.\"Jerryfane/Auto-Agent\".review]\nlevel = \"level2_background\"\n", repo: "jerryfane/auto-agent", want: "level2_background"},
		{name: "sections in different casing that disagree are an error", body: "[repos.\"o/r\".review]\nlevel = \"level2_background\"\n[repos.\"O/R\".review]\nlevel = \"level3_required\"\n", repo: "o/r", wantErr: "different levels"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paths := Paths{ConfigFile: filepath.Join(t.TempDir(), "missing.toml")}
			if tc.body != "" {
				paths = writeReviewConfig(t, tc.body)
			}
			got, err := LoadReviewLevel(paths, tc.repo)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("LoadReviewLevel = %q, %v; want error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("LoadReviewLevel = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// A misplaced global level key refuses only the level: the rest of the review
// policy still loads without error.
func TestMisplacedReviewLevelKeepsOtherReviewControls(t *testing.T) {
	paths := writeReviewConfig(t, "[review]\nlevel = \"level2_background\"\nround_cap = 6\nnative_fanout_enabled = true\n")
	cfg, err := LoadReviewConfig(paths)
	if err != nil {
		t.Fatalf("LoadReviewConfig error = %v, want none", err)
	}
	if got := cfg.For("o/r"); got.RoundCap != 6 || !got.NativeFanoutEnabled {
		t.Fatalf("policy = %+v, want round_cap 6 and native fanout", got)
	}
	if _, err := cfg.ReviewLevel("o/r"); err == nil || !strings.Contains(err.Error(), "repository-scoped") {
		t.Fatalf("ReviewLevel error = %v, want repository-scoped", err)
	}
}
