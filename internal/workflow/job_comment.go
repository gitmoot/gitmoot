package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const maxCommentFieldRunes = 2000
const maxCommentBodyRunes = 60000

type JobResultComment struct {
	AgentName              string
	Runtime                string
	JobID                  string
	JobType                string
	JobState               string
	Payload                JobPayload
	Result                 *AgentResult
	ReviewBlockingSeverity string
	Diagnostic             string
}

func RenderJobResultComment(comment JobResultComment) string {
	var builder strings.Builder
	builder.WriteString("> Reviewer: `")
	builder.WriteString(markdownInline(comment.AgentName))
	builder.WriteString("`\n")
	builder.WriteString("> Runtime: `")
	builder.WriteString(markdownInline(comment.Runtime))
	builder.WriteString("`\n")
	builder.WriteString("> Job: `")
	builder.WriteString(markdownInline(comment.JobID))
	builder.WriteString("`\n")
	// A part of a split review (#2372) decides only that part, never the head, so
	// its posted decision must not read as a whole-head verdict (#2373).
	if part := reviewPartOf(comment.Payload); part != "" {
		builder.WriteString("> Part: `")
		builder.WriteString(markdownInline(part))
		builder.WriteString("` (a part of a split review; it never approves the head)\n")
	}
	builder.WriteString("\n")

	decision := strings.TrimSpace(comment.JobState)
	summary := strings.TrimSpace(comment.Diagnostic)
	if comment.Result != nil {
		decision = strings.TrimSpace(comment.Result.Decision)
		summary = strings.TrimSpace(comment.Result.Summary)
	}
	refusal := comment.Payload.ReviewPolicyRefusal
	if comment.Result == nil && refusal != nil && strings.EqualFold(strings.TrimSpace(comment.JobType), "review") {
		// #3253: a content refusal with no verdict is not an availability
		// failure; say which it is and how to re-request.
		decision = ReviewPolicyRefusalLabel
		summary = refusal.Summary
	}
	if decision == "" {
		decision = "unknown"
	}
	if summary == "" {
		summary = "No summary provided."
	}
	writeScalar(&builder, "Decision", "`"+markdownInline(decision)+"`")
	writeScalar(&builder, "Summary", limitCommentText(summary))
	// #3253: a verdict reached after a content refusal says it came from
	// another model.
	writeList(&builder, "Model Fallbacks", comment.Payload.ReviewRefusalFallbacks)
	if comment.Result != nil && strings.TrimSpace(comment.Result.Severity) != "" {
		writeScalar(&builder, "Severity", "`"+markdownInline(comment.Result.Severity)+"`")
	}
	if comment.Result != nil && strings.EqualFold(strings.TrimSpace(comment.JobType), "review") {
		// comment.Result, not comment.Payload.Result: callers pass the OUTWARD
		// result (delivery-blocked results are redacted).
		effective := effectiveReviewDecision(comment.Result, comment.ReviewBlockingSeverity)
		rawDecision := strings.TrimSpace(comment.Result.Decision)
		if strings.EqualFold(rawDecision, "changes_requested") &&
			strings.EqualFold(strings.TrimSpace(effective), "approved") {
			outcome := "`approved-with-notes`"
			severity := strings.TrimSpace(comment.Result.Severity)
			threshold := normalizedReviewBlockingSeverity(comment.ReviewBlockingSeverity)
			if stamp := comment.Result.RoundCap; stamp != nil {
				// Deferred, not "filed": with GitHub Issues unavailable a deferral
				// can settle against a local receipt only (#3085), so the comment
				// promises no issue; round_cap.issues says where each one went.
				if stamp.Stop > 0 {
					outcome += fmt.Sprintf(" (review round %d reached the stop round %d; %d finding(s) deferred at the stop round)",
						stamp.Round, stamp.Stop, len(stamp.Deferred))
				} else {
					outcome += fmt.Sprintf(" (review round %d reached the round cap %d; %d finding(s) deferred at the round cap)",
						stamp.Round, stamp.Cap, len(stamp.Deferred))
				}
			} else if severity != "" {
				outcome += " (`" + markdownInline(severity) + "` is below repository blocking severity `" +
					markdownInline(threshold) + "`; findings remain posted)"
			}
			writeScalar(&builder, "Review Outcome", outcome)
		}
	}

	if comment.Result != nil {
		writeFindings(&builder, comment.Result.Findings)
		writeList(&builder, "Changes Made", comment.Result.ChangesMade)
		writeList(&builder, "Tests Run", comment.Result.TestsRun)
		writeList(&builder, "Needs", comment.Result.Needs)
	}
	if strings.TrimSpace(comment.Diagnostic) != "" && (comment.Result == nil || strings.TrimSpace(comment.Diagnostic) != strings.TrimSpace(comment.Result.Summary)) {
		writeScalar(&builder, "Diagnostics", limitCommentText(comment.Diagnostic))
	}
	if len(comment.Payload.RawOutputs) > 0 {
		builder.WriteString("\nRaw runtime output was retained in local Gitmoot state and is not posted here.\n")
	}
	return limitCommentBody(builder.String())
}

