//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
)

// Every sandboxed runtime runs in its own PID namespace (2026-12-08). A review
// seat runs as the daemon's user, which on the fleet host is root, and
// Landlock confines files, not signals: a reviewer's `kill -s TERM -- -1`
// SIGTERMed every process on the host (run
// local-review-review-router-18ef5c1f0a9c50a4-1). Inside its own PID namespace
// a runtime can see and signal only its own descendants, so `kill -1`, a pid
// read from /proc or a guessed pid reaches nothing outside the seat.
//
// The shape is three processes:
//
//	sandbox-exec ARGS                  host side: starts the namespace, relays
//	  sandbox-exec --pid-ns-init ...   pid 1 inside: relays, reaps orphans
//	    sandbox-exec --in-pid-ns ARGS  the existing sandbox, then the runtime
//
// The init stays a gitmoot process instead of exec'ing the runtime as pid 1,
// because the kernel drops any signal sent to a namespace's init that has no
// handler for it, so a runtime that is pid 1 would ignore the worker's SIGTERM.
// When the init dies, for any reason including SIGKILL of the worker's process
// group, the kernel kills every process in the namespace: nothing outlives it.
//
// Each signal reaches the seat once. The init gets its own process group, so
// the worker's group signal reaches only the host side, which forwards it to
// the init; the init forwards it with kill(-1), which inside the namespace
// reaches every seat process but itself, as the group signal did before.
//
// The namespace also gets its own mount namespace with a fresh /proc, so /proc
// describes the seat's processes, not the host's: the sandbox's own /proc/<pid>
// grants then name the seat's processes, and the runtime cannot list host ones.
//
// Only root gets the namespace. Creating it needs CAP_SYS_ADMIN, which a
// non-root caller could get only from a user namespace that many distributions
// strip of capabilities, and a non-root seat already cannot signal another
// user's processes.

// RunInPIDNamespace starts self with args as the init of a new PID and mount
// namespace and relays signals to it until it exits, returning its exit code.
// It needs root. It fails closed: a seat that cannot be isolated does not run.
func RunInPIDNamespace(self string, args []string) (int, error) {
	cmd := exec.Command(self, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWPID | syscall.CLONE_NEWNS,
		Setpgid:    true,
		Pdeathsig:  syscall.SIGKILL,
	}
	code, err := runRelaying(cmd, func(sig syscall.Signal) { _ = cmd.Process.Signal(sig) })
	if err != nil {
		return code, fmt.Errorf("isolate the runtime in its own PID namespace: %w", err)
	}
	return code, nil
}

// PIDNamespaceInit is pid 1 of the namespace RunInPIDNamespace created: it
// starts self with childArgs, relays signals to it, reaps every orphan that
// reparents to it, and returns the child's exit code. Returning ends the
// namespace, which kills anything the child left behind.
func PIDNamespaceInit(self string, childArgs []string) (int, error) {
	if os.Getpid() != 1 {
		return 1, errors.New("pid-ns-init must be pid 1 of its own PID namespace")
	}
	// Keep the mounts below inside this namespace, then replace the host's
	// /proc with one for this PID namespace.
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return 1, fmt.Errorf("make the seat's mounts private: %w", err)
	}
	if err := syscall.Mount("proc", "/proc", "proc", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
		return 1, fmt.Errorf("mount the seat's /proc: %w", err)
	}
	cmd := exec.Command(self, childArgs...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return runRelaying(cmd, func(sig syscall.Signal) { _ = syscall.Kill(-1, sig) })
}

// runRelaying starts cmd, passes SIGTERM, SIGINT, SIGHUP and SIGQUIT to
// forward and waits for cmd. Waiting on any child also reaps the orphans that
// reparent to a namespace's pid 1; only cmd's status is the result.
func runRelaying(cmd *exec.Cmd, forward func(syscall.Signal)) (int, error) {
	// Pdeathsig fires when the creating thread exits, so keep it alive for the
	// child's whole life.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return 1, fmt.Errorf("start %s: %w", cmd.Path, err)
	}
	go func() {
		for sig := range signals {
			forward(sig.(syscall.Signal))
		}
	}()
	child := cmd.Process.Pid
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, 0, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return 1, fmt.Errorf("wait for %s: %w", cmd.Path, err)
		}
		if pid != child {
			continue
		}
		if status.Signaled() {
			return 128 + int(status.Signal()), nil
		}
		return status.ExitStatus(), nil
	}
}
