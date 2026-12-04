//go:build linux

package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/agyaddon"
	"golang.org/x/sys/unix"
)

func openTestPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	masterFD, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("cannot open /dev/ptmx on this host: %v", err)
	}
	master := os.NewFile(uintptr(masterFD), "/dev/ptmx")
	if err := unix.IoctlSetPointerInt(masterFD, unix.TIOCSPTLCK, 0); err != nil {
		_ = master.Close()
		t.Fatalf("unlock pty: %v", err)
	}
	ptyNum, err := unix.IoctlGetUint32(masterFD, unix.TIOCGPTN)
	if err != nil {
		_ = master.Close()
		t.Fatalf("get pty number: %v", err)
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", ptyNum)
	slave, err := os.OpenFile(slavePath, os.O_RDWR, 0)
	if err != nil {
		_ = master.Close()
		t.Fatalf("open %s: %v", slavePath, err)
	}
	t.Cleanup(func() {
		_ = slave.Close()
		_ = master.Close()
	})
	return master, slave
}

func startInteractiveTestProcess(t *testing.T, extraArgs ...string) (int, uint64) {
	t.Helper()
	_, slave := openTestPTY(t)
	// Emit a readiness line so sh has finished execve and populated
	// /proc/<pid>/cmdline before the test inspects it, and append `; true` so
	// sh does not tail-call exec `sleep 30` and overwrite its argv.
	args := append([]string{"-c", "printf 'ready\\n'; sleep 30; true", "agy"}, extraArgs...)
	cmd := exec.Command("sh", args...)
	cmd.Stdin = slave
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start interactive child: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	line, err := bufio.NewReader(stdoutPipe).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("wait for interactive child readiness: line=%q err=%v", line, err)
	}
	startTime, err := agyaddon.ProcessStartTime(cmd.Process.Pid)
	if err != nil || startTime == 0 {
		t.Fatalf("ProcessStartTime(%d) = (%d, %v)", cmd.Process.Pid, startTime, err)
	}
	return cmd.Process.Pid, startTime
}

// TestPluginAgyHookRequiresMatchingArgvConversationID exercises the real procfs
// classification path (without stubbing agyIsInteractive) to verify that the
// hook injects the registration nudge only when the hook's conversation ID
// matches the ancestor's `--conversation` argv value.
func TestPluginAgyHookRequiresMatchingArgvConversationID(t *testing.T) {
	const rootConv = "2f2a046e-ca40-42c1-9b47-712a25312fbe"

	home := t.TempDir()
	registryDir := filepath.Join(home, ".gitmoot", "run", "agy")

	origFind := agyFindAncestor
	origInput := agyHookInput
	t.Cleanup(func() {
		agyFindAncestor = origFind
		agyHookInput = origInput
	})

	runHook := func(t *testing.T, pid int, startTime uint64, convID string) string {
		t.Helper()
		agyFindAncestor = func() (int, uint64, error) { return pid, startTime, nil }
		agyHookInput = strings.NewReader(fmt.Sprintf(
			`{"conversationId":%q,"hookEventName":"PreInvocation","invocationNum":0}`, convID,
		))
		var stdout, stderr bytes.Buffer
		if code := Run([]string{"plugin", "agy-hook", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
			t.Fatalf("agy-hook exit %d: %s", code, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}

	assertNudge := func(t *testing.T, pid int, raw string) {
		t.Helper()
		var got struct {
			InjectSteps []struct {
				SystemMessage *struct {
					SystemMessage string `json:"systemMessage"`
				} `json:"systemMessage"`
			} `json:"injectSteps"`
		}
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("invalid hook JSON %q: %v", raw, err)
		}
		if len(got.InjectSteps) != 1 || got.InjectSteps[0].SystemMessage == nil {
			proc, procErr := agyaddon.IsInteractiveAgyProcess(pid)
			rawCmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
			fd0, fd0Err := os.Readlink(fmt.Sprintf("/proc/%d/fd/0", pid))
			t.Fatalf("hook output = %q, want 1 injectSteps.systemMessage (proc=%+v procErr=%v cmdline=%q fd0=%q fd0Err=%v)", raw, proc, procErr, rawCmdline, fd0, fd0Err)
		}
	}

	t.Run("space_separated_conversation", func(t *testing.T) {
		pid, startTime := startInteractiveTestProcess(t, "--dangerously-skip-permissions", "--conversation", rootConv)

		if got := runHook(t, pid, startTime, "child-conv-without-parent-field"); got != "{}" {
			t.Fatalf("child conversation id != argv id: stdout = %q, want {}", got)
		}
		assertNudge(t, pid, runHook(t, pid, startTime, rootConv))
	})

	t.Run("equals_conversation", func(t *testing.T) {
		pid, startTime := startInteractiveTestProcess(t, "--dangerously-skip-permissions", "--conversation="+rootConv)

		if got := runHook(t, pid, startTime, "child-conv-without-parent-field"); got != "{}" {
			t.Fatalf("child conversation id != argv id: stdout = %q, want {}", got)
		}
		assertNudge(t, pid, runHook(t, pid, startTime, rootConv))
	})

	t.Run("no_conversation_in_argv", func(t *testing.T) {
		pid, startTime := startInteractiveTestProcess(t, "--dangerously-skip-permissions")

		if got := runHook(t, pid, startTime, rootConv); got != "{}" {
			t.Fatalf("no --conversation in argv: stdout = %q, want {}", got)
		}
	})
}
