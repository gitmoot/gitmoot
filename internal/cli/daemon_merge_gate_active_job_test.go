package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/daemon"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/github/githubtest"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

type activeJobMergeGateGitHub struct {
	githubtest.NoopClient
	pr          github.PullRequest
	files       []github.PullRequestFile
	mergeInputs []github.MergePullRequestInput
	statuses    []github.CommitStatusInput
	// commits is the pull request's commit list (#2755); nil lists only the
	// head. commitsErr fails the listing.
	commits    []string
	commitsErr error
}

func (f *activeJobMergeGateGitHub) GetPullRequest(context.Context, github.Repository, int64) (github.PullRequest, error) {
	return f.pr, nil
}

func (f *activeJobMergeGateGitHub) ListPullRequestFiles(context.Context, github.Repository, int64) ([]github.PullRequestFile, error) {
	return append([]github.PullRequestFile(nil), f.files...), nil
}

func (f *activeJobMergeGateGitHub) ListPullRequestCommits(context.Context, github.Repository, int64) ([]github.PullRequestCommit, error) {
	if f.commitsErr != nil {
		return nil, f.commitsErr
	}
	shas := f.commits
	if shas == nil {
		shas = []string{f.pr.HeadSHA}
	}
	commits := make([]github.PullRequestCommit, 0, len(shas))
	for _, sha := range shas {
		commits = append(commits, github.PullRequestCommit{SHA: sha})
	}
	return commits, nil
}

func (f *activeJobMergeGateGitHub) GetCombinedStatus(context.Context, github.Repository, string) (github.CombinedStatus, error) {
	return github.CombinedStatus{State: "success"}, nil
}

func (f *activeJobMergeGateGitHub) CompareCommits(context.Context, github.Repository, string, string) (github.CompareResult, error) {
	return github.CompareResult{Status: "ahead", AheadBy: 1}, nil
}

func (f *activeJobMergeGateGitHub) ListPullRequestChecks(context.Context, github.Repository, int64) ([]github.PullRequestCheck, error) {
	return []github.PullRequestCheck{{Name: "build", State: "SUCCESS", Bucket: "pass"}}, nil
}

func (f *activeJobMergeGateGitHub) ListCheckRunsForRef(context.Context, github.Repository, string) ([]github.PullRequestCheck, error) {
	return []github.PullRequestCheck{{Name: "build", State: "SUCCESS", Bucket: "pass"}}, nil
}

func (f *activeJobMergeGateGitHub) CreateCommitStatus(_ context.Context, input github.CommitStatusInput) (github.CommitStatus, error) {
	f.statuses = append(f.statuses, input)
	return github.CommitStatus{State: input.State, Context: input.Context}, nil
}

func (f *activeJobMergeGateGitHub) MergePullRequest(_ context.Context, input github.MergePullRequestInput) (github.MergeResult, error) {
	f.mergeInputs = append(f.mergeInputs, input)
	return github.MergeResult{Merged: true, SHA: "merge123"}, nil
}

func TestDaemonMergeGateHoldsWhileImplementJobActiveOnBranch(t *testing.T) {
	store, checkout, gh, request := daemonMergeGateActiveJobFixture(t)
	seedDaemonMergeGateJob(t, store, db.Job{
		ID: "fix-round-running", Agent: "implementer", Type: "implement", State: string(workflow.JobRunning),
	}, workflow.JobPayload{Repo: request.Repo, Branch: request.Branch, TaskID: request.TaskID})

	decision, err := (newDaemonMergeGate(store, gh, checkout, daemonMergeGateLiveOrgHome(t), subprocess.ExecRunner{})).Evaluate(context.Background(), request)
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}
	if decision.Ready || !decision.Deferred || decision.Merged || decision.BlockClass != workflow.MergeBlockTransient {
		t.Fatalf("active-job decision = %+v, want transient deferred not-ready hold", decision)
	}
	for _, want := range []string{"active implement job fix-round-running", "branch fix-round"} {
		if !strings.Contains(decision.Reason.Render(), want) {
			t.Fatalf("hold reason %q does not contain %q", decision.Reason.Render(), want)
		}
	}
	if len(gh.mergeInputs) != 0 {
		t.Fatalf("active branch was merged/deleted: %+v", gh.mergeInputs)
	}
}

func TestDaemonMergeGateHoldsHumanMergeRequestWhileJobActiveOnBranch(t *testing.T) {
	store, checkout, gh, request := daemonMergeGateActiveJobFixture(t)
	request.HumanMergeRequested = true
	seedDaemonMergeGateJob(t, store, db.Job{
		ID: "fix-round-running", Agent: "implementer", Type: "implement", State: string(workflow.JobRunning),
	}, workflow.JobPayload{Repo: request.Repo, Branch: request.Branch, TaskID: request.TaskID})

	decision, err := (newDaemonMergeGate(store, gh, checkout, daemonMergeGateLiveOrgHome(t), subprocess.ExecRunner{})).Evaluate(context.Background(), request)
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}
	if decision.Ready || !decision.Deferred || decision.Merged || decision.BlockClass != workflow.MergeBlockTransient {
		t.Fatalf("active human-request decision = %+v, want transient deferred not-ready hold", decision)
	}
	if len(gh.mergeInputs) != 0 {
		t.Fatalf("explicit human request merged active branch: %+v", gh.mergeInputs)
	}
}

func TestDaemonMergeGateDefaultPreservesMergePathWhenMandatoryGatePasses(t *testing.T) {
	store, checkout, gh, request := daemonMergeGateActiveJobFixture(t)
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize config: %v", err)
	}

	decision, err := (newDaemonMergeGate(store, gh, checkout, paths.Home, subprocess.ExecRunner{})).Evaluate(context.Background(), request)
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}
	if !decision.Ready || decision.Deferred || !decision.Merged || decision.MergeCommitSHA != "merge123" {
		t.Fatalf("no-active-job decision = %+v, want existing merged path", decision)
	}
	if len(gh.mergeInputs) != 1 || gh.mergeInputs[0].Method != "squash" || gh.mergeInputs[0].Number != 17 ||
		!gh.mergeInputs[0].DeleteBranch || gh.mergeInputs[0].MatchHeadCommit != "head123" {
		t.Fatalf("merge inputs = %+v, want one unchanged squash/delete request", gh.mergeInputs)
	}
}

