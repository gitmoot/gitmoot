package config

import (
	"slices"
	"strings"
	"testing"
)

// #3090: background_paths is read per repository, in any casing of its name;
// anything doubtful is an error, which leaves the normal level rules in force.
func TestReviewBackgroundPaths(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		want    []string
		wantErr string
	}{
		{"unset", "[review]\nblocking_severity = \"P1\"\n", nil, ""},
		{"set", "[repos.\"Owner/Repo\".review]\nbackground_paths = [\"docs/**\", \"**/*.md\"]\n", []string{"docs/**", "**/*.md"}, ""},
		{"spellings agree", "[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/**\"]\n[repos.\"OWNER/repo\".review]\nbackground_paths = [\"docs/**\"]\n", []string{"docs/**"}, ""},
		{"spellings disagree", "[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/**\"]\n[repos.\"OWNER/repo\".review]\nbackground_paths = [\"**\"]\n", nil, "different background_paths"},
		{"not a list", "[repos.\"owner/repo\".review]\nbackground_paths = \"docs/**\"\n", nil, "background_paths"},
		{"empty list", "[repos.\"owner/repo\".review]\nbackground_paths = []\n", nil, "empty list"},
		{"invalid glob", "[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/[\"]\n", nil, "invalid glob"},
		{"global section", "[review]\nbackground_paths = [\"docs/**\"]\n", nil, "repository-scoped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LoadReviewBackgroundPaths(writeReviewConfig(t, tc.body), "owner/repo")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || got != nil {
					t.Fatalf("got %q, %v; want no paths and an error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	// Another repository's error does not reach this one.
	paths := writeReviewConfig(t, "[repos.\"other/repo\".review]\nbackground_paths = []\n[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/**\"]\n")
	if got, err := LoadReviewBackgroundPaths(paths, "owner/repo"); err != nil || !slices.Equal(got, []string{"docs/**"}) {
		t.Fatalf("got %q, %v; want docs/** despite other/repo's error", got, err)
	}
}
