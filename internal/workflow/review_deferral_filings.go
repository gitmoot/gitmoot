package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
)

// A review-round deferral whose follow-up issue GitHub would not take is
// deferred anyway, against a local receipt (#3085). Before, the finding kept
// blocking and the verdict was raised back to changes_requested, so one GitHub
// refusal - Issues disabled (HTTP 410), a 502, an empty quota - sent a pull
// request that had reached its stop round into more rounds: arcana-leads-pipeline#24
// ran 12 more, energy-finance-map#1917 hit it twice on its way to round 43.
//
// The receipt is a row in review_deferral_filings holding the issue request as
// the round built it. The stamp records ReviewDeferralReceiptPrefix+uid where
// it would record the issue URL, and every reader of the stamp (FiledIssues)
// counts it as filed. The daemon retries the filing with backoff
// (RetryReviewDeferralFilings); the filer dedupes on the uid, so a retry never
// files twice. A repository with Issues disabled can never take the issue, so
// its receipt settles local_only and stays the record. Only a receipt that
// cannot be stored leaves the finding blocking, as before.

const (
	// ReviewDeferralReceiptPrefix marks a stamp issue entry that is a local
	// receipt, not an issue URL.
	ReviewDeferralReceiptPrefix = "gitmoot-deferral:"
	// ReviewRoundCapDeferredLocallyEventKind records a deferral held by a
	// local receipt because its issue could not be filed yet.
	ReviewRoundCapDeferredLocallyEventKind = "review_round_cap_deferred_locally"
	// ReviewDeferralFiledEventKind records a receipt's issue filed later.
	ReviewDeferralFiledEventKind = "review_deferral_filed"
	// ReviewDeferralLocalOnlyEventKind records a receipt GitHub refused for good.
	ReviewDeferralLocalOnlyEventKind = "review_deferral_local_only"

	reviewDeferralFirstRetry = 10 * time.Minute
	reviewDeferralMaxRetry   = 6 * time.Hour
)

// reviewDeferralRetryDelay is the wait after the attempts-th failed attempt:
// ten minutes doubling, at most six hours.
func reviewDeferralRetryDelay(attempts int) time.Duration {
	delay := reviewDeferralFirstRetry
	for i := 1; i < attempts && delay < reviewDeferralMaxRetry; i++ {
		delay *= 2
	}
	if delay > reviewDeferralMaxRetry {
		delay = reviewDeferralMaxRetry
	}
	return delay
}

// fileFollowUpIssue files request through hook. Every filing path, the
// round's own and the receipt retry, treats an empty URL as a failure.
func fileFollowUpIssue(ctx context.Context, hook func(context.Context, FollowUpIssue) (string, error), request FollowUpIssue) (string, error) {
	url, err := hook(ctx, request)
	if err == nil && strings.TrimSpace(url) == "" {
		err = errFollowUpIssueNoURL
	}
	return url, err
}

// deferWithReceipt records request, whose filing failed with cause, as a
// pending filing and returns the receipt to stamp in place of the issue URL.
// The error is why no receipt could be stored; the finding then keeps
// blocking.
func (m Mailbox) deferWithReceipt(ctx context.Context, job db.Job, pullRequest int, request FollowUpIssue, cause error) (string, error) {
	uid := strings.TrimSpace(request.UID)
	record := m.recordDeferralReceipt
	if record == nil && m.store != nil {
		record = m.store.RecordReviewDeferralFiling
	}
	if record == nil {
		return "", errors.New("no receipt store")
	}
	if uid == "" {
		return "", errors.New("the deferral has no uid to key a receipt")
	}
	now := time.Now().UTC()
	if err := record(ctx, db.ReviewDeferralFiling{
		UID: uid, Repo: request.Repo, JobID: job.ID, PullRequest: pullRequest,
		Title: request.Title, Body: request.Body, Labels: request.Labels, RequireLabels: request.RequireLabels,
	}, cause.Error(), now, now.Add(reviewDeferralRetryDelay(1))); err != nil {
		return "", err
	}
	receipt := ReviewDeferralReceiptPrefix + uid
	_ = m.addEvent(ctx, job.ID, ReviewRoundCapDeferredLocallyEventKind, fmt.Sprintf(
		"follow-up issue could not be filed yet (%v): deferred against local receipt %s; the daemon retries the filing", cause, receipt))
	return receipt, nil
}

