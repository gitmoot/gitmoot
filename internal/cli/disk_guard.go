package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	diskGuardRefusalEventKind  = "dispatch_refused_disk_guard"
	diskGuardLogRepeat         = 15 * time.Minute
	diskGuardRefusalLogKind    = "refusal"
	diskGuardEventErrorLogKind = "event_error"
)

type diskFilesystemUsage struct {
	TotalBytes uint64
	FreeBytes  uint64
}

type diskGuardEvaluation struct {
	Path        string
	Policy      config.DiskGuardPolicy
	Usage       diskFilesystemUsage
	FreePercent float64
	Err         error
}

func (e diskGuardEvaluation) allowsDispatch() bool {
	if !e.Policy.Enabled {
		return true
	}
	if e.Err != nil {
		return false
	}
	return e.Usage.FreeBytes >= e.Policy.MinFreeBytes &&
		e.FreePercent >= e.Policy.MinFreePercent
}

// reviewsBelowThreshold reports the review-only band (#2372): local dispatch
// is still allowed, but free space is below remote_reviews_below_bytes, so
// reviews should run remotely.
func (e diskGuardEvaluation) reviewsBelowThreshold() bool {
	return e.Policy.Enabled && e.Err == nil && e.Policy.RemoteReviews &&
		e.Policy.RemoteReviewsBelowBytes > 0 && e.Usage.FreeBytes < e.Policy.RemoteReviewsBelowBytes
}

func (e diskGuardEvaluation) detail() string {
	if !e.Policy.Enabled {
		return fmt.Sprintf("path=%s disabled", e.Path)
	}
	floors := fmt.Sprintf("min_free_bytes=%d min_free_percent=%.2f", e.Policy.MinFreeBytes, e.Policy.MinFreePercent)
	if e.Err != nil {
		return fmt.Sprintf("path=%s free_bytes=unknown free_percent=unknown %s error=%v", e.Path, floors, e.Err)
	}
	return fmt.Sprintf(
		"path=%s free_bytes=%d free_percent=%.2f total_bytes=%d %s",
		e.Path,
		e.Usage.FreeBytes,
		e.FreePercent,
		e.Usage.TotalBytes,
		floors,
	)
}

func (e diskGuardEvaluation) refusalReason() string {
	if e.Err != nil {
		return "measurement_unavailable"
	}
	return "below_configured_floor"
}

func (e diskGuardEvaluation) refusalFingerprint() string {
	return fmt.Sprintf(
		"path=%s reason=%s min_free_bytes=%d min_free_percent=%.2f",
		e.Path,
		e.refusalReason(),
		e.Policy.MinFreeBytes,
		e.Policy.MinFreePercent,
	)
}

var measureDiskGuardFilesystem = statfsDiskGuardFilesystem

func statfsDiskGuardFilesystem(path string) (diskFilesystemUsage, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return diskFilesystemUsage{}, fmt.Errorf("filesystem path is empty")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return diskFilesystemUsage{}, fmt.Errorf("resolve filesystem path %q: %w", path, err)
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(absolute, &stat); err != nil {
		return diskFilesystemUsage{}, fmt.Errorf("statfs %s: %w", absolute, err)
	}
	if stat.Bsize <= 0 {
		return diskFilesystemUsage{}, fmt.Errorf("statfs %s returned invalid block size %d", absolute, stat.Bsize)
	}
	blockSize := uint64(stat.Bsize)
	totalBlocks := uint64(stat.Blocks)
	freeBlocks := uint64(stat.Bavail)
	if totalBlocks == 0 {
		return diskFilesystemUsage{}, fmt.Errorf("statfs %s returned zero total blocks", absolute)
	}
	if freeBlocks > totalBlocks {
		return diskFilesystemUsage{}, fmt.Errorf("statfs %s returned available blocks greater than total blocks", absolute)
	}
	if totalBlocks > math.MaxUint64/blockSize || freeBlocks > math.MaxUint64/blockSize {
		return diskFilesystemUsage{}, fmt.Errorf("statfs %s byte count overflows uint64", absolute)
	}
	return diskFilesystemUsage{
		TotalBytes: totalBlocks * blockSize,
		FreeBytes:  freeBlocks * blockSize,
	}, nil
}

