package subprocess

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// WrappingRunner launches commands through Gitmoot's hidden sandbox-exec shim.
// It is intended to wrap the innermost GroupRunner, beneath TeeRunner, so live
// output and process-group cancellation retain their existing behavior.
type WrappingRunner struct {
	Inner           Runner
	Executable      string
	ReadablePaths   []string
	ReadableFiles   []string
	WritablePaths   []string
	ReadOnlyWorkdir bool
	// NoExecution launches the command under sandbox-exec --no-execution
	// (#2364): nothing but the command itself may be executed. It implies a
	// read-only working directory.
	NoExecution bool
	// Env is appended to the sandbox-exec process environment and inherited by
	// the exec'd runtime. It is empty for every existing wrapper except Claude
	// produce, which points CLAUDE_CONFIG_DIR and XDG_CACHE_HOME at the
	// job-private state root it was granted, so the runtime never writes the
	// operator profile or the ambient cache.
	Env []string
	// Attachments receives the files StageAttachment staged, which the sandbox
	// then grants as read-only files. It is a pointer so every copy of the
	// runner (the wrappers above hold it by value) sees the same set. A
	// sandbox that names its reads needs it to stage at all.
	Attachments *AttachmentReads
}

// AttachmentReads is the set of staged attachment files a sandbox must be able
// to read. Safe for concurrent use.
type AttachmentReads struct {
	mu    sync.Mutex
	files []string
}

func (a *AttachmentReads) add(path string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.files = append(a.files, path)
}

func (a *AttachmentReads) remove(path string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if i := slices.Index(a.files, path); i >= 0 {
		a.files = slices.Delete(a.files, i, i+1)
	}
}

// Files lists the staged files the sandbox currently grants.
func (a *AttachmentReads) Files() []string {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.files)
}

// SandboxReadsWholeFilesystem is sandbox-exec's rule for when no read is
// named: the whole filesystem stays readable and only writes are confined.
// The sandbox and the staging code share it so they cannot disagree.
func SandboxReadsWholeFilesystem(readPaths, readFiles []string) bool {
	return len(readPaths) == 0 && len(readFiles) == 0
}

func (r WrappingRunner) inner() Runner {
	if r.Inner != nil {
		return r.Inner
	}
	return GroupRunner{}
}

func (r WrappingRunner) command(command string, args []string) (string, []string, error) {
	executable := r.Executable
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			return "", nil, fmt.Errorf("resolve Gitmoot executable: %w", err)
		}
	}
	wrapped := []string{"sandbox-exec"}
	if r.NoExecution {
		wrapped = append(wrapped, "--no-execution")
	} else if r.ReadOnlyWorkdir {
		wrapped = append(wrapped, "--read-only-workdir")
	}
	for _, path := range r.ReadablePaths {
		wrapped = append(wrapped, "--read", path)
	}
	for _, path := range r.ReadableFiles {
		wrapped = append(wrapped, "--read-file", path)
	}
	for _, path := range r.Attachments.Files() {
		wrapped = append(wrapped, "--read-file", path)
	}
	for _, path := range r.WritablePaths {
		wrapped = append(wrapped, "--write", path)
	}
	wrapped = append(wrapped, "--", command)
	wrapped = append(wrapped, args...)
	return executable, wrapped, nil
}

func (r WrappingRunner) Run(ctx context.Context, dir string, command string, args ...string) (Result, error) {
	executable, wrapped, err := r.command(command, args)
	if err != nil {
		return Result{}, err
	}
	if len(r.Env) > 0 {
		if inner, ok := r.inner().(EnvRunner); ok {
			return inner.RunEnv(ctx, dir, r.Env, executable, wrapped...)
		}
		return Result{}, errors.New("wrapped runner does not support environment injection")
	}
	return r.inner().Run(ctx, dir, executable, wrapped...)
}