func writeScalar(builder *strings.Builder, label string, value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	builder.WriteString("**")
	builder.WriteString(label)
	builder.WriteString(":** ")
	builder.WriteString(value)
	builder.WriteString("\n")
}

func writeFindings(builder *strings.Builder, findings []json.RawMessage) {
	if len(findings) == 0 {
		return
	}
	builder.WriteString("\n**Findings**\n")
	for _, finding := range findings {
		writeFinding(builder, finding)
	}
}

// writeFinding renders a single finding. String findings render as a plain
// bullet; object findings render as a bold heading plus an indented key/value
// sub-list; anything unrenderable falls back to a pretty-printed fenced JSON
// block. All emitted text is passed through limitCommentText for redaction and
// truncation.
func writeFinding(builder *strings.Builder, raw json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return
	}

	// String finding -> plain bullet (unchanged behavior).
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if strings.TrimSpace(text) == "" {
			return
		}
		builder.WriteString("- ")
		builder.WriteString(limitCommentText(text))
		builder.WriteByte('\n')
		return
	}

	// Object finding -> heading + indented key/value sub-list.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err == nil && len(obj) > 0 {
		writeFindingObject(builder, obj)
		return
	}

	// Anything else (arrays, scalars, malformed) -> pretty-printed JSON block.
	writeFindingJSONFallback(builder, raw)
}

// findingHeadingKeys are the conventional keys, in priority order, used to
// derive a finding's bold heading. None is mandatory.
var findingHeadingKeys = []string{"title", "approach", "name", "summary", "finding"}

// findingSourceKeys are rendered as markdown links when present.
var findingSourceKeys = map[string]bool{"source_url": true, "url": true, "source": true}

func writeFindingObject(builder *strings.Builder, obj map[string]json.RawMessage) {
	headingKey := ""
	for _, key := range findingHeadingKeys {
		if _, ok := obj[key]; ok {
			if h := scalarFindingValue(obj[key]); strings.TrimSpace(h) != "" {
				headingKey = key
				break
			}
		}
	}

	heading := ""
	if headingKey != "" {
		heading = scalarFindingValue(obj[headingKey])
	}

	// A recommendation/severity-style qualifier shown alongside the heading.
	qualifier := ""
	qualifierKey := ""
	for _, key := range []string{"recommendation", "severity", "status"} {
		if _, ok := obj[key]; ok && key != headingKey {
			if q := scalarFindingValue(obj[key]); strings.TrimSpace(q) != "" {
				qualifier = q
				qualifierKey = key
				break
			}
		}
	}

	builder.WriteString("- ")
	if strings.TrimSpace(heading) != "" {
		builder.WriteString("**")
		builder.WriteString(limitCommentText(heading))
		builder.WriteString("**")
		if strings.TrimSpace(qualifier) != "" {
			builder.WriteString(" (")
			builder.WriteString(limitCommentText(qualifier))
			builder.WriteString(")")
		}
	} else if strings.TrimSpace(qualifier) != "" {
		builder.WriteString("**")
		builder.WriteString(limitCommentText(qualifier))
		builder.WriteString("**")
	} else {
		builder.WriteString("Finding")
	}
	builder.WriteByte('\n')

	for _, key := range sortedFindingKeys(obj) {
		if key == headingKey || key == qualifierKey {
			continue
		}
		writeFindingField(builder, "  ", key, obj[key], 0)
	}
}

