package reviewlevel

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/jev"
)

type fakeJudge struct {
	calls  int
	risk   float64
	choice string
	probs  map[string]float64
	err    error
	drop   string
}

func (f *fakeJudge) Evaluate(_ context.Context, request jev.Request) (jev.Exchange, error) {
	f.calls++
	if f.err != nil {
		return jev.Exchange{}, f.err
	}
	if _, ok := request.Questions[questionRisk]; !ok {
		return jev.Exchange{}, errors.New("risk question not sent")
	}
	risk := f.risk
	probs := f.probs
	if probs == nil {
		probs = map[string]float64{f.choice: 0.9}
	}
	answers := map[string]jev.Answer{
		questionRisk:  {Type: "noul", Noul: &risk},
		questionLevel: {Type: "choice", Choice: f.choice, Probabilities: probs},
	}
	delete(answers, f.drop)
	return jev.Exchange{Response: jev.Response{Answers: answers}}, nil
}

func appInput(files ...File) Input {
	if len(files) == 0 {
		files = []File{{Path: "src/editor/timeline.ts", Patch: "@@ -1 +1 @@\n-old\n+new"}}
	}
	return Input{Repo: "jerryfane/joltra", PR: 1013, Title: "Show reframes", HeadSHA: "abc123", Files: files}
}

func TestDecidePrecedence(t *testing.T) {
	cases := []struct {
		name       string
		in         Input
		judge      *fakeJudge
		nilJudge   bool
		wantLevel  string
		wantSource string
		wantCalls  int
	}{
		{"gitmoot always reviewed without calling JEV", Input{Repo: "GitMoot/GitMoot", Files: appInput().Files}, &fakeJudge{choice: LevelNoReview}, false, LevelRequired, "repo", 0},
		{"fixed path forces review without calling JEV", appInput(File{Path: ".github/workflows/ci.yml", Patch: "+x"}), &fakeJudge{choice: LevelNoReview}, false, LevelRequired, "path", 0},
		{"lockfile in a subdirectory is a fixed path", appInput(File{Path: "app/Cargo.lock", Patch: "+x"}), &fakeJudge{choice: LevelNoReview}, false, LevelRequired, "path", 0},
		// #2752: kept fixed paths.
		{"migration is a fixed path", appInput(File{Path: "app/migrations/001.sql", Patch: "+x"}), &fakeJudge{choice: LevelNoReview}, false, LevelRequired, "path", 0},
		{"Flyway singular migration directory is a fixed path", appInput(File{Path: "src/main/resources/db/migration/V1__init.sql", Patch: "+x"}), &fakeJudge{choice: LevelNoReview}, false, LevelRequired, "path", 0},
		{"workflow sample goes to JEV", appInput(File{Path: ".github/workflows/ci.yml.example", Patch: "+x"}), &fakeJudge{risk: 0.05, choice: LevelNoReview}, false, LevelNoReview, "jev", 1},
		{"go.sum is a fixed path", appInput(File{Path: "go.sum", Patch: "+x"}), &fakeJudge{choice: LevelNoReview}, false, LevelRequired, "path", 0},
		{"credential gateway is a fixed path", appInput(File{Path: "internal/credgw/lease.go", Patch: "+x"}), &fakeJudge{choice: LevelNoReview}, false, LevelRequired, "path", 0},
		// #2752: handed to JEV.
		{"deploy env example goes to JEV", appInput(File{Path: "deploy/arcana-team.env.example", Patch: "+x"}), &fakeJudge{risk: 0.05, choice: LevelNoReview}, false, LevelNoReview, "jev", 1},
		{"deploy script goes to JEV", appInput(File{Path: "deploy/run.sh", Patch: "+x"}), &fakeJudge{risk: 0.05, choice: LevelNoReview}, false, LevelNoReview, "jev", 1},
		{"package.json goes to JEV", appInput(File{Path: "web/package.json", Patch: "+x"}), &fakeJudge{risk: 0.05, choice: LevelNoReview}, false, LevelNoReview, "jev", 1},
		{"go.mod goes to JEV", appInput(File{Path: "go.mod", Patch: "+x"}), &fakeJudge{risk: 0.05, choice: LevelNoReview}, false, LevelNoReview, "jev", 1},
		{"host config goes to JEV", appInput(File{Path: "fly.toml", Patch: "+x"}), &fakeJudge{risk: 0.05, choice: LevelNoReview}, false, LevelNoReview, "jev", 1},
		{"agent instructions go to JEV", appInput(File{Path: "AGENTS.md", Patch: "+x"}), &fakeJudge{risk: 0.05, choice: LevelNoReview}, false, LevelNoReview, "jev", 1},
		{"skill goes to JEV", appInput(File{Path: "skills/gitmoot/SKILL.md", Patch: "+x"}), &fakeJudge{risk: 0.05, choice: LevelNoReview}, false, LevelNoReview, "jev", 1},
		{"sample under a fixed path goes to JEV", appInput(File{Path: "app/migrations/001.sql.sample", Patch: "+x"}), &fakeJudge{risk: 0.05, choice: LevelNoReview}, false, LevelNoReview, "jev", 1},
		{"JEV still forces review for a deploy change", appInput(File{Path: "deploy/run.sh", Patch: "+x"}), &fakeJudge{risk: 0.2, choice: LevelRequired}, false, LevelRequired, "jev", 1},
		{"no key means review before merge", appInput(), nil, true, LevelRequired, "classifier_unavailable", 0},
		{"classifier error means review before merge", appInput(), &fakeJudge{err: errors.New("HTTP 503")}, false, LevelRequired, "classifier_error", 1},
		{"missing answer means review before merge", appInput(), &fakeJudge{choice: LevelBackground, drop: questionRisk}, false, LevelRequired, "classifier_error", 1},
		{"unoffered choice means review before merge", appInput(), &fakeJudge{choice: "level9"}, false, LevelRequired, "classifier_error", 1},
		{"risk above threshold forces review", appInput(), &fakeJudge{risk: 0.36, choice: LevelNoReview}, false, LevelRequired, "risk", 1},
		{"risk at threshold does not force review", appInput(), &fakeJudge{risk: 0.35, choice: LevelBackground}, false, LevelBackground, "jev", 1},
		{"uncertain means review before merge", appInput(), &fakeJudge{risk: 0.1, choice: "uncertain"}, false, LevelRequired, "uncertain", 1},
		{"incomplete diff cannot skip review entirely", appInput(File{Path: "assets/logo.png"}), &fakeJudge{risk: 0.1, choice: LevelNoReview}, false, LevelBackground, "truncated", 1},
		{"complete low-risk diff can skip review", appInput(), &fakeJudge{risk: 0.05, choice: LevelNoReview}, false, LevelNoReview, "jev", 1},
		{"jev can require review", appInput(), &fakeJudge{risk: 0.2, choice: LevelRequired}, false, LevelRequired, "jev", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var judge Judge
			if !tc.nilJudge {
				judge = tc.judge
			}
			got := Decide(context.Background(), judge, jev.DefaultModel, tc.in)
			if got.Level != tc.wantLevel || got.Source != tc.wantSource {
				t.Fatalf("Decide = %s/%s (%s), want %s/%s", got.Level, got.Source, got.Reason, tc.wantLevel, tc.wantSource)
			}
			if tc.judge != nil && tc.judge.calls != tc.wantCalls {
				t.Fatalf("judge calls = %d, want %d", tc.judge.calls, tc.wantCalls)
			}
			if got.HeadSHA != tc.in.HeadSHA {
				t.Fatalf("HeadSHA = %q, want %q", got.HeadSHA, tc.in.HeadSHA)
			}
		})
	}
}

