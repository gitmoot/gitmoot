package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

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
)

var errRemoteReviewAdmissionCancelled = errors.New("remote review admission was cancelled")

type remoteReviewAdmissionRefusal struct {
	reason  string
	message string
}

func (e *remoteReviewAdmissionRefusal) Error() string { return e.message }

type remoteReviewAdmissionGitHub interface {
	GetPullRequest(context.Context, github.Repository, int64) (github.PullRequest, error)
	ListPullRequestChecks(context.Context, github.Repository, int64) ([]github.PullRequestCheck, error)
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

	// A review its repository's checks_backend routed remote (#2316) needs the
	// remote toolchain to run its checks at all, so the stale-head and CI-green
	// gates, which exist to avoid spending cloud capacity on a review that
	// could run locally, do not apply; it is admitted the way a local review
	// would run. The retry and duplicate-subject guards below still do.
	if !payload.ReviewChecksRouted {
		client := w.remoteReviewAdmissionClient(checkout, runner)
		pull, err := client.GetPullRequest(ctx, repo, int64(payload.PullRequest))
		if err != nil {
			return false, newRemoteReviewRefusal(remoteReviewAvoidedStale, fmt.Sprintf("re-read pull request head before remote review: %v", err))
		}
		currentHead := strings.ToLower(strings.TrimSpace(pull.HeadSHA))
		if currentHead != head {
			return false, newRemoteReviewRefusal(remoteReviewAvoidedStale, fmt.Sprintf("remote review head %s is stale; pull request #%d is now at %s", head, payload.PullRequest, currentHead))
		}

		paths, err := w.configPaths()
		if err != nil {
			return false, err
		}
		reviewConfig, err := config.LoadReviewConfig(paths)
		if err != nil {
			return false, fmt.Errorf("load remote review admission policy: %w", err)
		}
		if payload.PolicyRoutedReview || reviewConfig.For(repo.FullName()).RemoteRequireCIGreen {
			checks, err := client.ListPullRequestChecks(ctx, repo, int64(payload.PullRequest))
			if err != nil {
				return false, newRemoteReviewRefusal(remoteReviewAvoidedRedCI, fmt.Sprintf("remote review CI policy could not read current-head checks: %v", err))
			}
			// A review moved here for capacity (#2372, owner decision): a
			// repository with no CI at all is allowed, because it can never
			// turn green and the review would otherwise wait forever. Red or
			// still-pending checks keep blocking, so money is not spent
			// reviewing a head that fails CI. A repository that requires
			// green CI by its own policy keeps requiring it.
			ci := classifyRemoteReviewChecks(checks)
			zeroChecksAllowed := payload.DiskGuardRouted && !ci.present && !reviewConfig.For(repo.FullName()).RemoteRequireCIGreen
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
		if name := strings.TrimSpace(check.Name); name == workflow.GitmootMergeGateContext || name == reviewLevelStatusContext {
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
		// #3132: an AnySandbox review whose provider lost its run is requeued
		// once on E2B, a different provider, so that lifecycle gets its attempt.
		// Its generation is a parsed field, never a substring of provider text.
		if event.Kind == remoteReviewProviderFallbackEventKind {
			if granted, ok := remoteReviewProviderFallbackGeneration(event.Message); ok && granted == generation {
				return nil
			}
			continue
		}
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

// recordRemoteReviewAdmissionRefusal fails the job for a refusal admission
// formed on job's payload snapshot, fenced on that same snapshot, so a refusal
// about a route a dispatch scan has since changed fails nothing and the job
// goes back to selection (#3048). A disk-guard-routed review is still undone
// to its local route, fenced on the same snapshot.
func (w jobWorker) recordRemoteReviewAdmissionRefusal(ctx context.Context, job db.Job, err error) error {
	var refusal *remoteReviewAdmissionRefusal
	if !errors.As(err, &refusal) {
		return w.finishQueuedJob(ctx, job, workflow.JobFailed, err)
	}
	kind := "remote_review_admission_avoided_" + refusal.reason
	if payload, payloadErr := daemonJobPayload(job); payloadErr == nil && payload.DiskGuardRouted {
		// The undo is fenced too: a scan that rerouted the review while its CI
		// was read leaves the undo, and then the fenced failure below,
		// changing nothing, and the review returns to selection (#3048).
		undone, undoErr := w.undoDiskGuardRouteIfUnchanged(ctx, job, err)
		if undoErr != nil {
			return undoErr
		}
		if undone {
			_, eventErr := w.Store.ClaimJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: kind, Message: refusal.message})
			return eventErr
		}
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