func TestDaemonMergeGateRequiresModeReconciliationBeforeNativeMerge(t *testing.T) {
	ctx := context.Background()
	store := daemonWorkerStore(t)
	checkout := createDaemonWorkerGitCheckout(t, "main")
	const repo = "gitmoot/gitmoot"
	seedDaemonWorkerRepo(t, store, repo, checkout)
	if err := store.UpsertTask(ctx, db.Task{
		ID: "task-mode", RepoFullName: repo, GoalID: "goal-mode", Title: "Switch mode",
		State: string(workflow.TaskReadyToMerge), Branch: "mode-switch",
	}); err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repo, Number: 17, URL: "https://github.com/gitmoot/gitmoot/pull/17",
		HeadBranch: "mode-switch", BaseBranch: "main", HeadSHA: "head123", State: "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest: %v", err)
	}
	seedDaemonMergeGateJob(t, store, db.Job{
		ID: "mode-implement", Agent: "implementer", Type: "implement", State: string(workflow.JobSucceeded),
	}, workflow.JobPayload{
		Repo: repo, Branch: "mode-switch", PullRequest: 17, HeadSHA: "head123", TaskID: "task-mode",
		Result: &workflow.AgentResult{Decision: "implemented", Summary: "implemented"},
	})
	seedDaemonMergeGateJob(t, store, db.Job{
		ID: "mode-review", Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded),
	}, workflow.JobPayload{
		Repo: repo, Branch: "mode-switch", PullRequest: 17, HeadSHA: "head123", TaskID: "task-mode",
		ReviewRound: "review-1", Result: &workflow.AgentResult{Decision: "approved", Summary: "ready"},
	})
	mode, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{
		WorkflowID: "gitmoot/worktree-lifecycle", Author: "owner", Repo: repo,
		Body: "[operating-mode repo=gitmoot/gitmoot mode=STEADY]",
	})
	if err != nil {
		t.Fatalf("InsertWorkflowNote mode: %v", err)
	}
	mergeable := true
	gh := &activeJobMergeGateGitHub{
		pr: github.PullRequest{
			Number: 17, Title: "Switch mode", State: "open", URL: "https://github.com/gitmoot/gitmoot/pull/17",
			HeadRef: "mode-switch", BaseSHA: "base123", HeadSHA: "head123", Mergeable: &mergeable,
		},
		files: []github.PullRequestFile{{
			Filename: "AGENTS.md",
			Patch:    "@@ -1 +1 @@\n-**Current mode: DRAIN.**\n+**Current mode: STEADY.**",
		}},
	}
	request := workflow.MergeRequest{
		Repo: repo, Branch: "mode-switch", PullRequest: 17, HeadSHA: "head123",
		TaskID: "task-mode", Reviewer: "reviewer",
	}
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize config: %v", err)
	}
	gate := newDaemonMergeGate(store, gh, checkout, paths.Home, subprocess.ExecRunner{})

	decision, err := gate.Evaluate(ctx, request)
	if err != nil {
		t.Fatalf("Evaluate without reconciliation: %v", err)
	}
	if !decision.Ready || decision.Merged || len(gh.mergeInputs) != 0 {
		t.Fatalf("decision=%+v merges=%d, want ready-to-merge hold before merge", decision, len(gh.mergeInputs))
	}
	if _, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{
		WorkflowID: "gitmoot/worktree-lifecycle", Author: "coordinator", Repo: repo,
		Body: fmt.Sprintf("[workload-mode-reconciliation repo=gitmoot/gitmoot pr=17 head=head123 mode=STEADY decision_note=%d]", mode.ID),
	}); err != nil {
		t.Fatalf("InsertWorkflowNote reconciliation: %v", err)
	}

	decision, err = gate.Evaluate(ctx, request)
	if err != nil {
		t.Fatalf("Evaluate with reconciliation: %v", err)
	}
	if !decision.Merged || len(gh.mergeInputs) != 1 {
		t.Fatalf("decision=%+v merges=%d, want one native merge", decision, len(gh.mergeInputs))
	}
}

// The chart starts with a literal "jarvis" on an unrelated branch so the first
// target must come from the selected role's actual parent. The next two ticks
// mutate route inputs around one unchanged gate miss: author churn under the same
// parent must deduplicate, while a new accountable parent must receive a new note.
func TestDaemonMergeGateEscalatesOncePerAccountableRecipient(t *testing.T) {
	store, checkout, gh, request := daemonMergeGateActiveJobFixture(t, false)
	request.WorkflowID = "goal-1017"
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	writeChart := func(body string) {
		t.Helper()
		if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.LoadOrg(paths); err != nil {
			t.Fatalf("LoadOrg: %v", err)
		}
	}
	evaluate := func() string {
		t.Helper()
		decision, err := newDaemonMergeGate(store, gh, checkout, paths.Home, subprocess.ExecRunner{}).Evaluate(context.Background(), request)
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if !decision.LeaveOpen || !decision.Reason.IsGateMiss() ||
			!strings.Contains(decision.Reason.Render(), "no approval is bound to the current head") {
			t.Fatalf("decision = %+v", decision)
		}
		return decision.Reason.Render()
	}
	notes := func() []db.WorkflowNote {
		t.Helper()
		got, err := store.ListWorkflowNotes(context.Background(), request.WorkflowID, 0)
		if err != nil {
			t.Fatalf("ListWorkflowNotes: %v", err)
		}
		return got
	}

	writeChart(`
[org.roles."owner"]
scope = ["*"]
[org.roles."jarvis"]
parent = "owner"
scope = ["oversight/*"]
[org.roles."coordinator"]
parent = "owner"
scope = ["owner/*"]
[org.roles."worker"]
parent = "coordinator"
scope = ["owner/repo"]
`)
	renderedReason := evaluate()
	if got := notes(); len(got) != 1 {
		t.Fatalf("first evaluation wrote %d notes, want 1: %+v", len(got), got)
	}

	// Author churn: the single exact owner is renamed but stays under the same
	// accountable parent. No two roles tie on scope and depth, because a tie is
	// now ambiguous rather than broken by name order (#2363).
	writeChart(`
[org.roles."owner"]
scope = ["*"]
[org.roles."jarvis"]
parent = "owner"
scope = ["oversight/*"]
[org.roles."coordinator"]
parent = "owner"
scope = ["owner/*"]
[org.roles."alpha"]
parent = "coordinator"
scope = ["owner/repo"]
`)
	if got := evaluate(); got != renderedReason {
		t.Fatalf("rendered reason changed after author churn: first=%q second=%q", renderedReason, got)
	}
	if got := notes(); len(got) != 1 {
		t.Fatalf("same-recipient author churn wrote %d notes, want 1: %+v", len(got), got)
	}

	// Recipient change: the exact owner now sits under a new accountable parent,
	// so a second note is owed. The stage-one coordinator<-worker note remains.
	writeChart(`
[org.roles."owner"]
scope = ["*"]
[org.roles."jarvis"]
parent = "owner"
scope = ["oversight/*"]
[org.roles."coordinator"]
parent = "owner"
scope = ["owner/*"]
[org.roles."coordinator-b"]
parent = "owner"
scope = ["owner/*"]
[org.roles."alpha"]
parent = "coordinator-b"
scope = ["owner/repo"]
`)
	if got := evaluate(); got != renderedReason {
		t.Fatalf("rendered reason changed after recipient change: first=%q third=%q", renderedReason, got)
	}
	gotNotes := notes()
	if len(gotNotes) != 2 {
		t.Fatalf("new recipient left %d notes, want 2: %+v", len(gotNotes), gotNotes)
	}
	gotRoutes := map[string]string{}
	for _, note := range gotNotes {
		from, to, wf, question, ok := workflow.ParseOrgEscalateNote(note.Body)
		if !ok || wf != request.WorkflowID || question != renderedReason {
			t.Fatalf("invalid escalation note %+v: from=%q to=%q wf=%q question=%q ok=%v", note, from, to, wf, question, ok)
		}
		gotRoutes[to] = from
		if strings.Contains(note.Body, "to=jarvis") {
			t.Fatalf("escalation addressed the pre-#1727 literal: %q", note.Body)
		}
	}
	if gotRoutes["coordinator"] != "worker" || gotRoutes["coordinator-b"] != "alpha" {
		t.Fatalf("escalation routes = %+v, want coordinator<-worker and coordinator-b<-alpha", gotRoutes)
	}
	outbox, err := store.ListWakeOutbox(context.Background(), "")
	if err != nil || len(outbox) != 2 {
		t.Fatalf("merge-gate wake outbox = %+v, err=%v; want 2 rows", outbox, err)
	}
	gotTargets := map[string]string{}
	for _, row := range outbox {
		if row.State != db.WakeOutboxStatePending {
			t.Fatalf("wake outbox row = %+v, want pending", row)
		}
		gotTargets[row.TargetRole] = row.CoalesceKey
	}
	if gotTargets["coordinator"] != "reply:coordinator" ||
		gotTargets["coordinator-b"] != "reply:coordinator-b" {
		t.Fatalf("wake targets = %+v", gotTargets)
	}
}

