package workflow

import (
	"context"
	"fmt"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
)

// ApprovalCarriedEventKind is the job event recorded on an approving review
// when its approval is carried to a later head that only merged the base
// branch in (#2977). The message starts "head=<sha> prior=<sha>
// merge_base=<sha>:", and the head it names is the only head it approves.
const ApprovalCarriedEventKind = "approval_carried_base_merge"

// ReviewSkippedCarriedApprovalEventKind is the task event recorded when the
// review a base-merge-only head would have dispatched is skipped because the
// approval at the prior head carries to it (#2977).
const ReviewSkippedCarriedApprovalEventKind = "review_skipped_carried_approval"

// CarriedApproval is the proof that an approval at PriorHead carries to Head
// (#2977):
//   - PriorHead holds the pull request's newest pre-merge verdict, every other
//     reviewed head is its ancestor, and no review of any state exists at Head;
//   - ReviewApprovalAtHead approves PriorHead (an approved, tested whole-head
//     review and nothing unsettled or blocking there);
//   - PriorHead is an ancestor of Head, the base branch moved between them, and
//     each of the pull request's own file patches against the new merge base is
//     identical to the approved one (ReviewScopeDiff.EmptyAfterBaseMerge).
//
// It says nothing about CI: whoever merges must still see the required checks
// pass at Head, which is the tree that lands.
type CarriedApproval struct {
	Head      string
	PriorHead string
	MergeBase string
	// Approval is the approval at PriorHead.
	Approval HeadApproval
}

func (c CarriedApproval) eventMessage() string {
	return fmt.Sprintf("head=%s prior=%s merge_base=%s: approval %s carried across a base-branch merge; the pull request's own change is patch-identical to the approved head's",
		c.Head, c.PriorHead, c.MergeBase, c.Approval.JobID)
}

// carriedApprovalEventHead is the head an ApprovalCarriedEventKind message
// approves, lowercased; "" for a message of any other shape.
func carriedApprovalEventHead(message string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(message), "head=")
	if !ok {
		return ""
	}
	head, _, _ := strings.Cut(rest, " ")
	return strings.ToLower(strings.TrimSpace(head))
}

// ResolveCarriedApproval runs the #2977 proof for headSHA. Any error or
// uncertainty returns ok=false, which leaves the head needing its own review.
func ResolveCarriedApproval(
	ctx context.Context,
	jobs []db.Job,
	repo string,
	pullRequest int,
	headSHA string,
	blockingSeverity string,
	isAncestor func(ctx context.Context, ancestor, descendant string) (bool, error),
	scopeDiff func(ctx context.Context, baseline, head string) (ReviewScopeDiff, error),
) (CarriedApproval, bool) {
	if isAncestor == nil || scopeDiff == nil {
		return CarriedApproval{}, false
	}
	// Any review at the new head, of any purpose or part, decides it; the
	// reader applies the same rule, so a carry is never recorded over one.
	if exists, err := reviewExistsAtHead(jobs, repo, pullRequest, headSHA); err != nil || exists {
		return CarriedApproval{}, false
	}
	priorHead, _, ok := selectLatestAncestorVerdict(jobs, repo, pullRequest, headSHA, db.DefaultReviewPurpose,
		func(ancestor, descendant string) (bool, error) {
			return isAncestor(ctx, ancestor, descendant)
		})
	if !ok {
		return CarriedApproval{}, false
	}
	// A newer verdict on a head the new head does not descend from (a branch
	// force-pushed back) is still the pull request's latest word.
	if newest, ok := newestVerdictHead(jobs, repo, pullRequest, strings.ToLower(strings.TrimSpace(headSHA))); !ok || newest != priorHead {
		return CarriedApproval{}, false
	}
	approval, err := ReviewApprovalAtHead(jobs, repo, pullRequest, priorHead, blockingSeverity)
	if err != nil || !approval.Approved {
		return CarriedApproval{}, false
	}
	// The own patches must be proven identical with their file modes: the
	// compare API omits modes, so its diff cannot authorize a carry.
	diff, err := scopeDiff(ctx, priorHead, headSHA)
	if err != nil || !diff.EmptyAfterBaseMerge() || !diff.ModesProven {
		return CarriedApproval{}, false
	}
	mergeBase := strings.ToLower(strings.TrimSpace(diff.MergeBase))
	if mergeBase == "" {
		return CarriedApproval{}, false
	}
	return CarriedApproval{
		Head:      strings.ToLower(strings.TrimSpace(headSHA)),
		PriorHead: priorHead,
		MergeBase: mergeBase,
		Approval:  approval,
	}, true
}

