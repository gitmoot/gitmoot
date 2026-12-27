package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gitmoot/gitmoot/internal/github"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	remoteexec "github.com/gitmoot/gitmoot/internal/execbackend/remote"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// finishQueuedJob closes the admitted lifecycle when it is still queued. Every
// pre-flight caller passes the db.Job it admitted so the state transition is
// atomic in both the job id and that row's lifecycle generation.
func (w jobWorker) finishQueuedJob(ctx context.Context, job db.Job, state workflow.JobState, cause error) error {
	undone, cause := w.undoDiskGuardRoute(ctx, job, state, false, cause)
	if undone {
		return nil
	}
	return w.finishQueuedJobAtGeneration(ctx, job.ID, job.LifecycleGeneration, state, cause)
}

// finishQueuedJobAtGeneration is the ANCHORED form: atGeneration >= 0 makes the transition
// atomic in (state, generation), so a verdict formed about an earlier run cannot close a newer
// one that merely happens to be queued again.
//
// handleRunJobError passes the lifecycle it observed before execution. Pre-flight
// callers reach this through finishQueuedJob, which derives the generation from
// their admitted db.Job without a second, non-atomic read.
func (w jobWorker) finishQueuedJobAtGeneration(ctx context.Context, jobID string, atGeneration int64, state workflow.JobState, cause error) error {
	event := db.JobEvent{
		JobID:   jobID,
		Kind:    string(state),
		Message: cause.Error(),
	}
	var transitioned bool
	var err error
	if atGeneration >= 0 {
		transitioned, err = w.Store.TransitionJobStateWithEventAtGeneration(ctx, jobID, string(workflow.JobQueued), atGeneration, string(state), event)
	} else {
		transitioned, err = w.Store.TransitionJobStateWithEvent(ctx, jobID, string(workflow.JobQueued), string(state), event)
	}
	if err != nil {
		return err
	}
	return w.afterQueuedJobTransition(ctx, jobID, state, cause, transitioned)
}

// finishAdmittedReviewJob closes a remote review whose admission gate already
// won the atomic queued->running claim before provider reservation. It shares
// the pre-delivery continuation so delegation failures still advance.
func (w jobWorker) finishAdmittedReviewJob(ctx context.Context, job db.Job, state workflow.JobState, cause error) error {
	undone, cause := w.undoDiskGuardRoute(ctx, job, state, true, cause)
	if undone {
		return nil
	}
	event := db.JobEvent{JobID: job.ID, Kind: string(state), Message: cause.Error()}
	transitioned, err := w.Store.TransitionJobStateWithEventAtGeneration(
		ctx, job.ID, string(workflow.JobRunning), job.LifecycleGeneration, string(state), event,
	)
	if err != nil {
		return err
	}
	if !transitioned {
		latest, latestErr := w.Store.GetJob(ctx, job.ID)
		if latestErr != nil {
			return latestErr
		}
		if latest.State == string(workflow.JobCancelled) {
			_, settleErr := workflow.SettleCancelledRunningJob(ctx, w.Store, job.ID, "cancelled remote review settled during pre-delivery")
			return settleErr
		}
	}
	return w.afterQueuedJobTransition(ctx, job.ID, state, cause, transitioned)
}

func (w jobWorker) finishPreDeliveryJob(ctx context.Context, job db.Job, admitted bool, state workflow.JobState, cause error) error {
	if admitted {
		return w.finishAdmittedReviewJob(ctx, job, state, cause)
	}
	return w.finishQueuedJob(ctx, job, state, cause)
}

func (w jobWorker) afterQueuedJobTransition(ctx context.Context, jobID string, state workflow.JobState, cause error, transitioned bool) error {
	if transitioned {
		writeLine(w.Stdout, "job %s %s: %v", jobID, state, cause)
		// Best-effort outbound emit (#446) for a DAEMON-owned pre-flight terminal
		// transition (queued->failed|blocked) — this never reaches the engine's
		// Mailbox.finishWithPayload chokepoint, so the daemon owns its emit. Gated
		// on transitioned==true so it fires exactly once per genuine transition;
		// nil-safe when no event rule is enabled.
		if eventKind, ok := daemonTerminalEventKind(state); ok {
			emitDaemonTerminalEvent(ctx, w.eventSink(), w.Store, jobID, eventKind, string(state), cause.Error())
		}
		// The containment reason rode in the fenced transition's event; the
		// requester hears of it only now that the failure committed (#3135).
		w.alertDiskGuardContained(ctx, jobID, cause)
	}
	return nil
}

