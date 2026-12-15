package remote

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/subprocess"
)

// TestRemoteExecRetainsOnlyKeptStdoutLines covers the remote path of #3222 end
// to end: a remote command run under WithStdoutRetention returns only the kept
// stdout lines, both when the live stream delivers the output and when a
// detached stream is answered by replaying the sandbox copy.
func TestRemoteExecRetainsOnlyKeptStdoutLines(t *testing.T) {
	const script = `printf 'keep 1\ndrop %08192d\nkeep 2\n' 0; printf 'warn\n' >&2`
	ctx := subprocess.WithStdoutRetention(context.Background(), func(line []byte) bool {
		return bytes.HasPrefix(line, []byte("keep"))
	})
	for _, test := range []struct {
		name   string
		detach bool
	}{{name: "live stream"}, {name: "replayed sandbox copy", detach: true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			harness := newProviderHarness(t)
			backend := harness.backend(t)
			instance := provisionAndSync(t, backend, testSourceRepo(t))
			if test.detach {
				harness.mu.Lock()
				harness.dropStart = func(args []string) bool { return slices.Contains(args, "gitmoot-exec") }
				harness.mu.Unlock()
			}

			stream, err := backend.Exec(ctx, instance, execbackend.Command{
				Name: "sh", Args: []string{"-c", script}, Dir: workspacePath,
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := stream.Wait()
			if err != nil {
				t.Fatalf("Wait: %v", err)
			}
			if want := "keep 1\nkeep 2\n"; result.Stdout != want || result.Stderr != "warn\n" {
				t.Fatalf("Wait result stdout (%d bytes) %.80q stderr %q; want the retained lines %q and the stderr", len(result.Stdout), result.Stdout, result.Stderr, want)
			}
		})
	}
}
