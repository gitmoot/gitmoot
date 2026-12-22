package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/reviewseverity"
)

// ONE ODD FIELD NO LONGER DROPS THE FINDING (tandem seat, message 412412,
// jerryfane/tandem#2).
//
// A finding rides as free-form JSON, and encoding/json fails the WHOLE object
// when any ONE field has another shape. The writer then fell back to "is it a
// bare string?", and since it was not, the finding was skipped. Review job
// local-review-review-router-18e5a038be33e82e-1 sent a complete P2 - severity,
// title, file, body - whose `evidence` was an array of two strings, and the
// ledger recorded 0 of 1. Measured over the 30 days to 2026-11-07: 608
// findings_ledger_skipped events across 293 review jobs were whole findings lost
// this way - `line` as a string such as "145-169" (281), `evidence` as an array
// (97) or object (63), `evidence_locator` as an array (86) or object (6), and
// `location` as {path,start_line,end_line} (75).
//
// So reviewFindingWire decodes FIELD BY FIELD, and each value shape has one
// rule, the same for every field:
//
//   - null does what encoding/json does with it, in key order: a slice, map,
//     pointer or interface field becomes nil, and any other field is left as it
//     was. So {"relevance_keys":["a"],"relevance_keys":null} ends nil, while
//     {"title":"a","title":null} keeps "a" - both exactly as json.Unmarshal.
//   - Text fields: a string is taken as is. An ARRAY is joined with "\n", one
//     element per line, each element rendered by these same rules. For the
//     locator-like fields (location, evidence_locator, locator) an OBJECT
//     carrying `file` or `path`, and optionally `line`, `start_line` or
//     `line_start`, renders as "path:line" (or "path"), the form
//     db.IsStructuralFindingLocator accepts. Any other value - an object, a
//     number, a boolean - keeps its compact JSON text, so nothing is invented
//     and nothing is lost.
//   - `line`: an integral number, or a string whose leading whole number is not
//     followed by a letter, digit or '.' - "145", "145-169", "14,27-28",
//     "2023 (with ...)" - gives that first number. Anything else leaves 0, keeps
//     the rest of the finding, and is noted (decodeNotes) for any later skip.
//   - `relevance_keys`: an array, each element by the text rule; a single string
//     is one key.
//
// NEWLINE, NOT "; ", FOR EVERY ARRAY, locators included: one rule instead of
// two, and pathFromLensEvidence reads the first whitespace-delimited token, so
// the first element's path is still found - where "a/b.go; c/d.go" would have
// produced the path "a/b.go;". A joined multi-element locator is not
// structural, so it lands in the detail fallback rather than as a locator.
//
// Key matching mirrors encoding/json, so no existing spelling changes meaning:
// the exact json tag first, else a case-insensitive match, and a later duplicate
// key overwrites an earlier one. Fields are found by reflection over the struct
// tags, so a field added to reviewFindingWire is decoded tolerantly without a
// second list to keep in step.
func (w *reviewFindingWire) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if string(trimmed) == "null" {
		return nil
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("finding is a JSON %s, not an object", jsonValueKind(trimmed))
	}
	members, err := orderedJSONMembers(trimmed)
	if err != nil {
		return err
	}
	value := reflect.ValueOf(w).Elem()
	for _, member := range members {
		index := reviewFindingWireFieldIndex(member.key)
		if index < 0 {
			continue
		}
		if string(bytes.TrimSpace(member.raw)) == "null" {
			switch field := value.Field(index); field.Kind() {
			case reflect.Slice, reflect.Map, reflect.Pointer, reflect.Interface:
				field.SetZero()
			}
			continue
		}
		name := reviewFindingWireFieldNames[index]
		locatorLike := reviewFindingLocatorFields[name]
		switch target := value.Field(index).Addr().Interface().(type) {
		case *string:
			*target = lenientFindingText(member.raw, locatorLike)
		case *int:
			line, ok := lenientFindingLine(member.raw)
			*target = line
			if !ok {
				w.decodeNotes = append(w.decodeNotes,
					fmt.Sprintf("field %q value %s is not a line number, left 0", member.key, boundedJSONText(member.raw)))
			}
		case *[]string:
			*target = lenientFindingTexts(member.raw, locatorLike)
		default:
			// Decode into a fresh value and assign only on success: on a type
			// mismatch encoding/json has already allocated a pointer target, so
			// "in_delta":"false" would otherwise leave a false *bool behind (#2799).
			fresh := reflect.New(value.Field(index).Type())
			if err := json.Unmarshal(member.raw, fresh.Interface()); err != nil {
				w.decodeNotes = append(w.decodeNotes, fmt.Sprintf("field %q not read: %v", member.key, err))
				continue
			}
			value.Field(index).Set(fresh.Elem())
		}
	}
	return nil
}

