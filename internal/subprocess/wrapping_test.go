package subprocess

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type wrappingCaptureRunner struct {
	dir     string
	command string
	args    []string
	env     []string
}

func (r *wrappingCaptureRunner) Run(_ context.Context, dir, command string, args ...string) (Result, error) {
	r.dir, r.command, r.args = dir, command, append([]string(nil), args...)
	return Result{Command: command, Args: args}, nil
}

func (r *wrappingCaptureRunner) RunEnv(ctx context.Context, dir string, env []string, command string, args ...string) (Result, error) {
	r.env = append([]string(nil), env...)
	return r.Run(ctx, dir, command, args...)
}

func (r *wrappingCaptureRunner) LookPath(file string) (string, error) { return file, nil }

func TestWrappingRunnerRewritesArgvExactly(t *testing.T) {
	capture := &wrappingCaptureRunner{}
	runner := WrappingRunner{Inner: capture, Executable: "/opt/gitmoot", ReadablePaths: []string{"/input/a"}, ReadableFiles: []string{"/home/operator/.claude.json"}, WritablePaths: []string{"/data/a", "/data/b"}}
	if _, err := runner.Run(context.Background(), "/work", "claude", "-p", "task"); err != nil {
		t.Fatal(err)
	}
	want := []string{"sandbox-exec", "--read", "/input/a", "--read-file", "/home/operator/.claude.json", "--write", "/data/a", "--write", "/data/b", "--", "claude", "-p", "task"}
	if capture.dir != "/work" || capture.command != "/opt/gitmoot" || !reflect.DeepEqual(capture.args, want) {
		t.Fatalf("wrapped call = dir %q command %q args %v, want /work /opt/gitmoot %v", capture.dir, capture.command, capture.args, want)
	}
	if got, err := runner.LookPath("claude"); err != nil || got != "claude" {
		t.Fatalf("LookPath = %q, %v", got, err)
	}
}

func TestWrappingRunnerReadOnlyWorkdirArgv(t *testing.T) {
	capture := &wrappingCaptureRunner{}
	runner := WrappingRunner{
		Inner:           capture,
		Executable:      "/opt/gitmoot",
		WritablePaths:   []string{"/cache"},
		ReadOnlyWorkdir: true,
	}
	if _, err := runner.Run(context.Background(), "/review", "go", "test", "./..."); err != nil {
		t.Fatal(err)
	}
	want := []string{"sandbox-exec", "--read-only-workdir", "--write", "/cache", "--", "go", "test", "./..."}
	if capture.dir != "/review" || capture.command != "/opt/gitmoot" || !reflect.DeepEqual(capture.args, want) {
		t.Fatalf("wrapped review call = dir %q command %q args %v, want /review /opt/gitmoot %v", capture.dir, capture.command, capture.args, want)
	}
}

// TestWrappingRunnerGrantsAStagedAttachment (#3004): a sandbox that names its
// reads passes each staged attachment to sandbox-exec as --read-file, through
// a copy of the runner too, and withdraws it at cleanup.
func TestWrappingRunnerGrantsAStagedAttachment(t *testing.T) {
	capture := &wrappingCaptureRunner{}
	runner := WrappingRunner{Inner: capture, Executable: "/opt/gitmoot", ReadablePaths: []string{"/review"}, Attachments: &AttachmentReads{}}
	path, cleanup, err := runner.StageAttachment(context.Background(), "prompt.md", []byte("task"))
	if err != nil {
		t.Fatal(err)
	}
	copied := runner
	if _, err := copied.Run(context.Background(), "/review", "omp", "@"+path); err != nil {
		t.Fatal(err)
	}
	want := []string{"sandbox-exec", "--read", "/review", "--read-file", path, "--", "omp", "@" + path}
	if !reflect.DeepEqual(capture.args, want) {
		t.Fatalf("args %v, want %v", capture.args, want)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("staged file survived cleanup: %v", err)
	}
	if _, err := runner.Run(context.Background(), "/review", "omp"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"sandbox-exec", "--read", "/review", "--", "omp"}; !reflect.DeepEqual(capture.args, want) {
		t.Fatalf("after cleanup args %v, want %v", capture.args, want)
	}
}

func TestWrappingRunnerPIDMethodsFallBackToPlainRunner(t *testing.T) {
	tests := []struct {
		name string
		run  func(WrappingRunner, PIDCallback) (Result, error)
	}{
		{
			name: "run",
			run: func(runner WrappingRunner, onPID PIDCallback) (Result, error) {
				return runner.RunWithPID(context.Background(), "/work", onPID, "claude", "-p", "task")
			},
		},
		{
			name: "run env",
			run: func(runner WrappingRunner, onPID PIDCallback) (Result, error) {
				return runner.RunEnvWithPID(context.Background(), "/work", nil, onPID, "claude", "-p", "task")
			},
		},
		{
			name: "run stream",
			run: func(runner WrappingRunner, onPID PIDCallback) (Result, error) {
				return runner.RunStreamWithPID(context.Background(), "/work", &bytes.Buffer{}, onPID, "claude", "-p", "task")
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capture := &wrappingCaptureRunner{}
			runner := WrappingRunner{Inner: capture, Executable: "/opt/gitmoot"}
			reportedPID := 0
			result, err := tc.run(runner, func(pid int) { reportedPID = pid })
			if err != nil {
				t.Fatalf("PID method returned error: %v", err)
			}
			want := []string{"sandbox-exec", "--", "claude", "-p", "task"}
			if result.Command != "/opt/gitmoot" || capture.command != "/opt/gitmoot" || !reflect.DeepEqual(capture.args, want) {
				t.Fatalf("fallback call = command %q args %v result %+v, want /opt/gitmoot %v", capture.command, capture.args, result, want)
			}
			if reportedPID != 0 {
				t.Fatalf("fallback reported PID %d, want none", reportedPID)
			}
		})
	}
}

