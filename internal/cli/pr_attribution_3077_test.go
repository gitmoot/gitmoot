package cli

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db/dbtest"
)

// #3077: a pull request belongs to the seat that owns its change. Seat A
// requested its first review; seat B re-ran a review later, as an
// infrastructure seat does while testing. The stall alerts address A, not B.
// An implement run's acting role names the owner over any review requester.
func TestPullRequestAttributionIgnoresALaterReviewRerun3077(t *testing.T) {
	ctx := context.Background()
	store, err := dbtest.Open(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, statement := range []string{
		`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
			VALUES ('review-first', 'reviewer', 'review', 'succeeded', '{}', 'acme/widget', 7, '2026-12-09 05:00:00', '2026-12-09 05:05:00')`,
		`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
			VALUES ('review-rerun', 'reviewer', 'review', 'succeeded', '{}', 'acme/widget', 7, '2026-12-09 09:14:00', '2026-12-09 09:20:00')`,
		`INSERT INTO review_requests(job_id, purpose, requester, created_at, updated_at) VALUES ('review-first', 'code', 'enyo-worker', '2026-12-09 05:00:00', '2026-12-09 05:00:00')`,
		`INSERT INTO review_requests(job_id, purpose, requester, created_at, updated_at) VALUES ('review-rerun', 'code', 'gitmoot', '2026-12-09 09:14:00', '2026-12-09 09:14:00')`,
	} {
		if err := store.ExecForTest(ctx, statement); err != nil {
			t.Fatalf("seed: %v\n%s", err, statement)
		}
	}
	if role, err := pullRequestAttributedRole(ctx, store, "acme/widget", 7); err != nil || role != "enyo-worker" {
		t.Fatalf("attributed role = %q, %v; want the first review's requester enyo-worker", role, err)
	}

	if err := store.ExecForTest(ctx, `INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
		VALUES ('impl-7', 'worker', 'implement', 'succeeded', '{"acting_org_role":"builder"}', 'acme/widget', 7, '2026-12-09 04:00:00', '2026-12-09 04:30:00')`); err != nil {
		t.Fatal(err)
	}
	if role, err := pullRequestAttributedRole(ctx, store, "acme/widget", 7); err != nil || role != "builder" {
		t.Fatalf("attributed role = %q, %v; want the implementer builder", role, err)
	}
}
