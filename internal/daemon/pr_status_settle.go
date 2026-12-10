package daemon

import (
	"context"
	"slices"
	"strings"

	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	// closedPullRequestSettleLimit bounds the pull requests settled per poll, so
	// a backlog of closures drains over several polls instead of one burst of
	// GitHub calls. Each settles with two reads and at most one write per
	// context still pending.
	closedPullRequestSettleLimit = 20
	settledMergedDescription     = "pull request merged"
	settledClosedDescription     = "pull request closed without merging"
)

// settledStatusContexts are the gitmoot-owned contexts a closed pull request
// must not leave pending: herdr and GitHub show a pending status as running
// forever once nothing will ever resolve it (#3159).
var settledStatusContexts = []string{workflow.GitmootMergeGateContext, workflow.GitmootReviewLevelContext}

// settleClosedPullRequestStatuses records every pull request listed open and
// settles each recorded one that has left the listing (#3159). Settling reads
// the pull request and its final head's combined status once, and posts a
// terminal state for every gitmoot context still pending there: success for a
// merged pull request, failure for one closed without merging. A status that
// is not pending is never overwritten. The row is dropped once settled, so a
// settled pull request costs nothing on later polls; a pull request whose
// read or write failed keeps its row and is retried on a later poll. This is
// independent of tasks: `gitmoot review level` posts on pull requests no task
// tracks, and a merge outside gitmoot skips the gate's own success status.
func (d Daemon) settleClosedPullRequestStatuses(ctx context.Context, pulls []github.PullRequest) error {
	repo := d.Repo.FullName()
	watched, err := d.Store.ListStatusWatchedPullRequests(ctx, repo)
	if err != nil {
		return err
	}
	var firstErr error
	open := make(map[int64]struct{}, len(pulls))
	for _, pull := range pulls {
		open[pull.Number] = struct{}{}
		if _, ok := watched[pull.Number]; ok {
			continue
		}
		if err := d.Store.WatchPullRequestStatuses(ctx, repo, pull.Number); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	closed := make([]int64, 0, len(watched))
	for number := range watched {
		if _, ok := open[number]; !ok {
			closed = append(closed, number)
		}
	}
	slices.Sort(closed)
	if len(closed) > closedPullRequestSettleLimit {
		// Rotate the window each poll, so pull requests that keep failing
		// cannot hold the rest back.
		start := int(d.now().Unix()/60) % len(closed)
		closed = append(closed[start:], closed[:start]...)[:closedPullRequestSettleLimit]
	}
	for _, number := range closed {
		settled, err := d.settleClosedPullRequest(ctx, number)
		if err != nil {
			d.logf("settling gitmoot statuses for closed %s#%d failed: %v", repo, number, err)
			continue
		}
		if !settled {
			continue
		}
		if err := d.Store.ForgetPullRequestStatusWatch(ctx, repo, number); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// settleClosedPullRequest settles one pull request that left the open listing.
// It reports false, with no error, for a pull request GitHub still reports
// open: the listing missed it, and it stays watched.
func (d Daemon) settleClosedPullRequest(ctx context.Context, number int64) (bool, error) {
	pull, err := d.GitHub.GetPullRequest(ctx, d.Repo, number)
	if err != nil {
		return false, err
	}
	if strings.EqualFold(strings.TrimSpace(pull.State), "open") {
		return false, nil
	}
	head := strings.TrimSpace(pull.HeadSHA)
	if head == "" {
		return true, nil
	}
	combined, err := d.GitHub.GetCombinedStatus(ctx, d.Repo, head)
	if err != nil {
		return false, err
	}
	state, description := "failure", settledClosedDescription
	if pullRequestListedAsMerged(pull) {
		state, description = "success", settledMergedDescription
	}
	for _, context := range settledStatusContexts {
		status, found := latestStatusForContext(combined.Statuses, context)
		if !found || strings.TrimSpace(status.State) != "pending" {
			continue
		}
		if _, err := d.GitHub.CreateCommitStatus(ctx, github.CommitStatusInput{
			Repo:        d.Repo,
			SHA:         head,
			State:       state,
			Context:     context,
			Description: description,
		}); err != nil {
			return false, err
		}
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
