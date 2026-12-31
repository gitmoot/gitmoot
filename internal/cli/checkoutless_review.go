package cli

import (
	"context"
	"errors"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// The regular repository poll cannot run without a checkout. Only observe
// existing local review records, under the same worker exclusion and backoff.
func (p registeredRepoPoller) pollCheckoutlessReviews(ctx context.Context, repo github.Repository) error {
	name := repo.FullName()
	if lock := p.CheckoutLocks.For(name); lock != nil {
		if !lock.TryLock() {
			return nil
		}
		defer lock.Unlock()
	}
	if p.Inflight.busy(name) {
		return nil
	}
	states := []string{string(workflow.TaskBlocked)}
	for _, state := range workflow.ReviewRecordOpenStates() {
		states = append(states, string(state))
	}
	rows, err := p.Store.CheckoutlessReviews(ctx, name, workflow.LocalReviewGoalID, states)
	if err != nil {
		return err
	}
	groups := make(map[int64][]db.CheckoutlessReview)
	var numbers []int64
	for _, row := range rows {
		n, ok := workflow.ReviewRecordPRNumber(row.Task.ID)
		if !ok || n > 1<<31-1 {
			continue
		}
		if _, found := groups[n]; !found {
			numbers = append(numbers, n)
		}
		groups[n] = append(groups[n], row)
	}
	if len(numbers) == 0 {
		return nil
	}
	if len(numbers) > github.ReviewLifecycleLimit {
		cursor, err := p.Store.ExternalMergeReconcileCursor(ctx, name)
		if err != nil {
			return err
		}
		// Use disjoint pages: a persistent error on one key cannot move
		// through every page as the cursor wraps.
		start := int(max(cursor, 0) % int64(len(numbers)))
		end := min(start+github.ReviewLifecycleLimit, len(numbers))
		if err := p.Store.SetExternalMergeReconcileCursor(ctx, name, int64(end%len(numbers))); err != nil {
			return err
		}
		numbers = numbers[start:end]
	}
	client, ok := p.GitHubClient("").(interface {
		ReviewLifecycles(context.Context, github.Repository, []int64) (map[int64]github.PullRequest, error)
	})
	if !ok {
		return errors.New("review lifecycle query unavailable")
	}
	pulls, err := client.ReviewLifecycles(ctx, repo, numbers)
	if err != nil {
		return err
	}
	var firstErr error
	for _, n := range numbers {
		pr := pulls[n]
		if pr.Number != n || !strings.EqualFold(pr.BaseRepoFullName, name) || !strings.EqualFold(pr.HeadRepoFullName, name) || pr.HeadRef == "" || len(pr.HeadSHA) != gitCommitSHALength || !isHexString(pr.HeadSHA) || (pr.State != "open" && pr.State != "closed" && pr.State != "merged") || pr.Merged != (pr.State == "merged") {
			firstErr = errors.New("unconfirmed pull request")
			continue
		}
		for _, row := range groups[n] {
			t := row.Task
			if t.Branch != "" && t.Branch != pr.HeadRef {
				continue
			}
			if pr.State == "open" && (pr.Draft || pr.DraftUnknown || t.State != string(workflow.TaskBlocked)) {
				continue
			}
			err := p.Store.SettleCheckoutlessReview(ctx, row, int(n), func(obs db.ReviewObservation) (db.ReviewSettlement, error) {
				return workflow.CheckoutlessReviewSettlement(t, pr, obs, emptyCheckoutRetry(name))
			})
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// Keep the legacy preflight diagnostic stable: it is also the witness for a
// retry owed solely because no checkout was ever registered.
func emptyCheckoutRetry(repo string) string {
	return advancePreflightError(unusableRegisteredCheckout("", repo, errEmptyRegisteredCheckout))
}
