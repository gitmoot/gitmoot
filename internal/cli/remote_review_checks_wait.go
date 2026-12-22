package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// errChecksGateDeferred is a scheduler delivery that left its review waiting
// for its checks (waitForChecksGate). It is a lane reselect, so the pool reap
// restores any isolation worktree, but its route did not move: it never
// counts toward reviewLaneReselectLimit, whose cooldown is for a route that
// keeps moving.
var errChecksGateDeferred = fmt.Errorf("%w: the review waits for its checks", errReviewLaneReselect)

// countsAsLaneReselect reports whether a delivery that ended with err counts
// toward its review's reviewLaneReselectLimit: a lane reselect, unless the
// review only waits for its checks.
func countsAsLaneReselect(err error) bool {
	return errors.Is(err, errReviewLaneReselect) && !errors.Is(err, errChecksGateDeferred)
}

// errChecksGateUnrecorded is a scheduler delivery whose checks wait could not
// be written. It returns to lane selection like any lane reselect, so the
// pool restores an isolation worktree the queued row still references, but
// unlike one it is an error the pass reports.
var errChecksGateUnrecorded = fmt.Errorf("%w: its checks wait could not be recorded", errReviewLaneReselect)

// laneReturnReported reports whether a delivery that ended with err is an
// error the pool pass reports: anything but a busy runtime session or a
// quiet lane return.
func laneReturnReported(err error) bool {
	return err != nil && !errors.Is(err, errRuntimeSessionBusy) && (!errors.Is(err, errReviewLaneReselect) || errors.Is(err, errChecksGateUnrecorded))
}

// checksGateWaits keeps checks-routed reviews whose CI is still pending, or
// whose head or checks GitHub could not report, out of selection until
// diskGuardCIPendingRetryInterval passes (#3048): either can still resolve,
// and a review is usually requested moments after its push.
//
// The wait lives in this daemon's memory and is never written to the job. It
// belongs to the route admission refused, so it ends by itself when anything
// that decided the refusal changes: a new lifecycle generation, a payload
// whose route differs (a dispatch scan moved it back to local, to another
// provider or template, or changed its upload policy or head), a repository
// that now sets checks_remote_gates = "skip", or a route fixed at dispatch
// whose provider the configuration no longer names, which the next delivery
// refuses. Nothing has to find and clear it, so no later write can leave a
// stale wait behind. A restart forgets every wait, and each review then reads
// its CI once more.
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

// prune forgets the waits expired at now and reports whether one of jobs
// still holds a wait, so a pass with none reads no configuration. A set with
// no waits answers without looking at jobs. It is the pass's one expiry
// sweep: filter checks only the waits of the jobs it is given.
func (s *checksGateWaits) prune(jobs []db.Job, now time.Time) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.waits) == 0 {
		return false
	}
	for id, wait := range s.waits {
		if !now.Before(wait.until) {
			delete(s.waits, id)
		}
	}
	if len(s.waits) == 0 {
		return false
	}
	for _, job := range jobs {
		if _, ok := s.waits[job.ID]; ok {
			return true
		}
	}
	return false
}

// filter drops the jobs still waiting and forgets the wait of each listed job
// that no longer applies, an expired one included. obsolete reports whether a
// payload's wait no longer applies under the current configuration; it is
// called only for a job whose wait is otherwise still live, and must not
// block: it runs under the set's lock.
func (s *checksGateWaits) filter(jobs []db.Job, now time.Time, obsolete func(workflow.JobPayload) bool) []db.Job {
	if s == nil {
		return jobs
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.waits) == 0 {
		return jobs
	}
	kept := make([]db.Job, 0, len(jobs))
	for _, job := range jobs {
		wait, ok := s.waits[job.ID]
		if ok && now.Before(wait.until) && s.waiting(job, wait, obsolete) {
			continue
		}
		if ok {
			delete(s.waits, job.ID)
		}
		kept = append(kept, job)
	}
	return kept
}

func (s *checksGateWaits) waiting(job db.Job, wait checksGateWait, obsolete func(workflow.JobPayload) bool) bool {
	if job.LifecycleGeneration != wait.generation {
		return false
	}
	payload, err := daemonJobPayload(job)
	if err != nil || !checksHoldEligible(payload) || !sameChecksHoldRoute(wait.route, payload) {
		return false
	}
	return !obsolete(payload)
}

// checksGateWaitObsolete reports whether reviewConfig ends the checks wait
// of payload's review: its repository now skips the gates, its route no
// longer resolves, or its enabled route no longer matches the route the
// review carries. The next delivery then rewrites a route fixed at dispatch
// to the current one, or refuses it (reviewChecksRoutedPayload), so the wait
// must not delay either; a review on the current route matches again after
// that one delivery.
func checksGateWaitObsolete(reviewConfig config.ReviewConfig, payload workflow.JobPayload) bool {
	if reviewChecksGatesSkipped(reviewConfig, payload) {
		return true
	}
	route, enabled, err := reviewChecksRouteFrom(reviewConfig, strings.TrimSpace(payload.Repo))
	return err != nil || (enabled && !route.routed(payload))
}

