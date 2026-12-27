package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/hub"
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
	seedEmptyStore(t, home)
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
			seedEmptyStore(t, home)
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
	// A tested approval recorded in the hub's store opens the client gate (#3008).
	const head = "0123456789abcdef0123456789abcdef01234567"
	encoded, err := json.Marshal(workflow.JobPayload{
		Repo: "gitmoot/gitmoot", PullRequest: 7, HeadSHA: head,
		Result: &workflow.AgentResult{Decision: "approved", TestsRun: []string{"go test ./internal/cli/"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := withStore(hubHome, func(store *db.Store) error {
		return store.CreateJob(context.Background(), db.Job{ID: "hub-review-tested", Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded), Payload: string(encoded)})
	}); err != nil {
		t.Fatal(err)
	}
	code, _, diag = runCLI(t, "review", "level", "--home", clientHome, "--repo", "gitmoot/gitmoot", "--pr", "7", "--gate")
	if code != 0 {
		t.Fatalf("client --gate after hub-side approval: exit %d, want 0: %s", code, diag)
	}
}

// TestReviewLevelGateFailsClosedWhenOlderHubOmitsGate3008: an older hub that
// returns a decision without a gate object must fail closed on --gate.
func TestReviewLevelGateFailsClosedWhenOlderHubOmitsGate3008(t *testing.T) {
	t.Setenv("GITMOOT_ORG_ROLE", "")
	hubHome := messageTestHome(t)
	certs := filepath.Join(t.TempDir(), "certs")
	if code, _, diag := hubCLI(t, hubHome, "machine", "add", "mac", "--role", "gitmoot", "--out", certs); code != 0 {
		t.Fatalf("machine add exit=%d: %s", code, diag)
	}
	authority, err := hub.LoadOrCreateAuthority(hub.Dir(config.PathsForHome(hubHome).Home))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server, err := hub.Serve(listener, authority, []string{"127.0.0.1"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"decision":{"level":"level3_required","head_sha":"0123456789abcdef0123456789abcdef01234567","reason":"gitmoot/gitmoot always requires review"}}`))
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	clientHome := t.TempDir()
	paths := config.PathsForHome(clientHome)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("[client]\nhub = %q\ncerts = %q\nname = \"mac\"\n", "https://"+listener.Addr().String(), certs)
	if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, diag := runCLI(t, "review", "level", "--home", clientHome, "--repo", "gitmoot/gitmoot", "--pr", "7", "--gate")
	if code != 1 || !strings.Contains(out, "level: level3_required") || !strings.Contains(diag, "gate") {
		t.Fatalf("older hub without gate: exit %d out %q diag %q, want 1 with L3 decision and gate refusal", code, out, diag)
	}
}
