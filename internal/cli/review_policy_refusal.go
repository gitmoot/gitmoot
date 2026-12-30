package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// reviewPolicyRefusedEventKind is recorded when a review ends on a provider
// content refusal with no verdict (#3253).
const reviewPolicyRefusedEventKind = "review_policy_refused"

// reviewPolicyRefusalStopReason says why a repository's policy_refusal keeps
// a refused review from switching model, or "" when it falls back.
func reviewPolicyRefusalStopReason(policy string, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("the review did not switch model because %v (an unreadable policy_refusal stops)", err)
	case policy == config.ReviewPolicyRefusalStop:
		return `the repository sets policy_refusal = "stop", so the review did not switch model`
	default:
		return ""
	}
}

// refusalCode is the provider's refusal code in a model_refused detail, such
// as "cyber_policy"; "content" when the text names none.
func refusalCode(detail string) string {
	if code := providerTerminalCode(detail); code != "" {
		return code
	}
	return "content"
}

// recordReviewPolicyRefusal marks a running review that a provider refused,
// with no model left to fall back to or a repository that stops on refusals,
// as a policy refusal with no verdict (#3253). The terminal path then fails
// the job as usual, and every surface reads the mark instead of reporting an
// availability failure. It writes only while the job is still the same
// running generation, so it never marks a run another worker took over.
func (w jobWorker) recordReviewPolicyRefusal(ctx context.Context, latest db.Job, payload workflow.JobPayload, model string, classification blockerClassification, stopped bool, why string) error {
	// Only a pull-request review has a verdict to withhold.
	if latest.Type != "review" || strings.TrimSpace(payload.Repo) == "" || payload.PullRequest <= 0 || strings.TrimSpace(payload.HeadSHA) == "" {
		return nil
	}
	refusal := workflow.ReviewPolicyRefusal{
		Provider: workflow.ModelProvider(model), Code: refusalCode(classification.Detail),
		Model: model, Stopped: stopped, Reason: why,
	}
	refusal.Summary = refusal.Notice(&payload, latest.ID)
	gen := latest.LifecycleGeneration
	_, err := w.Store.ModifyJobPayload(ctx, latest.ID, db.ModifyJobPayloadOptions{AtGeneration: &gen, RequireState: string(workflow.JobRunning)},
		func(current db.Job) (string, bool, error) {
			p, decodeErr := workflow.DecodeJobPayload(current)
			if decodeErr != nil {
				return "", false, decodeErr
			}
			p.ReviewPolicyRefusal = &refusal
			encoded, encodeErr := json.Marshal(p)
			if encodeErr != nil {
				return "", false, encodeErr
			}
			return string(encoded), true, nil
		})
	if err != nil {
		return err
	}
	return w.Store.AddJobEvent(ctx, db.JobEvent{JobID: latest.ID, Kind: reviewPolicyRefusedEventKind, Message: refusal.Summary})
}
