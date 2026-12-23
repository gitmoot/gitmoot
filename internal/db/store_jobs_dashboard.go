package db

import (
	"context"
	"strings"
)

// dashboardAttentionIDBatchSize bounds the IN (...) clause of
// ListDashboardAttentionJobs so a home with hundreds of stale open gates stays
// well below SQLite's bind-parameter limit (#3073).
const dashboardAttentionIDBatchSize = 500

// DashboardAttentionJobRow is the payload-slim projection consumed by the web
// dashboard's Attention endpoint (#3073). It carries only the scalar columns
// and three payload-derived values (instructions prefix, repo, pull_request)
// needed to build an AttentionGate, without materializing jobs.payload.
type DashboardAttentionJobRow struct {
	ID           string
	Agent        string
	State        string
	Instructions string
	Repo         string
	PullRequest  int
}

// ListDashboardAttentionJobs returns the DashboardAttentionJobRow projection
// for the requested job IDs only, without scanning unrelated jobs or loading
// full payloads (#3073). Current rows use the denormalized repo/pull_request
// columns; legacy rows fall back to guarded json_extract. Each payload field
// is extracted independently: malformed JSON or a wrong-typed key yields the
// zero value for that field without failing the row or discarding other valid
// keys. Missing IDs are omitted.
func (s *Store) ListDashboardAttentionJobs(ctx context.Context, ids []string) ([]DashboardAttentionJobRow, error) {
	if len(ids) == 0 {
		return []DashboardAttentionJobRow{}, nil
	}
	out := make([]DashboardAttentionJobRow, 0, len(ids))
	for start := 0; start < len(ids); start += dashboardAttentionIDBatchSize {
		end := start + dashboardAttentionIDBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		placeholders := make([]string, len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			placeholders[i] = "?"
			args[i] = id
		}
		query := `SELECT id, agent, state,
			` + dashboardInstructionsPrefixSQL("payload") + `,
			` + dashboardRepoSQL("repo", "payload") + `,
			` + dashboardPullRequestSQL("pull_request", "payload") + `
		FROM jobs
		WHERE id IN (` + strings.Join(placeholders, ",") + `)
		ORDER BY id`
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var item DashboardAttentionJobRow
			if err := rows.Scan(&item.ID, &item.Agent, &item.State, &item.Instructions, &item.Repo, &item.PullRequest); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, item)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// DashboardAgentJobRow is the payload-free projection consumed by the web
// dashboard's Agents and Agent endpoints (#3073). Per-agent job tallies and
// last-active timestamps only read these three scalar columns.
type DashboardAgentJobRow struct {
	Agent     string
	State     string
	UpdatedAt string
}

// ListDashboardAgentJobs returns the scalar columns needed to aggregate
// per-agent job counts and last-active times for every job without reading
// jobs.payload (#3073).
func (s *Store) ListDashboardAgentJobs(ctx context.Context) ([]DashboardAgentJobRow, error) {
	out, err := queryList(ctx, s.db, `SELECT agent, state, updated_at FROM jobs ORDER BY id`, nil,
		func(row rowScanner) (DashboardAgentJobRow, error) {
			var item DashboardAgentJobRow
			err := row.Scan(&item.Agent, &item.State, &item.UpdatedAt)
			return item, err
		})
	return emptyIfNil(out), err
}

// ListDashboardAgentJobsFor returns the scalar columns for jobs whose
// ASCII-trimmed agent name matches name, without reading jobs.payload (#3073).
// Uses the same ASCII whitespace set as Go's strings.TrimSpace on ASCII inputs
// so Agents() and Agent(name) count the same rows (#3202).
func (s *Store) ListDashboardAgentJobsFor(ctx context.Context, name string) ([]DashboardAgentJobRow, error) {
	out, err := queryList(ctx, s.db,
		`SELECT agent, state, updated_at FROM jobs WHERE trim(agent, `+dashboardASCIIWhitespaceSQL+`) = ? ORDER BY id`,
		[]any{strings.TrimSpace(name)},
		func(row rowScanner) (DashboardAgentJobRow, error) {
			var item DashboardAgentJobRow
			err := row.Scan(&item.Agent, &item.State, &item.UpdatedAt)
			return item, err
		})
	return emptyIfNil(out), err
}

// DashboardChartJobRow is the payload-slim projection consumed by the web
// dashboard's Charts endpoint (#3073). It omits jobs.payload and projects only
// the repo and ephemeral.runtime fields that buildCharts reads.
type DashboardChartJobRow struct {
	Agent            string
	State            string
	Repo             string
	EphemeralRuntime string
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	CreatedAt        string
}

// ListDashboardChartJobs returns jobs in id order with only the fields
// buildCharts aggregates, avoiding materializing jobs.payload in Go (#3073).
// Repo prefers the denormalized jobs.repo column and falls back to guarded
// json_extract for legacy rows. EphemeralRuntime is the payload's
// ephemeral.runtime; the caller prefers the registered agent runtime over it,
// as resolveJobRuntime does.
func (s *Store) ListDashboardChartJobs(ctx context.Context) ([]DashboardChartJobRow, error) {
	out, err := queryList(ctx, s.db, `SELECT j.agent, j.state,
		`+dashboardRepoSQL("j.repo", "j.payload")+`,
		`+dashboardPayloadTextSQL("j.payload", "ephemeral.runtime")+`,
		j.input_tokens, j.output_tokens, j.cache_read_tokens, j.cache_write_tokens, j.created_at
	FROM jobs j
	ORDER BY j.id`, nil, func(row rowScanner) (DashboardChartJobRow, error) {
		var item DashboardChartJobRow
		err := row.Scan(&item.Agent, &item.State, &item.Repo, &item.EphemeralRuntime, &item.InputTokens, &item.OutputTokens, &item.CacheReadTokens, &item.CacheWriteTokens, &item.CreatedAt)
		return item, err
	})
	return emptyIfNil(out), err
}

// DashboardSnapshotActiveJobRow is the payload-slim projection for in-flight
// (queued/running) jobs in the one-shot CLI dashboard snapshot (#3073).
type DashboardSnapshotActiveJobRow struct {
	ID    string
	Agent string
	Type  string
	State string
	Repo  string
}

// ListDashboardSnapshotActiveJobs returns queued and running jobs in id order
// without loading full payloads (#3073). Each state is its own arm so SQLite's
// partial indexes bound the read; repo uses the denormalized column with a
// guarded json_extract fallback for legacy rows.
func (s *Store) ListDashboardSnapshotActiveJobs(ctx context.Context) ([]DashboardSnapshotActiveJobRow, error) {
	repoExpr := dashboardRepoSQL("repo", "payload")
	out, err := queryList(ctx, s.db, `SELECT id, agent, type, state, `+repoExpr+`
	FROM jobs WHERE state = 'queued'
	UNION ALL
	SELECT id, agent, type, state, `+repoExpr+`
	FROM jobs WHERE state = 'running'
	ORDER BY id`, nil, func(row rowScanner) (DashboardSnapshotActiveJobRow, error) {
		var item DashboardSnapshotActiveJobRow
		err := row.Scan(&item.ID, &item.Agent, &item.Type, &item.State, &item.Repo)
		return item, err
	})
	return emptyIfNil(out), err
}
