package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	gitutil "github.com/gitmoot/gitmoot/internal/git"
)

func (s *Store) UpsertRepo(ctx context.Context, repo Repo) error {
	return s.upsertRepo(ctx, repo, false)
}

// UpsertRepoForce deliberately bypasses linked-worktree overwrite protection.
// It is reserved for the explicit `repo add --force` operator path.
func (s *Store) UpsertRepoForce(ctx context.Context, repo Repo) error {
	return s.upsertRepo(ctx, repo, true)
}

func (s *Store) upsertRepo(ctx context.Context, repo Repo, force bool) error {
	fullName := repo.Owner + "/" + repo.Name
	if strings.TrimSpace(repo.CheckoutPath) != "" && strings.TrimSpace(repo.PrimaryCheckoutPath) == "" {
		if primary, err := (gitutil.NewHostClient(repo.CheckoutPath)).PrimaryWorktree(ctx); err == nil {
			repo.PrimaryCheckoutPath = primary
		}
	}
	if !force && strings.TrimSpace(repo.CheckoutPath) != "" {
		if existing, err := s.GetRepo(ctx, fullName); err == nil && shouldProtectRepoCheckout(existing, repo.CheckoutPath) {
			if linked, linkErr := (gitutil.NewHostClient(repo.CheckoutPath)).IsLinkedWorktree(ctx); linkErr == nil && linked {
				log.Printf("WARNING: keeping registered checkout for %s at %s; refusing linked worktree %s (use gitmoot repo add --force to override)", fullName, existing.CheckoutPath, repo.CheckoutPath)
				repo.CheckoutPath = ""
				repo.PrimaryCheckoutPath = ""
			}
		}
	}
	updatePollInterval := repo.PollInterval
	insertPollInterval := repo.PollInterval
	_, err := s.db.ExecContext(ctx, `INSERT INTO repos(owner, name, full_name, default_branch, remote_url, checkout_path, primary_checkout_path, enabled, poll_interval, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(full_name) DO UPDATE SET
			default_branch = CASE WHEN excluded.default_branch <> '' THEN excluded.default_branch ELSE repos.default_branch END,
			remote_url = CASE WHEN excluded.remote_url <> '' THEN excluded.remote_url ELSE repos.remote_url END,
			checkout_path = CASE WHEN excluded.checkout_path <> '' THEN excluded.checkout_path ELSE repos.checkout_path END,
			primary_checkout_path = CASE WHEN excluded.primary_checkout_path <> '' THEN excluded.primary_checkout_path ELSE repos.primary_checkout_path END,
			poll_interval = CASE WHEN ? <> '' THEN excluded.poll_interval ELSE repos.poll_interval END,
			updated_at = CURRENT_TIMESTAMP`,
		repo.Owner, repo.Name, fullName, repo.DefaultBranch, repo.RemoteURL, repo.CheckoutPath, repo.PrimaryCheckoutPath, insertPollInterval, updatePollInterval)
	return err
}

func shouldProtectRepoCheckout(existing Repo, incoming string) bool {
	if sameRepoCheckoutPath(existing.CheckoutPath, incoming) {
		return false
	}
	if info, err := os.Stat(strings.TrimSpace(existing.CheckoutPath)); err == nil && info.IsDir() {
		return true
	}
	return strings.TrimSpace(existing.PrimaryCheckoutPath) != "" && sameRepoCheckoutPath(existing.CheckoutPath, existing.PrimaryCheckoutPath)
}

func sameRepoCheckoutPath(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func (s *Store) GetRepo(ctx context.Context, fullName string) (Repo, error) {
	row := s.db.QueryRowContext(ctx, `SELECT owner, name, default_branch, remote_url, checkout_path, primary_checkout_path, enabled, poll_interval, last_poll_at, last_error
		FROM repos WHERE full_name = ?`, fullName)
	return scanRepo(row)
}

func (s *Store) ListRepos(ctx context.Context) ([]Repo, error) {
	out, err := queryList(ctx, s.db, `SELECT owner, name, default_branch, remote_url, checkout_path, primary_checkout_path, enabled, poll_interval, last_poll_at, last_error
		FROM repos ORDER BY full_name`, nil, scanRepo)
	// emptyIfNil (query_list.go) is the whole contract, including the QUERY-time
	// divergence this justification used to omit: on an early failure these
	// methods return a non-nil len-0 slice with the error, where the pre-#1759
	// bodies returned nil. Stated once there rather than restated here, because
	// six copies of a justification drift and the previous six were already
	// silent about half of it (#1795 review N4).
	return emptyIfNil(out), err
}

// HealRepoCheckout atomically replaces a repo checkout only when it still has
// the path the caller observed. The compare guard prevents a concurrent,
// deliberate re-registration from being overwritten by a stale healer.
func (s *Store) HealRepoCheckout(ctx context.Context, fullName, expectedCheckoutPath, checkoutPath, primaryCheckoutPath string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE repos
		SET checkout_path = ?, primary_checkout_path = ?, updated_at = CURRENT_TIMESTAMP
		WHERE full_name = ? AND checkout_path = ?`,
		strings.TrimSpace(checkoutPath), strings.TrimSpace(primaryCheckoutPath), strings.TrimSpace(fullName), strings.TrimSpace(expectedCheckoutPath))
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

func (s *Store) SetRepoEnabled(ctx context.Context, fullName string, enabled bool) error {
	value := 0
	if enabled {
		value = 1
	}
	result, err := s.db.ExecContext(ctx, `UPDATE repos SET enabled = ?, updated_at = CURRENT_TIMESTAMP WHERE full_name = ?`, value, fullName)
	if err != nil {
		return err
	}
	return requireAffected(result, "repo", fullName)
}

// SetRepoPollInterval sets a repository's explicit poll interval. An empty
// value is the inherit sentinel and falls back to the daemon --poll interval.
func (s *Store) SetRepoPollInterval(ctx context.Context, fullName string, interval string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE repos SET poll_interval = ?, updated_at = CURRENT_TIMESTAMP WHERE full_name = ?`, strings.TrimSpace(interval), strings.TrimSpace(fullName))
	if err != nil {
		return err
	}
	return requireAffected(result, "repo", fullName)
}

// ErrRepoNotFound marks a write to a repo that is not, or no longer, registered
// (for example removed by `repo remove` while a daemon poll pass held it).
var ErrRepoNotFound = errors.New("repo not found")

type repoNotFoundError string

func (e repoNotFoundError) Error() string      { return fmt.Sprintf("repo %q not found", string(e)) }
func (repoNotFoundError) Is(target error) bool { return target == ErrRepoNotFound }

