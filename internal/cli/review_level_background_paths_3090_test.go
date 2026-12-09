package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
)

const backgroundDocsConfig = "[repos.\"jerryfane/joltra\".review]\nbackground_paths = [\"docs/**\"]\n"

// #3090: renaming a fixed path into a background directory is a fixed-path
// change, level 3, in the daemon's classifier.
func TestARenameOutOfAFixedPathIsLevel3UnderBackgroundPaths(t *testing.T) {
	home := t.TempDir()
	writeReviewLevelConfig(t, home, backgroundDocsConfig)
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "docs/ci.yml", PreviousFilename: ".github/workflows/ci.yml", Status: "renamed"}}}
	judge := &lowRiskFailingJudge{}
	classify := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return judge }, time.Now)
	decision, err := classify(context.Background(), "jerryfane/joltra", 7, lowRiskCLIHead)
	if err != nil || decision.Level != reviewlevel.LevelRequired || decision.Source != "path" || judge.calls != 0 {
		t.Fatalf("decision %+v err %v classifier calls %d, want a fixed-path level 3", decision, err, judge.calls)
	}
}

// A background_paths level holds only while the current globs cover the
// head: the daemon decides it again on every poll (without JEV while they
// do), and once the key is removed the head is judged by JEV, with the
// earlier level 2 kept for the ratchet.
func TestTheDaemonRedecidesABackgroundLevelAgainstTheCurrentGlobs(t *testing.T) {
	home := t.TempDir()
	writeReviewLevelConfig(t, home, backgroundDocsConfig)
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "docs/guide.md", Patch: "+text"}}}
	judge := &lowRiskFailingJudge{}
	classify := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return judge }, time.Now)
	for poll := range 2 {
		decision, err := classify(context.Background(), "jerryfane/joltra", 7, lowRiskCLIHead)
		if err != nil || decision.Level != reviewlevel.LevelBackground || decision.Source != reviewlevel.SourceBackgroundPaths || judge.calls != 0 {
			t.Fatalf("poll %d: decision %+v err %v classifier calls %d, want background_paths level 2", poll, decision, err, judge.calls)
		}
	}
	writeReviewLevelConfig(t, home, "")
	decision, err := classify(context.Background(), "jerryfane/joltra", 7, lowRiskCLIHead)
	if err != nil || judge.calls == 0 || decision.Source == reviewlevel.SourceBackgroundPaths {
		t.Fatalf("after removing background_paths: decision %+v err %v classifier calls %d, want the head judged again", decision, err, judge.calls)
	}
}

// `review level` never posts a background_paths level for a head whose file
// list it did not read: a push between reading the head and its files is an
// error, and no status is written.
func TestReviewLevelRefusesAFileListFromAnotherHead(t *testing.T) {
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "docs/guide.md", Patch: "+text"}}, moveHeadOnFiles: strings.Repeat("f", 40)}
	judge := &reviewLevelCountingJudge{}
	stubReviewLevel(t, gh, judge)
	home := t.TempDir()
	writeReviewLevelConfig(t, home, backgroundDocsConfig)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"review", "level", "--repo", "jerryfane/joltra", "--pr", "7", "--home", home}, &stdout, &stderr); code == 0 {
		t.Fatalf("exit 0 with stdout %q, want the moved head refused", stdout.String())
	}
	if len(gh.statuses) != 0 || judge.calls != 0 || !strings.Contains(stderr.String(), "moved") {
		t.Fatalf("statuses %+v classifier calls %d stderr %q, want nothing posted and the move named", gh.statuses, judge.calls, stderr.String())
	}
}
