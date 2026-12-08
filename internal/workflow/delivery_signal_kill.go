package workflow

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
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

// The 128+N rendering is not a fallback: it is the ONLY rendering available for
// the runtimes this campaign is about.
//
// Measured across this store's history: signal-NAMED deaths (`signal: hangup`
// and friends) come from direct-child runtimes such as shell, while claude and
// omp render `exit status 129`, because a wrapped CLI translates the signal into
// an exit code and the NAME IS LOST. A predicate matching only "signal:" would
// silently miss every claude and omp death - which is most of the reviews this
// campaign exists to protect.
//
// signalNames alone decides which codes count: the 128+N codes this recognises
// and the signal each encodes. Deliberately short: the signals a delivery's
// worker or the sandbox's relay actually delivers, so an unrecognised code stays
// unclassified rather than being guessed. Since #3026 a root seat's sandbox
// reports every runtime signal death as 128+N, so each signal named in
// signalNamePattern needs its code here too.
var signalNames = map[int]string{
	129: "hangup",
	130: "interrupt",
	131: "quit",
	137: "killed",
	143: "terminated",
}

// terminalProcessEndPattern matches how os/exec renders a process's end -
// `signal: <name>` for a signalled direct child, `exit status <code>` otherwise -
// but only as the error's LAST segment, which is where every wrapper on the
// delivery path appends it. A status merely mentioned earlier in the text, such
// as runtime output quoted into the error, is not the process's own end.
var terminalProcessEndPattern = regexp.MustCompile(`(?:^|: )(?:signal: ([a-z ]+)|exit status (\d+))\s*$`)

// signalNamePattern lists the signal names classified from Go's own rendering
// for a child killed by a signal.
var signalNamePattern = regexp.MustCompile(`^(hangup|interrupt|killed|terminated|quit)$`)

// DeliverySignalKill describes a signalled delivery death.
type DeliverySignalKill struct {
	// Signal is the signal name, normalised across both renderings so a consumer
	// never has to know which one it got.
	Signal string
	// Rendering names which form the evidence took, because that is the fact an
	// operator needs when the two disagree: "signal_name" or "exit_status".
	Rendering string
}

// classifyDeliverySignalKill reports whether a delivery error is a signal death.
//
// IT EXCLUDES THE JOB'S OWN DEADLINE, and that exclusion is the point rather
// than a detail. A timeout also ends a delivery non-zero, and on this store 8 of
// 16 `exit status 143` deaths were timeouts, identifiable by a `job_timeout`
// event and a duration equal to an exact configured deadline. Classifying a
// timeout as an operator kill would tell an operator that a restart lost work
// that in fact burned its full 45-minute wall - and would be the wrong input to
// any later requeue policy, since re-running a timeout just times out again.
//
// Deadline and cancellation are therefore refused FIRST, before the process's
// end is read, so the ordering cannot be reversed by a later edit without this
// comment going with it. The process's own wait status is used when the error
// carries one; only otherwise is the end read from the error's text.
func classifyDeliverySignalKill(err error) (DeliverySignalKill, bool) {
	if err == nil {
		return DeliverySignalKill{}, false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return DeliverySignalKill{}, false
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return classifySignalName(status.Signal().String())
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

func classifySignalName(name string) (DeliverySignalKill, bool) {
	if !signalNamePattern.MatchString(name) {
		return DeliverySignalKill{}, false
	}
	return DeliverySignalKill{Signal: name, Rendering: "signal_name"}, true
}

func classifyExitCode(code int) (DeliverySignalKill, bool) {
	name, ok := signalNames[code]
	if !ok {
		return DeliverySignalKill{}, false
	}
	return DeliverySignalKill{Signal: name, Rendering: "exit_status"}, true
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
func (m Mailbox) recordDeliverySignalKill(ctx context.Context, jobID string, err error) {
	kill, ok := classifyDeliverySignalKill(err)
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
