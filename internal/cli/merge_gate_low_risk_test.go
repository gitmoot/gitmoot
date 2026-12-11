package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/jev"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const lowRiskCLIHead = "0123456789abcdef0123456789abcdef01234567"

type lowRiskFailingJudge struct{ calls int }

func (j *lowRiskFailingJudge) Evaluate(context.Context, jev.Request) (jev.Exchange, error) {
	j.calls++
	return jev.Exchange{}, errors.New("jev unreachable")
}

// A classifier failure fails closed (level 3) and is reused for the backoff
// window instead of calling the classifier again on every poll.
func TestLowRiskReviewLevelCachesClassifierFailurePerHead(t *testing.T) {
	home := t.TempDir()
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
	judge := &lowRiskFailingJudge{}
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	classify := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return judge }, func() time.Time { return now })
	ctx := context.Background()

	for poll := range 3 {
		decision, err := classify(ctx, "gitmoot/test-check", 7, lowRiskCLIHead)
		if err != nil {
			t.Fatalf("poll %d: %v", poll, err)
		}
		if decision.Level != reviewlevel.LevelRequired || decision.Source != "classifier_error" {
			t.Fatalf("poll %d decision = %+v, want a fail-closed classifier_error", poll, decision)
		}
	}
	if judge.calls == 0 || judge.calls > jev.DefaultMaxRetries+1 {
		t.Fatalf("judge calls = %d, want one classification for three polls", judge.calls)
	}
	first := judge.calls
	now = now.Add(lowRiskClassifierRetryAfter)
	if _, err := classify(ctx, "gitmoot/test-check", 7, lowRiskCLIHead); err != nil {
		t.Fatal(err)
	}
	if judge.calls == first {
		t.Fatal("classifier not retried after the backoff window")
	}
}

// A head that moved while classifying is an error (leave open), not a level.
func TestLowRiskReviewLevelRefusesMovedHead(t *testing.T) {
	gh := &reviewLevelFakeGitHub{}
	classify := lowRiskReviewLevel(t.TempDir(), gh, func() reviewlevel.Judge { return &lowRiskFailingJudge{} }, time.Now)
	if _, err := classify(context.Background(), "gitmoot/test-check", 7, "ffffffffffffffffffffffffffffffffffffffff"); err == nil {
		t.Fatal("classification of a head that is not the pull request head succeeded")
	}
}

// A recorded exact-head decision is used without classifying again.
func TestLowRiskReviewLevelUsesRecordedExactHeadDecision(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	if err := appendReviewLevelLog(home, "gitmoot/test-check", 7, reviewlevel.Decision{HeadSHA: lowRiskCLIHead, Level: reviewlevel.LevelNoReview, Source: "jev"}, now); err != nil {
		t.Fatal(err)
	}
	judge := &lowRiskFailingJudge{}
	classify := lowRiskReviewLevel(home, &reviewLevelFakeGitHub{}, func() reviewlevel.Judge { return judge }, func() time.Time { return now })
	decision, err := classify(context.Background(), "gitmoot/test-check", 7, lowRiskCLIHead)
	if err != nil || decision.Level != reviewlevel.LevelNoReview || judge.calls != 0 {
		t.Fatalf("decision = %+v err = %v calls = %d; want the recorded level 1", decision, err, judge.calls)
	}
	raw, _ := os.ReadFile(filepath.Join(config.PathsForHome(home).Home, reviewLevelLogName))
	var entry reviewLevelLogEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		t.Fatal(err)
	}
}

