// Package pathglob matches repository-relative paths against `**`-aware globs,
// the form config uses for path lists such as high_risk_paths and
// background_paths.
package pathglob

import (
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// MatchAny returns the first glob in globs that matches path, if any. A glob
// is matched as given: surrounding spaces are part of a decoded TOML string,
// so only a blank entry is skipped.
func MatchAny(path string, globs []string) (string, bool) {
	for _, g := range globs {
		if strings.TrimSpace(g) == "" {
			continue
		}
		if Match(g, path) {
			return g, true
		}
	}
	return "", false
}

// Match reports whether the `**`-aware glob pattern matches the /-separated
// path. `**` matches zero or more whole path segments; within a single segment,
// `*` and `?` behave as filepath.Match. Paths are normalized to forward slashes.
func Match(pattern, path string) bool {
	pattern = strings.TrimPrefix(filepath.ToSlash(pattern), "./")
	path = strings.TrimPrefix(filepath.ToSlash(path), "./")
	return matchSegments(strings.Split(pattern, "/"), strings.Split(path, "/"))
}

// Valid reports whether pattern is well formed throughout: every segment is
// non-empty and its whole filepath.Match syntax (escapes and character
// classes) is valid, wherever it sits. filepath.Match itself reports a
// syntax error only when matching reaches it, so a malformed tail after a
// literal prefix would otherwise pass as a glob that silently matches
// nothing.
func Valid(pattern string) bool {
	if strings.TrimSpace(pattern) == "" {
		return false
	}
	for _, segment := range strings.Split(strings.TrimPrefix(filepath.ToSlash(pattern), "./"), "/") {
		if segment == "**" {
			continue
		}
		if segment == "" || !validSegment(segment) {
			return false
		}
	}
	return true
}

// validSegment checks one segment against filepath.Match's grammar on a
// /-separated system: `\` escapes the next character, and `[` opens a
// non-empty class of characters or `lo-hi` ranges, optionally negated with
// `^`, closed by `]`; inside it an unescaped `-` or `]` cannot start a term.
func validSegment(s string) bool {
	for i := 0; i < len(s); {
		switch s[i] {
		case '\\':
			if i+1 >= len(s) {
				return false
			}
			i += 2
		case '[':
			i++
			if i < len(s) && s[i] == '^' {
				i++
			}
			for terms := 0; ; terms++ {
				if i >= len(s) {
					return false
				}
				if s[i] == ']' && terms > 0 {
					i++
					break
				}
				width, ok := classChar(s, i)
				if !ok {
					return false
				}
				i += width
				if i < len(s) && s[i] == '-' {
					width, ok := classChar(s, i+1)
					if !ok {
						return false
					}
					i += 1 + width
				}
			}
		default:
			i++
		}
	}
	return true
}

// classChar is the width of the class term character at s[i], escape
// included, as filepath.Match reads it: one whole UTF-8 rune. A bare `-` or
// `]`, a dangling escape and the end are invalid.
func classChar(s string, i int) (int, bool) {
	if i >= len(s) || s[i] == '-' || s[i] == ']' {
		return 0, false
	}
	if s[i] == '\\' {
		if i+1 >= len(s) {
			return 0, false
		}
		_, width := utf8.DecodeRuneInString(s[i+1:])
		return 1 + width, true
	}
	_, width := utf8.DecodeRuneInString(s[i:])
	return width, true
}

func matchSegments(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// `**` matches zero segments (advance the pattern) …
			if matchSegments(pat[1:], name) {
				return true
			}
			// … or one-or-more segments (consume a name segment, keep `**`).
			if len(name) > 0 {
				return matchSegments(pat, name[1:])
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		ok, err := filepath.Match(pat[0], name[0])
		if err != nil || !ok {
			return false
		}
		pat = pat[1:]
		name = name[1:]
	}
	return len(name) == 0
}
