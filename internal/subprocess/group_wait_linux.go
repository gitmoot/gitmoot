//go:build linux

package subprocess

import (
	"context"
	"syscall"
	"time"
)

// groupDrain is how long the rest of the group may still run once the main
// process has ended: long enough for a background tee to write out what it holds,
// or for a child to act on the SIGTERM of a cancel.
const groupDrain = 2 * time.Second

// waitGroup waits for cmd's main process WITHOUT reaping it (WNOWAIT), lets
// the rest of its group finish for up to groupDrain, and SIGKILLs what is left. The unreaped zombie keeps the group id taken, so
// the signal cannot reach an unrelated group that reused the number. Killing the
// helpers before cmd.Wait also closes the output pipes they inherited, which
// otherwise held a clean exit up for the whole WaitDelay.
func waitGroup(_ context.Context, cmd *groupCmd) error {
	const idTypePID = 1 // P_PID, which package syscall does not name
	pid := cmd.Process.Pid
	errno := syscall.EINTR
	for errno == syscall.EINTR {
		_, _, errno = syscall.Syscall6(syscall.SYS_WAITID, idTypePID, uintptr(pid), 0, syscall.WEXITED|syscall.WNOWAIT, 0, 0)
	}
	if errno == 0 {
		cmd.ended.Store(true)
		deadline := time.Now().Add(groupDrain)
		for GroupHasLiveMembers(pid) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	return cmd.Wait()
}
