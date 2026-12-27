package workflow

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/gitmoot/gitmoot/internal/db"
)

// ApprovalCarriedEventKind is the job event recorded on an approving review
// when its approval is carried to a later head that only merged the base
// branch in (#2977). The message starts "head=<sha> prior=<sha>
// merge_base=<sha>:", and the head it names is the only head it approves.
const ApprovalCarriedEventKind = "approval_carried_base_merge"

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

// ApprovalCarryRevokedEventKind is recorded on the approving review when a
// carry recorded for a head stops holding while that head stands, because the
// pull request was retargeted. Its message starts "head=<sha> ", and the
// recorded carry for that head no longer counts.
const ApprovalCarryRevokedEventKind = "approval_carry_revoked"

// ApprovalCarrySuspendedEventKind and ApprovalCarryResumedEventKind bracket a
// stretch in which a recorded carry for a head could not be confirmed (the
// pull request's event log was unreadable): the carry does not count while
// suspended, and counts again once resumed, unless revoked meanwhile. Their
// messages start "head=<sha> ".
const (
	ApprovalCarrySuspendedEventKind = "approval_carry_suspended"
	ApprovalCarryResumedEventKind   = "approval_carry_resumed"
)

// carryState is what events record about a carry for head: recorded, revoked
// for good, and whether its newest suspension is still open.
type carryState struct {
	recorded, revoked, suspended bool
}

func carryStateFor(events []db.JobEvent, head string) carryState {
	var state carryState
	for _, event := range events {
		if carriedApprovalEventHead(event.Message) != head {
			continue
		}
		switch event.Kind {
		case ApprovalCarriedEventKind:
			state.recorded = true
		case ApprovalCarryRevokedEventKind:
			state.revoked = true
		case ApprovalCarrySuspendedEventKind:
			state.suspended = true
		case ApprovalCarryResumedEventKind:
			state.suspended = false
		}
	}
	return state
}

