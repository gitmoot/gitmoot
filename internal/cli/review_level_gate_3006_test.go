package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// TestReviewLevelGateHoldsAnUnapprovedL3Head3006: `review level --gate` is the
// command a seat chains a merge on. A level 3 head with no approval, or only an
// untested one, must exit non-zero; a tested approval at that head opens it.
// Without --gate the exit stays 0 at every level.
func TestReviewLevelGateHoldsAnUnapprovedL3Head3006(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
	stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
	home := t.TempDir()
	run := func(args ...string) (int, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := Run(append([]string{"review", "level", "--home", home, "--repo", "gitmoot/gitmoot", "--pr", "7"}, args...), &stdout, &stderr)
		return code, stderr.String()
	}
	if code, stderr := run(); code != 0 {
		t.Fatalf("without --gate: exit %d, want 0: %s", code, stderr)
	}
	if code, stderr := run("--gate"); code != 1 || !strings.Contains(stderr, "gate closed") || !strings.Contains(stderr, head) {
		t.Fatalf("unreviewed L3 head: exit %d stderr %q, want 1 naming the closed gate and head", code, stderr)
	}
	addReview := func(id string, tests []string) {
		t.Helper()
		payload := workflow.JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 7, HeadSHA: head,
			Result: &workflow.AgentResult{Decision: "approved", TestsRun: tests}}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := withStore(home, func(store *db.Store) error {
			return store.CreateJob(context.Background(), db.Job{ID: id, Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Payload: string(encoded)})
		}); err != nil {
			t.Fatal(err)
		}
	}
	addReview("review-untested", nil)
	if code, stderr := run("--gate", "--json"); code != 1 || !strings.Contains(stderr, "tests_run is empty") {
		t.Fatalf("untested approval: exit %d stderr %q, want 1 naming the empty tests_run", code, stderr)
	}
	addReview("review-tested", []string{"go test ./internal/cli/"})
	if code, stderr := run("--gate"); code != 0 {
		t.Fatalf("tested approval at the head: exit %d, want 0: %s", code, stderr)
	}
}

// TestReviewLevelGatePassesLevelsThatMergeBeforeReview3006: levels 1 and 2
// never hold a merge, so --gate exits 0 for them with no review at all.
func TestReviewLevelGatePassesLevelsThatMergeBeforeReview3006(t *testing.T) {
	for _, level := range []string{"level1_no_review", "level2_background"} {
		t.Run(level, func(t *testing.T) {
			gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
			stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
			home := t.TempDir()
			config := filepath.Join(home, ".gitmoot", "config.toml")
			if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(config, []byte("[repos.\"o/r\".review]\nlevel = \""+level+"\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			if code := Run([]string{"review", "level", "--home", home, "--repo", "o/r", "--pr", "7", "--gate"}, &stdout, &stderr); code != 0 {
				t.Fatalf("exit %d, want 0: %s", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), "level: "+level) {
				t.Fatalf("stdout = %q, want level %s", stdout.String(), level)
			}
		})
	}
}

// TestReviewLevelGateThroughTheHub3006: on a client home the decision and the
// gate come from the hub, whose store holds the reviews, so an unapproved
// level 3 head held on the hub also closes the gate on the client.
func TestReviewLevelGateThroughTheHub3006(t *testing.T) {
	t.Setenv("GITMOOT_ORG_ROLE", "")
	gh := &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "README.md", Patch: "+typo"}}}
	stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
	hubHome := messageTestHome(t)
	clientHome, _ := clientTestHome(t, hubHome, "mac", "gitmoot", "")
	code, out, diag := runCLI(t, "review", "level", "--home", clientHome, "--repo", "gitmoot/gitmoot", "--pr", "7", "--gate")
	if code != 1 || !strings.Contains(out, "level: level3_required") || !strings.Contains(diag, "gate closed") {
		t.Fatalf("client --gate on an unapproved L3 head: exit %d out %q diag %q, want 1", code, out, diag)
	}
	code, _, diag = runCLI(t, "review", "level", "--home", clientHome, "--repo", "gitmoot/gitmoot", "--pr", "7")
	if code != 0 {
		t.Fatalf("client without --gate: exit %d, want 0: %s", code, diag)
	}
}
