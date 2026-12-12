package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	// closedPullRequestSettleLimit bounds the pull requests settled per poll, so
	// a backlog of closures drains over several polls instead of one burst of
	// GitHub calls. Each closure costs one pull request read and one combined
	// status read, plus a write per gitmoot context still pending.
	closedPullRequestSettleLimit = 20
	// settleQuietPeriod is how long a closure and every job naming its pull
	// request or head must have been still before the closure is settled.
	settleQuietPeriod = 10 * time.Minute
	// settledMergedDescription goes with state error on a merged pull
	// request's gitmoot contexts that were still pending.
	settledMergedDescription = workflow.GitmootSettledMergedDescription
)

// settledStatusContexts are the gitmoot-owned contexts a merged pull request
// must not leave pending: herdr and GitHub show a pending status as running
// forever once nothing will ever resolve it (#3159).
var settledStatusContexts = []string{workflow.GitmootMergeGateContext, workflow.GitmootReviewLevelContext}

// watchOpenPullRequestStatuses records every pull request listed open, so it is
// settled once it closes (#3159). PollOnce calls it right after the listing,
// before any step that can end the poll early: a pull request seen open once
// is then never missed, however soon it closes. It returns the watch list as
// it stood before this listing, least recently attempted first, for
// settlement later in the same poll: a pull request it adds is open, so it
// cannot be a closure on this poll.
func (d Daemon) watchOpenPullRequestStatuses(ctx context.Context, pulls []github.PullRequest) ([]int64, error) {
	repo := d.Repo.FullName()
	watched, err := d.Store.ListStatusWatchedPullRequests(ctx, repo)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]struct{}, len(watched))
	for _, number := range watched {
		seen[number] = struct{}{}
	}
	var firstErr error
	for _, pull := range pulls {
		if _, ok := seen[pull.Number]; ok {
			continue
		}
		if err := d.Store.WatchPullRequestStatuses(ctx, repo, pull.Number); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return watched, firstErr
}

