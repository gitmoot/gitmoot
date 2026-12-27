package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
)

func TestRunWorkflowAutoSettleOnce(t *testing.T) {
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+`
[workflow]
auto_settle_after = "24h"
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	seedWorkflowAutoSettleCLI(t, store, "release/merged", 41, "merged")
	seedWorkflowAutoSettleCLI(t, store, "release/open", 42, "open")
	now := time.Now().UTC().Add(72 * time.Hour)

	var stdout bytes.Buffer
	if err := runWorkflowAutoSettleOnce(ctx, paths, store, now, newWorkflowAutoSettleRetries(), &stdout); err != nil {
		t.Fatalf("runWorkflowAutoSettleOnce: %v", err)
	}
	if got := stdout.String(); !strings.Contains(got, "auto-settled campaign release/merged") ||
		strings.Contains(got, "auto-settled campaign release/open") {
		t.Fatalf("stdout = %q", got)
	}
	meta, err := store.GetWorkflowMeta(ctx, "release/merged")
	if err != nil || meta.Status != string(db.WorkflowStatusSettled) {
		t.Fatalf("merged workflow meta = %+v, err=%v", meta, err)
	}
	notes, err := store.ListWorkflowNotes(ctx, "release/merged", 0)
	if err != nil || len(notes) != 2 ||
		notes[1].Body != "[auto:workflow:settled] merged/closed PRs, quiet ≥ 24h0m0s" {
		t.Fatalf("merged workflow notes = %+v, err=%v", notes, err)
	}
	allMeta, err := store.ListWorkflowMeta(ctx)
	if err != nil {
		t.Fatalf("ListWorkflowMeta: %v", err)
	}
	if open := allMeta["release/open"]; open.Status == string(db.WorkflowStatusSettled) {
		t.Fatalf("open workflow unexpectedly settled: %+v", open)
	}

	seedWorkflowAutoSettleCLI(t, store, "release/disabled", 43, "merged")
	if err := os.WriteFile(paths.ConfigFile, []byte(`
[workflow]
auto_settle_after = "0"
`), 0o600); err != nil {
		t.Fatalf("write disabled config: %v", err)
	}
	stdout.Reset()
	if err := runWorkflowAutoSettleOnce(ctx, paths, store, now, newWorkflowAutoSettleRetries(), &stdout); err != nil {
		t.Fatalf("disabled runWorkflowAutoSettleOnce: %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("disabled stdout = %q", stdout.String())
	}
	allMeta, err = store.ListWorkflowMeta(ctx)
	if err != nil {
		t.Fatalf("ListWorkflowMeta after disabled sweep: %v", err)
	}
	if disabled := allMeta["release/disabled"]; disabled.Status == string(db.WorkflowStatusSettled) {
		t.Fatalf("disabled workflow unexpectedly settled: %+v", disabled)
	}
}

func TestRunGhostSessionJobReaperOnceUsesLifecyclePolicy(t *testing.T) {
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(`
[workflow]
auto_settle_after = "24h"
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	if err := store.CreateExternallyDrivenJobWithEvent(ctx, db.Job{
		ID:    "session-stale",
		Agent: "coordinator",
		Type:  "ask",
		State: "running",
	}, db.JobEvent{Kind: "running", Message: "job started"}); err != nil {
		t.Fatalf("CreateExternallyDrivenJobWithEvent: %v", err)
	}

	var stdout bytes.Buffer
	if err := runGhostSessionJobReaperOnce(ctx, paths, store, time.Now().UTC().Add(48*time.Hour), &stdout); err != nil {
		t.Fatalf("runGhostSessionJobReaperOnce: %v", err)
	}
	if !strings.Contains(stdout.String(), "reaped ghost session job session-stale") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	job, err := store.GetJob(ctx, "session-stale")
	if err != nil || job.State != "cancelled" {
		t.Fatalf("job = %+v, err=%v", job, err)
	}
	events, err := store.ListJobEvents(ctx, "session-stale")
	if err != nil || len(events) != 2 || events[1].Kind != "cancelled" ||
		events[1].Message != "reaped: no activity for >24h0m0s (workflow status: none)" {
		t.Fatalf("events = %+v, err=%v", events, err)
	}

	if err := os.WriteFile(paths.ConfigFile, []byte(`
[workflow]
auto_settle_after = "0"
`), 0o600); err != nil {
		t.Fatalf("write disabled config: %v", err)
	}
	for _, job := range []db.Job{
		{ID: "session-disabled-age", Agent: "coordinator", Type: "ask", State: "running"},
		{ID: "session-disabled-settled", Agent: "coordinator", Type: "ask", State: "running", Payload: `{"workflow_id":"release/done"}`},
	} {
		if err := store.CreateExternallyDrivenJobWithEvent(ctx, job, db.JobEvent{Kind: "running", Message: "job started"}); err != nil {
			t.Fatalf("CreateExternallyDrivenJobWithEvent(%s): %v", job.ID, err)
		}
	}
	if _, err := store.InsertWorkflowNoteWithMeta(ctx,
		db.WorkflowNote{WorkflowID: "release/done", Author: "operator", Body: "done"},
		db.WorkflowMeta{Status: string(db.WorkflowStatusDone), StatusSet: true}); err != nil {
		t.Fatalf("InsertWorkflowNoteWithMeta: %v", err)
	}
	stdout.Reset()
	if err := runGhostSessionJobReaperOnce(ctx, paths, store, time.Now().UTC().Add(72*time.Hour), &stdout); err != nil {
		t.Fatalf("disabled runGhostSessionJobReaperOnce: %v", err)
	}
	disabledAge, err := store.GetJob(ctx, "session-disabled-age")
	if err != nil || disabledAge.State != "running" {
		t.Fatalf("disabled age job = %+v, err=%v", disabledAge, err)
	}
	settled, err := store.GetJob(ctx, "session-disabled-settled")
	if err != nil || settled.State != "cancelled" {
		t.Fatalf("settled job = %+v, err=%v", settled, err)
	}
	if strings.Contains(stdout.String(), "session-disabled-age") ||
		!strings.Contains(stdout.String(), "session-disabled-settled") {
		t.Fatalf("disabled stdout = %q", stdout.String())
	}
}