type jobTimeoutEvidence struct {
	Deadline time.Time
	Started  time.Time
	Timeout  time.Duration
	Source   string
	Agent    string
	// SandboxEnd says that the sandbox's fixed lifetime set the deadline, so
	// raising job_timeout would not have helped.
	SandboxEnd bool
}

// wrap names what set the deadline a run died at.
func (e jobTimeoutEvidence) wrap(cause error) error {
	if e.SandboxEnd {
		return fmt.Errorf("the run reached the end of its cloud sandbox, which lives at most %s; job_timeout cannot extend it: %w", remoteexec.ProviderMaxTTL, cause)
	}
	return formatJobTimeoutError(e.Timeout, e.Source, e.Agent, cause)
}

func formatOptionalDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	return d.String()
}

func formatJobTimeoutError(timeout time.Duration, source, agent string, cause error) error {
	if cause == nil {
		return nil
	}
	if timeout <= 0 {
		return cause
	}
	var details []string
	if s := strings.TrimSpace(source); s != "" {
		details = append(details, s)
	}
	if a := strings.TrimSpace(agent); a != "" {
		details = append(details, "agent "+a)
	}
	if len(details) > 0 {
		return fmt.Errorf("job_timeout=%s (%s) exceeded: %w", timeout, strings.Join(details, ", "), cause)
	}
	return fmt.Errorf("job_timeout=%s exceeded: %w", timeout, cause)
}

// handleRunJobError settles a failed RUN. observed is the lifecycle of the run that produced
// cause, so a verdict from a finished run cannot be applied to a newer one.
//
// The generation is checked ONCE, before every state fast path, because each of those paths
// re-reads the row and acts on whatever it finds. Review reproduced the reachable interleaving:
// RunJob produces an old run's ResultDeliveryFailed BlockedError, an operator retries the
// terminal job (clearing its result and moving it to queued at a NEWER generation), and the
// queued fast path then flips that fresh row to blocked -- state=blocked at generation 1 where
// queued at generation 1 was correct.
//
// That is the same ABA this PR exists to close, in a path the first fix did not anchor. Anchoring
// only the settlement was anchoring one door of a room with several.
func (w jobWorker) handleRunJobError(ctx context.Context, jobID string, observed jobLifecycle, cause error, timeoutEvidence ...jobTimeoutEvidence) error {
	latest, err := w.Store.GetJob(ctx, jobID)
	if err != nil {
		return err
	}
	if latest.LifecycleGeneration != observed.generation {
		// A NEW run owns this job now. This error describes the previous one, so record it
		// without steering the live lifecycle -- the same treatment settleBlockedAdvancement
		// gives a superseded verdict, and for the same reason.
		return w.recordSupersededSettlement(ctx, jobID, cause.Error())
	}
	if latest.Type == "implement" && runtimePermissionFailure(cause) {
		payload, payloadErr := daemonJobPayload(latest)
		if payloadErr != nil || payload.Result == nil {
			transitioned, err := markJobPermissionBlockedAtGeneration(ctx, w.Store, jobID, observed.generation)
			if err != nil {
				return err
			}
			if transitioned {
				if err := blockTaskForPermissionBlockedJob(ctx, w.Store, latest); err != nil {
					return err
				}
				// Best-effort outbound emit (#446): this running->blocked permission
				// transition is daemon-owned (it does not pass through the engine's
				// Mailbox.finishWithPayload chokepoint), so emit job.blocked exactly
				// once here.
				emitDaemonTerminalEvent(ctx, w.eventSink(), w.Store, jobID, daemonTerminalPermissionGuard, string(workflow.JobBlocked), agentPermissionBlockedMessage)
				return nil
			}
		}
	}
	if latest.State == string(workflow.JobQueued) {
		state := workflow.JobFailed
		var blocked workflow.BlockedError
		if errors.As(cause, &blocked) {
			state = workflow.JobBlocked
		}
		// ANCHORED. The generation check above is a FAST PATH that avoids pointless work; it
		// guarantees nothing, because a retry can be claimed between that read and this
		// write. The guarantee lives here, in the atomic (state, generation) CAS.
		return w.finishQueuedJobAtGeneration(ctx, jobID, observed.generation, state, cause)
	}
	if latest.State == string(workflow.JobCancelled) {
		_, err := workflow.SettleCancelledRunningJob(ctx, w.Store, latest.ID, "cancelled job worker settled")
		return err
	}
	payload, payloadErr := daemonJobPayload(latest)
	if errors.Is(cause, context.DeadlineExceeded) || len(timeoutEvidence) > 0 {
		evidence := jobTimeoutEvidence{}
		if len(timeoutEvidence) > 0 {
			evidence = timeoutEvidence[0]
		}
		finalized, finalizeErr := w.finalizeTimedOutJob(ctx, latest, payload, cause, evidence)
		if finalizeErr != nil {
			var blocked workflow.BlockedError
			if errors.As(finalizeErr, &blocked) {
				return nil
			}
			return finalizeErr
		}
		if finalized {
			return nil
		}
	}
	if payloadErr == nil && payload.Result != nil {
		var blocked workflow.BlockedError
		if errors.As(cause, &blocked) {
			return w.recordBlockedAdvancement(ctx, latest.ID, observedJobLifecycle(latest), cause, blocked)
		}
		if err := w.recordPostDeliveryWorkflowError(ctx, latest, cause); err != nil {
			return err
		}
		return nil
	}
	if latest.State == string(workflow.JobFailed) || latest.State == string(workflow.JobBlocked) {
		return nil
	}
	return cause
}