// recordCarriedApproval writes the durable record of a proven carry: one
// ApprovalCarriedEventKind event per head on the approving review, which is
// what ReviewApprovalAtHeadOrCarried reads. It dedups on the head the event
// names, not on the kind: one approval can carry to several successive
// base-merge heads, and each needs its own record; a replay for a head
// already recorded writes nothing.
func recordCarriedApproval(ctx context.Context, store *db.Store, carried CarriedApproval) error {
	if store == nil {
		return fmt.Errorf("record carried approval: no store")
	}
	events, err := store.ListJobEvents(ctx, carried.Approval.JobID)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event.Kind == ApprovalCarriedEventKind && carriedApprovalEventHead(event.Message) == carried.Head {
			return nil
		}
	}
	return store.AddJobEvent(ctx, db.JobEvent{
		JobID:   carried.Approval.JobID,
		Kind:    ApprovalCarriedEventKind,
		Message: carried.eventMessage(),
	})
}

func (e Engine) checkCarriedApprovalWithCachedDiff(ctx context.Context, jobs []db.Job, repo string, pullRequest int, taskID string, headSHA string, cachedPrev string, cachedDiff ReviewScopeDiff) (CarriedApproval, bool) {
	isAncestor, scopeDiff, ok := e.baseMergeProofResolvers(ctx, repo, pullRequest, "", headSHA, cachedPrev, cachedDiff)
	if !ok {
		return CarriedApproval{}, false
	}
	carried, ok := ResolveCarriedApproval(ctx, jobs, repo, pullRequest, headSHA, e.reviewBlockingSeverity(repo), isAncestor, scopeDiff)
	if !ok || e.ledgerHoldsHead(ctx, jobs, repo, pullRequest, taskID, headSHA) {
		return CarriedApproval{}, false
	}
	return carried, true
}

// ledgerHoldsHead reports whether the #1822 findings ledger holds headSHA on
// a blocking obligation, which only a review at that head can discharge: the
// base merge can touch an answered finding's relevance key without changing
// the pull request's own patch. Unreadable means held.
func (e Engine) ledgerHoldsHead(ctx context.Context, jobs []db.Job, repo string, pullRequest int, taskID string, headSHA string) bool {
	observations, err := e.Store.ListReviewFindingObservations(ctx, repo, int64(pullRequest))
	if err != nil {
		return true
	}
	if len(observations) == 0 {
		return false
	}
	selection, err := selectReviewsAtHead(jobs, JobPayload{Repo: repo, PullRequest: pullRequest, TaskID: taskID}, headSHA)
	if err != nil {
		return true
	}
	discharged := selection.stopRoundDischarged(repo)
	for _, obligation := range LedgerObligationsAtHead(ctx, observations, headSHA, e.ledgerScopeFor(repo, pullRequest, taskID)) {
		if !discharged[obligation.FindingUID] && obligationSeverityBlocks(obligation.Severity) {
			return true
		}
	}
	return false
}