// writeFindingField renders a single key/value pair as an indented bullet.
func writeFindingField(builder *strings.Builder, indent, key string, raw json.RawMessage, depth int) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return
	}

	// Nested array -> nested bullet sub-list.
	if len(raw) > 0 && raw[0] == '[' {
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err == nil {
			if len(arr) == 0 {
				return
			}
			builder.WriteString(indent)
			builder.WriteString("- ")
			builder.WriteString(limitCommentText(key))
			builder.WriteString(":\n")
			if depth >= maxFindingDepth {
				builder.WriteString(indent)
				builder.WriteString("  - ")
				builder.WriteString(limitCommentText(compactJSON(raw)))
				builder.WriteByte('\n')
				return
			}
			for _, item := range arr {
				val := scalarFindingValue(item)
				builder.WriteString(indent)
				builder.WriteString("  - ")
				builder.WriteString(limitCommentText(val))
				builder.WriteByte('\n')
			}
			return
		}
	}

	// Nested object -> key: value lines (depth-bounded).
	if len(raw) > 0 && raw[0] == '{' {
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(raw, &nested); err == nil {
			builder.WriteString(indent)
			builder.WriteString("- ")
			builder.WriteString(limitCommentText(key))
			builder.WriteString(":\n")
			if depth >= maxFindingDepth || len(nested) == 0 {
				builder.WriteString(indent)
				builder.WriteString("  - ")
				builder.WriteString(limitCommentText(compactJSON(raw)))
				builder.WriteByte('\n')
				return
			}
			for _, nk := range sortedFindingKeys(nested) {
				writeFindingField(builder, indent+"  ", nk, nested[nk], depth+1)
			}
			return
		}
	}

	value := scalarFindingValue(raw)
	if strings.TrimSpace(value) == "" {
		return
	}

	builder.WriteString(indent)
	builder.WriteString("- ")
	if findingSourceKeys[strings.ToLower(strings.TrimSpace(key))] {
		// Sanitize the URL on its own, then render it as a markdown link. URLs
		// are not field-prefixed secrets, so per-fragment redaction is safe.
		link := limitCommentText(strings.TrimSpace(value))
		builder.WriteString(limitCommentText(key))
		builder.WriteString(": [")
		builder.WriteString(link)
		builder.WriteString("](")
		builder.WriteString(link)
		builder.WriteString(")")
		builder.WriteByte('\n')
		return
	}

	// Render "key: value" as one fragment so redactors keyed on the field name
	// (e.g. token=, password:) see the prefix and value together.
	builder.WriteString(limitCommentText(key + ": " + value))
	builder.WriteByte('\n')
}

func writeFindingJSONFallback(builder *strings.Builder, raw json.RawMessage) {
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		pretty.Reset()
		pretty.WriteString(compactJSON(raw))
	}
	builder.WriteString("- \n  ```json\n")
	builder.WriteString(limitCommentText(pretty.String()))
	builder.WriteString("\n  ```\n")
}

const maxFindingDepth = 2

// scalarFindingValue converts a JSON value to a single-line string: JSON
// strings unwrap to their text, numbers/bools render literally, and
// objects/arrays compact to JSON.
func scalarFindingValue(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return compactJSON(raw)
}

func compactJSON(raw json.RawMessage) string {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err == nil {
		return compact.String()
	}
	return string(raw)
}

func sortedFindingKeys(obj map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func writeList(builder *strings.Builder, title string, values []string) {
	items := compactStrings(values)
	if len(items) == 0 {
		return
	}
	builder.WriteString("\n**")
	builder.WriteString(title)
	builder.WriteString("**\n")
	for _, item := range items {
		builder.WriteString("- ")
		builder.WriteString(limitCommentText(item))
		builder.WriteByte('\n')
	}
}

// LimitCommentText applies the same redaction, truncation, and command
// neutralization used for GitHub job result comments.
func LimitCommentText(value string) string {
	return limitCommentText(value)
}

// LimitCommentBody applies the same total body cap used for GitHub job result
// comments, including redaction and command neutralization.
func LimitCommentBody(value string) string {
	return limitCommentBody(value)
}

func limitCommentText(value string) string {
	value = RedactCommentText(value)
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) <= maxCommentFieldRunes {
		return neutralizeGitmootCommandLines(value)
	}
	return neutralizeGitmootCommandLines(completeTrailingRedactionMarker(string(runes[:maxCommentFieldRunes]))) + "\n[truncated]"
}

func limitCommentBody(value string) string {
	value = neutralizeGitmootCommandLines(RedactCommentText(strings.TrimSpace(value)))
	runes := []rune(value)
	if len(runes) <= maxCommentBodyRunes {
		return value + "\n"
	}
	const suffix = "\n\n[comment truncated; full result is retained in local Gitmoot state]\n"
	limit := maxCommentBodyRunes - len([]rune(suffix))
	if limit < 0 {
		limit = 0
	}
	return neutralizeGitmootCommandLines(completeTrailingRedactionMarker(string(runes[:limit]))) + suffix
}

func markdownInline(value string) string {
	return strings.ReplaceAll(strings.TrimSpace(value), "`", "'")
}

func completeTrailingRedactionMarker(value string) string {
	const marker = "[REDACTED]"
	for i := 1; i < len(marker); i++ {
		if strings.HasSuffix(value, marker[:i]) {
			return strings.TrimSuffix(value, marker[:i]) + marker
		}
	}
	return value
}

func neutralizeGitmootCommandLines(value string) string {
	lines := strings.Split(value, "\n")
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "/gitmoot") {
			lines[i] = strings.TrimSuffix(line, trimmed) + `\/gitmoot` + strings.TrimPrefix(trimmed, "/gitmoot")
		}
	}
	return strings.Join(lines, "\n")
}

