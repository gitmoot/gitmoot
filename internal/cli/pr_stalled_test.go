package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	stallHeadA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	stallHeadB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

var stallNow = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

func greenStallFacts(age time.Duration) prStallFacts {
	at := stallNow.Add(-age)
	return prStallFacts{Repo: "owner/repo", PR: github.PullRequestFacts{
		Number: 7, Mergeable: "MERGEABLE", HeadSHA: stallHeadA, BaseRef: "main",
		CreatedAt: at, HeadCommittedAt: at,
		Checks: []github.PullRequestCheckFact{{Name: "ci", Bucket: "pass", StartedAt: at, CompletedAt: at}},
	}}
}

func TestClassifyStalledPR(t *testing.T) {
	with := func(f prStallFacts, edit func(*prStallFacts)) prStallFacts {
		edit(&f)
		return f
	}
	recentGate := stallNow.Add(-10 * time.Minute).Format("2006-01-02 15:04:05")
	trainPolicy := func(p *config.PRStalledPolicy) {
		p.MergeTrainChecks = []config.PRStalledTrainCheck{{Scope: "owner/repo", Check: "all-checks"}}
	}
	addCheck := func(f *prStallFacts, name, bucket string) {
		at := f.PR.HeadCommittedAt
		f.PR.Checks = append(f.PR.Checks, github.PullRequestCheckFact{Name: name, Bucket: bucket, StartedAt: at, CompletedAt: at})
	}
	tests := []struct {
		name      string
		facts     prStallFacts
		policy    func(*config.PRStalledPolicy)
		wantState string // "" = not stalled
		wantCause string // a fragment the cause must name
	}{
		{name: "conflicting PR with no CI names the conflict", wantState: prStallNoCIOnHead, wantCause: "conflicting",
			facts: with(greenStallFacts(time.Hour), func(f *prStallFacts) { f.PR.Checks = nil; f.PR.Mergeable = "CONFLICTING" })},
		{name: "draft with no CI names the draft", wantState: prStallNoCIOnHead, wantCause: "draft",
			facts: with(greenStallFacts(time.Hour), func(f *prStallFacts) { f.PR.Checks = nil; f.PR.Draft = true })},
		{name: "no CI within the threshold is not yet stalled",
			facts: with(greenStallFacts(10*time.Minute), func(f *prStallFacts) { f.PR.Checks = nil })},
		{name: "required check red for 7h", wantState: prStallCIRed,
			facts: with(greenStallFacts(7*time.Hour), func(f *prStallFacts) { f.PR.Checks[0].Bucket = "fail" })},
		{name: "red required check on a PR with a ci_red skip label is not ci_red",
			policy: func(p *config.PRStalledPolicy) { p.CIRedSkipLabels = []string{"ci:batch"} },
			facts: with(greenStallFacts(7*time.Hour), func(f *prStallFacts) {
				f.PR.Checks[0].Bucket = "fail"
				f.PR.Labels = []string{"area:db", "CI:Batch"}
			})},
		{name: "a label not in ci_red_skip_labels leaves ci_red", wantState: prStallCIRed,
			policy: func(p *config.PRStalledPolicy) { p.CIRedSkipLabels = []string{"ci:batch"} },
			facts: with(greenStallFacts(7*time.Hour), func(f *prStallFacts) {
				f.PR.Checks[0].Bucket = "fail"
				f.PR.Labels = []string{"ci:fast"}
			})},
		{name: "a failing check that is not required is not red",
			facts: with(greenStallFacts(7*time.Hour), func(f *prStallFacts) {
				f.PR.Checks[0].Bucket = "fail"
				f.PR.Required, f.PR.RequiredKnown = []string{"other"}, true
				addCheck(f, "other", "pass")
				f.Level = reviewlevel.LevelRequired
				f.ReviewRunning = true
			})},
		{name: "level 3 green with no review at the head", wantState: prStallAwaitingReview,
			facts: with(greenStallFacts(2*time.Hour), func(f *prStallFacts) { f.Level = reviewlevel.LevelRequired })},
		{name: "no recorded level counts as level 3", wantState: prStallAwaitingReview, wantCause: "level unknown",
			facts: greenStallFacts(2 * time.Hour)},
		{name: "level 2 green is green_not_merged, never awaiting_review", wantState: prStallGreenNotMerged,
			facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) { f.Level = reviewlevel.LevelBackground })},
		{name: "level 2 green with changes_requested verdict is not stalled",
			facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) {
				f.Level, f.Verdict, f.VerdictAt = reviewlevel.LevelBackground, "changes_requested", stallNow.Add(-2*time.Hour)
			})},
		{name: "level 1 green with changes_requested verdict is not stalled",
			facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) {
				f.Level, f.Verdict, f.VerdictAt = reviewlevel.LevelNoReview, "changes_requested", stallNow.Add(-2*time.Hour)
			})},
		{name: "level 2 green with approved verdict is green_not_merged", wantState: prStallGreenNotMerged, wantCause: "level 2, approved and green, not merged",
			facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) {
				f.Level, f.Verdict, f.VerdictAt = reviewlevel.LevelBackground, "approved", stallNow.Add(-2*time.Hour)
			})},
		{name: "level 3 green with a review running at the head",
			facts: with(greenStallFacts(5*time.Hour), func(f *prStallFacts) { f.Level = reviewlevel.LevelRequired; f.ReviewRunning = true })},
		{name: "level 3 approved and green for 3h", wantState: prStallGreenNotMerged,
			facts: with(greenStallFacts(5*time.Hour), func(f *prStallFacts) {
				f.Level, f.Verdict, f.VerdictAt = reviewlevel.LevelRequired, "approved", stallNow.Add(-3*time.Hour)
			})},
		{name: "approved an hour ago is within the threshold",
			facts: with(greenStallFacts(5*time.Hour), func(f *prStallFacts) {
				f.Level, f.Verdict, f.VerdictAt = reviewlevel.LevelRequired, "approved", stallNow.Add(-time.Hour)
			})},
		{name: "an armed merge gate making progress",
			facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) {
				f.Level = reviewlevel.LevelBackground
				f.MergeGate = &db.MergeGate{State: "pending", UpdatedAt: recentGate}
			})},
		{name: "draft for 13h", wantState: prStallDraftStale,
			facts: with(greenStallFacts(13*time.Hour), func(f *prStallFacts) { f.PR.Draft = true })},
		{name: "a hold at the head silences it",
			facts: with(greenStallFacts(13*time.Hour), func(f *prStallFacts) { f.PR.Draft = true; f.Hold = &prHold{Head: stallHeadA} })},
		{name: "a hold at an older head does not", wantState: prStallDraftStale,
			facts: with(greenStallFacts(13*time.Hour), func(f *prStallFacts) { f.PR.Draft = true; f.Hold = &prHold{Head: stallHeadB} })},
		// gitmoot's own statuses are not CI (#2679 review P2-1).
		{name: "a pending merge-gate status does not hide green_not_merged", wantState: prStallGreenNotMerged,
			facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) {
				f.Level = reviewlevel.LevelBackground
				addCheck(f, "gitmoot/merge-gate", "pending")
			})},
		{name: "a failed merge-gate status is not ci_red", wantState: prStallGreenNotMerged,
			facts: with(greenStallFacts(7*time.Hour), func(f *prStallFacts) {
				f.Level = reviewlevel.LevelBackground
				addCheck(f, "gitmoot/merge-gate", "fail")
				addCheck(f, "gitmoot/review-level", "pass")
			})},
		{name: "only gitmoot statuses is no CI", wantState: prStallNoCIOnHead,
			facts: with(greenStallFacts(time.Hour), func(f *prStallFacts) {
				f.PR.Checks = nil
				addCheck(f, "gitmoot/merge-gate", "pass")
			})},
		// A truncated check page is not evidence of green (P2-2).
		{name: "truncated checks are not green for level 2",
			facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) { f.Level = reviewlevel.LevelBackground; f.PR.ChecksTruncated = true })},
		{name: "truncated checks are not green for level 3",
			facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) { f.Level = reviewlevel.LevelRequired; f.PR.ChecksTruncated = true })},
		{name: "truncated checks with a failed required check are ci_red", wantState: prStallCIRed, wantCause: "checks truncated",
			facts: with(greenStallFacts(7*time.Hour), func(f *prStallFacts) { f.PR.ChecksTruncated = true; f.PR.Checks[0].Bucket = "fail" })},
		// A known required set must have reported in full (P2-3).
		{name: "red only on the merge train's check, unreviewed", wantState: prStallAwaitingReview, wantCause: `red only on the merge train's check "all-checks"`,
			policy: trainPolicy, facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) { addCheck(f, "all-checks", "fail") })},
		{name: "red only on the merge train's check, approved", wantState: prStallWaitingForTrain, wantCause: "approved",
			policy: trainPolicy, facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) {
				f.Verdict, f.VerdictAt = "approved", stallNow.Add(-3*time.Hour)
				f.PR.Required, f.PR.RequiredKnown = []string{"all-checks"}, true
				addCheck(f, "all-checks", "fail")
			})},
		{name: "a real failure beside the merge train's check", wantState: prStallCIRed, wantCause: `check "lint" failed`,
			policy: trainPolicy, facts: with(greenStallFacts(7*time.Hour), func(f *prStallFacts) {
				f.Verdict = "approved"
				f.PR.Required, f.PR.RequiredKnown = []string{"all-checks"}, true
				addCheck(f, "all-checks", "fail")
				addCheck(f, "lint", "fail")
			})},
		{name: "another repository's merge train check", wantState: prStallCIRed,
			policy: trainPolicy, facts: with(greenStallFacts(7*time.Hour), func(f *prStallFacts) {
				f.Repo = "owner/other"
				addCheck(f, "all-checks", "fail")
			})},
		{name: "a required check that never reported", wantState: prStallCheckMissing, wantCause: `required check "e2e" never reported`,
			facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) {
				f.Level = reviewlevel.LevelBackground
				f.PR.Required, f.PR.RequiredKnown = []string{"ci", "e2e"}, true
			})},
		{name: "a missing required check before the threshold is not green",
			policy: func(p *config.PRStalledPolicy) { p.NoCIAfter = 10 * time.Hour },
			facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) {
				f.Level = reviewlevel.LevelBackground
				f.PR.Required, f.PR.RequiredKnown = []string{"ci", "e2e"}, true
			})},
		{name: "every required check passed is green", wantState: prStallGreenNotMerged,
			facts: with(greenStallFacts(3*time.Hour), func(f *prStallFacts) {
				f.Level = reviewlevel.LevelBackground
				f.PR.Required, f.PR.RequiredKnown = []string{"ci", "e2e"}, true
				addCheck(f, "e2e", "pass")
				addCheck(f, "optional", "pending")
			})},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policy := config.DefaultPRStalledPolicy()
			if test.policy != nil {
				test.policy(&policy)
			}
			stall, ok := classifyStalledPR(test.facts, policy, stallNow)
			if test.wantState == "" {
				if ok {
					t.Fatalf("classified %+v, want not stalled", stall)
				}
				return
			}
			if !ok || stall.State != test.wantState {
				t.Fatalf("classified %+v (stalled=%v), want %s", stall, ok, test.wantState)
			}
			if !strings.Contains(stall.Cause, test.wantCause) {
				t.Fatalf("cause %q does not name %q", stall.Cause, test.wantCause)
			}
		})
	}
}