// A level configured for the repository wins over the fixed paths and JEV,
// never over gitmoot/gitmoot, and the ratchet and an unreadable history leave
// it alone (owner decision 2026-12-03 for jerryfane/auto-agent).
func TestConfiguredLevel(t *testing.T) {
	configured := func(level string, files ...File) Input {
		in := appInput(files...)
		in.ConfiguredLevel = level
		return in
	}
	migration := File{Path: "apps/api/prisma/migrations/1_init/migration.sql", Patch: "+x"}
	cases := []struct {
		name       string
		in         Input
		wantLevel  string
		wantSource string
	}{
		{"wins over a fixed path", configured(LevelBackground, migration, File{Path: "pnpm-lock.yaml", Patch: "+x"}), LevelBackground, SourceConfig},
		{"wins over JEV", configured(LevelNoReview), LevelNoReview, SourceConfig},
		{"never over an always-reviewed repo", Input{Repo: "gitmoot/gitmoot", ConfiguredLevel: LevelNoReview, Files: []File{migration}}, LevelRequired, "repo"},
		{"an unknown level fails closed", configured("level2"), LevelRequired, "config_invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			judge := &fakeJudge{risk: 0.9, choice: LevelRequired}
			got := Decide(context.Background(), judge, jev.DefaultModel, tc.in)
			if got.Level != tc.wantLevel || got.Source != tc.wantSource || judge.calls != 0 {
				t.Fatalf("Decide = %s/%s (%s), judge calls %d; want %s/%s without JEV", got.Level, got.Source, got.Reason, judge.calls, tc.wantLevel, tc.wantSource)
			}
		})
	}

	fresh := Decide(context.Background(), nil, jev.DefaultModel, configured(LevelBackground, migration))
	if fresh.DiffComplete {
		t.Fatalf("configured decision asserts a complete diff it never inspected: %+v", fresh)
	}
	earlierPath := Record{Time: "2026-12-03T14:48:21Z", Decision: Decision{Level: LevelRequired, Source: "path", HeadSHA: "abc123"}}
	if got := Ratchet(fresh, []Record{earlierPath}); got.Level != LevelBackground || got.Source != SourceConfig || got.HeldBy != nil {
		t.Fatalf("Ratchet held the configured level: %+v", got)
	}
	if got := HistoryUnavailable(fresh, SourceHistoryUnreadable, "unreadable"); got.Level != LevelBackground || got.Source != SourceConfig {
		t.Fatalf("HistoryUnavailable raised the configured level: %+v", got)
	}
	// A configured level is not a judgement: once the config is removed, an
	// earlier configured level 3 does not hold a fresh JEV level 2.
	earlierConfig := Record{Time: "2026-12-03T15:00:00Z", Decision: Decision{Level: LevelRequired, Source: SourceConfig, HeadSHA: "abc123"}}
	jevLevel2 := Decision{Level: LevelBackground, Source: "jev", HeadSHA: "abc123"}
	if got := Ratchet(jevLevel2, []Record{earlierConfig}); got.Level != LevelBackground || got.Source != "jev" {
		t.Fatalf("an earlier configured level held a later judgement: %+v", got)
	}
}

