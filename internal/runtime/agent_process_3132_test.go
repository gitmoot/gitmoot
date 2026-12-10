package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

// failingAgentRunner fails the agent command with err, and stages an oversize
// prompt with stageErr.
type failingAgentRunner struct {
	err      error
	stageErr error
	runs     int
}

func (r *failingAgentRunner) Run(_ context.Context, _ string, command string, args ...string) (subprocess.Result, error) {
	r.runs++
	return subprocess.Result{Command: command, Args: args}, r.err
}

func (r *failingAgentRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func (r *failingAgentRunner) StageAttachment(context.Context, string, []byte) (string, func(), error) {
	if r.stageErr != nil {
		return "", func() {}, r.stageErr
	}
	return "/staged/prompt.md", func() {}, nil
}

// #3132: a delivery marks the error of its agent command, and only that one,
// so a caller can tell the agent's own process failing from a helper the
// adapter ran before it (staging an oversize prompt) failing.
func TestDeliveryMarksOnlyTheAgentProcessError3132(t *testing.T) {
	lost := errors.New("read envd Start stream: INTERNAL_ERROR")
	for _, test := range []struct {
		name    string
		deliver func() error
		marked  bool
	}{
		{name: "omp agent command", marked: true, deliver: func() error {
			_, err := OmpAdapter{Runner: &failingAgentRunner{err: lost}, Dir: "/repo"}.Deliver(context.Background(), ompTestAgent(), Job{Prompt: "review"})
			return err
		}},
		{name: "omp prompt staging", deliver: func() error {
			runner := &failingAgentRunner{stageErr: lost}
			_, err := OmpAdapter{Runner: runner, Dir: "/repo"}.Deliver(context.Background(), ompTestAgent(), Job{Prompt: strings.Repeat("Z", 120*1024)})
			if runner.runs != 0 {
				t.Errorf("agent command ran %d time(s) after staging failed", runner.runs)
			}
			return err
		}},
		{name: "shell agent command", marked: true, deliver: func() error {
			agent := Agent{Name: "custom", Role: "reviewer", Runtime: ShellRuntime, RuntimeRef: "printf ok", RepoScope: "gitmoot/gitmoot"}
			_, err := ShellAdapter{Runner: &failingAgentRunner{err: lost}}.Deliver(context.Background(), agent, Job{Prompt: "review"})
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := test.deliver()
			if !errors.Is(err, lost) {
				t.Fatalf("Deliver = %v; want the runner's error in its chain", err)
			}
			var agentProcess *AgentProcessError
			if marked := errors.As(err, &agentProcess); marked != test.marked {
				t.Fatalf("Deliver = %v; agent process marked = %v, want %v", err, marked, test.marked)
			}
		})
	}
}
