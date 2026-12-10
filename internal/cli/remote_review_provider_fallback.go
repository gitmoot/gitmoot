package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// remoteReviewProviderFallbackEventKind records an AnySandbox review requeued
// once on E2B because AnySandbox lost a run that had produced no result
// (#3132). Its message names the lifecycle generation the requeue creates, the
// marker remoteReviewRetryAdmission reads to grant that generation its cloud
// attempt.
const remoteReviewProviderFallbackEventKind = "remote_review_provider_fallback"

// blockerClassRemoteProviderLost is the blocker class the requeue stamps, so
// the retried prompt carries the operational-retry notice: the previous
// attempt may have run commands before the provider lost it.
const blockerClassRemoteProviderLost blockerClass = "remote_provider_lost"

// remoteProviderLostMessage reports whether a delivery failure is AnySandbox
// losing the command rather than the review failing. Every signature was
// measured on failed reviews in the 24h Lizard trial (2026-12-09/10, gitmoot
// #3132):
//
//   - a dropped envd stream: "read envd Start stream: stream error: stream ID
//     69; INTERNAL_ERROR; received from peer", or "read envd Start stream:
//     http2: server sent GOAWAY and closed the connection; ...";
//   - a sandbox the router reported dead: "lizard: unavailable: terminated" and
//     "lizard: unavailable: detached status check in <sandbox> returned
//     unexpected output";
//   - a reattach the provider cannot serve: "envd Connect terminal error:
//     {"error":{"code":"unimplemented","message":"process.Process/Connect is
//     not supported by AnySandbox"}}". Lizard does not implement Connect, so
//     the #3047 reattach can never recover a dropped stream there.
func remoteProviderLostMessage(text string) bool {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "read envd ") &&
		(strings.Contains(lower, "internal_error") || strings.Contains(lower, "server sent goaway")):
		return true
	case strings.Contains(lower, "lizard: unavailable"):
		return true
	case strings.Contains(lower, "envd connect terminal error") && strings.Contains(lower, `"code":"unimplemented"`):
		return true
	}
	return false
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
	var delivery workflow.DeliveryError
	var lifetime *execbackend.SandboxLifetimeExceededError
	if !errors.As(cause, &delivery) || errors.As(cause, &lifetime) ||
		errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return false, nil
	}
	text := cause.Error()
	// A deadline that reached the error only as text (a stream read the run's
	// own deadline cut) is the review's timeout, not a provider loss.
	if !remoteProviderLostMessage(text) || strings.Contains(strings.ToLower(text), "deadline exceeded") {
		return false, nil
	}
	lost := payload.ExecProvider
	if payload.ExecRouterPrefer != "" {
		lost += " (router_prefer=" + payload.ExecRouterPrefer + ")"
	}
	payload.ExecProviderFallback = config.RemoteExecProviderE2B
	payload.ExecProvider, payload.ExecRouterPrefer, payload.ExecProviderDefaulted = "", "", false
	payload.BlockerClass = string(blockerClassRemoteProviderLost)
	payload.BlockerAttempts++
	payload.BlockerRetryAt = time.Now().UTC().Format(time.RFC3339Nano)
	payload.BlockerSuggestedAction = ""
	// The prompt was delivered and may have run commands, so the retry
	// carries the reconciliation notice.
	payload.BlockerPreDelivery = false
	encoded, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}
	// The running -> queued transition bumps lifecycle_generation by exactly
	// one; the marker names the generation it creates, as the model fallback
	// does, and one CAS writes payload, event and transition together.
	message := fmt.Sprintf("%s on %s; requeued once on %s lifecycle_generation=%d: %s",
		blockerClassRemoteProviderLost, lost, config.RemoteExecProviderE2B, job.LifecycleGeneration+1, firstLineTrimmed(text))
	moved, err := w.Store.TransitionJobStatePayloadWithEventAtGeneration(ctx, job.ID, string(workflow.JobRunning),
		job.LifecycleGeneration, string(workflow.JobQueued), string(encoded),
		db.JobEvent{JobID: job.ID, Kind: remoteReviewProviderFallbackEventKind, Message: message})
	if err != nil || !moved {
		return false, err
	}
	emitDaemonTerminalEvent(ctx, w.eventSink(), w.Store, job.ID, daemonTerminalDeferred, string(workflow.JobQueued), message)
	return true, nil
}

// withProviderFallback is the route a review that fell back to E2B (#3132)
// runs under: the repository's route with E2B in place of its provider and
// no router preference, which is AnySandbox's alone. The template and upload
// policy stay, so the review keeps its toolchain image and source boundary.
func (r reviewChecksRoute) withProviderFallback(payload workflow.JobPayload) reviewChecksRoute {
	if payload.ExecProviderFallback != config.RemoteExecProviderE2B {
		return r
	}
	r.Provider, r.provider, r.RouterPrefer = config.RemoteExecProviderE2B, "", ""
	return r
}
