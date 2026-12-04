package db

import (
	"context"
	"errors"
	"testing"
	"time"
)

// #2854: a conditional subscription runs its check under the write lock with
// the verdict that answers the key and the pull request's reviews, and
// commits nothing when the check fails, so a caller can never leave behind a
// wake its decision no longer supports.
func TestSubscribeAwaitedFactCommitsOnlyWhenItsPreconditionHolds(t *testing.T) {
	store := openAwaitedFactTestStore(t)
	ctx := context.Background()
	if err := store.CreateJobWithEvent(ctx, Job{
		ID: "review-approved", Agent: "reviewer", Type: "review", State: "succeeded", Repo: "acme/widget", PullRequest: 45,
		Payload: awaitedReviewPayload(t, "acme/widget", 45, "head-a", "approved", ""),
	}, JobEvent{Kind: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	key, err := ReviewVerdictSubjectKey("acme/widget", 45, "head-a")
	if err != nil {
		t.Fatal(err)
	}
	var seenCanonical string
	var seenJobs []string
	subscribe := func(holds bool) (AwaitedFact, error) {
		fact, _, err := store.SubscribeAwaitedFact(ctx, AwaitedFactSubscription{
			WaiterRole: "lane", SubjectKind: AwaitedFactSubjectReviewVerdict, SubjectKey: key,
			Deadline: time.Now().UTC().Add(time.Hour),
			Precondition: &AwaitedFactPrecondition{Repo: "acme/widget", PullRequest: 45, Check: func(canonical string, jobs []Job) bool {
				seenCanonical, seenJobs = canonical, nil
				for _, job := range jobs {
					seenJobs = append(seenJobs, job.ID)
				}
				return holds
			}},
		})
		return fact, err
	}
	if _, err := subscribe(false); !errors.Is(err, ErrAwaitedFactPreconditionFailed) {
		t.Fatalf("subscribe with a failing precondition = %v, want ErrAwaitedFactPreconditionFailed", err)
	}
	if seenCanonical != "review-approved" || len(seenJobs) != 1 || seenJobs[0] != "review-approved" {
		t.Fatalf("check saw canonical=%q jobs=%v, want review-approved and its review", seenCanonical, seenJobs)
	}
	for _, state := range []string{AwaitedFactStateWaiting, AwaitedFactStateSatisfied} {
		facts, err := store.ListAwaitedFacts(ctx, "lane", state)
		if err != nil {
			t.Fatal(err)
		}
		if len(facts) != 0 {
			t.Fatalf("%s facts after a refused subscription = %+v, want none written", state, facts)
		}
	}
	fact, err := subscribe(true)
	if err != nil {
		t.Fatal(err)
	}
	if fact.State != AwaitedFactStateSatisfied {
		t.Fatalf("subscription whose precondition holds = %q, want satisfied", fact.State)
	}
}
