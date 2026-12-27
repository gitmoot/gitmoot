package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// rootIDFromPayload extracts the payload's root_job_id (the engine's rootJobID()
// value source of truth) from a job payload JSON string. A malformed or
// root_job_id-less payload yields "", and jobRootID then self-roots the row to
// its job id, matching rootJobID()'s fallback (#420).
func rootIDFromPayload(payload string) string {
	var p struct {
		RootJobID string `json:"root_job_id"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return ""
	}
	return p.RootJobID
}

type jobPayloadProjection struct {
	WorkflowID string `json:"workflow_id"`
	Repo       string `json:"repo"`
	// DispatchedBy denormalizes payload.dispatched_by onto the indexed
	// jobs.dispatched_by column (#1967). Projecting it here rather than reading
	// job.DispatchedBy is what makes attribution unforgettable: all four INSERT
	// paths already derive their denormalized columns from the payload, so a
	// caller that hand-builds a db.Job (the high-risk review coordinator does)
	// cannot land an attributed payload behind an unattributed row.
	DispatchedBy           string          `json:"dispatched_by"`
	PullRequest            int             `json:"pull_request"`
	BlockerRetryAt         string          `json:"blocker_retry_at"`
	BlockerSuggestedAction string          `json:"blocker_suggested_action"`
	Result                 json.RawMessage `json:"result"`
	// RootJobID is rootIDFromPayload's answer, kept beside repo so every payload
	// writer re-projects jobs.root_id from the same decode as the payload it
	// stores (#2735: the scheduler's session listing filters on that column).
	RootJobID string `json:"root_job_id"`
	// Model is the selected/fallback model in payload.model, and ExecutedModel
	// is the model actually resolved at successful delivery (#3089). Every
	// payload writer re-projects jobs.model from ExecutedModel (preferred) or
	// Model when non-empty so fallbacks, cooldown moves, and unpinned default
	// deliveries never leave a stale enqueue-time model behind.
	Model         string `json:"model"`
	ExecutedModel string `json:"executed_model"`
}

func jobModel(p jobPayloadProjection) string {
	if executed := strings.TrimSpace(p.ExecutedModel); executed != "" {
		return executed
	}
	return strings.TrimSpace(p.Model)
}

func jobProjectionFromPayload(payload string) jobPayloadProjection {
	var p jobPayloadProjection
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		// A type error elsewhere in the payload must not drop the root the
		// narrower rootIDFromPayload decode still finds.
		return jobPayloadProjection{RootJobID: rootIDFromPayload(payload)}
	}
	return p
}

// jobRootID is job id's effective session root under its payload projection
// p: the payload's root_job_id when set, else the job itself (the engine's
// rootJobID() rule, #420). It is that rule's one spelling: every writer of
// jobs.root_id and the startup repair bind its value (#2735).
func jobRootID(id string, p jobPayloadProjection) string {
	if p.RootJobID != "" {
		return p.RootJobID
	}
	return id
}

// writeJobScope sets job id's repo, pull_request, root_id, and non-empty model
// from payload, the payload the row now holds, for a writer that changed the
// row in tx without binding them. The repo poll scopes by repo and
// pull_request together (#3073), so they are re-projected together.
func writeJobScope(ctx context.Context, tx *sql.Tx, id, payload string) error {
	projection := jobProjectionFromPayload(payload)
	_, err := tx.ExecContext(ctx, `UPDATE jobs SET repo = ?, pull_request = ?, root_id = ?, model = COALESCE(NULLIF(?, ''), model) WHERE id = ?`,
		projection.Repo, projection.PullRequest, jobRootID(id, projection), jobModel(projection), id)
	return err
}

// updateJobState runs query, a state-only UPDATE of job id to state `to`, in
// tx and reports whether it moved the row. When the row enters queued, the
// statement also returns the payload (RETURNING) and repo and root_id are
// re-projected from it in tx: the scoped queue listing trusts both columns
// (#2735), and a state-only transition can queue a row from any state,
// including a terminal one the startup repair skips, so the store re-projects
// here rather than relying on every caller to have rewritten the payload. Any
// other target state is a plain UPDATE.
func updateJobState(ctx context.Context, tx *sql.Tx, id, to, query string, args ...any) (bool, error) {
	if to != "queued" {
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return false, err
		}
		affected, err := result.RowsAffected()
		return affected > 0, err
	}
	var payload string
	if err := tx.QueryRowContext(ctx, query+` RETURNING payload`, args...).Scan(&payload); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, writeJobScope(ctx, tx, id, payload)
}

func jobResultHashFromPayload(payload string) string {
	projection := jobProjectionFromPayload(payload)
	raw := bytes.TrimSpace(projection.Result)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err == nil {
		raw = compact.Bytes()
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *Store) CreateJob(ctx context.Context, job Job) error {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return fenceErr
	}
	defer releaseLifecycle()
	// root_id is a denormalized index of the engine's rootJobID() rule (#420),
	// bound from jobRootID so the invariant (payload root when set, else
	// self-root) holds regardless of caller. payload.RootJobID stays the value
	// source of truth.
	// The type is stored canonically (#2859): indexed reads match it exactly.
	job.Type = strings.TrimSpace(job.Type)
	projection := jobProjectionFromPayload(job.Payload)
	_, err := s.db.ExecContext(ctx, `INSERT INTO jobs(id, agent, type, state, payload, model, result_hash, parent_job_id, delegation_id, delegation_depth, delegated_by, dispatched_by, root_id, workflow_id, repo, pull_request, blocker_retry_at, blocker_suggested_action, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)`,
		job.ID, job.Agent, job.Type, job.State, job.Payload, job.Model,
		jobResultHashFromPayload(job.Payload),
		job.ParentJobID, job.DelegationID, job.DelegationDepth, job.DelegatedBy, projection.DispatchedBy,
		jobRootID(job.ID, projection), projection.WorkflowID, projection.Repo, projection.PullRequest,
		projection.BlockerRetryAt, projection.BlockerSuggestedAction)
	return annotateJobInsertConflict(job.ID, err)

}

func (s *Store) CreateJobWithEvent(ctx context.Context, job Job, event JobEvent, additionalEvents ...JobEvent) error {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := createJobWithEventTx(ctx, tx, s, job, event, additionalEvents...); err != nil {
		return err
	}
	return tx.Commit()

}

// createJobWithEventTx is the shared insert body, so the ownership-bound variant
// below cannot drift from the plain one.
//
// See CreateJob: the same COALESCE(NULLIF(?,”), ?) bound to (payload.RootJobID,
// job.ID) denormalizes the rootJobID() rule onto the indexed root_id column.
func createJobWithEventTx(ctx context.Context, tx *sql.Tx, s *Store, job Job, event JobEvent, additionalEvents ...JobEvent) error {
	job.Type = strings.TrimSpace(job.Type)
	projection := jobProjectionFromPayload(job.Payload)
	if _, err := tx.ExecContext(ctx, `INSERT INTO jobs(id, agent, type, state, payload, model, result_hash, parent_job_id, delegation_id, delegation_depth, delegated_by, dispatched_by, root_id, workflow_id, repo, pull_request, blocker_retry_at, blocker_suggested_action, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)`,
		job.ID, job.Agent, job.Type, job.State, job.Payload, job.Model,
		jobResultHashFromPayload(job.Payload),
		job.ParentJobID, job.DelegationID, job.DelegationDepth, job.DelegatedBy, projection.DispatchedBy,
		jobRootID(job.ID, projection), projection.WorkflowID, projection.Repo, projection.PullRequest,
		projection.BlockerRetryAt, projection.BlockerSuggestedAction); err != nil {
		return annotateJobInsertConflict(job.ID, err)
	}
	if event.JobID == "" {
		event.JobID = job.ID
	}
	// The runtime column travels here too. Carrying it on AddJobEvent and not on
	// this transactional twin is the "correct where installed, absent at the next
	// call site" shape, and it is a gap in my own #1534 change: a caller creating
	// a job together with its runtime-selection event would have lost the
	// structured value and fallen back to the registry default, which is the
	// misattribution #1534 exists to stop.
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message, runtime, provider) VALUES (?, ?, ?, ?, ?)`, event.JobID, event.Kind, event.Message, event.Runtime, event.Provider); err != nil {
		return err
	}
	for _, additional := range additionalEvents {
		additional.JobID = job.ID
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message, runtime, provider) VALUES (?, ?, ?, ?, ?)`, additional.JobID, additional.Kind, additional.Message, additional.Runtime, additional.Provider); err != nil {
			return err
		}
	}
	return resolveAwaitedReviewFactTx(ctx, tx, job.ID, job.Agent, job.Type, job.State, job.Payload, 0, s.blockingSeverityFor, time.Now().UTC())
}

// CreateExternallyDrivenJobWithEvent creates a session job (#657) whose execution
// happens OUTSIDE the engine: it sets externally_driven = 1 so the daemon's
// queued selector never claims it and the engine lease reaper skips it. It
// mirrors CreateJobWithEvent (same root_id denormalization, same in-tx event) but
// stamps the extra column; the caller supplies job.State = 'running' so the job
// is created directly running, never queued. This is the ONLY insert site that
// sets externally_driven — every other job insert leaves it at its DEFAULT 0, so
// the normal dispatch path is byte-identical.
func (s *Store) CreateExternallyDrivenJobWithEvent(ctx context.Context, job Job, event JobEvent, extraEvents ...JobEvent) error {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	job.Type = strings.TrimSpace(job.Type)
	projection := jobProjectionFromPayload(job.Payload)
	if _, err := tx.ExecContext(ctx, `INSERT INTO jobs(id, agent, type, state, payload, model, result_hash, parent_job_id, delegation_id, delegation_depth, delegated_by, dispatched_by, root_id, workflow_id, repo, pull_request, blocker_retry_at, blocker_suggested_action, externally_driven, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, CURRENT_TIMESTAMP)`,
		job.ID, job.Agent, job.Type, job.State, job.Payload, job.Model,
		jobResultHashFromPayload(job.Payload),
		job.ParentJobID, job.DelegationID, job.DelegationDepth, job.DelegatedBy, projection.DispatchedBy,
		jobRootID(job.ID, projection), projection.WorkflowID, projection.Repo, projection.PullRequest,
		projection.BlockerRetryAt, projection.BlockerSuggestedAction); err != nil {
		return err
	}
	if event.JobID == "" {
		event.JobID = job.ID
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, event.JobID, event.Kind, event.Message); err != nil {
		return err
	}
	for _, extra := range extraEvents {
		if extra.JobID == "" {
			extra.JobID = job.ID
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, extra.JobID, extra.Kind, extra.Message); err != nil {
			return err
		}
	}
	return tx.Commit()

}

// JobCreatedAt returns a job's created_at timestamp string (SQLite UTC format,
// "2006-01-02 15:04:05"). Used by the delegation wall-clock backstop to measure a
// tree's age from its root job. Returns sql.ErrNoRows if the job is unknown.
func (s *Store) JobCreatedAt(ctx context.Context, id string) (string, error) {
	var createdAt string
	row := s.db.QueryRowContext(ctx, `SELECT created_at FROM jobs WHERE id = ?`, id)
	if err := row.Scan(&createdAt); err != nil {
		return "", err
	}
	return createdAt, nil
}

func (s *Store) GetJob(ctx context.Context, id string) (Job, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, agent, type, state, payload, model, parent_job_id, delegation_id, delegation_depth, delegated_by, dispatched_by, workflow_id, root_killed, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, updated_at, created_at, externally_driven, lifecycle_generation FROM jobs WHERE id = ?`, id)
	var job Job
	if err := row.Scan(&job.ID, &job.Agent, &job.Type, &job.State, &job.Payload, &job.Model, &job.ParentJobID, &job.DelegationID, &job.DelegationDepth, &job.DelegatedBy, &job.DispatchedBy, &job.WorkflowID, &job.RootKilled, &job.InputTokens, &job.OutputTokens, &job.CacheReadTokens, &job.CacheWriteTokens, &job.UpdatedAt, &job.CreatedAt, &job.ExternallyDriven, &job.LifecycleGeneration); err != nil {
		return Job{}, err
	}
	return job, nil
}

// pullRequestActingRoleSelector is the one SQL rule for "who implemented this
// PR": the trimmed acting_org_role on the earliest (created_at, id) implement job
// for acting_scope.repo + acting_scope.pull_request whose payload carries a
// non-empty acting_org_role. It is a correlated scalar subquery (NULL when
// unattributed), so callers must expose an `acting_scope` row with `repo` and
// `pull_request` columns. PullRequestActingRole binds a single scope;
// ListDashboardTasks evaluates it once per distinct in-scope PR in one bulk read.
// INDEXED BY keeps it on the implement-only partial index: idx_jobs_repo_pr_created
// (#2850) also seeks repo + PR, but would visit the PR's review jobs to reject them.
const pullRequestActingRoleSelector = `(SELECT trim(json_extract(ar.payload, '$.acting_org_role'))
	FROM jobs ar INDEXED BY idx_jobs_implement_repo_pr_created
	WHERE ar.repo = acting_scope.repo AND ar.pull_request = acting_scope.pull_request
		AND ar.type = 'implement'
		AND json_valid(ar.payload)
		AND json_type(ar.payload, '$.acting_org_role') = 'text'
		AND trim(json_extract(ar.payload, '$.acting_org_role')) != ''
	ORDER BY ar.created_at, ar.id
	LIMIT 1)`

// PullRequestActingRole returns the acting org role recorded on the earliest
// (created_at, id) implement job for repo + pull request whose payload carries
// acting_org_role (written by `gitmoot job record --acting-role`). It is keyed
// by repo + PR only: seats pass free-form or empty task ids, so a task filter
// misses most attributed PRs. An unattributed PR is ("", nil).
func (s *Store) PullRequestActingRole(ctx context.Context, repo string, pullRequest int) (string, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" || pullRequest <= 0 {
		return "", nil
	}
	var role string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(`+pullRequestActingRoleSelector+`, '')
