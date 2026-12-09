package workflow

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// #1726, reproduced on an isolated home before this was written: a daemon
// SIGTERM exits in 0.6s, kills its in-flight child, records
// `delivery failed: signal: terminated`, and nothing ever requeues the row -
// not even the daemon on restart. Historically 38 of 39 signal-shaped deaths
// were never recovered and 36 are still `failed`.
//
// This classifies them. It does not requeue: automatic requeue is deliberately
// refused one layer up, because a killed delivery may already have pushed a
// branch or posted a PR comment (#1817 measured 25 such comments from
// dispatches that then died), so re-running it trades a lost job for a
// double-executed one.
//
// THE TWO RENDERINGS ARE BOTH FIRST-CLASS, and that is the finding this test
// exists to hold. Direct-child runtimes report `signal: terminated`; claude and
// omp report `exit status 143`, because a wrapped CLI translates the signal and
// THE NAME IS LOST. A predicate matching only "signal:" would silently miss
// every claude and omp death, which is most of the reviews this campaign
// protects.
func TestClassifyDeliverySignalKillAcceptsBothRenderings(t *testing.T) {
	for _, tt := range []struct {
		name          string
		err           error
		wantSignal    string
		wantRendering string
	}{
		{
			name:          "signal name, as a direct child reports it",
			err:           errors.New("signal: terminated"),
			wantSignal:    "terminated",
			wantRendering: "signal_name",
		},
		{
			name:          "the SIGHUP reproduction, verbatim",
			err:           errors.New("delivery failed: signal: hangup"),
			wantSignal:    "hangup",
			wantRendering: "signal_name",
		},
		{
			name:          "exit status 143, as claude and omp report a SIGTERM",
			err:           errors.New("delivery failed: exit status 143"),
			wantSignal:    "terminated",
			wantRendering: "exit_status",
		},
		{
			name:          "exit status 129, as claude and omp report a SIGHUP",
			err:           errors.New("delivery failed: exit status 129"),
			wantSignal:    "hangup",
			wantRendering: "exit_status",
		},
		{
			name:          "exit status 131, as a namespaced root seat reports a SIGQUIT",
			err:           errors.New("delivery failed: exit status 131"),
			wantSignal:    "quit",
			wantRendering: "exit_status",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			kill, ok := classifyDeliverySignalKill(tt.err, nil)
			if !ok {
				t.Fatalf("%v was not classified as a signal kill", tt.err)
			}
			if kill.Signal != tt.wantSignal || kill.Rendering != tt.wantRendering {
				t.Fatalf("kill = %+v, want signal %q rendering %q", kill, tt.wantSignal, tt.wantRendering)
			}
		})
	}
}

// TestClassifyDeliverySignalKillRefusesEverythingElse is the over-classification
// control, and the deadline arms are the ones that matter.
//
// A timeout also ends a delivery non-zero, and on this store 8 of 16
// `exit status 143` deaths WERE timeouts. Calling one an operator kill would
// tell an operator a restart lost work that in fact burned its full 45-minute
// wall, and would be the wrong input to any later requeue policy, because
// re-running a timeout just times out again.
func TestClassifyDeliverySignalKillRefusesEverythingElse(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "nil", err: nil},
		{name: "an ordinary non-zero exit", err: errors.New("delivery failed: exit status 1")},
		{name: "an exit code that is not a signal encoding", err: errors.New("delivery failed: exit status 7")},
		{name: "a 126 permission failure, which is NOT 128+N", err: errors.New("delivery failed: exit status 126")},
		{name: "the job's own deadline", err: fmt.Errorf("delivery failed: %w", context.DeadlineExceeded)},
		{name: "a cancellation", err: fmt.Errorf("delivery failed: %w", context.Canceled)},
		{
			// The dangerous one: a deadline that ALSO carries a signal rendering,
			// because a job_timeout kills its subprocess. The deadline must win.
			name: "a deadline whose subprocess was then killed",
			err:  fmt.Errorf("delivery failed: signal: killed: %w", context.DeadlineExceeded),
		},
		{name: "prose that merely mentions a signal", err: errors.New("the agent discussed signal handling")},
		{name: "an auth failure", err: errors.New("delivery failed: OAuth session expired")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if kill, ok := classifyDeliverySignalKill(tt.err, nil); ok {
				t.Fatalf("%v was classified as a signal kill (%+v)", tt.err, kill)
			}
		})
	}
}

