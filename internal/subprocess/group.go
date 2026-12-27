package subprocess

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"
)

// groupKillGrace is how long the main process of a cancelled group gets to exit
// after SIGTERM before it is SIGKILLed. Once it is gone, waitGroup ends the rest.
const groupKillGrace = 10 * time.Second

// GroupRunner runs commands in their own process group. On context cancellation
// it signals the WHOLE group (SIGTERM, then SIGKILL after a grace period), and on
// Linux it also kills what is left of the group after a normal end. Plain exec.CommandContext only kills the immediate child, which
// orphans grandchildren — runtime CLIs like codex/claude spawn helpers that
// must die with the job. Used by the runtime adapters; short-lived tool calls
// (gh, git) keep the plain ExecRunner. A child that deliberately calls setsid
// escapes both this group and its cleanup; that residual is out of scope.
type GroupRunner struct {
	// MaxOutputBytes, when positive, retains only the tail of stdout and stderr
	// independently. Zero preserves the historical unbounded capture behavior.
	MaxOutputBytes int
	// Credential, when non-nil, is applied by the kernel before the command
	// starts. Start errors are returned unchanged; callers must never retry the
	// command without the credential.
	Credential *syscall.Credential
}

func (r GroupRunner) Run(ctx context.Context, dir string, command string, args ...string) (Result, error) {
	return r.RunEnv(ctx, dir, nil, command, args...)
}

func (r GroupRunner) RunWithPID(ctx context.Context, dir string, onPID PIDCallback, command string, args ...string) (Result, error) {
	return r.RunEnvWithPID(ctx, dir, nil, onPID, command, args...)
}

// RunEnv gives GroupRunner the EnvRunner contract: process-group kill semantics
// PLUS extra KEY=VALUE env vars appended to the inherited environment, without
// losing whole-tree cancellation. A nil/empty env is byte-identical to Run.

func (r GroupRunner) RunEnv(ctx context.Context, dir string, env []string, command string, args ...string) (Result, error) {
	if r.MaxOutputBytes > 0 {
		return runGroupEnvBounded(ctx, dir, env, r.MaxOutputBytes, r.Credential, nil, command, args...)
	}
	return runGroupEnv(ctx, dir, env, r.Credential, nil, command, args...)
}

func (r GroupRunner) RunEnvWithPID(ctx context.Context, dir string, env []string, onPID PIDCallback, command string, args ...string) (Result, error) {
	if r.MaxOutputBytes > 0 {
		return runGroupEnvBounded(ctx, dir, env, r.MaxOutputBytes, r.Credential, onPID, command, args...)
	}
	return runGroupEnv(ctx, dir, env, r.Credential, onPID, command, args...)
}

// RunStream gives GroupRunner the StreamRunner contract: process-group kill
// semantics PLUS a live line-tee of the child's stdout/stderr to out. It is what
// TeeRunner{} defaults to, so teeing a runtime adapter's output into a per-job
// log keeps the same whole-group cancellation the adapters rely on. A nil out
// degrades to Run.
func (r GroupRunner) RunStream(ctx context.Context, dir string, out io.Writer, command string, args ...string) (Result, error) {
	return r.RunEnvStream(ctx, dir, nil, out, command, args...)
}

func (r GroupRunner) RunStreamWithPID(ctx context.Context, dir string, out io.Writer, onPID PIDCallback, command string, args ...string) (Result, error) {
	return r.RunEnvStreamWithPID(ctx, dir, nil, out, onPID, command, args...)
}

func (r GroupRunner) RunEnvStream(ctx context.Context, dir string, env []string, out io.Writer, command string, args ...string) (Result, error) {
	return runGroupEnvStream(ctx, dir, env, out, r.Credential, nil, command, args...)
}

func (r GroupRunner) RunEnvStreamWithPID(ctx context.Context, dir string, env []string, out io.Writer, onPID PIDCallback, command string, args ...string) (Result, error) {
	return runGroupEnvStream(ctx, dir, env, out, r.Credential, onPID, command, args...)
}

