// Package orgrole defines role names shared by configuration and stored records.
package orgrole

import "strings"

// Normalize returns the persisted spelling of an operator-selected role.
func Normalize(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// Valid reports whether name is a canonical org role, not a board identifier.
func Valid(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}
