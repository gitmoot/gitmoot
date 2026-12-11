//go:build e2e

package cli

import (
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/runtime"
)

// #3077: a roleless direct remote review names neither a requester nor an
// acting role, so admission claims its subject for the reviewer agent. That
// claim moves when a later review supersedes it; the pull request must stay
// attributed to the requester admission resolved, which the claim recorded on
// the review itself.
func TestRemoteReviewAdmissionKeepsARolelessRequesterAfterSupersede3077(t *testing.T) {
	f := newRemoteReviewAdmissionFixture(t, runtime.ShellRuntime)
	payload, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	if payload.ReviewRequester != "" || payload.ActingOrgRole != "" {
		t.Fatalf("fixture: review names requester %q / acting role %q, want neither", payload.ReviewRequester, payload.ActingOrgRole)
	}
	admitted, err := f.worker.admitRemoteReview(f.ctx, f.job, payload,
		runtime.Agent{Runtime: runtime.ShellRuntime}, execbackend.Remote, "", nil, nil)
	if !admitted || err != nil {
		t.Fatalf("admission = (%v, %v), want admitted", admitted, err)
	}

	key, err := db.ReviewRequestSubjectKey("owner/repo", 2238, f.head, db.DefaultReviewPurpose)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.ExecForTest(f.ctx, `INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
		VALUES ('lane-rerun', 'remote-review-agent', 'review', 'succeeded', '{"acting_org_role":"lane"}', 'owner/repo', 2238, '2999-01-01 00:00:00', '2999-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if moved, err := f.store.ReplaceReviewRequestJob(f.ctx, key, f.job.ID, "lane-rerun", "lane", db.ReviewRequestOwner{}); err != nil || !moved {
		t.Fatalf("supersede: %v %v", moved, err)
	}
	if role, err := pullRequestAttributedRole(f.ctx, f.store, "owner/repo", 2238); err != nil || role != f.job.Agent {
		t.Fatalf("attributed role = %q, %v; want the requester admission resolved, %q", role, err, f.job.Agent)
	}
}
