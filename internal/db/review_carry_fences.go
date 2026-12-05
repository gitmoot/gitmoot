package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ReviewCarryFence is held by the merge gate while it merges a head on a
// review verdict carried from an earlier head (#2853). It serializes that
// merge with review admission at the same head: the gate writes the fence and
// then reads the head's review claims, and a review request writes its claim
// and then reads the fence. SQLite orders the two writes, so at least one side
// sees the other: either the gate finds the claim and does not merge on the
// carry, or the request finds the fence and does not dispatch.
type ReviewCarryFence struct {
	// SubjectKey is the exact head's ReviewVerdictSubjectKey.
	SubjectKey string
	// Token identifies one holding, so only its holder releases it.
	Token string
	// Owner identifies the holding process, so a fence left by a dead gate is
	// a liveness question, as for a review claim.
	Owner     ReviewRequestOwner
	CreatedAt string
}

// TakeReviewCarryFence inserts the fence for subjectKey under token. It returns
// the row that holds the fence after the call and whether this caller won it.
func (s *Store) TakeReviewCarryFence(ctx context.Context, subjectKey, token string, owner ReviewRequestOwner) (ReviewCarryFence, bool, error) {
	result, err := s.db.ExecContext(ctx, `
INSERT INTO review_carry_fences(subject_key, token, owner_pid, owner_pid_start_time, owner_boot_id, created_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(subject_key) DO NOTHING`, subjectKey, token,
		owner.PID, strings.TrimSpace(owner.PIDStartTime), strings.TrimSpace(owner.BootID), time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return ReviewCarryFence{}, false, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return ReviewCarryFence{}, false, err
	}
	current, err := s.GetReviewCarryFence(ctx, subjectKey)
	if err != nil {
		return ReviewCarryFence{}, false, err
	}
	return current, inserted == 1 && current.Token == token, nil
}

// ReplaceReviewCarryFence moves a fence whose holder is gone to token. The
// compare-and-set on the old token means two gates that both observed the dead
// holder cannot both take it.
func (s *Store) ReplaceReviewCarryFence(ctx context.Context, subjectKey, fromToken, toToken string, owner ReviewRequestOwner) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
UPDATE review_carry_fences SET token = ?, owner_pid = ?, owner_pid_start_time = ?, owner_boot_id = ?, created_at = ?
WHERE subject_key = ? AND token = ?`, toToken,
		owner.PID, strings.TrimSpace(owner.PIDStartTime), strings.TrimSpace(owner.BootID), time.Now().UTC().Format(time.RFC3339Nano),
		subjectKey, fromToken)
	if err != nil {
		return false, err
	}
	updated, err := result.RowsAffected()
	return updated == 1, err
}

// ReleaseReviewCarryFence deletes the fence only while token still holds it.
func (s *Store) ReleaseReviewCarryFence(ctx context.Context, subjectKey, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM review_carry_fences WHERE subject_key = ? AND token = ?`, subjectKey, token)
	return err
}

// GetReviewCarryFence returns the fence for subjectKey, or sql.ErrNoRows.
func (s *Store) GetReviewCarryFence(ctx context.Context, subjectKey string) (ReviewCarryFence, error) {
	var fence ReviewCarryFence
	err := s.db.QueryRowContext(ctx, `
SELECT subject_key, token, owner_pid, owner_pid_start_time, owner_boot_id, created_at
FROM review_carry_fences WHERE subject_key = ?`, subjectKey).Scan(
		&fence.SubjectKey, &fence.Token, &fence.Owner.PID, &fence.Owner.PIDStartTime, &fence.Owner.BootID, &fence.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ReviewCarryFence{}, sql.ErrNoRows
	}
	return fence, err
}

// HasReviewRequestAtHead reports whether any review claim, of any purpose,
// exists for the exact head whose ReviewVerdictSubjectKey is verdictKey. A
// claim exists from before its review's job row does (dispatch takes seconds)
// and outlives it, so it answers "was a review of this head asked for" where
// the job rows cannot yet. The keys are verdictKey + "|" + purpose, so they
// are exactly the keys in [verdictKey+"|", verdictKey+"}"), '}' being the
// byte after '|': a primary-key range read.
func (s *Store) HasReviewRequestAtHead(ctx context.Context, verdictKey string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM review_requests WHERE subject_key >= ? AND subject_key < ?`, verdictKey+"|", verdictKey+"}").Scan(&count)
	return count > 0, err
}
