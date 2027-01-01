package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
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
	"github.com/gitmoot/gitmoot/internal/subprocess"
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

// replaceReplayDelays makes every read-back retry wait delay.
func replaceReplayDelays(t *testing.T, delay time.Duration) {
	t.Helper()
	previous := captureReplayDelays
	captureReplayDelays = []time.Duration{delay, delay, delay}
	t.Cleanup(func() { captureReplayDelays = previous })
}

// #3262: a runtime delivery streams to a live writer through InstanceRunner,
// under the omp adapter's stdout retention. A detached stream is still answered
// from the sandbox's copy, also when the first read of that copy is cut off by
// the same outage.
func TestARuntimeDeliveryIsAnsweredFromTheSandboxCopy3262(t *testing.T) {
	replaceReplayDelays(t, 0)
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	replays := 0
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool {
		if slices.Contains(args, "gitmoot-replay") {
			replays++
			return replays == 1
		}
		return slices.Contains(args, "gitmoot-exec")
	}
	harness.mu.Unlock()

	const script = `printf 'skip this row\n'; printf 'warn\n' >&2; printf '{"type":"agent_end","final":true}\n'`
	ctx := subprocess.WithStdoutRetention(context.Background(), func(line []byte) bool { return !bytes.HasPrefix(line, []byte("skip")) })
	var live bytes.Buffer
	result, err := execbackend.InstanceRunner{Backend: backend, Instance: instance}.RunStream(ctx, workspacePath, &live, "sh", "-c", script)
	if err != nil {
		t.Fatalf("RunStream = %v; want the finished command's output recovered", err)
	}
	if want := "{\"type\":\"agent_end\",\"final\":true}\n"; result.Stdout != want || result.Stderr != "warn\n" {
		t.Fatalf("stdout %q stderr %q; want the retained rows %q and %q", result.Stdout, result.Stderr, want, "warn\n")
	}
	// The summary twice, then one slice of each stream.
	if replays != 4 {
		t.Fatalf("read requests = %d, want 4", replays)
	}
	// The live writer has a hole and says so (#3265).
	if want := "\n" + subprocess.OutputGapNotice + "\n"; live.Len() <= len(want) || !strings.HasSuffix(live.String(), want) {
		t.Fatalf("live output = %q, want what was streamed, then the gap notice", live.String())
	}
}

// The copy leaves out the rows the retention names as skippable, so they do not
// count toward its bound, and it is read back in slices of which any one can be
// cut off and read again (#3262).
func TestRemoteExecReadsAFilteredCopyBackInSlices3262(t *testing.T) {
	replaceReplayDelays(t, 0)
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	// Incompressible, so its compressed copy spans several slices.
	noise := make([]byte, 400<<10)
	_, _ = rand.Read(noise)
	kept := `{"type":"message_end","data":"` + hex.EncodeToString(noise) + "\"}\n"
	const skipped = `{"type":"message_update"`
	source := filepath.Join(t.TempDir(), "stream")
	row := skipped + `,"partial":"` + strings.Repeat("x", 1<<20) + "\"}\n"
	file, err := os.Create(source)
	if err != nil {
		t.Fatal(err)
	}
	for range captureCopyLimit>>20 + 1 {
		if _, err := file.WriteString(row); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := file.WriteString(kept); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	slicesRead, cut := 0, false
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool {
		if slices.Contains(args, captureSliceScript) {
			slicesRead++
			if slicesRead == 2 {
				cut = true
				return true
			}
			return false
		}
		return slices.Contains(args, "gitmoot-exec")
	}
	harness.mu.Unlock()

	ctx := subprocess.WithStdoutRetention(context.Background(), func(line []byte) bool { return !bytes.HasPrefix(line, []byte(skipped)) }, skipped)
	result, err := execbackend.InstanceRunner{Backend: backend, Instance: instance}.RunStream(ctx, workspacePath, io.Discard, "cat", source)
	if err != nil {
		t.Fatalf("RunStream = %v; want the filtered copy read back", err)
	}
	if result.Stdout != kept {
		t.Fatalf("stdout is %d bytes; want the %d kept bytes unchanged", len(result.Stdout), len(kept))
	}
	if !cut || slicesRead < 4 {
		t.Fatalf("slices read = %d, cut = %v; want several, one of them read again", slicesRead, cut)
	}
}

// A read-back that ran out of its own time is lost output, never the caller's
// deadline: a caller that saw one would not try the command elsewhere (#3262).
func TestRemoteExecReadBackDeadlineIsNotTheCallers3262(t *testing.T) {
	previous := captureReadTimeout
	captureReadTimeout = time.Nanosecond
	t.Cleanup(func() { captureReadTimeout = previous })
	replaceReplayDelays(t, 0)
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool { return slices.Contains(args, "gitmoot-exec") }
	harness.mu.Unlock()

	_, err := execbackend.InstanceRunner{Backend: backend, Instance: instance}.RunStream(context.Background(), workspacePath, io.Discard, "sh", "-c", gapScript)
	var lost *execbackend.CommandLostError
	if !errors.As(err, &lost) || lost.Reason != execbackend.CommandLostOutput {
		t.Fatalf("RunStream = %v; want lost output", err)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("RunStream = %v; the read-back's deadline reads as the caller's", err)
	}
}

// A copy whose bytes changed between its digest and its read is refused, never
// returned as the command's output (#3262).
func TestRemoteExecRefusesACopyThatDoesNotMatchItsDigest3262(t *testing.T) {
	replaceReplayDelays(t, 0)
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	changed := 0
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool {
		if slices.Contains(args, captureReplayScript) {
			// Byte 4 is gzip's timestamp: the stream still decompresses.
			_ = filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
				if err == nil && entry.Name() == "out.gz" {
					data, _ := os.ReadFile(path)
					data[4] ^= 1
					if os.WriteFile(path, data, 0o600) == nil {
						changed++
					}
				}
				return nil
			})
		}
		return slices.Contains(args, "gitmoot-exec")
	}
	harness.mu.Unlock()

	result, err := execbackend.InstanceRunner{Backend: backend, Instance: instance}.RunStream(context.Background(), workspacePath, io.Discard, "sh", "-c", gapScript)
	var lost *execbackend.CommandLostError
	if changed != 1 || !errors.As(err, &lost) || lost.Reason != execbackend.CommandLostOutput {
		t.Fatalf("RunStream = %q, %v after %d changed copies; want lost output", result.Stdout, err, changed)
	}
}

