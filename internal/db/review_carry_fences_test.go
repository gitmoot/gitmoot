package db

import (
	"context"
	"testing"
)

// The merge gate's "was a review of this head asked for" read counts claims of
// any purpose at exactly that head, and none at a head whose SHA merely
// extends it or at another pull request (#2853).
func TestHasReviewRequestAtHeadCountsOnlyTheExactHead(t *testing.T) {
	ctx := context.Background()
	store := openAwaitedFactTestStore(t)
	const repo, pr, head = "owner/repo", 7, "abc1"
	verdictKey, err := ReviewVerdictSubjectKey(repo, pr, head)
	if err != nil {
		t.Fatal(err)
	}
	claim := func(pr int, head, purpose string) {
		t.Helper()
		if _, won, err := store.ClaimReviewRequest(ctx, mustKey(t, repo, pr, head, purpose), "job-"+head+purpose, purpose, "seat", ReviewRequestOwner{}); err != nil || !won {
			t.Fatalf("claim %d@%s|%s: won=%v err=%v", pr, head, purpose, won, err)
		}
	}
	claim(pr, head+"2", "code")
	claim(pr+1, head, "code")
	if got, err := store.HasReviewRequestAtHead(ctx, verdictKey); err != nil || got {
		t.Fatalf("claims at a longer head and another PR only: got %v err %v, want none at %s", got, err, head)
	}
	claim(pr, head, ReviewRequestPurpose("code", false, "docs"))
	if got, err := store.HasReviewRequestAtHead(ctx, verdictKey); err != nil || !got {
		t.Fatalf("a part claim at the head: got %v err %v, want it counted", got, err)
	}
}
