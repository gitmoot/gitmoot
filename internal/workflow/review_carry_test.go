package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/reviewcarry"
	"github.com/gitmoot/gitmoot/internal/reviewseverity"
)

var (
	carryPrev = strings.Repeat("a", 40)
	carryHead = strings.Repeat("b", 40)
	carryBase = strings.Repeat("c", 40)
)

type carryCall struct{ prev, head, base string }

// fakeCarry answers every check with err (nil carries) and records the calls.
func fakeCarry(err error, calls *[]carryCall) ReviewCarryCheck {
	return func(_ context.Context, _ string, _ int, prev, head, base string) (reviewcarry.Evidence, error) {
		*calls = append(*calls, carryCall{prev, head, base})
		if err != nil {
			return reviewcarry.Evidence{}, err
		}
		return reviewcarry.Evidence{Prev: prev, Head: head, Base: base, ChangeID: "d", Merges: []string{head}}, nil
	}
}

func carryRequest() MergeRequest {
	return MergeRequest{Repo: "mobile/app", PullRequest: 9, TaskID: "task-9", Reviewer: "g6-review-sol", ReviewBlockingSeverity: reviewseverity.P1}
}

// reviewEvidence is the review half of Evaluate: choose the evidence head,
// then require approval there.
func reviewEvidence(ctx context.Context, g PolicyMergeGate, request MergeRequest, base, head string) error {
	reviewHead, err := g.carriedReviewHead(ctx, request, base, head)
	if err != nil {
		return err
	}
	return g.ensureFinalReviewCaptured(ctx, request, reviewHead)
}

// #2853: with no review at the head, the gate reads the verdict of the last
// reviewed head when that head carries to it, and only then.
func TestGateReadsTheReviewsAtACarriedHead(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)
	insertLedgerGateReview(t, store, carryPrev)

	if err := reviewEvidence(ctx, PolicyMergeGate{Store: store}, carryRequest(), carryBase, carryHead); err == nil {
		t.Fatal("without a carry check, an approval at an earlier head approved the head")
	}
	var refused []carryCall
	if err := reviewEvidence(ctx, PolicyMergeGate{Store: store, ReviewCarry: fakeCarry(reviewcarry.NotCarriedError{Reason: "own diff changed"}, &refused)}, carryRequest(), carryBase, carryHead); err == nil {
		t.Fatal("an approval carried although the check refused the carry")
	}
	if countJobEvents(t, store, "review-ledger", JobEventReviewVerdictCarried) != 0 {
		t.Fatal("a refused carry was recorded")
	}
	var calls []carryCall
	if err := reviewEvidence(ctx, PolicyMergeGate{Store: store, ReviewCarry: fakeCarry(nil, &calls)}, carryRequest(), carryBase, carryHead); err != nil {
		t.Fatalf("the gate refused an approval that carries to the head: %v", err)
	}
	if len(calls) != 1 || calls[0] != (carryCall{carryPrev, carryHead, carryBase}) {
		t.Fatalf("carry checks = %+v, want one from the reviewed head to the head against the base", calls)
	}
	if got := countJobEvents(t, store, "review-ledger", JobEventReviewVerdictCarried); got != 1 {
		t.Fatalf("%s events = %d, want 1", JobEventReviewVerdictCarried, got)
	}
	if err := reviewEvidence(ctx, PolicyMergeGate{Store: store, ReviewCarry: fakeCarry(nil, &calls)}, carryRequest(), "", carryHead); err == nil {
		t.Fatal("an approval carried with no base to check the carry against")
	}
}

// An objection is a verdict too: it carries and still blocks.
func TestGateCarriesAnObjection(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)
	insertIndependentMergeGateReview(t, store, db.Job{ID: "review-objection", Agent: "g6-review-sol", Type: "review"}, JobPayload{
		Repo: "mobile/app", Branch: "task-9", PullRequest: 9, HeadSHA: carryPrev, TaskID: "task-9", ReviewRound: "review-1",
		Result: &AgentResult{Decision: "changes_requested", Severity: reviewseverity.P1, Summary: "defect"},
	})
	var calls []carryCall
	err := reviewEvidence(ctx, PolicyMergeGate{Store: store, ReviewCarry: fakeCarry(nil, &calls)}, carryRequest(), carryBase, carryHead)
	var blocked mergeBlocked
	if !errors.As(err, &blocked) {
		t.Fatalf("review evidence = %v, want the carried objection to block", err)
	}
}

