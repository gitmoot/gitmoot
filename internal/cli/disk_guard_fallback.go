package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/execbackend"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #2372: when a review cannot run on this host for capacity reasons, it runs
// on the remote (E2B) backend by default, and the agent that asked for it is
// told. Three pieces live here:
//
//   - diskGuardRemoteRouteCheck decides whether a queued review CAN run
//     remotely. A review on a runtime or model that cannot run remotely is
//     refused with a reason; it is never given a different runtime or model.
//   - diskGuardReviewBandDispatch is the review-only trigger: below
//     [disk_guard] remote_reviews_below_bytes but above the dispatch floor,
//     reviews move to the remote backend (or wait, with an alert) while every
//     other job keeps dispatching locally.
//   - diskGuardAlert sends the requesting role one gitmoot message per
//     job and outcome.

const (
	// diskGuardReviewHeldEventKind marks a review that is held off this host
	// for capacity and cannot run remotely; its alert is sent once.
	diskGuardReviewHeldEventKind = "disk_guard_review_held"
	// diskGuardRoutedAlertEventKind marks that the requester was told about a
	// remote route; it keeps the alert to one per job across daemon passes.
	diskGuardRoutedAlertEventKind = "disk_guard_route_alerted"
	// diskGuardRouteUndoneAlertEventKind marks that the requester was told a
	// remote run did not start and the review went back to waiting locally.
	diskGuardRouteUndoneAlertEventKind = "disk_guard_route_undone_alerted"
)

// diskGuardRemoteRouteCheck reports why a local review cannot run remotely, or
// nil when it can: an exact pull-request head, a cloud attempt that remote
// admission would allow, and a runtime and model that run remotely.
func diskGuardRemoteRouteCheck(ctx context.Context, worker jobWorker, job db.Job, payload workflow.JobPayload) error {
	head := strings.ToLower(strings.TrimSpace(payload.HeadSHA))
	if payload.PullRequest <= 0 || head == "" || dispatchHeadSHAError(head) != nil {
		return fmt.Errorf("the review has no exact pull-request head, which a remote run requires")
	}
	if payload.ReviewNoExecution {
		return fmt.Errorf("a no-execution review runs only on the local backend (#2364)")
	}
	// The rule remote admission applies, not a stricter copy: a copy held a
	// review forever whose retry admission would have allowed (#3259).
	if err := worker.remoteReviewRetryAdmission(ctx, job); err != nil {
		return fmt.Errorf("check earlier cloud attempts: %w", err)
	}
	runtimeName := strings.TrimSpace(payload.RuntimeOverride)
	if runtimeName == "" {
		agent, err := worker.Store.GetAgent(ctx, job.Agent)
		if err != nil {
			return fmt.Errorf("read reviewer %q: %w", job.Agent, err)
		}
		runtimeName = agent.Runtime
	}
	if !remoteCapableRuntime(runtimeName) {
		return fmt.Errorf("runtime %q cannot run remotely (remote runtimes: %s)", runtimeName, remoteCapableRuntimeNames())
	}
	if runtimeName == runtime.OmpRuntime && !remoteOmpModelAuthenticates(payload.Model) {
		return fmt.Errorf("model %q is not available to omp in the remote sandbox", payload.Model)
	}
	return nil
}

// diskGuardAlertRecipient is the role told about a capacity move or hold: the
// role that requested the review, else the role that dispatched it.
func diskGuardAlertRecipient(payload workflow.JobPayload) string {
	for _, role := range []string{payload.ReviewRequester, payload.ActingOrgRole} {
		if role = strings.ToLower(strings.TrimSpace(role)); role != "" {
			return role
		}
	}
	return ""
}

// diskGuardAlert records kind for the job and, the first time only, sends the
// requesting role a gitmoot message. A job with no requesting role gets the
// event only. Failures are logged, never fatal: the alert must not stop the
// review from being routed or held.
func diskGuardAlert(ctx context.Context, worker jobWorker, job db.Job, payload workflow.JobPayload, kind, text string) {
	first, err := worker.Store.ClaimJobEventKind(ctx, db.JobEvent{JobID: job.ID, Kind: kind, Message: text})
	if err != nil {
		writeLine(worker.Stdout, "job %s: record %s: %v", job.ID, kind, err)
		return
	}
	if !first {
		return
	}
	recipient := diskGuardAlertRecipient(payload)
	if recipient == "" {
		return
	}
	body := fmt.Sprintf("Review job %s (%s#%d at %s): %s", job.ID, payload.Repo, payload.PullRequest, shortReviewHead(payload.HeadSHA), text)
	if _, err := worker.Store.CreateMessage(ctx, db.Message{Sender: db.MessageSystemSender, Recipient: recipient, Body: body}); err != nil {
		writeLine(worker.Stdout, "job %s: alert %s to %s: %v", job.ID, kind, recipient, err)
	}
}

// reviewUploadsSource reports whether a review runs from an uploaded copy of
// its source, on the repository's checks route when routed, else on the
// backend the job itself carries. A sandboxd review runs from a local
// worktree; only E2B and AnySandbox take it off this disk.
func reviewUploadsSource(worker jobWorker, route reviewChecksRoute, routed bool, job db.Job, payload workflow.JobPayload) bool {
	if routed {
		return !config.IsSandboxdProvider(route.Provider)
	}
	backend, cfg, err := worker.resolveExecutionBackendForJob(job, payload)
	return err == nil && backend == execbackend.Remote && !config.IsSandboxdProvider(cfg.Provider)
}

