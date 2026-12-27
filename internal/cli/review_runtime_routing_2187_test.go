package cli

import (
	"context"
	"testing"

	"github.com/gitmoot/gitmoot/internal/runtime"
)

// #2187. `gitmoot review request` exists so a requester names a pull request
// and decides nothing else: the router picks the reviewer, the runtime and the
// model. A reviewer it picked runs on omp with the configured pool's model.
func TestReviewRequestPutsARouterPickedReviewerOnOmpWithThePoolModel(t *testing.T) {
	for _, registered := range []string{runtime.OmpRuntime, runtime.ShellRuntime} {
		t.Run(registered, func(t *testing.T) {
			home, store, head := reviewRouterHome(t)
			seedDaemonWorkerAgentWithPolicy(t, store, "opus-reviewer", registered, "true", []string{"review", "ask"}, "owner/repo", runtime.AutonomyPolicyReadOnly)

			output, failure := runReviewRequestJSON(t, "--repo", "owner/repo", "--pr", "12", "--head", head,
				"--branch", "feature/review", "--role", "joltra", "--home", home, "--json")
			if failure != "" {
				t.Fatal(failure)
			}
			if got := dispatchedRuntime(t, store, output.JobID, "the agent's own"); got != runtime.OmpRuntime {
				t.Fatalf("runtime = %q, want the router's omp pin", got)
			}
			// reviewRouterHome configures the pool sentinel/router-*, so the
			// built-in default pool cannot pass here (#2188).
			if model := dispatchedReviewPayload(t, store, output.JobID).Model; model != "sentinel/router-a" {
				t.Fatalf("omp review model = %q, want the configured pool head", model)
			}
		})
	}
}

// A shell reviewer's runtime ref is a COMMAND, so a reviewer the caller named
// keeps its own runtime on both verbs: omp would run a model instead of the
// script. The omp pool's model must not come along either; off omp such a
// review would die at delivery (#2189).
func TestANamedShellReviewerKeepsItsScriptOnBothVerbs(t *testing.T) {
	home, store, head := reviewRouterHome(t)
	seedDaemonWorkerAgentWithPolicy(t, store, "script-reviewer", runtime.ShellRuntime, "true", []string{"review"}, "owner/repo", runtime.AutonomyPolicyReadOnly)

	routed, failure := runReviewRequestJSON(t, "--repo", "owner/repo", "--pr", "12", "--head", head,
		"--branch", "feature/review", "--role", "joltra", "--home", home,
		"--reviewer", "script-reviewer", "--json")
	if failure != "" {
		t.Fatalf("review request: %s", failure)
	}
	direct, err := dispatchLocalAgentJob(context.Background(), store, localAgentDispatchRequest{
		RepoFlag: "owner/repo", Agent: "script-reviewer", Action: "review",
		Instructions: "review this", Background: true, Home: home,
		PullRequest: 14, HeadSHA: head, Branch: "feature/review",
		ActingOrgRole: "joltra",
	})
	if err != nil {
		t.Fatalf("agent review: %v", err)
	}
	for verb, id := range map[string]string{"review request": routed.JobID, "agent review": direct.JobID} {
		if got := dispatchedRuntime(t, store, id, runtime.ShellRuntime); got != runtime.ShellRuntime {
			t.Fatalf("%s runtime = %q, want the script agent's own %q", verb, got, runtime.ShellRuntime)
		}
		if model := dispatchedReviewPayload(t, store, id).Model; model != "" {
			t.Fatalf("%s carries model %q from the omp pool", verb, model)
		}
	}
}
