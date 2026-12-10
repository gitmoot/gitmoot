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
