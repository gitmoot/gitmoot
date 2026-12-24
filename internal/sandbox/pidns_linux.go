//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
)

// A root daemon runs every sandboxed runtime in its own PID namespace
// (2026-12-08). Landlock confines files, not signals: a root review seat's
// `kill -s TERM -- -1` SIGTERMed every process on the host (run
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
// When the init dies, for any reason, the kernel kills every process in the
// namespace: nothing outlives it.
//
// The init does not outlive the host side either. It holds the read end of a
// pipe whose only write end the host side keeps, and exits as soon as that
// pipe reports EOF. The pipe exists before the init is forked, so this covers
// the whole of the init's life, including the moment before its parent-death
// signal is armed (getppid is 0 across the namespace boundary, so Go's own
// post-arm check cannot tell whether the parent already died).
//
// Each signal reaches each seat process once. The init gets its own process
// group, so the worker's group signal reaches only the host side, which
// forwards it to the init. For an ordinary seat the init then signals the
// runtime's process group, so the runtime and its descendants each get one
// copy, as the worker's group signal gave them before. A no-execution
// supervisor forwards its own copy to the runtime, so the init signals only
// the supervisor there; signalling its group too would deliver twice.
//
// The namespace also gets its own mount namespace with a fresh /proc, so /proc
// describes the seat's processes, not the host's: the sandbox's own /proc/<pid>
// grants then name the seat's processes, and the runtime cannot list host ones.
//
// Only root gets the namespace. Creating it needs CAP_SYS_ADMIN, which a
// non-root caller could get only from a user namespace that many distributions
// strip of capabilities, and a non-root seat already cannot signal another
// user's processes.

// relayedSignals are the signals a sandbox-exec process that stays as its
// child's parent passes on to that child.
var relayedSignals = []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT}

// parentLivenessFD is the init's descriptor for the read end of the host
// side's liveness pipe (the first ExtraFiles entry).
const parentLivenessFD = 3

// RunInPIDNamespace starts self with args as the init of a new PID and mount
// namespace and relays signals to it until it exits, returning its exit code.
// It needs root. It fails closed: a seat that cannot be isolated does not run.
func RunInPIDNamespace(self string, args []string) (int, error) {
	liveness, alive, err := os.Pipe()
	if err != nil {
		return 1, fmt.Errorf("isolate the runtime in its own PID namespace: liveness pipe: %w", err)
	}
	// The write end stays open, unused, until this process exits; its close
	// is the init's signal to end the namespace.
	defer alive.Close()
	cmd := exec.Command(self, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{liveness}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWPID | syscall.CLONE_NEWNS,
		Setpgid:    true,
		Pdeathsig:  syscall.SIGKILL,
	}
	code, err := runRelaying(cmd, func() { liveness.Close() }, false)
	if err != nil {
		return code, fmt.Errorf("isolate the runtime in its own PID namespace: %w", err)
	}
	return code, nil
}

// PIDNamespaceInit is pid 1 of the namespace RunInPIDNamespace created: it
// starts self with childArgs, relays signals to it, reaps every orphan that
// reparents to it, and returns the child's exit code. Returning ends the
// namespace, which kills anything the child left behind; so does the host
// side's exit. signalGroup selects how it forwards signals; see above.
func PIDNamespaceInit(self string, childArgs []string, signalGroup bool) (int, error) {
	if os.Getpid() != 1 {
		return 1, errors.New("pid-ns-init must be pid 1 of its own PID namespace")
	}
	syscall.CloseOnExec(parentLivenessFD)
	parent := os.NewFile(parentLivenessFD, "sandbox-exec liveness")
	go func() {
		// Only EOF or an error can end this read: the host side never writes.
		_, _ = io.Copy(io.Discard, parent)
		os.Exit(128 + int(syscall.SIGKILL))
	}()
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: signalGroup, Pdeathsig: syscall.SIGKILL}
	return runRelaying(cmd, func() {}, signalGroup)
}

// catchRelayedSignals holds relayedSignals from now on, so one that arrives
// before the child has started is not lost. relay forwards the held and all
// later ones to send; stop ends it.
func catchRelayedSignals() (relay func(send func(os.Signal)), stop func()) {
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, relayedSignals...)
	relay = func(send func(os.Signal)) {
		go func() {
			for sig := range signals {
				send(sig)
			}
		}()
	}
	return relay, func() { signal.Stop(signals) }
}

// runRelaying starts cmd, forwards relayedSignals to it (to the process group
// it leads when signalGroup) and waits for it. started runs once cmd has
// started. Waiting on any child also reaps the orphans that reparent to a
// namespace's pid 1; only cmd's status is the result.
func runRelaying(cmd *exec.Cmd, started func(), signalGroup bool) (int, error) {
	// Pdeathsig fires when the creating thread exits, so keep it alive for the
	// child's whole life.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	relay, stop := catchRelayedSignals()
	defer stop()
	if err := cmd.Start(); err != nil {
		return 1, fmt.Errorf("start %s: %w", cmd.Path, err)
	}
	started()
	child := cmd.Process.Pid
	relay(func(sig os.Signal) {
		if signalGroup {
			_ = syscall.Kill(-child, sig.(syscall.Signal))
		} else {
			_ = cmd.Process.Signal(sig)
		}
	})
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
