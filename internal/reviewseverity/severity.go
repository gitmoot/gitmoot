package reviewseverity

const (
	P0 = "P0"
	P1 = "P1"
	P2 = "P2"
	P3 = "P3"

	// DefaultBlocking preserves the historical behavior: every canonical
	// changes-requested review remains blocking unless an operator raises the
	// repository threshold.
	DefaultBlocking = P3
)

// Values is ordered from most to least severe.
var Values = []string{P0, P1, P2, P3}

// Valid reports whether value is a canonical review severity.
func Valid(value string) bool {
	_, ok := Rank(value)
	return ok
}

// FoldReason says why a changes-requested verdict that VerdictBlocks reports as
// non-blocking reads as approved (#2925): every surface that shows the folded
// decision names the fold, so it is never mistaken for a raw approval. capped
// says a review-round stage stamped the verdict, stopRound which one (the stop
// round, else the round cap), and cappedSeverity what still blocks after it.
func FoldReason(severity string, capped, stopRound bool, cappedSeverity, threshold string) string {
	if !capped {
		if severity == "" {
			severity = "unrated"
		}
		return severity + " is below the blocking severity " + threshold
	}
	stage := "round cap"
	if stopRound {
		stage = "stop round"
	}
	if cappedSeverity == "" {
		return stage + " left no finding blocking"
	}
	return stage + " left only " + cappedSeverity + ", below the blocking severity " + threshold
}

// Rank returns the severity order, where a smaller rank is more severe.
func Rank(value string) (int, bool) {
	switch value {
	case P0:
		return 0, true
	case P1:
		return 1, true
	case P2:
		return 2, true
	case P3:
		return 3, true
	default:
		return 0, false
	}
}

// Blocks reports whether severity meets the configured blocking threshold.
// Unknown inputs fail closed so legacy or malformed verdicts cannot become
// approvals merely because a threshold is configured.
func Blocks(severity, threshold string) bool {
	severityRank, severityOK := Rank(severity)
	thresholdRank, thresholdOK := Rank(threshold)
	if !severityOK || !thresholdOK {
		return true
	}
	return severityRank <= thresholdRank
}

// VerdictBlocks reports whether a changes-requested verdict blocks under
// threshold. capped is true when the review round cap (#2799) stamped the
// verdict: its findings were split into those that still block and those
// deferred to follow-up issues, and cappedSeverity is the highest severity among
// the ones that still block, empty when none does. Without a cap the verdict's
// own severity decides, exactly as Blocks does.
func VerdictBlocks(severity string, capped bool, cappedSeverity, threshold string) bool {
	if !capped {
		return Blocks(severity, threshold)
	}
	if cappedSeverity == "" {
		return false
	}
	return Blocks(cappedSeverity, threshold)
}
