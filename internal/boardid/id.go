// Package boardid defines the opaque identifiers accepted by release boards.
package boardid

import "regexp"

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// Valid reports whether id is a single opaque identifier, not free text.
func Valid(id string) bool { return identifier.MatchString(id) }
