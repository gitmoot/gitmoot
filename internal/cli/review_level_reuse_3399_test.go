package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
	prevGH, prevJudge := newReviewLevelGitHubClient, newReviewLevelJudge
	newReviewLevelGitHubClient = func() reviewLevelGitHubClient { return gh }
	newReviewLevelJudge = func(string) reviewlevel.Judge { return judge }
	t.Setenv(reviewLevelAPIKeyName, "test-key")
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		newReviewLevelGitHubClient, newReviewLevelJudge = prevGH, prevJudge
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

// #3399: a recorded answer whose risk is on the other side of the current
// RiskThreshold (e.g. saved under a looser threshold as level2_background) is
// re-evaluated without a new judge call, and setting a configured level takes
// effect immediately without calling the judge.
func TestReviewLevelThresholdAndConfigChangeWithoutNewCall3399(t *testing.T) {
	gh := &reviewLevelFakeGitHub{
		files: []github.PullRequestFile{{Filename: "app/ui.go", Patch: "+x"}},
	}
	judge := &scriptedReviewLevelJudge{risk: 0.12, choice: reviewlevel.LevelBackground}
	home := setupReviewLevelReuseTest(t, gh, judge)

	// Compute the exact digest for this PR request and seed a recorded answer
	// whose risk (0.40) exceeds RiskThreshold (0.35), recorded as level 2.
	in := reviewlevel.Input{
		Repo:    "jerryfane/joltra",
		PR:      7,
		Title:   "Change",
		HeadSHA: "0123456789abcdef0123456789abcdef01234567",
		Files:   []reviewlevel.File{{Path: "app/ui.go", ShownPath: "app/ui.go", Patch: "+x"}},
	}
	state, _ := reviewlevel.BuildState(in)
	digest, err := jev.RequestDigest(jev.Request{Model: jev.DefaultModel, State: state, Questions: reviewlevel.Questions()})
	if err != nil {
		t.Fatal(err)
	}
	risk := 0.40
	seeded := reviewlevel.Decision{
		Level:           reviewlevel.LevelBackground,
		Source:          "jev",
		Reason:          "impact judged by JEV (risk p=0.40)",
		HeadSHA:         in.HeadSHA,
		RiskProbability: &risk,
		JEVChoice:       reviewlevel.LevelBackground,
		Probabilities:   map[string]float64{reviewlevel.LevelBackground: 0.9, reviewlevel.LevelRequired: 0.1},
		DiffComplete:    true,
		RequestDigest:   digest,
	}
	if err := appendReviewLevelLog(home, "jerryfane/joltra", 7, seeded, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}

	// 1. Re-evaluating under current RiskThreshold (0.35) raises the decision to
	// level3_required/risk without calling the judge, and appends the new entry.
	first := runReviewLevelJSON(t, home)
	if judge.calls != 0 || !first.AnswerReused || first.Level != reviewlevel.LevelRequired || first.Source != "risk" {
		t.Fatalf("re-evaluated = %+v (calls=%d), want level3_required/risk reused without judge call", first, judge.calls)
	}
	if n := len(reviewLevelLogLines(t, home)); n != 2 {
		t.Fatalf("log lines after threshold raised level = %d, want 2", n)
	}

	// 2. Setting a configured level takes effect immediately without calling the judge.
	cfgPath := config.PathsForHome(home).ConfigFile
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("[repos.\"jerryfane/joltra\".review]\nlevel = \"level1_no_review\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := runReviewLevelJSON(t, home)
	if judge.calls != 0 || second.AnswerReused || second.Level != reviewlevel.LevelNoReview || second.Source != reviewlevel.SourceConfig {
		t.Fatalf("with configured level = %+v (calls=%d), want level1_no_review/config", second, judge.calls)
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

// #3399 (P3a): a reused level-3 answer meeting a locked record still warns
// that the decision could not be saved (HistoryUnavailable keeps level 3's
// original Source, so settleReviewLevel reports the lock error explicitly).
func TestReviewLevelReusedL3WarnsWhenRecordLocked3399(t *testing.T) {
	gh := &reviewLevelFakeGitHub{
		files: []github.PullRequestFile{{Filename: "app/ui.go", Patch: "+x"}},
	}
	judge := &scriptedReviewLevelJudge{risk: 0.50, choice: reviewlevel.LevelBackground}
	home := setupReviewLevelReuseTest(t, gh, judge)

	first := runReviewLevelJSON(t, home)
	if judge.calls != 1 || first.Level != reviewlevel.LevelRequired || first.Source != "risk" {
		t.Fatalf("first = %+v (calls=%d)", first, judge.calls)
	}

	lockPath := filepath.Join(config.PathsForHome(home).Home, reviewLevelLogName+".lock")
	lockFile, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lockFile.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lockFile.Close() })

	prevWait := reviewLevelLockWait
	reviewLevelLockWait = 50 * time.Millisecond
	t.Cleanup(func() { reviewLevelLockWait = prevWait })

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"review", "level", "--repo", "jerryfane/joltra", "--pr", "7", "--json", "--home", home}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, stderr.String())
	}
	var second reviewlevel.Decision
	if err := json.Unmarshal(stdout.Bytes(), &second); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, stdout.String())
	}
	if judge.calls != 1 || !second.AnswerReused || second.Level != reviewlevel.LevelRequired {
		t.Fatalf("second = %+v (calls=%d)", second, judge.calls)
	}
	if !strings.Contains(stderr.String(), "warning: could not save the decision to "+reviewLevelLogName) {
		t.Fatalf("stderr = %q, want save-failure warning for locked record", stderr.String())
	}
	if strings.Contains(stderr.String(), "--fresh") {
		t.Fatalf("stderr = %q, a reused answer needs no --fresh hint", stderr.String())
	}

	stderr.Reset()
	if code := Run([]string{"review", "level", "--repo", "jerryfane/joltra", "--pr", "7", "--fresh", "--home", home}, io.Discard, &stderr); code != 0 {
		t.Fatalf("fresh exit = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "if an earlier answer is recorded, later runs reuse it; run again with --fresh to replace it") {
		t.Fatalf("stderr = %q, want the hint about reusing an earlier recorded answer", stderr.String())
	}
}

