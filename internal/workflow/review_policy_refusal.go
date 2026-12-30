package workflow

import (
	"fmt"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
)

// ReviewPolicyRefusal is a review that a provider's content policy refused
// with no verdict (#3253). It is not an availability failure.
type ReviewPolicyRefusal struct {
	// Provider and Code name the refusal ("openai-codex", "cyber_policy").
	Provider string `json:"provider"`
	Code     string `json:"code"`
	// Model is the model the provider refused.
	Model string `json:"model"`
	// Stopped is true when the repository's policy_refusal (a "stop", or a
	// value that could not be read) kept the review from falling back; false
	// means no usable pool model was left.
	Stopped bool   `json:"stopped,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

const ReviewPolicyRefusalLabel = db.ReviewPolicyRefusalLabel

// Notice renders old records without repeating commands in their former summary.
func (r ReviewPolicyRefusal) Notice(payload *JobPayload, jobID string) string {
	key, err := db.ReviewVerdictSubjectKey(payload.Repo, payload.PullRequest, payload.HeadSHA)
	if err != nil {
		key = "review identity unavailable"
	}
	detail := fmt.Sprintf("%s %s refusal on %s", r.Provider, r.Code, r.Model)
	if r.Reason != "" {
		detail += "; " + r.Reason
	}
	return db.ReviewPolicyRefusalNotice(key, jobID) + " " + detail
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