// The low-risk gate takes a configured level over a fixed-path level 3 already
// recorded at the exact head, without reading the pull request or calling JEV,
// records it once, and reuses it on the next poll. Once the setting is gone the
// recorded configured level is not reused: the head is judged again.
func TestLowRiskReviewLevelUsesConfiguredLevel(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	writeReviewLevelConfig(t, home, "[repos.\"jerryfane/auto-agent\".review]\nlevel = \"level2_background\"\n")
	if err := appendReviewLevelLog(home, "jerryfane/auto-agent", 8, reviewlevel.Decision{HeadSHA: lowRiskCLIHead, Level: reviewlevel.LevelRequired, Source: "path"}, now); err != nil {
		t.Fatal(err)
	}
	gh := &reviewLevelFakeGitHub{pullErr: errors.New("pull request must not be read")}
	judge := &lowRiskFailingJudge{}
	classify := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return judge }, func() time.Time { return now })
	for poll := 1; poll <= 2; poll++ {
		decision, err := classify(context.Background(), "jerryfane/auto-agent", 8, lowRiskCLIHead)
		if err != nil || decision.Level != reviewlevel.LevelBackground || decision.Source != reviewlevel.SourceConfig || judge.calls != 0 {
			t.Fatalf("poll %d: decision = %+v err = %v calls = %d; want the configured level 2", poll, decision, err, judge.calls)
		}
	}
	if len(gh.statuses) != 1 || !strings.HasPrefix(gh.statuses[0].Description, "L2 background review") {
		t.Fatalf("statuses = %+v, want one level 2 status", gh.statuses)
	}
	history, err := reviewLevelHistory(home, "jerryfane/auto-agent", 8)
	if err != nil || len(history) != 2 || history[1].Source != reviewlevel.SourceConfig {
		t.Fatalf("history = %+v err = %v, want the configured level recorded once", history, err)
	}

	// Removing the setting records and posts the head's own level 3 once;
	// an invalid setting afterwards changes nothing further. GitHub keeps
	// showing the status posted above.
	shown := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: ".github/workflows/ci.yml", Patch: "+x"}}, shown: gh.shown}
	for i, body := range []string{"", "[repos.\"jerryfane/auto-agent\".review]\nlevel = \"level2\"\n"} {
		writeReviewLevelConfig(t, home, body)
		gh := shown
		gh.statuses = nil
		classify := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return judge }, func() time.Time { return now })
		decision, err := classify(context.Background(), "jerryfane/auto-agent", 8, lowRiskCLIHead)
		if err != nil || decision.Level != reviewlevel.LevelRequired || decision.Source != "path" {
			t.Fatalf("config %q: decision = %+v err = %v; want the head judged level 3 by its fixed path", body, decision, err)
		}
		wantStatuses := 0
		if i == 0 {
			wantStatuses = 1
		}
		if len(gh.statuses) != wantStatuses || (wantStatuses == 1 && !strings.HasPrefix(gh.statuses[0].Description, "L3 review before merge")) {
			t.Fatalf("config %q: statuses = %+v, want %d level 3 status", body, gh.statuses, wantStatuses)
		}
	}
}

// A status write that fails after the decision was recorded is retried on the
// next poll, and a status another writer replaced is corrected: publication is
// reconciled against the status GitHub shows, not the audit record.
func TestLowRiskReviewLevelRetriesAFailedStatusWrite(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	if err := appendReviewLevelLog(home, "jerryfane/auto-agent", 8, reviewlevel.Decision{HeadSHA: lowRiskCLIHead, Level: reviewlevel.LevelRequired, Source: "path"}, now); err != nil {
		t.Fatal(err)
	}
	writeReviewLevelConfig(t, home, "[repos.\"jerryfane/auto-agent\".review]\nlevel = \"level2_background\"\n")
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: ".github/workflows/ci.yml", Patch: "+x"}}, failStatuses: 1}
	judge := &lowRiskFailingJudge{}
	classify := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return judge }, func() time.Time { return now })
	poll := func(want string) {
		t.Helper()
		if _, err := classify(context.Background(), "jerryfane/auto-agent", 8, lowRiskCLIHead); err != nil {
			t.Fatal(err)
		}
		if n := len(gh.statuses); want == "" && n != 0 || want != "" && (n == 0 || !strings.HasPrefix(gh.statuses[n-1].Description, want)) {
			t.Fatalf("statuses = %+v, want the last starting %q", gh.statuses, want)
		}
	}
	poll("")                     // recorded; the status write fails
	poll("L2 background review") // nothing new to record; the status is published
	gh.statuses = nil
	poll("") // already published: no repeat

	// Removing the setting: the first L3 write fails, the next poll publishes it.
	writeReviewLevelConfig(t, home, "")
	gh.failStatuses = 1
	poll("")
	poll("L3 review before merge")

	// `gitmoot review level` run while the setting was briefly back posts L2
	// over the gate's L3; the next poll restores L3.
	gh.statuses = nil
	gh.show(github.CommitStatusInput{SHA: lowRiskCLIHead, State: "success", Context: workflow.GitmootReviewLevelContext, Description: "L2 background review"})
	poll("L3 review before merge")
	gh.statuses = nil
	poll("")
}

