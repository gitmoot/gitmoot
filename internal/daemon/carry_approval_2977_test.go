package daemon

import (
	"context"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #2977 / #2982: the approval carry runs where a base merge is actually seen,
// the PR watcher observing a new head. A poll that sees PR #7 move from an
// approved head-one to head-two, which only merged the base branch in, records
// the carry on an opted-in repository and nothing on any other, nor on a pull
// request that was ever retargeted (#2979).
func TestPollOnceCarriesApprovalOnAnObservedBaseMergeHead(t *testing.T) {
	for _, tc := range []struct {
		name       string
		optedIn    bool
		retargeted bool
		wantHead   []string
	}{
		{name: "opted in", optedIn: true, wantHead: []string{"head-two"}},
		{name: "not opted in", optedIn: false},
		{name: "retargeted", optedIn: true, retargeted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := testStore(t)
			repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
			seedReviewJob(t, store, repo.FullName(), "prior-review", "head-one", workflow.JobSucceeded, &workflow.AgentResult{
				Decision: "approved", Summary: "looks right", Evidence: workflow.EvidenceExecuted, TestsRun: []string{"go test ./..."},
			})
			if err := store.UpsertPullRequest(ctx, db.PullRequest{RepoFullName: repo.FullName(), Number: 7,
				HeadBranch: "task-7", BaseBranch: "main", HeadSHA: "head-one", State: "open"}); err != nil {
				t.Fatal(err)
			}
			pull := reviewPull("head-two")
			client := &fakeGitHub{pulls: []github.PullRequest{pull}, comments: map[int64][]github.IssueComment{7: {}}}
			var posted []string
			engine := workflow.Engine{
				Store: store,
				ReviewChangedFiles: func(_ context.Context, _ string, _ int, _ string, prev, head string) (workflow.ReviewScopeDiff, error) {
					if prev == "head-one" && head == "head-two" {
						return workflow.ReviewScopeDiff{MergeBase: "mb-two", BaseMoved: true, OwnFiles: []string{"own/y.go"}, ModesProven: true}, nil
					}
					return workflow.ReviewScopeDiff{}, workflow.ReviewScopeUnavailableError{Reason: "not ancestor"}
				},
				CarryApprovalAllowed: func(string) bool { return tc.optedIn },
				CarriedStatus:        workflow.NewCarriedStatusMemo(),
				PullRequestRetargeted: func(context.Context, string, int) (bool, error) {
					return tc.retargeted, nil
				},
				PostReviewLevel: func(_ context.Context, _ string, _ int, head string, _ string, _ workflow.ReviewLevelPostCause) bool {
					posted = append(posted, head)
					return true
				},
			}
			daemon := Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}
			// Three polls: the first observes the new head; the later ones must
			// neither record nor post again.
			for poll := 0; poll < 3; poll++ {
				if err := daemon.PollOnce(ctx); err != nil {
					t.Fatalf("PollOnce %d: %v", poll, err)
				}
			}
			events, err := store.ListJobEvents(ctx, "prior-review")
			if err != nil {
				t.Fatal(err)
			}
			records := 0
			for _, event := range events {
				if event.Kind == workflow.ApprovalCarriedEventKind {
					records++
				}
			}
			if records != len(tc.wantHead) {
				t.Fatalf("%s events = %d, want %d", workflow.ApprovalCarriedEventKind, records, len(tc.wantHead))
			}
			if len(posted) != len(tc.wantHead) {
				t.Fatalf("review-level posts = %v, want %v once across three polls", posted, tc.wantHead)
			}
			for i, head := range tc.wantHead {
				if posted[i] != head {
					t.Fatalf("review-level posted at %s, want %s", posted[i], head)
				}
			}
		})
	}
}

// #3158: a poll retries a failed review-level post at the pull request's
// current head, whether the head branch is in the repository or in a fork.
func TestPollOnceRetriesAFailedReviewLevelPost3158(t *testing.T) {
	for _, headRepo := range []string{"gitmoot/gitmoot", "fork/gitmoot"} {
		ctx := context.Background()
		store := testStore(t)
		repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
		seedReviewJob(t, store, repo.FullName(), "old-review", "head-one", workflow.JobSucceeded, nil)
		seedReviewJob(t, store, repo.FullName(), "review", "head-two", workflow.JobSucceeded, nil)
		for _, id := range []string{"old-review", "review"} {
			if err := store.RecordReviewLevelStatus(ctx, id, "HTTP 502"); err != nil {
				t.Fatal(err)
			}
		}
		pull := reviewPull("head-two")
		pull.HeadRepoFullName = headRepo
		client := &fakeGitHub{pulls: []github.PullRequest{pull}, comments: map[int64][]github.IssueComment{7: {}}}
		var retried []string
		engine := workflow.Engine{Store: store, PostReviewLevel: func(_ context.Context, _ string, _ int, head, jobID string, cause workflow.ReviewLevelPostCause) bool {
			if cause != workflow.ReviewLevelRetried {
				t.Errorf("%s: cause = %d, want ReviewLevelRetried", headRepo, cause)
			}
			retried = append(retried, head+" "+jobID)
			return true
		}}
		if err := (Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}).PollOnce(ctx); err != nil {
			t.Fatalf("%s: PollOnce: %v", headRepo, err)
		}
		if len(retried) != 1 || retried[0] != "head-two review" {
			t.Fatalf("%s: retried %v; want the current head's review once", headRepo, retried)
		}
	}
}

func TestPollOnceRetriesReviewLevelBeforeEvaluatingMergeGate(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
	if err := store.UpsertTask(ctx, db.Task{
		ID:           "task-7",
		Title:        "Ready PR",
		State:        string(workflow.TaskReadyToMerge),
		RepoFullName: repo.FullName(),
		Branch:       "task-7",
	}); err != nil {
		t.Fatal(err)
	}
	seedReviewJob(t, store, repo.FullName(), "review", "head-two", workflow.JobSucceeded, nil)
	if err := store.RecordReviewLevelStatus(ctx, "review", "HTTP 502"); err != nil {
		t.Fatal(err)
	}
	pull := reviewPull("head-two")
	client := &fakeGitHub{pulls: []github.PullRequest{pull}, comments: map[int64][]github.IssueComment{7: {}}}
	var order []string
	engine := workflow.Engine{
		Store: store,
		PostReviewLevel: func(_ context.Context, _ string, _ int, _ string, _ string, _ workflow.ReviewLevelPostCause) bool {
			order = append(order, "retry")
			return true
		},
		MergeGate: &fakeWorkflowMergeGate{
			decision: workflow.MergeDecision{Ready: true},
			onEvaluate: func(workflow.MergeRequest) {
				order = append(order, "gate")
			},
		},
	}
	if err := (Daemon{Repo: repo, Store: store, GitHub: client, Workflow: &engine}).PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(order) != 2 || order[0] != "retry" || order[1] != "gate" {
		t.Fatalf("order = %v; want [retry gate]", order)
	}
}
