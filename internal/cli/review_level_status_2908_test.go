package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// TestReviewLevelStatusHoldsAnL3HeadUntilATestedApproval2908 walks check #5's
// sequence through the real entry points: `review level` posts pending at an
// unreviewed level-3 head; a settled, tested approval at that head turns it to
// success through the daemon's result path. After a push, a tested approval at
// the new head posts success there by itself, with no second `review level`
// (#2915), while a pull request never classified still gets no status.
func TestReviewLevelStatusHoldsAnL3HeadUntilATestedApproval2908(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	const pushed = "fedcba9876543210fedcba9876543210fedcba98"
	ctx := context.Background()
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
	stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
	home := t.TempDir()
	seedEmptyStore(t, home)

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"review", "level", "--home", home, "--repo", "gitmoot/gitmoot", "--pr", "7"}, &stdout, &stderr); code != 0 {
		t.Fatalf("review level exit %d: %s", code, stderr.String())
	}
	if len(gh.statuses) != 1 || gh.statuses[0].State != "pending" || gh.statuses[0].SHA != head ||
		!strings.HasPrefix(gh.statuses[0].Description, "L3 review before merge") {
		t.Fatalf("unreviewed L3 head: statuses = %+v, want one pending status at %s", gh.statuses, head)
	}

	settle := func(store *db.Store, id, at string, tests []string) {
		t.Helper()
		payload := workflow.JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 7, HeadSHA: at,
			Result: &workflow.AgentResult{Decision: "approved", TestsRun: tests}}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		job := db.Job{ID: id, Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Payload: string(encoded)}
		if err := store.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		// The result path every settle site calls, with no commenter: comment
		// delivery guards must not stop the status refresh.
		if err := (jobWorker{Store: store, ConfigHome: home}).postJobResultComment(ctx, id, runtime.Agent{}, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := withStore(home, func(store *db.Store) error {
		settle(store, "review-untested", head, nil)
		if last := gh.statuses[len(gh.statuses)-1]; last.State != "pending" || !strings.Contains(last.Description, "tests_run is empty") {
			t.Fatalf("an untested approval: last status = %+v, want pending naming the empty tests_run", last)
		}
		settle(store, "review-tested", head, []string{"go test ./internal/cli/"})
		if last := gh.statuses[len(gh.statuses)-1]; last.State != "success" || last.SHA != head {
			t.Fatalf("a tested approval: last status = %+v, want success at %s", last, head)
		}
		// The author pushes. The approval at the new head decides its level
		// and posts success there; nothing is written to the old head.
		gh.heads = map[int64]string{7: pushed}
		posted := len(gh.statuses)
		settle(store, "review-pushed", pushed, []string{"go test ./internal/cli/"})
		if added := gh.statuses[posted:]; len(added) != 1 || added[0].SHA != pushed || added[0].State != "success" {
			t.Fatalf("a tested approval at a pushed head: posted %+v, want one success at %s", added, pushed)
		}
		// A review that settles after the author pushed again (its head is no
		// longer current and has no level entry) decides and posts nothing.
		const stale = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		gh.heads = map[int64]string{7: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
		posted = len(gh.statuses)
		settle(store, "review-stale", stale, []string{"go test ./internal/cli/"})
		if len(gh.statuses) != posted {
			t.Fatalf("a review of a superseded head posted %+v", gh.statuses[posted:])
		}
		// A pull request `review level` never classified keeps no status.
		posted = len(gh.statuses)
		other := workflow.JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 8, HeadSHA: pushed,
			Result: &workflow.AgentResult{Decision: "approved", TestsRun: []string{"go test ./..."}}}
		encoded, err := json.Marshal(other)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateJob(ctx, db.Job{ID: "review-unclassified", Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Payload: string(encoded)}); err != nil {
			t.Fatal(err)
		}
		if err := (jobWorker{Store: store, ConfigHome: home}).postJobResultComment(ctx, "review-unclassified", runtime.Agent{}, "", nil); err != nil {
			t.Fatal(err)
		}
		if len(gh.statuses) != posted {
			t.Fatalf("a review of a never-classified pull request posted %+v", gh.statuses[posted:])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A folded verdict greens gitmoot/review-level like an approval, so the
// description must say it was folded, and GitHub's 140-byte limit must cut the
// variable-length job ID, never the marker (#2925 review).
func TestReviewLevelStatusKeepsTheFoldMarker2925(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	ctx := context.Background()
	home := t.TempDir()
	decision := reviewlevel.Decision{Level: reviewlevel.LevelRequired, Source: reviewlevel.SourceRatchet, HeadSHA: head,
		HeldBy: &reviewlevel.Hold{HeadSHA: "fedcba9876543210fedcba9876543210fedcba98", Judgement: reviewlevel.Judgement{Source: "llm"}}}
	longID := "local-review-review-router-" + strings.Repeat("0123456789abcdef", 3) + "-folded-review-1"
	if len(longID) < 89 {
		t.Fatalf("job id is %d bytes; the case needs one at least 89 long", len(longID))
	}
	for _, tc := range []struct {
		name, decision, want string
		roundCap             *workflow.ReviewRoundCap
	}{
		{"folded by the round cap", "changes_requested", "; approved (folded from changes_requested) by local-review", &workflow.ReviewRoundCap{Round: 4, Cap: 4}},
		{"raw approval keeps its format", "approved", "; approved by " + longID[:40], nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storeHome := t.TempDir()
			seedEmptyStore(t, storeHome)
			if err := withStore(storeHome, func(store *db.Store) error {
				payload := workflow.JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 7, HeadSHA: head,
					Result: &workflow.AgentResult{Decision: tc.decision, Severity: "P2", TestsRun: []string{"go test ./..."}, RoundCap: tc.roundCap}}
				encoded, err := json.Marshal(payload)
				if err != nil {
					return err
				}
				if err := store.CreateJob(ctx, db.Job{ID: longID, Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Payload: string(encoded)}); err != nil {
					return err
				}
				state, description := reviewLevelStatusFromStore(ctx, store, home, "gitmoot/gitmoot", 7, decision)
				if state != "success" || len(description) > statusDescriptionLimit || !strings.Contains(description, tc.want) {
					t.Fatalf("status %s %q (%d bytes), want success containing %q within %d bytes", state, description, len(description), tc.want, statusDescriptionLimit)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// writeCarryOptIn writes home's config with the #2977 carry opt-in for repo
// set to value.
func writeCarryOptIn(t *testing.T, home, repo string, value bool) {
	t.Helper()
	file := storeConfigFile(home)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("[repos.%q.review]\ncarry_approval_across_base_merge = %t\n", repo, value)
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An approval carried across a base-branch merge (#2977) greens the new head
// of an opted-in repository, and the status says where it was carried from.
// Without the recorded carry the head stays pending, and so it does once the
// repository opts out: the opt-in revokes recorded carries, not just new ones.
func TestReviewLevelStatusNamesACarriedApproval2977(t *testing.T) {
	const approved = "0123456789abcdef0123456789abcdef01234567"
	const merged = "fedcba9876543210fedcba9876543210fedcba98"
	ctx := context.Background()
	home := t.TempDir()
	writeCarryOptIn(t, home, "gitmoot/gitmoot", true)
	decision := reviewlevel.Decision{Level: reviewlevel.LevelRequired, HeadSHA: merged}
	storeHome := t.TempDir()
	seedEmptyStore(t, storeHome)
	if err := withStore(storeHome, func(store *db.Store) error {
		encoded, err := json.Marshal(workflow.JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 7, HeadSHA: approved,
			Result: &workflow.AgentResult{Decision: "approved", TestsRun: []string{"go test ./..."}}})
		if err != nil {
			return err
		}
		if err := store.CreateJob(ctx, db.Job{ID: "review-approved", Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Payload: string(encoded)}); err != nil {
			return err
		}
		if state, description := reviewLevelStatusFromStore(ctx, store, home, "gitmoot/gitmoot", 7, decision); state != "pending" {
			t.Fatalf("no recorded carry: status %s %q, want pending", state, description)
		}
		if err := store.AddJobEvent(ctx, db.JobEvent{JobID: "review-approved", Kind: workflow.ApprovalCarriedEventKind,
			Message: "head=" + merged + " prior=" + approved + " merge_base=abc: carried"}); err != nil {
			return err
		}
		state, description := reviewLevelStatusFromStore(ctx, store, home, "gitmoot/gitmoot", 7, decision)
		if want := "; approved (carried from " + approved[:12]; state != "success" || !strings.Contains(description, want) {
			t.Fatalf("recorded carry: status %s %q, want success containing %q", state, description, want)
		}
		writeCarryOptIn(t, home, "gitmoot/gitmoot", false)
		if state, description := reviewLevelStatusFromStore(ctx, store, home, "gitmoot/gitmoot", 7, decision); state != "pending" {
			t.Fatalf("opted out: status %s %q, want pending", state, description)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A carried approval that is itself a fold (#2925) keeps both qualifiers: the
// stored verdict was changes_requested AND it was carried across a base merge.
func TestReviewLevelStatusKeepsTheFoldOnACarriedApproval2977(t *testing.T) {
	const approved = "0123456789abcdef0123456789abcdef01234567"
	const merged = "fedcba9876543210fedcba9876543210fedcba98"
	ctx := context.Background()
	home := t.TempDir()
	writeCarryOptIn(t, home, "gitmoot/gitmoot", true)
	decision := reviewlevel.Decision{Level: reviewlevel.LevelRequired, HeadSHA: merged}
	storeHome := t.TempDir()
	seedEmptyStore(t, storeHome)
	if err := withStore(storeHome, func(store *db.Store) error {
		encoded, err := json.Marshal(workflow.JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 7, HeadSHA: approved,
			Result: &workflow.AgentResult{Decision: "changes_requested", Severity: "P2", Summary: "deferred", TestsRun: []string{"go test ./..."},
				// Round-cap fold (#2925): no open finding still blocks.
				RoundCap: &workflow.ReviewRoundCap{Round: 6, Cap: 4, Stop: 6, Severity: ""}}})
		if err != nil {
			return err
		}
		if err := store.CreateJob(ctx, db.Job{ID: "review-folded", Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Payload: string(encoded)}); err != nil {
			return err
		}
		if err := store.AddJobEvent(ctx, db.JobEvent{JobID: "review-folded", Kind: workflow.ApprovalCarriedEventKind,
			Message: "head=" + merged + " prior=" + approved + " merge_base=abc: carried"}); err != nil {
			return err
		}
		state, description := reviewLevelStatusFromStore(ctx, store, home, "gitmoot/gitmoot", 7, decision)
		if want := "; approved (folded from changes_requested, carried from " + approved[:12] + ") by "; state != "success" || !strings.Contains(description, want) {
			t.Fatalf("carried fold: status %s %q, want success containing %q", state, description, want)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// #2977 r6: a carried head usually has review-level history only for the
// prior head, so its first post goes through the decide path. A failed status
// write there must read as failed, or the reconciler would remember the head
// as posted and never retry it.
func TestReviewLevelPosterReportsAFailedFirstPostAtANewHead2977(t *testing.T) {
	const merged = "fedcba9876543210fedcba9876543210fedcba98"
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
	stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
	home := t.TempDir()
	seedEmptyStore(t, home)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"review", "level", "--home", home, "--repo", "gitmoot/gitmoot", "--pr", "7"}, &stdout, &stderr); code != 0 {
		t.Fatalf("review level exit %d: %s", code, stderr.String())
	}
	gh.heads = map[int64]string{7: merged}
	if err := withStore(home, func(store *db.Store) error {
		poster := reviewLevelPoster(store, home)
		post := func(ctx context.Context, repo string, pullRequest int, head, jobID string) bool {
			return poster(ctx, repo, pullRequest, head, jobID, workflow.ReviewLevelCarried)
		}
		posted := len(gh.statuses)
		gh.failStatuses = 1
		if post(context.Background(), "gitmoot/gitmoot", 7, merged, "review-approved") {
			t.Fatal("a failed status write at the new head reported as posted")
		}
		if !post(context.Background(), "gitmoot/gitmoot", 7, merged, "review-approved") {
			t.Fatal("the retry reported a failure")
		}
		if added := gh.statuses[posted:]; len(added) != 1 || added[0].SHA != merged {
			t.Fatalf("statuses after the retry = %+v, want one at %s", added, merged)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// retargetEventsGitHub answers a pull request's event log; the embedded
// client is never called.
type retargetEventsGitHub struct {
	github.Client
	events []github.IssueEvent
	err    error
}

func (f retargetEventsGitHub) ListIssueEvents(context.Context, github.Repository, int64) ([]github.IssueEvent, error) {
	return f.events, f.err
}

// #2979: a pull request whose base was ever changed, by a person or by
// GitHub after the old base was deleted, never carries, and an unreadable
// event log reads as retargeted.
func TestPullRequestRetargetedReadsTheEventLog2979(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []github.IssueEvent
		err    error
		want   bool
	}{
		{name: "never retargeted", events: []github.IssueEvent{{Event: "labeled"}, {Event: "head_ref_force_pushed"}}},
		{name: "retargeted", events: []github.IssueEvent{{Event: "labeled"}, {Event: "base_ref_changed"}}, want: true},
		{name: "retargeted by GitHub", events: []github.IssueEvent{{Event: "automatic_base_change_succeeded"}}, want: true},
		{name: "event log unreadable", err: errors.New("HTTP 502"), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var engine workflow.Engine
			wirePullRequestRetargeted(&engine, retargetEventsGitHub{events: tc.events, err: tc.err})
			if engine.PullRequestRetargeted == nil {
				t.Fatal("no retarget check installed")
			}
			got, err := engine.PullRequestRetargeted(context.Background(), "gitmoot/gitmoot", 7)
			if got != tc.want || (err != nil) != (tc.err != nil) {
				t.Fatalf("retargeted = %t, %v; want %t", got, err, tc.want)
			}
		})
	}
}

// TestReviewLevelSharedHeadJudgesTheShownPullRequest2908: GitHub keeps one
// status per head, and the head shows the strictest open pull request's level.
// Approval is judged for THAT pull request, so a tested approval of a level-2
// sibling at the same head never greens a level-3 pull request nobody reviewed.
func TestReviewLevelSharedHeadJudgesTheShownPullRequest2908(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	seedEmptyStore(t, home)
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	for pr, level := range map[int]string{8: reviewlevel.LevelRequired, 9: reviewlevel.LevelBackground} {
		if err := appendReviewLevelLog(home, "jerryfane/auto-agent", pr, reviewlevel.Decision{HeadSHA: lowRiskCLIHead, Level: level, Source: "jev"}, now); err != nil {
			t.Fatal(err)
		}
	}
	approve := func(id string, pr int) {
		t.Helper()
		encoded, err := json.Marshal(workflow.JobPayload{Repo: "jerryfane/auto-agent", PullRequest: pr, HeadSHA: lowRiskCLIHead,
			Result: &workflow.AgentResult{Decision: "approved", TestsRun: []string{"go test ./..."}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := withStore(home, func(store *db.Store) error {
			return store.CreateJob(ctx, db.Job{ID: id, Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Payload: string(encoded)})
		}); err != nil {
			t.Fatal(err)
		}
	}
	poll := func() github.CommitStatusInput {
		t.Helper()
		gh := &reviewLevelFakeGitHub{}
		classify := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return &lowRiskFailingJudge{} }, func() time.Time { return now })
		if _, err := classify(ctx, "jerryfane/auto-agent", 9, lowRiskCLIHead); err != nil {
			t.Fatal(err)
		}
		if len(gh.statuses) != 1 {
			t.Fatalf("statuses = %+v, want one", gh.statuses)
		}
		return gh.statuses[0]
	}
	approve("review-of-9", 9)
	if got := poll(); got.State != "pending" || !strings.HasPrefix(got.Description, "L3 review before merge") {
		t.Fatalf("#9's approval with #8 unreviewed at the head: %+v, want #8's level 3 pending", got)
	}
	approve("review-of-8", 8)
	if got := poll(); got.State != "success" || !strings.Contains(got.Description, "review-of-8") {
		t.Fatalf("#8 approved at the head: %+v, want success naming review-of-8", got)
	}
}

// #3158, #2992: a status post that failed when the review settled is made up
// for by a later daemon poll, for every level, and exactly once.
func TestFailedReviewLevelStatusPostIsRetried3158(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []struct{ name, repo, level string }{
		{"level 3", "gitmoot/gitmoot", ""},
		{"level 1", "owner/repo", "[repos.\"owner/repo\".review]\nlevel = \"level1_no_review\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
			stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
			home := t.TempDir()
			seedEmptyStore(t, home)
			var stdout, stderr bytes.Buffer
			gh.heads = map[int64]string{7: strings.Repeat("a", 40)}
			paths, err := pathsFromFlag(home)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(paths.ConfigFile, []byte(tc.level), 0o600); err != nil {
				t.Fatal(err)
			}
			if code := Run([]string{"review", "level", "--home", home, "--repo", tc.repo, "--pr", "7"}, &stdout, &stderr); code != 0 {
				t.Fatalf("review level exit %d: %s", code, stderr.String())
			}
			gh.heads = nil
			gh.statuses = nil
			if err := withStore(home, func(store *db.Store) error {
				payload, err := json.Marshal(workflow.JobPayload{Repo: tc.repo, PullRequest: 7, HeadSHA: head,
					Result: &workflow.AgentResult{Decision: "approved", TestsRun: []string{"go test ./..."}}})
				if err != nil {
					t.Fatal(err)
				}
				if err := store.CreateJob(ctx, db.Job{ID: "review", Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Payload: string(payload)}); err != nil {
					t.Fatal(err)
				}
				engine := workflow.Engine{Store: store, PostReviewLevel: reviewLevelPoster(store, paths.Home)}
				retry := func() {
					t.Helper()
					if err := engine.RetryReviewLevelStatus(ctx, tc.repo, 7, head); err != nil {
						t.Fatal(err)
					}
				}
				gh.failStatuses = 2
				if err := (jobWorker{Store: store, ConfigHome: home}).postJobResultComment(ctx, "review", runtime.Agent{}, "", nil); err != nil {
					t.Fatal(err)
				}
				retry()
				if gh.failStatuses != 0 || len(gh.statuses) != 0 {
					t.Fatalf("after the settle and one poll: %d failures left, statuses %+v; want both posts tried and refused", gh.failStatuses, gh.statuses)
				}
				retry()
				retry()
				if len(gh.statuses) != 1 || gh.statuses[0].State != "success" || gh.statuses[0].SHA != head {
					t.Fatalf("statuses = %+v; want one success at %s", gh.statuses, head)
				}
				if got := strings.HasPrefix(gh.statuses[0].Description, "L1 "); got != (tc.level != "") {
					t.Fatalf("status %q; want level 1 only for the repository set to it", gh.statuses[0].Description)
				}
				var kinds []string
				for _, kind := range eventKinds(t, ctx, store, "review") {
					if strings.HasPrefix(kind, "review_level_status_") {
						kinds = append(kinds, kind)
					}
				}
				if got := strings.Join(kinds, " "); got != "review_level_status_failed review_level_status_settled" {
					t.Fatalf("status events = %q; want one failure and the post that ended it", got)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A failure recorded because the level log was unreadable does not make the
// retry classify a pull request that `review level` never saw; it ends.
func TestRetriedStatusOfAnUnclassifiedPullRequestPostsNothing3158(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	ctx := context.Background()
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
	stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
	home := t.TempDir()
	seedEmptyStore(t, home)
	if err := withStore(home, func(store *db.Store) error {
		paths, err := pathsFromFlag(home)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateJob(ctx, db.Job{ID: "review", Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded),
			Payload: `{"repo":"gitmoot/gitmoot","pull_request":7,"head_sha":"` + head + `"}`}); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordReviewLevelStatus(ctx, "review", "read recorded review levels: unreadable"); err != nil {
			t.Fatal(err)
		}
		engine := workflow.Engine{Store: store, PostReviewLevel: reviewLevelPoster(store, paths.Home)}
		if err := engine.RetryReviewLevelStatus(ctx, "gitmoot/gitmoot", 7, head); err != nil {
			t.Fatal(err)
		}
		if len(gh.statuses) != 0 {
			t.Fatalf("statuses = %+v; want none", gh.statuses)
		}
		if job, err := store.OutstandingReviewLevelStatusFailure(ctx, "gitmoot/gitmoot", 7, head); err != nil || job != "" {
			t.Fatalf("outstanding failure = %q, %v; want none left to retry", job, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// #2992: a carried head of a pull request `review level` never saw still gets
// its status, because the carry reconciler is the only one who posts it.
func TestCarriedHeadWithoutRecordedLevelGetsItsStatus2992(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
	stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
	home := t.TempDir()
	seedEmptyStore(t, home)
	if err := withStore(home, func(store *db.Store) error {
		paths, err := pathsFromFlag(home)
		if err != nil {
			t.Fatal(err)
		}
		if !reviewLevelPoster(store, paths.Home)(context.Background(), "gitmoot/gitmoot", 7, head, "", workflow.ReviewLevelCarried) {
			t.Fatal("the poster reported a failure")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(gh.statuses) != 1 || gh.statuses[0].SHA != head {
		t.Fatalf("statuses = %+v; want one at %s", gh.statuses, head)
	}
}

type observeMergeGate struct {
	fn func(context.Context, workflow.MergeRequest) (workflow.MergeDecision, error)
}

func (g observeMergeGate) Evaluate(ctx context.Context, req workflow.MergeRequest) (workflow.MergeDecision, error) {
	return g.fn(ctx, req)
}

func TestAdvanceJobRefreshesReviewLevelBeforeMergeGate(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	ctx := context.Background()
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
	stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
	home := t.TempDir()
	seedEmptyStore(t, home)

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"review", "level", "--home", home, "--repo", "gitmoot/gitmoot", "--pr", "7"}, &stdout, &stderr); code != 0 {
		t.Fatalf("review level exit %d: %s", code, stderr.String())
	}
	if len(gh.statuses) != 1 || gh.statuses[0].State != "pending" {
		t.Fatalf("initial statuses = %+v; want one pending status", gh.statuses)
	}

	paths, err := pathsFromFlag(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := withStore(home, func(store *db.Store) error {
		seedReview := func(pr int, taskID, jobID string) {
			t.Helper()
			if err := store.UpsertPullRequest(ctx, db.PullRequest{
				RepoFullName: "gitmoot/gitmoot", Number: int64(pr), HeadBranch: taskID, BaseBranch: "main", HeadSHA: head, State: "open",
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertTask(ctx, db.Task{
				ID: taskID, Title: "test", State: string(workflow.TaskReviewing), RepoFullName: "gitmoot/gitmoot", Branch: taskID,
			}); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(workflow.JobPayload{
				Repo: "gitmoot/gitmoot", Branch: taskID, PullRequest: pr, HeadSHA: head, TaskID: taskID,
				Result: &workflow.AgentResult{Decision: "approved", Evidence: workflow.EvidenceExecuted, TestsRun: []string{"go test ./internal/cli/"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateJob(ctx, db.Job{ID: jobID, Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Payload: string(payload)}); err != nil {
				t.Fatal(err)
			}
		}

		// Case 1: failed status write leaves gitmoot/review-level pending when
		// the merge gate runs and records the failure for retry.
		seedReview(7, "task-7-fail", "review-fail")
		gh.failStatuses = 1
		var stateAtGate string
		engine := daemonWorkflowEngine(store, nil, "", paths.Home)
		engine.MergeGate = observeMergeGate{fn: func(_ context.Context, _ workflow.MergeRequest) (workflow.MergeDecision, error) {
			stateAtGate = gh.statuses[len(gh.statuses)-1].State
			return workflow.MergeDecision{Ready: true}, nil
		}}
		if err := engine.AdvanceJob(ctx, "review-fail"); err != nil {
			t.Fatalf("AdvanceJob (failed status): %v", err)
		}
		if stateAtGate != "pending" {
			t.Fatalf("review-level state at merge gate after failed write = %q, want pending", stateAtGate)
		}
		if failedJob, err := store.OutstandingReviewLevelStatusFailure(ctx, "gitmoot/gitmoot", 7, head); err != nil || failedJob != "review-fail" {
			t.Fatalf("outstanding failure = %q, %v; want review-fail", failedJob, err)
		}

		// Case 2: normal approval turns gitmoot/review-level to success before
		// the merge gate evaluates.
		seedReview(7, "task-7-ok", "review-ok")
		statusesBefore := len(gh.statuses)
		stateAtGate = ""
		if err := engine.AdvanceJob(ctx, "review-ok"); err != nil {
			t.Fatalf("AdvanceJob (ok): %v", err)
		}
		if stateAtGate != "success" {
			t.Fatalf("review-level state at merge gate = %q, want success", stateAtGate)
		}
		if got := len(gh.statuses) - statusesBefore; got != 1 {
			t.Fatalf("review-level posts during AdvanceJob = %d, want 1", got)
		}

		// Case 3: pull request without a recorded review level posts nothing.
		seedReview(8, "task-8-none", "review-none")
		statusesBefore = len(gh.statuses)
		gateCalls := 0
		engine.MergeGate = observeMergeGate{fn: func(_ context.Context, _ workflow.MergeRequest) (workflow.MergeDecision, error) {
			gateCalls++
			return workflow.MergeDecision{Ready: true}, nil
		}}
		if err := engine.AdvanceJob(ctx, "review-none"); err != nil {
			t.Fatalf("AdvanceJob (unclassified): %v", err)
		}
		if len(gh.statuses) != statusesBefore {
			t.Fatalf("unclassified PR posted %+v, want none", gh.statuses[statusesBefore:])
		}
		if gateCalls != 1 {
			t.Fatalf("unclassified PR gate calls = %d, want 1", gateCalls)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