func (w jobWorker) finalizeTimedOutJob(ctx context.Context, job db.Job, payload workflow.JobPayload, cause error, evidence jobTimeoutEvidence) (bool, error) {
	deadline := evidence.Deadline.UTC()
	elapsed := time.Duration(0)
	if !evidence.Started.IsZero() {
		elapsed = time.Since(evidence.Started).Round(time.Millisecond)
	}
	stderrTail := ""
	deliveryError := ""
	if payload.FailureDiagnostics != nil {
		stderrTail = payload.FailureDiagnostics.StderrTail
		deliveryError = payload.FailureDiagnostics.DeliveryError
	}
	detailBytes, _ := json.Marshal(struct {
		Deadline         string `json:"deadline"`
		Elapsed          string `json:"elapsed"`
		JobTimeout       string `json:"job_timeout,omitempty"`
		JobTimeoutSource string `json:"job_timeout_source,omitempty"`
		StderrTail       string `json:"stderr_tail,omitempty"`
		DeliveryError    string `json:"delivery_error,omitempty"`
	}{
		Deadline:         deadline.Format(time.RFC3339Nano),
		Elapsed:          elapsed.String(),
		JobTimeout:       formatOptionalDuration(evidence.Timeout),
		JobTimeoutSource: strings.TrimSpace(evidence.Source),
		StderrTail:       stderrTail,
		DeliveryError:    deliveryError,
	})
	reason := fmt.Sprintf("job %s exceeded its run deadline: %v", job.ID, cause)
	if evidence.Timeout > 0 {
		reason = fmt.Sprintf("job %s: %v", job.ID, evidence.wrap(cause))
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	runner, err := w.subprocessRunnerForJob(job)
	if err != nil {
		return false, err
	}
	engine := w.workflowForJob(w.jobRepoCheckout(writeCtx, job), runner)
	return engine.FinalizeTimedOutJob(writeCtx, job.ID, reason, string(detailBytes))
}

// jobRepoCheckout returns the repo's main registered checkout for a job (NOT
// the job's own worktree). It returns "" on any lookup failure, leaving the
// engine to finalize without a checkout rather than blocking finalization.
func (w jobWorker) jobRepoCheckout(ctx context.Context, job db.Job) string {
	payload, err := daemonJobPayload(job)
	if err != nil {
		return ""
	}
	repoRecord, err := w.Store.GetRepo(ctx, payload.Repo)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(repoRecord.CheckoutPath)
}

func (w jobWorker) recordPostDeliveryWorkflowError(ctx context.Context, job db.Job, cause error) error {
	return w.recordAdvanceRetryOnce(ctx, job.ID,
		"post-delivery workflow error; advancement will retry from stored result: "+cause.Error())
}

// jobLifecycle identifies the ONE RUN of a job that an advancement observed, as the pair
// (state, generation) read from the same row at the same instant.
//
// The state alone cannot do this. A state is a VALUE that recurs, so an operator retry
// running failed -> queued -> running -> failed returns the string to exactly what a slow
// advancement observed, and that advancement's compare-and-swap then succeeds against a
// lifecycle it never saw. That is ABA, and it is not fixable by comparing more carefully:
// the two values are genuinely equal. Only a monotonic token distinguishes them, so the
// generation travels WITH the state everywhere the state is used as an anchor.
type jobLifecycle struct {
	state      string
	generation int64
}

func observedJobLifecycle(job db.Job) jobLifecycle {
	return jobLifecycle{state: job.State, generation: job.LifecycleGeneration}
}

// recordDeliveryFailureDiagnostics carries the engine's terminal delivery error
// onto the job row's failure diagnostics (#1620), so `job show` shows the same
// line the daemon writes to its journal as "job <id> failed: <err>" instead of
// leaving the runtime's real error ("400 invalid_request_error: ... requires a
// newer version of Codex", a compaction-endpoint 404) journal-only. It is purely
// additive: the terminal state, its events, and the journal line are all
// unchanged, and an existing StderrTail/phase/exit_code is preserved.
//
// Best-effort by design, exactly like Mailbox.storeFailureDiagnostics — the row
// is already terminally settled by the time this runs, so a load or persist
// failure must never change the failure path.
//
// atGeneration is the lifecycle the run OWNED. A retry claimed between the run
// error and this write bumps the generation and clears diagnostics for its own
// run, so writing then would stamp a live run's payload with a dead run's error;
// the guard drops the write instead. It mirrors handleRunJobError's superseded
// check, and for the same reason.
//
// The generation is checked TWICE, and the second check is the load-bearing one.
// The read below only establishes what to write; a retry can still claim the row
// between that read and the write, and an observer that then wrote
// unconditionally would clobber the live generation's payload — a diagnostic
// given authority over the lifecycle it observes, which is the exact inversion the
// generation anchor exists to prevent. The write is therefore
// UpdateJobPayloadAtGeneration, whose compare-and-swap makes losing that race a
// no-op instead of an overwrite. The early check is kept anyway: it is free and
// skips the read-modify-write entirely in the common superseded case.
func (w jobWorker) recordDeliveryFailureDiagnostics(ctx context.Context, jobID string, atGeneration int64, cause error) {
	if cause == nil || strings.TrimSpace(cause.Error()) == "" {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	gen := atGeneration
	// A LOST CAS on generation is the superseded case arriving at the write
	// instead of at the check, so it stays quiet — the discarded bool is the
	// whole point, not an oversight. A same-generation concurrent payload edit
	// retries inside ModifyJobPayload and re-applies only delivery_error (#3071).
	// Only a genuine persistence FAULT is reported.
	if _, err := w.Store.ModifyJobPayload(writeCtx, jobID, db.ModifyJobPayloadOptions{AtGeneration: &gen}, func(latest db.Job) (string, bool, error) {
		// DecodeJobPayload, not daemonJobPayload: this is a read-MODIFY-write, and the
		// legacy-tolerant decoder is what keeps a payload still carrying the legacy
		// preset_* keys from losing them on the way back out.
		payload, err := workflow.DecodeJobPayload(latest)
		if err != nil {
			return "", false, err
		}
		updated := workflow.WithDeliveryError(payload.FailureDiagnostics, cause.Error())
		if updated == nil {
			return "", false, nil
		}
		payload.FailureDiagnostics = updated
		encoded, err := json.Marshal(payload)
		if err != nil {
			return "", false, err
		}
		if w.beforeDeliveryDiagnosticsWrite != nil {
			w.beforeDeliveryDiagnosticsWrite()
		}
		return string(encoded), true, nil
	}); err != nil {
		w.reportDeliveryDiagnosticsLoss(jobID, cause, err)
	}
}

// reportDeliveryDiagnosticsLoss says on the daemon journal that the delivery
// error never reached the job row.
//
// The distinction it draws is the whole reason it exists. A SUPERSEDED generation
// is an expected drop — the write was supposed to be discarded — and stays silent;
// saying so on every retry would be noise that trains operators to ignore the
// line. A FAULT (the row would not load, its payload would not parse or re-encode,
// the write itself failed) is not expected: the row then carries no delivery_error
// and nothing anywhere says why, which re-creates one level up the exact
// journal-versus-row blindness #1620 exists to end.
//
// Both the fault and the delivery error are redacted through the same
// RedactCommentText path the stored field uses, because either can quote a
// provider URL, a request id, or a token, and this text is written to the journal.
// It remains best-effort: reporting is all it does, and the job's outcome is
// unchanged.
func (w jobWorker) reportDeliveryDiagnosticsLoss(jobID string, cause error, fault error) {
	if w.Stdout == nil {
		return
	}
	writeLine(w.Stdout, "job %s delivery-error diagnostics not recorded: %s", jobID,
		workflow.RedactCommentText(fmt.Sprintf("%v (delivery error: %v)", fault, cause)))
}

func (w jobWorker) recordBlockedAdvancement(ctx context.Context, jobID string, observed jobLifecycle, cause error, blocked workflow.BlockedError) error {
	if blocked.ResultDeliveryFailed {
		return w.settleBlockedAdvancement(ctx, jobID, observed, cause)
	}
	return w.Store.AddJobEvent(ctx, db.JobEvent{JobID: jobID, Kind: "advance_blocked", Message: cause.Error()})
}

// settleBlockedAdvancement records a delivery-failed advancement as the job's terminal
// blocked outcome.
//
// observed is the lifecycle this advancement SAW when it began. Every decision below is
// anchored to it rather than to whatever the row holds now, because an operator's retry can
// move the job failed -> queued underneath a slow advancement. RetryJob has already cleared
// Result by then, so overwriting that fresh lifecycle with blocked strands it: no result,
// plus an advance_blocked event that clears needsRetry and prevents any further advancement.
//
// All THREE outcomes are anchored, not just the CAS, because a returning state fools each of
// them the same way:
//
//	blocked     - a NEW lifecycle that itself ended blocked is not "the same terminal
//	              outcome, concurrently reached"; writing advance_blocked onto it attributes
//	              this run's verdict to a different one.
//	succeeded   - a NEW lifecycle that succeeded is not a contradiction to report as an
//	              error; this advancement simply lost its race and has nothing to say.
//	anything    - the CAS itself, which is where the stale write would actually land.
//
// So the generation is checked FIRST, once, and a mismatch short-circuits every arm: if the
// run moved on, this verdict describes the previous one and the only correct action is to
// record that fact without steering the live lifecycle.
func (w jobWorker) settleBlockedAdvancement(ctx context.Context, jobID string, observed jobLifecycle, cause error) error {
	message := cause.Error()
	latest, err := w.Store.GetJob(ctx, jobID)
	if err != nil {
		return err
	}
	if latest.LifecycleGeneration != observed.generation {
		return w.recordSupersededSettlement(ctx, jobID, message)
	}
	if latest.State == string(workflow.JobBlocked) {
		return w.Store.AddJobEventIfAbsent(ctx, db.JobEvent{JobID: jobID, Kind: "advance_blocked", Message: message})
	}
	encoded, err := payloadWithBlockedResultDecision(latest.Payload)
	if err != nil {
		return fmt.Errorf("encode blocked advancement result: %w", err)
	}
	transitioned, err := w.Store.TransitionJobStatePayloadWithEventAtGeneration(ctx, jobID, observed.state, observed.generation, string(workflow.JobBlocked), encoded, db.JobEvent{
		JobID:   jobID,
		Kind:    "advance_blocked",
		Message: message,
	})
	if err != nil {
		return err
	}
	if transitioned {
		emitDaemonTerminalEvent(ctx, w.eventSink(), w.Store, jobID, daemonTerminalAdvanceBlocked, string(workflow.JobBlocked), message)
		return nil
	}
	latest, err = w.Store.GetJob(ctx, jobID)
	if err != nil {
		return err
	}
	if latest.LifecycleGeneration != observed.generation {
		// The job is on a NEW lifecycle: something re-queued it while this advancement was
		// in flight, so this verdict describes the PREVIOUS one.
		return w.recordSupersededSettlement(ctx, jobID, message)
	}
	if latest.State == string(workflow.JobSucceeded) {
		return fmt.Errorf("record blocked advancement for job %s: succeeded state did not transition", jobID)
	}
	if latest.State == string(workflow.JobBlocked) {
		// A concurrent settlement of the SAME run already reached the same terminal
		// outcome -- same generation, so this is genuinely a duplicate and not a
		// later run that happens to have ended blocked too.
		return w.Store.AddJobEventIfAbsent(ctx, db.JobEvent{JobID: jobID, Kind: "advance_blocked", Message: message})
	}
	// Same generation but a different state: the run moved on WITHIN its own lifecycle
	// while this advancement was in flight. Record it the same way -- this verdict is no
	// longer the live one and must not steer retry.
	return w.recordSupersededSettlement(ctx, jobID, message)
}

// payloadWithBlockedResultDecision patches the one claim settlement owns while
// retaining additive and legacy payload members it does not understand. Stored
// job payloads are an evolving envelope; decoding through JobPayload and
// marshaling it back would erase unknown evidence during an unrelated state
// transition.
func payloadWithBlockedResultDecision(payload string) (string, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
		return "", err
	}
	resultRaw, ok := envelope["result"]
	if !ok || len(resultRaw) == 0 || strings.TrimSpace(string(resultRaw)) == "null" {
		return payload, nil
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(resultRaw, &result); err != nil {
		return "", fmt.Errorf("parse result: %w", err)
	}
	decision, err := json.Marshal(string(workflow.JobBlocked))
	if err != nil {
		return "", err
	}
	result["decision"] = decision
	encodedResult, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	envelope["result"] = encodedResult
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// recordSupersededSettlement records a settlement whose lifecycle has moved on. The kind is
// deliberately one jobNeedsAdvanceRetry does not classify, so the record stays queryable
// without clearing needsRetry on a lifecycle it does not describe.
func (w jobWorker) recordSupersededSettlement(ctx context.Context, jobID string, message string) error {
	return w.Store.AddJobEventIfAbsent(ctx, db.JobEvent{JobID: jobID, Kind: "advance_blocked_superseded", Message: message})
}

func (w jobWorker) reviewBlockingSeverityForComment(job db.Job, payload workflow.JobPayload) string {
	if !strings.EqualFold(strings.TrimSpace(job.Type), "review") {
		return ""
	}
	return loadReviewConfigFile(storeConfigFile(w.ConfigHome)).For(payload.Repo).BlockingSeverity
}

func (w jobWorker) postJobResultComment(ctx context.Context, jobID string, agent runtime.Agent, checkout string, cause error) error {
	return w.postJobResultCommentWithRefresh(ctx, jobID, agent, checkout, cause, true)
}

func (w jobWorker) postJobResultCommentWithRefresh(ctx context.Context, jobID string, agent runtime.Agent, _ string, cause error, refreshReviewLevel bool) error {
	job, payload, err := daemonWorkerJobPayload(ctx, w.Store, jobID)
	if err != nil {
		return err
	}
	// Every settle site calls this function, so the review-level status is
	// refreshed here, ahead of the guards below, which exist for comment
	// delivery only: a posted comment, a cancelled review or a missing
	// commenter must not leave the status stale (#2908). When AdvanceJob
	// already refreshed it before evaluating the merge gate, skip the
	// duplicate post.
	if refreshReviewLevel && payload.PullRequest > 0 {
		if repo, err := github.ParseRepository(payload.Repo); err == nil {
			w.refreshReviewLevelStatus(ctx, job, payload, repo)
		}
	}
	if job.State == string(workflow.JobCancelled) {
		return nil
	}
	// A queued job has not settled: a disk-guard-switched review whose remote
	// run did not start went back to waiting (undoDiskGuardRoute), declined or
	// with a remote retry scheduled (#3044). It has no result yet, and posting
	// one would suppress the real result comment later.
	if job.State == string(workflow.JobQueued) {
		return nil
	}
	if payload.PullRequest <= 0 || strings.TrimSpace(payload.Repo) == "" {
		return nil
	}
	if w.CommenterFactory == nil {
		return nil
	}
	posted, err := w.jobResultCommentPosted(ctx, jobID)
	if err != nil {
		return err
	}
	if posted {
		return nil
	}
	repo, err := github.ParseRepository(payload.Repo)
	if err != nil {
		return err
	}
	advanceBlocked, err := w.jobAdvanceBlocked(ctx, job.ID)
	if err != nil {
		return err
	}
	resultDeliveryBlocked := resultDeliveryFailed(cause) || job.State == string(workflow.JobBlocked) && advanceBlocked
	diagnostic := jobResultDiagnostic(cause)
	if diagnostic == "" && (payload.Result == nil || resultDeliveryBlocked) {
		diagnostic = w.storedJobFailureDiagnostic(ctx, job)
	}
	body := workflow.RenderJobResultComment(workflow.JobResultComment{
		AgentName:              firstNonEmpty(agent.Name, job.Agent),
		Runtime:                agent.Runtime,
		JobID:                  job.ID,
		JobType:                job.Type,
		JobState:               job.State,
		Payload:                payload,
		Result:                 outwardJobResult(payload.Result, resultDeliveryBlocked),
		ReviewBlockingSeverity: w.reviewBlockingSeverityForComment(job, payload),
		Diagnostic:             diagnostic,
	})
	if _, err := w.CommenterFactory("").PostIssueComment(ctx, repo, int64(payload.PullRequest), body); err != nil {
		w.recordCommentPostFailure(ctx, job.ID, err)
		return nil
	}
	return w.Store.AddJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: "comment_posted", Message: "posted attributed PR result comment"})
}

// commentPostAbandonedKind ends a job's result-comment retries (#2688). Like
// comment_posted and retry_queued it settles the latest comment_post_failed, so
// JobIDsWithPendingCommentRetry stops offering the job; a later retry_queued
// run starts a fresh delivery.
const commentPostAbandonedKind = "comment_post_abandoned"

// Result-comment retry cadence (#2688): the retry pass ran every 1s worker tick,
// so one undeliverable comment wrote ~48k comment_post_failed events in three
// days. A retryable failure now waits commentRetryBaseDelay, doubling per failed
// attempt up to commentRetryMaxDelay, and the job gives up after
// commentRetryMaxAttempts failed posts.
const (
	commentRetryBaseDelay   = time.Minute
	commentRetryMaxDelay    = time.Hour
	commentRetryMaxAttempts = 20
)

// commentRetryNow is the comment-retry clock; tests pin it.
var commentRetryNow = time.Now

// recordCommentPostFailure records a failed result-comment post. A permanent
// failure, or the commentRetryMaxAttempts-th retryable one, also abandons the
// delivery so the retry pass never tries it again. Errors are swallowed like
// the historical comment_post_failed write: the comment is best effort.
func (w jobWorker) recordCommentPostFailure(ctx context.Context, jobID string, postErr error) {
	if permanentCommentPostError(postErr) {
		_ = w.Store.AddJobEvent(ctx, db.JobEvent{JobID: jobID, Kind: commentPostAbandonedKind,
			Message: "permanent failure, not retried: " + postErr.Error()})
		return
	}
	if err := w.Store.AddJobEvent(ctx, db.JobEvent{JobID: jobID, Kind: "comment_post_failed", Message: postErr.Error()}); err != nil {
		return
	}
	state, err := w.Store.CommentRetryState(ctx, jobID)
	if err != nil || state.Failures < commentRetryMaxAttempts {
		return
	}
	w.abandonCommentRetry(ctx, jobID, state.Failures)
}

func (w jobWorker) abandonCommentRetry(ctx context.Context, jobID string, failures int) {
	_ = w.Store.AddJobEvent(ctx, db.JobEvent{JobID: jobID, Kind: commentPostAbandonedKind,
		Message: fmt.Sprintf("gave up after %d failed result comment posts", failures)})
}

// permanentCommentPostError reports a failure no retry can clear: os/exec could
// not start gh at all because the argv is invalid (EINVAL: a NUL byte) or too
// large (E2BIG). Both arrive wrapped in exec's *fs.PathError; the same post
// fails identically on every attempt (#2688).
func permanentCommentPostError(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.E2BIG)
}

