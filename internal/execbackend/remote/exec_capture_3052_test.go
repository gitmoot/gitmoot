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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
)

// runCaptureWrapper runs the wrapper for request under id with $TMPDIR at tmp
// and returns what it streamed, its exit code and the capture directory. A
// request without MaxOutputBytes gets limit in place of captureCopyLimit, set
// through the wrapper's bound argument, and a non-empty helpers directory is
// searched before the wrapper's own helper PATH, so a test can stand in a
// failing helper. skip names the stdout rows the copy leaves out.
func runCaptureWrapper(t *testing.T, tmp, id string, request e2b.StartRequest, limit int, helpers string, skip ...string) (string, string, int, string) {
	t.Helper()
	t.Setenv("TMPDIR", tmp)
	wrapped := captureExecRequest(request, id, skip)
	if request.MaxOutputBytes == 0 {
		wrapped.Args[4] = strconv.Itoa(limit + 1)
	}
	if helpers != "" {
		wrapped.Args[1] = strings.Replace(wrapped.Args[1], captureHelperPATH, "PATH="+helpers+":"+strings.TrimPrefix(captureHelperPATH, "PATH="), 1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, wrapped.Name, wrapped.Args...)
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if ctx.Err() != nil || !errors.As(err, &exit) {
			t.Fatalf("wrapper did not finish: %v (context %v)", err, ctx.Err())
		}
		code = exit.ExitCode()
	}
	return stdout.String(), stderr.String(), code, filepath.Join(tmp, "gitmoot-exec-"+id)
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// The sandbox keeps no more of a stream than a replay could return (#3052): a
// command with MaxOutputBytes keeps that tail of each stream, complete; one
// without keeps at most its limit (captureCopyLimit), and a stream past it is
// never marked complete. Either way the stream itself is whole.
func TestCaptureWrapperBoundsTheCopy3052(t *testing.T) {
	const big = `head -c 1048576 /dev/zero; printf 'tail-end'; head -c 1048576 /dev/zero >&2; printf 'err-end' >&2`
	t.Run("MaxOutputBytes keeps the tail", func(t *testing.T) {
		stdout, stderr, code, dir := runCaptureWrapper(t, t.TempDir(), "TAIL", e2b.StartRequest{Name: "sh", Args: []string{"-c", big}, MaxOutputBytes: 8}, captureCopyLimit, "")
		if code != 0 || len(stdout) != 1048576+8 || len(stderr) != 1048576+7 {
			t.Fatalf("wrapper exit %d streamed %d/%d bytes; want exit 0 and both streams whole", code, len(stdout), len(stderr))
		}
		out, _ := os.ReadFile(filepath.Join(dir, "out"))
		errCopy, _ := os.ReadFile(filepath.Join(dir, "err"))
		if string(out) != "tail-end" || string(errCopy) != "\x00err-end" {
			t.Fatalf("copy out %q err %q; want only the last 8 bytes of each", out, errCopy)
		}
		if !exists(filepath.Join(dir, "complete")) {
			t.Fatal("the tail a replay returns is complete, but the copy is not marked complete")
		}
	})
	for name, test := range map[string]struct {
		out, err string
		complete bool
	}{
		"under the limit": {out: "0123456789", err: "err", complete: true},
		"over the limit":  {out: "0123456789abcdefghij", err: "err"},
		"stderr over it":  {out: "out", err: "0123456789abcdefghij"},
	} {
		t.Run("no MaxOutputBytes, "+name, func(t *testing.T) {
			script := "printf '" + test.out + "'; printf '" + test.err + "' >&2"
			stdout, stderr, code, dir := runCaptureWrapper(t, t.TempDir(), "HEAD", e2b.StartRequest{Name: "sh", Args: []string{"-c", script}}, 16, "")
			if code != 0 || stdout != test.out || stderr != test.err {
				t.Fatalf("wrapper exit %d streamed %q/%q; want exit 0 and both streams whole", code, stdout, stderr)
			}
			if size := max(fileSize(t, filepath.Join(dir, "out")), fileSize(t, filepath.Join(dir, "err"))); size > 17 {
				t.Fatalf("copy holds %d bytes of a stream; want at most the limit plus one", size)
			}
			if got := exists(filepath.Join(dir, "complete")); got != test.complete {
				t.Fatalf("complete marker = %v; want %v", got, test.complete)
			}
		})
	}
}

// A complete copy whose marker cannot be created stays unmarked, and the
// command still reports its own status with nothing added to its stderr
// (#3156 review round 1: a failed redirection of ":" ended dash and ash).
func TestCaptureWrapperSurvivesAMarkerItCannotCreate3052(t *testing.T) {
	tmp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmp, "gitmoot-exec-NOMARK", "complete", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code, _ := runCaptureWrapper(t, tmp, "NOMARK", e2b.StartRequest{Name: "sh", Args: []string{"-c", "echo row"}}, captureCopyLimit, "")
	if code != 0 || stdout != "row\n" || stderr != "" {
		t.Fatalf("wrapper exit %d stdout %q stderr %q; want the command's exit 0, its row, and an empty stderr", code, stdout, stderr)
	}
}

// failingHelper writes an executable named name into a fresh directory.
func failingHelper(t *testing.T, name, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A tee that never opens its copy still passes the stream on, and nothing
// waits on the copy it never fed: the wrapper reports the command's own
// status and whole output at once and leaves the copy unmarked (#3156 review
// rounds 2 and 3).
func TestCaptureWrapperFinishesWhenATeeNeverOpensItsCopy3052(t *testing.T) {
	tee := failingHelper(t, "tee", "cat; exit 1")
	started := time.Now()
	stdout, stderr, code, dir := runCaptureWrapper(t, t.TempDir(), "NOTEE", e2b.StartRequest{Name: "sh", Args: []string{"-c", "echo row; echo warn >&2; exit 3"}}, captureCopyLimit, tee)
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("wrapper took %v; want it done once the command ended", elapsed)
	}
	if code != 3 || stdout != "row\n" || stderr != "warn\n" {
		t.Fatalf("wrapper exit %d stdout %q stderr %q; want the command's exit 3 and its whole output", code, stdout, stderr)
	}
	if exists(filepath.Join(dir, "complete")) {
		t.Fatal("a copy whose tee failed is marked complete")
	}
}

// A Linux guest can mount /proc without the /dev/fd alias. The tee then
// reaches its copy through /proc/self/fd, and the copy is still complete
// (#3156 review round 4).
func TestCaptureWrapperCopiesWithoutTheDevFdAlias3052(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	tee, err := exec.LookPath("tee")
	if err != nil {
		t.Skip(err)
	}
	// This tee cannot open anything under /dev/fd, as in such a guest.
	helpers := failingHelper(t, "tee", `for f; do case "$f" in /dev/fd/*) exit 1;; esac; done; exec `+tee+` "$@"`)
	stdout, stderr, code, dir := runCaptureWrapper(t, t.TempDir(), "NODEVFD", e2b.StartRequest{Name: "sh", Args: []string{"-c", "echo row; echo warn >&2"}}, captureCopyLimit, helpers)
	if code != 0 || stdout != "row\n" || stderr != "warn\n" {
		t.Fatalf("wrapper exit %d stdout %q stderr %q; want exit 0 and both streams", code, stdout, stderr)
	}
	if !exists(filepath.Join(dir, "complete")) {
		t.Fatal("copy is not marked complete without the /dev/fd alias")
	}
	if out, _ := os.ReadFile(filepath.Join(dir, "out")); string(out) != "row\n" {
		t.Fatalf("stdout copy = %q; want %q", out, "row\n")
	}
}

// The command inherits only its three streams. A descendant holding one of
// the wrapper's own descriptors (its real stdout, kept for the tee) would keep
// envd's stream open after the command and the wrapper have ended.
func TestCaptureWrapperPassesTheCommandOnlyItsStreams3052(t *testing.T) {
	script := `for fd in 3 4 5 6 7 8 9; do [ -e /proc/self/fd/$fd ] && echo "fd $fd"; done; true`
	stdout, stderr, code, _ := runCaptureWrapper(t, t.TempDir(), "FDS", e2b.StartRequest{Name: "sh", Args: []string{"-c", script}}, captureCopyLimit, "")
	if code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("command saw exit %d stdout %q stderr %q; want no descriptor past 2", code, stdout, stderr)
	}
}

