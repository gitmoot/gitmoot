package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #1945 and #3084: THE REVIEW-VERDICT WAKE ANNOUNCES A FOLDED VERDICT AS A FOLD.
//
// #1945 measured a wake that said a bare `approved` while the job row recorded
// `changes_requested`, which suppressed the reflex to reread the row. The fix
// announced the recorded word instead, and #3084 measured the opposite cost: a
// bare `changes_requested` for a verdict the merge gate had already passed sent
// seats into fix rounds nobody needed (141 runs after P2/P3-only verdicts and
// 205 after folds, Dec 1-9). The wake now carries the awaited fact's label
// (#2925): "approved (folded from changes_requested: <reason>)".
//
// THIS TEST LIVES AT THE PRODUCTION EVENT-TO-WAKE PATH, not on a helper. It
// drives the real engine to a review terminal through the real mailbox, takes
// the event from the injected sink the daemon uses, and renders it with
// eventRuleWakePrompt, the same function the daemon calls. The blocking bar is
// installed by applyReviewPolicy from a real config file rather than by setting
// the field, so the configuration half is production too.
func TestReviewVerdictWakeAnnouncesAFoldedVerdictAsAFold(t *testing.T) {
	ctx := context.Background()
	sink, event := runReviewVerdictWakeFixture(t, ctx, reviewVerdictFixture{
		jobID: "review-1945", pullRequest: 1945, taskID: "task-1945",
		// P3 is BELOW the configured P1 bar, so the gate folds this recorded
		// changes_requested to an approval.
		decision: "changes_requested", severity: "P3",
		blockingSeverity: "P1",
	})

	if event.Cause != events.EventCauseReviewVerdict {
		t.Fatalf("event cause = %q, want %q (all=%+v)", event.Cause, events.EventCauseReviewVerdict, sink.events)
	}
	const want = "approved (folded from changes_requested: P3 is below the blocking severity P1)"
	if event.ReviewDecision != want {
		t.Fatalf("event.ReviewDecision = %q, want %q", event.ReviewDecision, want)
	}
	prompt := eventRuleWakePrompt(eventRuleKindReviewVerdict, event)
	if !strings.Contains(prompt, "gitmoot review verdict "+want+" for ") {
		t.Fatalf("wake prompt does not announce the fold: %q", prompt)
	}
}

// SHOULD-SUCCEED CONTROL: a genuinely approved review still announces approved.
// Without this a mutant that hardcoded "changes_requested" would satisfy the
// regression above while making every wake wrong in the other direction.
func TestReviewVerdictWakeStillAnnouncesGenuineApproved(t *testing.T) {
	ctx := context.Background()
	_, event := runReviewVerdictWakeFixture(t, ctx, reviewVerdictFixture{
		jobID: "review-approved", pullRequest: 1946, taskID: "task-1946",
		decision: "approved", severity: "", blockingSeverity: "P1",
	})

	if event.ReviewDecision != "approved" {
		t.Fatalf("event.ReviewDecision = %q, want approved", event.ReviewDecision)
	}
	prompt := eventRuleWakePrompt(eventRuleKindReviewVerdict, event)
	if !strings.Contains(prompt, "approved") || strings.Contains(prompt, "changes_requested") {
		t.Fatalf("a genuine approval must still announce approved: %q", prompt)
	}
}

