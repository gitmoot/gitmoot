package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// TestReviewLevelStatusHoldsAnL3HeadUntilATestedApproval2908 walks check #5's
// sequence through the real entry points: `review level` posts pending at an
// unreviewed level-3 head; a settled, tested approval at that head turns it to
// success through the daemon's result path; and a review at a pushed head,
// where no level was decided, posts nothing, so that head stays unmarked.
func TestReviewLevelStatusHoldsAnL3HeadUntilATestedApproval2908(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	const pushed = "fedcba9876543210fedcba9876543210fedcba98"
	ctx := context.Background()
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
	stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
	home := t.TempDir()

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"review", "level", "--home", home, "--repo", "gitmoot/gitmoot", "--pr", "7"}, &stdout, &stderr); code != 0 {
		t.Fatalf("review level exit %d: %s", code, stderr.String())
	}
	if len(gh.statuses) != 1 || gh.statuses[0].State != "pending" || gh.statuses[0].SHA != head ||
		!strings.HasPrefix(gh.statuses[0].Description, "L3 review before merge") {
		t.Fatalf("unreviewed L3 head: statuses = %+v, want one pending status at %s", gh.statuses, head)
	}

	settle := func(store *db.Store, id, at string, tests []string) {
		t.Helper()
		payload := workflow.JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 7, HeadSHA: at,
			Result: &workflow.AgentResult{Decision: "approved", TestsRun: tests}}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		job := db.Job{ID: id, Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Payload: string(encoded)}
		if err := store.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		// The result path every settle site calls, with no commenter: comment
		// delivery guards must not stop the status refresh.
		if err := (jobWorker{Store: store, ConfigHome: home}).postJobResultComment(ctx, id, runtime.Agent{}, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := withStore(home, func(store *db.Store) error {
		settle(store, "review-untested", head, nil)
		if last := gh.statuses[len(gh.statuses)-1]; last.State != "pending" || !strings.Contains(last.Description, "tests_run is empty") {
			t.Fatalf("an untested approval: last status = %+v, want pending naming the empty tests_run", last)
		}
		settle(store, "review-tested", head, []string{"go test ./internal/cli/"})
		if last := gh.statuses[len(gh.statuses)-1]; last.State != "success" || last.SHA != head {
			t.Fatalf("a tested approval: last status = %+v, want success at %s", last, head)
		}
		posted := len(gh.statuses)
		settle(store, "review-pushed", pushed, []string{"go test ./internal/cli/"})
		if len(gh.statuses) != posted {
			t.Fatalf("a review at a head with no level decision posted %+v", gh.statuses[posted:])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