// fakeStalledGitHub serves one repository's open pull requests and counts the
// GraphQL queries.
type fakeStalledGitHub struct {
	pulls   []github.PullRequestFacts
	queries int
}

func (f *fakeStalledGitHub) OpenPullRequestFacts(context.Context, github.Repository) (github.OpenPullRequestFacts, error) {
	f.queries++
	return github.OpenPullRequestFacts{PullRequests: append([]github.PullRequestFacts(nil), f.pulls...), Total: len(f.pulls), Cost: 2}, nil
}

func (f *fakeStalledGitHub) GetPullRequest(_ context.Context, _ github.Repository, number int64) (github.PullRequest, error) {
	for _, pull := range f.pulls {
		if int64(pull.Number) == number {
			return github.PullRequest{Number: number, State: "open", HeadSHA: pull.HeadSHA}, nil
		}
	}
	return github.PullRequest{}, io.EOF
}

func noCIPull(number int, head string, committed time.Time) github.PullRequestFacts {
	return github.PullRequestFacts{Number: number, Mergeable: "CONFLICTING", HeadSHA: head, BaseRef: "main",
		CreatedAt: committed, HeadCommittedAt: committed}
}

// stalledSweepFixture is blockedTaskRoutingFixture ("lane", child of "owner",
// is the most specific owner of gitmoot/gitmoot) with PR 7 implemented by
// "owner".
func stalledSweepFixture(t *testing.T) (string, *db.Store, *fakeStalledGitHub) {
	t.Helper()
	home, store := blockedTaskRoutingFixture(t)
	if err := store.CreateJob(context.Background(), db.Job{
		ID: "impl-7", Agent: "coder", Type: "implement", State: string(workflow.JobSucceeded),
		Payload: mustJobPayload(t, workflow.JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 7, ActingOrgRole: "owner"}),
	}); err != nil {
		t.Fatal(err)
	}
	return home, store, &fakeStalledGitHub{}
}