func (s *Store) UpdateRepoPollResult(ctx context.Context, fullName string, lastPollAt string, lastError string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE repos SET last_poll_at = ?, last_error = ?, updated_at = CURRENT_TIMESTAMP WHERE full_name = ?`, lastPollAt, lastError, fullName)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return repoNotFoundError(fullName)
	}
	return nil
}

// UpdateRepoDefaultBranch corrects the cached default branch, reporting whether
// the stored value actually changed so the caller can log a real correction
// rather than one write per poll (#2145).
//
// An EMPTY branch is rejected instead of stored. The column is consumed as the
// base branch, and blanking it would turn a wrong base into a missing one on
// every repository whose origin/HEAD is momentarily unreadable.
func (s *Store) UpdateRepoDefaultBranch(ctx context.Context, fullName string, branch string) (bool, error) {
	fullName = strings.TrimSpace(fullName)
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return false, errors.New("default branch is required")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE repos SET default_branch = ?, updated_at = CURRENT_TIMESTAMP
		WHERE full_name = ? AND default_branch <> ?`, branch, fullName, branch)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (s *Store) RemoveRepo(ctx context.Context, fullName string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM repos WHERE full_name = ?`, fullName)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func scanRepo(row interface{ Scan(dest ...any) error }) (Repo, error) {
	var repo Repo
	var enabled int
	if err := row.Scan(&repo.Owner, &repo.Name, &repo.DefaultBranch, &repo.RemoteURL, &repo.CheckoutPath, &repo.PrimaryCheckoutPath, &enabled, &repo.PollInterval, &repo.LastPollAt, &repo.LastError); err != nil {
		return Repo{}, err
	}
	repo.Enabled = enabled != 0
	return repo, nil
}

func (r Repo) FullName() string {
	if r.Owner == "" || r.Name == "" {
		return ""
	}
	return r.Owner + "/" + r.Name
}

func (s *Store) UpsertTask(ctx context.Context, task Task) error {
	return upsertTask(ctx, s.db, task)
}

// UpsertTaskUnlessStates applies the normal task upsert unless an existing row
// is currently in a forbidden state. The predicate lives on the conflict UPDATE so
// callers that must not resurrect a terminal task remain safe if its state
// changes after their initial read.
func (s *Store) UpsertTaskUnlessStates(ctx context.Context, task Task, forbiddenStates []string) (bool, error) {
	return s.upsertTaskUnlessStates(ctx, s.db, task, forbiddenStates)
}

func (s *Store) upsertTaskUnlessStates(ctx context.Context, execer sqlExecer, task Task, forbiddenStates []string) (bool, error) {
	if len(forbiddenStates) == 0 {
		return false, errors.New("at least one forbidden task state is required")
	}
	placeholders := make([]string, 0, len(forbiddenStates))
	args := []any{task.ID, task.RepoFullName, task.GoalID, task.Title, task.State, task.Branch, task.WorktreePath}
	for _, state := range forbiddenStates {
		placeholders = append(placeholders, "?")
		args = append(args, strings.TrimSpace(state))
	}
	result, err := execer.ExecContext(ctx, `INSERT INTO tasks(id, repo_full_name, goal_id, title, state, branch, worktree_path, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(id) DO UPDATE SET
			repo_full_name = excluded.repo_full_name,
			goal_id = excluded.goal_id,
			title = excluded.title,
			state = excluded.state,
			branch = excluded.branch,
			worktree_path = CASE
				WHEN excluded.worktree_path <> '' THEN excluded.worktree_path
				ELSE tasks.worktree_path
			END,
			updated_at = CURRENT_TIMESTAMP
		WHERE tasks.state NOT IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

func (s *Store) ClearTaskWorktreePath(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET worktree_path = '', updated_at = CURRENT_TIMESTAMP WHERE id = ?`, id)
	return err
}

// terminalTaskWorktreeStates is the single lifecycle-state source shared by
// candidate selection, guarded completion, classification, and workflow rechecks.
var terminalTaskWorktreeStates = [...]string{
	"merged",
	"dismissed",
	"superseded",
	"stranded",
}

var terminalTaskWorktreeStatePlaceholders = strings.TrimSuffix(strings.Repeat("?, ", len(terminalTaskWorktreeStates)), ", ")

const nonFinalJobStatePredicate = "state NOT IN ('succeeded', 'failed', 'cancelled')"

// IsTerminalTaskWorktreeState reports whether task worktree maintenance may
// consider a lifecycle state terminal.
func IsTerminalTaskWorktreeState(state string) bool {
	for _, terminal := range terminalTaskWorktreeStates {
		if state == terminal {
			return true
		}
	}
	return false
}

func terminalTaskWorktreeQueryArgs(prefix ...any) []any {
	args := make([]any, 0, len(prefix)+len(terminalTaskWorktreeStates))
	args = append(args, prefix...)
	for _, state := range terminalTaskWorktreeStates {
		args = append(args, state)
	}
	return args
}

// TaskIDsWithTerminalWorktree returns task-owned worktrees that are eligible
// for a safety recheck. A terminal-unremovable event suppresses only the exact
// normalized task/path episode it classified. A later task event makes the row
// eligible again.
func (s *Store) TaskIDsWithTerminalWorktree(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id
		FROM tasks t
		WHERE t.state IN (`+terminalTaskWorktreeStatePlaceholders+`)
		  AND trim(t.worktree_path) <> ''
		  AND NOT EXISTS (
			SELECT 1
			FROM task_events e
			WHERE e.task_id = t.id
			  AND e.kind = 'terminal_worktree_unremovable'
			  AND e.reason = trim(t.worktree_path)
			  AND trim(e.from_state) = ''
			  AND trim(e.to_state) = ''
			  AND NOT EXISTS (
				SELECT 1 FROM task_events later
				WHERE later.task_id = t.id AND later.id > e.id
			  )
		  )
		ORDER BY t.id`, terminalTaskWorktreeQueryArgs()...)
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

// TaskHasActiveWorktreeOwner reports whether any non-final job names the task
// or recorded worktree. A malformed non-final payload is conservatively active
// because destructive cleanup cannot prove that it names some other worktree.
func (s *Store) TaskHasActiveWorktreeOwner(ctx context.Context, taskID, path string) (bool, error) {
	var active bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1
		FROM jobs
		WHERE `+nonFinalJobStatePredicate+`
		  AND CASE
			WHEN NOT json_valid(payload) THEN 1
			ELSE (
				trim(COALESCE(json_extract(payload, '$.task_id'), '')) = ?
				OR trim(COALESCE(json_extract(payload, '$.worktree_path'), '')) = ?
			)
		  END
	)`, strings.TrimSpace(taskID), strings.TrimSpace(path)).Scan(&active)
	return active, err
}

// FirstMalformedNonFinalJob returns one job responsible for the global
// fail-closed ownership pin, or an empty ID when no such job exists.
func (s *Store) FirstMalformedNonFinalJob(ctx context.Context) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id
		FROM jobs
		WHERE `+nonFinalJobStatePredicate+`
		  AND NOT json_valid(payload)
		ORDER BY id
		LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// CompleteTerminalTaskWorktreeReclaim clears the exact task/path after removal
// and journals completion in one transaction. The caller holds the checkout
// mutation lock and has already removed this path, so a concurrent lifecycle
// transition must not leave a non-terminal task pointing at the removed tree.
// A concurrent path replacement still makes changed false and preserves the
// newer metadata.
func (s *Store) CompleteTerminalTaskWorktreeReclaim(ctx context.Context, taskID, path string) (changed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	result, err := tx.ExecContext(ctx, `UPDATE tasks
		SET worktree_path = '', updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
		  AND trim(worktree_path) = ?`,
		strings.TrimSpace(taskID), strings.TrimSpace(path))
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected != 1 {
		if err := tx.Rollback(); err != nil {
			return false, err
		}
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_events(task_id, kind, reason)
		VALUES (?, 'terminal_worktree_reclaimed', ?)`, strings.TrimSpace(taskID), strings.TrimSpace(path)); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// ClassifyTerminalTaskWorktreeUnremovable records a terminal classification
// only while the task still owns the exact path. The candidate query uses this
// event to avoid retrying a registered-root mismatch every daemon tick.
func (s *Store) ClassifyTerminalTaskWorktreeUnremovable(ctx context.Context, taskID, path string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO task_events(task_id, kind, reason)
		SELECT id, 'terminal_worktree_unremovable', trim(worktree_path)
		FROM tasks
		WHERE id = ?
		  AND trim(worktree_path) = ?
		  AND state IN (`+terminalTaskWorktreeStatePlaceholders+`)`,
		terminalTaskWorktreeQueryArgs(strings.TrimSpace(taskID), strings.TrimSpace(path))...)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

func upsertTask(ctx context.Context, execer sqlExecer, task Task) error {
	_, err := execer.ExecContext(ctx, `INSERT INTO tasks(id, repo_full_name, goal_id, title, state, branch, worktree_path, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(id) DO UPDATE SET
			repo_full_name = excluded.repo_full_name,
			goal_id = excluded.goal_id,
			title = excluded.title,
			state = excluded.state,
			branch = excluded.branch,
			worktree_path = CASE
				WHEN excluded.worktree_path <> '' THEN excluded.worktree_path
				ELSE tasks.worktree_path
			END,
			updated_at = CURRENT_TIMESTAMP`,
		task.ID, task.RepoFullName, task.GoalID, task.Title, task.State, task.Branch, task.WorktreePath)
	return err
}

func (s *Store) GetTask(ctx context.Context, id string) (Task, error) {
	row := s.db.QueryRowContext(ctx, taskSelectSQL()+` FROM tasks WHERE id = ?`, id)
	return scanTask(row)
}

func (s *Store) GetTaskByBranch(ctx context.Context, branch string) (Task, error) {
	row := s.db.QueryRowContext(ctx, taskSelectSQL()+`
		FROM tasks WHERE branch = ? ORDER BY updated_at DESC, id LIMIT 1`, branch)
	return scanTask(row)
}

func (s *Store) GetTaskByRepoBranch(ctx context.Context, repoFullName string, branch string) (Task, error) {
	row := s.db.QueryRowContext(ctx, taskSelectSQL()+`
		FROM tasks
		WHERE branch = ? AND (repo_full_name = ? OR repo_full_name = '')
		ORDER BY CASE WHEN repo_full_name = ? THEN 0 ELSE 1 END, updated_at DESC, id
		LIMIT 1`, branch, repoFullName, repoFullName)
	return scanTask(row)
}

func (s *Store) ListTasks(ctx context.Context) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, taskSelectSQL()+` FROM tasks ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tasks := []Task{}
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (s *Store) ListTasksByRepo(ctx context.Context, repoFullName string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, taskSelectSQL()+`
		FROM tasks
		WHERE repo_full_name = ? OR repo_full_name = ''
		ORDER BY CASE WHEN repo_full_name = ? THEN 0 ELSE 1 END, id`, repoFullName, repoFullName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tasks := []Task{}
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

// listTasksByRepoStateSQL is named so a test can EXPLAIN the shipped text; it
// must SEARCH idx_tasks_repo_state (#2530).
var listTasksByRepoStateSQL = taskSelectSQL() + `
		FROM tasks
		WHERE repo_full_name = ? AND state = ?
		ORDER BY id`

func (s *Store) ListTasksByRepoState(ctx context.Context, repoFullName string, state string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, listTasksByRepoStateSQL, repoFullName, state)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tasks := []Task{}
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

// ListStaleTaskCandidates returns the oldest tasks in one repo whose state is
// in states and whose conservative updated_at activity proxy predates before.
func (s *Store) ListStaleTaskCandidates(ctx context.Context, repoFullName string, states []string, before time.Time, limit int) ([]StaleTaskCandidate, error) {
	if len(states) == 0 || limit <= 0 {
		return []StaleTaskCandidate{}, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(states)), ",")
	args := make([]any, 0, len(states)+3)
	args = append(args, strings.TrimSpace(repoFullName))
	for _, state := range states {
		args = append(args, strings.TrimSpace(state))
	}
	args = append(args, before.UTC().Format("2006-01-02 15:04:05"), limit)
	rows, err := s.db.QueryContext(ctx, `SELECT id, repo_full_name, state, branch, updated_at
		FROM tasks
		WHERE repo_full_name = ? AND state IN (`+placeholders+`) AND updated_at < ?
		ORDER BY updated_at, id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StaleTaskCandidate{}
	for rows.Next() {
		var candidate StaleTaskCandidate
		if err := rows.Scan(&candidate.ID, &candidate.RepoFullName, &candidate.State, &candidate.Branch, &candidate.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, candidate)
	}
	return out, rows.Err()
}

func (s *Store) AddTaskEvent(ctx context.Context, event TaskEvent) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO task_events(task_id, kind, from_state, to_state, reason)
		VALUES (?, ?, ?, ?, ?)`, event.TaskID, event.Kind, event.FromState, event.ToState, event.Reason)
	return err
}

var (
	ErrTaskStateConflict = errors.New("task state changed before guarded transition")
	ErrTaskStateClaimed  = errors.New("task state is claimed for an external merge")
)

const (
	TaskStateClaimKindExternalMerge          = "external_merge"
	TaskStateClaimKindExternalMergeUncertain = "external_merge_uncertain"
)

// BlockTaskWithEvent atomically compares the caller's observed state, persists
// the blocked task row, and appends the event that owns that block. blocked is
// true only after both writes commit.
func (s *Store) BlockTaskWithEvent(ctx context.Context, task Task, event TaskEvent) (blocked bool, err error) {
	task.ID = strings.TrimSpace(task.ID)
	if task.ID == "" {
		return false, errors.New("blocked task id is required")
	}
	if strings.TrimSpace(task.State) != "blocked" {
		return false, fmt.Errorf("blocked task %s has state %q", task.ID, task.State)
	}
	event.TaskID = task.ID
	event.ToState = "blocked"

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var activeClaim string
	claimErr := tx.QueryRowContext(ctx, `SELECT token FROM task_state_claims
		WHERE task_id = ? AND expires_at > CAST(strftime('%s', 'now') AS INTEGER)`, task.ID).Scan(&activeClaim)
	if claimErr == nil {
		return false, fmt.Errorf("%w: task %s", ErrTaskStateClaimed, task.ID)
	}
	if !errors.Is(claimErr, sql.ErrNoRows) {
		return false, claimErr
	}

	var currentState string
	stateErr := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, task.ID).Scan(&currentState)
	switch {
	case errors.Is(stateErr, sql.ErrNoRows):
		if strings.TrimSpace(event.FromState) != "" {
			return false, fmt.Errorf("%w: task %s no longer exists", ErrTaskStateConflict, task.ID)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO tasks(id, repo_full_name, goal_id, title, state, branch, worktree_path, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)`,
			task.ID, task.RepoFullName, task.GoalID, task.Title, task.State, task.Branch, task.WorktreePath); err != nil {
			return false, err
		}
	case stateErr != nil:
		return false, stateErr
	default:
		switch currentState {
		case "merged", "dismissed", "superseded", "stranded":
			return false, fmt.Errorf("%w: task %s is terminal in state %q",
				ErrTaskStateConflict, task.ID, currentState)
		}
		expectedState := strings.TrimSpace(event.FromState)
		if expectedState == "" || currentState != expectedState {
			return false, fmt.Errorf("%w: task %s expected %q, current %q",
				ErrTaskStateConflict, task.ID, expectedState, currentState)
		}
		preserveAge := false
		if event.Kind == "merge_gate_blocked" && expectedState == "ready_to_merge" {
			var latestKind string
			if err := tx.QueryRowContext(ctx, `SELECT kind FROM task_events
				WHERE task_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&latestKind); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, err
			} else {
				preserveAge = latestKind == "merge_gate_transient_retry"
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE tasks SET
				repo_full_name = ?, goal_id = ?, title = ?, state = ?, branch = ?,
				worktree_path = CASE WHEN ? <> '' THEN ? ELSE worktree_path END,
				updated_at = CASE WHEN ? THEN updated_at ELSE CURRENT_TIMESTAMP END
			WHERE id = ? AND state = ?`,
			task.RepoFullName, task.GoalID, task.Title, task.State, task.Branch,
			task.WorktreePath, task.WorktreePath, preserveAge, task.ID, expectedState)
		if err != nil {
			return false, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		if affected != 1 {
			return false, fmt.Errorf("%w: task %s expected %q", ErrTaskStateConflict, task.ID, expectedState)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_events(task_id, kind, from_state, to_state, reason)
		VALUES (?, ?, ?, ?, ?)`, task.ID, event.Kind, event.FromState, event.ToState, event.Reason); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) ListTaskEvents(ctx context.Context, taskID string) ([]TaskEvent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, task_id, kind, from_state, to_state, reason, created_at
		FROM task_events WHERE task_id = ? ORDER BY id`, strings.TrimSpace(taskID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskEvent{}
	for rows.Next() {
		var event TaskEvent
		if err := rows.Scan(&event.ID, &event.TaskID, &event.Kind, &event.FromState, &event.ToState, &event.Reason, &event.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

var ErrTaskHasActiveJob = errors.New("task has a queued or running job")

// CompareAndSwapTaskState atomically moves one task state without adding an
// audit event. It exists for legacy lifecycle writers that already changed state
// without task_events but need write-time exclusion against a concurrent
// terminal transition. New audited lifecycle transitions should use
// TransitionTaskStateWithEvent instead.
func (s *Store) CompareAndSwapTaskState(ctx context.Context, taskID, from, to string) (changed bool, currentState string, err error) {
	result, err := s.db.ExecContext(ctx, `UPDATE tasks SET state = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ?`,
		strings.TrimSpace(to), strings.TrimSpace(taskID), strings.TrimSpace(from))
	if err != nil {
		return false, "", err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, "", err
	}
	if affected > 0 {
		return true, strings.TrimSpace(to), nil
	}
	if err := s.db.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, strings.TrimSpace(taskID)).Scan(&currentState); err != nil {
		return false, "", err
	}
	return false, currentState, nil
}

// RevalidateTaskState performs a single-statement compare without changing the
// task or refreshing updated_at. It is used immediately before an external side
// effect when an earlier read selected the task by identity.
func (s *Store) RevalidateTaskState(ctx context.Context, taskID string, expected string) (matched bool, currentState string, err error) {
	taskID = strings.TrimSpace(taskID)
	expected = strings.TrimSpace(expected)
	result, err := s.db.ExecContext(ctx, `UPDATE tasks SET state = state WHERE id = ? AND state = ?`, taskID, expected)
	if err != nil {
		return false, "", err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, "", err
	}
	if affected > 0 {
		return true, expected, nil
	}
	if err := s.db.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, taskID).Scan(&currentState); err != nil {
		return false, "", err
	}
	return false, currentState, nil
}

// HasTaskStateClaim reports whether a task has a durable external-merge claim.
// Terminal PR-group reconciliation uses it to select the one claim-owning task
// that may execute per-PR post-merge effects.
func (s *Store) HasTaskStateClaim(ctx context.Context, taskID string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM task_state_claims WHERE task_id = ?`,
		strings.TrimSpace(taskID)).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ClaimTaskState durably fences every state-changing SQL writer across Store
// handles and processes while an irreversible external operation is in flight.
// The schema trigger enforces the claim; the token restricts completion to its
// owner. Expired claims are reclaimed at acquisition.
func (s *Store) ClaimTaskState(ctx context.Context, taskID, expectedState, kind string, ttl time.Duration) (token string, claimed bool, currentState string, err error) {
	taskID = strings.TrimSpace(taskID)
	expectedState = strings.TrimSpace(expectedState)
	kind = strings.TrimSpace(kind)
	if taskID == "" || expectedState == "" || kind == "" {
		return "", false, "", errors.New("task claim requires task id, expected state, and kind")
	}
	ttlSeconds, err := taskStateClaimTTLSeconds(ttl)
	if err != nil {
		return "", false, "", err
	}
	token, err = newTaskStateClaimToken()
	if err != nil {
		return "", false, "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, "", err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM task_state_claims
		WHERE task_id = ? AND kind <> ? AND expires_at <= CAST(strftime('%s', 'now') AS INTEGER)`,
		taskID, TaskStateClaimKindExternalMergeUncertain); err != nil {
		return "", false, "", err
	}
	if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, taskID).Scan(&currentState); err != nil {
		return "", false, "", err
	}
	if currentState != expectedState {
		return "", false, currentState, tx.Commit()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO task_state_claims(
			task_id, kind, token, expected_state, acquired_at, expires_at
		) VALUES (?, ?, ?, ?, CAST(strftime('%s', 'now') AS INTEGER),
			CAST(strftime('%s', 'now') AS INTEGER) + ?)`,
		taskID, kind, token, expectedState, ttlSeconds)
	if err != nil {
		var existing int
		if queryErr := tx.QueryRowContext(ctx, `SELECT 1 FROM task_state_claims
			WHERE task_id = ? AND (kind = ? OR expires_at > CAST(strftime('%s', 'now') AS INTEGER))`,
			taskID, TaskStateClaimKindExternalMergeUncertain).Scan(&existing); queryErr == nil {
			return "", false, currentState, fmt.Errorf("%w: task %s", ErrTaskStateClaimed, taskID)
		}
		return "", false, currentState, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, currentState, err
	}
	return token, true, currentState, nil
}

func taskStateClaimTTLSeconds(ttl time.Duration) (int64, error) {
	if ttl <= 0 {
		return 0, errors.New("task claim ttl must be positive")
	}
	seconds := int64(ttl / time.Second)
	if ttl%time.Second != 0 {
		seconds++
	}
	if seconds == 0 {
		seconds = 1
	}
	return seconds, nil
}

// ReleaseTaskStateClaim abandons an uncompleted external operation. The token
// prevents one claimant from releasing a later claimant's lease.
func (s *Store) ReleaseTaskStateClaim(ctx context.Context, taskID, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM task_state_claims WHERE task_id = ? AND token = ?`,
		strings.TrimSpace(taskID), strings.TrimSpace(token))
	return err
}

// RenewTaskStateClaim extends an active claim from the database clock. A claim
// that already expired or changed owners is never revived.
func (s *Store) RenewTaskStateClaim(ctx context.Context, taskID, token string, ttl time.Duration) (bool, error) {
	ttlSeconds, err := taskStateClaimTTLSeconds(ttl)
	if err != nil {
		return false, err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE task_state_claims
		SET expires_at = CAST(strftime('%s', 'now') AS INTEGER) + ?
		WHERE task_id = ? AND token = ? AND kind <> ?
			AND expires_at > CAST(strftime('%s', 'now') AS INTEGER)`,
		ttlSeconds, strings.TrimSpace(taskID), strings.TrimSpace(token),
		TaskStateClaimKindExternalMergeUncertain)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

// RetainTaskStateClaim marks an unresolved external outcome as non-expiring.
// The state check and kind change share one SQL statement: either a writer won
// after lease expiry, or every later writer observes the retained claim.
func (s *Store) RetainTaskStateClaim(ctx context.Context, taskID, token, expectedState, retainedKind string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE task_state_claims
		SET kind = ?
		WHERE task_id = ? AND token = ? AND expected_state = ?
			AND EXISTS (SELECT 1 FROM tasks WHERE id = ? AND state = ?)`,
		strings.TrimSpace(retainedKind), strings.TrimSpace(taskID), strings.TrimSpace(token),
		strings.TrimSpace(expectedState), strings.TrimSpace(taskID), strings.TrimSpace(expectedState))
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

// ReleaseRetainedTaskStateClaim resolves a retained claim after the caller has
// authoritatively observed that the remote operation cannot still occur.
// The expected-state check prevents clearing ownership after a local transition.
func (s *Store) ReleaseRetainedTaskStateClaim(ctx context.Context, taskID, expectedState, retainedKind string) (released bool, currentState string, err error) {
	taskID = strings.TrimSpace(taskID)
	expectedState = strings.TrimSpace(expectedState)
	retainedKind = strings.TrimSpace(retainedKind)
	if taskID == "" || expectedState == "" || retainedKind == "" {
		return false, "", errors.New("retained task claim release requires task id, expected state, and claim kind")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, taskID).Scan(&currentState); err != nil {
		return false, "", err
	}
	if currentState != expectedState {
		return false, currentState, tx.Commit()
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM task_state_claims WHERE task_id = ? AND kind = ?`,
		taskID, retainedKind)
	if err != nil {
		return false, currentState, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, currentState, err
	}
	if err := tx.Commit(); err != nil {
		return false, currentState, err
	}
	return affected == 1, currentState, nil
}

// CompleteTaskStateClaim atomically removes the caller's claim, applies the
// claimed state transition, and records its event.
func (s *Store) CompleteTaskStateClaim(ctx context.Context, taskID, token, to, kind, reason string) (changed bool, currentState string, err error) {
	taskID = strings.TrimSpace(taskID)
	token = strings.TrimSpace(token)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback()
	var claimToken, expectedState string
	if err := tx.QueryRowContext(ctx, `SELECT token, expected_state FROM task_state_claims WHERE task_id = ?`,
		taskID).Scan(&claimToken, &expectedState); err != nil {
		return false, "", err
	}
	if claimToken != token {
		return false, "", fmt.Errorf("%w: task %s claim token changed", ErrTaskStateClaimed, taskID)
	}
	if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, taskID).Scan(&currentState); err != nil {
		return false, "", err
	}
	if currentState != expectedState {
		return false, currentState, fmt.Errorf("%w: task %s expected %q, current %q",
			ErrTaskStateConflict, taskID, expectedState, currentState)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM task_state_claims WHERE task_id = ? AND token = ?`, taskID, token); err != nil {
		return false, currentState, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET state = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ?`,
		strings.TrimSpace(to), taskID, expectedState)
	if err != nil {
		return false, currentState, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, currentState, err
	}
	if affected != 1 {
		return false, currentState, fmt.Errorf("%w: task %s expected %q", ErrTaskStateConflict, taskID, expectedState)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_events(task_id, kind, from_state, to_state, reason)
		VALUES (?, ?, ?, ?, ?)`, taskID, strings.TrimSpace(kind), expectedState, strings.TrimSpace(to), strings.TrimSpace(reason)); err != nil {
		return false, currentState, err
	}
	if err := tx.Commit(); err != nil {
		return false, currentState, err
	}
	return true, strings.TrimSpace(to), nil
}

// RecoverClaimedTaskState applies a remotely observed terminal fact after a
// claimant crashed between the external operation and local finalization. Any
// surviving claim is removed in the same transaction as the reconciled state.
func (s *Store) RecoverClaimedTaskState(ctx context.Context, taskID, to, kind, reason string) (changed bool, currentState string, err error) {
	taskID = strings.TrimSpace(taskID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback()
	var claimToken string
	if err := tx.QueryRowContext(ctx, `SELECT token FROM task_state_claims WHERE task_id = ?`, taskID).Scan(&claimToken); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if stateErr := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, taskID).Scan(&currentState); stateErr != nil {
				return false, "", stateErr
			}
			return false, currentState, tx.Commit()
		}
		return false, "", err
	}
	if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, taskID).Scan(&currentState); err != nil {
		return false, "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM task_state_claims WHERE task_id = ?`, taskID); err != nil {
		return false, currentState, err
	}
	to = strings.TrimSpace(to)
	if currentState == to {
		return false, currentState, tx.Commit()
	}
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET state = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND state = ?`,
		to, taskID, currentState)
	if err != nil {
		return false, currentState, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, currentState, err
	}
	if affected != 1 {
		return false, currentState, fmt.Errorf("%w: task %s changed during claim recovery", ErrTaskStateConflict, taskID)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_events(task_id, kind, from_state, to_state, reason)
		VALUES (?, ?, ?, ?, ?)`, taskID, strings.TrimSpace(kind), currentState, to, strings.TrimSpace(reason)); err != nil {
		return false, currentState, err
	}
	if err := tx.Commit(); err != nil {
		return false, currentState, err
	}
	return true, to, nil
}

