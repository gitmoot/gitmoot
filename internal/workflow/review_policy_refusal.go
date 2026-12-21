package workflow

import (
	"fmt"
	"strings"
)

// ReviewPolicyRefusal is a review that a provider's content policy refused
// with no verdict (#3253). It is deliberately not an availability failure:
// retrying the same model gets the same refusal, so the requester decides
// whether to re-request on another model, and Rerequest is the supported
// command for that.
type ReviewPolicyRefusal struct {
	// Provider and Code name the refusal ("openai-codex", "cyber_policy").
	Provider string `json:"provider"`
	Code     string `json:"code"`
	// Model is the model the provider refused.
	Model string `json:"model"`
	// Stopped is true when the repository's policy_refusal (a "stop", or a
	// value that could not be read) kept the review from falling back; false
	// means no usable pool model was left.
	Stopped bool `json:"stopped,omitempty"`
	// Rerequest is the supported re-request command at the same head.
	Rerequest string `json:"rerequest"`
	// Summary is the one-line human account every surface shows; it is stored
	// so a reader outside this package (the awaited-fact wake) shows the same.
	Summary string `json:"summary"`
}

// ReviewPolicyRefusalLabel is the state name every surface shows for a
// ReviewPolicyRefusal.
const ReviewPolicyRefusalLabel = "policy refusal, no verdict"

// NewReviewPolicyRefusal builds the record with its Summary. stopped says the
// repository's policy kept the review from switching model; why says why the
// review did not fall back, and empty means no usable pool model was left.
func NewReviewPolicyRefusal(provider, code, model string, stopped bool, why, rerequest string) ReviewPolicyRefusal {
	if why == "" {
		why = "no review model of the pool was left to fall back to"
	}
	return ReviewPolicyRefusal{
		Provider: provider, Code: code, Model: model, Stopped: stopped, Rerequest: rerequest,
		// The command comes first so a wake cut to its byte budget keeps it.
		Summary: fmt.Sprintf("%s; re-request deliberately with: %s (%s %s refusal on %s; %s)",
			ReviewPolicyRefusalLabel, rerequest, provider, code, model, why),
	}
}

// ReviewRefusalFallbackNote is the line recorded for one model switch caused
// by a content refusal.
func ReviewRefusalFallbackNote(provider, code, from, to string) string {
	return fmt.Sprintf("model fallback after %s %s refusal: %s -> %s", provider, code, from, to)
}

// ModelProvider is the provider part of a provider-qualified model name, or
// "provider" when the model names none.
func ModelProvider(model string) string {
	provider, _, qualified := strings.Cut(strings.TrimSpace(model), "/")
	if !qualified || provider == "" {
		return "provider"
	}
	return provider
}
