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
			if err := withStore(t.TempDir(), func(store *db.Store) error {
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
	if err := withStore(t.TempDir(), func(store *db.Store) error {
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
	if err := withStore(t.TempDir(), func(store *db.Store) error {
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
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"review", "level", "--home", home, "--repo", "gitmoot/gitmoot", "--pr", "7"}, &stdout, &stderr); code != 0 {
		t.Fatalf("review level exit %d: %s", code, stderr.String())
	}
	gh.heads = map[int64]string{7: merged}
	if err := withStore(home, func(store *db.Store) error {
		post := reviewLevelPoster(store, home)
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

// #2979: a review records the base its pull request targets when it starts
// running, and on succeeding at the pull request's current head it is bound
// to that base (review_base) only if the pull request still targets it. A
// retarget while it ran, a failed start lookup, a head that moved, a failed
// review, or a repository that does not opt in binds nothing, and the last
// costs no lookup.
func TestRecordReviewBaseBindsTheReviewedBase2979(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	for _, tc := range []struct {
		name       string
		optedIn    bool
		failStart  bool
		startBase  string
		settleBase string
		pullHead   string
		state      workflow.JobState
		want       string
	}{
		{name: "approved at the current head", optedIn: true, startBase: "release", settleBase: "release", pullHead: head, state: workflow.JobSucceeded, want: "release"},
		{name: "retargeted while it ran", optedIn: true, startBase: "main", settleBase: "release", pullHead: head, state: workflow.JobSucceeded},
		{name: "start lookup failed", optedIn: true, failStart: true, settleBase: "release", pullHead: head, state: workflow.JobSucceeded},
		{name: "head moved before it settled", optedIn: true, startBase: "release", settleBase: "release", pullHead: "fedcba9876543210fedcba9876543210fedcba98", state: workflow.JobSucceeded},
		{name: "failed review", optedIn: true, startBase: "release", settleBase: "release", pullHead: head, state: workflow.JobFailed},
		{name: "not opted in", startBase: "release", settleBase: "release", pullHead: head, state: workflow.JobSucceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			gh := &reviewLevelFakeGitHub{base: tc.startBase, heads: map[int64]string{7: head}}
			if tc.failStart || !tc.optedIn {
				gh.pullErr = errors.New("pull request lookup failed")
			}
			stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
			home := t.TempDir()
			writeCarryOptIn(t, home, repo.FullName(), tc.optedIn)
			if err := withStore(t.TempDir(), func(store *db.Store) error {
				payload := workflow.JobPayload{Repo: repo.FullName(), PullRequest: 7, HeadSHA: head}
				job := db.Job{ID: "review-1", Agent: "reviewer", Type: "review", State: string(workflow.JobRunning)}
				if err := store.CreateJob(ctx, job); err != nil {
					return err
				}
				worker := jobWorker{Store: store, ConfigHome: home}
				// An earlier start against the same base must not stand in
				// for a failed lookup at this one.
				if tc.failStart {
					if err := store.AddJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: workflow.ReviewStartBaseEventKind, Message: workflow.ReviewBaseEventMessage(tc.settleBase)}); err != nil {
						return err
					}
				}
				worker.recordReviewStartBase(ctx, job, payload)
				if tc.optedIn {
					gh.pullErr = nil
				}
				gh.base, gh.heads[7] = tc.settleBase, tc.pullHead
				job.State = string(tc.state)
				worker.recordReviewBase(ctx, job, payload)
				events, err := store.ListJobEvents(ctx, job.ID)
				if err != nil {
					return err
				}
				if !tc.optedIn && len(events) != 0 {
					t.Fatalf("events = %+v, want none on a repository that does not opt in", events)
				}
				var bound []string
				for _, event := range events {
					if event.Kind == workflow.ReviewBaseEventKind {
						bound = append(bound, event.Message)
					}
				}
				var want []string
				if tc.want != "" {
					want = []string{workflow.ReviewBaseEventMessage(tc.want)}
				}
				if strings.Join(bound, "\n") != strings.Join(want, "\n") {
					t.Fatalf("%s events = %q, want %q", workflow.ReviewBaseEventKind, bound, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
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
