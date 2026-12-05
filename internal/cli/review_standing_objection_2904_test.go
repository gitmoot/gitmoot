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
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func addUnrelatedMainMerge(t *testing.T, checkout string) string {
	t.Helper()
	writeFile(t, filepath.Join(checkout, "unrelated-base.txt"), "another PR landed on main\n")
	runGit(t, checkout, "add", "unrelated-base.txt")
	runGit(t, checkout, "commit", "-m", "another PR lands on main")
	runGit(t, checkout, "update-ref", "refs/remotes/origin/main", readonlyWorktreeHead(t, checkout))
	runGit(t, checkout, "switch", "feature/review")
	runGit(t, checkout, "merge", "--no-edit", "main")
	mergedHead := readonlyWorktreeHead(t, checkout)
	runGit(t, checkout, "switch", "main")
	return mergedHead
}

func saveBlockingChangesRequested(t *testing.T, store *db.Store, jobID, severity string, findings []json.RawMessage) {
	t.Helper()
	ctx := context.Background()
	payload, err := workflow.ParseJobPayload(mustGetJob(t, store, jobID).Payload)
	if err != nil {
		t.Fatal(err)
	}
	payload.Result = &workflow.AgentResult{
		Decision: "changes_requested",
		Severity: severity,
		Summary:  "blocking findings remain open",
		Findings: findings,
		TestsRun: []string{"go test ./..."},
		Evidence: workflow.EvidenceExecuted,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.TransitionJobStatePayloadWithEvent(ctx, jobID, string(workflow.JobQueued), string(workflow.JobSucceeded), string(encoded), db.JobEvent{JobID: jobID, Kind: "succeeded", Message: "job succeeded"}); err != nil {
		t.Fatal(err)
	}
}

func runReviewRequestRawJSON(t *testing.T, args ...string) (map[string]any, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runReviewRequest(args, &stdout, &stderr)
	if code != 0 {
		return nil, stderr.String()
	}
	var out map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode review request json: %v\nraw=%s", err, stdout.String())
	}
	return out, ""
}

// #2904: when a PR only merged main in and its latest effective verdict is a
// blocking changes_requested with open blocking findings in the PR's own
// untouched diff, `review request` skips spawning a new review, takes no claim
// at the new head, reports the standing verdict and findings, and wakes the
// requester immediately via awaited_facts. `--full` forces a fresh review.
func TestReviewRequestSkipsBaseMergeWhenBlockingChangesRequestedStands(t *testing.T) {
	home, store, checkout, _, secondHead := deltaReviewFixture(t)
	mergedHead := addUnrelatedMainMerge(t, checkout)
	ctx := context.Background()

	first, failure := runReviewRequestJSON(t, append(deltaReviewBase(home, secondHead), "--role", "joltra")...)
	if failure != "" {
		t.Fatal(failure)
	}
	saveBlockingChangesRequested(t, store, first.JobID, "P1", []json.RawMessage{
		json.RawMessage(`{"severity":"P1","state":"open","file":"review.txt","line":1,"title":"missing validation on review.txt"}`),
	})
	jobsBefore := countReviewJobs(t, store)

	// Routine request with --message (the real fleet invocation shape).
	standing, failure := runReviewRequestRawJSON(t, append(deltaReviewBase(home, mergedHead), "--role", "owner", "--message", "re-review after merging main")...)
	if failure != "" {
		t.Fatal(failure)
	}
	if standing["state"] != reviewRequestVerdictExists || standing["verdict"] != "changes_requested" || standing["run_id"] != first.JobID {
		t.Fatalf("standing response = %+v, want verdict_exists changes_requested referencing %s", standing, first.JobID)
	}
	if standing["standing_objection_head"] != secondHead {
		t.Fatalf("standing_objection_head = %v, want %q", standing["standing_objection_head"], secondHead)
	}
	findings, _ := standing["standing_findings"].([]any)
	if len(findings) != 1 || !strings.Contains(findings[0].(string), "missing validation on review.txt") {
		t.Fatalf("standing_findings = %v, want the open P1 finding", findings)
	}
	if got := countReviewJobs(t, store); got != jobsBefore {
		t.Fatalf("review jobs = %d, want %d (no new review job should be enqueued)", got, jobsBefore)
	}
	mergedClaimKey, err := db.ReviewRequestSubjectKey("owner/repo", 12, mergedHead, db.DefaultReviewPurpose)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetReviewRequest(ctx, mergedClaimKey); err == nil {
		t.Fatalf("unexpected review_requests claim taken at %s", mergedHead)
	}
	factID := int64(standing["awaited_fact_id"].(float64))
	fact, err := store.GetAwaitedFact(ctx, factID)
	if err != nil {
		t.Fatal(err)
	}
	if fact.State != db.AwaitedFactStateSatisfied {
		t.Fatalf("requester awaited fact state = %q, want %q so the requester wakes immediately", fact.State, db.AwaitedFactStateSatisfied)
	}
	if !strings.Contains(fact.ResolutionDetail, first.JobID) || !strings.Contains(fact.ResolutionDetail, "changes_requested") {
		t.Fatalf("awaited fact resolution = %q, want prior job %s changes_requested", fact.ResolutionDetail, first.JobID)
	}

	// Explicit --full override bypasses the standing-objection skip and dispatches a full review.
	forced, failure := runReviewRequestRawJSON(t, append(deltaReviewBase(home, mergedHead), "--role", "owner", "--full")...)
	if failure != "" {
		t.Fatal(failure)
	}
	if forced["state"] != reviewRequestDispatched || forced["run_id"] == first.JobID || forced["standing_objection_head"] != nil {
		t.Fatalf("--full response = %+v, want a newly dispatched review", forced)
	}
}

