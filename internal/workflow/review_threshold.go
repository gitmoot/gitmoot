package workflow

import (
	"strings"

	"github.com/gitmoot/gitmoot/internal/reviewseverity"
)

// ReviewApprovedWithNotesEventKind records the durable effective outcome for a
// raw changes-requested review whose severity is below repository policy.
const ReviewApprovedWithNotesEventKind = "review_approved_with_notes"

// reviewBlockingSeverity resolves the repository policy while preserving the
// historical fail-closed behavior for engines that are not wired from config.
// findingsAdvisory resolves the #1969 declaration, defaulting to FALSE so a
// missing resolver can never relax the obligation gate.
func (e Engine) findingsAdvisory(repo string) bool {
	if e.FindingsAdvisory == nil {
		return false
	}
	return e.FindingsAdvisory(repo)
}

func (e Engine) reviewBlockingSeverity(repo string) string {
	if e.ReviewBlockingSeverity == nil {
		return reviewseverity.DefaultBlocking
	}
	severity := strings.ToUpper(strings.TrimSpace(e.ReviewBlockingSeverity(repo)))
	if !reviewseverity.Valid(severity) {
		return reviewseverity.DefaultBlocking
	}
	return severity
}

// effectiveReviewDecision converts only a sub-threshold changes-requested
// result into an engine-level approval. The stored AgentResult remains unchanged
// so its summary and findings remain available to comment/rendering surfaces.
// A verdict the review round cap stamped (#2799) is judged by the findings that
// still block, not by its own severity.
func effectiveReviewDecision(result *AgentResult, blockingSeverity string) string {
	if result == nil {
		return ""
	}
	decision := strings.TrimSpace(result.Decision)
	if decision == "changes_requested" && !reviewseverity.VerdictBlocks(result.Severity, result.RoundCap != nil,
		roundCapSeverity(result.RoundCap), normalizedReviewBlockingSeverity(blockingSeverity)) {
		return "approved"
	}
	return decision
}

// reviewDecisionLabel is how a notification announces a verdict: the recorded
// decision, except that a changes_requested the engine folded to an approval
// reads "approved (folded from changes_requested: <reason>)", as the awaited
// fact does (#2925). A bare changes_requested for a verdict the gate already
// passed sent seats into fix rounds nobody needed (#3084); a bare approved
// would hide the reviewer's word (#1945). The label names both.
func reviewDecisionLabel(result *AgentResult, blockingSeverity string) string {
	if result == nil {
		return ""
	}
	decision := strings.TrimSpace(result.Decision)
	if decision != "changes_requested" || effectiveReviewDecision(result, blockingSeverity) != "approved" {
		return decision
	}
	capped := result.RoundCap != nil
	stopRound := capped && result.RoundCap.Stop > 0
	return "approved (folded from changes_requested: " + reviewseverity.FoldReason(
		strings.ToUpper(strings.TrimSpace(result.Severity)), capped, stopRound,
		strings.ToUpper(strings.TrimSpace(roundCapSeverity(result.RoundCap))),
		normalizedReviewBlockingSeverity(blockingSeverity)) + ")"
}

func roundCapSeverity(stamp *ReviewRoundCap) string {
	if stamp == nil {
		return ""
	}
	return stamp.Severity
}

// EffectiveReviewDecision is effectiveReviewDecision for readers outside the
// engine that classify a stored verdict, such as the stalled-PR sweep: the raw
// decision stays for history, and this is what the merge gate acts on.
func EffectiveReviewDecision(result *AgentResult, blockingSeverity string) string {
	return effectiveReviewDecision(result, blockingSeverity)
}

// HistoricalFanOutDecision replaces the decision of a stored #1685 coordinator
// announcement when unmarshalPayload decodes it. It is not a verdict, so every
// decision reader treats the row as an abstention.
const HistoricalFanOutDecision = "fan-out"

// recordsApprovedWithNotes reports whether a stored review earns the durable
// ReviewApprovedWithNotesEventKind outcome: a raw changes_requested verdict
// folded to approved by repository severity policy, for the WHOLE head. A part
// of a split review (#2372) never approves the head, and proof/project.go turns
// this event into a review.approved claim, so a folded part verdict must not
// carry it (#2373).
func recordsApprovedWithNotes(payload JobPayload, blockingSeverity string) bool {
	return payload.Result != nil && payload.Result.Decision == "changes_requested" &&
		reviewPartOf(payload) == "" &&
		effectiveReviewDecision(payload.Result, blockingSeverity) == "approved"
}

func normalizedReviewBlockingSeverity(value string) string {
	severity := strings.ToUpper(strings.TrimSpace(value))
	if !reviewseverity.Valid(severity) {
		return reviewseverity.DefaultBlocking
	}
	return severity
}