func (r WrappingRunner) RunWithPID(ctx context.Context, dir string, onPID PIDCallback, command string, args ...string) (Result, error) {
	executable, wrapped, err := r.command(command, args)
	if err != nil {
		return Result{}, err
	}
	if len(r.Env) > 0 {
		if inner, ok := r.inner().(EnvPIDRunner); ok {
			return inner.RunEnvWithPID(ctx, dir, r.Env, onPID, executable, wrapped...)
		}
		return r.Run(ctx, dir, command, args...)
	}
	if inner, ok := r.inner().(PIDRunner); ok {
		return inner.RunWithPID(ctx, dir, onPID, executable, wrapped...)
	}
	return r.inner().Run(ctx, dir, executable, wrapped...)
}

func (r WrappingRunner) RunStream(ctx context.Context, dir string, out io.Writer, command string, args ...string) (Result, error) {
	executable, wrapped, err := r.command(command, args)
	if err != nil {
		return Result{}, err
	}
	if len(r.Env) > 0 {
		if inner, ok := r.inner().(EnvStreamRunner); ok {
			return inner.RunEnvStream(ctx, dir, r.Env, out, executable, wrapped...)
		}
		return Result{}, errors.New("wrapped streaming runner does not support environment injection")
	}
	if inner, ok := r.inner().(StreamRunner); ok {
		return inner.RunStream(ctx, dir, out, executable, wrapped...)
	}
	return r.inner().Run(ctx, dir, executable, wrapped...)
}

func (r WrappingRunner) RunStreamWithPID(ctx context.Context, dir string, out io.Writer, onPID PIDCallback, command string, args ...string) (Result, error) {
	executable, wrapped, err := r.command(command, args)
	if err != nil {
		return Result{}, err
	}
	if len(r.Env) > 0 {
		if inner, ok := r.inner().(EnvPIDStreamRunner); ok {
			return inner.RunEnvStreamWithPID(ctx, dir, r.Env, out, onPID, executable, wrapped...)
		}
		return r.RunStream(ctx, dir, out, command, args...)
	}
	if inner, ok := r.inner().(PIDStreamRunner); ok {
		return inner.RunStreamWithPID(ctx, dir, out, onPID, executable, wrapped...)
	}
	if out == nil {
		if inner, ok := r.inner().(PIDRunner); ok {
			return inner.RunWithPID(ctx, dir, onPID, executable, wrapped...)
		}
	}
	return r.RunStream(ctx, dir, out, command, args...)
}

func (r WrappingRunner) RunEnv(ctx context.Context, dir string, env []string, command string, args ...string) (Result, error) {
	executable, wrapped, err := r.command(command, args)
	if err != nil {
		return Result{}, err
	}
	// Wrapper-owned values come last so a caller cannot move mutable runtime
	// state back outside the paths granted to sandbox-exec.
	merged := append(append([]string{}, env...), r.Env...)
	if inner, ok := r.inner().(EnvRunner); ok {
		return inner.RunEnv(ctx, dir, merged, executable, wrapped...)
	}
	if len(merged) != 0 {
		return Result{}, errors.New("wrapped runner does not support environment injection")
	}
	return r.inner().Run(ctx, dir, executable, wrapped...)
}

func (r WrappingRunner) RunEnvStream(ctx context.Context, dir string, env []string, out io.Writer, command string, args ...string) (Result, error) {
	executable, wrapped, err := r.command(command, args)
	if err != nil {
		return Result{}, err
	}
	// Wrapper-owned values remain last, matching RunEnv, so callers cannot move
	// mutable runtime state outside the paths granted to sandbox-exec.
	merged := append(append([]string{}, env...), r.Env...)
	if inner, ok := r.inner().(EnvStreamRunner); ok {
		return inner.RunEnvStream(ctx, dir, merged, out, executable, wrapped...)
	}
	if len(merged) == 0 {
		if inner, ok := r.inner().(StreamRunner); ok {
			return inner.RunStream(ctx, dir, out, executable, wrapped...)
		}
	}
	return Result{}, errors.New("wrapped streaming runner does not support environment injection")
}

