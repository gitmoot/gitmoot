//go:build linux

package sandbox

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A sandboxed runtime must not be able to signal any process outside its seat
// (2026-12-08: a review seat's `kill -s TERM -- -1` stopped every process on
// the host). The probe targets one host process by pid instead of -1, so a
// regression fails this test rather than taking down the machine running it.
func TestSandboxExecRuntimeCannotSignalHostProcessesE2E(t *testing.T) {
	requirePIDNamespaceLaunch(t)
	gitmoot := buildGitmootBinary(t)

	victim := exec.Command("sleep", "300")
	if err := victim.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = victim.Process.Kill(); _ = victim.Wait() })
	pid := strconv.Itoa(victim.Process.Pid)

	// Inside the seat: its own pid is small (a fresh namespace), signalling
	// the host victim's pid fails, and the command still runs and exits 0.
	probe := exec.Command(gitmoot, "sandbox-exec", "--write", t.TempDir(), "--", "/bin/sh", "-c",
		`echo "self=$$"; if kill -TERM "$0" 2>/dev/null; then echo signalled; else echo refused; fi`, pid)
	probe.Dir = t.TempDir()
	output, err := probe.CombinedOutput()
	if err != nil {
		t.Fatalf("sandbox-exec probe failed: %v\n%s", err, output)
	}
	text := string(output)
	if !strings.Contains(text, "refused") || strings.Contains(text, "signalled") {
		t.Fatalf("seat could signal host pid %s:\n%s", pid, text)
	}
	if self := strings.TrimPrefix(strings.Fields(text)[0], "self="); self == pid || len(self) > 2 {
		t.Fatalf("seat pid %q is not namespace-local:\n%s", self, text)
	}
	time.Sleep(100 * time.Millisecond)
	if err := victim.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("host victim %s died: %v", pid, err)
	}
}

// The worker cancels a seat by signalling the sandbox-exec it started; the
// signal must still reach the runtime through the namespace init, and the
// seat's exit status must report it.
func TestSandboxExecRelaysTerminationIntoThePIDNamespaceE2E(t *testing.T) {
	requirePIDNamespaceLaunch(t)
	gitmoot := buildGitmootBinary(t)
	seat := exec.Command(gitmoot, "sandbox-exec", "--write", t.TempDir(), "--", "/bin/sh", "-c",
		`trap 'echo got-term; exit 7' TERM; echo ready; sleep 30 & wait`)
	seat.Dir = t.TempDir()
	out, err := seat.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := seat.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _ := out.Read(buf)
	if !strings.Contains(string(buf[:n]), "ready") {
		_ = seat.Process.Kill()
		t.Fatalf("seat did not start: %q", buf[:n])
	}
	if err := seat.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	rest := make([]byte, 64)
	m, _ := out.Read(rest)
	err = seat.Wait()
	if !strings.Contains(string(rest[:m]), "got-term") || seat.ProcessState.ExitCode() != 7 {
		t.Fatalf("SIGTERM not relayed: output %q, exit %d, err %v", rest[:m], seat.ProcessState.ExitCode(), err)
	}
}

// The worker cancels with a signal to the seat's whole process group. The
// runtime must get it once, as it did when sandbox-exec exec'd it: a runtime
// that reads a second SIGTERM as "force quit" would skip its graceful shutdown.
func TestSandboxExecDeliversAGroupSignalToTheRuntimeOnceE2E(t *testing.T) {
	requirePIDNamespaceLaunch(t)
	gitmoot := buildGitmootBinary(t)
	seat := exec.Command(gitmoot, "sandbox-exec", "--write", t.TempDir(), "--", "/bin/sh", "-c",
		`trap 'echo got-term' TERM; echo ready; sleep 30 & wait; sleep 2 & wait; sleep 2 & wait; exit 7`)
	seat.Dir = t.TempDir()
	seat.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := seat.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := seat.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _ := out.Read(buf)
	if !strings.Contains(string(buf[:n]), "ready") {
		_ = syscall.Kill(-seat.Process.Pid, syscall.SIGKILL)
		t.Fatalf("seat did not start: %q", buf[:n])
	}
	if err := syscall.Kill(-seat.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	rest, _ := io.ReadAll(out)
	err = seat.Wait()
	if got := strings.Count(string(rest), "got-term"); got != 1 || seat.ProcessState.ExitCode() != 7 {
		t.Fatalf("runtime got SIGTERM %d times, want 1: output %q, exit %d, err %v", got, rest, seat.ProcessState.ExitCode(), err)
	}
}

// SIGKILL of the host-side sandbox-exec alone, which no handler can see, must
// still end the whole seat: the init notices its parent is gone and the
// namespace dies with it.
func TestSandboxExecSIGKILLEndsTheNamespaceE2E(t *testing.T) {
	requirePIDNamespaceLaunch(t)
	gitmoot := buildGitmootBinary(t)
	// A fractional duration makes the command line unique to this run and
	// bounds the fixture's life if teardown ever fails.
	marker := "90." + strconv.Itoa(os.Getpid()) + strconv.FormatInt(time.Now().UnixNano()%1000000, 10)
	cmdline := "sleep\x00" + marker + "\x00"
	seat := exec.Command(gitmoot, "sandbox-exec", "--write", t.TempDir(), "--", "/bin/sh", "-c", "exec sleep "+marker)
	seat.Dir = t.TempDir()
	if err := seat.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seat.Process.Kill(); _ = seat.Wait() })
	// The runtime is ready once the exec'ed fixture itself is visible.
	var pids []string
	for deadline := time.Now().Add(10 * time.Second); len(pids) == 0 && time.Now().Before(deadline); {
		if pids = processesRunning(t, cmdline); len(pids) == 0 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if len(pids) != 1 {
		t.Fatalf("seat runtime pids = %v, want exactly one", pids)
	}
	if err := seat.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL host sandbox-exec: %v", err)
	}
	waitErr := seat.Wait()
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("host sandbox-exec wait = %v, want SIGKILL", waitErr)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if len(processesRunning(t, cmdline)) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("seat runtime survived SIGKILL of sandbox-exec: %v", processesRunning(t, cmdline))
}

// processesRunning returns the host pids whose full command line is cmdline.
func processesRunning(t *testing.T, cmdline string) []string {
	t.Helper()
	entries, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		t.Fatal(err)
	}
	var pids []string
	for _, entry := range entries {
		if data, err := os.ReadFile(entry); err == nil && string(data) == cmdline {
			pids = append(pids, filepath.Base(filepath.Dir(entry)))
		}
	}
	return pids
}

// requirePIDNamespaceLaunch skips unless sandbox-exec will namespace the
// seat: only a root caller gets the PID namespace.
func requirePIDNamespaceLaunch(t *testing.T) {
	t.Helper()
	requireLandlockABI(t)
	if os.Geteuid() != 0 {
		t.Skip("the PID namespace is created only for a root sandbox-exec")
	}
}