// A size check that fails is no proof the copy fits its limit, whatever it
// printed (#3156 review round 1).
func TestCaptureWrapperNeedsASuccessfulSizeCheck3052(t *testing.T) {
	wc := failingHelper(t, "wc", "echo 0; exit 1")
	_, _, code, dir := runCaptureWrapper(t, t.TempDir(), "NOWC", e2b.StartRequest{Name: "sh", Args: []string{"-c", "printf '0123456789abcdefghij'"}}, 16, wc)
	if code != 0 {
		t.Fatalf("wrapper exit %d; want 0", code)
	}
	if exists(filepath.Join(dir, "complete")) {
		t.Fatal("a copy over its limit is marked complete on a failed size check")
	}
}

// Retiring a capture never holds the command's result: a retirement the
// sandbox stalls is abandoned at its own deadline (#3156 review round 1).
func TestRemoteExecRetirementCannotHoldTheResult3052(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool {
		if slices.Contains(args, "gitmoot-retire") {
			harness.mu.Unlock()
			<-release
			harness.mu.Lock()
		}
		return false
	}
	harness.mu.Unlock()

	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{Name: "sh", Args: []string{"-c", "echo row"}, Dir: workspacePath})
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		result execbackend.ExecResult
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		result, err := stream.Wait()
		done <- answer{result, err}
	}()
	select {
	case got := <-done:
		if got.err != nil || got.result.Stdout != "row\n" {
			t.Fatalf("Wait = %+v, %v; want the command's own answer", got.result, got.err)
		}
	case <-time.After(captureRetireTimeout + 10*time.Second):
		t.Fatal("Wait is still held by a stalled retirement")
	}
}

