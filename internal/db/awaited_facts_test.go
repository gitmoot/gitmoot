package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/reviewseverity"
)

func openAwaitedFactTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func awaitedReviewPayload(t *testing.T, repo string, pullRequest int, headSHA, decision, workflowID string, severity ...string) string {
	t.Helper()
	result := map[string]any{"decision": decision}
	if len(severity) > 0 {
		result["severity"] = severity[0]
	}
	payload := map[string]any{
		"repo": repo, "pull_request": pullRequest, "head_sha": headSHA,
		"workflow_id": workflowID, "result": result,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("Marshal review payload: %v", err)
	}
	return string(encoded)
}

func subscribeReviewFact(t *testing.T, store *Store, role, repo string, pullRequest int, headSHA string) AwaitedFact {
	t.Helper()
	key, err := ReviewVerdictSubjectKey(repo, pullRequest, headSHA)
	if err != nil {
		t.Fatalf("ReviewVerdictSubjectKey: %v", err)
	}
	fact, _, err := store.SubscribeAwaitedFact(context.Background(), AwaitedFactSubscription{
		WaiterRole: role, SubjectKind: AwaitedFactSubjectReviewVerdict,
		SubjectKey: key, Deadline: time.Now().UTC().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("SubscribeAwaitedFact: %v", err)
	}
	return fact
}

func TestSubscribeAwaitedFactRechecksConcurrentProducerCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gitmoot.db")
	producerStore, err := openCachedTestStore(t, path)
	if err != nil {
		t.Fatalf("Open producer store: %v", err)
	}
	t.Cleanup(func() { _ = producerStore.Close() })
	subscriberStore, err := openCachedTestStore(t, path)
	if err != nil {
		t.Fatalf("Open subscriber store: %v", err)
	}
	t.Cleanup(func() { _ = subscriberStore.Close() })
	ctx := context.Background()
	payload := awaitedReviewPayload(t, "acme/widget", 42, "head-race", "approved", "review-race")

	producer, err := producerStore.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx producer: %v", err)
	}
	if _, err := producer.ExecContext(ctx, `
INSERT INTO jobs(id, agent, type, state, payload, root_id, workflow_id, repo, pull_request)
VALUES ('review-race', 'reviewer', 'review', 'succeeded', ?, 'review-race', 'review-race', 'acme/widget', 42)`, payload); err != nil {
		t.Fatalf("insert producer verdict: %v", err)
	}

	started := make(chan struct{})
	completed := make(chan struct {
		fact AwaitedFact
		err  error
	}, 1)
	go func() {
		close(started)
		key, keyErr := ReviewVerdictSubjectKey("acme/widget", 42, "head-race")
		if keyErr != nil {
			completed <- struct {
				fact AwaitedFact
				err  error
			}{err: keyErr}
			return
		}
		fact, _, subscribeErr := subscriberStore.SubscribeAwaitedFact(ctx, AwaitedFactSubscription{
			WaiterRole: "lane", SubjectKind: AwaitedFactSubjectReviewVerdict,
			SubjectKey: key, Deadline: time.Now().UTC().Add(time.Hour),
		})
		completed <- struct {
			fact AwaitedFact
			err  error
		}{fact: fact, err: subscribeErr}
	}()
	<-started
	select {
	case result := <-completed:
		t.Fatalf("subscription completed before producer commit: fact=%+v err=%v", result.fact, result.err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := producer.Commit(); err != nil {
		t.Fatalf("commit producer verdict: %v", err)
	}
	result := <-completed
	if result.err != nil {
		t.Fatalf("SubscribeAwaitedFact after producer commit: %v", result.err)
	}
	if result.fact.State != AwaitedFactStateSatisfied {
		t.Fatalf("subscription state = %q, want %q after fact committed before registration completed", result.fact.State, AwaitedFactStateSatisfied)
	}
}

func TestSubscribeAwaitedFactRecheckRejectsOldHead(t *testing.T) {
	store := openAwaitedFactTestStore(t)
	ctx := context.Background()
	oldPayload := awaitedReviewPayload(t, "acme/widget", 45, "old-head-a", "approved", "review-already-done")
	if err := store.CreateJobWithEvent(ctx, Job{
		ID: "review-already-done", Agent: "reviewer", Type: "review",
		State: "succeeded", Payload: oldPayload,
	}, JobEvent{Kind: "succeeded", Message: "approved old head"}); err != nil {
		t.Fatalf("CreateJobWithEvent: %v", err)
	}

	fact := subscribeReviewFact(t, store, "lane", "acme/widget", 45, "new-head-b")
	if fact.State != AwaitedFactStateWaiting {
		t.Fatalf("new-head subscription state = %q with old verdict already committed; want waiting", fact.State)
	}
}

func TestFailedReviewWakesWaiterWithoutResolvingExactHeadFact(t *testing.T) {
	store := openAwaitedFactTestStore(t)
	ctx := context.Background()
	fact := subscribeReviewFact(t, store, "lane", "acme/widget", 45, "head-failed")
	payload := `{"repo":"acme/widget","pull_request":45,"head_sha":"head-failed"}`
	if err := store.CreateJobWithEvent(ctx, Job{
		ID: "review-crashed", Agent: "reviewer", Type: "review", State: "running",
		Repo: "acme/widget", PullRequest: 45, Payload: payload,
	}, JobEvent{Kind: "running", Message: "started"}); err != nil {
		t.Fatal(err)
	}
	changed, err := store.TransitionJobStatePayloadWithEvent(
		ctx, "review-crashed", "running", "failed", payload,
		JobEvent{Kind: "failed", Message: "runtime process died"},
	)
	if err != nil || !changed {
		t.Fatalf("failed transition changed=%t err=%v", changed, err)
	}
	if state := awaitedFactState(t, store, fact.ID); state != AwaitedFactStateWaiting {
		t.Fatalf("awaited fact state = %q, want waiting", state)
	}
	outbox, err := store.ListWakeOutbox(ctx, WakeOutboxStatePending)
	if err != nil {
		t.Fatal(err)
	}
	if len(outbox) != 1 || outbox[0].TargetRole != "lane" || outbox[0].CoalesceKey != "fact:lane" {
		t.Fatalf("failed review wake = %+v", outbox)
	}
	var wake AwaitedFactWakePayload
	if err := json.Unmarshal([]byte(outbox[0].SourceID), &wake); err != nil {
		t.Fatal(err)
	}
	if wake.ID != fact.ID || wake.State != "review_failed" || wake.JobID != "review-crashed" ||
		!strings.Contains(wake.Detail, "without an exact-head verdict") {
		t.Fatalf("failed review wake payload = %+v", wake)
	}
}

func TestFailedReviewRetryCreatesDistinctWakePerLifecycle(t *testing.T) {
	store := openAwaitedFactTestStore(t)
	ctx := context.Background()
	fact := subscribeReviewFact(t, store, "lane", "acme/widget", 45, "head-retry")
	payload := `{"repo":"acme/widget","pull_request":45,"head_sha":"head-retry"}`
	if err := store.CreateJobWithEvent(ctx, Job{
		ID: "review-retry", Agent: "reviewer", Type: "review", State: "running",
		Repo: "acme/widget", PullRequest: 45, Payload: payload,
	}, JobEvent{Kind: "running", Message: "started"}); err != nil {
		t.Fatal(err)
	}
	changed, err := store.TransitionJobStatePayloadWithEvent(
		ctx, "review-retry", "running", "failed", payload,
		JobEvent{Kind: "failed", Message: "first runtime failure"},
	)
	if err != nil || !changed {
		t.Fatalf("first failure changed=%t err=%v", changed, err)
	}
	changed, err = store.TransitionJobStateWithEvent(
		ctx, "review-retry", "failed", "queued",
		JobEvent{Kind: "retry", Message: "retrying"},
	)
	if err != nil || !changed {
		t.Fatalf("retry changed=%t err=%v", changed, err)
	}
	retried, err := store.GetJob(ctx, "review-retry")
	if err != nil {
		t.Fatal(err)
	}
	changed, err = store.TransitionJobStateWithEventAtGeneration(
		ctx, "review-retry", "queued", retried.LifecycleGeneration, "failed",
		JobEvent{Kind: "failed", Message: "preflight failed again"},
	)
	if err != nil || !changed {
		t.Fatalf("second failure changed=%t err=%v", changed, err)
	}
	if state := awaitedFactState(t, store, fact.ID); state != AwaitedFactStateWaiting {
		t.Fatalf("awaited fact state = %q, want waiting", state)
	}
	outbox, err := store.ListWakeOutbox(ctx, WakeOutboxStatePending)
	if err != nil {
		t.Fatal(err)
	}
	if len(outbox) != 2 {
		t.Fatalf("failed review wakes = %+v, want one per lifecycle", outbox)
	}
	generations := make(map[int64]bool, len(outbox))
	for _, row := range outbox {
		var wake AwaitedFactWakePayload
		if err := json.Unmarshal([]byte(row.SourceID), &wake); err != nil {
			t.Fatal(err)
		}
		generations[wake.LifecycleGeneration] = true
	}
	if !generations[0] || !generations[1] {
		t.Fatalf("wake lifecycle generations = %+v, want 0 and 1", generations)
	}
}

func TestFailedReviewWakeIsRetiredWhenFactExpiresToParent(t *testing.T) {
	store := openAwaitedFactTestStore(t)
	ctx := context.Background()
	fact := subscribeReviewFact(t, store, "lane", "acme/widget", 45, "head-expired")
	payload := `{"repo":"acme/widget","pull_request":45,"head_sha":"head-expired"}`
	if err := store.CreateJobWithEvent(ctx, Job{
		ID: "review-expired", Agent: "reviewer", Type: "review", State: "running",
		Repo: "acme/widget", PullRequest: 45, Payload: payload,
	}, JobEvent{Kind: "running", Message: "started"}); err != nil {
		t.Fatal(err)
	}
	changed, err := store.TransitionJobStatePayloadWithEvent(
		ctx, "review-expired", "running", "failed", payload,
		JobEvent{Kind: "failed", Message: "runtime failed"},
	)
	if err != nil || !changed {
		t.Fatalf("failed transition changed=%t err=%v", changed, err)
	}
	expired, err := store.ExpireAwaitedFact(ctx, fact.ID, "owner", time.Now().UTC())
	if err != nil || !expired {
		t.Fatalf("expiry changed=%t err=%v", expired, err)
	}
	pending, err := store.ListWakeOutbox(ctx, WakeOutboxStatePending)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].TargetRole != "owner" ||
		!strings.Contains(pending[0].SourceID, `"state":"expired"`) {
		t.Fatalf("pending wakes = %+v, want only parent expiry", pending)
	}
	superseded, err := store.ListWakeOutbox(ctx, WakeOutboxStateSuperseded)
	if err != nil {
		t.Fatal(err)
	}
	if len(superseded) != 1 || superseded[0].TargetRole != "lane" ||
		!strings.Contains(superseded[0].SourceID, `"state":"review_failed"`) {
		t.Fatalf("superseded wakes = %+v, want retired waiter failure", superseded)
	}
	if state := awaitedFactState(t, store, fact.ID); state != AwaitedFactStateExpired {
		t.Fatalf("awaited fact state = %q, want expired", state)
	}
}

