package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/jev"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
)

type scriptedReviewLevelJudge struct {
	calls   int
	risk    float64
	choice  string
	probs   map[string]float64
	err     error
	dropKey string
}

func (j *scriptedReviewLevelJudge) Evaluate(context.Context, jev.Request) (jev.Exchange, error) {
	j.calls++
	if j.err != nil {
		return jev.Exchange{}, j.err
	}
	risk := j.risk
	probs := j.probs
	if probs == nil {
		probs = map[string]float64{j.choice: 0.9, reviewlevel.LevelRequired: 0.1}
	}
	answers := map[string]jev.Answer{
		"fixed_category": {Type: "noul", Noul: &risk},
		"level":          {Type: "choice", Choice: j.choice, Probabilities: probs},
	}
	delete(answers, j.dropKey)
	return jev.Exchange{Response: jev.Response{Answers: answers}}, nil
}

func setupReviewLevelReuseTest(t *testing.T, gh *reviewLevelFakeGitHub, judge reviewlevel.Judge) string {
	t.Helper()
	prevGH, prevJudge, prevModel := newReviewLevelGitHubClient, newReviewLevelJudge, reviewLevelModel
	newReviewLevelGitHubClient = func() reviewLevelGitHubClient { return gh }
	newReviewLevelJudge = func(string) reviewlevel.Judge { return judge }
	t.Setenv(reviewLevelAPIKeyName, "test-key")
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		newReviewLevelGitHubClient, newReviewLevelJudge, reviewLevelModel = prevGH, prevJudge, prevModel
	})
	return t.TempDir()
}

func runReviewLevelJSON(t *testing.T, home string, extra ...string) reviewlevel.Decision {
	t.Helper()
	args := append([]string{"review", "level", "--repo", "jerryfane/joltra", "--pr", "7", "--json", "--home", home}, extra...)
	var stdout, stderr bytes.Buffer
	if code := Run(args, &stdout, &stderr); code != 0 {
		t.Fatalf("review level exit %d: %s", code, stderr.String())
	}
	var got reviewlevel.Decision
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, stdout.String())
	}
	return got
}

func reviewLevelLogLines(t *testing.T, home string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(config.PathsForHome(home).Home, reviewLevelLogName))
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

// #3399: an identical question reuses the recorded judge answer (1 model call,
// no duplicate log line, human + JSON output report reuse); changing diff,
// title or model asks again; --fresh asks again.
func TestReviewLevelAnswerReuse3399(t *testing.T) {
	gh := &reviewLevelFakeGitHub{
		title: "Polish timeline",
		files: []github.PullRequestFile{{Filename: "app/ui.go", Patch: "@@ -1 +1 @@\n-old\n+new"}},
	}
	judge := &scriptedReviewLevelJudge{risk: 0.12, choice: reviewlevel.LevelBackground}
	home := setupReviewLevelReuseTest(t, gh, judge)

	// 1. First call asks the judge and records the digest.
	var stdout1, stderr1 bytes.Buffer
	if code := Run([]string{"review", "level", "--repo", "jerryfane/joltra", "--pr", "7", "--home", home}, &stdout1, &stderr1); code != 0 {
		t.Fatalf("first exit %d: %s", code, stderr1.String())
	}
	if judge.calls != 1 {
		t.Fatalf("calls after first = %d, want 1", judge.calls)
	}
	if strings.Contains(stdout1.String(), "reused") {
		t.Fatalf("first output unexpectedly reported reuse:\n%s", stdout1.String())
	}
	if n := len(reviewLevelLogLines(t, home)); n != 1 {
		t.Fatalf("log lines after first = %d, want 1", n)
	}

	// 2. Identical question: 0 new judge calls, same decision, human output notes reuse, no extra log line.
	var stdout2, stderr2 bytes.Buffer
	if code := Run([]string{"review", "level", "--repo", "jerryfane/joltra", "--pr", "7", "--home", home}, &stdout2, &stderr2); code != 0 {
		t.Fatalf("second exit %d: %s", code, stderr2.String())
	}
	if judge.calls != 1 {
		t.Fatalf("calls after identical repeat = %d, want 1", judge.calls)
	}
	if !strings.Contains(stdout2.String(), "level: level2_background") || !strings.Contains(stdout2.String(), "reused recorded judge answer") {
		t.Fatalf("repeat human output:\n%s", stdout2.String())
	}
	if stderr2.Len() != 0 {
		t.Fatalf("unexpected stderr on repeat: %s", stderr2.String())
	}
	if n := len(reviewLevelLogLines(t, home)); n != 1 {
		t.Fatalf("log lines after identical repeat = %d, want 1 (no duplicate)", n)
	}

	// JSON reports answer_reused: true without a new call.
	dJSON := runReviewLevelJSON(t, home)
	if judge.calls != 1 || !dJSON.AnswerReused || dJSON.Level != reviewlevel.LevelBackground || dJSON.RequestDigest == "" {
		t.Fatalf("repeat JSON = %+v (calls=%d)", dJSON, judge.calls)
	}

	// 3. --fresh asks the judge again and records the new answer.
	judge.choice = reviewlevel.LevelNoReview
	freshDec := runReviewLevelJSON(t, home, "--fresh")
	if judge.calls != 2 || freshDec.AnswerReused {
		t.Fatalf("--fresh decision = %+v (calls=%d), want 2 calls and AnswerReused=false", freshDec, judge.calls)
	}
	// Ratchet still holds level 2 from the earlier real judgement, while the newest raw answer is now level1_no_review.
	if freshDec.Level != reviewlevel.LevelBackground || freshDec.Source != reviewlevel.SourceRatchet || freshDec.JEVChoice != reviewlevel.LevelNoReview {
		t.Fatalf("--fresh ratcheted decision = %+v", freshDec)
	}
	if n := len(reviewLevelLogLines(t, home)); n != 2 {
		t.Fatalf("log lines after --fresh = %d, want 2", n)
	}
	// Next non-fresh call reuses the newest recorded answer (from --fresh), still 2 calls.
	afterFresh := runReviewLevelJSON(t, home)
	if judge.calls != 2 || !afterFresh.AnswerReused || afterFresh.JEVChoice != reviewlevel.LevelNoReview {
		t.Fatalf("after --fresh = %+v (calls=%d), want reuse of newest answer", afterFresh, judge.calls)
	}

	// 4. Changed diff asks again.
	gh.files = []github.PullRequestFile{{Filename: "app/ui.go", Patch: "@@ -1 +1 @@\n-old\n+newer"}}
	diffDec := runReviewLevelJSON(t, home)
	if judge.calls != 3 || diffDec.AnswerReused {
		t.Fatalf("changed diff = %+v (calls=%d), want 3 calls", diffDec, judge.calls)
	}

	// 5. Changed title asks again.
	gh.title = "Polish timeline layout"
	titleDec := runReviewLevelJSON(t, home)
	if judge.calls != 4 || titleDec.AnswerReused {
		t.Fatalf("changed title = %+v (calls=%d), want 4 calls", titleDec, judge.calls)
	}

	// 6. Changed model asks again.
	reviewLevelModel = "typesafe/jev-next"
	modelDec := runReviewLevelJSON(t, home)
	if judge.calls != 5 || modelDec.AnswerReused {
		t.Fatalf("changed model = %+v (calls=%d), want 5 calls", modelDec, judge.calls)
	}
}

