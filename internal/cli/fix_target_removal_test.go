package cli

import (
	"bytes"
	"strings"
	"testing"
)

// #2586, #2622: fix-target routing is gone, so neither review command knows
// --lead or --no-fix-target.
func TestAgentReviewRejectsFixTargetFlags(t *testing.T) {
	for _, flags := range [][]string{{"--lead", "implementer"}, {"--no-fix-target"}} {
		var stderr bytes.Buffer
		if _, ok := parseAgentRunOptions("review", append([]string{"reviewer", "Review it."}, flags...), &stderr); ok {
			t.Fatalf("reviewer review accepted %s", flags[0])
		}
		if want := `unknown reviewer review flag "` + flags[0] + `"`; !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr = %q, want %s", stderr.String(), want)
		}
	}
}

func TestReviewRequestRejectsFixTargetFlags(t *testing.T) {
	for _, flags := range [][]string{{"--lead", "implementer"}, {"--no-fix-target"}} {
		var stdout, stderr bytes.Buffer
		if code := runReviewRequest(append([]string{"--pr", "7"}, flags...), &stdout, &stderr); code == 0 {
			t.Fatalf("review request accepted %s: stdout=%q", flags[0], stdout.String())
		}
		if want := "flag provided but not defined: " + flags[0][1:]; !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr = %q, want %s", stderr.String(), want)
		}
	}
}