func TestRunGhostSessionJobReaperOnceMalformedConfigPreservesTerminalSignal(t *testing.T) {
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(`
[workflow]
auto_settle_after = "not-a-duration"
`), 0o600); err != nil {
		t.Fatalf("write malformed config: %v", err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	for _, job := range []db.Job{
		{ID: "session-malformed-age", Agent: "coordinator", Type: "ask", State: "running"},
		{ID: "session-malformed-settled", Agent: "coordinator", Type: "ask", State: "running", Payload: `{"workflow_id":"release/settled"}`},
	} {
		if err := store.CreateExternallyDrivenJobWithEvent(ctx, job, db.JobEvent{Kind: "running", Message: "job started"}); err != nil {
			t.Fatalf("CreateExternallyDrivenJobWithEvent(%s): %v", job.ID, err)
		}
	}
	if _, err := store.InsertWorkflowNoteWithMeta(ctx,
		db.WorkflowNote{WorkflowID: "release/settled", Author: "operator", Body: "settled"},
		db.WorkflowMeta{Status: string(db.WorkflowStatusSettled), StatusSet: true}); err != nil {
		t.Fatalf("InsertWorkflowNoteWithMeta: %v", err)
	}

	var stdout bytes.Buffer
	if err := runGhostSessionJobReaperOnce(ctx, paths, store, time.Now().UTC().Add(48*time.Hour), &stdout); err != nil {
		t.Fatalf("runGhostSessionJobReaperOnce: %v", err)
	}
	if got := stdout.String(); !strings.Contains(got, "ghost session-job reaper config error:") ||
		!strings.Contains(got, "age-based reaping disabled for this sweep") ||
		!strings.Contains(got, "reaped ghost session job session-malformed-settled") ||
		strings.Contains(got, "reaped ghost session job session-malformed-age") {
		t.Fatalf("stdout = %q", got)
	}
	ageOnly, err := store.GetJob(ctx, "session-malformed-age")
	if err != nil || ageOnly.State != "running" {
		t.Fatalf("age-only job = %+v, err=%v", ageOnly, err)
	}
	settled, err := store.GetJob(ctx, "session-malformed-settled")
	if err != nil || settled.State != "cancelled" {
		t.Fatalf("settled job = %+v, err=%v", settled, err)
	}
	events, err := store.ListJobEvents(ctx, "session-malformed-settled")
	if err != nil || len(events) != 2 || events[1].Kind != "cancelled" ||
		events[1].Message != "reaped: parent workflow release/settled settled" {
		t.Fatalf("settled events = %+v, err=%v", events, err)
	}
}

func seedWorkflowAutoSettleCLI(t *testing.T, store *db.Store, workflowID string, pullRequest int, prState string) {
	t.Helper()
	ctx := context.Background()
	payload := fmt.Sprintf(`{"repo":"acme/widget","workflow_id":%q,"pull_request":%d}`, workflowID, pullRequest)
	if err := store.CreateJob(ctx, db.Job{
		ID:      fmt.Sprintf("job-%d", pullRequest),
		Agent:   "shell-worker",
		Type:    "ask",
		State:   "succeeded",
		Payload: payload,
	}); err != nil {
		t.Fatalf("CreateJob(%s): %v", workflowID, err)
	}
	if _, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{
		WorkflowID: workflowID,
		Author:     "operator",
		Body:       "old human checkpoint",
	}); err != nil {
		t.Fatalf("InsertWorkflowNote(%s): %v", workflowID, err)
	}
	if err := store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: "acme/widget",
		Number:       int64(pullRequest),
		URL:          fmt.Sprintf("https://example.invalid/acme/widget/pull/%d", pullRequest),
		HeadBranch:   fmt.Sprintf("feature/%d", pullRequest),
		BaseBranch:   "main",
		State:        prState,
	}); err != nil {
		t.Fatalf("UpsertPullRequest(%d): %v", pullRequest, err)
	}
}