func TestWrappingRunnerPIDMethodWithEnvFallsBackToEnvRunner(t *testing.T) {
	capture := &wrappingCaptureRunner{}
	runner := WrappingRunner{
		Inner:      capture,
		Executable: "/opt/gitmoot",
		Env:        []string{"CLAUDE_CONFIG_DIR=/sandbox"},
	}
	reportedPID := 0
	if _, err := runner.RunWithPID(context.Background(), "/work", func(pid int) {
		reportedPID = pid
	}, "claude", "-p", "task"); err != nil {
		t.Fatalf("RunWithPID returned error: %v", err)
	}
	if !reflect.DeepEqual(capture.env, []string{"CLAUDE_CONFIG_DIR=/sandbox"}) {
		t.Fatalf("fallback env = %v, want wrapper env", capture.env)
	}
	if reportedPID != 0 {
		t.Fatalf("fallback reported PID %d, want none", reportedPID)
	}
}

func TestWrappingRunnerInjectsEnvWhileStreaming(t *testing.T) {
	dir := t.TempDir()
	shim := filepath.Join(dir, "shim.sh")
	if err := os.WriteFile(shim, []byte(`#!/bin/sh
test "$1" = sandbox-exec || exit 91
shift
while test "$1" != --; do shift 2; done
shift
exec "$@"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	var streamed bytes.Buffer
	runner := WrappingRunner{
		Inner:         GroupRunner{},
		Executable:    shim,
		WritablePaths: []string{dir},
		Env:           []string{"GITMOOT_WRAPPER_STATE=wrapped"},
	}
	result, err := runner.RunStream(context.Background(), dir, &streamed, "sh", "-c", `printf '%s' "$GITMOOT_WRAPPER_STATE"`)
	if err != nil {
		t.Fatal(err)
	}
	if result.Stdout != "wrapped" || streamed.String() != "wrapped\n" {
		t.Fatalf("stdout = %q, streamed = %q, want wrapped", result.Stdout, streamed.String())
	}
}

func TestWrappingRunnerStateEnvWinsCallerOverride(t *testing.T) {
	capture := &wrappingCaptureRunner{}
	runner := WrappingRunner{
		Inner:      capture,
		Executable: "/opt/gitmoot",
		Env:        []string{"CLAUDE_CONFIG_DIR=/home/.claude"},
	}
	_, err := runner.RunEnv(context.Background(), "/work", []string{
		"CLAUDE_CONFIG_DIR=/outside", "GITMOOT_TEST=1",
	}, "claude", "-p", "task")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"CLAUDE_CONFIG_DIR=/outside", "GITMOOT_TEST=1", "CLAUDE_CONFIG_DIR=/home/.claude"}
	if !reflect.DeepEqual(capture.env, want) {
		t.Fatalf("wrapped env = %v, want %v", capture.env, want)
	}
}

func TestWrappingRunnerEnvIsLastOverCuratedBase(t *testing.T) {
	dir := t.TempDir()
	shim := filepath.Join(dir, "shim.sh")
	if err := os.WriteFile(shim, []byte(`#!/bin/sh
shift
while test "$1" != --; do shift 2; done
shift
exec "$@"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := WrappingRunner{
		Inner:      CuratedGroupRunner{BaseEnv: []string{"PATH=" + os.Getenv("PATH"), "WRAPPER_ORDER=base"}},
		Executable: shim,
		Env:        []string{"WRAPPER_ORDER=wrapper"},
	}
	result, err := runner.Run(context.Background(), dir, "sh", "-c", `printf '%s' "$WRAPPER_ORDER"`)
	if err != nil {
		t.Fatal(err)
	}
	if result.Stdout != "wrapper" {
		t.Fatalf("wrapper order = %q, want wrapper", result.Stdout)
	}
}

func TestWrappingRunnerComposesWithGroupRunnerAndKillsChildTree(t *testing.T) {
	dir := t.TempDir()
	shim := filepath.Join(dir, "shim.sh")
	if err := os.WriteFile(shim, []byte(`#!/bin/sh
test "$1" = sandbox-exec || exit 91
shift
while test "$1" != --; do shift 2; done
shift
exec "$@"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(dir, "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := (WrappingRunner{Inner: GroupRunner{}, Executable: shim, WritablePaths: []string{dir}}).Run(
			ctx, dir, "sh", "-c", "sleep 300 & echo $! > \"$1\"; wait", "gitmoot-test", pidFile)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	var childPID int
	for {
		if data, err := os.ReadFile(pidFile); err == nil {
			childPID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			if childPID > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("child pid was not recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled wrapped group returned nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("wrapped GroupRunner did not return promptly after cancellation")
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(childPID, 0); err != nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("wrapped child %d survived group cancellation", childPID)
}