// Pull requests sharing a head share its status: polling one at level 2 does
// not replace the level 3 advice of another open at the same head, even when
// that one left the head and came back or cannot be read, and stops deferring
// to it once it is closed, has moved on, or the repository sets a level.
func TestLowRiskReviewLevelSharedHeadShowsTheStrictestLevel(t *testing.T) {
	const otherHead = "fedcba9876543210fedcba9876543210fedcba98"
	movedOn := &reviewlevel.Decision{HeadSHA: otherHead, Level: reviewlevel.LevelBackground, Source: "jev"}
	for _, tc := range []struct {
		name    string
		closed  bool
		later   *reviewlevel.Decision
		head    string
		pullErr error
		config  string
		// shown is the status GitHub shows before the poll; default level 3.
		shown string
		want  string
	}{
		{name: "open at the head", want: ""},
		{name: "back at the head", later: movedOn, want: ""},
		{name: "lookup fails", pullErr: errors.New("HTTP 502"), want: ""},
		{name: "lookup fails after level 2 was shown", pullErr: errors.New("HTTP 502"), shown: "L2 background review: merge after checks pass, then run gitmoot review request --post-merge", want: ""},
		{name: "closed", closed: true, want: "L2 background review"},
		{name: "moved to another head", later: movedOn, head: otherHead, want: "L2 background review"},
		{name: "repository level set", config: "[repos.\"jerryfane/auto-agent\".review]\nlevel = \"level2_background\"\n", want: "L2 background review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			now := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
			entries := []struct {
				pr       int
				decision reviewlevel.Decision
			}{
				{8, reviewlevel.Decision{HeadSHA: lowRiskCLIHead, Level: reviewlevel.LevelRequired, Source: "path"}},
				{9, reviewlevel.Decision{HeadSHA: lowRiskCLIHead, Level: reviewlevel.LevelBackground, Source: "jev"}},
			}
			if tc.later != nil {
				entries = append(entries, struct {
					pr       int
					decision reviewlevel.Decision
				}{8, *tc.later})
			}
			for _, entry := range entries {
				if err := appendReviewLevelLog(home, "jerryfane/auto-agent", entry.pr, entry.decision, now); err != nil {
					t.Fatal(err)
				}
			}
			if tc.config != "" {
				writeReviewLevelConfig(t, home, tc.config)
			}
			gh := &reviewLevelFakeGitHub{closed: map[int64]bool{8: tc.closed}, heads: map[int64]string{8: tc.head}, pullErr: tc.pullErr}
			// What the head shows already: #8's level 3, pending until a tested
			// approval settles there (#2908).
			shown, shownState := "L3 review before merge (path); waiting: no approved whole-head review at 0123456789ab", "pending"
			if tc.shown != "" {
				shown, shownState = tc.shown, "success"
			}
			gh.show(github.CommitStatusInput{SHA: lowRiskCLIHead, State: shownState, Context: workflow.GitmootReviewLevelContext, Description: shown})
			classify := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return &lowRiskFailingJudge{} }, func() time.Time { return now })
			decision, err := classify(context.Background(), "jerryfane/auto-agent", 9, lowRiskCLIHead)
			if err != nil || decision.Level != reviewlevel.LevelBackground {
				t.Fatalf("decision = %+v err = %v, want #9's own level 2", decision, err)
			}
			if n := len(gh.statuses); tc.want == "" && n != 0 || tc.want != "" && (n != 1 || !strings.HasPrefix(gh.statuses[0].Description, tc.want)) {
				t.Fatalf("statuses = %+v, want %q", gh.statuses, tc.want)
			}
		})
	}
}

// A sibling that cannot be read does not hide a stricter open sibling: the
// strictest candidates are looked up first.
func TestLowRiskReviewLevelSharedHeadLooksUpTheStrictestFirst(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	for pr, level := range map[int]string{8: reviewlevel.LevelBackground, 9: reviewlevel.LevelBackground, 10: reviewlevel.LevelRequired} {
		if err := appendReviewLevelLog(home, "jerryfane/auto-agent", pr, reviewlevel.Decision{HeadSHA: lowRiskCLIHead, Level: level, Source: "jev"}, now); err != nil {
			t.Fatal(err)
		}
	}
	gh := &reviewLevelFakeGitHub{failPulls: map[int64]bool{8: true}}
	gh.show(github.CommitStatusInput{SHA: lowRiskCLIHead, State: "success", Context: workflow.GitmootReviewLevelContext, Description: "L2 background review"})
	classify := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return &lowRiskFailingJudge{} }, func() time.Time { return now })
	if _, err := classify(context.Background(), "jerryfane/auto-agent", 9, lowRiskCLIHead); err != nil {
		t.Fatal(err)
	}
	if len(gh.statuses) != 1 || !strings.HasPrefix(gh.statuses[0].Description, "L3 review before merge") {
		t.Fatalf("statuses = %+v, want #10's level 3", gh.statuses)
	}
}

