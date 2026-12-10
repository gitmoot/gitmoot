package reviewlevel

import (
	"context"
	"testing"
)

// #3090: a head whose every file matches background_paths is level 2 without
// asking JEV; a fixed path still decides level 3, and one file outside the
// globs (or a file list GitHub may have cut short) goes to JEV as before.
func TestBackgroundPathsDecideLevel2WithoutTheClassifier(t *testing.T) {
	// db/** covers a fixed path, which must still decide level 3.
	globs := []string{"docs/**", "**/*.md", "web/src/copy/*.json", "db/**"}
	many := make([]File, pullRequestFilesLimit)
	for i := range many {
		many[i] = File{Path: "docs/page.md", Patch: "@@"}
	}
	for _, tc := range []struct {
		name       string
		files      []File
		wantLevel  string
		wantSource string
		wantCalls  int
	}{
		{"every file matches", []File{{Path: "docs/guide/setup.md", Patch: "@@"}, {Path: "README.md", Patch: "@@"}, {Path: "web/src/copy/en.json", Patch: "@@"}},
			LevelBackground, SourceBackgroundPaths, 0},
		{"a fixed path also changes", []File{{Path: "docs/a.md", Patch: "@@"}, {Path: "db/migrations/0042.sql", Patch: "@@"}},
			LevelRequired, "path", 0},
		{"one file does not match", []File{{Path: "docs/a.md", Patch: "@@"}, {Path: "src/app.ts", Patch: "@@"}},
			LevelNoReview, "jev", 1},
		{"a rename within background paths", []File{{Path: "docs/new.md", PreviousPath: "docs/old.md", Patch: "@@"}},
			LevelBackground, SourceBackgroundPaths, 0},
		{"a rename out of a non-background path", []File{{Path: "docs/app.ts", PreviousPath: "src/app.ts", Patch: "@@"}},
			LevelNoReview, "jev", 1},
		{"a rename out of a fixed path", []File{{Path: "docs/ci.yml", PreviousPath: ".github/workflows/ci.yml", Patch: "@@"}},
			LevelRequired, "path", 0},
		// JEV is asked; the existing truncation rule then lifts its level 1.
		{"a file list at GitHub's cap", many, LevelBackground, "truncated", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			judge := &fakeJudge{choice: LevelNoReview}
			in := appInput(tc.files...)
			in.BackgroundPaths = globs
			decision := Decide(context.Background(), judge, "model", in)
			if decision.Level != tc.wantLevel || decision.Source != tc.wantSource || judge.calls != tc.wantCalls {
				t.Fatalf("decision %s/%s with %d classifier calls, want %s/%s with %d (%s)",
					decision.Level, decision.Source, judge.calls, tc.wantLevel, tc.wantSource, tc.wantCalls, decision.Reason)
			}
		})
	}
}

// A background_paths decision is a judgement of the pull request's files, so
// an earlier level 3 of the same pull request still holds it.
func TestAnEarlierLevel3HoldsABackgroundPathsDecision(t *testing.T) {
	fresh := Decision{Level: LevelBackground, Source: SourceBackgroundPaths, HeadSHA: "b"}
	held := Ratchet(fresh, []Record{{Time: "t", Decision: Decision{Level: LevelRequired, Source: "jev", HeadSHA: "a"}}})
	if held.Level != LevelRequired || held.Source != SourceRatchet {
		t.Fatalf("ratcheted decision %s/%s, want level 3 held", held.Level, held.Source)
	}
	if !RealJudgement(SourceBackgroundPaths) {
		t.Fatal("a background_paths decision does not hold a later one")
	}
}
