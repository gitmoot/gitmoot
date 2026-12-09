package remote

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
)

// gapScript writes interleaved stdout and stderr, ending with a final record
// that a cut stream would lose, and exits 3.
const gapScript = `printf 'first\n'; printf 'warn\n' >&2; printf '{"type":"agent_end","final":true}\n'; exit 3`

func TestRemoteExecAnswersADetachedStreamFromTheSandboxCopy(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool { return slices.Contains(args, "gitmoot-exec") }
	harness.mu.Unlock()

	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{
		Name: "sh", Args: []string{"-c", gapScript}, Dir: workspacePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := stream.Wait()
	var exit *e2b.ExitError
	if !errors.As(err, &exit) || exit.Code != 3 {
		t.Fatalf("Wait error = %v; want the process's own exit 3 once its output is recovered", err)
	}
	var gap *e2b.StreamGapError
	if errors.As(err, &gap) {
		t.Fatalf("Wait error = %v; the recovered output is complete, so the gap must not be reported", err)
	}
	if want := "first\n{\"type\":\"agent_end\",\"final\":true}\n"; result.Stdout != want || result.Stderr != "warn\n" {
		t.Fatalf("Wait result stdout %q stderr %q; want the complete output %q and %q", result.Stdout, result.Stderr, want, "warn\n")
	}
	if result.Command != "sh" || !slices.Equal(result.Args, []string{"-c", gapScript}) {
		t.Fatalf("Wait result command %q %q; want the caller's command, not the capture wrapper", result.Command, result.Args)
	}
}

func TestRemoteExecWithLiveOutputFailsOnADetachedStream(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool { return slices.Contains(args, gapScript) }
	harness.mu.Unlock()

	var live bytes.Buffer
	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{
		Name: "sh", Args: []string{"-c", gapScript}, Dir: workspacePath, Output: &live,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = stream.Wait()
	var gap *e2b.StreamGapError
	if !errors.As(err, &gap) {
		t.Fatalf("Wait error = %v; want the gap reported, since a live stream has no sandbox copy", err)
	}
}