// #2484. A waiter that cancelled its review on purpose withdraws the wait: it
// ends superseded with the reason, the pending cancel notice is retired, and
// the deadline later wakes nobody. Another role cannot withdraw it, and a wait
// that already ended cannot be withdrawn.
func TestWithdrawAwaitedFactEndsTheWaitWithoutWaking(t *testing.T) {
	store := openAwaitedFactTestStore(t)
	ctx := context.Background()
	fact := subscribeReviewFact(t, store, "lane", "acme/widget", 46, "head-withdrawn")
	payload := `{"repo":"acme/widget","pull_request":46,"head_sha":"head-withdrawn"}`
	if err := store.CreateJobWithEvent(ctx, Job{
		ID: "review-cancelled", Agent: "reviewer", Type: "review", State: "running",
		Repo: "acme/widget", PullRequest: 46, Payload: payload,
	}, JobEvent{Kind: "running", Message: "started"}); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.TransitionJobStatePayloadWithEvent(ctx, "review-cancelled", "running", "cancelled", payload,
		JobEvent{Kind: "cancelled", Message: "cancel requested from running"}); err != nil || !changed {
		t.Fatalf("cancel transition changed=%t err=%v", changed, err)
	}
	pending, err := store.ListWakeOutbox(ctx, WakeOutboxStatePending)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("cancel notices = %+v, want one", pending)
	}

	if _, err := store.WithdrawAwaitedFact(ctx, fact.ID, "intruder", "not mine", time.Now().UTC()); !errors.Is(err, ErrAwaitedFactNotWithdrawable) {
		t.Fatalf("withdraw by another role err = %v, want refusal", err)
	}
	withdrawn, err := store.WithdrawAwaitedFact(ctx, fact.ID, "Lane", "cancelled on purpose: level 1", time.Now().UTC())
	if err != nil {
		t.Fatalf("withdraw by waiter: %v", err)
	}
	if withdrawn.State != AwaitedFactStateSuperseded || withdrawn.ResolutionDetail != "withdrawn by lane: cancelled on purpose: level 1" {
		t.Fatalf("withdrawn fact = %+v", withdrawn)
	}
	if pending, _ := store.ListWakeOutbox(ctx, WakeOutboxStatePending); len(pending) != 0 {
		t.Fatalf("pending wakes after withdraw = %+v, want none", pending)
	}
	if _, err := store.WithdrawAwaitedFact(ctx, fact.ID, "lane", "again", time.Now().UTC()); !errors.Is(err, ErrAwaitedFactNotWithdrawable) {
		t.Fatalf("second withdraw err = %v, want refusal", err)
	}
	if expired, err := store.ExpireAwaitedFact(ctx, fact.ID, "owner", time.Now().UTC().Add(2*time.Hour)); err != nil || expired {
		t.Fatalf("deadline after withdraw changed=%t err=%v, want no change", expired, err)
	}
	if pending, _ := store.ListWakeOutbox(ctx, WakeOutboxStatePending); len(pending) != 0 {
		t.Fatalf("deadline after withdraw woke %+v", pending)
	}
}