// carryHeldFor reports whether events record a carry for head that is
// neither revoked nor suspended.
func carryHeldFor(events []db.JobEvent, head string) bool {
	state := carryStateFor(events, head)
	return state.recorded && !state.revoked && !state.suspended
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

// CarryApprovalOnObservedHead is the #2977 carry for a pull request head the
// daemon observed: a push that only merged the base branch into an approved
// head. On a repository that opted in (CarryApprovalAllowed) and with the
// proof holding, it records the carry on the approving review and notes it in
// CarriedStatus, so ReconcileCarriedApprovalStatus posts gitmoot/review-level
// at the head as "approved (carried from <head>)". It dispatches nothing and
// merges nothing: the native merge gate never accepts a carried approval, so
// the head lands through the repository's merge queue or train. baseBranch is
// the pull request's current base. A pull request that was ever retargeted
// never carries (see PullRequestRetargeted). Uncertainty records nothing; only
// a store failure is an error.
func (e Engine) CarryApprovalOnObservedHead(ctx context.Context, repo string, pullRequest int, baseBranch string, headSHA string) error {
	if e.CarryApprovalAllowed == nil || !e.CarryApprovalAllowed(repo) || e.Store == nil {
		return nil
	}
	if e.CarriedStatus.recorded(repo, pullRequest, headSHA) {
		// Recorded already: a retained review of an older head keeps the
		// watcher calling here on every poll, and the proof costs git reads.
		return nil
	}
	jobs, err := e.Store.ListReviewJobsForPullRequest(ctx, repo, pullRequest)
	if err != nil {
		return err
	}
	isAncestor, scopeDiff, ok := e.baseMergeProofResolvers(ctx, repo, pullRequest, baseBranch, headSHA, "", ReviewScopeDiff{})
	if !ok {
		return nil
	}
	carried, ok := ResolveCarriedApproval(ctx, jobs, repo, pullRequest, headSHA, e.reviewBlockingSeverity(repo), isAncestor, scopeDiff)
	if !ok || e.ledgerHoldsHead(ctx, jobs, repo, pullRequest, approvingTaskID(jobs, carried.Approval.JobID), carried.Head) {
		return nil
	}
	if retargeted, err := e.pullRequestRetargeted(ctx, repo, pullRequest); err != nil || retargeted {
		return nil
	}
	if err := recordCarriedApproval(ctx, e.Store, carried); err != nil {
		return err
	}
	// The event log was just read and shows no retarget, so a suspension
	// left by an earlier unreadable read ends here too: the memo's base is
	// set below, and the reconciler resumes only on a base it has not seen.
	if err := markCarry(ctx, e.Store, carried.Approval.JobID, carried.Head, ApprovalCarryResumedEventKind,
		"the pull request was never retargeted; the carried approval counts"); err != nil {
		return err
	}
	e.CarriedStatus.noteRecord(repo, pullRequest, carried.Head, carried.Approval.JobID, baseBranch)
	return nil
}

// pullRequestRetargeted reports whether repo#pullRequest's base branch was
// ever changed. Without PullRequestRetargeted the answer is unknown, which
// reads as retargeted so nothing carries.
func (e Engine) pullRequestRetargeted(ctx context.Context, repo string, pullRequest int) (bool, error) {
	if e.PullRequestRetargeted == nil {
		return true, nil
	}
	return e.PullRequestRetargeted(ctx, repo, pullRequest)
}

// CarriedStatusMemo is what the #2977 carried-status reconciler knows about
// each pull request's current head: which review holds a carry record for it,
// and what the last successful gitmoot/review-level post there reflected.
// GitHub keeps at most 1,000 statuses per SHA and context, so a poll posts
// only when the carry's validity changes. It lives in process memory: after a
// restart each recorded head is posted once more, then only on change.
type CarriedStatusMemo struct {
	mu    sync.Mutex
	pulls map[carriedStatusKey]carriedStatusEntry
}

type carriedStatusKey struct {
	repo        string
	pullRequest int
}

type carriedStatusEntry struct {
	head string
	// recordJob is the review holding a carry record for head, "" for none.
	recordJob string
	// base is the base branch the pull request was seen targeting, unproven
	// as never retargeted while "": a change from it is a retarget.
	base string
	// posted reports a successful post at head; postedCarried is whether
	// the carry counted then.
	posted        bool
	postedCarried bool
}

// NewCarriedStatusMemo is an empty memo.
func NewCarriedStatusMemo() *CarriedStatusMemo {
	return &CarriedStatusMemo{pulls: map[carriedStatusKey]carriedStatusEntry{}}
}

func carriedStatusKeyFor(repo string, pullRequest int) carriedStatusKey {
	return carriedStatusKey{repo: strings.ToLower(strings.TrimSpace(repo)), pullRequest: pullRequest}
}

// entry is the memo's entry for repo#pullRequest at head; ok is false when it
// holds none for that head (a nil memo holds nothing).
func (m *CarriedStatusMemo) entry(repo string, pullRequest int, head string) (carriedStatusEntry, bool) {
	if m == nil {
		return carriedStatusEntry{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.pulls[carriedStatusKeyFor(repo, pullRequest)]
	return entry, ok && entry.head == strings.TrimSpace(head)
}

func (m *CarriedStatusMemo) put(repo string, pullRequest int, entry carriedStatusEntry) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pulls[carriedStatusKeyFor(repo, pullRequest)] = entry
}

func (m *CarriedStatusMemo) recorded(repo string, pullRequest int, head string) bool {
	entry, ok := m.entry(repo, pullRequest, head)
	return ok && entry.recordJob != ""
}

// noteRecord notes a carry newly recorded for head on jobID while the pull
// request targets base, not yet posted. CarryApprovalOnObservedHead returns
// before the proof for a head already known to hold a record, so a replay
// never resets its post state.
func (m *CarriedStatusMemo) noteRecord(repo string, pullRequest int, head string, jobID string, base string) {
	m.put(repo, pullRequest, carriedStatusEntry{head: strings.TrimSpace(head), recordJob: jobID, base: strings.TrimSpace(base)})
}

// ReviewLevelPostCause is why gitmoot/review-level is posted from the store.
type ReviewLevelPostCause int

const (
	// ReviewLevelSettled: a review of the head ended. A level that needs no
	// review keeps the status `review level` posted, and a pull request never
	// classified gets none.
	ReviewLevelSettled ReviewLevelPostCause = iota
	// ReviewLevelRetried: an earlier post at the head failed (#3158), so every
	// level is posted; one never classified still gets none.
	ReviewLevelRetried
	// ReviewLevelCarried: an approval was carried to the head (#2977). No
	// review settles there, so an unclassified pull request is judged now.
	ReviewLevelCarried
)

// RetryReviewLevelStatus posts gitmoot/review-level at headSHA again when the
// post after a review of that head failed, so a GitHub outage or an exhausted
// API quota does not leave a settled review's status stale (#3158). A head
// without an outstanding failure costs one lookup.
func (e Engine) RetryReviewLevelStatus(ctx context.Context, repo string, pullRequest int, headSHA string) error {
	if e.PostReviewLevel == nil || e.Store == nil {
		return nil
	}
	jobID, err := e.Store.OutstandingReviewLevelStatusFailure(ctx, repo, pullRequest, headSHA)
	if err != nil || jobID == "" {
		return err
	}
	e.PostReviewLevel(ctx, repo, pullRequest, headSHA, jobID, ReviewLevelRetried)
	return nil
}

// ReconcileCarriedApprovalStatus keeps gitmoot/review-level at headSHA of
// repo#pullRequest in step with its #2977 carry, on every poll. A head with
// no carry record costs one lookup the first time it is seen and nothing
// after. For a head with one, the carry counts while the repository opts in
// and the store reader still approves the head as carried; no review at the
// head, of any state, and no newer headless objection. Whenever that differs
// from the last successful post, the status is posted again from the store,
// so an exact-head review request, an objection or an opt-out turns a
// carried success back to pending without waiting for a review to settle. A
// failed post is retried on the next poll.
func (e Engine) ReconcileCarriedApprovalStatus(ctx context.Context, repo string, pullRequest int, baseBranch string, headSHA string) error {
	if e.CarriedStatus == nil || e.PostReviewLevel == nil || e.Store == nil {
		return nil
	}
	head := strings.TrimSpace(headSHA)
	if head == "" {
		return nil
	}
	entry, known := e.CarriedStatus.entry(repo, pullRequest, head)
	var jobs []db.Job
	if !known {
		var err error
		if jobs, err = e.Store.ListReviewJobsForPullRequest(ctx, repo, pullRequest); err != nil {
			return err
		}
		recordJob, err := carryRecordJob(ctx, e.Store, jobs, head)
		if err != nil {
			return err
		}
		entry = carriedStatusEntry{head: head, recordJob: recordJob}
		e.CarriedStatus.put(repo, pullRequest, entry)
	}
	if entry.recordJob == "" {
		return nil
	}
	if base := strings.TrimSpace(baseBranch); base != "" && entry.base != base {
		// The base differs from the one the carry was seen under, or the
		// carry was recorded before this process started: only a pull
		// request never retargeted keeps it. An unreadable event log
		// suspends the carry until a later poll can confirm it.
		retargeted, confirmed := entry.base != "", true
		var err error
		if !retargeted {
			if retargeted, err = e.pullRequestRetargeted(ctx, repo, pullRequest); err != nil {
				retargeted, confirmed = false, false
			}
		}
		switch {
		case retargeted:
			err = markCarry(ctx, e.Store, entry.recordJob, head, ApprovalCarryRevokedEventKind,
				fmt.Sprintf("the pull request was retargeted (it now targets %s), so the approval was not reviewed against its base; the carried approval no longer holds", base))
		case !confirmed:
			err = markCarry(ctx, e.Store, entry.recordJob, head, ApprovalCarrySuspendedEventKind,
				"the pull request's event log could not be read, so whether it was retargeted is unknown; the carried approval does not count until it is")
		default:
			err = markCarry(ctx, e.Store, entry.recordJob, head, ApprovalCarryResumedEventKind,
				"the pull request was never retargeted; the carried approval counts")
		}
		if err != nil {
			return err
		}
		if confirmed {
			entry.base = base
			e.CarriedStatus.put(repo, pullRequest, entry)
		}
	}
	carried := false
	if e.CarryApprovalAllowed != nil && e.CarryApprovalAllowed(repo) {
		if jobs == nil {
			var err error
			if jobs, err = e.Store.ListReviewJobsForPullRequest(ctx, repo, pullRequest); err != nil {
				return err
			}
		}
		approval, err := ReviewApprovalAtHeadOrCarried(ctx, jobs, repo, pullRequest, head, e.reviewBlockingSeverity(repo), e.Store.ListJobEvents)
		if err != nil {
			return err
		}
		carried = approval.Approved && approval.CarriedFrom != ""
	}
	if entry.posted && entry.postedCarried == carried {
		return nil
	}
	if !e.PostReviewLevel(ctx, repo, pullRequest, head, entry.recordJob, ReviewLevelCarried) {
		return nil
	}
	entry.posted, entry.postedCarried = true, carried
	e.CarriedStatus.put(repo, pullRequest, entry)
	return nil
}

// markCarry records kind (ApprovalCarryRevokedEventKind, or the suspended or
// resumed kind) for head on recordJob when it changes the carry's state: a
// revocation is for good, so the standing head then needs its own review even
// if the pull request is retargeted back; a suspension holds until a resume.
func markCarry(ctx context.Context, store *db.Store, recordJob, head, kind, reason string) error {
	events, err := store.ListJobEvents(ctx, recordJob)
	if err != nil {
		return err
	}
	head = strings.ToLower(head)
	state := carryStateFor(events, head)
	if !state.recorded || state.revoked ||
		kind == ApprovalCarrySuspendedEventKind && state.suspended ||
		kind == ApprovalCarryResumedEventKind && !state.suspended {
		return nil
	}
	return store.AddJobEvent(ctx, db.JobEvent{JobID: recordJob, Kind: kind, Message: fmt.Sprintf("head=%s %s", head, reason)})
}

// carryRecordJob is the succeeded review of jobs, bound to another head, that
// holds an ApprovalCarriedEventKind record for head; "" when none does.
func carryRecordJob(ctx context.Context, store *db.Store, jobs []db.Job, head string) (string, error) {
	for _, job := range jobs {
		if job.State != string(JobSucceeded) {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil || strings.EqualFold(strings.TrimSpace(payload.HeadSHA), head) {
			continue
		}
		events, err := store.ListJobEvents(ctx, job.ID)
		if err != nil {
			return "", err
		}
		for _, event := range events {
			if event.Kind == ApprovalCarriedEventKind && carriedApprovalEventHead(event.Message) == head {
				return job.ID, nil
			}
		}
	}
	return "", nil
}

// approvingTaskID is the task of review job jobID, which scopes the findings
// ledger the carry consults; "" when the job is missing or unreadable.
func approvingTaskID(jobs []db.Job, jobID string) string {
	for _, job := range jobs {
		if job.ID != jobID {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil {
			return ""
		}
		return payload.TaskID
	}
	return ""
}

// ledgerHoldsHead reports whether the #1822 findings ledger holds headSHA on
// a blocking obligation, which only a review at that head can discharge: the
// base merge can touch an answered finding's relevance key without changing
// the pull request's own patch. Unreadable means held.
//
// It decides whether an approval may be carried, and a carry outlives the
// policy it was recorded under. So an obligation holds here when it blocks
// under the repository's threshold OR under the fixed P0-P2 rule the ledger
// used before thresholds (#3084 r2): a threshold raised after the carry can
// then never make a recorded carry stale.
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
		if !discharged[obligation.FindingUID] && (obligationSeverityBlocks(obligation.Severity, "P2") || obligationSeverityBlocks(obligation.Severity, e.reviewBlockingSeverity(repo))) {
			return true
		}
	}
	return false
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
	if carryHeldFor(events, head) {
		prior.CarriedFrom = priorHead
		return prior, nil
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
