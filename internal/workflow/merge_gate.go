package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
)

const (
	// jobRunningEventKind is the durable marker that a job REACHED execution
	// (#1713). Sound on this store's history: zero of 1447 succeeded implement
	// jobs lack it, while effective_runtime is absent on 83.3% of them.
	jobRunningEventKind = "running"

	// GitmootMergeGateContext is the canonical commit-status context for the
	// native merge gate and every observer of its current-head verdict.
	GitmootMergeGateContext            = "gitmoot/merge-gate"
	gitmootNoCIContext                 = "gitmoot/ci"
	mergeGateFamilyAdvisoryEventKind   = "merge_gate_family_advisory"
	mergeGateFamilyUnresolvedEventKind = "merge_gate_family_unresolved"
	// MergeLeaveOpenAutoMergeKillSwitchReason is persisted with a parked task so
	// a later explicit auto_merge=false -> true config flip can re-arm only this
	// operator decision.
	MergeLeaveOpenAutoMergeKillSwitchReason = "native auto-merge is disabled by the repository kill-switch; leave the pull request open for a human merge"
	commitStatusDescriptionMaxRunes         = 140
	mergeQueueLockTTL                       = 30 * time.Minute
	// The initial lease outlives the maximum eight-hour worker context by one
	// hour. Hourly renewal also protects daemon-owned calls without a deadline.
	mergeTaskStateClaimTTL             = 9 * time.Hour
	mergeTaskStateClaimRenewalInterval = time.Hour
	mergeOutcomeConfirmationTimeout    = 30 * time.Second
)

var ErrMergeTaskStateChanged = errors.New("merge task state changed before external merge")

// NativeMergeGateDisabled reports whether the operator handed the merge decision
// to an external gate via GITMOOT_DISABLE_NATIVE_MERGE_GATE (#545). It is the
// single source for that answer: the native gate abstains, and every observer of
// the gate's commit status must stay silent rather than publish a verdict-shaped
// status no Gitmoot code path will ever resolve.
func NativeMergeGateDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GITMOOT_DISABLE_NATIVE_MERGE_GATE"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

type MergeGateGitHub interface {
	GetPullRequest(ctx context.Context, repo github.Repository, number int64) (github.PullRequest, error)
	GetCombinedStatus(ctx context.Context, repo github.Repository, ref string) (github.CombinedStatus, error)
	ListCheckRunsForRef(ctx context.Context, repo github.Repository, ref string) ([]github.PullRequestCheck, error)
	ListPullRequestFiles(ctx context.Context, repo github.Repository, number int64) ([]github.PullRequestFile, error)
	// ListPullRequestCommits lists every commit the pull request carries, so
	// the gate can hold a merge that would land a commit another review
	// rejected (#2755).
	ListPullRequestCommits(ctx context.Context, repo github.Repository, number int64) ([]github.PullRequestCommit, error)
	// ListCompareCommits lists the complete commit range base...head; the
	// gate reads it when the pull request list cannot vouch for completeness.
	ListCompareCommits(ctx context.Context, repo github.Repository, base string, head string) ([]github.PullRequestCommit, error)
	CompareCommits(ctx context.Context, repo github.Repository, base string, head string) (github.CompareResult, error)
	ListPullRequestChecks(ctx context.Context, repo github.Repository, number int64) ([]github.PullRequestCheck, error)
	CreateCommitStatus(ctx context.Context, input github.CommitStatusInput) (github.CommitStatus, error)
	BaseRequiresUpToDateHead(ctx context.Context, repo github.Repository, branch string) (required bool, known bool, err error)
	RequiredStatusCheckContexts(ctx context.Context, repo github.Repository, branch string) (contexts []string, known bool, err error)
	MergePullRequest(ctx context.Context, input github.MergePullRequestInput) (github.MergeResult, error)
}

type MergeGateGit interface {
	WorktreeClean(ctx context.Context) (bool, error)
	UpdateBase(ctx context.Context, remote string, branch string) error
}

type NextTaskEnqueuer interface {
	EnqueueNextTask(ctx context.Context, completedTaskID string) error
}

type WorktreeCleaner interface {
	RemoveWorktree(ctx context.Context, path string) error
}

type PolicyMergeGate struct {
	Store        *db.Store
	GitHub       MergeGateGitHub
	Git          MergeGateGit
	Worktrees    WorktreeCleaner
	NextTasks    NextTaskEnqueuer
	CheckoutPath string
	DeleteBranch bool
	MergeMethod  string
	// AutoMerge permits this native task merge gate to perform a GitHub merge
	// after the mandatory exact-head review and CI gate. False is a kill-switch.
	AutoMerge bool
	// LowRiskOnly narrows AutoMerge (per-repo auto_merge = "low_risk"): a
	// merge without an explicit human request also needs the exact head to be
	// classified level 1 or 2 by ReviewLevel, and no hold label. Every other
	// outcome leaves the pull request open for a human.
	LowRiskOnly bool
	// ReviewLevel returns the review-level decision for repo/pr at headSHA.
	// Required when LowRiskOnly is set; nil fails closed.
	ReviewLevel func(ctx context.Context, repo string, pullRequest int, headSHA string) (reviewlevel.Decision, error)
	// RequireExternalCI hard-blocks a merge whose head reports zero external CI
	// instead of ever stamping the synthetic gitmoot/ci success (#596, layer 3 —
	// the [merge_gate] require_external_ci knob). Default false.
	RequireExternalCI bool
	// MinCIWait is the grace window between the first and second consecutive
	// zero-external observation at the same head before the gate concludes no-CI
	// (#596, layer 1). Zero means use the built-in default (defaultMinCIWait).
	MinCIWait time.Duration
	// MaxCIWait BOUNDS layer 2 (#596): when `.github/workflows/` exists at the head
	// but no external check ever appears (docs-only PRs under paths filters,
	// tag-only / workflow_dispatch-only workflows, or a branch the workflows do not
	// target), the gate stays pending only until MaxCIWait has elapsed with the head
	// unchanged, then falls through to conclude no-CI so such PRs still merge instead
	// of wedging forever. Zero means use the built-in default (defaultMaxCIWait).
	MaxCIWait time.Duration
	// LedgerResolvers is the #1822 ledger's SHARED resolver value, the SAME value
	// the engine holds. Nil resolvers DEGRADE with a recorded note rather than
	// either pretending or blocking, because the ledger's failure mode is "it did
	// not remind you".
	LedgerResolvers LedgerResolvers
	// ReviewCarry decides whether the verdicts at the pull request's last
	// reviewed head stand at a later head that only merged the target branch
	// (#2853, owner decision 610440). Nil carries nothing: every head needs a
	// review of its own.
	ReviewCarry ReviewCarryCheck
	// Clock is injectable for deterministic tests. Nil means time.Now.
	Clock                      func() time.Time
	taskClaimTTL               time.Duration
	taskClaimRenewalInterval   time.Duration
	taskClaimRenewalTicks      func(context.Context, time.Duration) <-chan time.Time
	afterTaskClaimRenewal      func()
	outcomeConfirmationTimeout time.Duration
	// lowRiskRequiresCI is set by Evaluate for a LowRiskOnly automatic merge:
	// a head with no external CI stays manual (no synthetic gitmoot/ci).
	lowRiskRequiresCI bool
	// carryRequiresCI is set for a CI evaluation whose review evidence was
	// carried from an earlier head (#2853): the carry needs CI that ran and
	// passed at the head, so a no-CI head never receives gitmoot/ci for it.
	carryRequiresCI bool
}

// defaultMinCIWait is the built-in grace window used when MinCIWait is unset. It
// mirrors config.DefaultMinCIWait; the workflow package keeps its own copy to
// avoid a config import cycle.
const defaultMinCIWait = 60 * time.Second

// defaultMaxCIWait is the built-in upper bound for layer 2 (workflow-awareness)
// used when MaxCIWait is unset. It mirrors config.DefaultMaxCIWait. It is
// deliberately wide (GitHub Actions creates a check-run within seconds even when
// the run itself is slow, so the only way to stay empty this long is that the
// workflows genuinely do not run for this head), yet finite so a workflow-present
// repo whose workflows never trigger for a given PR still merges.
const defaultMaxCIWait = 10 * time.Minute

func (g PolicyMergeGate) now() time.Time {
	if g.Clock != nil {
		return g.Clock()
	}
	return time.Now().UTC()
}

func (g PolicyMergeGate) minCIWait() time.Duration {
	if g.MinCIWait > 0 {
		return g.MinCIWait
	}
	return defaultMinCIWait
}

func (g PolicyMergeGate) maxCIWait() time.Duration {
	if g.MaxCIWait > 0 {
		return g.MaxCIWait
	}
	return defaultMaxCIWait
}

func (g PolicyMergeGate) taskStateClaimTTL() time.Duration {
	if g.taskClaimTTL > 0 {
		return g.taskClaimTTL
	}
	return mergeTaskStateClaimTTL
}

func (g PolicyMergeGate) taskStateClaimRenewalInterval() time.Duration {
	if g.taskClaimRenewalInterval > 0 {
		return g.taskClaimRenewalInterval
	}
	return mergeTaskStateClaimRenewalInterval
}

func (g PolicyMergeGate) taskStateClaimRenewalTickSource(ctx context.Context, interval time.Duration) <-chan time.Time {
	if g.taskClaimRenewalTicks != nil {
		return g.taskClaimRenewalTicks(ctx, interval)
	}
	out := make(chan time.Time)
	go func() {
		defer close(out)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case tick := <-ticker.C:
				select {
				case out <- tick:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

func (g PolicyMergeGate) startTaskStateClaimRenewal(taskID, token string) func() error {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		ticks := g.taskStateClaimRenewalTickSource(ctx, g.taskStateClaimRenewalInterval())
		var lastErr error
		for {
			select {
			case _, ok := <-ticks:
				if !ok {
					if ctx.Err() != nil {
						done <- lastErr
					} else {
						done <- errors.Join(lastErr, errors.New("task claim renewal clock stopped"))
					}
					return
				}
				renewed, err := g.Store.RenewTaskStateClaim(context.Background(), taskID, token, g.taskStateClaimTTL())
				if err != nil {
					lastErr = fmt.Errorf("renew task state claim: %w", err)
					continue
				}
				if !renewed {
					done <- fmt.Errorf("%w: durable task claim for %s expired or changed owners", ErrMergeTaskStateChanged, taskID)
					return
				}
				lastErr = nil
				if g.afterTaskClaimRenewal != nil {
					g.afterTaskClaimRenewal()
				}
			case <-ctx.Done():
				done <- lastErr
				return
			}
		}
	}()
	return func() error {
		cancel()
		return <-done
	}
}

func (g PolicyMergeGate) mergeOutcomeConfirmationTimeout() time.Duration {
	if g.outcomeConfirmationTimeout > 0 {
		return g.outcomeConfirmationTimeout
	}
	return mergeOutcomeConfirmationTimeout
}

// workflowAwareGitHub is an OPTIONAL capability the merge gate probes for on its
// GitHub client (#596, layer 2). The real *github.GhClient implements it; a
// client that does not is treated as "workflows unknown", which fails safe
// toward the grace path (never toward an instant no-CI stamp).
type workflowAwareGitHub interface {
	WorkflowsExistAtRef(ctx context.Context, repo github.Repository, ref string) (bool, error)
}

// mergeQueueAwareGitHub is an OPTIONAL capability. A readable active merge
// queue rule lets the gate refuse its direct-merge path before making a write.
// Clients without it retain the existing authoritative merge attempt.
type mergeQueueAwareGitHub interface {
	BaseMergeQueueRule(ctx context.Context, repo github.Repository, branch string) (github.MergeQueueRule, bool, bool, error)
}

// ledgerScope binds the gate's SHARED resolvers. It is the SAME value and the
// SAME binding call the review brief uses (Engine.ledgerScopeFor), which is why
// the two cannot demand different obligation sets. Round 2 and round 3 both
// wedged on that divergence while comments asserted the equality, so it is one
// construction now rather than two plus a promise (#1850 round 3 item 1).
//
// TaskID travels as DATA and never as a store call: TestMergeGateStoreAccessSurface
// pins the gate's *db.Store surface as a firewall, and an audit note is not
// worth widening it.
func (g PolicyMergeGate) ledgerScope(request MergeRequest) LedgerScope {
	scope := g.LedgerResolvers.ScopeFor(request.Repo, request.PullRequest, request.TaskID)
	// #1969: the declaration travels as DATA on the scope, and the LEDGER does
	// the writing, because the gate's *db.Store surface is a deliberate firewall
	// pinned by TestMergeGateStoreAccessSurface. My first version called
	// AddTaskEvent from the gate and that test caught it: the allowlist exists so
	// display-plane evidence cannot decide merges, and adding a write to it
	// casually is how that erodes. The scope already carries TaskID and Degraded
	// for exactly this reason.
	scope.FindingsAdvisory = request.FindingsAdvisory
	scope.Repo = request.Repo
	return scope
}

func (g PolicyMergeGate) Evaluate(ctx context.Context, request MergeRequest) (MergeDecision, error) {
	// An explicit operator kill-switch remains before validation and every
	// GitHub/local-store operation except terminal recovery. Recovery re-reads
	// the forge and may only finish an already-merged pull request.
	if !g.AutoMerge && !request.HumanMergeRequested && !request.TerminalRecoveryOnly {
		return MergeDecision{LeaveOpen: true, Reason: PlainReason(MergeLeaveOpenAutoMergeKillSwitchReason)}, nil
	}
	if g.LowRiskOnly && !request.HumanMergeRequested {
		// A low-risk auto-merge needs real CI on the head: a no-CI head stays
		// manual instead of receiving the synthetic gitmoot/ci success.
		g.lowRiskRequiresCI = true
	}
	if request.PullRequestDraftUnknown && !request.TerminalRecoveryOnly {
		return MergeDecision{LeaveOpen: true, Reason: PlainReason("pull request draft state is unknown")}, nil
	}
	if request.PullRequestDraft && !request.TerminalRecoveryOnly {
		return MergeDecision{LeaveOpen: true, Reason: PlainReason("pull request is draft")}, nil
	}
	if err := g.validate(); err != nil {
		return MergeDecision{}, err
	}
	repo, err := parseRepoFullName(request.Repo)
	if err != nil {
		return MergeDecision{}, err
	}
	if request.PullRequest <= 0 {
		return MergeDecision{}, errors.New("merge gate pull request number is required")
	}
	pr, err := g.GitHub.GetPullRequest(ctx, repo, int64(request.PullRequest))
	if err != nil {
		return MergeDecision{}, err
	}
	if !pullRequestMerged(pr) && strings.TrimSpace(pr.State) == "closed" &&
		strings.TrimSpace(request.TaskID) != "" && strings.TrimSpace(request.ExpectedTaskState) != "" {
		released, _, releaseErr := g.Store.ReleaseRetainedTaskStateClaim(ctx,
			request.TaskID, request.ExpectedTaskState, db.TaskStateClaimKindExternalMergeUncertain)
		if releaseErr != nil {
			return MergeDecision{}, fmt.Errorf("resolve retained task claim after authoritative non-merged observation: %w", releaseErr)
		}
		if released {
			log.Printf("merge gate released retained external merge claim for task %s after pull request #%d reached a terminal non-merge state",
				request.TaskID, request.PullRequest)
		}
	}
	if request.TerminalRecoveryOnly && !pullRequestMerged(pr) {
		return MergeDecision{
			Deferred:   true,
			BlockClass: MergeBlockTransient,
			Reason:     PlainReason("authoritative pull request re-read has not confirmed a merge"),
		}, nil
	}
	headSHA := strings.TrimSpace(pr.HeadSHA)
	if headSHA == "" {
		reason, reasonErr := GateMissReason("merge gate", "pull request head SHA is missing", "")
		if reasonErr != nil {
			return MergeDecision{}, reasonErr
		}
		return g.gateMiss(reason), nil
	}
	reviewHead := headSHA
	if !pullRequestMerged(pr) && strings.TrimSpace(pr.State) != "closed" {
		// The head whose review verdicts decide this merge: headSHA, or the
		// last reviewed head when its verdicts carry to headSHA (#2853). The
		// review gate and the shared-commit gate read it; CI, the commit range
		// and the merge itself stay at headSHA.
		reviewHead, err = g.carriedReviewHead(ctx, request, pr.BaseSHA, headSHA)
		if err != nil {
			return MergeDecision{}, err
		}
		pendingDecision, isPending, reason, err := g.reviewAndCIGateMiss(ctx, repo, request, pr.BaseRef, reviewHead, headSHA)
		if err != nil {
			return MergeDecision{}, err
		}
		if isPending {
			// CI is still resolving (a check is genuinely in flight, or we're
			// within the #596 Actions-creation-lag grace window) - this is not a
			// policy miss, so retry silently on the next poll instead of parking
			// and escalating.
			return pendingDecision, nil
		}
		if !reason.IsZero() {
			return g.gateMiss(reason), nil
		}
	}
	lowRiskLevel := ""
	if g.LowRiskOnly && !request.HumanMergeRequested && !pullRequestMerged(pr) && strings.TrimSpace(pr.State) != "closed" {
		level, reason := g.lowRiskAutoMergeLevel(ctx, request, pr, headSHA)
		if reason != "" {
			return MergeDecision{LeaveOpen: true, Reason: PlainReason(LowRiskAutoMergeLeaveOpenPrefix + reason)}, nil
		}
		lowRiskLevel = level
	}
	if !pullRequestMerged(pr) && strings.TrimSpace(pr.State) != "closed" {
		// #2755: the shared-commit review gate runs only after review, CI and
		// low-risk eligibility pass, so an earlier refusal (a hold label's
		// leave-open among them) keeps its own reason and costs no listing.
		decision, held, err := g.sharedCommitGateDecision(ctx, repo, request, pr.BaseSHA, headSHA, reviewHead)
		if err != nil || held {
			return decision, err
		}
	}
	if !pullRequestMerged(pr) && strings.TrimSpace(pr.State) != "closed" {
		if queueAware, ok := g.GitHub.(mergeQueueAwareGitHub); ok {
			rule, required, known, err := queueAware.BaseMergeQueueRule(ctx, repo, pr.BaseRef)
			if err != nil {
				return MergeDecision{}, err
			}
			if known && required {
				ruleset := "an active repository ruleset"
				if rule.RulesetID > 0 {
					ruleset = fmt.Sprintf("repository ruleset %d", rule.RulesetID)
				}
				reason, reasonErr := GateMissReason(
					"repository merge rule",
					fmt.Sprintf("%s requires GitHub's merge queue and refuses Gitmoot's direct merge, including `--admin`. Remedy: enqueue PR #%d through GitHub's merge queue", ruleset, request.PullRequest),
					headSHA,
				)
				if reasonErr != nil {
					return MergeDecision{}, reasonErr
				}
				return g.gateMiss(reason), nil
			}
		}
	}
	releaseCheckoutLock, err := g.acquireLocalCheckoutMutationLock(ctx, request)
	if err != nil {
		var blocked BlockedError
		if errors.As(err, &blocked) {
			return MergeDecision{}, fmt.Errorf("merge gate checkout is busy: %s", blocked.Reason)
		}
		return MergeDecision{}, err
	}
	if releaseCheckoutLock != nil {
		defer func() {
			_ = releaseCheckoutLock(context.Background())
		}()
	}
	if pullRequestMerged(pr) {
		if strings.TrimSpace(request.TaskID) != "" && strings.TrimSpace(request.ExpectedTaskState) != "" {
			if _, _, err := g.Store.RecoverClaimedTaskState(ctx, request.TaskID, string(TaskMerged),
				"pull_request_merged", fmt.Sprintf("recovered merged pull request #%d from durable PR-state claim", request.PullRequest)); err != nil {
				return MergeDecision{}, err
			}
		}
		return g.finishMerged(ctx, request, pr, strings.TrimSpace(pr.MergeSHA))
	}
	if strings.TrimSpace(pr.State) == "closed" {
		return g.block(ctx, request, headSHA, "pull request is closed without being merged", MergeBlockQuality)
	}
	if g.Git != nil {
		clean, err := g.Git.WorktreeClean(ctx)
		if err != nil {
			return MergeDecision{}, err
		}
		if !clean {
			return g.block(ctx, request, headSHA, "local worktree is not clean", MergeBlockTransient)
		}
	}
	releaseMergeQueueLock, err := g.acquireMergeQueueLock(ctx, request, pr)
	if err != nil {
		var pending mergePending
		if errors.As(err, &pending) {
			return g.pending(ctx, request, headSHA, pending.reason)
		}
		return MergeDecision{}, err
	}
	defer func() {
		_ = releaseMergeQueueLock(context.Background())
	}()
	if decision, handled, err := g.ensureBranchFresh(ctx, repo, request, pr, headSHA); err != nil {
		return MergeDecision{}, err
	} else if handled {
		return decision, nil
	}
	// #2074 review, P1. THE GATE REQUIRES MERGEABILITY POSITIVELY, and nil is not
	// a weak no - it is NOT YET KNOWN. The previous test refused only an explicit
	// false, so a pull request whose comparison was already up to date - status
	// "ahead" or "identical", where ensureBranchFresh returns unhandled and the
	// new behind-branch guard never runs - reached
	// executePullRequestMergeFenced with mergeability GitHub had not computed.
	//
	// The two cases are answered differently:
	//
	//   nil   -> PENDING. GitHub computes mergeability asynchronously, so this is
	//            normal moments after a base move and resolves on the next poll.
	//            Blocking would turn an ordinary race into an operator ticket.
	//   false -> BLOCK. A real conflict, transient because a push can fix it.
	if pr.Mergeable == nil {
		return g.pending(ctx, request, headSHA, "GitHub has not determined pull request mergeability yet; daemon will retry")
	}
	if !*pr.Mergeable {
		return g.block(ctx, request, headSHA, "pull request is not mergeable; rebase or update the branch", MergeBlockTransient)
	}
	if required, reconciled, holdDetail, err := ensureWorkloadModeReconciled(ctx, g.Store, g.GitHub, repo, int64(request.PullRequest), headSHA); err != nil {
		return MergeDecision{}, err
	} else if required && !reconciled {
		return g.pending(ctx, request, headSHA, holdDetail)
	}
	mergeCtx := ctx
	if reviewHead != headSHA {
		// #2853: the carried verdict decides only while no review of the head
		// was asked for. Under the carry fence, re-read the head's review
		// claims and job rows at the merge boundary, so a review requested
		// while the gate ran its git proof and CI reads decides instead, even
		// one still dispatching with no job row yet; and a request arriving
		// after this read sees the fence and does not dispatch (see
		// db.ReviewCarryFence).
		release, err := g.fenceCarriedMerge(ctx, request, reviewHead, headSHA)
		if err != nil {
			var pending mergePending
			if errors.As(err, &pending) {
				return g.pending(ctx, request, headSHA, pending.reason)
			}
			return MergeDecision{}, err
		}
		defer release()
		var cancel context.CancelFunc
		mergeCtx, cancel = context.WithTimeout(ctx, reviewCarryMergeTimeout)
		defer cancel()
	}
	result, err := g.executePullRequestMergeFenced(mergeCtx, request, github.MergePullRequestInput{
		Repo:            repo,
		Number:          int64(request.PullRequest),
		Method:          mergeMethod(g.MergeMethod),
		Subject:         mergeSubject(request, pr),
		Body:            "Merged by Gitmoot after policy gate passed.",
		MatchHeadCommit: headSHA,
		DeleteBranch:    g.DeleteBranch,
	})
	if err != nil {
		return MergeDecision{}, err
	}
	if !result.Merged {
		reason := strings.TrimSpace(result.Message)
		if reason == "" {
			reason = "pull request merge is pending"
		}
		return g.pending(ctx, request, headSHA, reason)
	}
	// The merge is already durable. This status is observability and cannot
	// retroactively turn a completed merge into an error.
	_, _ = g.GitHub.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        repo,
		SHA:         headSHA,
		State:       "success",
		Context:     GitmootMergeGateContext,
		Description: "Gitmoot merge gate passed",
	})
	decision, err := g.finishMerged(ctx, request, pr, strings.TrimSpace(result.SHA))
	if err == nil && decision.Merged {
		decision.ReviewLevel = lowRiskLevel
		if lowRiskLevel != "" {
			decision.MergedHeadSHA = headSHA
		}
	}
	return decision, err
}