func (GroupRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

func runGroupEnv(ctx context.Context, dir string, extraEnv []string, credential *syscall.Credential, onPID PIDCallback, command string, args ...string) (Result, error) {
	cmd := newGroupCmd(ctx, dir, command, args, credential)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}

	var stdout, stderr bytes.Buffer
	stdoutCapture, stdoutText := RetainStdout(ctx, &stdout)
	cmd.Stdout = stdoutCapture
	cmd.Stderr = &stderr

	err := startAndWaitGroup(ctx, cmd, onPID)
	return Result{
		Command: command,
		Args:    args,
		Stdout:  stdoutText(),
		Stderr:  stderr.String(),
	}, err
}

// runGroupEnvBounded is runGroupEnv with bounded tail capture for stdout and
// stderr. It preserves the same process-group cancellation, WaitDelay, and final
// SIGKILL sweep while preventing a noisy child from growing memory without bound.
func runGroupEnvBounded(ctx context.Context, dir string, extraEnv []string, maxOutputBytes int, credential *syscall.Credential, onPID PIDCallback, command string, args ...string) (Result, error) {
	cmd := newGroupCmd(ctx, dir, command, args, credential)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	stdout := tailBuffer{max: maxOutputBytes}
	stderr := tailBuffer{max: maxOutputBytes}
	stdoutCapture, stdoutText := RetainStdout(ctx, &stdout)
	cmd.Stdout = stdoutCapture
	cmd.Stderr = &stderr
	err := startAndWaitGroup(ctx, cmd, onPID)
	return Result{Command: command, Args: args, Stdout: stdoutText(), Stderr: stderr.String()}, err
}

type tailBuffer struct {
	max  int
	data []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.max <= 0 {
		return n, nil
	}
	b.data = append(b.data, p...)
	if len(b.data) > b.max {
		b.data = append(b.data[:0], b.data[len(b.data)-b.max:]...)
	}
	return n, nil
}

func (b *tailBuffer) String() string { return string(b.data) }

func runGroupEnvStream(ctx context.Context, dir string, extraEnv []string, out io.Writer, credential *syscall.Credential, onPID PIDCallback, command string, args ...string) (Result, error) {
	if out == nil {
		return runGroupEnv(ctx, dir, extraEnv, credential, onPID, command, args...)
	}
	cmd := newGroupCmd(ctx, dir, command, args, credential)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	return runStreamingCmdWithStarter(ctx, cmd.Cmd, out, func() error {
		return startAndWaitGroup(ctx, cmd, onPID)
	}, command, args)
}

// groupCmd is a command that leads its own process group.
type groupCmd struct {
	*exec.Cmd
	// ended is set once the main process has exited but is not reaped yet.
	ended atomic.Bool
}

// newGroupCmd builds a groupCmd wired for process-group semantics; run it with
// startAndWaitGroup. The child gets its own pgid (Setpgid), equal to its pid, so
// the daemon never signals itself; on ctx cancel the whole group is SIGTERMed
// (syscall.Kill takes the pgid negated, golang/go#53199); WaitDelay force-kills
// a stuck main child after the grace.
func newGroupCmd(ctx context.Context, dir string, command string, args []string, credential *syscall.Credential) *groupCmd {
	cmd := &groupCmd{Cmd: exec.CommandContext(ctx, command, args...)}
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: credential}
	cmd.Cancel = func() error {
		if cmd.ended.Load() {
			// The result stands; waitGroup is only draining the helpers.
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			// Tells exec the command had already finished.
			return os.ErrProcessDone
		}
		return err
	}
	// If the main child ignores SIGTERM, Wait force-kills it after the grace.
	cmd.WaitDelay = groupKillGrace
	return cmd
}

// startAndWaitGroup runs cmd and SIGKILLs whatever is left of its process group
// once its main process has ended, however it ended (#1361).
func startAndWaitGroup(ctx context.Context, cmd *groupCmd, onPID PIDCallback) error {
	return startThen(cmd.Cmd, onPID, func() error { return waitGroup(ctx, cmd) })
}