FROM (SELECT ? AS repo, ? AS pull_request) acting_scope`, repo, pullRequest).Scan(&role)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(role), nil
}

// ListPullRequestsByActingRole returns distinct (repo, pull_request) pairs from
// jobs whose payload acting_org_role matches role (case-insensitively) and whose
// pull_request is positive, ordered by lower(repo), pull_request.
func (s *Store) ListPullRequestsByActingRole(ctx context.Context, role string) ([]PullRequestRef, error) {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT trim(repo), pull_request
FROM jobs
WHERE pull_request > 0
	AND trim(repo) != ''
	AND json_valid(payload)
	AND json_type(payload, '$.acting_org_role') = 'text'
	AND lower(trim(json_extract(payload, '$.acting_org_role'))) = ?
ORDER BY lower(trim(repo)), pull_request`, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type key struct {
		repoLower string
		pr        int64
	}
	seen := make(map[key]struct{})
	var refs []PullRequestRef
	for rows.Next() {
		var ref PullRequestRef
		if err := rows.Scan(&ref.Repo, &ref.Number); err != nil {
			return nil, err
		}
		k := key{repoLower: strings.ToLower(ref.Repo), pr: ref.Number}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

// ResolvePullRequestOwner returns the strongest stored org owner for one pull
// request task. The PR implementer's acting role (PullRequestActingRole) wins,
// then the earliest implementing agent for the task. An unresolved owner is
// ("", nil).
func (s *Store) ResolvePullRequestOwner(
	ctx context.Context,
	repo string,
	pullRequest int,
	taskID string,
) (string, error) {
	repo = strings.TrimSpace(repo)
	taskID = strings.TrimSpace(taskID)
	if repo == "" || pullRequest <= 0 {
		return "", nil
	}

	owner, err := s.PullRequestActingRole(ctx, repo, pullRequest)
	if err != nil || owner != "" {
		return owner, err
	}

	err = s.db.QueryRowContext(ctx, resolvePullRequestOwnerFallbackSQL, repo, pullRequest, taskID, taskID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(owner), nil
}

// TaskJobAttribution is who a task's own jobs say it belongs to.
type TaskJobAttribution struct {
	// Requester is the newest review_requests requester of any of the task's jobs.
	Requester string
	// ActingRole is the acting_org_role of the newest task job that carries one.
	ActingRole string
	// PullRequest is the pull request number of the newest task job naming one.
	PullRequest int
}

// TaskJobAttribution reads the attribution recorded on the jobs of one task
// (payload task_id) in repo. A task with no attributed job is a zero value.
func (s *Store) TaskJobAttribution(ctx context.Context, repo, taskID string) (TaskJobAttribution, error) {
	repo = strings.TrimSpace(repo)
	taskID = strings.TrimSpace(taskID)
	if repo == "" || taskID == "" {
		return TaskJobAttribution{}, nil
	}
	var requester, actingRole sql.NullString
	var pullRequest sql.NullInt64
	if err := s.db.QueryRowContext(ctx, taskAttributionSQL, repo, taskID, repo, taskID, repo, taskID).
		Scan(&requester, &actingRole, &pullRequest); err != nil {
		return TaskJobAttribution{}, err
	}
	return TaskJobAttribution{
		Requester:   strings.TrimSpace(requester.String),
		ActingRole:  strings.TrimSpace(actingRole.String),
		PullRequest: int(pullRequest.Int64),
	}, nil
}

// taskAttributionSQL takes repo and task id three times, once per column.
const taskAttributionSQL = `SELECT
	(SELECT (SELECT trim(r.requester) FROM review_requests r WHERE r.job_id = j.id AND trim(r.requester) != '' LIMIT 1) ` + taskAttributionScope + `
		AND EXISTS (SELECT 1 FROM review_requests r WHERE r.job_id = j.id AND trim(r.requester) != '')
		ORDER BY j.created_at DESC, j.id DESC LIMIT 1),
	(SELECT trim(json_extract(j.payload, '$.acting_org_role')) ` + taskAttributionScope + `
		AND json_type(j.payload, '$.acting_org_role') = 'text'
		AND trim(json_extract(j.payload, '$.acting_org_role')) != ''
		ORDER BY j.created_at DESC, j.id DESC LIMIT 1),
	(SELECT j.pull_request ` + taskAttributionScope + ` AND j.pull_request > 0
		ORDER BY j.created_at DESC, j.id DESC LIMIT 1)`

const taskAttributionScope = `FROM jobs j WHERE j.repo = ? AND json_valid(j.payload) AND json_extract(j.payload, '$.task_id') = ?`

// PullRequestAttribution is who a pull request's jobs say owns its change
// (#2677, #3077), each by the earliest record so later work by another seat
// never moves it.
type PullRequestAttribution struct {
	// Implementer is the canonical implementer: the earliest implement job's
	// acting role, as ResolvePullRequestOwner reads it.
	Implementer string
	// Requester is whoever asked for the pull request's first review, read
	// from that review job's own payload (review_requester, else the acting
	// role a direct engine-dispatched review records, else the requester
	// remote admission resolved and recorded), so a --supersede that moves
	// the review_requests claim and rewrites its requester cannot redirect
	// it. A session-recorded review's acting role names who performed it, not
	// who asked, so it never counts. A review that recorded none of these
	// falls back to its claim row.
	Requester string
	// ImplementAgent is the agent of the earliest implement job, the owner
	// ResolvePullRequestOwner falls back to.
	ImplementAgent string
}

// PullRequestJobAttribution reads a pull request's PullRequestAttribution.
func (s *Store) PullRequestJobAttribution(ctx context.Context, repo string, pullRequest int) (PullRequestAttribution, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" || pullRequest <= 0 {
		return PullRequestAttribution{}, nil
	}
	var implementer, requester, agent sql.NullString
	if err := s.db.QueryRowContext(ctx, pullRequestAttributionSQL, repo, pullRequest, repo, pullRequest).
		Scan(&requester, &implementer, &agent); err != nil {
		return PullRequestAttribution{}, err
	}
	return PullRequestAttribution{
		Implementer:    strings.TrimSpace(implementer.String),
		Requester:      strings.TrimSpace(requester.String),
		ImplementAgent: strings.TrimSpace(agent.String),
	}, nil
}

// SessionJobIDPrefix starts the id of every session-recorded job (#657).
const SessionJobIDPrefix = "session-"

// IsSessionRecordedJob reports a job whose execution happened outside the
// engine: flagged externally driven, or, for rows recorded before the flag, a
// session id. sessionRecordedJobSQL is the same test in SQL; both compare the
// id exactly as stored, which sessionJobID mints with no surrounding space.
func IsSessionRecordedJob(job Job) bool {
	return job.ExternallyDriven || strings.HasPrefix(job.ID, SessionJobIDPrefix)
}

// sessionRecordedJobSQL is IsSessionRecordedJob over the jobs row aliased j.
var sessionRecordedJobSQL = `(j.externally_driven != 0 OR substr(j.id, 1, ` + strconv.Itoa(len(SessionJobIDPrefix)) + `) = '` + SessionJobIDPrefix + `')`

// pullRequestAttributionSQL takes repo and pull request twice: for the
// requester, then for the acting scope. idx_jobs_repo_pr_created (#2850) makes
// the requester a seek over one pull request's jobs in creation order; the
// implementer and its agent stay on the implement-only partial index.
var pullRequestAttributionSQL = `SELECT
	(SELECT requester FROM (
		SELECT j.created_at, j.id, COALESCE(
			CASE WHEN json_valid(j.payload) THEN COALESCE(
				CASE WHEN json_type(j.payload, '$.review_requester') = 'text'
					THEN NULLIF(trim(json_extract(j.payload, '$.review_requester')), '') END,
				CASE WHEN json_type(j.payload, '$.acting_org_role') = 'text' AND NOT ` + sessionRecordedJobSQL + `
					THEN NULLIF(trim(json_extract(j.payload, '$.acting_org_role')), '') END,
				CASE WHEN json_type(j.payload, '$.admitted_review_requester') = 'text'
					THEN NULLIF(trim(json_extract(j.payload, '$.admitted_review_requester')), '') END) END,
			(SELECT trim(r.requester) FROM review_requests r WHERE r.job_id = j.id AND trim(r.requester) != '' LIMIT 1)) AS requester
		FROM jobs j WHERE j.repo = ? AND j.pull_request = ? AND j.type = 'review')
		WHERE requester IS NOT NULL
		ORDER BY created_at, id LIMIT 1),
	` + pullRequestActingRoleSelector + `,
	(` + earliestImplementAgentSelector("acting_scope.repo", "acting_scope.pull_request", "") + `)
FROM (SELECT ? AS repo, ? AS pull_request) acting_scope`

// JobWorktreePath returns the worktree path recorded in one job payload without
// scanning the rest of the job row. The daemon's best-effort reclaim pass uses
// this narrow lookup to distinguish a candidate-local GetJob scan failure from a
// store-wide failure: if this lookup also fails, the pass still escalates.
func (s *Store) JobWorktreePath(ctx context.Context, id string) (string, error) {
	var path string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(json_extract(payload, '$.worktree_path'), '')
		FROM jobs WHERE id = ? AND json_valid(payload)`, id).Scan(&path)
	return path, err
}

// JobWorktreeClaim is the part of a job row the delegation-worktree inspection
// reads: the owned worktree path and whether that owner can still resume.
type JobWorktreeClaim struct {
	State        string
	WorktreePath string
	UpdatedAt    string
	CreatedAt    string
}

// ListJobWorktreeClaims returns, in id order, every job whose payload owns a
// delegation or read-only worktree, projecting only the fields worktree
// accounting needs. Reading full rows through ListJobs held every payload in
// memory for the whole filesystem walk that follows, which kept the web
// dashboard above 1 GB (#3073).
//
// Ownership comes only from the three JSON keys matching workflow.JobPayload
// tags: non-blank text worktree_path plus either non-blank text delegation_id
// or boolean true read_only_worktree. Invalid JSON is skipped as encoding/json
// skipped it; schema-mismatched, case-variant, or duplicate-key payloads differ
// from the old Go decode, which our encoder never writes (direction is toward
// safety).
func (s *Store) ListJobWorktreeClaims(ctx context.Context) ([]JobWorktreeClaim, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT state,
		json_extract(payload, '$.worktree_path'),
		updated_at, created_at
		FROM jobs
		WHERE json_valid(payload)
			AND json_type(payload, '$.worktree_path') = 'text'
			AND trim(json_extract(payload, '$.worktree_path'), ' ' || char(9, 10, 11, 12, 13)) != ''
			AND (
				(json_type(payload, '$.delegation_id') = 'text'
					AND trim(json_extract(payload, '$.delegation_id'), ' ' || char(9, 10, 11, 12, 13)) != '')
				OR json_type(payload, '$.read_only_worktree') IS 'true'
			)
		ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var claims []JobWorktreeClaim
	for rows.Next() {
		var c JobWorktreeClaim
		if err := rows.Scan(&c.State, &c.WorktreePath, &c.UpdatedAt, &c.CreatedAt); err != nil {
			return nil, err
		}
		claims = append(claims, c)
	}
	return claims, rows.Err()
}

// jobColumns is the shared core projection ListJobs and ListJobsByType both
// read, kept as one const so their SELECT lists and scanJobs order cannot drift.
// Workflow-only scalar projections are selected by ListJobsByWorkflow.
const jobColumns = `id, agent, type, state, payload, model, parent_job_id, delegation_id, delegation_depth, delegated_by, dispatched_by, workflow_id, root_killed, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, updated_at, created_at, externally_driven, lifecycle_generation`

const listJobsByStateSQL = `SELECT ` + jobColumns + ` FROM jobs WHERE state = ? ORDER BY updated_at, id`

// scanJobs reads every row of a *sql.Rows produced by a `SELECT `+jobColumns+`
// FROM jobs …` query into Jobs, in jobColumns order, and closes rows. Shared by
// ListJobs and ListJobsByType so their identical scan lives in exactly one place.
func scanJobs(rows *sql.Rows) ([]Job, error) {
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.ID, &job.Agent, &job.Type, &job.State, &job.Payload, &job.Model, &job.ParentJobID, &job.DelegationID, &job.DelegationDepth, &job.DelegatedBy, &job.DispatchedBy, &job.WorkflowID, &job.RootKilled, &job.InputTokens, &job.OutputTokens, &job.CacheReadTokens, &job.CacheWriteTokens, &job.UpdatedAt, &job.CreatedAt, &job.ExternallyDriven, &job.LifecycleGeneration); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (s *Store) ListJobs(ctx context.Context) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// JobListFilter narrows ListJobsFiltered inside SQLite. Every field is
// optional; the zero value matches every job, like ListJobs.
type JobListFilter struct {
	State string // exact jobs.state
	Type  string // exact jobs.type
	Repo  string // exact repository of the payload
	// PullRequest, when positive, is the payload's exact pull request number.
	PullRequest int
	// Unfinished drops succeeded, failed and cancelled jobs.
	Unfinished bool
	// ForListing returns payloads without listingOmittedPayloadKeys: enough to
	// print a run list, never enough to act on or write back.
	ForListing bool
	// EventKind, when non-empty, keeps only jobs with at least one job_event
	// of that kind. It is a subquery in the same statement, so the listing
	// and its evidence come from one snapshot and a failed read fails the
	// listing rather than widening it (#2946).
	EventKind string
	// Newest, when positive, keeps only the n newest matches by created_at,
	// then id, the order run list's --limit has always used.
	Newest int
}

// listingOmittedPayloadKeys are the payload keys that make up nearly all of its
// size. Nothing a run list prints may depend on them.
const listingOmittedPayloadKeys = `'$.raw_outputs', '$.instructions', '$.result', '$.review_scope'`

// ListJobsFiltered is ListJobs with the filter applied in SQL, in id order.
// Reading every job costs seconds and gigabytes on a store with tens of
// thousands of large payloads (#2914), while a filter reads only the matching
// rows' payloads. jobs.repo and jobs.pull_request hold the payload's values;
// where they are empty or 0 (unknown) the payload decides.
func (s *Store) ListJobsFiltered(ctx context.Context, filter JobListFilter) ([]Job, error) {
	var where []string
	var args []any
	if filter.State != "" {
		where = append(where, "state = ?")
		args = append(args, filter.State)
	}
	if filter.Type != "" {
		where = append(where, "type = ?")
		args = append(args, filter.Type)
	}
	if filter.Unfinished {
		where = append(where, "state NOT IN ('succeeded', 'failed', 'cancelled')")
	}
	// The two columns follow the payload in the row, so reading them there
	// walks through every payload; an index holds both.
	newestFrom := "jobs"
	switch pull := int64(filter.PullRequest); {
	case filter.Repo != "" && pull > 0:
		where = append(where, jobsForPullScopeWhere)
		args = append(args, filter.Repo, pull)
	case pull > 0:
		where = append(where, "id IN (SELECT id FROM jobs WHERE pull_request IN (?, 0))")
		args = append(args, pull)
	case filter.Repo != "" && filter.Newest > 0 && filter.Type == "":
		// Walk back from the newest job until enough of repo's are found.
		// Pinned: for a small limit SQLite would scan the table instead.
		newestFrom = "jobs INDEXED BY idx_jobs_created_at_repo"
	case filter.Repo != "":
		where = append(where, "repo IN (?, '')")
		args = append(args, filter.Repo)
	}
	if filter.Repo != "" {
		where = append(where, dashboardRepoSQL("repo", "payload")+" = ?")
		args = append(args, filter.Repo)
	}
	if filter.PullRequest > 0 {
		where = append(where, dashboardPullRequestSQL("pull_request", "payload")+" = ?")
		args = append(args, filter.PullRequest)
	}
	if filter.EventKind != "" {
		where = append(where, "id IN (SELECT job_id FROM job_events WHERE kind = ?)")
		args = append(args, filter.EventKind)
	}
	columns := jobColumns
	if filter.ForListing {
		columns = strings.Replace(jobColumns, "payload",
			`CASE WHEN json_valid(payload) THEN json_remove(payload, `+listingOmittedPayloadKeys+`) ELSE payload END`, 1)
	}
	matching := ""
	if len(where) > 0 {
		matching = ` WHERE ` + strings.Join(where, " AND ")
	}
	if filter.Newest > 0 {
		matching = ` WHERE id IN (SELECT id FROM ` + newestFrom + matching + ` ORDER BY created_at DESC, id DESC LIMIT ?)`
		args = append(args, filter.Newest)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM jobs`+matching+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// CountJobsByState counts repo's jobs, or every job when repo is empty, by
// state, without reading a payload.
func (s *Store) CountJobsByState(ctx context.Context, repo string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(NULLIF(trim(state), ''), 'unknown'), COUNT(*) FROM jobs
		WHERE ? = '' OR id IN (SELECT id FROM jobs WHERE repo = ?) GROUP BY 1`, repo, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var state string
		var count int
		if err := rows.Scan(&state, &count); err != nil {
			return nil, err
		}
		counts[state] = count
	}
	return counts, rows.Err()
}

// ListActiveJobs returns only queued/running jobs in stable id order. Keeping
// the state predicate in SQLite avoids decoding the terminal job backlog (and
// its potentially large payloads) on the merge gate's final branch-activity
// check, reducing both database work and the check-to-merge interval.
//
// "Active" is deliberately queued+running (jobs that are executing or about to),
// NOT blocked: a blocked job is settled and may never be resumed, so holding the
// merge gate for one would let an abandoned blocked job livelock a PR's merge
// forever. Resuming a blocked job re-enqueues a fresh queued job, which this
// predicate then catches — so the only exposure is the narrow window while a
// stale blocked job sits un-retried, and there the visible resume failure is
// preferable to an indefinite merge hold.
func (s *Store) ListActiveJobs(ctx context.Context) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE state IN (?, ?) ORDER BY id`, "queued", "running")
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

func (s *Store) ListTranscriptJobs(ctx context.Context) ([]TranscriptJob, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, state, updated_at, created_at FROM jobs ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []TranscriptJob
	for rows.Next() {
		var job TranscriptJob
		if err := rows.Scan(&job.ID, &job.State, &job.UpdatedAt, &job.CreatedAt); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// ListJobsByType returns every job of the given type, with the SAME 14-column
// projection and ORDER BY id as ListJobs, filtered in SQL by `type = ?`. The PR
// poll path (#619) only ever needs review jobs, but was calling ListJobs and
// discarding non-review rows in Go — materializing the whole 37.8MB payload column
// (including one 11MB implement payload) on every open PR every sweep. Because the
// `type` column precedes `payload` in the row record, SQLite's `type = ?` filter
// decides to keep a row before it ever touches the payload's overflow pages, so
// this decodes payload only for matching rows (~237KB of review payloads vs 37.8MB
// total on the affected DB). Behavior is byte-identical to ListJobs + a Go type
// filter; only the avoided payload reads differ. EQP: `SCAN jobs USING INDEX
// sqlite_autoindex_jobs_1` over the same rows — a dedicated jobs(type) index was
// not worth its per-insert write cost and is deferred.
func (s *Store) ListJobsByType(ctx context.Context, jobType string) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE type = ? ORDER BY id`, jobType)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

func (s *Store) ListJobsByState(ctx context.Context, state string) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, listJobsByStateSQL, state)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// listCancelledJobsSQL reads the cancelled jobs through
// idx_jobs_terminal_state_updated_at, in that index's (updated_at, id) order.
// The IN term restates the index's partial WHERE: SQLite uses a partial index
// only for a query that implies its WHERE, and state = 'cancelled' alone does
// not imply the IN list, so ListJobsByState("cancelled") scans the whole table
// (#2740). INDEXED BY pins the plan, as listQueuedJobsSQL does.
const listCancelledJobsSQL = `SELECT ` + jobColumns + ` FROM jobs INDEXED BY idx_jobs_terminal_state_updated_at
		WHERE state IN ('succeeded', 'failed', 'cancelled') AND state = 'cancelled'
		ORDER BY updated_at, id`

// ListCancelledJobs returns every cancelled job, ordered by updated_at then id,
// reading only the cancelled rows' payloads.
func (s *Store) ListCancelledJobs(ctx context.Context) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, listCancelledJobsSQL)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// ListReviewJobsForPullPoll returns the review jobs one pull request's poll
// can match, in id order: those whose denormalized repo is repo and whose
// denormalized pull_request is pull or 0, plus every row with an empty repo
// (#2530, #3073).
//
// Every poll consumer requires payload.repo == repo and payload.pull_request
// == the polled PR's number, and jobs.repo and jobs.pull_request are written
// from those same payload members on every insert and payload update, so any
// other row can never match and only costs a read and a decode. Scoping by repo
// alone still handed each poll the repo's whole review history: 4,771 jobs and
// 190 MB of payload for one repository on the live store, read on every poll.
// The rows kept regardless are the ones the columns cannot vouch for: an empty
// repo (a payload the projection could not parse, which the poll must still
// see so it fails on it, and rows written before the column existed) and a
// zero pull_request (rows written before that column existed). At startup,
// ReprojectLiveJobScope repairs drifted repo, pull_request, and root_id on
// live rows; terminal rows are not re-projected at startup.
func (s *Store) ListReviewJobsForPullPoll(ctx context.Context, repo string, pull int64) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE type = 'review' AND `+jobsForPullScopeWhere+`
		ORDER BY id`, repo, pull)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// jobsForPullScopeWhere keeps every row whose payload can name repo's pull
// request pull: repo matches and pull_request is pull or 0 (unknown), or repo
// is empty (a payload the projection could not parse, or a row written before
// the column existed). Binds repo, then pull.
//
// It stays an exact repo and an IN list so SQLite seeks (repo, pull_request)
// indexes: lower(repo) or `pull_request <= 0` turns this hot poll and gate read
// into a scan of the whole table or the repo (#3073, #3201). The price is that
// a row cased differently from repo, or with a negative pull_request, is
// outside this scope, unlike ListReviewJobsForPullRequest's lower(repo) read.
const jobsForPullScopeWhere = `((repo = ? AND pull_request IN (?, 0)) OR repo = '')`

// ListJobsForPull is ListReviewJobsForPullPoll for every job type: in id
// order, each row whose payload can belong to repo's pull request pull. It
// replaces ListJobs for engine and daemon decisions about one pull request,
// which otherwise read the whole store's payloads (690 MB on the live store)
// on every review advance and merge-gate pass (#3073).
func (s *Store) ListJobsForPull(ctx context.Context, repo string, pull int64) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE `+jobsForPullScopeWhere+`
		ORDER BY id`, repo, pull)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// ListJobsWithPayloadContaining returns, in id order, the jobs of repo (every
// repo when repo is "") whose payload text contains at least one of needles.
// SQLite tests the text, so a payload that matches none is never copied into
// Go: callers that look for a few jobs by a payload field use it instead of
// reading a whole repo's payloads (#3073). No needles, no jobs.
func (s *Store) ListJobsWithPayloadContaining(ctx context.Context, repo string, needles []string) ([]Job, error) {
	if len(needles) == 0 {
		return nil, nil
	}
	terms := make([]string, len(needles))
	args := make([]any, 0, len(needles)+1)
	for i, needle := range needles {
		terms[i] = "instr(payload, ?) > 0"
		args = append(args, needle)
	}
	where := "(" + strings.Join(terms, " OR ") + ")"
	if repo != "" {
		where = "repo = ? AND " + where
		args = append([]any{repo}, args...)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

func (s *Store) ListJobsByRepo(ctx context.Context, repo string) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE repo = ? ORDER BY id`, repo)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// listReviewJobKeysSQL reads the review rows of one repository through the
// partial review index, in id order. Its WHERE restates the index's partial
// predicate, and INDEXED BY pins the plan so the general jobs(repo, ...)
// indexes cannot displace it (#2850). It reads no payload (#2963).
const listReviewJobKeysSQL = `SELECT rowid, id, agent, payload_rev
		FROM jobs INDEXED BY idx_jobs_review_repo_pr
		WHERE type = 'review' AND repo = ?
		ORDER BY id`

// JobPayloadKey identifies one version of a job's payload without reading it.
// Every payload write increments payload_rev, and the rowid tells a re-created
// row from the one it replaced.
type JobPayloadKey struct {
	RowID      int64
	ID         string
	PayloadRev int64
}

// ReviewJobKey identifies one version of a review job's payload together with
// its agent.
type ReviewJobKey struct {
	JobPayloadKey
	Agent string
}

type rowQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// queryJobPayloadBatches runs sqlBuilder over wanted in chunks of batchSize,
// scanning each chunk before closing rows and delivering each scanned item to
// visit. Items are zeroed after visit so large payload strings are not held
// across the rest of the batch.
func queryJobPayloadBatches[K any, T any](
	ctx context.Context,
	q rowQueryer,
	wanted []K,
	batchSize int,
	sqlBuilder func(n int) string,
	extraArgs []any,
	scan func(*sql.Rows) (T, error),
	visit func(T) error,
) error {
	batch := make([]T, 0, min(len(wanted), batchSize))
	var zero T
	for start := 0; start < len(wanted); start += batchSize {
		chunk := wanted[start:min(start+batchSize, len(wanted))]
		args := make([]any, 0, len(chunk)+len(extraArgs))
		for _, k := range chunk {
			args = append(args, k)
		}
		args = append(args, extraArgs...)
		rows, err := q.QueryContext(ctx, sqlBuilder(len(chunk)), args...)
		if err != nil {
			return err
		}
		batch = batch[:0]
		for rows.Next() {
			item, err := scan(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, item)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for i := range batch {
			if err := visit(batch[i]); err != nil {
				return err
			}
			batch[i] = zero
		}
	}
	return nil
}

// reviewJobPayloadBatch bounds how many payloads ReviewJobPayloads holds at
// once. Review payloads average 25 KB on the live store (4.5 MB at most), so
// a batch is a few MB rather than a repo's whole history (#3073).
const reviewJobPayloadBatch = 100

// reviewJobPayloadBatchSQL builds the per-batch SELECT for ReviewJobPayloads.
// Unary + on type and repo prevents SQLite from choosing the repo review index
// over sqlite_autoindex_jobs_1 while still filtering rows whose repo or type
// changed between listing and batch read (#3205).
func reviewJobPayloadBatchSQL(n int) string {
	return `SELECT rowid, id, agent, payload_rev, payload FROM jobs
		WHERE id IN (?` + strings.Repeat(",?", n-1) + `) AND +type = 'review' AND +repo = ?`
}

// ReviewJobPayloads lists the review jobs of repo in id order, reading no
// other job type's rows (#2856), and hands each job need selects to visit
// with its payload. Prior-verdict staging runs at every review start and
// decodes only payloads it has not seen at that key (#2963).
//
// A cold render used to read every wanted payload of the repo into one map
// inside one transaction: 192 MB for the largest repo (#3073). Payloads are
// now read reviewJobPayloadBatch at a time, each batch in its own statement,
// and visited after that statement ends, so neither the memory nor the store
// connection is held for the decode. Each payload is visited with the key of
// the row version it was read from, which can be newer than the key listed
// for it; a job deleted or moved out of the repo's reviews by then is not
// visited. The batch seeks sqlite_autoindex_jobs_1 by id and filters
// +type = 'review' AND +repo = ? with unary + so SQLite does not switch to
// scanning the repo's review index once per batch (#3204, #3205).
func (s *Store) ReviewJobPayloads(ctx context.Context, repo string, need func(ReviewJobKey) bool, visit func(key ReviewJobKey, payload string) error) ([]ReviewJobKey, error) {
	rows, err := s.db.QueryContext(ctx, listReviewJobKeysSQL, repo)
	if err != nil {
		return nil, err
	}
	var keys []ReviewJobKey
	var wanted []string
	for rows.Next() {
		var key ReviewJobKey
		if err := rows.Scan(&key.RowID, &key.ID, &key.Agent, &key.PayloadRev); err != nil {
			_ = rows.Close()
			return nil, err
		}
		keys = append(keys, key)
		if need(key) {
			wanted = append(wanted, key.ID)
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type fetchedPayload struct {
		key     ReviewJobKey
		payload string
	}
	if err := queryJobPayloadBatches(ctx, s.db, wanted, reviewJobPayloadBatch, reviewJobPayloadBatchSQL, []any{repo},
		func(rows *sql.Rows) (fetchedPayload, error) {
			var item fetchedPayload
			err := rows.Scan(&item.key.RowID, &item.key.ID, &item.key.Agent, &item.key.PayloadRev, &item.payload)
			return item, err
		},
		func(item fetchedPayload) error {
			return visit(item.key, item.payload)
		},
	); err != nil {
		return nil, err
	}
	return keys, nil
}

// ListReviewJobsForPullRequests returns the review jobs of the given pull
// requests of repo, newest first, in one indexed read (the stalled-PR sweep,
// #2677, evaluates every open pull request of a repository at once).
func (s *Store) ListReviewJobsForPullRequests(ctx context.Context, repo string, pullRequests []int) ([]Job, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" || len(pullRequests) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(pullRequests)+1)
	args = append(args, repo)
	for _, number := range pullRequests {
		args = append(args, number)
	}
	rows, err := s.db.QueryContext(ctx, reviewJobsForPullRequestsSQL(len(pullRequests)), args...)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// ListReviewJobsForPullRequest returns every review job recorded against one
// pull request, newest first. It serves the #2171 router's dedup decision, so
// it reads the indexed repo/pull_request projection rather than every payload.
func (s *Store) ListReviewJobsForPullRequest(ctx context.Context, repo string, pullRequest int) ([]Job, error) {
	return reviewJobsForPullRequest(ctx, s.db, repo, pullRequest)
}

func reviewJobsForPullRequest(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, repo string, pullRequest int) ([]Job, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE type = 'review' AND lower(repo) = ? AND pull_request = ?
		ORDER BY created_at DESC, id DESC`, strings.ToLower(strings.TrimSpace(repo)), pullRequest)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// canonicalUTCTimestampSQL is true when col is an untrimmed canonical UTC
// timestamp whose first 10 bytes are its exact UTC calendar date:
//   - YYYY-MM-DD HH:MM:SS
//   - YYYY-MM-DD HH:MM:SS.<digits>
//   - YYYY-MM-DDTHH:MM:SSZ
//   - YYYY-MM-DDTHH:MM:SS.<digits>Z
func canonicalUTCTimestampSQL(col string) string {
	return `(` +
		col + ` GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9] [0-9][0-9]:[0-9][0-9]:[0-9][0-9]'` +
		` OR (` + col + ` GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9] [0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9]*' AND substr(` + col + `, 21) NOT GLOB '*[^0-9]*')` +
		` OR ` + col + ` GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9]Z'` +
		` OR (` + col + ` GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9]*Z' AND substr(` + col + `, 21, length(` + col + `) - 21) NOT GLOB '*[^0-9]*')` +
		`)`
}

// timestampMayBeSinceSQL returns true when col is non-empty and either is not a
// canonical UTC timestamp (leaving non-canonical forms such as leading tabs or
// non-UTC offsets to Go's exact filter) or has a UTC calendar date >= ?.
func timestampMayBeSinceSQL(col string) string {
	return `(COALESCE(` + col + `, '') != '' AND (NOT ` + canonicalUTCTimestampSQL(col) + ` OR substr(` + col + `, 1, 10) >= ?))`
}

// ListRecentReviewJobsByActingRole returns review jobs whose payload acting
// org role is role (case-insensitive) and that are queued, running, or were
// created or updated on or after sinceDate (a YYYY-MM-DD UTC day; callers apply
// the exact time window), newest first. It serves `org seat status`, whose
// seat's own post-merge reviews run on merged PRs (#2770). The SQL date fast
// path only excludes canonical UTC timestamps strictly before sinceDate; any
// non-canonical timestamp passes through to Go's exact filter (#2784).
func (s *Store) ListRecentReviewJobsByActingRole(ctx context.Context, role, sinceDate string) ([]Job, error) {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE type = 'review'
			AND (state IN ('queued', 'running')
				OR `+timestampMayBeSinceSQL("created_at")+`
				OR `+timestampMayBeSinceSQL("updated_at")+`)
			AND json_valid(payload)
			AND json_type(payload, '$.acting_org_role') = 'text'
			AND lower(trim(json_extract(payload, '$.acting_org_role'))) = ?
		ORDER BY created_at DESC, id DESC`, sinceDate, sinceDate, role)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// ListReviewJobsAtHeads returns the succeeded review jobs of repo (compared
// case-insensitively; rows whose repo projection is unset are included for the
// caller to match by payload) whose payload head_sha is one of heads, compared
// case-insensitively, oldest first. It serves the merge gate's shared-commit
// check (#2755), which asks for verdicts on any pull request of the repo at the
// commits the merging pull request carries. The read seeks
// idx_jobs_review_lower_repo_state on lower(repo) and the succeeded state, so
// the head JSON is evaluated only on those rows and the gate decodes only the
// rows about those commits; a payload that is not JSON has no head and cannot
// match. The few matching rows are ordered here rather than by a SQL sort.
// The heads travel as one JSON array parameter read through json_each, so a
// pull request of any length stays inside SQLite's bound-variable limit.
func (s *Store) ListReviewJobsAtHeads(ctx context.Context, repo string, heads []string) ([]Job, error) {
	repo = strings.ToLower(strings.TrimSpace(repo))
	seen := make(map[string]struct{}, len(heads))
	wanted := make([]string, 0, len(heads))
	for _, head := range heads {
		head = strings.ToLower(strings.TrimSpace(head))
		if head == "" {
			continue
		}
		if _, dup := seen[head]; dup {
			continue
		}
		seen[head] = struct{}{}
		wanted = append(wanted, head)
	}
	if repo == "" || len(wanted) == 0 {
		return nil, nil
	}
	headsJSON, err := json.Marshal(wanted)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, listReviewJobsAtHeadsSQL, repo, string(headsJSON))
	if err != nil {
		return nil, err
	}
	jobs, err := scanJobs(rows)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(jobs, func(i, j int) bool {
		if jobs[i].CreatedAt != jobs[j].CreatedAt {
			return jobs[i].CreatedAt < jobs[j].CreatedAt
		}
		return jobs[i].ID < jobs[j].ID
	})
	return jobs, nil
}

// listReviewJobsAtHeadsSQL is ListReviewJobsAtHeads' exact query. Its
// parameters are the lowercased repo and a JSON array of lowercased heads.
const listReviewJobsAtHeadsSQL = `SELECT ` + jobColumns + ` FROM jobs
		WHERE type = 'review' AND lower(repo) IN (?, '') AND state = 'succeeded'
		AND CASE WHEN json_valid(payload) AND json_type(payload, '$.head_sha') = 'text'
			THEN lower(trim(json_extract(payload, '$.head_sha'))) ELSE '' END IN (SELECT value FROM json_each(?))`

// listRunningReviewJobsSQL is ListRunningReviewJobs' exact query. The literal
// state predicate lets SQLite read the rows off the partial index
// idx_jobs_running_updated_at, and ordering by that index's own key (updated_at,
// then rowid) needs no sort.
const listRunningReviewJobsSQL = `SELECT id, repo, pull_request, payload FROM jobs
		WHERE state = 'running' AND type = 'review' AND externally_driven = 0
		ORDER BY updated_at, rowid`

// ListRunningReviewJobs returns the engine-owned review jobs that are running
// now, with id, repo, pull_request and payload set. The review overlap hold
// (#2726) reads it once per dispatch pass that has a queued review. It touches
// only running rows, and the type filter keeps other jobs' payloads (an
// implement payload can be megabytes) unread. Externally driven session jobs
// are excluded: the daemon never recovers them (no lease reaping, no
// stale-running recovery), so a hold on one might never end.
func (s *Store) ListRunningReviewJobs(ctx context.Context) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, listRunningReviewJobsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		job := Job{Type: "review", State: "running"}
		if err := rows.Scan(&job.ID, &job.Repo, &job.PullRequest, &job.Payload); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// ListReviewJobsInTaskScope returns every review job that could belong to the
// same task as a job on repo/pullRequest, for workflow.sameTask to decide
// exactly (#2470). It replaces full ListJobs scans in review-round lookups and
// the merge gate's review-required check (#2687), which decoded every job
// payload on each call. The scope is a SUPERSET of sameTask's matches: the repo
// projection must equal repo or be unset (sameTask rejects only differing
// non-empty repos, and a row with no repo can still match by task id), and when
// pullRequest > 0 the row's pull_request projection is either that number or
// unset (0), because older rows carry the PR only inside their payload. Both
// are IN lists, so the read seeks idx_jobs_review_repo_pr. An empty repo cannot
// be narrowed, so it returns every review job.
func (s *Store) ListReviewJobsInTaskScope(ctx context.Context, repo string, pullRequest int) ([]Job, error) {
	if strings.TrimSpace(repo) == "" {
		return s.ListJobsByType(ctx, "review")
	}
	args := []any{repo}
	if pullRequest > 0 {
		args = append(args, pullRequest)
	}
	rows, err := s.db.QueryContext(ctx, reviewJobsInTaskScopeSQL(pullRequest > 0), args...)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// earliestImplementAgentSelector selects the earliest implement job's agent
// for one repository and pull request, optionally scoped to a task id. Every
// read that keeps to one job type on repo + pull request names that type's
// partial index. idx_jobs_repo_pr_created (#2850) also seeks repo + PR, and
// the planner may prefer it, but it holds every type, so a type-specific read
// through it visits the PR's other jobs to reject them.
func earliestImplementAgentSelector(repoExpr, pullRequestExpr, taskExpr string) string {
	taskFilter := ""
	if taskExpr != "" {
		taskFilter = `
	AND (` + taskExpr + ` = '' OR (
		json_valid(ia.payload)
		AND COALESCE(json_extract(ia.payload, '$.task_id'), '') = ` + taskExpr + `
	))`
	}
	return `SELECT ia.agent
FROM jobs ia INDEXED BY idx_jobs_implement_repo_pr_created
WHERE ia.repo = ` + repoExpr + ` AND ia.pull_request = ` + pullRequestExpr + ` AND ia.type = 'implement'` + taskFilter + `
ORDER BY ia.created_at, ia.id
LIMIT 1`
}

var resolvePullRequestOwnerFallbackSQL = earliestImplementAgentSelector("?", "?", "?")

// reviewJobsForPullRequestsSQL takes repo, then one placeholder per pull request.
func reviewJobsForPullRequestsSQL(pullRequests int) string {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", pullRequests), ",")
	return `SELECT ` + jobColumns + ` FROM jobs INDEXED BY idx_jobs_review_repo_pr
		WHERE repo = ? AND type = 'review' AND pull_request IN (` + placeholders + `)
		ORDER BY created_at DESC, id DESC`
}

// reviewJobsInTaskScopeSQL takes repo, then the pull request when withPullRequest.
func reviewJobsInTaskScopeSQL(withPullRequest bool) string {
	query := `SELECT ` + jobColumns + ` FROM jobs INDEXED BY idx_jobs_review_repo_pr WHERE type = 'review' AND repo IN (?, '')`
	if withPullRequest {
		query += ` AND pull_request IN (?, 0)`
	}
	return query + ` ORDER BY id`
}

// ListJobsByParent returns the direct children of parentJobID (delegation
// children and the coordinator continuation job), ordered by delegation_id then
// id for a stable tree. It selects updated_at like ListJobs so callers can show
// child age; the idx_jobs_parent_job_id index backs the filter.
func (s *Store) ListJobsByParent(ctx context.Context, parentJobID string) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, agent, type, state, payload, model, parent_job_id, delegation_id, delegation_depth, delegated_by, root_killed, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, updated_at, lifecycle_generation
		FROM jobs WHERE parent_job_id = ? ORDER BY delegation_id, id`, parentJobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.ID, &job.Agent, &job.Type, &job.State, &job.Payload, &job.Model, &job.ParentJobID, &job.DelegationID, &job.DelegationDepth, &job.DelegatedBy, &job.RootKilled, &job.InputTokens, &job.OutputTokens, &job.CacheReadTokens, &job.CacheWriteTokens, &job.UpdatedAt, &job.LifecycleGeneration); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// ListJobsByRoot returns every job in the coordination tree rooted at rootID:
// the originating coordinator itself (its root_id self-roots to its own id) plus
// every child or continuation whose root_id points back at it (#420). It mirrors
// ListJobsByParent — same projection, populating RootID too — and is backed by
// idx_jobs_root_id for an indexed lookup instead of a full-table scan that
// unmarshals every payload. ORDER BY id is deterministic.
func (s *Store) ListJobsByRoot(ctx context.Context, rootID string) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, agent, type, state, payload, model, parent_job_id, delegation_id, delegation_depth, delegated_by, dispatched_by, root_id, workflow_id, repo, pull_request, root_killed, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, updated_at, created_at, result_hash
		FROM jobs WHERE root_id = ? ORDER BY id`, rootID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.ID, &job.Agent, &job.Type, &job.State, &job.Payload, &job.Model, &job.ParentJobID, &job.DelegationID, &job.DelegationDepth, &job.DelegatedBy, &job.DispatchedBy, &job.RootID, &job.WorkflowID, &job.Repo, &job.PullRequest, &job.RootKilled, &job.InputTokens, &job.OutputTokens, &job.CacheReadTokens, &job.CacheWriteTokens, &job.UpdatedAt, &job.CreatedAt, &job.ResultHash); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// CountJobsByRoot returns the number of jobs in the coordination tree rooted at
// rootID via an indexed COUNT(*) on root_id (#420) — no row materialization, no
// payload unmarshal. It is the SQL form of the engine's countRootDelegationJobs;
// the grouping key (root_id) is identical to the old payload.RootJobID filter,
// so the count is byte-identical.
func (s *Store) CountJobsByRoot(ctx context.Context, rootID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE root_id = ?`, rootID).Scan(&count)
	return count, err
}

// SumJobTokensByRoot returns the summed runtime token usage (input + output)
// across the coordination tree rooted at rootID via an indexed SQL SUM on
// root_id (#420). COALESCE guards the empty-tree case (SUM over zero rows is
// NULL). It is the SQL form of sumRootDelegationTokens; same grouping key, so
// the total is byte-identical.
func (s *Store) SumJobTokensByRoot(ctx context.Context, rootID string) (int, error) {
	var total int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(input_tokens + output_tokens), 0) FROM jobs WHERE root_id = ?`, rootID).Scan(&total)
	return total, err
}

// listQueuedJobsSQL is ListQueuedJobsInScope's exact query, exported as a
// package-level const so the plan tests (TestListQueuedJobsUsesQueuedIndex,
// TestListQueuedJobsInScopeReadsTheQueuedIndex) EXPLAIN QUERY PLAN the
// PRODUCTION text rather than a hand-copied duplicate.
//
// Its arguments are (repo, repo, root, root, root); an empty repo or root means
// no filter on it. The repo test is exact and case-sensitive, as the
// scheduler's payload check (payload.Repo == repo) is. The root test is the
// session rule: the job is the root itself, or root_id (payload root_job_id,
// else the job id) is the root. Both columns may EXCLUDE a row only because
// they equal what the scheduler decodes: every payload writer sets them from
// the payload it stores (jobProjectionFromPayload, the same Go field matching
// as the scheduler's decode), in the same statement or transaction, every
// state-only transition into queued re-projects (updateJobState), and
// ReprojectLiveJobScope repairs live rows older code projected otherwise
// (json_extract's backfill, root_id left by an update); the scheduler trusts
// the columns only once that repair has succeeded in its process. A
// row with an empty repo or root_id column is kept either way, so a caller
// that must be exact on a row the projection never reached decodes it (#2735).
//
// INDEXED BY pins the plan to the queued partial index in created_at order, as
// listQueuedJobsForRepoSQL does: today's planner picks it unaided, but with a
// repo bound idx_jobs_repo is a candidate, and it walks every job the repo has
// ever had and sorts them.
const listQueuedJobsSQL = `SELECT id, agent, type, state, payload, model, parent_job_id, delegation_id, delegation_depth, delegated_by, root_killed, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, repo, pull_request, root_id, lifecycle_generation, created_at, rowid
		FROM jobs INDEXED BY idx_jobs_queued_created
		WHERE state = 'queued' AND externally_driven = 0
		AND (? = '' OR repo = ? OR repo = '')
		AND (? = '' OR root_id = ? OR id = ? OR root_id = '')
		ORDER BY created_at, rowid`

// ListQueuedJobs returns every queued job in created_at (then rowid) order:
// ListQueuedJobsInScope with no repo and no root.
func (s *Store) ListQueuedJobs(ctx context.Context) ([]Job, error) {
	return s.ListQueuedJobsInScope(ctx, "", "")
}

// ListQueuedJobsInScope returns the queued jobs of repo (all repos when empty)
// in the coordination tree rooted at root (all when empty), in created_at
// (then rowid) order, as listQueuedJobsSQL describes. The state predicate is
// the SQL literal 'queued' — not a bound parameter — so SQLite can prove it
// matches the partial index idx_jobs_queued_created (WHERE state='queued') and
// read the queued rows in order directly; a bound `state = ?` leaves the
// planner unable to prove the partial predicate, so it full-scans jobs and
// builds a temp b-tree for the ORDER BY every worker tick (#619, verified by
// EXPLAIN QUERY PLAN). 'queued' is a fixed constant, so inlining it is safe.
//
// The `externally_driven = 0` predicate defends the session-job invariant (#657):
// a "here"/prompt-import job is executed by the calling session, never the engine,
// so it must never be claimed off the queue and Delivered to a runtime even if some
// path forced an externally_driven row to state='queued'. Session jobs are created
// directly running so they normally never reach the queue at all; this is the
// belt-and-suspenders guard mirroring the reaper's exemption below. It is a residual
// filter on top of the partial-index scan, so the query plan is unchanged.
//
// The denormalized repo, pull_request and root_id columns ride along so the
// scheduler can scope and the review overlap hold (#2726) can match a queued
// review to a running one without decoding payloads; created_at and rowid, the
// queue's own order key, ride along so the scheduler can give a freed host
// slot to the oldest job across repos (#2827).
func (s *Store) ListQueuedJobsInScope(ctx context.Context, repo, root string) ([]Job, error) {
	repo, root = strings.TrimSpace(repo), strings.TrimSpace(root)
	rows, err := s.db.QueryContext(ctx, listQueuedJobsSQL, repo, repo, root, root, root)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.ID, &job.Agent, &job.Type, &job.State, &job.Payload, &job.Model, &job.ParentJobID, &job.DelegationID, &job.DelegationDepth, &job.DelegatedBy, &job.RootKilled, &job.InputTokens, &job.OutputTokens, &job.CacheReadTokens, &job.CacheWriteTokens, &job.Repo, &job.PullRequest, &job.RootID, &job.LifecycleGeneration, &job.CreatedAt, &job.QueueSeq); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// ReprojectLiveJobScope re-derives repo, pull_request, and root_id for every
// job not in a terminal state from its payload, with the decode every payload
// writer now uses (jobProjectionFromPayload: Go's case-insensitive,
// last-key-wins field matching, which the scheduler's own decode shares). It
// returns how many rows changed. ListQueuedJobsInScope and
// ListReviewJobsForPullPoll trust non-empty/non-zero scope columns to exclude
// a row, so this repairs the rows older code projected differently: the SQL
// backfill of repo/pull_request (json_extract matches keys case-sensitively
// and takes the first duplicate) and root_id left stale by a payload update
// (#2735, #3194). A row that is not queued now is re-projected anyway when it
// is queued again, by updateJobState or its payload writer; blocked and
// running rows are repaired here too so the columns of every live row are
// right from the start.
//
// Each row is rewritten by rowid only while its payload IS the value read, in
// the value's own storage class: a legacy payload stored as a BLOB never equals
// the TEXT of the same bytes, so a Go string bound for it would match nothing
// and report a repair that never happened. A rewrite that matches no row means
// the row changed under the repair, so the repair fails and its caller
// retries: a nil error means every live row's columns matched its payload.
func (s *Store) ReprojectLiveJobScope(ctx context.Context) (int, error) {
	ctx, release, err := s.AcquireJobLifecycle(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	rows, err := s.db.QueryContext(ctx, `SELECT rowid, id, payload, repo, pull_request, root_id FROM jobs
		WHERE state NOT IN ('succeeded', 'failed', 'cancelled')`)
	if err != nil {
		return 0, err
	}
	type stale struct {
		rowid            int64
		id, repo, rootID string
		pullRequest      int
		payload          any // as stored: string for TEXT, []byte for BLOB
	}
	var todo []stale
	for rows.Next() {
		var (
			rowid            int64
			id, repo, rootID string
			pullRequest      int
			payload          any
		)
		if err := rows.Scan(&rowid, &id, &payload, &repo, &pullRequest, &rootID); err != nil {
			rows.Close()
			return 0, err
		}
		projection := jobProjectionFromPayload(storedPayloadText(payload))
		if wantRoot := jobRootID(id, projection); repo != projection.Repo || pullRequest != projection.PullRequest || rootID != wantRoot {
			todo = append(todo, stale{rowid: rowid, id: id, payload: payload, repo: projection.Repo, pullRequest: projection.PullRequest, rootID: wantRoot})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	if len(todo) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, row := range todo {
		result, err := tx.ExecContext(ctx, `UPDATE jobs SET repo = ?, pull_request = ?, root_id = ? WHERE rowid = ? AND payload IS ?`,
			row.repo, row.pullRequest, row.rootID, row.rowid, row.payload)
		if err != nil {
			return 0, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		if affected != 1 {
			return 0, fmt.Errorf("job %s changed during the scope repair; its repo, pull_request and root_id were not re-projected", row.id)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(todo), nil
}

// storedPayloadText is the string view of a payload scanned as its stored
// SQLite value (TEXT as string, BLOB as []byte).
func storedPayloadText(payload any) string {
	switch p := payload.(type) {
	case string:
		return p
	case []byte:
		return string(p)
	}
	return ""
}

// CountQueuedJobsForRepo returns the queued engine-owned jobs targeting repo.
// The literal queued predicate lets SQLite use idx_jobs_queued_created; repo is
// then a residual filter over the normally small queued set.
func (s *Store) CountQueuedJobsForRepo(ctx context.Context, repo string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs
		WHERE state = 'queued' AND externally_driven = 0 AND repo = ?`, strings.TrimSpace(repo)).Scan(&count)
	return count, err
}

// listQueuedJobsForRepoSQL mirrors listQueuedJobsSQL with a repo residual and the
// denormalized repo/pull_request columns projected, so a repo-scoped consumer can
// select its own candidates WITHOUT decoding another repo's payload.
//
// INDEXED BY is not decoration. MEASURED with EXPLAIN QUERY PLAN: left to itself the
// planner picks idx_jobs_repo (repo=?) and then builds a TEMP B-TREE for the ORDER BY,
// which walks every job this repo has ever had and sorts them. The queued set is tiny
// by construction — that is the premise of the whole sweep — so scanning the partial
// index in created_at order with repo as the residual is strictly cheaper and needs no
// sort. The literal 'queued' predicate is what makes the partial index usable at all;
// the hint follows the existing precedent at countCurrentJobsByOrgRoleRunningSQL.
// The repo residual is CASE-INSENSITIVE because forge repository identity is: a row
// projected `Gitmoot/Gitmoot` against a daemon registered as `gitmoot/gitmoot` would
// otherwise be invisible to every poll, forever. It costs nothing here — repo is a
// residual over the queued rows, not the indexed term.
const listQueuedJobsForRepoSQL = `SELECT id, agent, type, state, payload, model, parent_job_id, delegation_id, delegation_depth, delegated_by, root_killed, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, repo, pull_request, lifecycle_generation
		FROM jobs INDEXED BY idx_jobs_queued_created
		WHERE state = 'queued' AND externally_driven = 0 AND lower(repo) = lower(?) ORDER BY created_at, rowid`

// ListQueuedJobsForRepo returns this repo's queued engine-owned jobs in created_at
// (then rowid) order, with the repo, pull_request and lifecycle_generation
// projections populated.
//
// lifecycle_generation rides along because a sweep that decides a job is
// terminable has formed that verdict about the run it OBSERVED. Settling on the
// state string alone cannot tell "still that run" from "it completed, was
// re-queued, and is queued again", so a slow sweep could cancel a newer
// lifecycle. Every settlement from this list must be anchored on the generation
// returned here.
//
// It exists because ListQueuedJobs is HOME-WIDE: it once projected neither column,
// so a repo-scoped caller had to decode every payload in the home just to discover
// whose row it was — which meant one undecodable payload in ANY repo could fail
// EVERY watched repo's poll, permanently, since that condition is not transient.
// Filtering in SQL means a foreign row is never read at all.
func (s *Store) ListQueuedJobsForRepo(ctx context.Context, repo string) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, listQueuedJobsForRepoSQL, strings.TrimSpace(repo))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.ID, &job.Agent, &job.Type, &job.State, &job.Payload, &job.Model, &job.ParentJobID, &job.DelegationID, &job.DelegationDepth, &job.DelegatedBy, &job.RootKilled, &job.InputTokens, &job.OutputTokens, &job.CacheReadTokens, &job.CacheWriteTokens, &job.Repo, &job.PullRequest, &job.LifecycleGeneration); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

const countCurrentJobsByOrgRoleRunningSQL = `SELECT json_extract(payload, '$.acting_org_role') AS role, COUNT(*)
	FROM jobs INDEXED BY idx_jobs_running_updated_at
	WHERE state = 'running' AND json_valid(payload)
	AND json_type(payload, '$.acting_org_role') = 'text'
	AND json_extract(payload, '$.acting_org_role') <> ''
	GROUP BY role`

const countCurrentJobsByOrgRoleQueuedSQL = `SELECT json_extract(payload, '$.acting_org_role') AS role, COUNT(*)
	FROM jobs INDEXED BY idx_jobs_queued_created
	WHERE state = 'queued' AND json_valid(payload)
	AND json_type(payload, '$.acting_org_role') = 'text'
	AND json_extract(payload, '$.acting_org_role') <> ''
	GROUP BY role`