// #2904 fail-closed: when repository [review] blocking_severity folds a P2
// changes_requested to approved-with-notes, the verdict is not blocking and a
// base-merge-only head still runs a normal review. (Guard test.)
func TestReviewRequestBaseMergeGuardFailsClosedOnFoldedApprovedWithNotes(t *testing.T) {
	home, store, checkout, _, secondHead := deltaReviewFixture(t)
	mergedHead := addUnrelatedMainMerge(t, checkout)

	cfgPath := storeConfigFile(home)
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, cfgPath, string(raw)+"\n[review]\nblocking_severity = \"P1\"\n")

	first, failure := runReviewRequestJSON(t, append(deltaReviewBase(home, secondHead), "--role", "joltra")...)
	if failure != "" {
		t.Fatal(failure)
	}
	saveBlockingChangesRequested(t, store, first.JobID, "P2", []json.RawMessage{
		json.RawMessage(`{"severity":"P2","state":"open","file":"review.txt","line":1,"title":"nonblocking nit"}`),
	})

	next, failure := runReviewRequestRawJSON(t, append(deltaReviewBase(home, mergedHead), "--role", "owner")...)
	if failure != "" {
		t.Fatal(failure)
	}
	if next["state"] != reviewRequestDispatched || next["standing_objection_head"] != nil {
		t.Fatalf("folded approved-with-notes response = %+v, want normal dispatched review", next)
	}
}

