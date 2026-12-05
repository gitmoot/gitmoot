package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLooksLikePullRequestReview2905(t *testing.T) {
	for _, tc := range []struct {
		message string
		want    bool
	}{
		{"please review #2895 at its head", true},
		{"Review PR 2047 for correctness", true},
		{"can you review pr #12?", true},
		{"reviewing pull request 7: is the lock released?", true},
		{"review gitmoot/gitmoot#2906 before merge", true},
		{"please review jerryfane/geelark-agent#302", true},
		{"review the C#12 interop notes", false}, // a language name, not a PR
		{"review https://github.com/gitmoot/gitmoot/pull/2903 please", true},
		{"what does #2895 change in the scheduler?", false}, // names a PR, asks no review
		{"how does the review router pick a model?", false}, // a review question, no PR
		{"preview #12 of the dashboard", false},             // "preview" is not "review"
		{"review the retry loop in agent.go", false},        // no PR reference
		{"review the colour &#35123; entity", false},        // an HTML entity is not a PR
	} {
		if got := looksLikePullRequestReview(tc.message); got != tc.want {
			t.Errorf("looksLikePullRequestReview(%q) = %v, want %v", tc.message, got, tc.want)
		}
	}
}

// TestAskRefusesAPullRequestReview2905: a review of a pull request sent
// through ask is refused with exit 2, names review request, and opens no
// store. Ask binds no head, so it would review whatever commit it resolves.
func TestAskRefusesAPullRequestReview2905(t *testing.T) {
	home := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := Run([]string{"ask", "planner", "please review #2895 at its current head", "--home", home, "--repo", "owner/repo"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "gitmoot review request --repo") {
		t.Fatalf("exit %d, stderr %q; want exit 2 pointing to review request", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".gitmoot")); !os.IsNotExist(err) {
		t.Fatalf("the refusal created or opened %s (stat err %v); it must come before any store access", filepath.Join(home, ".gitmoot"), err)
	}
}

// TestAskForceAndPlainQuestionsPassTheReviewGuard2905 is the valid-input side:
// --force, and a question naming a pull request without asking for a review,
// get past the guard (they fail later on this empty home for another reason).
func TestAskForceAndPlainQuestionsPassTheReviewGuard2905(t *testing.T) {
	for _, args := range [][]string{
		{"ask", "planner", "please review #2895 at its current head", "--force"},
		{"ask", "planner", "what does #2895 change in the scheduler?"},
	} {
		var stdout, stderr bytes.Buffer
		Run(append(args, "--home", t.TempDir(), "--repo", "owner/repo"), &stdout, &stderr)
		if strings.Contains(stderr.String(), "binds no head") {
			t.Fatalf("%q was refused by the review guard: %q", args, stderr.String())
		}
	}
}