func evaluateConfiguredDiskGuard(paths config.Paths) diskGuardEvaluation {
	path := paths.Home
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	policy, err := config.LoadDiskGuardPolicy(paths)
	if err != nil {
		return diskGuardEvaluation{
			Path:   path,
			Policy: config.DefaultDiskGuardPolicy(),
			Err:    fmt.Errorf("load policy: %w", err),
		}
	}
	evaluation := diskGuardEvaluation{Path: path, Policy: policy}
	if !policy.Enabled {
		return evaluation
	}
	usage, err := measureDiskGuardFilesystem(path)
	if err != nil {
		evaluation.Err = err
		return evaluation
	}
	evaluation.Usage = usage
	evaluation.FreePercent = float64(usage.FreeBytes) / float64(usage.TotalBytes) * 100
	if math.IsNaN(evaluation.FreePercent) || math.IsInf(evaluation.FreePercent, 0) {
		evaluation.Err = fmt.Errorf("free-space percentage is not finite")
	}
	return evaluation
}

type diskGuardLogEntry struct {
	fingerprint string
	at          time.Time
}

var (
	diskGuardLogMu      sync.Mutex
	diskGuardLogEntries = map[string]diskGuardLogEntry{}
)

func diskGuardLogKey(kind, path string) string {
	return kind + "\x00" + path
}

func shouldLogDiskGuard(kind, path, fingerprint string, now time.Time) bool {
	diskGuardLogMu.Lock()
	defer diskGuardLogMu.Unlock()
	key := diskGuardLogKey(kind, path)
	previous, ok := diskGuardLogEntries[key]
	if ok && previous.fingerprint == fingerprint && now.Sub(previous.at) < diskGuardLogRepeat {
		return false
	}
	diskGuardLogEntries[key] = diskGuardLogEntry{fingerprint: fingerprint, at: now}
	return true
}

func shouldLogDiskGuardRefusal(path, fingerprint string, now time.Time) bool {
	return shouldLogDiskGuard(diskGuardRefusalLogKind, path, fingerprint, now)
}

func shouldLogDiskGuardEventError(path, fingerprint string, now time.Time) bool {
	return shouldLogDiskGuard(diskGuardEventErrorLogKind, path, fingerprint, now)
}

func clearDiskGuardRefusal(path string) {
	diskGuardLogMu.Lock()
	defer diskGuardLogMu.Unlock()
	delete(diskGuardLogEntries, diskGuardLogKey(diskGuardRefusalLogKind, path))
	delete(diskGuardLogEntries, diskGuardLogKey(diskGuardEventErrorLogKind, path))
}

func diskGuardPaths(worker jobWorker) (config.Paths, error) {
	if worker.Store == nil {
		return worker.configPaths()
	}
	storeHome := filepath.Dir(worker.Store.DatabasePath())
	if !worker.ConfigHomeExplicit && strings.TrimSpace(worker.ConfigHome) == "" {
		return config.Paths{
			Home:       storeHome,
			ConfigFile: filepath.Join(storeHome, config.ConfigName),
		}, nil
	}
	paths, err := worker.configPaths()
	if err != nil {
		return config.Paths{}, err
	}
	// The opened store is the authoritative resolved Gitmoot home. Measuring its
	// parent filesystem covers the database and the sibling worktree roots even
	// if a caller supplied a relative raw --home.
	paths.Home = storeHome
	return paths, nil
}

