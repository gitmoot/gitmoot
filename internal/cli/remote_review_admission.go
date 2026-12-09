package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	remoteReviewAvoidedStale       = "stale"
	remoteReviewAvoidedDuplicate   = "duplicate"
	remoteReviewAvoidedUnsupported = "unsupported"
	remoteReviewAvoidedRedCI       = "red_ci"
	// remoteReviewAvoidedCIPending is CI that has not finished yet: at least
	// one current-head check still pending and none failed. It is refused like
	// red_ci, but it can still turn green, so the disk guard retries it
	// (undoDiskGuardRoute) instead of declining the remote route for good.
	remoteReviewAvoidedCIPending = "ci_pending"
	remoteReviewAvoidedRetry     = "retry"
	// remoteReviewAvoidedForgeUnreadable is a checks-routed review whose head
	// or checks GitHub could not report (#3048). Like ci_pending it holds the
	// review queued and retries rather than failing it.
	remoteReviewAvoidedForgeUnreadable = "forge_unreadable"
)

var errRemoteReviewAdmissionCancelled = errors.New("remote review admission was cancelled")

type remoteReviewAdmissionRefusal struct {
	reason  string
	message string
}

func (e *remoteReviewAdmissionRefusal) Error() string { return e.message }

// remoteReviewAdmissionGitHub reads a pull request's head and the checks of one
// commit. Checks are read by the review's own head SHA, never by pull request
// number, so they always describe the commit under review (#3048).
type remoteReviewAdmissionGitHub interface {
	GetPullRequest(context.Context, github.Repository, int64) (github.PullRequest, error)
	ListCheckRunsForRef(context.Context, github.Repository, string) ([]github.PullRequestCheck, error)
	GetCombinedStatus(context.Context, github.Repository, string) (github.CombinedStatus, error)
}

// remoteReviewHeadChecks is every check reported on head: its check runs and
// its commit statuses, a status named by its context. Together they are what
// a pull request's check rollup shows for that commit.
func remoteReviewHeadChecks(ctx context.Context, client remoteReviewAdmissionGitHub, repo github.Repository, head string) ([]github.PullRequestCheck, error) {
	checks, err := client.ListCheckRunsForRef(ctx, repo, head)
	if err != nil {
		return nil, err
	}
	combined, err := client.GetCombinedStatus(ctx, repo, head)
	if err != nil {
		return nil, err
	}
	for _, status := range combined.Statuses {
		checks = append(checks, github.PullRequestCheck{Name: status.Context, State: status.State, Link: status.TargetURL})
	}
	return checks, nil
}

func (w jobWorker) remoteReviewAdmissionClient(checkout string, runner subprocess.Runner) remoteReviewAdmissionGitHub {
	if w.ReviewAdmissionGitHubFactory != nil {
		return w.ReviewAdmissionGitHubFactory(checkout)
	}
	return jobGitHubClient(checkout, github.NewClient(checkout), runner)
}