// TransitionTaskStateWithEvent atomically compares and moves a task state and
// appends its audit event. A failed comparison writes no event and returns the
// current state so callers can distinguish idempotence from a conflicting move.
func (s *Store) TransitionTaskStateWithEvent(ctx context.Context, taskID string, fromStates []string, to string, kind string, reason string) (changed bool, currentState string, err error) {
	changed, _, currentState, err = s.transitionTaskStateWithEvent(ctx, taskID, fromStates, to, kind, reason, false, false, time.Time{})
	return changed, currentState, err
}

// TransitionTaskStateWithEventPreserveAgeAt records a retry transition without
// refreshing the task's lifecycle age. The explicit event timestamp lets a
// daemon clock enforce retry cadence deterministically.
func (s *Store) TransitionTaskStateWithEventPreserveAgeAt(ctx context.Context, taskID string, fromStates []string, to string, kind string, reason string, at time.Time) (changed bool, currentState string, err error) {
	changed, _, currentState, err = s.transitionTaskStateWithEvent(ctx, taskID, fromStates, to, kind, reason, false, true, at)
	return changed, currentState, err
}

// TransitionTaskStateWithEventObserved is the same atomic state/event CAS as
// TransitionTaskStateWithEvent, but also returns the state the transaction
// observed before it attempted the update. Callers that need follow-up cleanup
// tied to the actual transition, rather than a stale pre-read, should use it.
func (s *Store) TransitionTaskStateWithEventObserved(ctx context.Context, taskID string, fromStates []string, to string, kind string, reason string) (changed bool, observedState string, currentState string, err error) {
	return s.transitionTaskStateWithEvent(ctx, taskID, fromStates, to, kind, reason, false, false, time.Time{})
}

