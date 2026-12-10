package github

import (
	"context"
	"testing"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

// A caller that has just read the state it replaces posts with no second read
// (#3159 review): settling a closed pull request reads the combined status
// once, not once more per write.
func TestCreateCommitStatusUnconditionalPostsWithoutARead3159(t *testing.T) {
	resetConditionalState()
	input := CommitStatusInput{Repo: Repository{Owner: "o", Name: "r"}, SHA: "abc", State: "success", Context: "gitmoot/review-level", Description: "pull request merged", Unconditional: true}
	runner := &fakeRunner{results: []subprocess.Result{{Stdout: `{"id":9,"state":"success","context":"gitmoot/review-level"}`}}}
	status, err := (&GhClient{Runner: runner}).CreateCommitStatus(context.Background(), input)
	if err != nil || status.ID != 9 {
		t.Fatalf("CreateCommitStatus = %+v, %v; want the posted status 9", status, err)
	}
	if len(runner.calls) != 1 || runner.calls[0][2] != "repos/o/r/statuses/abc" {
		t.Fatalf("calls = %v, want only the post", runner.calls)
	}
}

// The status list is every status on the commit, newest first, with its ID.
func TestListCommitStatusesReadsEveryStatusOfTheCommit3159(t *testing.T) {
	resetConditionalState()
	runner := &fakeRunner{results: []subprocess.Result{ok200(`W/"l1"`, `[{"id":3,"context":"gitmoot/review-level","state":"failure"},{"id":2,"context":"gitmoot/review-level","state":"success"}]`)}}
	statuses, err := (&GhClient{Runner: runner}).ListCommitStatuses(context.Background(), Repository{Owner: "o", Name: "r"}, "abc")
	if err != nil || len(statuses) != 2 || statuses[0].ID != 3 || statuses[1].State != "success" {
		t.Fatalf("ListCommitStatuses = %+v, %v; want both statuses, newest first", statuses, err)
	}
	runner.wantArgs(t, 0, "api", "-i", "repos/o/r/commits/abc/statuses?per_page=100")
}