// #3399: failed and partial answers are never reused; once a valid answer is
// recorded, the next call reuses it.
func TestReviewLevelFailedAndPartialAnswersNotReused3399(t *testing.T) {
	gh := &reviewLevelFakeGitHub{
		files: []github.PullRequestFile{{Filename: "app/ui.go", Patch: "+x"}},
	}
	judge := &scriptedReviewLevelJudge{err: errors.New("HTTP 503")}
	home := setupReviewLevelReuseTest(t, gh, judge)

	// 1. Judge error -> level3_required, no digest recorded.
	first := runReviewLevelJSON(t, home)
	if judge.calls != 1 || first.Level != reviewlevel.LevelRequired || first.Source != "classifier_error" || first.RequestDigest != "" {
		t.Fatalf("failed first = %+v (calls=%d)", first, judge.calls)
	}

	// 2. Partial answer (missing fixed_category) -> asks again, still fails closed, not reused.
	judge.err = nil
	judge.choice = reviewlevel.LevelBackground
	judge.dropKey = "fixed_category"
	second := runReviewLevelJSON(t, home)
	if judge.calls != 2 || second.Level != reviewlevel.LevelRequired || second.Source != "classifier_error" || second.RequestDigest != "" {
		t.Fatalf("partial second = %+v (calls=%d)", second, judge.calls)
	}

	// 3. Valid answer -> asks again, succeeds and records digest.
	judge.dropKey = ""
	judge.risk = 0.10
	third := runReviewLevelJSON(t, home)
	if judge.calls != 3 || third.AnswerReused || third.Level != reviewlevel.LevelBackground || third.RequestDigest == "" {
		t.Fatalf("valid third = %+v (calls=%d)", third, judge.calls)
	}

	// 4. Repeat -> reuses the valid answer without calling the judge.
	fourth := runReviewLevelJSON(t, home)
	if judge.calls != 3 || !fourth.AnswerReused || fourth.Level != reviewlevel.LevelBackground {
		t.Fatalf("reused fourth = %+v (calls=%d)", fourth, judge.calls)
	}
}

