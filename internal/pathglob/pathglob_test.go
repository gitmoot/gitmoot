package pathglob

import "testing"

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

func TestValid(t *testing.T) {
	for pattern, want := range map[string]bool{"docs/**": true, "**/*.md": true, "src/[a-": false, "": false} {
		if got := Valid(pattern); got != want {
			t.Errorf("Valid(%q) = %v, want %v", pattern, got, want)
		}
	}
}