// diskGuardQueuedDispatch applies the source-host floor to every delivery,
// including E2B reviews that still write controller state. Above that floor,
// the warning band routes reviews before Janitor's fresh-space admission.
// Maintenance and reconciliation remain outside this new-work guard. jobs is
// one scheduling pass's queue, already scoped to its repo and session by
// listPendingQueuedJobs (#2735), so every job is the guard's to decide.
// snapshot is the pass's review configuration; nil reads its own.
func diskGuardQueuedDispatch(ctx context.Context, worker jobWorker, jobs []db.Job, snapshot *reviewConfigSnapshot) []db.Job {
	if len(jobs) == 0 {
		return jobs
	}
	paths, err := diskGuardPaths(worker)
	var evaluation diskGuardEvaluation
	if err != nil {
		evaluation = diskGuardEvaluation{
			Path:   strings.TrimSpace(worker.ConfigHome),
			Policy: config.DefaultDiskGuardPolicy(),
			Err:    fmt.Errorf("resolve Gitmoot home: %w", err),
		}
	} else {
		evaluation = evaluateConfiguredDiskGuard(paths)
	}
	if evaluation.allowsDispatch() {
		clearDiskGuardRefusal(evaluation.Path)
		if evaluation.reviewsBelowThreshold() {
			return diskGuardReviewBandDispatch(ctx, worker, jobs, evaluation, snapshot)
		}
		return jobs
	}

	detail := evaluation.detail()
	fingerprint := evaluation.refusalFingerprint()
	now := time.Now()
	if shouldLogDiskGuardRefusal(evaluation.Path, fingerprint, now) {
		writeLine(worker.Stdout, "DISK GUARD REFUSED JOB DISPATCH: %s", detail)
	}
	failedEventWrites := 0
	var firstEventWriteErr error
	for _, job := range jobs {
		if err := worker.Store.AddJobEventIfAbsent(ctx, db.JobEvent{
			JobID:   job.ID,
			Kind:    diskGuardRefusalEventKind,
			Message: detail,
		}); err != nil {
			failedEventWrites++
			if firstEventWriteErr == nil {
				firstEventWriteErr = err
			}
		}
	}
	if failedEventWrites > 0 && shouldLogDiskGuardEventError(evaluation.Path, fingerprint, now) {
		writeLine(
			worker.Stdout,
			"DISK GUARD event writes failed: failed=%d matching_jobs=%d path=%s reason=%s first_error=%v",
			failedEventWrites,
			len(jobs),
			evaluation.Path,
			evaluation.refusalReason(),
			firstEventWriteErr,
		)
	}
	return nil
}

const (
	diskGuardRoutedRemoteEventKind = "disk_guard_routed_remote"
	diskGuardRouteUndoneEventKind  = "disk_guard_route_undone"
	// diskGuardRouteTransientEventKind is an undo for a transient forge or
	// provider failure, which the review retries. It is no decline, so it
	// leaves a wait for checks running (#3236).
	diskGuardRouteTransientEventKind = "disk_guard_route_transient"
)

// diskGuardCIPendingRetryInterval is how long a disk-routed review whose
// remote run was refused only because current-head CI is still pending waits
// before the guard switches it to remote again. A fresh pull request is routed
// moments after its push, when CI has almost never finished.
var diskGuardCIPendingRetryInterval = 2 * time.Minute

// diskGuardTransientRetryDelays are the waits before each remote-route retry
// of a disk-routed review whose remote run did not start because the forge
// failed transiently (#3044): a GitHub 5xx, a dropped connection, a rate
// limit; or because a sandbox provider request got no response (#3249). The
// failure after the last one declines the review, so an outage that does not
// clear still ends in a decline rather than a review that retries forever.
//
// THE TRADE-OFF OF RETRYING A CREATE THAT GOT NO RESPONSE (#3249): the
// provider may have allocated the sandbox anyway. Its ledger attempt stays in
// a billing state and holds its cost reservation until the provider's TTL
// (1h) plus grace, and each retry is a new attempt, so one review can hold up
// to four reservations during an outage. That is bounded, and accepted:
// without the retry, the same outage failed every contained review for good.
var diskGuardTransientRetryDelays = []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute}

// forgeReadError marks an error as a GitHub read's own failure, so the disk
// guard may classify it by the GitHub client's text signatures (#3044): a
// rate limit whose reset the client could not probe stays untyped. Error and
// Unwrap are transparent.
type forgeReadError struct{ err error }

func (e forgeReadError) Error() string { return e.err.Error() }
func (e forgeReadError) Unwrap() error { return e.err }