// #3399: changing RiskThreshold or the repo's configured level produces the
// new outcome without calling the judge again.
func TestReviewLevelThresholdAndConfigChangeWithoutNewCall3399(t *testing.T) {
	gh := &reviewLevelFakeGitHub{
		files: []github.PullRequestFile{{Filename: "app/ui.go", Patch: "+x"}},
	}
	judge := &scriptedReviewLevelJudge{risk: 0.25, choice: reviewlevel.LevelBackground}
	home := setupReviewLevelReuseTest(t, gh, judge)

	// 1. At default RiskThreshold (0.35), risk 0.25 -> level2_background.
	first := runReviewLevelJSON(t, home)
	if judge.calls != 1 || first.Level != reviewlevel.LevelBackground || first.Source != "jev" {
		t.Fatalf("first = %+v (calls=%d)", first, judge.calls)
	}

	// 2. Lowering RiskThreshold below 0.25 raises the decision to level3_required without a new judge call,
	// and appends the new higher level to review-levels.jsonl.
	prevThreshold := reviewlevel.RiskThreshold
	reviewlevel.RiskThreshold = 0.20
	t.Cleanup(func() { reviewlevel.RiskThreshold = prevThreshold })

	second := runReviewLevelJSON(t, home)
	if judge.calls != 1 || !second.AnswerReused || second.Level != reviewlevel.LevelRequired || second.Source != "risk" {
		t.Fatalf("after threshold change = %+v (calls=%d), want level3_required/risk reused", second, judge.calls)
	}
	if n := len(reviewLevelLogLines(t, home)); n != 2 {
		t.Fatalf("log lines after threshold raised level = %d, want 2", n)
	}

	// 3. Setting a configured level takes effect immediately without calling the judge.
	cfgPath := config.PathsForHome(home).ConfigFile
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("[repos.\"jerryfane/joltra\".review]\nlevel = \"level1_no_review\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	third := runReviewLevelJSON(t, home)
	if judge.calls != 1 || third.AnswerReused || third.Level != reviewlevel.LevelNoReview || third.Source != reviewlevel.SourceConfig {
		t.Fatalf("with configured level = %+v (calls=%d), want level1_no_review/config", third, judge.calls)
	}
}

// #3399: an old log entry without request_digest is never reused; the judge is
// asked once and the new entry with request_digest is reused thereafter.
func TestReviewLevelLegacyLogEntryWithoutDigestAsksAgain3399(t *testing.T) {
	gh := &reviewLevelFakeGitHub{
		files: []github.PullRequestFile{{Filename: "app/ui.go", Patch: "+x"}},
	}
	judge := &scriptedReviewLevelJudge{risk: 0.10, choice: reviewlevel.LevelBackground}
	home := setupReviewLevelReuseTest(t, gh, judge)

	risk := 0.10
	legacy := reviewlevel.Decision{
		Level:           reviewlevel.LevelBackground,
		Source:          "jev",
		Reason:          "impact judged by JEV (risk p=0.10)",
		HeadSHA:         "0123456789abcdef0123456789abcdef01234567",
		RiskProbability: &risk,
		JEVChoice:       reviewlevel.LevelBackground,
		Probabilities:   map[string]float64{reviewlevel.LevelBackground: 0.9, reviewlevel.LevelRequired: 0.1},
		DiffComplete:    true,
		// RequestDigest intentionally empty (pre-#3399 log line).
	}
	if err := appendReviewLevelLog(home, "jerryfane/joltra", 7, legacy, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}

	first := runReviewLevelJSON(t, home)
	if judge.calls != 1 || first.AnswerReused || first.RequestDigest == "" {
		t.Fatalf("after legacy entry = %+v (calls=%d), want 1 call and new digest", first, judge.calls)
	}
	second := runReviewLevelJSON(t, home)
	if judge.calls != 1 || !second.AnswerReused {
		t.Fatalf("second = %+v (calls=%d), want reuse", second, judge.calls)
	}
}

// #3399: unreadable privacy settings (judge_withheld_paths) must fail closed
// and never reuse a previously recorded answer.
func TestReviewLevelUnreadablePrivacyNeverReuses3399(t *testing.T) {
	gh := &reviewLevelFakeGitHub{
		files: []github.PullRequestFile{{Filename: "app/ui.go", Patch: "+x"}},
	}
	judge := &scriptedReviewLevelJudge{risk: 0.10, choice: reviewlevel.LevelBackground}
	home := setupReviewLevelReuseTest(t, gh, judge)

	first := runReviewLevelJSON(t, home)
	if judge.calls != 1 || first.Level != reviewlevel.LevelBackground {
		t.Fatalf("first = %+v (calls=%d)", first, judge.calls)
	}

	// Corrupt config mentioning judge_withheld_paths so judgeWithheldPaths fails.
	cfgPath := config.PathsForHome(home).ConfigFile
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("[repos.\"jerryfane/joltra\".review\njudge_withheld_paths = [\"app/*\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := runReviewLevelJSON(t, home)
	if judge.calls != 1 || second.AnswerReused || second.Level != reviewlevel.LevelRequired || second.Source != "classifier_error" || !strings.Contains(second.Reason, "privacy settings are unreadable") {
		t.Fatalf("unreadable privacy = %+v (calls=%d), want fail-closed without reuse", second, judge.calls)
	}
}
