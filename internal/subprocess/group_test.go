package subprocess

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestGroupRunnerKillsGrandchildrenOnCancel proves that cancelling the context
// terminates not just the shell but the background grandchild it spawned —
// the failure mode plain exec.CommandContext leaves behind.
func TestGroupRunnerKillsGrandchildrenOnCancel(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		// The shell spawns a long-lived grandchild, records its pid, then waits.
		_, err := GroupRunner{}.Run(ctx, "", "sh", "-c", "sleep 300 & echo $! > "+pidFile+"; wait")
		done <- err
	}()

	// Wait for the grandchild pid to appear.
	var grandchild int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				grandchild = pid
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if grandchild == 0 {
		t.Fatal("grandchild pid never appeared")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("GroupRunner.Run did not return after cancellation")
	}

	// The grandchild must be gone (signal 0 probes existence). Allow a short
	// settling window for the SIGKILL sweep.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(grandchild, 0); err != nil {
			return // dead — success
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("grandchild %d survived group cancellation", grandchild)
}

// TestGroupRunnerNormalCompletionUnaffected: group semantics must not change
// successful runs.
func TestGroupRunnerNormalCompletionUnaffected(t *testing.T) {
	result, err := GroupRunner{}.Run(context.Background(), "", "sh", "-c", "echo hello")
	if err != nil {
		t.Fatalf("GroupRunner.Run: %v", err)
	}
	if strings.TrimSpace(result.Stdout) != "hello" {
		t.Fatalf("stdout = %q", result.Stdout)
	}
}

// TestGroupRunnerRunStreamTeesAndBuffers: the streaming group runner tees live
// to out while returning the same buffered Result as GroupRunner.Run — the tee
// is additive.
func TestGroupRunnerRunStreamTeesAndBuffers(t *testing.T) {
	var tee bytes.Buffer
	result, err := GroupRunner{}.RunStream(context.Background(), "", &tee, "sh", "-c", "echo out; echo err >&2")
	if err != nil {
		t.Fatalf("GroupRunner.RunStream: %v", err)
	}
	if result.Stdout != "out\n" || result.Stderr != "err\n" {
		t.Fatalf("buffered result = %+v", result)
	}
	if got := tee.String(); !strings.Contains(got, "out\n") || !strings.Contains(got, "err\n") {
		t.Fatalf("tee missing streams: %q", got)
	}
}

// TestGroupRunnerRunStreamKillsGrandchildrenOnCancel: streaming must NOT weaken
// the whole-group kill — cancelling still terminates the background grandchild,
// the failure mode plain exec.CommandContext (and the non-group RunStream)
// leaves behind. This is the load-bearing guarantee for teeing runtime adapter
// output.
func TestGroupRunnerRunStreamKillsGrandchildrenOnCancel(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var tee bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, err := GroupRunner{}.RunStream(ctx, "", &tee, "sh", "-c", "sleep 300 & echo $! > "+pidFile+"; wait")
		done <- err
	}()

	var grandchild int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				grandchild = pid
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if grandchild == 0 {
		t.Fatal("grandchild pid never appeared")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("GroupRunner.RunStream did not return after cancellation")
	}

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(grandchild, 0); err != nil {
			return // dead — success
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("grandchild %d survived group cancellation", grandchild)
}

func waitForHelperPID(t *testing.T, pidFile string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("helper pid never appeared")
	return 0
}

func isZombie(pid int) bool {
	fields, err := ProcStatFields("/proc", pid)
	return err == nil && len(fields) > 0 && (fields[0] == "Z" || fields[0] == "X")
}

func assertProcessGone(t *testing.T, pid int, label string) {
	t.Helper()
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil || isZombie(pid) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("helper %d survived %s", pid, label)
}