// LowRiskAutoMergeLeaveOpenPrefix starts every leave-open reason of the
// per-repo auto_merge = "low_risk" policy, so seats can tell which condition
// kept the pull request open.
const LowRiskAutoMergeLeaveOpenPrefix = "low-risk auto-merge left the pull request open for a human merge: "

// lowRiskHoldLabels are pull request labels an owner or seat sets to keep a
// low-risk head from merging automatically.
var lowRiskHoldLabels = []string{"hold", "do-not-merge", "do not merge"}

// lowRiskAutoMergeLevel returns the exact-head level that permits a low-risk
// auto-merge, or a non-empty reason naming the failed condition. It runs only
// after the exact-head review and real external CI gate passed.
func (g PolicyMergeGate) lowRiskAutoMergeLevel(ctx context.Context, request MergeRequest, pr github.PullRequest, headSHA string) (string, string) {
	if reviewlevel.AlwaysReviewRepo(request.Repo) {
		return "", fmt.Sprintf("%s always requires review before merge and cannot opt in", strings.TrimSpace(request.Repo))
	}
	if pr.Draft {
		return "", "pull request is draft"
	}
	for _, label := range pr.Labels {
		for _, hold := range lowRiskHoldLabels {
			if strings.EqualFold(strings.TrimSpace(label.Name), hold) {
				return "", fmt.Sprintf("hold label %q is set", label.Name)
			}
		}
	}
	if g.ReviewLevel == nil {
		return "", "review-level classifier is not configured"
	}
	decision, err := g.ReviewLevel(ctx, request.Repo, request.PullRequest, headSHA)
	if err != nil {
		return "", fmt.Sprintf("review level unavailable at head %s: %v", headSHA, err)
	}
	if !strings.EqualFold(strings.TrimSpace(decision.HeadSHA), headSHA) {
		return "", fmt.Sprintf("review level was classified at head %s, not the current head %s", strings.TrimSpace(decision.HeadSHA), headSHA)
	}
	switch decision.Level {
	case reviewlevel.LevelNoReview, reviewlevel.LevelBackground:
		return decision.Level, ""
	case reviewlevel.LevelRequired:
		return "", fmt.Sprintf("head %s is level 3 (%s: %s)", headSHA, decision.Source, decision.Reason)
	default:
		return "", fmt.Sprintf("head %s has unknown review level %q", headSHA, decision.Level)
	}
}

func (g PolicyMergeGate) gateMiss(reason MergeReason) MergeDecision {
	// The kind IS the escalation signal: a gate miss escalates because it is one.
	// EscalateMergeGateMiss used to say the same thing a second time, and at :158 the
	// two had already drifted apart -- which is what two representations of one fact
	// always eventually do (#1381).
	return MergeDecision{LeaveOpen: true, Reason: reason}
}

// reviewAndCIGateMiss evaluates the exact-head review-clean and CI-green gate,
// independent of ReviewOptional (#1114 closes the review-required bypass that
// let a repo with no reviewer-capable agent skip review entirely - see
// mergeGateReviewRequired). isPending=true means CI is still resolving (a check
// is genuinely in flight, or evaluation is within the #596 Actions-creation-lag
// grace window preserved by ensureStatuses/concludeNoExternalCI) - this is not a
// policy miss; the caller must return pendingDecision as-is without escalating.
// A non-empty reason with isPending=false means review and/or CI were evaluated
// to completion and at least one is missing, stale, or failed - the caller
// escalates. Both zero-value means the gate is clean. baseRef is the pull
// request's base branch; evaluateStatuses consults its protection (#2605).
func (g PolicyMergeGate) reviewAndCIGateMiss(ctx context.Context, repo github.Repository, request MergeRequest, baseRef string, reviewHead string, headSHA string) (pendingDecision MergeDecision, isPending bool, reason MergeReason, err error) {
	var miss MergeReason
	// reviewHead is headSHA or the earlier head whose verdicts carry to it
	// (#2853); CI is always read at headSHA itself.
	if reviewErr := g.ensureReviewEvidence(ctx, request, reviewHead, headSHA); reviewErr != nil {
		var pending mergePending
		if errors.As(reviewErr, &pending) {
			decision, dErr := g.pending(ctx, request, headSHA, pending.reason)
			return decision, true, MergeReason{}, dErr
		}
		var missErr error
		miss, missErr = miss.WithGateMiss("review gate", reviewErr.Error(), headSHA)
		if missErr != nil {
			return MergeDecision{}, false, MergeReason{}, missErr
		}
	}
	ciGate := g
	ciGate.carryRequiresCI = reviewHead != headSHA
	ciErr := ciGate.ensureStatuses(ctx, repo, int64(request.PullRequest), baseRef, headSHA)
	if ciErr != nil {
		var pending mergePending
		if errors.As(ciErr, &pending) {
			decision, dErr := g.pending(ctx, request, headSHA, pending.reason)
			return decision, true, MergeReason{}, dErr
		}
		var missErr error
		miss, missErr = miss.WithGateMiss("CI gate", ciErr.Error(), headSHA)
		if missErr != nil {
			return MergeDecision{}, false, MergeReason{}, missErr
		}
	}
	return MergeDecision{}, false, miss, nil
}

// sharedCommitGateDecision runs the shared-commit review gate (#2755) for every
// merge path through Evaluate - the ordinary gate, the per-repo low-risk gate
// and a human merge request. held=false means no carried commit is held. A
// commit list or range that cannot be read yet is a pending decision retried
// on the next poll; any other refusal is a SharedCommitReviewGate miss. baseSHA
// is the evaluated base commit the complete commit range is pinned to when
// GitHub's list cannot vouch for it.
func (g PolicyMergeGate) sharedCommitGateDecision(ctx context.Context, repo github.Repository, request MergeRequest, baseSHA string, headSHA string, reviewHead string) (MergeDecision, bool, error) {
	sharedErr := g.ensureNoUnresolvedSharedChangesRequested(ctx, repo, request, baseSHA, headSHA, reviewHead)
	if sharedErr == nil {
		return MergeDecision{}, false, nil
	}
	var pending mergePending
	if errors.As(sharedErr, &pending) {
		decision, err := g.pending(ctx, request, headSHA, pending.reason)
		return decision, true, err
	}
	reason, err := GateMissReason(SharedCommitReviewGate, sharedErr.Error(), headSHA)
	if err != nil {
		return MergeDecision{}, true, err
	}
	return g.gateMiss(reason), true, nil
}

// pullRequestCommitListCap is the most commits GitHub's pull request commit
// list returns; a list that long may be truncated.
const pullRequestCommitListCap = 250

// ensureNoUnresolvedSharedChangesRequested holds a merge of the pull request
// while any commit it carries is the head of an unanswered changes_requested
// verdict (#2755; unresolvedSharedChangesRequested owns the semantics).
//
// The pull request commit list is complete only when it contains the head
// being merged and is shorter than GitHub's 250-commit cap. Otherwise the gate
// also reads the complete range base...head, pinned to the evaluated base and
// head, from the paginated compare endpoint, and checks the union of both:
// a commit GitHub listed is never discarded (after a same-head retarget the
// list may reflect a new base the pinned range does not), so the range can
// only add holds. It fails closed: a list or range that cannot be read is a
// pending hold retried on the next poll, and a head in neither (or no base to
// pin to) refuses.
//
// reviewHead is the head whose verdicts the review gate read: headSHA, or the
// earlier head they were carried from (#2853). The merging pull request's own
// objections are judged against it, as the review gate judged them; the commit
// range is always the one that reaches headSHA.
func (g PolicyMergeGate) ensureNoUnresolvedSharedChangesRequested(ctx context.Context, repo github.Repository, request MergeRequest, baseSHA string, headSHA string, reviewHead string) error {
	listed, err := g.GitHub.ListPullRequestCommits(ctx, repo, int64(request.PullRequest))
	if err != nil {
		return mergePending{reason: fmt.Sprintf("cannot list the commits of pull request #%d to check them against changes_requested reviews (%v); holding the merge until they can be read", request.PullRequest, err)}
	}
	commits, headListed := normalizedCommitSHAs(listed, headSHA)
	if !headListed || len(listed) >= pullRequestCommitListCap {
		baseSHA = strings.TrimSpace(baseSHA)
		if baseSHA == "" {
			return fmt.Errorf("the commit list of pull request #%d (%d commits) is not provably complete and the base commit is unknown, so its carried commits cannot be checked against changes_requested reviews", request.PullRequest, len(listed))
		}
		ranged, err := g.GitHub.ListCompareCommits(ctx, repo, baseSHA, headSHA)
		if err != nil {
			return mergePending{reason: fmt.Sprintf("cannot read the complete commit range %s...%s of pull request #%d to check it against changes_requested reviews (%v); holding the merge until it can be read", baseSHA, headSHA, request.PullRequest, err)}
		}
		rangeCommits, headInRange := normalizedCommitSHAs(ranged, headSHA)
		if !headListed && !headInRange {
			return fmt.Errorf("neither the commit list (%d commits) nor the complete commit range %s...%s (%d commits) of pull request #%d contains the head being merged, so its carried commits cannot be checked against changes_requested reviews", len(listed), baseSHA, headSHA, len(ranged), request.PullRequest)
		}
		commits = append(commits, rangeCommits...)
	}
	// #2755: a READ of decision-plane rows, review verdicts and their heads,
	// the same evidence the review gate reads through ListJobs.
	jobs, err := g.Store.ListReviewJobsAtHeads(ctx, request.Repo, commits)
	if err != nil {
		return fmt.Errorf("read review verdicts at the commits of pull request #%d: %w", request.PullRequest, err)
	}
	held, err := unresolvedSharedChangesRequested(jobs, request.Repo, request.PullRequest, reviewHead, commits, request.ReviewBlockingSeverity)
	if err != nil {
		return err
	}
	if len(held) > 0 {
		return errors.New(sharedChangesRequestedCause(held, request.PullRequest))
	}
	return nil
}

func normalizedCommitSHAs(listed []github.PullRequestCommit, headSHA string) ([]string, bool) {
	head := normalizedSHA(headSHA)
	commits := make([]string, 0, len(listed))
	headListed := false
	for _, commit := range listed {
		sha := normalizedSHA(commit.SHA)
		headListed = headListed || sha == head
		commits = append(commits, sha)
	}
	return commits, headListed
}

// executePullRequestMergeFenced durably claims the task's expected state before
// the irreversible GitHub merge. The active lease renews while the external
// call is in flight. Accepted queued merges and outcomes that cannot be
// confirmed remain fenced without expiry until a later authoritative merged or
// terminal non-merge observation resolves them.
func (g PolicyMergeGate) executePullRequestMergeFenced(ctx context.Context, request MergeRequest, input github.MergePullRequestInput) (github.MergeResult, error) {
	expectedState := strings.TrimSpace(request.ExpectedTaskState)
	taskID := strings.TrimSpace(request.TaskID)
	if expectedState == "" || taskID == "" {
		return executePullRequestMerge(ctx, g.GitHub, input)
	}
	token, claimed, currentState, err := g.Store.ClaimTaskState(
		ctx, taskID, expectedState, db.TaskStateClaimKindExternalMerge, g.taskStateClaimTTL())
	if err != nil {
		return github.MergeResult{}, err
	}
	if !claimed {
		return github.MergeResult{}, fmt.Errorf("%w: task %s expected %q, current %q",
			ErrMergeTaskStateChanged, taskID, expectedState, currentState)
	}
	stopRenewal := g.startTaskStateClaimRenewal(taskID, token)
	result, mergeErr := executePullRequestMerge(ctx, g.GitHub, input)
	renewalErr := stopRenewal()

	if mergeErr != nil {
		confirmedPR, confirmationErr := g.confirmExternalMergeOutcome(ctx, input)
		switch {
		case confirmationErr == nil && pullRequestMerged(confirmedPR):
			result = github.MergeResult{Merged: true, SHA: strings.TrimSpace(confirmedPR.MergeSHA)}
			mergeErr = nil
		case confirmationErr == nil && strings.TrimSpace(confirmedPR.State) == "closed":
			releaseErr := g.Store.ReleaseTaskStateClaim(ctx, taskID, token)
			return result, errors.Join(mergeErr, renewalErr, releaseErr)
		default:
			retained, retainErr := g.Store.RetainTaskStateClaim(ctx, taskID, token,
				expectedState, db.TaskStateClaimKindExternalMergeUncertain)
			outcomeErr := errors.Join(mergeErr, renewalErr, retainErr)
			if confirmationErr != nil {
				outcomeErr = errors.Join(outcomeErr, fmt.Errorf("confirm external merge outcome: %w", confirmationErr))
			}
			if !retained {
				return result, fmt.Errorf("external merge outcome is unresolved and durable task ownership could not be retained: %w",
					errors.Join(outcomeErr, ErrMergeTaskStateChanged))
			}
			if confirmationErr == nil {
				return result, fmt.Errorf("external merge returned an error while the pull request remains open; durable task ownership retained for reconciliation: %w",
					outcomeErr)
			}
			return result, fmt.Errorf("external merge outcome is ambiguous; durable task ownership retained for reconciliation: %w",
				outcomeErr)
		}
	}
	if !result.Merged {
		retained, retainErr := g.Store.RetainTaskStateClaim(ctx, taskID, token,
			expectedState, db.TaskStateClaimKindExternalMergeUncertain)
		if !retained {
			return result, fmt.Errorf("external merge is pending and durable task ownership could not be retained: %w",
				errors.Join(renewalErr, retainErr, ErrMergeTaskStateChanged))
		}
		if renewalErr != nil {
			log.Printf("merge gate retained pending task %s after claim renewal warning: %v", taskID, renewalErr)
		}
		return result, nil
	}
	changed, currentState, err := g.Store.CompleteTaskStateClaim(ctx, taskID, token,
		string(TaskMerged), "pull_request_merged",
		fmt.Sprintf("merged pull request #%d while holding durable PR-state claim", request.PullRequest))
	if err != nil {
		return result, fmt.Errorf("external merge succeeded but task %s claim completion failed: %w", taskID, err)
	}
	if !changed {
		return result, fmt.Errorf("external merge succeeded but %w: task %s expected %q, current %q",
			ErrMergeTaskStateChanged, taskID, expectedState, currentState)
	}
	if renewalErr != nil {
		log.Printf("merge gate completed task %s after claim renewal warning: %v", taskID, renewalErr)
	}
	return result, nil
}