func TestDaemonMergeGateEscalatesOrganizationRuleRefusal(t *testing.T) {
	store, checkout, gh, request := daemonMergeGateActiveJobFixture(t, false)
	request.WorkflowID = "goal-org-refusal"
	request.HumanMergeRequested = true
	request.ActingOrgRole = "worker"

	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+`
[org]
enforce = "block"
[org.roles."owner"]
scope = ["*"]
merge_rule = "owner"
[org.roles."worker"]
parent = "owner"
scope = ["owner/repo"]
merge_rule = "owner"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	decision, err := newDaemonMergeGate(store, gh, checkout, paths.Home, subprocess.ExecRunner{}).Evaluate(context.Background(), request)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !decision.LeaveOpen || !strings.Contains(decision.Reason.Render(), "org merge rule") {
		t.Fatalf("decision = %+v, want organization-rule refusal", decision)
	}
	notes, err := store.ListWorkflowNotes(context.Background(), request.WorkflowID, 0)
	if err != nil || len(notes) != 1 {
		t.Fatalf("notes = %+v, err=%v; want one escalation", notes, err)
	}
	_, to, workflowID, question, ok := workflow.ParseOrgEscalateNote(notes[0].Body)
	if !ok || to != "owner" || workflowID != request.WorkflowID || question != decision.Reason.Render() {
		t.Fatalf("escalation = %+v; to=%q workflow=%q question=%q parsed=%v", notes[0], to, workflowID, question, ok)
	}
}

func TestDaemonMergeGateEscalationSkipsArchivedAncestor(t *testing.T) {
	store, checkout, gh, request := daemonMergeGateActiveJobFixture(t, false)
	request.WorkflowID = "goal-archived-ancestor"
	if err := store.UpsertOrgRoleArchived(context.Background(), db.OrgRoleArchived{
		Role: "coordinator", ArchivedAt: "2026-08-31T00:00:00Z",
		ArchivedBy: "herdr-app", ObservedAt: "2026-08-31T00:00:00Z",
	}); err != nil {
		t.Fatalf("UpsertOrgRoleArchived: %v", err)
	}
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	content := config.DefaultConfig(paths) + `
[org.roles."owner"]
scope = ["*"]
[org.roles."coordinator"]
parent = "owner"
scope = ["owner/*"]
[org.roles."worker"]
parent = "coordinator"
scope = ["owner/repo"]
`
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	decision, err := newDaemonMergeGate(store, gh, checkout, paths.Home, subprocess.ExecRunner{}).Evaluate(context.Background(), request)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !decision.LeaveOpen || !decision.Reason.IsGateMiss() {
		t.Fatalf("decision = %+v, want gate miss", decision)
	}
	notes, err := store.ListWorkflowNotes(context.Background(), request.WorkflowID, 0)
	if err != nil || len(notes) != 1 {
		t.Fatalf("notes = %+v, err=%v; want one escalation", notes, err)
	}
	from, to, _, _, ok := workflow.ParseOrgEscalateNote(notes[0].Body)
	if !ok || from != "worker" || to != "owner" {
		t.Fatalf("archived-ancestor escalation = from=%q to=%q ok=%v, want worker->owner", from, to, ok)
	}
	outbox, err := store.ListWakeOutbox(context.Background(), db.WakeOutboxStatePending)
	if err != nil || len(outbox) != 1 || outbox[0].TargetRole != "owner" {
		t.Fatalf("archived-ancestor outbox = %+v, err=%v; want live owner", outbox, err)
	}
}

// The end-to-end test above pins mutable author and recipient behavior through
// gate.Evaluate. This table pins the remaining target-selection branches.
func TestMergeGateEscalationToResolvesChartBranches(t *testing.T) {
	chart := func(t *testing.T, body string) config.OrgConfig {
		t.Helper()
		paths := config.PathsForHome(t.TempDir())
		if err := config.Initialize(paths); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.LoadOrg(paths)
		if err != nil {
			t.Fatalf("LoadOrg: %v", err)
		}
		return cfg
	}
	// "vetrina" is BOTH a declared role and a plausible repo-name segment, which is
	// the collision the fromDeclared flag exists to refuse. Its parent is DELIBERATELY
	// not the root: if provenance were ignored, the chart would place it and route to
	// "lead", so the expected "owner" is a discriminating value rather than a
	// coincidence of the ladder's last rung.
	populated := `
[org.roles."owner"]
scope = ["*"]
[org.roles."lead"]
parent = "owner"
scope = ["*"]
[org.roles."coordinator"]
parent = "lead"
scope = ["owner/repo"]
[org.roles."vetrina"]
parent = "lead"
scope = ["other/repo"]
`
	for _, test := range []struct {
		name     string
		body     string
		from     string
		declared bool
		want     string
	}{
		{
			name: "declared role escalates to its nearest ancestor", body: populated,
			from: "coordinator", declared: true, want: "lead",
		},
		{
			name: "chart root is the actor", body: populated,
			from: "owner", declared: true, want: "owner",
		},
		{
			name: "repo-name segment colliding with a role never inherits its parent", body: populated,
			from: "vetrina", declared: false, want: "owner",
		},
		{
			name: "absent chart has no live fallback", body: "",
			from: "appkit-demo", declared: false, want: "",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := chart(t, test.body)
			got := mergeGateEscalationTo(loadOrgRoster(context.Background(), nil, cfg), cfg, test.from, test.declared)
			if got != test.want {
				t.Fatalf("mergeGateEscalationTo(%q, declared=%t) = %q, want %q", test.from, test.declared, got, test.want)
			}
		})
	}
}

func TestMergeGateEscalationToRejectsArchivedOwnerFallback(t *testing.T) {
	store := daemonWorkerStore(t)
	if err := store.UpsertOrgRoleArchived(context.Background(), db.OrgRoleArchived{
		Role: "owner", ArchivedAt: "2026-08-31T00:00:00Z",
		ArchivedBy: "herdr-app", ObservedAt: "2026-08-31T00:00:00Z",
	}); err != nil {
		t.Fatalf("UpsertOrgRoleArchived: %v", err)
	}
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	content := config.DefaultConfig(paths) + `
[org.roles."owner"]
scope = ["*"]
`
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadOrg(paths)
	if err != nil {
		t.Fatalf("LoadOrg: %v", err)
	}
	roster := loadOrgRoster(context.Background(), store, cfg)
	if got := mergeGateEscalationTo(roster, cfg, "repo", false); got != "" {
		t.Fatalf("mergeGateEscalationTo archived fallback = %q, want no recipient", got)
	}
}

func TestMergeGateEscalationFromPrefersSpecificScope(t *testing.T) {
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	content := config.DefaultConfig(paths) + `
[org.roles."owner"]
scope = ["*"]
[org.roles."exact"]
parent = "owner"
scope = ["owner/repo"]
[org.roles."lead"]
parent = "owner"
scope = ["*"]
[org.roles."a"]
parent = "lead"
scope = ["*"]
[org.roles."b"]
parent = "a"
scope = ["*"]
`
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadOrg(paths)
	if err != nil {
		t.Fatalf("LoadOrg: %v", err)
	}
	roster := loadOrgRoster(context.Background(), daemonWorkerStore(t), cfg)
	from, declared := mergeGateEscalationFrom(roster, cfg, "owner/repo")
	if from != "exact" || !declared {
		t.Fatalf("mergeGateEscalationFrom = (%q, %t), want exact repo scope over deeper wildcard", from, declared)
	}
}

// TestRepoOrgOwnerRefusesToGuessAmongTiedRoles pins #2363: when several live
// roles match a repo with equal specificity and equal chart depth, no owner is
// chosen. The pre-fix resolver picked the alphabetically first role, which sent
// Docus notifications to an unrelated global seat.
func TestRepoOrgOwnerRefusesToGuessAmongTiedRoles(t *testing.T) {
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	content := config.DefaultConfig(paths) + `
[org.roles."owner"]
scope = ["*"]
[org.roles."deimos"]
parent = "owner"
scope = ["*"]
[org.roles."jarvis"]
parent = "owner"
scope = ["*"]
[org.roles."apps"]
parent = "jarvis"
scope = ["acme/app"]
`
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadOrg(paths)
	if err != nil {
		t.Fatalf("LoadOrg: %v", err)
	}
	roster := loadOrgRoster(context.Background(), daemonWorkerStore(t), cfg)

	// Asserted through repoOrgOwner and mergeGateEscalationFrom, which old code
	// also has: the pre-fix resolver returned ("deimos", true) here.
	if owner, ok := repoOrgOwner(roster, cfg, "acme/docus"); ok || owner != "" {
		t.Fatalf("repoOrgOwner on a tied repo = (%q, %v), want no owner", owner, ok)
	}
	if from, declared := mergeGateEscalationFrom(roster, cfg, "acme/docus"); declared {
		t.Fatalf("mergeGateEscalationFrom on a tied repo = (%q, declared), want undeclared", from)
	}
	if owner, ok := repoOrgOwner(roster, cfg, "acme/app"); !ok || owner != "apps" {
		t.Fatalf("exact-scope repoOrgOwner = (%q, %v), want apps", owner, ok)
	}
	if tied := resolveRepoOrgOwner(roster, cfg, "acme/docus").Tied; !reflect.DeepEqual(tied, []string{"deimos", "jarvis"}) {
		t.Fatalf("tied roles = %v, want [deimos jarvis]", tied)
	}
}

func TestMergeGateEscalationFromExcludesArchivedSeats(t *testing.T) {
	store := daemonWorkerStore(t)
	if err := store.UpsertOrgRoleArchived(context.Background(), db.OrgRoleArchived{
		Role: "alpha", ArchivedAt: "2026-08-31T00:00:00Z",
		ArchivedBy: "herdr-app", ObservedAt: "2026-08-31T00:00:00Z",
	}); err != nil {
		t.Fatalf("UpsertOrgRoleArchived: %v", err)
	}
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	content := config.DefaultConfig(paths) + `
[org.roles."owner"]
scope = ["*"]
[org.roles."alpha"]
parent = "owner"
scope = ["owner/repo"]
[org.roles."coordinator"]
parent = "owner"
scope = ["owner/repo"]
`
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadOrg(paths)
	if err != nil {
		t.Fatalf("LoadOrg: %v", err)
	}
	from, declared := mergeGateEscalationFrom(loadOrgRoster(context.Background(), store, cfg), cfg, "owner/repo")
	if from != "coordinator" || !declared {
		t.Fatalf("mergeGateEscalationFrom = (%q, %t), want live coordinator instead of archived alpha", from, declared)
	}
}

func TestDaemonMergeGateEmptyReasonRefusesEscalation(t *testing.T) {
	store := daemonWorkerStore(t)
	const workflowID = "goal-empty-reason"

	err := (daemonMergeGate{Store: store}).escalateMergeGateMiss(
		context.Background(),
		workflow.MergeRequest{Repo: "owner/repo", WorkflowID: workflowID},
		workflow.MergeReason{},
	)
	notes, notesErr := store.ListWorkflowNotes(context.Background(), workflowID, 0)
	if notesErr != nil {
		t.Fatalf("ListWorkflowNotes: %v", notesErr)
	}
	if len(notes) != 0 {
		t.Fatalf("empty reason wrote %d workflow note(s), want none: %+v", len(notes), notes)
	}
	if err == nil || !strings.Contains(err.Error(), "refusing to journal an empty operator instruction") {
		t.Fatalf("error = %v, want explicit empty-reason refusal", err)
	}
}

func TestDaemonMergeGateKillSwitchDoesNotEscalate(t *testing.T) {
	store, checkout, gh, request := daemonMergeGateActiveJobFixture(t, false)
	request.WorkflowID = "goal-1017"
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+"\n[merge_gate]\nauto_merge = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	decision, err := (newDaemonMergeGate(store, gh, checkout, paths.Home, subprocess.ExecRunner{})).Evaluate(context.Background(), request)
	if err != nil || !decision.LeaveOpen || decision.Reason.IsGateMiss() {
		t.Fatalf("decision = %+v, err=%v", decision, err)
	}
	notes, err := store.ListWorkflowNotes(context.Background(), request.WorkflowID, 0)
	outbox, outboxErr := store.ListWakeOutbox(context.Background(), "")
	if err != nil || len(notes) != 0 || outboxErr != nil || len(outbox) != 0 {
		t.Fatalf("notes=%+v outbox=%+v err=%v outbox_err=%v", notes, outbox, err, outboxErr)
	}
}

func TestFindActiveJobForBranchCoversAllJobTypesAndActiveStates(t *testing.T) {
	for _, jobType := range []string{"ask", "review", "implement"} {
		for _, state := range []workflow.JobState{workflow.JobQueued, workflow.JobRunning} {
			t.Run(jobType+"/"+string(state), func(t *testing.T) {
				store := daemonWorkerStore(t)
				seedDaemonMergeGateJob(t, store, db.Job{
					ID: "settled-first", Type: jobType, State: string(workflow.JobSucceeded),
				}, workflow.JobPayload{Repo: "owner/repo", Branch: "fix-round"})
				seedDaemonMergeGateJob(t, store, db.Job{
					ID: "target-active", Type: jobType, State: string(state),
				}, workflow.JobPayload{Repo: "owner/repo", Branch: "fix-round", TaskID: "another-task"})
				seedDaemonMergeGateJob(t, store, db.Job{
					ID: "wrong-branch-active", Type: jobType, State: string(state),
				}, workflow.JobPayload{Repo: "owner/repo", Branch: "other"})

				job, found, err := findActiveJobForBranch(context.Background(), store, "owner/repo", "fix-round")
				if err != nil {
					t.Fatal(err)
				}
				if !found || job.ID != "target-active" || job.Type != jobType || job.State != string(state) {
					t.Fatalf("active branch job = %+v found=%v, want %s %s", job, found, jobType, state)
				}
			})
		}
	}
}

func daemonMergeGateLiveOrgHome(t *testing.T) string {
	t.Helper()
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize config: %v", err)
	}
	content := config.DefaultConfig(paths) + `
[org.roles."owner"]
scope = ["*"]
[org.roles."coordinator"]
parent = "owner"
scope = ["owner/repo"]
`
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile org config: %v", err)
	}
	if _, err := config.LoadOrg(paths); err != nil {
		t.Fatalf("LoadOrg: %v", err)
	}
	return paths.Home
}

func disableTerminalPollMergeGate(t *testing.T, home, mode string) {
	t.Helper()
	switch mode {
	case "":
		return
	case "native":
		t.Setenv("GITMOOT_DISABLE_NATIVE_MERGE_GATE", "1")
	case "policy":
		configFile := filepath.Join(home, "config.toml")
		raw, err := os.ReadFile(configFile)
		if err != nil {
			t.Fatal(err)
		}
		updated := string(raw) + "\n[merge_gate]\nauto_merge = false\n"
		if err := os.WriteFile(configFile, []byte(updated), 0o600); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown merge-gate disable mode %q", mode)
	}
}

func daemonMergeGateActiveJobFixture(t *testing.T, seedReview ...bool) (*db.Store, string, *activeJobMergeGateGitHub, workflow.MergeRequest) {
	t.Helper()
	t.Setenv("GITMOOT_DISABLE_NATIVE_MERGE_GATE", "")
	ctx := context.Background()
	store := daemonWorkerStore(t)
	checkout := createDaemonWorkerGitCheckout(t, "main")
	seedDaemonWorkerRepo(t, store, "owner/repo", checkout)
	if err := store.UpsertTask(ctx, db.Task{
		ID: "task-1017", RepoFullName: "owner/repo", GoalID: "goal-1017", Title: "Fix round",
		State: string(workflow.TaskReadyToMerge), Branch: "fix-round",
	}); err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: "owner/repo", Number: 17, URL: "https://github.com/owner/repo/pull/17",
		HeadBranch: "fix-round", BaseBranch: "main", HeadSHA: "head123", State: "open",
	}); err != nil {
		t.Fatalf("UpsertPullRequest: %v", err)
	}
	if len(seedReview) == 0 || seedReview[0] {
		seedDaemonMergeGateJob(t, store, db.Job{
			ID: "implement-complete", Agent: "implementer", Type: "implement", State: string(workflow.JobSucceeded),
		}, workflow.JobPayload{
			Repo: "owner/repo", Branch: "fix-round", PullRequest: 17, HeadSHA: "head123", TaskID: "task-1017",
			Result: &workflow.AgentResult{Decision: "implemented", Summary: "implemented"},
		})
		seedDaemonMergeGateJob(t, store, db.Job{
			ID: "review-approved", Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded),
		}, workflow.JobPayload{
			Repo: "owner/repo", Branch: "fix-round", PullRequest: 17, HeadSHA: "head123", TaskID: "task-1017",
			ReviewRound: "review-2", Result: &workflow.AgentResult{Decision: "approved", Summary: "ready"},
		})
	}
	mergeable := true
	gh := &activeJobMergeGateGitHub{pr: github.PullRequest{
		Number: 17, Title: "Fix round", State: "open", URL: "https://github.com/owner/repo/pull/17",
		HeadRef: "fix-round", BaseSHA: "base123", HeadSHA: "head123", Mergeable: &mergeable,
	}}
	request := workflow.MergeRequest{
		Repo: "owner/repo", Branch: "fix-round", PullRequest: 17, HeadSHA: "head123",
		TaskID: "task-1017", Reviewer: "reviewer",
	}
	return store, checkout, gh, request
}

func seedDaemonMergeGateJob(t *testing.T, store *db.Store, job db.Job, payload workflow.JobPayload) {
	t.Helper()
	// #2004: the gate resolves a runtime family for the reviewer and every
	// recorded implementer and fails closed when it cannot. These fixtures name
	// an agent and never registered one, because nothing read a registration
	// before. Production always has it.
	dbtest.SeedGateFixtureAgent(t, store, job.Agent)
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	job.Payload = string(raw)
	if err := store.CreateJobWithEvent(context.Background(), job, db.JobEvent{Kind: job.State, Message: "test fixture"}); err != nil {
		t.Fatalf("CreateJobWithEvent(%s): %v", job.ID, err)
	}
}

func TestPollOnceDaemonMergeGateRecoversMergedClaimDespiteActiveBranchJob(t *testing.T) {
	runDaemonMergeGateTerminalPolls(t, terminalPollOptions{withActiveJob: true, secondPollMerged: true})
}

func TestPollOnceDaemonMergeGateRunsTerminalEffectsOnceForTwoReadyIdentities(t *testing.T) {
	runDaemonMergeGateTerminalPolls(t, terminalPollOptions{withAdditionalReadyTask: true, secondPollMerged: true})
}

func TestPollOnceDaemonMergeGateRecoversMergedClaimAfterPolicySwitchOff(t *testing.T) {
	for _, mode := range []string{"policy", "native"} {
		t.Run(mode, func(t *testing.T) {
			runDaemonMergeGateTerminalPolls(t, terminalPollOptions{secondPollMerged: true, disableBeforeSecondPoll: mode})
		})
	}
}

func TestPollOnceDaemonMergeGateDoesNotMergeOpenPullAfterPolicySwitchOff(t *testing.T) {
	for _, mode := range []string{"policy", "native"} {
		t.Run(mode, func(t *testing.T) {
			runDaemonMergeGateTerminalPolls(t, terminalPollOptions{
				secondPollMerged: true, authoritativeRecoveryOpen: true, disableBeforeSecondPoll: mode,
			})
		})
	}
}

func TestPollOnceDaemonMergeGateRestartSettlesSecondaryWithoutReplayingEffects(t *testing.T) {
	runDaemonMergeGateTerminalPolls(t, terminalPollOptions{
		withAdditionalReadyTask: true,
		secondPollMerged:        true,
		interruptAfterCanonical: true,
	})
}

type terminalPollOptions struct {
	withActiveJob             bool
	withAdditionalReadyTask   bool
	secondPollMerged          bool
	authoritativeRecoveryOpen bool
	disableBeforeSecondPoll   string
	interruptAfterCanonical   bool
}

func runDaemonMergeGateTerminalPolls(t *testing.T, options terminalPollOptions) {
	t.Helper()
	t.Setenv("GITMOOT_DISABLE_NATIVE_MERGE_GATE", "")
	ctx := context.Background()
	const (
		repoName     = "owner/repo"
		taskID       = "review-pr-1732-retained"
		additionalID = "review-pr-1732-secondary"
		workflowID   = "gitmoot4/daemon-wrapper-1732"
		headBranch   = "fix/1732"
		headSHA      = "head-1732"
		pullRequest  = int64(1732)
		mergeCommit  = "merge-1732"
	)
	repo := github.Repository{Owner: "owner", Name: "repo"}
	store := daemonWorkerStore(t)
	checkout := createDaemonWorkerGitCheckout(t, "main")
	seedDaemonWorkerRepo(t, store, repoName, checkout)
	worktreePath := t.TempDir()
	if err := store.UpsertTask(ctx, db.Task{
		ID: taskID, RepoFullName: repoName, GoalID: workflowID, Title: "Review PR 1732",
		State: string(workflow.TaskReadyToMerge), WorktreePath: worktreePath,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: repoName, Number: pullRequest,
		URL: "https://github.com/owner/repo/pull/1732", HeadBranch: headBranch,
		BaseBranch: "main", HeadSHA: headSHA, State: "open",
	}); err != nil {
		t.Fatal(err)
	}
	seedDaemonMergeGateJob(t, store, db.Job{
		ID: "implement-1732", Agent: "builder", Type: "implement", State: string(workflow.JobSucceeded),
	}, workflow.JobPayload{
		Repo: repoName, Branch: headBranch, PullRequest: int(pullRequest), HeadSHA: headSHA,
		TaskID: taskID, WorkflowID: workflowID,
		Result: &workflow.AgentResult{Decision: "implemented", Summary: "implemented"},
	})
	seedDaemonMergeGateJob(t, store, db.Job{
		ID: "review-1732", Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded),
	}, workflow.JobPayload{
		Repo: repoName, Branch: headBranch, PullRequest: int(pullRequest), HeadSHA: headSHA,
		TaskID: taskID, WorkflowID: workflowID, ReviewRound: "review-1",
		Result: &workflow.AgentResult{Decision: "approved", Summary: "approved"},
	})
	mergeable := true
	gh := &terminalPollMergeGateGitHub{pr: github.PullRequest{
		Number: pullRequest, Title: "PR 1732", State: "open",
		URL:     "https://github.com/owner/repo/pull/1732",
		HeadRef: headBranch, HeadRepoFullName: repoName, BaseRef: "main", BaseSHA: "base-1732", HeadSHA: headSHA,
		Mergeable: &mergeable,
	}}
	mergeRunner := &terminalPollGitHubRunner{poll: gh}
	mergeClient := &github.GhClient{Runner: mergeRunner, MaxRetries: 1}
	postMergeGit := &terminalPollMergeGateGit{}
	worktrees := &terminalPollWorktreeCleaner{}
	nextTasks := &terminalPollNextTasks{}
	home := daemonMergeGateLiveOrgHome(t)
	gate := daemonMergeGate{
		Store: store, GitHub: mergeClient, FallbackCheckout: checkout, Runner: mergeRunner,
		Home: home, Git: postMergeGit,
		Worktrees: worktrees, NextTasks: nextTasks,
	}
	engine := workflow.Engine{
		Store: store, MergeGate: gate, RequiredReviewers: []string{"reviewer"},
	}
	poller := daemon.Daemon{Repo: repo, Store: store, GitHub: gh, Workflow: &engine}

	if err := poller.PollOnce(ctx); err != nil {
		t.Fatalf("queued PollOnce: %v", err)
	}
	queuedTask, err := store.GetTask(ctx, taskID)
	if err != nil || queuedTask.State != string(workflow.TaskReadyToMerge) || queuedTask.Branch != "" {
		t.Fatalf("queued task = %+v err=%v, want retained branchless ready task", queuedTask, err)
	}
	claimed, err := store.HasTaskStateClaim(ctx, taskID)
	if err != nil || !claimed {
		t.Fatalf("queued claim = %v err=%v, want durable claim", claimed, err)
	}
	queuedGate, err := store.GetMergeGate(ctx, repoName, pullRequest)
	if err != nil || queuedGate.State != "pending" {
		t.Fatalf("queued gate = %+v err=%v, want pending", queuedGate, err)
	}
	if mergeRunner.mergeCommands != 1 {
		t.Fatalf("queued merge commands = %d, want 1", mergeRunner.mergeCommands)
	}
	if len(worktrees.paths) != 0 || len(postMergeGit.updates) != 0 || len(nextTasks.taskIDs) != 0 {
		t.Fatalf("queued terminal effects removals=%v updates=%v continuations=%v, want none",
			worktrees.paths, postMergeGit.updates, nextTasks.taskIDs)
	}

	if options.withAdditionalReadyTask {
		if err := store.UpsertTask(ctx, db.Task{
			ID: additionalID, RepoFullName: repoName, GoalID: workflowID,
			Title: "Review PR 1732 secondary", State: string(workflow.TaskReadyToMerge),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if options.withActiveJob {
		seedDaemonMergeGateJob(t, store, db.Job{
			ID: "active-branch-job", Agent: "worker", Type: "ask", State: string(workflow.JobQueued),
		}, workflow.JobPayload{Repo: repoName, Branch: headBranch, TaskID: "active-task"})
		active, found, err := findActiveJobForBranch(ctx, store, repoName, headBranch)
		if err != nil || !found || active.ID != "active-branch-job" {
			t.Fatalf("active branch job = %+v found=%v err=%v", active, found, err)
		}
	}
	disableTerminalPollMergeGate(t, home, options.disableBeforeSecondPoll)
	if options.secondPollMerged {
		gh.pr.State = "closed"
		gh.pr.Merged = true
		gh.pr.MergeSHA = mergeCommit
	}
	if options.authoritativeRecoveryOpen {
		openRecovery := gh.pr
		openRecovery.State = "open"
		openRecovery.Merged = false
		openRecovery.MergeSHA = ""
		mergeRunner.recoveryPR = &openRecovery
	}
	interruption := errors.New("simulated process interruption after canonical terminal effects")
	if options.interruptAfterCanonical {
		poller.AfterCanonicalTerminalEffects = func(context.Context, db.PullRequestTerminalReconciliation) error {
			return interruption
		}
	}

	secondPollErr := poller.PollOnce(ctx)
	if options.authoritativeRecoveryOpen {
		if secondPollErr != nil {
			t.Fatalf("disabled recovery-only open PollOnce: %v", secondPollErr)
		}
		openTask, taskErr := store.GetTask(ctx, taskID)
		if taskErr != nil || openTask.State != string(workflow.TaskReadyToMerge) {
			t.Fatalf("disabled open task = %+v err=%v, want retained ready_to_merge", openTask, taskErr)
		}
		claimRetained, claimErr := store.HasTaskStateClaim(ctx, taskID)
		if claimErr != nil || !claimRetained {
			t.Fatalf("disabled open claim = %v err=%v, want retained", claimRetained, claimErr)
		}
		reconciliation, reconciliationErr := store.GetPullRequestTerminalReconciliation(ctx, repoName, pullRequest, headSHA)
		if reconciliationErr != nil || reconciliation.EffectsCompleted || reconciliation.OwnerTaskID != taskID {
			t.Fatalf("disabled open reconciliation = %+v err=%v, want incomplete owner %s", reconciliation, reconciliationErr, taskID)
		}
		if mergeRunner.mergeCommands != 1 || len(worktrees.paths) != 0 ||
			len(postMergeGit.updates) != 0 || len(nextTasks.taskIDs) != 0 {
			t.Fatalf("disabled open effects merges=%d removals=%v updates=%v continuations=%v, want no second merge or terminal effects",
				mergeRunner.mergeCommands, worktrees.paths, postMergeGit.updates, nextTasks.taskIDs)
		}
		return
	}
	if options.interruptAfterCanonical {
		if !errors.Is(secondPollErr, interruption) {
			t.Fatalf("interrupted merged PollOnce error = %v, want %v", secondPollErr, interruption)
		}
		reconciliation, err := store.GetPullRequestTerminalReconciliation(ctx, repoName, pullRequest, headSHA)
		if err != nil || !reconciliation.EffectsCompleted || reconciliation.OwnerTaskID != taskID {
			t.Fatalf("terminal reconciliation = %+v err=%v, want completed owner %s", reconciliation, err, taskID)
		}
		assertTerminalPollTask(t, store, taskID)
		additional, err := store.GetTask(ctx, additionalID)
		if err != nil || additional.State != string(workflow.TaskReadyToMerge) {
			t.Fatalf("interrupted secondary task = %+v err=%v, want ready_to_merge", additional, err)
		}
		databasePath := store.DatabasePath()
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		store, err = db.OpenAlreadyMigrated(databasePath)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		gate.Store = store
		engine.Store = store
		engine.MergeGate = gate
		poller = daemon.Daemon{Repo: repo, Store: store, GitHub: gh, Workflow: &engine}
		if err := poller.PollOnce(ctx); err != nil {
			t.Fatalf("restart PollOnce: %v", err)
		}
	} else if secondPollErr != nil {
		t.Fatalf("merged PollOnce: %v", secondPollErr)
	}
	assertTerminalPollTask(t, store, taskID)
	if options.withAdditionalReadyTask {
		assertTerminalPollTask(t, store, additionalID)
	}
	claimed, err = store.HasTaskStateClaim(ctx, taskID)
	if err != nil || claimed {
		t.Fatalf("terminal claim = %v err=%v, want removed", claimed, err)
	}
	pr, err := store.GetPullRequest(ctx, repoName, pullRequest)
	if err != nil || pr.State != "merged" || pr.MergeCommitSHA != mergeCommit {
		t.Fatalf("terminal PR = %+v err=%v, want merged %s", pr, err, mergeCommit)
	}
	terminalGate, err := store.GetMergeGate(ctx, repoName, pullRequest)
	if err != nil || terminalGate.State != "merged" {
		t.Fatalf("terminal gate = %+v err=%v, want merged", terminalGate, err)
	}
	terminalTask, err := store.GetTask(ctx, taskID)
	if err != nil || terminalTask.WorktreePath != "" ||
		!reflect.DeepEqual(worktrees.paths, []string{worktreePath}) {
		t.Fatalf("terminal worktree task=%+v removals=%v err=%v, want one cleanup", terminalTask, worktrees.paths, err)
	}
	if !reflect.DeepEqual(postMergeGit.updates, []string{"origin/main"}) {
		t.Fatalf("terminal base updates = %v, want [origin/main]", postMergeGit.updates)
	}
	if !reflect.DeepEqual(nextTasks.taskIDs, []string{taskID}) {
		t.Fatalf("terminal continuations = %v, want [%s]", nextTasks.taskIDs, taskID)
	}
	if mergeRunner.mergeCommands != 1 {
		t.Fatalf("terminal merge commands = %d, want 1 total", mergeRunner.mergeCommands)
	}
	taskEvents := terminalPollTaskEvents(t, store, taskID)
	additionalEvents := []db.TaskEvent(nil)
	if options.withAdditionalReadyTask {
		additionalEvents = terminalPollTaskEvents(t, store, additionalID)
	}
	notes, err := store.ListWorkflowNotes(ctx, workflowID, 0)
	if err != nil {
		t.Fatal(err)
	}

	if err := poller.PollOnce(ctx); err != nil {
		t.Fatalf("stable PollOnce: %v", err)
	}
	assertTerminalPollTask(t, store, taskID)
	if options.withAdditionalReadyTask {
		assertTerminalPollTask(t, store, additionalID)
	}
	claimed, err = store.HasTaskStateClaim(ctx, taskID)
	if err != nil || claimed {
		t.Fatalf("stable claim = %v err=%v, want absent", claimed, err)
	}
	stablePR, err := store.GetPullRequest(ctx, repoName, pullRequest)
	if err != nil || !reflect.DeepEqual(stablePR, pr) {
		t.Fatalf("stable PR = %+v err=%v, want %+v", stablePR, err, pr)
	}
	stableGate, err := store.GetMergeGate(ctx, repoName, pullRequest)
	if err != nil || stableGate.State != terminalGate.State || stableGate.Reason != terminalGate.Reason {
		t.Fatalf("stable gate = %+v err=%v, want %+v", stableGate, err, terminalGate)
	}
	if got := terminalPollTaskEvents(t, store, taskID); !reflect.DeepEqual(got, taskEvents) {
		t.Fatalf("stable canonical task events = %+v, want %+v", got, taskEvents)
	}
	if options.withAdditionalReadyTask {
		if got := terminalPollTaskEvents(t, store, additionalID); !reflect.DeepEqual(got, additionalEvents) {
			t.Fatalf("stable additional task events = %+v, want %+v", got, additionalEvents)
		}
	}
	stableNotes, err := store.ListWorkflowNotes(ctx, workflowID, 0)
	if err != nil || !reflect.DeepEqual(stableNotes, notes) {
		t.Fatalf("stable notes = %+v err=%v, want %+v", stableNotes, err, notes)
	}
	if mergeRunner.mergeCommands != 1 ||
		!reflect.DeepEqual(worktrees.paths, []string{worktreePath}) ||
		!reflect.DeepEqual(postMergeGit.updates, []string{"origin/main"}) ||
		!reflect.DeepEqual(nextTasks.taskIDs, []string{taskID}) {
		t.Fatalf("stable effects merges=%d removals=%v updates=%v continuations=%v",
			mergeRunner.mergeCommands, worktrees.paths, postMergeGit.updates, nextTasks.taskIDs)
	}
}

func assertTerminalPollTask(t *testing.T, store *db.Store, taskID string) {
	t.Helper()
	task, err := store.GetTask(context.Background(), taskID)
	if err != nil || task.State != string(workflow.TaskMerged) {
		t.Fatalf("task %s = %+v err=%v, want merged", taskID, task, err)
	}
	events := terminalPollTaskEvents(t, store, taskID)
	mergedEvents := 0
	for _, event := range events {
		if event.Kind == "pull_request_merged" {
			mergedEvents++
		}
	}
	if mergedEvents != 1 {
		t.Fatalf("task %s events = %+v, want one pull_request_merged", taskID, events)
	}
}

func terminalPollTaskEvents(t *testing.T, store *db.Store, taskID string) []db.TaskEvent {
	t.Helper()
	events, err := store.ListTaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

type terminalPollMergeGateGitHub struct {
	githubtest.NoopClient
	pr       github.PullRequest
	statuses []github.CommitStatusInput
}

func (g *terminalPollMergeGateGitHub) ListPullRequests(_ context.Context, _ github.Repository, state string) ([]github.PullRequest, error) {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "open":
		if strings.EqualFold(g.pr.State, "open") {
			return []github.PullRequest{g.pr}, nil
		}
	case "closed":
		if strings.EqualFold(g.pr.State, "closed") {
			return []github.PullRequest{g.pr}, nil
		}
	}
	return nil, nil
}

func (g *terminalPollMergeGateGitHub) ListRepoIssueComments(context.Context, github.Repository, time.Time) ([]github.IssueComment, error) {
	return nil, nil
}

func (g *terminalPollMergeGateGitHub) ListIssueComments(context.Context, github.Repository, int64) ([]github.IssueComment, error) {
	return nil, nil
}

func (g *terminalPollMergeGateGitHub) GetPullRequest(context.Context, github.Repository, int64) (github.PullRequest, error) {
	return g.pr, nil
}

func (g *terminalPollMergeGateGitHub) GetCombinedStatus(context.Context, github.Repository, string) (github.CombinedStatus, error) {
	return github.CombinedStatus{State: "success"}, nil
}

func (g *terminalPollMergeGateGitHub) CreateCommitStatus(_ context.Context, input github.CommitStatusInput) (github.CommitStatus, error) {
	g.statuses = append(g.statuses, input)
	return github.CommitStatus{State: input.State, Context: input.Context}, nil
}

type terminalPollGitHubRunner struct {
	poll          *terminalPollMergeGateGitHub
	recoveryPR    *github.PullRequest
	mergeCommands int
}

func (r *terminalPollGitHubRunner) Run(_ context.Context, _ string, _ string, args ...string) (subprocess.Result, error) {
	if len(args) >= 2 && args[0] == "pr" && args[1] == "merge" {
		r.mergeCommands++
		return subprocess.Result{Stdout: "queued"}, nil
	}
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "/pulls/1732/commits"):
		// The shared-commit review gate (#2755) lists the pull request's
		// commits: a head-only pull request carries nothing else.
		return subprocess.Result{Stdout: `[{"sha":"head-1732"}]`}, nil
	case strings.Contains(joined, "/pulls/1732"):
		pr := r.poll.pr
		if r.recoveryPR != nil {
			pr = *r.recoveryPR
		}
		body := fmt.Sprintf(
			`{"number":%d,"title":%q,"state":%q,"merged":%t,"html_url":%q,"merge_commit_sha":%q,"mergeable":true,"head":{"ref":%q,"sha":%q},"base":{"ref":%q,"sha":%q}}`,
			pr.Number, pr.Title, pr.State, pr.Merged, pr.URL, pr.MergeSHA,
			pr.HeadRef, pr.HeadSHA, pr.BaseRef, pr.BaseSHA,
		)
		return subprocess.Result{Stdout: body}, nil
	case strings.Contains(joined, "/commits/head-1732/status"):
		return subprocess.Result{Stdout: `{"state":"success","statuses":[]}`}, nil
	case strings.Contains(joined, "/commits/head-1732/check-runs") && strings.Contains(joined, "--paginate"):
		return subprocess.Result{Stdout: `{"name":"build","status":"completed","conclusion":"success"}`}, nil
	case strings.Contains(joined, "/commits/head-1732/check-runs"):
		// The single-page ETag read (#3001) gets GitHub's own response shape.
		return subprocess.Result{Stdout: `{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}`}, nil
	case strings.Contains(joined, "/compare/"):
		return subprocess.Result{Stdout: `{"status":"ahead","ahead_by":1,"behind_by":0}`}, nil
	case len(args) >= 2 && args[0] == "pr" && args[1] == "checks":
		return subprocess.Result{Stdout: `[{"name":"build","state":"SUCCESS","bucket":"pass"}]`}, nil
	case strings.Contains(joined, "/statuses/head-1732"):
		return subprocess.Result{Stdout: `{"state":"pending","context":"gitmoot/merge-gate"}`}, nil
	default:
		return subprocess.Result{}, fmt.Errorf("unexpected production GitHub adapter call: %s", joined)
	}
}

func (*terminalPollGitHubRunner) LookPath(file string) (string, error) {
	return file, nil
}

type terminalPollMergeGateGit struct {
	updates []string
}

func (*terminalPollMergeGateGit) WorktreeClean(context.Context) (bool, error) {
	return true, nil
}

func (g *terminalPollMergeGateGit) UpdateBase(_ context.Context, remote, branch string) error {
	g.updates = append(g.updates, remote+"/"+branch)
	return nil
}

type terminalPollWorktreeCleaner struct {
	paths []string
}

func (c *terminalPollWorktreeCleaner) RemoveWorktree(_ context.Context, path string) error {
	c.paths = append(c.paths, path)
	return nil
}

type terminalPollNextTasks struct {
	taskIDs []string
}

func (n *terminalPollNextTasks) EnqueueNextTask(_ context.Context, taskID string) error {
	n.taskIDs = append(n.taskIDs, taskID)
	return nil
}

// An implementer-attribution gap is fixed by the seat that wrote the change,
// so it goes back to that seat, not up to the owner (owner decision
// 2026-10-08). A miss in the same decision that needs a human still goes up.
func TestMergeGateAttributionGapEscalatesToTheSeatNotTheOwner(t *testing.T) {
	store := daemonWorkerStore(t)
	gate := daemonMergeGate{Store: store, Home: daemonMergeGateLiveOrgHome(t)}
	const head = "6ad9eed75402ee3d75b021d2e79ceef6e113ac44"
	seatOnly, err := workflow.GateMissReason("review gate", workflow.ImplementerAttributionGapReason, head)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := gate.escalateMergeGateMiss(ctx, workflow.MergeRequest{Repo: "owner/repo", WorkflowID: "wf-seat"}, seatOnly); err != nil {
		t.Fatal(err)
	}
	notes, err := store.ListWorkflowNotes(ctx, "wf-seat", 0)
	if err != nil || len(notes) != 1 {
		t.Fatalf("notes = %+v err=%v, want one escalation", notes, err)
	}
	from, to, _, _, ok := workflow.ParseOrgEscalateNote(notes[0].Body)
	if !ok || to != "coordinator" || from != mergeGateSeatEscalationAuthor {
		t.Fatalf("escalation from=%q to=%q, want gitmoot -> coordinator (the seat), not the owner", from, to)
	}

	mixed, err := seatOnly.WithGateMiss("CI gate", workflow.LowRiskAutoMergeLeaveOpenPrefix+"head 6ad9eed reports no external CI", head)
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.escalateMergeGateMiss(ctx, workflow.MergeRequest{Repo: "owner/repo", WorkflowID: "wf-mixed"}, mixed); err != nil {
		t.Fatal(err)
	}
	notes, err = store.ListWorkflowNotes(ctx, "wf-mixed", 0)
	if err != nil || len(notes) != 2 {
		t.Fatalf("notes = %+v err=%v, want one seat and one owner escalation", notes, err)
	}
	byTo := map[string]string{}
	for _, note := range notes {
		_, to, _, question, ok := workflow.ParseOrgEscalateNote(note.Body)
		if !ok {
			t.Fatalf("unparseable note %q", note.Body)
		}
		byTo[to] = question
	}
	if !workflow.IsImplementerAttributionGap(byTo["coordinator"]) || strings.Contains(byTo["coordinator"], "no external CI") {
		t.Fatalf("seat escalation = %q, want only the attribution gap", byTo["coordinator"])
	}
	if workflow.IsImplementerAttributionGap(byTo["owner"]) || !strings.Contains(byTo["owner"], "no external CI") {
		t.Fatalf("owner escalation = %q, want only the human-merge miss", byTo["owner"])
	}
}

// The attribution gap means no implementer is recorded, so the note goes to the
// role that asked for the review, not to the deepest role whose scope matches.
func TestMergeGateAttributionGapGoesToTheReviewRequester(t *testing.T) {
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	content := config.DefaultConfig(paths) + `
[org.roles."owner"]
scope = ["*"]
[org.roles."lead"]
parent = "owner"
scope = ["acme/*"]
[org.roles."lead-pipe"]
parent = "lead"
scope = ["acme/*"]
`
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store := daemonWorkerStore(t)
	addReview := func(id, createdAt string, pullRequest int, role string) {
		payload, err := json.Marshal(map[string]any{
			"repo": "acme/tool", "pull_request": pullRequest, "acting_org_role": role,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateJob(ctx, db.Job{ID: id, Agent: "reviewer", Type: "review", State: "succeeded", Payload: string(payload), CreatedAt: createdAt}); err != nil {
			t.Fatal(err)
		}
	}
	addReview("review-1", "2026-12-25 08:00:00", 1, "lead")
	addReview("review-2", "2026-12-25 08:00:00", 2, "agy")
	// A review recorded from a session names who did it, not who asked.
	addReview("review-3", "2026-12-25 08:00:00", 4, "lead")
	addReview("session-review-4", "2026-12-25 09:00:00", 4, "lead-pipe")
	addReview("session-review-5", "2026-12-25 09:00:00", 5, "lead")
	reason, err := workflow.GateMissReason("review gate", workflow.ImplementerAttributionGapReason, "6ad9eed75402ee3d75b021d2e79ceef6e113ac44")
	if err != nil {
		t.Fatal(err)
	}
	gate := daemonMergeGate{Store: store, Home: paths.Home}
	for _, tc := range []struct {
		name        string
		pullRequest int
		wantTo      string
	}{
		{name: "requester role", pullRequest: 1, wantTo: "lead"},
		{name: "requester is not a role", pullRequest: 2, wantTo: "lead-pipe"},
		{name: "no review", pullRequest: 3, wantTo: "lead-pipe"},
		{name: "recorded review does not override the requester", pullRequest: 4, wantTo: "lead"},
		{name: "recorded review alone names no requester", pullRequest: 5, wantTo: "lead-pipe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workflowID := fmt.Sprintf("wf-requester-%d", tc.pullRequest)
			if err := gate.escalateMergeGateMiss(ctx, workflow.MergeRequest{Repo: "acme/tool", PullRequest: tc.pullRequest, WorkflowID: workflowID}, reason); err != nil {
				t.Fatal(err)
			}
			notes, err := store.ListWorkflowNotes(ctx, workflowID, 0)
			if err != nil || len(notes) != 1 {
				t.Fatalf("notes = %+v err=%v, want one escalation", notes, err)
			}
			if _, to, _, _, ok := workflow.ParseOrgEscalateNote(notes[0].Body); !ok || to != tc.wantTo {
				t.Fatalf("escalation to=%q, want %q", to, tc.wantTo)
			}
		})
	}
}

// #2605: themartianapp/herdrup PR #673 was implemented by herdr-app, but the CI
// escalation was sent from=herdrup-video, a deeper child sharing the exact repo
// scope that never touched the PR, so it reached herdr-app instead of jarvis.
// The PR's recorded owner role is the sender; the repo owner is only the
// fallback when no owner role is recorded.
func TestMergeGateEscalationIsFromThePullRequestOwnerRole(t *testing.T) {
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	content := config.DefaultConfig(paths) + `
[org.roles."owner"]
scope = ["*"]
[org.roles."jarvis"]
parent = "owner"
scope = ["*"]
[org.roles."herdr-app"]
parent = "jarvis"
scope = ["themartianapp/herdrup"]
[org.roles."herdrup-video"]
parent = "herdr-app"
scope = ["themartianapp/herdrup"]
`
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadOrg(paths); err != nil {
		t.Fatalf("LoadOrg: %v", err)
	}
	const repo = "themartianapp/herdrup"
	const head = "e52eb9630000000000000000000000000000beef"
	ctx := context.Background()
	store := daemonWorkerStore(t)
	addImplement := func(id string, pullRequest int, actingRole string) {
		payload, err := json.Marshal(map[string]any{
			"repo": repo, "pull_request": pullRequest, "acting_org_role": actingRole,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateJob(ctx, db.Job{ID: id, Agent: "codex", Type: "implement", State: "succeeded", Payload: string(payload)}); err != nil {
			t.Fatal(err)
		}
	}
	addImplement("session-implement-herdr-app-673", 673, "herdr-app")
	// The resolver falls back to the implementing agent's bare name, which is
	// not a role; that must not become the sender.
	addImplement("implement-no-role-674", 674, "")
	reason, err := workflow.GateMissReason("CI gate", `external CI check "mac-evidence/org-ios-sim-script-v1/ipad-script" is not successful`, head)
	if err != nil {
		t.Fatal(err)
	}
	gate := daemonMergeGate{Store: store, Home: paths.Home}

	for _, tc := range []struct {
		name        string
		pullRequest int
		wantFrom    string
		wantTo      string
	}{
		{name: "owner role recorded", pullRequest: 673, wantFrom: "herdr-app", wantTo: "jarvis"},
		{name: "agent name only falls back to repo owner", pullRequest: 674, wantFrom: "herdrup-video", wantTo: "herdr-app"},
		{name: "no owner falls back to repo owner", pullRequest: 675, wantFrom: "herdrup-video", wantTo: "herdr-app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workflowID := fmt.Sprintf("wf-%d", tc.pullRequest)
			if err := gate.escalateMergeGateMiss(ctx, workflow.MergeRequest{Repo: repo, PullRequest: tc.pullRequest, WorkflowID: workflowID}, reason); err != nil {
				t.Fatal(err)
			}
			notes, err := store.ListWorkflowNotes(ctx, workflowID, 0)
			if err != nil || len(notes) != 1 {
				t.Fatalf("notes = %+v err=%v, want one escalation", notes, err)
			}
			from, to, _, _, ok := workflow.ParseOrgEscalateNote(notes[0].Body)
			if !ok || from != tc.wantFrom || to != tc.wantTo {
				t.Fatalf("escalation from=%q to=%q, want %s -> %s", from, to, tc.wantFrom, tc.wantTo)
			}
		})
	}
}