// TestExpireAwaitedFactSupersedesReviewWaitThePullRequestMovedPast pins which
// due review waits end superseded (reason, no wake) instead of expiring into an
// alert, and the guards that keep a live question expiring visibly.
func TestExpireAwaitedFactSupersedesReviewWaitThePullRequestMovedPast(t *testing.T) {
	const repo, pr = "acme/widget", 45
	mirror := func(head, state string, observedBeforeWait bool) func(t *testing.T, store *Store) {
		return func(t *testing.T, store *Store) {
			if err := store.UpsertPullRequest(context.Background(), PullRequest{
				RepoFullName: repo, Number: pr, HeadSHA: head, State: state,
			}); err != nil {
				t.Fatalf("UpsertPullRequest: %v", err)
			}
			if observedBeforeWait {
				if _, err := store.db.Exec(`UPDATE pull_requests SET updated_at = datetime('now', '-1 hour') WHERE repo_full_name = ? AND number = ?`, repo, pr); err != nil {
					t.Fatalf("backdate mirror: %v", err)
				}
			}
		}
	}
	cases := []struct {
		name       string
		head       string
		purpose    string
		setup      func(t *testing.T, store *Store)
		wantState  string
		wantDetail string
	}{
		{name: "no newer wait and no PR record expires", head: "abc1234", wantState: AwaitedFactStateExpired, wantDetail: "deadline expired"},
		{name: "PR still at the waited head expires", head: "abc1234", setup: mirror("abc1234", "open", false), wantState: AwaitedFactStateExpired, wantDetail: "deadline expired"},
		{
			name: "same waiter later awaited another head", head: "abc1234",
			setup: func(t *testing.T, store *Store) {
				subscribeReviewFact(t, store, "lane", repo, pr, "def5678")
			},
			wantState: "superseded", wantDetail: "superseded: lane later awaited acme/widget#45 at head def5678 (awaited fact 2)",
		},
		{
			name: "another role's later wait does not speak for this waiter", head: "abc1234",
			setup: func(t *testing.T, store *Store) {
				subscribeReviewFact(t, store, "other", repo, pr, "def5678")
			},
			wantState: AwaitedFactStateExpired, wantDetail: "deadline expired",
		},
		{
			name: "later wait on a longer spelling of the same commit is no move", head: "abc1234",
			setup: func(t *testing.T, store *Store) {
				subscribeReviewFact(t, store, "lane", repo, pr, "abc1234def")
			},
			wantState: AwaitedFactStateExpired, wantDetail: "deadline expired",
		},
		{name: "merged PR", head: "abc1234", setup: mirror("abc1234", "merged", true), wantState: "superseded", wantDetail: "superseded: acme/widget#45 is merged"},
		{name: "closed PR observed after the wait", head: "abc1234", setup: mirror("abc1234", "closed", false), wantState: "superseded", wantDetail: "superseded: acme/widget#45 is closed"},
		{name: "head moved after the wait", head: "abc1234", setup: mirror("def5678", "open", false), wantState: "superseded", wantDetail: "superseded: acme/widget#45 moved from head abc1234 to def5678"},
		{name: "mirror older than the wait is not trusted", head: "abc1234", setup: mirror("def5678", "open", true), wantState: AwaitedFactStateExpired, wantDetail: "deadline expired"},
		{name: "abbreviated waited head matches the full PR head", head: "abc1234", setup: mirror("abc1234def", "open", false), wantState: AwaitedFactStateExpired, wantDetail: "deadline expired"},
		{name: "post-merge wait on a merged PR still expires", head: "abc1234", purpose: ReviewRequestPurpose("code", true, ""), setup: mirror("abc1234", "merged", false), wantState: AwaitedFactStateExpired, wantDetail: "deadline expired"},
		{name: "post-merge wait on a merge commit is not a head move", head: "abc1234", purpose: ReviewRequestPurpose("code", true, ""), setup: mirror("def5678", "merged", false), wantState: AwaitedFactStateExpired, wantDetail: "deadline expired"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openAwaitedFactTestStore(t)
			ctx := context.Background()
			key, err := ReviewVerdictSubjectKey(repo, pr, tc.head)
			if tc.purpose != "" {
				key, err = ReviewRequestSubjectKey(repo, pr, tc.head, tc.purpose)
			}
			if err != nil {
				t.Fatalf("subject key: %v", err)
			}
			fact, _, err := store.SubscribeAwaitedFact(ctx, AwaitedFactSubscription{
				WaiterRole: "lane", SubjectKind: AwaitedFactSubjectReviewVerdict,
				SubjectKey: key, Deadline: time.Now().UTC().Add(time.Hour),
			})
			if err != nil {
				t.Fatalf("SubscribeAwaitedFact: %v", err)
			}
			if tc.setup != nil {
				tc.setup(t, store)
			}
			changed, err := store.ExpireAwaitedFact(ctx, fact.ID, "lane", time.Now().UTC())
			if err != nil || !changed {
				t.Fatalf("ExpireAwaitedFact changed=%t err=%v", changed, err)
			}
			got, err := store.GetAwaitedFact(ctx, fact.ID)
			if err != nil || got.State != tc.wantState || got.ResolutionDetail != tc.wantDetail {
				t.Fatalf("stored fact = %+v err=%v, want state %q detail %q", got, err, tc.wantState, tc.wantDetail)
			}
			pending, err := store.ListWakeOutbox(ctx, WakeOutboxStatePending)
			if err != nil {
				t.Fatal(err)
			}
			wakes := 0
			for _, row := range pending {
				if strings.Contains(row.SourceID, fmt.Sprintf(`"id":%d,`, fact.ID)) {
					wakes++
				}
			}
			if want := map[bool]int{true: 1, false: 0}[tc.wantState == AwaitedFactStateExpired]; wakes != want {
				t.Fatalf("wakes for fact %d = %d, want %d (%+v)", fact.ID, wakes, want, pending)
			}
			if again, err := store.ExpireAwaitedFact(ctx, fact.ID, "lane", time.Now().UTC()); err != nil || again {
				t.Fatalf("second expiry changed=%t err=%v, want no-op", again, err)
			}
		})
	}
}