// TransitionTaskStateWithEventIfNoActiveJob adds a queued/running job guard to
// the same transaction as the task CAS. Callers perform any broader liveness
// checks before entering this transaction; this guard closes the window in
// which a newly queued/running job could acquire the task.
func (s *Store) TransitionTaskStateWithEventIfNoActiveJob(ctx context.Context, taskID string, fromStates []string, to string, kind string, reason string) (changed bool, currentState string, err error) {
	changed, _, currentState, err = s.transitionTaskStateWithEvent(ctx, taskID, fromStates, to, kind, reason, true, false, time.Time{})
	return changed, currentState, err
}

// DisposeTask atomically records an evidence-based terminal task disposition,
// its audit event, and (when routable) the single durable terminal escalation.
// Notification routing never controls whether the row terminates: an empty
// escalation role or failed escalation write is recorded on the task, and the
// state transition still commits.
func (s *Store) DisposeTask(ctx context.Context, taskID string, fromStates []string, to, tier, reason, escalationRole, escalationEvent string, at time.Time) (bool, string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback()

	var current string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, strings.TrimSpace(taskID)).Scan(&current); err != nil {
		return false, "", err
	}
	allowed := false
	for _, state := range fromStates {
		if current == strings.TrimSpace(state) {
			allowed = true
			break
		}
	}
	if !allowed {
		return false, current, tx.Commit()
	}
	stamp := at.UTC().Format(time.RFC3339Nano)
	result, err := tx.ExecContext(ctx, `UPDATE tasks
		SET state = ?, disposal_tier = ?, disposal_reason = ?, disposal_at = ?,
			disposal_escalation_role = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND state = ?`,
		strings.TrimSpace(to), strings.TrimSpace(tier), strings.TrimSpace(reason), stamp,
		strings.ToLower(strings.TrimSpace(escalationRole)), strings.TrimSpace(taskID), current)
	if err != nil {
		return false, current, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, current, err
	}
	if affected != 1 {
		return false, current, tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_events(task_id, kind, from_state, to_state, reason)
		VALUES (?, ?, ?, ?, ?)`, strings.TrimSpace(taskID), "task_disposed_"+strings.TrimSpace(tier), current, strings.TrimSpace(to), strings.TrimSpace(reason)); err != nil {
		return false, current, err
	}
	if role := strings.ToLower(strings.TrimSpace(escalationRole)); role != "" {
		var escalationErr error
		if strings.TrimSpace(escalationEvent) == "" {
			escalationErr = errors.New("task disposal escalation event is required for a routed escalation")
		} else {
			escalationErr = insertTaskDisposalEscalationTx(ctx, tx, escalationEvent, role)
		}
		if escalationErr != nil {
			failureReason := strings.TrimSpace(reason) + "; escalation write failed: " + escalationErr.Error()
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET disposal_reason = ? WHERE id = ?`, failureReason, strings.TrimSpace(taskID)); err != nil {
				return false, current, err
			}
			if err := tx.Commit(); err != nil {
				return false, current, err
			}
			return true, strings.TrimSpace(to), escalationErr
		}
	}
	if err := tx.Commit(); err != nil {
		return false, current, err
	}
	return true, strings.TrimSpace(to), nil
}

