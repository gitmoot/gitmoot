package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	gitutil "github.com/gitmoot/gitmoot/internal/git"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// Issue #532 slice C: classify the daemon-owned pre-flight CHECKOUT strings —
// which today TERMINALLY fail a job through finishQueuedJob — and defer the job
// for automatic re-dispatch instead. Two sub-classes of the checkout_contention
// class, both keyed off strings the daemon itself emits (validateTargetCheckoutForRunner /
// validateReviewCheckout; the branch-lock string's engine-implement emitter is
// gone since #2586 and the arm is left for the branch-lock removal, #2591):
//
//   - branch-LOCK contention ("branch %s is locked by %s"): another worker holds
//     the branch lock. It self-heals the moment that worker finishes (#328/#329
//     checkout-key serialization already makes most contention never even reach
//     here), so it defers with a SHORT EXPONENTIAL backoff and no suggested_action.
//   - DIRTY / WRONG-HEAD ("checkout %s has uncommitted changes", "checkout head
//     is %s, not …", "checkout branch is %s, not …"): the registered checkout is
//     not in the state the job needs. That usually needs a human to clean/reset
//     the checkout, so it defers with a fixed backoff AND a suggested_action
//     surfaced through the #552 stuck surface.
//
// Scope discipline (mirrors slice A):
//   - Delegation children (ParentJobID set) are EXCLUDED and keep their existing
//     DAG routing (finishQueuedJob → finalizePreflightDelegationChild → the
//     delegation failure_policy, #409). This slice only diverts non-delegation
//     jobs whose pre-flight checkout failed.
//   - Auto-retries share the SAME hard budget as the other classes
//     (maxOperationalBlockerRetries): a contention that outlives the budget stays
//     terminally failed exactly like today (with the suggested_action preserved in
//     the payload/stuck surface).
//   - The job is deferred from the QUEUED state (the pre-flight runs before the
//     mailbox claims queued→running), so no state transition happens — the hold is
//     just the payload fields + a blocker_deferred event, and listPendingQueuedJobs'
//     queuedJobBlockerHeld gate holds it. Because finishQueuedJob is never called,
//     NO job.failed precedes the additive job.deferred (the pre-terminal property,
//     same as slice E's mailbox seam).

type checkoutContentionKind int

const (
	checkoutContentionNone checkoutContentionKind = iota
	checkoutContentionLock
	checkoutContentionDirty
)

// checkoutLockBaseBackoff / checkoutLockMaxBackoff bound the SHORT exponential
// backoff for self-healing branch-lock contention: 2s, 4s, 8s across the budget,
// clamped so a bit-shift can never park a job long.
const (
	checkoutLockBaseBackoff = 2 * time.Second
	checkoutLockMaxBackoff  = 30 * time.Second
	// checkoutDirtyBackoff is the fixed hold for a dirty/wrong-head checkout: it
	// usually needs a human, so give them a window to clean the checkout before the
	// next auto-retry (bounded by the shared budget) rather than hammering it.
	checkoutDirtyBackoff = 2 * time.Minute
)

// classifyCheckoutContention maps a daemon pre-flight checkout error to its
// sub-class and, for the human-needing sub-class, a concrete suggested_action.
// A non-checkout error returns checkoutContentionNone so the caller falls through
// to today's terminal path byte-identically.
func classifyCheckoutContention(cause error) (checkoutContentionKind, string) {
	if cause == nil {
		return checkoutContentionNone, ""
	}
	// A FOURTH family, matched by TYPE rather than by a loose substring: the
	// checkout MUTATION lock. Every exact-head read-only worktree allocation takes
	// it, and a waiter that spends its short budget gets a BlockedError carrying
	// the mutation-busy reason. The holder is another worker's short shared-.git op
	// (a detached worktree add, the merge gate), so it self-heals exactly like
	// branch-lock contention — same short exponential backoff, no suggested_action
	// for a human. workflow.CheckoutMutationLockContention requires BOTH the
	// BlockedError type and that message, so the arm can only match this one
	// family: a NON-transient allocation failure (a missing commit object, an
	// unwritable path) is unclassified and keeps its existing terminal path, and
	// even a genuine hold is bounded by maxOperationalBlockerRetries rather than
	// spinning forever.
	if workflow.CheckoutMutationLockContention(cause) {
		return checkoutContentionLock, ""
	}
	text := cause.Error()
	// Match ONLY the three daemon-owned pre-flight string families the #532 design
	// names: branch-lock contention, a dirty checkout, and a wrong HEAD. The
	// branch-identity guard ("checkout branch is X, not job branch Y") is
	// deliberately NOT matched — it is a routing/config mismatch (a job resolving a
	// checkout on the wrong branch), not a self-healing or human-clean-the-checkout
	// condition, so it keeps its existing terminal path.
	switch {
	case strings.Contains(text, "is locked by"):
		return checkoutContentionLock, ""
	case strings.Contains(text, "has uncommitted changes"):
		action := "the registered checkout has uncommitted changes; inspect them (git status / git diff) and stash or commit them so the job's pre-flight can pass, then it auto-retries"
		if files := dirtyFilesFromCheckoutError(text); files != "" {
			action = fmt.Sprintf("the registered checkout has uncommitted changes (%s); inspect them (git status / git diff) and stash or commit them so the job's pre-flight can pass, then it auto-retries", files)
		}
		return checkoutContentionDirty, action
	case strings.Contains(text, "checkout head is"):
		return checkoutContentionDirty, "the registered checkout is on the wrong commit; sync it to the head the job expects (git fetch && git reset --hard <sha>), then it auto-retries"
	}
	return checkoutContentionNone, ""
}