// admitRemoteReview is the single cloud-review boundary. It runs after the
// exact-head checkout is bound and immediately before lifecycle provisioning,
// whose ledger wrapper reserves cost before calling the provider.
//
// The final queued->running claim is deliberate: cancellation and admission
// contend on the same durable state transition. If cancellation wins, the
// subject claim is released and no later provision can start. If admission wins,
// the job is no longer pending and Mailbox.RunClaimed continues that exact run.
func (w jobWorker) admitRemoteReview(ctx context.Context, job db.Job, payload workflow.JobPayload, agent runtime.Agent, backend execbackend.Backend, checkout string, runner subprocess.Runner) (bool, error) {
	if backend != execbackend.Remote || !strings.EqualFold(strings.TrimSpace(job.Type), "review") {
		return false, nil
	}
	if err := validateRuntimeExecutionBackend(agent.Runtime, backend); err != nil {
		return false, newRemoteReviewRefusal(remoteReviewAvoidedUnsupported, err.Error())
	}

	repo, err := github.ParseRepository(payload.Repo)
	if err != nil {
		return false, newRemoteReviewRefusal(remoteReviewAvoidedStale, fmt.Sprintf("remote review admission has invalid repository identity: %v", err))
	}
	if payload.PullRequest <= 0 {
		return false, newRemoteReviewRefusal(remoteReviewAvoidedStale, "remote review admission requires a pull request")
	}
	head := strings.ToLower(strings.TrimSpace(payload.HeadSHA))
	if err := dispatchHeadSHAError(head); err != nil {
		return false, newRemoteReviewRefusal(remoteReviewAvoidedStale, fmt.Sprintf("remote review admission requires an exact head: %v", err))
	}

	// A review its repository's checks_backend routed remote (#2316) passes the
	// stale-head and CI-green gates like any other remote review, so choosing a
	// provider never also spends cloud capacity on a stale or red head (#3048).
	// Only checks_remote_gates = "skip" exempts it: a repository whose CI
	// cannot go green on a review head. The retry and duplicate-subject guards
	// below apply either way.
	paths, err := w.configPaths()
	if err != nil {
		return false, err
	}
	reviewConfig, configErr := config.LoadReviewConfig(paths)
	if !reviewChecksGatesSkipped(reviewConfig, payload) {
		// The only review-policy setting admission reads is
		// remote_require_ci_green, and a checks-routed review is gated on its
		// CI whatever that says (an empty rollup holds it either way), so no
		// config error changes its admission; main never read the config
		// for it. Other routes refuse an unreadable file or an error in that
		// field, globally or in their own repository's section, and admit
		// past a typo anywhere else (#3048).
		if configErr != nil && !payload.ReviewChecksRouted && config.ReviewConfigErrorAffectsField(configErr, repo.FullName(), "remote_require_ci_green") {
			return false, fmt.Errorf("load remote review admission policy: %w", configErr)
		}
		// A checks-routed review was gated only from #3048 on: a GitHub read
		// that fails says nothing about its head or CI, so it waits and reads
		// again (holdChecksRoutedReview) instead of failing a review no later
		// fan-out re-enqueues. Other routes keep failing closed as before.
		unreadable := func(fallback, detail string) error {
			if payload.ReviewChecksRouted {
				return newRemoteReviewRefusal(remoteReviewAvoidedForgeUnreadable, detail)
			}
			return newRemoteReviewRefusal(fallback, detail)
		}
		client := w.remoteReviewAdmissionClient(checkout, runner)
		// The head is read before the checks, which are then read for that
		// SHA, and read again after them: a push while the checks were read
		// leaves green checks on a head the pull request no longer has.
		headCurrent := func() error {
			pull, err := client.GetPullRequest(ctx, repo, int64(payload.PullRequest))
			if err != nil {
				return unreadable(remoteReviewAvoidedStale, fmt.Sprintf("re-read pull request head before remote review: %v", err))
			}
			if currentHead := strings.ToLower(strings.TrimSpace(pull.HeadSHA)); currentHead != head {
				return newRemoteReviewRefusal(remoteReviewAvoidedStale, fmt.Sprintf("remote review head %s is stale; pull request #%d is now at %s", head, payload.PullRequest, currentHead))
			}
			return nil
		}
		if err := headCurrent(); err != nil {
			return false, err
		}
		requireGreen := reviewConfig.For(repo.FullName()).RemoteRequireCIGreen
		if payload.PolicyRoutedReview || payload.ReviewChecksRouted || requireGreen {
			checks, err := remoteReviewHeadChecks(ctx, client, repo, head)
			if err != nil {
				return false, unreadable(remoteReviewAvoidedRedCI, fmt.Sprintf("remote review CI policy could not read the checks of head %s: %v", head, err))
			}
			if err := headCurrent(); err != nil {
				return false, err
			}
			ci := classifyRemoteReviewChecks(checks)
			// A checks-routed review never takes an empty rollup as proof that
			// the repository has no CI: GitHub registers a push's checks after
			// it, and nothing here can tell "not yet" from "never". It waits
			// for checks, however long; a repository without CI turns the
			// gates off with checks_remote_gates = "skip".
			if payload.ReviewChecksRouted && !ci.present {
				return false, newRemoteReviewRefusal(remoteReviewAvoidedCIPending, fmt.Sprintf("no checks are reported for head %s yet; a checks-routed review waits for them (a repository without CI sets checks_remote_gates = \"skip\")", head))
			}
			// A review moved here for capacity (#2372, owner decision): a
			// repository with no CI at all is allowed, because it can never
			// turn green and the review would otherwise wait forever. Red or
			// still-pending checks keep blocking, so money is not spent
			// reviewing a head that fails CI. A repository that requires green
			// CI by its own policy keeps requiring it.
			zeroChecksAllowed := payload.DiskGuardRouted && !ci.present && !requireGreen
			if !ci.green && !zeroChecksAllowed {
				reason := remoteReviewAvoidedRedCI
				if ci.pendingOnly {
					reason = remoteReviewAvoidedCIPending
				}
				return false, newRemoteReviewRefusal(reason, ci.detail)
			}
		}
	}
	if err := w.remoteReviewRetryAdmission(ctx, job); err != nil {
		return false, err
	}

	purpose := db.ReviewRequestPurpose(payload.ReviewPurpose, payload.PostMergeReview, payload.ReviewPart)
	subjectKey, err := db.ReviewRequestSubjectKey(repo.FullName(), payload.PullRequest, head, purpose)
	if err != nil {
		return false, err
	}
	requester := strings.TrimSpace(payload.ReviewRequester)
	if requester == "" {
		requester = strings.TrimSpace(payload.ActingOrgRole)
	}
	if requester == "" {
		requester = strings.TrimSpace(job.Agent)
	}
	claim, won, err := w.Store.ClaimReviewRequest(ctx, subjectKey, job.ID, purpose, requester, reviewRequestOwner())
	if err != nil {
		return false, err
	}
	if !won && claim.JobID != job.ID {
		return false, newRemoteReviewRefusal(remoteReviewAvoidedDuplicate, fmt.Sprintf("remote review subject %s is already owned by job %s", subjectKey, claim.JobID))
	}

	// The claim is fenced on the exact payload admission evaluated (#3048): a
	// dispatch scan that moved or removed the route while GitHub was read
	// makes it change nothing, and the stale delivery goes back to selection
	// without provisioning the old route's provider.
	claimed, err := w.Store.ClaimQueuedJobIfPayloadUnchanged(ctx, job.ID, job.LifecycleGeneration, job.Payload, string(workflow.JobRunning), db.JobEvent{
		JobID:   job.ID,
		Kind:    string(workflow.JobRunning),
		Message: "remote review admitted before execution-backend reservation",
	}, os.Getpid(), db.BootID())
	if err != nil {
		return false, err
	}
	// A concurrent winner may already be running under this same job ID.
	// Cancellation cleanup owns the subject claim; a losing worker must not
	// release the winner's in-flight dedup record.
	if !claimed {
		latest, getErr := w.Store.GetJob(ctx, job.ID)
		if getErr != nil {
			return false, getErr
		}
		if latest.State == string(workflow.JobCancelled) {
			return false, errRemoteReviewAdmissionCancelled
		}
		if latest.State == string(workflow.JobQueued) && latest.LifecycleGeneration == job.LifecycleGeneration {
			return false, errRemoteReviewDeliveryStale
		}
		return false, fmt.Errorf("remote review admission lost queued claim: job %s is %s", job.ID, latest.State)
	}
	return true, nil
}

