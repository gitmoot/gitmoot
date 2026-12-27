package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func runAccessCLI(t *testing.T, wantCode int, args ...string) (stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := Run(args, &out, &errOut); code != wantCode {
		t.Fatalf("%v: exit = %d, want %d, stderr = %s", args, code, wantCode, errOut.String())
	}
	return out.String(), errOut.String()
}

func subscribeAccessReviewer(t *testing.T, home string, extra ...string) string {
	t.Helper()
	out, _ := runAccessCLI(t, 0, append([]string{"reviewer", "subscribe", "audit", "--home", home,
		"--runtime", "omp", "--session", "550e8400-e29b-41d4-a716-446655440001", "--role", "reviewer", "--capability", "ask"}, extra...)...)
	return out
}

// #1777: refreshing a reviewer without --repo once took away every repo it was
// allowed on. Only deny and remove take access away.
func TestSubscribeAgainKeepsRepoAccess(t *testing.T) {
	home := t.TempDir()
	list := func() string {
		out, _ := runAccessCLI(t, 0, "reviewer", "list", "--home", home)
		return out
	}
	if out := subscribeAccessReviewer(t, home); !strings.Contains(out, "with no repo access") {
		t.Fatalf("new reviewer without --repo: %q", out)
	}
	subscribeAccessReviewer(t, home, "--repo", "owner/one", "--repo", "owner/two")
	if out := subscribeAccessReviewer(t, home); !strings.Contains(out, "for owner/one,owner/two") {
		t.Errorf("subscribe without --repo printed %q, want the repos that stay allowed", out)
	}
	if out := list(); !strings.Contains(out, "owner/one,owner/two") {
		t.Fatalf("after subscribe without --repo: %q", out)
	}
	store := openCLIJobStore(t, home)
	agent, err := store.GetAgent(t.Context(), "audit")
	if err != nil || agent.RepoScope != "owner/one" {
		t.Fatalf("repo scope = %q, err = %v, want it kept", agent.RepoScope, err)
	}
	store.Close()

	runAccessCLI(t, 0, "reviewer", "deny", "audit", "--repo", "owner/one", "--home", home)
	subscribeAccessReviewer(t, home)
	if out := list(); strings.Contains(out, "owner/one") || !strings.Contains(out, "owner/two") {
		t.Fatalf("after deny and subscribe: %q", out)
	}
	runAccessCLI(t, 0, "reviewer", "remove", "audit", "--home", home)
	if out := subscribeAccessReviewer(t, home); !strings.Contains(out, "with no repo access") {
		t.Fatalf("a removed reviewer came back with its old access: %q", out)
	}
}

// #3391: a failed lookup of the last successful run is not "never ran here".
func TestRefusalNamesAFailedLookup(t *testing.T) {
	store := daemonWorkerStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got := refusedAgentAccess(ctx, store, "audit", "owner/repo").Error()
	if want := `reviewer "audit" is not allowed on "owner/repo" (not recorded: context canceled)`; got != want {
		t.Fatalf("refusal = %q, want %q", got, want)
	}
}

// #1777: a refusal comes before any run exists. If the reviewer worked on the
// repo before, the refusal is recorded on its last successful run there.
func TestRefusedDispatchOfAFormerlyAllowedAgentIsRecorded(t *testing.T) {
	home := t.TempDir()
	t.Chdir(readonlyWorktreeGitCheckout(t, "owner/repo"))
	subscribeAccessReviewer(t, home, "--repo", "owner/other")
	store := openCLIJobStore(t, home)
	job := func(id, agent, repo, state string) {
		mustCreateJob(t, store, db.Job{ID: id, Agent: agent, Type: "ask", State: state, Repo: repo,
			Payload: mustJSON(t, workflow.JobPayload{Repo: repo})}, "", "")
	}
	job("elsewhere", "audit", "owner/other", "succeeded")
	job("failed-here", "audit", "owner/repo", "failed")
	job("someone-else", "other", "owner/repo", "succeeded")
	ask := func() string {
		_, stderr := runAccessCLI(t, 1, "ask", "audit", "hello", "--home", home, "--repo", "owner/repo")
		if !strings.Contains(stderr, `reviewer "audit" is not allowed on "owner/repo"`) {
			t.Fatalf("stderr = %q", stderr)
		}
		return stderr
	}
	recorded := func(id string) bool {
		events, err := store.ListJobEvents(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return hasCLIJobEvent(events, agentAccessRefusedEventKind)
	}

	if stderr := ask(); strings.Contains(stderr, "but was before") {
		t.Fatalf("a reviewer that never succeeded here was called formerly allowed: %q", stderr)
	}
	job("worked-here", "audit", "owner/repo", "succeeded")
	if stderr := ask(); !strings.Contains(stderr, "last successful run worked-here") ||
		!strings.Contains(stderr, "gitmoot reviewer allow audit --repo owner/repo") {
		t.Fatalf("stderr = %q", stderr)
	}
	if !recorded("worked-here") {
		t.Fatal("the refusal left no record")
	}
	for _, id := range []string{"elsewhere", "failed-here", "someone-else"} {
		if recorded(id) {
			t.Fatalf("the refusal was recorded on %s", id)
		}
	}
}