// deferralReceiptNote is appended to a deferral's event and note when any of
// its issues is still a local receipt, so no reader takes it for a URL.
func deferralReceiptNote(issues ...string) string {
	for _, issue := range issues {
		if strings.HasPrefix(issue, ReviewDeferralReceiptPrefix) {
			return " (" + ReviewDeferralReceiptPrefix + " entries are local receipts: GitHub refused the issue, and the daemon files it when GitHub takes it)"
		}
	}
	return ""
}

// ReviewDeferralRetryResult reports one retry sweep.
type ReviewDeferralRetryResult struct {
	Filed     []string // issue URLs filed this sweep
	LocalOnly []string // receipts GitHub refused for good
	Retrying  int
}

// RetryReviewDeferralFilings attempts up to limit due receipts through the
// follow-up issue hook; a non-empty repo limits it to that repository. Only a
// store failure is returned. A sweep whose context ends stops before the next
// receipt. A receipt whose attempt failed only because of that is not
// charged an attempt or backed off, but goes behind the receipts already due,
// so a repository that times out every sweep cannot starve the others.
func (e Engine) RetryReviewDeferralFilings(ctx context.Context, repo string, limit int) (ReviewDeferralRetryResult, error) {
	var result ReviewDeferralRetryResult
	if e.Store == nil || e.PostMergeFollowUpIssue == nil {
		return result, nil
	}
	due, err := e.Store.DueReviewDeferralFilings(ctx, repo, e.now(), limit)
	if err != nil {
		return result, err
	}
	for _, filing := range due {
		if ctx.Err() != nil {
			break
		}
		url, err := fileFollowUpIssue(ctx, e.PostMergeFollowUpIssue, FollowUpIssue{Repo: filing.Repo, UID: filing.UID, Title: filing.Title,
			Body: filing.Body, Labels: filing.Labels, RequireLabels: filing.RequireLabels})
		if err != nil && ctx.Err() != nil {
			return result, e.Store.RotateReviewDeferralFiling(ctx, filing.UID, e.now())
		}
		now := e.now()
		receipt := ReviewDeferralReceiptPrefix + filing.UID
		switch {
		case err == nil:
			if err := e.Store.SettleReviewDeferralFiling(ctx, filing.UID, db.ReviewDeferralFiled, url, "", now, now); err != nil {
				return result, err
			}
			result.Filed = append(result.Filed, url)
			_ = e.Store.AddJobEvent(ctx, db.JobEvent{JobID: filing.JobID, Kind: ReviewDeferralFiledEventKind,
				Message: fmt.Sprintf("receipt %s filed as %s", receipt, url)})
		case github.IsIssuesDisabled(err):
			if err := e.Store.SettleReviewDeferralFiling(ctx, filing.UID, db.ReviewDeferralLocalOnly, "", err.Error(), now, now); err != nil {
				return result, err
			}
			result.LocalOnly = append(result.LocalOnly, receipt)
			_ = e.Store.AddJobEvent(ctx, db.JobEvent{JobID: filing.JobID, Kind: ReviewDeferralLocalOnlyEventKind, Message: fmt.Sprintf(
				"receipt %s stays local: %s has Issues disabled; the receipt is the record of the deferred finding", receipt, filing.Repo)})
		default:
			if err := e.Store.SettleReviewDeferralFiling(ctx, filing.UID, db.ReviewDeferralPending, "", err.Error(), now,
				now.Add(reviewDeferralRetryDelay(filing.Attempts+1))); err != nil {
				return result, err
			}
			result.Retrying++
		}
	}
	return result, nil
}
