package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// remoteReviewProviderFallbackEventKind records an AnySandbox review requeued
// once on E2B because AnySandbox lost a run that had produced no result
// (#3132). Its message starts with the lifecycle generation the requeue
// creates, which remoteReviewProviderFallbackGeneration parses exactly so
// remoteReviewRetryAdmission can grant that generation its cloud attempt.
const remoteReviewProviderFallbackEventKind = "remote_review_provider_fallback"

// blockerClassRemoteProviderLost is the blocker class the requeue stamps, so
// the retried prompt carries the operational-retry notice: the previous
// attempt may have run commands before the provider lost it.
const blockerClassRemoteProviderLost blockerClass = "remote_provider_lost"

const remoteReviewProviderFallbackMarker = "lifecycle_generation="

// remoteReviewProviderFallbackGeneration reads the generation a provider
// fallback event grants: its message is "lifecycle_generation=<n>; <detail>".
// The detail is provider text and is never read.
func remoteReviewProviderFallbackGeneration(message string) (int64, bool) {
	rest, ok := strings.CutPrefix(message, remoteReviewProviderFallbackMarker)
	if !ok {
		return 0, false
	}
	digits, _, ok := strings.Cut(rest, ";")
	if !ok {
		return 0, false
	}
	generation, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || generation <= 0 || strconv.FormatInt(generation, 10) != digits {
		return 0, false
	}
	return generation, true
}

// requeueRemoteReviewOnE2B moves a running AnySandbox review whose delivery
// AnySandbox lost back to the queue as a new lifecycle generation pinned to
// E2B (#3132), and reports whether it did. It is consulted by the pre-terminal
// blocker seam before any other classification.
//
// Only a review that produced nothing qualifies: no stored result, no
// persisted raw output, no delegation parent. A deadline, a cancellation or a
// failure of the review itself never matches. The requeue happens at most
// once: it clears the AnySandbox provider and sets ExecProviderFallback, so a
// second loss, on E2B, is not an AnySandbox loss and fails the job.
func (w jobWorker) requeueRemoteReviewOnE2B(ctx context.Context, job db.Job, payload workflow.JobPayload, cause error) (bool, error) {
	if !strings.EqualFold(strings.TrimSpace(job.Type), "review") || payload.ExecProviderFallback != "" {
		return false, nil
	}
	if backend, _ := payload.ExecBackendOverride(); strings.TrimSpace(backend) != string(execbackend.Remote) ||
		strings.TrimSpace(payload.ExecProvider) != config.RemoteExecProviderAnySandbox {
		return false, nil
	}
	if payload.Result != nil || strings.TrimSpace(payload.ParentJobID) != "" || len(payload.RawOutputs) > 0 {
		return false, nil
	}
	providerLost, ok := reviewerLostByProvider(cause)
	if !ok {
		return false, nil
	}
	// The prompt was delivered and may have run commands, so the retry
	// carries the reconciliation notice.
	return w.requeueOnE2B(ctx, job, payload, providerLost.Reason, providerLost.Error(), false)
}

