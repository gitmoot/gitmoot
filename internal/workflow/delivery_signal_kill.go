package workflow

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/gitmoot/gitmoot/internal/db"
)

// DeliverySignalKilledEvent records that a delivery died because its process
// was SIGNALLED, rather than exiting on its own terms.
//
// #1726. A daemon restart kills in-flight work and nothing recovers it:
// reproduced on an isolated home, and measured at 38 of 39 signal-shaped deaths
// never requeued, 36 of them still `failed`. This event does not change that.
// It makes the population FINDABLE, which it currently is not.
//
// WHY IDENTIFICATION AND NOT REQUEUE. Automatic requeue is deliberately refused
// one layer up: recoverForeignBootRunners states that "work consumed before a
// daemon restart is never silently run twice; an operator can inspect the
// durable evidence and explicitly retry". That is sound - a killed delivery may
// already have pushed a branch, posted a PR comment, taken a lock or spent
// tokens (#1817 measured 25 public attributed comments posted by dispatches
// that then died), so re-running it trades a lost job for a double-executed
// one. Whether to make that trade is a policy decision with an owner. Being
// able to SEE which jobs were killed is the prerequisite either way, and it
// cannot double-run anything.
const DeliverySignalKilledEvent = "delivery_signal_killed"

// HOW A DELIVERY ENDED IS READ FROM THE PROCESS, NOT FROM PROSE. In order:
//
//  1. the runtime process's own exit, as the adapter decoded it into the
//     delivery's FailureDiagnostics (exit code or signal) - present for almost
//     every delivery, and an exit 0 there means "not killed", whatever the
//     error text quotes;
//  2. an *exec.ExitError carried in the error chain;
//  3. only when neither exists, the error text's LAST segment, which is where
//     every wrapper on the delivery path appends os/exec's rendering.
//
// Text anywhere else in the error is runtime output, not evidence: a worker
// may report "exit status 131" about something else entirely (#3032 review).
//
// The 128+N exit code is not a fallback: claude and omp translate a signal into
// an exit code and the NAME IS LOST (33 of 35 recorded kills on this store were
// omp exiting 129 or 143), and since #3026 a root seat's sandbox reports every
// runtime signal death the same way.
//
// deliverySignals is the one table: the signals a delivery's worker or the
// sandbox's relay actually delivers. A signal outside it, and an exit code that
// is not 128 plus one of them, stays unclassified rather than being guessed.
var deliverySignals = []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGKILL, syscall.SIGTERM}

// terminalProcessEndPattern matches os/exec's rendering of a process's end -
// `signal: <name>` (with Go's ` (core dumped)` suffix when the core bit is set)
// or `exit status <code>` - only as the error's last segment.
var terminalProcessEndPattern = regexp.MustCompile(`(?:^|: )(?:signal: ([a-z ]+?)(?: \(core dumped\))?|exit status (\d+))\s*$`)

// DeliverySignalKill describes a signalled delivery death.
type DeliverySignalKill struct {
	// Signal is the signal name, normalised across both renderings so a consumer
	// never has to know which one it got.
	Signal string
	// Rendering names which form the evidence took, because that is the fact an
	// operator needs when the two disagree: "signal_name" or "exit_status".
	Rendering string
}