func (g PolicyMergeGate) confirmExternalMergeOutcome(ctx context.Context, input github.MergePullRequestInput) (github.PullRequest, error) {
	confirmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.mergeOutcomeConfirmationTimeout())
	defer cancel()
	return g.GitHub.GetPullRequest(confirmCtx, input.Repo, input.Number)
}

// executePullRequestMerge is the single low-level GitHub merge call of the
// native policy merge gate.
func executePullRequestMerge(ctx context.Context, client interface {
	MergePullRequest(context.Context, github.MergePullRequestInput) (github.MergeResult, error)
}, input github.MergePullRequestInput) (github.MergeResult, error) {
	return client.MergePullRequest(ctx, input)
}

func (g PolicyMergeGate) finishMerged(ctx context.Context, request MergeRequest, pr github.PullRequest, mergeSHA string) (MergeDecision, error) {
	if err := g.recordMerged(ctx, request, pr, mergeSHA); err != nil {
		return MergeDecision{}, err
	}
	branch := strings.TrimSpace(pr.HeadRef)
	if branch == "" {
		branch = strings.TrimSpace(request.Branch)
	}
	if _, err := RecordPullRequestWorkflowTransition(ctx, g.Store, PullRequestEvent{
		Repo:        request.Repo,
		Branch:      branch,
		PullRequest: request.PullRequest,
	}, PullRequestJournalMerged); err != nil {
		// The GitHub merge and local PR record are already durable. Journaling is
		// observability only and must never turn a successful merge into a failure
		// or alter its MergeDecision.
		log.Printf("WARNING: workflow journal PR-merged breadcrumb failed for %s#%d: %v", request.Repo, request.PullRequest, err)
	}
	postMergeWarnings := []string{}
	if err := g.cleanupTaskWorktree(ctx, request, pr.HeadRef); err != nil {
		postMergeWarnings = append(postMergeWarnings, "cleanup PR worktree: "+err.Error())
	}
	if g.Git != nil && strings.TrimSpace(pr.BaseRef) != "" {
		if err := g.Git.UpdateBase(ctx, "origin", pr.BaseRef); err != nil {
			postMergeWarnings = append(postMergeWarnings, "update base: "+err.Error())
		}
	}
	if g.NextTasks != nil {
		if err := g.NextTasks.EnqueueNextTask(ctx, request.TaskID); err != nil {
			postMergeWarnings = append(postMergeWarnings, "enqueue next PR: "+err.Error())
		}
	}
	reason := "merged"
	if len(postMergeWarnings) > 0 {
		reason = "merged with post-merge warnings: " + strings.Join(postMergeWarnings, "; ")
		_ = g.Store.UpsertMergeGate(ctx, db.MergeGate{RepoFullName: request.Repo, PullRequest: int64(request.PullRequest), State: "merged", Reason: reason})
	}
	return MergeDecision{Ready: true, Merged: true, MergeCommitSHA: mergeSHA, Reason: PlainReason(reason)}, nil
}

// mergeApprovalEvidenceEvent records, on the approving review job, the
// execution provenance of the verdict that authorised a merge.
const mergeApprovalEvidenceEvent = "merge_gate_approval_evidence"

// recordApprovalEvidence makes the executed/static-only distinction VISIBLE
// where merges are decided (#1839).
//
// Without this the distinction was durable JSON inside jobs.result and nothing
// more: a review caught that EvidenceWasExecuted had exactly one production
// caller - the result check that deliberately ignores it for static_only - so
// the gate behaved identically for a verdict that ran the suite and one that
// could not run anything. The claim that the gate consumed the field named a
// consumer that did not exist. This is that consumer.
//
// It records rather than REFUSES on purpose. A static-only verdict is a
// legitimate verdict, and refusing merges on it would be a policy change with
// a fleet-wide blast radius that belongs to whoever owns merge policy, not to
// the change that added the field. What must not happen is a merge whose record
// cannot say which kind of review authorised it.
//
// Best effort: losing the annotation must never fail a merge that the gate has
// otherwise approved.
func (g PolicyMergeGate) recordApprovalEvidence(ctx context.Context, job db.Job, payload JobPayload) {
	if g.Store == nil || payload.Result == nil || strings.TrimSpace(job.ID) == "" {
		return
	}
	evidence := strings.TrimSpace(payload.Result.Evidence)
	if evidence == "" {
		evidence = EvidenceStaticOnly
	}
	detail := "executed"
	if !EvidenceWasExecuted(*payload.Result) {
		detail = "NOT executed - this approval's claims were not produced by running anything"
		// #1817: SAY WHETHER THE REVIEWER ACTUALLY CLAIMED THIS. An omitted
		// evidence field normalises to static_only, so without this the record
		// reads identically for a reviewer that honestly reported running nothing
		// and one that has never emitted the field - and the second group is 93%
		// of succeeded reviews on this store. Anyone reading these rows to decide
		// whether a static-only refusal is safe needs the two separated.
		if EvidenceWasDeclared(*payload.Result) {
			detail += "; the reviewer declared this"
		} else {
			detail += "; the reviewer declared NO evidence mode, so this is the safe default rather than a claim"
		}
	}
	// IF ABSENT, because ensureFinalReviewCaptured runs on EVERY merge-gate
	// pass: a PR pending on CI is re-evaluated on every poll, so AddJobEvent
	// grew one row per poll rather than one per approval. Measured at five
	// rows for five evaluations of a single approval, against a store that
	// already has documented job_events volume pain.
	_ = g.Store.AddJobEventIfAbsent(ctx, db.JobEvent{
		JobID: job.ID,
		Kind:  mergeApprovalEvidenceEvent,
		Message: fmt.Sprintf("approval by %s at %s: evidence=%s (%s)",
			effectiveReviewerIdentityName(job, payload), strings.TrimSpace(payload.HeadSHA), evidence, detail),
	})
}

