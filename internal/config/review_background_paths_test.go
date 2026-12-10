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
		// #3116: a padded repository name is the same repository, as the
		// level loader reads it (TestALevelUnderATrimmedRepositoryNameIsKept).
		{"padded name", "[repos.\"owner/repo \".review]\nbackground_paths = [\"docs/**\"]\n", []string{"docs/**"}, ""},
		{"padded spelling agrees", section + "background_paths = [\"docs/**\"]\n[repos.\"owner/repo \".review]\nbackground_paths = [\"docs/**\"]\n", []string{"docs/**"}, ""},
		{"padded spelling disagrees", section + "background_paths = [\"docs/**\"]\n[repos.\"owner/repo \".review]\nbackground_paths = [\"**\"]\n", nil, "different background_paths"},
		{"padded spelling unreadable", section + "background_paths = [\"docs/**\"]\n[repos.\" owner/repo\".review]\nbackground_paths = []\n", nil, "empty list"},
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
		// An inline table defines the review table as well (r3).
		"inline table redefined": "[repos.\"owner/repo\"]\nreview = {}\n[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/**\"]\n",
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

// #3090 r3: validity is TOML's, decided by a full decode. A # inside a
// literal glob is not a comment, so the level after the array still applies,
// and subtables of distinct array elements are valid, so they disable
// nothing.
func TestBackgroundPathsFollowTOMLSemantics(t *testing.T) {
	path := writeReviewConfig(t, "[review]\ncarry_approval_across_base_merge = true\n[repos.\"owner/repo\".review]\nbackground_paths = ['docs/C#/**', 'docs/**']\nlevel = \"level3_required\"\n")
	level, levelErr, background, backgroundErr := LoadReviewLevelSettings(path, "owner/repo")
	if level != "level3_required" || levelErr != nil {
		t.Fatalf("level %q (%v), want the explicit level3_required after a literal # glob", level, levelErr)
	}
	if !slices.Equal(background, []string{"docs/C#/**", "docs/**"}) || backgroundErr != nil {
		t.Fatalf("background_paths %q (%v)", background, backgroundErr)
	}

	path = writeReviewConfig(t, "[review]\ncarry_approval_across_base_merge = true\n[[example]]\n[example.meta]\nx = 1\n[[example]]\n[example.meta]\nx = 2\n[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/**\"]\n")
	cfg, err := LoadReviewConfig(path)
	if err != nil || !cfg.CarryApprovalAcrossBaseMerge("owner/repo") {
		t.Fatalf("subtables of distinct array elements refused the carry (err %v)", err)
	}
	if _, _, background, backgroundErr := LoadReviewLevelSettings(path, "owner/repo"); !slices.Equal(background, []string{"docs/**"}) || backgroundErr != nil {
		t.Fatalf("background_paths %q (%v), want docs/**", background, backgroundErr)
	}
}

// A level the line loader and the TOML decode read differently is an error
// for that repository, and its background_paths are refused with it: the
// normal level rules decide instead of either reading.
func TestALevelReadDifferentlyAsTOMLIsRefused(t *testing.T) {
	for name, lineLevel := range map[string]string{"line loader missed it": "", "line loader read another": "level1_no_review"} {
		cfg := ReviewConfig{
			repos: map[string]reviewPolicyOverride{"owner/repo": {level: lineLevel}},
			background: backgroundPathsPolicy{
				repos:   map[string][]string{"owner/repo": {"docs/**"}},
				repoErr: map[string]error{},
				levels:  map[string]any{"owner/repo": "level3_required"},
			},
		}
		cfg.crossCheckReviewLevels()
		if level, err := cfg.ReviewLevel("owner/repo"); level != "" || err == nil {
			t.Fatalf("%s: level %q (%v), want an error", name, level, err)
		}
		if background, err := cfg.ReviewBackgroundPaths("owner/repo"); background != nil || err == nil {
			t.Fatalf("%s: background_paths %q (%v), want none and an error", name, background, err)
		}
	}
}

