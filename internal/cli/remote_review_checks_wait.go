package cli

import (
	"context"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// checksGateWaits keeps checks-routed reviews whose CI is still pending, or
// whose head or checks GitHub could not report, out of selection until
// diskGuardCIPendingRetryInterval passes (#3048): either can still resolve,
// and a review is usually requested moments after its push.
//
// The wait lives in this daemon's memory and is never written to the job. It
// belongs to the route admission refused, so it ends by itself when anything
// that decided the refusal changes: a new lifecycle generation, a payload
// whose route differs (a dispatch scan moved it back to local, to another
// provider or template, or changed its upload policy or head), or a
// repository that now sets checks_remote_gates = "skip". Nothing has to find
// and clear it, so no later write can leave a stale wait behind. A restart
// forgets every wait, and each review then reads its CI once more.
type checksGateWaits struct {
	mu    sync.Mutex
	waits map[string]checksGateWait
}

type checksGateWait struct {
	generation int64
	route      workflow.JobPayload
	until      time.Time
}

func newChecksGateWaits() *checksGateWaits {
	return &checksGateWaits{waits: map[string]checksGateWait{}}
}

// hold records that job's review, on route, waits until until. A nil set
// records nothing: the review is selected again on the next pass.
func (s *checksGateWaits) hold(jobID string, generation int64, route workflow.JobPayload, until time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waits[jobID] = checksGateWait{generation: generation, route: route, until: until}
}

// filter drops the jobs still waiting and forgets every wait that no longer
// applies. skipped reports whether a payload's repository now skips the
// gates; it is called only for a job whose wait is otherwise still live.
func (s *checksGateWaits) filter(jobs []db.Job, now time.Time, skipped func(workflow.JobPayload) bool) []db.Job {
	if s == nil {
		return jobs
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.waits) == 0 {
		return jobs
	}
	for id, wait := range s.waits {
		if !now.Before(wait.until) {
			delete(s.waits, id)
		}
	}
	kept := make([]db.Job, 0, len(jobs))
	for _, job := range jobs {
		wait, ok := s.waits[job.ID]
		if ok && s.waiting(job, wait, skipped) {
			continue
		}
		if ok {
			delete(s.waits, job.ID)
		}
		kept = append(kept, job)
	}
	return kept
}

func (s *checksGateWaits) waiting(job db.Job, wait checksGateWait, skipped func(workflow.JobPayload) bool) bool {
	if job.LifecycleGeneration != wait.generation {
		return false
	}
	payload, err := daemonJobPayload(job)
	if err != nil || !checksHoldEligible(payload) || !sameChecksHoldRoute(wait.route, payload) {
		return false
	}
	return !skipped(payload)
}

// filterChecksGateWaits applies the worker's checks waits to jobs. The review
// configuration is read at most once per call, and only when a wait is live.
func (w jobWorker) filterChecksGateWaits(jobs []db.Job) []db.Job {
	var (
		loaded       bool
		reviewConfig config.ReviewConfig
	)
	return w.checksGateWaits.filter(jobs, time.Now(), func(payload workflow.JobPayload) bool {
		if !loaded {
			loaded = true
			paths, err := w.configPaths()
			if err != nil {
				return false
			}
			reviewConfig, _ = config.LoadReviewConfig(paths)
		}
		return reviewChecksGatesSkipped(reviewConfig, payload)
	})
}

// waitForChecksGate settles a checks-routed review refused because its CI is
// pending or unreadable: it stays queued, unchanged, and this daemon leaves it
// out of selection until the retry time. A scheduler delivery returns to
// selection so the pool restores any isolation worktree; a foreground delivery
// has nothing to restore and the daemon's next pass reads the CI again.
func (w jobWorker) waitForChecksGate(ctx context.Context, job db.Job, evaluated workflow.JobPayload, kind, detail string) error {
	retryAt := time.Now().UTC().Add(diskGuardCIPendingRetryInterval)
	w.checksGateWaits.hold(job.ID, job.LifecycleGeneration, evaluated, retryAt)
	if _, err := w.Store.ClaimJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: kind,
		Message: "this review waits and retries at " + retryAt.Format(time.RFC3339) + ": " + detail}); err != nil {
		return err
	}
	return returnStaleRemoteReviewDelivery(ctx, job)
}
