package pathglob

import (
	"math/rand"
	"path/filepath"
	"testing"
)

func TestMatch(t *testing.T) {
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"**/auth/**", "internal/auth/session.go", true},
		{"**/auth/**", "a/b/c/auth/d/e.go", true},
		{"**/auth/**", "internal/authz/x.go", false},
		{"go.mod", "go.mod", true},
		{"go.mod", "internal/go.mod", false},
		{"cmd/**", "cmd/root/main.go", true},
		{"cmd/**", "internal/cmd/x.go", false},
		{"*.sql", "0001.sql", true},
		{"*.sql", "db/0001.sql", false},
	}
	for _, tc := range cases {
		if got := Match(tc.pattern, tc.path); got != tc.want {
			t.Errorf("Match(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

// A decoded glob is matched as given (#3090 r3): ' docs/**' names a
// directory with a leading space, not docs/.
func TestMatchAnyKeepsSignificantWhitespace(t *testing.T) {
	if g, ok := MatchAny("docs/guide.md", []string{" docs/**", "   "}); ok {
		t.Fatalf("MatchAny matched %q", g)
	}
	if g, ok := MatchAny(" docs/guide.md", []string{" docs/**"}); !ok || g != " docs/**" {
		t.Fatalf("MatchAny = %q %v, want the spaced glob", g, ok)
	}
}

func TestValid(t *testing.T) {
	for pattern, want := range map[string]bool{
		"docs/**": true, "**/*.md": true, "web/[a-z]?/*.json": true, `a\*b`: true, "[^x]": true, "[a\\]]": true,
		"src/[a-": false, "": false, "src/file*[": false, "file[": false, "x[]": false, "[-a]": false, "[a-]": false,
		`a\`: false, "docs/": false, "docs//x": false,
	} {
		if got := Valid(pattern); got != want {
			t.Errorf("Valid(%q) = %v, want %v", pattern, got, want)
		}
	}
}

// Valid never accepts a pattern filepath.Match reports malformed for any
// name, whatever literal prefix precedes the error (seeded, 500 patterns,
// multi-byte runes included: Match reads a class term as a whole rune).
func TestValidRejectsEveryPatternMatchCanReportMalformed(t *testing.T) {
	rng := rand.New(rand.NewSource(3090))
	alphabet := []rune("ab*?[]^-\\éñ")
	names := []string{"", "a", "b", "ab", "ba", "aab", "-", "]", "^", "*", "a-b", "[a]", "é", "ñ", "aé"}
	for range 500 {
		pattern := make([]rune, 1+rng.Intn(7))
		for i := range pattern {
			pattern[i] = alphabet[rng.Intn(len(alphabet))]
		}
		malformed := false
		for _, name := range names {
			if _, err := filepath.Match(string(pattern), name); err != nil {
				malformed = true
			}
		}
		if malformed && Valid(string(pattern)) {
			t.Fatalf("Valid(%q) accepted a pattern filepath.Match reports malformed", string(pattern))
		}
	}
	if Valid("[a-é-ñ]") {
		t.Fatal(`Valid("[a-é-ñ]") accepted a class filepath.Match reports malformed`)
	}
}