// decodeReviewFinding reads one reported finding: an object field by field, a
// bare string through wireFromBareFindingText, and anything else - a number, a
// boolean, an array - is refused with a reason naming what it was. It reads a
// stored finding as recorded: the #3087 trigger rule was applied once, when
// the result was taken in (normalizeResultFindings), so a verdict recorded
// before the rule existed is never reinterpreted.
func decodeReviewFinding(raw json.RawMessage) (reviewFindingWire, error) {
	var wire reviewFindingWire
	err := json.Unmarshal(raw, &wire)
	if err == nil {
		return wire, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return wireFromBareFindingText(text), nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		return reviewFindingWire{}, fmt.Errorf("finding object could not be decoded: %v", err)
	}
	return reviewFindingWire{}, fmt.Errorf("finding is a JSON %s, neither an object nor a string", jsonValueKind(trimmed))
}

// findingEvidenceText is a #3087 evidence field. Only a JSON string is
// evidence: a boolean, number, object or array names no input, so it is
// refused (noted on the finding) and reads as missing.
type findingEvidenceText string

func (t *findingEvidenceText) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("value %s is not a string", boundedJSONText(data))
	}
	*t = findingEvidenceText(text)
	return nil
}

func (t findingEvidenceText) present() bool { return strings.TrimSpace(string(t)) != "" }

// findingBaseVsHead is a regression's {"base": ..., "head": ...} comparison
// (#3087). Any other shape, or a side that is not a string, is refused and
// reads as missing.
type findingBaseVsHead struct {
	Base string `json:"base"`
	Head string `json:"head"`
}

func (b *findingBaseVsHead) UnmarshalJSON(data []byte) error {
	var sides struct {
		Base findingEvidenceText `json:"base"`
		Head findingEvidenceText `json:"head"`
	}
	if err := json.Unmarshal(data, &sides); err != nil {
		return fmt.Errorf("value %s is not {\"base\": text, \"head\": text}", boundedJSONText(data))
	}
	*b = findingBaseVsHead{Base: string(sides.Base), Head: string(sides.Head)}
	return nil
}

// distinct reports whether the comparison names two different outcomes. A
// blank side names none; otherwise the sides compare exactly as written, past
// surrounding whitespace, because case and spacing can be the regression (a
// path, an exact output).
func (b findingBaseVsHead) distinct() bool {
	base, head := strings.TrimSpace(b.Base), strings.TrimSpace(b.Head)
	return base != "" && head != "" && base != head
}

// p1DowngradePrefix starts the downgrade_reason of every P1 the trigger rule
// lowered. It is a record for readers; the verdict never trusts it, since a
// producer can write the same text.
const p1DowngradePrefix = "P1 downgraded to P2"

// findingNormalization is what the #3087 rule changes on one finding.
type findingNormalization struct {
	severityDowngraded bool
	regressionCleared  bool
	reason             string
}

func (n findingNormalization) changed() bool { return n.severityDowngraded || n.regressionCleared }