// commentRetryDelay is the wait after a job's failures-th failed post.
func commentRetryDelay(failures int) time.Duration {
	delay := commentRetryBaseDelay
	for i := 1; i < failures && delay < commentRetryMaxDelay; i++ {
		delay *= 2
	}
	return min(delay, commentRetryMaxDelay)
}

// commentRetryDue reports whether the backoff after the latest failed post has
// elapsed. A timestamp that cannot be read is treated as due, so a malformed
// row degrades to the historical retry rather than wedging the comment.
func commentRetryDue(state db.CommentRetryState, now time.Time) bool {
	failedAt, err := time.Parse(time.DateTime, state.LatestFailedAt)
	if err != nil {
		return true
	}
	return !now.UTC().Before(failedAt.Add(commentRetryDelay(state.Failures)))
}

func (w jobWorker) jobResultCommentPosted(ctx context.Context, jobID string) (bool, error) {
	state, err := w.Store.CommentRetryState(ctx, jobID)
	if err != nil {
		return false, err
	}
	return state.Posted, nil
}

// jobNeedsCommentRetry reports whether jobID's failed result comment should be
// posted again now. It reads the latest comment events through
// Store.CommentRetryState rather than the job's whole event history (#2688). A
// delivery that already failed commentRetryMaxAttempts times is abandoned here
// (it may predate the cap); one still inside its backoff waits.
func (w jobWorker) jobNeedsCommentRetry(ctx context.Context, jobID string) (bool, error) {
	state, err := w.Store.CommentRetryState(ctx, jobID)
	if err != nil || !state.Pending {
		return false, err
	}
	if state.Failures >= commentRetryMaxAttempts {
		w.abandonCommentRetry(ctx, jobID, state.Failures)
		return false, nil
	}
	return commentRetryDue(state, commentRetryNow()), nil
}