// #3399 (P2): low-risk merge gate reuses an earlier valid recorded answer when
// the newest entry at the head is a classifier_error past retry backoff,
// appending one line and appending nothing on later polls.
func TestLowRiskReviewLevelReusesRecordedAnswerAfterClassifierError3399(t *testing.T) {
	home := t.TempDir()
	gh := &reviewLevelFakeGitHub{
		files: []github.PullRequestFile{{Filename: "app/ui.go", Patch: "+x"}},
	}
	judge := &scriptedReviewLevelJudge{risk: 0.12, choice: reviewlevel.LevelBackground}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	classify := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return judge }, func() time.Time { return now })
	ctx := context.Background()

	// 1. Initial poll records a valid answer with RequestDigest.
	first, err := classify(ctx, "jerryfane/joltra", 7, lowRiskCLIHead)
	if err != nil || first.Level != reviewlevel.LevelBackground || judge.calls != 1 {
		t.Fatalf("poll 1: decision = %+v err = %v calls = %d", first, err, judge.calls)
	}
	if n := len(reviewLevelLogLines(t, home)); n != 1 {
		t.Fatalf("log lines after poll 1 = %d, want 1", n)
	}

	// 2. Append a classifier_error as the newest entry at the head and advance
	// the clock past lowRiskClassifierRetryAfter.
	errDecision := reviewlevel.Decision{
		Level:   reviewlevel.LevelRequired,
		Source:  "classifier_error",
		Reason:  "HTTP 503",
		HeadSHA: lowRiskCLIHead,
	}
	if err := appendReviewLevelLog(home, "jerryfane/joltra", 7, errDecision, now); err != nil {
		t.Fatal(err)
	}
	if n := len(reviewLevelLogLines(t, home)); n != 2 {
		t.Fatalf("log lines after classifier_error = %d, want 2", n)
	}
	now = now.Add(lowRiskClassifierRetryAfter + time.Minute)

	// 3. Gate retries past backoff, reuses the recorded valid answer without a
	// judge call, and appends one new entry.
	second, err := classify(ctx, "jerryfane/joltra", 7, lowRiskCLIHead)
	if err != nil || second.Level != reviewlevel.LevelBackground || !second.AnswerReused || judge.calls != 1 {
		t.Fatalf("poll 2: decision = %+v err = %v calls = %d, want reused level2 without new judge call", second, err, judge.calls)
	}
	if n := len(reviewLevelLogLines(t, home)); n != 3 {
		t.Fatalf("log lines after poll 2 = %d, want 3 (one appended)", n)
	}

	// 4. Later polls append nothing and make no judge calls.
	for poll := 3; poll <= 4; poll++ {
		got, err := classify(ctx, "jerryfane/joltra", 7, lowRiskCLIHead)
		if err != nil || got.Level != reviewlevel.LevelBackground || judge.calls != 1 {
			t.Fatalf("poll %d: decision = %+v err = %v calls = %d", poll, got, err, judge.calls)
		}
	}
	if n := len(reviewLevelLogLines(t, home)); n != 3 {
		t.Fatalf("log lines after later polls = %d, want 3 (no extra appends)", n)
	}
}