func newRemoteReviewRefusal(reason, message string) error {
	return &remoteReviewAdmissionRefusal{reason: reason, message: message}
}

type remoteReviewCheckState struct {
	present     bool
	green       bool
	pendingOnly bool
	detail      string
}

// The merge gate and the review-level status both consume review results (an
// L3 review-level status stays pending until a review approves), so neither can
// be a prerequisite for obtaining one: counting either would hold every L3
// review off the remote backend forever. Other gitmoot statuses, including
// security checks, remain prerequisites.
func classifyRemoteReviewChecks(checks []github.PullRequestCheck) remoteReviewCheckState {
	result := remoteReviewCheckState{green: true}
	for _, check := range checks {
		// gitmoot's own bookkeeping statuses are not CI: the review level, the
		// merge gate's verdict, and gitmoot/ci, the merge gate's stamp that it
		// found no CI. A head reporting only those has no CI reported yet. A
		// gitmoot check that gates the code (gitmoot/security) still counts.
		if name := strings.TrimSpace(check.Name); name == workflow.GitmootMergeGateContext || name == reviewLevelStatusContext || name == workflow.GitmootNoCIContext {
			continue
		}
		result.present = true
		bucket := strings.ToLower(strings.TrimSpace(check.Bucket))
		state := ""
		if bucket == "" {
			state = strings.ToLower(strings.TrimSpace(check.State))
		}
		if bucket == "pass" || bucket == "skipping" ||
			(bucket == "" && (state == "success" || state == "skipped" || state == "neutral")) {
			continue
		}
		result.green = false
		if result.detail == "" {
			result.detail = fmt.Sprintf("remote review CI policy requires green current-head checks; %q is %s", check.Name, firstNonEmptyRemoteReview(bucket, state, "unknown"))
		}
		result.pendingOnly = bucket == "pending" || (bucket == "" &&
			(state == "pending" || state == "queued" || state == "in_progress" || state == "expected" || state == "waiting" || state == "requested"))
		if !result.pendingOnly {
			return result
		}
	}
	if !result.present {
		result.green = false
		result.detail = "remote review CI policy requires at least one current-head prerequisite check, but none were reported"
	}
	return result
}

