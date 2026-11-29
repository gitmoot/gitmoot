package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const (
	CleanupObligationPending     = "pending"
	CleanupObligationRetryable   = "retryable"
	CleanupObligationRemoved     = "removed"
	CleanupObligationQuarantined = "quarantined"
)

type CleanupObligation struct {
	ResourceID          string                  `json:"resource_id"`
	ResourceKind        string                  `json:"resource_kind"`
	OwnerJobID          string                  `json:"owner_job_id"`
	ExpectedPath        string                  `json:"expected_path"`
	State               string                  `json:"state"`
	Reason              CleanupObligationReason `json:"reason"`
	LifecycleGeneration int64                   `json:"lifecycle_generation"`
	TerminalAt          string                  `json:"terminal_at"`
	AttemptCount        int                     `json:"attempt_count"`
	NextAttemptAt       string                  `json:"next_attempt_at"`
	LastError           string                  `json:"last_error"`
	CreatedAt           string                  `json:"created_at"`
	UpdatedAt           string                  `json:"updated_at"`
	// PreservationBackoffUntil is set only when the pre-cleanup evidence
	// capture failed non-blockingly (#2761): until then the collector is not
	// re-run, however often advancement replays cleanup. A new lifecycle
	// generation clears it.
	PreservationBackoffUntil string `json:"preservation_backoff_until"`
}

type CleanupObligationReason string

const (
	CleanupReasonPending               CleanupObligationReason = "pending"
	CleanupReasonRemoved               CleanupObligationReason = "removed"
	CleanupReasonOperatorReopened      CleanupObligationReason = "operator_reopened"
	CleanupReasonTerminalDeferred      CleanupObligationReason = "terminal_cleanup_deferred"
	CleanupReasonContextInterrupted    CleanupObligationReason = "context_interrupted"
	CleanupReasonJobLookup             CleanupObligationReason = "job_lookup"
	CleanupReasonRunnerResolution      CleanupObligationReason = "runner_resolution"
	CleanupReasonCheckoutLock          CleanupObligationReason = "checkout_lock"
	CleanupReasonIdentityOrContainment CleanupObligationReason = "identity_or_containment"
	// CleanupReasonUnpublishedCommits retains a disposable clone whose object
	// database still holds commits no trusted remote ref contains: deleting it
	// would be the only copy's last moment. Squash-merged branches land here, so
	// the reason is durable and operator-visible rather than a silent no-op.
	CleanupReasonUnpublishedCommits CleanupObligationReason = "unpublished_commits"
	CleanupReasonUnknown            CleanupObligationReason = "unknown"
)

func ClassifyCleanupObligationFailure(phase string, err error) CleanupObligationReason {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return CleanupReasonContextInterrupted
	}
	switch strings.TrimSpace(phase) {
	case "get_job":
		return CleanupReasonJobLookup
	case "runner":
		return CleanupReasonRunnerResolution
	case "lock":
		return CleanupReasonCheckoutLock
	case "identity":
		return CleanupReasonIdentityOrContainment
	default:
		return CleanupReasonUnknown
	}
}

func CleanupObligationResourceID(ownerJobID, expectedPath string) string {
	identity := strings.TrimSpace(ownerJobID) + "\x00" + filepath.Clean(strings.TrimSpace(expectedPath))
	sum := sha256.Sum256([]byte(identity))
	return "delegation-worktree:" + hex.EncodeToString(sum[:])
}

func cleanupObligationTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