func insertTaskDisposalEscalationTx(ctx context.Context, tx *sql.Tx, event, role string) error {
	const savepoint = "task_disposal_escalation"
	if _, err := tx.ExecContext(ctx, "SAVEPOINT "+savepoint); err != nil {
		return fmt.Errorf("start task disposal escalation savepoint: %w", err)
	}
	if err := insertWakeOutboxTx(ctx, tx, WakeOutboxSourceEscalation, event, WakeOutboxKindEscalation, role); err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+savepoint); rollbackErr != nil {
			return fmt.Errorf("insert task disposal escalation: %v; rollback savepoint: %w", err, rollbackErr)
		}
		if _, releaseErr := tx.ExecContext(ctx, "RELEASE SAVEPOINT "+savepoint); releaseErr != nil {
			return fmt.Errorf("insert task disposal escalation: %v; release savepoint: %w", err, releaseErr)
		}
		return fmt.Errorf("insert task disposal escalation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT "+savepoint); err != nil {
		return fmt.Errorf("release task disposal escalation savepoint: %w", err)
	}
	return nil
}

func (s *Store) transitionTaskStateWithEvent(ctx context.Context, taskID string, fromStates []string, to string, kind string, reason string, rejectActiveJob bool, preserveUpdatedAt bool, eventAt time.Time) (changed bool, observedState string, currentState string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", "", err
	}
	defer tx.Rollback()

	var repoFullName, branch string
	if err := tx.QueryRowContext(ctx, `SELECT state, repo_full_name, branch FROM tasks WHERE id = ?`, strings.TrimSpace(taskID)).Scan(&observedState, &repoFullName, &branch); err != nil {
		return false, "", "", err
	}
	allowed := false
	for _, state := range fromStates {
		if observedState == strings.TrimSpace(state) {
			allowed = true
			break
		}
	}
	if !allowed {
		return false, observedState, observedState, tx.Commit()
	}
	if rejectActiveJob {
		jobID, active, err := activeJobMatchingTaskTx(ctx, tx, strings.TrimSpace(taskID), repoFullName, branch)
		if err != nil {
			return false, observedState, observedState, err
		}
		if active {
			return false, observedState, observedState, fmt.Errorf("%w: %s", ErrTaskHasActiveJob, jobID)
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE tasks
		SET state = ?, updated_at = CASE WHEN ? THEN updated_at ELSE CURRENT_TIMESTAMP END
		WHERE id = ? AND state = ?`,
		strings.TrimSpace(to), preserveUpdatedAt, strings.TrimSpace(taskID), observedState)
	if err != nil {
		return false, observedState, "", err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, observedState, "", err
	}
	if affected == 0 {
		if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, strings.TrimSpace(taskID)).Scan(&currentState); err != nil {
			return false, observedState, "", err
		}
		return false, observedState, currentState, tx.Commit()
	}
	if eventAt.IsZero() {
		_, err = tx.ExecContext(ctx, `INSERT INTO task_events(task_id, kind, from_state, to_state, reason)
			VALUES (?, ?, ?, ?, ?)`, strings.TrimSpace(taskID), strings.TrimSpace(kind), observedState, strings.TrimSpace(to), strings.TrimSpace(reason))
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO task_events(task_id, kind, from_state, to_state, reason, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`, strings.TrimSpace(taskID), strings.TrimSpace(kind), observedState, strings.TrimSpace(to), strings.TrimSpace(reason), eventAt.UTC().Format(time.RFC3339Nano))
	}
	if err != nil {
		return false, observedState, "", err
	}
	if err := tx.Commit(); err != nil {
		return false, observedState, "", err
	}
	return true, observedState, strings.TrimSpace(to), nil
}

