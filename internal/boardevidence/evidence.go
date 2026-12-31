// Package boardevidence projects authenticated source records into release
// facts. Its inputs are for trusted readers, never board posts or CLI flags.
// A missing source is not an empty success.
package boardevidence

import (
	"regexp"
	"time"
)

// Target is the exact generation selected by the store, not by a producer.
type Target struct {
	Project, Attempt, Revision string
	Epoch                      int64
}

// Fact names a retrievable event. Subject is the stable logical slot across
// retries. Only one event per slot may be current. Keep obsolete occurrences
// for history, but never let them satisfy a dependency.
type Fact struct {
	SourceKind, SourceID string
	SourceVersion        int64
	Subject, Outcome     string
	OccurredAt           time.Time
	ReceiptDigest        string `json:",omitempty"` // immutable payload, independent of current status
	Historical           bool
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