func TestBuildStateTruncatesFairlyAndKeepsEveryPath(t *testing.T) {
	huge := "@@ -0,0 +1 @@\n+" + strings.Repeat("x", 3*StateBudgetBytes)
	in := appInput(
		File{Path: "big/generated.ts", Patch: huge},
		File{Path: "src/small.ts", Patch: "@@ -1 +1 @@\n-a\n+b"},
	)
	state, complete := BuildState(in)
	if complete || state["diffComplete"] != false {
		t.Fatalf("complete = %v, diffComplete = %v; want false", complete, state["diffComplete"])
	}
	diff := state["diff"].(string)
	if len(diff) > StateBudgetBytes {
		t.Fatalf("diff length %d exceeds budget %d", len(diff), StateBudgetBytes)
	}
	if !strings.Contains(diff, "+b") {
		t.Fatal("small file's change was dropped by the large file")
	}
	if !strings.Contains(diff, "[... file truncated ...]") {
		t.Fatal("truncated file carries no marker")
	}
	files := state["files"].([]string)
	if len(files) != 2 || files[0] != "big/generated.ts (+1/-0)" || files[1] != "src/small.ts (+1/-1)" {
		t.Fatalf("files = %v", files)
	}
}

func TestDecideRejectsNaNRisk(t *testing.T) {
	judge := &fakeJudge{risk: math.NaN(), choice: LevelNoReview}
	got := Decide(context.Background(), judge, jev.DefaultModel, appInput())
	if got.Level != LevelRequired || got.Source != "classifier_error" {
		t.Fatalf("NaN risk decided %s/%s, want level3_required/classifier_error", got.Level, got.Source)
	}
}

// A truncated diff judged level 2 with level 3 close behind fails closed
// (herdr#437: L3 p=0.44-0.50 on a truncated diff); a confident level 2 or a
// complete diff stays level 2.
func TestDecideTruncatedNearTieFailsClosed(t *testing.T) {
	truncated := appInput(File{Path: "assets/logo.png"}, File{Path: "src/app.ts", Patch: "+x"})
	cases := []struct {
		name       string
		in         Input
		l3         float64
		wantLevel  string
		wantSource string
	}{
		{"truncated near tie", truncated, 0.45, LevelRequired, "truncated_near_tie"},
		{"truncated confident level 2", truncated, 0.05, LevelBackground, "jev"},
		{"complete near tie", appInput(), 0.45, LevelBackground, "jev"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			judge := &fakeJudge{risk: 0.12, choice: LevelBackground, probs: map[string]float64{LevelBackground: 1 - tc.l3, LevelRequired: tc.l3}}
			got := Decide(context.Background(), judge, jev.DefaultModel, tc.in)
			if got.Level != tc.wantLevel || got.Source != tc.wantSource {
				t.Fatalf("Decide = %s/%s (%s), want %s/%s", got.Level, got.Source, got.Reason, tc.wantLevel, tc.wantSource)
			}
			if tc.wantSource == "truncated_near_tie" && (!strings.Contains(got.Reason, "truncated") || !strings.Contains(got.Reason, "p=0.45")) {
				t.Fatalf("reason %q does not name the truncated diff and the level 3 probability", got.Reason)
			}
		})
	}
}