func activeJobMatchingTaskTx(ctx context.Context, tx *sql.Tx, taskID string, repoFullName string, branch string) (string, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, payload FROM jobs WHERE state IN ('queued', 'running') ORDER BY id`)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	branch = strings.TrimSpace(branch)
	repoFullName = strings.TrimSpace(repoFullName)
	for rows.Next() {
		var jobID, rawPayload string
		if err := rows.Scan(&jobID, &rawPayload); err != nil {
			return "", false, err
		}
		var payload struct {
			TaskID string `json:"task_id"`
			Repo   string `json:"repo"`
			Branch string `json:"branch"`
		}
		if err := json.Unmarshal([]byte(rawPayload), &payload); err != nil {
			continue
		}
		if strings.TrimSpace(payload.TaskID) == taskID ||
			(branch != "" && strings.TrimSpace(payload.Repo) == repoFullName && strings.TrimSpace(payload.Branch) == branch) {
			return jobID, true, nil
		}
	}
	return "", false, rows.Err()
}

func scanTask(row interface{ Scan(dest ...any) error }) (Task, error) {
	var task Task
	if err := row.Scan(&task.ID, &task.RepoFullName, &task.GoalID, &task.Title, &task.State, &task.Branch, &task.WorktreePath,
		&task.UpdatedAt, &task.DisposalTier, &task.DisposalReason, &task.DisposedAt, &task.DisposalEscalationRole); err != nil {
		return Task{}, err
	}
	return task, nil
}

func taskSelectSQL() string {
	return `SELECT id, repo_full_name, goal_id, title, state, branch, worktree_path, updated_at,
		disposal_tier, disposal_reason, disposal_at, disposal_escalation_role`
}

func (s *Store) UpsertPullRequest(ctx context.Context, pr PullRequest) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pull_requests(repo_full_name, number, url, head_branch, base_branch, head_sha, merge_commit_sha, state, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(repo_full_name, number) DO UPDATE SET
			url = excluded.url,
			head_branch = excluded.head_branch,
			base_branch = excluded.base_branch,
			head_sha = excluded.head_sha,
			merge_commit_sha = excluded.merge_commit_sha,
			state = excluded.state,
			updated_at = CURRENT_TIMESTAMP`,
		pr.RepoFullName, pr.Number, pr.URL, pr.HeadBranch, pr.BaseBranch, pr.HeadSHA, pr.MergeCommitSHA, pr.State)
	return err
}

