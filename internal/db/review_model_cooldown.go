package db

import (
	"context"
	"errors"
	"strings"
	"time"
)

// reviewModelCooldownLayout is fixed-width, so stored instants compare as text.
const reviewModelCooldownLayout = "2006-01-02T15:04:05.000000000Z"

// ReviewModelCooldown is a review model the pool skips until Until (#3013),
// because a review on it failed on runtime_quota with that reset.
type ReviewModelCooldown struct {
	Model  string
	Until  time.Time
	Reason string
	JobID  string
	SetAt  time.Time
}

// SetReviewModelCooldown records that model is out of quota until until. A
// model already cooling down keeps the LATER of the two resets, so a short
// default hold reported by one job never shortens a known longer one.
func (s *Store) SetReviewModelCooldown(ctx context.Context, model string, until time.Time, reason, jobID string, now time.Time) error {
	model = strings.TrimSpace(model)
	if model == "" || until.IsZero() {
		return errors.New("review model cooldown needs a model and a reset time")
	}
	writeCtx, cancel := s.durableWriteContext(ctx, 1)
	defer cancel()
	_, err := s.db.ExecContext(writeCtx, `
INSERT INTO review_model_cooldowns (model, until, reason, job_id, set_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(model) DO UPDATE SET until = excluded.until, reason = excluded.reason,
	job_id = excluded.job_id, set_at = excluded.set_at
WHERE excluded.until > review_model_cooldowns.until`,
		model, until.UTC().Format(reviewModelCooldownLayout), strings.TrimSpace(reason), strings.TrimSpace(jobID),
		now.UTC().Format(reviewModelCooldownLayout))
	return err
}

// ActiveReviewModelCooldowns returns every model still cooling down at now,
// keyed by model.
func (s *Store) ActiveReviewModelCooldowns(ctx context.Context, now time.Time) (map[string]ReviewModelCooldown, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT model, until, reason, job_id, set_at FROM review_model_cooldowns WHERE until > ?`,
		now.UTC().Format(reviewModelCooldownLayout))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ReviewModelCooldown{}
	for rows.Next() {
		var cooldown ReviewModelCooldown
		var until, setAt string
		if err := rows.Scan(&cooldown.Model, &until, &cooldown.Reason, &cooldown.JobID, &setAt); err != nil {
			return nil, err
		}
		if cooldown.Until, err = time.Parse(reviewModelCooldownLayout, until); err != nil {
			return nil, err
		}
		if cooldown.SetAt, err = time.Parse(reviewModelCooldownLayout, setAt); err != nil {
			return nil, err
		}
		out[cooldown.Model] = cooldown
	}
	return out, rows.Err()
}
