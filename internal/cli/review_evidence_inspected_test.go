package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/transcript"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #2483 (herdrup#587): a review summary claimed screenshot 12 was inspected
// while its tool calls never opened it. The daemon measures which pinned files
// the reviewer's own tool calls named, from the retained omp transcript, and
// the verdict prompt delivered to the requester names every file it never
// opened. A directory listing names no file, and a file whose name appears
// only inside a longer sandbox name ("01-first.png" in "04-01-first.png") was
// not opened.
func TestReviewVerdictWakeNamesPinnedEvidenceTheReviewerNeverOpened(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	worker := defaultJobWorker(store, io.Discard, home)

	// Production-length ids, so the delivered prompt's detail cut is real.
	const jobID = "local-review-gm-review-grok-18e3ec905c188fda-1"
	const head = "0123456789abcdef0123456789abcdef01234567"
	evidence := &workflow.ReviewEvidence{HeadSHA: head, Files: []workflow.ReviewEvidenceFile{
		{SandboxName: "01-first.png"}, {SandboxName: "02-skipped.png"},
		{SandboxName: "03-native.log"}, {SandboxName: "04-01-first.png"},
	}}
	dir := remoteReviewEvidenceDir
	lines := []string{
		`{"type":"tool_execution_start","toolCallId":"c1","toolName":"bash","args":{"command":"ls -la ` + dir + `"}}`,
		`{"type":"tool_execution_start","toolCallId":"c2","toolName":"read","args":{"path":"` + dir + `/04-01-first.png"}}`,
		`{"type":"tool_execution_start","toolCallId":"c3","toolName":"bash","args":{"command":"cd ` + dir + ` && grep -n PASS 03-native.log"}}`,
	}
	logPath := transcript.JobLogPath(paths.Logs, jobID)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	key, err := db.ReviewVerdictSubjectKey("themartianapp/herdrup", 587, head)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.SubscribeAwaitedFact(ctx, db.AwaitedFactSubscription{
		WaiterRole: "herdr-app", SubjectKind: db.AwaitedFactSubjectReviewVerdict,
		SubjectKey: key, Deadline: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	running, _ := json.Marshal(map[string]any{"repo": "themartianapp/herdrup", "pull_request": 587, "head_sha": head})
	if err := store.CreateJobWithEvent(ctx, db.Job{
		ID: jobID, Agent: "gm-review-grok", Type: "review", State: "running",
		Repo: "themartianapp/herdrup", PullRequest: 587, Payload: string(running),
	}, db.JobEvent{Kind: "running", Message: "started"}); err != nil {
		t.Fatal(err)
	}

	// The guard's inspect hook, exactly as the remote delivery calls it.
	guard := reviewEvidenceGuardAdapter{
		inner:  staticDeliveryAdapter{},
		verify: func(context.Context) error { return nil },
		inspect: func(ctx context.Context, agent runtime.Agent) {
			worker.recordReviewEvidenceInspection(ctx, jobID, evidence, runtime.OmpRuntime, 0)
		},
	}
	if _, err := guard.Deliver(ctx, runtime.Agent{Name: "gm-review-grok"}, runtime.Job{ID: jobID}); err != nil {
		t.Fatal(err)
	}

	verdict, _ := json.Marshal(map[string]any{
		"repo": "themartianapp/herdrup", "pull_request": 587, "head_sha": head,
		"result": map[string]any{"decision": "approved", "summary": "Screenshots inspected: 01, 02, 04"},
	})
	if changed, err := store.TransitionJobStatePayloadWithEvent(ctx, jobID, "running", "succeeded", string(verdict),
		db.JobEvent{Kind: "succeeded", Message: "verdict"}); err != nil || !changed {
		t.Fatalf("succeeded transition changed=%t err=%v", changed, err)
	}
	pending, err := store.ListWakeOutbox(ctx, db.WakeOutboxStatePending)
	if err != nil {
		t.Fatal(err)
	}
	var obligations []db.WakeOutboxObligation
	for _, wake := range pending {
		obligations = append(obligations, db.WakeOutboxObligation{
			ID: wake.ID, SourceKind: wake.SourceKind, SourceID: wake.SourceID,
			TargetRole: wake.TargetRole, CoalesceKey: wake.CoalesceKey, CreatedAt: wake.CreatedAt,
		})
	}
	if len(obligations) != 1 {
		t.Fatalf("pending wakes = %+v, want the one verdict wake", pending)
	}
	event, err := wakeOutboxEvent(obligations, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	// What the requester's seat actually receives.
	prompt := eventRuleWakePrompt("fact", event)
	if !strings.Contains(prompt, "verdict approved; reviewer never opened 2 pinned evidence file(s): 01-first.png, 02-skipped.png") ||
		strings.Contains(prompt, "03-native.log") {
		t.Fatalf("delivered verdict prompt = %q, want exactly 01-first.png and 02-skipped.png named as never opened", prompt)
	}
	// The same wake can instead reach the seat through a turn hook, which
	// shows a truncated preview of the inbox message (#2489 review).
	messages, err := store.ListMessages(ctx, "herdr-app", 0, 10)
	if err != nil || len(messages) != 1 {
		t.Fatalf("inbox = %+v err=%v, want the one verdict message", messages, err)
	}
	const lead = "verdict approved; reviewer never opened 2 pinned evidence file(s)"
	if !strings.HasPrefix(messages[0].Body, lead) {
		t.Fatalf("inbox body = %q, want it to start with the alert", messages[0].Body)
	}
	hook := renderTurnHookContext(turnHookUserPromptSubmit, "herdr-app", []db.WakeOutboxObligation{{
		ID: obligations[0].ID, MessageID: messages[0].ID, MessageKind: messages[0].Kind,
		MessageSender: messages[0].Sender, MessageBody: messages[0].Body,
	}}, false)
	if !strings.Contains(hook, lead) {
		t.Fatalf("turn-hook text = %q, want the alert", hook)
	}
}

// A transcript with a hole cannot show that a file was never opened. Every turn
// of the attempt that gave the verdict counts, an earlier lost one does not
// (#3265).
func TestEvidenceInspectionReportsNoUnopenedFileOverATranscriptGap3265(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	worker := defaultJobWorker(store, io.Discard, home)
	evidence := &workflow.ReviewEvidence{Files: []workflow.ReviewEvidenceFile{{SandboxName: "01-a.png"}, {SandboxName: "02-b.png"}}}
	const (
		session = `{"type":"session","id":"s"}` + "\n"
		openA   = `{"type":"tool_execution_start","toolCallId":"c1","toolName":"read","args":{"path":"01-a.png"}}` + "\n"
		openB   = `{"type":"tool_execution_start","toolCallId":"c2","toolName":"read","args":{"path":"02-b.png"}}` + "\n"
		gap     = `{"type":"message_en` + "\n" + subprocess.OutputGapNotice + "\n"
	)
	a, b, none := []string{"01-a.png"}, []string{"02-b.png"}, []string{}
	for i, test := range []struct {
		name, lost        string
		turns             []string
		opened, notOpened []string
	}{
		{"whole", "", []string{session + openA}, a, b},
		{"gap", "", []string{session + openA + gap}, a, none},
		{"lost attempt, then a log past its bounds", session + openB, []string{session + openA + transcript.JobLogTruncatedMarker}, a, none},
		{"lost attempt with a gap", session + openB + gap, []string{session + openA}, a, b},
		{"lost attempt, then no capture: nothing recorded", session + openB, []string{""}, nil, nil},
		{"repair turn", "", []string{session + openA + openB, session}, []string{"01-a.png", "02-b.png"}, none},
		{"repair turn after a gap", "", []string{session + openA + gap, session}, a, none},
	} {
		t.Run(test.name, func(t *testing.T) {
			jobID := fmt.Sprintf("job-%d", i)
			if err := store.CreateJob(ctx, db.Job{ID: jobID, Agent: "reviewer", Type: "review", State: "running", Payload: "{}"}); err != nil {
				t.Fatal(err)
			}
			logPath := transcript.JobLogPath(paths.Logs, jobID)
			if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(logPath, []byte(test.lost), 0o600); err != nil {
				t.Fatal(err)
			}
			adapter := worker.guardRemoteReviewEvidence(&logTurnsAdapter{path: logPath, turns: test.turns}, emptyExecBackend{},
				&execbackend.Instance{ID: "sandbox"}, jobID, workflow.JobPayload{ReviewEvidence: evidence})
			for range test.turns {
				if _, err := adapter.Deliver(ctx, runtime.Agent{Name: "reviewer", Runtime: runtime.OmpRuntime}, runtime.Job{ID: jobID}); err != nil {
					t.Fatal(err)
				}
			}
			events, err := store.ListJobEvents(ctx, jobID)
			if err != nil {
				t.Fatal(err)
			}
			var got reviewEvidenceInspection
			for _, event := range events {
				if event.Kind == db.ReviewEvidenceInspectedEventKind {
					if err := json.Unmarshal([]byte(event.Message), &got); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !slices.Equal(got.Opened, test.opened) || !slices.Equal(got.NotOpened, test.notOpened) {
				t.Fatalf("inspection = %+v, want %v opened and %v not opened", got, test.opened, test.notOpened)
			}
		})
	}
}

// #2489 review: with many unopened files and the longest valid subject key and
// role, the decision word and count must still reach the requester. Worst
// case: 32 unopened files with long names, a 39-char owner and 100-char repo
// (GitHub maxima), purpose architecture with a 64-char part, and a 182-char
// role. The alert leads the delivered entry, ahead of the key.
func TestUnopenedEvidenceLeadKeepsTheDecisionInsideTheWakeCut(t *testing.T) {
	notOpened := make([]string, workflow.ReviewEvidenceMaxFiles)
	for i := range notOpened {
		notOpened[i] = fmt.Sprintf("%02d-%s.png", i+1, strings.Repeat("A1B2C3D4-", 6))
	}
	const head = "0123456789abcdef0123456789abcdef01234567"
	const jobID = "local-review-gm-review-grok-18e3ec905c188fda-1"
	role := strings.Repeat("r", 182)
	key := strings.Repeat("o", 39) + "/" + strings.Repeat("p", 100) + "#1@" + head + "|architecture:" + strings.Repeat("x", 64)
	payload, _ := json.Marshal(db.AwaitedFactWakePayload{
		ID: 4123, WaiterRole: role, SubjectKind: db.AwaitedFactSubjectReviewVerdict,
		SubjectKey: key, State: db.AwaitedFactStateSatisfied, JobID: jobID,
		Detail: "review verdict changes_requested from gm-review-grok job " + jobID + " at head " + head + "; findings=3 executed_checks=0 evidence=static_only; inspect with gitmoot job show " + jobID,
		Alert:  db.ReviewEvidenceUnopenedLead("changes_requested", notOpened),
	})
	event, err := wakeOutboxEvent([]db.WakeOutboxObligation{{
		ID: 1, SourceKind: db.WakeOutboxSourceAwaitedFact, SourceID: string(payload),
		TargetRole: role, CoalesceKey: "fact:" + role, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	prompt := eventRuleWakePrompt("fact", event)
	for _, want := range []string{"verdict changes_requested", "reviewer never opened 32 pinned evidence file(s)", notOpened[0]} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("delivered prompt lost %q: %q", want, prompt)
		}
	}
}

// logTurnsAdapter appends the next of turns to the job log on every delivery.
type logTurnsAdapter struct {
	path  string
	turns []string
}

func (a *logTurnsAdapter) Deliver(context.Context, runtime.Agent, runtime.Job) (runtime.Result, error) {
	log, err := os.OpenFile(a.path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return runtime.Result{}, err
	}
	defer log.Close()
	_, err = log.WriteString(a.turns[0])
	a.turns = a.turns[1:]
	return runtime.Result{}, err
}

// emptyExecBackend runs every command successfully with no output, which reads
// back as the empty pin the fixtures carry.
type emptyExecBackend struct{ execbackend.ExecutionBackend }

func (emptyExecBackend) Exec(context.Context, *execbackend.Instance, execbackend.Command) (execbackend.Stream, error) {
	return emptyExecStream{}, nil
}

type emptyExecStream struct{}

func (emptyExecStream) Wait() (execbackend.ExecResult, error) { return execbackend.ExecResult{}, nil }

type staticDeliveryAdapter struct{}

func (staticDeliveryAdapter) Deliver(context.Context, runtime.Agent, runtime.Job) (runtime.Result, error) {
	return runtime.Result{}, nil
}