// diskGuardTransientCause reports whether cause is a forge failure that a
// retry can fix: a GitHub read that failed transiently or on a rate limit,
// read either behind an admission refusal that could not read the pull
// request or its checks or behind a forgeReadError, or an error the GitHub
// client itself typed so. Text is matched only on a known GitHub read,
// because a sandbox provider's failure can quote an HTTP 5xx or 429 too, and
// that has its own E2B fallback (#3135). Anything else (a 4xx, a stale head,
// red CI, a provider refusal) declines at once, so a deterministic failure
// never provisions a sandbox every interval.
//
// A provider request that got no response at all (#3249) is retried too: a
// control-plane timeout during provisioning failed 13 reviews in one
// 15-minute AnySandbox outage on 2026-12-14, and under review containment
// each failed for good instead of retrying minutes later. The provider
// typed it (e2b.IsTransportFailure), so no text is matched.
func diskGuardTransientCause(cause error) bool {
	if e2b.IsTransportFailure(cause) {
		return true
	}
	var refusal *remoteReviewAdmissionRefusal
	if errors.As(cause, &refusal) {
		return refusal.forgeErr != nil && forgeReadRetryable(refusal.forgeErr)
	}
	var read forgeReadError
	if errors.As(cause, &read) {
		return forgeReadRetryable(read.err)
	}
	var limited *github.RateLimitError
	var secondary *github.SecondaryRateLimitError
	return github.AsTransient(cause) || errors.As(cause, &limited) || errors.As(cause, &secondary)
}

// forgeReadRetryable reports whether a GitHub read's own failure is an outage
// or a rate limit, typed or recognised by the GitHub client's signatures.
func forgeReadRetryable(err error) bool {
	return github.AsTransient(err) || github.IsRateLimit(err)
}

