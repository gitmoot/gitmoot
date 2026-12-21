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
func (w jobWorker) recordReviewPolicyRefusal(ctx context.Context, latest db.Job, payload workflow.JobPayload, model string, classification blockerClassification, stopped bool, why string, usable func(string) bool) error {
	// Only a pull-request review has a verdict to withhold and a re-request
	// to offer; any other job keeps the plain failure.
	if latest.Type != "review" || strings.TrimSpace(payload.Repo) == "" || payload.PullRequest <= 0 || strings.TrimSpace(payload.HeadSHA) == "" {
		return nil
	}
	tried := map[string]bool{model: true}
	attempts, err := loadReviewFallbackAttempts(w.Store, latest.ID)
	if err != nil {
		return err
	}
	for _, attempt := range attempts {
		tried[attempt.Model] = true
	}
	provider := workflow.ModelProvider(model)
	refusal := workflow.NewReviewPolicyRefusal(provider, refusalCode(classification.Detail), model, stopped, why,
		reviewPolicyRefusalRerequest(payload, provider, tried, usable))
	gen := latest.LifecycleGeneration
	_, err = w.Store.ModifyJobPayload(ctx, latest.ID, db.ModifyJobPayloadOptions{AtGeneration: &gen, RequireState: string(workflow.JobRunning)},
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

// reviewPolicyRefusalRerequest is the supported re-request command for a
// refused review: the same pull request, head and purpose, on the first pool
// model of another provider this review never ran on. With none, the model is
// left for the requester to name.
func reviewPolicyRefusalRerequest(payload workflow.JobPayload, refusedProvider string, tried map[string]bool, usable func(string) bool) string {
	model := "<provider/model of another provider>"
	for _, candidate := range payload.ReviewModelPool {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || tried[candidate] || workflow.ModelProvider(candidate) == refusedProvider {
			continue
		}
		if usable != nil && !usable(candidate) {
			continue
		}
		model = candidate
		break
	}
	command := fmt.Sprintf("gitmoot review request --repo %s --pr %d --head-sha %s --model %s",
		payload.Repo, payload.PullRequest, payload.HeadSHA, model)
	if purpose := strings.TrimSpace(payload.ReviewPurpose); purpose != "" && purpose != "code" {
		command += " --purpose " + purpose
	}
	if payload.PostMergeReview {
		command += " --post-merge"
	}
	return command
}