func TestAwaitedFactProducerCommitSatisfiesExactHead(t *testing.T) {
	store := openAwaitedFactTestStore(t)
	ctx := context.Background()
	initial := awaitedReviewPayload(t, "acme/widget", 43, "head-exact", "", "review-producer")
	if err := store.CreateJobWithEvent(ctx, Job{ID: "review-producer", Agent: "reviewer", Type: "review", State: "running", Payload: initial}, JobEvent{Kind: "running", Message: "started"}); err != nil {
		t.Fatalf("CreateJobWithEvent: %v", err)
	}
	fact := subscribeReviewFact(t, store, "lane", "acme/widget", 43, "head-exact")
	final := awaitedReviewPayload(t, "acme/widget", 43, "head-exact", "approved", "review-producer")
	changed, err := store.TransitionJobStatePayloadWithEvent(ctx, "review-producer", "running", "succeeded", final, JobEvent{Kind: "succeeded", Message: "approved"})
	if err != nil || !changed {
		t.Fatalf("TransitionJobStatePayloadWithEvent changed=%v err=%v", changed, err)
	}
	got, err := store.GetAwaitedFact(ctx, fact.ID)
	if err != nil {
		t.Fatalf("GetAwaitedFact: %v", err)
	}
	if got.State != AwaitedFactStateSatisfied {
		t.Fatalf("state = %q, want satisfied", got.State)
	}
	outbox, err := store.ListWakeOutbox(ctx, WakeOutboxStatePending)
	if err != nil {
		t.Fatalf("ListWakeOutbox: %v", err)
	}
	if len(outbox) != 1 || outbox[0].TargetRole != "lane" || outbox[0].CoalesceKey != "fact:lane" {
		t.Fatalf("pending fact outbox = %+v, want one exact lane delivery", outbox)
	}
}

