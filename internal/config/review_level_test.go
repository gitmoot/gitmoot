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