// A review bound to the head itself, in any state, is the head's own review:
// nothing is carried past it.
func TestGateDoesNotCarryPastAReviewOfTheHead(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)
	insertLedgerGateReview(t, store, carryPrev)
	seed1799Review(t, store, "review-at-head", "g6-review-sol", JobQueued, JobPayload{
		Repo: "mobile/app", Branch: "task-9", PullRequest: 9, HeadSHA: carryHead, TaskID: "task-9", ReviewRound: "review-2",
	})
	var calls []carryCall
	if err := reviewEvidence(ctx, PolicyMergeGate{Store: store, ReviewCarry: fakeCarry(nil, &calls)}, carryRequest(), carryBase, carryHead); err == nil {
		t.Fatal("the queued review of the head was skipped for an earlier approval")
	}
	if len(calls) != 0 {
		t.Fatalf("carry checked %+v although the head has its own review", calls)
	}
}

func carryJob(t *testing.T, id, state, createdAt string, pr int, head string) db.Job {
	t.Helper()
	encoded, err := marshalPayload(JobPayload{Repo: "mobile/app", PullRequest: pr, HeadSHA: head})
	if err != nil {
		t.Fatal(err)
	}
	return db.Job{ID: id, Type: "review", State: state, Payload: encoded, CreatedAt: createdAt}
}

func TestReviewCarryCandidateIsTheLastReviewedHead(t *testing.T) {
	older, newer := strings.Repeat("1", 40), strings.Repeat("2", 40)
	cases := []struct {
		name     string
		jobs     []db.Job
		wantPrev string
		wantJob  string
	}{
		{"latest review", []db.Job{
			carryJob(t, "r1", "succeeded", "2026-12-04 10:00:00", 9, older),
			carryJob(t, "r2", "succeeded", "2026-12-04 11:00:00", 9, newer),
		}, newer, "r2"},
		{"a cancelled review is not a review", []db.Job{
			carryJob(t, "r1", "succeeded", "2026-12-04 10:00:00", 9, older),
			carryJob(t, "r2", "cancelled", "2026-12-04 11:00:00", 9, newer),
		}, older, "r1"},
		{"a cancelled review of the head carries nothing", []db.Job{
			carryJob(t, "r1", "succeeded", "2026-12-04 10:00:00", 9, older),
			carryJob(t, "r2", "cancelled", "2026-12-04 11:00:00", 9, carryHead),
		}, "", ""},
		{"another pull request is ignored", []db.Job{
			carryJob(t, "r1", "succeeded", "2026-12-04 10:00:00", 9, older),
			carryJob(t, "r2", "succeeded", "2026-12-04 11:00:00", 10, newer),
		}, older, "r1"},
		{"a review of the head carries nothing", []db.Job{
			carryJob(t, "r1", "succeeded", "2026-12-04 10:00:00", 9, older),
			carryJob(t, "r0", "failed", "2026-12-04 09:00:00", 9, carryHead),
		}, "", ""},
		{"two heads in one second cannot be ordered", []db.Job{
			carryJob(t, "r1", "succeeded", "2026-12-04 10:00:00", 9, older),
			carryJob(t, "r2", "succeeded", "2026-12-04 10:00:00", 9, newer),
		}, "", ""},
		{"no review", nil, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev, jobID, ok := ReviewCarryCandidate(tc.jobs, "Mobile/App", 9, strings.ToUpper(carryHead))
			if prev != tc.wantPrev || jobID != tc.wantJob || ok != (tc.wantPrev != "") {
				t.Fatalf("ReviewCarryCandidate = %q %q %v, want %q %q", prev, jobID, ok, tc.wantPrev, tc.wantJob)
			}
		})
	}
}