// settleClosedPullRequestStatuses settles each watched pull request that has
// left the open listing (#3159). A merged one gets state error on every
// gitmoot context still pending on its final head, saying gitmoot stopped
// tracking the head. Never success: a status belongs to the commit, and a
// pull request opened later at that head must not inherit a pass. A pull
// request closed without merging is left as it is, because it can be
// reopened at the same head and every gitmoot reader would then see the
// settled status; it is watched again if it reopens. The row is dropped once
// handled, so it costs nothing on later polls; one whose settlement failed or
// had to wait keeps its row, moves behind the rest of the backlog, and is
// retried on a subsequent eligible poll. watched is the snapshot
// watchOpenPullRequestStatuses returned. This is independent of tasks:
// `gitmoot review level` posts on pull requests no task tracks, and a merge
// outside gitmoot skips the gate's own success status.
//
// Residual case: a new pull request opened at a head that already merged
// (GitHub shows no diff for a merge commit; after a squash it needs a reused
// branch head) sees the error until gitmoot posts afresh for it.
//
// GitHub has no conditional status write, and a gitmoot verdict can still be
// posted after its job turned terminal or blocked, so settlement cannot prove
// no writer is in flight. It waits for quiet instead: the closure and every
// job naming the pull request or its head must be at least settleQuietPeriod
// old, with no such job queued or running. Residual race: a writer that posts
// more than settleQuietPeriod after its job's last state change, between
// settlement's read and its write, is overwritten. These statuses only display
// a closed pull request's state, so that window is accepted.
func (d Daemon) settleClosedPullRequestStatuses(ctx context.Context, pulls []github.PullRequest, watched []int64) error {
	repo := d.Repo.FullName()
	open := make(map[int64]struct{}, len(pulls))
	openHeads := make(map[string]struct{}, len(pulls))
	for _, pull := range pulls {
		open[pull.Number] = struct{}{}
		if head := strings.TrimSpace(pull.HeadSHA); head != "" {
			openHeads[head] = struct{}{}
		}
	}
	var closed []int64
	for _, number := range watched {
		if _, ok := open[number]; ok {
			continue
		}
		closed = append(closed, number)
		if len(closed) == closedPullRequestSettleLimit {
			break
		}
	}
	if len(closed) == 0 {
		return nil
	}
	now := d.now()
	writers, err := d.Store.ListPullRequestStatusWriters(ctx, repo, now.Add(-settleQuietPeriod))
	if err != nil {
		return err
	}
	busyPulls := map[int64]struct{}{}
	busyHeads := map[string]struct{}{}
	for _, writer := range writers {
		if writer.PullRequest > 0 {
			busyPulls[writer.PullRequest] = struct{}{}
		}
		if head := strings.ToLower(strings.TrimSpace(writer.HeadSHA)); head != "" {
			busyHeads[head] = struct{}{}
		}
	}
	var firstErr error
	for _, number := range closed {
		settled, err := d.settleClosedPullRequest(ctx, number, openHeads, busyPulls, busyHeads, now)
		if err != nil {
			d.logf("settling gitmoot statuses for closed %s#%d failed: %v", repo, number, err)
		}
		if settled {
			err = d.Store.ForgetPullRequestStatusWatch(ctx, repo, number)
		} else {
			err = d.Store.MarkPullRequestStatusWatchAttempted(ctx, repo, number)
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// settleClosedPullRequest settles one pull request that left the open listing.
// It reports true, writing nothing, for a pull request closed without
// merging. It reports false, with no error, while it has to wait: GitHub
// still reports the pull request open (the listing missed it), the merge is
// younger than settleQuietPeriod, a recent or active job names its pull
// request or head, or an open pull request has the same head. Statuses belong
// to a commit, not to a pull request, so jobs and open pull requests are
// matched by head as well.
func (d Daemon) settleClosedPullRequest(ctx context.Context, number int64, openHeads map[string]struct{}, busyPulls map[int64]struct{}, busyHeads map[string]struct{}, now time.Time) (bool, error) {
	pull, err := d.GitHub.GetPullRequest(ctx, d.Repo, number)
	if err != nil {
		return false, err
	}
	if strings.EqualFold(strings.TrimSpace(pull.State), "open") {
		return false, nil
	}
	if !pullRequestListedAsMerged(pull) {
		return true, nil
	}
	if _, busy := busyPulls[number]; busy {
		return false, nil
	}
	head := strings.TrimSpace(pull.HeadSHA)
	if head == "" {
		return true, nil
	}
	closedAt := strings.TrimSpace(pull.MergedAt)
	if closedAt == "" {
		closedAt = strings.TrimSpace(pull.ClosedAt)
	}
	closed, err := time.Parse(time.RFC3339, closedAt)
	if err != nil {
		return false, fmt.Errorf("closed time %q: %w", closedAt, err)
	}
	if now.Sub(closed) < settleQuietPeriod {
		return false, nil
	}
	if _, busy := busyHeads[strings.ToLower(head)]; busy {
		return false, nil
	}
	if _, shared := openHeads[head]; shared {
		return false, nil
	}
	combined, err := d.GitHub.GetCombinedStatus(ctx, d.Repo, head)
	if err != nil {
		return false, err
	}
	// Every pending context is tried even when one write fails, so a context
	// GitHub refuses (it keeps at most 1000 statuses per context and SHA) does
	// not keep the other pending. The writes skip the client's own duplicate
	// check: the combined status was read just above.
	var writeErrs []error
	for _, context := range settledStatusContexts {
		pending, found := latestStatusForContext(combined.Statuses, context)
		if !found || strings.TrimSpace(pending.State) != "pending" {
			continue
		}
		if _, err := d.GitHub.CreateCommitStatus(ctx, github.CommitStatusInput{
			Repo:          d.Repo,
			SHA:           head,
			State:         "error",
			Context:       context,
			Description:   settledMergedDescription,
			Unconditional: true,
		}); err != nil {
			writeErrs = append(writeErrs, fmt.Errorf("%s: %w", context, err))
		}
	}
	if err := errors.Join(writeErrs...); err != nil {
		return false, err
	}
	return true, nil
}

func latestStatusForContext(statuses []github.CommitStatus, context string) (github.CommitStatus, bool) {
	for i := len(statuses) - 1; i >= 0; i-- {
		if strings.TrimSpace(statuses[i].Context) == context {
			return statuses[i], true
		}
	}
	return github.CommitStatus{}, false
}
