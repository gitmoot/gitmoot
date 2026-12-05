package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReviewRequestRefusesAnAbbreviatedHeadAtParse2901: an abbreviated or
// non-hex --head/--head-sha is refused before hub routing, repository
// resolution or any store access. An abbreviated head that reached dispatch
// was later cancelled as a stale head (#2054); refusing it here also covers a
// home with no registered repository, where the old check never ran.
func TestReviewRequestRefusesAnAbbreviatedHeadAtParse2901(t *testing.T) {
	for _, tc := range []struct{ name, flag, value string }{
		{"seven", "--head-sha", "71fc723"},
		{"twelve", "--head", "71fc723d16d4"},
		{"forty-one", "--head-sha", strings.Repeat("a", 41)},
		{"forty non-hex", "--head", strings.Repeat("g", 40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			var stderr bytes.Buffer
			code := runReviewRequest([]string{"--repo", "owner/repo", "--pr", "7", tc.flag, tc.value, "--home", home}, &bytes.Buffer{}, &stderr)
			if code != 2 || !strings.Contains(stderr.String(), "is not a full commit sha") {
				t.Fatalf("%s %q: exit %d, stderr %q; want exit 2 refusing the abbreviated head", tc.flag, tc.value, code, stderr.String())
			}
			if _, err := os.Stat(filepath.Join(home, ".gitmoot")); !os.IsNotExist(err) {
				t.Fatalf("%s %q: the refusal created or opened %s (stat err %v); it must come before any store access", tc.flag, tc.value, filepath.Join(home, ".gitmoot"), err)
			}
		})
	}
}

// TestReviewRequestPassesAFullHeadThroughTheParseCheck2901 is the valid-input
// side: a full 40-hex head passes the parse-time check and fails only later,
// on this empty home, for a reason that is not the head.
func TestReviewRequestPassesAFullHeadThroughTheParseCheck2901(t *testing.T) {
	var stderr bytes.Buffer
	code := runReviewRequest([]string{"--repo", "owner/repo", "--pr", "7", "--head-sha", strings.Repeat("A", 40), "--branch", "feature", "--home", t.TempDir()}, &bytes.Buffer{}, &stderr)
	if strings.Contains(stderr.String(), "is not a full commit sha") {
		t.Fatalf("a full 40-hex head was refused as abbreviated: %q", stderr.String())
	}
	if code == 0 || stderr.Len() == 0 {
		t.Fatalf("exit %d, stderr %q: an empty home must still refuse, later and for another reason, proving the request ran past the head check", code, stderr.String())
	}
}
