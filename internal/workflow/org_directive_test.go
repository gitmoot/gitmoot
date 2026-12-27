package workflow

import "testing"

func TestOrgDirectiveNoteSchemas(t *testing.T) {
	body := FormatOrgDirectiveNote("owner", "worker", "release/one", "run `x=y` ] then report")
	from, to, wf, directive, ok := ParseOrgDirectiveNote(body)
	if !ok || from != "owner" || to != "worker" || wf != "release/one" || directive != "run `x=y` ] then report" {
		t.Fatalf("ParseOrgDirectiveNote(%q) = (%q, %q, %q, %q, %v)", body, from, to, wf, directive, ok)
	}
	tests := []struct {
		name  string
		body  string
		parse func(string) (int64, string, bool)
	}{
		{"ack", FormatOrgDirectiveAckNote(42, "worker"), ParseOrgDirectiveAckNote},
		{"cancel", FormatOrgDirectiveCancelNote(42, "owner"), ParseOrgDirectiveCancelNote},
		{"replaced", FormatOrgDirectiveReplacedNote(42, "owner", 43), ParseOrgDirectiveCancelNote},
		{"done", FormatOrgDirectiveDoneNote(42, "worker"), ParseOrgDirectiveDoneNote},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			id, by, ok := test.parse(test.body)
			if !ok || id != 42 || by == "" {
				t.Fatalf("parse(%q) = (%d, %q, %v)", test.body, id, by, ok)
			}
		})
	}
	for _, body := range []string{
		"[org:directive-cancel id=42 by=owner replaced-by=0]",
		"[org:directive-cancel id=42 by=owner replaced-by=x]",
		"[org:directive-cancel id=42 by=owner other=43]",
		"[org:directive-cancel id=42 replaced-by=43]",
	} {
		if id, by, ok := ParseOrgDirectiveCancelNote(body); ok {
			t.Errorf("parse(%q) = (%d, %q), want it refused", body, id, by)
		}
	}
	if _, _, ok := ParseOrgDirectiveDoneNote("[org:directive-done id=42 by=worker replaced-by=43]"); ok {
		t.Error("a done receipt took the field of a cancel receipt")
	}
}