func firstNonEmptyRemoteReview(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func (w jobWorker) remoteReviewRetryAdmission(ctx context.Context, job db.Job) error {
	attempts, err := w.Store.ListExecBackendAttemptsForJob(ctx, job.ID)
	if err != nil {
		return err
	}
	if len(attempts) == 0 {
		return nil
	}
	generation := job.LifecycleGeneration
	for _, attempt := range attempts {
		if attempt.LifecycleGeneration == generation {
			return newRemoteReviewRefusal(remoteReviewAvoidedRetry, fmt.Sprintf("remote review job %s already consumed its cloud attempt for lifecycle_generation=%d", job.ID, generation))
		}
	}

	events, err := w.Store.ListJobEvents(ctx, job.ID)
	if err != nil {
		return err
	}
	marker := "lifecycle_generation=" + strconv.FormatInt(generation, 10)
	for _, event := range events {
		// A review model fallback is a classified provider failure by
		// construction: the pool only advances on runtime_quota, runtime_auth,
		// model_unavailable (#2469), model_refused, or a network_outage that is an omp
		// provider-transport failure (a stalled provider stream).
		// It re-queues the job onto a DIFFERENT model precisely so that model
		// can run, so it must grant the new lifecycle its cloud attempt. Before
		// #2245 it did not, and a remote review could never fall through its
		// pool: the new model was refused before it ever started.
		// #2316: a review requeued while its provider cap was full reserved
		// nothing, so its next lifecycle keeps the cloud attempt it never used.
		if (event.Kind == "retry_queued" || event.Kind == "remote_review_provider_retryable" ||
			event.Kind == reviewModelFallbackEventKind || event.Kind == remoteReviewCapWaitingEventKind) && strings.Contains(event.Message, marker) {
			return nil
		}
	}
	return newRemoteReviewRefusal(remoteReviewAvoidedRetry, fmt.Sprintf("remote review job %s already used its one cloud attempt for this exact-head subject; retry requires explicit operator action or a classified retryable provider failure", job.ID))
}

// errRemoteReviewDeliveryStale is a remote review whose queued payload
// changed after admission read it (#3048): a dispatch scan moved or removed
// its route, or another writer held it. Nothing admission decided on that
// snapshot applies; the job stays queued for selection.
var errRemoteReviewDeliveryStale = errors.New("remote review payload changed during admission")

// returnStaleRemoteReviewDelivery leaves a stale delivery's job queued. A
// scheduler-admitted delivery returns errReviewLaneReselect, so the pool reap
// restores any isolation and selection admits the job on its current route;
// a foreground delivery returns nothing to do.
func returnStaleRemoteReviewDelivery(ctx context.Context, job db.Job) error {
	if schedulerLaneAdmitted(ctx) {
		return fmt.Errorf("%w: job %s payload changed during remote review admission", errReviewLaneReselect, job.ID)
	}
	return nil
}

// recordRemoteReviewAdmissionRefusal settles a refusal admission formed on
// job's payload snapshot. A checks-routed review whose CI may still resolve
// is held; any other refusal fails the job, fenced on that same snapshot, so
// a refusal about a route a dispatch scan has since changed fails nothing
// and the job goes back to selection (#3048). A disk-guard-routed review is
// still undone to its local route by finishQueuedJob.
func (w jobWorker) recordRemoteReviewAdmissionRefusal(ctx context.Context, job db.Job, err error) error {
	var refusal *remoteReviewAdmissionRefusal
	if !errors.As(err, &refusal) {
		return w.finishQueuedJob(ctx, job, workflow.JobFailed, err)
	}
	kind := "remote_review_admission_avoided_" + refusal.reason
	if refusal.reason == remoteReviewAvoidedCIPending || refusal.reason == remoteReviewAvoidedForgeUnreadable {
		switch outcome, holdErr := w.holdChecksRoutedReview(ctx, job, kind, refusal.message); {
		case holdErr != nil:
			return holdErr
		case outcome == checksHoldHeld:
			return nil
		case outcome == checksHoldObsolete:
			return returnStaleRemoteReviewDelivery(ctx, job)
		}
	}
	if payload, payloadErr := daemonJobPayload(job); payloadErr == nil && payload.DiskGuardRouted {
		if _, eventErr := w.Store.ClaimJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: kind, Message: refusal.message}); eventErr != nil {
			return eventErr
		}
		return w.finishQueuedJob(ctx, job, workflow.JobFailed, err)
	}
	failed, transitionErr := w.Store.TransitionQueuedJobIfPayloadUnchanged(ctx, job.ID, job.LifecycleGeneration, job.Payload, string(workflow.JobFailed),
		db.JobEvent{JobID: job.ID, Kind: kind, Message: refusal.message},
		db.JobEvent{JobID: job.ID, Kind: string(workflow.JobFailed), Message: err.Error()})
	if transitionErr != nil {
		return transitionErr
	}
	if !failed {
		latest, getErr := w.Store.GetJob(ctx, job.ID)
		if getErr != nil {
			return getErr
		}
		if latest.State == string(workflow.JobQueued) && latest.LifecycleGeneration == job.LifecycleGeneration {
			return returnStaleRemoteReviewDelivery(ctx, job)
		}
	}
	return w.afterQueuedJobTransition(ctx, job.ID, workflow.JobFailed, err, failed)
}