// diskGuardRemoteReviews picks, while the guard pauses local dispatch, the
// queued reviews that may run on the remote backend instead: reviews already
// set to remote, and reviews with no backend of their own that this pass
// switches to remote while the [remote_exec] cost cap has room. A switched
// review also requires green current-head CI at remote admission
// (PolicyRoutedReview, except a post-merge review of a merged pull request),
// and any refusal of its remote run puts it back to
// waiting locally (undoDiskGuardRoute) instead of failing it. An explicit local
// backend is respected, and a review is switched at most once - except that a
// refusal for still-pending CI only holds it until blocker_retry_at, after
// which a later pass switches it again.
func diskGuardRemoteReviews(ctx context.Context, worker jobWorker, jobs []db.Job, reason string, snapshot *reviewConfigSnapshot) []db.Job {
	// Cloud E2B, or the [review] remote_provider default (#3095), whose own
	// dollar cap then bounds the switch. The sandboxd provider is used only by
	// a job that opted in at request time or whose repository's
	// checks_provider names it (#2316); such a job carries exec_backend, or
	// gets it from routeReviewChecks when it runs, and is passed through
	// below without rerouting.
	backend, cfg, err := daemonJobExecBackendFor(worker, string(execbackend.Remote), true)
	if err != nil || backend != execbackend.Remote {
		return nil
	}
	cap := execBackendStoreCap(cfg.ExecBackendCost)
	// One review config snapshot per pass, so a concurrent edit cannot split
	// the default across the reviews this scan switches. Unreadable fields
	// keep E2B for their own scope only.
	_, reviewConfig, pathsErr := snapshot.load(worker)
	var allowed []db.Job
	for _, job := range jobs {
		if !strings.EqualFold(strings.TrimSpace(job.Type), "review") {
			continue
		}
		payload, err := daemonJobPayload(job)
		if err != nil {
			continue
		}
		if name, present := payload.ExecBackendOverride(); present {
			if selected, err := execbackend.Parse(name); err == nil && selected == execbackend.Remote {
				allowed = append(allowed, job)
			}
			continue
		}
		// A review its checks routing sends remote passes through. An invalid
		// routing counts as routed: run refuses it loudly instead of it
		// waiting as a local review.
		if pathsErr == nil {
			if _, enabled, routeErr := reviewChecksRouteFrom(reviewConfig, strings.TrimSpace(payload.Repo)); enabled || routeErr != nil {
				allowed = append(allowed, job)
				continue
			}
		}
		if payload.DiskGuardRouteDeclined || payload.PolicyRoutedReview || queuedJobBlockerHeld(job, time.Now().UTC()) {
			continue
		}
		if err := diskGuardRemoteRouteCheck(ctx, worker, job, payload); err != nil {
			diskGuardHoldReview(ctx, worker, job, payload, reason, err)
			continue
		}
		jobCap := cap
		provider, prefer := remoteReviewPayloadDefault(reviewConfig, payload)
		if provider != "" {
			view, err := cfg.ForProvider(provider)
			if err != nil {
				// A default naming an unconfigured provider keeps E2B, the
				// provider this switch used before the default existed.
				provider, prefer = "", ""
			} else {
				jobCap = execBackendStoreCap(view.ExecBackendCost)
			}
		}
		if !jobCap.Configured {
			diskGuardHoldReview(ctx, worker, job, payload, reason, errors.New(jobCap.DenyReason))
			continue
		}
		if jobCap.PerAttemptUSD > jobCap.MaxReservedUSD {
			diskGuardHoldReview(ctx, worker, job, payload, reason, fmt.Errorf("one run reserves $%.2f, more than its remote provider's whole limit of $%.2f (cost_max_reserved_usd)", jobCap.PerAttemptUSD, jobCap.MaxReservedUSD))
			continue
		}
		unrouted := payload
		payload.ExecBackend = string(execbackend.Remote)
		// It was queued with no backend, so no provider was named: the
		// remote default keeps choosing it once the backend is set.
		payload.ExecProvider, payload.ExecRouterPrefer, payload.ExecProviderDefaulted = provider, prefer, provider != ""
		payload.ExecProviderIntent = workflow.ExecProviderIntentOpen
		payload.PolicyRoutedReview = true
		payload.DiskGuardRouted = true
		payload.BlockerRetryAt = ""
		encoded, err := json.Marshal(payload)
		if err != nil {
			continue
		}
		routed, err := worker.Store.RouteQueuedJobRemote(ctx, job.ID, string(encoded), job.LifecycleGeneration, jobCap, db.JobEvent{
			JobID:   job.ID,
			Kind:    diskGuardRoutedRemoteEventKind,
			Message: "disk guard paused local dispatch, so this review runs on the remote backend: " + reason,
		})
		if err != nil {
			writeLine(worker.Stdout, "job %s: move to the remote backend: %v", job.ID, err)
			continue
		}
		if !routed {
			// The budget is full, or the job changed since the pass read it.
			// Only the first is a wait to report.
			if stored, err := worker.Store.GetJob(ctx, job.ID); err == nil && stored.State == job.State &&
				stored.LifecycleGeneration == job.LifecycleGeneration && stored.Payload == job.Payload {
				diskGuardAlert(ctx, worker, job, unrouted, diskGuardBudgetWaitEventKind,
					fmt.Sprintf("cannot run on this host now (%s) and waits for a free place in the remote provider's budget (its cost and concurrency limits). It moves by itself once there is room.", reason))
			}
			continue
		}
		diskGuardAlert(ctx, worker, job, payload, diskGuardRoutedAlertEventKind, diskGuardRoutedAlertText(provider, reason))
		job.Payload = string(encoded)
		allowed = append(allowed, job)
	}
	return allowed
}