// carryApprovalAcrossBaseMerge handles a base-merge-only head whose prior
// approval carries (#2977): no review is dispatched, the carry is recorded on
// the approving review and on the task, and the merge gate runs as it would
// after an approval. The gate never accepts a carried approval, and carries
// happen only where it does not auto-merge, so the head stays open for a
// human, merge queue or merge train that tests the tree it lands.
func (e Engine) carryApprovalAcrossBaseMerge(ctx context.Context, event PullRequestEvent, ref taskRef, carried CarriedApproval) error {
	if err := recordCarriedApproval(ctx, e.Store, carried); err != nil {
		return err
	}
	recorded, err := e.taskHeadEventRecorded(ctx, event.TaskID, ReviewSkippedCarriedApprovalEventKind, event.PullRequest, event.HeadSHA)
	if err != nil {
		return err
	}
	if !recorded {
		reason := fmt.Sprintf("repo=%s pull_request=%d head_sha=%s: base-merge-only head; the pull request's own change is patch-identical to approved head %s (merge base %s), so approval %s carries and no review was dispatched",
			event.Repo, event.PullRequest, event.HeadSHA, carried.PriorHead, carried.MergeBase, carried.Approval.JobID)
		if err := e.Store.AddTaskEvent(ctx, db.TaskEvent{TaskID: event.TaskID, Kind: ReviewSkippedCarriedApprovalEventKind, Reason: reason}); err != nil {
			return err
		}
	}
	if e.ApprovalCarried != nil {
		e.ApprovalCarried(ctx, event.Repo, event.PullRequest, carried)
	}
	decision, err := e.runMergeGate(ctx, "", JobPayload{
		Repo:                    event.Repo,
		Branch:                  event.Branch,
		PullRequest:             event.PullRequest,
		PullRequestDraft:        event.PullRequestDraft,
		PullRequestDraftUnknown: event.PullRequestDraftUnknown,
		HeadSHA:                 event.HeadSHA,
		GoalID:                  event.GoalID,
		TaskID:                  event.TaskID,
		TaskTitle:               event.TaskTitle,
		LeadAgent:               event.LeadAgent,
	}, ref, TaskPullRequestOpen)
	if err != nil {
		return err
	}
	if decision.Merged {
		return nil
	}
	return e.recordPullRequestBaseline(ctx, event)
}

// ReviewApprovalAtHeadOrCarried is ReviewApprovalAtHead, except that a head
// with no review of its own is also approved when the approval at the pull
// request's newest reviewed head was proven to carry to it and recorded
// (#2977). It reads no git: the proof is about two fixed commits, so the
// record stays true. listEvents reads one job's events.
func ReviewApprovalAtHeadOrCarried(ctx context.Context, jobs []db.Job, repo string, pullRequest int, headSHA, blockingSeverity string, listEvents func(ctx context.Context, jobID string) ([]db.JobEvent, error)) (HeadApproval, error) {
	direct, err := ReviewApprovalAtHead(jobs, repo, pullRequest, headSHA, blockingSeverity)
	if err != nil || direct.Approved || direct.JobID != "" || listEvents == nil {
		return direct, err
	}
	// A review at the head decides it, whatever its state: ReviewApprovalAtHead
	// names none for a cancelled one, which the gate still refuses.
	if exists, err := reviewExistsAtHead(jobs, repo, pullRequest, headSHA); err != nil || exists {
		return direct, err
	}
	head := strings.ToLower(strings.TrimSpace(headSHA))
	priorHead, ok := newestVerdictHead(jobs, repo, pullRequest, head)
	if !ok {
		return direct, nil
	}
	prior, err := ReviewApprovalAtHead(jobs, repo, pullRequest, priorHead, blockingSeverity)
	if err != nil || !prior.Approved {
		return direct, err
	}
	events, err := listEvents(ctx, prior.JobID)
	if err != nil {
		return HeadApproval{}, err
	}
	for _, event := range events {
		if event.Kind == ApprovalCarriedEventKind && carriedApprovalEventHead(event.Message) == head {
			prior.CarriedFrom = priorHead
			return prior, nil
		}
	}
	return direct, nil
}