// checkoutLockBackoff returns the SHORT exponential backoff for the attempt-th
// branch-lock deferral (1-based), clamped to [base, max].
func checkoutLockBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := checkoutLockBaseBackoff << (attempt - 1)
	if d <= 0 || d > checkoutLockMaxBackoff {
		return checkoutLockMaxBackoff
	}
	return d
}

// deferCheckoutContention re-queues (holds) a non-delegation job whose daemon
// pre-flight checkout validation just failed on a classified contention string,
// instead of terminally failing it via finishQueuedJob. It operates on the QUEUED
// job the daemon is dispatching: it writes the blocker hold fields + a
// blocker_deferred event and emits the additive job.deferred, then returns true so
// the caller skips finishQueuedJob. Every non-matching / excluded / budget-spent
// case returns false so the existing terminal path runs unchanged.
func (w jobWorker) deferCheckoutContention(ctx context.Context, job db.Job, payload workflow.JobPayload, cause error) (bool, error) {
	return w.holdCheckoutContention(ctx, job, payload, cause, false)
}

// deferPreDeliveryAllocationContention is the ONE narrowing of the delegation-child
// exclusion, and it exists for exactly one seam: the worker's PRE-DELIVERY exact-head
// worktree allocation (prepareNativeReviewWorktreeForRunner), which a high-risk LENS
// CHILD reaches path-less on the same fallback the routine leg uses.
//
// Why widening it here is safe where widening deferCheckoutContention would not be:
//
//   - It is typed, not textual. Only workflow.CheckoutMutationLockContention — the
//     BlockedError carrying the mutation-busy reason — unlocks the child. Every other
//     allocation failure (a missing commit object, an unwritable path, a dirty
//     checkout, a branch lock) still hits the unconditional exclusion below and keeps
//     the DAG's terminal routing byte-identically.
//   - It is PRE-DELIVERY. This runs before any adapter is built and before the job
//     leaves JobQueued, so the child produced no verdict, pushed nothing, and the
//     parent DAG has observed nothing to advance on. The exclusion exists so the DAG
//     owns TERMINAL routing for children; a transient lock is not a terminal outcome,
//     and finalizePreflightDelegationChild would otherwise stamp a synthetic
//     `failed` verdict on the round because another worker held a shared-.git lock
//     for a sub-second op.
//   - It is bounded. The hold shares maxOperationalBlockerRetries with every other
//     blocker class, so a lock that genuinely never clears spends the budget, records
//     blocker_exhausted, and falls through to the SAME finishQueuedJob →
//     finalizePreflightDelegationChild routing it has today. The DAG still advances;
//     it just no longer advances on the first transient tick.
func (w jobWorker) deferPreDeliveryAllocationContention(ctx context.Context, job db.Job, payload workflow.JobPayload, cause error) (bool, error) {
	return w.holdCheckoutContention(ctx, job, payload, cause, workflow.CheckoutMutationLockContention(cause))
}