func (r WrappingRunner) RunEnvWithPID(ctx context.Context, dir string, env []string, onPID PIDCallback, command string, args ...string) (Result, error) {
	executable, wrapped, err := r.command(command, args)
	if err != nil {
		return Result{}, err
	}
	merged := append(append([]string{}, env...), r.Env...)
	if inner, ok := r.inner().(EnvPIDRunner); ok {
		return inner.RunEnvWithPID(ctx, dir, merged, onPID, executable, wrapped...)
	}
	if len(merged) == 0 {
		if inner, ok := r.inner().(PIDRunner); ok {
			return inner.RunWithPID(ctx, dir, onPID, executable, wrapped...)
		}
	}
	return r.RunEnv(ctx, dir, env, command, args...)
}

func (r WrappingRunner) RunEnvStreamWithPID(ctx context.Context, dir string, env []string, out io.Writer, onPID PIDCallback, command string, args ...string) (Result, error) {
	executable, wrapped, err := r.command(command, args)
	if err != nil {
		return Result{}, err
	}
	merged := append(append([]string{}, env...), r.Env...)
	if inner, ok := r.inner().(EnvPIDStreamRunner); ok {
		return inner.RunEnvStreamWithPID(ctx, dir, merged, out, onPID, executable, wrapped...)
	}
	if len(merged) == 0 {
		if inner, ok := r.inner().(PIDStreamRunner); ok {
			return inner.RunStreamWithPID(ctx, dir, out, onPID, executable, wrapped...)
		}
	}
	return r.RunEnvStream(ctx, dir, env, out, command, args...)
}

func (r WrappingRunner) LookPath(file string) (string, error) {
	return r.inner().LookPath(file)
}

// StageAttachment stages where the command runs, then makes the file readable
// inside the sandbox. The inner runner stages when it can (an execution
// instance writes inside itself, owned by the instance's user); otherwise the
// command runs on this host and the file goes in the temp dir. Either way the
// path joins Attachments, which the sandbox grants as a read-only file, and the
// cleanup withdraws it. A sandbox that reads the whole filesystem needs no
// grant, so it only forwards; one that names its reads but has no Attachments
// refuses, because nothing could make the file readable.
func (r WrappingRunner) StageAttachment(ctx context.Context, name string, content []byte) (string, func(), error) {
	stager, innerStages := r.inner().(AttachmentStager)
	if SandboxReadsWholeFilesystem(r.ReadablePaths, r.ReadableFiles) {
		if innerStages {
			return stager.StageAttachment(ctx, name, content)
		}
		return "", func() {}, fmt.Errorf("sandbox runner reads the whole filesystem: %w", ErrAttachmentStagingUnsupported)
	}
	if r.Attachments == nil {
		return "", func() {}, fmt.Errorf("sandbox runner names its reads but has no attachment grants for %q", name)
	}
	path, cleanup, err := "", func() {}, error(ErrAttachmentStagingUnsupported)
	if innerStages {
		path, cleanup, err = stager.StageAttachment(ctx, name, content)
	}
	if errors.Is(err, ErrAttachmentStagingUnsupported) {
		path, cleanup, err = StageLocalAttachment("", name, content)
	}
	if err != nil {
		return "", func() {}, err
	}
	r.Attachments.add(path)
	return path, func() {
		r.Attachments.remove(path)
		cleanup()
	}, nil
}

// StageLocalAttachment writes content to name inside a fresh private directory
// under parent (the process temp dir when parent is empty). The cleanup removes
// the directory.
func StageLocalAttachment(parent, name string, content []byte) (string, func(), error) {
	dir, err := os.MkdirTemp(parent, "gitmoot-attachment-*")
	if err != nil {
		return "", func() {}, fmt.Errorf("stage attachment %q: %w", name, err)
	}
	remove := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		remove()
		return "", func() {}, fmt.Errorf("write attachment %q: %w", name, err)
	}
	return path, remove, nil
}