func (s *Store) GetPullRequest(ctx context.Context, repoFullName string, number int64) (PullRequest, error) {
	row := s.db.QueryRowContext(ctx, `SELECT repo_full_name, number, url, head_branch, base_branch, head_sha, merge_commit_sha, state
		FROM pull_requests WHERE repo_full_name = ? AND number = ?`, repoFullName, number)
	var pr PullRequest
	if err := row.Scan(&pr.RepoFullName, &pr.Number, &pr.URL, &pr.HeadBranch, &pr.BaseBranch, &pr.HeadSHA, &pr.MergeCommitSHA, &pr.State); err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

func (s *Store) GetPullRequestByRepoBranch(ctx context.Context, repoFullName string, branch string) (PullRequest, error) {
	row := s.db.QueryRowContext(ctx, `SELECT repo_full_name, number, url, head_branch, base_branch, head_sha, merge_commit_sha, state
		FROM pull_requests WHERE repo_full_name = ? AND head_branch = ? ORDER BY number DESC LIMIT 1`, repoFullName, branch)
	var pr PullRequest
	if err := row.Scan(&pr.RepoFullName, &pr.Number, &pr.URL, &pr.HeadBranch, &pr.BaseBranch, &pr.HeadSHA, &pr.MergeCommitSHA, &pr.State); err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

func (s *Store) ListPullRequests(ctx context.Context, repoFullName string) ([]PullRequest, error) {
	query := `SELECT repo_full_name, number, url, head_branch, base_branch, head_sha, merge_commit_sha, state FROM pull_requests`
	args := []any{}
	if strings.TrimSpace(repoFullName) != "" {
		query += ` WHERE repo_full_name = ?`
		args = append(args, repoFullName)
	}
	query += ` ORDER BY repo_full_name, number`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	prs := []PullRequest{}
	for rows.Next() {
		var pr PullRequest
		if err := rows.Scan(&pr.RepoFullName, &pr.Number, &pr.URL, &pr.HeadBranch, &pr.BaseBranch, &pr.HeadSHA, &pr.MergeCommitSHA, &pr.State); err != nil {
			return nil, err
		}
		prs = append(prs, pr)
	}
	return prs, rows.Err()
}

func (s *Store) MarkCommentSeen(ctx context.Context, comment Comment) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO seen_comments(repo_full_name, comment_id, pull_request, body)
		VALUES (?, ?, ?, ?)`, comment.RepoFullName, comment.CommentID, comment.PullRequest, comment.Body)
	return err
}

func (s *Store) HasCommentSeen(ctx context.Context, repoFullName string, commentID int64) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM seen_comments WHERE repo_full_name = ? AND comment_id = ?`, repoFullName, commentID).Scan(&count)
	return count > 0, err
}

func (s *Store) MarkCommentSeenIfNew(ctx context.Context, comment Comment) (bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO seen_comments(repo_full_name, comment_id, pull_request, body)
		VALUES (?, ?, ?, ?)`, comment.RepoFullName, comment.CommentID, comment.PullRequest, comment.Body)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

// GetIssueCommentPollCursor returns the newest issue/PR comment updated_at the
// --watch-issues poller has persisted for a repo (#566). A missing row is NOT an
// error: it returns ok=false with a zero time, which the daemon treats as a
// first-ever poll and seeds a bounded window from `now` (no history backfill).
func (s *Store) GetIssueCommentPollCursor(ctx context.Context, repoFullName string) (time.Time, bool, error) {
	return s.getCommentPollCursor(ctx, issueCommentPollTable, repoFullName)
}

// UpsertIssueCommentPollCursor persists the newest observed comment updated_at for
// a repo (#566). The time is stored as RFC3339Nano UTC text.
func (s *Store) UpsertIssueCommentPollCursor(ctx context.Context, repoFullName string, lastSeen time.Time) error {
	return s.upsertCommentPollCursor(ctx, issueCommentPollTable, repoFullName, lastSeen)
}

// GetPullRequestCommentPollCursor returns the PR command-comment poller's cursor
// for a repo (#2791), with the same missing/malformed-row semantics as the issue
// cursor. The two are separate rows so neither pass can skip the other's comments.
func (s *Store) GetPullRequestCommentPollCursor(ctx context.Context, repoFullName string) (time.Time, bool, error) {
	return s.getCommentPollCursor(ctx, pullRequestCommentPollTable, repoFullName)
}

// UpsertPullRequestCommentPollCursor persists the PR command-comment poller's
// cursor for a repo (#2791).
func (s *Store) UpsertPullRequestCommentPollCursor(ctx context.Context, repoFullName string, lastSeen time.Time) error {
	return s.upsertCommentPollCursor(ctx, pullRequestCommentPollTable, repoFullName, lastSeen)
}

// GetRecoveryCommentPollCursor returns the recovery-only PR command poller's
// cursor for a repo (#2819), with the same missing/malformed-row semantics as
// the issue and PR cursors. Kept separate so recovery polls never advance
// PollOnce's cursor past non-recovery commands.
func (s *Store) GetRecoveryCommentPollCursor(ctx context.Context, repoFullName string) (time.Time, bool, error) {
	return s.getCommentPollCursor(ctx, recoveryCommentPollTable, repoFullName)
}

// UpsertRecoveryCommentPollCursor persists the recovery-only PR command
// poller's cursor for a repo (#2819).
func (s *Store) UpsertRecoveryCommentPollCursor(ctx context.Context, repoFullName string, lastSeen time.Time) error {
	return s.upsertCommentPollCursor(ctx, recoveryCommentPollTable, repoFullName, lastSeen)
}

// The comment-poll cursor tables share one shape and one persistence rule; the
// helpers below take one of these fixed names, never caller input.
const (
	issueCommentPollTable       = "issue_comment_poll_state"
	pullRequestCommentPollTable = "pr_comment_poll_state"
	recoveryCommentPollTable    = "pr_recovery_comment_poll_state"
)

func (s *Store) getCommentPollCursor(ctx context.Context, table, repoFullName string) (time.Time, bool, error) {
	repoFullName = strings.TrimSpace(repoFullName)
	if repoFullName == "" {
		return time.Time{}, false, errors.New("repo full name is required")
	}
	var raw string
	query := `SELECT last_seen_comment_at FROM ` + table + ` WHERE repo_full_name = ?`
	if err := s.db.QueryRowContext(ctx, query, repoFullName).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		// A malformed persisted cursor is treated as "no cursor" rather than a hard
		// error so a poison row can't wedge the poller; the next write repairs it.
		return time.Time{}, false, nil
	}
	return parsed, true, nil
}

func (s *Store) upsertCommentPollCursor(ctx context.Context, table, repoFullName string, lastSeen time.Time) error {
	repoFullName = strings.TrimSpace(repoFullName)
	if repoFullName == "" {
		return errors.New("repo full name is required")
	}
	raw := ""
	if !lastSeen.IsZero() {
		raw = lastSeen.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO `+table+`(repo_full_name, last_seen_comment_at, updated_at)
		VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(repo_full_name) DO UPDATE SET
			last_seen_comment_at = excluded.last_seen_comment_at,
			updated_at = CURRENT_TIMESTAMP`, repoFullName, raw)
	return err
}

