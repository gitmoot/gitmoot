package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// jobPriorityLayout is fixed-width, so stored instants compare as text.
const jobPriorityLayout = "2006-01-02T15:04:05.000000000Z"

// JobPriorityBumpedEvent is the job event a priority bump records.
const JobPriorityBumpedEvent = "priority_bumped"

// ErrJobNotQueued reports a priority bump on a job that is not queued.
var ErrJobNotQueued = errors.New("job is not queued")

// BumpQueuedJobPriority moves queued job jobID ahead of its repo's other
// queued jobs (#3012) and records who did it as a job event, in one
// transaction. A job already bumped keeps its first bump time, so bumped jobs
// stay first-come among themselves and re-bumping cannot jump the line;
// bumped reports whether this call changed anything.
func (s *Store) BumpQueuedJobPriority(ctx context.Context, jobID, by string, now time.Time) (bumped bool, err error) {
	jobID = strings.TrimSpace(jobID)
	by = strings.TrimSpace(by)
	writeCtx, cancel := s.durableWriteContext(ctx, 1)
	defer cancel()
	tx, err := s.db.BeginTx(writeCtx, nil)
	if err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	var state string
	if err = tx.QueryRowContext(writeCtx, `SELECT state FROM jobs WHERE id = ?`, jobID).Scan(&state); err != nil {
		return false, err
	}
	if state != "queued" {
		return false, fmt.Errorf("%w (state %s)", ErrJobNotQueued, state)
	}
	res, err := tx.ExecContext(writeCtx, `
INSERT INTO job_priority_bumps (job_id, bumped_by, bumped_at) VALUES (?, ?, ?)
ON CONFLICT(job_id) DO NOTHING`, jobID, by, now.UTC().Format(jobPriorityLayout))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		who := by
		if who == "" {
			who = "unattributed operator"
		}
		if _, err = tx.ExecContext(writeCtx, `INSERT INTO job_events(job_id, kind, message) VALUES (?, ?, ?)`,
			jobID, JobPriorityBumpedEvent, "moved ahead of its repo's queue by "+who); err != nil {
			return false, err
		}
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// QueuedJobPriorityBumps returns the bump time of every bumped job that is
// still queued, keyed by job id. The job_priority_bumps_clear trigger drops a
// bump when its job leaves the queue; the join also skips bumps of deleted jobs.
func (s *Store) QueuedJobPriorityBumps(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT b.job_id, b.bumped_at FROM job_priority_bumps b
JOIN jobs j ON j.id = b.job_id WHERE j.state = 'queued'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id, at string
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		t, err := time.Parse(jobPriorityLayout, at)
		if err != nil {
			return nil, err
		}
		out[id] = t
	}
	return out, rows.Err()
}