// A wrapped command whose stream fails before the process is known to have
// ended keeps its capture: the wrapper may still be writing it (#3156 review
// round 1).
func TestRemoteExecKeepsTheCaptureOfACommandNotKnownToHaveEnded3052(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	retired := 0
	harness.mu.Lock()
	harness.garbleStart = func(args []string) bool { return slices.Contains(args, "gitmoot-exec") }
	harness.dropStart = func(args []string) bool {
		if slices.Contains(args, "gitmoot-retire") {
			retired++
		}
		return false
	}
	harness.mu.Unlock()

	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{Name: "sh", Args: []string{"-c", "echo row"}, Dir: workspacePath})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Wait(); err == nil {
		t.Fatal("Wait succeeded on a stream with no process end")
	}
	harness.mu.Lock()
	defer harness.mu.Unlock()
	if retired != 0 {
		t.Fatalf("retired %d captures of a command not known to have ended; want none", retired)
	}
}

// The host retires a capture once it has the output, from the intact stream
// or the replay, so repeated commands leave nothing behind (#3052).
func TestRemoteExecRetiresTheCapture3052(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	var retired int
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool {
		if slices.Contains(args, "gitmoot-retire") {
			retired++
		}
		return slices.Contains(args, "gitmoot-exec") && slices.Contains(args, gapScript)
	}
	harness.mu.Unlock()

	for _, script := range []string{`printf 'intact\n'`, gapScript} {
		stream, err := backend.Exec(context.Background(), instance, execbackend.Command{Name: "sh", Args: []string{"-c", script}, Dir: workspacePath})
		if err != nil {
			t.Fatal(err)
		}
		result, err := stream.Wait()
		if !strings.Contains(result.Stdout, "\n") || (err != nil && script != gapScript) {
			t.Fatalf("Wait = %+v, %v", result, err)
		}
		left, globErr := filepath.Glob(filepath.Join(tmp, "gitmoot-exec-*"))
		if globErr != nil || len(left) != 0 {
			t.Fatalf("after %q the sandbox still holds %q (%v); want the capture retired", script, left, globErr)
		}
	}
	harness.mu.Lock()
	defer harness.mu.Unlock()
	if retired != 2 {
		t.Fatalf("retired %d captures; want one per command", retired)
	}
}