// constructed reports whether a trigger_source says the reviewer made the
// trigger up rather than saw it on real data (#3256). The contract's word is
// "constructed"; the others are what a reviewer writes for the same thing
// (#3258).
func (t findingEvidenceText) constructed() bool {
	switch strings.ToLower(strings.TrimSpace(string(t))) {
	case "constructed", "contrived", "hypothetical", "synthetic":
		return true
	}
	return false
}

// normalizeReviewFinding enforces #3087 on one finding as taken in: a P1 must
// name a concrete trigger, and a regression must name a trigger and a
// base_vs_head whose base and head outcomes differ. #3256 adds the owner rule
// of 2026-12-04: P1 means real data or real users, so a trigger the reviewer
// declares constructed makes neither a P1 nor a regression. A finding that
// falls short is downgraded to P2 (when it was P1) and non-regression, with
// the reason. P0 is untouched.
func normalizeReviewFinding(wire reviewFindingWire) findingNormalization {
	severity := strings.ToUpper(strings.TrimSpace(wire.Severity))
	if severity == reviewseverity.P0 {
		return findingNormalization{}
	}
	regression := bool(wire.RegressionVsBase)
	if severity != reviewseverity.P1 && !regression {
		return findingNormalization{}
	}
	var missing []string
	if !wire.Trigger.present() {
		missing = append(missing, "trigger")
	}
	if regression && !wire.BaseVsHead.distinct() {
		missing = append(missing, "base_vs_head with different base and head outcomes")
	}
	why := ""
	switch {
	case len(missing) > 0:
		why = "missing " + strings.Join(missing, " and ")
	case wire.TriggerSource.constructed():
		why = "trigger_source is constructed, not observed on real data or real users"
	default:
		return findingNormalization{}
	}
	n := findingNormalization{severityDowngraded: severity == reviewseverity.P1, regressionCleared: regression}
	switch {
	case n.severityDowngraded && n.regressionCleared:
		n.reason = fmt.Sprintf("%s and regression_vs_base cleared: %s", p1DowngradePrefix, why)
	case n.severityDowngraded:
		n.reason = fmt.Sprintf("%s: %s", p1DowngradePrefix, why)
	default:
		n.reason = fmt.Sprintf("regression_vs_base cleared: %s", why)
	}
	return n
}

// normalizeResultFindings applies the #3087 trigger rule to a result as it is
// taken in (ExtractAgentResult, a session close, a salvaged partial review):
// it persists each changed finding's severity, regression_vs_base and
// downgrade_reason, then lowers a P1 verdict to P2 when its open findings
// hold no P0 or P1 and at least one is a P1 this pass downgraded. Only this
// pass's own edits count: a downgrade_reason the producer wrote lowers
// nothing. Any unreadable finding keeps the verdict as declared. Every later
// reader sees the stored, normalized values. The caller's Findings slice is
// never written: the first rewrite gives the result its own copy.
func normalizeResultFindings(result *AgentResult) {
	if result == nil {
		return
	}
	result.VerdictDowngradeReason = ""
	lowerable := strings.ToUpper(strings.TrimSpace(result.Severity)) == reviewseverity.P1
	var tally verdictFindingTally
	copied := false
	for i, raw := range result.Findings {
		wire, err := decodeReviewFinding(raw)
		if err != nil {
			tally.unreadable = true
			continue
		}
		downgraded := false
		if n := normalizeReviewFinding(wire); n.changed() {
			if rewritten, ok := persistNormalizedFinding(raw, wire, n); ok {
				if !copied {
					result.Findings = append([]json.RawMessage(nil), result.Findings...)
					copied = true
				}
				result.Findings[i] = rewritten
				if wire, err = decodeReviewFinding(rewritten); err != nil {
					tally.unreadable = true
					continue
				}
				downgraded = n.severityDowngraded
			}
		}
		if lowerable {
			tally.add(wire, *result, downgraded)
		}
	}
	if lowerable && tally.downgradedOpen && !tally.openP0OrP1 && !tally.unreadable {
		result.Severity = reviewseverity.P2
		result.VerdictDowngradeReason = "verdict P1 lowered to P2: every open P1 finding was downgraded for missing or constructed trigger evidence"
	}
}