// #2904 fail-closed: when main edits a line far above the PR's hunk in the same
// file cited by the sole open P1 finding, the base merge touched that file, so
// the guard fails closed and dispatches a normal review. (Guard test.)
func TestReviewRequestBaseMergeGuardFailsClosedWhenBaseTouchedFindingFile(t *testing.T) {
	home, store, checkout, _, _ := deltaReviewFixture(t)
	var lines strings.Builder
	for i := 1; i <= 12; i++ {
		lines.WriteString("line\n")
	}
	writeFile(t, filepath.Join(checkout, "shared.txt"), lines.String())
	runGit(t, checkout, "add", "shared.txt")
	runGit(t, checkout, "commit", "-m", "add shared.txt")
	runGit(t, checkout, "update-ref", "refs/remotes/origin/main", readonlyWorktreeHead(t, checkout))

	runGit(t, checkout, "switch", "feature/review")
	runGit(t, checkout, "merge", "--no-edit", "main")
	prContent := strings.Replace(lines.String(), "line\n", "pr-line-1\n", 1)
	writeFile(t, filepath.Join(checkout, "shared.txt"), prContent)
	runGit(t, checkout, "add", "shared.txt")
	runGit(t, checkout, "commit", "-m", "pr edits line 1")
	priorHead := readonlyWorktreeHead(t, checkout)

	runGit(t, checkout, "switch", "main")
	baseLines := strings.Split(strings.TrimSuffix(lines.String(), "\n"), "\n")
	baseLines[11] = "base-line-12"
	writeFile(t, filepath.Join(checkout, "shared.txt"), strings.Join(baseLines, "\n")+"\n")
	runGit(t, checkout, "add", "shared.txt")
	runGit(t, checkout, "commit", "-m", "main edits line 12 of shared.txt")
	runGit(t, checkout, "update-ref", "refs/remotes/origin/main", readonlyWorktreeHead(t, checkout))

	runGit(t, checkout, "switch", "feature/review")
	runGit(t, checkout, "merge", "--no-edit", "main")
	mergedHead := readonlyWorktreeHead(t, checkout)
	runGit(t, checkout, "switch", "main")

	first, failure := runReviewRequestJSON(t, append(deltaReviewBase(home, priorHead), "--role", "joltra")...)
	if failure != "" {
		t.Fatal(failure)
	}
	saveBlockingChangesRequested(t, store, first.JobID, "P1", []json.RawMessage{
		json.RawMessage(`{"severity":"P1","state":"open","file":"shared.txt","line":1,"title":"shared.txt bug"}`),
	})

	next, failure := runReviewRequestRawJSON(t, append(deltaReviewBase(home, mergedHead), "--role", "owner")...)
	if failure != "" {
		t.Fatal(failure)
	}
	if next["state"] != reviewRequestDispatched || next["standing_objection_head"] != nil {
		t.Fatalf("base-touched-finding-file response = %+v, want normal dispatched review", next)
	}
}

// #2904 fail-closed: repo-local diff.context=0 must not hide a base edit
// inside -U3 context of the PR's hunk (DiffPatches pins -U3). Without -U3 this
// falls back to full (empty baseline) instead of keeping ctx.txt in delta scope.
func TestReviewRequestBaseMergeGuardFailsClosedOnRepositoryDiffContextZero(t *testing.T) {
	home, store, checkout, _, _ := deltaReviewFixture(t)
	writeFile(t, filepath.Join(checkout, "ctx.txt"), "line1\nline2\nline3\nline4\nline5\n")
	runGit(t, checkout, "add", "ctx.txt")
	runGit(t, checkout, "commit", "-m", "add ctx.txt")
	runGit(t, checkout, "update-ref", "refs/remotes/origin/main", readonlyWorktreeHead(t, checkout))

	runGit(t, checkout, "switch", "feature/review")
	runGit(t, checkout, "merge", "--no-edit", "main")
	writeFile(t, filepath.Join(checkout, "ctx.txt"), "line1\nline2\nline3-pr\nline4\nline5\n")
	runGit(t, checkout, "add", "ctx.txt")
	runGit(t, checkout, "commit", "-m", "pr edits line 3")
	priorHead := readonlyWorktreeHead(t, checkout)

	runGit(t, checkout, "switch", "main")
	writeFile(t, filepath.Join(checkout, "ctx.txt"), "line1-base\nline2\nline3\nline4\nline5\n")
	runGit(t, checkout, "add", "ctx.txt")
	runGit(t, checkout, "commit", "-m", "main edits line 1 inside U3 context")
	runGit(t, checkout, "update-ref", "refs/remotes/origin/main", readonlyWorktreeHead(t, checkout))

	runGit(t, checkout, "switch", "feature/review")
	runGit(t, checkout, "merge", "--no-edit", "main")
	mergedHead := readonlyWorktreeHead(t, checkout)
	runGit(t, checkout, "switch", "main")
	runGit(t, checkout, "config", "diff.context", "0")

	first, failure := runReviewRequestJSON(t, append(deltaReviewBase(home, priorHead), "--role", "joltra")...)
	if failure != "" {
		t.Fatal(failure)
	}
	saveBlockingChangesRequested(t, store, first.JobID, "P1", []json.RawMessage{
		json.RawMessage(`{"severity":"P1","state":"open","file":"ctx.txt","line":3,"title":"adjacent context issue"}`),
	})

	next, failure := runReviewRequestRawJSON(t, append(deltaReviewBase(home, mergedHead), "--role", "owner")...)
	if failure != "" {
		t.Fatal(failure)
	}
	if next["state"] != reviewRequestDispatched || next["standing_objection_head"] != nil {
		t.Fatalf("diff.context=0 adjacent-line merge = %+v, want dispatched review", next)
	}
	if next["baseline"] != priorHead {
		t.Fatalf("diff.context=0 baseline = %v, want %q (pinned -U3 must keep ctx.txt as a moved own change)", next["baseline"], priorHead)
	}
}