func TestGroupRunnerCleanExitKillsSurvivingHelper(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	result, err := GroupRunner{}.Run(context.Background(), "", "sh", "-c",
		"sleep 300 >/dev/null 2>&1 & echo $! > "+pidFile+"; echo done")
	if err != nil {
		t.Fatalf("GroupRunner.Run: %v", err)
	}
	if strings.TrimSpace(result.Stdout) != "done" {
		t.Fatalf("stdout = %q, want done", result.Stdout)
	}
	helper := waitForHelperPID(t, pidFile)
	assertProcessGone(t, helper, "clean exit")
}

func TestGroupRunnerCleanExitWithOpenStdioHelperDoesNotStall(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	start := time.Now()
	result, err := GroupRunner{}.Run(context.Background(), "", "sh", "-c",
		"sleep 300 & echo $! > "+pidFile+"; echo done")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("GroupRunner.Run: %v (elapsed %s)", err, elapsed)
	}
	if strings.TrimSpace(result.Stdout) != "done" {
		t.Fatalf("stdout = %q, want done", result.Stdout)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("GroupRunner.Run stalled for %s waiting on helper-held stdio pipes", elapsed)
	}
	helper := waitForHelperPID(t, pidFile)
	assertProcessGone(t, helper, "clean exit with open stdio")
}

func TestGroupRunnerRunStreamCleanExitKillsSurvivingHelper(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	var tee bytes.Buffer
	result, err := GroupRunner{}.RunStream(context.Background(), "", &tee, "sh", "-c",
		"sleep 300 >/dev/null 2>&1 & echo $! > "+pidFile+"; echo streamed")
	if err != nil {
		t.Fatalf("GroupRunner.RunStream: %v", err)
	}
	if strings.TrimSpace(result.Stdout) != "streamed" || !strings.Contains(tee.String(), "streamed") {
		t.Fatalf("stdout=%q tee=%q, want streamed", result.Stdout, tee.String())
	}
	helper := waitForHelperPID(t, pidFile)
	assertProcessGone(t, helper, "RunStream clean exit")
}

// A wrapper script may send its output through a background filter. What the
// filter still holds when the main process ends must reach the caller (#1361).
func TestGroupRunnerKeepsOutputOfABackgroundFilter(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "f")
	result, err := GroupRunner{}.Run(context.Background(), "", "sh", "-c",
		"mkfifo "+fifo+"; (sleep 0.3; cat) <"+fifo+" & exec >"+fifo+"; echo through-the-filter")
	if err != nil {
		t.Fatalf("GroupRunner.Run: %v", err)
	}
	if strings.TrimSpace(result.Stdout) != "through-the-filter" {
		t.Fatalf("stdout = %q, the filter was killed before it wrote", result.Stdout)
	}
}

func TestGroupRunnerCancelLetsAChildCleanUp(t *testing.T) {
	dir := t.TempDir()
	ready, cleaned := filepath.Join(dir, "ready"), filepath.Join(dir, "cleaned")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(ready); err == nil {
				break
			}
		}
		cancel()
	}()
	_, _ = GroupRunner{}.Run(ctx, "", "sh", "-c",
		`sh -c 'trap "sleep 0.3; echo x >`+cleaned+`; exit 0" TERM; echo x >`+ready+`; while :; do sleep 0.05; done'; echo after`)
	if _, err := os.Stat(cleaned); err != nil {
		t.Fatalf("the child was killed while it handled SIGTERM: %v", err)
	}
}

// A deadline that passes while the helpers of a finished run are drained must not
// turn its result into a failure (#1361).
func TestGroupRunnerDeadlineDuringTheDrainKeepsTheResult(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := GroupRunner{}.Run(ctx, "", "sh", "-c",
		"sleep 300 >/dev/null 2>&1 & echo $! > "+pidFile+"; echo done")
	if ctx.Err() == nil {
		t.Skip("the drain ended before the deadline")
	}
	if err != nil || strings.TrimSpace(result.Stdout) != "done" {
		t.Fatalf("stdout = %q, err = %v, want the finished run's result", result.Stdout, err)
	}
	assertProcessGone(t, waitForHelperPID(t, pidFile), "deadline during the drain")
}
