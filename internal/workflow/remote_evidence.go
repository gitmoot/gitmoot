package workflow

import (
	"path"
	"regexp"
	"strings"
)

// RemoteChecksEvidenceClampedEvent records that a remote review's declared
// executed evidence was recorded as static_only (#2316).
const RemoteChecksEvidenceClampedEvent = "remote_checks_evidence_clamped"

// missingToolchain matches a tests_run entry reporting that a check could not
// start because its tool is absent from the sandbox: the shell's and Go's
// lookup failures, exit status 127, or the toolchain named as unavailable.
var missingToolchain = regexp.MustCompile(`(?i)\bcommand not found\b|\bexecutable file not found\b|\bnot found in \$?path\b` +
	`|\btoolchain\b.{0,40}\b(?:unavailable|missing|absent|not installed|not available)\b` +
	`|\b(?:no|missing|unavailable|absent)\b.{0,20}\btoolchain\b|\bnot installed\b` +
	`|\b(?:exit(?: code| status)?|rc|status)\s*[=:]?\s*127\b`)

// CIVerifiedEntryPrefix starts a tests_run entry for a check the review
// environment cannot run that the reviewer verified in green exact-head CI
// instead (#2520). The check did not run in the review environment.
const CIVerifiedEntryPrefix = "CI-verified:"

// IsCIVerifiedEntry reports whether a tests_run entry is a CI-verified record.
func IsCIVerifiedEntry(entry string) bool {
	return strings.HasPrefix(strings.TrimSpace(entry), CIVerifiedEntryPrefix)
}

// ApplyRemoteChecksEvidenceCeiling records a remote review's declared
// executed evidence as static_only when its own tests_run says the checks did
// not run (#2316): an entry reports a missing toolchain, or no entry names
// something that ran. A review sent to a remote sandbox for its toolchain
// that then lacked it is a static review, and the merge gate and findings
// ledger must not read it as executed. It only moves evidence downward and
// returns the reason it did.
//
// CI-verified entries (#2520) never count as something the review ran, well
// formed or not, and when a result has any, changes_made prose cannot stand in
// for a local run either: only its other tests_run entries can. The
// missing-toolchain test reads every entry, CI-verified ones included: the
// instruction puts why a check cannot run here in checks_blocked, so an entry
// reporting a toolchain failure is reporting a local run that failed. Neither
// part depends on how a CI record is worded.
func ApplyRemoteChecksEvidenceCeiling(result *AgentResult) (string, bool) {
	if result == nil || strings.TrimSpace(result.Evidence) != EvidenceExecuted {
		return "", false
	}
	reason := ""
	for i, entry := range result.TestsRun {
		if missingToolchain.MatchString(entry) && !recoveredByLaterCheck(entry, result.TestsRun[i+1:]) {
			reason = "tests_run reports a missing toolchain: " + strings.TrimSpace(entry)
			break
		}
	}
	local := *result
	local.TestsRun = make([]string, 0, len(result.TestsRun))
	for _, entry := range result.TestsRun {
		if !IsCIVerifiedEntry(entry) {
			local.TestsRun = append(local.TestsRun, entry)
		}
	}
	if len(local.TestsRun) != len(result.TestsRun) {
		local.ChangesMade = nil
	}
	if reason == "" && !reviewNamesSomethingItRan(local) {
		reason = "tests_run names no check that ran"
	}
	if reason == "" {
		return "", false
	}
	result.Evidence = EvidenceStaticOnly
	// The producer declared a value; it was overruled, not defaulted.
	result.EvidenceDeclared = true
	// Static evidence can reopen findings the executed claim had answered, so
	// a verdict intake lowered is restored if a P0 or P1 is open again.
	restoreVerdictSeverity(result)
	return reason, true
}

// elsewhereWords say that a check did not run here, or credit CI with it.
const elsewhereWords = `cannot|unavailable|would|requires?|CI`

// ciDescribingWords may stand between "in" and "CI" in a credit to CI. The list
// is closed: any other word, such as "and", can belong to a run here.
const ciDescribingWords = `the|a|its|your|exact[- ]head|host-fetched|remote|(?:github-)?hosted|required|supplied|external|green|passing|github|actions`

const ciCredit = `(?:in|by|on)\s+(?:(?:` + ciDescribingWords + `)\s+)*CI`

var (
	outcomeSuccess = regexp.MustCompile(`(?i)\b(?:ok|pass(?:ed|ing)?|succeed(?:ed)?|success(?:ful(?:ly)?)?|clean)\b|\b(?:exit(?: code| status)?|rc|status)\s*[=:]?\s*0\b`)
	outcomeFailure = regexp.MustCompile(`(?i)\bfail(?:ed|ing|ure|s)?\b|\berror(?:s)?\b|\bpanic\b|\btimed?\s*out\b|\b(?:exit(?: code| status)?|rc|status)\s*[=:]?\s*[1-9]\d*\b`)
	zeroFailCount  = regexp.MustCompile(`(?i)\b(?:0|no)\s+(?:fail(?:ed|ures?|s)?|errors?|warnings?|diffs?|issues?)\b`)
	// outcomeElsewhere is an outcome whose success word is not about a run here:
	// the check was skipped or could not run, or CI is credited.
	outcomeElsewhere = regexp.MustCompile(`(?i)^\W*skipped\b|\b(?:` + elsewhereWords + `)\b`)
	// outcomeOpensElsewhere is an outcome that opens with such words, or with
	// one word credited to CI ("passed in CI", "passed in exact-head CI"). Only
	// words that describe CI may stand before it: "passed on linux and in CI"
	// ran here too. The credit must be in the clause of that word, or be all
	// that follows it: "passed; in CI" is a credit, "ok. On hosted CI it also
	// passed" ran here. Unlike in executionClauses a colon ends no clause here,
	// so "passed: in CI" stays a credit.
	outcomeOpensElsewhere = regexp.MustCompile(`(?i)^\W*(?:(?:skipped|` + elsewhereWords + `)\b|\w+[^\w.;!?\n]+` + ciCredit + `\b|\w+\W+` + ciCredit + `\W*$)`)
)

