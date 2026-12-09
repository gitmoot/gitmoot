// Package pathglob matches repository-relative paths against `**`-aware globs,
// the form config uses for path lists such as high_risk_paths and
// background_paths.
package pathglob

import (
	"path/filepath"
	"strings"
)

// MatchAny returns the first glob in globs that matches path, if any. Blank
// globs are skipped.
func MatchAny(path string, globs []string) (string, bool) {
	for _, g := range globs {
		g = strings.TrimSpace(g)
		if g == "" {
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

// Valid reports whether every segment of pattern is a well-formed
// filepath.Match pattern, so a typo cannot silently match nothing.
func Valid(pattern string) bool {
	if strings.TrimSpace(pattern) == "" {
		return false
	}
	for _, segment := range strings.Split(filepath.ToSlash(pattern), "/") {
		if segment == "**" {
			continue
		}
		if _, err := filepath.Match(segment, ""); err != nil {
			return false
		}
	}
	return true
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
