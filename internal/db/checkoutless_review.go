package db

import (
	"context"
	"database/sql"
	"errors"
)

// CheckoutlessReview pins both a task and the local evidence boundary BEFORE
// the network read. Timestamps alone cannot distinguish same-second reblocks.
type CheckoutlessReview struct {
	Task                                 Task
	lastTaskEvent, lastJobEvent, lastJob int64
}

func (s *Store) CheckoutlessReviews(ctx context.Context, repo, goal string, states []string) ([]CheckoutlessReview, error) {
	var candidates []CheckoutlessReview
	var jobEvent, job int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0), (SELECT COALESCE(MAX(rowid),0) FROM jobs) FROM job_events`).Scan(&jobEvent, &job); err != nil {
		return nil, err
	}
	for _, state := range states {
		rows, err := s.db.QueryContext(ctx, `SELECT id,branch,updated_at,COALESCE((SELECT MAX(id) FROM task_events WHERE task_id=tasks.id),0)
			FROM tasks WHERE repo_full_name=? AND state=? AND goal_id=? AND worktree_path='' AND id GLOB 'review-pr-*' ORDER BY id`, repo, state, goal)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			c := CheckoutlessReview{Task: Task{RepoFullName: repo, GoalID: goal, State: state}, lastJobEvent: jobEvent, lastJob: job}
			if err := rows.Scan(&c.Task.ID, &c.Task.Branch, &c.Task.UpdatedAt, &c.lastTaskEvent); err != nil {
				rows.Close()
				return nil, err
			}
			candidates = append(candidates, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return candidates, nil
}

// ReviewObservation is read under the same transaction as the transition.
// Decide must not call the store or perform any I/O.
type ReviewObservation struct {
	LastTransition   TaskEvent
	Jobs             []Job
	Events           map[string][]JobEvent
	BlockingSeverity string
}

type ReviewSettlement struct {
	To, Kind, Reason string
	ObsoleteRetries  []string
}

// SettleCheckoutlessReview changes only the review record and its audit trail.
// Neither a PR mirror, a merge claim nor post-merge effects belong to this path.
func (s *Store) SettleCheckoutlessReview(ctx context.Context, c CheckoutlessReview, number int, decide func(ReviewObservation) (ReviewSettlement, error)) error {
	t := c.Task
	severity := s.blockingSeverityFor(t.RepoFullName)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t JOIN repos r ON r.full_name=t.repo_full_name
		WHERE t.id=? AND t.repo_full_name=? AND t.state=? AND t.goal_id=? AND t.branch=? AND t.worktree_path='' AND t.updated_at=?
		AND r.enabled AND r.checkout_path='' AND r.primary_checkout_path=''
		AND NOT EXISTS(SELECT 1 FROM task_state_claims WHERE task_id=t.id)
		AND NOT EXISTS(SELECT 1 FROM task_events WHERE task_id=t.id AND id>?)
		AND NOT EXISTS(SELECT 1 FROM jobs other WHERE other.repo=t.repo_full_name
			AND (other.type<>'review' OR other.pull_request<>?) AND json_valid(other.payload)
			AND json_extract(other.payload,'$.task_id')=t.id)
		AND NOT EXISTS(SELECT 1 FROM jobs j WHERE lower(j.repo)=lower(r.full_name) AND j.pull_request=? AND j.type='review'
			AND (j.rowid>? OR EXISTS(SELECT 1 FROM job_events WHERE job_id=j.id AND id>?))))`, t.ID, t.RepoFullName, t.State, t.GoalID, t.Branch, t.UpdatedAt, c.lastTaskEvent, number, number, c.lastJob, c.lastJobEvent).Scan(&current)
	if err != nil || !current {
		return err
	}
	if _, active, err := activeJobMatchingTaskTx(ctx, tx, t.ID, t.RepoFullName, t.Branch); err != nil || active {
		return err
	}
	obs := ReviewObservation{BlockingSeverity: severity, Events: make(map[string][]JobEvent)}
	if c.lastTaskEvent != 0 {
		e := &obs.LastTransition
		err = tx.QueryRowContext(ctx, `SELECT kind,from_state,to_state,reason,created_at FROM task_events WHERE task_id=? AND to_state<>'' ORDER BY id DESC LIMIT 1`, t.ID).Scan(&e.Kind, &e.FromState, &e.ToState, &e.Reason, &e.CreatedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	obs.Jobs, err = reviewJobsForPullRequest(ctx, tx, t.RepoFullName, number)
	if err != nil {
		return err
	}
	for _, j := range obs.Jobs {
		rows, err := tx.QueryContext(ctx, `SELECT id,kind,CASE WHEN kind IN ('advance_retry','cancelled','superseded_stale_head') THEN message ELSE '' END,created_at FROM job_events WHERE job_id=? AND (kind IN `+advanceRetryMarkerKinds+` OR kind IN ('findings_ledger_done','cancelled','cancel_settled','superseded_stale_head','supersede_finalize_pending','supersede_finalize_completed')) ORDER BY id`, j.ID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var e JobEvent
			if err := rows.Scan(&e.ID, &e.Kind, &e.Message, &e.CreatedAt); err != nil {
				rows.Close()
				return err
			}
			obs.Events[j.ID] = append(obs.Events[j.ID], e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	decision, err := decide(obs)
	if err != nil || decision.To == "" {
		return err
	}
	// The transaction snapshot cannot be upgraded after a concurrent write.
	// On contention the whole observation is discarded, never replayed.
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET state=?,updated_at=CURRENT_TIMESTAMP WHERE id=?`, decision.To, t.ID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO task_events(task_id,kind,from_state,to_state,reason) VALUES(?,?,?,?,?)`, t.ID, decision.Kind, t.State, decision.To, decision.Reason); err != nil {
		return err
	}
	for _, id := range decision.ObsoleteRetries {
		if _, err = tx.ExecContext(ctx, `INSERT INTO job_events(job_id,kind,message) VALUES(?,'advance_retry_skipped',?)`, id, decision.Reason); err != nil {
			return err
		}
	}
	return tx.Commit()
}