// CountCurrentJobsByOrgRole returns queued/running counts for every attributed
// role. It reads only the two partial active-state indexes rather than the
// historical jobs table.
func (s *Store) CountCurrentJobsByOrgRole(ctx context.Context) (map[string]map[string]int, error) {
	counts := map[string]map[string]int{}
	for _, query := range []struct {
		state string
		sql   string
	}{
		{state: "running", sql: countCurrentJobsByOrgRoleRunningSQL},
		{state: "queued", sql: countCurrentJobsByOrgRoleQueuedSQL},
	} {
		rows, err := s.db.QueryContext(ctx, query.sql)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var role string
			var count int
			if err := rows.Scan(&role, &count); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if counts[role] == nil {
				counts[role] = map[string]int{}
			}
			counts[role][query.state] = count
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return counts, nil
}

// CountJobsByOrgRoleSince returns one grouped state-count projection for all
// attributed org roles. A zero since includes the full job history.
func (s *Store) CountJobsByOrgRoleSince(ctx context.Context, since time.Time) (map[string]map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT json_extract(payload, '$.acting_org_role') AS role, state, COUNT(*)
		FROM jobs
		WHERE json_valid(payload)
		AND json_extract(payload, '$.acting_org_role') IS NOT NULL
		AND json_extract(payload, '$.acting_org_role') <> ''
		AND created_at >= ?
		GROUP BY role, state`, since.UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]map[string]int{}
	for rows.Next() {
		var role, state string
		var count int
		if err := rows.Scan(&role, &state, &count); err != nil {
			return nil, err
		}
		if counts[role] == nil {
			counts[role] = map[string]int{}
		}
		counts[role][state] = count
	}
	return counts, rows.Err()
}

// ListJobReposSince returns each distinct non-empty job repo, lowercased and
// sorted, with a job created at or after since. It feeds the unowned-repo
// diagnostic (#2363).
func (s *Store) ListJobReposSince(ctx context.Context, since time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT lower(trim(repo)) AS r
		FROM jobs
		WHERE trim(repo) <> '' AND created_at >= ?
		ORDER BY r`, since.UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var repos []string
	for rows.Next() {
		var repo string
		if err := rows.Scan(&repo); err != nil {
			return nil, err
		}
		repos = append(repos, repo)
	}
	return repos, rows.Err()
}

// listRunningJobsUpdatedBeforeSQL is ListRunningJobsUpdatedBefore's exact query,
// exported as a package-level const so the plan test (TestListRunningJobsUpdatedBeforeOrder)
// EXPLAINs the PRODUCTION text (binding the threshold as its `?` parameter) instead of
// a hand-copied duplicate.
// The `externally_driven = 0` predicate exempts session jobs (#657) from the
// stuck-running reaper: a "here"/prompt-import job is created directly running and
// held open by the calling session for as long as the work takes, so the daemon
// must never time it out and requeue it (which would try to Deliver work the
// engine never owned). Engine-driven jobs default externally_driven = 0, so their
// reaping is byte-identical.
const listRunningJobsUpdatedBeforeSQL = `SELECT id, agent, type, state, payload, model, parent_job_id, delegation_id, delegation_depth, delegated_by, root_killed, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, created_at, updated_at, repo
		FROM jobs WHERE state = 'running' AND externally_driven = 0 AND updated_at < ? ORDER BY updated_at`

// ListRunningJobsUpdatedBefore returns the running jobs whose updated_at predates
// the crash-backstop threshold. It orders by updated_at (not id) so the partial
// index idx_jobs_running_updated_at (WHERE state='running') satisfies both the
// filter and the ordering — an `ORDER BY id` defeated that index and forced a full
// primary-key scan of the whole jobs table each worker tick (#619). The state
// predicate is the SQL literal 'running' (not a bound parameter) for the same
// reason ListQueuedJobs inlines 'queued': SQLite only applies a partial index when
// it can prove the query's WHERE implies the index's predicate, which a bound
// `state = ?` prevents (EXPLAIN QUERY PLAN falls back to a scan + temp b-tree).
// Recovery callers process each row independently and do not depend on the
// ordering. created_at and updated_at are returned because the liveness evaluator
// applies a shorter age bound only when a recorded runtime PID is proven dead.
func (s *Store) ListRunningJobsUpdatedBefore(ctx context.Context, before time.Time) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, listRunningJobsUpdatedBeforeSQL, before.UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.ID, &job.Agent, &job.Type, &job.State, &job.Payload, &job.Model, &job.ParentJobID, &job.DelegationID, &job.DelegationDepth, &job.DelegatedBy, &job.RootKilled, &job.InputTokens, &job.OutputTokens, &job.CacheReadTokens, &job.CacheWriteTokens, &job.CreatedAt, &job.UpdatedAt, &job.Repo); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// bumpLifecycleGenerationSQL is a SET-clause fragment that advances a job's
// lifecycle generation whenever the write moves it INTO queued from some other
// state (#1407). It takes ONE bound argument: the destination state, which every
// caller already has to hand.
//
// It is a shared fragment rather than seven hand-written CASE expressions for the
// same reason the counter lives in SQL rather than in the callers: a rule copied
// N times is N chances to copy it wrong, and the copies drift independently. Every
// statement below that assigns jobs.state embeds this fragment, with no per-site
// reasoning about whether that particular statement "can" reach queued -- deciding
// per site is exactly how a policy ends up documented at five call sites and
// violated at three of them.
//
// `state` inside the CASE reads the row's PRE-UPDATE value: SQLite evaluates
// SET-clause expressions against the original row, so the comparison sees the
// state being left, not the one being written. The `state <> 'queued'` term makes
// the bump idempotent -- a queued -> queued write is not a new run and must not
// invalidate an in-flight advancement's anchor.
const bumpLifecycleGenerationSQL = `lifecycle_generation = lifecycle_generation + (CASE WHEN ? = 'queued' AND state <> 'queued' THEN 1 ELSE 0 END)`

func (s *Store) UpdateJobState(ctx context.Context, id string, state string) error {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	moved, err := updateJobState(ctx, tx, id, state, `UPDATE jobs SET state = ?, `+bumpLifecycleGenerationSQL+`, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, state, state, id)
	if err != nil {
		return err
	}
	if !moved {
		return fmt.Errorf("job %q not found", id)
	}
	return tx.Commit()
}

func (s *Store) TransitionJobState(ctx context.Context, id string, from string, to string) (bool, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	return s.transitionJobStateOnly(ctx, id, to, `UPDATE jobs SET state = ?, `+bumpLifecycleGenerationSQL+`, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ?`, to, to, id, from)
}

// transitionJobStateOnly runs one state-only compare-and-swap of job id to
// state `to` (updateJobState, with its requeue re-projection) in its own
// transaction.
func (s *Store) transitionJobStateOnly(ctx context.Context, id, to, query string, args ...any) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	moved, err := updateJobState(ctx, tx, id, to, query, args...)
	if err != nil || !moved {
		return false, err
	}
	return true, tx.Commit()
}

// TransitionJobStateAtGeneration is TransitionJobState with the LIFECYCLE
// GENERATION pinned and NO event written.
//
// It exists for a recovery pass that must convert a check-then-act into a
// compare-and-swap without leaving an audit row per attempt. A caller re-asserts
// (state, generation) as a self-transition to claim the exact run it decided
// about; a retry queued since that decision moves the generation, so the claim
// fails. Writing an event here instead would append one row per poll for as long
// as a fault persists, which is the unbounded job_events growth the advance-retry
// markers were reshaped to avoid (#598).
func (s *Store) TransitionJobStateAtGeneration(ctx context.Context, id string, from string, fromGeneration int64, to string) (bool, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	return s.transitionJobStateOnly(ctx, id, to, `UPDATE jobs SET state = ?, `+bumpLifecycleGenerationSQL+`, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ? AND lifecycle_generation = ?`, to, to, id, from, fromGeneration)
}

func (s *Store) TransitionJobStateWithEvent(ctx context.Context, id string, from string, to string, event JobEvent) (bool, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	moved, err := updateJobState(ctx, tx, id, to, `UPDATE jobs SET state = ?, `+bumpLifecycleGenerationSQL+`, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ?`, to, to, id, from)
	if err != nil {
		return false, err
	}
	if !moved {
		return false, tx.Commit()
	}
	if event.JobID == "" {
		event.JobID = id
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, event.JobID, event.Kind, event.Message); err != nil {
		return false, err
	}
	if err := resolveStoredAwaitedReviewFactTx(ctx, tx, id, to, s.blockingSeverityFor, time.Now().UTC()); err != nil {
		return false, err
	}
	return true, tx.Commit()

}

// TransitionJobStateWithEventAtGeneration is TransitionJobStateWithEvent whose
// compare-and-swap additionally pins the job's LIFECYCLE GENERATION (#1407).
//
// TransitionJobStateWithEvent anchors on the state string alone, which cannot
// distinguish "still the run I observed" from "a later run that happens to have
// reached the same state again". A caller settling a verdict it formed about a
// SPECIFIC run must use this instead: the generation only ever moves forward, so
// a stale settlement loses the CAS rather than overwriting a live lifecycle.
//
// It returns false, with no event written, when the row is not in `from` state OR
// not at `fromGeneration` -- the caller cannot tell the two apart from the return
// value alone and should re-read the row to classify what happened.
//
// additionalEvents land in the SAME transaction as the state write. A caller that
// owes follow-up work after the transition (cleanup, a synthetic result, a parent
// advance) uses one to record that debt durably, so a crash between the
// transition and the follow-up leaves a marker a later sweep can rediscover
// rather than a silently half-finished settlement.
func (s *Store) TransitionJobStateWithEventAtGeneration(ctx context.Context, id string, from string, fromGeneration int64, to string, event JobEvent, additionalEvents ...JobEvent) (bool, error) {
	return s.transitionJobStateAtGeneration(ctx, id, from, fromGeneration, nil, to, event, additionalEvents...)
}

// TransitionQueuedJobIfPayloadUnchanged is TransitionJobStateWithEventAtGeneration
// from queued that also requires the stored payload to be exactly expected:
// a verdict formed on a payload snapshot (a remote review's admission
// refusal, #3048) closes the job only if no route change, hold or other
// write landed since that snapshot. False means the row moved; the caller
// re-reads it.
func (s *Store) TransitionQueuedJobIfPayloadUnchanged(ctx context.Context, id string, fromGeneration int64, expected string, to string, event JobEvent, additionalEvents ...JobEvent) (bool, error) {
	return s.transitionJobStateAtGeneration(ctx, id, "queued", fromGeneration, &expected, to, event, additionalEvents...)
}

func (s *Store) transitionJobStateAtGeneration(ctx context.Context, id string, from string, fromGeneration int64, expectedPayload *string, to string, event JobEvent, additionalEvents ...JobEvent) (bool, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	query := `UPDATE jobs SET state = ?, ` + bumpLifecycleGenerationSQL + `, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ? AND lifecycle_generation = ?`
	args := []any{to, to, id, from, fromGeneration}
	if expectedPayload != nil {
		query += queuedPayloadUnchangedClause
		args = append(args, *expectedPayload)
	}
	moved, err := updateJobState(ctx, tx, id, to, query, args...)
	if err != nil {
		return false, err
	}
	if !moved {
		return false, tx.Commit()
	}
	if event.JobID == "" {
		event.JobID = id
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, event.JobID, event.Kind, event.Message); err != nil {
		return false, err
	}
	for _, additional := range additionalEvents {
		if additional.JobID == "" {
			additional.JobID = id
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, additional.JobID, additional.Kind, additional.Message); err != nil {
			return false, err
		}
	}
	if err := resolveStoredAwaitedReviewFactTx(ctx, tx, id, to, s.blockingSeverityFor, time.Now().UTC()); err != nil {
		return false, err
	}
	return true, tx.Commit()

}

// TransitionJobStatePayloadWithEventAtGeneration atomically settles one
// observed lifecycle while replacing its payload and recording its required
// event plus any additional events. As the payload-writing counterpart of
// TransitionJobStateWithEventAtGeneration, a stale run loses the compare-and-swap
// instead of rewriting the result of a newer lifecycle.
func (s *Store) TransitionJobStatePayloadWithEventAtGeneration(ctx context.Context, id string, from string, fromGeneration int64, to string, payload string, event JobEvent, additionalEvents ...JobEvent) (bool, error) {
	return s.transitionJobStatePayload(ctx, id, from, &fromGeneration, nil, nil, to, payload, event, additionalEvents...)
}

// JobRunner identifies the process that claimed a running job: the runner_pid
// and runner_boot_id ClaimRunningJob stamps into the claim.
type JobRunner struct {
	PID    int
	BootID string
}

// CurrentJobRunner is the identity this process stamps when it claims a job
// (os.Getpid(), BootID()), so a settlement can be anchored to its own claims.
func CurrentJobRunner() JobRunner {
	return JobRunner{PID: os.Getpid(), BootID: BootID()}
}

// TransitionClaimedRunningJobPayloadWithEvent settles a running job only while
// it is still the run that runner claimed at generation. It is the
// compare-and-swap of TransitionJobStatePayloadWithEventAtGeneration from
// running, plus the claiming process's identity, so a row that a different
// process claimed, or that was re-queued and claimed again, does not match.
func (s *Store) TransitionClaimedRunningJobPayloadWithEvent(ctx context.Context, id string, generation int64, runner JobRunner, to string, payload string, event JobEvent, additionalEvents ...JobEvent) (bool, error) {
	return s.transitionJobStatePayload(ctx, id, "running", &generation, &runner, nil, to, payload, event, additionalEvents...)
}

func (s *Store) transitionJobStatePayload(ctx context.Context, id string, from string, fromGeneration *int64, runner *JobRunner, expectedPayload *string, to string, payload string, event JobEvent, additionalEvents ...JobEvent) (bool, error) {
	s.runBeforeJobPayloadWrite(id)
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	projection := jobProjectionFromPayload(payload)
	query := `UPDATE jobs SET state = ?, ` + bumpLifecycleGenerationSQL + `, payload = ?, payload_rev = payload_rev + 1, model = COALESCE(NULLIF(?, ''), model), result_hash = ?, repo = ?, root_id = ?, pull_request = ?, blocker_retry_at = ?, blocker_suggested_action = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ? AND workflow_id = ?`
	args := []any{to, to, payload, jobModel(projection), jobResultHashFromPayload(payload), projection.Repo, jobRootID(id, projection), projection.PullRequest, projection.BlockerRetryAt,
		projection.BlockerSuggestedAction, id, from, projection.WorkflowID}
	if fromGeneration != nil {
		query += ` AND lifecycle_generation = ?`
		args = append(args, *fromGeneration)
	}
	if runner != nil {
		query += ` AND runner_pid = ? AND runner_boot_id = ?`
		args = append(args, runner.PID, strings.TrimSpace(runner.BootID))
	}
	if expectedPayload != nil {
		query += queuedPayloadUnchangedClause
		args = append(args, *expectedPayload)
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		if err := rejectWorkflowIDMismatch(ctx, tx, id, projection.WorkflowID); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if event.JobID == "" {
		event.JobID = id
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, event.JobID, event.Kind, event.Message); err != nil {
		return false, err
	}
	for _, additional := range additionalEvents {
		if additional.JobID == "" {
			additional.JobID = id
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, additional.JobID, additional.Kind, additional.Message); err != nil {
			return false, err
		}
	}
	if err := resolveStoredAwaitedReviewFactTx(ctx, tx, id, to, s.blockingSeverityFor, time.Now().UTC()); err != nil {
		return false, err
	}
	return true, tx.Commit()

}

// ClaimRunningJob is TransitionJobStateWithEvent specialized for the queued->
// running CLAIM, additionally stamping the claiming process's identity
// (runner_pid, runner_boot_id) in the SAME atomic UPDATE (#651). runner_pid is
// recorded for observability only — cross-boot recovery keys on runner_boot_id,
// never on the pid, because the daemon runs jobs in-process so the pid is the
// daemon's own, not the reparented worker's. runnerBootID is db.BootID(): "" off
// Linux, in which case the row is identity-less and only the existing age/lease
// recovery applies. It returns false (no event written) when the row was not in
// `from` state, exactly like TransitionJobStateWithEvent.
func (s *Store) ClaimRunningJob(ctx context.Context, id string, from string, to string, event JobEvent, runnerPID int, runnerBootID string) (bool, error) {
	return s.claimRunningJob(ctx, id, from, to, event, runnerPID, runnerBootID, nil, nil, nil)
}

// ClaimRunningJobAtGeneration claims only the lifecycle that passed admission.
// Re-queues between admission and claim cannot consume a later generation.
func (s *Store) ClaimRunningJobAtGeneration(ctx context.Context, id string, from string, generation int64, to string, event JobEvent, runnerPID int, runnerBootID string) (bool, error) {
	return s.claimRunningJob(ctx, id, from, to, event, runnerPID, runnerBootID, &generation, nil, nil)
}

// ClaimQueuedJobIfPayloadUnchanged is ClaimRunningJobAtGeneration from queued
// that also requires the stored payload to be exactly expected, so a delivery
// admitted on a payload snapshot does not start after its route changed
// (#3048). A replacement that differs from expected is stored as the payload
// in the same write, so what admission resolved is recorded only by the
// delivery that won; pass expected to leave the payload, and its revision,
// untouched.
func (s *Store) ClaimQueuedJobIfPayloadUnchanged(ctx context.Context, id string, generation int64, expected string, replacement string, to string, event JobEvent, runnerPID int, runnerBootID string) (bool, error) {
	if replacement == expected {
		return s.claimRunningJob(ctx, id, "queued", to, event, runnerPID, runnerBootID, &generation, &expected, nil)
	}
	return s.claimRunningJob(ctx, id, "queued", to, event, runnerPID, runnerBootID, &generation, &expected, &replacement)
}

func (s *Store) claimRunningJob(ctx context.Context, id string, from string, to string, event JobEvent, runnerPID int, runnerBootID string, generation *int64, expectedPayload *string, replacementPayload *string) (bool, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	query := `UPDATE jobs SET state = ?, ` + bumpLifecycleGenerationSQL + `, runner_pid = ?, runner_boot_id = ?, updated_at = CURRENT_TIMESTAMP`
	args := []any{to, to, runnerPID, strings.TrimSpace(runnerBootID)}
	// Only a claim that writes a payload touches the column: an UPDATE OF
	// payload trigger fires even for an unchanged value.
	if replacementPayload != nil {
		query += `, payload = ?, payload_rev = payload_rev + 1`
		args = append(args, *replacementPayload)
	}
	query += ` WHERE id = ? AND state = ?`
	args = append(args, id, from)
	if generation != nil {
		query += ` AND lifecycle_generation = ?`
		args = append(args, *generation)
	}
	if expectedPayload != nil {
		query += queuedPayloadUnchangedClause
		args = append(args, *expectedPayload)
	}
	moved, err := updateJobState(ctx, tx, id, to, query, args...)
	if err != nil {
		return false, err
	}
	if !moved {
		return false, tx.Commit()
	}
	if event.JobID == "" {
		event.JobID = id
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, event.JobID, event.Kind, event.Message); err != nil {
		return false, err
	}
	return true, tx.Commit()

}

// listRunningJobIDsFromForeignBootSQL sorts by +id (#2913): a bare ORDER BY id
// let the planner satisfy the sort by walking the primary-key index, which
// scanned every job (and its payload pages) every 15 seconds to find the few
// running ones. The unary + leaves the partial running index to find them.
const listRunningJobIDsFromForeignBootSQL = `SELECT id FROM jobs
		WHERE state = 'running' AND runner_boot_id != '' AND runner_boot_id != ?
		ORDER BY +id`

// ListRunningJobIDsFromForeignBoot returns running jobs whose recorded runner
// belongs to a previous host boot. It does not change state: daemon recovery
// owns the terminal policy and records the evidence-bearing transition.
func (s *Store) ListRunningJobIDsFromForeignBoot(ctx context.Context, currentBootID string) ([]string, error) {
	currentBootID = strings.TrimSpace(currentBootID)
	if currentBootID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, listRunningJobIDsFromForeignBootSQL, currentBootID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListRunningJobsClaimedBy returns the engine-driven running jobs whose claim
// carries runner's identity. Session jobs are excluded: they are externally
// driven, so no daemon worker ever claims them. The literal 'running' keeps the
// partial index idx_jobs_running_updated_at usable (see ListRunningJobsUpdatedBefore).
func (s *Store) ListRunningJobsClaimedBy(ctx context.Context, runner JobRunner) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE state = 'running' AND externally_driven = 0 AND runner_pid = ? AND runner_boot_id = ?
		ORDER BY updated_at`, runner.PID, strings.TrimSpace(runner.BootID))
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// ErrSupersedeAdvanceOwned is returned when a retry loses the ownership predicate:
// a supersession recovery owns this job's parent advance right now, and re-queueing
// it would roll the lifecycle over mid-advance.
var ErrSupersedeAdvanceOwned = errors.New("supersession parent-advance owns this job")

// TransitionJobStatePayloadWithEventUnlessAdvanceOwned is
// TransitionJobStatePayloadWithEvent with the advance-ownership exclusion in the
// SAME statement. RetryJob uses it so claim absence and the terminal-to-queued
// transition commit together; a separate pre-check loses to a recovery pass that
// acquires ownership in between.
func (s *Store) TransitionJobStatePayloadWithEventUnlessAdvanceOwned(ctx context.Context, id string, from string, to string, payload string, now time.Time, event JobEvent, extraEvents ...JobEvent) (bool, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	projection := jobProjectionFromPayload(payload)
	result, err := tx.ExecContext(ctx, `UPDATE jobs SET state = ?, `+bumpLifecycleGenerationSQL+`, payload = ?, payload_rev = payload_rev + 1, model = COALESCE(NULLIF(?, ''), model), result_hash = ?, repo = ?, root_id = ?, pull_request = ?, blocker_retry_at = ?, blocker_suggested_action = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND state = ? AND workflow_id = ?`+noLiveSupersedeAdvanceLockSQL,
		to, to, payload, jobModel(projection), jobResultHashFromPayload(payload), projection.Repo, jobRootID(id, projection), projection.PullRequest, projection.BlockerRetryAt,
		projection.BlockerSuggestedAction, id, from, projection.WorkflowID, formatResourceLockTime(now))
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		if err := rejectWorkflowIDMismatch(ctx, tx, id, projection.WorkflowID); err != nil {
			return false, err
		}
		owned, ownErr := advanceOwnershipHeldAnyTokenTx(ctx, tx, SupersedeAdvanceLockKeyPrefix+id, now)
		if ownErr != nil {
			return false, ownErr
		}
		if owned {
			return false, fmt.Errorf("%w: job %s", ErrSupersedeAdvanceOwned, id)
		}
		return false, tx.Commit()
	}
	if event.JobID == "" {
		event.JobID = id
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, event.JobID, event.Kind, event.Message); err != nil {
		return false, err
	}
	for _, extra := range extraEvents {
		if extra.JobID == "" {
			extra.JobID = id
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, extra.JobID, extra.Kind, extra.Message); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()

}

func (s *Store) TransitionJobStatePayloadWithEvent(ctx context.Context, id string, from string, to string, payload string, event JobEvent, extraEvents ...JobEvent) (bool, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	projection := jobProjectionFromPayload(payload)
	result, err := tx.ExecContext(ctx, `UPDATE jobs SET state = ?, `+bumpLifecycleGenerationSQL+`, payload = ?, payload_rev = payload_rev + 1, model = COALESCE(NULLIF(?, ''), model), result_hash = ?, repo = ?, root_id = ?, pull_request = ?, blocker_retry_at = ?, blocker_suggested_action = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ? AND workflow_id = ?`,
		to, to, payload, jobModel(projection), jobResultHashFromPayload(payload), projection.Repo, jobRootID(id, projection), projection.PullRequest, projection.BlockerRetryAt,
		projection.BlockerSuggestedAction, id, from, projection.WorkflowID)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		if err := rejectWorkflowIDMismatch(ctx, tx, id, projection.WorkflowID); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if event.JobID == "" {
		event.JobID = id
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, event.JobID, event.Kind, event.Message); err != nil {
		return false, err
	}
	for _, extra := range extraEvents {
		if extra.JobID == "" {
			extra.JobID = id
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, extra.JobID, extra.Kind, extra.Message); err != nil {
			return false, err
		}
	}
	if err := resolveStoredAwaitedReviewFactTx(ctx, tx, id, to, s.blockingSeverityFor, time.Now().UTC()); err != nil {
		return false, err
	}
	return true, tx.Commit()

}

// JobUsage carries per-job token counts for UpdateJobUsage and
// TransitionJobStatePayloadUsageWithEvent. Negative counts are clamped to 0.
type JobUsage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
}

func clampJobUsage(usage JobUsage) JobUsage {
	if usage.InputTokens < 0 {
		usage.InputTokens = 0
	}
	if usage.OutputTokens < 0 {
		usage.OutputTokens = 0
	}
	if usage.CacheReadTokens < 0 {
		usage.CacheReadTokens = 0
	}
	if usage.CacheWriteTokens < 0 {
		usage.CacheWriteTokens = 0
	}
	return usage
}