// verdictFindingTally is what the verdict severity rests on, over a result's
// findings as classified.
type verdictFindingTally struct {
	downgradedOpen, openP0OrP1, unreadable bool
}

func (t *verdictFindingTally) add(wire reviewFindingWire, result AgentResult, downgraded bool) {
	if classifyLedgerFinding(wire, result).state != db.FindingOpen {
		return
	}
	severity := strings.ToUpper(strings.TrimSpace(wire.Severity))
	if !reviewseverity.Valid(severity) {
		t.unreadable = true
		return
	}
	if severity == reviewseverity.P0 || severity == reviewseverity.P1 {
		t.openP0OrP1 = true
	}
	if downgraded {
		t.downgradedOpen = true
	}
}

// restoreVerdictSeverity restores a verdict normalizeResultFindings lowered
// once the classification opens a P0 or P1 again (the remote evidence clamp
// reopens answered continuations) or a finding cannot be read. The clamp only
// ever reopens findings, so it never lowers a verdict; a result intake did not
// lower is left alone without classifying anything.
func restoreVerdictSeverity(result *AgentResult) {
	if result == nil || result.VerdictDowngradeReason == "" {
		return
	}
	var tally verdictFindingTally
	for _, raw := range result.Findings {
		wire, err := decodeReviewFinding(raw)
		if err != nil {
			tally.unreadable = true
			break
		}
		tally.add(wire, *result, false)
	}
	if tally.openP0OrP1 || tally.unreadable {
		result.Severity = reviewseverity.P1
		result.VerdictDowngradeReason = ""
	}
}

// persistNormalizedFinding writes n onto the finding's JSON. An object keeps
// every member in its place: only the members naming severity,
// regression_vs_base and downgrade_reason (in any spelling the decoder reads,
// duplicates included) take the new value, and a field the object lacks is
// appended, so the precedence of every other member is unchanged.
func persistNormalizedFinding(raw json.RawMessage, wire reviewFindingWire, n findingNormalization) (json.RawMessage, bool) {
	reason, err := json.Marshal(n.reason)
	if err != nil {
		return nil, false
	}
	replace := map[string]json.RawMessage{"downgrade_reason": reason}
	if n.severityDowngraded {
		replace["severity"] = json.RawMessage(`"` + reviewseverity.P2 + `"`)
	}
	if n.regressionCleared {
		replace["regression_vs_base"] = json.RawMessage("false")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		// A bare-text finding becomes an object with what it was read as.
		obj := map[string]any{"severity": wire.Severity, "downgrade_reason": n.reason}
		if n.severityDowngraded {
			obj["severity"] = reviewseverity.P2
		}
		if strings.TrimSpace(wire.Title) != "" {
			obj["title"] = wire.Title
		}
		if strings.TrimSpace(wire.File) != "" {
			obj["file"] = wire.File
		}
		if wire.Line > 0 {
			obj["line"] = wire.Line
		}
		out, err := json.Marshal(obj)
		return out, err == nil
	}
	members, err := orderedJSONMembers(trimmed)
	if err != nil {
		return nil, false
	}
	var out bytes.Buffer
	out.WriteByte('{')
	written := map[string]bool{}
	write := func(key string, value json.RawMessage) bool {
		encoded, err := json.Marshal(key)
		if err != nil {
			return false
		}
		if out.Len() > 1 {
			out.WriteByte(',')
		}
		out.Write(encoded)
		out.WriteByte(':')
		out.Write(value)
		return true
	}
	for _, member := range members {
		value := member.raw
		if index := reviewFindingWireFieldIndex(member.key); index >= 0 {
			name := reviewFindingWireFieldNames[index]
			if next, ok := replace[name]; ok {
				value = next
				written[name] = true
			}
		}
		if !write(member.key, value) {
			return nil, false
		}
	}
	for _, name := range []string{"severity", "regression_vs_base", "downgrade_reason"} {
		if next, ok := replace[name]; ok && !written[name] {
			if !write(name, next) {
				return nil, false
			}
		}
	}
	out.WriteByte('}')
	return out.Bytes(), true
}