func (w jobWorker) storedJobFailureDiagnostic(ctx context.Context, job db.Job) string {
	if job.State != string(workflow.JobFailed) && job.State != string(workflow.JobBlocked) {
		return ""
	}
	events, err := w.Store.ListJobEvents(ctx, job.ID)
	if err != nil {
		return ""
	}
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if (event.Kind == job.State || job.State == string(workflow.JobBlocked) && event.Kind == "advance_blocked") && strings.TrimSpace(event.Message) != "" {
			return event.Message
		}
	}
	return ""
}

func outwardJobResult(result *workflow.AgentResult, advanceBlocked bool) *workflow.AgentResult {
	if result == nil || !advanceBlocked {
		return result
	}
	blocked := *result
	blocked.Decision = string(workflow.JobBlocked)
	return &blocked
}

func resultDeliveryFailed(cause error) bool {
	var blocked workflow.BlockedError
	return errors.As(cause, &blocked) && blocked.ResultDeliveryFailed
}

func (w jobWorker) jobAdvanceBlocked(ctx context.Context, jobID string) (bool, error) {
	events, err := w.Store.ListJobEvents(ctx, jobID)
	if err != nil {
		return false, err
	}
	latest, ok := latestAdvancementEvent(events)
	return ok && latest.Kind == "advance_blocked", nil
}

