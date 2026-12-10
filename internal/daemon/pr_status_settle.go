package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	// closedPullRequestSettleLimit bounds the pull requests settled per poll, so
	// a backlog of closures drains over several polls instead of one burst of
	// GitHub calls. Each closure costs one pull request read and one combined
	// status read; only one that still has a pending gitmoot context adds a
	// write per such context and one status list read.
	closedPullRequestSettleLimit = 20
	settledMergedDescription     = "pull request merged"
	settledClosedDescription     = "pull request closed without merging"
)

// settledStatusContexts are the gitmoot-owned contexts a closed pull request
// must not leave pending: herdr and GitHub show a pending status as running
// forever once nothing will ever resolve it (#3159).
var settledStatusContexts = []string{workflow.GitmootMergeGateContext, workflow.GitmootReviewLevelContext}

// watchOpenPullRequestStatuses records every pull request listed open, so it is
// settled once it closes (#3159). PollOnce calls it right after the listing,
// before any step that can end the poll early: a pull request seen open once
// is then never missed, however soon it closes.
func (d Daemon) watchOpenPullRequestStatuses(ctx context.Context, pulls []github.PullRequest) error {
	repo := d.Repo.FullName()
	var firstErr error
	for _, pull := range pulls {
		if err := d.Store.WatchPullRequestStatuses(ctx, repo, pull.Number); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// settleClosedPullRequestStatuses settles each watched pull request that has
// left the open listing (#3159): every gitmoot context still pending on its
// final head gets a terminal state, success for a merged pull request and
// failure for one closed without merging. A status that is not pending is
// never overwritten. The row is dropped once settled, so a settled pull
// request costs nothing on later polls; one whose settlement failed or had to
// wait keeps its row, moves behind the rest of the backlog, and is retried on
// a later poll. This is independent of tasks: `gitmoot review level` posts on
// pull requests no task tracks, and a merge outside gitmoot skips the gate's
// own success status.
func (d Daemon) settleClosedPullRequestStatuses(ctx context.Context, pulls []github.PullRequest) error {
	repo := d.Repo.FullName()
	watched, err := d.Store.ListStatusWatchedPullRequests(ctx, repo)
	if err != nil {
		return err
	}
	open := make(map[int64]struct{}, len(pulls))
	openHeads := make(map[string]struct{}, len(pulls))
	for _, pull := range pulls {
		open[pull.Number] = struct{}{}
		if head := strings.TrimSpace(pull.HeadSHA); head != "" {
			openHeads[head] = struct{}{}
		}
	}
	var firstErr error
	attempted := 0
	for _, number := range watched {
		if _, ok := open[number]; ok {
			continue
		}
		if attempted == closedPullRequestSettleLimit {
			break
		}
		attempted++
		settled, err := d.settleClosedPullRequest(ctx, number, openHeads)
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
// It reports false, with no error, while it has to wait: GitHub still reports
// the pull request open (the listing missed it), or an open pull request has
// the same head. Statuses belong to a commit, not to a pull request, so
// settling that head would change a status the open pull request still
// needs; it is settled once no open pull request shares it.
func (d Daemon) settleClosedPullRequest(ctx context.Context, number int64, openHeads map[string]struct{}) (bool, error) {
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
	if _, shared := openHeads[head]; shared {
		return false, nil
	}
	combined, err := d.GitHub.GetCombinedStatus(ctx, d.Repo, head)
	if err != nil {
		return false, err
	}
	state, description := "failure", settledClosedDescription
	if pullRequestListedAsMerged(pull) {
		state, description = "success", settledMergedDescription
	}
	// Every pending context is tried even when one write fails, so a context
	// GitHub refuses (it keeps at most 1000 statuses per context and SHA) does
	// not keep the other pending.
	var writeErrs []error
	written := map[string]settledStatusWrite{}
	for _, context := range settledStatusContexts {
		pending, found := latestStatusForContext(combined.Statuses, context)
		if !found || strings.TrimSpace(pending.State) != "pending" {
			continue
		}
		posted, err := d.GitHub.CreateCommitStatus(ctx, github.CommitStatusInput{
			Repo:          d.Repo,
			SHA:           head,
			State:         state,
			Context:       context,
			Description:   description,
			Unconditional: true,
		})
		if err != nil {
			writeErrs = append(writeErrs, fmt.Errorf("%s: %w", context, err))
			continue
		}
		written[context] = settledStatusWrite{pending: pending.ID, posted: posted.ID}
	}
	if len(written) > 0 {
		if err := d.restoreOverwrittenVerdicts(ctx, head, written); err != nil {
			writeErrs = append(writeErrs, err)
		}
	}
	if err := errors.Join(writeErrs...); err != nil {
		return false, err
	}
	return true, nil
}

// settledStatusWrite is one settlement post: the pending status it read and
// the status it posted.
type settledStatusWrite struct {
	pending, posted int64
}

// restoreOverwrittenVerdicts re-posts a verdict another gitmoot writer posted
// between the settlement's read and its write. GitHub has no conditional status
// write, so the settlement cannot refuse to post over it; instead it reads the
// statuses posted since, newest first, and a terminal status of the same
// context newer than the pending one it read and older than its own post is
// that verdict, which it posts again so it is the latest once more. A verdict
// posted after the settlement's own post is already the latest.
func (d Daemon) restoreOverwrittenVerdicts(ctx context.Context, head string, written map[string]settledStatusWrite) error {
	statuses, err := d.GitHub.ListCommitStatuses(ctx, d.Repo, head)
	if err != nil {
		return fmt.Errorf("checking settled statuses for a newer verdict: %w", err)
	}
	var errs []error
	for context, write := range written {
		for _, status := range statuses {
			if strings.TrimSpace(status.Context) != context || status.ID <= write.pending || status.ID >= write.posted || strings.TrimSpace(status.State) == "pending" {
				continue
			}
			if _, err := d.GitHub.CreateCommitStatus(ctx, github.CommitStatusInput{
				Repo:          d.Repo,
				SHA:           head,
				State:         status.State,
				Context:       context,
				Description:   status.Description,
				TargetURL:     status.TargetURL,
				Unconditional: true,
			}); err != nil {
				errs = append(errs, fmt.Errorf("%s: restoring a newer verdict: %w", context, err))
			}
			break
		}
	}
	return errors.Join(errs...)
}

func latestStatusForContext(statuses []github.CommitStatus, context string) (github.CommitStatus, bool) {
	for i := len(statuses) - 1; i >= 0; i-- {
		if strings.TrimSpace(statuses[i].Context) == context {
			return statuses[i], true
		}
	}
	return github.CommitStatus{}, false
}