func (s *Store) EnsureCleanupObligation(ctx context.Context, ownerJobID, expectedPath string, now time.Time) (CleanupObligation, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return CleanupObligation{}, fenceErr
	}
	defer releaseLifecycle()
	ownerJobID = strings.TrimSpace(ownerJobID)
	expectedPath = filepath.Clean(strings.TrimSpace(expectedPath))
	if ownerJobID == "" || expectedPath == "." || expectedPath == "" {
		return CleanupObligation{}, fmt.Errorf("cleanup obligation requires owner job and expected path")
	}
	resourceID := CleanupObligationResourceID(ownerJobID, expectedPath)
	stamp := cleanupObligationTime(now)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO cleanup_obligations (
			resource_id, resource_kind, owner_job_id, expected_path, state,
			reason, attempt_count, next_attempt_at, created_at, updated_at, lifecycle_generation, terminal_at
		) VALUES (?, 'delegation_worktree', ?, ?, 'pending', 'pending', 0, ?, ?, ?,
			COALESCE((SELECT lifecycle_generation FROM jobs WHERE id=?), 0),
			COALESCE((SELECT updated_at FROM jobs WHERE id=? AND state IN ('succeeded', 'failed', 'cancelled')), ''))
		ON CONFLICT(resource_id) DO UPDATE SET
			owner_job_id=excluded.owner_job_id,
			expected_path=excluded.expected_path,
			state=CASE WHEN cleanup_obligations.lifecycle_generation <> excluded.lifecycle_generation THEN 'pending' ELSE cleanup_obligations.state END,
			reason=CASE WHEN cleanup_obligations.lifecycle_generation <> excluded.lifecycle_generation THEN 'pending' ELSE cleanup_obligations.reason END,
			attempt_count=CASE WHEN cleanup_obligations.lifecycle_generation <> excluded.lifecycle_generation THEN 0 ELSE cleanup_obligations.attempt_count END,
			next_attempt_at=CASE WHEN cleanup_obligations.lifecycle_generation <> excluded.lifecycle_generation THEN excluded.next_attempt_at ELSE cleanup_obligations.next_attempt_at END,
			last_error=CASE WHEN cleanup_obligations.lifecycle_generation <> excluded.lifecycle_generation THEN '' ELSE cleanup_obligations.last_error END,
			preservation_backoff_until=CASE WHEN cleanup_obligations.lifecycle_generation <> excluded.lifecycle_generation THEN '' ELSE cleanup_obligations.preservation_backoff_until END,
			terminal_at=CASE WHEN cleanup_obligations.lifecycle_generation <> excluded.lifecycle_generation OR cleanup_obligations.terminal_at='' THEN excluded.terminal_at ELSE cleanup_obligations.terminal_at END,
			lifecycle_generation=excluded.lifecycle_generation,
			updated_at=excluded.updated_at
		WHERE cleanup_obligations.state IN ('pending', 'retryable')
			OR cleanup_obligations.lifecycle_generation <> excluded.lifecycle_generation`,
		resourceID, ownerJobID, expectedPath, stamp, stamp, stamp, ownerJobID, ownerJobID)
	if err != nil {
		return CleanupObligation{}, err
	}
	return s.GetCleanupObligation(ctx, resourceID)

}

func (s *Store) RecordCleanupObligationFailure(ctx context.Context, ownerJobID, expectedPath string, reason CleanupObligationReason, cause error, now time.Time, nextAttempt time.Time, budget int) (CleanupObligation, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return CleanupObligation{}, fenceErr
	}
	defer releaseLifecycle()
	if budget <= 0 {
		return CleanupObligation{}, fmt.Errorf("cleanup retry budget must be positive")
	}
	obligation, err := s.EnsureCleanupObligation(ctx, ownerJobID, expectedPath, now)
	if err != nil {
		return CleanupObligation{}, err
	}
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	stamp := cleanupObligationTime(now)
	next := cleanupObligationTime(nextAttempt)
	_, err = s.db.ExecContext(ctx, `
		UPDATE cleanup_obligations
		SET attempt_count=attempt_count+1,
			state=CASE WHEN attempt_count+1 >= ? THEN 'quarantined' ELSE 'retryable' END,
			reason=?, next_attempt_at=?, last_error=?, updated_at=?
		WHERE resource_id=? AND state IN ('pending', 'retryable')`,
		budget, strings.TrimSpace(string(reason)), next, message, stamp, obligation.ResourceID)
	if err != nil {
		return CleanupObligation{}, err
	}
	return s.GetCleanupObligation(ctx, obligation.ResourceID)

}

// DeferCleanupObligation reschedules an obligation. The GENERIC terminal
// deferral never overwrites a specific diagnosis: the daemon stamps it after
// every pass that did not finish, so letting it win would erase the one field
// that explains WHY a path is still there (unpublished_commits, for example) and
// would make any "announce on the transition" caller re-announce every pass. A
// specific reason always wins, including over another specific reason.
func (s *Store) DeferCleanupObligation(ctx context.Context, ownerJobID, expectedPath string, reason CleanupObligationReason, now, nextAttempt time.Time) (CleanupObligation, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return CleanupObligation{}, fenceErr
	}
	defer releaseLifecycle()
	obligation, err := s.EnsureCleanupObligation(ctx, ownerJobID, expectedPath, now)
	if err != nil {
		return CleanupObligation{}, err
	}
	trimmed := strings.TrimSpace(string(reason))
	_, err = s.db.ExecContext(ctx, `
		UPDATE cleanup_obligations
		SET state='retryable',
			reason=CASE
				WHEN ? = 'terminal_cleanup_deferred'
					AND reason NOT IN ('pending', 'terminal_cleanup_deferred', 'removed', 'operator_reopened')
				THEN reason
				ELSE ?
			END,
			next_attempt_at=?, updated_at=?
		WHERE resource_id=? AND state IN ('pending', 'retryable')`,
		trimmed, trimmed, cleanupObligationTime(nextAttempt), cleanupObligationTime(now), obligation.ResourceID)
	if err != nil {
		return CleanupObligation{}, err
	}
	return s.GetCleanupObligation(ctx, obligation.ResourceID)

}

// DeferCleanupObligationForPreservation reschedules an obligation after a
// non-blocking evidence-capture failure and records nextAttempt as the capture
// back-off, so replays before then skip the collector (#2761). No other writer
// sets the back-off, so another deferral reason never suppresses a first
// capture, and a hard preservation failure is never mistaken for one.
//
// generation is the lifecycle generation whose evidence failed. It is one
// statement conditional on that generation being BOTH the obligation's and the
// owning job's current one: when a retry moved the job on, nothing is written
// and the new generation runs its own capture, even before
// EnsureCleanupObligation has refreshed the row (otherwise the stale deadline
// would be carried into the new generation by the next plain deferral).
// It reports whether the row was updated.
func (s *Store) DeferCleanupObligationForPreservation(ctx context.Context, ownerJobID, expectedPath string, generation int64, reason CleanupObligationReason, now, nextAttempt time.Time) (bool, error) {
	next := cleanupObligationTime(nextAttempt)
	result, err := s.db.ExecContext(ctx, `
		UPDATE cleanup_obligations
		SET state='retryable', reason=?, next_attempt_at=?, preservation_backoff_until=?, updated_at=?
		WHERE resource_id=? AND lifecycle_generation=? AND state IN ('pending', 'retryable')
			AND lifecycle_generation = (SELECT lifecycle_generation FROM jobs WHERE id=?)`,
		strings.TrimSpace(string(reason)), next, next, cleanupObligationTime(now),
		CleanupObligationResourceID(ownerJobID, expectedPath), generation, ownerJobID)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

func (s *Store) MarkCleanupObligationRemoved(ctx context.Context, ownerJobID, expectedPath string, now time.Time) (CleanupObligation, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return CleanupObligation{}, fenceErr
	}
	defer releaseLifecycle()
	obligation, err := s.EnsureCleanupObligation(ctx, ownerJobID, expectedPath, now)
	if err != nil {
		return CleanupObligation{}, err
	}
	stamp := cleanupObligationTime(now)
	_, err = s.db.ExecContext(ctx, `
		UPDATE cleanup_obligations
		SET state='removed', reason='removed', next_attempt_at=?, last_error='', updated_at=?
		WHERE resource_id=? AND state <> 'quarantined'`, stamp, stamp, obligation.ResourceID)
	if err != nil {
		return CleanupObligation{}, err
	}
	return s.GetCleanupObligation(ctx, obligation.ResourceID)

}

func (s *Store) GetCleanupObligation(ctx context.Context, resourceID string) (CleanupObligation, error) {
	var obligation CleanupObligation
	err := s.db.QueryRowContext(ctx, `
		SELECT resource_id, resource_kind, owner_job_id, expected_path, state,
		       reason, attempt_count, next_attempt_at, last_error, created_at, updated_at, lifecycle_generation, terminal_at,
		       preservation_backoff_until
		FROM cleanup_obligations WHERE resource_id=?`, strings.TrimSpace(resourceID)).Scan(
		&obligation.ResourceID, &obligation.ResourceKind, &obligation.OwnerJobID,
		&obligation.ExpectedPath, &obligation.State, &obligation.Reason,
		&obligation.AttemptCount, &obligation.NextAttemptAt, &obligation.LastError,
		&obligation.CreatedAt, &obligation.UpdatedAt, &obligation.LifecycleGeneration, &obligation.TerminalAt,
		&obligation.PreservationBackoffUntil)
	return obligation, err
}

func (s *Store) ListCleanupObligations(ctx context.Context, state string) ([]CleanupObligation, error) {
	query := `SELECT resource_id, resource_kind, owner_job_id, expected_path, state,
	                 reason, attempt_count, next_attempt_at, last_error, created_at, updated_at, lifecycle_generation, terminal_at,
	                 preservation_backoff_until
	          FROM cleanup_obligations`
	args := []any{}
	if state = strings.TrimSpace(state); state != "" {
		query += ` WHERE state=?`
		args = append(args, state)
	}
	query += ` ORDER BY owner_job_id, expected_path`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var obligations []CleanupObligation
	for rows.Next() {
		var obligation CleanupObligation
		if err := rows.Scan(&obligation.ResourceID, &obligation.ResourceKind, &obligation.OwnerJobID,
			&obligation.ExpectedPath, &obligation.State, &obligation.Reason,
			&obligation.AttemptCount, &obligation.NextAttemptAt, &obligation.LastError,
			&obligation.CreatedAt, &obligation.UpdatedAt, &obligation.LifecycleGeneration, &obligation.TerminalAt,
			&obligation.PreservationBackoffUntil); err != nil {
			return nil, err
		}
		obligations = append(obligations, obligation)
	}
	return obligations, rows.Err()
}

func (s *Store) ReopenCleanupObligation(ctx context.Context, resourceID string, now time.Time) (CleanupObligation, error) {
	ctx, releaseLifecycle, fenceErr := s.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return CleanupObligation{}, fenceErr
	}
	defer releaseLifecycle()
	stamp := cleanupObligationTime(now)
	result, err := s.db.ExecContext(ctx, `
		UPDATE cleanup_obligations
		SET state='pending', reason='operator_reopened', attempt_count=0,
			next_attempt_at=?, last_error='', updated_at=?
		WHERE resource_id=? AND state='quarantined'`, stamp, stamp, strings.TrimSpace(resourceID))
	if err != nil {
		return CleanupObligation{}, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return CleanupObligation{}, err
	}
	if changed == 0 {
		return CleanupObligation{}, sql.ErrNoRows
	}
	return s.GetCleanupObligation(ctx, resourceID)

}

func (s *Store) CountQuarantinedCleanupObligations(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM cleanup_obligations WHERE state='quarantined'`).Scan(&count)
	return count, err
}