func runStalledSweep(t *testing.T, home string, store *db.Store, gh *fakeStalledGitHub, now time.Time) {
	t.Helper()
	runStalledSweepOf(t, home, store, gh, now, "gitmoot/gitmoot")
}

// runStalledSweepOf is one tick over repos.
func runStalledSweepOf(t *testing.T, home string, store *db.Store, gh *fakeStalledGitHub, now time.Time, repos ...string) {
	t.Helper()
	ctx := context.Background()
	policy := config.DefaultPRStalledPolicy()
	policy.Enabled = true
	sweep := &prStalledSweep{newEnv: func() *prStalledEnv {
		return newPRStalledEnv(ctx, store, config.PathsForHome(home).Home, gh)
	}}
	sink := &eventRuleSink{store: store, home: home}
	for _, repo := range repos {
		if err := sweepStalledPullRequests(ctx, store, sink, sweep, repo, policy, io.Discard, now); err != nil {
			t.Fatalf("sweepStalledPullRequests: %v", err)
		}
	}
	sweep.finish(ctx, store, policy, io.Discard, now)
}

func TestStalledPRSweepAlertsTheAttributedSeat(t *testing.T) {
	home, store, gh := stalledSweepFixture(t)
	gh.pulls = []github.PullRequestFacts{noCIPull(7, stallHeadA, stallNow.Add(-time.Hour))}

	runStalledSweep(t, home, store, gh, stallNow)
	// owner implemented PR 7; lane is only the repo's most specific owner.
	if got, want := pendingWakeTargetRoles(t, store), []string{"jarvis", "owner"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("wake targets = %v, want %v", got, want)
	}
	// Within the interval: no second query, so no second alert.
	runStalledSweep(t, home, store, gh, stallNow.Add(10*time.Minute))
	if gh.queries != 1 {
		t.Fatalf("GraphQL queries = %d within one interval, want 1", gh.queries)
	}
	if got := len(pendingWakeTargetRoles(t, store)); got != 2 {
		t.Fatalf("wakes after a second sweep within the interval = %d, want 2", got)
	}
}

