package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
)

// #3085: a stop-round or round-cap filing GitHub refuses defers anyway,
// against a stored receipt, instead of re-blocking the pull request.
func TestReviewDeferralFilingFailureDefersAgainstAReceipt(t *testing.T) {
	scope := &ReviewScope{PreviousHeadSHA: "h5", MergeBase: "base", ChangedFiles: []string{"a.go"}}
	for _, tc := range []struct {
		name      string
		stopLimit int
		output    string
	}{
		{name: "stop round", stopLimit: 6, output: strings.Replace(stopRoundOutput, `"decision":"changes_requested","severity":"P1"`, `"decision":"approved","severity":"P3"`, 1)},
		{name: "round cap", stopLimit: 0, output: lateRoundOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := openTestStore(t)
			seedReviewedHeads(t, store, "h1", "h2", "h3", "h4", "h5")
			filer := &roundCapFiler{err: errors.New("Issues has been disabled in this repository. (HTTP 410)")}
			payload := runReviewWithCaps(t, store, "deferral-receipt", tc.output, scope, 4, tc.stopLimit, filer)
			if len(filer.calls) == 0 {
				t.Fatal("no filing attempted")
			}
			stamp := payload.Result.RoundCap
			if stamp == nil || len(stamp.Deferred) == 0 {
				t.Fatalf("stamp = %+v, want the findings deferred against a receipt", stamp)
			}
			for _, issue := range stamp.Issues {
				if !strings.HasPrefix(issue, ReviewDeferralReceiptPrefix) {
					t.Fatalf("stamp issues = %v, want receipts", stamp.Issues)
				}
			}
			if len(stamp.FiledIssues()) != len(stamp.Deferred) {
				t.Fatalf("filed = %v, want every receipt counted as filed", stamp.FiledIssues())
			}
			uid := strings.TrimPrefix(stamp.Issues[0], ReviewDeferralReceiptPrefix)
			filing, _, err := store.ReviewDeferralFilingByUID(ctx, uid)
			if err != nil {
				t.Fatalf("receipt row: %v", err)
			}
			if filing.State != db.ReviewDeferralPending || filing.JobID != "deferral-receipt" || filing.Title == "" || filing.Body == "" {
				t.Fatalf("receipt = %+v, want a pending row holding the issue request", filing)
			}
			if got := effectiveReviewDecision(payload.Result, "P1"); got == "changes_requested" {
				t.Fatalf("effective decision = %q: a receipted deferral must not block", got)
			}
		})
	}
}