func (g PolicyMergeGate) cleanupTaskWorktree(ctx context.Context, request MergeRequest, headBranch string) error {
	if g.Worktrees == nil || strings.TrimSpace(request.TaskID) == "" {
		return nil
	}
	task, err := g.Store.GetTask(ctx, request.TaskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	path := strings.TrimSpace(task.WorktreePath)
	if path == "" {
		return nil
	}
	if strings.TrimSpace(task.RepoFullName) != "" && task.RepoFullName != request.Repo {
		return fmt.Errorf("task %s belongs to repo %s, not %s", request.TaskID, task.RepoFullName, request.Repo)
	}
	expectedBranch := strings.TrimSpace(request.Branch)
	if expectedBranch == "" {
		expectedBranch = strings.TrimSpace(headBranch)
	}
	if strings.TrimSpace(task.Branch) != "" && task.Branch != expectedBranch {
		return fmt.Errorf("task %s branch is %s, not merged branch %s", request.TaskID, task.Branch, expectedBranch)
	}
	if err := g.Worktrees.RemoveWorktree(ctx, path); err != nil {
		return err
	}
	return g.Store.ClearTaskWorktreePath(ctx, request.TaskID)
}

func (g PolicyMergeGate) acquireLocalCheckoutMutationLock(ctx context.Context, request MergeRequest) (func(context.Context) error, error) {
	if g.Git == nil {
		return nil, nil
	}
	releaseCheckoutLock, _, err := acquireCheckoutMutationLock(ctx, g.Store, g.CheckoutPath, "merge:"+request.Repo+"#"+strconv.Itoa(request.PullRequest), time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return releaseCheckoutLock, nil
}

func (g PolicyMergeGate) acquireMergeQueueLock(ctx context.Context, request MergeRequest, pr github.PullRequest) (func(context.Context) error, error) {
	base := strings.TrimSpace(pr.BaseRef)
	if base == "" {
		base = strings.TrimSpace(pr.BaseSHA)
	}
	if base == "" {
		return nil, errors.New("pull request base ref is missing")
	}
	key := mergeQueueLockKey(request.Repo, base)
	ownerID := "merge-queue:" + request.Repo + "#" + strconv.Itoa(request.PullRequest)
	token, err := newCheckoutMutationOwnerToken()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	acquired, err := g.Store.AcquireResourceLock(ctx, db.ResourceLock{
		ResourceKey: key,
		OwnerJobID:  ownerID,
		OwnerToken:  token,
		ExpiresAt:   now.Add(mergeQueueLockTTL).Format(time.RFC3339Nano),
	}, now)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, mergePending{reason: fmt.Sprintf("merge queue for %s/%s is busy; daemon will retry", request.Repo, base)}
	}
	return func(releaseCtx context.Context) error {
		_, err := g.Store.ReleaseResourceLock(releaseCtx, key, ownerID, token)
		return err
	}, nil
}

func mergeQueueLockKey(repoFullName string, base string) string {
	return "merge-queue:" + strings.TrimSpace(repoFullName) + ":" + strings.TrimSpace(base)
}

func (g PolicyMergeGate) validate() error {
	if g.Store == nil {
		return errors.New("merge gate store is required")
	}
	if g.GitHub == nil {
		return errors.New("merge gate github client is required")
	}
	return nil
}

// sameCorrelatedTask decides whether a stored job row belongs to the pull request
// the gate is evaluating. It is the gate's own correlation rule, deliberately
// weaker than sameTask (engine_routing_merge.go), which the gate keeps calling
// first: an equal TaskID remains the strongest evidence of belonging.
//
// The weakening exists because TASK IDENTITY MIGRATES BETWEEN REVIEW ROUNDS
// (#1519). On PR #1518 the implement jobs and round-1 reviews carried
// `adhoc-64daeee4` while round-2 reviews were issued `review-pr-1518-3f3a1026`,
// with repo, pull request and branch identical throughout - so after the
// migration no implement row could ever match a review row again, and the gate
// false-blocked a PR whose approval was genuinely independent. sameTask cannot
// be relaxed for this: it decides task-scoped routing for callers outside the
// gate, whose semantics this change does not measure. The narrower rule lives
// here, where the question is only "is this row about the PR in front of me".
//
// Repo AND pull request must both agree positionally, so rows from another PR or
// another repository never correlate (a divergent identity must not become a
// wildcard). Branch is compared only when BOTH sides record one: a stored row is
// not required to carry a branch, and demanding one would re-block the rows this
// fix exists to admit. Measured on this host's store when this was written:
// 6,730 implement+review rows, of which 2,256 implement and 4,326 review rows
// carry a branch at all; 322 pull requests have a non-empty branch on both sides
// and ZERO of those disagree - so the conditional check rejects nothing observed
// while still refusing a genuine cross-branch mismatch.
//
// What the gate then decides from the correlated rows is UNCHANGED: independence
// is judged on the recorded AGENT identities, and a self-approval still refuses -
// see TestPolicyMergeGateStillBlocksSelfApprovalAcrossDivergentTaskIdentities and
// TestPolicyMergeGateDoesNotCorrelateImplementRowFromAnotherPullRequest.
func sameCorrelatedTask(current JobPayload, payload JobPayload) bool {
	if sameTask(current, payload) {
		return true
	}
	if current.Repo == "" || current.Repo != payload.Repo {
		return false
	}
	if current.PullRequest <= 0 || current.PullRequest != payload.PullRequest {
		return false
	}
	currentBranch := strings.TrimSpace(current.Branch)
	payloadBranch := strings.TrimSpace(payload.Branch)
	if currentBranch != "" && payloadBranch != "" && currentBranch != payloadBranch {
		return false
	}
	return true
}

// taskReview is one review job correlated to the task the merge gate evaluates.
type taskReview struct {
	job     db.Job
	payload JobPayload
}

// headlessReview is a correlated review left out of the selection because it
// is not captured at the evaluated head, with HeadBoundExclusion's reason when
// that exclusion is one the gate records.
type headlessReview struct {
	jobID  string
	reason string
}

// reviewsAtHeadSelection is the merge gate's verdict selection at one head.
type reviewsAtHeadSelection struct {
	// task is every review job correlated to the task, at any head; taskIDs
	// are their ids.
	task    []taskReview
	taskIDs map[string]struct{}
	// headless are the correlated reviews not captured at the head whose
	// exclusion the gate records as a job event.
	headless []headlessReview
	// superseded are the reviews at the head a later same-reviewer verdict
	// replaces; active are the rest.
	superseded map[string]struct{}
	active     []taskReview
}

// selectReviewsAtHead is the merge gate's verdict selection at headSHA: every
// review job correlated to current, those captured at headSHA, which of those a
// later same-reviewer verdict supersedes, and the active rest. It reads only
// the jobs it is given and writes nothing, so a reader outside the gate (`gitmoot
// findings --at-head`, #2843) selects exactly the verdicts the gate selects.
func selectReviewsAtHead(jobs []db.Job, current JobPayload, headSHA string) (reviewsAtHeadSelection, error) {
	selection := reviewsAtHeadSelection{taskIDs: map[string]struct{}{}}
	for _, job := range jobs {
		if job.Type != "review" {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil {
			return reviewsAtHeadSelection{}, err
		}
		if !sameCorrelatedTask(current, payload) {
			continue
		}
		selection.task = append(selection.task, taskReview{job: job, payload: payload})
		selection.taskIDs[job.ID] = struct{}{}
	}
	var reviewsAtHead []taskReview
	for _, review := range selection.task {
		reviewHead := strings.TrimSpace(review.payload.HeadSHA)
		if reviewHead == "" || reviewHead != headSHA {
			if reason, excluded := HeadBoundExclusion(review.job.ExternallyDriven, reviewHead); excluded {
				selection.headless = append(selection.headless, headlessReview{jobID: review.job.ID, reason: reason})
			}
			continue
		}
		reviewsAtHead = append(reviewsAtHead, review)
	}
	// Supersession is resolved BEFORE any state or verdict scan, and it covers a
	// row in any state: a strictly later terminal verdict from the same reviewer
	// is what clears a crashed or requeued slot. Rows whose order cannot be
	// established -- one explicit review-N against one empty round -- supersede
	// in neither direction, so no row is ever hidden by ListJobs' id order.
	supersededReviewIDs := map[string]struct{}{}
	for _, review := range reviewsAtHead {
		// THE SIXTH AND LAST INLINE COPY OF THIS RULE (#1950 F4). Every other site
		// was routed through effectiveReviewerIdentity while THIS one still compared
		// Agent columns, so an at-head objection authored by an acting ROLE could
		// never be superseded by that same role's later at-head approval: both Agent
		// columns are empty, the loop skipped them, and the PR stayed open rendering
		// "blocking result from " with no author. The helper already resolved both
		// identities correctly - nothing reached it here.
		//
		// Normalization matters on this path specifically: the reviewer's adversary
		// used " ReVieWer ", and NormalizeActingOrgRole trims and lowercases, so the
		// objection and its replacement resolve to one identity.
		reviewer := effectiveReviewerIdentityName(review.job, review.payload)
		if reviewer == "" {
			continue
		}
		for _, candidate := range reviewsAtHead {
			// DEFAULT-DENY HERE TOO (#1950 F6, second instance). This loop tested a
			// bare Result != nil, which ADMITS BY DEFAULT: a succeeded approved
			// FAN-OUT at the evaluated head - a dispatch announcement, not a verdict
			// - retired an earlier same-reviewer changes_requested objection, was
			// then skipped as an announcement by the blocking scan, and the PR
			// merged on an independent approval.
			//
			// The previous round advertised "the same predicate governs both sides,
			// so they cannot diverge" while shipping the helper at ONE call site.
			// The invariant was asserted, not censused, and a one-line grep would
			// have falsified it. Both candidate loops now call this helper, which is
			// what makes the property true by construction; the count is reported in
			// the test rather than the property being claimed again.
			if !reviewRowCanRetireAnObjection(candidate.job, candidate.payload, headSHA) {
				continue
			}
			// A later verdict replaces only the SAME part of a split review
			// (#2372): part B's approval says nothing about part A's objection.
			if effectiveReviewerIdentityName(candidate.job, candidate.payload) == reviewer &&
				reviewPartOf(candidate.payload) == reviewPartOf(review.payload) &&
				isReviewReplacementDecision(candidate.payload.Result.Decision) &&
				reviewJobSupersedes(candidate.job, candidate.payload, review.job, review.payload) {
				supersededReviewIDs[review.job.ID] = struct{}{}
				break
			}
		}
	}
	var activeAtHead []taskReview
	for _, review := range reviewsAtHead {
		if _, superseded := supersededReviewIDs[review.job.ID]; superseded {
			continue
		}
		activeAtHead = append(activeAtHead, review)
	}
	selection.superseded, selection.active = supersededReviewIDs, activeAtHead
	return selection, nil
}

// stopRoundDischarged is the set of prior ledger uids the active reviews in the
// selection discharge through their stop-round filings: succeeded reviews file,
// and every active review, in any state, can object
// (stopRoundDischargedAtHead).
func (s reviewsAtHeadSelection) stopRoundDischarged(repo string) map[string]bool {
	var filers, verdicts []JobPayload
	for _, review := range s.active {
		verdicts = append(verdicts, review.payload)
		if JobState(review.job.State) == JobSucceeded {
			filers = append(filers, review.payload)
		}
	}
	return stopRoundDischargedAtHead(repo, filers, verdicts)
}

// StopRoundDischarge is the merge gate's stop-round discharge (#2814) for one
// pull request at one head, read outside the gate (#2843).
//
// The gate selects reviews by the task and branch of the request it evaluates,
// and that request can come from a registered task no review row records, so a
// reader holding only the pull request cannot know which context the gate
// uses. Certain holds the uids the gate discharges in EVERY context it could
// evaluate; Possible holds those it discharges in some but not all. Only
// Certain may be reported as the gate's answer.
type StopRoundDischarge struct {
	Certain  map[string]bool
	Possible map[string]bool
}

// unrecordedValue returns a value absent from recorded, standing for a task id
// or branch no review row records. sameCorrelatedTask compares task ids and
// branches only for equality and emptiness, so the reviews a context admits
// are fixed by which recorded value each field equals, or that it is empty or
// unrecorded. The cross product of recorded values, empty and this value
// therefore covers every admitted set the gate can select. It is chosen after
// the values are read, so no stored value can collide with it.
func unrecordedValue(recorded map[string]struct{}) string {
	value := "\x00unrecorded"
	for {
		if _, taken := recorded[value]; !taken {
			return value
		}
		value += "\x00"
	}
}

// StopRoundDischargeForPullRequest computes StopRoundDischarge by running the
// gate's own selection (selectReviewsAtHead) in every distinguishable
// correlation context. It reads only the review rows that can correlate to this
// pull request (ListReviewJobsInTaskScope), so an undecodable review elsewhere
// cannot fail it; an undecodable row in that scope can change the answer, and
// fails it.
func StopRoundDischargeForPullRequest(ctx context.Context, store *db.Store, repo string, pullRequest int, headSHA string) (StopRoundDischarge, error) {
	discharge := StopRoundDischarge{Certain: map[string]bool{}, Possible: map[string]bool{}}
	jobs, err := store.ListReviewJobsInTaskScope(ctx, repo, pullRequest)
	if err != nil {
		return StopRoundDischarge{}, err
	}
	tasks := map[string]struct{}{"": {}}
	branches := map[string]struct{}{"": {}}
	for _, job := range jobs {
		payload, err := DecodeJobPayload(job)
		if err != nil {
			return StopRoundDischarge{}, err
		}
		tasks[payload.TaskID] = struct{}{}
		branches[strings.TrimSpace(payload.Branch)] = struct{}{}
	}
	tasks[unrecordedValue(tasks)] = struct{}{}
	branches[unrecordedValue(branches)] = struct{}{}
	type correlation struct{ task, branch string }
	var contexts []correlation
	for task := range tasks {
		for branch := range branches {
			contexts = append(contexts, correlation{task: task, branch: branch})
		}
	}
	first := true
	for _, correlated := range contexts {
		selection, err := selectReviewsAtHead(jobs, JobPayload{Repo: repo, PullRequest: pullRequest, TaskID: correlated.task, Branch: correlated.branch}, headSHA)
		if err != nil {
			return StopRoundDischarge{}, err
		}
		discharged := selection.stopRoundDischarged(repo)
		for uid := range discharged {
			discharge.Possible[uid] = true
		}
		if first {
			for uid := range discharged {
				discharge.Certain[uid] = true
			}
			first = false
			continue
		}
		for uid := range discharge.Certain {
			if !discharged[uid] {
				delete(discharge.Certain, uid)
			}
		}
	}
	for uid := range discharge.Certain {
		delete(discharge.Possible, uid)
	}
	return discharge, nil
}

// carriedReviewHead returns the head whose review verdicts decide a merge of
// headSHA: headSHA itself, or, when the pull request has no review at headSHA
// and its last reviewed head carries to headSHA against baseSHA (ReviewCarry,
// #2853), that earlier head, recording the carry on the review that names it.
// A nil ReviewCarry or an unknown base carries nothing.
func (g PolicyMergeGate) carriedReviewHead(ctx context.Context, request MergeRequest, baseSHA string, headSHA string) (string, error) {
	if g.ReviewCarry == nil || strings.TrimSpace(baseSHA) == "" {
		return headSHA, nil
	}
	// A READ of the pull request's review rows, the decision-plane evidence the
	// review gate itself reads through ListJobs.
	jobs, err := g.Store.ListReviewJobsForPullRequest(ctx, request.Repo, request.PullRequest)
	if err != nil {
		return "", err
	}
	prev, jobID, evidence, ok, _ := CarriedReviewHead(ctx, jobs, request.Repo, request.PullRequest, headSHA, baseSHA, g.ReviewCarry)
	if !ok {
		return headSHA, nil
	}
	// A review of the head asked for and still dispatching has a claim but no
	// job row yet: it decides, not the carry.
	if claimed, err := g.reviewRequestedAtHead(ctx, request, headSHA); err != nil {
		return "", err
	} else if claimed {
		return headSHA, nil
	}
	if err := g.Store.RecordJobEventOnce(ctx, db.JobEvent{
		JobID:   jobID,
		Kind:    JobEventReviewVerdictCarried,
		Message: "merge gate: " + evidence.Line(jobID) + " to head " + headSHA,
	}); err != nil {
		return "", err
	}
	return prev, nil
}

// carryStillStands refuses, as pending, unless jobs still show reviewHead as
// the last reviewed head of the pull request and no review of headSHA in any
// state: a review of the head that appeared after the carry was chosen
// decides instead, on the next poll.
func carryStillStands(jobs []db.Job, request MergeRequest, reviewHead string, headSHA string) error {
	prev, _, ok := ReviewCarryCandidate(jobs, request.Repo, request.PullRequest, headSHA)
	if ok && strings.EqualFold(prev, reviewHead) {
		return nil
	}
	return mergePending{reason: fmt.Sprintf("the review verdicts at %s no longer carry to head %s: a review of the head or a later review appeared, and it decides", shortSHA(reviewHead), shortSHA(headSHA))}
}

// reviewCarryMergeTimeout bounds the merge call made under a carry fence, so
// the fence is never held near ReviewCarryFenceWindow, past which a holder
// with unreadable liveness counts as gone.
const reviewCarryMergeTimeout = 2 * time.Minute

// reviewRequestedAtHead reports whether a review of exactly headSHA, of any
// purpose, was asked for: a review claim exists from before its job row does.
func (g PolicyMergeGate) reviewRequestedAtHead(ctx context.Context, request MergeRequest, headSHA string) (bool, error) {
	key, err := db.ReviewVerdictSubjectKey(request.Repo, request.PullRequest, headSHA)
	if err != nil {
		return false, err
	}
	return g.Store.HasReviewRequestAtHead(ctx, key)
}

// fenceCarriedMerge takes the carry fence for headSHA (db.ReviewCarryFence)
// and then refuses, as pending, if a review of headSHA was asked for (a claim
// or a job row) or reviewHead is no longer the head whose verdicts carry. On
// nil error the caller merges and then calls release; on any refusal the
// fence is already released. A fence another live gate holds is pending; one
// whose holder is gone is taken over by compare-and-set.
func (g PolicyMergeGate) fenceCarriedMerge(ctx context.Context, request MergeRequest, reviewHead string, headSHA string) (func(), error) {
	key, err := db.ReviewVerdictSubjectKey(request.Repo, request.PullRequest, headSHA)
	if err != nil {
		return nil, err
	}
	token, err := newReviewCarryFenceToken()
	if err != nil {
		return nil, err
	}
	owner := reviewCarryFenceOwner()
	held, won, err := g.Store.TakeReviewCarryFence(ctx, key, token, owner)
	if err != nil {
		return nil, err
	}
	if !won {
		if ReviewCarryFenceLive(held, time.Now().UTC()) {
			return nil, mergePending{reason: fmt.Sprintf("another merge of head %s on a carried review verdict holds its fence", shortSHA(headSHA))}
		}
		moved, err := g.Store.ReplaceReviewCarryFence(ctx, key, held.Token, token, owner)
		if err != nil {
			return nil, err
		}
		if !moved {
			return nil, mergePending{reason: fmt.Sprintf("the carry fence of head %s moved while this merge was taking it", shortSHA(headSHA))}
		}
	}
	release := func() { _ = g.Store.ReleaseReviewCarryFence(context.WithoutCancel(ctx), key, token) }
	claimed, err := g.Store.HasReviewRequestAtHead(ctx, key)
	if err != nil {
		release()
		return nil, err
	}
	if claimed {
		release()
		return nil, mergePending{reason: fmt.Sprintf("a review of head %s was requested (it may still be dispatching); it decides, not the verdicts carried from %s", shortSHA(headSHA), shortSHA(reviewHead))}
	}
	jobs, err := g.Store.ListReviewJobsForPullRequest(ctx, request.Repo, request.PullRequest)
	if err != nil {
		release()
		return nil, err
	}
	if err := carryStillStands(jobs, request, reviewHead, headSHA); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// ensureFinalReviewCaptured refuses unless the reviews at exactly headSHA
// approve its merge; it carries no verdict from another head.
func (g PolicyMergeGate) ensureFinalReviewCaptured(ctx context.Context, request MergeRequest, headSHA string) error {
	return g.ensureReviewEvidence(ctx, request, headSHA, headSHA)
}

// ensureReviewEvidence refuses unless the reviews at reviewHead approve the
// merge of headSHA. reviewHead is headSHA, or the earlier head
// carriedReviewHead found whose verdicts carry to it (#2853): then the same
// job snapshot this decision reads must still show no review of headSHA, in
// any state, and reviewHead still the last reviewed head, or the merge waits
// for the review that appeared. The selection, the findings ledger and every
// head comparison below read reviewHead.
func (g PolicyMergeGate) ensureReviewEvidence(ctx context.Context, request MergeRequest, reviewHead string, headSHA string) error {
	jobs, err := g.Store.ListJobs(ctx)
	if err != nil {
		return err
	}
	if reviewHead != headSHA {
		if err := carryStillStands(jobs, request, reviewHead, headSHA); err != nil {
			return err
		}
		headSHA = reviewHead
	}
	// Branch is carried so sameCorrelatedTask can refuse a cross-branch row when
	// both sides record one (#1519); it is empty for callers that do not track a
	// branch, which the correlation treats as "no evidence" rather than a mismatch.
	current := JobPayload{
		Repo:        request.Repo,
		Branch:      request.Branch,
		PullRequest: request.PullRequest,
		TaskID:      request.TaskID,
	}
	// #1713: durable run evidence for the attribution below. A read failure
	// yields a nil predicate, which attributes every leg exactly as before -
	// fail-closed, because the error this must never make is letting an agent
	// that DID implement the change review it.
	var implementRan func(string) bool
	if ranIDs, ranErr := g.Store.JobIDsWithEventKind(ctx, jobRunningEventKind); ranErr == nil {
		implementRan = func(jobID string) bool {
			_, ok := ranIDs[jobID]
			return ok
		}
	}
	implementerAttribution := collectGateImplementerAttribution(jobs, current, implementRan)
	implementingAgents := implementerAttribution.agents
	missingImplementerReason := implementerAttribution.failureReason()
	// A round can order remediation, but it must not hide a blocking verdict or
	// an unfinished reviewer slot captured at the head currently being evaluated.
	// selectReviewsAtHead is that selection; `gitmoot findings` asks it too.
	selection, err := selectReviewsAtHead(jobs, current, headSHA)
	if err != nil {
		return err
	}
	// BEHAVIOUR UNCHANGED and no head is written. A headless review still
	// cannot enter reviewsAtHead and still cannot satisfy a reviewer slot;
	// a verdict's head must be engine-observed (#1990). Only the silence
	// goes (#2008).
	//
	// RecordJobEventOnce is called DIRECTLY on g.Store, not through the
	// package recorder, because this function is inside the store
	// allowlist and the surface test only sees direct calls. Handing
	// g.Store to a helper would work and go unnoticed (#2038); doing that
	// would be evading the firewall rather than widening it. The selection
	// itself writes nothing; it returns the excluded rows for this loop.
	for _, excluded := range selection.headless {
		if event, ok := HeadBoundExclusionEvent(excluded.jobID, "merge_gate.ensureFinalReviewCaptured", excluded.reason); ok {
			if err := g.Store.RecordJobEventOnce(ctx, event); err != nil {
				return err
			}
		}
	}
	taskReviews, taskReviewIDs := selection.task, selection.taskIDs
	supersededReviewIDs, activeAtHead := selection.superseded, selection.active
	// THE SAME VERDICT SELECTION DISCHARGES A STOP-ROUND DEFERRAL (#2814). A
	// succeeded, pre-merge active review at this head whose stop round deferred a
	// finding continuing a prior uid into a filed issue discharges that uid here,
	// unless any active review at this head still holds that uid open in its
	// current verdict (stopRoundDischargedAtHead). A superseded or retried review
	// is already out of activeAtHead by the supersession above, and rows at other
	// heads never enter reviewsAtHead, so a deferral discharges only the head it
	// was made at. A queued or running review at this head needs nothing here:
	// the state scan below returns pending for it, and a discharge only removes a
	// ledger refusal, so it cannot turn that pending into a pass.
	//
	// The discharge reads only the current verdicts the gate itself trusts, never
	// the ledger's observation rows: an objection's ledger row can be written
	// after its verdict is terminal, and a job retried in place keeps its stale
	// rows under the same id, so neither ledger write timing nor a retried job's
	// stale rows can change which uids are discharged.
	//
	// The ledger check still runs before the state and verdict scans, exactly
	// where it did relative to them; supersession, now computed first, returns
	// no error, so which refusal is reported is unchanged.
	stopRoundDischarged := selection.stopRoundDischarged(request.Repo)
	// #1822 findings ledger. A prior P1 or P2 that carries no observation at THIS
	// head blocks acceptance, so a ledger hit ADDS an obligation rather than
	// removing one. That is what keeps the ledger from becoming a reviewer's only
	// input: a round cannot trade a ledger read for a diff read. A P3 obligation
	// is REPORTED and does not hold the merge (note 129657); the callee
	// EnsureLedgerObligationsObserved owns that split.
	//
	// THE SCOPE IS SUPPLIED, NOT DEFERRED (#1850 review F4/A, both verdicts). The
	// previous comment here promised that the relevance half was "enforced by the
	// ledger's own acceptance call, which is made where the diff is already
	// known" - THERE WAS NO SUCH CALL. A comment naming a call site that was
	// never written is worse than silence, because it stops the next reader
	// looking, and it is the same defect class as a finding label that names four
	// different defects. The gate now passes a real scope: ChangedSince resolves
	// per-finding ranges, PathExistsAtHead resolves cited locators, and a missing
	// or failing resolver DEGRADES with a recorded note rather than either
	// pretending or blocking.
	if err := EnsureLedgerObligationsObserved(ctx, g.Store, request.Repo, int64(request.PullRequest), headSHA, g.ledgerScope(request), stopRoundDischarged); err != nil {
		// #1969: an ADVISORY repository records its findings and does not merge
		// on them. The refusal is not discarded, it is DEMOTED to a recorded
		// note, because "advisory" has to mean stated rather than silent - the
		// whole issue was 211 findings nobody consumed and nothing surfacing it.
		//
		// This is the ONLY relaxation, and it is opt-in per repository: an
		// undeclared repository keeps refusing. The gate is live, not
		// theoretical - it refused 16 times across 5 repositories on this box,
		// including one pull request wedged on 37 prior findings all still open,
		// which is the guard-rejects-valid-input shape the ledger's own header
		// predicts when the write half runs without the read half.
		return err
	}
	// EVERY unsuperseded slot at the evaluated head is inspected, not one row per
	// reviewer: an unfinished or crashed reviewer must not be hidden by a sibling
	// row of the same reviewer whose recency cannot be decided.
	for _, review := range activeAtHead {
		switch JobState(review.job.State) {
		case JobQueued, JobRunning:
			return mergePending{reason: fmt.Sprintf("waiting for reviewer %s at evaluated head (job %s is %s)", effectiveReviewerIdentityName(review.job, review.payload), review.job.ID, review.job.State)}
		case JobCancelled:
			// #1799. An EXPLICIT CANCELLATION IS NOT A CRASH, and calling it one sends
			// an operator to the wrong remedy. Measured in this store: 534 cancelled
			// review jobs would have been reported as crashed reviewers, 346 of them
			// carrying the discriminator in their own events - "cancel requested from
			// queued" 196, "from running" 92, "from blocked" 59.
			//
			// Directive 108042 recorded two in one hour: a duplicate cancelled on
			// purpose, and one cancelled after sixteen minutes with the intent
			// pre-declared in a workflow note. Both were escalated as crashed
			// reviewers asking for a requeue or merge bridge; neither reviewer crashed.
			//
			// STILL FAIL-CLOSED, and deliberately: a cancelled slot at the evaluated
			// head is not a verdict, so it still refuses. Only the DIAGNOSIS changes,
			// because "retry the crashed job" and "this slot was cancelled on purpose,
			// so decide whether it should be re-dispatched at all" are different
			// operator actions.
			return fmt.Errorf("cancelled review slot for reviewer %s at evaluated head (job %s was cancelled, not crashed); a cancellation is not a verdict, so decide whether this slot should be re-dispatched at that head or superseded by a new head. Reassigning the review to a different reviewer cannot clear this reviewer's slot", effectiveReviewerIdentityName(review.job, review.payload), review.job.ID)
		case JobFailed:
			return fmt.Errorf("crashed reviewer %s at evaluated head (job %s is %s); retry or settle that same job, or push a new head. Reassigning the review to a different reviewer cannot clear this reviewer's slot", effectiveReviewerIdentityName(review.job, review.payload), review.job.ID, review.job.State)
		}
	}
	for _, review := range activeAtHead {
		if review.payload.Result == nil {
			continue
		}
		switch effectiveReviewDecision(review.payload.Result, request.ReviewBlockingSeverity) {
		case "changes_requested", "blocked", "failed":
			// Named through the resolver: a role-authored objection rendered
			// "blocking result from " with no author, which is the line an operator
			// reads while working out why a merge is stuck (#1950 F4).
			return mergeBlocked{reason: fmt.Sprintf("review at evaluated head has blocking result from %s", effectiveReviewerIdentityName(review.job, review.payload))}
		}
	}
	// #1933. A PERSISTED HEADLESS OBJECTION MUST BLOCK HERE, BEFORE THE EXTERNAL
	// MERGE CLAIM. This is an ORDERING fix, and the ordering is the whole fix:
	// evaluating the objection after ClaimTaskState is what loses the race.
	//
	// The interleaving that shipped: reviewsAtHead holds only rows whose
	// payload.HeadSHA equals the evaluated head, so a headless objection is
	// invisible to it; the latest-round fallback below never runs because the
	// strict population is non-empty whenever ANY current-head review exists; the
	// gate then returns clean, executePullRequestMergeFenced acquires the task
	// state for the external merge, and the objection's own AdvanceJob transition
	// fails against that claim with ErrTaskStateClaimed while the merge completes.
	// The objection was not deferred, it was BYPASSED - which inverts the one
	// property the gate exists to hold.
	//
	// Every qualifier below is load-bearing, and each has a should-SUCCEED arm in
	// the tests, because a gate that blocks valid merges is its own defect:
	//   - HEADLESS: a row bound to a head is owned by the strict population above.
	//     An objection rendered against a DIFFERENT head must still merge.
	//   - SUCCEEDED with a result: a queued, crashed or abstaining row is not an
	//     objection, and the arms above already speak for rows at this head.
	//   - UNSUPERSEDED: a strictly later terminal verdict from the SAME reviewer
	//     is how an objection is answered or withdrawn, so a superseded row must
	//     not block.
	//   - APPLICABLE, and it takes FOUR exclusions, because a naive "ordinary
	//     headless changes_requested" predicate deadlocks legitimate merges in three
	//     distinct ways. sameCorrelatedTask already filtered by repo/PR/branch. Then:
	//     a DELEGATION CHILD is headless by engine design and is never a verdict
	//     about this head; an INTEGRATION-WORKTREE row has its head
	//     cleared so it can validate an isolated tree; and an ENGINE-INSERTED
	//     roundless row is an unattributable delegation remnant. That last test is
	//     on ORIGIN, never on roundlessness: an EXTERNALLY DRIVEN session review
	//     legitimately carries neither head nor round and IS a real objection. All
	//     three point the OPPOSITE way from everything else here - including any of
	//     them would block every head forever, which no push could ever clear.
	//   - LATEST: among survivors the newest row decides, by the same
	//     reviewRoundKey ordering supersession and round selection use, so no two
	//     decisions here can disagree about which row is newer.
	var headlessObjection *taskReview
	var headlessObjectionKey reviewRoundKey
	for i := range taskReviews {
		review := taskReviews[i]
		if strings.TrimSpace(review.payload.HeadSHA) != "" {
			continue
		}
		// THIRD POPULATION, SHARED CORE (#1950 P1-B). This scan used to hand-compose
		// succeeded, non-nil and provenance inline, one clause at a
		// time, which is how the candidate and objection sides drifted apart in the
		// first place. Both candidate loops and this objection scan now ask the same
		// one-row question, and a census test asserts the call-site COUNT so the
		// property is checkable rather than advertised.
		if !reviewRowIsVerdictAboutHead(review.job, review.payload, headSHA) {
			continue
		}
		if isRoundHistoryDuplicate(review.job, taskReviewIDs) {
			continue
		}
		// NOT APPLICABLE, FIRST DEADLOCK SHAPE, and it is only visible to the FULL
		// package: a DELEGATION CHILD is headless because the engine clears a child's
		// inherited HeadSHA, so its verdict is never a standalone verdict about this
		// head. isRoundHistoryDuplicate above is NOT enough - it
		// only covers a child whose PARENT is itself a task review row, so a child of
		// any other parent survived it.
		//
		// Found by execution rather than reading: a version of this block carrying
		// only the superseded and integration exclusions passed every scoped headless
		// test AND both ordering mutants, then failed a delegated-review
		// enumeration case in the full package (today's arm is "not applicable: a
		// delegation child whose parent is not a review row" in
		// TestPolicyMergeGateStillMergesWhenAHeadlessObjectionDoesNotApply). A green
		// scoped run is precisely what hides this class.
		if isDelegationChild(review.job) {
			continue
		}
		// NOT APPLICABLE, THIRD SHAPE - AND ROUNDLESSNESS IS NOT THE TEST. An earlier
		// version excluded EVERY roundless row, reasoning that no production path
		// persists a verdict with neither head nor round. THAT WAS FALSE, and a
		// reviewer proved it by execution rather than by argument: `gitmoot job record
		// --type review` (internal/cli/job_session.go:214-305) opens an EXTERNALLY
		// DRIVEN session job through OpenExternalJob, which deliberately persists
		// neither HeadSHA nor ReviewRound and demotes any supplied head to a display
		// event (internal/workflow/session_job.go:85-125); CloseExternalJobWithUsage
		// then stores changes_requested and succeeds the row (session_job.go:170-190).
		// A roundless headless row can therefore be a REAL blocking objection, and
		// excluding it left #1933's bypass reachable while the ledger claimed a fix.
		//
		// What must still be ignored is the UNATTRIBUTABLE DELEGATION REMNANT: a child
		// whose linkage columns were never written, which the "not applicable:
		// neither head nor round is an unattributable remnant" arm of
		// TestPolicyMergeGateStillMergesWhenAHeadlessObjectionDoesNotApply asserts as
		// not blocking. The discriminator is ORIGIN:
		// db.Job.ExternallyDriven is set only by CreateExternallyDrivenJobWithEvent and
		// every other insert leaves it at its default 0
		// (internal/db/store_jobs.go:184), so a session review is positively
		// identified rather than inferred from what its payload lacks.
		//
		// IT FAILS CLOSED BY CONSTRUCTION: a row is excluded only when it is BOTH
		// engine-inserted AND roundless - provably the remnant shape. Every other
		// combination, including any shape neither I nor the reviewer has enumerated,
		// reaches the block below rather than slipping past it.

		// NOT APPLICABLE, and this exclusion is the difference between a gate and a
		// deadlock (#332 decompose-and-verify, #388). An integration-worktree review
		// carries no head because the ENGINE CLEARS IT deliberately: the worktree has
		// no branch and is validated against its own fresh HEAD, so the row's verdict
		// is about that isolated tree, not about this pull request's head. Treating it
		// as an objection against the head makes it an objection against EVERY head,
		// which no push can ever clear -
		// TestPolicyMergeGateHeadlessIntegrationObjectionDoesNotMatchEveryHead is the
		// pre-existing test that holds this line, and the first version of this block
		// failed it by including every headless row indiscriminately.
		if isIntegrationWorktreeReview(review.payload) {
			continue
		}
		if effectiveReviewDecision(review.payload.Result, request.ReviewBlockingSeverity) != "changes_requested" {
			continue
		}
		// IDENTITY IS AGENT-OR-ROLE, NOT AGENT ALONE, and reading it from job.Agent
		// only was a P1 deadlock of my own making (#1950 F2). OpenExternalJob supports
		// ActingOrgRole IN PLACE OF an agent and persists Agent="" with
		// ActingOrgRole=<role> (session_job.go, mailbox.go:665). With an empty agent
		// the supersession scan below was skipped entirely, so a role's objection
		// could NEVER be answered by that same role's later approval - a block with no
		// operator move available - and the refusal text named nobody at all.
		//
		// The precedent is already in this file: collectGateImplementerAttribution
		// resolves the same identity with NormalizeActingOrgRole (merge_gate.go:1564),
		// so this uses that rather than inventing a second rule. Both SIDES of the
		// comparison resolve identically, or a role could still never supersede itself.
		reviewer := effectiveReviewerIdentityName(review.job, review.payload)
		superseded := false
		if reviewer != "" {
			for _, candidate := range taskReviews {
				// A HEAD-BEARING CANDIDATE MUST MATCH THE EVALUATED HEAD, and omitting
				// this was a merge-integrity BYPASS in the first version of this arm
				// (#1950 F5, escalated to P1). The three tests below - identity, a
				// replacement decision, recency - never asked WHICH HEAD the candidate
				// described. A production session objection carries neither head nor
				// round; a later same-reviewer CLI-shaped approval naming a STALE head
				// is also roundless, so reviewRoundKeyForJob falls back to timestamps,
				// the stale approval won recency and retired the objection. With an
				// independent at-head approval present, Evaluate MERGED - measured at
				// one external merge call in each of three runs.
				//
				// EMPTY-OR-EQUAL, DELIBERATELY NOT EMPTY-ONLY. A replacement rendered AT
				// the evaluated head legitimately answers a headless objection, which is
				// the ordinary way a reviewer withdraws one; requiring the candidate to
				// be headless too would deadlock every objection answered by
				// re-reviewing the current head. The "replaced it at the evaluated head"
				// arm pins that direction, and the mutant dropping this condition kills
				// only the stale-head regression.
				//
				// A row's authority is the FULL TUPLE - identity, decision class,
				// recency, and applicable head. Five rounds of this fix each decided it
				// from a subset: the writer, then the attempt, then the message prefix,
				// then the identity source, and now the head.
				// ADMISSIBILITY IS DEFAULT-DENY (#1950 F6). Three rounds found this loop
				// admitting rows it should not - an unscoped head, then unusable states,
				// then an explicit non-verdict - because each round removed one shape and
				// left the default OPEN. reviewRowCanRetireAnObjection inverts that: a
				// row must positively qualify, so an unenumerated kind produces a false
				// BLOCK rather than a false MERGE. A deadlock is visible; a merge is not.
				if !reviewRowCanRetireAnObjection(candidate.job, candidate.payload, headSHA) {
					continue
				}
				// The remaining tests are RELATIONAL - they compare two rows rather than
				// describe one - so they stay out of the predicate.
				if effectiveReviewerIdentityName(candidate.job, candidate.payload) == reviewer &&
					isReviewReplacementDecision(candidate.payload.Result.Decision) &&
					reviewJobSupersedes(candidate.job, candidate.payload, review.job, review.payload) {
					superseded = true
					break
				}
			}
		}
		if superseded {
			continue
		}
		key := reviewRoundKeyForJob(review.job, review.payload)
		if headlessObjection == nil || reviewRoundKeyAfter(key, headlessObjectionKey) {
			headlessObjection = &taskReviews[i]
			headlessObjectionKey = key
		}
	}
	if headlessObjection != nil {
		// Name the AGENT-OR-ROLE, never the bare agent: an acting-role session review
		// has no agent, and the first version of this rendered "objection from  "
		// with an empty name, which tells an operator nothing about who to go to.
		author := effectiveReviewerIdentityName(headlessObjection.job, headlessObjection.payload)
		if author == "" {
			author = "an unattributed reviewer"
		}
		return mergeBlocked{reason: fmt.Sprintf(
			"unanswered review objection from %s (job %s) carries no evaluated head; answer or supersede that row, or re-render the verdict against this head",
			author, headlessObjection.job.ID)}
	}
	if len(activeAtHead) > 0 {
		var authorship reviewAuthorshipAssessment
		var partApprovals []string
		satisfied := false
		var acceptedApprovals []taskReview
		for _, review := range activeAtHead {
			// THE THIRD SITE OF THE SAME IDENTITY RULE (#1950 F4, ruling 126350).
			// Reading job.Agent alone classified a ROLE-AUTHORED approval as
			// unattributed and refused it BEFORE the independence check ever ran, so a
			// role could never approve anything - and the role's own self-approval was
			// never even tested for. Agent still wins whenever present.
			reviewer := effectiveReviewerIdentityName(review.job, review.payload)
			if JobState(review.job.State) != JobSucceeded {
				return fmt.Errorf("reviewer %s at evaluated head has unusable job state %s (job %s)", reviewer, review.job.State, review.job.ID)
			}
			if review.payload.Result == nil {
				return fmt.Errorf("abstaining reviewer %s at evaluated head has no recognized decision (job %s); dispatch a fresh review for that same reviewer at this head, or push a new head. Reassigning to a different reviewer cannot clear this reviewer's slot", reviewer, review.job.ID)
			}
			decision := effectiveReviewDecision(review.payload.Result, request.ReviewBlockingSeverity)
			if decision == "approved" && reviewPartOf(review.payload) != "" {
				// A part of a split review (#2372) reviewed a slice of this head,
				// not the head: it can never approve the merge. Its objections
				// still block (the case below), so it can only make the gate
				// stricter. The whole head needs an approval without a part.
				partApprovals = append(partApprovals, fmt.Sprintf("%s (part %s, job %s)", reviewer, reviewPartOf(review.payload), review.job.ID))
				continue
			}
			switch decision {
			case "approved":
				satisfied = true
				acceptedApprovals = append(acceptedApprovals, review)
				assessment, err := g.assessReviewAuthor(ctx, review.job, review.payload, implementingAgents, missingImplementerReason)
				if err != nil {
					return err
				}
				authorship.absorb(assessment)
			case "changes_requested", "blocked", "failed":
				return mergeBlocked{reason: fmt.Sprintf("review at evaluated head has blocking result from %s", reviewer)}
			default:
				return fmt.Errorf("abstaining reviewer %s at evaluated head returned unrecognized decision %q (job %s); dispatch a fresh review for that same reviewer at this head, or push a new head. Reassigning to a different reviewer cannot clear this reviewer's slot", reviewer, review.payload.Result.Decision, review.job.ID)
			}
		}
		if reason := authorship.failureReason(); reason != "" {
			return errors.New(reason)
		}
		if !satisfied {
			// Every other row returned above, so only part approvals are left.
			return fmt.Errorf(
				"no whole-head review approval at evaluated head: only parts of a split review approved (%s); a part covers a slice of the head, so dispatch a review without --part to approve the merge",
				strings.Join(partApprovals, ", "))
		}
		// AFTER every refusal, never inside the loop: an approval the gate then
		// rejects (self-approval, unknown implementer) must not leave a record
		// saying it authorised anything.
		for _, approval := range acceptedApprovals {
			g.recordApprovalEvidence(ctx, approval.job, approval.payload)
		}
		return nil
	}
	var latest reviewRoundKey
	haveLatest := false
	for _, review := range taskReviews {
		if isRoundHistoryDuplicate(review.job, taskReviewIDs) {
			continue
		}
		if _, superseded := supersededReviewIDs[review.job.ID]; superseded {
			continue
		}
		candidate := reviewRoundKeyForJob(review.job, review.payload)
		if !haveLatest || reviewRoundKeyAfter(candidate, latest) {
			latest = candidate
			haveLatest = true
		}
	}
	if !haveLatest {
		return errors.New("no approval is bound to the current head. Remedy: dispatch one independent review")
	}
	approved := false
	var acceptedApprovals []taskReview
	var authorship reviewAuthorshipAssessment
	var roundPartApprovals []string
	type eligibleReview struct {
		job     db.Job
		payload JobPayload
	}
	var eligible []eligibleReview
	for _, review := range taskReviews {
		job := review.job
		payload := review.payload
		if isRoundHistoryDuplicate(job, taskReviewIDs) {
			continue
		}
		candidate := reviewRoundKeyForJob(job, payload)
		if !sameReviewRoundKey(candidate, latest) || payload.Result == nil {
			continue
		}
		if _, superseded := supersededReviewIDs[job.ID]; superseded {
			continue
		}
		if effectiveReviewDecision(payload.Result, request.ReviewBlockingSeverity) == "approved" {
			assessment, err := g.assessReviewAuthor(ctx, job, payload, implementingAgents, missingImplementerReason)
			if err != nil {
				return err
			}
			authorship.absorb(assessment)
			if assessment.failureReason() != "" {
				continue
			}
		}
		eligible = append(eligible, eligibleReview{job: job, payload: payload})
	}
	for _, review := range eligible {
		job := review.job
		payload := review.payload
		if err := g.ensureReviewMatchesHead(ctx, request, payload, headSHA, effectiveReviewerIdentityName(job, payload)); err != nil {
			if reason := authorship.failureReason(); reason != "" {
				return errors.New(reason)
			}
			return err
		}
		switch effectiveReviewDecision(payload.Result, request.ReviewBlockingSeverity) {
		case "approved":
			// A part of a split review (#2372) can never approve the head.
			if reviewPartOf(payload) != "" {
				roundPartApprovals = append(roundPartApprovals, fmt.Sprintf("%s (part %s, job %s)", effectiveReviewerIdentityName(job, payload), reviewPartOf(payload), job.ID))
				continue
			}
			// Approvals were assessed while eligibility was built above.
			approved = true
			acceptedApprovals = append(acceptedApprovals, taskReview{job: job, payload: payload})
		case "changes_requested", "blocked", "failed":
			// A captured blocking review is an authoritative template-quality rejection
			// (mergeBlocked), distinct from the transient/process review errors below
			// (missing approval, not-yet-captured), so the trace-harvester scores only
			// this one as a negative (#465 INFRA-NOISE-FILTERED).
			return mergeBlocked{reason: fmt.Sprintf("latest review round has blocking result from %s", effectiveReviewerIdentityName(job, payload))}
		}
	}
	if reason := authorship.failureReason(); reason != "" {
		return errors.New(reason)
	}
	if !approved {
		if len(roundPartApprovals) > 0 {
			return fmt.Errorf(
				"no whole-head review approval in the latest round: only parts of a split review approved (%s); a part covers a slice of the head, so dispatch a review without --part to approve the merge",
				strings.Join(roundPartApprovals, ", "))
		}
		return errors.New("required reviewer approval is missing")
	}
	// AFTER every refusal: see the same call on the other acceptance path.
	for _, approval := range acceptedApprovals {
		g.recordApprovalEvidence(ctx, approval.job, approval.payload)
	}
	return nil
}

// reviewPartOf is the normalized part of a split review (#2372), "" for a
// review of the whole head.
func reviewPartOf(payload JobPayload) string {
	return db.NormalizeReviewPart(payload.ReviewPart)
}

const (
	// The attribution gap and an independence FAILURE are different facts with
	// different remedies, and #1765 was filed because this constant reported the
	// first as the second. No implement row means the gate cannot say WHO
	// implemented, so it cannot prove the reviewer differs; it emphatically does
	// not mean the reviewer implemented this. In-session implementation (a seat
	// editing at its pane, no engine implement job) reaches this branch on every
	// PR, so the message must name the durable remedy rather than prescribe a
	// human bridge: session-recorded jobs (#657) create rows with
	// Type == "implement", which is exactly what collectImplementerAttribution
	// reads. The gate still refuses — attribution genuinely is unknown — but the
	// lane can now clear it without a coordinator round.
	// noImplementJobAttributionCause identifies the attribution gap; the
	// matchers in merge_reason.go key on it, so the remedy after it can be
	// reworded without losing stored notes (#2672).
	noImplementJobAttributionCause             = "latest review round's approval is NOT disqualified, but independence cannot be verified: no implement run is recorded for this pr, so the gate cannot establish who implemented it. This is an attribution gap, not a failed independence check, and it is the expected state for in-session implementation."
	noImplementJobAttributionReason            = noImplementJobAttributionCause + " Remedy, runnable by the implementing lane: record the durable attribution row with gitmoot run record --implementer <implementing-agent> --repo <owner/repo> --type implement --decision implemented --pr <number> --head-sha <sha>, then comment /gitmoot merge on the pr to run the merge gate again: a pr held here is parked and is not re-evaluated on its own. Do not record an agent that did not implement, and do not record the reviewer. If the work was done in session by an org role that is not a registered reviewer, record --acting-role <role> in place of --implementer: attribution is then the role, and independence is still enforced against it"
	emptyImplementAgentAttributionReason       = "latest review round's approval cannot be verified as independent: an implement run matches this pr but has no recorded agent; this is an attribution data anomaly"
	malformedImplementPayloadAttributionReason = "latest review round's approval cannot be verified as independent: an implement run has a malformed payload, so attribution for this pr cannot be verified; this is a corrupt-record anomaly"
	// legacyNoImplementJobAttributionReason is the pre-#2600 wording of
	// noImplementJobAttributionReason. Stored [org:escalate …] notes and wake
	// bodies keep it, so the matchers in merge_reason.go recognise both until
	// those rows drain. The escalation dedupe compares whole rendered reasons,
	// so each still-open attribution miss gets one escalation in the new
	// wording after the deploy that reworded it.
	legacyNoImplementJobAttributionCause  = "latest review round's approval is NOT disqualified, but independence cannot be verified: no implement job is recorded for this task, so the gate cannot establish who implemented it. This is an attribution gap, not a failed independence check, and it is the expected state for in-session implementation."
	legacyNoImplementJobAttributionReason = legacyNoImplementJobAttributionCause + " Remedy, runnable by the implementing lane: record the durable attribution row with gitmoot job record --agent <implementing-agent> --repo <owner/repo> --type implement --decision implemented --task <task-id> --pr <number> --head-sha <sha>, then re-evaluate. Do not record an agent that did not implement, and do not record the reviewer. If the work was done in session by an org role that is not a registered agent, record --acting-role <role> in place of --agent: attribution is then the role, and independence is still enforced against it"
)

// implementerIdentity is WHO implemented a task, and of which KIND. It exists
// because "the implementer" is not always a registered agent: work done in
// session by a coordinator has an acting ORG ROLE and no agent at all (#1718),
// and recording an agent for it would be a false statement about who acted.
//
// Independence is compared BY NAME REGARDLESS OF KIND: one name is treated as one
// actor, so an agent may not approve work attributed to the identically named
// role. The kind matters for a different question - whether the identity can be
// DISPATCHED - which is why autoFixOwner filters on it and the gate does not.
type implementerIdentity struct {
	Name string
	// FromActingRole records that this attribution came from the payload's acting
	// org role rather than the job's agent column. A role cannot be enqueued.
	FromActingRole bool
	// JobID is the implement job this identity came from, kept so the family
	// resolver can reach that job's append-only runtime evidence (#1534). The
	// payload field alone is not enough: it is absent on many jobs, and the
	// registry default then attributes the work to a family that did not run it.
	JobID string
	// RecordedRuntime is the implement job's own payload effective_runtime, kept
	// so the gate can resolve a runtime FAMILY without re-reading the job (#1531).
	// Empty for a job that predates #1528's recording; ResolveRuntimeFamily then
	// falls back to the agent registry default.
	RecordedRuntime string
}

type implementerAttributionEvidence struct {
	agents              map[string]implementerIdentity
	sawImplementJob     bool
	sawEmptyAgent       bool
	sawMalformedPayload bool
}

// collectGateImplementerAttribution is the merge gate's own collector. It
// correlates positionally when task identity has migrated (#1519), because the
// gate's question is "who implemented the PR in front of me" and its answer
// authorises nothing by itself: independence is then decided on the recorded
// agent identities, and a self-approval still refuses.
//
// ran reports durable evidence that a job REACHED execution (#1713). A nil ran
// means no evidence was available, and every leg is then attributed exactly as
// before - fail-closed, because the dangerous direction here is letting an agent
// that did implement the change review it.
func collectGateImplementerAttribution(jobs []db.Job, current JobPayload, ran func(jobID string) bool) implementerAttributionEvidence {
	return collectImplementerAttributionMatching(jobs, current, sameCorrelatedTask, ran)
}

// implementLegRan reports whether an implement job demonstrably executed.
//
// #1713. Attribution counted matching implement jobs without asking whether they
// ever ran, so a leg CANCELLED OR FAILED BEFORE EXECUTION permanently
// disqualified its assigned agent from reviewing that pull request. Measured in
// this store: 747 of 2504 implement jobs (29.8%) have no `running` event, 693 of
// them carry a pull request, and on gitmoot/gitmoot alone six PRs had their
// reviewer pool narrowed by a leg that never executed - wave-impl on #1231,
// #1411, #1412 and #1532, gm-omp-impl on #1682 and #1705.
//
// THE INSTRUMENT MATTERS AND THE OBVIOUS ONE IS WRONG. `effective_runtime` looks
// like a start marker and is not: 83.3% of SUCCEEDED implement jobs carry no
// such event, because it is recorded only on some paths, so using it would have
// declared most successful implementations never-run. The `running` job event is
// sound on the same population - zero of 1447 succeeded legs lack it.
//
// SUCCESS IMPLIES EXECUTION regardless of events, and that floor is deliberate:
// a succeeded implement job produced the change, so if its event were ever
// missing - pruned, or written by an older build - excluding it would let the
// implementing agent review its own work. That is the one error this predicate
// must not make, so terminal success wins over absent evidence.
func implementLegRan(job db.Job, ran func(jobID string) bool) bool {
	if strings.EqualFold(strings.TrimSpace(job.State), string(JobSucceeded)) {
		return true
	}
	if ran == nil {
		return true
	}
	return ran(job.ID)
}

func collectImplementerAttributionMatching(jobs []db.Job, current JobPayload,
	matches func(current JobPayload, payload JobPayload) bool, ran func(jobID string) bool) implementerAttributionEvidence {
	evidence := implementerAttributionEvidence{agents: make(map[string]implementerIdentity)}
	for _, job := range jobs {
		if job.Type != "implement" {
			continue
		}
		// sawImplementJob is set BEFORE the run filter on purpose: it drives the
		// "no implement job at all" diagnosis, and a dispatched-then-cancelled leg
		// is evidence that implementation was attempted. Only ATTRIBUTION is
		// withheld, never the observation.
		evidence.sawImplementJob = true
		if !implementLegRan(job, ran) {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil {
			evidence.sawMalformedPayload = true
			continue
		}
		// The caller's predicate decides belonging: strict TaskID equality for
		// ownership routing, or #1519's positional correlation for the gate, where
		// a row whose TaskID diverged but whose repo and pull request agree is
		// ATTRIBUTION rather than an anomaly. The old code computed exactly that
		// positional agreement here and used it only to raise "may indicate a
		// stable-task-identity regression" - a true diagnosis reached through a
		// false verdict, since the identity migrates legitimately between review
		// rounds while the agents stay distinct.
		if !matches(current, payload) {
			continue
		}
		// Identity DERIVATION is shared with the headless scan through
		// effectiveReviewerIdentity (#1950 F4); the branch semantics below remain
		// this collector's own.
		name, fromActingRole := effectiveReviewerIdentity(job, payload)
		switch {
		case name != "" && !fromActingRole:
			// AN AGENT COLUMN ALWAYS WINS OVER A ROLE, and the order is load-bearing
			// rather than cosmetic. Ordinary dispatched implement jobs carry the
			// DISPATCHING coordinator's role in this same payload, so reading the role
			// first would attribute every agent's work to its coordinator, make that
			// coordinator an implementer of everything, and then disqualify it from
			// reviewing anything.
			evidence.agents[name] = implementerIdentity{Name: name, JobID: job.ID, RecordedRuntime: payload.EffectiveRuntime}
		case name != "":
			// A ROLE NEVER DOWNGRADES AN AGENT ALREADY RECORDED UNDER THE SAME NAME,
			// AND THAT IS WHY THIS IS A CONDITIONAL WRITE RATHER THAN A PLAIN ONE.
			// The first version of this switch applied the agent-wins rule WITHIN one
			// job and left it out ACROSS rows, so a task carrying both a dispatchable
			// agent row named X and a session row for role X kept whichever ListJobs
			// happened to visit last. autoFixOwner then discards role identities and
			// could report no dispatchable implementer while the agent row sat right
			// there - routing decided by job-id order. Found in review, and it is the
			// same rule I had already written one scope too narrow.
			if existing, recorded := evidence.agents[name]; recorded && !existing.FromActingRole {
				continue
			}
			// The #1916 shape: implemented in session by an org role, no agent to
			// name. Attributable, and still subject to the independence check.
			evidence.agents[name] = implementerIdentity{Name: name, FromActingRole: true, JobID: job.ID, RecordedRuntime: payload.EffectiveRuntime}
		default:
			evidence.sawEmptyAgent = true
		}
	}
	return evidence
}

func (e implementerAttributionEvidence) failureReason() string {
	if len(e.agents) > 0 {
		return ""
	}
	switch {
	case e.sawMalformedPayload:
		return malformedImplementPayloadAttributionReason
	case e.sawEmptyAgent:
		return emptyImplementAgentAttributionReason
	case !e.sawImplementJob:
		return noImplementJobAttributionReason
	default:
		// Reached when implement rows exist but none belong to this task and the
		// repo/PR did not match either (an unrelated lane's row). For the
		// operator that is the SAME fact as having no row at all -- there is no
		// attribution for THIS task -- and the same remedy applies, so it
		// deliberately shares the reason. TestPolicyMergeGateNamesImplementer
		// AttributionDeclineCause pins both arms to this text; #1765 briefly
		// split them and that test caught it.
		return noImplementJobAttributionReason
	}
}

type reviewAuthorshipAssessment struct {
	selfApproval         string
	unknownImplementer   string
	unattributedReviewer string
}

func (a *reviewAuthorshipAssessment) absorb(other reviewAuthorshipAssessment) {
	if a.selfApproval == "" {
		a.selfApproval = other.selfApproval
	}
	if a.unknownImplementer == "" {
		a.unknownImplementer = other.unknownImplementer
	}
	if a.unattributedReviewer == "" {
		a.unattributedReviewer = other.unattributedReviewer
	}
}

func (a reviewAuthorshipAssessment) failureReason() string {
	// Keep the operator-facing cause stable when a round contains multiple
	// disqualified approvals.
	for _, reason := range []string{a.selfApproval, a.unknownImplementer, a.unattributedReviewer} {
		if reason = strings.TrimSpace(reason); reason != "" {
			return reason
		}
	}
	return ""
}

func (g PolicyMergeGate) assessReviewAuthor(
	ctx context.Context,
	job db.Job,
	payload JobPayload,
	implementingAgents map[string]implementerIdentity,
	missingImplementerReason string,
) (reviewAuthorshipAssessment, error) {
	var assessment reviewAuthorshipAssessment
	reviewer, reviewerFromRole := effectiveReviewerIdentity(job, payload)
	switch {
	case reviewer == "":
		assessment.unattributedReviewer = "latest review round's approval has no recorded reviewer author; an independent reviewer cannot be verified"
	case len(implementingAgents) == 0:
		assessment.unknownImplementer = missingImplementerReason
	default:
		if _, selfApproved := implementingAgents[reviewer]; selfApproved {
			assessment.selfApproval = fmt.Sprintf("latest review round's approval was authored by %s, the implementing agent; an independent reviewer is required", reviewer)
			return assessment, nil
		}
		if _, _, err := g.sameRuntimeFamilyAsImplementer(ctx, job.ID, reviewer, reviewerFromRole, payload.EffectiveRuntime, implementingAgents); err != nil {
			return assessment, err
		}
	}
	return assessment, nil
}

func reviewJobRecordedAfter(left db.Job, right db.Job) bool {
	if after, decided := recordedTimestampAfter(left.UpdatedAt, right.UpdatedAt); decided {
		return after
	}
	if after, decided := recordedTimestampAfter(left.CreatedAt, right.CreatedAt); decided {
		return after
	}
	return false
}

func reviewJobSupersedes(leftJob db.Job, leftPayload JobPayload, rightJob db.Job, rightPayload JobPayload) bool {
	leftRound := reviewRoundKeyForJob(leftJob, leftPayload)
	rightRound := reviewRoundKeyForJob(rightJob, rightPayload)
	if (leftRound.name != "") != (rightRound.name != "") {
		// The two rows come from different dispatch paths and their rounds cannot be
		// ordered against each other: the engine always stamps review-N, while
		// `gitmoot agent review <reviewer> --repo <o/r> --pr <N> --head-sha <H>`
		// creates a row with the head set and NO round. Ranking them would let one
		// path hide the other's live or blocking evidence, so a real verdict may
		// resolve only a row that has already settled WITHOUT one -- no result at
		// all, or a decision that is not a verdict (for example "skipped").
		//
		// That single exception is load-bearing: such a row is a settled non-answer,
		// so nothing is hidden by resolving it, and it is otherwise inescapable.
		// `gitmoot job retry` and `gitmoot job cancel` both refuse a succeeded job,
		// and re-polling the same head dispatches nothing because the round already
		// has a job, so the CLI re-review this gate's own error message asks for is
		// the only exit. Queued, running, failed and cancelled rows keep blocking:
		// their exits are settlement and `gitmoot job retry`, which mutate the row
		// itself rather than adding a second one.
		return isSettledNonVerdictReview(rightJob, rightPayload) && reviewJobRecordedAfter(leftJob, rightJob)
	}
	if reviewRoundKeyAfter(leftRound, rightRound) {
		return true
	}
	if reviewRoundKeyAfter(rightRound, leftRound) || !sameReviewRoundKey(leftRound, rightRound) {
		return false
	}
	return reviewJobRecordedAfter(leftJob, rightJob)
}

// isSettledNonVerdictReview reports whether a review row has reached a terminal
// state carrying no verdict: succeeded with no result, or with a decision the
// gate does not recognize as one. Such a row can never become a verdict on its
// own, and its state alone proves no reviewer work is still in flight.
func isSettledNonVerdictReview(job db.Job, payload JobPayload) bool {
	if JobState(job.State) != JobSucceeded {
		return false
	}
	if payload.Result == nil {
		return true
	}
	return !isReviewReplacementDecision(payload.Result.Decision)
}

// isRoundHistoryDuplicate reports whether a delegated review row is a SUB-REVIEW
// of another review job for the same task. Those historical rows are
// round-history duplicates of their parent (#1737: a lens child's id is its
// parent's id plus a suffix), so they must not compete for the latest round.
//
// A delegated review whose parent is NOT a review job for this task is the
// gate's own required review, not a duplicate of one. A #332 integration-worktree
// review is exactly that shape -- the engine clears its HeadSHA, so it can never
// appear in reviewsAtHead -- and excluding it from round selection deadlocks the
// merge (#388).
func isRoundHistoryDuplicate(job db.Job, taskReviewIDs map[string]struct{}) bool {
	if !isDelegationChild(job) {
		return false
	}
	_, parentIsTaskReview := taskReviewIDs[strings.TrimSpace(job.ParentJobID)]
	return parentIsTaskReview
}

// reviewRoundKey is the ONE ordering key for the review rows of a task, shared by
// every decision that ranks them: supersession, latest-round selection and
// eligibility. An engine round orders by its number. A row dispatched by
// `gitmoot agent review <reviewer> --repo <o/r> --pr <N> --head-sha <H>` carries
// no round and orders by when its verdict was RECORDED -- UpdatedAt, falling back
// to CreatedAt -- never by dispatch time alone.
//
// Dispatch time cannot express verdict recency: `gitmoot job retry` re-runs a row
// IN PLACE, keeping created_at and bumping updated_at, so the EARLIEST-created row
// can hold the NEWEST verdict. Ranking by created_at let a later-created but
// earlier-recorded approval discard a retried row's changes_requested and merge.
type reviewRoundKey struct {
	name       string
	recordedAt string
	createdAt  string
}

func reviewRoundKeyForJob(job db.Job, payload JobPayload) reviewRoundKey {
	round := strings.TrimSpace(payload.ReviewRound)
	if round != "" {
		return reviewRoundKey{name: round}
	}
	return reviewRoundKey{recordedAt: job.UpdatedAt, createdAt: job.CreatedAt}
}

// reviewRoundKeyRecency is the single recency comparison behind both key
// operations below. Its precedence is the same as reviewJobRecordedAfter's, so a
// round key and a job row can never disagree about which of two rows is newer.
func reviewRoundKeyRecency(left reviewRoundKey, right reviewRoundKey) (after bool, decided bool) {
	if after, decided := recordedTimestampAfter(left.recordedAt, right.recordedAt); decided {
		return after, true
	}
	return recordedTimestampAfter(left.createdAt, right.createdAt)
}

func reviewRoundKeyAfter(left reviewRoundKey, right reviewRoundKey) bool {
	leftExplicit := left.name != ""
	rightExplicit := right.name != ""
	if leftExplicit != rightExplicit {
		return leftExplicit
	}
	if leftExplicit {
		return reviewRoundAfter(left.name, right.name)
	}
	after, decided := reviewRoundKeyRecency(left, right)
	return decided && after
}

func sameReviewRoundKey(left reviewRoundKey, right reviewRoundKey) bool {
	leftExplicit := left.name != ""
	rightExplicit := right.name != ""
	if leftExplicit || rightExplicit {
		return leftExplicit && rightExplicit && left.name == right.name
	}
	// Two roundless rows are the same round exactly when no persisted timestamp
	// separates them: recordedTimestampAfter decides only when both values parse
	// and differ, so an unparseable or equal pair stays one conservative round
	// rather than being ordered by job id.
	_, decided := reviewRoundKeyRecency(left, right)
	return !decided
}

func isDelegationChild(job db.Job) bool {
	return strings.TrimSpace(job.ParentJobID) != "" && strings.TrimSpace(job.DelegationID) != ""
}

func isReviewReplacementDecision(decision string) bool {
	switch decision {
	case "approved", "changes_requested", "blocked", "failed":
		return true
	default:
		return false
	}
}

func recordedTimestampAfter(left string, right string) (after bool, decided bool) {
	leftTime, leftOK := parseStoredJobTime(left)
	rightTime, rightOK := parseStoredJobTime(right)
	if !leftOK || !rightOK || leftTime.Equal(rightTime) {
		return false, false
	}
	return leftTime.After(rightTime), true
}

func (g PolicyMergeGate) ensureBranchFresh(ctx context.Context, repo github.Repository, request MergeRequest, pr github.PullRequest, headSHA string) (MergeDecision, bool, error) {
	base := strings.TrimSpace(pr.BaseRef)
	if base == "" {
		base = strings.TrimSpace(pr.BaseSHA)
	}
	if base == "" {
		decision, err := g.block(ctx, request, headSHA, "pull request base ref is missing", MergeBlockTransient)
		return decision, true, err
	}
	compare, err := g.GitHub.CompareCommits(ctx, repo, base, headSHA)
	if err != nil {
		return MergeDecision{}, false, err
	}
	status := strings.ToLower(strings.TrimSpace(compare.Status))
	if compare.BehindBy > 0 || status == "behind" || status == "diverged" {
		if mergeableWithoutConflict(pr) && g.baseAllowsBehindMerge(ctx, repo, base) {
			// #1865: the base has moved, and GitHub does not require an
			// up-to-date head here. Requesting the update at this point would
			// create a merge commit and supersede the head the verdict is bound
			// to within seconds, buying a fresh paid review round. Merge the
			// reviewed head instead.
			//
			// #2068: THE DISCRIMINATOR IS CONFLICT, NOT COMPARE STATUS. This
			// read `status != "diverged"` and so could not fire for any pull
			// request: GitHub reports "diverged" for any branch carrying its own
			// commits, and "behind" requires ahead_by == 0, which is not a PR.
			// Measured 2026-09-08 on this repo, five of five open PRs reported
			// diverged (behind_by 2..9, ahead_by 1..5) and zero reported behind,
			// so the exemption was unreachable and every base move re-entered
			// the update path - the churn #1865 exists to prevent.
			//
			// "diverged" answers "do both refs have unique commits", which is
			// true of every open PR the moment its base moves. It does NOT mean
			// the merge conflicts: PR #2062 was diverged and CLEAN at the same
			// time. GitHub answers conflict separately, in `mergeable`, which
			// this gate already reads a few frames up.
			//
			// Unknown mergeability must not reach the native merge. The
			// reviewed head is preserved below.
			return MergeDecision{}, false, nil
		}
		// Evaluate reaches branch freshness only after reviewAndCIGateMiss.
		// headSHA is therefore the exact commit whose approval authorized this
		// merge attempt. Never mutate that authorization target as part of the
		// attempt itself.
		reason := fmt.Sprintf(
			"approved head %s requires a branch update from %s; update refused because it would invalidate the exact-head review. Update the branch explicitly, then obtain a new review for the new head",
			headSHA, base,
		)
		decision, blockErr := g.block(ctx, request, headSHA, reason, MergeBlockTransient)
		return decision, true, blockErr
	}
	if status != "" && status != "ahead" && status != "identical" {
		decision, err := g.block(ctx, request, headSHA, fmt.Sprintf("pull request branch freshness is unknown: compare status %q", compare.Status), MergeBlockTransient)
		return decision, true, err
	}
	return MergeDecision{}, false, nil
}

// mergeableWithoutConflict reports whether GitHub has COMPUTED this pull
// request's mergeability and says the merge does not conflict (#2068).
//
// This is the question the behind-merge exemption actually asks. `compare.status`
// answers a different one - whether both refs carry unique commits - and is
// "diverged" for every open pull request whose base has moved, conflicting or
// not.
//
// A nil Mergeable is UNKNOWN, never "fine": GitHub computes mergeability
// asynchronously, so a PR read moments after a base move legitimately returns
// nil, and a token that cannot see it returns nil too. Both must keep the
// native merge closed, with the reviewed head preserved for an explicit update
// followed by a new exact-head review.
func mergeableWithoutConflict(pr github.PullRequest) bool {
	return pr.Mergeable != nil && *pr.Mergeable
}

// baseAllowsBehindMerge reports whether a head that is merely BEHIND base may be
// merged without first requesting a branch update (#1865).
//
// It FAILS CLOSED: an undetermined protection read never merges or changes the
// reviewed head.
func (g PolicyMergeGate) baseAllowsBehindMerge(ctx context.Context, repo github.Repository, base string) bool {
	if g.GitHub == nil {
		return false
	}
	required, known, err := g.GitHub.BaseRequiresUpToDateHead(ctx, repo, base)
	if err != nil || !known {
		return false
	}
	return !required
}

func (g PolicyMergeGate) ensureReviewMatchesHead(ctx context.Context, request MergeRequest, payload JobPayload, headSHA string, agent string) error {
	reviewHead := strings.TrimSpace(payload.HeadSHA)
	if reviewHead == headSHA {
		return nil
	}
	if reviewHead != "" {
		if g.GitHub != nil && effectiveReviewDecision(payload.Result, request.ReviewBlockingSeverity) == "approved" {
			if repo, err := parseRepoFullName(request.Repo); err == nil {
				if comparison, compareErr := g.GitHub.CompareCommits(ctx, repo, reviewHead, headSHA); compareErr == nil && strings.EqualFold(strings.TrimSpace(comparison.Status), "ahead") {
					return fmt.Errorf(
						"approval from %s is bound to ancestor head %s, not the current head. Remedy: dispatch one independent review",
						agent, reviewHead)
				}
			}
		}
		return fmt.Errorf(
			"latest review from %s is bound to head %s, not the current head. Remedy: dispatch one independent review",
			agent, reviewHead)
	}
	// A review that ran in an integration worktree (#332 decompose-and-verify)
	// has its inherited HeadSHA deliberately cleared by the engine
	// (allocateAndEnqueueDelegation in engine.go): the worktree carries no
	// branch and is validated against its own fresh HEAD, not the parent PR
	// head. Such a review legitimately records no head SHA, so accepting it here
	// is what lets a gate-required integration review advance instead of
	// deadlocking (#388). This is narrow: a normal review with a mismatched
	// non-empty head still fails above, and a normal review missing a head SHA
	// but lacking the integration-worktree markers still fails below.
	if isIntegrationWorktreeReview(payload) {
		return nil
	}
	return fmt.Errorf("latest review from %s does not record a head SHA; Remedy: rerun one independent review", agent)
}

// isIntegrationWorktreeReview reports whether the review job ran in a
// gitmoot-managed delegation worktree (it carries both a delegation id and an
// allocated worktree path). The engine clears the inherited HeadSHA for exactly
// these children so they validate against their isolated worktree HEAD, mirroring
// isDelegationWorktreeChild in the daemon's checkout validation.
// effectiveReviewerIdentityName resolves a review row's author: the agent when
// the row records one, otherwise the normalized ActingOrgRole. OpenExternalJob
// supports a role IN PLACE OF an agent (mailbox.go persists the normalized role
// and leaves the job's Agent empty), so keying on job.Agent alone made a role's
// objection unanswerable by that same role (#1950 F2) and rendered diagnostics
// with a blank author.
//
// SCOPE OF THIS HELPER, STATED WITHOUT A COUNT ON PURPOSE (#1950 F5). Every
// reviewer-identity read IN THIS FILE resolves through it - supersession at the
// evaluated head and for headless rows, the at-head and latest-round approval
// arms, implementer attribution, and every author-bearing diagnostic and durable
// approval-evidence event. Earlier versions of this comment claimed "all three
// sites", then all five; each count was wrong within a round, and quoting one
// here is the habit those rounds should have ended.
//
// IT IS NOT THE WHOLE REPOSITORY, and two consumers outside this file are known
// NOT to use it, deliberately left for routing rather than silently swept in:
//   - review_loop.go's FindRepeatedReviewers drops a role-authored verdict,
//     because db.SucceededReviewVerdict carries only Agent and would need the
//     role plumbed through awaited_facts.go's query first;
//   - proof/project.go reports a role-authored review as not comparable, so its
//     independence attribute stays unknown rather than being computed. That is
//     conservative - it emits no false independence claim - but incomplete.
//
// reviewRowCanRetireAnObjection reports whether a row may supersede a live
// changes_requested objection. It is DEFAULT-DENY by construction: every clause
// returns false and the final true is reachable only by a row that positively
// qualifies as an authoritative verdict about the evaluated head.
//
// The shape is the point (#1950 F6). Rounds 5, 7 and 8 are one defect class - the
// candidate set admitting rows it should not - and each round narrowed a denylist
// that still admitted by default, so the next probe found the next shape: a stale
// head, then blocked and failed rows, then an approved fan-out announcement. Under
// default-deny an unenumerated row kind cannot retire an objection at all, so the
// failure direction is a visible block rather than a silent merge.
//
// EVERY CLAUSE HERE IS MEASURED, and the list is deliberately no longer than that.
// A speculative clause would be a claim rather than a guard, and it is also the
// direction that starts refusing valid merges:
//   - SUCCEEDED: a blocked or failed row is not a verdict, and it is itself absent
//     from the blocking population, so admitting it retires an objection and
//     leaves nothing behind to block.
//   - a non-nil result: a row without one is not a verdict and cannot answer an
//     objection.
//   - HEAD APPLICABILITY, empty-or-equal: a row naming a different head describes
//     different code (#1950 F5). Empty is admitted deliberately, because a headless
//     replacement is the same class as a headless objection and must be able to
//     answer it.
//
// reviewRowIsVerdictAboutHead is the ONE question both sides of supersession
// share: is this row a verdict about THIS head at all? It is deliberately a
// one-row test. Identity, decision class and recency are RELATIONAL - properties
// of a PAIR of rows - so they cannot live here and stay at the callers.
//
// Extracted because #1950 P1-B was a claim, not a mechanism: the previous round
// reported "the same predicate governs the objection side" while the helper had
// ONE call site and the at-head loop still tested a bare Result != nil. The
// call-site count is now asserted by a test that reads this file, so the property
// is checkable by someone who does not trust the comment.
func reviewRowIsVerdictAboutHead(job db.Job, payload JobPayload, headSHA string) bool {
	return reviewRowCanRetireAnObjection(job, payload, headSHA)
}

func reviewRowCanRetireAnObjection(job db.Job, payload JobPayload, headSHA string) bool {
	if JobState(job.State) != JobSucceeded {
		return false
	}
	if payload.Result == nil {
		return false
	}
	if head := strings.TrimSpace(payload.HeadSHA); head != "" && head != headSHA {
		return false
	}
	// ATTRIBUTABLE PROVENANCE, REQUIRED ONLY OF A HEADLESS ROW (#1950 F5, second
	// instance). The clause exists because a probe MERGED: an engine-inserted row
	// with neither head nor round satisfied every clause above, retired a live
	// session objection, and was then itself excluded from the blocking population
	// as the unattributable remnant it is.
	//
	// But requiring it of EVERY row over-blocked the most ordinary supported shape
	// there is. A CLI review carries a HeadSHA - agent_dispatch resolves it from the
	// PR and hard-errors without one - and carries NEITHER a round nor
	// ExternallyDriven, which is set only by CreateExternallyDrivenJobWithEvent
	// (internal/db/store_jobs.go:184). So the first version of this clause refused a
	// succeeded CLI approval at the evaluated head, deadlocking a PR that a human
	// had legitimately re-reviewed. I had measured "CLI review: head always, round
	// never" earlier in this same campaign and did not apply it here.
	//
	// The head clause above forces a non-empty head to EQUAL the evaluated head, so
	// such a row is attributable BY ITS HEAD: it demonstrably speaks about this
	// exact commit. Only a HEADLESS row needs a second source of attribution, which
	// is exactly the remnant the probe found. Guarding the narrow case rather than
	// the general one is the whole difference between the two.
	if strings.TrimSpace(payload.HeadSHA) == "" &&
		!job.ExternallyDriven && strings.TrimSpace(payload.ReviewRound) == "" {
		return false
	}
	// LINKAGE, AND THIS IS THE CLAUSE MY OWN ROUND-9 PROBE TALKED ME OUT OF (#1950
	// F6). A delegation child's verdict is never a standalone verdict about this
	// head - which is exactly why the objection scan already excludes it. Not
	// excluding it HERE made the two sides asymmetric: such a row was admitted as a
	// superseding candidate, retired a live session objection, and was then absent
	// from the blocking population, so it cleared a block it could never impose and
	// the PR merged.
	//
	// Round 9 probed a delegation-child candidate, measured that it needed no
	// clause, and reported that. The probe carried an explicit ROUND, so what
	// refused it was reviewRoundKey declining to order a round against a roundless
	// objection - not the linkage. A ROUNDLESS externally-driven child is ordered by
	// timestamp instead and nothing refused it. One shape of a thing is not the
	// class, and "measured, no clause needed" is only as wide as the shape measured.
	if isDelegationChild(job) {
		return false
	}
	return true
}

func effectiveReviewerIdentityName(job db.Job, payload JobPayload) string {
	name, _ := effectiveReviewerIdentity(job, payload)
	return name
}

// effectiveReviewerIdentity is THE Agent-first/normalized-role rule, in ONE
// place. It reports the resolved identity and whether it came from the acting
// role, because the attribution collector needs that distinction while the
// headless scan does not.
//
// It exists because the policy was written TWICE - once here and once inline in
// collectImplementerAttributionMatching - and #1950 F4 is the observation that
// two copies of a rule can drift even while they currently agree. The collector
// keeps its own conditional-write semantics (a role must not downgrade an agent
// already recorded under the same name); what it no longer keeps is a second copy
// of how an identity is DERIVED.
func effectiveReviewerIdentity(job db.Job, payload JobPayload) (string, bool) {
	return ReviewerIdentity(job.Agent, payload.ActingOrgRole)
}

// ReviewerIdentity is that same rule as a pure function of the two STORED
// fields, exported so consumers outside this package resolve an identity the
// same way instead of keeping a third copy (#2008).
//
// Routing-sensitive consumers such as review_loop.go's FindRepeatedReviewers
// call this instead of comparing bare job.Agent, so a role-authored review
// (empty agent, recorded acting role) is attributed to its normalized role.
//
// The db layer does NOT call this and must not: workflow depends on db and never
// the reverse, so db.SucceededReviewVerdict carries the role RAW and the folding
// happens here. That keeps one rule rather than one rule and one lowercase.
func ReviewerIdentity(agent, actingOrgRole string) (string, bool) {
	if trimmed := strings.TrimSpace(agent); trimmed != "" {
		return trimmed, false
	}
	if role := NormalizeActingOrgRole(actingOrgRole); role != "" {
		return role, true
	}
	return "", false
}

func isIntegrationWorktreeReview(payload JobPayload) bool {
	return strings.TrimSpace(payload.DelegationID) != "" && strings.TrimSpace(payload.WorktreePath) != ""
}

func (g PolicyMergeGate) ensureStatuses(ctx context.Context, repo github.Repository, pullRequest int64, baseRef string, headSHA string) error {
	externalCount, positive, err := g.evaluateStatuses(ctx, repo, pullRequest, baseRef, headSHA)
	if err != nil {
		return err
	}
	if externalCount == 0 {
		return g.concludeNoExternalCI(ctx, repo, pullRequest, headSHA)
	}
	if g.carryRequiresCI && positive == 0 {
		return mergeBlocked{
			reason: fmt.Sprintf("head %s has no external CI that ran and passed (only skipped or neutral checks); a review verdict carried from an earlier head needs one, so dispatch a review of the head", shortSHA(headSHA)),
			class:  MergeBlockTransient,
		}
	}
	return nil
}

// evaluateStatuses applies the native merge gate's explicit state semantics and
// returns the total external status/check count. The caller chooses its
// zero-signal policy: the native gate uses its bounded no-CI machinery.
//
// #2605: a check run whose state is action_required and whose name is NOT a
// required status-check context of the protection on baseRef is ignored
// entirely (neither counted nor blocking). That needs the protection to be
// KNOWN; an unknown protection, an empty baseRef or a lookup error keeps the
// old fail-closed block. The lookup runs lazily, only when such a check is
// seen and at most once per evaluation. Every other check still counts: a
// pending non-required check holds the gate and a failed one blocks it,
// because either can still be the real verdict on the head.
//
// A skipped check still means the head REPORTED CI, so it counts toward the
// returned total and can never send the caller down the no-CI path. And once
// a check was skipped, every required context other than the gate's own must
// have reported as a check run or a commit status; a required context that
// has not reported holds the gate pending, never success (#2605 review).
func (g PolicyMergeGate) evaluateStatuses(ctx context.Context, repo github.Repository, pullRequest int64, baseRef string, headSHA string) (count int, positive int, err error) {
	status, err := g.GitHub.GetCombinedStatus(ctx, repo, headSHA)
	if err != nil {
		return 0, 0, err
	}
	externalStatusCount := 0
	reported := make(map[string]bool, len(status.Statuses))
	for _, item := range status.Statuses {
		reported[strings.TrimSpace(item.Context)] = true
		if strings.HasPrefix(item.Context, "gitmoot/") {
			if item.Context == GitmootMergeGateContext {
				continue
			}
			if statusPending(item.State) {
				return 0, 0, mergePending{reason: fmt.Sprintf("gitmoot status %q is pending", item.Context)}
			}
			if item.State != "success" {
				return 0, 0, mergeBlocked{reason: fmt.Sprintf("gitmoot status %q is %s", item.Context, item.State)}
			}
			continue
		}
		externalStatusCount++
		if statusPending(item.State) {
			return 0, 0, mergePending{reason: "external commit status " + item.Context + " is pending"}
		}
		if item.State != "success" {
			return 0, 0, mergeBlocked{reason: "external commit status " + item.Context + " is not successful"}
		}
		positive++
	}

	checks, err := g.GitHub.ListCheckRunsForRef(ctx, repo, headSHA)
	if err != nil {
		return 0, 0, err
	}
	externalCheckCount := 0
	skippedCount := 0
	var (
		requiredLoaded bool
		requiredKnown  bool
		required       map[string]bool
	)
	for _, check := range checks {
		name := strings.TrimSpace(check.Name)
		reported[name] = true
		if name == GitmootMergeGateContext {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(check.State), "action_required") {
			if !requiredLoaded {
				requiredLoaded = true
				requiredKnown, required = g.requiredStatusCheckContexts(ctx, repo, baseRef)
			}
			if requiredKnown && name != "" && !required[name] {
				skippedCount++
				continue
			}
		}
		externalCheckCount++
		if checkPending(check) {
			if name == "" {
				name = "unnamed check"
			}
			return 0, 0, mergePending{reason: fmt.Sprintf("external CI check %q is pending", name)}
		}
		if !checkPassed(check) {
			if name == "" {
				name = "unnamed check"
			}
			return 0, 0, mergeBlocked{reason: fmt.Sprintf("external CI check %q is not successful", name)}
		}
		if checkSucceeded(check) {
			positive++
		}
	}
	if skippedCount > 0 {
		var missing []string
		for name := range required {
			if name != "" && name != GitmootMergeGateContext && !reported[name] {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return 0, 0, mergePending{reason: fmt.Sprintf("required status check %q has not reported", missing[0])}
		}
	}
	return externalCheckCount + externalStatusCount + skippedCount, positive, nil
}

// requiredStatusCheckContexts loads the required status-check contexts of the
// protection on baseRef as a set. known=false for an empty baseRef, an
// undetermined protection or a lookup error, so evaluateStatuses fails closed
// (#2605).
func (g PolicyMergeGate) requiredStatusCheckContexts(ctx context.Context, repo github.Repository, baseRef string) (bool, map[string]bool) {
	baseRef = strings.TrimSpace(baseRef)
	if baseRef == "" {
		return false, nil
	}
	contexts, known, err := g.GitHub.RequiredStatusCheckContexts(ctx, repo, baseRef)
	if err != nil || !known {
		return false, nil
	}
	required := make(map[string]bool, len(contexts))
	for _, name := range contexts {
		required[strings.TrimSpace(name)] = true
	}
	return true, required
}

// concludeNoExternalCI is the layered defense for the #596 no-CI race. When a
// head reports zero external commit-statuses AND zero check-runs, it decides —
// across daemon polls — whether that truly means "this repo has no CI at this
// head" or merely "GitHub Actions has not created the run yet". Every layer is
// TIME-BOUNDED and measured from a SINGLE persisted first-zero observation at the
// head (recordOrLoadFirstZero), so no path can hold the gate pending forever and
// a new head resets every window together.
//
// Layer 2 (workflow-awareness): if `.github/workflows/` demonstrably exists at
// the head tree, a zero observation is most likely an Actions creation lag, so
// the gate stays pending — but only until MaxCIWait has elapsed with the head
// unchanged. Past that bound the workflows demonstrably never produce a check for
// this head (docs-only PRs under paths filters, tag-only / workflow_dispatch-only
// workflows, or a branch the workflows do not target), so the gate falls through
// and concludes no-CI rather than wedging the merge forever. A workflow-read error
// fails SAFE toward the grace path (treated as workflows-unknown), never toward an
// instant stamp.
//
// Layer 1 (grace deferral): otherwise, require TWO consecutive zero-external
// observations at the SAME head, at least MinCIWait apart, before concluding. The
// gate is retried every daemon poll, so a pending return is cheap and a genuinely
// CI-less repo merges exactly one grace window later.
//
// Layer 3 (require_external_ci): reached only AFTER the window above elapses with
// still-zero external CI (i.e. NOT during the creation-lag race). If the operator
// requires external CI, the empty gate hard-blocks rather than ever stamping
// gitmoot/ci — but as a MergeBlockTransient (an absent external CI is a
// repo-config/operator-policy condition, not a template-quality defect), so the
// trace-harvester never scores it as a false negative (#465).
func (g PolicyMergeGate) concludeNoExternalCI(ctx context.Context, repo github.Repository, pullRequest int64, headSHA string) error {
	shortHead := shortSHA(headSHA)
	now := g.now()

	// Persist (or read) the first zero-external observation at this head. All layers
	// measure their windows from this single persisted clock, and a new head resets
	// it — so no layer can conclude in the Actions creation-lag window and none can
	// hold pending forever.
	firstZero, err := g.recordOrLoadFirstZero(ctx, repo.FullName(), pullRequest, headSHA, now)
	if err != nil {
		return err
	}
	elapsed := now.Sub(firstZero)

	// Layer 2: workflows demonstrably exist at this head — a zero observation is
	// almost certainly an Actions creation lag, so stay pending, BOUNDED by
	// MaxCIWait. Past that bound with the head unchanged and still zero external CI,
	// the workflows genuinely never produce a check for this head, so fall through.
	if g.headHasWorkflows(ctx, repo, headSHA) {
		if elapsed < g.maxCIWait() {
			return mergePending{reason: fmt.Sprintf("repository has GitHub Actions workflows but no check run has appeared yet at head %s; waiting up to %s for CI to be created", shortHead, g.maxCIWait())}
		}
		// Bound elapsed: conclude no external CI for this head.
	} else if elapsed < g.minCIWait() {
		// Layer 1: grace deferral — no workflows detected, but wait one grace window
		// in case GitHub Actions simply has not created the run yet.
		return mergePending{reason: fmt.Sprintf("waiting to confirm no external CI at head %s; grace window has not elapsed since the first zero observation", shortHead)}
	}

	// Confident that no external CI will appear at this head (the workflow/grace
	// window elapsed with the head unchanged and still zero external observations).

	// Layer 3: operator requires external CI — never stamp the empty gate. This is
	// a repo-config/operator-policy condition, not a template defect, so it blocks
	// as MergeBlockTransient (unharvested), and only here — never during the
	// creation-lag race handled above.
	if g.carryRequiresCI {
		return mergeBlocked{
			reason: fmt.Sprintf("head %s reports no external CI; a review verdict carried from an earlier head needs CI that ran and passed at the head, so dispatch a review of the head", shortHead),
			class:  MergeBlockTransient,
		}
	}
	if g.lowRiskRequiresCI {
		return mergeBlocked{
			reason: fmt.Sprintf("%shead %s reports no external CI; low-risk auto-merge requires real green CI", LowRiskAutoMergeLeaveOpenPrefix, shortHead),
			class:  MergeBlockTransient,
		}
	}
	if g.RequireExternalCI {
		return mergeBlocked{
			reason: fmt.Sprintf("merge gate requires external CI but head %s still reports none after waiting for CI to appear; set [merge_gate] require_external_ci = false to allow no-CI merges, or ensure the CI workflow runs on this pull request", shortHead),
			class:  MergeBlockTransient,
		}
	}

	// Genuinely no external CI at this head: stamp the synthetic gitmoot/ci success.
	_, err = g.GitHub.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        repo,
		SHA:         headSHA,
		State:       "success",
		Context:     gitmootNoCIContext,
		Description: "No external CI reported",
	})
	return err
}

// recordOrLoadFirstZero persists (or reads) the first zero-external CI observation
// at headSHA and returns the effective first-zero timestamp used to measure the
// grace/max windows. A missing row, a head change, or an unreadable stored
// timestamp all (re)record `now` and return it — the fail-SAFE direction, so the
// caller measures a full window from a trustworthy clock instead of concluding
// early off a stale or corrupt observation.
func (g PolicyMergeGate) recordOrLoadFirstZero(ctx context.Context, repoFullName string, pullRequest int64, headSHA string, now time.Time) (time.Time, error) {
	obs, err := g.Store.GetNoCIObservation(ctx, repoFullName, pullRequest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, err
	}
	if err == nil && obs.HeadSHA == headSHA {
		if firstZero, parseErr := time.Parse(time.RFC3339Nano, obs.FirstZeroAt); parseErr == nil {
			return firstZero, nil
		}
		// Corrupt timestamp: fall through to re-record `now`.
	}
	if recordErr := g.Store.UpsertNoCIObservation(ctx, db.NoCIObservation{
		RepoFullName: repoFullName,
		PullRequest:  pullRequest,
		HeadSHA:      headSHA,
		FirstZeroAt:  now.Format(time.RFC3339Nano),
	}); recordErr != nil {
		return time.Time{}, recordErr
	}
	return now, nil
}

// headHasWorkflows reports whether the head tree carries a `.github/workflows/`
// directory (#596, layer 2). It probes the OPTIONAL workflowAwareGitHub
// capability and caches the immutable per-head result. A client without the
// capability, or a read error, returns false so the caller falls through to the
// grace path — the fail-safe direction (never an instant no-CI stamp).
func (g PolicyMergeGate) headHasWorkflows(ctx context.Context, repo github.Repository, headSHA string) bool {
	aware, ok := g.GitHub.(workflowAwareGitHub)
	if !ok {
		return false
	}
	if present, cached := lookupWorkflowPresence(repo.FullName(), headSHA); cached {
		return present
	}
	present, err := aware.WorkflowsExistAtRef(ctx, repo, headSHA)
	if err != nil {
		// Fail safe toward grace; do NOT cache a transient error.
		return false
	}
	storeWorkflowPresence(repo.FullName(), headSHA, present)
	return present
}

func shortSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func reviewRoundAfter(left string, right string) bool {
	leftNumber, leftOK := reviewRoundNumber(left)
	rightNumber, rightOK := reviewRoundNumber(right)
	if leftOK && rightOK {
		return leftNumber > rightNumber
	}
	if leftOK != rightOK {
		return leftOK
	}
	return left > right
}

// block records a not-ready block at the given quality classification (#465). The
// class drives the Mode-A trace-harvester AND is persisted on the merge-gate row
// (#1562): a transient/infra block is self-clearing, so an exit path outside this
// call stack must be able to tell it apart from an authoritative rejection. It
// still never changes the block transition itself. Call sites pass
// MergeBlockQuality for authoritative template-quality rejections (external CI
// failed, blocking review captured, closed without merge) and MergeBlockTransient
// for branch-staleness/infra conditions.
func (g PolicyMergeGate) block(ctx context.Context, request MergeRequest, sha string, reason string, class MergeBlockClass) (MergeDecision, error) {
	if err := g.Store.UpsertMergeGate(ctx, db.MergeGate{RepoFullName: request.Repo, PullRequest: int64(request.PullRequest), State: "blocked", Reason: reason, BlockClass: int(class)}); err != nil {
		return MergeDecision{}, err
	}
	if sha != "" {
		repo, err := parseRepoFullName(request.Repo)
		if err != nil {
			return MergeDecision{}, err
		}
		if _, err := g.GitHub.CreateCommitStatus(ctx, github.CommitStatusInput{
			Repo:        repo,
			SHA:         sha,
			State:       "failure",
			Context:     GitmootMergeGateContext,
			Description: commitStatusDescription(reason),
		}); err != nil {
			return MergeDecision{}, err
		}
	}
	return MergeDecision{Reason: PlainReason(reason), BlockClass: class}, nil
}

func (g PolicyMergeGate) pending(ctx context.Context, request MergeRequest, sha string, reason string) (MergeDecision, error) {
	if err := g.Store.UpsertMergeGate(ctx, db.MergeGate{RepoFullName: request.Repo, PullRequest: int64(request.PullRequest), State: "pending", Reason: reason}); err != nil {
		return MergeDecision{}, err
	}
	if sha != "" {
		repo, err := parseRepoFullName(request.Repo)
		if err != nil {
			return MergeDecision{}, err
		}
		// The ready_to_merge task state is the retry authority. Publishing this
		// status is observability only; a transient forge failure must not strand
		// an approved review before the daemon can re-evaluate pending CI (#1708).
		_, _ = g.GitHub.CreateCommitStatus(ctx, github.CommitStatusInput{
			Repo:        repo,
			SHA:         sha,
			State:       "pending",
			Context:     GitmootMergeGateContext,
			Description: commitStatusDescription(reason),
		})
	}
	return MergeDecision{Ready: true, Reason: PlainReason(reason)}, nil
}

func commitStatusDescription(description string) string {
	runes := []rune(description)
	if len(runes) <= commitStatusDescriptionMaxRunes {
		return description
	}
	return string(runes[:commitStatusDescriptionMaxRunes-3]) + "..."
}

func (g PolicyMergeGate) recordMerged(ctx context.Context, request MergeRequest, pr github.PullRequest, mergeSHA string) error {
	if err := g.Store.UpsertMergeGate(ctx, db.MergeGate{RepoFullName: request.Repo, PullRequest: int64(request.PullRequest), State: "merged", Reason: mergeSHA}); err != nil {
		return err
	}
	return g.Store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName:   request.Repo,
		Number:         int64(request.PullRequest),
		URL:            pr.URL,
		HeadBranch:     pr.HeadRef,
		BaseBranch:     pr.BaseRef,
		HeadSHA:        pr.HeadSHA,
		MergeCommitSHA: mergeSHA,
		State:          "merged",
	})
}

type mergeBlocked struct {
	reason string
	// class, when non-zero (MergeBlockNone), overrides the default MergeBlockQuality
	// classification the ensureStatuses handler assigns a mergeBlocked. It lets the
	// require_external_ci empty-gate block surface as MergeBlockTransient so the
	// trace-harvester does not score an absent-CI/operator-policy condition as a
	// template-quality negative (#465 INFRA-NOISE-FILTERED). Zero means "use the
	// default classification for this error site".
	class MergeBlockClass
}

type mergePending struct {
	reason string
}

func (e mergeBlocked) Error() string {
	return e.reason
}

func (e mergePending) Error() string {
	return e.reason
}

func statusPending(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "pending", "queued", "in_progress", "waiting", "requested":
		return true
	default:
		return false
	}
}

