package db

import (
	"strings"
	"testing"
)

// The awaited review fact must fold a round-capped verdict by the findings that
// still block (#2799), or a woken requester dispatches a fix round the engine
// suppressed. The folded verdict must also say it was folded (#2925): a raw
// approval and a capped changes_requested must never read the same.
func TestReviewVerdictFactFoldsByRoundCapSeverity(t *testing.T) {
	const prefix = `{"repo":"owner/repo","pull_request":12,"head_sha":"0bd967c5ba8e506607bd3a9999a94a4db5b881b4",` +
		`"result":{"decision":"changes_requested","severity":"P1","evidence":"executed","tests_run":["go test ./..."],` +
		`"findings":[{"severity":"P1","title":"old"},{"severity":"P2","title":"new"}]`
	const folded = "review verdict approved (folded from changes_requested: "
	cases := []struct {
		name     string
		roundCap string
		want     string
		detail   string
	}{
		{name: "no stamp keeps the verdict severity", roundCap: "", want: "changes_requested", detail: "review verdict changes_requested from reviewer "},
		{name: "stamped P2 folds under P1", roundCap: `,"round_cap":{"round":4,"cap":4,"severity":"P2","deferred":[0]}`, want: "approved", detail: folded + "round cap left only P2, below the blocking severity P1) from reviewer "},
		{name: "stamped nothing-blocks folds", roundCap: `,"round_cap":{"round":4,"cap":4,"severity":"","deferred":[0,1]}`, want: "approved", detail: folded + "round cap left no finding blocking) from reviewer "},
		{name: "stop round names its own stage", roundCap: `,"round_cap":{"round":6,"cap":0,"stop":6,"severity":"P2","deferred":[]}`, want: "approved", detail: folded + "stop round left only P2, below the blocking severity P1) from reviewer "},
		{name: "stamped P0 still blocks", roundCap: `,"round_cap":{"round":4,"cap":4,"severity":"P0","deferred":[1]}`, want: "changes_requested", detail: "review verdict changes_requested from reviewer "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			observation, ok := reviewVerdictFact("job-1", "reviewer", "succeeded", prefix+tc.roundCap+`}}`, func(string) string { return "P1" })
			if !ok {
				t.Fatal("no observation")
			}
			if observation.decision != tc.want {
				t.Fatalf("decision = %q, want %q", observation.decision, tc.want)
			}
			if !strings.HasPrefix(observation.detail, tc.detail) {
				t.Fatalf("detail = %q, want prefix %q", observation.detail, tc.detail)
			}
		})
	}
	raw := strings.Replace(prefix, `"decision":"changes_requested"`, `"decision":"approved"`, 1) + `}}`
	observation, ok := reviewVerdictFact("job-1", "reviewer", "succeeded", raw, func(string) string { return "P1" })
	if !ok || !strings.HasPrefix(observation.detail, "review verdict approved from reviewer ") {
		t.Fatalf("raw approval detail = %q (ok %v), want the unlabeled form", observation.detail, ok)
	}
}