// reviewExistsAtHead reports whether any review row of repo#pullRequest, in
// any state and of any purpose, is bound to headSHA.
func reviewExistsAtHead(jobs []db.Job, repo string, pullRequest int, headSHA string) (bool, error) {
	head := strings.ToLower(strings.TrimSpace(headSHA))
	for _, job := range jobs {
		if !strings.EqualFold(strings.TrimSpace(job.Type), "review") {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil {
			return false, err
		}
		if strings.EqualFold(strings.TrimSpace(payload.Repo), strings.TrimSpace(repo)) && payload.PullRequest == pullRequest &&
			strings.ToLower(strings.TrimSpace(payload.HeadSHA)) == head {
			return true, nil
		}
	}
	return false, nil
}

// newestVerdictHead is the head of the pull request's newest settled pre-merge
// verdict at a head other than headSHA, lowercased. It reads no git, so it is
// the head a carry was proven from only when that proof was recorded for
// headSHA; ok is false when no such verdict exists, a row is unreadable, or an
// externally driven headless verdict landed at or after it (the same rule
// selectLatestAncestorVerdict applies, so a recorded carry does not outlive
// what a fresh proof would refuse).
func newestVerdictHead(jobs []db.Job, repo string, pullRequest int, headSHA string) (string, bool) {
	var newest *standingVerdictRow
	latestHeadless := ""
	for _, job := range jobs {
		row, ok, err := preMergeVerdictRow(job, repo, pullRequest, db.DefaultReviewPurpose)
		if err != nil {
			return "", false
		}
		if !ok || row.head == headSHA {
			continue
		}
		if row.head == "" {
			if job.ExternallyDriven && job.UpdatedAt > latestHeadless {
				latestHeadless = job.UpdatedAt
			}
			continue
		}
		if newest == nil || laterStandingVerdict(row, *newest) {
			r := row
			newest = &r
		}
	}
	if newest == nil || (latestHeadless != "" && latestHeadless >= newest.job.UpdatedAt) {
		return "", false
	}
	return newest.head, true
}

// preMergeVerdictRow reads job as a succeeded approved/changes_requested review
// of repo#pullRequest for wantPurpose (lowercased), not a post-merge review.
// ok is false for any other row; err only for an undecodable review row of
// this pull request. The row's head is lowercased and may be empty.
func preMergeVerdictRow(job db.Job, repo string, pullRequest int, wantPurpose string) (standingVerdictRow, bool, error) {
	if !strings.EqualFold(strings.TrimSpace(job.Type), "review") {
		return standingVerdictRow{}, false, nil
	}
	if strings.TrimSpace(job.Repo) != "" && !strings.EqualFold(strings.TrimSpace(job.Repo), repo) {
		return standingVerdictRow{}, false, nil
	}
	if job.PullRequest > 0 && job.PullRequest != pullRequest {
		return standingVerdictRow{}, false, nil
	}
	payload, err := DecodeJobPayload(job)
	if err != nil {
		return standingVerdictRow{}, false, err
	}
	if !strings.EqualFold(strings.TrimSpace(payload.Repo), repo) || payload.PullRequest != pullRequest {
		return standingVerdictRow{}, false, nil
	}
	purpose := strings.ToLower(strings.TrimSpace(db.ReviewRequestPurpose(payload.ReviewPurpose, payload.PostMergeReview, payload.ReviewPart)))
	if payload.PostMergeReview || purpose != wantPurpose || job.State != string(JobSucceeded) || payload.Result == nil {
		return standingVerdictRow{}, false, nil
	}
	decision := strings.ToLower(strings.TrimSpace(payload.Result.Decision))
	if decision != "approved" && decision != "changes_requested" {
		return standingVerdictRow{}, false, nil
	}
	return standingVerdictRow{job: job, payload: payload, head: strings.ToLower(strings.TrimSpace(payload.HeadSHA))}, true, nil
}

// selectLatestAncestorVerdict finds the head of the newest settled pre-merge
// verdict for wantPurpose that is an ancestor of headSHA, shared by the #2904
// standing objection and the #2977 carried approval. It fails closed
// (ok=false) whenever:
//   - any review row for the PR fails DecodeJobPayload;
//   - any review row (in any state) already exists at headSHA for wantPurpose;
//   - no succeeded verdict is a strict ancestor of headSHA, or another reviewed
//     ancestor head is not an ancestor of the newest one (a verdict sits
//     between them or on an incomparable branch), or ancestry is unknown;
//   - a succeeded externally-driven headless review landed at or after the
//     newest ancestor verdict.
//
// reachable is every verdict row at an ancestor head of headSHA.
func selectLatestAncestorVerdict(
	jobs []db.Job,
	repo string,
	pullRequest int,
	headSHA string,
	wantPurpose string,
	isAncestor func(ancestor, descendant string) (bool, error),
) (prevHead string, reachable []standingVerdictRow, ok bool) {
	headSHA = strings.ToLower(strings.TrimSpace(headSHA))
	repo = strings.ToLower(strings.TrimSpace(repo))
	wantPurpose = strings.ToLower(strings.TrimSpace(wantPurpose))
	if wantPurpose == "" {
		wantPurpose = db.DefaultReviewPurpose
	}
	if repo == "" || pullRequest <= 0 || headSHA == "" || isAncestor == nil {
		return "", nil, false
	}

	var candidates []standingVerdictRow
	var latestHeadlessUpdatedAt string
	for _, job := range jobs {
		if !strings.EqualFold(strings.TrimSpace(job.Type), "review") {
			continue
		}
		if strings.TrimSpace(job.Repo) != "" && !strings.EqualFold(strings.TrimSpace(job.Repo), repo) {
			continue
		}
		if job.PullRequest > 0 && job.PullRequest != pullRequest {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil {
			// Unreadable row: cannot prove whether it is a newer verdict or
			// an existing review at head. Fail closed -> normal review.
			return "", nil, false
		}
		if !strings.EqualFold(strings.TrimSpace(payload.Repo), repo) || payload.PullRequest != pullRequest {
			continue
		}
		purpose := strings.ToLower(strings.TrimSpace(db.ReviewRequestPurpose(payload.ReviewPurpose, payload.PostMergeReview, payload.ReviewPart)))
		rowHead := strings.ToLower(strings.TrimSpace(payload.HeadSHA))
		if rowHead == headSHA && purpose == wantPurpose {
			// An exact-head review already exists in some state (queued,
			// running, failed, cancelled, blocked, or settled): never bypass it.
			return "", nil, false
		}
		if job.State != string(JobSucceeded) || payload.Result == nil {
			continue
		}
		decision := strings.ToLower(strings.TrimSpace(payload.Result.Decision))
		if decision != "approved" && decision != "changes_requested" {
			continue
		}
		if rowHead == "" {
			if job.ExternallyDriven && !payload.PostMergeReview && purpose == wantPurpose {
				if job.UpdatedAt > latestHeadlessUpdatedAt {
					latestHeadlessUpdatedAt = job.UpdatedAt
				}
			}
			continue
		}
		if payload.PostMergeReview || purpose != wantPurpose {
			continue
		}
		candidates = append(candidates, standingVerdictRow{job: job, payload: payload, head: rowHead})
	}
	if len(candidates) == 0 {
		return "", nil, false
	}

	ancestorCache := make(map[string]bool)
	for _, c := range candidates {
		anc, cached := ancestorCache[c.head]
		if !cached {
			var err error
			anc, err = isAncestor(c.head, headSHA)
			if err != nil {
				return "", nil, false
			}
			ancestorCache[c.head] = anc
		}
		if anc {
			reachable = append(reachable, c)
		}
	}
	if len(reachable) == 0 {
		return "", nil, false
	}

	newest := reachable[0]
	for _, c := range reachable[1:] {
		if laterStandingVerdict(c, newest) {
			newest = c
		}
	}
	prevHead = newest.head

	// Verify linearity: every other reachable reviewed head must be an ancestor
	// of prevHead so no verdict sits between prevHead and headSHA or on an
	// incomparable branch.
	checkedOther := make(map[string]bool)
	for _, c := range reachable {
		if c.head == prevHead || checkedOther[c.head] {
			continue
		}
		checkedOther[c.head] = true
		anc, err := isAncestor(c.head, prevHead)
		if err != nil || !anc {
			return "", nil, false
		}
	}

	if latestHeadlessUpdatedAt != "" && latestHeadlessUpdatedAt >= newest.job.UpdatedAt {
		return "", nil, false
	}
	return prevHead, reachable, true
}