func TestAwaitedFactOldHeadDoesNotSatisfyNewHead(t *testing.T) {
	store := openAwaitedFactTestStore(t)
	ctx := context.Background()
	initial := awaitedReviewPayload(t, "acme/widget", 44, "old-head", "", "review-old")
	if err := store.CreateJobWithEvent(ctx, Job{ID: "review-old", Agent: "reviewer", Type: "review", State: "running", Payload: initial}, JobEvent{Kind: "running", Message: "started"}); err != nil {
		t.Fatalf("CreateJobWithEvent: %v", err)
	}
	fact := subscribeReviewFact(t, store, "lane", "acme/widget", 44, "new-head")
	final := awaitedReviewPayload(t, "acme/widget", 44, "old-head", "approved", "review-old")
	changed, err := store.TransitionJobStatePayloadWithEvent(ctx, "review-old", "running", "succeeded", final, JobEvent{Kind: "succeeded", Message: "approved old head"})
	if err != nil || !changed {
		t.Fatalf("TransitionJobStatePayloadWithEvent changed=%v err=%v", changed, err)
	}
	got, err := store.GetAwaitedFact(ctx, fact.ID)
	if err != nil {
		t.Fatalf("GetAwaitedFact: %v", err)
	}
	if got.State != AwaitedFactStateWaiting {
		t.Fatalf("new-head subscription state = %q after old-head verdict, want waiting", got.State)
	}
}