func TestStalledPRSweepNudgesAtMostThreeTimesPerEpisode(t *testing.T) {
	home, store, gh := stalledSweepFixture(t)
	gh.pulls = []github.PullRequestFacts{noCIPull(7, stallHeadA, stallNow.Add(-time.Hour))}
	for i := range 6 {
		runStalledSweep(t, home, store, gh, stallNow.Add(time.Duration(i)*31*time.Minute))
	}
	if gh.queries != 6 {
		t.Fatalf("GraphQL queries = %d, want one per interval (6)", gh.queries)
	}
	if got := ownerWakes(t, store); got != blockedTaskMaxNudges {
		t.Fatalf("alerts to owner = %d over 6 intervals, want %d", got, blockedTaskMaxNudges)
	}

	// A new head is a new episode with its own ladder.
	gh.pulls = []github.PullRequestFacts{noCIPull(7, stallHeadB, stallNow.Add(3*time.Hour))}
	runStalledSweep(t, home, store, gh, stallNow.Add(4*time.Hour))
	if got := ownerWakes(t, store); got != blockedTaskMaxNudges+1 {
		t.Fatalf("alerts to owner after the head moved = %d, want %d", got, blockedTaskMaxNudges+1)
	}
	episodes, err := store.ListBlockedEpisodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var subjects []string
	for _, episode := range episodes {
		if strings.HasPrefix(episode.Subject, prStallEpisodePrefix) {
			subjects = append(subjects, episode.Subject)
		}
	}
	want := []string{prStallEpisodeSubject("gitmoot/gitmoot", 7, stallHeadB, prStallNoCIOnHead)}
	if !reflect.DeepEqual(subjects, want) {
		t.Fatalf("episodes = %v, want only the new head's %v", subjects, want)
	}
}

func ownerWakes(t *testing.T, store *db.Store) int {
	t.Helper()
	count := 0
	for _, role := range pendingWakeTargetRoles(t, store) {
		if role == "owner" {
			count++
		}
	}
	return count
}

func TestStalledPRDigestGoesToTheParentOncePerDay(t *testing.T) {
	home, store, gh := stalledSweepFixture(t)
	// PR 9 is lane's own; lane's parent is owner.
	if err := store.CreateJob(context.Background(), db.Job{
		ID: "impl-9", Agent: "coder", Type: "implement", State: string(workflow.JobSucceeded),
		Payload: mustJobPayload(t, workflow.JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 9, ActingOrgRole: "lane"}),
	}); err != nil {
		t.Fatal(err)
	}
	gh.pulls = []github.PullRequestFacts{noCIPull(9, stallHeadA, stallNow.Add(-time.Hour))}
	digestsTo := func(role string) int {
		t.Helper()
		messages, err := store.ListMessages(context.Background(), role, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, message := range messages {
			if message.Kind == "message" && message.Sender == db.MessageSystemSender && strings.Contains(message.Body, "gitmoot/gitmoot#9") {
				count++
			}
		}
		return count
	}
	digests := func() int { return digestsTo("owner") }
	steps := []struct {
		at   time.Duration
		want int
	}{
		{0, 0},                // first sight: every repo is swept before the first digest
		{31 * time.Minute, 1}, // the digest
		{62 * time.Minute, 1}, // within 24h
		{(24*60 + 32) * time.Minute, 2},
	}
	for _, step := range steps {
		runStalledSweep(t, home, store, gh, stallNow.Add(step.at))
		if got := digests(); got != step.want {
			t.Fatalf("digests to owner at +%s = %d, want %d", step.at, got, step.want)
		}
	}
	if got := digestsTo("lane"); got != 0 {
		t.Fatalf("digests to lane = %d, want none (the digest goes to the parent)", got)
	}
}