// recoveredByLaterCheck reports whether a missing-toolchain entry is followed
// by a later local entry in tests_run that successfully executed the exact
// same check (#2465). Anything unclear — missing command signature, different
// check, CI-verified record, missing or failing outcome — stays unrecovered.
func recoveredByLaterCheck(failedEntry string, laterEntries []string) bool {
	if IsCIVerifiedEntry(failedEntry) {
		return false
	}
	failedCmd, _, ok := parseCheckEntry(failedEntry)
	if !ok {
		return false
	}
	for _, later := range laterEntries {
		if IsCIVerifiedEntry(later) || missingToolchain.MatchString(later) || !entryClaimsExecution(later) {
			continue
		}
		laterCmd, outcome, ok := parseCheckEntry(later)
		if !ok || laterCmd != failedCmd {
			continue
		}
		if outcomeReportsSuccess(outcome) {
			return true
		}
	}
	return false
}

// parseCheckEntry splits a tests_run entry into a normalized command signature
// (executable basename plus arguments, skipping PATH=... prefixes) and its
// outcome text. Entries without a clear command-to-outcome boundary or whose
// command portion itself contains a missing-toolchain message return ok=false.
func parseCheckEntry(entry string) (cmdSig, outcome string, ok bool) {
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" {
		return "", "", false
	}
	cmdPart, outcomePart, found := splitCheckCommandAndOutcome(trimmed)
	if !found || missingToolchain.MatchString(cmdPart) {
		return "", "", false
	}
	cmdPart = strings.TrimSpace(strings.Trim(cmdPart, "`"))
	fields := strings.Fields(cmdPart)
	// Drop leading PATH=... overrides so "PATH=/usr/local/go/bin:$PATH go test ..."
	// matches "go test ..."; keep other env vars as part of the check identity.
	for len(fields) > 0 && strings.HasPrefix(fields[0], "PATH=") {
		fields = fields[1:]
	}
	// Find the executable token (first token without '=').
	exeIdx := -1
	for i, f := range fields {
		if !strings.Contains(f, "=") {
			exeIdx = i
			break
		}
	}
	// Require an executable plus at least one argument/subcommand so bare words
	// or prose cannot match as a check identity.
	if exeIdx < 0 || exeIdx+1 >= len(fields) {
		return "", "", false
	}
	exe := strings.Trim(fields[exeIdx], "`\"'")
	if exe == "" || strings.ContainsAny(exe, ":;()[]{}<>") {
		return "", "", false
	}
	fields[exeIdx] = path.Base(exe)
	return strings.Join(fields, " "), outcomePart, true
}

// splitCheckCommandAndOutcome cuts at the entry's only arrow. An entry without
// one, or with several, has no clear boundary: a "; ", a ":", a " (" or another
// arrow can be part of the command, and cutting there would make different
// commands look the same.
func splitCheckCommandAndOutcome(entry string) (cmd, outcome string, found bool) {
	for _, sep := range []string{" -> ", " => ", " — "} {
		before, after, cut := strings.Cut(entry, sep)
		if !cut {
			continue
		}
		if found || strings.Contains(after, sep) {
			return "", "", false
		}
		cmd, outcome, found = strings.TrimSpace(before), strings.TrimSpace(after), true
	}
	return cmd, outcome, found
}

func outcomeReportsSuccess(outcome string) bool {
	if strings.TrimSpace(outcome) == "" {
		return false
	}
	cleaned := zeroFailCount.ReplaceAllString(outcome, "")
	if outcomeFailure.MatchString(cleaned) {
		return false
	}
	return outcomeSuccess.MatchString(cleaned) || cleaned != outcome
}

// RanACheck reports whether a review's tests_run names at least one check that
// ran in the review's own environment. It is what makes an approval count
// (#1247): an entry that says the check did not run, that its tool was missing,
// or that CI ran it instead is not one.
//
// An entry in the contract's "<command> -> <outcome>" form counts by its
// successful outcome, because a command such as "cargo test" names no path.
//
// It asks per entry instead of reading Evidence, because the evidence mode
// describes the whole review: one missing tool records a review as static_only
// even when its other checks ran and passed.
func RanACheck(result AgentResult) bool {
	for _, entry := range result.TestsRun {
		if IsCIVerifiedEntry(entry) || missingToolchain.MatchString(entry) {
			continue
		}
		_, outcome, ok := parseCheckEntry(entry)
		// Its first words say what happened to the check itself: "skipped;
		// passed in CI" did not run here, "ok; -race unavailable" did.
		if ok && outcomeOpensElsewhere.MatchString(outcome) {
			continue
		}
		if entryClaimsExecution(entry) {
			return true
		}
		// Without a path or target the outcome is the only evidence, so no
		// clause of it may credit another place.
		if !ok || !outcomeReportsSuccess(outcome) || outcomeElsewhere.MatchString(outcome) {
			continue
		}
		text := normalizedEvidenceEntry(entry)
		if !clauseDeniesExecution(text, textSpan{0, len(text)}, neverFlagValues(text)) {
			return true
		}
	}
	return false
}
