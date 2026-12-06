package db

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// agedDelegationReclaimOracleSQL is AgedDelegationReclaimCandidates' query as
// it stood before #2951, when job_wt parsed every payload. The rewrite must
// return the same rows in the same order.
const agedDelegationReclaimOracleSQL = `
		WITH job_wt AS MATERIALIZED (
			SELECT id, state, lifecycle_generation,
			       COALESCE(json_extract(payload, '$.repo'), '') AS repo,
			       unixepoch(COALESCE(NULLIF(updated_at, ''), created_at)) AS ts,
			       json_extract(payload, '$.worktree_path') AS worktree_path,
			       COALESCE(json_extract(payload, '$.delegation_id'), '') AS delegation_id,
			       COALESCE(json_extract(payload, '$.read_only_worktree'), 0) AS read_only_worktree,
			       COALESCE(json_extract(payload, '$.fix_worktree'), 0) AS fix_worktree
			FROM jobs
			WHERE json_valid(payload)
		), cleanup_wt AS MATERIALIZED (
			SELECT j.*, obligation.resource_id,
			       obligation.lifecycle_generation AS cleanup_generation,
			       obligation.state AS cleanup_state, obligation.next_attempt_at,
			       CASE WHEN obligation.resource_id IS NULL
			                  OR obligation.lifecycle_generation < j.lifecycle_generation THEN j.ts
			            WHEN obligation.lifecycle_generation = j.lifecycle_generation
			                  THEN unixepoch(obligation.terminal_at) END AS terminal_ts
			FROM job_wt j
			LEFT JOIN cleanup_obligations obligation
			  ON obligation.owner_job_id = j.id
			 AND obligation.expected_path = j.worktree_path
		)
		SELECT id, repo FROM (
		SELECT j.id, j.repo,
		       CASE WHEN j.cleanup_generation = j.lifecycle_generation
		            THEN COALESCE(unixepoch(j.next_attempt_at), j.terminal_ts)
		            ELSE j.terminal_ts END AS due,
		       ROW_NUMBER() OVER (PARTITION BY j.repo ORDER BY
		            CASE WHEN j.cleanup_generation = j.lifecycle_generation
		                 THEN COALESCE(unixepoch(j.next_attempt_at), j.terminal_ts)
		                 ELSE j.terminal_ts END, j.id) AS repo_rank
		FROM cleanup_wt j
		WHERE j.state IN ('succeeded', 'failed', 'cancelled')
		  AND j.terminal_ts <= unixepoch(?)
		  AND COALESCE(j.worktree_path, '') <> ''
		  AND (j.delegation_id <> '' OR j.read_only_worktree = 1 OR j.fix_worktree = 1)
		  AND NOT EXISTS (
			SELECT 1 FROM cleanup_wt owner
			WHERE owner.id <> j.id
			  AND owner.worktree_path = j.worktree_path
			  AND (owner.state NOT IN ('succeeded', 'failed', 'cancelled')
			       OR owner.terminal_ts IS NULL
			       OR owner.terminal_ts > unixepoch(?))
		  )
		  AND (j.resource_id IS NOT NULL OR NOT EXISTS (
			SELECT 1 FROM job_events e
			WHERE e.job_id = j.id
			  AND e.kind IN ('delegation_worktree_removed', 'delegation_worktree_reclaimed_ttl')
		  ))
		  AND (j.resource_id IS NULL OR j.cleanup_generation < j.lifecycle_generation OR (
			j.cleanup_state IN ('pending', 'retryable')
			AND unixepoch(j.next_attempt_at) <= unixepoch('now')
		  ))
		)
		WHERE repo_rank <= ?
		ORDER BY due, id`

