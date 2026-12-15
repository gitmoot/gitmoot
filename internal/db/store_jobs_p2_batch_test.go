package db

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// #3198: ListJobWorktreeClaims enforces the ownership predicate in SQL so
// ordinary shared-checkout rows and blank worktree_path/delegation_id rows are
// excluded before scanning into Go.
func TestListJobWorktreeClaimsFiltersUnownedRowsInSQL3198(t *testing.T) {
	ctx := context.Background()
	store := openStoreOperationsTestStore(t)

	seeds := []struct {
		id      string
		payload string
	}{
		{id: "del-owned", payload: `{"worktree_path":"/wt/del","delegation_id":"d1"}`},
		{id: "ro-owned", payload: `{"worktree_path":"/wt/ro","read_only_worktree":true}`},
		{id: "ordinary", payload: `{"worktree_path":"/wt/shared"}`},
		{id: "blank-path", payload: `{"worktree_path":"  \t ","delegation_id":"d2"}`},
		{id: "blank-del", payload: `{"worktree_path":"/wt/blank-del","delegation_id":"  "}`},
		{id: "invalid-json", payload: `{not-json`},
	}
	for _, s := range seeds {
		if err := store.CreateJob(ctx, Job{
			ID: s.id, Agent: "reviewer", Type: "review", State: "running", Payload: s.payload,
		}); err != nil {
			t.Fatalf("CreateJob(%s): %v", s.id, err)
		}
	}

	claims, err := store.ListJobWorktreeClaims(ctx)
	if err != nil {
		t.Fatalf("ListJobWorktreeClaims: %v", err)
	}
	var gotPaths []string
	for _, c := range claims {
		gotPaths = append(gotPaths, c.WorktreePath)
	}
	want := []string{"/wt/del", "/wt/ro"}
	if !slices.Equal(gotPaths, want) {
		t.Fatalf("ListJobWorktreeClaims paths = %v, want %v", gotPaths, want)
	}
}

// #3201: the per-PR scope is read on every poll and merge-gate pass, so it
// must seek the (repo, pull_request) indexes. A case-insensitive repo or a
// `pull_request <= 0` range turned it into a scan of the table or the repo.
func TestJobsForPullScopeSeeksRepoAndPullRequest3201(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	for name, query := range map[string]string{
		"ListReviewJobsForPullPoll": `SELECT id FROM jobs WHERE type = 'review' AND ` + jobsForPullScopeWhere + ` ORDER BY id`,
		"ListJobsForPull":           `SELECT id FROM jobs WHERE ` + jobsForPullScopeWhere + ` ORDER BY id`,
	} {
		plan := explainQueryPlan(t, store, query, "owner/repo", 7)
		if strings.Contains(plan, "SCAN jobs") || !strings.Contains(plan, "pull_request=?") {
			t.Errorf("%s plan does not seek (repo, pull_request):\n%s", name, plan)
		}
	}
}

// #3205: ReviewJobPayloads skips rows whose repo or type changed between
// listing and batch read while still seeking sqlite_autoindex_jobs_1.
func TestReviewJobPayloadsBatchScopesRepoAndTypeAndSeeksPrimaryIndex3205(t *testing.T) {
	ctx := context.Background()
	store := openStoreOperationsTestStore(t)

	// Seed reviewJobPayloadBatch+2 jobs so the last two land in the second
	// batch; mutating them during the first batch's visit (when no rows cursor
	// is open) exercises the window between listing and batch read.
	total := reviewJobPayloadBatch + 2
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("rev-%03d", i)
		if err := store.CreateJob(ctx, Job{
			ID: id, Agent: "rev", Type: "review", State: "succeeded",
			Payload: `{"repo":"acme/widget","pull_request":1}`,
		}); err != nil {
			t.Fatalf("CreateJob(%s): %v", id, err)
		}
	}
	movedRepoID := fmt.Sprintf("rev-%03d", total-2)
	movedTypeID := fmt.Sprintf("rev-%03d", total-1)

	// Verify the batch SQL seeks sqlite_autoindex_jobs_1 rather than scanning
	// the repo review index.
	plan := explainQueryPlan(t, store, reviewJobPayloadBatchSQL(3), "rev-000", movedRepoID, movedTypeID, "acme/widget")
	if !strings.Contains(plan, "sqlite_autoindex_jobs_1") {
		t.Fatalf("batch plan does not seek sqlite_autoindex_jobs_1:\n%s", plan)
	}
	if strings.Contains(plan, "idx_jobs_review_repo_pr") {
		t.Fatalf("batch plan scans idx_jobs_review_repo_pr instead of seeking by id:\n%s", plan)
	}

	mutated := false
	visited := map[string]bool{}
	_, err := store.ReviewJobPayloads(ctx, "acme/widget", func(key ReviewJobKey) bool {
		return true
	}, func(key ReviewJobKey, payload string) error {
		visited[key.ID] = true
		if !mutated {
			mutated = true
			if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET repo = 'other/repo' WHERE id = ?`, movedRepoID); err != nil {
				return fmt.Errorf("move repo: %w", err)
			}
			if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET type = 'ask' WHERE id = ?`, movedTypeID); err != nil {
				return fmt.Errorf("move type: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ReviewJobPayloads: %v", err)
	}
	if visited[movedRepoID] || visited[movedTypeID] {
		t.Fatalf("visited moved rows: movedRepo=%v movedType=%v (want both false)", visited[movedRepoID], visited[movedTypeID])
	}
	if len(visited) != reviewJobPayloadBatch {
		t.Fatalf("visited %d rows, want %d", len(visited), reviewJobPayloadBatch)
	}
}