// A capture the sandbox cannot set up never fails the command: it runs
// unwrapped and reports its own status and output, and a detached stream then
// has no copy to replay, so the gap is reported rather than a short copy
// (#3052).
func TestRemoteExecCopyFailureNeverFailsACompleteStream3052(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", notADir) // mkdir of the capture fails
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))

	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{Name: "sh", Args: []string{"-c", gapScript}, Dir: workspacePath})
	if err != nil {
		t.Fatal(err)
	}
	result, err := stream.Wait()
	var exit *e2b.ExitError
	if !errors.As(err, &exit) || exit.Code != 3 || result.Stdout != "first\n{\"type\":\"agent_end\",\"final\":true}\n" || result.Stderr != "warn\n" {
		t.Fatalf("Wait = %+v, %v; want the command's own exit 3 and its whole output", result, err)
	}

	harness.mu.Lock()
	harness.dropStart = func(args []string) bool { return slices.Contains(args, "gitmoot-exec") }
	harness.mu.Unlock()
	stream, err = backend.Exec(context.Background(), instance, execbackend.Command{Name: "sh", Args: []string{"-c", gapScript}, Dir: workspacePath})
	if err != nil {
		t.Fatal(err)
	}
	_, err = stream.Wait()
	var gap *e2b.StreamGapError
	if !errors.As(err, &gap) {
		t.Fatalf("Wait = %v; want the gap reported, since there is no copy to replay", err)
	}
}

// A filter that ends early must not end the command: the wrapper drains what
// the filter left unread and marks the copy incomplete (#3266).
func TestCaptureWrapperOutlivesAFailedFilter3266(t *testing.T) {
	sed := failingHelper(t, "sed", "exit 4")
	const script = `i=0; while [ $i -lt 40000 ]; do echo "row $i 0123456789"; i=$((i+1)); done; echo last; exit 3`
	stdout, _, code, dir := runCaptureWrapper(t, t.TempDir(), "NOSED", e2b.StartRequest{Name: "sh", Args: []string{"-c", script}}, captureCopyLimit, sed, "skipped")
	if rows := strings.Count(stdout, "\n"); code != 3 || rows != 40001 || !strings.HasSuffix(stdout, "\nlast\n") {
		t.Fatalf("wrapper exit %d with %d rows; want the command's exit 3 and all 40001 rows", code, rows)
	}
	if exists(filepath.Join(dir, "complete")) {
		t.Fatal("a copy whose filter failed is marked complete")
	}
}

// A read whose response starts and then stalls is read again long before the
// whole read-back runs out of time (#3266).
func TestRemoteExecReadsAStalledCopyAgain3266(t *testing.T) {
	previous := captureReadAttemptTimeout
	captureReadAttemptTimeout = 2 * time.Second
	t.Cleanup(func() { captureReadAttemptTimeout = previous })
	replaceReplayDelays(t, 0)
	t.Setenv("TMPDIR", t.TempDir())
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stalled := false
	harness.mu.Lock()
	harness.dropStart = func(args []string) bool {
		if slices.Contains(args, captureReplayScript) && !stalled {
			stalled = true
			harness.mu.Unlock()
			<-release
			harness.mu.Lock()
			return false
		}
		return slices.Contains(args, "gitmoot-exec")
	}
	harness.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := execbackend.InstanceRunner{Backend: backend, Instance: instance}.RunStream(ctx, workspacePath, io.Discard, "sh", "-c", "echo first; echo second")
	if err != nil || result.Stdout != "first\nsecond\n" {
		t.Fatalf("RunStream = %q, %v; want the whole output, read again after the stall", result.Stdout, err)
	}
}