// A digest must not list a state that a repo's due sweep, later in the same
// tick or in a next one, has already ended (#3271).
func TestStalledPRDigestWaitsForEveryDueRepo3271(t *testing.T) {
	home, store, gh := stalledSweepFixture(t)
	if err := store.CreateJob(context.Background(), db.Job{
		ID: "impl-9", Agent: "coder", Type: "implement", State: string(workflow.JobSucceeded),
		Payload: mustJobPayload(t, workflow.JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 9, ActingOrgRole: "lane"}),
	}); err != nil {
		t.Fatal(err)
	}
	digests := func() int {
		t.Helper()
		messages, err := store.ListMessages(context.Background(), "owner", 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, message := range messages {
			if message.Kind == "message" && message.Sender == db.MessageSystemSender {
				count++
			}
		}
		return count
	}
	others := []string{"a/one", "a/two", "a/three"}
	gh.pulls = []github.PullRequestFacts{noCIPull(9, stallHeadA, stallNow.Add(-time.Hour))}
	runStalledSweep(t, home, store, gh, stallNow)
	runStalledSweepOf(t, home, store, gh, stallNow.Add(time.Minute), others...)

	// The pull request closed since. One tick has room for three repos, so
	// its own repo is due but left for the next tick.
	gh.pulls = nil
	later := stallNow.Add(32 * time.Minute)
	runStalledSweepOf(t, home, store, gh, later, append(others, "gitmoot/gitmoot")...)
	if got := digests(); got != 0 {
		t.Fatalf("digests = %d while a due repo was left, want 0", got)
	}
	runStalledSweepOf(t, home, store, gh, later.Add(time.Minute), "gitmoot/gitmoot")
	if got := digests(); got != 0 {
		t.Fatalf("digests = %d for a closed pull request, want 0", got)
	}

	// The same in one tick with room for both.
	gh.pulls = []github.PullRequestFacts{noCIPull(9, stallHeadB, stallNow.Add(-time.Hour))}
	runStalledSweep(t, home, store, gh, later.Add(31*time.Minute))
	if got := digests(); got != 1 {
		t.Fatalf("digests = %d for a stalled pull request, want 1", got)
	}
}