func checkPending(check github.PullRequestCheck) bool {
	bucket := strings.ToLower(strings.TrimSpace(check.Bucket))
	if bucket != "" {
		return bucket == "pending"
	}
	switch strings.ToLower(strings.TrimSpace(check.State)) {
	case "pending", "queued", "in_progress", "waiting", "requested":
		return true
	default:
		return false
	}
}

func checkPassed(check github.PullRequestCheck) bool {
	bucket := strings.ToLower(strings.TrimSpace(check.Bucket))
	if bucket != "" {
		return bucket == "pass" || bucket == "skipping"
	}
	state := strings.ToLower(strings.TrimSpace(check.State))
	return state == "success" || state == "skipped" || state == "neutral"
}

// checkSucceeded reports a check run that ran and passed: a skipped or
// neutral one passes checkPassed but proves nothing. The raw state decides
// when it is known, because a rollup buckets a neutral conclusion as pass.
func checkSucceeded(check github.PullRequestCheck) bool {
	if state := strings.TrimSpace(check.State); state != "" {
		return strings.EqualFold(state, "success")
	}
	return strings.EqualFold(strings.TrimSpace(check.Bucket), "pass")
}

func pullRequestMerged(pr github.PullRequest) bool {
	return pr.Merged || strings.TrimSpace(pr.State) == "merged"
}