// #3090 r4: an explicit level that cannot be read or reconciled may be level
// 3, so the waiver is withheld with it and the normal rules classify the head.
func TestAnUnreadableLevelWithholdsTheBackgroundWaiver(t *testing.T) {
	for name, body := range map[string]string{
		"level the line loader cannot read": "[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/**\"]\nlevel = \"level9\"\n",
		"conflicting casings": "[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/**\"]\nlevel = \"level3_required\"\n" +
			"[repos.\"Owner/Repo\".review]\nlevel = \"level2_background\"\n",
	} {
		level, levelErr, background, backgroundErr := LoadReviewLevelSettings(writeReviewConfig(t, body), "owner/repo")
		if level != "" || levelErr == nil || background != nil || backgroundErr == nil {
			t.Fatalf("%s: level %q (%v), background_paths %q (%v); want no level, no waiver, both errors", name, level, levelErr, background, backgroundErr)
		}
	}
}

// #3090 r4: a valid file is read at TOML's assignment boundaries, so text
// inside a multi-line string is neither a header nor an assignment and cannot
// override the real review table before it.
func TestTextInsideAMultiLineStringIsNotReadAsConfig(t *testing.T) {
	body := "[repos.\"owner/repo\".review]\nblocking_severity = \"P1\"\nlevel = \"level3_required\"\n" +
		"[hooks]\ncommand = \"\"\"\npattern = [draft\n[repos.\"owner/repo\".review]\nblocking_severity = \"P3\"\nlevel = \"level1_no_review\"\n\"\"\"\n"
	path := writeReviewConfig(t, body)
	cfg, err := LoadReviewConfig(path)
	if err != nil || cfg.For("owner/repo").BlockingSeverity != "P1" {
		t.Fatalf("blocking severity %q (%v), want P1 from the real table", cfg.For("owner/repo").BlockingSeverity, err)
	}
	if level, levelErr, _, _ := LoadReviewLevelSettings(path, "owner/repo"); level != "level3_required" || levelErr != nil {
		t.Fatalf("level %q (%v), want level3_required from the real table", level, levelErr)
	}
}

// #3090 r4: with no background_paths anywhere, a file TOML rejects keeps the
// approval carry the loader gave it before.
func TestInvalidTOMLWithoutBackgroundPathsKeepsTheCarry(t *testing.T) {
	path := writeReviewConfig(t, "[review]\ncarry_approval_across_base_merge = true\n[repos.\"other/repo\".review]]\nblocking_severity = \"P1\"\n")
	cfg, err := LoadReviewConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.background.doubtful() || !cfg.CarryApprovalAcrossBaseMerge("owner/repo") {
		t.Fatalf("carry %v, background doubt %v; want the carry kept with no background_paths declared", cfg.CarryApprovalAcrossBaseMerge("owner/repo"), cfg.background.err)
	}
}

// #3090 r5: valid TOML that tomledit cannot parse keeps the line reading, but
// the full decode still checks the level, so text inside a string cannot
// replace a real level 3.
func TestALevelInValidTOMLWithoutAStructuralParseIsStillChecked(t *testing.T) {
	body := "[repos.\"owner/repo\".review]\nlevel = \"level3_required\"\n" +
		"[hooks]\nenv = {\n  a = \"b\",\n}\ncommand = \"\"\"\n[repos.\"owner/repo\".review]\nlevel = \"level1_no_review\"\n\"\"\"\n"
	level, levelErr, _, _ := LoadReviewLevelSettings(writeReviewConfig(t, body), "owner/repo")
	if level == "level1_no_review" || (level != "level3_required" && levelErr == nil) {
		t.Fatalf("level %q (%v); want level3_required or a level error, never the string's level", level, levelErr)
	}
}

// #3090 r5: an escaped U+FFFD is a valid glob character, not a decode failure.
func TestAReplacementCharacterGlobIsReadable(t *testing.T) {
	body := "[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/\\uFFFD/**\"]\n"
	_, _, background, err := LoadReviewLevelSettings(writeReviewConfig(t, body), "owner/repo")
	if err != nil || len(background) != 1 || background[0] != "docs/\uFFFD/**" {
		t.Fatalf("background_paths %q (%v), want the decoded glob", background, err)
	}
}

