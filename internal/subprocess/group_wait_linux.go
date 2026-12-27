//go:build linux

package subprocess

import (
	"context"
	"os/exec"
	"syscall"
)

// waitGroup waits for cmd's main process WITHOUT reaping it (WNOWAIT) and then
// SIGKILLs its process group. The unreaped zombie keeps the group id taken, so
// the signal cannot reach an unrelated group that reused the number. Killing the
// helpers before cmd.Wait also closes the output pipes they inherited, which
// otherwise held a clean exit up for the whole WaitDelay.
func waitGroup(_ context.Context, cmd *exec.Cmd) error {
	const idTypePID = 1 // P_PID, which package syscall does not name
	pid := cmd.Process.Pid
	errno := syscall.EINTR
	for errno == syscall.EINTR {
		_, _, errno = syscall.Syscall6(syscall.SYS_WAITID, idTypePID, uintptr(pid), 0, syscall.WEXITED|syscall.WNOWAIT, 0, 0)
	}
	if errno == 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	return cmd.Wait()
}