func mergeMethod(method string) string {
	method = strings.TrimSpace(method)
	if method == "" {
		return "squash"
	}
	return method
}

// mergeSubject is GitHub's own default squash subject, "<title> (#N)", so a
// repository that checks commit subjects (for example Conventional Commits)
// sees the PR author's title rather than a Gitmoot label (#2552).
func mergeSubject(request MergeRequest, pr github.PullRequest) string {
	if title := strings.TrimSpace(pr.Title); title != "" {
		return fmt.Sprintf("%s (#%d)", title, request.PullRequest)
	}
	if strings.TrimSpace(request.TaskID) == "" {
		return "Gitmoot merge"
	}
	return "Gitmoot merge " + strings.TrimSpace(request.TaskID)
}

func parseRepoFullName(value string) (github.Repository, error) {
	owner, name, ok := strings.Cut(strings.TrimSpace(value), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return github.Repository{}, fmt.Errorf("invalid repo %q", value)
	}
	return github.Repository{Owner: owner, Name: name}, nil
}

// sameRuntimeFamilyAsImplementer reports whether runtime-family diversity is
// absent or cannot be established for an otherwise independent reviewer.
//
// Runtime and verified OMP provider families are an advisory signal. The hard
// merge requirement is one substantive review whose effective identity is not
// among the recorded implementers. Callers enforce that identity boundary before
// reaching this function. A same or unresolved family is recorded on the review
// job for operator visibility but never disqualifies that independent verdict.
func (g PolicyMergeGate) sameRuntimeFamilyAsImplementer(ctx context.Context, reviewJobID string, reviewer string,
	reviewerFromActingRole bool, reviewerRuntime string, implementers map[string]implementerIdentity) (bool, string, error) {
	if g.Store == nil || strings.TrimSpace(reviewer) == "" || len(implementers) == 0 {
		return false, "", nil
	}
	// A role-authored review has no runtime family. Identity independence still
	// applies at the caller and remains the deciding requirement.
	if reviewerFromActingRole {
		return false, "", nil
	}
	reviewerFamily, ok, err := ResolveRuntimeFamily(ctx, g.Store, reviewJobID, reviewer, reviewerRuntime)
	if err != nil {
		return false, "", err
	}
	if !ok {
		reason := fmt.Sprintf(
			"runtime or verified upstream-provider family is unresolved for reviewer %q; runtime-family diversity is advisory, and independent reviewer identity remains eligible",
			reviewer)
		g.recordFamilyObservation(ctx, reviewJobID, mergeGateFamilyUnresolvedEventKind, reason)
		return true, reason, nil
	}
	names := make([]string, 0, len(implementers))
	for name := range implementers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		identity := implementers[name]
		if identity.FromActingRole {
			reason := fmt.Sprintf(
				"runtime or verified upstream-provider family is unavailable for in-session implementer %q; runtime-family diversity for reviewer %s is advisory, and independent reviewer identity remains eligible",
				name, reviewer)
			g.recordFamilyObservation(ctx, reviewJobID, mergeGateFamilyUnresolvedEventKind, reason)
			return true, reason, nil
		}
		family, ok, err := ResolveRuntimeFamily(ctx, g.Store, identity.JobID, name, identity.RecordedRuntime)
		if err != nil {
			return false, "", err
		}
		if !ok {
			reason := fmt.Sprintf(
				"runtime or verified upstream-provider family is unresolved for implementer %q; runtime-family diversity for reviewer %s is advisory, and independent reviewer identity remains eligible",
				name, reviewer)
			g.recordFamilyObservation(ctx, reviewJobID, mergeGateFamilyUnresolvedEventKind, reason)
			return true, reason, nil
		}
		if family == reviewerFamily {
			reason := fmt.Sprintf(
				"reviewer %s and implementer %s used the same runtime family %q; cross-family diversity is preferred but advisory, and their distinct identities remain eligible",
				reviewer, name, reviewerFamily)
			g.recordFamilyObservation(ctx, reviewJobID, mergeGateFamilyAdvisoryEventKind, reason)
			return true, reason, nil
		}
	}
	return false, "", nil
}

// recordFamilyObservation persists the secondary family signal without changing
// the merge decision. IfAbsent prevents one event per kind per daemon poll.
func (g PolicyMergeGate) recordFamilyObservation(ctx context.Context, jobID string, kind string, message string) {
	if g.Store == nil || strings.TrimSpace(jobID) == "" {
		return
	}
	_ = g.Store.AddJobEventIfAbsent(ctx, db.JobEvent{
		JobID:   jobID,
		Kind:    kind,
		Message: message,
	})
}