func TestBuildStateStaysWithinBudgetForManyFiles(t *testing.T) {
	var files []File
	for i := range 3000 {
		files = append(files, File{Path: fmt.Sprintf("gen/file%04d.ts", i), Patch: "@@ -0,0 +1 @@\n+" + strings.Repeat("y", 40)})
	}
	state, complete := BuildState(appInput(files...))
	if complete {
		t.Fatal("complete = true for a truncated diff")
	}
	if diff := state["diff"].(string); len(diff) > StateBudgetBytes {
		t.Fatalf("diff length %d exceeds budget %d", len(diff), StateBudgetBytes)
	}
	if listed := state["files"].([]string); len(listed) != 3000 {
		t.Fatalf("files listed = %d, want every path", len(listed))
	}
}

func TestRecordedResponseValidationAndReuse(t *testing.T) {
	p01 := 0.1
	pBad := 1.5
	pNaN := math.NaN()
	validProbs := map[string]float64{LevelBackground: 0.9, LevelRequired: 0.1}

	invalid := []struct {
		name string
		d    Decision
	}{
		{"missing digest", Decision{RiskProbability: &p01, JEVChoice: LevelBackground, Probabilities: validProbs}},
		{"missing risk", Decision{RequestDigest: "sha256:abc", JEVChoice: LevelBackground, Probabilities: validProbs}},
		{"out of range risk", Decision{RequestDigest: "sha256:abc", RiskProbability: &pBad, JEVChoice: LevelBackground, Probabilities: validProbs}},
		{"NaN risk", Decision{RequestDigest: "sha256:abc", RiskProbability: &pNaN, JEVChoice: LevelBackground, Probabilities: validProbs}},
		{"invalid choice", Decision{RequestDigest: "sha256:abc", RiskProbability: &p01, JEVChoice: "level9", Probabilities: validProbs}},
		{"missing probabilities", Decision{RequestDigest: "sha256:abc", RiskProbability: &p01, JEVChoice: LevelBackground}},
		{"out of range probability", Decision{RequestDigest: "sha256:abc", RiskProbability: &p01, JEVChoice: LevelBackground, Probabilities: map[string]float64{LevelBackground: -0.1}}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := RecordedResponse(tc.d); ok {
				t.Fatalf("RecordedResponse accepted invalid decision: %+v", tc.d)
			}
		})
	}

	// Failed call never sets RequestDigest.
	failed := Decide(context.Background(), &fakeJudge{err: errors.New("HTTP 503")}, jev.DefaultModel, appInput())
	if failed.RequestDigest != "" || failed.AnswerReused {
		t.Fatalf("failed decision = %+v, want empty digest and AnswerReused=false", failed)
	}

	// First call records RequestDigest and raw answer; second reuses without calling judge.
	judge := &fakeJudge{risk: 0.25, choice: LevelBackground, probs: validProbs}
	first := Decide(context.Background(), judge, jev.DefaultModel, appInput())
	if judge.calls != 1 || first.RequestDigest == "" || first.AnswerReused || first.Level != LevelBackground {
		t.Fatalf("first = %+v (calls=%d)", first, judge.calls)
	}

	in := appInput()
	in.LookupAnswer = func(digest string) (jev.Response, bool) {
		if digest != first.RequestDigest {
			return jev.Response{}, false
		}
		return RecordedResponse(first)
	}
	second := Decide(context.Background(), judge, jev.DefaultModel, in)
	if judge.calls != 1 || !second.AnswerReused || second.Level != LevelBackground || second.RequestDigest != first.RequestDigest {
		t.Fatalf("second = %+v (calls=%d)", second, judge.calls)
	}

	// Changing the model parameter changes the digest and calls the judge again.
	differentModel := Decide(context.Background(), judge, "typesafe/jev-next", in)
	if judge.calls != 2 || differentModel.AnswerReused || differentModel.RequestDigest == first.RequestDigest {
		t.Fatalf("different model = %+v (calls=%d), want 2 calls and new digest", differentModel, judge.calls)
	}

	// A recorded response whose risk is above RiskThreshold (e.g. saved under a
	// looser older threshold as level2_background) is re-evaluated to level 3
	// without calling the judge again.
	higherRisk := 0.40
	olderThreshold := first
	olderThreshold.Level = LevelBackground
	olderThreshold.Source = "jev"
	olderThreshold.RiskProbability = &higherRisk
	inReeval := appInput()
	inReeval.LookupAnswer = func(digest string) (jev.Response, bool) {
		if digest != first.RequestDigest {
			return jev.Response{}, false
		}
		return RecordedResponse(olderThreshold)
	}
	third := Decide(context.Background(), judge, jev.DefaultModel, inReeval)
	if judge.calls != 2 || !third.AnswerReused || third.Level != LevelRequired || third.Source != "risk" {
		t.Fatalf("third = %+v (calls=%d), want level3_required/risk reused", third, judge.calls)
	}
}