// TransitionJobStatePayloadUsageWithEvent atomically closes externally driven
// work with the model and token evidence supplied by its caller. It mirrors
// TransitionJobStatePayloadWithEvent's state/payload/event behavior while keeping
// the usage write in the same transaction. Negative token values are clamped to
// zero defensively; the CLI rejects them before reaching this layer.
func (s *Store) TransitionJobStatePayloadUsageWithEvent(ctx context.Context, id string, from string, to string, payload string, model string, usage JobUsage, event JobEvent, extraEvents ...JobEvent) (bool, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	usage = clampJobUsage(usage)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	projection := jobProjectionFromPayload(payload)
	result, err := tx.ExecContext(ctx, `UPDATE jobs SET state = ?, `+bumpLifecycleGenerationSQL+`, payload = ?, payload_rev = payload_rev + 1, model = ?, input_tokens = ?, output_tokens = ?, cache_read_tokens = ?, cache_write_tokens = ?, result_hash = ?, repo = ?, root_id = ?, pull_request = ?, blocker_retry_at = ?, blocker_suggested_action = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ? AND workflow_id = ?`,
		to, to, payload, strings.TrimSpace(model), usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens, jobResultHashFromPayload(payload), projection.Repo, jobRootID(id, projection), projection.PullRequest,
		projection.BlockerRetryAt, projection.BlockerSuggestedAction, id, from, projection.WorkflowID)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		if err := rejectWorkflowIDMismatch(ctx, tx, id, projection.WorkflowID); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if event.JobID == "" {
		event.JobID = id
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, event.JobID, event.Kind, event.Message); err != nil {
		return false, err
	}
	for _, extra := range extraEvents {
		if extra.JobID == "" {
			extra.JobID = id
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, extra.JobID, extra.Kind, extra.Message); err != nil {
			return false, err
		}
	}
	if err := resolveStoredAwaitedReviewFactTx(ctx, tx, id, to, s.blockingSeverityFor, time.Now().UTC()); err != nil {
		return false, err
	}
	return true, tx.Commit()

}

// TransitionJobStatePayloadWithEventAndTaskTransition is the retry path's
// cross-row transaction: a dismissed task is explicitly recovered before its
// job is re-queued, and either both lifecycle events commit or neither does.
// now is required because the job transition carries the advance-ownership
// exclusion in its own statement: this arm re-queues exactly like the plain one,
// so it must refuse for the same reason (#1673) rather than being the hole the
// other arm's guard leaves open.
func (s *Store) TransitionJobStatePayloadWithEventAndTaskTransition(ctx context.Context, id string, from string, to string, payload string, now time.Time, event JobEvent, taskID string, taskFrom string, taskTo string, taskKind string, taskReason string) (bool, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	taskResult, err := tx.ExecContext(ctx, `UPDATE tasks SET state = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ?`,
		taskTo, taskID, taskFrom)
	if err != nil {
		return false, err
	}
	taskAffected, err := taskResult.RowsAffected()
	if err != nil {
		return false, err
	}
	if taskAffected != 1 {
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, taskID).Scan(&current); err != nil {
			return false, err
		}
		return false, fmt.Errorf("PR %s is %s; retry requires explicit recovery from %s", taskID, current, taskFrom)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_events(task_id, kind, from_state, to_state, reason)
		VALUES (?, ?, ?, ?, ?)`, taskID, taskKind, taskFrom, taskTo, taskReason); err != nil {
		return false, err
	}

	projection := jobProjectionFromPayload(payload)
	result, err := tx.ExecContext(ctx, `UPDATE jobs SET state = ?, `+bumpLifecycleGenerationSQL+`, payload = ?, payload_rev = payload_rev + 1, model = COALESCE(NULLIF(?, ''), model), result_hash = ?, repo = ?, root_id = ?, pull_request = ?, blocker_retry_at = ?, blocker_suggested_action = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND state = ? AND workflow_id = ?`+noLiveSupersedeAdvanceLockSQL,
		to, to, payload, jobModel(projection), jobResultHashFromPayload(payload), projection.Repo, jobRootID(id, projection), projection.PullRequest, projection.BlockerRetryAt,
		projection.BlockerSuggestedAction, id, from, projection.WorkflowID, formatResourceLockTime(now))
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		if err := rejectWorkflowIDMismatch(ctx, tx, id, projection.WorkflowID); err != nil {
			return false, err
		}
		owned, ownErr := advanceOwnershipHeldAnyTokenTx(ctx, tx, SupersedeAdvanceLockKeyPrefix+id, now)
		if ownErr != nil {
			return false, ownErr
		}
		if owned {
			return false, fmt.Errorf("%w: job %s", ErrSupersedeAdvanceOwned, id)
		}
		return false, nil
	}
	if event.JobID == "" {
		event.JobID = id
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, event.JobID, event.Kind, event.Message); err != nil {
		return false, err
	}
	return true, tx.Commit()

}

// UpdateJobPayload unconditionally replaces a job's whole payload without a
// compare-and-swap. Callers that read, modify one or more fields, and write
// back MUST use ModifyJobPayload so concurrent field updates are not lost
// (#3071).
func (s *Store) UpdateJobPayload(ctx context.Context, id string, payload string) error {
	updated, err := s.updateJobPayload(ctx, id, payload, nil, "", nil)
	if err != nil {
		return err
	}
	if !updated {
		return fmt.Errorf("job %q not found", id)
	}
	return nil
}

func (s *Store) updateJobPayload(ctx context.Context, id string, payload string, atGeneration *int64, requireState string, expectedPayload *string) (bool, error) {
	s.runBeforeJobPayloadWrite(id)
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	projection := jobProjectionFromPayload(payload)
	query := `UPDATE jobs SET payload = ?, payload_rev = payload_rev + 1, model = COALESCE(NULLIF(?, ''), model), result_hash = ?, repo = ?, root_id = ?, pull_request = ?, blocker_retry_at = ?, blocker_suggested_action = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND workflow_id = ?`
	args := []any{payload, jobModel(projection), jobResultHashFromPayload(payload), projection.Repo, jobRootID(id, projection), projection.PullRequest, projection.BlockerRetryAt,
		projection.BlockerSuggestedAction, id, projection.WorkflowID}
	if atGeneration != nil {
		query += ` AND lifecycle_generation = ?`
		args = append(args, *atGeneration)
	}
	if requireState != "" {
		query += ` AND state = ?`
		args = append(args, requireState)
	}
	if expectedPayload != nil {
		query += queuedPayloadUnchangedClause
		args = append(args, *expectedPayload)
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		if err := rejectWorkflowIDMismatch(ctx, tx, id, projection.WorkflowID); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	return true, tx.Commit()
}

// UpdateJobPayloadAtGeneration is UpdateJobPayload with the job's LIFECYCLE
// GENERATION folded into the same UPDATE (#1620).
//
// UpdateJobPayload predicates on (id, workflow_id) only. A caller that reads the
// row, decides the generation it observed is still current, and only THEN writes
// therefore has a window between the check and the write: a retry claiming the
// row inside it bumps the generation, and the now-stale writer overwrites the NEW
// run's payload with the old run's. Making the generation part of the WHERE turns
// that read-decide-write into one compare-and-swap, so the check cannot go stale
// before the write it guards.
//
// Losing the CAS returns false with the row untouched, and is NOT an error: it
// means the payload being written describes a superseded run, and writing nothing
// is the correct outcome. Callers must not retry it. As with
// TransitionJobStatePayloadWithEventAtGeneration, false alone cannot say whether
// the state, the generation, or the row's existence is what failed to match; a
// caller that needs to know re-reads the row.
//
// UpdateJobPayload itself is deliberately left alone: its callers write payloads
// that are not anchored to an observed run, and giving them a CAS they never
// consented to would silently start dropping their writes.
// RerouteQueuedJobPayload replaces a job's payload and records event in one
// transaction, only while the job is still queued at atGeneration. It reports
// false, changing nothing, if the job was claimed, cancelled or re-queued.
func (s *Store) RerouteQueuedJobPayload(ctx context.Context, id string, payload string, atGeneration int64, event JobEvent) (bool, error) {
	return s.rerouteQueuedJob(ctx, id, payload, atGeneration, &event, "", nil)
}

// RouteQueuedJobRemote is RerouteQueuedJobPayload for a payload that moves the
// job to the remote backend. It is admitted only if one more attempt at
// perAttemptUSD would fit the cost cap ReserveExecBackendAttempt enforces for
// the payload's provider, counting that provider's attempts already billing at
// their own reserved dollars and its queued or running remote jobs that have
// not reserved yet at perAttemptUSD. Another provider's attempts and jobs hold
// none of this cap. A job's provider is its payload exec_provider, absent
// meaning e2b. The count and the write are one statement, so concurrent callers
// cannot both take the last slot.
//
// A queued review the review overlap hold (#2726) holds is left out of the
// count (routeCapHeldReviewSQL): it may have been routed before its hold began,
// and it cannot start until its holder ends, so counting it would let a held
// review keep an unrelated one waiting for the whole hold. So is a queued job
// held until a future blocker_retry_at (a review waiting for its CI, #3048, or
// for provider capacity): it reserves nothing and cannot start before then, and
// it is counted again once its hold lapses.
func (s *Store) RouteQueuedJobRemote(ctx context.Context, id string, payload string, atGeneration int64, cap ExecBackendCostCap, event JobEvent) (bool, error) {
	if !cap.Configured || cap.MaxReservedUSD <= 0 || cap.PerAttemptUSD <= 0 {
		return false, nil
	}
	var routed struct {
		ExecProvider string `json:"exec_provider"`
	}
	if err := json.Unmarshal([]byte(payload), &routed); err != nil {
		return false, fmt.Errorf("decode routed job payload: %w", err)
	}
	provider := strings.TrimSpace(routed.ExecProvider)
	if provider == "" {
		provider = "e2b"
	}
	marks, states := billingStatePlaceholders()
	pending := `(SELECT COUNT(*) FROM jobs r WHERE r.state IN ('queued','running') AND json_extract(r.payload, '$.exec_backend') = 'remote'
		AND COALESCE(NULLIF(json_extract(r.payload, '$.exec_provider'), ''), 'e2b') = ?
		AND r.id NOT IN (SELECT a.job_id FROM execbackend_attempts a WHERE a.provider = ? AND a.state IN (` + marks + `))
		AND NOT (` + routeCapHeldReviewSQL + `)
		AND NOT (r.state = 'queued' AND COALESCE(julianday(r.blocker_retry_at) > julianday(?), 0)))`
	pendingArgs := append(append([]any{provider, provider}, states...), time.Now().UTC().Format(time.RFC3339Nano))
	billing := `FROM execbackend_attempts WHERE provider = ? AND state IN (` + marks + `)`
	billingArgs := append([]any{provider}, states...)
	clause := ` AND (SELECT COALESCE(SUM(cost_reserved_usd), 0) ` + billing + `)
		+ (` + pending + ` + 1) * ? <= ?`
	args := append(append(append([]any{}, billingArgs...), pendingArgs...), cap.PerAttemptUSD, cap.MaxReservedUSD)
	if cap.MaxConcurrent > 0 {
		clause += ` AND (SELECT COUNT(*) ` + billing + `) + ` + pending + ` + 1 <= ?`
		args = append(append(append(args, billingArgs...), pendingArgs...), cap.MaxConcurrent)
	}
	return s.rerouteQueuedJob(ctx, id, payload, atGeneration, &event, clause, args)
}

// ReviewIdentity is the canonical form of a review's repo or head for the
// review overlap hold (#2726): whitespace trimmed as strings.TrimSpace trims it
// and ASCII letters lowered. It is exactly what reviewIdentitySQL computes in
// SQLite, whose trim takes the same whitespace set and whose lower folds ASCII
// only, so the scheduler's hold and the routing cap's held-review rule agree on
// every repo and head (#2737).
func ReviewIdentity(s string) string {
	s = strings.TrimSpace(s)
	for i := 0; i < len(s); i++ {
		if 'A' <= s[i] && s[i] <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if 'A' <= b[j] && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// reviewIdentityTrimChars is the SQLite char() argument list of every rune
// strings.TrimSpace trims: unicode.IsSpace is the White_Space property.
var reviewIdentityTrimChars = func() string {
	var codes []string
	for _, r := range unicode.White_Space.R16 {
		for c := uint32(r.Lo); c <= uint32(r.Hi); c += uint32(r.Stride) {
			codes = append(codes, strconv.FormatUint(uint64(c), 10))
		}
	}
	for _, r := range unicode.White_Space.R32 {
		for c := r.Lo; c <= r.Hi; c += r.Stride {
			codes = append(codes, strconv.FormatUint(uint64(c), 10))
		}
	}
	return strings.Join(codes, ",")
}()

// reviewIdentitySQL is ReviewIdentity of the SQL text expression expr.
func reviewIdentitySQL(expr string) string {
	return "lower(trim(" + expr + ", char(" + reviewIdentityTrimChars + ")))"
}

// routeCapHeldReviewSQL is true for a jobs row r that is a queued review the
// review overlap hold (#2726) holds by a running review: an engine-owned review
// (externally_driven = 0) of the same repo and pull request, by the projected
// columns, is running at a different payload head. It is the hold's rule for
// running holders, repo and head compared by ReviewIdentity as the hold
// compares them; a sibling the daemon has dispatched but not yet claimed is
// in-process state the store cannot see, so a review held only by that counts
// until the sibling claims. Every term is non-NULL, so NOT (...) never drops a
// row from the count by accident. The EXISTS reads the running partial index:
// INDEXED BY is required, left to itself SQLite builds an automatic index over
// the whole jobs table on every execution (measured with EXPLAIN QUERY PLAN,
// TestRouteCapHeldReviewSQLReadsTheRunningIndex).
var routeCapHeldReviewSQL = `r.state = 'queued' AND r.type = 'review' AND ` + reviewIdentitySQL(`COALESCE(r.repo, '')`) + ` != '' AND COALESCE(r.pull_request, 0) > 0
		AND ` + reviewIdentitySQL(`COALESCE(json_extract(r.payload, '$.head_sha'), '')`) + ` != ''
		AND EXISTS (SELECT 1 FROM jobs h INDEXED BY idx_jobs_running_updated_at WHERE h.state = 'running' AND h.type = 'review' AND h.externally_driven = 0
			AND ` + reviewIdentitySQL(`COALESCE(h.repo, '')`) + ` = ` + reviewIdentitySQL(`r.repo`) + ` AND h.pull_request = r.pull_request
			AND ` + reviewIdentitySQL(`COALESCE(json_extract(h.payload, '$.head_sha'), '')`) + ` != ''
			AND ` + reviewIdentitySQL(`COALESCE(json_extract(h.payload, '$.head_sha'), '')`) + ` != ` + reviewIdentitySQL(`json_extract(r.payload, '$.head_sha')`) + `)`

// rerouteQueuedJob is the one queued-payload write: it replaces payload and
// every projection column it feeds, while the job is queued at atGeneration
// and clause holds, and records event, if any, in the same transaction.
func (s *Store) rerouteQueuedJob(ctx context.Context, id string, payload string, atGeneration int64, event *JobEvent, clause string, clauseArgs []any) (bool, error) {
	s.runBeforeJobPayloadWrite(id)
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	projection := jobProjectionFromPayload(payload)
	args := []any{payload, jobModel(projection), jobResultHashFromPayload(payload), projection.Repo, jobRootID(id, projection), projection.PullRequest, projection.BlockerRetryAt,
		projection.BlockerSuggestedAction, id, projection.WorkflowID, atGeneration}
	result, err := tx.ExecContext(ctx, `UPDATE jobs SET payload = ?, payload_rev = payload_rev + 1, model = COALESCE(NULLIF(?, ''), model), result_hash = ?, repo = ?, root_id = ?, pull_request = ?, blocker_retry_at = ?, blocker_suggested_action = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND workflow_id = ? AND lifecycle_generation = ? AND state = 'queued'`+clause,
		append(args, clauseArgs...)...)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		if err := rejectWorkflowIDMismatch(ctx, tx, id, projection.WorkflowID); err != nil {
			return false, err
		}
		return false, nil
	}
	if event != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message, runtime, provider) VALUES (?, ?, ?, ?, ?)`,
			id, event.Kind, event.Message, event.Runtime, event.Provider); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// queuedPayloadUnchangedClause makes a queued-payload write a compare-and-swap
// on the exact payload the caller read (#3048): any other write since that
// read (a claim, a hold, a reroute, an isolation restore) makes it change
// nothing, so the caller re-reads and re-applies its own change instead of
// writing another writer's fields back to what it read. payload is NOT NULL,
// so IS compares exactly as = would; it is spelled IS so the clause cannot be
// mistaken for a payload assignment (TestEveryPayloadWriteBumpsRevision2963).
const queuedPayloadUnchangedClause = ` AND payload IS ?`

// UpdateQueuedJobPayloadIfUnchanged writes payload only while the job is
// queued at atGeneration and its stored payload is still exactly expected.
func (s *Store) UpdateQueuedJobPayloadIfUnchanged(ctx context.Context, id string, expected string, payload string, atGeneration int64) (bool, error) {
	return s.rerouteQueuedJob(ctx, id, payload, atGeneration, nil, queuedPayloadUnchangedClause, []any{expected})
}

// RerouteQueuedJobPayloadIfUnchanged is UpdateQueuedJobPayloadIfUnchanged
// that also records event in the same transaction.
func (s *Store) RerouteQueuedJobPayloadIfUnchanged(ctx context.Context, id string, expected string, payload string, atGeneration int64, event JobEvent) (bool, error) {
	return s.rerouteQueuedJob(ctx, id, payload, atGeneration, &event, queuedPayloadUnchangedClause, []any{expected})
}

// RecordQueuedJobEventIfPayloadUnchanged records event only while the job is
// queued at atGeneration and its stored payload is still exactly expected,
// and reports whether it did. It writes no payload, so a reader's note on a
// snapshot cannot outlive a writer that changed the job since (#3048).
func (s *Store) RecordQueuedJobEventIfPayloadUnchanged(ctx context.Context, id string, expected string, atGeneration int64, event JobEvent) (bool, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	result, err := s.db.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message, runtime, provider)
		SELECT id, ?, ?, ?, ? FROM jobs WHERE id = ? AND lifecycle_generation = ? AND state = 'queued'`+queuedPayloadUnchangedClause,
		event.Kind, event.Message, event.Runtime, event.Provider, id, atGeneration, expected)
	if err != nil {
		return false, err
	}
	inserted, err := result.RowsAffected()
	return inserted == 1, err
}

// UpdateJobPayloadAtGeneration unconditionally replaces a job's whole payload
// at atGeneration without comparing the prior payload bytes. Callers that
// read-modify-write MUST use ModifyJobPayload with AtGeneration set (#3071).
func (s *Store) UpdateJobPayloadAtGeneration(ctx context.Context, id string, payload string, atGeneration int64) (bool, error) {
	return s.updateJobPayload(ctx, id, payload, &atGeneration, "", nil)
}

// UpdateJobPayloadAndStateWithEvent unconditionally replaces a job's whole
// payload and state and appends event. It is intended for whole-payload
// replacements (no prior read-modify-write); read-modify-write transitions
// MUST use ModifyJobPayloadAndTransitionWithEvent (#3071).
func (s *Store) UpdateJobPayloadAndStateWithEvent(ctx context.Context, id string, payload string, state string, event JobEvent) error {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	projection := jobProjectionFromPayload(payload)
	result, err := tx.ExecContext(ctx, `UPDATE jobs SET state = ?, `+bumpLifecycleGenerationSQL+`, payload = ?, payload_rev = payload_rev + 1, model = COALESCE(NULLIF(?, ''), model), result_hash = ?, repo = ?, root_id = ?, pull_request = ?, blocker_retry_at = ?, blocker_suggested_action = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND workflow_id = ?`,
		state, state, payload, jobModel(projection), jobResultHashFromPayload(payload), projection.Repo, jobRootID(id, projection), projection.PullRequest, projection.BlockerRetryAt,
		projection.BlockerSuggestedAction, id, projection.WorkflowID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		if err := rejectWorkflowIDMismatch(ctx, tx, id, projection.WorkflowID); err != nil {
			return err
		}
		return requireAffected(result, "job", id)
	}
	if event.JobID == "" {
		event.JobID = id
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, event.JobID, event.Kind, event.Message); err != nil {
		return err
	}
	if err := resolveStoredAwaitedReviewFactTx(ctx, tx, id, state, s.blockingSeverityFor, time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()

}

// ErrJobPayloadCASExhausted is returned by ModifyJobPayload and
// ModifyJobPayloadAndTransitionWithEvent when bounded compare-and-swap retries
// are exhausted because concurrent writers kept changing the payload.
var ErrJobPayloadCASExhausted = errors.New("job payload compare-and-swap retries exhausted")

const defaultJobPayloadCASAttempts = 8

// ModifyJobPayloadOptions configures a compare-and-swap read-modify-write of a
// job's payload (#3071).
//
// A missing job follows the predicates: with AtGeneration or RequireState set
// it is one more way the job is no longer the one the caller saw, so it
// returns (false, nil); with neither set it is an error (sql.ErrNoRows),
// matching UpdateJobPayload's refusal to write a job that does not exist.
type ModifyJobPayloadOptions struct {
	// AtGeneration, when non-nil, requires lifecycle_generation = *AtGeneration.
	// A generation mismatch returns (false, nil) with the row untouched.
	AtGeneration *int64
	// RequireState, when non-empty, requires state = RequireState.
	// A state mismatch returns (false, nil) with the row untouched.
	RequireState string
	// maxAttempts bounds the CAS retry loop in tests. Zero defaults to 8.
	maxAttempts int
}

// ModifyJobPayload performs a bounded compare-and-swap read-modify-write of
// job id's payload (#3071). On each attempt it reads the current row, calls
// modify(current) to compute the next payload, and writes with
// `AND payload IS ?` plus any generation/state predicates in opts. If another
// writer modified the payload between the read and the write, ModifyJobPayload
// re-reads and re-applies modify up to defaultJobPayloadCASAttempts times.
//
// Returns (true, nil) when the write committed, (false, nil) when modify
// returned write=false or a generation/state predicate did not match, and
// (false, ErrJobPayloadCASExhausted) when all attempts lost the payload CAS.
func (s *Store) ModifyJobPayload(ctx context.Context, id string, opts ModifyJobPayloadOptions, modify func(current Job) (next string, write bool, err error)) (bool, error) {
	maxAttempts := opts.maxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultJobPayloadCASAttempts
	}
	predicated := opts.AtGeneration != nil || opts.RequireState != ""
	for attempt := 0; attempt < maxAttempts; attempt++ {
		current, err := s.GetJob(ctx, id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) && predicated {
				return false, nil
			}
			return false, err
		}
		if opts.AtGeneration != nil && current.LifecycleGeneration != *opts.AtGeneration {
			return false, nil
		}
		if opts.RequireState != "" && current.State != opts.RequireState {
			return false, nil
		}
		next, write, err := modify(current)
		if err != nil {
			return false, err
		}
		if !write {
			return false, nil
		}
		written, err := s.updateJobPayload(ctx, id, next, opts.AtGeneration, opts.RequireState, &current.Payload)
		if err != nil {
			return false, err
		}
		if written {
			return true, nil
		}
	}
	if predicated {
		current, err := s.GetJob(ctx, id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if (opts.AtGeneration != nil && current.LifecycleGeneration != *opts.AtGeneration) ||
			(opts.RequireState != "" && current.State != opts.RequireState) {
			return false, nil
		}
	}
	return false, fmt.Errorf("%w: job %s after %d attempts", ErrJobPayloadCASExhausted, id, maxAttempts)
}

// ModifyJobPayloadAndTransitionWithEvent atomically updates job id's payload
// (guarded by a compare-and-swap on the payload read), transitions its state
// from `from` to `to`, bumps lifecycle_generation per bumpLifecycleGenerationSQL,
// appends event (and additionalEvents), and resolves any awaited review facts
// in a single transaction (#3071).
func (s *Store) ModifyJobPayloadAndTransitionWithEvent(ctx context.Context, id string, from string, to string, opts ModifyJobPayloadOptions, event JobEvent, modify func(current Job) (next string, write bool, err error), additionalEvents ...JobEvent) (bool, error) {
	maxAttempts := opts.maxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultJobPayloadCASAttempts
	}
	opts.RequireState = from
	for attempt := 0; attempt < maxAttempts; attempt++ {
		current, err := s.GetJob(ctx, id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if current.State != from {
			return false, nil
		}
		if opts.AtGeneration != nil && current.LifecycleGeneration != *opts.AtGeneration {
			return false, nil
		}
		next, write, err := modify(current)
		if err != nil {
			return false, err
		}
		if !write {
			return false, nil
		}
		transitioned, err := s.transitionJobStatePayload(ctx, id, from, opts.AtGeneration, nil, &current.Payload, to, next, event, additionalEvents...)
		if err != nil {
			return false, err
		}
		if transitioned {
			return true, nil
		}
	}
	current, err := s.GetJob(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if current.State != from || (opts.AtGeneration != nil && current.LifecycleGeneration != *opts.AtGeneration) {
		return false, nil
	}
	return false, fmt.Errorf("%w: job %s after %d attempts", ErrJobPayloadCASExhausted, id, maxAttempts)
}

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func rejectWorkflowIDMismatch(ctx context.Context, q queryRower, id, incoming string) error {
	var stored string
	err := q.QueryRowContext(ctx, `SELECT workflow_id FROM jobs WHERE id = ?`, id).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if stored != incoming {
		return fmt.Errorf("job %q workflow id is immutable: stored %q, incoming %q", id, stored, incoming)
	}
	return nil
}

// UpdateJobUsage records the runtime token usage for a job (best-effort capture
// from the runtime adapters; see internal/runtime). Negative values are clamped
// to 0 so a malformed runtime usage report can never push a tree's aggregate
// below zero (#338 Part B / ruflo design reference #380). It does not touch
// updated_at: usage is captured at delivery time alongside the existing payload
// write and is purely additive accounting, not a state transition.
func (s *Store) UpdateJobUsage(ctx context.Context, id string, usage JobUsage) error {
	usage = clampJobUsage(usage)
	// Accumulate rather than overwrite: a job can be delivered more than once (a
	// malformed-output repair retry re-delivers the same job.ID), so each delivery
	// adds its usage instead of clobbering the prior write. The per-delta clamp to
	// 0 above keeps the running total monotonic.
	result, err := s.db.ExecContext(ctx, `UPDATE jobs SET input_tokens = input_tokens + ?, output_tokens = output_tokens + ?, cache_read_tokens = cache_read_tokens + ?, cache_write_tokens = cache_write_tokens + ? WHERE id = ?`,
		usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens, id)
	if err != nil {
		return err
	}
	return requireAffected(result, "job", id)
}

func (s *Store) AddJobEvent(ctx context.Context, event JobEvent) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message, runtime, provider) VALUES (?, ?, ?, ?, ?)`,
		event.JobID, event.Kind, event.Message, event.Runtime, event.Provider)
	return err
}