// reviewChecksGatesSkipped reports whether payload's review skips the remote
// stale-head and CI-green gates: only a checks-routed review whose repository
// sets checks_remote_gates = "skip" (#3048). Routing that cannot be read keeps
// the gates, the side that spends nothing.
func reviewChecksGatesSkipped(reviewConfig config.ReviewConfig, payload workflow.JobPayload) bool {
	if !payload.ReviewChecksRouted {
		return false
	}
	route, err := reviewConfig.ChecksRoute(strings.TrimSpace(payload.Repo))
	return err == nil && route.Enabled() && route.SkipRemoteGates
}

type checksHoldOutcome int

const (
	// checksHoldIneligible: the snapshot admission refused was never a
	// checks-routed review; the refusal fails it as before.
	checksHoldIneligible checksHoldOutcome = iota
	// checksHoldHeld: the review waits until its retry time.
	checksHoldHeld
	// checksHoldObsolete: the row changed since the snapshot so that the
	// hold no longer applies; nothing decided on the snapshot does either.
	checksHoldObsolete
)

// holdChecksRoutedReview keeps a checks-routed review queued until
// diskGuardCIPendingRetryInterval from now, rather than failing it (#3048),
// when its current-head CI is still pending or GitHub could not report its
// head or checks: either can still resolve, and a review is usually requested
// moments after its push. A disk-guard-routed review is left to
// undoDiskGuardRoute, which holds it the same way.
//
// job is the snapshot the gate decided on, read before its GitHub reads; its
// eligibility is decided once, up front. The hold sets only
// blocker_retry_at, as a compare-and-swap on the payload last read: a write
// that landed meanwhile (an isolation restore clearing the worktree) is
// re-read and the hold re-applied to it, never overwritten. The hold belongs
// to the route and gate policy that produced the refusal, so it is an
// obsolete delivery, written nowhere, when a re-read finds the job claimed,
// at a newer generation, no longer eligible (a dispatch scan moved it back
// to local) or on another route (provider, template, upload policy), or when
// its repository now skips the gates.
func (w jobWorker) holdChecksRoutedReview(ctx context.Context, job db.Job, kind, detail string) (checksHoldOutcome, error) {
	evaluated, err := daemonJobPayload(job)
	if err != nil || !checksHoldEligible(evaluated) {
		return checksHoldIneligible, nil
	}
	retryAt := time.Now().UTC().Add(diskGuardCIPendingRetryInterval)
	event := db.JobEvent{JobID: job.ID, Kind: kind,
		Message: "this review waits and retries at " + retryAt.Format(time.RFC3339) + ": " + detail}
	payload := evaluated
	for attempt := 0; attempt < queuedPayloadSwapAttempts; attempt++ {
		if attempt > 0 {
			current, err := w.Store.GetJob(ctx, job.ID)
			if err != nil {
				return checksHoldIneligible, err
			}
			if current.State != string(workflow.JobQueued) || current.LifecycleGeneration != job.LifecycleGeneration {
				return checksHoldObsolete, nil
			}
			fresh, err := daemonJobPayload(current)
			if err != nil || !checksHoldEligible(fresh) || !sameChecksHoldRoute(evaluated, fresh) {
				return checksHoldObsolete, nil
			}
			job, payload = current, fresh
		}
		if w.checksGatesSkippedNow(payload) {
			return checksHoldObsolete, nil
		}
		payload.BlockerRetryAt = retryAt.Format(time.RFC3339Nano)
		encoded, err := json.Marshal(payload)
		if err != nil {
			return checksHoldIneligible, err
		}
		held, err := w.Store.RerouteQueuedJobPayloadIfUnchanged(ctx, job.ID, job.Payload, string(encoded), job.LifecycleGeneration, event)
		if err != nil {
			return checksHoldIneligible, err
		}
		if held {
			return checksHoldHeld, nil
		}
	}
	return checksHoldIneligible, fmt.Errorf("hold review %s for its checks: its queued payload kept changing", job.ID)
}

