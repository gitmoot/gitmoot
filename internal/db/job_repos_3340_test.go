package db

import (
	"context"
	"maps"
	"testing"
)

// #3340. JobRepos answers from the projected column without looking at the
// payload; a row written before the projection existed is decoded instead, and
// an id without a row is absent, so a caller cannot take it for an unowned job.
func TestJobReposReadsTheColumnAndDecodesOnlyUnprojectedRows(t *testing.T) {
	ctx := context.Background()
	store := openHeadlessTestStore(t)
	for _, id := range []string{"projected", "unprojected", "not-asked"} {
		if err := store.CreateJob(ctx, Job{ID: id, Agent: "a", Type: "ask", State: "succeeded", Payload: `{"repo":"o/` + id + `"}`}); err != nil {
			t.Fatalf("CreateJob %s: %v", id, err)
		}
	}
	for _, statement := range []string{
		`UPDATE jobs SET payload = '{not-json' WHERE id = 'projected'`,
		`UPDATE jobs SET repo = '' WHERE id = 'unprojected'`,
	} {
		if _, err := store.db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.JobRepos(ctx, []string{"projected", "unprojected", "gone"})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"projected": "o/projected", "unprojected": "o/unprojected"}; !maps.Equal(got, want) {
		t.Fatalf("JobRepos = %v, want %v", got, want)
	}
}
