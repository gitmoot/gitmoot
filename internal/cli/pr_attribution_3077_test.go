package cli

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
)

// #3077: a pull request belongs to the seat that owns its change. Seat A
// requested its first review; seat B later superseded it at the same head, as
// an infrastructure seat does while testing, which moves the review_requests
// claim to B's job and rewrites its requester. The stall alerts still address
// A. Once implement runs are recorded, the earliest one's acting role, the
// same implementer the PR owner resolver names, wins over any requester.
func TestPullRequestAttributionIgnoresALaterReviewRerun3077(t *testing.T) {
	ctx := context.Background()
	store, err := dbtest.Open(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	exec := func(statement string) {
		t.Helper()
		if err := store.ExecForTest(ctx, statement); err != nil {
			t.Fatalf("seed: %v\n%s", err, statement)
		}
	}
	const subject = "acme/widget#7@head"
	exec(`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
		VALUES ('review-first', 'reviewer', 'review', 'cancelled', '{"review_requester":"enyo-worker"}', 'acme/widget', 7, '2026-12-09 05:00:00', '2026-12-09 05:05:00')`)
	if _, claimed, err := store.ClaimReviewRequest(ctx, subject, "review-first", "code", "enyo-worker", db.ReviewRequestOwner{}); err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	exec(`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
		VALUES ('review-rerun', 'reviewer', 'review', 'succeeded', '{"review_requester":"gitmoot"}', 'acme/widget', 7, '2026-12-09 09:14:00', '2026-12-09 09:20:00')`)
	if moved, err := store.ReplaceReviewRequestJob(ctx, subject, "review-first", "review-rerun", "gitmoot", db.ReviewRequestOwner{}); err != nil || !moved {
		t.Fatalf("supersede: %v %v", moved, err)
	}
	// A review recorded from a session names who performed it, not who asked:
	// even as the earliest review row it must not take the pull request. A
	// session row is known by its flag or, like db.IsSessionRecordedJob, its id.
	exec(`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at, externally_driven)
		VALUES ('session-review-reviewer-1', 'reviewer', 'review', 'succeeded', '{"acting_org_role":"recorder"}', 'acme/widget', 7, '2026-12-09 04:59:00', '2026-12-09 05:01:00', 1),
		       ('session-review-legacy-1', 'reviewer', 'review', 'succeeded', '{"acting_org_role":"legacy-recorder"}', 'acme/widget', 7, '2026-12-09 04:58:00', '2026-12-09 05:01:00', 0),
		       ('recorded-review-1', 'reviewer', 'review', 'succeeded', '{"acting_org_role":"flag-recorder"}', 'acme/widget', 7, '2026-12-09 04:57:00', '2026-12-09 05:01:00', 1)`)
	if role, err := pullRequestAttributedRole(ctx, store, "acme/widget", 7); err != nil || role != "enyo-worker" {
		t.Fatalf("attributed role = %q, %v; want the first review's requester enyo-worker", role, err)
	}

	// A direct review records only its acting role, which remote admission
	// claims under; superseding it must not redirect the pull request either.
	const directSubject = "acme/widget#8@head"
	exec(`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
		VALUES ('direct-first', 'reviewer', 'review', 'cancelled', '{"acting_org_role":"owner"}', 'acme/widget', 8, '2026-12-09 05:00:00', '2026-12-09 05:05:00')`)
	if _, claimed, err := store.ClaimReviewRequest(ctx, directSubject, "direct-first", "code", "owner", db.ReviewRequestOwner{}); err != nil || !claimed {
		t.Fatalf("claim direct: %v %v", claimed, err)
	}
	exec(`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
		VALUES ('direct-rerun', 'reviewer', 'review', 'succeeded', '{"acting_org_role":"lane"}', 'acme/widget', 8, '2026-12-09 09:14:00', '2026-12-09 09:20:00')`)
	if moved, err := store.ReplaceReviewRequestJob(ctx, directSubject, "direct-first", "direct-rerun", "lane", db.ReviewRequestOwner{}); err != nil || !moved {
		t.Fatalf("supersede direct: %v %v", moved, err)
	}
	if role, err := pullRequestAttributedRole(ctx, store, "acme/widget", 8); err != nil || role != "owner" {
		t.Fatalf("direct review attributed role = %q, %v; want the first review's acting role owner", role, err)
	}

	// A roleless review admitted before admission recorded its requester has
	// only its claim; superseding it keeps that requester on the old review.
	const rolelessSubject = "acme/widget#9@head"
	exec(`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
		VALUES ('roleless-first', 'remote-reviewer', 'review', 'succeeded', '{"repo":"acme/widget"}', 'acme/widget', 9, '2026-12-09 05:00:00', '2026-12-09 05:05:00')`)
	if _, claimed, err := store.ClaimReviewRequest(ctx, rolelessSubject, "roleless-first", "code", "remote-reviewer", db.ReviewRequestOwner{}); err != nil || !claimed {
		t.Fatalf("claim roleless: %v %v", claimed, err)
	}
	exec(`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
		VALUES ('roleless-rerun', 'remote-reviewer', 'review', 'succeeded', '{"acting_org_role":"lane"}', 'acme/widget', 9, '2026-12-09 09:14:00', '2026-12-09 09:20:00')`)
	before, err := store.GetJob(ctx, "roleless-first")
	if err != nil {
		t.Fatal(err)
	}
	if moved, err := store.ReplaceReviewRequestJob(ctx, rolelessSubject, "roleless-first", "roleless-rerun", "lane", db.ReviewRequestOwner{}); err != nil || !moved {
		t.Fatalf("supersede roleless: %v %v", moved, err)
	}
	if role, err := pullRequestAttributedRole(ctx, store, "acme/widget", 9); err != nil || role != "remote-reviewer" {
		t.Fatalf("roleless review attributed role = %q, %v; want its claim's requester remote-reviewer", role, err)
	}
	// The backfill is not a verdict: stall sweeps read updated_at as one.
	if after, err := store.GetJob(ctx, "roleless-first"); err != nil || after.UpdatedAt != before.UpdatedAt {
		t.Fatalf("superseded review updated_at = %v (%v), want it kept at %v", after.UpdatedAt, err, before.UpdatedAt)
	}

	exec(`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
		VALUES ('impl-7', 'worker', 'implement', 'succeeded', '{"acting_org_role":"builder"}', 'acme/widget', 7, '2026-12-09 04:00:00', '2026-12-09 04:30:00')`)
	exec(`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
		VALUES ('impl-7b', 'worker', 'implement', 'succeeded', '{"acting_org_role":"helper"}', 'acme/widget', 7, '2026-12-09 08:00:00', '2026-12-09 08:30:00')`)
	if role, err := pullRequestAttributedRole(ctx, store, "acme/widget", 7); err != nil || role != "builder" {
		t.Fatalf("attributed role = %q, %v; want the first implementer builder", role, err)
	}
}
