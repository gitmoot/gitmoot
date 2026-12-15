package subprocess

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
)

// CuratedGroupRunner is GroupRunner with an explicit base environment. Runtime
// wrappers pass their entries as extraEnv, which is appended after BaseEnv so
// wrapper-owned values keep the existing last-wins behavior.
type CuratedGroupRunner struct {
	BaseEnv        []string
	MaxOutputBytes int
	Credential     *syscall.Credential
	// ScratchDirs are recreated empty with mode 0700 for each subprocess and
	// removed after it exits, including error and cancellation paths.
	ScratchDirs []string
}

func (r CuratedGroupRunner) Run(ctx context.Context, dir string, command string, args ...string) (Result, error) {
	return r.run(ctx, dir, nil, nil, nil, command, args...)
}

func (r CuratedGroupRunner) RunEnv(ctx context.Context, dir string, env []string, command string, args ...string) (Result, error) {
	return r.run(ctx, dir, env, nil, nil, command, args...)
}

func (r CuratedGroupRunner) RunStream(ctx context.Context, dir string, out io.Writer, command string, args ...string) (Result, error) {
	return r.run(ctx, dir, nil, out, nil, command, args...)
}

func (r CuratedGroupRunner) RunEnvStream(ctx context.Context, dir string, env []string, out io.Writer, command string, args ...string) (Result, error) {
	return r.run(ctx, dir, env, out, nil, command, args...)
}

func (r CuratedGroupRunner) RunWithPID(ctx context.Context, dir string, onPID PIDCallback, command string, args ...string) (Result, error) {
	return r.run(ctx, dir, nil, nil, onPID, command, args...)
}

func (r CuratedGroupRunner) RunEnvWithPID(ctx context.Context, dir string, env []string, onPID PIDCallback, command string, args ...string) (Result, error) {
	return r.run(ctx, dir, env, nil, onPID, command, args...)
}

func (r CuratedGroupRunner) RunStreamWithPID(ctx context.Context, dir string, out io.Writer, onPID PIDCallback, command string, args ...string) (Result, error) {
	return r.run(ctx, dir, nil, out, onPID, command, args...)
}

func (r CuratedGroupRunner) RunEnvStreamWithPID(ctx context.Context, dir string, env []string, out io.Writer, onPID PIDCallback, command string, args ...string) (Result, error) {
	return r.run(ctx, dir, env, out, onPID, command, args...)
}

func (r CuratedGroupRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

func (r CuratedGroupRunner) run(ctx context.Context, dir string, extraEnv []string, out io.Writer, onPID PIDCallback, command string, args ...string) (Result, error) {
	// Cleanup is registered before prepare so a partial prepare failure still
	// removes whatever was created instead of leaking scratch directories.
	defer r.cleanupScratch()
	if err := r.prepareScratch(); err != nil {
		return Result{Command: command, Args: args}, err
	}
	env := make([]string, 0, len(r.BaseEnv)+len(extraEnv))
	env = append(env, r.BaseEnv...)
	env = append(env, extraEnv...)
	if out != nil {
		if onPID != nil {
			return runCuratedGroupStreamWithPID(ctx, dir, env, out, r.Credential, onPID, command, args...)
		}
		return runCuratedGroupStream(ctx, dir, env, out, r.Credential, command, args...)
	}
	if r.MaxOutputBytes > 0 {
		if onPID != nil {
			return runCuratedGroupBoundedWithPID(ctx, dir, env, r.MaxOutputBytes, r.Credential, onPID, command, args...)
		}
		return runCuratedGroupBounded(ctx, dir, env, r.MaxOutputBytes, r.Credential, command, args...)
	}
	if onPID != nil {
		return runCuratedGroupWithPID(ctx, dir, env, r.Credential, onPID, command, args...)
	}
	return runCuratedGroup(ctx, dir, env, r.Credential, command, args...)
}

func (r CuratedGroupRunner) prepareScratch() error {
	for _, path := range r.ScratchDirs {
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("reset curated runtime scratch: %w", err)
		}
		if err := os.MkdirAll(path, 0o700); err != nil {
			return fmt.Errorf("create curated runtime scratch: %w", err)
		}
		if err := os.Chmod(path, 0o700); err != nil {
			return fmt.Errorf("chmod curated runtime scratch: %w", err)
		}
		if r.Credential != nil {
			if err := os.Chown(path, int(r.Credential.Uid), int(r.Credential.Gid)); err != nil {
				return fmt.Errorf("chown curated runtime scratch: %w", err)
			}
		}
	}
	return nil
}