// reviewConfigSnapshot is one dispatch pass's review configuration: read at
// most once, and only when something in the pass needs it, so the scan's
// routing and the checks-wait filter judge the pass by one reading (#3145).
// A nil snapshot reads its own.
type reviewConfigSnapshot struct {
	paths     config.Paths
	config    config.ReviewConfig
	remote    config.RemoteExecConfig
	remoteErr error
	err       error
	loaded    bool
	// otherFile and other memoise one reading of a config file other than
	// paths.ConfigFile: the disk guard resolves its paths from the store's
	// home, which can differ from configPaths in tests (see at).
	otherFile string
	other     *config.ReviewConfig
}

// at returns the review configuration in paths.ConfigFile, reading each file
// at most once per snapshot. Before, the dispatch guards re-read and re-parsed
// the whole config for every queued review, several times per pass: 12.5 GB of
// allocation in 46 minutes on the live daemon (#3073).
// It reuses the pass's own reading when that came from the same file, and
// never resolves configPaths itself.
func (s *reviewConfigSnapshot) at(paths config.Paths) config.ReviewConfig {
	if s == nil {
		reviewConfig, _ := config.LoadReviewConfig(paths)
		return reviewConfig
	}
	if s.loaded && s.err == nil && s.paths.ConfigFile == paths.ConfigFile {
		return s.config
	}
	if s.other == nil || s.otherFile != paths.ConfigFile {
		reviewConfig, _ := config.LoadReviewConfig(paths)
		s.otherFile, s.other = paths.ConfigFile, &reviewConfig
	}
	return *s.other
}

// load returns the snapshot, reading it on first use. err is a failure to
// resolve the config paths; a file that does not parse yields what the
// loader kept, as every reader of this configuration has used it.
func (s *reviewConfigSnapshot) load(worker jobWorker) (config.Paths, config.ReviewConfig, error) {
	if s == nil {
		return (&reviewConfigSnapshot{}).load(worker)
	}
	if !s.loaded {
		s.loaded = true
		if s.paths, s.err = worker.configPaths(); s.err == nil {
			s.config, _ = config.LoadReviewConfig(s.paths)
			s.remote, s.remoteErr = config.LoadRemoteExecConfig(s.paths)
		}
	}
	return s.paths, s.config, s.err
}

// remoteExec returns the snapshot's [remote_exec] reading, loading the
// snapshot on first use, so routing validates runtimes against the same
// reading as the review configuration.
func (s *reviewConfigSnapshot) remoteExec(worker jobWorker) (config.RemoteExecConfig, error) {
	if s == nil {
		return (&reviewConfigSnapshot{}).remoteExec(worker)
	}
	if _, _, err := s.load(worker); err != nil {
		return config.RemoteExecConfig{}, err
	}
	return s.remote, s.remoteErr
}

// filterChecksGateWaits applies the worker's checks waits to jobs. The review
// configuration comes from snapshot, outside the set's lock, and only when
// one of jobs holds a wait.
func (w jobWorker) filterChecksGateWaits(jobs []db.Job, snapshot *reviewConfigSnapshot) []db.Job {
	now := time.Now()
	if !w.checksGateWaits.prune(jobs, now) {
		return jobs
	}
	_, reviewConfig, err := snapshot.load(w)
	return w.checksGateWaits.filter(jobs, now, func(payload workflow.JobPayload) bool {
		return err == nil && checksGateWaitObsolete(reviewConfig, payload)
	})
}

// waitForChecksGate settles a checks-routed review refused because its CI is
// pending, red or unreadable: it stays queued, unchanged, and this daemon leaves it
// out of selection until the retry time. The wait and its event are fenced on
// the payload admission evaluated: a scan that moved the review meanwhile
// records neither, and the delivery goes back to selection. A scheduler
// delivery returns errChecksGateDeferred so the pool restores any isolation
// worktree; a foreground delivery has nothing to restore and the daemon's
// next pass reads the CI again. An event that could not be written records
// no wait: a scheduler delivery still returns to selection, so its isolation
// is restored, with the write error kept visible (errChecksGateUnrecorded).
//
// until is when the review's wait ends (checks_wait_max): the retry is never
// later, so a review still not green then fails on time.
func (w jobWorker) waitForChecksGate(ctx context.Context, job db.Job, evaluated workflow.JobPayload, kind, detail string, until time.Time) error {
	retryAt := reviewChecksWaitRetryAt(time.Now().UTC(), until)
	recorded, err := w.Store.RecordQueuedJobEventIfPayloadUnchanged(ctx, job.ID, job.Payload, job.LifecycleGeneration, db.JobEvent{JobID: job.ID, Kind: kind,
		Message: "this review waits and retries at " + retryAt.Format(time.RFC3339) + " (it fails if its checks are not green by " + until.UTC().Format(time.RFC3339) + "): " + detail})
	if err != nil {
		if schedulerLaneAdmitted(ctx) {
			return fmt.Errorf("%w: job %s: %w", errChecksGateUnrecorded, job.ID, err)
		}
		return err
	}
	if !recorded {
		return returnStaleRemoteReviewDelivery(ctx, job)
	}
	w.checksGateWaits.hold(job.ID, job.LifecycleGeneration, evaluated, retryAt)
	if schedulerLaneAdmitted(ctx) {
		return fmt.Errorf("%w: job %s", errChecksGateDeferred, job.ID)
	}
	return nil
}
