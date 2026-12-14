package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// #2850: a store at the previous schema upgrades through the real Open path to
// one where PullRequestJobAttribution seeks one pull request's jobs instead of
// reading every job in the repo. The attribution itself is unchanged.
func TestPullRequestJobAttributionSeeksThePullRequestAfterUpgrade(t *testing.T) {
	ctx := context.Background()
	released := migrationsBefore(t, "CREATE INDEX IF NOT EXISTS idx_jobs_repo_pr_created")
	path := filepath.Join(t.TempDir(), "previous.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	previous := &Store{db: raw}
	for version, migration := range released {
		if err := previous.applyMigration(ctx, version+1, migration); err != nil {
			t.Fatalf("applyMigration(%d): %v", version+1, err)
		}
	}
	seed := []string{
		`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
			VALUES ('impl-7', 'worker', 'implement', 'succeeded', '{"acting_org_role":"builder"}', 'acme/widget', 7, '2026-11-01 10:00:00', '2026-11-01 10:05:00')`,
		`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
			VALUES ('review-7', 'reviewer', 'review', 'succeeded', '{}', 'acme/widget', 7, '2026-11-01 11:00:00', '2026-11-01 11:05:00')`,
		`INSERT INTO jobs(id, agent, type, state, payload, repo, pull_request, created_at, updated_at)
			VALUES ('impl-8', 'worker', 'implement', 'succeeded', '{"acting_org_role":"other"}', 'acme/widget', 8, '2026-11-02 10:00:00', '2026-11-02 10:05:00')`,
		`INSERT INTO review_requests(job_id, purpose, requester, created_at, updated_at) VALUES ('review-7', 'code', 'lead', '2026-11-01 11:00:00', '2026-11-01 11:00:00')`,
	}
	for _, statement := range seed {
		if _, err := raw.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed previous-schema store: %v\n%s", err, statement)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close previous store: %v", err)
	}

	store, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatalf("upgrade through Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	got, err := store.PullRequestJobAttribution(ctx, "acme/widget", 7)
	if err != nil || got != (PullRequestAttribution{Implementer: "builder", Requester: "lead", ImplementAgent: "worker"}) {
		t.Fatalf("PullRequestJobAttribution after upgrade = %+v, %v; want builder / lead / worker", got, err)
	}
	// #2856: prior-verdict staging reads only the repo's review rows.
	reviews, err := store.ReviewJobPayloads(ctx, "acme/widget", func(ReviewJobKey) bool { return false }, func(ReviewJobKey, string) error { return nil })
	if err != nil || len(reviews) != 1 || reviews[0].ID != "review-7" {
		t.Fatalf("ReviewJobPayloads = %+v, %v; want only review-7", reviews, err)
	}

	plan := explainQueryPlan(t, store, pullRequestAttributionSQL, "acme/widget", 7, "acme/widget", 7)
	if strings.Contains(plan, "idx_jobs_repo (repo=?)") || strings.Contains(plan, "SCAN j") {
		t.Fatalf("attribution plan still reads the whole repo:\n%s", plan)
	}
	// The requester seeks one pull request's jobs in creation order, without a
	// sort; the implementer and its agent read implement jobs only, on their
	// partial index.
	if strings.Count(plan, "INDEX idx_jobs_repo_pr_created (repo=? AND pull_request=?)") != 1 ||
		strings.Count(plan, "INDEX idx_jobs_implement_repo_pr_created (repo=? AND pull_request=?)") != 2 ||
		strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("attribution plan does not seek the expected index in each subquery:\n%s", plan)
	}

	// Every read that keeps to one job type on repo + pull request stays on
	// that type's partial index; the general index would visit the PR's other
	// jobs to reject them.
	typed := []struct {
		name, query, index string
		args               []any
	}{
		{"acting-role selector", `SELECT COALESCE(` + pullRequestActingRoleSelector + `, '')
FROM (SELECT ? AS repo, ? AS pull_request) acting_scope`, "idx_jobs_implement_repo_pr_created", []any{"acme/widget", 7}},
		{"owner fallback", resolvePullRequestOwnerFallbackSQL, "idx_jobs_implement_repo_pr_created", []any{"acme/widget", 7, "", ""}},
		{"review jobs for pull requests", reviewJobsForPullRequestsSQL(2), "idx_jobs_review_repo_pr", []any{"acme/widget", 7, 8}},
		{"review jobs in task scope", reviewJobsInTaskScopeSQL(true), "idx_jobs_review_repo_pr", []any{"acme/widget", 7}},
		{"review jobs in repo task scope", reviewJobsInTaskScopeSQL(false), "idx_jobs_review_repo_pr", []any{"acme/widget"}},
		{"review job keys by repo", listReviewJobKeysSQL, "idx_jobs_review_repo_pr", []any{"acme/widget"}},
	}
	for _, tc := range typed {
		plan := explainQueryPlan(t, store, tc.query, tc.args...)
		if !strings.Contains(plan, "INDEX "+tc.index+" (") || strings.Contains(plan, "idx_jobs_repo_pr_created") {
			t.Fatalf("%s plan does not seek %s:\n%s", tc.name, tc.index, plan)
		}
	}
}