// regressionVsBaseFlag is a finding's regression_vs_base. A JSON boolean is
// read as is, and a quoted "true" also marks a regression, so a formatting slip
// cannot let a regression stop blocking at the stop round. Any other value is
// refused, which leaves the flag false and notes the field.
type regressionVsBaseFlag bool

func (f *regressionVsBaseFlag) UnmarshalJSON(data []byte) error {
	var flag bool
	if err := json.Unmarshal(data, &flag); err == nil {
		*f = regressionVsBaseFlag(flag)
		return nil
	}
	var text string
	if json.Unmarshal(data, &text) == nil && strings.EqualFold(strings.TrimSpace(text), "true") {
		*f = true
		return nil
	}
	return fmt.Errorf("value %s is not a boolean", boundedJSONText(data))
}

// decodeNoteSuffix renders the fields this finding's decode could not take, for
// a skip reason, so a finding that is still not recorded names the field too.
func (w reviewFindingWire) decodeNoteSuffix() string {
	if len(w.decodeNotes) == 0 {
		return ""
	}
	return " (decoded with: " + strings.Join(w.decodeNotes, "; ") + ")"
}

// reviewFindingLocatorFields are the text fields whose object form names a place
// in the tree rather than carrying prose.
var reviewFindingLocatorFields = map[string]bool{"location": true, "evidence_locator": true, "locator": true}

// reviewFindingWireFieldNames is the JSON key encoding/json would use for each
// field of reviewFindingWire, indexed like the struct; "" marks a field it would
// not decode (unexported, or tagged "-").
var reviewFindingWireFieldNames = func() []string {
	typ := reflect.TypeOf(reviewFindingWire{})
	names := make([]string, typ.NumField())
	for i := range typ.NumField() {
		field := typ.Field(i)
		if !field.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		switch name {
		case "-":
			continue
		case "":
			name = field.Name
		}
		names[i] = name
	}
	return names
}()

// reviewFindingWireFieldIndex resolves a JSON key the way encoding/json does: an
// exact name first, then a case-insensitive one. -1 means no field reads it.
func reviewFindingWireFieldIndex(key string) int {
	for i, name := range reviewFindingWireFieldNames {
		if name != "" && name == key {
			return i
		}
	}
	for i, name := range reviewFindingWireFieldNames {
		if name != "" && strings.EqualFold(name, key) {
			return i
		}
	}
	return -1
}

type jsonMember struct {
	key string
	raw json.RawMessage
}

// orderedJSONMembers splits an object into its members in document order, so a
// duplicate key resolves the way encoding/json resolves it: the later one wins.
func orderedJSONMembers(data []byte) ([]jsonMember, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	var members []jsonMember
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("finding object key %v is not a string", token)
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, err
		}
		members = append(members, jsonMember{key: key, raw: raw})
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	return members, nil
}

// lenientFindingText renders one value of a text field by the rules on
// UnmarshalJSON.
func lenientFindingText(raw json.RawMessage, locatorLike bool) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	switch trimmed[0] {
	case '"':
		var text string
		if json.Unmarshal(trimmed, &text) == nil {
			return text
		}
	case '[':
		return strings.Join(lenientFindingTexts(trimmed, locatorLike), "\n")
	case '{':
		if locatorLike {
			if locator, ok := locatorFromFindingObject(trimmed); ok {
				return locator
			}
		}
	case 'n':
		if string(trimmed) == "null" {
			return ""
		}
	}
	return compactJSONText(trimmed)
}

