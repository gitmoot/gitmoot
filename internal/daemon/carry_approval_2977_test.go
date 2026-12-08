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
// the carry on an opted-in repository and nothing on any other. The approval
// carries only when it settled against the pull request's current base: one
// reviewed while it targeted another branch, or with no base recorded, needs
// its own review (#2979).
func TestPollOnceCarriesApprovalOnAnObservedBaseMergeHead(t *testing.T) {
	for _, tc := range []struct {
		name         string
		optedIn      bool
		reviewedBase string
		wantHead     []string
	}{
		{name: "opted in", optedIn: true, reviewedBase: "main", wantHead: []string{"head-two"}},
		{name: "not opted in", optedIn: false, reviewedBase: "main"},
		{name: "reviewed against another base", optedIn: true, reviewedBase: "release"},
		{name: "no base recorded", optedIn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := testStore(t)
			repo := github.Repository{Owner: "gitmoot", Name: "gitmoot"}
			seedReviewJob(t, store, repo.FullName(), "prior-review", "head-one", workflow.JobSucceeded, &workflow.AgentResult{
				Decision: "approved", Summary: "looks right", Evidence: workflow.EvidenceExecuted, TestsRun: []string{"go test ./..."},
			})
			if tc.reviewedBase != "" {
				if err := store.AddJobEvent(ctx, db.JobEvent{JobID: "prior-review", Kind: workflow.ReviewBaseEventKind,
					Message: workflow.ReviewBaseEventMessage(tc.reviewedBase)}); err != nil {
					t.Fatal(err)
				}
			}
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
				PostReviewLevel: func(_ context.Context, _ string, _ int, head string, _ string) bool {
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