// TestDeliverySignalKillMessageNamesTheSignalAndItsEvidence pins what an
// operator reads. The two renderings are the reason: when they disagree about
// how a death was reported, the operator needs to know which one produced the
// classification.
func TestDeliverySignalKillMessageNamesTheSignalAndItsEvidence(t *testing.T) {
	kill, ok := classifyDeliverySignalKill(errors.New("delivery failed: exit status 129"), nil)
	if !ok {
		t.Fatal("exit status 129 was not classified")
	}
	message := fmt.Sprintf("delivery was killed by SIG%s (evidence: %s)", strings.ToUpper(kill.Signal), kill.Rendering)
	for _, want := range []string{"SIGHANGUP", "exit_status"} {
		if !strings.Contains(message, want) {
			t.Errorf("message %q does not name %q", message, want)
		}
	}
}

// A status mentioned inside the error, such as runtime output quoted into it, is
// not how the process ended: only the terminal rendering counts. The first case
// is a real ShellAdapter failure a review reproduced.
func TestClassifyDeliverySignalKillReadsOnlyTheTerminalStatus(t *testing.T) {
	for _, text := range []string{
		"delivery failed: expected exit status 131 from the fixture: exit status 1",
		"delivery failed: runtime printed signal: terminated: exit status 2",
		"delivery failed: exit status 143 was seen earlier; retry exhausted",
	} {
		if kill, ok := classifyDeliverySignalKill(errors.New(text), nil); ok {
			t.Errorf("%q was classified as a signal kill (%+v)", text, kill)
		}
	}
}

// When the error carries the process's own wait status, that status decides,
// whatever the surrounding text says.
func TestClassifyDeliverySignalKillUsesTheProcessWaitStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell and signals")
	}
	quit := exec.Command("/bin/sh", "-c", "kill -QUIT $$").Run()
	kill, ok := classifyDeliverySignalKill(fmt.Errorf("delivery failed: exit status 1 in output: %w", quit), nil)
	if !ok || kill.Signal != "quit" || kill.Rendering != "signal_name" {
		t.Fatalf("SIGQUIT-killed process = %+v, %v; want quit via signal_name", kill, ok)
	}
	plain := exec.Command("/bin/sh", "-c", "exit 1").Run()
	if kill, ok := classifyDeliverySignalKill(fmt.Errorf("delivery failed: exit status 143 in output: %w", plain), nil); ok {
		t.Fatalf("a process that exited 1 was classified as a signal kill (%+v)", kill)
	}
}

// The runtime process's own exit, as the adapter recorded it, outranks the
// error text: a runtime that exited 0 but reported "exit status 131" in its
// failed-turn message was not killed, and a wrapped runtime's 131 is SIGQUIT
// even when the text says nothing (#3032 review, OmpAdapter probe).
func TestClassifyDeliverySignalKillPrefersTheRecordedProcessExit(t *testing.T) {
	zero, quitCode := 0, 131
	reported := errors.New("delivery failed: omp turn failed: worker reported: exit status 131")
	if kill, ok := classifyDeliverySignalKill(reported, &FailureDiagnostics{ExitCode: &zero}); ok {
		t.Fatalf("a runtime that exited 0 was classified as a signal kill (%+v)", kill)
	}
	kill, ok := classifyDeliverySignalKill(errors.New("delivery failed: turn aborted"), &FailureDiagnostics{ExitCode: &quitCode})
	if !ok || kill.Signal != "quit" || kill.Rendering != "exit_status" {
		t.Fatalf("recorded exit 131 = %+v, %v; want quit via exit_status", kill, ok)
	}
	kill, ok = classifyDeliverySignalKill(errors.New("delivery failed: exit status 1"), &FailureDiagnostics{Signal: "quit"})
	if !ok || kill.Signal != "quit" || kill.Rendering != "signal_name" {
		t.Fatalf("recorded signal quit = %+v, %v; want quit via signal_name", kill, ok)
	}
}

// Go appends " (core dumped)" to a signal rendering when the core bit is set;
// the text fallback still reads that terminal segment.
func TestClassifyDeliverySignalKillAcceptsACoreDumpedSignal(t *testing.T) {
	kill, ok := classifyDeliverySignalKill(errors.New("delivery failed: signal: quit (core dumped)"), nil)
	if !ok || kill.Signal != "quit" {
		t.Fatalf("core-dumped SIGQUIT = %+v, %v; want quit", kill, ok)
	}
}