// What the wake announces for each verdict: a folded one names the fold, a
// blocking one keeps the reviewer's changes_requested (the seat owes a fix),
// and an approval stays approved. The P2 rows pin that the fold follows the
// repository's blocking severity rather than a fixed list (#3084).
func TestReviewVerdictWakeVocabulary(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name             string
		decision         string
		severity         string
		blockingSeverity string
		want             string
	}{
		{"below bar folds, the fold is announced", "changes_requested", "P3", "P1", "approved (folded from changes_requested: P3 is below the blocking severity P1)"},
		{"P2 below a P1 bar folds too", "changes_requested", "P2", "P1", "approved (folded from changes_requested: P2 is below the blocking severity P1)"},
		{"at bar blocks, recorded word announced", "changes_requested", "P1", "P1", "changes_requested"},
		{"P2 at a P2 bar blocks", "changes_requested", "P2", "P2", "changes_requested"},
		{"approved stays approved", "approved", "", "P1", "approved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, event := runReviewVerdictWakeFixture(t, ctx, reviewVerdictFixture{
				jobID: "review-vocab", pullRequest: 1948, taskID: "task-1948",
				decision: tc.decision, severity: tc.severity, blockingSeverity: tc.blockingSeverity,
			})
			if event.ReviewDecision != tc.want {
				t.Fatalf("announced %q, want %q", event.ReviewDecision, tc.want)
			}
		})
	}
}

type reviewVerdictFixture struct {
	jobID            string
	pullRequest      int
	taskID           string
	decision         string
	severity         string
	blockingSeverity string
}

func runReviewVerdictWakeFixture(t *testing.T, ctx context.Context, fx reviewVerdictFixture) (*recordingSink, events.Event) {
	t.Helper()
	sink, event, ok := reviewVerdictWakeRun(t, ctx, fx)
	if !ok {
		t.Fatalf("no review-verdict event was emitted; all=%+v", sink.events)
	}
	return sink, event
}

// reviewVerdictWakeRun drives the REAL engine over the REAL mailbox to a review
// terminal and returns the emitted event. Nothing here stubs the decision path:
// the blocking bar arrives through applyReviewPolicy reading a config file, and
// the verdict arrives as adapter output parsed into the job payload.
func reviewVerdictWakeRun(t *testing.T, ctx context.Context, fx reviewVerdictFixture) (*recordingSink, events.Event, bool) {
	t.Helper()
	home := t.TempDir()
	root := config.PathsForHome(home).Home
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "[review]\nblocking_severity = \"" + fx.blockingSeverity + "\"\n"
	if err := os.WriteFile(filepath.Join(root, config.ConfigName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	store := daemonWorkerStore(t)
	checkout := t.TempDir()
	seedDaemonWorkerRepo(t, store, "owner/repo", checkout)
	seedDaemonWorkerAgent(t, store, "audit", runtime.ShellRuntime, "printf ok", []string{"review"}, "owner/repo")

	sink := &recordingSink{}
	engine := workflow.Engine{Store: store, EventSink: sink}
	applyReviewPolicy(&engine, rootConfigFile(root))

	mailbox := workflow.NewMailbox(store)
	if _, err := mailbox.Enqueue(ctx, workflow.JobRequest{
		ID: fx.jobID, Agent: "audit", Action: "review", Repo: "owner/repo",
		Branch: "task-branch", PullRequest: fx.pullRequest, HeadSHA: "head1945",
		TaskID: fx.taskID, TaskTitle: "Review", LeadAgent: "author",
		Reviewers: []string{"audit"}, ReviewRound: "review-1",
		Sender: "local", ActingOrgRole: "requester",
	}); err != nil {
		t.Fatalf("Enqueue returned error: %v", err)
	}

	output := `{"gitmoot_result":{"decision":"` + fx.decision + `","severity":"` + fx.severity +
		`","summary":"verdict summary","findings":[],"changes_made":[],"tests_run":["go test ./... ok"],"needs":[]}}`
	adapter := &cliWorkerFakeAdapter{output: output}

	if _, err := engine.RunJob(ctx, fx.jobID, runtime.Agent{
		Name: "audit", Runtime: runtime.ShellRuntime, RuntimeRef: "printf ok",
		RepoScope: "owner/repo", Role: "reviewer",
	}, adapter); err != nil {
		t.Fatalf("RunJob returned error: %v", err)
	}

	for _, ev := range sink.events {
		if ev.Cause == events.EventCauseReviewVerdict {
			return sink, ev, true
		}
	}
	return sink, events.Event{}, false
}
