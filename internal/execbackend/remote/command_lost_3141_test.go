package remote

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
)

// #3141, #3262: the backend marks a provider loss as the requested command's
// (execbackend.CommandLostError), and its reason tells a command that never
// reported its end from one that ended and whose output could not be read back.
func TestRemoteExecMarksTheRequestedCommandsLoss3141(t *testing.T) {
	replaceReplayDelays(t, 0)
	for _, test := range []struct {
		name   string
		output io.Writer
		env    []string
		// drop configures the harness while its lock is held.
		drop       func(h *providerHarness)
		wantReason string
	}{
		{name: "wrapped command lost", wantReason: e2b.ProviderLostStreamDropped, drop: func(h *providerHarness) {
			h.dropStart = func(args []string) bool { return slices.Contains(args, "gitmoot-exec") }
			h.refuseConnect = true
		}},
		{name: "wrapped command with a live writer lost", output: &bytes.Buffer{}, wantReason: e2b.ProviderLostStreamDropped, drop: func(h *providerHarness) {
			h.dropStart = func(args []string) bool { return slices.Contains(args, "gitmoot-exec") }
			h.refuseConnect = true
		}},
		{name: "unwrapped command lost", env: []string{"SHLVL=1"}, wantReason: e2b.ProviderLostStreamDropped, drop: func(h *providerHarness) {
			h.dropStart = func(args []string) bool { return slices.Contains(args, gapScript) }
			h.refuseConnect = true
		}},
		{name: "output replay lost after the command ended", wantReason: execbackend.CommandLostOutput, drop: func(h *providerHarness) {
			h.dropStart = func(args []string) bool {
				if slices.Contains(args, "gitmoot-replay") {
					// The command's reattach was served; the replay's
					// own reattach is refused.
					h.refuseConnect = true
					return true
				}
				return slices.Contains(args, "gitmoot-exec")
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			harness := newProviderHarness(t)
			backend := harness.backend(t)
			instance := provisionAndSync(t, backend, testSourceRepo(t))
			harness.mu.Lock()
			test.drop(harness)
			harness.mu.Unlock()

			stream, err := backend.Exec(context.Background(), instance, execbackend.Command{
				Name: "sh", Args: []string{"-c", gapScript}, Dir: workspacePath, Env: test.env, Output: test.output,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = stream.Wait()
			var providerLost *e2b.ProviderLostError
			if !errors.As(err, &providerLost) {
				t.Fatalf("Wait = %v; want a provider loss in the chain", err)
			}
			var commandLost *execbackend.CommandLostError
			if !errors.As(err, &commandLost) || commandLost.Reason != test.wantReason {
				t.Fatalf("Wait = %v; command loss = %+v, want reason %q", err, commandLost, test.wantReason)
			}
		})
	}
}
