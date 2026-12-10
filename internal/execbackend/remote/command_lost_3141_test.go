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

// #3141: the backend marks a provider loss as the requested command's loss
// (execbackend.CommandLostError) only when the command's own stream was lost.
// A command that ended, whose output read-back then lost its own stream, is
// not marked, although that helper's provider loss stays in the chain for
// diagnosis.
func TestRemoteExecMarksOnlyTheRequestedCommandsLoss3141(t *testing.T) {
	for _, test := range []struct {
		name   string
		output io.Writer
		// drop configures the harness while its lock is held.
		drop func(h *providerHarness)
		want bool
	}{
		{name: "wrapped command lost", want: true, drop: func(h *providerHarness) {
			h.dropStart = func(args []string) bool { return slices.Contains(args, "gitmoot-exec") }
			h.refuseConnect = true
		}},
		{name: "unwrapped command lost", output: &bytes.Buffer{}, want: true, drop: func(h *providerHarness) {
			h.dropStart = func(args []string) bool { return slices.Contains(args, gapScript) }
			h.refuseConnect = true
		}},
		{name: "output replay lost after the command ended", drop: func(h *providerHarness) {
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
				Name: "sh", Args: []string{"-c", gapScript}, Dir: workspacePath, Output: test.output,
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
			if marked := errors.As(err, &commandLost); marked != test.want {
				t.Fatalf("Wait = %v; command marked lost = %v, want %v", err, marked, test.want)
			}
		})
	}
}