// A prefix is matched literally, whatever it means to sed.
func TestCaptureSkipScriptMatchesPrefixesLiterally3262(t *testing.T) {
	const prefix = `a.b*c/d\e[f]^$`
	command := exec.Command("sed", "-e", captureSkipScript([]string{prefix, "zz"}))
	command.Stdin = strings.NewReader(prefix + "tail\naxbbc/d\\e[f]^$\nkeep zz\nzz\nlast")
	out, err := command.Output()
	if want := "axbbc/d\\e[f]^$\nkeep zz\nlast"; err != nil || string(out) != want {
		t.Fatalf("sed kept %q (%v); want %q", out, err, want)
	}
}

// A command the wrapper cannot start as requested has no copy, so a gap in its
// stream fails it, marked as lost output.
func TestRemoteExecUnwrappedFailsOnADetachedStream3262(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool { return slices.Contains(args, gapScript) }
	harness.mu.Unlock()

	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{
		Name: "sh", Args: []string{"-c", gapScript}, Dir: workspacePath, Env: []string{"SHLVL=1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = stream.Wait()
	var gap *e2b.StreamGapError
	var lost *execbackend.CommandLostError
	if !errors.As(err, &gap) || !errors.As(err, &lost) || lost.Reason != execbackend.CommandLostOutput {
		t.Fatalf("Wait error = %v; want the gap reported as lost output", err)
	}
}

// The wrapper streams a running command's output as it is written; it does
// not hold it until the command exits (#3049 review round 2: a cancelled run
// lost usage records it had already emitted).
func TestCaptureWrapperStreamsWhileTheCommandRuns(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	wrapped := captureExecRequest(e2b.StartRequest{Name: "sh", Args: []string{"-c", "echo usage-row; sleep 8"}}, rand.Text(), nil)
	cmd := exec.Command(wrapped.Name, wrapped.Args...)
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

// The copy of a running command already holds every whole row it wrote, so a
// reader at the deadline sees which one was last (#3314).
func TestCaptureCopyHoldsEachRowWhileTheCommandRuns3314(t *testing.T) {
	if _, err := exec.LookPath("stdbuf"); err != nil {
		t.Skip("stdbuf is not installed")
	}
	tmp := t.TempDir()
	request := captureExecRequest(e2b.StartRequest{Name: "sh", Args: []string{"-c", "echo skipped; echo started; read -r _"}}, "ROWS", []string{"skip"})
	cmd := exec.Command(request.Name, request.Args...)
	cmd.Env = append(os.Environ(), "TMPDIR="+tmp)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()
	var copied []byte
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if copied, _ = os.ReadFile(filepath.Join(tmp, "gitmoot-exec-ROWS", "out")); len(copied) > 0 {
			break
		}
	}
	if string(copied) != "started\n" {
		t.Fatalf("copy of the running command = %q, want the row it wrote", copied)
	}
}

// The same partial read must distinguish an open command from a child
// holding its pipe, without finishing the wrapper or consuming the late row.
func TestReviewCaptureAtDeadline3536(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	dir := filepath.Join(tmp, "gitmoot-exec-PHASE")
	check := func(want string) {
		t.Helper()
		out, err := exec.Command(captureShell, "-c", capturePartialScript, "gitmoot-replay", "PHASE", "review").Output()
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if err != nil || len(lines) != 3 || lines[2] != want {
			t.Fatalf("partial summary %q, %v; want phase %q", out, err, want)
		}
	}
	// Release the main command and the inherited writer separately.
	request := captureExecRequest(e2b.StartRequest{Name: "sh", Args: []string{"-c", `
exec 8<&0
echo early
read -r _
(read -r _ <&8; echo late) &
exit 7`}}, "PHASE", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, request.Name, request.Args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = input.Close()
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	}()
	waitFor := func(status string) {
		t.Helper()
		for {
			data, _ := os.ReadFile(filepath.Join(dir, "status"))
			if string(data) == status && exists(filepath.Join(dir, "out")) {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("status %q, want %q", data, status)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	waitFor("999\n")
	check("false false")
	if _, err := io.WriteString(input, "release\n"); err != nil {
		t.Fatal(err)
	}
	waitFor("  7\n")
	check("true false")
	_ = input.Close()
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 7 || out.String() != "early\nlate\n" {
		t.Fatalf("wrapper returned output %q, %v; want both rows and exit 7", out.String(), err)
	}
	check("true true")
	for name, data := range map[string]string{"status": "256\n", "complete": "bad"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check("unknown unknown")
	if err := os.Remove(filepath.Join(dir, "status")); err != nil {
		t.Fatal(err)
	}
	check("unknown unknown")
}

// A provider that delivers output only at exit leaves nothing at the deadline:
// the result and the live reader are answered from the unfinished copy, whole
// lines only (#3314). A cancelled command is not read.
func TestRemoteExecReadsTheUnfinishedCopyAtTheDeadline3314(t *testing.T) {
	for _, test := range []struct {
		name       string
		cancelled  bool
		wantResult string
		wantLive   string
	}{
		{name: "deadline", wantResult: "keep 1\nkeep 2\n", wantLive: "keep 1\ndrop\nkeep 2\n"},
		{name: "cancelled", cancelled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			harness := newProviderHarness(t)
			backend := harness.backend(t)
			instance := provisionAndSync(t, backend, testSourceRepo(t))
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			harness.mu.Lock()
			harness.dropStart = func(args []string) bool {
				if slices.Contains(args, "gitmoot-exec") {
					harness.mu.Unlock()
					if test.cancelled {
						cancel()
					}
					<-release
					harness.mu.Lock()
				}
				return false
			}
			harness.mu.Unlock()

			var live bytes.Buffer
			runCtx := subprocess.WithStdoutRetention(ctx, func(line []byte) bool { return bytes.HasPrefix(line, []byte("keep")) })
			result, err := execbackend.InstanceRunner{Backend: backend, Instance: instance}.RunStream(runCtx, workspacePath, &live, "sh", "-c", `printf 'keep 1\ndrop\nkeep 2\nkeep cut'`)
			want := context.DeadlineExceeded
			if test.cancelled {
				want = context.Canceled
			}
			if !errors.Is(err, want) || result.Stdout != test.wantResult || live.String() != test.wantLive {
				t.Fatalf("RunStream = %q, live %q, %v; want %q, live %q, %v", result.Stdout, live.String(), err, test.wantResult, test.wantLive, want)
			}
		})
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

// A copy the wrapper could not write is never marked complete, so a replay
// refuses it rather than replace output that streamed whole with a short copy
// (#3049 review round 3), and it never changes the command's own result: the
// stream was whole, so the command reports its own status (#3052).
func TestCaptureWrapperNeverMarksAShortCopyComplete(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	const id = "SHORTCOPY"
	dir := filepath.Join(tmp, "gitmoot-exec-"+id)
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o700); err != nil { // the copy cannot open out
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	wrapped := captureExecRequest(e2b.StartRequest{Name: "sh", Args: []string{"-c", "echo usage-row; exit 4"}}, id, nil)
	cmd := exec.Command(wrapped.Name, wrapped.Args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 4 || stderr.String() != "" {
		t.Fatalf("wrapper = %v, stderr %q; want the command's own exit 4 and nothing added to its stderr", err, stderr.String())
	}
	if stdout.String() != "usage-row\n" {
		t.Fatalf("wrapper streamed %q; want the row streamed whole", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "complete")); !os.IsNotExist(err) {
		t.Fatalf("complete marker stat = %v; want none for a short copy", err)
	}
	// A copy cut short with its files still readable (a file-size limit) must
	// be refused too: only the marker says the copy is whole.
	short := filepath.Join(tmp, "gitmoot-exec-SHORTFILES")
	if err := os.MkdirAll(short, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"out": "usage-r", "err": ""} {
		if err := os.WriteFile(filepath.Join(short, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := exec.Command("sh", "-c", captureReplayScript, "gitmoot-replay", "SHORTFILES").Run(); err == nil {
		t.Fatal("replay of an unmarked copy succeeded; want it refused")
	}
}

// The wrapper starts the executable envd would have started, found on the
// caller's PATH and with its argv untouched, never a shell builtin, and finds
// its own helpers without that PATH (#3049 review rounds 3 and 8): the
// caller's PATH holds an echo of its own, which neither the helper PATH nor
// the builtin would run.
func TestRemoteExecRunsTheRequestedExecutableWithTheCallersPATH(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	bin := t.TempDir() // the caller's PATH: its own echo and nothing the wrapper needs
	if err := os.WriteFile(filepath.Join(bin, "echo"), []byte("#!/bin/sh\nprintf 'caller-echo:%s|' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))

	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{
		Name: "echo", Args: []string{"-e", `a\nb`}, Dir: workspacePath, Env: []string{"PATH=" + bin},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := stream.Wait()
	if want := `caller-echo:-e|caller-echo:a\nb|`; err != nil || result.Stdout != want {
		t.Fatalf("Wait = %+v, %v; want the caller's own echo with its argv, %q", result, err, want)
	}
}

// The wrapper's bookkeeping never overwrites a variable the caller exported
// (#3049 review round 4), an entry whose name is not a shell identifier,
// which a shell drops, still reaches the command (round 5), and no value is
// copied into a process argument (round 6): the command sees the caller's
// environment exactly, and only the environment carries it.
func TestRemoteExecKeepsTheCallersEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name    string
		names   []string
		wrapped bool
	}{
		{"identifier names are wrapped", []string{"d", "p", "ps", "o", "s", "e", "i"}, true},
		{"a non-identifier name runs unwrapped", []string{"d", "npm_config_example-opt"}, false},
		{"a name the shell resets runs unwrapped", []string{"d", "IFS", "PWD"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			harness := newProviderHarness(t)
			backend := harness.backend(t)
			instance := provisionAndSync(t, backend, testSourceRepo(t))
			var starts [][]string
			harness.mu.Lock()
			harness.dropStart = func(args []string) bool {
				if !slices.Contains(args, "gitmoot-retire") {
					starts = append(starts, slices.Clone(args))
				}
				return false
			}
			harness.mu.Unlock()

			env := make([]string, 0, len(tc.names))
			want := ""
			for _, name := range tc.names {
				env = append(env, name+"=caller-secret-"+name)
				want += "caller-secret-" + name + "\n"
			}
			stream, err := backend.Exec(context.Background(), instance, execbackend.Command{
				Name: "printenv", Args: tc.names, Dir: workspacePath, Env: env,
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := stream.Wait()
			if err != nil || result.Stdout != want {
				t.Fatalf("Wait = %+v, %v; want the caller's values %q", result, err, want)
			}
			harness.mu.Lock()
			defer harness.mu.Unlock()
			if len(starts) != 1 || slices.Contains(starts[0], "gitmoot-exec") != tc.wrapped {
				t.Fatalf("starts = %q; want one start, wrapped=%v", starts, tc.wrapped)
			}
			for _, arg := range starts[0] {
				if strings.Contains(arg, "caller-secret-") {
					t.Fatalf("start argument %q carries an environment value", arg)
				}
			}
		})
	}
}

// A command name an exec builtin could read as an option runs unwrapped, and
// so does an environment naming a variable bash manages even where dash
// leaves it intact (#3049 review round 8).
func TestRemoteExecLeavesAnOptionShapedNameUnwrapped(t *testing.T) {
	if captureExecWrappable(e2b.StartRequest{Name: "--version"}) {
		t.Fatal("--version would be wrapped")
	}
	for _, name := range []string{"EPOCHSECONDS", "BASH_ARGV0", "SRANDOM"} {
		if captureExecWrappable(e2b.StartRequest{Name: "printenv", Env: []string{name + "=1"}}) {
			t.Fatalf("%s would be wrapped", name)
		}
	}
	if !captureExecWrappable(e2b.StartRequest{Name: "git", Env: []string{"GIT_DIR=/x", "_a1=b", "HOME=/h", "LANG=C", "TMPDIR=/t"}}) {
		t.Fatal("an ordinary command would run unwrapped")
	}
}

// Every variable a shell changes between the environment it was started with
// and a command it execs is one captureShellManaged names: the candidates are
// each shell's own variables plus bash's documented dynamic ones. The
// wrapper's own shell, captureShell, is always probed; other shells found
// here are supplemental (#3049 review round 9).
func TestCaptureShellManagedCoversWhatShellsChange(t *testing.T) {
	candidates := map[string]bool{}
	for _, name := range strings.Fields("EPOCHSECONDS EPOCHREALTIME SRANDOM RANDOM SECONDS BASHPID BASH_ARGV0 BASH_COMMAND BASH_SUBSHELL BASH_LINENO BASH_SOURCE BASH_ARGC BASH_ARGV BASH_REMATCH BASH_EXECUTION_STRING BASH_COMPAT BASH_MONOSECONDS BASH_TRAPSIG HISTCMD DIRSTACK PIPESTATUS MAPFILE REPLY COMP_WORDBREAKS LINENO OPTIND OPTARG IFS PWD OLDPWD PPID SHLVL UID EUID GROUPS FUNCNAME HOSTNAME HOSTTYPE MACHTYPE OSTYPE HOME LANG TERM TMPDIR MAIL HISTFILE") {
		candidates[name] = true
	}
	shells := [][]string{{captureShell}}
	for _, shell := range [][]string{{"dash"}, {"bash"}, {"bash", "--posix"}, {"busybox", "sh"}} {
		if path, err := exec.LookPath(shell[0]); err == nil {
			shells = append(shells, append([]string{path}, shell[1:]...))
		}
	}
	for _, shell := range shells {
		list := exec.Command(shell[0], append(slices.Clone(shell[1:]), "-c", "set")...)
		list.Env = []string{}
		out, err := list.Output()
		if err != nil {
			t.Fatalf("%v: listing its variables failed: %v", shell, err)
		}
		listed := 0
		for _, line := range strings.Split(string(out), "\n") {
			if name, _, ok := strings.Cut(line, "="); ok && name != "" && !strings.ContainsAny(name, " \t'") {
				candidates[name] = true
				listed++
			}
		}
		if listed == 0 {
			t.Fatalf("%v listed no variables: %q", shell, out)
		}
	}
	for _, shell := range shells {
		for name := range candidates {
			if name == "PATH" || captureShellManaged(name) {
				continue
			}
			const value = "x:y z"
			probe := exec.Command(shell[0], append(slices.Clone(shell[1:]), "-c", `exec /usr/bin/printenv "$1"`, "probe", name)...)
			probe.Env = []string{"PATH=/usr/bin:/bin", name + "=" + value}
			out, err := probe.Output()
			if err != nil || string(out) != value+"\n" {
				t.Errorf("%v changes %s to %q (%v), but captureShellManaged does not name it", shell, name, out, err)
			}
		}
	}
}

// A relative $TMPDIR that begins with "-" is a path to every capture helper,
// never options (#3049 review round 9).
func TestRemoteExecCapturesUnderADashTMPDIR(t *testing.T) {
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	if err := os.Mkdir(filepath.Join(harness.workspace, "-scratch"), 0o700); err != nil {
		t.Fatal(err)
	}
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool { return slices.Contains(args, "gitmoot-exec") }
	harness.mu.Unlock()
	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{
		Name: "sh", Args: []string{"-c", gapScript}, Dir: workspacePath, Env: []string{"TMPDIR=-scratch"},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := stream.Wait()
	var exit *e2b.ExitError
	if result.Stdout != "first\n{\"type\":\"agent_end\",\"final\":true}\n" || !errors.As(err, &exit) || exit.Code != 3 {
		t.Fatalf("Wait = %+v, %v; want the whole output replayed from -scratch and the command's exit 3", result, err)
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