// The engine folds a sub-threshold changes_requested review into an approval and
// dispatches no fix round; job.finished reports that effective decision. A waiter
// woken through the awaited-fact channel must read the same thing, or it starts
// the fix round the engine deliberately suppressed.
func TestAwaitedReviewFactDetailReportsEffectiveDecision(t *testing.T) {
	cases := []struct {
		name       string
		threshold  string
		wantDetail string
	}{
		{name: "sub-threshold folds to approved", threshold: reviewseverity.P1, wantDetail: "review verdict approved (folded from changes_requested: P2 is below the blocking severity P1) from audit "},
		{name: "at-threshold stays blocking", threshold: reviewseverity.P2, wantDetail: "review verdict changes_requested"},
		{name: "unset policy fails closed", threshold: "", wantDetail: "review verdict changes_requested"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openAwaitedFactTestStore(t)
			if tc.threshold != "" {
				store.SetReviewBlockingSeverity(func(repo string) string {
					if repo != "acme/widget" {
						t.Fatalf("blocking severity repo = %q, want acme/widget", repo)
					}
					return tc.threshold
				})
			}
			ctx := context.Background()
			seed := func(decision string) string {
				t.Helper()
				encoded, err := json.Marshal(map[string]any{
					"repo": "acme/widget", "pull_request": 46, "head_sha": "head-notes",
					"result": map[string]any{"decision": decision, "severity": "P2"},
				})
				if err != nil {
					t.Fatalf("Marshal review payload: %v", err)
				}
				return string(encoded)
			}
			if err := store.CreateJobWithEvent(ctx, Job{
				ID: "review-notes", Agent: "audit", Type: "review", State: "running", Payload: seed(""),
			}, JobEvent{Kind: "running", Message: "started"}); err != nil {
				t.Fatalf("CreateJobWithEvent: %v", err)
			}
			fact := subscribeReviewFact(t, store, "lane", "acme/widget", 46, "head-notes")
			changed, err := store.TransitionJobStatePayloadWithEvent(ctx, "review-notes", "running", "succeeded",
				seed("changes_requested"), JobEvent{Kind: "succeeded", Message: "verdict"})
			if err != nil || !changed {
				t.Fatalf("TransitionJobStatePayloadWithEvent changed=%v err=%v", changed, err)
			}
			got, err := store.GetAwaitedFact(ctx, fact.ID)
			if err != nil {
				t.Fatalf("GetAwaitedFact: %v", err)
			}
			if got.State != AwaitedFactStateSatisfied {
				t.Fatalf("state = %q, want satisfied", got.State)
			}
			if !strings.HasPrefix(got.ResolutionDetail, tc.wantDetail) {
				t.Fatalf("resolution detail = %q, want prefix %q", got.ResolutionDetail, tc.wantDetail)
			}
		})
	}
}