func TestRunWorkflowAutoSettleOnceBoundsBrokenRow(t *testing.T) {
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+`
[workflow]
auto_settle_after = "24h"
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()

	seedWorkflowAutoSettleCLI(t, store, "release/broken", 101, "merged")
	seedWorkflowAutoSettleCLI(t, store, "release/healthy", 102, "merged")
	seedWorkflowAutoSettleCLI(t, store, "release/transient", 103, "merged")
	seedWorkflowAutoSettleCLI(t, store, "release/store-err", 104, "merged")

	// Simulate a permanent per-row settle error for release/broken and a
	// temporary one for release/transient using real SQLite triggers.
	if err := store.ExecForTest(ctx, `
CREATE TRIGGER fail_settle_broken
BEFORE INSERT ON workflow_notes
WHEN NEW.workflow_id = 'release/broken' AND NEW.body LIKE '[auto:workflow:settled]%'
BEGIN
	SELECT RAISE(ABORT, 'simulated per-row settle failure');
END;
CREATE TRIGGER fail_settle_transient
BEFORE INSERT ON workflow_notes
WHEN NEW.workflow_id = 'release/transient' AND NEW.body LIKE '[auto:workflow:settled]%'
BEGIN
	SELECT RAISE(ABORT, 'simulated transient settle failure');
END;`); err != nil {
		t.Fatalf("create triggers: %v", err)
	}

	state := newWorkflowAutoSettleRetries()
	now := time.Now().UTC().Add(72 * time.Hour)
	var stdout bytes.Buffer

	// Tick 1: healthy settles immediately; broken and transient fail attempt 1.
	if err := runWorkflowAutoSettleOnce(ctx, paths, store, now, state, &stdout); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if meta, err := store.GetWorkflowMeta(ctx, "release/healthy"); err != nil || meta.Status != string(db.WorkflowStatusSettled) {
		t.Fatalf("healthy workflow meta = %+v, err=%v; want settled", meta, err)
	}
	if !strings.Contains(stdout.String(), "campaign auto-settle release/broken error (attempt 1/5") {
		t.Fatalf("tick 1 stdout missing broken attempt 1: %q", stdout.String())
	}

	// Clear the transient trigger, then tick BEFORE backoff elapses: neither
	// broken nor transient should be retried while paused.
	if err := store.ExecForTest(ctx, `DROP TRIGGER fail_settle_transient;`); err != nil {
		t.Fatalf("drop transient trigger: %v", err)
	}
	stdout.Reset()
	if err := runWorkflowAutoSettleOnce(ctx, paths, store, now.Add(time.Minute), state, &stdout); err != nil {
		t.Fatalf("paused tick: %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("paused tick should not retry before backoff: stdout=%q", stdout.String())
	}

	// Tick 2 (after the base pause): transient recovers and settles; broken fails again.
	now = now.Add(workflowAutoSettleBasePause + time.Second)
	stdout.Reset()
	if err := runWorkflowAutoSettleOnce(ctx, paths, store, now, state, &stdout); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if meta, err := store.GetWorkflowMeta(ctx, "release/transient"); err != nil || meta.Status != string(db.WorkflowStatusSettled) {
		t.Fatalf("transient workflow meta = %+v, err=%v; want settled", meta, err)
	}
	if !strings.Contains(stdout.String(), "campaign auto-settle release/broken error (attempt 2/5") {
		t.Fatalf("tick 2 stdout missing broken attempt 2: %q", stdout.String())
	}

	// The remaining attempts, each after the longest pause: broken is parked.
	stdout.Reset()
	for attempt := 3; attempt <= workflowAutoSettleMaxAttempts; attempt++ {
		now = now.Add(workflowAutoSettleMaxPause)
		if err := runWorkflowAutoSettleOnce(ctx, paths, store, now, state, &stdout); err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	if !strings.Contains(stdout.String(), "campaign auto-settle release/broken parked after 5 failed attempts") {
		t.Fatalf("stdout missing parked line: %q", stdout.String())
	}
	meta, err := store.GetWorkflowMeta(ctx, "release/broken")
	if err != nil || meta.Status != string(db.WorkflowStatusParked) {
		t.Fatalf("broken workflow meta = %+v, err=%v; want parked", meta, err)
	}
	notes, err := store.ListWorkflowNotes(ctx, "release/broken", 0)
	if err != nil {
		t.Fatalf("ListWorkflowNotes: %v", err)
	}
	foundNote := false
	for _, n := range notes {
		if n.Author == db.WorkflowAutoNoteAuthor && strings.HasPrefix(n.Body, "[auto:workflow:settle_failed]") {
			foundNote = true
			break
		}
	}
	if !foundNote {
		t.Fatalf("broken workflow notes missing [auto:workflow:settle_failed]: %+v", notes)
	}
	candidates, err := store.ListWorkflowAutoSettleCandidates(ctx)
	if err != nil {
		t.Fatalf("ListWorkflowAutoSettleCandidates: %v", err)
	}
	for _, c := range candidates {
		if c.WorkflowID == "release/broken" {
			t.Fatalf("parked workflow release/broken is still selectable in candidates")
		}
	}

	// Many subsequent ticks produce zero retries or log output for release/broken.
	for i := 0; i < 5; i++ {
		now = now.Add(time.Hour)
		stdout.Reset()
		if err := runWorkflowAutoSettleOnce(ctx, paths, store, now, state, &stdout); err != nil {
			t.Fatalf("post-park tick %d: %v", i, err)
		}
		if strings.Contains(stdout.String(), "release/broken") {
			t.Fatalf("post-park tick %d still touched release/broken: %q", i, stdout.String())
		}
	}

	// Store-wide error (canceled context) must not park a workflow.
	seedWorkflowAutoSettleCLI(t, store, "release/cancel-safe", 105, "merged")
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	for i := 0; i < 5; i++ {
		_ = runWorkflowAutoSettleOnce(canceledCtx, paths, store, now.Add(time.Duration(i)*time.Hour), state, &stdout)
	}
	allMeta, err := store.ListWorkflowMeta(ctx)
	if err != nil {
		t.Fatalf("ListWorkflowMeta: %v", err)
	}
	if got := allMeta["release/cancel-safe"].Status; got == string(db.WorkflowStatusParked) {
		t.Fatalf("store-wide error parked release/cancel-safe")
	}
}