// lenientFindingTexts renders a list field: each element of an array by the
// text rule, dropping null and blank elements, or any single value as one entry.
func lenientFindingTexts(raw json.RawMessage, locatorLike bool) []string {
	trimmed := bytes.TrimSpace(raw)
	var elements []json.RawMessage
	if len(trimmed) == 0 || trimmed[0] != '[' || json.Unmarshal(trimmed, &elements) != nil {
		if text := lenientFindingText(trimmed, locatorLike); strings.TrimSpace(text) != "" {
			return []string{text}
		}
		return nil
	}
	texts := make([]string, 0, len(elements))
	for _, element := range elements {
		if text := lenientFindingText(element, locatorLike); strings.TrimSpace(text) != "" {
			texts = append(texts, text)
		}
	}
	return texts
}

// locatorFromFindingObject renders {file|path, line|start_line|line_start} as
// "path:line", or "path" when no usable line is given. An object naming no path
// is not a locator, and the caller keeps its JSON text instead.
func locatorFromFindingObject(raw json.RawMessage) (string, bool) {
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil {
		return "", false
	}
	path := ""
	for _, key := range []string{"file", "path"} {
		var text string
		if json.Unmarshal(members[key], &text) == nil && strings.TrimSpace(text) != "" {
			path = strings.TrimSpace(text)
			break
		}
	}
	if path == "" {
		return "", false
	}
	for _, key := range []string{"line", "start_line", "line_start"} {
		if value, present := members[key]; present {
			if line, ok := lenientFindingLine(value); ok && line > 0 {
				// Concatenation, not Sprintf("%s:%d"): a source locator, not a
				// network address (same note as the STATIC arm's locator).
				return path + ":" + strconv.Itoa(line), true
			}
		}
	}
	return path, true
}

// lenientFindingLine reads a line number by the rule on UnmarshalJSON. ok is
// false when a value was present and could not be read as one.
func lenientFindingLine(raw json.RawMessage) (int, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return 0, true
	}
	switch {
	case trimmed[0] == '"':
		var text string
		if json.Unmarshal(trimmed, &text) != nil {
			return 0, false
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return 0, true
		}
		end := 0
		for end < len(text) && text[end] >= '0' && text[end] <= '9' {
			end++
		}
		if end == 0 {
			return 0, false
		}
		if end < len(text) {
			next, _ := utf8.DecodeRuneInString(text[end:])
			if next == '.' || unicode.IsLetter(next) || unicode.IsDigit(next) {
				return 0, false
			}
		}
		line, err := strconv.Atoi(text[:end])
		if err != nil {
			return 0, false
		}
		return line, true
	case trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9'):
		var number json.Number
		if json.Unmarshal(trimmed, &number) != nil {
			return 0, false
		}
		if line, err := strconv.ParseInt(number.String(), 10, 0); err == nil {
			return int(line), true
		}
		value, err := number.Float64()
		if err != nil || value != math.Trunc(value) || value > math.MaxInt32 || value < math.MinInt32 {
			return 0, false
		}
		return int(value), true
	}
	return 0, false
}

func compactJSONText(raw []byte) string {
	var buffer bytes.Buffer
	if json.Compact(&buffer, raw) != nil {
		return string(raw)
	}
	return buffer.String()
}

// boundedJSONText quotes a reviewer value in a note without letting a large one
// turn the note into a payload.
func boundedJSONText(raw json.RawMessage) string {
	text := compactJSONText(bytes.TrimSpace(raw))
	if len(text) > 80 {
		text, _, _ = truncateAtRune(text, 80)
		text += "..."
	}
	return text
}

func jsonValueKind(raw []byte) string {
	if len(raw) == 0 {
		return "empty value"
	}
	switch raw[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	default:
		return "number"
	}
}
