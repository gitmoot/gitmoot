package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// reviewDeferralLayout is fixed-width, so stored instants compare as text.
const reviewDeferralLayout = "2006-01-02T15:04:05.000000000Z"

// Review deferral filing states (#3085).
const (
	ReviewDeferralPending   = "pending"
	ReviewDeferralFiled     = "filed"
	ReviewDeferralLocalOnly = "local_only"
)

// ReviewDeferralFiling is a review-round deferral whose follow-up issue is
// still owed: the issue request as the review round built it, and how its
// filing has gone since.
type ReviewDeferralFiling struct {
	UID           string
	Repo          string
	JobID         string
	PullRequest   int
	Title         string
	Body          string
	Labels        []string
	RequireLabels bool
	State         string
	IssueURL      string
	Attempts      int
	LastError     string
	NextAttemptAt time.Time
	CreatedAt     time.Time
}

const reviewDeferralColumns = `uid, repo, job_id, pull_request, title, body, labels, require_labels, state, issue_url, attempts, last_error, next_attempt_at, created_at`

// RecordReviewDeferralFiling stores a pending filing whose first attempt
// failed with lastError; the next is due at next. A uid already recorded keeps
// its row, so a retried review round does not reset a filing in progress.
func (s *Store) RecordReviewDeferralFiling(ctx context.Context, filing ReviewDeferralFiling, lastError string, now, next time.Time) error {
	labels, err := json.Marshal(filing.Labels)
	if err != nil {
		return err
	}
	require := 0
	if filing.RequireLabels {
		require = 1
	}
	writeCtx, cancel := s.durableWriteContext(ctx, 1)
	defer cancel()
	stamp := now.UTC().Format(reviewDeferralLayout)
	_, err = s.db.ExecContext(writeCtx, `
INSERT INTO review_deferral_filings
	(uid, repo, job_id, pull_request, title, body, labels, require_labels, state, attempts, last_error, next_attempt_at, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
ON CONFLICT(uid) DO NOTHING`,
		strings.TrimSpace(filing.UID), strings.TrimSpace(filing.Repo), strings.TrimSpace(filing.JobID), filing.PullRequest,
		filing.Title, filing.Body, string(labels), require, ReviewDeferralPending,
		lastError, next.UTC().Format(reviewDeferralLayout), stamp, stamp)
	return err
}

// DueReviewDeferralFilings returns up to limit pending filings whose next
// attempt is due at now, oldest due first. A non-empty repo limits them to
// that repository (case-insensitively), before the limit applies, so a
// single-repository daemon never files another repository's issues.
func (s *Store) DueReviewDeferralFilings(ctx context.Context, repo string, now time.Time, limit int) ([]ReviewDeferralFiling, error) {
	repo = strings.TrimSpace(repo)
	rows, err := s.db.QueryContext(ctx, `SELECT `+reviewDeferralColumns+`
FROM review_deferral_filings
WHERE state = ? AND next_attempt_at <= ? AND (? = '' OR lower(repo) = lower(?))
ORDER BY next_attempt_at, uid
LIMIT ?`, ReviewDeferralPending, now.UTC().Format(reviewDeferralLayout), repo, repo, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewDeferralFiling
	for rows.Next() {
		filing, err := scanReviewDeferralFiling(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, filing)
	}
	return out, rows.Err()
}

// SettleReviewDeferralFiling records one later attempt of a pending row:
// state filed with the issue URL, local_only, or pending again until next.
// A row that is no longer pending is left alone.
func (s *Store) SettleReviewDeferralFiling(ctx context.Context, uid, state, issueURL, lastError string, now, next time.Time) error {
	writeCtx, cancel := s.durableWriteContext(ctx, 1)
	defer cancel()
	_, err := s.db.ExecContext(writeCtx, `
UPDATE review_deferral_filings
SET state = ?, issue_url = ?, last_error = ?, attempts = attempts + 1, next_attempt_at = ?, updated_at = ?
WHERE uid = ? AND state = ?`,
		state, strings.TrimSpace(issueURL), lastError, next.UTC().Format(reviewDeferralLayout), now.UTC().Format(reviewDeferralLayout),
		strings.TrimSpace(uid), ReviewDeferralPending)
	return err
}

// RotateReviewDeferralFiling moves a pending row's next attempt to now
// without charging an attempt: a sweep that ran out of time on it puts it
// behind the rows already due, so one slow repository cannot hold the head
// of the queue on every sweep. The write outlives ctx's end, which is when
// it is called.
func (s *Store) RotateReviewDeferralFiling(ctx context.Context, uid string, now time.Time) error {
	writeCtx, cancel := s.durableWriteContext(ctx, 1)
	defer cancel()
	stamp := now.UTC().Format(reviewDeferralLayout)
	_, err := s.db.ExecContext(writeCtx, `
UPDATE review_deferral_filings SET next_attempt_at = ?, updated_at = ? WHERE uid = ? AND state = ?`,
		stamp, stamp, strings.TrimSpace(uid), ReviewDeferralPending)
	return err
}

// ReviewDeferralFilingByUID returns the filing recorded under uid.
func (s *Store) ReviewDeferralFilingByUID(ctx context.Context, uid string) (ReviewDeferralFiling, bool, error) {
	filing, err := scanReviewDeferralFiling(s.db.QueryRowContext(ctx,
		`SELECT `+reviewDeferralColumns+` FROM review_deferral_filings WHERE uid = ?`, strings.TrimSpace(uid)))
	if errors.Is(err, sql.ErrNoRows) {
		return ReviewDeferralFiling{}, false, nil
	}
	if err != nil {
		return ReviewDeferralFiling{}, false, err
	}
	return filing, true, nil
}

func scanReviewDeferralFiling(row interface{ Scan(...any) error }) (ReviewDeferralFiling, error) {
	var filing ReviewDeferralFiling
	var labels, next, created string
	var require int
	if err := row.Scan(&filing.UID, &filing.Repo, &filing.JobID, &filing.PullRequest, &filing.Title, &filing.Body,
		&labels, &require, &filing.State, &filing.IssueURL, &filing.Attempts, &filing.LastError, &next, &created); err != nil {
		return ReviewDeferralFiling{}, err
	}
	if err := json.Unmarshal([]byte(labels), &filing.Labels); err != nil {
		return ReviewDeferralFiling{}, err
	}
	filing.RequireLabels = require != 0
	var err error
	if filing.NextAttemptAt, err = time.Parse(reviewDeferralLayout, next); err != nil {
		return ReviewDeferralFiling{}, err
	}
	if filing.CreatedAt, err = time.Parse(reviewDeferralLayout, created); err != nil {
		return ReviewDeferralFiling{}, err
	}
	return filing, nil
}