func TestLowRiskReviewLevelSharedHeadLookupErrorIncludesSiblingAndCause(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	for pr, level := range map[int]string{8: reviewlevel.LevelRequired, 9: reviewlevel.LevelBackground} {
		if err := appendReviewLevelLog(home, "jerryfane/auto-agent", pr, reviewlevel.Decision{HeadSHA: lowRiskCLIHead, Level: level, Source: "jev"}, now); err != nil {
			t.Fatal(err)
		}
	}
	cause := errors.New("HTTP 502")
	gh := &reviewLevelFakeGitHub{pullErr: cause}
	repo, err := github.ParseRepository("jerryfane/auto-agent")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = sharedHeadReviewLevel(context.Background(), gh, home, repo, 9, reviewlevel.Decision{HeadSHA: lowRiskCLIHead, Level: reviewlevel.LevelBackground, Source: "jev"})
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "#8") {
		t.Fatalf("err = %v, want sibling #8 wrapping %v", err, cause)
	}
}

// The low-risk merge gate sees the ratcheted level (#2674): a fresh level 2
// after an earlier level 3, and a level 2 recorded for the exact head before
// the ratchet existed, are both level 3, recorded once in status and log.
func TestLowRiskReviewLevelSeesRatchetedLevel(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	earlier := reviewLevelSeed{"gitmoot/test-check", 7, reviewLevelEarlierHead, reviewlevel.LevelRequired, "risk"}
	cases := []struct {
		name      string
		seeds     []reviewLevelSeed
		wantCalls int
	}{
		{"fresh judgement", []reviewLevelSeed{earlier}, 1},
		{"recorded exact-head drop", []reviewLevelSeed{earlier, {"gitmoot/test-check", 7, lowRiskCLIHead, reviewlevel.LevelBackground, "jev"}}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			seedReviewLevelLog(t, home, tc.seeds...)
			gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
			judge := &reviewLevelLevel2Judge{}
			classify := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return judge }, func() time.Time { return now })
			for poll := range 2 {
				decision, err := classify(context.Background(), "gitmoot/test-check", 7, lowRiskCLIHead)
				if err != nil || decision.Level != reviewlevel.LevelRequired || decision.Source != "ratchet" ||
					decision.HeadSHA != lowRiskCLIHead || !strings.Contains(decision.Reason, "head aaaaaaaaaaaa") {
					t.Fatalf("poll %d: decision = %+v err = %v; want level 3 held by head aaaaaaaa", poll, decision, err)
				}
			}
			if judge.calls != tc.wantCalls {
				t.Fatalf("judge calls = %d, want %d", judge.calls, tc.wantCalls)
			}
			if len(gh.statuses) != 1 || !strings.Contains(gh.statuses[0].Description, "ratchet: held by risk at aaaaaaaa") {
				t.Fatalf("statuses = %+v, want one ratchet status", gh.statuses)
			}
			raw, err := os.ReadFile(filepath.Join(config.PathsForHome(home).Home, reviewLevelLogName))
			if err != nil {
				t.Fatal(err)
			}
			if lines := strings.Split(strings.TrimSpace(string(raw)), "\n"); len(lines) != len(tc.seeds)+1 || !strings.Contains(lines[len(lines)-1], `"source":"ratchet"`) {
				t.Fatalf("log =\n%s\nwant one ratchet line after the seeds", raw)
			}
		})
	}
}

