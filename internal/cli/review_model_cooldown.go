package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// reviewModelCooldownSkipEventKind records a review that started on a later
// pool model because the one it was queued on is cooling down (#3013).
const reviewModelCooldownSkipEventKind = "review_model_cooldown_skip"

// recordReviewModelQuotaCooldown cools model down for the whole review pool
// when a routed review on it failed on runtime_quota (#3013), until the reset
// the classifier read (its default hold when the provider named none). It
// returns the predicate of models cooling down now, for the fallback to pass
// over, or nil for a job with no pool. Best effort: a store failure is logged
// and the fallback proceeds as before.
func (w jobWorker) recordReviewModelQuotaCooldown(ctx context.Context, jobID, model string, payload workflow.JobPayload, classification blockerClassification) func(string) bool {
	if len(payload.ReviewModelPool) == 0 {
		return nil
	}
	now := time.Now().UTC()
	model = strings.TrimSpace(model)
	if classification.Class == blockerClassRuntimeQuota && model != "" && classification.RetryAt.After(now) {
		if err := w.Store.SetReviewModelCooldown(ctx, model, classification.RetryAt, classification.Detail, jobID, now); err != nil {
			slog.Warn("review model cooldown not recorded", "model", model, "job", jobID, "error", err)
		} else {
			slog.Info("review model cooling down", "model", model, "until", classification.RetryAt.UTC().Format(time.RFC3339), "job", jobID)
		}
	}
	return w.reviewModelCooled(ctx, now)
}

// reviewModelCooled reads the cooldowns active at now; nil when none can be read.
func (w jobWorker) reviewModelCooled(ctx context.Context, now time.Time) func(string) bool {
	cooldowns, err := w.Store.ActiveReviewModelCooldowns(ctx, now)
	if err != nil {
		slog.Warn("review model cooldowns unreadable", "error", err)
		return nil
	}
	if len(cooldowns) == 0 {
		return nil
	}
	return func(model string) bool {
		_, cooling := cooldowns[strings.TrimSpace(model)]
		return cooling
	}
}

// applyReviewModelCooldown moves a queued routed review off a pool model that
// is cooling down, before it spends an attempt there (#3013). It takes the
// first later pool entry that is not cooling down and that this job's backend
// can use, the same order a fallback would walk. Only a review whose runtime
// a fallback would keep moves (omp, or shell where the model names nothing):
// switching runtimes is the fallback's decision, not this one's. With no such
// entry the review runs as queued.
//
// owned is false when the job left the queued state before the move was
// written; run returns.
func (w jobWorker) applyReviewModelCooldown(ctx context.Context, job db.Job, payload workflow.JobPayload) (db.Job, workflow.JobPayload, bool, error) {
	if !strings.EqualFold(strings.TrimSpace(job.Type), "review") || len(payload.ReviewModelPool) == 0 {
		return job, payload, true, nil
	}
	current := strings.TrimSpace(payload.Model)
	index := slices.Index(payload.ReviewModelPool, current)
	if index < 0 {
		return job, payload, true, nil
	}
	cooled := w.reviewModelCooled(ctx, time.Now().UTC())
	if cooled == nil || !cooled(current) {
		return job, payload, true, nil
	}
	agent, ok := selectedJobRuntimeAgent(ctx, w.Store, job, payload)
	if !ok {
		return job, payload, true, nil
	}
	if effective := strings.TrimSpace(agent.Runtime); effective != runtime.OmpRuntime && effective != runtime.ShellRuntime {
		return job, payload, true, nil
	}
	usable := w.reviewFallbackModelFilter(job, payload)
	next := ""
	for _, model := range payload.ReviewModelPool[index+1:] {
		if cooled(model) || (usable != nil && !usable(model)) {
			continue
		}
		next = model
		break
	}
	if next == "" {
		return job, payload, true, nil
	}
	payload.Model = next
	encoded, err := json.Marshal(payload)
	if err != nil {
		return job, payload, true, err
	}
	moved, err := w.Store.RerouteQueuedJobPayload(ctx, job.ID, string(encoded), job.LifecycleGeneration, db.JobEvent{
		JobID: job.ID, Kind: reviewModelCooldownSkipEventKind,
		Message: fmt.Sprintf("review model %s is cooling down after runtime_quota; starting on %s", current, next),
	})
	if err != nil {
		return job, payload, true, fmt.Errorf("persist cooldown model move of review %s: %w", job.ID, err)
	}
	if !moved {
		writeLine(w.Stdout, "job %s: no longer queued at lifecycle_generation=%d; cooldown model move not applied", job.ID, job.LifecycleGeneration)
		return job, payload, false, nil
	}
	job.Payload = string(encoded)
	return job, payload, true, nil
}
