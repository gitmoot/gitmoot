package workflow

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/reviewcarry"
)

// ReviewCarryFenceWindow bounds a carry-merge fence whose holder's liveness
// cannot be read (no recorded owner, or no readable process table). The gate
// holds a fence for one merge call, seconds; it bounds that call well inside
// this window (reviewCarryMergeTimeout).
const ReviewCarryFenceWindow = 10 * time.Minute

// ReviewCarryFenceLive reports whether fence is still held: the merge gate
// and review request judge a fence by this one rule. A holder on another boot
// or a provably dead process has let go; a live or unknowable holder holds,
// with the age bound only as the fallback, and an unreadable timestamp holds
// (fail closed: a held fence costs a retry, a wrongly released one a merge
// past a review request).
func ReviewCarryFenceLive(fence db.ReviewCarryFence, now time.Time) bool {
	if boot, current := strings.TrimSpace(fence.Owner.BootID), db.BootID(); boot != "" && current != "" {
		if boot != current {
			return false
		}
		if live, known := RuntimeProcessLiveness(fence.Owner.PID, fence.Owner.PIDStartTime); known {
			return live
		}
	}
	created, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(fence.CreatedAt))
	if err != nil {
		return true
	}
	return now.Sub(created) <= ReviewCarryFenceWindow
}

// reviewCarryFenceOwner identifies this process as a fence holder, in the
// shape a review claim records.
func reviewCarryFenceOwner() db.ReviewRequestOwner {
	pid := os.Getpid()
	return db.ReviewRequestOwner{PID: pid, PIDStartTime: RuntimeProcessIdentity(pid), BootID: db.BootID()}
}

func newReviewCarryFenceToken() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", fmt.Errorf("generate review carry fence token: %w", err)
	}
	return hex.EncodeToString(bytes[:]), nil
}

// ReviewCarryCheck decides whether the verdicts given at the earlier reviewed
// head prev of a pull request still stand at head, base being the current tip
// of its target branch (#2853). A nil error means they stand. Any error, a
// reviewcarry.NotCarriedError or a git failure, means the head needs a review
// of its own.
type ReviewCarryCheck func(ctx context.Context, repo string, pullRequest int, prev, head, base string) (reviewcarry.Evidence, error)

// JobEventReviewVerdictCarried annotates the review whose head's verdicts were
// carried to a later head of its pull request.
const JobEventReviewVerdictCarried = "review_verdict_carried"

// ReviewCarryCandidate returns the head of the pull request's most recent
// review that was not cancelled, and that review's job id, when a carry to
// head can be considered at all: no review in any state, cancelled included,
// is bound to head itself, and the most recent one is unambiguous. A
// cancelled slot at head is the head's own review slot: it carries nothing.
// Reviews are created at the pull
// request's current head and the daemon cancels unfinished reviews of a head
// the pull request has left, so the most recent review's head is the last
// reviewed head. Two reviews created in the same second at different heads
// cannot be ordered, so neither is a candidate; a review whose payload does
// not decode cannot be placed, so nothing is.
func ReviewCarryCandidate(jobs []db.Job, repo string, pullRequest int, head string) (prev string, jobID string, ok bool) {
	head = strings.ToLower(strings.TrimSpace(head))
	var latest db.Job
	latestHead := ""
	ambiguous := false
	for _, job := range jobs {
		if job.Type != "review" {
			continue
		}
		payload, err := DecodeJobPayload(job)
		if err != nil {
			return "", "", false
		}
		if payload.PullRequest != pullRequest || !strings.EqualFold(strings.TrimSpace(payload.Repo), strings.TrimSpace(repo)) {
			continue
		}
		reviewHead := strings.ToLower(strings.TrimSpace(payload.HeadSHA))
		if reviewHead == "" {
			continue
		}
		if reviewHead == head {
			return "", "", false
		}
		if strings.TrimSpace(job.State) == "cancelled" {
			continue
		}
		switch {
		case latestHead == "" || job.CreatedAt > latest.CreatedAt:
			latest, latestHead, ambiguous = job, reviewHead, false
		case job.CreatedAt == latest.CreatedAt && reviewHead != latestHead:
			ambiguous = true
		}
	}
	if latestHead == "" || ambiguous {
		return "", "", false
	}
	return latestHead, latest.ID, true
}

// CarriedReviewHead returns the earlier reviewed head whose verdicts stand at
// head, with the review job that names it and the evidence, or ok=false when
// head needs a review of its own. The merge gate and `review request` both
// decide with it, so a request never attaches to a verdict the gate would not
// accept. err reports why a candidate did not carry, for display only.
func CarriedReviewHead(ctx context.Context, jobs []db.Job, repo string, pullRequest int, head, base string, check ReviewCarryCheck) (prev, jobID string, evidence reviewcarry.Evidence, ok bool, err error) {
	if check == nil || strings.TrimSpace(base) == "" {
		return "", "", reviewcarry.Evidence{}, false, nil
	}
	prev, jobID, ok = ReviewCarryCandidate(jobs, repo, pullRequest, head)
	if !ok {
		return "", "", reviewcarry.Evidence{}, false, nil
	}
	evidence, err = check(ctx, repo, pullRequest, prev, head, base)
	if err != nil {
		return "", "", reviewcarry.Evidence{}, false, err
	}
	return prev, jobID, evidence, true, nil
}

// CarryCIAdmissible reports whether the CI read at one head lets `review
// request` carry a verdict to it (#2853): at least one external commit status
// or check run is running or succeeded, and none failed, errored or was
// cancelled. Both inputs must be read by the head's SHA, never by pull
// request number, so a push cannot lend the new head's CI to the old one.
// gitmoot's own statuses are not CI, and skipped or neutral checks prove
// nothing. The merge gate still requires CI that ran and passed before it
// merges.
func CarryCIAdmissible(status github.CombinedStatus, checks []github.PullRequestCheck) bool {
	ran := false
	for _, item := range status.Statuses {
		if strings.HasPrefix(strings.TrimSpace(item.Context), "gitmoot/") {
			continue
		}
		if !statusPending(item.State) && item.State != "success" {
			return false
		}
		ran = true
	}
	for _, check := range checks {
		if strings.HasPrefix(strings.TrimSpace(check.Name), "gitmoot/") {
			continue
		}
		switch {
		case checkPending(check), checkSucceeded(check):
			ran = true
		case !checkPassed(check):
			return false
		}
	}
	return ran
}