// diskGuardReviewBandDispatch handles free space below remote_reviews_below_bytes
// but above the dispatch floor: reviews move to the remote backend or wait
// (with an alert), and every other job dispatches as normal. jobs is one
// pass's queue, already scoped to its repo and session (#2735). snapshot is
// the pass's review configuration; nil reads its own.
func diskGuardReviewBandDispatch(ctx context.Context, worker jobWorker, jobs []db.Job, evaluation diskGuardEvaluation, snapshot *reviewConfigSnapshot) []db.Job {
	reason := fmt.Sprintf("free space %d bytes is below the review threshold [disk_guard] remote_reviews_below_bytes=%d", evaluation.Usage.FreeBytes, evaluation.Policy.RemoteReviewsBelowBytes)
	// The retry holds are read once, before routing: a hold that ends while the
	// pass runs was skipped by the routing step, and reading it again below
	// would alert that a review is not eligible one pass before it is moved
	// (#3313).
	retryHeld := make(map[string]bool)
	for _, job := range jobs {
		if queuedJobBlockerHeld(job, time.Now().UTC()) {
			retryHeld[job.ID] = true
		}
	}
	remote := diskGuardRemoteReviews(ctx, worker, jobs, reason, snapshot)
	routed := make(map[string]bool, len(remote))
	paths, pathsErr := diskGuardPaths(worker)
	for _, job := range remote {
		payload, err := daemonJobPayload(job)
		if err != nil || pathsErr != nil {
			continue
		}
		route, checksRouted, err := reviewChecksRouteFrom(snapshot.at(paths), payload.Repo)
		if err != nil {
			diskGuardHoldReview(ctx, worker, job, payload, reason, err)
			continue
		}
		if !reviewUploadsSource(worker, route, checksRouted, job, payload) {
			diskGuardHoldReview(ctx, worker, job, payload, reason, fmt.Errorf("warning-band reviews require E2B or AnySandbox; the frozen or repository checks route selects another backend"))
			continue
		}
		routed[job.ID] = true
	}
	held := make(map[string]bool)
	remoteAvailable := diskGuardRemoteAvailable(worker)
	for _, job := range jobs {
		if strings.EqualFold(strings.TrimSpace(job.Type), "review") && !routed[job.ID] {
			held[job.ID] = true
			// No silent starvation (#2373 review, P3): every held review gets a
			// durable event and one alert naming why. A review whose route plan
			// already failed has been alerted with that cause; the atomic
			// once-per-kind claim makes this call a no-op for it.
			// A review inside its retry hold is skipped: the event that set the
			// hold names the retry time, and claiming the one alert for it would
			// hide the reason of a later hold that does not end (#3259).
			payload, err := daemonJobPayload(job)
			if err != nil || retryHeld[job.ID] {
				continue
			}
			if cause := diskGuardBandHoldCause(payload, remoteAvailable); cause != nil {
				diskGuardHoldReview(ctx, worker, job, payload, reason, cause)
				continue
			}
			// Eligible, but its move was refused: the remote budget is full, or
			// the job changed since the pass read it. Only the first is a wait.
			if stored, err := worker.Store.GetJob(ctx, job.ID); err != nil || stored.State != job.State ||
				stored.LifecycleGeneration != job.LifecycleGeneration || stored.Payload != job.Payload {
				continue
			}
			diskGuardAlert(ctx, worker, job, payload, diskGuardReviewHeldEventKind,
				fmt.Sprintf("cannot run on this host now (%s) and waits for a free place in the remote backend's budget ([remote_exec] cost and concurrency limits). It moves by itself once there is room.", reason))
		}
	}
	out := make([]db.Job, 0, len(jobs))
	for _, job := range jobs {
		if held[job.ID] {
			continue
		}
		if routed[job.ID] {
			for _, r := range remote {
				if r.ID == job.ID {
					job = r // the routed payload
					break
				}
			}
		}
		out = append(out, job)
	}
	return out
}

// diskGuardHoldReview alerts that a review cannot run here for capacity and
// cannot run remotely either, so it waits.
func diskGuardHoldReview(ctx context.Context, worker jobWorker, job db.Job, payload workflow.JobPayload, reason string, cause error) {
	diskGuardAlert(ctx, worker, job, payload, diskGuardReviewHeldEventKind,
		fmt.Sprintf("cannot run on this host now (%s) and cannot run on the remote backend: %v. It waits for local capacity; change the request to make it remote-capable if it should not wait.", reason, cause))
}

// diskGuardRoutedAlertText describes a remote move for the requester.
func diskGuardRoutedAlertText(provider, reason string) string {
	if provider == "" {
		provider = "E2B"
	}
	return "moved to the remote (" + provider + ") backend because it cannot run on this host now: " + reason + "."
}

// diskGuardRemoteAvailable reports whether the remote (E2B) backend is
// configured for disk-guard routing at all.
func diskGuardRemoteAvailable(worker jobWorker) bool {
	backend, _, err := daemonJobExecBackendFor(worker, string(execbackend.Remote), true)
	return err == nil && backend == execbackend.Remote
}

// diskGuardBandHoldCause names why a review in the review band is held
// instead of moved to the remote backend; nil when nothing about the review
// itself stands against the move.
func diskGuardBandHoldCause(payload workflow.JobPayload, remoteAvailable bool) error {
	switch {
	case !remoteAvailable:
		return errors.New("the remote (E2B) backend is not configured or not available on this daemon")
	case payload.DiskGuardRouteDeclined:
		return errors.New("an earlier remote run of this review was refused, so it is not moved again")
	case payload.PolicyRoutedReview:
		return errors.New("its review policy route is still being decided")
	}
	if name, present := payload.ExecBackendOverride(); present {
		return fmt.Errorf("it was requested with --exec-backend %s", name)
	}
	return nil
}