func (r CuratedGroupRunner) cleanupScratch() {
	for _, path := range r.ScratchDirs {
		_ = os.RemoveAll(path)
	}
}

func runCuratedGroup(ctx context.Context, dir string, env []string, credential *syscall.Credential, command string, args ...string) (Result, error) {
	cmd, sweep := newGroupCmd(ctx, dir, command, args, credential)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	stdoutCapture, stdoutText := RetainStdout(ctx, &stdout)
	cmd.Stdout = stdoutCapture
	cmd.Stderr = &stderr
	err := cmd.Run()
	sweep()
	return Result{Command: command, Args: args, Stdout: stdoutText(), Stderr: stderr.String()}, err
}

func runCuratedGroupWithPID(ctx context.Context, dir string, env []string, credential *syscall.Credential, onPID PIDCallback, command string, args ...string) (Result, error) {
	cmd, sweep := newGroupCmd(ctx, dir, command, args, credential)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	stdoutCapture, stdoutText := RetainStdout(ctx, &stdout)
	cmd.Stdout = stdoutCapture
	cmd.Stderr = &stderr
	err := startAndWait(cmd, onPID)
	sweep()
	return Result{Command: command, Args: args, Stdout: stdoutText(), Stderr: stderr.String()}, err
}

func runCuratedGroupBounded(ctx context.Context, dir string, env []string, maxOutputBytes int, credential *syscall.Credential, command string, args ...string) (Result, error) {
	cmd, sweep := newGroupCmd(ctx, dir, command, args, credential)
	cmd.Env = env
	stdout := tailBuffer{max: maxOutputBytes}
	stderr := tailBuffer{max: maxOutputBytes}
	stdoutCapture, stdoutText := RetainStdout(ctx, &stdout)
	cmd.Stdout = stdoutCapture
	cmd.Stderr = &stderr
	err := cmd.Run()
	sweep()
	return Result{Command: command, Args: args, Stdout: stdoutText(), Stderr: stderr.String()}, err
}

func runCuratedGroupBoundedWithPID(ctx context.Context, dir string, env []string, maxOutputBytes int, credential *syscall.Credential, onPID PIDCallback, command string, args ...string) (Result, error) {
	cmd, sweep := newGroupCmd(ctx, dir, command, args, credential)
	cmd.Env = env
	stdout := tailBuffer{max: maxOutputBytes}
	stderr := tailBuffer{max: maxOutputBytes}
	stdoutCapture, stdoutText := RetainStdout(ctx, &stdout)
	cmd.Stdout = stdoutCapture
	cmd.Stderr = &stderr
	err := startAndWait(cmd, onPID)
	sweep()
	return Result{Command: command, Args: args, Stdout: stdoutText(), Stderr: stderr.String()}, err
}

func runCuratedGroupStream(ctx context.Context, dir string, env []string, out io.Writer, credential *syscall.Credential, command string, args ...string) (Result, error) {
	if out == nil {
		return runCuratedGroup(ctx, dir, env, credential, command, args...)
	}
	cmd, sweep := newGroupCmd(ctx, dir, command, args, credential)
	cmd.Env = env
	result, err := runStreamingCmd(ctx, cmd, out, command, args)
	sweep()
	return result, err
}

func runCuratedGroupStreamWithPID(ctx context.Context, dir string, env []string, out io.Writer, credential *syscall.Credential, onPID PIDCallback, command string, args ...string) (Result, error) {
	if out == nil {
		return runCuratedGroupWithPID(ctx, dir, env, credential, onPID, command, args...)
	}
	cmd, sweep := newGroupCmd(ctx, dir, command, args, credential)
	cmd.Env = env
	result, err := runStreamingCmdWithPID(ctx, cmd, out, onPID, command, args)
	sweep()
	return result, err
}