// #2904: direct foreground `agent review` skips running the reviewer runtime
// when a blocking changes_requested stands at a base-merge-only head, wakes the
// requester with the earlier verdict, and respects `--full` to force a fresh run.
func TestForegroundAgentReviewSkipsBaseMergeWhenBlockingChangesRequestedStands(t *testing.T) {
	home, store, checkout, _, secondHead := deltaReviewFixture(t)
	mergedHead := addUnrelatedMainMerge(t, checkout)
	ctx := context.Background()

	shellCmd := `printf '{"gitmoot_result":{"decision":"approved","summary":"forced full review ran","findings":[],"changes_made":[],"tests_run":["true"],"evidence":"executed"}}\n'`
	seedDaemonWorkerAgentWithPolicy(t, store, "fg-reviewer", runtime.ShellRuntime, shellCmd, []string{"review"}, "owner/repo", runtime.AutonomyPolicyReadOnly)

	first, failure := runReviewRequestJSON(t, append(deltaReviewBase(home, secondHead), "--role", "joltra")...)
	if failure != "" {
		t.Fatal(failure)
	}
	saveBlockingChangesRequested(t, store, first.JobID, "P1", []json.RawMessage{
		json.RawMessage(`{"severity":"P1","state":"open","file":"review.txt","line":1,"title":"blocking bug in review.txt"}`),
	})
	jobsBefore := countReviewJobs(t, store)

	var stdout, stderr bytes.Buffer
	code := runAgentReview([]string{
		"fg-reviewer", "re-review after main merge",
		"--foreground", "--repo", "owner/repo", "--pr", "12",
		"--head-sha", mergedHead, "--branch", "feature/review",
		"--org-role", "owner", "--home", home, "--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("foreground agent review exit = %d, stderr=%s", code, stderr.String())
	}
	if got := countReviewJobs(t, store); got != jobsBefore {
		t.Fatalf("review jobs = %d, want %d (no new review job should exist)", got, jobsBefore)
	}
	var out map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode foreground output: %v\nraw=%s", err, stdout.String())
	}
	if out["run_id"] != first.JobID || out["standing_objection_head"] != secondHead {
		t.Fatalf("foreground output = %+v, want prior job %s at head %s", out, first.JobID, secondHead)
	}
	findings, _ := out["standing_findings"].([]any)
	if len(findings) != 1 || !strings.Contains(findings[0].(string), "blocking bug in review.txt") {
		t.Fatalf("foreground standing_findings = %v, want open P1 finding", findings)
	}
	factID := int64(out["awaited_fact_id"].(float64))
	fact, err := store.GetAwaitedFact(ctx, factID)
	if err != nil {
		t.Fatalf("GetAwaitedFact(%d): %v", factID, err)
	}
	if fact.State != db.AwaitedFactStateSatisfied {
		t.Fatalf("foreground awaited fact state = %q, want %q", fact.State, db.AwaitedFactStateSatisfied)
	}

	// Explicit --full bypasses the standing-objection guard and executes the runtime.
	stdout.Reset()
	stderr.Reset()
	code = runAgentReview([]string{
		"fg-reviewer", "force full review",
		"--foreground", "--full", "--repo", "owner/repo", "--pr", "12",
		"--head-sha", mergedHead, "--branch", "feature/review",
		"--org-role", "owner", "--home", home, "--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("foreground agent review --full exit = %d, stderr=%s", code, stderr.String())
	}
	var forced map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &forced); err != nil {
		t.Fatalf("decode forced output: %v\nraw=%s", err, stdout.String())
	}
	res, _ := forced["result"].(map[string]any)
	if forced["run_id"] == first.JobID || forced["standing_objection_head"] != nil || res == nil || res["summary"] != "forced full review ran" {
		t.Fatalf("forced foreground output = %+v, want fresh full review execution", forced)
	}
}
