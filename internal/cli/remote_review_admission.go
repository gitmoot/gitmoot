package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	// remoteReviewAvoidedChecksUnreadable is any other remote review whose
	// checks GitHub could not report. Nothing is known to be red, and it does
	// not wait for its checks.
	remoteReviewAvoidedChecksUnreadable = "checks_unreadable"

	// remoteReviewMaxRetargets bounds how often admission re-classifies a
	// head whose pull request keeps being retargeted while it is read.
	remoteReviewMaxRetargets = 2
)

var errRemoteReviewAdmissionCancelled = errors.New("remote review admission was cancelled")

// remoteReviewAvoidedEventPrefix starts the event kind of every admission
// refusal; the refusal's reason ends it.
const remoteReviewAvoidedEventPrefix = "remote_review_admission_avoided_"

type remoteReviewAdmissionRefusal struct {
	reason  string
	message string
	// gate marks a refusal by the stale-head or CI-green gate, the only
	// refusals checks_remote_gates = "skip" can make obsolete (#3048).
	gate bool
	// forgeErr is the GitHub read failure an unreadable refusal stands for,
	// kept typed so the disk guard can tell a transient outage from a
	// permanent read failure (#3044). It is not unwrapped: the refusal's
	// reason, not its cause, decides every other caller.
	forgeErr error
	// headReplaced says the pull request has a newer head, so the review is
	// over wherever it would run.
	headReplaced bool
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
//
// admittedBase, when set, receives the base branch whose protection decided
// the CI verdict ("" when no protection was consulted): source preparation
// refuses a pull request retargeted away from it before provisioning.
func (w jobWorker) admitRemoteReview(ctx context.Context, job db.Job, payload workflow.JobPayload, agent runtime.Agent, backend execbackend.Backend, checkout string, runner subprocess.Runner, admittedBase *string) (bool, error) {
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
	greenRuleUnreadable := reviewConfig.ErrorAffectsField(configErr, repo.FullName(), "remote_require_ci_green")
	if !reviewChecksGatesSkipped(reviewConfig, payload) {
		// The only review-policy setting admission reads is
		// remote_require_ci_green. A checks-routed review is not refused
		// when that setting cannot be read: it is then gated on its CI, as
		// if the repository required green (#3279). Other routes refuse an
		// unreadable file or an error in that field, globally or in their
		// own repository's section, and admit past a typo anywhere else
		// (#3048).
		if greenRuleUnreadable && !payload.ReviewChecksRouted {
			return false, fmt.Errorf("load remote review admission policy: %w", configErr)
		}
		// Every refusal by these gates is built here, so a checks-routed
		// review's wait or failure always says when the config file cannot
		// turn them off (#3145). waitNote explains a wait for checks, so a
		// stale head, refused whatever its checks say, goes without (#3306).
		var waitNote string
		refuse := func(reason, detail string) *remoteReviewAdmissionRefusal {
			if reason != remoteReviewAvoidedStale {
				detail += waitNote
			}
			return newRemoteReviewGateRefusal(reason, detail+checksGateOptOutUnreadableNote(reviewConfig, payload))
		}
		// A checks-routed review was gated only from #3048 on: a GitHub read
		// that fails says nothing about its head or CI, so it waits and reads
		// again (waitForChecksGate) instead of failing a review no later
		// fan-out re-enqueues. Other routes keep failing closed as before,
		// with the read failure kept for the disk guard's retry (#3044).
		unreadable := func(fallback, detail string, readErr error) error {
			if payload.ReviewChecksRouted {
				return refuse(remoteReviewAvoidedForgeUnreadable, detail)
			}
			refusal := refuse(fallback, detail)
			refusal.forgeErr = readErr
			return refusal
		}
		client := w.remoteReviewAdmissionClient(checkout, runner)
		// The head is read before the checks, which are then read for that
		// SHA, and read again after them: a push while the checks were read
		// leaves green checks on a head the pull request no longer has.
		readPull := func() (github.PullRequest, error) {
			pull, err := client.GetPullRequest(ctx, repo, int64(payload.PullRequest))
			if err != nil {
				return pull, unreadable(remoteReviewAvoidedStale, fmt.Sprintf("re-read pull request head before remote review: %v", err), err)
			}
			if currentHead := strings.ToLower(strings.TrimSpace(pull.HeadSHA)); currentHead != head {
				refusal := refuse(remoteReviewAvoidedStale, fmt.Sprintf("remote review head %s is stale; pull request #%d is now at %s", head, payload.PullRequest, currentHead))
				refusal.headReplaced = true
				return pull, refusal
			}
			return pull, nil
		}
		pull, err := readPull()
		if err != nil {
			return false, err
		}
		requireGreen := reviewConfig.For(repo.FullName()).RemoteRequireCIGreen
		// A post-merge review of a pull request GitHub reports as merged does
		// not wait for checks, whether checks_backend or the disk guard routed
		// it: its head is final, and a check that went red for an
		// infrastructure reason cannot be run again there (#3279, #3427). A
		// repository that requires green CI keeps its rule, and so does one
		// whose rule cannot be read.
		waitsAnyway := requireGreen || !payload.PostMergeReview || !pull.Merged
		checksRouteWaits := payload.ReviewChecksRouted && (waitsAnyway || greenRuleUnreadable)
		if checksRouteWaits && !waitsAnyway {
			waitNote = "; this post-merge review waits for checks only because remote_require_ci_green cannot be read"
		}
		if payload.PolicyRoutedReview && waitsAnyway || checksRouteWaits || requireGreen {
			checks, err := remoteReviewHeadChecks(ctx, client, repo, head)
			if err != nil {
				return false, unreadable(remoteReviewAvoidedChecksUnreadable, fmt.Sprintf("remote review CI policy could not read the checks of head %s: %v", head, err), err)
			}
			// Only the protection of the branch the pull request targets can
			// say a check is optional. Classifying can read it, so the pull
			// request is read again afterwards: a push voids the verdict, and
			// a retarget makes it read the new target's protection, when the
			// verdict consulted one, before the head is admitted.
			var ci remoteReviewCheckState
			baseRef := pull.BaseRef
			for retargets := 0; ; retargets++ {
				protection := newRemoteReviewBaseProtection(ctx, client, repo, baseRef)
				ci = classifyRemoteReviewChecks(checks, protection)
				current, err := readPull()
				if err != nil {
					return false, err
				}
				// The verdict depends on the target whenever a check asked for
				// its protection, read or not: an unreadable protection keeps
				// that check red, and the new target's may make it optional.
				if !protection.loaded || current.BaseRef == baseRef {
					if protection.loaded && admittedBase != nil {
						*admittedBase = baseRef
					}
					break
				}
				if retargets == remoteReviewMaxRetargets {
					return false, refuse(remoteReviewAvoidedStale, fmt.Sprintf("pull request #%d was retargeted %d times while its checks were classified (last to %s)", payload.PullRequest, retargets+1, current.BaseRef))
				}
				baseRef = current.BaseRef
			}
			// A checks-routed review never takes an empty rollup as proof that
			// the repository has no CI: GitHub registers a push's checks after
			// it, and nothing here can tell "not yet" from "never". It waits
			// for checks up to checks_wait_max; a repository without CI turns
			// the gates off with checks_remote_gates = "skip".
			if payload.ReviewChecksRouted && !ci.present {
				return false, refuse(remoteReviewAvoidedCIPending, fmt.Sprintf("no checks are reported for head %s yet; a checks-routed review waits for them (a repository without CI sets checks_remote_gates = \"skip\")", head))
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
				return false, refuse(reason, ci.detail)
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
		// A holder that ended without a verdict answers nobody, as for
		// `gitmoot review request`; this review takes its place (#3238).
		_, takeover, err := resolveLostReviewClaim(ctx, w.Store, claim, time.Now().UTC())
		if err != nil {
			return false, err
		}
		if takeover {
			if takeover, err = w.Store.ReplaceReviewRequestJob(ctx, subjectKey, claim.JobID, job.ID, requester, reviewRequestOwner()); err != nil {
				return false, err
			}
			if !takeover {
				// The dead holder's claim was released or taken over in between:
				// claim the free subject, or name the review that has it now.
				if claim, takeover, err = w.Store.ClaimReviewRequest(ctx, subjectKey, job.ID, purpose, requester, reviewRequestOwner()); err != nil {
					return false, err
				}
			}
		}
		// Another worker admitting this same job may have moved the claim to
		// it; the queued-job claim below picks the one that runs.
		if !takeover && claim.JobID != job.ID {
			return false, newRemoteReviewRefusal(remoteReviewAvoidedDuplicate, fmt.Sprintf("remote review subject %s is already owned by job %s", subjectKey, claim.JobID))
		}
	}

	// The claim is fenced on the exact payload admission evaluated (#3048): a
	// dispatch scan that moved or removed the route while GitHub was read
	// makes it change nothing, and the stale delivery goes back to selection
	// without provisioning the old route's provider. The same write records
	// the requester just claimed for, which the subject claim forgets once a
	// later review supersedes it (#3077).
	admitted := job.Payload
	if strings.TrimSpace(payload.AdmittedReviewRequester) != requester {
		payload.AdmittedReviewRequester = requester
		encoded, err := json.Marshal(payload)
		if err != nil {
			return false, err
		}
		admitted = string(encoded)
	}
	claimed, err := w.Store.ClaimQueuedJobIfPayloadUnchanged(ctx, job.ID, job.LifecycleGeneration, job.Payload, admitted, string(workflow.JobRunning), db.JobEvent{
		JobID:   job.ID,
		Kind:    string(workflow.JobRunning),
		Message: "remote review admitted before execution-backend reservation",
	}, os.Getpid(), db.BootID())
	if err != nil {
		return false, err
	}
	// A concurrent winner may already be running under this same job ID, so a
	// losing worker must not release the winner's in-flight dedup record. After
	// a cancellation there is no winner, and its own cleanup may have run
	// before the claim above existed (#3238).
	if !claimed {
		latest, getErr := w.Store.GetJob(ctx, job.ID)
		if getErr != nil {
			return false, getErr
		}
		if latest.State == string(workflow.JobCancelled) {
			if err := w.Store.ReleaseCancelledReviewRequest(ctx, subjectKey, job.ID, job.LifecycleGeneration); err != nil {
				return false, err
			}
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

// newRemoteReviewGateRefusal is a refusal by the stale-head or CI-green gate.
func newRemoteReviewGateRefusal(reason, message string) *remoteReviewAdmissionRefusal {
	return &remoteReviewAdmissionRefusal{reason: reason, message: message, gate: true}
}

type remoteReviewCheckState struct {
	present     bool
	green       bool
	pendingOnly bool
	detail      string
}

// remoteReviewRequiredChecks is the branch-protection read a GitHub client
// may offer; one that does not leaves every check required.
type remoteReviewRequiredChecks interface {
	RequiredStatusCheckContexts(context.Context, github.Repository, string) ([]string, bool, error)
}

// remoteReviewBaseProtection is the status checks the base branch's
// protection requires, read at most once and only when an action_required
// check run asks for it. A protection that is unknown, or a client that
// cannot read it, makes no check optional.
type remoteReviewBaseProtection struct {
	read     func() ([]string, bool, error)
	loaded   bool
	known    bool
	required map[string]bool
}

func newRemoteReviewBaseProtection(ctx context.Context, client remoteReviewAdmissionGitHub, repo github.Repository, baseRef string) *remoteReviewBaseProtection {
	protection := &remoteReviewBaseProtection{}
	if reader, ok := client.(remoteReviewRequiredChecks); ok && strings.TrimSpace(baseRef) != "" {
		protection.read = func() ([]string, bool, error) {
			return reader.RequiredStatusCheckContexts(ctx, repo, baseRef)
		}
	}
	return protection
}

// optional reports whether a check run named name, whose conclusion is
// action_required, is one the protection does not require (#3048, as the
// merge gate's #2605): such a check waits on a person to run it on demand
// and never decides the head.
func (p *remoteReviewBaseProtection) optional(name string) bool {
	if p == nil || p.read == nil || name == "" {
		return false
	}
	if !p.loaded {
		p.loaded = true
		contexts, known, err := p.read()
		if err != nil || !known {
			return false
		}
		p.known, p.required = true, make(map[string]bool, len(contexts))
		for _, context := range contexts {
			p.required[strings.TrimSpace(context)] = true
		}
	}
	return p.known && !p.required[name]
}

// unreported is the smallest required context, other than gitmoot's own
// bookkeeping, that reported does not hold ("" when every one reported, or
// when no protection is known: only a known one names required contexts).
func (p *remoteReviewBaseProtection) unreported(reported map[string]bool) string {
	if p == nil || !p.known {
		return ""
	}
	missing := ""
	for context := range p.required {
		if context == "" || reported[context] || remoteReviewBookkeepingCheck(context) {
			continue
		}
		if missing == "" || context < missing {
			missing = context
		}
	}
	return missing
}

// remoteReviewBookkeepingCheck reports whether name is one of gitmoot's own
// bookkeeping statuses, which are not CI: the review level, the merge gate's
// verdict, and gitmoot/ci, the merge gate's stamp that it found no CI. A
// gitmoot check that gates the code (gitmoot/security) still counts.
//
// The merge gate and the review-level status both consume review results (an
// L3 review-level status stays pending until a review approves), so neither can
// be a prerequisite for obtaining one: counting either would hold every L3
// review off the remote backend forever.
func remoteReviewBookkeepingCheck(name string) bool {
	return name == workflow.GitmootMergeGateContext || name == workflow.GitmootReviewLevelContext || name == workflow.GitmootNoCIContext
}

// classifyRemoteReviewChecks reads checks as the remote CI gate. protection,
// when set, lets an action_required check run its base branch does not
// require be ignored, as the merge gate does. An ignored check is not
// reported CI, and once one is ignored every context the protection
// requires must have reported before the checks are green: the optional
// check cannot stand in for a required one GitHub has not registered yet.
func classifyRemoteReviewChecks(checks []github.PullRequestCheck, protection *remoteReviewBaseProtection) remoteReviewCheckState {
	result := remoteReviewCheckState{green: true}
	ignored := false
	for _, check := range checks {
		name := strings.TrimSpace(check.Name)
		if remoteReviewBookkeepingCheck(name) {
			continue
		}
		bucket := strings.ToLower(strings.TrimSpace(check.Bucket))
		state := ""
		if bucket == "" {
			state = strings.ToLower(strings.TrimSpace(check.State))
		}
		if state == "action_required" && protection.optional(name) {
			ignored = true
			continue
		}
		result.present = true
		if bucket == "pass" || bucket == "skipping" ||
			(bucket == "" && (state == "success" || state == "skipped" || state == "neutral")) {
			continue
		}
		result.green = false
		detail := func() string {
			return fmt.Sprintf("remote review CI policy requires green current-head checks; %q is %s", check.Name, firstNonEmptyRemoteReview(bucket, state, "unknown"))
		}
		result.pendingOnly = bucket == "pending" || (bucket == "" &&
			(state == "pending" || state == "queued" || state == "in_progress" || state == "expected" || state == "waiting" || state == "requested"))
		if !result.pendingOnly {
			// The failed check decides the refusal, so it is the one the
			// detail names, not a still-pending check listed before it: a
			// red-CI refusal that names a running check reads as a wait.
			result.detail = detail()
			return result
		}
		if result.detail == "" {
			result.detail = detail()
		}
	}
	if ignored && result.green {
		// A required context that has not reported is CI the repository
		// has, whatever else reported: the head waits for it rather than
		// reading as a repository without CI.
		reported := make(map[string]bool, len(checks))
		for _, check := range checks {
			reported[strings.TrimSpace(check.Name)] = true
		}
		if missing := protection.unreported(reported); missing != "" {
			result.present, result.green, result.pendingOnly = true, false, true
			result.detail = fmt.Sprintf("remote review CI policy requires green current-head checks; required check %q has not reported yet", missing)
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
		// #3259: a disk-guard-routed review whose sandbox request got no
		// response is retried, though the request had reserved its attempt.
		// The generation is a parsed field, never a substring of provider text.
		if event.Kind == remoteReviewProviderFallbackEventKind || event.Kind == diskGuardRetryAttemptGrantEventKind {
			if granted, ok := remoteReviewGrantedGeneration(event.Message); ok && granted == generation {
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

// recordRemoteReviewAdmissionRefusal settles a refusal admission formed on
// job's payload snapshot. A gate refusal of a checks-routed review whose
// repository now skips the gates is obsolete and returns the review to
// selection; one whose CI may still resolve waits in memory
// (waitForChecksGate). Any other refusal fails the job, fenced on that same
// snapshot, so a refusal about a route a dispatch scan has since changed
// fails nothing and the job goes back to selection (#3048). A
// disk-guard-routed review is still undone to its local route, fenced on the
// same snapshot.
func (w jobWorker) recordRemoteReviewAdmissionRefusal(ctx context.Context, job db.Job, err error) error {
	var refusal *remoteReviewAdmissionRefusal
	if !errors.As(err, &refusal) {
		return w.finishQueuedJob(ctx, job, workflow.JobFailed, err)
	}
	kind := remoteReviewAvoidedEventPrefix + refusal.reason
	if evaluated, payloadErr := daemonJobPayload(job); payloadErr == nil && refusal.gate && checksHoldEligible(evaluated) {
		// The gate policy is configuration, not payload, so the fenced
		// failure below cannot see a skip set while GitHub was read: read
		// it again before failing or waiting.
		if w.checksGatesSkippedNow(evaluated) {
			return returnStaleRemoteReviewDelivery(ctx, job)
		}
		// Pending, red or unreadable checks can still turn green: the review
		// waits, up to checks_wait_max, and fails as before past it.
		if _, waits := refusal.checksWait(); waits {
			until, since, max := w.reviewChecksWaitUntil(ctx, job, evaluated.Repo)
			if time.Now().Before(until) {
				return w.waitForChecksGate(ctx, job, evaluated, kind, refusal.message, until)
			}
			err = &reviewChecksWaitExpiredError{max: max, since: since, err: err}
		}
	}
	if payload, payloadErr := daemonJobPayload(job); payloadErr == nil && payload.DiskGuardRouted {
		// The undo is fenced too: a scan that rerouted the review while its CI
		// was read leaves the undo, and then the fenced failure below,
		// changing nothing, and the review returns to selection (#3048).
		undone, failWith, undoErr := w.undoDiskGuardRouteIfUnchanged(ctx, job, err)
		if undoErr != nil {
			return undoErr
		}
		if undone {
			_, eventErr := w.Store.ClaimJobEvent(ctx, db.JobEvent{JobID: job.ID, Kind: kind, Message: refusal.message})
			return eventErr
		}
		err = failWith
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

// checksGateOptOutUnreadableNote is the suffix of a checks-routed review's
// gate refusal when the config file is not valid TOML: no
// checks_remote_gates = "skip" applies then, so the operator learns why an
// opt-out did not hold (#3145).
func checksGateOptOutUnreadableNote(reviewConfig config.ReviewConfig, payload workflow.JobPayload) string {
	if !payload.ReviewChecksRouted {
		return ""
	}
	if err := reviewConfig.ChecksRemoteGatesUnreadable(); err != nil {
		return "; " + err.Error()
	}
	return ""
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
		uploadPolicyMatches(b, config.ReviewChecksRoute{Upload: a.ReviewChecksUpload, UploadExclude: a.ReviewChecksUploadExclude, UploadGateCommand: a.ReviewChecksUploadGate})
}

// checksGatesSkippedNow reports whether payload's repository skips the
// remote gates under the configuration as it reads now: a skip set while the
// refused delivery read its CI is not in the payload, and the next delivery
// admits the review without waiting. Configuration that cannot be read keeps
// the gates, as admission does.
func (w jobWorker) checksGatesSkippedNow(payload workflow.JobPayload) bool {
	if !payload.ReviewChecksRouted {
		return false
	}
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