// commentRedactor replaces every match of a case-insensitive pattern. Searching
// a whole text with such a pattern is slow (it has no literal prefix), so the
// text is searched for starts, the lower-case words a match can begin with, and
// the pattern is tried only there. A pattern must not look behind its start.
type commentRedactor struct {
	starts  []string
	replace string
	at      *regexp.Regexp        // the pattern, matching only at the start of its input
	search  func() *regexp.Regexp // the pattern, matching anywhere
}

// newCommentRedactor builds a redactor from starts and the pattern after them.
// The start and head, the first part of that pattern, stay in the text as ${1}.
func newCommentRedactor(starts []string, head, secret, replace string) commentRedactor {
	pattern := `((?:` + strings.Join(starts, "|") + `)` + head + `)` + secret
	return commentRedactor{
		starts:  starts,
		replace: replace,
		at:      regexp.MustCompile(`^(?i:` + pattern + `)`),
		search:  sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)` + pattern) }),
	}
}

var commentRedactors = []commentRedactor{
	newCommentRedactor([]string{"github_pat_"}, ``, `[A-Za-z0-9_]{20,}`, "[REDACTED]"),
	newCommentRedactor([]string{"gho_", "ghp_", "ghs_", "ghu_", "ghr_"}, ``, `[A-Za-z0-9_]{20,}`, "[REDACTED]"),
	newCommentRedactor([]string{"sk-"}, ``, `[A-Za-z0-9_-]{20,}`, "[REDACTED]"),
	newCommentRedactor([]string{"aws_access_key_id"}, `\s*[:=]\s*`, `[A-Z0-9]{16,}`, "${1}[REDACTED]"),
	newCommentRedactor([]string{`"aws_secret_access_key"`, `"secret_access_key"`},
		`\s*:\s*`, `(?:"[^"]*"|'[^']*'|[^\s,;}]+)`, `${1}"[REDACTED]"`),
	newCommentRedactor([]string{"aws_secret_access_key", "secret_access_key"},
		`\s*[:=]\s*`, `(?:"[^"]+"|'[^']+'|[^\s,;]+)`, "${1}[REDACTED]"),
	newCommentRedactor([]string{`"apikey"`, `"api_key"`, `"api-key"`, `"token"`, `"secret"`, `"password"`},
		`\s*:\s*`, `(?:"[^"]*"|'[^']*'|[^\s,;}]+)`, `${1}"[REDACTED]"`),
	newCommentRedactor([]string{"apikey", "api_key", "api-key", "token", "secret", "password"},
		`\s*[:=]\s*`, `(?:"[^"]+"|'[^']+'|[^\s,;]+)`, "${1}[REDACTED]"),
}

func RedactCommentText(value string) string {
	if value == "" {
		return value
	}
	// (?i) also matches these two letters as s and k; the word search does not.
	if strings.Contains(value, "\u017f") || strings.Contains(value, "\u212a") {
		for _, redactor := range commentRedactors {
			value = redactor.search().ReplaceAllString(value, redactor.replace)
		}
		return value
	}
	lower := lowerASCII(value)
	for _, redactor := range commentRedactors {
		if redacted, changed := redactor.redact(value, lower); changed {
			value, lower = redacted, lowerASCII(redacted)
		}
	}
	return value
}

// redact returns value with the pattern's matches replaced; lower is
// lowerASCII(value). The result equals ReplaceAllString: a match can begin only
// at one of starts, and they are tried from left to right.
func (r commentRedactor) redact(value, lower string) (string, bool) {
	next := make([]int, len(r.starts)) // the first occurrence of each start at or after pos
	for i := range next {
		next[i] = -1
	}
	var out []byte
	pos, copied := 0, 0
	for {
		at := len(value)
		for i, start := range r.starts {
			if next[i] < pos {
				next[i] = len(value)
				if found := strings.Index(lower[pos:], start); found >= 0 {
					next[i] = pos + found
				}
			}
			at = min(at, next[i])
		}
		if at == len(value) {
			break
		}
		match := r.at.FindStringSubmatchIndex(value[at:])
		if match == nil {
			pos = at + 1
			continue
		}
		out = append(out, value[copied:at]...)
		out = r.at.ExpandString(out, r.replace, value[at:], match)
		pos = at + match[1]
		copied = pos
	}
	if copied == 0 {
		return value, false
	}
	return string(append(out, value[copied:]...)), true
}

// lowerASCII lowers A-Z only, so every byte keeps its position.
func lowerASCII(value string) string {
	first := strings.IndexFunc(value, func(r rune) bool { return 'A' <= r && r <= 'Z' })
	if first < 0 {
		return value
	}
	lower := []byte(value)
	for i := first; i < len(lower); i++ {
		if 'A' <= lower[i] && lower[i] <= 'Z' {
			lower[i] += 'a' - 'A'
		}
	}
	return string(lower)
}
