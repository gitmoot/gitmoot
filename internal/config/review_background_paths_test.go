package config

import (
	"slices"
	"strings"
	"testing"
)

// #3090: background_paths is read as TOML defines it, per repository in any
// casing of its name; anything doubtful is an error, which leaves the normal
// level rules in force.
func TestReviewBackgroundPaths(t *testing.T) {
	const section = "[repos.\"owner/repo\".review]\n"
	for _, tc := range []struct {
		name    string
		body    string
		want    []string
		wantErr string
	}{
		{"unset", "[review]\nblocking_severity = \"P1\"\n", nil, ""},
		{"set", "[repos.\"Owner/Repo\".review]\nbackground_paths = [\"docs/**\", '**/*.md']\n", []string{"docs/**", "**/*.md"}, ""},
		{"multi-line array", section + "background_paths = [\n  \"docs/**\", # guides\n  \"**/*.md\",\n]\n", []string{"docs/**", "**/*.md"}, ""},
		{"quoted key", section + "\"background_paths\" = [\"docs/**\"]\n", []string{"docs/**"}, ""},
		{"escaped string", section + "background_paths = [\"docs/\\u002a\\u002a\"]\n", []string{"docs/**"}, ""},
		{"spellings agree", section + "background_paths = [\"docs/**\"]\n[repos.\"OWNER/repo\".review]\nbackground_paths = [\"docs/**\"]\n", []string{"docs/**"}, ""},
		{"spellings disagree", section + "background_paths = [\"docs/**\"]\n[repos.\"OWNER/repo\".review]\nbackground_paths = [\"**\"]\n", nil, "different background_paths"},
		{"not a list", section + "background_paths = \"docs/**\"\n", nil, "want an array"},
		{"empty list", section + "background_paths = []\n", nil, "empty list"},
		{"empty element", section + "background_paths = [\"docs/**\", \"\"]\n", nil, "empty glob"},
		{"non-string element", section + "background_paths = [\"docs/**\", 1]\n", nil, "glob string"},
		{"multi-line string", section + "background_paths = ['''docs/**''']\n", nil, "one-line"},
		{"invalid glob", section + "background_paths = [\"docs/**\", \"src/file*[\"]\n", nil, "invalid glob"},
		{"declared twice", section + "background_paths = [\"x[\"]\nbackground_paths = [\"docs/**\"]\n", nil, ""},
		{"global section", "[review]\nbackground_paths = [\"docs/**\"]\n", nil, "directly under"},
		{"quoted global key", "[review]\n\"background_paths\" = [\"docs/**\"]\n", nil, "directly under"},
		{"dotted key", "[repos.\"owner/repo\"]\nreview.background_paths = [\"docs/**\"]\n", nil, "directly under"},
		{"inline table", "[repos.\"owner/repo\"]\nreview = { background_paths = [\"docs/**\"] }\n", nil, "directly under"},
		{"table array", "[[repos]]\n[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/**\"]\n", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, got, err := LoadReviewLevelSettings(writeReviewConfig(t, tc.body), "owner/repo")
			if tc.want == nil && (tc.wantErr != "" || strings.HasPrefix(tc.name, "declared") || strings.HasPrefix(tc.name, "table")) {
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
	if _, _, got, err := LoadReviewLevelSettings(paths, "owner/repo"); err != nil || !slices.Equal(got, []string{"docs/**"}) {
		t.Fatalf("got %q, %v; want docs/** despite other/repo's error", got, err)
	}
}

// A background_paths declaration that cannot be read refuses the strict
// approval carry, like any other unreadable review setting, without
// affecting the rest of the review policy.
func TestAnUnreadableBackgroundPathsRefusesTheApprovalCarry(t *testing.T) {
	for name, declaration := range map[string]string{
		"not a list":     "[repos.\"owner/repo\".review]\nbackground_paths = true\n",
		"global section": "background_paths = [\"docs/**\"]\n",
		// Invalid TOML that a structural parse accepts: the second table
		// would add settings to the one background_paths was read from.
		"redefined table": "[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/**\"]\n[repos.\"owner/repo\".review]\nlevel = \"2\"\n",
		"key set twice":   "[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/**\"]\nlevel = \"2\"\nlevel = \"3\"\n",
	} {
		path := writeReviewConfig(t, "[review]\ncarry_approval_across_base_merge = true\nblocking_severity = \"P1\"\n"+declaration)
		cfg, err := LoadReviewConfig(path)
		if err != nil {
			t.Fatalf("%s: load: %v", name, err)
		}
		if cfg.CarryApprovalAcrossBaseMerge("owner/repo") {
			t.Fatalf("%s: the carry is allowed despite an unreadable background_paths", name)
		}
		if cfg.Global.BlockingSeverity != "P1" {
			t.Fatalf("%s: blocking severity %q, want P1 kept", name, cfg.Global.BlockingSeverity)
		}
		if _, _, background, backgroundErr := LoadReviewLevelSettings(path, "owner/repo"); background != nil || backgroundErr == nil {
			t.Fatalf("%s: background_paths %v (%v), want none and an error", name, background, backgroundErr)
		}
	}
	// Formatting a valid value across lines changes nothing.
	for name, declaration := range map[string]string{
		"one line":   "background_paths = [\"docs/**\", \"**/*.md\"]\n",
		"multi-line": "background_paths = [\n  \"docs/**\", # guides\n  '**/*.md',\n]\n",
	} {
		path := writeReviewConfig(t, "[review]\ncarry_approval_across_base_merge = true\n[repos.\"owner/repo\".review]\n"+declaration+"blocking_severity = \"P1\"\n")
		cfg, err := LoadReviewConfig(path)
		if err != nil || !cfg.CarryApprovalAcrossBaseMerge("owner/repo") || cfg.For("owner/repo").BlockingSeverity != "P1" {
			t.Fatalf("%s: a valid background_paths refused the carry or lost the next setting (err %v)", name, err)
		}
		if _, _, background, backgroundErr := LoadReviewLevelSettings(path, "owner/repo"); len(background) != 2 || backgroundErr != nil {
			t.Fatalf("%s: background_paths %v (%v), want both globs", name, background, backgroundErr)
		}
	}
}
