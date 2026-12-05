package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/reviewcarry"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// refuseDuringCarriedMerge refuses a review request that has taken its claim
// at head while the merge gate holds head's carry fence (db.ReviewCarryFence):
// the gate took the fence before reading head's claims, so it may not have
// seen this one and may merge on a verdict carried from an earlier head. Not
// dispatching keeps the request from becoming a review the merge never waited
// for. A fence whose holder is gone does not refuse.
func refuseDuringCarriedMerge(ctx context.Context, store *db.Store, repo string, pullRequest int, head string) error {
	key, err := db.ReviewVerdictSubjectKey(repo, pullRequest, head)
	if err != nil {
		return err
	}
	fence, err := store.GetReviewCarryFence(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !workflow.ReviewCarryFenceLive(fence, time.Now().UTC()) {
		return nil
	}
	return fmt.Errorf("review request: the merge gate is merging %s#%d at %s on a review verdict carried from an earlier head (#2853), so this review was not dispatched; re-run it once that merge settles (if the pull request merged, ask for a --post-merge review)", repo, pullRequest, head)
}

// plainReviewRequest reports whether a request adds nothing to the question
// a saved verdict answered, so it may attach to that verdict instead of
// dispatching. Instructions, --full, --supersede, --campaign, evidence or
// related trees, a no-execution contract, or any choice of reviewer, runtime,
// model, effort, session, execution backend or provider asks for a review
// that verdict did not give.
func plainReviewRequest(opts reviewRequestOptions, noExecution, extraInputs bool) bool {
	if noExecution || extraInputs || opts.full || opts.execBackendSet {
		return false
	}
	for _, chosen := range []string{opts.supersede, opts.reviewer, opts.runtime, opts.model, opts.effort, opts.session, opts.execBackend, opts.execProvider, opts.message, opts.workflowID} {
		if strings.TrimSpace(chosen) != "" {
			return false
		}
	}
	return true
}

// postMergeAttachSource picks the pre-merge review whose saved verdict answers
// a post-merge request at the same exact head (#2854): the merged tree is the
// tree that review read, so a second review of it spends tokens for nothing.
// The request attaches to that verdict the way a repeated pre-merge request
// at the head attaches to the existing review: no claim, no job, no runtime.
// Only a request that adds nothing to the question attaches. Instructions,
// --full, --supersede, --campaign, evidence or related trees, a no-execution
// contract, or any choice of reviewer, runtime, model, effort, session,
// execution backend or provider asks for a review that verdict did not give,
// so it takes the normal path.
func postMergeAttachSource(ctx context.Context, store *db.Store, opts reviewRequestOptions, repo, head string, noExecution, extraInputs bool) (db.Job, error) {
	if !opts.postMerge || !plainReviewRequest(opts, noExecution, extraInputs) {
		return db.Job{}, nil
	}
	// A post-merge review already claimed for this question answers it, live
	// or settled; the normal path attaches to that one.
	subjectKey, err := db.ReviewRequestSubjectKey(repo, opts.pr, head, db.ReviewRequestPurpose(opts.purpose, true, opts.part))
	if err != nil {
		return db.Job{}, err
	}
	if _, err := store.GetReviewRequest(ctx, subjectKey); err == nil {
		return db.Job{}, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return db.Job{}, err
	}
	return preMergeVerdictAtHead(ctx, store, repo, opts.pr, head, opts.purpose, opts.part)
}

// preMergeVerdictAtHead returns the pre-merge review whose saved verdict
// answers a post-merge request for this purpose and part at exactly head, or
// a zero job. It reads the pull request's reviews and the verdict the
// request's key resolves, and decides with postMergeAttachVerdict: the same
// function the subscription re-runs under its write lock.
func preMergeVerdictAtHead(ctx context.Context, store *db.Store, repo string, pr int, head, purpose, part string) (db.Job, error) {
	jobs, err := store.ListReviewJobsForPullRequest(ctx, repo, pr)
	if err != nil {
		return db.Job{}, err
	}
	key, err := db.ReviewRequestSubjectKey(repo, pr, head, db.ReviewRequestPurpose(purpose, false, part))
	if err != nil {
		return db.Job{}, err
	}
	jobID, err := store.CanonicalReviewVerdictJob(ctx, key)
	if err != nil {
		return db.Job{}, err
	}
	source, _ := postMergeAttachVerdict(jobs, jobID, head)
	return source, nil
}

// postMergeAttachVerdict decides whether a post-merge request at head may
// attach to the pre-merge verdict canonicalJobID, the one the request's key
// resolves, given every review job of the pull request. It is pure so the
// selection and the commit-time precondition cannot disagree (#2854).
//
// It considers EVERY review at the head, whatever its purpose or part, so no
// request scope hides another review's objection. It attaches only when:
//   - no review at the head is a post-merge review, in any state;
//   - none is queued, running or blocked, since it may yet object;
//   - no review at the head, in any state, carries a P0/P1 severity or an
//     open P0/P1 finding by the post-merge classifier itself: a review that
//     failed after finding a defect still reports it (a failure with no
//     findings says nothing and is ignored);
//   - every settled verdict is an executed approval from an executing seat.
//     A newer approval does not outvote an older objection;
//   - canonicalJobID is one of those clean verdicts.
//
// A review whose payload does not decode cannot be placed, so it refuses.
func postMergeAttachVerdict(jobs []db.Job, canonicalJobID, head string) (db.Job, bool) {
	var source db.Job
	for _, job := range jobs {
		payload, err := workflow.DecodeJobPayload(job)
		if err != nil {
			return db.Job{}, false
		}
		if !strings.EqualFold(strings.TrimSpace(payload.HeadSHA), head) {
			continue
		}
		if payload.PostMergeReview {
			return db.Job{}, false
		}
		switch job.State {
		case string(workflow.JobQueued), string(workflow.JobRunning), string(workflow.JobBlocked):
			return db.Job{}, false
		}
		if resultNeedsUrgentAction(payload.Result) {
			return db.Job{}, false
		}
		if reviewVerdictDecision(job, payload) == "" {
			continue
		}
		if !cleanExecutedApproval(job, payload) {
			return db.Job{}, false
		}
		if job.ID == canonicalJobID {
			source = job
		}
	}
	return source, source.ID != ""
}

func cleanExecutedApproval(job db.Job, payload workflow.JobPayload) bool {
	if payload.ReviewNoExecution || payload.Result == nil || !workflow.EvidenceWasExecuted(*payload.Result) {
		return false
	}
	if reviewVerdictDecision(job, payload) != "approved" {
		return false
	}
	return !resultNeedsUrgentAction(payload.Result)
}

// resultNeedsUrgentAction reports whether a review result, from a review in
// any state, holds a P0/P1 severity or an open P0/P1 finding that a
// post-merge review would turn into a fix-or-revert action.
func resultNeedsUrgentAction(result *workflow.AgentResult) bool {
	if result == nil {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(result.Severity)) {
	case "P0", "P1":
		return true
	}
	return workflow.PostMergeFindingsNeedUrgentAction(result.Findings)
}

// finishPostMergeAttach answers a post-merge request with source's saved
// verdict and subscribes the requester to it, which wakes the requester at
// once because the verdict exists. Nothing is enqueued, so no organization,
// workflow, quota or ledger path runs, exactly as for a same-head pre-merge
// attach. The pre-merge verdict's findings were delivered when it was saved;
// none are filed again as post-merge follow-ups.
//
// The subscription commits only if postMergeAttachVerdict still picks source
// under the subscription's write lock: a verdict, review or post-merge review
// that landed since the selection changes the answer, so nothing is written
// and attached is false, and the request takes the normal post-merge path.
func finishPostMergeAttach(ctx context.Context, store *db.Store, output reviewRequestOutput, source db.Job, opts reviewRequestOptions) (result reviewRequestOutput, attached bool, err error) {
	payload, err := workflow.DecodeJobPayload(source)
	if err != nil {
		return reviewRequestOutput{}, false, err
	}
	head := output.HeadSHA
	// A post-merge claim taken after the selection, whose job is not enqueued
	// yet, is the dispatch this request must join instead.
	claimKey, err := db.ReviewRequestSubjectKey(output.Repo, output.PullRequest, head, db.ReviewRequestPurpose(opts.purpose, true, opts.part))
	if err != nil {
		return reviewRequestOutput{}, false, err
	}
	pre := &db.AwaitedFactPrecondition{
		Repo: output.Repo, PullRequest: output.PullRequest, AbsentReviewRequest: claimKey,
		Check: func(canonicalJobID string, jobs []db.Job) bool {
			still, ok := postMergeAttachVerdict(jobs, canonicalJobID, head)
			return ok && still.ID == source.ID
		},
	}
	factID, holds, err := subscribeRoleToReviewVerdictWhen(ctx, store, opts.role, output.Repo, output.PullRequest, head, db.ReviewRequestPurpose(opts.purpose, false, opts.part), opts.ttl, pre)
	if errors.Is(err, db.ErrAwaitedFactPreconditionFailed) {
		return output, false, nil
	}
	if err != nil {
		return reviewRequestOutput{}, false, err
	}
	output.State = reviewRequestVerdictExists
	output.Verdict = reviewVerdictDecision(source, payload)
	output.JobID = source.ID
	output.JobState = source.State
	output.Reviewer = source.Agent
	output.Model = firstNonEmpty(payload.Model, source.Model)
	output.Runtime = firstNonEmpty(payload.RuntimeOverride, source.Runtime)
	output.ModelPool = payload.ReviewModelPool
	output.PreMergeReview = source.ID
	output.WatchCommand = jobWatchCommand(source.ID, opts.home)
	output.Holds = append(output.Holds, holds...)
	output.SubscriptionHolds = holds
	output.AwaitedFactID = factID
	return output, true, nil
}

// reviewCarryCache keeps decided carries (#2853). A decision is a pure
// function of three immutable commits, and the merge gate asks again on every
// poll, so only git failures, which may pass, are asked again.
var reviewCarryCache = struct {
	sync.Mutex
	decided map[string]reviewCarryDecision
}{decided: map[string]reviewCarryDecision{}}

type reviewCarryDecision struct {
	evidence reviewcarry.Evidence
	err      error
}

const reviewCarryCacheLimit = 1024

// gitReviewCarry is the workflow.ReviewCarryCheck over the repository's local
// checkout: it fetches the head and base when they are missing and decides
// with reviewcarry.Check. The merge gate and `review request` both use it. An
// empty checkout carries nothing.
func gitReviewCarry(checkout string) workflow.ReviewCarryCheck {
	checkout = strings.TrimSpace(checkout)
	if checkout == "" {
		return nil
	}
	return func(ctx context.Context, _ string, _ int, prev, head, base string) (reviewcarry.Evidence, error) {
		key := strings.Join([]string{checkout, prev, head, base}, "\x00")
		reviewCarryCache.Lock()
		cached, ok := reviewCarryCache.decided[key]
		reviewCarryCache.Unlock()
		if ok {
			return cached.evidence, cached.err
		}
		gitDir, err := reviewcarry.GitDir(ctx, checkout)
		if err != nil {
			return reviewcarry.Evidence{}, err
		}
		if err := reviewcarry.Fetch(ctx, gitDir, head, base); err != nil {
			return reviewcarry.Evidence{}, err
		}
		evidence, err := reviewcarry.Check(ctx, gitDir, prev, head, base)
		var notCarried reviewcarry.NotCarriedError
		if err == nil || errors.As(err, &notCarried) {
			reviewCarryCache.Lock()
			if len(reviewCarryCache.decided) >= reviewCarryCacheLimit {
				reviewCarryCache.decided = map[string]reviewCarryDecision{}
			}
			reviewCarryCache.decided[key] = reviewCarryDecision{evidence: evidence, err: err}
			reviewCarryCache.Unlock()
		}
		return evidence, err
	}
}

// reviewCarrySource picks the saved verdict that answers a plain pre-merge
// request at head because head only merged the target branch into the head
// that verdict reviewed (#2853, owner decision 610440): the pull request's own
// diff is the same patch and every merge since was git's own clean merge of
// the target branch. It reads the same candidate and the same git check as the
// merge gate. head must be the pull request's current head, and its external
// CI must be running or passed with nothing failed; the gate still requires
// CI that ran and passed at head before any merge.
//
// Only a verdict carryAttachVerdict accepts at the reviewed head carries:
// every review there settled as an executed clean approval, so the request
// is never answered by a head whose open, failed or cancelled slot the merge
// gate still waits on. A claim for the question at head means a review of
// head exists or is being dispatched; the normal path attaches to that one.
func reviewCarrySource(ctx context.Context, store *db.Store, opts reviewRequestOptions, repo github.Repository, checkout, head string, noExecution, extraInputs bool, gh github.Client) (source db.Job, prev string, evidence reviewcarry.Evidence, err error) {
	if opts.postMerge || !plainReviewRequest(opts, noExecution, extraInputs) {
		return db.Job{}, "", reviewcarry.Evidence{}, nil
	}
	purpose := db.ReviewRequestPurpose(opts.purpose, false, opts.part)
	claimKey, err := db.ReviewRequestSubjectKey(repo.FullName(), opts.pr, head, purpose)
	if err != nil {
		return db.Job{}, "", reviewcarry.Evidence{}, err
	}
	if _, err := store.GetReviewRequest(ctx, claimKey); err == nil {
		return db.Job{}, "", reviewcarry.Evidence{}, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return db.Job{}, "", reviewcarry.Evidence{}, err
	}
	jobs, err := store.ListReviewJobsForPullRequest(ctx, repo.FullName(), opts.pr)
	if err != nil {
		return db.Job{}, "", reviewcarry.Evidence{}, err
	}
	candidate, _, ok := workflow.ReviewCarryCandidate(jobs, repo.FullName(), opts.pr, head)
	if !ok {
		return db.Job{}, "", reviewcarry.Evidence{}, nil
	}
	key, err := db.ReviewRequestSubjectKey(repo.FullName(), opts.pr, candidate, purpose)
	if err != nil {
		return db.Job{}, "", reviewcarry.Evidence{}, err
	}
	canonicalJobID, err := store.CanonicalReviewVerdictJob(ctx, key)
	if err != nil {
		return db.Job{}, "", reviewcarry.Evidence{}, err
	}
	source, ok = carryAttachVerdict(jobs, canonicalJobID, candidate)
	if !ok {
		return db.Job{}, "", reviewcarry.Evidence{}, nil
	}
	check := gitReviewCarry(checkout)
	if check == nil {
		return db.Job{}, "", reviewcarry.Evidence{}, nil
	}
	// The current head, base and CI cannot be read, so nothing can be
	// carried; the request dispatches a review as it would without #2853.
	// CI is read by the head's SHA, so a push cannot lend its CI to head.
	pr, err := gh.GetPullRequest(ctx, repo, int64(opts.pr))
	if err != nil || !strings.EqualFold(strings.TrimSpace(pr.HeadSHA), head) || strings.TrimSpace(pr.BaseSHA) == "" {
		return db.Job{}, "", reviewcarry.Evidence{}, nil
	}
	status, err := gh.GetCombinedStatus(ctx, repo, head)
	if err != nil {
		return db.Job{}, "", reviewcarry.Evidence{}, nil
	}
	checks, err := gh.ListCheckRunsForRef(ctx, repo, head)
	if err != nil || !workflow.CarryCIAdmissible(status, checks) {
		return db.Job{}, "", reviewcarry.Evidence{}, nil
	}
	evidence, err = check(ctx, repo.FullName(), opts.pr, candidate, head, strings.ToLower(strings.TrimSpace(pr.BaseSHA)))
	if err != nil {
		return db.Job{}, "", reviewcarry.Evidence{}, nil
	}
	return source, candidate, evidence, nil
}

// carryAttachVerdict decides whether a request at a later head may carry the
// verdict canonicalJobID gave at prev, given every review job of the pull
// request (#2853). It is pure so the selection and the commit-time
// precondition cannot disagree. It is deliberately stricter than the merge
// gate: every review at prev, whatever its purpose or part, must have
// succeeded with an executed clean approval and none may be a post-merge
// review. A queued, running, blocked, failed or cancelled slot, a review with
// no verdict, or any objection sends the request to a review of its own, so
// it never reports a verdict the gate would not accept. A review whose
// payload does not decode cannot be placed, so it refuses.
func carryAttachVerdict(jobs []db.Job, canonicalJobID, prev string) (db.Job, bool) {
	var source db.Job
	for _, job := range jobs {
		if job.Type != "review" {
			continue
		}
		payload, err := workflow.DecodeJobPayload(job)
		if err != nil {
			return db.Job{}, false
		}
		if !strings.EqualFold(strings.TrimSpace(payload.HeadSHA), prev) {
			continue
		}
		if payload.PostMergeReview || job.State != string(workflow.JobSucceeded) || !cleanExecutedApproval(job, payload) {
			return db.Job{}, false
		}
		if job.ID == canonicalJobID {
			source = job
		}
	}
	return source, source.ID != ""
}

// finishReviewCarry answers the request with source's saved verdict at prev
// and subscribes the requester to it, which wakes the requester at once
// because the verdict exists. Nothing is enqueued and no claim is taken, as
// for any attach. The subscription commits only if, under its write lock, no
// claim for the question at head has appeared, prev is still the pull
// request's last reviewed head and source still answers it; otherwise nothing
// is written, attached is false, and the request dispatches a review.
func finishReviewCarry(ctx context.Context, store *db.Store, output reviewRequestOutput, source db.Job, prev string, evidence reviewcarry.Evidence, opts reviewRequestOptions) (result reviewRequestOutput, attached bool, err error) {
	payload, err := workflow.DecodeJobPayload(source)
	if err != nil {
		return reviewRequestOutput{}, false, err
	}
	head := output.HeadSHA
	purpose := db.ReviewRequestPurpose(opts.purpose, false, opts.part)
	claimKey, err := db.ReviewRequestSubjectKey(output.Repo, output.PullRequest, head, purpose)
	if err != nil {
		return reviewRequestOutput{}, false, err
	}
	pre := &db.AwaitedFactPrecondition{
		Repo: output.Repo, PullRequest: output.PullRequest, AbsentReviewRequest: claimKey,
		Check: func(canonicalJobID string, jobs []db.Job) bool {
			candidate, _, ok := workflow.ReviewCarryCandidate(jobs, output.Repo, output.PullRequest, head)
			if !ok || candidate != prev {
				return false
			}
			still, ok := carryAttachVerdict(jobs, canonicalJobID, prev)
			return ok && still.ID == source.ID
		},
	}
	factID, holds, err := subscribeRoleToReviewVerdictWhen(ctx, store, opts.role, output.Repo, output.PullRequest, prev, purpose, opts.ttl, pre)
	if errors.Is(err, db.ErrAwaitedFactPreconditionFailed) {
		return output, false, nil
	}
	if err != nil {
		return reviewRequestOutput{}, false, err
	}
	line := evidence.Line(source.ID) + " to head " + head
	if err := store.RecordJobEventOnce(ctx, db.JobEvent{
		JobID:   source.ID,
		Kind:    workflow.JobEventReviewVerdictCarried,
		Message: "review request by " + opts.role + ": " + line,
	}); err != nil {
		return reviewRequestOutput{}, false, err
	}
	output.State = reviewRequestVerdictExists
	output.Verdict = reviewVerdictDecision(source, payload)
	output.JobID = source.ID
	output.JobState = source.State
	output.Reviewer = source.Agent
	output.Model = firstNonEmpty(payload.Model, source.Model)
	output.Runtime = firstNonEmpty(payload.RuntimeOverride, source.Runtime)
	output.ModelPool = payload.ReviewModelPool
	output.CarriedFrom = line
	output.WatchCommand = jobWatchCommand(source.ID, opts.home)
	output.Holds = append(output.Holds, holds...)
	output.SubscriptionHolds = holds
	output.AwaitedFactID = factID
	return output, true, nil
}