// #2951: seeded stores mixing every input the query branches on (job and
// obligation state, generation and age, removal events, shared paths, flags,
// repos, and payloads whose hint is a path, '?', or absent, including invalid
// JSON and non-string paths) must give the oracle's exact ordered result at
// each window size.
func TestAgedDelegationReclaimHintMatchesPayloadParse2951(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	cutoff := now.Add(-72 * time.Hour).Format("2006-01-02 15:04:05")
	stamps := []time.Time{now.Add(-96 * time.Hour), now.Add(-72*time.Hour - time.Minute), now.Add(-time.Hour)}
	states := []string{"succeeded", "succeeded", "failed", "cancelled", "running", "blocked", "queued"}
	candidates, clipped := 0, 0
	for seed := int64(1); seed <= 24; seed++ {
		rng := rand.New(rand.NewSource(seed))
		store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
		if err != nil {
			t.Fatal(err)
		}
		pick := func(n int) int { return rng.Intn(n) }
		for i := 0; i < 60; i++ {
			id := fmt.Sprintf("job-%02d", i)
			path := fmt.Sprintf("/w/%d", pick(50))
			fields := []string{}
			if pick(5) > 0 {
				fields = append(fields, fmt.Sprintf(`"repo":"o/r%d"`, pick(3)))
			}
			switch pick(4) {
			case 0:
				fields = append(fields, fmt.Sprintf(`"delegation_id":"d%d"`, i))
			case 1:
				fields = append(fields, `"read_only_worktree":true`)
			case 2:
				fields = append(fields, `"fix_worktree":true`)
			}
			var payload string
			switch pick(10) {
			case 0: // no path: NULL hint
				payload = "{" + strings.Join(fields, ",") + "}"
			case 1: // case variant: '?' hint, json_extract reads the exact key
				payload = "{" + strings.Join(append(fields, fmt.Sprintf(`"worktree_path":%q,"Worktree_Path":"/w/x"`, path)), ",") + "}"
			case 2: // non-string path: '?' hint
				payload = "{" + strings.Join(append(fields, `"worktree_path":5`), ",") + "}"
			case 3: // invalid JSON mentioning the key: '?' hint
				payload = `{"worktree_path":"` + path + `"`
			case 4: // empty path: '' hint
				payload = "{" + strings.Join(append(fields, `"worktree_path":""`), ",") + "}"
			case 5: // key spelled only with an escape: json_extract reads it (#2951 review r1)
				payload = "{" + strings.Join(append(fields, fmt.Sprintf(`"\u0077orktree_path":%q`, path)), ",") + "}"
			case 6: // KELVIN SIGN key: encoding/json folds it, json_extract does not
				payload = "{" + strings.Join(append(fields, fmt.Sprintf(`"wor\u212atree_path":%q`, path)), ",") + "}"
			default:
				payload = "{" + strings.Join(append(fields, fmt.Sprintf(`"worktree_path":%q`, path)), ",") + "}"
			}
			state := states[pick(len(states))]
			if err := store.CreateJob(ctx, Job{ID: id, Agent: "a", Type: "implement", State: state, Payload: "{}"}); err != nil {
				t.Fatal(err)
			}
			stamp := stamps[pick(len(stamps))].Format("2006-01-02 15:04:05")
			if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET payload = ?, updated_at = ?, lifecycle_generation = ? WHERE id = ?`,
				payload, stamp, pick(2), id); err != nil {
				t.Fatal(err)
			}
			obligationPath := path
			if pick(6) == 0 {
				obligationPath = "/w/other"
			}
			switch pick(5) {
			case 0: // no obligation
				if _, err := store.db.ExecContext(ctx, `DELETE FROM cleanup_obligations WHERE owner_job_id = ?`, id); err != nil {
					t.Fatal(err)
				}
			case 1:
				if _, err := store.MarkCleanupObligationRemoved(ctx, id, obligationPath, now); err != nil {
					t.Fatal(err)
				}
			case 2:
				next := now.Add(time.Duration(pick(3)-1) * time.Hour)
				if _, err := store.DeferCleanupObligation(ctx, id, obligationPath, CleanupReasonTerminalDeferred, now, next); err != nil {
					t.Fatal(err)
				}
			default:
				if _, err := store.EnsureCleanupObligation(ctx, id, obligationPath, now); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.db.ExecContext(ctx, `UPDATE cleanup_obligations SET lifecycle_generation = ?, terminal_at = ? WHERE owner_job_id = ?`,
				pick(3), stamps[pick(len(stamps))].Format(time.RFC3339Nano), id); err != nil {
				t.Fatal(err)
			}
			if pick(4) == 0 {
				kind := []string{"delegation_worktree_removed", "delegation_worktree_reclaimed_ttl", "other"}[pick(3)]
				if err := store.AddJobEvent(ctx, JobEvent{JobID: id, Kind: kind, Message: "m"}); err != nil {
					t.Fatal(err)
				}
			}
		}
		var sizes []int
		for _, limit := range []int{1, 2, delegationWorktreeReclaimCandidateLimit} {
			want := agedCandidateRows(t, store, agedDelegationReclaimOracleSQL, cutoff, cutoff, limit)
			got := agedCandidateRows(t, store, agedDelegationReclaimCandidatesSQL, cutoff, cutoff, limit)
			if !slices.Equal(got, want) {
				t.Fatalf("seed %d limit %d: got %v, want %v", seed, limit, got, want)
			}
			sizes = append(sizes, len(want))
		}
		candidates += sizes[2]
		if sizes[0] < sizes[2] {
			clipped++
		}
		store.Close()
	}
	// The comparison proves nothing unless candidates exist and the
	// per-repository window actually drops some of them.
	if candidates < 24 || clipped < 6 {
		t.Fatalf("seeds produced %d candidates and %d clipped windows; want at least 24 and 6", candidates, clipped)
	}
}

// #2951: the path comes from the hint index, not from a scan of every payload.
func TestAgedDelegationReclaimReadsHintIndex2951(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	plan := explainPlan(t, store, agedDelegationReclaimCandidatesSQL, "2026-01-01 00:00:00", "2026-01-01 00:00:00", 64)
	if !strings.Contains(plan, "idx_jobs_worktree_ref_hint") || strings.Contains(plan, "SCAN jobs\n") {
		t.Fatalf("aged reclaim does not read the hint index:\n%s", plan)
	}
}

// #2951 review r1: a store migrated before #2951 holds NULL hints for keys the
// LIKE missed. The upgrade must rewrite exactly those to '?', so the aged
// reclaim query sees them, and leave every other hint alone.
func TestWorktreeRefHintUpgradeAdmitsEscapedKeys2951(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "previous-release.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	previous := &Store{db: raw}
	for version, migration := range migrationsBefore(t, "DROP TRIGGER IF EXISTS jobs_worktree_ref_hint_insert") {
		if err := previous.applyMigration(ctx, version+1, migration); err != nil {
			_ = raw.Close()
			t.Fatalf("applyMigration(%d): %v", version+1, err)
		}
	}
	payloads := map[string]string{
		"escaped": `{"\u0077orktree_path":"/w/escaped","delegation_id":"d"}`,
		"kelvin":  `{"wor\u212atree_path":"/w/kelvin"}`,
		"plain":   `{"worktree_path":"/w/plain"}`,
		"none":    `{"prompt":"\u003chello\u003e"}`,
	}
	for id, payload := range payloads {
		if _, err := raw.ExecContext(ctx, `INSERT INTO jobs (id, agent, type, state, payload, created_at, updated_at)
			VALUES (?, 'a', 'implement', 'succeeded', ?, '2026-01-01 00:00:00', '2026-01-01 00:00:00')`, id, payload); err != nil {
			_ = raw.Close()
			t.Fatal(err)
		}
	}
	hints := func(db *sql.DB) map[string]string {
		t.Helper()
		out := map[string]string{}
		for id := range payloads {
			var hint sql.NullString
			if err := db.QueryRowContext(ctx, `SELECT worktree_ref_hint FROM jobs WHERE id = ?`, id).Scan(&hint); err != nil {
				t.Fatal(err)
			}
			out[id] = hint.String
			if !hint.Valid {
				out[id] = "NULL"
			}
		}
		return out
	}
	before := hints(raw)
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if before["escaped"] != "NULL" || before["kelvin"] != "NULL" {
		t.Fatalf("the previous release already admits escaped keys, so this test proves nothing: %v", before)
	}
	store, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	want := map[string]string{"escaped": "?", "kelvin": "?", "plain": "/w/plain", "none": "NULL"}
	if got := hints(store.db); !maps.Equal(got, want) {
		t.Fatalf("hints after upgrade = %v, want %v", got, want)
	}
	ids, err := candidateJobIDs(store.AgedDelegationReclaimCandidates(ctx, time.Now().UTC()))
	if err != nil || !slices.Contains(ids, "escaped") {
		t.Fatalf("aged reclaim after upgrade = %v, %v; want the escaped-key job", ids, err)
	}
}

func agedCandidateRows(t *testing.T, store *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := store.db.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, repo string
		if err := rows.Scan(&id, &repo); err != nil {
			t.Fatal(err)
		}
		out = append(out, id+"|"+repo)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