// advancementEventKinds contains every advancement marker that can supersede an
// older one. jobAdvanceBlocked reads only the latest of them, so a block that a
// later retry, completion, or loop detection superseded no longer counts.
var advancementEventKinds = []string{
	"advance_started",
	"advance_retry",
	"advance_completed",
	"advance_blocked",
	"advance_retried",
	"advance_retry_skipped",
	"advance_awaiting_human",
	"retry_queued",
	workflow.ReviewLoopDetectedEventKind,
}

func latestAdvancementEvent(events []db.JobEvent) (db.JobEvent, bool) {
	var latest db.JobEvent
	var found bool
	for _, event := range events {
		if slices.Contains(advancementEventKinds, event.Kind) {
			latest, found = event, true
		}
	}
	return latest, found
}

func daemonWorkerJobPayload(ctx context.Context, store *db.Store, jobID string) (db.Job, workflow.JobPayload, error) {
	job, err := store.GetJob(ctx, jobID)
	if err != nil {
		return db.Job{}, workflow.JobPayload{}, err
	}
	payload, err := daemonJobPayload(job)
	if err != nil {
		return db.Job{}, workflow.JobPayload{}, err
	}
	return job, payload, nil
}

func jobResultDiagnostic(cause error) string {
	if cause == nil {
		return ""
	}
	return cause.Error()
}

// daemonJobPayloadObserver is a test hook fired on every payload decode. nil in
// production. It makes the scheduler's per-pass decode count (#2735), which a
// profile shows only as CPU share, a number a test can assert.
var daemonJobPayloadObserver func()

func daemonJobPayload(job db.Job) (workflow.JobPayload, error) {
	if daemonJobPayloadObserver != nil {
		daemonJobPayloadObserver()
	}
	var payload workflow.JobPayload
	if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
		return workflow.JobPayload{}, fmt.Errorf("parse job payload %q: %w", job.ID, err)
	}
	return payload, nil
}
