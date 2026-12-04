package db

import (
	"context"
	"errors"
	"testing"
	"time"
)

// #2854 round 5: a subscription that expects a specific resolver commits
// nothing when another verdict answers the key, so a caller that reports one
// verdict can never leave behind a wake naming another.
func TestSubscribeAwaitedFactWithAnExpectedResolverCommitsOnlyForIt(t *testing.T) {
	store := openAwaitedFactTestStore(t)
	ctx := context.Background()
	if err := store.CreateJobWithEvent(ctx, Job{
		ID: "review-approved", Agent: "reviewer", Type: "review", State: "succeeded",
		Payload: awaitedReviewPayload(t, "acme/widget", 45, "head-a", "approved", ""),
	}, JobEvent{Kind: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	key, err := ReviewVerdictSubjectKey("acme/widget", 45, "head-a")
	if err != nil {
		t.Fatal(err)
	}
	subscribe := func(expect string) (AwaitedFact, error) {
		fact, _, err := store.SubscribeAwaitedFact(ctx, AwaitedFactSubscription{
			WaiterRole: "lane", SubjectKind: AwaitedFactSubjectReviewVerdict, SubjectKey: key,
			Deadline: time.Now().UTC().Add(time.Hour), ExpectResolvedBy: expect,
		})
		return fact, err
	}
	if _, err := subscribe("review-other"); !errors.Is(err, ErrAwaitedFactResolvedElsewhere) {
		t.Fatalf("subscribe expecting another job = %v, want ErrAwaitedFactResolvedElsewhere", err)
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
	fact, err := subscribe("review-approved")
	if err != nil {
		t.Fatal(err)
	}
	if fact.State != AwaitedFactStateSatisfied {
		t.Fatalf("subscription expecting the resolving job = %q, want satisfied", fact.State)
	}
}
