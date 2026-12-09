package db

import (
	"context"
	"testing"
	"time"
)

// A retried review job records the same deferral uid again. The first receipt
// stands: its request, attempts and schedule are not reset, and no second row
// appears, so the sweep files the deferral once.
func TestRecordReviewDeferralFilingKeepsTheFirstReceipt(t *testing.T) {
	ctx := context.Background()
	store := openStoreOperationsTestStore(t)
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	first := ReviewDeferralFiling{UID: "u1", Repo: "o/r", JobID: "job-1", PullRequest: 7, Title: "first", Body: "b", Labels: []string{"review-deferred"}, RequireLabels: true}
	if err := store.RecordReviewDeferralFiling(ctx, first, "github 502", base, base.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.SettleReviewDeferralFiling(ctx, "u1", ReviewDeferralPending, "", "github 503", base.Add(10*time.Minute), base.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	retried := first
	retried.JobID, retried.Title = "job-1-retry", "second"
	if err := store.RecordReviewDeferralFiling(ctx, retried, "github 502", base.Add(time.Hour), base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, ok, err := store.ReviewDeferralFilingByUID(ctx, "u1")
	if err != nil || !ok {
		t.Fatalf("ByUID = %v %v", ok, err)
	}
	if got.Title != "first" || got.JobID != "job-1" || got.Attempts != 2 || !got.NextAttemptAt.Equal(base.Add(30*time.Minute)) {
		t.Fatalf("receipt = %+v, want the first request with its retry state", got)
	}
	due, err := store.DueReviewDeferralFilings(ctx, "", base.Add(2*time.Hour), 10)
	if err != nil || len(due) != 1 {
		t.Fatalf("due = %+v err %v, want one row", due, err)
	}
	if _, ok, err := store.ReviewDeferralFilingByUID(ctx, "missing"); err != nil || ok {
		t.Fatalf("missing uid = %v %v, want not found", ok, err)
	}
}