// #3090 r7: a file TOML rejects never applies background_paths. Its carry is
// refused only for a background_paths setting the loader itself reads in a
// review table (any key spelling); text elsewhere decides nothing, and a
// declaration found elsewhere only adds a warning.
func TestInvalidTOMLWithholdsBackgroundPathsAndLeavesTheCarry(t *testing.T) {
	const stray = "[repos.\"other/repo\".review]]\nblocking_severity = \"P1\"\n"
	const optIn = "[repos.\"owner/repo\".review]\ncarry_approval_across_base_merge = true\n"
	for name, tc := range map[string]struct {
		body        string
		warn, carry bool
	}{
		"escaped key":                           {optIn + "\"\\u0062ackground_paths\" = [\"docs/**\"]\n" + stray, true, false},
		"bare key":                              {optIn + "background_paths = [\"docs/**\"]\n" + stray, true, false},
		"inline table":                          {optIn + "[repos.\"x/y\"]\nreview = { background_paths = [\"docs/**\"] }\n" + stray, true, true},
		"comment":                               {optIn + "# background_paths is not used here\n" + stray, false, true},
		"string value":                          {optIn + "blocking_severity = \"P1\"\n[hooks]\nnote = \"see background_paths\"\n" + stray, false, true},
		"no mention":                            {optIn + stray, false, true},
		"assignment inside a multi-line string": {optIn + "[hooks]\ncommand = \"\"\"\nbackground_paths = [\"docs/**\"]\n\"\"\"\n" + stray, false, true},
		"escaped key in a multi-line array":     {optIn + "[repos.\"x/y\"]\nreview = [\n  { \"\\u0062ackground_paths\" = [\"docs/**\"] },\n]\n" + stray, true, true},
		"table heading":                         {optIn + "[repos.\"x/y\".review.background_paths]\nglob = \"docs/**\"\n" + stray, true, true},
	} {
		cfg, err := LoadReviewConfig(writeReviewConfig(t, tc.body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := cfg.CarryApprovalAcrossBaseMerge("owner/repo"); got != tc.carry || cfg.background.doubtful() {
			t.Fatalf("%s: carry %v (want %v), background doubt %v", name, got, tc.carry, cfg.background.err)
		}
		for _, repo := range []string{"owner/repo", "x/y"} {
			background, err := cfg.ReviewBackgroundPaths(repo)
			if background != nil || (err != nil) != tc.warn {
				t.Fatalf("%s: %s background_paths %q (%v), want none, warning %v", name, repo, background, err, tc.warn)
			}
		}
	}
	// The r7 case (a string inside a malformed array of another table) and
	// the r8 case (a fake review section inside a multi-line command, with a
	// stray bracket elsewhere) leave the carry as an ordinary string does:
	// kept, as on main.
	for _, word := range []string{"background_paths", "ordinary"} {
		for name, body := range map[string]string{
			"r7": "[hooks]\nnotes = [\n  { dup = 1, dup = \"" + word + "\" },\n]\n",
			"r8": "[hooks]\ncommand = \"\"\"\n[review]\n" + word + " = [\"docs/**\"]\n[not_review]\n\"\"\"\n[unrelated]]\n",
		} {
			cfg, err := LoadReviewConfig(writeReviewConfig(t, optIn+body))
			if err != nil {
				t.Fatalf("%s %s: %v", name, word, err)
			}
			if !cfg.CarryApprovalAcrossBaseMerge("owner/repo") {
				t.Fatalf("%s %s: text inside a string value turned the carry off", name, word)
			}
		}
	}
}

// #3090 r5: the cross-check names a repository as the loader does, trimmed.
func TestALevelUnderATrimmedRepositoryNameIsKept(t *testing.T) {
	body := "[repos.\"owner/repo \".review]\nlevel = \"level3_required\"\n"
	level, levelErr, _, _ := LoadReviewLevelSettings(writeReviewConfig(t, body), "owner/repo")
	if level != "level3_required" || levelErr != nil {
		t.Fatalf("level %q (%v), want level3_required", level, levelErr)
	}
	conflict := body + "[repos.\"owner/repo\".review]\nlevel = \"level1_no_review\"\n"
	if level, levelErr, _, _ := LoadReviewLevelSettings(writeReviewConfig(t, conflict), "owner/repo"); level != "" || levelErr == nil {
		t.Fatalf("conflicting spellings: level %q (%v), want a level error", level, levelErr)
	}
	// #3090 r6: values the level reader trims to the same level agree.
	same := body + "[repos.\"owner/repo\".review]\nlevel = \" level3_required \"\n"
	if level, levelErr, _, _ := LoadReviewLevelSettings(writeReviewConfig(t, same), "owner/repo"); level != "level3_required" || levelErr != nil {
		t.Fatalf("same level, two spellings: level %q (%v), want level3_required", level, levelErr)
	}
}
