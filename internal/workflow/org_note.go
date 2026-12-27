package workflow

import (
	"fmt"
	"strings"
)

type addressedOrgNoteField struct {
	key   string
	value string
}

func formatAddressedOrgNote(kind string, fields []addressedOrgNoteField, body string) string {
	if !validOrgEscalateField(kind) || len(fields) == 0 {
		return ""
	}
	parts := make([]string, 0, len(fields))
	seen := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		if !validOrgEscalateField(field.key) || !validOrgEscalateField(field.value) {
			return ""
		}
		if _, duplicate := seen[field.key]; duplicate {
			return ""
		}
		seen[field.key] = struct{}{}
		parts = append(parts, field.key+"="+field.value)
	}
	note := "[org:" + kind + " " + strings.Join(parts, " ") + "]"
	if body == "" {
		return note
	}
	if strings.TrimSpace(body) == "" {
		return ""
	}
	return note + " " + body
}

func parseAddressedOrgNote(kind, body string) (map[string]string, string, bool) {
	if !validOrgEscalateField(kind) {
		return nil, "", false
	}
	prefix := "[org:" + kind + " "
	if !strings.HasPrefix(body, prefix) {
		return nil, "", false
	}
	end := strings.IndexByte(body, ']')
	if end < 0 || end == len(prefix)-1 {
		return nil, "", false
	}
	content := ""
	if end+1 < len(body) {
		if body[end+1] != ' ' {
			return nil, "", false
		}
		content = body[end+2:]
		if strings.TrimSpace(content) == "" {
			return nil, "", false
		}
	}
	fields := strings.Fields(body[len(prefix):end])
	values := make(map[string]string, len(fields))
	for _, field := range fields {
		key, value, ok := strings.Cut(field, "=")
		if !ok || !validOrgEscalateField(key) || !validOrgEscalateField(value) {
			return nil, "", false
		}
		if _, duplicate := values[key]; duplicate {
			return nil, "", false
		}
		values[key] = value
	}
	return values, content, true
}

// ValidateTypedNoteBody rejects note bodies that begin with a reserved typed
// prefix whose parser rejects them. Prose that merely mentions a prefix later
// in the text is unaffected.
func ValidateTypedNoteBody(body string) error {
	for _, spec := range []struct {
		prefix   string
		expected string
		valid    func(string) bool
	}{
		{
			prefix:   OrgDirectivePrefix,
			expected: "[org:directive to=<role> from=<role> [wf=<campaign>]] <text>",
			valid: func(s string) bool {
				_, _, _, _, ok := ParseOrgDirectiveNote(s)
				return ok
			},
		},
		{
			prefix:   OrgDirectiveAckPrefix,
			expected: "[org:directive-ack id=<id> by=<role>]",
			valid: func(s string) bool {
				_, _, ok := ParseOrgDirectiveAckNote(s)
				return ok
			},
		},
		{
			prefix:   OrgDirectiveCancelPrefix,
			expected: "[org:directive-cancel id=<id> by=<role> [replaced-by=<id>]]",
			valid: func(s string) bool {
				_, _, ok := ParseOrgDirectiveCancelNote(s)
				return ok
			},
		},
		{
			prefix:   OrgDirectiveDonePrefix,
			expected: "[org:directive-done id=<id> by=<role>]",
			valid: func(s string) bool {
				_, _, ok := ParseOrgDirectiveDoneNote(s)
				return ok
			},
		},
		{
			prefix:   OrgDirectiveExhaustedPrefix,
			expected: "[org:directive-exhausted id=<id> by=<role>]",
			valid: func(s string) bool {
				_, _, ok := ParseOrgDirectiveExhaustedNote(s)
				return ok
			},
		},
		{
			prefix:   OrgDirectiveDeliveredPrefix,
			expected: "[org:directive-delivered id=<id> to=<role>]",
			valid: func(s string) bool {
				_, _, ok := ParseOrgDirectiveDeliveredNote(s)
				return ok
			},
		},
		{
			prefix:   OrgEscalatePrefix,
			expected: "[org:escalate to=<role> from=<role> [wf=<campaign>]] <question>",
			valid: func(s string) bool {
				_, _, _, _, ok := ParseOrgEscalateNote(s)
				return ok
			},
		},
		{
			prefix:   OrgEscalateResolvedPrefix,
			expected: "[org:escalate-resolved id=<id> by=<role> [note=<id>]] resolved",
			valid: func(s string) bool {
				_, _, _, ok := ParseOrgEscalateResolvedNote(s)
				return ok
			},
		},
		{
			prefix:   OrgHandoffPrefix,
			expected: "[org:handoff role=<role>] <handoff>",
			valid: func(s string) bool {
				_, _, ok := ParseOrgHandoffNote(s)
				return ok
			},
		},
		{
			prefix:   OrgMessagePrefix,
			expected: "[org:message to=<role> from=<role> wf=<campaign>] <message>",
			valid: func(s string) bool {
				_, _, _, _, ok := ParseOrgMessageNote(s)
				return ok
			},
		},
	} {
		if strings.HasPrefix(body, spec.prefix) && !spec.valid(body) {
			return fmt.Errorf("note body starts with reserved prefix %q but does not parse; expected %s", spec.prefix, spec.expected)
		}
	}
	return nil
}