// AddJobEventIfAbsent atomically inserts one event for a job/kind pair. The
// existence check and insert share one SQLite statement, so concurrent callers
// cannot both pass a check-then-insert window.
func (s *Store) AddJobEventIfAbsent(ctx context.Context, event JobEvent) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message, runtime, provider)
		SELECT ?, ?, ?, ?, ?
		WHERE NOT EXISTS (
			SELECT 1 FROM job_events WHERE job_id = ? AND kind = ?
		)`, event.JobID, event.Kind, event.Message, event.Runtime, event.Provider, event.JobID, event.Kind)
	return err
}

// Review-level status events: a failed read or post of the
// gitmoot/review-level commit status, and its end: a later post, or a retry
// that found nothing to post.
const (
	JobEventReviewLevelStatusFailed  = "review_level_status_failed"
	JobEventReviewLevelStatusSettled = "review_level_status_settled"
)

// RecordReviewLevelStatus records on jobID that the review-level status could
// not be posted (failure says why), or, with an empty failure, that an earlier
// failure is settled: by a post, or because there was nothing to post. Only a
// change is recorded: a failure while none is outstanding, and its settlement.
func (s *Store) RecordReviewLevelStatus(ctx context.Context, jobID string, failure string) error {
	kind, wantOutstanding := JobEventReviewLevelStatusFailed, false
	if failure == "" {
		kind, failure, wantOutstanding = JobEventReviewLevelStatusSettled, "the earlier review-level status failure is settled: posted now, or nothing to post", true
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message)
		SELECT ?, ?, ?
		WHERE COALESCE((SELECT kind FROM job_events WHERE job_id = ? AND kind IN (?, ?) ORDER BY id DESC LIMIT 1), '') = ? IS ?`,
		jobID, kind, failure, jobID, JobEventReviewLevelStatusFailed, JobEventReviewLevelStatusSettled, JobEventReviewLevelStatusFailed, wantOutstanding)
	return err
}

// OutstandingReviewLevelStatusFailure is the newest review of repo#pullRequest
// at head whose last review-level status event is a failure; "" when none is.
func (s *Store) OutstandingReviewLevelStatusFailure(ctx context.Context, repo string, pullRequest int, head string) (string, error) {
	var jobID string
	err := s.db.QueryRowContext(ctx, `SELECT j.id FROM job_events e JOIN jobs j ON j.id = e.job_id
		WHERE e.kind = ? AND j.pull_request = ? AND lower(j.repo) = lower(?)
			AND lower(COALESCE(json_extract(j.payload, '$.head_sha'), '')) = lower(?)
			AND NOT EXISTS (SELECT 1 FROM job_events p WHERE p.job_id = j.id AND p.kind = ? AND p.id > e.id)
		ORDER BY e.id DESC LIMIT 1`,
		JobEventReviewLevelStatusFailed, pullRequest, strings.TrimSpace(repo), strings.TrimSpace(head), JobEventReviewLevelStatusSettled).Scan(&jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return jobID, err
}

// ClaimJobEventKind is AddJobEventIfAbsent that also reports whether this call
// inserted the event, so a caller can attach a one-time side effect (such as an
// agent alert, #2372) to the first occurrence of a job/kind pair only.
func (s *Store) ClaimJobEventKind(ctx context.Context, event JobEvent) (bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message, runtime, provider)
		SELECT ?, ?, ?, ?, ?
		WHERE NOT EXISTS (
			SELECT 1 FROM job_events WHERE job_id = ? AND kind = ?
		)`, event.JobID, event.Kind, event.Message, event.Runtime, event.Provider, event.JobID, event.Kind)
	if err != nil {
		return false, err
	}
	inserted, err := result.RowsAffected()
	return inserted == 1, err
}

// ClaimJobEvent atomically inserts an exact job/kind/message event and reports
// whether this caller won. The NOT EXISTS guard and insert share one SQLite
// statement, so concurrent scans cannot both claim the same external
// write identified by the event content.
func (s *Store) ClaimJobEvent(ctx context.Context, event JobEvent) (bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message)
		SELECT ?, ?, ?
		WHERE NOT EXISTS (
			SELECT 1 FROM job_events WHERE job_id = ? AND kind = ? AND message = ?
		)`, event.JobID, event.Kind, event.Message, event.JobID, event.Kind, event.Message)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

// RecordJobEventOnce writes an annotation at most once and reports ONLY whether
// the write failed. It wraps ClaimJobEvent and discards the claimed bool HERE,
// at the wrapper, rather than at the call site.
//
// THE DISCARD IS THE POINT, and it is why this exists rather than the caller
// simply ignoring ClaimJobEvent's return. That bool says "I was first", which is
// a fact about global state a decision could branch on. A method that cannot
// return it makes the leak UNREPRESENTABLE instead of merely unwise, so no
// future author has to remember a promise (#2008).
//
// This is what lets the merge gate annotate a row it excluded without gaining a
// way to read anything. Widen a firewall with a method that cannot carry
// decision input, never with one where the caller promises not to look.
func (s *Store) RecordJobEventOnce(ctx context.Context, event JobEvent) error {
	_, err := s.ClaimJobEvent(ctx, event)
	return err
}

// UpsertLatestJobEvent keeps one mutable latest-only row for a job/event kind.
// The write is guarded by jobs.state='running' in the same transaction, so a
// delayed best-effort progress tick that races terminalization becomes a no-op.
// This intentionally touches only job_events: the stuck-running reaper keys on
// the jobs row (including runner_boot_id), so progress cannot refresh or mask
// job liveness.
func (s *Store) UpsertLatestJobEvent(ctx context.Context, event JobEvent) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `UPDATE job_events
		SET message = ?, created_at = CURRENT_TIMESTAMP
		WHERE job_id = ? AND kind = ?
		  AND EXISTS (SELECT 1 FROM jobs WHERE id = ? AND state = 'running')`,
		event.Message, event.JobID, event.Kind, event.JobID)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated == 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message)
			SELECT ?, ?, ? WHERE EXISTS (
				SELECT 1 FROM jobs WHERE id = ? AND state = 'running'
			)`, event.JobID, event.Kind, event.Message, event.JobID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GetLatestJobEventByKind returns the newest event of kind for jobID. The
// idx_job_events_kind_job_id covering index serves the lookup.
func (s *Store) GetLatestJobEventByKind(ctx context.Context, jobID, kind string) (JobEvent, bool, error) {
	var event JobEvent
	err := s.db.QueryRowContext(ctx, `SELECT job_id, kind, message, created_at
		FROM job_events WHERE kind = ? AND job_id = ? ORDER BY id DESC LIMIT 1`,
		kind, jobID).Scan(&event.JobID, &event.Kind, &event.Message, &event.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return JobEvent{}, false, nil
	}
	return event, err == nil, err
}

// GetEarliestJobEventByKind returns the oldest event of kind for jobID. The
// idx_job_events_kind_job_id covering index serves the lookup.
func (s *Store) GetEarliestJobEventByKind(ctx context.Context, jobID, kind string) (JobEvent, bool, error) {
	var event JobEvent
	err := s.db.QueryRowContext(ctx, `SELECT job_id, kind, message, created_at
		FROM job_events WHERE kind = ? AND job_id = ? ORDER BY id ASC LIMIT 1`,
		kind, jobID).Scan(&event.JobID, &event.Kind, &event.Message, &event.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return JobEvent{}, false, nil
	}
	return event, err == nil, err
}

// LatestAdvancementMarker returns the most recent post-delivery advancement
// marker kind for jobID (or "" when the job has none). The kind set is exactly
// the one jobNeedsAdvanceRetry (daemon.go) evaluates last-one-wins, so this is a
// cheap way for the emitter to stay idempotent: a job already sitting on
// advance_retry must not append another advance_retry on every ~1s tick — that
// unbounded growth is what pinned a core once job_events reached hundreds of
// thousands of rows (JobIDsWithPendingAdvanceRetry's per-tick GROUP BY and
// jobNeedsAdvanceRetry's per-job ListJobEvents both scale with those rows). The
// job stays a retry candidate regardless (last-one-wins is unchanged); only the
// duplicate row is elided.
// RefreshLatestAdvanceRetry rewrites the surviving advance_retry row's message
// and timestamp so the #552 why-stuck surface keeps showing the CURRENT failure
// while recordAdvanceRetryOnce keeps the row count bounded at one per stuck job.
// The write is skipped when the message is unchanged, so a stable failure costs
// zero writes per tick. Reported updated=false covers both no-row and no-change.
func (s *Store) RefreshLatestAdvanceRetry(ctx context.Context, jobID string, message string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE job_events
		SET message = ?, created_at = CURRENT_TIMESTAMP
		WHERE id = (SELECT id FROM job_events WHERE job_id = ? AND kind = 'advance_retry' ORDER BY id DESC LIMIT 1)
		  AND message != ?`, message, jobID, message)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (s *Store) LatestAdvancementMarker(ctx context.Context, jobID string) (string, error) {
	var kind string
	err := s.db.QueryRowContext(ctx, `SELECT kind FROM job_events
		WHERE job_id = ? AND kind IN (
			'advance_started', 'advance_retry', 'advance_completed',
			'advance_retried', 'advance_blocked', 'advance_retry_skipped', 'retry_queued',
			'review_loop_detected')
		ORDER BY id DESC LIMIT 1`, jobID).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return kind, err
}

// GetLatestJobEventsByKind returns the newest event of kind for each requested
// job in one indexed query. Empty input returns an initialized empty map.
func (s *Store) GetLatestJobEventsByKind(ctx context.Context, jobIDs []string, kind string) (map[string]JobEvent, error) {
	return s.jobEventsByKindExtreme(ctx, jobIDs, kind, jobEventPickNewest)
}

// GetEarliestJobEventsByKind returns the oldest event of kind for each requested
// job in one indexed query. Empty input returns an initialized empty map.
func (s *Store) GetEarliestJobEventsByKind(ctx context.Context, jobIDs []string, kind string) (map[string]JobEvent, error) {
	return s.jobEventsByKindExtreme(ctx, jobIDs, kind, jobEventPickOldest)
}

// jobEventPick names the aggregate that selects one event per job. It is a
// closed set of package-private constants rather than a string parameter
// precisely because its value is INTERPOLATED into the statement below: a caller
// able to supply that text would be supplying SQL. The two exported methods
// above are the only way in, and each names a constant.
type jobEventPick string

const (
	jobEventPickNewest jobEventPick = "MAX"
	jobEventPickOldest jobEventPick = "MIN"
)

// jobEventsByKindExtreme is the shared body of GetLatestJobEventsByKind and
// GetEarliestJobEventsByKind, which were line-for-line identical apart from
// MAX(id) versus MIN(id) (#1759). Both exported names are kept: they are called
// from the daemon's hot path and from the escalation ladder, and renaming them
// would be a behaviour change dressed as deduplication.
//
// Returns an INITIALIZED EMPTY MAP for empty input, as both twins did - a nil
// map would still read as empty but would panic on assignment for any future
// caller that tried to add to the result.
func (s *Store) jobEventsByKindExtreme(ctx context.Context, jobIDs []string, kind string, pick jobEventPick) (map[string]JobEvent, error) {
	out := map[string]JobEvent{}
	if len(jobIDs) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(jobIDs)), ",")
	args := make([]any, 0, 2*(len(jobIDs)+1))
	for range 2 {
		args = append(args, kind)
		for _, jobID := range jobIDs {
			args = append(args, jobID)
		}
	}
	query := `SELECT job_id, kind, message, created_at, runtime, provider FROM job_events
		WHERE kind = ? AND job_id IN (` + placeholders + `)
		  AND id IN (SELECT ` + string(pick) + `(id) FROM job_events
			WHERE kind = ? AND job_id IN (` + placeholders + `) GROUP BY job_id)`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var event JobEvent
		if err := rows.Scan(&event.JobID, &event.Kind, &event.Message, &event.CreatedAt, &event.Runtime, &event.Provider); err != nil {
			return nil, err
		}
		out[event.JobID] = event
	}
	return out, rows.Err()
}

