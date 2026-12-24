package workflow

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/subprocess"
)

// #3032 review round 3: the recorded process exit must reach the classifier
// through Mailbox.Run itself, on the first delivery and on a repair delivery.
// A real omp process that exits 0 after a failed turn whose message ends in
// "exit status 131" was not killed: its stored diagnostics say exit 0 and no
// delivery_signal_kill event is written. Dropping the diagnostics at either
// call site makes the text read as SIGQUIT and fails this test.
func TestMailboxRunDoesNotRecordAKillForAnOmpThatExitedZero(t *testing.T) {
	failedTurn := `{"type":"session","id":"01a00000-0000-7000-8000-000000003032"}` + "\n" +
		`{"type":"message_end","message":{"role":"assistant","content":[],"provider":"kimi-code","model":"k3","stopReason":"error","errorMessage":"worker reported: exit status 131"}}` + "\n" +
		`{"type":"agent_end","isTerminal":true}` + "\n"
	noEnvelope := `{"type":"session","id":"01a00000-0000-7000-8000-000000003032"}` + "\n" +
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":` + strconv.Quote("reviewed, no envelope") +
		`}],"provider":"kimi-code","model":"k3","usage":{"input":1,"output":1},"stopReason":"stop"}}` + "\n" +
		`{"type":"agent_end","isTerminal":true}` + "\n"
	for _, tc := range []struct {
		name    string
		streams []string
	}{
		{name: "first delivery", streams: []string{failedTurn}},
		{name: "repair delivery", streams: []string{noEnvelope, failedTurn}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			script := "#!/bin/sh\nn=$(cat calls 2>/dev/null || echo 0)\nn=$((n+1))\necho $n > calls\n"
			for i, stream := range tc.streams {
				script += "if [ $n -eq " + strconv.Itoa(i+1) + " ]; then\ncat <<'EOF'\n" + stream + "EOF\nexit 0\nfi\n"
			}
			script += "exit 0\n"
			if err := os.WriteFile(filepath.Join(dir, "omp"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

			store := openTestStore(t)
			mailbox := Mailbox{store: store}
			if _, err := mailbox.Enqueue(ctx, JobRequest{ID: "omp-exit-zero", Agent: "reviewer", Action: "review", Repo: "gitmoot/gitmoot", Model: "kimi-code/k3"}); err != nil {
				t.Fatal(err)
			}
			agent := runtime.Agent{Name: "reviewer", Role: "reviewer", Runtime: runtime.OmpRuntime}
			if _, err := mailbox.Run(ctx, "omp-exit-zero", agent, runtime.OmpAdapter{Dir: dir, Runner: subprocess.ExecRunner{}}); err == nil {
				t.Fatal("Run succeeded; want the failed turn to fail the delivery")
			} else if !strings.HasSuffix(err.Error(), "exit status 131") {
				t.Fatalf("Run error = %q; want suffix %q so the text fallback is exercised", err.Error(), "exit status 131")
			}
			calls, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil || string(calls) != strconv.Itoa(len(tc.streams))+"\n" {
				t.Fatalf("omp ran %q times (%v); want %d", calls, err, len(tc.streams))
			}
			job, err := store.GetJob(ctx, "omp-exit-zero")
			if err != nil {
				t.Fatal(err)
			}
			payload, err := DecodeJobPayloadForDisplay([]byte(job.Payload))
			if err != nil {
				t.Fatal(err)
			}
			if diag := payload.FailureDiagnostics; diag == nil || diag.ExitCode == nil || *diag.ExitCode != 0 {
				t.Fatalf("stored failure diagnostics = %+v; want exit code 0", diag)
			}
			events, err := store.ListJobEvents(ctx, "omp-exit-zero")
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if event.Kind == DeliverySignalKilledEvent {
					t.Fatalf("an omp that exited 0 was recorded as killed: %+v", event)
				}
			}
		})
	}
}