// A level 2 auto-merge requests the post-merge review once, however often the
// daemon replays the merged decision.
func TestLowRiskPostMergeReviewRequestedOnce(t *testing.T) {
	home, store, head := reviewRouterHome(t)
	ctx := context.Background()
	if err := store.UpsertTask(ctx, db.Task{ID: "task-12", RepoFullName: "owner/repo", Title: "t", State: "merged", Branch: "feature/review"}); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", PullRequest: 12, HeadSHA: head, Branch: "feature/review", ActingOrgRole: "joltra"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateJob(ctx, db.Job{ID: "pre-merge-review", Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Repo: "owner/repo", PullRequest: 12, Payload: string(payload)}); err != nil {
		t.Fatal(err)
	}
	previousGitHubFactory := newAgentDispatchGitHubClient
	newAgentDispatchGitHubClient = func(string) github.Client { return &reviewRoutingFixtureClient{head: head} }
	t.Cleanup(func() { newAgentDispatchGitHubClient = previousGitHubFactory })
	// The daemon gate carries the RESOLVED <home>/.gitmoot root (#459), and the
	// task payload head may be stale: the merged head decides.
	gate := daemonMergeGate{Store: store, Home: config.PathsForHome(home).Home}
	request := workflow.MergeRequest{Repo: "owner/repo", PullRequest: 12, HeadSHA: "stalestalestalestalestalestalestalestale", TaskID: "task-12"}
	for range 2 {
		gate.requestLowRiskPostMergeReview(ctx, request, workflow.MergeDecision{Merged: true, ReviewLevel: reviewlevel.LevelBackground, MergedHeadSHA: head})
	}
	jobs, err := store.ListReviewJobsForPullRequest(ctx, "owner/repo", 12)
	if err != nil {
		t.Fatal(err)
	}
	postMerge := 0
	for _, job := range jobs {
		if parsed, err := workflow.ParseJobPayload(job.Payload); err == nil && parsed.PostMergeReview {
			postMerge++
		}
	}
	events, err := store.ListTaskEvents(ctx, "task-12")
	if err != nil {
		t.Fatal(err)
	}
	requested := 0
	for _, event := range events {
		if event.Kind == lowRiskPostMergeReviewEventKind {
			requested++
		}
		if event.Kind == lowRiskPostMergeReviewOwedEventKind {
			t.Fatalf("post-merge review recorded as owed: %s", event.Reason)
		}
	}
	if postMerge != 1 || requested != 1 {
		t.Fatalf("post-merge review jobs = %d, request events = %d; want exactly one of each", postMerge, requested)
	}
}

// The per-repo low_risk value reaches the daemon's gate as LowRiskOnly, and a
// plain repo keeps the global kill switch.
func TestResolvedMergeGatePolicyCarriesLowRisk(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+`
[merge_gate]
auto_merge = false

[repos."gitmoot/test-check".merge_gate]
auto_merge = "low_risk"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	policy, ok := resolvedMergeGatePolicy(home, "gitmoot/test-check")
	var gate workflow.PolicyMergeGate
	applyResolvedMergeGatePolicy(&gate, policy)
	if !ok || !gate.AutoMerge || !gate.LowRiskOnly {
		t.Fatalf("gate = %+v ok = %v, want low-risk auto-merge", gate, ok)
	}
	if plain, ok := resolvedMergeGatePolicy(home, "jerryfane/noted"); !ok || plain.AutoMerge || plain.LowRiskOnly {
		t.Fatalf("plain repo policy = %+v, want the global kill switch", plain)
	}
	if !autoMergeEnabledResolver(home)("gitmoot/test-check") || autoMergeEnabledResolver(home)("jerryfane/noted") {
		t.Fatal("auto-merge resolver does not follow the per-repo low_risk opt-in")
	}
}

// The daemon passes its resolved <home>/.gitmoot root; the hook must read the
// review-levels.jsonl that `gitmoot review level --home <home>` writes.
func TestDaemonLowRiskReviewLevelReadsTheRealHome(t *testing.T) {
	home := t.TempDir()
	now := time.Now().UTC()
	if err := appendReviewLevelLog(home, "gitmoot/test-check", 7, reviewlevel.Decision{HeadSHA: lowRiskCLIHead, Level: reviewlevel.LevelNoReview, Source: "jev"}, now); err != nil {
		t.Fatal(err)
	}
	t.Setenv(reviewLevelAPIKeyName, "")
	decision, err := daemonLowRiskReviewLevel(config.PathsForHome(home).Home, &reviewLevelFakeGitHub{})(context.Background(), "gitmoot/test-check", 7, lowRiskCLIHead)
	if err != nil || decision.Level != reviewlevel.LevelNoReview {
		t.Fatalf("decision = %+v err = %v; want the recorded level 1 from the real home", decision, err)
	}
}
