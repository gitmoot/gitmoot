//go:build !linux

package subprocess

import (
	"context"
	"os/exec"
	"syscall"
)

// waitGroup SIGKILLs the rest of a cancelled group after the main process is
// reaped. Without Linux's WNOWAIT the group id may already be reused by then, so
// a run that was not cancelled is left alone.
func waitGroup(ctx context.Context, cmd *exec.Cmd) error {
	err := cmd.Wait()
	if ctx.Err() != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return err
}