// JobHasEventWithPrefix reports whether the job has an event of kind whose
// message starts with prefix. It reads one index entry range (kind, job_id),
// not the job's whole event history.
func (s *Store) JobHasEventWithPrefix(ctx context.Context, jobID, kind, prefix string) (bool, error) {
	var found int
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM job_events WHERE kind = ? AND job_id = ? AND substr(message, 1, ?) = ?)`,
		kind, jobID, len(prefix), prefix).Scan(&found)
	return found == 1, err
}

// jobEventCreatedAtLayout is the form SQLite's CURRENT_TIMESTAMP writes to
// job_events.created_at, so a time bound formatted with it compares as text.
const jobEventCreatedAtLayout = "2006-01-02 15:04:05"

// ListJobEventsOfKindSince returns, newest first, up to limit events of one
// kind and provider created at or after since, across every job.
func (s *Store) ListJobEventsOfKindSince(ctx context.Context, kind, provider string, since time.Time, limit int) ([]JobEvent, error) {
	if limit < 1 {
		return nil, errors.New("job event list limit must be positive")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT job_id, kind, message, created_at, runtime, provider FROM job_events
		WHERE kind = ? AND provider = ? AND created_at >= ? ORDER BY id DESC LIMIT ?`,
		kind, provider, since.UTC().Format(jobEventCreatedAtLayout), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []JobEvent
	for rows.Next() {
		var event JobEvent
		if err := rows.Scan(&event.JobID, &event.Kind, &event.Message, &event.CreatedAt, &event.Runtime, &event.Provider); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func (s *Store) ListJobEvents(ctx context.Context, jobID string) ([]JobEvent, error) {
	return s.queryJobEvents(ctx, `SELECT id, job_id, kind, message, created_at, runtime, provider FROM job_events WHERE job_id = ? ORDER BY id`, jobID)
}

// ListJobEventsByKind lists one job's events of one kind in id order, seeking
// idx_job_events_kind_job_id instead of reading the job's whole history.
func (s *Store) ListJobEventsByKind(ctx context.Context, jobID, kind string) ([]JobEvent, error) {
	return s.queryJobEvents(ctx, `SELECT id, job_id, kind, message, created_at, runtime, provider FROM job_events WHERE kind = ? AND job_id = ? ORDER BY id`, kind, jobID)
}

func (s *Store) queryJobEvents(ctx context.Context, query string, args ...any) ([]JobEvent, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []JobEvent
	for rows.Next() {
		var event JobEvent
		if err := rows.Scan(&event.ID, &event.JobID, &event.Kind, &event.Message, &event.CreatedAt, &event.Runtime, &event.Provider); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func runtimeEventSession(message string) (string, string) {
	const marker = "; session lock "
	index := strings.LastIndex(message, marker)
	if index < 0 {
		return "", ""
	}
	lockKey := strings.TrimSpace(message[index+len(marker):])
	const prefix = "runtime:"
	if !strings.HasPrefix(lockKey, prefix) {
		return "", ""
	}
	runtimeAndRef := strings.TrimPrefix(lockKey, prefix)
	separator := strings.IndexByte(runtimeAndRef, ':')
	if separator < 0 {
		return "", ""
	}
	runtimeName := strings.TrimSpace(runtimeAndRef[:separator])
	ref := strings.TrimSpace(runtimeAndRef[separator+1:])
	if runtimeName == "" || ref == "" {
		return "", ""
	}
	return runtimeName, ref
}

// JobIDsWithEventKind returns a map jobID -> message of the LATEST job_event of
// the given kind, one entry per job that has at least one such event. It is a
// single indexed query scoped to one kind so a
// caller can surface, e.g., a historical delegation_preflight_failed reason in
// `job list` without an N-per-job lookup and regardless of whether that event is
// the job's overall latest event.
func (s *Store) JobIDsWithEventKind(ctx context.Context, kind string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT job_id, message FROM job_events
		WHERE kind = ? AND id IN (SELECT MAX(id) FROM job_events WHERE kind = ? GROUP BY job_id)`, kind, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]string{}
	for rows.Next() {
		var jobID, message string
		if err := rows.Scan(&jobID, &message); err != nil {
			return nil, err
		}
		out[jobID] = message
	}
	return out, rows.Err()
}

// LatestJobEventsOfKinds returns, per job, the LATEST job_event whose kind is one
// of the given kinds, keyed by job id, in a single indexed query. It restricts
// the candidate set to the caller's "reason" kinds
// so a stuck-job surface (issue #552) can find the most recent event that
// actually explains why a queued/blocked job is waiting — ignoring benign
// lifecycle events (queued, route_selected, delegation_continuation_enqueued)
// that would otherwise be the overall latest event and mask the real reason. An
// empty kinds slice returns an empty map without querying.
func (s *Store) LatestJobEventsOfKinds(ctx context.Context, kinds []string) (map[string]JobEvent, error) {
	if len(kinds) == 0 {
		return map[string]JobEvent{}, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",")
	args := make([]any, 0, len(kinds)*2)
	for _, kind := range kinds {
		args = append(args, kind)
	}
	// The IN list appears twice (outer filter + inner MAX(id) subquery), so the
	// bound args are the kinds repeated.
	args = append(args, args...)
	query := `SELECT job_id, kind, message FROM job_events
		WHERE kind IN (` + placeholders + `) AND id IN (
			SELECT MAX(id) FROM job_events WHERE kind IN (` + placeholders + `) GROUP BY job_id)`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]JobEvent{}
	for rows.Next() {
		var event JobEvent
		if err := rows.Scan(&event.JobID, &event.Kind, &event.Message); err != nil {
			return nil, err
		}
		out[event.JobID] = event
	}
	return out, rows.Err()
}

// jobIDsByQuery runs a query whose rows are each a single job_id column and
// collects them into a slice. The bounded-candidate passes (#598) and the
// delegation-worktree reclaim pass all share this identical rows-scan boilerplate;
// each supplies its own SELECT and defers the row handling here.
func (s *Store) jobIDsByQuery(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobIDs []string
	for rows.Next() {
		var jobID string
		if err := rows.Scan(&jobID); err != nil {
			return nil, err
		}
		jobIDs = append(jobIDs, jobID)
	}
	return jobIDs, rows.Err()
}

// The three per-tick candidate GROUP BY queries are exported as package-level consts
// so the covering-index plan test (TestJobEventsKindJobIDCoveringIndexPlan) EXPLAINs
// the PRODUCTION query text — not a hand-copied duplicate — for each. A change to any
// of these queries is then exactly what the covering-index test asserts a plan for.
// delegationWorktreeReclaimCandidateLimit is the reclaim candidate window PER
// REPOSITORY (#2517): a repo's pass attempts only a few rows per tick, so a
// small window is enough and keeps the fleet-wide result bounded.
const delegationWorktreeReclaimCandidateLimit = 64

const (
	jobIDsWithPendingDelegationWorktreeReclaimSQL = `SELECT job_id, repo FROM (
		SELECT e.job_id AS job_id,
		       CASE WHEN json_valid(j.payload) THEN COALESCE(json_extract(j.payload, '$.repo'), '') ELSE '' END AS repo,
		       COALESCE(unixepoch(o.next_attempt_at), 0) AS due,
		       ROW_NUMBER() OVER (
			PARTITION BY CASE WHEN json_valid(j.payload) THEN COALESCE(json_extract(j.payload, '$.repo'), '') ELSE '' END
			ORDER BY COALESCE(unixepoch(o.next_attempt_at), 0), e.job_id) AS repo_rank
		FROM job_events e
		JOIN jobs j ON j.id = e.job_id
		LEFT JOIN cleanup_obligations o
		  ON o.owner_job_id = e.job_id
		 AND o.expected_path = CASE WHEN json_valid(j.payload)
			THEN json_extract(j.payload, '$.worktree_path') ELSE '' END
		WHERE e.kind = 'delegation_worktree_cleanup_skipped'
		  AND e.id IN (
			SELECT MAX(id) FROM job_events
			WHERE kind IN ('delegation_worktree_cleanup_skipped', 'delegation_worktree_removed')
			GROUP BY job_id
		)
		  AND (o.resource_id IS NULL OR (
			o.state IN ('pending', 'retryable')
			AND unixepoch(o.next_attempt_at) <= unixepoch('now')
		  ))
		)
		WHERE repo_rank <= ?
		ORDER BY due, job_id`

	// A job is a retry candidate while its latest marker is a pending one.
	advanceRetryPendingKinds = `('advance_started', 'advance_retry')`
	advanceRetryMarkerKinds  = `('advance_started', 'advance_retry', 'advance_completed',
			               'advance_retried', 'advance_blocked', 'advance_retry_skipped', 'retry_queued',
			               'review_loop_detected')`
	commentRetryPendingKinds = `('comment_post_failed')`
	commentRetryMarkerKinds  = `('comment_post_failed', 'comment_posted', 'retry_queued', 'comment_post_abandoned')`

	jobIDsWithPendingAdvanceRetrySQL = `SELECT job_id FROM job_events
		WHERE kind IN ` + advanceRetryPendingKinds + `
		  AND id IN (
			SELECT MAX(id) FROM job_events
			WHERE kind IN ` + advanceRetryMarkerKinds + `
			GROUP BY job_id
		)
		ORDER BY job_id`

	jobIDsWithPendingCommentRetrySQL = `SELECT job_id FROM job_events
		WHERE kind IN ` + commentRetryPendingKinds + `
		  AND id IN (
			SELECT MAX(id) FROM job_events
			WHERE kind IN ` + commentRetryMarkerKinds + `
			GROUP BY job_id
		)
		ORDER BY job_id`

	// The same two answers for the jobs with a marker newer than a cursor. NOT
	// INDEXED keeps the planner on the rowid range: it would otherwise read every
	// marker ever written through the kind index (#3358).
	advanceRetryChangesSQL = `SELECT job_id, kind IN ` + advanceRetryPendingKinds + ` FROM job_events
		WHERE id IN (
			SELECT MAX(id) FROM job_events NOT INDEXED
			WHERE id > ? AND kind IN ` + advanceRetryMarkerKinds + `
			GROUP BY job_id
		)`

	commentRetryChangesSQL = `SELECT job_id, kind IN ` + commentRetryPendingKinds + ` FROM job_events
		WHERE id IN (
			SELECT MAX(id) FROM job_events NOT INDEXED
			WHERE id > ? AND kind IN ` + commentRetryMarkerKinds + `
			GROUP BY job_id
		)`

	jobIDsWithPendingSupersedeFinalizationSQL = `SELECT job_id FROM job_events
		WHERE kind = 'supersede_finalize_pending'
		  AND id IN (
			SELECT MAX(id) FROM job_events
			WHERE kind IN ('supersede_finalize_pending', 'supersede_finalize_completed')
			GROUP BY job_id
		)
		ORDER BY job_id`

	// supersedeFinalizationClosureSQL appends the completion marker only while the
	// pending marker it claims is STILL the latest of the two marker kinds. The
	// candidate query above is last-one-wins by event id, so an unconditional
	// append written after a newer pending marker silently clears a debt nobody
	// paid. Predicate and insert are one statement, so no retry can land between
	// them.
	//
	// %s is the pending marker's identity test. The marker's MESSAGE IS THE
	// GENERATION, written as a canonical decimal and nothing else, because the
	// classification has to mean the same thing in SQL and in Go. The previous
	// `generation=<n>: <reason>` prefix could not: a malformed prefix
	// (`generation=abc: …`) parsed as unanchored in Go while SQL's
	// `NOT LIKE 'generation=%'` rejected it as anchored-shaped, and a non-canonical
	// spelling (`generation=01: …`) parsed as 1 in Go while the anchored LIKE missed
	// it — both left a debt that no path could ever close.
	//
	// CAST(CAST(message AS INTEGER) AS TEXT) = message is exactly "canonical decimal
	// integer", which is the same predicate strconv.ParseInt plus a FormatInt
	// round-trip applies in Go. So anchored is an equality on that canonical form and
	// unanchored is its complement, and every shape lands in exactly one of them.
	supersedeFinalizationClosureSQL = `INSERT INTO job_events(job_id, kind, message)
		SELECT ?, 'supersede_finalize_completed', ?
		WHERE EXISTS (
			SELECT 1 FROM job_events pending
			WHERE pending.job_id = ?
			  AND pending.kind = 'supersede_finalize_pending'
			  AND %s
			  AND pending.id = (
				SELECT MAX(id) FROM job_events latest
				WHERE latest.job_id = ?
				  AND latest.kind IN ('supersede_finalize_pending', 'supersede_finalize_completed')
			  )
		)`

	supersedeFinalizationAnchoredPendingSQL = `pending.message = CAST(? AS TEXT)
			  AND CAST(CAST(pending.message AS INTEGER) AS TEXT) = pending.message`
	supersedeFinalizationUnanchoredPendingSQL = `CAST(CAST(pending.message AS INTEGER) AS TEXT) <> pending.message`
)

// JobIDsWithPendingDelegationWorktreeReclaim returns the IDs of jobs whose most
// recent terminal delegation-worktree cleanup outcome was a PRESERVE
// (delegation_worktree_cleanup_skipped) NOT yet followed by a removal
// (delegation_worktree_removed) — i.e. their per-delegation worktree and
// gitmoot-delegation-* branch are still on disk awaiting reclaim (#536/#549).
//
// This is a single indexed query so the daemon's reclaim pass can iterate only
// the (small) set of jobs that genuinely carry an unreconciled preserve marker,
// instead of listing EVERY terminal job and re-reading each one's FULL event
// history (ListJobEvents) on every 1s supervisor tick — which was O(jobs ×
// events) and burned a core once a few hundred terminal jobs had accumulated.
//
// The order of the two cleanup-outcome kinds matters (a worktree can be
// preserved, then later removed), so the LAST one wins: a job is "pending" iff
// the highest-id event among the two kinds is a skip. The MAX(id) subquery picks
// that latest outcome per job and the outer filter keeps only the jobs where it
// is a skip — exactly mirroring the per-job lastCleanupOutcomeIsSkip walk, but
// set-at-once.
//
// The window is PER REPOSITORY (#2517 follow-up): each repo gets its own first
// delegationWorktreeReclaimCandidateLimit due rows, and every row carries its
// repo (the payload repo, as the daemon's repo filter compares). The daemon's
// per-repo reclaim pass therefore never has to touch another repo's rows to
// move a shared window, which let one repo's pass defer rows its owner was
// about to reach (they were then refused as not due) or let rows of a repo
// that never reclaims pin the window for everyone.
func (s *Store) DelegationReclaimCandidates(ctx context.Context) ([]ReclaimCandidate, error) {
	return s.reclaimCandidatesByQuery(ctx, jobIDsWithPendingDelegationWorktreeReclaimSQL, delegationWorktreeReclaimCandidateLimit)
}

// ReclaimCandidate is one delegation-worktree reclaim candidate and the repo
// (payload repo) that owns it.
type ReclaimCandidate struct {
	JobID string
	Repo  string
}

func (s *Store) reclaimCandidatesByQuery(ctx context.Context, query string, args ...any) ([]ReclaimCandidate, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []ReclaimCandidate
	for rows.Next() {
		var candidate ReclaimCandidate
		if err := rows.Scan(&candidate.JobID, &candidate.Repo); err != nil {
			return nil, err
		}
		candidates = append(candidates, candidate)
	}
	return candidates, rows.Err()
}

// JobIDsWithAgedTerminalDelegationWorktree returns due final jobs whose recorded
// delegation/read-only/fix worktree has outlived cutoff without completed cleanup
// for its current generation. Unlike the pending-marker query, this finds
// crash-window leftovers that never got far enough to emit a cleanup-skipped
// marker. Blocked is excluded: it is resumable and therefore still owns its
// worktree. The payload predicates exclude ordinary task worktrees.
//
// The `job_wt` MATERIALIZED CTE resolves each job's worktree_path EXACTLY ONCE.
// The prior form correlated the owner NOT EXISTS
// with json_extract(owner.payload,...) = json_extract(j.payload,...), so SQLite
// re-parsed every owner row's full JSON payload for every outer candidate row —
// O(jobs^2) JSON reparses. On this host's live store (~3500 jobs, some payloads
// >10MB) that made a single run take ~100s, and it runs every ~1s reclaim tick,
// pinning a core in modernc's VDBE/JSON1 (#1111). Materializing the extract once
// turns it into O(jobs) parses + an equality join on the plain column: same rows,
// ~700x faster (verified against a live snapshot). The MATERIALIZED hint is
// required — without it SQLite inlines the CTE and re-parses per reference.
//
// #2951: job_wt reads each job's path from jobs.worktree_ref_hint (see
// worktreeRefHintSQL) instead of parsing every payload: the full parse cost
// 1.6-1.9 s per call on the live store's 594 MB of payloads, every reclaim
// interval. The hint holds json_extract's own answer wherever it is not '?',
// so those rows match the parse exactly; a '?' row is parsed here with
// json_extract as before. A NULL hint is conclusive: worktreeRefCandidateSQL
// found no way for the payload to spell worktree_path, so json_extract finds
// no path there either (#2951 made the prefilter admit escaped and KELVIN SIGN
// keys for this). Rows without a path can be neither a candidate nor an
// owner, so leaving them out changes no result. An invalid '?' payload gets a
// NULL path for the same reason; json_extract ERRORS on non-JSON text, so the
// json_valid guard stays.
// The candidate payload fields (repo, delegation_id, read_only_worktree,
// fix_worktree) are parsed only for rows that survive every column filter in
// pre (2 rows on the live store), and the repo window then ranks the same set
// the old single filter produced.
// Current-generation obligations supply the terminal clock and completion state.
// Publication may refresh jobs.updated_at; old removal events belong to old
// generations and cannot suppress a replacement generation's obligation.
// Like DelegationReclaimCandidates, the window is per repository (#2517).
func (s *Store) AgedDelegationReclaimCandidates(ctx context.Context, cutoff time.Time) ([]ReclaimCandidate, error) {
	cutoffStr := cutoff.UTC().Format("2006-01-02 15:04:05")
	return s.reclaimCandidatesByQuery(ctx, agedDelegationReclaimCandidatesSQL,
		cutoffStr, cutoffStr, delegationWorktreeReclaimCandidateLimit)
}

const agedDelegationReclaimCandidatesSQL = `
		WITH job_wt AS MATERIALIZED (
			SELECT id, state, lifecycle_generation,
			       unixepoch(COALESCE(NULLIF(updated_at, ''), created_at)) AS ts,
			       CASE WHEN worktree_ref_hint <> '?' THEN worktree_ref_hint
			            WHEN json_valid(payload) THEN json_extract(payload, '$.worktree_path') END AS worktree_path
			FROM jobs INDEXED BY idx_jobs_worktree_ref_hint
			WHERE worktree_ref_hint IS NOT NULL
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
		), pre AS MATERIALIZED (
			SELECT j.* FROM cleanup_wt j
			WHERE j.state IN ('succeeded', 'failed', 'cancelled')
			  AND j.terminal_ts <= unixepoch(?1)
			  AND COALESCE(j.worktree_path, '') <> ''
			  AND NOT EXISTS (
				SELECT 1 FROM cleanup_wt owner
				WHERE owner.id <> j.id
				  AND owner.worktree_path = j.worktree_path
				  AND (owner.state NOT IN ('succeeded', 'failed', 'cancelled')
				       OR owner.terminal_ts IS NULL
				       OR owner.terminal_ts > unixepoch(?2))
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
		), cand AS (
			SELECT pre.*, COALESCE(json_extract(jobs.payload, '$.repo'), '') AS repo
			FROM pre JOIN jobs ON jobs.id = pre.id
			WHERE json_valid(jobs.payload)
			  AND (COALESCE(json_extract(jobs.payload, '$.delegation_id'), '') <> ''
			       OR COALESCE(json_extract(jobs.payload, '$.read_only_worktree'), 0) = 1
			       OR COALESCE(json_extract(jobs.payload, '$.fix_worktree'), 0) = 1)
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
		FROM cand j
		)
		WHERE repo_rank <= ?3
		ORDER BY due, id`

// JobIDsWithPendingAdvanceRetry returns the IDs of jobs whose LATEST post-delivery
// advancement event (by id) is still an unreconciled attempt marker
// (advance_started/advance_retry) — exactly jobWorker.jobNeedsAdvanceRetry's
// last-one-wins rule (daemon.go), evaluated set-at-once so the retry pass iterates
// only genuine candidates instead of a full ListJobs + a per-terminal-job
// ListJobEvents on every 1s worker tick — which was O(jobs × events) and burned a
// core once a few hundred terminal jobs had accumulated (#598). The pass
// re-verifies each candidate with the Go predicate, so this only has to be a
// superset; it is in fact exact.
//
// The order of the tracked kinds matters (a job can be started, then completed,
// then retried), so the LAST one wins: a job is a candidate iff the highest-id
// event among exactly the predicate's tracked kinds is a positive attempt marker.
// The MAX(id) subquery is restricted to those tracked kinds only (mirroring the Go
// switch's default: no-op for every other kind) and the outer filter keeps a job
// iff that latest tracked event is positive. One row per job (its unique MAX id).
func (s *Store) JobIDsWithPendingAdvanceRetry(ctx context.Context) ([]string, error) {
	return s.jobIDsByQuery(ctx, jobIDsWithPendingAdvanceRetrySQL)
}

// JobIDsWithPendingCommentRetry returns the IDs of jobs whose LATEST comment event
// (by id) is comment_post_failed with no subsequent comment_posted, retry_queued
// or comment_post_abandoned — exactly CommentRetryState's Pending rule,
// evaluated set-at-once so the comment-retry pass iterates only genuine candidates
// instead of a full ListJobs + per-terminal-job ListJobEvents on every 1s worker
// tick (#598). The pass re-verifies each candidate with the per-job state, so
// this only has to be a superset; it is in fact exact.
func (s *Store) JobIDsWithPendingCommentRetry(ctx context.Context) ([]string, error) {
	return s.jobIDsByQuery(ctx, jobIDsWithPendingCommentRetrySQL)
}

// AdvanceRetryChanges returns, for each job with an advancement marker newer
// than the job_events id after, whether JobIDsWithPendingAdvanceRetry lists it
// now. Ids only grow, so a job's latest marker above after is its latest of
// all, and a job without one is listed exactly as it was at after (#3358). See
// MaxJobEventID for why after is a sound cursor.
func (s *Store) AdvanceRetryChanges(ctx context.Context, after int64) (map[string]bool, error) {
	return s.retryChanges(ctx, advanceRetryChangesSQL, after)
}

// CommentRetryChanges is AdvanceRetryChanges for JobIDsWithPendingCommentRetry.
func (s *Store) CommentRetryChanges(ctx context.Context, after int64) (map[string]bool, error) {
	return s.retryChanges(ctx, commentRetryChangesSQL, after)
}

func (s *Store) retryChanges(ctx context.Context, query string, after int64) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, query, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	changes := map[string]bool{}
	for rows.Next() {
		var jobID string
		var pending bool
		if err := rows.Scan(&jobID, &pending); err != nil {
			return nil, err
		}
		changes[jobID] = pending
	}
	return changes, rows.Err()
}

// JobRepos returns the owning repo of each job in ids, in one query; an id
// without a row is absent. The projected repo column answers, so no payload is
// decoded (#3340). Only for a row whose column is empty is the payload decoded,
// by the decoder that fills the column.
func (s *Store) JobRepos(ctx context.Context, ids []string) (map[string]string, error) {
	repos := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return repos, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, repo, CASE WHEN repo = '' THEN payload END FROM jobs
		WHERE id IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, repo string
		var payload sql.NullString
		if err := rows.Scan(&id, &repo, &payload); err != nil {
			return nil, err
		}
		if repo == "" {
			repo = jobProjectionFromPayload(payload.String).Repo
		}
		repos[id] = repo
	}
	return repos, rows.Err()
}

// CommentRetryState is one job's PR result-comment delivery state.
type CommentRetryState struct {
	// Pending reports that the newest of comment_post_failed, comment_posted,
	// retry_queued and comment_post_abandoned is comment_post_failed: a failed
	// post nothing has resolved, re-posted, or given up on.
	Pending bool
	// Posted reports that the newest of comment_posted and retry_queued is
	// comment_posted: this run's result comment is already on the PR.
	Posted bool
	// Failures counts the comment_post_failed events after the newest
	// comment_posted or retry_queued, i.e. this run's failed post attempts.
	Failures int
	// LatestFailedAt is the newest comment_post_failed event's created_at, or
	// "" when there is none.
	LatestFailedAt string
}

// commentRetryStateSQL reads CommentRetryState with one MAX(id) seek per kind on
// idx_job_events_kind_job_id plus a range count after the newest reset, instead
// of the job's whole event history. A job whose comment failed every 1s tick for
// days held ~48k events, and each retry re-read all of them (#2688).
const commentRetryStateSQL = `WITH latest AS (SELECT
		COALESCE((SELECT MAX(id) FROM job_events WHERE kind = 'comment_post_failed' AND job_id = ?), 0) AS failed,
		COALESCE((SELECT MAX(id) FROM job_events WHERE kind = 'comment_posted' AND job_id = ?), 0) AS posted,
		COALESCE((SELECT MAX(id) FROM job_events WHERE kind = 'retry_queued' AND job_id = ?), 0) AS requeued,
		COALESCE((SELECT MAX(id) FROM job_events WHERE kind = 'comment_post_abandoned' AND job_id = ?), 0) AS abandoned)
	SELECT failed, posted, requeued, abandoned,
		COALESCE((SELECT created_at FROM job_events WHERE id = latest.failed), ''),
		(SELECT COUNT(*) FROM job_events WHERE kind = 'comment_post_failed' AND job_id = ?
			AND id > MAX(latest.posted, latest.requeued))
	FROM latest`

// CommentRetryState reads jobID's result-comment delivery state (#2688).
func (s *Store) CommentRetryState(ctx context.Context, jobID string) (CommentRetryState, error) {
	var failed, posted, requeued, abandoned int64
	var state CommentRetryState
	if err := s.db.QueryRowContext(ctx, commentRetryStateSQL, jobID, jobID, jobID, jobID, jobID).Scan(
		&failed, &posted, &requeued, &abandoned, &state.LatestFailedAt, &state.Failures); err != nil {
		return CommentRetryState{}, err
	}
	state.Pending = failed > posted && failed > requeued && failed > abandoned
	state.Posted = posted > requeued
	return state, nil
}

// JobIDsWithPendingSupersedeFinalization returns the IDs of jobs whose closed-PR
// supersession recorded its follow-up debt (supersede_finalize_pending) in the
// same transaction as the terminal state write and has not yet recorded that the
// debt was paid (supersede_finalize_completed).
//
// It exists because the terminal write moves the job OUT of queued, and the
// closed-PR sweep selects only queued jobs: a crash or error after the
// transition but before the cleanups, the synthetic result and the parent
// advance left a child that no sweep could ever rediscover, stranding its
// coordinator forever. The marker makes that window recoverable — this is the
// set a later poll re-drives.
//
// Same last-one-wins shape as the other bounded marker queries: the highest-id
// event among exactly the two tracked kinds decides, so a job that was finalized,
// re-queued and superseded again is a candidate again.
func (s *Store) JobIDsWithPendingSupersedeFinalization(ctx context.Context) ([]string, error) {
	return s.jobIDsByQuery(ctx, jobIDsWithPendingSupersedeFinalizationSQL)
}

// CloseSupersedeFinalizationDebtAtGeneration appends the completion marker for
// ONE lifecycle's debt, conditionally and atomically: the pending marker the
// payment claimed must still be the latest of the two marker kinds.
//
// Reading the latest marker and then appending are two statements, and between
// them a retry plus a fresh supersession can append pending generation N+1. The
// old completion then becomes the latest marker and erases N+1 from
// JobIDsWithPendingSupersedeFinalization — a debt that is now invisible and was
// never paid. Evaluating the predicate inside the INSERT removes that window.
//
// closed reports whether the marker was written. False means a newer debt is
// outstanding (or the debt was already closed); the caller leaves it for the next
// poll rather than treating it as paid.
func (s *Store) CloseSupersedeFinalizationDebtAtGeneration(ctx context.Context, jobID string, message string, atGeneration int64, anchored bool) (bool, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return false, nil
	}
	var (
		statement string
		args      []any
	)
	if anchored {
		statement = fmt.Sprintf(supersedeFinalizationClosureSQL, supersedeFinalizationAnchoredPendingSQL)
		args = []any{jobID, message, jobID, atGeneration, jobID}
	} else {
		statement = fmt.Sprintf(supersedeFinalizationClosureSQL, supersedeFinalizationUnanchoredPendingSQL)
		args = []any{jobID, message, jobID, jobID}
	}
	result, err := s.db.ExecContext(ctx, statement, args...)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

// AddJobEventAtGeneration appends an event only while the job is still the settled
// lifecycle the caller claimed: same lifecycle_generation, still in one of the two
// terminal states a supersession writes.
//
// Predicate and insert are ONE statement, so it is the write-side equivalent of a
// compare-and-swap for the event log. Recovery uses it wherever an unconditional
// append would attribute a superseded run's work to a retry that now owns the row:
// the read-only worktree reclaim marker (which would hand a LIVE run's worktree to
// the reclaim pass, since the path is derived from the job id and is therefore the
// same one the retry is using), and the parent-advance bracket.
//
// written reports whether the row landed. False means the lifecycle moved; the
// caller must not treat the step as done.
func (s *Store) AddJobEventAtGeneration(ctx context.Context, event JobEvent, atGeneration int64) (bool, error) {
	jobID := strings.TrimSpace(event.JobID)
	if jobID == "" {
		return false, errors.New("job event requires a job id")
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message)
		SELECT ?, ?, ?
		WHERE EXISTS (
			SELECT 1 FROM jobs
			WHERE jobs.id = ?
			  AND jobs.lifecycle_generation = ?
			  AND jobs.state IN ('cancelled', 'failed')
		)`, jobID, event.Kind, event.Message, jobID, atGeneration)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

// DropRepeatedWaitEvents leaves one try of a wait that was retried and has to
// go on (#3364): the newest. It deletes the job's previous waitKind row, the
// newest one whose message contains marker, and the attemptKinds rows directly
// before it, which are the try that ended in it. The newest try stays because
// its rows can end something recorded since the previous one, as a running row
// ends a checks wait. It deletes nothing without a previous row, or while that
// row is still the newest: a reader that follows ids then misses nothing,
// because the row that replaces a deleted one has a higher id.
func (s *Store) DropRepeatedWaitEvents(ctx context.Context, jobID, waitKind, marker string, attemptKinds ...string) error {
	attempts := strings.TrimSuffix(strings.Repeat("?, ", len(attemptKinds)), ", ")
	kinds := make([]any, len(attemptKinds))
	for i, kind := range attemptKinds {
		kinds[i] = kind
	}
	args := []any{jobID, waitKind, marker, jobID, waitKind}
	args = append(args, kinds...)
	args = append(args, jobID)
	args = append(args, kinds...)
	args = append(args, jobID, waitKind)
	_, err := s.db.ExecContext(ctx, `WITH previous AS (
			SELECT MAX(id) AS id FROM job_events WHERE job_id = ? AND kind = ? AND instr(message, ?) > 0
		)
		DELETE FROM job_events
		WHERE job_id = ? AND kind IN (?, `+attempts+`)
		  AND id <= (SELECT id FROM previous)
		  AND id > COALESCE((SELECT MAX(id) FROM job_events
			WHERE job_id = ? AND id < (SELECT id FROM previous) AND kind NOT IN (`+attempts+`)), 0)
		  AND (SELECT id FROM previous) < (SELECT MAX(id) FROM job_events WHERE job_id = ? AND kind = ?)`, args...)
	return err
}

// RecordJobGates persists one resumable gate per non-blank need for a blocked job
// (#682). It is an UPSERT keyed on (job_id, need): a fresh need inserts an OPEN
// gate; a re-blocked job that repeats a need REOPENS the existing row (resets
// satisfied to 0 and clears satisfied_at) so a stage that blocks → clears →
// re-runs → blocks again does not strand a permanently-satisfied gate. It returns
// the number of needs written. An empty (or all-blank) list is a no-op that
// writes nothing, so a blocked job with no `needs` is byte-identical to before
// this feature (no rows, no behavior change).
func (s *Store) RecordJobGates(ctx context.Context, jobID string, needs []string) (int, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return 0, fmt.Errorf("job id is required")
	}
	written := 0
	for _, need := range needs {
		need = strings.TrimSpace(need)
		if need == "" {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO job_gates(job_id, need, satisfied, created_at, satisfied_at)
			VALUES (?, ?, 0, CURRENT_TIMESTAMP, '')
			ON CONFLICT(job_id, need) DO UPDATE SET satisfied = 0, satisfied_at = ''`,
			jobID, need); err != nil {
			return written, err
		}
		written++
	}
	return written, nil
}

// ListJobGates returns every gate recorded for a job, oldest-first by insertion
// id. Zero rows (the common case) yields an empty slice.
func (s *Store) ListJobGates(ctx context.Context, jobID string) ([]JobGate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, job_id, need, satisfied, created_at, satisfied_at
		FROM job_gates WHERE job_id = ? ORDER BY id`, strings.TrimSpace(jobID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var gates []JobGate
	for rows.Next() {
		var g JobGate
		var satisfied int
		if err := rows.Scan(&g.ID, &g.JobID, &g.Need, &satisfied, &g.CreatedAt, &g.SatisfiedAt); err != nil {
			return nil, err
		}
		g.Satisfied = satisfied != 0
		gates = append(gates, g)
	}
	return gates, rows.Err()
}

// ListOpenJobGates returns every still-open (unsatisfied) job gate across all
// jobs, oldest-first by insertion id, so the dashboard "Needs a human" view
// (#528) can list every job parked on a human decision in one query. It is a
// read-only projection; a home with no gates yields an empty slice.
func (s *Store) ListOpenJobGates(ctx context.Context) ([]JobGate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, job_id, need, satisfied, created_at, satisfied_at
		FROM job_gates WHERE satisfied = 0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var gates []JobGate
	for rows.Next() {
		var g JobGate
		var satisfied int
		if err := rows.Scan(&g.ID, &g.JobID, &g.Need, &satisfied, &g.CreatedAt, &g.SatisfiedAt); err != nil {
			return nil, err
		}
		g.Satisfied = satisfied != 0
		gates = append(gates, g)
	}
	return gates, rows.Err()
}

// SatisfyJobGate marks a single open gate satisfied by exact need text. It returns
// whether an OPEN gate with that need existed and was cleared (false when no such
// need is recorded or it was already satisfied), so the caller can report an
// unknown --need rather than silently succeeding.
func (s *Store) SatisfyJobGate(ctx context.Context, jobID, need string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE job_gates SET satisfied = 1, satisfied_at = CURRENT_TIMESTAMP
		WHERE job_id = ? AND need = ? AND satisfied = 0`,
		strings.TrimSpace(jobID), strings.TrimSpace(need))
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// SatisfyAllJobGates marks every still-open gate for a job satisfied and returns
// how many it cleared.
func (s *Store) SatisfyAllJobGates(ctx context.Context, jobID string) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE job_gates SET satisfied = 1, satisfied_at = CURRENT_TIMESTAMP
		WHERE job_id = ? AND satisfied = 0`, strings.TrimSpace(jobID))
	if err != nil {
		return 0, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(affected), nil
}

// CountJobGates returns (total, open) gate counts for a job in one query. open is
// the number still unsatisfied; total==0 means the job never recorded any gate.
func (s *Store) CountJobGates(ctx context.Context, jobID string) (total int, open int, err error) {
	row := s.db.QueryRowContext(ctx, `SELECT COUNT(*), SUM(CASE WHEN satisfied = 0 THEN 1 ELSE 0 END)
		FROM job_gates WHERE job_id = ?`, strings.TrimSpace(jobID))
	var openNull sql.NullInt64
	if err := row.Scan(&total, &openNull); err != nil {
		return 0, 0, err
	}
	return total, int(openNull.Int64), nil
}

// TransitionJobStateWithEvents is TransitionJobStateWithEvent for a caller that must
// land the transition AND a durable OBLIGATION in the same commit (#1673).
//
// The single-event form leaves a window: a caller that transitions a job and then
// writes its re-drive marker separately can crash in between, and a settled job with
// no marker is invisible to every sweep that would have re-driven it. Passing both
// events here closes that window by construction rather than by ordering luck.
func (s *Store) TransitionJobStateWithEvents(ctx context.Context, id string, from string, to string, events ...JobEvent) (bool, error) {
	return s.TransitionJobStateWithPayloadAndEvents(ctx, id, from, to, nil, events...)
}

// TransitionJobStateWithPayloadAndEvents additionally rewrites the job's PAYLOAD in
// the same commit (#1673).
//
// THE CLASS, not the site: a caller that terminalizes a job and then writes the
// payload its recovery path needs has merely MOVED the non-atomicity one step down the
// sequence. The state it leaves - a settled job carrying a re-drive marker but no
// result - is unrepairable: the actuator rejects the nil result, re-stamps the marker
// and repeats forever, and no sweep selects it because the sweeps list QUEUED jobs.
// Two durable facts that must agree are written by one statement here.
//
// A nil payload leaves the stored payload untouched, so the events-only wrapper above
// is byte-equivalent to the original single-event primitive.
func (s *Store) TransitionJobStateWithPayloadAndEvents(ctx context.Context, id string, from string, to string, payload []byte, events ...JobEvent) (bool, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return false, fenceErr
	}
	defer releaseLifecycle()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var moved bool
	if payload == nil {
		moved, err = updateJobState(ctx, tx, id, to, `UPDATE jobs SET state = ?, `+bumpLifecycleGenerationSQL+`, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ?`, to, to, id, from)
	} else {
		// DERIVED FIELDS TRAVEL WITH THE PAYLOAD. jobs.result_hash and the payload
		// projections are not decoration: the hash is the terminal result's
		// proof-integrity receipt and its memory-harvest key, and writing a payload that
		// installs a result while leaving the old (or empty) hash behind breaks that
		// invariant silently. Every other payload writer recomputes them in the same
		// UPDATE; so does this one (#1673). The payload is bound as a string so it is
		// stored as TEXT like every other writer's: a []byte parameter stores a BLOB,
		// which SQLite never equates with a TEXT value (#2735).
		text := string(payload)
		projection := jobProjectionFromPayload(text)
		var result sql.Result
		result, err = tx.ExecContext(ctx, `UPDATE jobs SET state = ?, payload = ?, payload_rev = payload_rev + 1, model = COALESCE(NULLIF(?, ''), model), result_hash = ?, repo = ?, root_id = ?, pull_request = ?, blocker_retry_at = ?, blocker_suggested_action = ?, `+bumpLifecycleGenerationSQL+`, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ?`,
			to, text, jobModel(projection), jobResultHashFromPayload(text), projection.Repo, jobRootID(id, projection), projection.PullRequest,
			projection.BlockerRetryAt, projection.BlockerSuggestedAction, to, id, from)
		if err == nil {
			var affected int64
			affected, err = result.RowsAffected()
			moved = affected > 0
		}
	}
	if err != nil {
		return false, err
	}
	if !moved {
		return false, tx.Commit()
	}
	for _, event := range events {
		if event.JobID == "" {
			event.JobID = id
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`, event.JobID, event.Kind, event.Message); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()

}

// maxJobEventIDSQL is the change cursor for the candidate queries whose result is
// a pure function of job_events. It is the same monotonic maximum the dashboard
// already polls (dashboardChangeCursorSQL) and SQLite answers it with a single
// descent of the integer primary key, so it costs the same whether the table
// holds a hundred rows or a hundred thousand.
const maxJobEventIDSQL = `SELECT COALESCE(MAX(id), 0) FROM job_events`

// MaxJobEventID returns the highest job_events row id, or 0 when the table is
// empty.
//
// It is a sound change cursor for JobIDsWithPendingAdvanceRetry and
// JobIDsWithPendingCommentRetry specifically, because those two queries read only
// the (id, kind, job_id) columns of job_events and NOTHING else — no other table,
// no clock. Production appends to job_events, performs two in-place updates
// (RefreshLatestAdvanceRetry and UpsertLatestJobEvent, both setting
// message/created_at only, never id, kind or job_id), and deletes only
// superseded repeated-wait tries via DropRepeatedWaitEvents (#3364, which never
// touches advance_retry/comment_retry and only deletes rows strictly below a
// newer wait row, so MAX(id) never moves backward; the only other DELETE is a
// one-time migration before any tick). So an unmoved maximum id still proves
// those two result sets are unchanged.
//
// It is NOT a sound cursor for the delegation/aged/task reclaim candidates: those
// join jobs and cleanup_obligations and compare against unixepoch('now'), so their
// results change with the clock alone.
func (s *Store) MaxJobEventID(ctx context.Context) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, maxJobEventIDSQL).Scan(&id)
	return id, err
}

// JobRecordedRuntime returns the runtime recorded on a job's append-only
// runtime-selection event, or "" when none carries one (#1534).
//
// THE POINT IS IMMUTABILITY. Nothing in this package updates job_events.runtime
// (the only UPDATEs touch message/created_at on progress and advance_retry rows),
// and the only runtime DELETE (DropRepeatedWaitEvents, #3364) drops superseded
// repeated-wait tries once a newer wait row exists, never a runtime-selection
// event from a run that executed. The payload's effective_runtime, by contrast,
// is a field on a row the engine rewrites for other reasons and is absent on
// many jobs.
//
// It reads the COLUMN and never the message. The message is prose and #1534
// forbids parsing it, which is why the column exists.
//
// THE AGENT IS VERIFIED IN THE SAME QUERY, and this was a defect in my first
// version that my own bound test caught: the tier read the runtime for a job id
// while ignoring the agent name it was asked about, so a caller passing a job
// and an unrelated agent got a confident answer about the wrong one. A resolver
// that answers a question it was not asked is precisely the proxy-for-property
// shape this campaign exists to remove. The join makes the answer mean "the
// runtime THIS AGENT'S job ran on".
//
// LATEST WINS, by id, because a job can be re-dispatched within its lifecycle
// and the last selection is the one that ran.
func (s *Store) JobRecordedRuntime(ctx context.Context, jobID string, agentName string) (string, error) {
	id := strings.TrimSpace(jobID)
	agent := strings.TrimSpace(agentName)
	if id == "" || agent == "" {
		return "", nil
	}
	var recorded string
	err := s.db.QueryRowContext(ctx, `SELECT e.runtime FROM job_events e
		JOIN jobs j ON j.id = e.job_id
		WHERE e.job_id = ? AND e.runtime != '' AND j.agent = ?
		ORDER BY e.id DESC LIMIT 1`, id, agent).Scan(&recorded)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(recorded), nil
}

// JobRecordedProvider returns the provider recorded by the latest successful
// OMP delivery for this exact agent's succeeded job. Every successful delivery
// appends a row, including an empty-provider tombstone, so a retry cannot inherit
// stale provider evidence from an earlier attempt. The value comes from the
// append-only event column, never from caller-controlled model or payload text.
func (s *Store) JobRecordedProvider(ctx context.Context, jobID string, agentName string) (string, error) {
	id := strings.TrimSpace(jobID)
	agent := strings.TrimSpace(agentName)
	if id == "" || agent == "" {
		return "", nil
	}
	var recorded string
	err := s.db.QueryRowContext(ctx, `SELECT e.provider FROM job_events e
		JOIN jobs j ON j.id = e.job_id
		WHERE e.job_id = ? AND e.kind = 'omp_provider_verified'
		  AND e.runtime = 'omp' AND j.agent = ? AND j.state = 'succeeded'
		ORDER BY e.id DESC LIMIT 1`, id, agent).Scan(&recorded)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(recorded), nil
}

// ErrJobIDConflict reports an insert refused because jobs.id already exists.
var ErrJobIDConflict = errors.New("job id already exists")

// annotateJobInsertConflict names the id a refused insert was trying to write
// (#1559).
//
// THE RAW ERROR NAMES NOTHING. A dispatch collision surfaced as one journal line
// - "constraint failed: UNIQUE constraint failed: jobs.id (1555)" - with no id,
// no agent and no table context beyond the column, so diagnosing it required an
// inventory of everything dispatched in that second. 1555 is SQLITE_CONSTRAINT_
// PRIMARYKEY, so the row was silently not written.
//
// The severity of the observed instance was zero, and that is the argument FOR
// naming it rather than against: the same shape on a top-level review means the
// reviewer does not exist while its coordinator still records a verdict, which
// is the hollow-panel pattern of #1557. A collision that is benign in one code
// path is not benign in the path next door.
//
// Measured while fixing #1522: the deterministic fix-leg id derives from task
// and review round, so two objections in one round mint the SAME id and the
// second advance dies on exactly this error. That collision is currently the
// only thing preventing a duplicate writer on the branch, and it took hours to
// attribute because the error named no id.
func annotateJobInsertConflict(jobID string, err error) error {
	if err == nil {
		return nil
	}
	if !strings.Contains(err.Error(), "UNIQUE constraint failed: jobs.id") {
		return err
	}
	return fmt.Errorf("%w: %q was not written: %v", ErrJobIDConflict, jobID, err)
}

// listJobWorktreeRefsSQL selects a SUPERSET of the rows whose payload carries
// a worktree path, using a text prefilter rather than SQL JSON extraction.
//
// #2149 round two: json_extract IS NOT encoding/json, and review proved the
// difference is a safety bug rather than a curiosity. With
// {"worktree_path":"","worktree_path":"/live/path"} Go returns "/live/path"
// (last duplicate wins) while json_extract returns "". With
// {"WORKTREE_PATH":"/live/path"} Go returns "/live/path" (field matching is
// case-insensitive) while json_extract returns NULL. Both payloads are valid
// JSON. A WHERE clause built on json_extract therefore HIDES rows the old
// decoder saw, and a hidden row is a live co-owner whose worktree gets
// reclaimed underneath it.
//
// So SQL no longer decides what the path IS. It only drops rows that cannot
// possibly carry one, and the decode below is plain encoding/json, which is
// the same package and therefore the same duplicate-key and case-folding
// rules as ParseJobPayload by construction rather than by agreement.
//
// LIKE is case-insensitive for ASCII in SQLite, so a key in any case is
// caught. Measured on the live store the prefilter selects 4,831 of 15,320
// rows, which is 69 MORE than the json_extract predicate returned - those 69
// are exactly the rows the previous version would have dropped.
//
// #2951 closed the one gap the LIKE alone left: a payload whose KEY is
// written with JSON escapes ("\u0077orktree_path") or a KELVIN SIGN is read
// as the key by encoding/json, but the LIKE missed it. Both reads now use
// worktreeRefCandidateSQL, which admits those rows too. No writer produces
// them (encoding/json never escapes a plain ASCII key), so the live
// candidate set does not change.
//
// #2913: the prefilter still read the payload of every row that mentions the
// key (15,189 of 39,050 rows and most of the table's 623 MB on the live store)
// on every reclaim pass. The jobs.worktree_ref_hint column (see its migration
// and worktreeRefHintSQL) moves that read to write time without moving the
// decision out of encoding/json: it holds json_extract's answer only where
// that answer provably equals encoding/json's, and '?' for every other row
// the prefilter admits. Triggers write it when a payload is inserted or
// changed, so a state transition never evaluates it (#2942 review r4). A '?'
// row's payload comes back in the SAME statement and is decoded below, so the
// candidate set and every payload decoded come from one snapshot. SQLite
// defers the table seek until a column needs it, so only '?' rows touch the
// table; every other row is served from the covering partial index.
//
// The rowid bound lets a caller that already holds every row up to some rowid
// read only the rows inserted since (#2691). Production code never deletes
// jobs and SQLite serializes writers, so rowids only grow and a later insert
// always lands above every rowid an earlier read returned. The two reads need
// different plans. A full read names the hint index: on a dense, analyzed
// table the planner otherwise scans every row (#2942 review r4: 6.36 s
// against 1.12 ms). An incremental read skips the index and its hint column:
// it seeks past the cursor by rowid and decodes every prefilter candidate in Go,
// because the hint is the row's last column and reading it from the table
// walks each fresh payload's overflow pages. Its hint column is the literal
// '?', so the loop below decodes every row it returns.
//
// Both reads return the explicit-empty rows (an empty-string hint, or a '?'
// row decoding to an empty path) so the cursor advances past them, as it
// always did; the loop drops them after counting their rowid.
const listJobWorktreeRefsFullSQL = `SELECT rowid, id, state, updated_at, created_at, worktree_ref_hint,
	CASE WHEN worktree_ref_hint = '?' THEN payload END FROM jobs INDEXED BY idx_jobs_worktree_ref_hint
	WHERE rowid > ? AND worktree_ref_hint IS NOT NULL`

var listJobWorktreeRefsAfterSQL = `SELECT rowid, id, state, updated_at, created_at, '?', payload FROM jobs
	WHERE rowid > ? AND ` + worktreeRefCandidateSQL("payload")

// JobWorktreeRef is the minimum the reclaim guard needs about another job:
// identity, finality, and age, plus the path itself.
type JobWorktreeRef struct {
	ID           string
	State        string
	UpdatedAt    string
	CreatedAt    string
	WorktreePath string
}

// ListJobWorktreeRefs returns every job that records a non-empty worktree
// path, decoded with the same rules the caller used to apply itself, and the
// highest rowid the read examined (math.MinInt64 when it examined none) for a
// later ListJobWorktreeRefsAfter.
//
// #2149: the caller loaded every job and decoded every payload to read one
// field - 15,320 decodes per call on the profiled host, 81% of the daemon's
// CPU, to build a candidate set that was empty by construction. The decode
// still happens, but only for rows that mention the key at all, and the
// caller never sees a payload it might decode again.
func (s *Store) ListJobWorktreeRefs(ctx context.Context) ([]JobWorktreeRef, int64, error) {
	s.worktreeRefScans.Add(1)
	return s.ListJobWorktreeRefsAfter(ctx, math.MinInt64)
}

// WorktreeRefScansForTest reports how many full ListJobWorktreeRefs reads this
// store has served, so a test can pin how often the reclaim guard scans the
// jobs table (#2691). Production code must never call it.
func (s *Store) WorktreeRefScansForTest() int64 {
	return s.worktreeRefScans.Load()
}

// ListJobWorktreeRefsAfter is ListJobWorktreeRefs limited to rows whose rowid
// is above afterRowID; it returns the highest rowid examined, or afterRowID
// when there was none.
func (s *Store) ListJobWorktreeRefsAfter(ctx context.Context, afterRowID int64) ([]JobWorktreeRef, int64, error) {
	last := afterRowID
	query := listJobWorktreeRefsAfterSQL
	if afterRowID == math.MinInt64 {
		query = listJobWorktreeRefsFullSQL
	}
	rows, err := s.db.QueryContext(ctx, query, afterRowID)
	if err != nil {
		return nil, last, err
	}
	defer rows.Close()
	var refs []JobWorktreeRef
	for rows.Next() {
		var ref JobWorktreeRef
		var rowID int64
		var payload sql.NullString
		if err := rows.Scan(&rowID, &ref.ID, &ref.State, &ref.UpdatedAt, &ref.CreatedAt, &ref.WorktreePath, &payload); err != nil {
			return nil, afterRowID, err
		}
		last = max(last, rowID)
		if payload.Valid {
			// Both reads project a payload exactly where the path is left to
			// encoding/json (#2950), so the SQL alone decides the fallback.
			// A payload that does not parse is SKIPPED, matching what the
			// caller did with a ParseJobPayload error. Silence is correct
			// here: an unparseable payload records no worktree path to protect.
			var decoded struct {
				WorktreePath string `json:"worktree_path"`
			}
			if err := json.Unmarshal([]byte(payload.String), &decoded); err != nil {
				continue
			}
			ref.WorktreePath = decoded.WorktreePath
		}
		if strings.TrimSpace(ref.WorktreePath) == "" {
			continue
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, afterRowID, err
	}
	return refs, last, nil
}

// PendingCleanupTrash is a cleanup trash directory recorded as created and not
// yet recorded as deleted (#2524). ExpectedPath and Generation name the cleanup
// episode that moved the worktree there. GitDir is that worktree's own git
// administrative directory, read just before the move (a move keeps it), and
// Nonce is a random value written into that directory just before the move:
// git deletes the directory with the worktree, so a later worktree reusing the
// same administrative path cannot carry it. Disposal deletes a directory only
// if it is still that worktree.
type PendingCleanupTrash struct {
	JobID        string `json:"-"`
	Path         string `json:"trash"`
	ExpectedPath string `json:"expected"`
	Generation   int64  `json:"generation"`
	GitDir       string `json:"gitdir"`
	Nonce        string `json:"nonce"`
	// RecordedAt is when the directory was recorded; zero when unreadable.
	RecordedAt time.Time `json:"-"`
}

// PendingCleanupTrashes returns up to limit pending cleanup trash directories,
// oldest first, skipping any whose disposal was retried since retrySince.
func (s *Store) PendingCleanupTrashes(ctx context.Context, limit int, retrySince time.Time) ([]PendingCleanupTrash, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.job_id, p.message, p.created_at FROM job_events p
		WHERE p.kind = 'delegation_worktree_trash_pending' AND json_valid(p.message)
		  AND NOT EXISTS (SELECT 1 FROM job_events r
			WHERE r.kind IN ('delegation_worktree_trash_removed', 'delegation_worktree_trash_quarantined') AND r.job_id = p.job_id
			  AND r.message = json_extract(p.message, '$.trash'))
		  AND NOT EXISTS (SELECT 1 FROM job_events r
			WHERE r.kind = 'delegation_worktree_trash_retry' AND r.job_id = p.job_id
			  AND r.message = json_extract(p.message, '$.trash') AND r.created_at >= ?)
		ORDER BY p.id LIMIT ?`, retrySince.UTC().Format("2006-01-02 15:04:05"), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingCleanupTrash
	for rows.Next() {
		var jobID, message, createdAt string
		if err := rows.Scan(&jobID, &message, &createdAt); err != nil {
			return nil, err
		}
		var item PendingCleanupTrash
		if err := json.Unmarshal([]byte(message), &item); err != nil {
			continue
		}
		item.JobID = jobID
		item.RecordedAt = parseStoredTimestamp(createdAt)
		out = append(out, item)
	}
	return out, rows.Err()
}

// ExecForTest runs a raw statement against this store. It exists so a test can
// put the database into a state no production code path creates. Production
// code must never call it.
func (s *Store) ExecForTest(ctx context.Context, statement string, args ...any) error {
	_, err := s.db.ExecContext(ctx, statement, args...)
	return err
}