// classifyDeliverySignalKill reports whether a delivery that failed with err,
// whose runtime process ended as diag records (nil when unknown), was killed
// by a signal.
//
// IT EXCLUDES THE JOB'S OWN DEADLINE, and that exclusion is the point rather
// than a detail. A timeout also ends a delivery non-zero, and on this store 8 of
// 16 `exit status 143` deaths were timeouts, identifiable by a `job_timeout`
// event and a duration equal to an exact configured deadline. Classifying a
// timeout as an operator kill would tell an operator that a restart lost work
// that in fact burned its full 45-minute wall - and would be the wrong input to
// any later requeue policy, since re-running a timeout just times out again.
//
// Deadline and cancellation are therefore refused FIRST, before any evidence is
// read, so the ordering cannot be reversed by a later edit without this comment
// going with it.
func classifyDeliverySignalKill(err error, diag *FailureDiagnostics) (DeliverySignalKill, bool) {
	if err == nil {
		return DeliverySignalKill{}, false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return DeliverySignalKill{}, false
	}
	if diag != nil {
		if name := strings.TrimSpace(diag.Signal); name != "" {
			return classifySignalName(name)
		}
		if diag.ExitCode != nil {
			return classifyExitCode(*diag.ExitCode)
		}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return classifySignal(status.Signal())
		}
		return classifyExitCode(exitErr.ExitCode())
	}
	match := terminalProcessEndPattern.FindStringSubmatch(err.Error())
	if match == nil {
		return DeliverySignalKill{}, false
	}
	if match[1] != "" {
		return classifySignalName(match[1])
	}
	code, convErr := strconv.Atoi(match[2])
	if convErr != nil {
		return DeliverySignalKill{}, false
	}
	return classifyExitCode(code)
}

// classifySignal classifies a typed terminating signal from a wait status.
func classifySignal(sig syscall.Signal) (DeliverySignalKill, bool) {
	if slices.Contains(deliverySignals, sig) {
		return DeliverySignalKill{Signal: sig.String(), Rendering: "signal_name"}, true
	}
	return DeliverySignalKill{}, false
}

// classifySignalName classifies os/exec's name for a terminating signal, as
// recorded diagnostics and error text carry it.
func classifySignalName(name string) (DeliverySignalKill, bool) {
	for _, sig := range deliverySignals {
		if sig.String() == name {
			return DeliverySignalKill{Signal: name, Rendering: "signal_name"}, true
		}
	}
	return DeliverySignalKill{}, false
}

// classifyExitCode classifies a 128+N exit code.
func classifyExitCode(code int) (DeliverySignalKill, bool) {
	for _, sig := range deliverySignals {
		if code == 128+int(sig) {
			return DeliverySignalKill{Signal: sig.String(), Rendering: "exit_status"}, true
		}
	}
	return DeliverySignalKill{}, false
}

// recordDeliverySignalKill attaches the classification beside the terminal
// failure. Best effort, like storeFailureDiagnostics at the same seam: losing
// the annotation must never change whether or how a delivery failed.
//
// It consults the job's OWN EVENT STREAM for a timeout before recording, which
// is the discriminator measured on this store: 8 of 16 `exit status 143` deaths
// were timeouts, each carrying a timeout-shaped event and a duration equal to an
// exact configured deadline. The in-process deadline check in the classifier is
// not sufficient by itself, because a job_timeout kills its subprocess and that
// kill can render as `signal: killed` - which would otherwise be read as an
// operator restart. Two independent exclusions for one class, because a
// misclassified timeout tells an operator a restart lost work that in fact
// burned its whole wall.
func (m Mailbox) recordDeliverySignalKill(ctx context.Context, jobID string, err error, diag *FailureDiagnostics) {
	kill, ok := classifyDeliverySignalKill(err, diag)
	if !ok || m.store == nil {
		return
	}
	jobID = strings.TrimSpace(jobID)
	if m.jobRecordedATimeout(ctx, jobID) {
		return
	}
	_ = m.store.AddJobEventIfAbsent(ctx, db.JobEvent{
		JobID: jobID,
		Kind:  DeliverySignalKilledEvent,
		Message: fmt.Sprintf("delivery was killed by SIG%s (evidence: %s); this job was abandoned mid-flight and nothing requeues it - inspect and retry explicitly",
			strings.ToUpper(kill.Signal), kill.Rendering),
	})
}

// jobRecordedATimeout reports whether this job already recorded a timeout-shaped
// event. Read failure returns TRUE - it suppresses the annotation rather than
// risking a timeout labelled as an operator kill, because a missing annotation
// costs discoverability while a wrong one costs a wrong diagnosis.
func (m Mailbox) jobRecordedATimeout(ctx context.Context, jobID string) bool {
	events, err := m.store.ListJobEvents(ctx, jobID)
	if err != nil {
		return true
	}
	for _, event := range events {
		if strings.Contains(event.Kind, "timeout") {
			return true
		}
	}
	return false
}