// A reviewer that never opened pinned evidence puts an alert AHEAD of the
// detail (#2483), where a wake cut cannot drop it. When the verdict was folded,
// that lead must say so too, not open with a bare "verdict approved" (#2925).
func TestUnopenedEvidenceAlertNamesTheFold2925(t *testing.T) {
	store := openAwaitedFactTestStore(t)
	store.SetReviewBlockingSeverity(func(string) string { return reviewseverity.P1 })
	ctx := context.Background()
	payload := func(decision string) string {
		t.Helper()
		encoded, err := json.Marshal(map[string]any{
			"repo": "acme/widget", "pull_request": 47, "head_sha": "head-alert",
			"result": map[string]any{"decision": decision, "severity": "P2"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	if err := store.CreateJobWithEvent(ctx, Job{
		ID: "review-alert", Agent: "audit", Type: "review", State: "running", Payload: payload(""),
	}, JobEvent{Kind: "running", Message: "started"}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddJobEvent(ctx, JobEvent{JobID: "review-alert", Kind: ReviewEvidenceInspectedEventKind, Message: `{"not_opened":["01-first.png"]}`}); err != nil {
		t.Fatal(err)
	}
	fact := subscribeReviewFact(t, store, "lane", "acme/widget", 47, "head-alert")
	if changed, err := store.TransitionJobStatePayloadWithEvent(ctx, "review-alert", "running", "succeeded",
		payload("changes_requested"), JobEvent{Kind: "succeeded", Message: "verdict"}); err != nil || !changed {
		t.Fatalf("transition changed=%v err=%v", changed, err)
	}
	got, err := store.GetAwaitedFact(ctx, fact.ID)
	if err != nil {
		t.Fatal(err)
	}
	const lead = "verdict approved (folded from changes_requested: P2 is below the blocking severity P1); reviewer never opened 1 pinned evidence file(s): 01-first.png; "
	if !strings.HasPrefix(got.ResolutionDetail, lead) {
		t.Fatalf("resolution = %q, want it to lead with %q", got.ResolutionDetail, lead)
	}
}

// TestSucceededReviewVerdictsFiltersCanonicalRows pins the pure read used by
// review-loop admission. It kills mutants that query payload-only repo/PR,
// include unfinished/non-review jobs, accept malformed results, or lose the
// deterministic updated_at DESC, id DESC ordering. The explicit timestamps
// below kill mutants that drop either ordering term.
func TestSucceededReviewVerdictsFiltersCanonicalRows(t *testing.T) {
	store := openAwaitedFactTestStore(t)
	ctx := context.Background()
	seed := func(id, agent, jobType, state, repo string, pr int, payload string) {
		t.Helper()
		if err := store.CreateJob(ctx, Job{ID: id, Agent: agent, Type: jobType, State: state, Payload: payload}); err != nil {
			t.Fatalf("CreateJob(%s): %v", id, err)
		}
		// Deliberately control the denormalized filter columns independently from
		// payload repo/PR so a payload-only query mutant cannot survive.
		if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET repo = ?, pull_request = ? WHERE id = ?`, repo, pr, id); err != nil {
			t.Fatalf("project job identity(%s): %v", id, err)
		}
	}

	seed("columns-win", "audit-columns", "review", "succeeded", "acme/widget", 52,
		awaitedReviewPayload(t, "other/payload", 999, "head-columns", "approved", "columns-win"))
	seed("valid-a", "audit-a", "review", "succeeded", "Acme/Widget", 52,
		awaitedReviewPayload(t, "Acme/Widget", 52, "HEAD-A", " APPROVED ", "valid-a"))
	seed("valid-z", "audit-z", "review", "succeeded", "acme/widget", 52,
		awaitedReviewPayload(t, "acme/widget", 52, "head-a", "changes_requested", "valid-z", " P1 "))
	seed("skipped-abstention", "audit-skipped", "review", "succeeded", "acme/widget", 52,
		awaitedReviewPayload(t, "acme/widget", 52, "head-a", "skipped", "skipped-abstention"))
	seed("wrong-pr", "audit", "review", "succeeded", "acme/widget", 53,
		awaitedReviewPayload(t, "acme/widget", 53, "head-a", "approved", "wrong-pr"))
	seed("wrong-repo", "audit", "review", "succeeded", "acme/other", 52,
		awaitedReviewPayload(t, "acme/widget", 52, "head-a", "approved", "wrong-repo"))
	seed("running", "audit", "review", "running", "acme/widget", 52,
		awaitedReviewPayload(t, "acme/widget", 52, "head-a", "approved", "running"))
	seed("implement", "audit", "implement", "succeeded", "acme/widget", 52,
		awaitedReviewPayload(t, "acme/widget", 52, "head-a", "approved", "implement"))
	seed("malformed", "audit", "review", "succeeded", "acme/widget", 52, "{")
	seed("no-result", "audit", "review", "succeeded", "acme/widget", 52,
		`{"repo":"acme/widget","pull_request":52,"head_sha":"head-a"}`)

	// Make timestamp order conflict with id order: valid-a is newer despite its
	// lower-sorting id. Keep columns-win and valid-z tied so id DESC remains the
	// required deterministic tie-break (valid-z was inserted after columns-win).
	for _, fixture := range []struct {
		id        string
		updatedAt string
	}{
		{id: "valid-a", updatedAt: "2026-08-02 03:00:00"},
		{id: "columns-win", updatedAt: "2026-08-02 02:00:00"},
		{id: "valid-z", updatedAt: "2026-08-02 02:00:00"},
	} {
		if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET updated_at = ? WHERE id = ?`, fixture.updatedAt, fixture.id); err != nil {
			t.Fatalf("set updated_at for %s: %v", fixture.id, err)
		}
	}

	got, err := store.SucceededReviewVerdicts(ctx, " ACME/WIDGET ", 52)
	if err != nil {
		t.Fatalf("SucceededReviewVerdicts: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("verdicts = %+v, want exactly the three rows selected by denormalized repo/PR", got)
	}
	if got[0].JobID != "valid-a" || got[0].Agent != "audit-a" || got[0].HeadSHA != "head-a" || got[0].Decision != "approved" || got[0].Severity != "" {
		t.Fatalf("newest verdict = %+v", got[0])
	}
	if got[1].JobID != "valid-z" || got[1].HeadSHA != "head-a" || got[1].Decision != "changes_requested" || got[1].Severity != "P1" {
		t.Fatalf("equal-timestamp id-desc verdict = %+v", got[1])
	}
	if got[2].JobID != "columns-win" || got[2].HeadSHA != "head-columns" || got[2].Decision != "approved" {
		t.Fatalf("denormalized-column verdict = %+v", got[2])
	}
}
