package remote

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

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

// The wrapper streams a running command's output as it is written; it does
// not hold it until the command exits (#3049 review round 2: a cancelled run
// lost usage records it had already emitted).
func TestCaptureWrapperStreamsWhileTheCommandRuns(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	cmd := exec.Command("sh", "-c", captureExecScript, "gitmoot-exec", newCaptureID(), "sh", "-c", "echo usage-row; sleep 8")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The whole group, so no tee or echo writes the capture during TempDir removal.
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	line := make(chan string, 1)
	go func() {
		buf := make([]byte, len("usage-row\n"))
		n, _ := io.ReadFull(stdout, buf)
		line <- string(buf[:n])
	}()
	select {
	case got := <-line:
		if got != "usage-row\n" {
			t.Fatalf("streamed %q; want the first row", got)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("no output while the command runs; want it streamed before exit")
	}
}

// Output is streamed while the command runs, not held until it exits, so a
// run the copy cannot repair still returns what it streamed (usage records a
// failed review is billed for; #3049 review round 2).
func TestRemoteExecKeepsStreamedOutputWhenTheStreamCannotBeRecovered(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool { return slices.Contains(args, "gitmoot-exec") }
	harness.refuseConnect = true
	harness.mu.Unlock()

	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{
		Name: "sh", Args: []string{"-c", `printf 'usage-0123456789\n'; printf 'final-0123456789\n'`}, Dir: workspacePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := stream.Wait()
	if err == nil {
		t.Fatal("Wait succeeded; want the unrecoverable drop reported")
	}
	if !strings.HasPrefix(result.Stdout, "usage-0123") {
		t.Fatalf("Wait stdout %q; want the output streamed before the cut", result.Stdout)
	}
}

// A copy the wrapper could not keep fails the command instead of reporting the
// command's own success over a copy a replay would read short.
func TestRemoteExecFailsWhenItCannotKeepACopy(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	bin := t.TempDir()
	for _, tool := range []string{"sh", "mkdir"} {
		target, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s not found: %v", tool, err)
		}
		if err := os.Symlink(target, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	echo, err := exec.LookPath("echo")
	if err != nil {
		t.Skip(err)
	}
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))

	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{
		Name: echo, Args: []string{"hello"}, Dir: workspacePath, Env: []string{"PATH=" + bin},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := stream.Wait()
	var exit *e2b.ExitError
	if !errors.As(err, &exit) || exit.Code != 125 || !strings.Contains(result.Stderr, "could not keep a copy") {
		t.Fatalf("Wait = %+v, %v; want exit 125 naming the missing copy (no tee on PATH)", result, err)
	}
}

// The copy is complete only once every writer is done, as a direct stream is:
// a descendant's output after the command itself exited is in the replay.
func TestRemoteExecCopyIncludesADescendantsLateOutput(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool { return slices.Contains(args, "gitmoot-exec") }
	harness.mu.Unlock()

	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{
		Name: "sh", Args: []string{"-c", `(sleep 0.3; echo late; echo late-err >&2) & echo early`}, Dir: workspacePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := stream.Wait()
	if err != nil || result.Stdout != "early\nlate\n" || result.Stderr != "late-err\n" {
		t.Fatalf("Wait = %+v, %v; want the descendant's late output in the replayed copy", result, err)
	}
}

// A caller cancelling while the copy is read back sees its own cancellation,
// not only the gap (#3049 review round 2).
func TestRemoteExecReplayKeepsTheCallersCancellation(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool {
		if slices.Contains(args, "gitmoot-replay") {
			cancel()
			return false
		}
		return slices.Contains(args, "gitmoot-exec")
	}
	harness.mu.Unlock()

	stream, err := backend.Exec(ctx, instance, execbackend.Command{
		Name: "sh", Args: []string{"-c", gapScript}, Dir: workspacePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = stream.Wait()
	var gap *e2b.StreamGapError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &gap) {
		t.Fatalf("Wait = %v; want both the caller's cancellation and the gap", err)
	}
}