func (w jobWorker) holdCheckoutContention(ctx context.Context, job db.Job, payload workflow.JobPayload, cause error, allowDelegationChild bool) (bool, error) {
	kind, action := classifyCheckoutContention(cause)
	if kind == checkoutContentionNone {
		return false, nil
	}
	// Delegation children keep the DAG's own routing (finishQueuedJob →
	// finalizePreflightDelegationChild); never divert them here. The single
	// exception is deferPreDeliveryAllocationContention's typed, pre-delivery
	// mutation-lock case, documented there.
	if !allowDelegationChild && strings.TrimSpace(payload.ParentJobID) != "" {
		return false, nil
	}
	// The pre-flight runs before the mailbox claims the job, so only a still-queued
	// job is eligible; anything else belongs to other machinery.
	if job.State != string(workflow.JobQueued) {
		return false, nil
	}
	attempt := payload.BlockerAttempts + 1
	if attempt > maxOperationalBlockerRetries {
		_ = w.Store.AddJobEvent(ctx, db.JobEvent{
			JobID: job.ID,
			Kind:  blockerExhaustedEventKind,
			Message: fmt.Sprintf("operational blocker %s recurred after %d auto-retries; job stays failed: %s",
				blockerClassCheckoutContention, maxOperationalBlockerRetries, firstLineTrimmed(cause.Error())),
		})
		return false, nil
	}
	delay := checkoutDirtyBackoff
	if kind == checkoutContentionLock {
		delay = checkoutLockBackoff(attempt)
	}
	retryAt := time.Now().UTC().Add(delay).Format(time.RFC3339Nano)
	detail := firstLineTrimmed(cause.Error())
	written, err := w.Store.ModifyJobPayload(ctx, job.ID, db.ModifyJobPayloadOptions{RequireState: string(workflow.JobQueued)}, func(current db.Job) (string, bool, error) {
		p, decodeErr := workflow.DecodeJobPayload(current)
		if decodeErr != nil {
			return "", false, decodeErr
		}
		p.BlockerClass = string(blockerClassCheckoutContention)
		p.BlockerAttempts = attempt
		p.BlockerRetryAt = retryAt
		p.BlockerSuggestedAction = action
		// PRE-DELIVERY (#532): this hold trips at the daemon pre-flight, BEFORE Mailbox.Run
		// delivers a prompt, so the agent never executed — a re-dispatch is a first run with
		// no side effects to reconcile. Mark it so Mailbox.Run suppresses the slice-F
		// reconciliation notice (which would otherwise falsely tell the agent a prior
		// attempt ran and may have pushed branches / opened PRs).
		p.BlockerPreDelivery = true
		encoded, encodeErr := json.Marshal(p)
		if encodeErr != nil {
			return "", false, encodeErr
		}
		return string(encoded), true, nil
	})
	if err != nil {
		return false, err
	}
	if !written {
		return false, nil
	}
	message := fmt.Sprintf("%s: attempt %d/%d, retry at %s: %s",
		blockerClassCheckoutContention, attempt, maxOperationalBlockerRetries, retryAt, detail)
	if err := w.Store.AddJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: blockerDeferredEventKind, Message: message}); err != nil {
		return false, err
	}
	// Additive job.deferred, best-effort and nil-safe when no event rule is enabled. No
	// job.failed precedes it: finishQueuedJob was never called (pre-terminal).
	emitDaemonTerminalEvent(ctx, w.eventSink(), w.Store, job.ID, daemonTerminalDeferred, string(workflow.JobQueued), message)
	return true, nil
}

const maxDirtyCheckoutFilesReported = 10

func dirtyCheckoutError(ctx context.Context, git gitutil.Client, checkout string) error {
	status, err := git.StatusPorcelain(ctx)
	if err != nil {
		return fmt.Errorf("checkout %s has uncommitted changes", checkout)
	}
	files := parsePorcelainDirtyFiles(status)
	if len(files) == 0 {
		return fmt.Errorf("checkout %s has uncommitted changes", checkout)
	}
	return fmt.Errorf("checkout %s has uncommitted changes (%s)", checkout, formatDirtyCheckoutFiles(files))
}

func parsePorcelainDirtyFiles(status string) []string {
	var files []string
	for _, line := range strings.Split(status, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		switch {
		case len(line) > 3 && line[2] == ' ':
			files = append(files, strings.TrimSpace(line[3:]))
		case len(line) > 2 && line[1] == ' ':
			files = append(files, strings.TrimSpace(line[2:]))
		default:
			files = append(files, trimmed)
		}
	}
	return files
}

func formatDirtyCheckoutFiles(files []string) string {
	if len(files) <= maxDirtyCheckoutFilesReported {
		return strings.Join(files, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(files[:maxDirtyCheckoutFilesReported], ", "), len(files)-maxDirtyCheckoutFilesReported)
}

func dirtyFilesFromCheckoutError(text string) string {
	const marker = "has uncommitted changes ("
	idx := strings.Index(text, marker)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(marker):]
	end := strings.IndexByte(rest, ')')
	if end <= 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}
