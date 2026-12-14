package db

import (
	"context"
	"path/filepath"
	"testing"
)

// #2859: indexed review reads match type = 'review' exactly, so every insert
// path stores the type trimmed and a padded type is still found.
func TestJobInsertsStoreTheTypeCanonically(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"repo":"acme/widget","pull_request":7}`
	if err := store.CreateJob(ctx, Job{ID: "plain", Agent: "reviewer", Type: " review ", State: "queued", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateJobWithEvent(ctx, Job{ID: "with-event", Agent: "reviewer", Type: "review\n", State: "queued", Payload: payload}, JobEvent{Kind: "queued"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateExternallyDrivenJobWithEvent(ctx, Job{ID: "session", Agent: "reviewer", Type: "\treview", State: "running", Payload: payload}, JobEvent{Kind: "running"}); err != nil {
		t.Fatal(err)
	}
	keys, err := store.ReviewJobPayloads(ctx, "acme/widget", func(ReviewJobKey) bool { return false }, func(ReviewJobKey, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, key := range keys {
		found[key.ID] = true
	}
	for _, id := range []string{"plain", "with-event", "session"} {
		if !found[id] {
			t.Fatalf("job %s is missing from the indexed review read (found %v): its type was not stored as \"review\"", id, found)
		}
	}
}