// Both daemon ticks, over every repo and over one, end with the digests. A repo
// whose own tick is skipped because its checkout is busy is swept too.
func TestDaemonTicksSendTheStalledPRDigest3271(t *testing.T) {
	busy := &repoCheckoutLocks{}
	busy.For("gitmoot/gitmoot").Lock()
	t.Cleanup(func() { clearRepoTickSkip("gitmoot/gitmoot") })
	for _, tick := range []struct {
		name string
		run  func(ctx context.Context, store *db.Store, worker jobWorker, now time.Time) error
	}{
		{"every repo", func(ctx context.Context, store *db.Store, worker jobWorker, now time.Time) error {
			return runEnabledRepoWorkerTicksTracked(ctx, store, worker, 1, "", io.Discard, now, nil, nil)
		}},
		{"every repo, checkout busy", func(ctx context.Context, store *db.Store, worker jobWorker, now time.Time) error {
			return runEnabledRepoWorkerTicksTracked(ctx, store, worker, 1, "", io.Discard, now, busy, nil)
		}},
		{"one repo", func(ctx context.Context, store *db.Store, worker jobWorker, now time.Time) error {
			return runDaemonWorkerTickTracked(ctx, store, worker, 1, false, "gitmoot/gitmoot", "", io.Discard, now, nil, nil)
		}},
	} {
		t.Run(tick.name, func(t *testing.T) {
			ctx := context.Background()
			home, store, gh := stalledSweepFixture(t)
			gh.pulls = []github.PullRequestFacts{noCIPull(9, stallHeadA, stallNow.Add(-time.Hour))}
			previous := prStalledGitHubClient
			prStalledGitHubClient = func() prStalledGitHub { return gh }
			t.Cleanup(func() { prStalledGitHubClient = previous })
			if err := store.CreateJob(ctx, db.Job{
				ID: "impl-9", Agent: "coder", Type: "implement", State: string(workflow.JobSucceeded),
				Payload: mustJobPayload(t, workflow.JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 9, ActingOrgRole: "lane"}),
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertRepo(ctx, db.Repo{Owner: "gitmoot", Name: "gitmoot", Enabled: true}); err != nil {
				t.Fatal(err)
			}
			file, err := os.OpenFile(config.PathsForHome(home).ConfigFile, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.WriteString("\n[pr_stalled]\nenabled = true\n"); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			worker := defaultJobWorker(store, io.Discard, home)
			for _, now := range []time.Time{stallNow, stallNow.Add(31 * time.Minute)} {
				if err := tick.run(ctx, store, worker, now); err != nil {
					t.Fatal(err)
				}
			}
			messages, err := store.ListMessages(ctx, "owner", 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			for _, message := range messages {
				if message.Sender == db.MessageSystemSender && strings.Contains(message.Body, "gitmoot/gitmoot#9") {
					return
				}
			}
			t.Fatalf("no digest to owner after two sweeps (%d queries, %d messages)", gh.queries, len(messages))
		})
	}
}

func TestPRStalledJSONAndHold(t *testing.T) {
	home, store, gh := stalledSweepFixture(t)
	at := time.Now().UTC().Add(-time.Hour)
	gh.pulls = []github.PullRequestFacts{noCIPull(7, stallHeadA, at)}
	previous := prStalledGitHubClient
	prStalledGitHubClient = func() prStalledGitHub { return gh }
	t.Cleanup(func() { prStalledGitHubClient = previous })
	_ = store.Close()
	t.Setenv("GITMOOT_ORG_ROLE", "owner")

	stalled := func() []prStalledReport {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := Run([]string{"pr", "stalled", "--home", home, "--repo", "gitmoot/gitmoot", "--json"}, &stdout, &stderr); code != 0 {
			t.Fatalf("pr stalled exited %d: %s", code, stderr.String())
		}
		var reports []prStalledReport
		if err := json.Unmarshal(stdout.Bytes(), &reports); err != nil {
			t.Fatalf("decode %q: %v", stdout.String(), err)
		}
		if len(reports) != 1 {
			t.Fatalf("reports = %+v, want one", reports)
		}
		return reports
	}
	report := stalled()[0]
	if len(report.Stalled) != 1 || report.Stalled[0].PullRequest != 7 || report.Stalled[0].State != prStallNoCIOnHead ||
		report.Stalled[0].Owner != "owner" || report.Stalled[0].Next == "" || len(report.Held) != 0 {
		t.Fatalf("report = %+v, want #7 no_ci_on_head owned by owner", report)
	}

	hold := func(args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := Run(append([]string{"pr", "hold", "--home", home}, args...), &stdout, &stderr); code != 0 {
			t.Fatalf("pr hold %v exited %d: %s", args, code, stderr.String())
		}
	}
	hold("gitmoot/gitmoot#7", "--reason", "waiting on the vendor")
	report = stalled()[0]
	if len(report.Stalled) != 0 || len(report.Held) != 1 || report.Held[0].By != "owner" || report.Held[0].Head != stallHeadA {
		t.Fatalf("report after hold = %+v, want #7 held by owner at its head", report)
	}

	// The head moves: the hold no longer applies.
	gh.pulls = []github.PullRequestFacts{noCIPull(7, stallHeadB, at)}
	if report = stalled()[0]; len(report.Stalled) != 1 || len(report.Held) != 0 {
		t.Fatalf("report after the head moved = %+v, want #7 stalled again", report)
	}

	gh.pulls = []github.PullRequestFacts{noCIPull(7, stallHeadA, at)}
	hold("--clear", "gitmoot/gitmoot#7")
	if report = stalled()[0]; len(report.Stalled) != 1 || len(report.Held) != 0 {
		t.Fatalf("report after --clear = %+v, want #7 stalled", report)
	}
}

// TestPRHoldWithoutRepoColumnIsHonoured covers #2679 review round 2 P3: the
// journal's repo column is optional, so the hold note's body names the repo.
func TestPRHoldWithoutRepoColumnIsHonoured(t *testing.T) {
	home, store, gh := stalledSweepFixture(t)
	ctx := context.Background()
	const repo = "gitmoot/gitmoot"
	gh.pulls = []github.PullRequestFacts{noCIPull(7, stallHeadA, stallNow.Add(-time.Hour))}
	for _, note := range []db.WorkflowNote{
		{Author: "owner", Body: formatPRHoldNote(repo, 7, stallHeadA, "owner", "waiting on the vendor")},
		// A repo-less note naming another repo must not apply.
		{Author: "owner", Body: formatPRHoldClearNote("other/repo", 7, "owner")},
	} {
		if _, err := store.InsertWorkflowNote(ctx, note); err != nil {
			t.Fatal(err)
		}
	}
	report, err := evaluateStalledPullRequests(ctx, store, newPRStalledEnv(ctx, store, config.PathsForHome(home).Home, gh), repo, config.DefaultPRStalledPolicy(), stallNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Held) != 1 || report.Held[0].PullRequest != 7 || len(report.Stalled) != 0 {
		t.Fatalf("report = %+v, want #7 held", report)
	}
}

func TestPRStalledSupersededCancellation(t *testing.T) {
	const fast = `{"__typename":"CheckRun","name":"fast","status":"COMPLETED","conclusion":"SUCCESS","checkSuite":{"app":{"id":"app"},"workflowRun":{"workflow":{"id":"test"},"event":"pull_request","runNumber":12,"runAttempt":1}}}`
	const train = `{"__typename":"CheckRun","name":"all-checks","status":"COMPLETED","conclusion":"FAILURE"}`
	cancelled := strings.NewReplacer("SUCCESS", "CANCELLED", `"runNumber":12`, `"runNumber":10`).Replace(fast)
	policy := config.DefaultPRStalledPolicy()
	policy.MergeTrainChecks = []config.PRStalledTrainCheck{{Scope: "owner/repo", Check: "all-checks"}}
	classify := func(t *testing.T, first, second, total string) prStall {
		t.Helper()
		at := stallNow.Add(-12 * time.Hour).Format(time.RFC3339)
		body := `{"data":{"repository":{"pullRequests":{"totalCount":1,"nodes":[{"number":7,"headRefOid":"a",
"commits":{"nodes":[{"commit":{"oid":"a","committedDate":"` + at + `","statusCheckRollup":{"contexts":{"totalCount":` + total + `,
"nodes":[` + first + `,` + train + `,` + second + `]}}}}]}}]}}}}`
		client := github.NewClientWithRunner(t.TempDir(), fixedResultRunner{result: subprocess.Result{Stdout: body}})
		facts, err := client.OpenPullRequestFacts(context.Background(), github.Repository{Owner: "owner", Name: "repo"})
		if err != nil {
			t.Fatal(err)
		}
		f := prStallFacts{Repo: "owner/repo", PR: facts.PullRequests[0], Level: reviewlevel.LevelBackground}
		stall, ok := classifyStalledPR(f, policy, stallNow)
		if !ok {
			t.Fatal("expected a stalled pull request")
		}
		return stall
	}
	t.Run("truncated rollup", func(t *testing.T) {
		stall := classify(t, cancelled, fast, "200")
		if stall.State != prStallCIRed || !strings.Contains(stall.Cause, "fast") || !strings.Contains(stall.Cause, "checks truncated") {
			t.Fatalf("lost cancellation from incomplete rollup: %+v", stall)
		}
	})
	for _, tc := range []struct {
		name, first, second, want string
	}{
		{"later fast passed", cancelled, fast, prStallWaitingForTrain},
		{"reverse rollup", fast, cancelled, prStallWaitingForTrain},
		{"later attempt passed", cancelled, strings.NewReplacer(`"runNumber":12`, `"runNumber":10`, `"runAttempt":1`, `"runAttempt":2`).Replace(fast), prStallWaitingForTrain},
		{"same run", cancelled, strings.Replace(fast, `"runNumber":12`, `"runNumber":10`, 1), prStallCIRed},
		{"latest cancelled", cancelled, strings.Replace(fast, `"runNumber":12`, `"runNumber":9`, 1), prStallCIRed},
		{"other workflow", cancelled, strings.Replace(fast, `"test"`, `"lint"`, 1), prStallCIRed},
		{"other app", cancelled, strings.Replace(fast, `"id":"app"`, `"id":"other"`, 1), prStallCIRed},
		{"other event", cancelled, strings.Replace(fast, "pull_request", "push", 1), prStallCIRed},
		{"unknown workflow", cancelled, strings.Replace(fast, `"test"`, `""`, 1), prStallCIRed},
		{"skipped", cancelled, strings.Replace(fast, "SUCCESS", "SKIPPED", 1), prStallCIRed},
		{"actual failure", strings.Replace(cancelled, "CANCELLED", "FAILURE", 1), fast, prStallCIRed},
		{"failed replacement", cancelled, strings.Replace(fast, "SUCCESS", "FAILURE", 1), prStallCIRed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stall := classify(t, tc.first, tc.second, "3")
			if stall.State != tc.want || tc.want == prStallCIRed && !strings.Contains(stall.Cause, "fast") {
				t.Fatalf("got %+v, want %s", stall, tc.want)
			}
		})
	}
}

// TestPRStalledNullRulesetsLeaveRequiredUnknown covers #2679 review round 2
// P2: `rules: null` means the rulesets were not read, so a check outside the
// classic set may still be required and its failure is ci_red.
func TestPRStalledNullRulesetsLeaveRequiredUnknown(t *testing.T) {
	at := stallNow.Add(-7 * time.Hour).Format(time.RFC3339)
	body := `{"data":{"rateLimit":{"cost":3},"repository":{"pullRequests":{"totalCount":1,"nodes":[{"number":7,"mergeable":"MERGEABLE","headRefOid":"` + stallHeadA + `","baseRefName":"main","createdAt":"` + at + `",
"baseRef":{"branchProtectionRule":{"requiredStatusCheckContexts":["ci"],"requiredStatusChecks":[{"context":"ci"}]},"rules":null},
"commits":{"nodes":[{"commit":{"oid":"` + stallHeadA + `","committedDate":"` + at + `","statusCheckRollup":{"state":"FAILURE","contexts":{"totalCount":2,"nodes":[
{"__typename":"CheckRun","name":"ci","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"` + at + `","completedAt":"` + at + `"},
{"__typename":"CheckRun","name":"ruleset-check","status":"COMPLETED","conclusion":"FAILURE","startedAt":"` + at + `","completedAt":"` + at + `"}]}}}}]}}]}}}}`
	client := github.NewClientWithRunner(t.TempDir(), fixedResultRunner{result: subprocess.Result{Stdout: body}})
	facts, err := client.OpenPullRequestFacts(context.Background(), github.Repository{Owner: "owner", Name: "repo"})
	if err != nil {
		t.Fatal(err)
	}
	f := prStallFacts{Repo: "owner/repo", PR: facts.PullRequests[0], Level: reviewlevel.LevelBackground}
	stall, ok := classifyStalledPR(f, config.DefaultPRStalledPolicy(), stallNow)
	if !ok || stall.State != prStallCIRed {
		t.Fatalf("classified %+v (stalled=%v), want ci_red", stall, ok)
	}
}

// TestPRHoldSurvivesManyNotesOnOtherPRs covers #2679 review P2-4: 260 newer
// hold notes on PR 8 used to push PR 7's hold out of a 200-note window.
func TestPRHoldSurvivesManyNotesOnOtherPRs(t *testing.T) {
	home, store, gh := stalledSweepFixture(t)
	ctx := context.Background()
	const repo = "gitmoot/gitmoot"
	gh.pulls = []github.PullRequestFacts{noCIPull(7, stallHeadA, stallNow.Add(-time.Hour)), noCIPull(8, stallHeadB, stallNow.Add(-time.Hour))}
	insert := func(body string) {
		t.Helper()
		if _, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{Author: "owner", Body: body, Repo: repo}); err != nil {
			t.Fatal(err)
		}
	}
	insert(formatPRHoldNote(repo, 7, stallHeadA, "owner", "waiting on the vendor"))
	for i := range 260 {
		if i%2 == 0 {
			insert(formatPRHoldNote(repo, 8, stallHeadB, "owner", "busy"))
		} else {
			insert(formatPRHoldClearNote(repo, 8, "owner"))
		}
	}
	env := newPRStalledEnv(ctx, store, config.PathsForHome(home).Home, gh)
	report, err := evaluateStalledPullRequests(ctx, store, env, repo, config.DefaultPRStalledPolicy(), stallNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Held) != 1 || report.Held[0].PullRequest != 7 {
		t.Fatalf("held = %+v, want only #7 (PR 8's newest note is a clear)", report.Held)
	}
	if len(report.Stalled) != 1 || report.Stalled[0].PullRequest != 8 {
		t.Fatalf("stalled = %+v, want only #8", report.Stalled)
	}
}

// TestPRStalledReportsTruncatedChecks covers #2679 review P2-2: a head with
// more check contexts than one page is reported, not judged green.
func TestPRStalledReportsTruncatedChecks(t *testing.T) {
	home, store, gh := stalledSweepFixture(t)
	ctx := context.Background()
	truncated := greenStallFacts(3 * time.Hour).PR
	truncated.ChecksTruncated = true
	gh.pulls = []github.PullRequestFacts{truncated}
	report, err := evaluateStalledPullRequests(ctx, store, newPRStalledEnv(ctx, store, config.PathsForHome(home).Home, gh), "gitmoot/gitmoot", config.DefaultPRStalledPolicy(), stallNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Stalled) != 0 || !reflect.DeepEqual(report.ChecksTruncated, []int{7}) {
		t.Fatalf("report = %+v, want #7 listed as checks truncated and not stalled", report)
	}
	var out bytes.Buffer
	printPRStalled(&out, []prStalledReport{report})
	if !strings.Contains(out.String(), "checks truncated") || !strings.Contains(out.String(), "#7") {
		t.Fatalf("output %q does not show #7's truncated checks", out.String())
	}
}

// The stalled-PR evaluator uses the repository's current configured level, not
// an earlier fixed-path level 3; once the setting is gone, a configured level
// recorded at the head no longer counts and the head's own judgement holds.
func TestPRStalledUsesConfiguredLevel(t *testing.T) {
	const repo = "jerryfane/auto-agent"
	for _, tc := range []struct {
		name      string
		configure bool
		wantState string
		wantLevel string
	}{
		{"configured level 2", true, prStallGreenNotMerged, prStallLevelLabel(reviewlevel.LevelBackground)},
		{"setting removed", false, prStallAwaitingReview, prStallLevelLabel(reviewlevel.LevelRequired)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, store, gh := stalledSweepFixture(t)
			ctx := context.Background()
			if tc.configure {
				f, err := os.OpenFile(config.PathsForHome(home).ConfigFile, os.O_WRONLY|os.O_APPEND, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				// An unrelated bad field elsewhere must not drop the level.
				_, err = f.WriteString("\n[repos.\"other/repo\".review]\nnative_fanout_enabled = maybe\n[repos.\"Jerryfane/Auto-Agent\".review]\nlevel = \"level2_background\"\n")
				if closeErr := f.Close(); err == nil {
					err = closeErr
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			seedReviewLevelLog(t, home,
				reviewLevelSeed{repo, 7, stallHeadA, reviewlevel.LevelRequired, "path"},
				reviewLevelSeed{repo, 7, stallHeadA, reviewlevel.LevelBackground, reviewlevel.SourceConfig},
			)
			pull := greenStallFacts(72 * time.Hour).PR
			gh.pulls = []github.PullRequestFacts{pull}
			report, err := evaluateStalledPullRequests(ctx, store, newPRStalledEnv(ctx, store, config.PathsForHome(home).Home, gh), repo, config.DefaultPRStalledPolicy(), stallNow)
			if err != nil {
				t.Fatal(err)
			}
			if len(report.Stalled) != 1 || report.Stalled[0].State != tc.wantState || report.Stalled[0].Level != tc.wantLevel {
				t.Fatalf("stalled = %+v, want %s at %s", report.Stalled, tc.wantState, tc.wantLevel)
			}
		})
	}
}
