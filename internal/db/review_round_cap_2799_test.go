package db

import "testing"

// The awaited review fact must fold a round-capped verdict by the findings that
// still block (#2799), or a woken requester dispatches a fix round the engine
// suppressed.
func TestReviewVerdictFactFoldsByRoundCapSeverity(t *testing.T) {
	const prefix = `{"repo":"owner/repo","pull_request":12,"head_sha":"0bd967c5ba8e506607bd3a9999a94a4db5b881b4",` +
		`"result":{"decision":"changes_requested","severity":"P1","evidence":"executed","tests_run":["go test ./..."],` +
		`"findings":[{"severity":"P1","title":"old"},{"severity":"P2","title":"new"}]`
	cases := []struct {
		name     string
		roundCap string
		want     string
	}{
		{name: "no stamp keeps the verdict severity", roundCap: "", want: "changes_requested"},
		{name: "stamped P2 folds under P1", roundCap: `,"round_cap":{"round":4,"cap":4,"severity":"P2","deferred":[0]}`, want: "approved"},
		{name: "stamped nothing-blocks folds", roundCap: `,"round_cap":{"round":4,"cap":4,"severity":"","deferred":[0,1]}`, want: "approved"},
		{name: "stamped P0 still blocks", roundCap: `,"round_cap":{"round":4,"cap":4,"severity":"P0","deferred":[1]}`, want: "changes_requested"},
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
		})
	}
}