// undoDiskGuardRoute is called by every path that would fail or block a job
// before delivery (finishQueuedJob, finishAdmittedReviewJob). For a review the
// disk guard switched to remote it instead puts the stored job back to waiting
// locally and marks it declined, so the opt-in never turns a review that would
// have waited into a failed one; if the cause is not about the remote run, the
// review meets it again locally. A refusal because current-head CI is pending
// or red is not a decline: CI can still turn green, so the review is held for
// diskGuardCIPendingRetryInterval and diskGuardRemoteReviews switches it again
// after that, until checks_wait_max is over. running is true once
// remote admission has claimed the job. It reports whether it took ownership
// of the job's outcome; when it did not, failWith is the cause the caller
// settles the job with: cause itself, or under review containment cause
// wrapped in a diskGuardContainedError naming why it fails instead of waiting
// (#3135), unless the review's head was replaced.
func (w jobWorker) undoDiskGuardRoute(ctx context.Context, job db.Job, state workflow.JobState, running bool, cause error) (undone bool, failWith error) {
	if state != workflow.JobFailed && state != workflow.JobBlocked {
		return false, cause
	}
	// The stored row, not the caller's snapshot: pre-delivery steps (a
	// native review's worktree allocation) persist fields the job must keep.
	latest, err := w.Store.GetJob(ctx, job.ID)
	if err != nil || latest.LifecycleGeneration != job.LifecycleGeneration {
		return false, cause
	}
	checksWaitUntil, checksWaitReason, cause := w.diskGuardChecksWait(ctx, latest, cause)
	payload, encoded, event, waitFor, ok := diskGuardUndoneRoute(latest, cause, checksWaitUntil, checksWaitReason)
	if !ok {
		return false, cause
	}
	if contained := w.diskGuardContainedCause(payload, cause); contained != nil {
		return false, contained
	}
	if running {
		// Requeueing starts a new lifecycle generation. This one may have
		// reserved a cloud attempt before its sandbox request failed, so the
		// generation that retries is granted its own (#3259).
		var grants []db.JobEvent
		if !payload.DiskGuardRouteDeclined {
			grants = append(grants, diskGuardRetryAttemptGrant(job.ID, job.LifecycleGeneration+1))
		}
		undone, err = w.Store.TransitionJobStatePayloadWithEventAtGeneration(ctx, job.ID, string(workflow.JobRunning),
			job.LifecycleGeneration, string(workflow.JobQueued), encoded, event, grants...)
	} else {
		undone, err = w.Store.RerouteQueuedJobPayload(ctx, job.ID, encoded, job.LifecycleGeneration, event)
	}
	if err != nil || !undone {
		return false, cause
	}
	w.reportDiskGuardRouteUndone(ctx, latest, payload, waitFor, cause)
	return true, nil
}

// diskGuardRetryAttemptGrantEventKind grants one lifecycle generation its cloud
// attempt: an earlier generation of the review did not start remotely and the
// disk guard retries it (#3259). Its message starts with that generation, which
// remoteReviewGrantedGeneration parses exactly.
const diskGuardRetryAttemptGrantEventKind = "disk_guard_retry_attempt_granted"

func diskGuardRetryAttemptGrant(jobID string, generation int64) db.JobEvent {
	return db.JobEvent{
		JobID: jobID,
		Kind:  diskGuardRetryAttemptGrantEventKind,
		Message: fmt.Sprintf("%s%d; the remote run did not start, so its retry may use a new cloud attempt",
			remoteReviewGrantMarker, generation),
	}
}

// undoDiskGuardRouteIfUnchanged undoes the disk-guard route of a queued
// review only while the row still holds snapshot's payload, the one remote
// admission refused (#3048). A dispatch scan that rerouted the review in the
// meantime makes it change nothing: undone is false and the caller returns the
// review to selection rather than settling it. failWith is as for
// undoDiskGuardRoute.
func (w jobWorker) undoDiskGuardRouteIfUnchanged(ctx context.Context, snapshot db.Job, cause error) (undone bool, failWith error, err error) {
	checksWaitUntil, checksWaitReason, cause := w.diskGuardChecksWait(ctx, snapshot, cause)
	payload, encoded, event, waitFor, ok := diskGuardUndoneRoute(snapshot, cause, checksWaitUntil, checksWaitReason)
	if !ok {
		return false, cause, nil
	}
	if contained := w.diskGuardContainedCause(payload, cause); contained != nil {
		return false, contained, nil
	}
	undone, err = w.Store.RerouteQueuedJobPayloadIfUnchanged(ctx, snapshot.ID, snapshot.Payload, encoded, snapshot.LifecycleGeneration, event)
	if err != nil || !undone {
		return false, cause, err
	}
	w.reportDiskGuardRouteUndone(ctx, snapshot, payload, waitFor, cause)
	return true, nil, nil
}

