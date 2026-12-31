// Package boardid defines the opaque identifiers accepted by release boards.
package boardid

import "regexp"

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
var source = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/#@-]{0,199}$`)
var project = regexp.MustCompile(`^[a-z0-9_.-]{1,100}/[a-z0-9_.-]{1,100}$`)
var revision = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// ValidProject accepts a canonical owner/repository identifier.
func ValidProject(id string) bool { return project.MatchString(id) }

// ValidRevision accepts only a full lowercase Git object ID.
func ValidRevision(id string) bool { return revision.MatchString(id) }

// ValidSource accepts a retrievable source ID or subject, including scoped paths.
func ValidSource(id string) bool { return source.MatchString(id) }

// Valid reports whether id is a single opaque identifier, not free text.
func Valid(id string) bool { return identifier.MatchString(id) }