// The retry sweep files a pending receipt once GitHub takes it, settles it
// local_only when the repository has Issues disabled, and backs off otherwise.
func TestRetryReviewDeferralFilings(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for _, uid := range []string{"ok", "gone", "flaky"} {
		if err := store.RecordReviewDeferralFiling(ctx, db.ReviewDeferralFiling{UID: uid, Repo: "o/" + uid, JobID: "job-" + uid,
			PullRequest: 7, Title: "t " + uid, Body: "b", Labels: []string{"review-deferred"}, RequireLabels: true},
			"github 502", base, base.Add(reviewDeferralRetryDelay(1))); err != nil {
			t.Fatal(err)
		}
	}
	var calls []FollowUpIssue
	now := base.Add(5 * time.Minute)
	engine := Engine{Store: store, Now: func() time.Time { return now }, PostMergeFollowUpIssue: func(_ context.Context, issue FollowUpIssue) (string, error) {
		calls = append(calls, issue)
		switch issue.UID {
		case "ok":
			return "https://github.com/o/ok/issues/1", nil
		case "gone":
			return "", errors.New("gh: Issues has been disabled in this repository. (HTTP 410)")
		}
		return "", fmt.Errorf("github 502")
	}}

	if result, err := engine.RetryReviewDeferralFilings(ctx, "", 20); err != nil || len(calls) != 0 || result.Retrying != 0 {
		t.Fatalf("before due: result %+v err %v calls %d, want nothing attempted", result, err, len(calls))
	}

	now = base.Add(11 * time.Minute)
	result, err := engine.RetryReviewDeferralFilings(ctx, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 || len(result.Filed) != 1 || len(result.LocalOnly) != 1 || result.Retrying != 1 {
		t.Fatalf("result = %+v calls %d, want one filed, one local_only, one retrying", result, len(calls))
	}
	for _, call := range calls {
		if call.UID == "" || call.Title == "" || !call.RequireLabels {
			t.Fatalf("call = %+v, want the stored request replayed with its uid", call)
		}
	}
	for uid, want := range map[string]string{"ok": db.ReviewDeferralFiled, "gone": db.ReviewDeferralLocalOnly, "flaky": db.ReviewDeferralPending} {
		filing, _, err := store.ReviewDeferralFilingByUID(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		if filing.State != want {
			t.Fatalf("%s state = %q, want %q", uid, filing.State, want)
		}
	}

	// Settled rows are never retried; the flaky one waits out its doubled delay.
	calls = nil
	now = base.Add(11*time.Minute + reviewDeferralRetryDelay(2) - time.Minute)
	if _, err := engine.RetryReviewDeferralFilings(ctx, "", 20); err != nil || len(calls) != 0 {
		t.Fatalf("inside backoff: err %v calls %+v, want none", err, calls)
	}
	now = base.Add(11*time.Minute + reviewDeferralRetryDelay(2))
	if _, err := engine.RetryReviewDeferralFilings(ctx, "", 20); err != nil || len(calls) != 1 || calls[0].UID != "flaky" {
		t.Fatalf("after backoff: err %v calls %+v, want only flaky", err, calls)
	}
}

func TestReviewDeferralRetryDelayDoublesToSixHours(t *testing.T) {
	for attempts, want := range map[int]time.Duration{1: 10 * time.Minute, 2: 20 * time.Minute, 3: 40 * time.Minute, 6: 320 * time.Minute, 7: 6 * time.Hour, 50: 6 * time.Hour} {
		if got := reviewDeferralRetryDelay(attempts); got != want {
			t.Fatalf("delay(%d) = %v, want %v", attempts, got, want)
		}
	}
}

// recordDueReceipts records one pending receipt per uid, uid i of repos[i],
// due in order: the first is the oldest.
func recordDueReceipts(t *testing.T, store *db.Store, base time.Time, uids, repos []string) {
	t.Helper()
	for i, uid := range uids {
		at := base.Add(time.Duration(i) * time.Second)
		if err := store.RecordReviewDeferralFiling(context.Background(), db.ReviewDeferralFiling{UID: uid, Repo: repos[i], JobID: "job-" + uid,
			PullRequest: 7, Title: "t " + uid, Body: "b"}, "github 502", at, at); err != nil {
			t.Fatal(err)
		}
	}
}

// #3096 r1: a single-repository daemon sweeps only its repository's receipts,
// and the scope applies before the limit, so an older receipt of another
// repository neither gets filed nor crowds this one out.
func TestRetryReviewDeferralFilingsKeepsToItsRepository(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	recordDueReceipts(t, store, base, []string{"other", "mine"}, []string{"owner/other", "Owner/Repo"})
	var filed []string
	engine := Engine{Store: store, Now: func() time.Time { return base.Add(time.Hour) }, PostMergeFollowUpIssue: func(_ context.Context, issue FollowUpIssue) (string, error) {
		filed = append(filed, issue.Repo)
		return "https://github.com/" + issue.Repo + "/issues/1", nil
	}}
	if _, err := engine.RetryReviewDeferralFilings(ctx, "owner/repo", 1); err != nil {
		t.Fatal(err)
	}
	if len(filed) != 1 || filed[0] != "Owner/Repo" {
		t.Fatalf("filed in %v, want only Owner/Repo", filed)
	}
	other, _, err := store.ReviewDeferralFilingByUID(ctx, "other")
	if err != nil || other.State != db.ReviewDeferralPending || other.Attempts != 1 {
		t.Fatalf("other repository's receipt = %+v err %v, want it untouched", other, err)
	}
}

// #3096 r1, r2: a sweep whose context ends mid-way attempts nothing more.
// No receipt is charged an attempt or backed off, and the one whose call
// failed only because of the cancellation goes behind the others, so the
// next sweep reaches them even when that one would time out every sweep.
func TestRetryReviewDeferralFilingsCancelledSweepLeavesReceiptsDue(t *testing.T) {
	store := openTestStore(t)
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := base.Add(time.Hour)
	recordDueReceipts(t, store, base, []string{"a", "b"}, []string{"o/slow", "o/r"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var attempted []string
	engine := Engine{Store: store, Now: func() time.Time { return now }, PostMergeFollowUpIssue: func(callCtx context.Context, issue FollowUpIssue) (string, error) {
		attempted = append(attempted, issue.UID)
		cancel()
		return "", callCtx.Err()
	}}
	result, err := engine.RetryReviewDeferralFilings(ctx, "", 20)
	if err != nil || len(attempted) != 1 || result.Retrying != 0 {
		t.Fatalf("result %+v err %v attempted %v, want one attempt and nothing counted", result, err, attempted)
	}
	for uid, next := range map[string]time.Time{"a": now, "b": base.Add(time.Second)} {
		filing, _, err := store.ReviewDeferralFilingByUID(context.Background(), uid)
		if err != nil {
			t.Fatal(err)
		}
		if filing.State != db.ReviewDeferralPending || filing.Attempts != 1 || !filing.NextAttemptAt.Equal(next) {
			t.Fatalf("receipt %s = %+v, want pending, one attempt, due at %s", uid, filing, next)
		}
	}
	// The next sweep, cut short after one call again, reaches b.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	attempted = nil
	if _, err := engine.RetryReviewDeferralFilings(ctx, "", 1); err != nil {
		t.Fatal(err)
	}
	if len(attempted) != 1 || attempted[0] != "b" {
		t.Fatalf("second sweep attempted %v, want b: the receipt that timed out must not hold the head", attempted)
	}
}
