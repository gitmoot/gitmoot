package cli

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
)

const fixedLevelConfig = "\n[repos.\"owner/repo\".review]\nlevel = \"level3_required\"\n"

func appendHomeConfig(t *testing.T, home, text string) {
	t.Helper()
	paths, err := pathsFromFlag(home)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(paths.ConfigFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// #3360: a branch rule can require gitmoot/review-level, so a review request
// posts it where the level is fixed. Elsewhere the decision needs JEV, and a
// request must neither ask it nor touch the pull request.
func TestReviewRequestPostsAFixedReviewLevel(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		extra        []string
		decided      bool
		pullErr      error
		wantStatuses int
		wantWarning  string
	}{
		{name: "level in the config", config: fixedLevelConfig, wantStatuses: 1},
		{name: "no fixed level"},
		{name: "post-merge review", config: fixedLevelConfig, extra: []string{"--post-merge"}},
		{name: "head already has a level", config: fixedLevelConfig, decided: true},
		{name: "GitHub fails", config: fixedLevelConfig, pullErr: errors.New("HTTP 502"), wantWarning: "its level was not posted: HTTP 502; run gitmoot review level --repo owner/repo --pr 12"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, _, _, _, head := deltaReviewFixture(t)
			gh := &reviewLevelFakeGitHub{heads: map[int64]string{12: head}, pullErr: tc.pullErr}
			judge := &reviewLevelCountingJudge{}
			stubReviewLevel(t, gh, judge)
			appendHomeConfig(t, home, tc.config)
			if tc.decided {
				seedReviewLevelLog(t, home, reviewLevelSeed{"owner/repo", 12, head, reviewlevel.LevelRequired, "config"})
			}
			var stdout, stderr bytes.Buffer
			args := append(append([]string{"request"}, deltaReviewBase(home, head)...), "--role", "joltra")
			if code := runReview(append(args, tc.extra...), &stdout, &stderr); code != 0 {
				t.Fatalf("exit = %d, stderr = %s", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), reviewRequestDispatched) {
				t.Errorf("stdout = %s, want a dispatched review", stdout.String())
			}
			if len(gh.statuses) != tc.wantStatuses {
				t.Fatalf("statuses = %+v, want %d", gh.statuses, tc.wantStatuses)
			}
			if tc.wantStatuses == 1 && (gh.statuses[0].SHA != head || gh.statuses[0].State != "pending") {
				t.Errorf("status = %+v, want pending at %s", gh.statuses[0], head)
			}
			if judge.calls != 0 {
				t.Errorf("a review request asked JEV %d times", judge.calls)
			}
			if tc.wantWarning == "" && strings.Contains(stderr.String(), "level") || !strings.Contains(stderr.String(), tc.wantWarning) {
				t.Errorf("stderr = %q, want warning %q", stderr.String(), tc.wantWarning)
			}
		})
	}
}

// gitmoot/gitmoot is fixed by a built-in rule, without any setting.
func TestFixedReviewLevelCoversTheAlwaysReviewedRepo(t *testing.T) {
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+x"}}}
	judge := &reviewLevelCountingJudge{}
	stubReviewLevel(t, gh, judge)
	var warn bytes.Buffer
	postFixedReviewLevel(t.Context(), t.TempDir(), reviewRequestOutput{Repo: "gitmoot/gitmoot", PullRequest: 7, HeadSHA: lowRiskCLIHead}, &warn)
	if len(gh.statuses) != 1 || judge.calls != 0 || warn.Len() != 0 {
		t.Fatalf("statuses = %+v, JEV calls = %d, warnings = %q", gh.statuses, judge.calls, warn.String())
	}
}

// A request that comes in over the hub posts the level on the hub.
func TestHubReviewRequestPostsAFixedReviewLevel(t *testing.T) {
	home, _, _, _, head := deltaReviewFixture(t)
	gh := &reviewLevelFakeGitHub{heads: map[int64]string{12: head}}
	stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
	appendHomeConfig(t, home, fixedLevelConfig)
	previous := newAgentDispatchGitHubClient
	newAgentDispatchGitHubClient = func(string) github.Client {
		return reviewLoopPullRequestClient{pr: github.PullRequest{HeadRef: "feature/review", HeadSHA: head}}
	}
	t.Cleanup(func() { newAgentDispatchGitHubClient = previous })
	client, base := hubWorkClient(t, home, "joltra")
	status, body := hubCall(t, client, http.MethodPost, base+"/v1/reviews", "", `{"repo":"owner/repo","pr":12,"head_sha":"`+head+`","message":"m"}`)
	if status != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", status, body)
	}
	if len(gh.statuses) != 1 {
		t.Fatalf("statuses = %+v, want 1", gh.statuses)
	}
}