// diskGuardUndoneRoute is job's payload with its disk-guard route undone, the
// event recording it, and what the review now waits for; ok is false when job
// is not disk-guard routed. checksWaitUntil, when set, is the end of the
// review's wait for its checks (diskGuardChecksWait), checksWaitReason why it
// waits: the review is held and routed again, never declined, until then.
func diskGuardUndoneRoute(job db.Job, cause error, checksWaitUntil time.Time, checksWaitReason string) (payload workflow.JobPayload, encoded string, event db.JobEvent, waitFor string, ok bool) {
	payload, err := daemonJobPayload(job)
	if err != nil || !payload.DiskGuardRouted {
		return payload, "", db.JobEvent{}, "", false
	}
	// A review the #3135 fallback pinned to E2B holds a grant for one
	// lifecycle that undoing its route abandons, so it never takes the
	// transient retry below: it declines as it did before #3044.
	e2bPinned := payload.ExecProviderFallback != ""
	payload.ClearExecBackendOverride()
	payload.PolicyRoutedReview = false
	payload.DiskGuardRouted = false
	// A review born on the remote route has no exact-head seat: dispatch skips
	// the allocation for a remote source. Back on the local route it would run
	// in the registered checkout and fail on the head (#2527). Mark it as owning
	// a read-only worktree, the shape a retried seat already has (#2341), so
	// the worker allocates its exact-head seat before running it locally.
	if job.Type == "review" && payload.PullRequest > 0 && strings.TrimSpace(payload.HeadSHA) != "" &&
		strings.TrimSpace(payload.WorktreePath) == "" {
		payload.ReadOnlyWorktree = true
	}
	waitFor = "waits for local disk again"
	eventKind := diskGuardRouteUndoneEventKind
	switch {
	case !checksWaitUntil.IsZero():
		// Pending or red checks can still turn green: not a decline. The
		// review is held and switched again until its wait ends.
		retryAt := reviewChecksWaitRetryAt(time.Now().UTC(), checksWaitUntil)
		payload.BlockerRetryAt = retryAt.Format(time.RFC3339Nano)
		waitFor = fmt.Sprintf("retries the remote route at %s while its checks are %s (it stops waiting at %s) or waits for local disk",
			retryAt.Format(time.RFC3339), checksWaitReason, checksWaitUntil.UTC().Format(time.RFC3339))
		eventKind = diskGuardChecksPendingEventKind
		if checksWaitReason == reviewChecksWaitRed {
			eventKind = diskGuardChecksRedEventKind
		}
	case !e2bPinned && payload.DiskGuardTransientRetries < len(diskGuardTransientRetryDelays) && diskGuardTransientCause(cause):
		// A transient forge or provider failure is not a decline (#3044, #3249): with local disk
		// that can never run the review, declining it would fail it under
		// containment, or leave it waiting forever without, for an outage
		// that a retry minutes later survives.
		retryAt := time.Now().UTC().Add(diskGuardTransientRetryDelays[payload.DiskGuardTransientRetries])
		payload.DiskGuardTransientRetries++
		payload.BlockerRetryAt = retryAt.Format(time.RFC3339Nano)
		eventKind = diskGuardRouteTransientEventKind
		waitFor = fmt.Sprintf("retries the remote route at %s (transient failure, retry %d of %d) or waits for local disk",
			retryAt.Format(time.RFC3339), payload.DiskGuardTransientRetries, len(diskGuardTransientRetryDelays))
	default:
		payload.DiskGuardRouteDeclined = true
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return payload, "", db.JobEvent{}, "", false
	}
	event = db.JobEvent{JobID: job.ID, Kind: eventKind,
		Message: "remote run did not start, so this review " + waitFor + ": " + cause.Error()}
	return payload, string(raw), event, waitFor, true
}

func (w jobWorker) reportDiskGuardRouteUndone(ctx context.Context, job db.Job, payload workflow.JobPayload, waitFor string, cause error) {
	writeLine(w.Stdout, "job %s: disk-guard remote route undone, waiting locally: %v", job.ID, cause)
	// One alert per job for the undo, separate from the routed alert (#2372).
	diskGuardAlert(ctx, w, job, payload, diskGuardRouteUndoneAlertEventKind,
		fmt.Sprintf("The remote run of this review did not start, so it %s. Cause: %s", waitFor, cause.Error()))
}

func daemonDiskGuardLine(paths config.Paths) string {
	evaluation := evaluateConfiguredDiskGuard(paths)
	switch {
	case !evaluation.Policy.Enabled:
		return "disk guard: disabled, " + evaluation.detail()
	case evaluation.allowsDispatch():
		return "disk guard: healthy, " + evaluation.detail()
	default:
		return "disk guard: UNHEALTHY, dispatch paused, " + evaluation.detail()
	}
}