// requeueOnE2B is the one requeue of a running AnySandbox remote review onto
// E2B (#3132, #3135). It records the fallback, clears the AnySandbox provider
// and its router preference, stamps the operational-retry blocker, and writes
// payload, event and the running -> queued transition in one CAS at job's
// generation. That transition bumps lifecycle_generation by exactly one, so
// the event's leading marker names the generation it creates and remote
// admission grants that one its cloud attempt. preDelivery tells the retry
// whether this lifecycle's prompt was never delivered; an earlier lifecycle
// that was delivered one (a model fallback after a mid-delivery blocker)
// keeps the reconciliation notice. The capacity wait the lost provider began,
// if any, ends here: E2B's cap gets its own wait. It reports whether it
// requeued.
func (w jobWorker) requeueOnE2B(ctx context.Context, job db.Job, payload workflow.JobPayload, reason, detail string, preDelivery bool) (bool, error) {
	lost := payload.ExecProvider
	if payload.ExecRouterPrefer != "" {
		lost += " (router_prefer=" + payload.ExecRouterPrefer + ")"
	}
	delivered := payload.BlockerAttempts > 0 && strings.TrimSpace(payload.BlockerClass) != "" && !payload.BlockerPreDelivery
	payload.ExecProviderFallback = config.RemoteExecProviderE2B
	payload.ExecProvider, payload.ExecRouterPrefer, payload.ExecProviderDefaulted = "", "", false
	payload.RemoteCapWaitSince = ""
	payload.BlockerClass = string(blockerClassRemoteProviderLost)
	payload.BlockerAttempts++
	payload.BlockerRetryAt = time.Now().UTC().Format(time.RFC3339Nano)
	payload.BlockerSuggestedAction = ""
	payload.BlockerPreDelivery = preDelivery && !delivered
	encoded, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}
	message := fmt.Sprintf("%s%d; %s on %s (%s); requeued once on %s: %s",
		remoteReviewProviderFallbackMarker, job.LifecycleGeneration+1, blockerClassRemoteProviderLost, lost,
		reason, config.RemoteExecProviderE2B, firstLineTrimmed(detail))
	moved, err := w.Store.TransitionJobStatePayloadWithEventAtGeneration(ctx, job.ID, string(workflow.JobRunning),
		job.LifecycleGeneration, string(workflow.JobQueued), string(encoded),
		db.JobEvent{JobID: job.ID, Kind: remoteReviewProviderFallbackEventKind, Message: message})
	if err != nil || !moved {
		return false, err
	}
	emitDaemonTerminalEvent(ctx, w.eventSink(), w.Store, job.ID, daemonTerminalDeferred, string(workflow.JobQueued), message)
	return true, nil
}

// reviewerLostByProvider reports the backend's loss of a review delivery's own
// agent process, if that is what failed it. Two positive markers decide it,
// never the shape of the error chain or its text: the backend marks a loss of
// the command it was asked to run (execbackend.CommandLostError), set only
// from that command's own stream and never from a helper such as the output
// replay that follows a reattach (#3141); and the runtime marks the agent
// command's error (runtime.AgentProcessError), so a helper the runtime ran
// before it, such as staging an oversize prompt, does not count even though
// its command was lost too. A delivery the caller cancelled or whose deadline
// or sandbox lifetime ran out is never a loss.
func reviewerLostByProvider(cause error) (*execbackend.CommandLostError, bool) {
	var delivery workflow.DeliveryError
	var lifetime *execbackend.SandboxLifetimeExceededError
	if !errors.As(cause, &delivery) || errors.As(cause, &lifetime) ||
		errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return nil, false
	}
	var agentProcess *runtime.AgentProcessError
	var commandLost *execbackend.CommandLostError
	if !errors.As(cause, &agentProcess) || !errors.As(agentProcess.Err, &commandLost) {
		return nil, false
	}
	return commandLost, true
}

// withProviderFallback is the route a review that fell back to E2B (#3132)
// runs under: the repository's route with E2B in place of its provider and
// no router preference, which is AnySandbox's alone. The template and upload
// policy stay, so the review keeps its toolchain image and source boundary.
// Only a route that is still AnySandbox or E2B is overlaid. A route an
// operator moved to another provider since is returned as is, so the review
// follows it, or is refused for re-dispatch if it was pinned.
func (r reviewChecksRoute) withProviderFallback(payload workflow.JobPayload) reviewChecksRoute {
	if payload.ExecProviderFallback != config.RemoteExecProviderE2B {
		return r
	}
	if r.Provider != config.RemoteExecProviderAnySandbox && r.Provider != config.RemoteExecProviderE2B {
		return r
	}
	r.Provider, r.RouterPrefer = config.RemoteExecProviderE2B, ""
	return r
}

// reviewChecksRouteForPayload is the checks route a queued review runs under:
// its repository's route, with the E2B fallback applied. The dispatch scan and
// the worker both resolve routes here, so they cannot disagree.
func reviewChecksRouteForPayload(reviewConfig config.ReviewConfig, payload workflow.JobPayload) (reviewChecksRoute, bool, error) {
	route, enabled, err := reviewChecksRouteFrom(reviewConfig, strings.TrimSpace(payload.Repo))
	return route.withProviderFallback(payload), enabled, err
}