// checksHoldEligible reports whether payload is a checks-routed review the
// checks hold applies to.
func checksHoldEligible(payload workflow.JobPayload) bool {
	return payload.ReviewChecksRouted && !payload.DiskGuardRouted
}

// sameChecksHoldRoute reports whether two payloads of one review carry the
// same checks route: the same delivery and the same upload policy. Fields
// outside the route (an isolation worktree, a hold) may differ.
func sameChecksHoldRoute(a, b workflow.JobPayload) bool {
	return sameRemoteReviewDelivery(a, b) &&
		a.ReviewChecksRouteDerived == b.ReviewChecksRouteDerived &&
		a.ReviewChecksUpload == b.ReviewChecksUpload &&
		slices.Equal(a.ReviewChecksUploadExclude, b.ReviewChecksUploadExclude) &&
		a.ReviewChecksUploadGate == b.ReviewChecksUploadGate
}

// checksGatesSkippedNow reports whether payload's repository skips the
// remote gates under the configuration as it reads now: a skip set while the
// refused delivery read its CI is not in the payload, and the next delivery
// admits the review without waiting. Configuration that cannot be read keeps
// the gates, as admission does.
func (w jobWorker) checksGatesSkippedNow(payload workflow.JobPayload) bool {
	paths, err := w.configPaths()
	if err != nil {
		return false
	}
	reviewConfig, _ := config.LoadReviewConfig(paths)
	return reviewChecksGatesSkipped(reviewConfig, payload)
}

func (w jobWorker) recordRetryableRemoteProviderFailure(ctx context.Context, job db.Job, err error) {
	var refused *e2b.RequestRefusedError
	if !errors.As(err, &refused) || refused.Operation != e2b.OperationCreate || !remoteReviewProviderStatusRetryable(refused.StatusCode) {
		return
	}
	message := fmt.Sprintf("retryable provider create refusal status=%d permits lifecycle_generation=%d", refused.StatusCode, job.LifecycleGeneration+1)
	_, _ = w.Store.ClaimJobEvent(context.WithoutCancel(ctx), db.JobEvent{
		JobID: job.ID, Kind: "remote_review_provider_retryable", Message: message,
	})
}

func remoteReviewProviderStatusRetryable(status int) bool {
	// Conflict is both production-reachable as RequestRefusedError and
	// authoritative proof that CREATE allocated nothing. Rate limits, timeouts,
	// and 5xx remain ambiguous in the E2B client and must never authorize spend.
	return status == 409
}