// ListCommentThreads returns the PRs of a repo whose comment thread the PR
// comment poller has read and handled while open (#2791), mapped to whether that
// read came back at least one full page (long). The poller reads a PR without a
// record in full, and re-reads long threads every poll, because a deletion
// between offset pages can shift an unread comment onto a page already read.
func (s *Store) ListCommentThreads(ctx context.Context, repoFullName string) (map[int64]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT pr_number, long FROM pr_comment_threads WHERE repo_full_name = ?`, strings.TrimSpace(repoFullName))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	threads := map[int64]bool{}
	for rows.Next() {
		var number int64
		var long bool
		if err := rows.Scan(&number, &long); err != nil {
			return nil, err
		}
		threads[number] = long
	}
	return threads, rows.Err()
}

// SetCommentThread records a PR's comment thread as read, long or not.
func (s *Store) SetCommentThread(ctx context.Context, repoFullName string, prNumber int64, long bool) error {
	repoFullName = strings.TrimSpace(repoFullName)
	if repoFullName == "" {
		return errors.New("repo full name is required")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO pr_comment_threads(repo_full_name, pr_number, long) VALUES (?, ?, ?)
ON CONFLICT(repo_full_name, pr_number) DO UPDATE SET long = excluded.long`, repoFullName, prNumber, long)
	return err
}

// ForgetCommentThread drops a PR's record, so a reopened PR is read in full.
func (s *Store) ForgetCommentThread(ctx context.Context, repoFullName string, prNumber int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pr_comment_threads WHERE repo_full_name = ? AND pr_number = ?`, strings.TrimSpace(repoFullName), prNumber)
	return err
}

// ListStatusWatchedPullRequests returns the PRs of a repo the daemon has seen
// open and has not yet settled after they closed (#3159), least recently
// attempted first.
func (s *Store) ListStatusWatchedPullRequests(ctx context.Context, repoFullName string) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT pr_number FROM pr_status_watch WHERE repo_full_name = ? ORDER BY attempt, pr_number`, strings.TrimSpace(repoFullName))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var watched []int64
	for rows.Next() {
		var number int64
		if err := rows.Scan(&number); err != nil {
			return nil, err
		}
		watched = append(watched, number)
	}
	return watched, rows.Err()
}

// MarkPullRequestStatusWatchAttempted moves a PR behind every other watched PR
// of its repo, so a settlement that keeps failing cannot hold the rest back.
func (s *Store) MarkPullRequestStatusWatchAttempted(ctx context.Context, repoFullName string, prNumber int64) error {
	repoFullName = strings.TrimSpace(repoFullName)
	_, err := s.db.ExecContext(ctx, `UPDATE pr_status_watch SET attempt = (SELECT MAX(attempt) + 1 FROM pr_status_watch WHERE repo_full_name = ?) WHERE repo_full_name = ? AND pr_number = ?`, repoFullName, repoFullName, prNumber)
	return err
}

// WatchPullRequestStatuses records an open PR, so its gitmoot statuses are
// settled once it closes (#3159).
func (s *Store) WatchPullRequestStatuses(ctx context.Context, repoFullName string, prNumber int64) error {
	repoFullName = strings.TrimSpace(repoFullName)
	if repoFullName == "" {
		return errors.New("repo full name is required")
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO pr_status_watch(repo_full_name, pr_number) VALUES (?, ?)`, repoFullName, prNumber)
	return err
}

// ForgetPullRequestStatusWatch drops a settled PR's row.
func (s *Store) ForgetPullRequestStatusWatch(ctx context.Context, repoFullName string, prNumber int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pr_status_watch WHERE repo_full_name = ? AND pr_number = ?`, strings.TrimSpace(repoFullName), prNumber)
	return err
}

// PullRequestStatusWriter is the pull request and head a job of a repository
// names: such a job can post gitmoot statuses on that head (#3159).
type PullRequestStatusWriter struct {
	PullRequest int64
	HeadSHA     string
}

// ListPullRequestStatusWriters returns the pull request and head of every job
// of repoFullName that is queued or running, or that turned terminal or
// blocked at or after since: a blocked review still posts its pending result.
// It reads the denormalized repo and pull_request columns and only the head
// from the payload, so no verdict data is decoded. GitHub repository names
// are case-insensitive, so repo is too.
func (s *Store) ListPullRequestStatusWriters(ctx context.Context, repoFullName string, since time.Time) ([]PullRequestStatusWriter, error) {
	repoFullName = strings.TrimSpace(repoFullName)
	cutoff := since.UTC().Format("2006-01-02 15:04:05")
	rows, err := s.db.QueryContext(ctx, `SELECT pull_request, CASE WHEN json_valid(payload) THEN COALESCE(json_extract(payload, '$.head_sha'), '') ELSE '' END
FROM jobs WHERE state IN ('queued', 'running') AND lower(repo) = lower(?)
UNION ALL
SELECT pull_request, CASE WHEN json_valid(payload) THEN COALESCE(json_extract(payload, '$.head_sha'), '') ELSE '' END
FROM jobs WHERE state IN ('succeeded', 'failed', 'cancelled') AND updated_at >= ? AND lower(repo) = lower(?)
UNION ALL
SELECT pull_request, CASE WHEN json_valid(payload) THEN COALESCE(json_extract(payload, '$.head_sha'), '') ELSE '' END
FROM jobs WHERE state = 'blocked' AND updated_at >= ? AND lower(repo) = lower(?)`,
		repoFullName, cutoff, repoFullName, cutoff, repoFullName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var writers []PullRequestStatusWriter
	for rows.Next() {
		var writer PullRequestStatusWriter
		if err := rows.Scan(&writer.PullRequest, &writer.HeadSHA); err != nil {
			return nil, err
		}
		writers = append(writers, writer)
	}
	return writers, rows.Err()
}

// ListRecoveryCommentThreads returns the PRs of a repo whose whole comment thread
// the recovery-only PR poller has read and handled while open (#2819). It is
// apart from pr_comment_threads because that poller handles only recovery
// commands: its read must not tell PollOnce a thread was handled.
func (s *Store) ListRecoveryCommentThreads(ctx context.Context, repoFullName string) (map[int64]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT pr_number FROM pr_recovery_comment_threads WHERE repo_full_name = ?`, strings.TrimSpace(repoFullName))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	threads := map[int64]bool{}
	for rows.Next() {
		var number int64
		if err := rows.Scan(&number); err != nil {
			return nil, err
		}
		threads[number] = true
	}
	return threads, rows.Err()
}

// SetRecoveryCommentThread records a PR's comment thread as read by the
// recovery-only poller.
func (s *Store) SetRecoveryCommentThread(ctx context.Context, repoFullName string, prNumber int64) error {
	repoFullName = strings.TrimSpace(repoFullName)
	if repoFullName == "" {
		return errors.New("repo full name is required")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO pr_recovery_comment_threads(repo_full_name, pr_number) VALUES (?, ?)
ON CONFLICT(repo_full_name, pr_number) DO NOTHING`, repoFullName, prNumber)
	return err
}

// ForgetRecoveryCommentThread drops a PR's recovery record, so the recovery-only
// poller reads a reopened PR in full.
func (s *Store) ForgetRecoveryCommentThread(ctx context.Context, repoFullName string, prNumber int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pr_recovery_comment_threads WHERE repo_full_name = ? AND pr_number = ?`, strings.TrimSpace(repoFullName), prNumber)
	return err
}
