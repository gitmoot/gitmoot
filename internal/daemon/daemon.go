package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	gitutil "github.com/gitmoot/gitmoot/internal/git"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/mention"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	// externalMergeReconcileLookupLimit bounds targeted GitHub reads per repo poll.
	// A stale backlog drains over successive ticks without walking paginated closed
	// PR history or allowing old task rows to dominate the daemon's API budget.
	externalMergeReconcileLookupLimit = 20
	staleTaskReconcileLimit           = 20
	staleTaskReconcileScanLimit       = 200
	mergeGateUnclearedDescription     = "Gitmoot merge gate has not cleared this head"
	mergeGateNotAppliedDescription    = "Gitmoot merge gate is not applied to this head"
	mergeGateStatusMarker             = "marker"
	mergeGateStatusObserved           = "observed"
	mergeGateStatusInactive           = "inactive"
	// mergeGateStatusCleared means the gate does not apply AND no pending status
	// Gitmoot owns is left on the head (#2148).
	//
	// It is a separate kind from `inactive` on purpose, and the distinction is
	// what heals existing rows. `inactive` was recorded whenever the gate stopped
	// applying, including when a pending status Gitmoot had written was left
	// behind - and the early return on `inactive` then meant no later pass ever
	// looked at that head again, so the leftover status was permanent. Measured
	// on this fleet: 4 OPEN pull requests across 4 repositories, each carrying a
	// different reason text, all reading `mergeable_state: unstable` on green
	// check-runs.
	//
	// Only `cleared` short-circuits now. A legacy `inactive` row is therefore
	// re-examined exactly once, which costs one combined-status read per affected
	// head and then upgrades it, instead of requiring a migration.
	mergeGateStatusCleared = "cleared"
)

// issueCommentPollOverlap is subtracted from the persisted last-seen cursor when
// computing the `since` bound for the repo-wide issue-comment fetch (#566). It
// re-fetches a few seconds of boundary comments each tick to absorb local/GitHub
// clock skew and same-second comments straddling the cursor; the seen_comments
// dedup makes the replay a no-op.
const issueCommentPollOverlap = 5 * time.Second

// pullRequestCommentSeedWindow bounds the PR command-comment feed's first poll
// for a repo with no saved cursor (#2791). The per-PR listing it replaced read
// every open PR's whole thread each poll, so anything older is already in
// seen_comments; a day covers a daemon that was down when a command was posted.
const pullRequestCommentSeedWindow = 24 * time.Hour

// pullRequestCommentActivity says which open PRs need their comment thread read
// this poll: the PRs the repo-wide feed saw a comment on, or every open PR when
// the feed came back full and may have been truncated.
type pullRequestCommentActivity struct {
	all    bool
	active map[int64]bool
}

// shouldReadThread reports whether an open PR's comment thread should be read
// this poll: the repo-wide feed shows activity on it (or came back full), its
// pr_comment_threads record marks it long (at least one full page, so
// offset-page deletions can shift comments), or the reading pass has no record
// of having read it while open (new or reopened), since comments made before
// then may sit behind that pass's cursor. PollOnce keeps that record in
// pr_comment_threads and PollRecoveryCommandsOnce in pr_recovery_comment_threads:
// each handles different commands, so one pass's read never stands in for the
// other's.
func (a pullRequestCommentActivity) shouldReadThread(number int64, long, recorded bool) bool {
	return a.all || a.active[number] || long || !recorded
}

// commentFeedReadError is a failed remote read of the comment feed, as opposed
// to a store error reading, seeding or consulting the feed's records. Only the
// remote failure leaves thread reads worth attempting.
type commentFeedReadError struct{ err error }

func (e commentFeedReadError) Error() string { return e.err.Error() }
func (e commentFeedReadError) Unwrap() error { return e.err }

// commentFeedCursor binds one comment-feed cursor's reader and writer.
type commentFeedCursor struct {
	get    func(context.Context, string) (time.Time, bool, error)
	upsert func(context.Context, string, time.Time) error
}

// commentFeedPass is one poll's read of the comment feed: which threads to read
// and the cursor to commit once they are handled. It keeps the cursor binding
// the feed was read and seeded under, so the commit can only write that cursor.
// A poll that could not handle everything selected clears save to hold it.
type commentFeedPass struct {
	activity pullRequestCommentActivity
	cursor   commentFeedCursor
	repo     string
	next     time.Time
	save     bool
}

func (p commentFeedPass) commit(ctx context.Context) error {
	if !p.save {
		return nil
	}
	return p.cursor.upsert(ctx, p.repo, p.next)
}

// pullRequestCommentFeed reads one page of the repo-wide since-bounded comment
// feed (#2791) to find which PRs have new conversation comments, so PollOnce
// reads only those threads instead of every open PR's thread every poll. The
// threads themselves are still read whole through ListIssueComments, in comment
// order, exactly as before; the feed only selects them, so its update-time order
// and page boundary never decide what runs or in what order.
//
// It returns the pass: the threads to read, and the cursor to commit once every
// selected thread is handled, if it differs from the stored one. The cursor is
// its own: the #566 issue watcher and #2819 recovery poll read the same feed,
// and a shared cursor would let whichever pass ran first skip another pass's
// comments.
//
// listedAt is taken before the open-PR listing and caps the cursor: a PR that
// opens after the listing is not in this poll's loop, so its comments must stay
// in the next poll's window. A full page may be truncated, so every open PR is
// read and the cursor moves straight to listedAt: progress never depends on the
// page's timestamps advancing. With no open PR nothing is read and the cursor
// also moves to listedAt.
//
// A repo without a cursor gets a seed window, persisted before any thread is
// handled so a retry after a failed first poll reads the same window rather than
// one recomputed from a later clock.
//
// The window starts issueCommentPollOverlap before the stored cursor, so it
// replays entries no newer than the cursor that an earlier pass already
// handled. Only an entry newer than the cursor selects its thread outright; a
// replayed one selects it only if replayNeedsThread says handling it can still
// do something, so a quiet repo reads no thread.
func (d Daemon) pullRequestCommentFeed(ctx context.Context, anyOpen bool, listedAt time.Time) (commentFeedPass, error) {
	return d.commentFeed(ctx, commentFeedCursor{
		get:    d.Store.GetPullRequestCommentPollCursor,
		upsert: d.Store.UpsertPullRequestCommentPollCursor,
	}, anyOpen, listedAt)
}

// recoveryCommentFeed reads the same repo-wide comment feed as
// pullRequestCommentFeed under the recovery poll's own cursor (#2819), so
// recovery-only ticks never advance PollOnce's cursor past non-recovery
// commands.
func (d Daemon) recoveryCommentFeed(ctx context.Context, anyOpen bool, listedAt time.Time) (commentFeedPass, error) {
	return d.commentFeed(ctx, commentFeedCursor{
		get:    d.Store.GetRecoveryCommentPollCursor,
		upsert: d.Store.UpsertRecoveryCommentPollCursor,
	}, anyOpen, listedAt)
}

// commentFeed returns a pass bound to cursor even on error; its save is then
// false, so committing it writes nothing, and it selects no thread by activity.
// A failed remote feed read is returned as a commentFeedReadError; a store error
// is returned as is.
func (d Daemon) commentFeed(ctx context.Context, cursor commentFeedCursor, anyOpen bool, listedAt time.Time) (commentFeedPass, error) {
	pass := commentFeedPass{cursor: cursor, repo: d.Repo.FullName()}
	if !anyOpen {
		pass.next, pass.save = listedAt, true
		return pass, nil
	}
	base, hasCursor, err := cursor.get(ctx, pass.repo)
	if err != nil {
		return pass, err
	}
	if !hasCursor {
		base = listedAt.Add(-pullRequestCommentSeedWindow)
		if err := cursor.upsert(ctx, pass.repo, base); err != nil {
			return pass, err
		}
	}
	comments, err := d.GitHub.ListRepoIssueComments(ctx, d.Repo, base.Add(-issueCommentPollOverlap))
	if err != nil {
		return pass, commentFeedReadError{err: err}
	}
	if len(comments) >= github.CommentPageSize {
		pass.activity = pullRequestCommentActivity{all: true}
		pass.next, pass.save = listedAt, !listedAt.Equal(base)
		return pass, nil
	}
	active := make(map[int64]bool)
	next := base
	for _, comment := range comments {
		t, ok := parseCommentUpdatedAt(comment.UpdatedAt)
		if ok && t.After(next) {
			next = t
		}
		if comment.IssueNumber <= 0 || active[comment.IssueNumber] {
			continue
		}
		if ok && !t.After(base) {
			needed, err := d.replayNeedsThread(ctx, comment)
			if err != nil {
				return pass, err
			}
			if !needed {
				continue
			}
		}
		active[comment.IssueNumber] = true
	}
	if next.After(listedAt) {
		next = listedAt
	}
	pass.activity = pullRequestCommentActivity{active: active}
	pass.next, pass.save = next, !next.Equal(base)
	return pass, nil
}

// replayNeedsThread reports whether a feed entry no newer than the stored
// cursor, which the overlap window replays, still needs its thread read: only an
// addressed comment without a seen_comments record does. Both thread handlers
// return before doing anything for an unaddressed or seen comment, so skipping
// any other replay drops nothing. That holds for an edit too, even one made in
// the cursor's own second: the feed carries the edited body, so an edit that
// adds a command is addressed and unseen and still selects its thread, while a
// seen comment's edit is never re-run whichever pass reads it. The check covers
// every replayed entry, not just one at the cursor's second, so the overlap
// still absorbs a comment GitHub stamped just behind a cursor that listedAt set.
func (d Daemon) replayNeedsThread(ctx context.Context, comment github.IssueComment) (bool, error) {
	if !prepareCommentCommandInput(comment.Body).addressed {
		return false, nil
	}
	seen, err := d.Store.HasCommentSeen(ctx, d.Repo.FullName(), comment.ID)
	if err != nil {
		return false, err
	}
	return !seen, nil
}

type Daemon struct {
	Repo         github.Repository
	PollInterval time.Duration
	Store        *db.Store
	GitHub       github.Client
	Workflow     *workflow.Engine
	// WorkflowForJob optionally resolves the workflow engine used to advance a
	// completed job. Supervisors use it to bind job-associated subprocess seams
	// to the backend stored on that job; nil preserves the static Workflow.
	WorkflowForJob func(context.Context, db.Job) (*workflow.Engine, error)
	// FilterReviewText applies a repository's review privacy settings (#3270) to
	// the text of a review a pull request comment asks for. It returns the text
	// to use and the events that record the filter's counts on the job. An error
	// means the review must not be queued. Nil filters nothing.
	FilterReviewText func(ctx context.Context, repo, text string) (string, []db.JobEvent, error)
	// Now is an injectable clock (test seam). It defaults to time.Now and is used
	// to seed/advance the #566 issue-comment `since` cursor deterministically.
	Now func() time.Time
	// RemoteBranches is the fakeable one-call seam used by stale-task
	// reconciliation. Nil uses git ls-remote against the registered checkout.
	RemoteBranches RemoteBranchChecker
	// Logf receives one diagnostic for invalid config or an uncertain remote
	// check. Nil uses the process logger.
	Logf func(format string, args ...any)
	// WatchIssues opts in to the issue-comment workflow (#389): when true,
	// PollOnce also polls open non-PR issues and routes `@<agent> ask …`
	// comments to jobs. Default false keeps the PR-only behavior unchanged.
	WatchIssues bool
	// AutoMergeEnabled resolves the current native auto_merge policy for this
	// repository. When it turns on, only tasks parked by the auto-merge-disabled
	// leave-open reason are re-armed. Nil preserves direct daemon users' behavior.
	AutoMergeEnabled func(repo string) bool
	// AfterCanonicalTerminalEffects is an optional interruption/observability
	// hook invoked only after durable completion is recorded and before
	// secondary identities settle.
	AfterCanonicalTerminalEffects func(context.Context, db.PullRequestTerminalReconciliation) error
	// ReconcileOpenPullRequests receives each full poll's open pull request
	// listing, so state bound to a pull request elsewhere (remote workspaces,
	// #2678) follows it closing or merging without another listing. Nil skips
	// it; its error is reported like any other reconciler's.
	ReconcileOpenPullRequests func(context.Context, []github.PullRequest) error
	// OnOpenPullRequests receives the number of open pull requests each full poll
	// listed, right after the listing. The registered-repo supervisor uses it to
	// keep repos with open PRs at the base poll cadence (#2791). Nil skips it.
	OnOpenPullRequests func(int)
	// parseCommentCommand is an injectable test seam for proving that the
	// system-verified author gate runs before untrusted comment text reaches the
	// command parser. Nil uses ParseCommand.
	parseCommentCommand func(string) (Command, bool)
}

// RemoteBranchChecker returns the subset of exact branch names present on
// origin. Implementations must batch the full bounded input into one check.
type RemoteBranchChecker interface {
	RemoteBranches(ctx context.Context, checkout string, branches []string) (map[string]struct{}, error)
}

type gitRemoteBranchChecker struct{}

func (gitRemoteBranchChecker) RemoteBranches(ctx context.Context, checkout string, branches []string) (map[string]struct{}, error) {
	return (gitutil.NewHostClient(checkout)).RemoteBranches(ctx, branches)
}

func (d Daemon) PollOnce(ctx context.Context) error {
	if err := d.validate(); err != nil {
		return err
	}
	var firstErr error
	if err := d.rearmAutoMergeDisabledTasks(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	// Disposal is independent of repository admission. Run it before the open-PR
	// listing so an unavailable forge cannot bypass an already-expired task's
	// terminal bound; the per-item evaluator records "subject unavailable".
	paths := config.Paths{ConfigFile: filepath.Join(filepath.Dir(d.Store.DatabasePath()), config.ConfigName)}
	if disposalTTL, err := config.LoadStaleTaskTTL(paths); err != nil {
		d.logf("task disposal skipped for %s: %v", d.Repo.FullName(), err)
	} else if err := d.reconcileTaskDisposals(ctx, disposalTTL); err != nil && firstErr == nil {
		firstErr = err
	}
	listedAt := d.now()
	pulls, err := d.GitHub.ListPullRequests(ctx, d.Repo, "open")
	if err != nil {
		return err
	}
	// Right after the listing, before any step that can end this poll early,
	// so a pull request seen open is settled even if it closes before the next
	// poll that gets this far (#3159).
	statusWatched, err := d.watchOpenPullRequestStatuses(ctx, pulls)
	if err != nil && firstErr == nil {
		firstErr = err
	}
	if d.OnOpenPullRequests != nil {
		d.OnOpenPullRequests(len(pulls))
	}
	// A feed failure must not hold up the lifecycle work below for PRs the listing
	// did return: it is recorded, the cursor stays put, and the next poll re-reads
	// the same window.
	commentFeed, err := d.pullRequestCommentFeed(ctx, len(pulls) > 0, listedAt)
	if err != nil {
		d.logf("PR comment feed for %s: %v", d.Repo.FullName(), err)
		if firstErr == nil {
			firstErr = err
		}
	}
	// Threads read and handled while open; see pr_comment_threads. An open PR
	// without a record (new or reopened) and a long thread are read whatever the
	// feed shows. Loaded even with no open PR, so closed PRs' records are dropped
	// below. A load failure leaves the map empty, which reads every open PR, and
	// holds the cursor: closed PRs' records could not be dropped.
	threads, err := d.Store.ListCommentThreads(ctx, d.Repo.FullName())
	if err != nil {
		commentFeed.save = false
		if firstErr == nil {
			firstErr = err
		}
	}
	openBranches := map[string]struct{}{}
	openPullNumbers := map[int64]struct{}{}
	// Fetch the repo's review-job list AT MOST ONCE for this whole poll and share the
	// snapshot across every open PR's review-job consumers, instead of re-running
	// ListJobsByType("review") up to ~2× per PR (#619). Lazy: computed on the first
	// consumer that needs it, never retained beyond this poll.
	reviewMemo := newReviewJobsMemo(d.Store, d.Repo.FullName())
	for _, pull := range pulls {
		// A fork head shares nothing with a local branch but its NAME. Every step
		// below either resolves, stores or advances a local task keyed on that
		// name, so all of them are fenced behind one identity check: routing a
		// fork pull request as a local task lets an outside contributor's PR park
		// or merge local work. Comment handling stays outside the fence, because a
		// maintainer commenting on a fork PR is legitimate and the command paths
		// resolve tasks through the guarded resolver, which refuses a fork head.
		local := d.pullRequestHeadIsLocal(pull)
		if local {
			openBranches[pull.HeadRef] = struct{}{}
		}
		openPullNumbers[pull.Number] = struct{}{}
		// Keyed on repository, number and head only, so a fork's head counts too.
		// Runs before handleReadyToMergeWorkflow so a retried post is visible to
		// the merge gate on the same poll.
		if d.Workflow != nil {
			if err := d.Workflow.RetryReviewLevelStatus(ctx, d.Repo.FullName(), int(pull.Number), pull.HeadSHA); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if local {
			changed, err := d.pullRequestChanged(ctx, pull, reviewMemo)
			if err != nil {
				return err
			}
			d.ensureMergeGateStatus(ctx, pull)
			if changed {
				if err := d.handlePullRequestWorkflow(ctx, pull, reviewMemo); err != nil {
					if firstErr == nil {
						firstErr = err
					}
					changed = false
				} else {
					// The lifecycle already ran for this PR at this head in THIS poll, so
					// reconcileReviewingPullRequest must not re-enter it: reading the
					// poll's pre-dispatch snapshot it would see no review at the current
					// head and derive the same round a second time, whose instructions,
					// and therefore whose deterministic job id, can differ from the ones
					// just enqueued. Recording that one fact is O(1); dropping the whole
					// repo-wide snapshot instead cost a fresh ListJobsByType per changed
					// PR, defeating the once-per-poll memo it was added to preserve.
					reviewMemo.noteLifecycleRun(pull)
					merged, err := d.pullRequestStoredMerged(ctx, pull)
					if err != nil {
						return err
					}
					if merged {
						changed = false
					}
				}
			}
			if changed {
				if err := d.recordPullRequest(ctx, pull); err != nil {
					return err
				}
			}
			// The #2977 carried review-level status is reconciled on every poll,
			// not only when the head changes: an exact-head review request, a
			// later headless objection, a retarget or the repository opting out
			// can each void a published carry while the head stands still. It
			// posts only when the carry's validity changes.
			if d.Workflow != nil {
				if err := d.Workflow.ReconcileCarriedApprovalStatus(ctx, d.Repo.FullName(), int(pull.Number), pull.BaseRef, pull.HeadSHA); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			// Change routing and merge eligibility are independent. A retained stale
			// review can keep routing "changed" after its job is terminal, while a
			// ready task still needs its gate re-evaluated on every poll (#1336).
			task, err := d.lookupReadyPullRequestTask(ctx, pull, reviewMemo)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				if err := d.handleReadyToMergeWorkflow(ctx, pull, task); err != nil && firstErr == nil {
					firstErr = err
				}
				// Again: the gate may just have handed the head to a person, and
				// its last pending reason would stay visible until the next poll
				// (#3233). A head still ready costs two local reads.
				d.ensureMergeGateStatus(ctx, pull)
			}
		}
		long, recorded := threads[pull.Number]
		if commentFeed.activity.shouldReadThread(pull.Number, long, recorded) {
			comments, err := d.GitHub.ListIssueComments(ctx, d.Repo, pull.Number)
			if err != nil {
				return err
			}
			// A long thread is recorded before handling, so a handler error cannot
			// leave it out of the next poll's re-read. A short thread is recorded
			// only after every comment in it was handled: the read may be
			// recovering a command the feed window has already passed.
			readLong := len(comments) >= github.CommentPageSize
			if readLong && !long {
				if err := d.Store.SetCommentThread(ctx, d.Repo.FullName(), pull.Number, true); err != nil {
					return err
				}
			}
			for _, comment := range comments {
				if err := d.handleComment(ctx, pull, comment); err != nil {
					return err
				}
			}
			if !readLong && (long || !recorded) {
				if err := d.Store.SetCommentThread(ctx, d.Repo.FullName(), pull.Number, false); err != nil {
					return err
				}
			}
		}
		if local {
			if err := d.reconcileReviewingPullRequest(ctx, pull, reviewMemo); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	// A closed PR's record is dropped, so reopening it reads the whole thread:
	// comments made while it was closed, or a command a long read missed, may sit
	// behind the feed cursor. A record that could not be dropped holds the cursor,
	// so the feed still shows comments made while the PR was closed.
	for number := range threads {
		if _, open := openPullNumbers[number]; !open {
			if err := d.Store.ForgetCommentThread(ctx, d.Repo.FullName(), number); err != nil {
				commentFeed.save = false
				if firstErr == nil {
					firstErr = err
				}
			}
		}
	}
	// Saved only after every open PR's comments were handled: an early return above
	// leaves the cursor where it was, so the next poll replays the same window and
	// seen_comments skips what already ran.
	if err := commentFeed.commit(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := d.reconcilePROpenTasks(ctx, pulls); err != nil && firstErr == nil {
		firstErr = err
	}
	if d.ReconcileOpenPullRequests != nil {
		if err := d.ReconcileOpenPullRequests(ctx, pulls); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if err := d.reconcileExternallyMergedTasks(ctx, openPullNumbers); err != nil && firstErr == nil {
		firstErr = err
	}
	// Queued legs whose PR closed or merged underneath them (#1673). Placed AFTER
	// the open-PR listing on purpose: that listing is fail-closed (a forge error
	// returns before this point), so the open set is complete-or-absent and never a
	// silently truncated page this sweep could read as "everything closed".
	if err := d.supersedeQueuedJobsForClosedPullRequests(ctx, openPullNumbers); err != nil && firstErr == nil {
		firstErr = err
	}
	// Supersessions whose follow-up work did not finish (#1673). It runs right
	// after the sweep that creates that debt so a failure recorded this poll is
	// retried on the next one, and BEFORE the remaining reconcilers so a
	// coordinator released here is visible to them.
	if err := d.completePendingSupersedeFinalizations(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := d.reconcileTransientlyBlockedMergeGates(ctx, openPullNumbers); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := d.retryClosedReadyToMerge(ctx, openBranches); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := d.reconcileClosedReviewingTasks(ctx, openBranches); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := d.reconcileStaleTasks(ctx, openBranches); err != nil && firstErr == nil {
		firstErr = err
	}
	// After the reconcilers above, so a terminal status the gate posts for a
	// closed pull request lands first and is left as it is (#3159).
	if err := d.settleClosedPullRequestStatuses(ctx, pulls, statusWatched); err != nil && firstErr == nil {
		firstErr = err
	}
	if d.WatchIssues {
		if err := d.PollIssuesOnce(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (d Daemon) reconcileStaleTasks(ctx context.Context, openBranches map[string]struct{}) error {
	paths := config.Paths{ConfigFile: filepath.Join(filepath.Dir(d.Store.DatabasePath()), config.ConfigName)}
	plannedTTL, err := config.LoadPlannedTaskTTL(paths)
	if err != nil {
		d.logf("planned task reconciler skipped for %s: %v", d.Repo.FullName(), err)
	} else if plannedTTL > 0 {
		if err := d.reconcileTaskTTL(ctx, openBranches, taskTTLReconcilePolicy{
			ttl:          plannedTTL,
			states:       []string{string(workflow.TaskPlanned)},
			eventKind:    "task_dismissed_planned_ttl",
			reasonPrefix: "planned PR record auto-dismissed",
			logLabel:     "planned task reconciler",
		}); err != nil {
			return err
		}
	}

	staleTTL, err := config.LoadStaleTaskTTL(paths)
	if err != nil {
		d.logf("stale task reconciler skipped for %s: %v", d.Repo.FullName(), err)
		return nil
	}
	if staleTTL == 0 {
		return nil
	}
	return d.reconcileTaskTTL(ctx, openBranches, taskTTLReconcilePolicy{
		ttl:          staleTTL,
		states:       []string{string(workflow.TaskImplementing)},
		eventKind:    "task_dismissed_auto",
		reasonPrefix: "stale PR record auto-dismissed",
		logLabel:     "stale task reconciler",
	})
}

type taskTTLReconcilePolicy struct {
	ttl          time.Duration
	states       []string
	eventKind    string
	reasonPrefix string
	logLabel     string
}

func (d Daemon) reconcileTaskTTL(ctx context.Context, openBranches map[string]struct{}, policy taskTTLReconcilePolicy) error {
	candidates, err := d.Store.ListStaleTaskCandidates(ctx, d.Repo.FullName(), policy.states,
		d.now().Add(-policy.ttl), staleTaskReconcileScanLimit)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}

	type readyCandidate struct {
		candidate db.StaleTaskCandidate
		task      db.Task
	}
	emptyBranch := []readyCandidate{}
	remoteCandidates := []readyCandidate{}
	branches := []string{}
	for _, candidate := range candidates {
		if len(emptyBranch)+len(remoteCandidates) >= staleTaskReconcileLimit {
			break
		}
		task := db.Task{ID: candidate.ID, RepoFullName: candidate.RepoFullName, State: candidate.State, Branch: candidate.Branch}
		if _, live, err := workflow.FindLiveTaskJob(ctx, d.Store, task); err != nil {
			return err
		} else if live {
			continue
		}
		branch := strings.TrimSpace(candidate.Branch)
		if branch == "" {
			emptyBranch = append(emptyBranch, readyCandidate{candidate: candidate, task: task})
			continue
		}
		if _, open := openBranches[branch]; open {
			continue
		}
		remoteCandidates = append(remoteCandidates, readyCandidate{candidate: candidate, task: task})
		branches = append(branches, branch)
	}

	remotePresent := map[string]struct{}{}
	remoteCertain := true
	if len(branches) > 0 {
		repo, err := d.Store.GetRepo(ctx, d.Repo.FullName())
		if err != nil {
			remoteCertain = false
			d.logf("%s remote check skipped for %s: %v", policy.logLabel, d.Repo.FullName(), err)
		} else {
			checker := d.RemoteBranches
			if checker == nil {
				checker = gitRemoteBranchChecker{}
			}
			remotePresent, err = checker.RemoteBranches(ctx, repo.CheckoutPath, branches)
			if err != nil {
				remoteCertain = false
				d.logf("%s remote check skipped for %s: %v", policy.logLabel, d.Repo.FullName(), err)
			}
		}
	}

	// A failed remote check makes the tick non-authoritative. Avoid even the
	// otherwise-certain empty-branch writes so one poll never partially applies
	// its bounded candidate batch.
	if !remoteCertain {
		return nil
	}
	dismissed := 0
	for _, item := range emptyBranch {
		reason := fmt.Sprintf("%s: empty branch; ttl=%s; updated_at=%s", policy.reasonPrefix, policy.ttl, item.candidate.UpdatedAt)
		changed, _, err := d.Store.TransitionTaskStateWithEventIfNoActiveJob(ctx, item.task.ID,
			policy.states, string(workflow.TaskDismissed), policy.eventKind, reason)
		if err != nil {
			if errors.Is(err, db.ErrTaskHasActiveJob) {
				continue
			}
			return err
		}
		if changed {
			dismissed++
		}
	}
	for _, item := range remoteCandidates {
		branch := strings.TrimSpace(item.candidate.Branch)
		if _, present := remotePresent[branch]; present {
			continue
		}
		reason := fmt.Sprintf("%s: remote ref refs/heads/%s absent; ttl=%s; updated_at=%s", policy.reasonPrefix, branch, policy.ttl, item.candidate.UpdatedAt)
		changed, _, err := d.Store.TransitionTaskStateWithEventIfNoActiveJob(ctx, item.task.ID,
			policy.states, string(workflow.TaskDismissed), policy.eventKind, reason)
		if err != nil {
			if errors.Is(err, db.ErrTaskHasActiveJob) {
				continue
			}
			return err
		}
		if changed {
			dismissed++
		}
	}
	d.logf("%s for %s: candidates=%d checked=%d dismissed=%d",
		policy.logLabel, d.Repo.FullName(), len(candidates), len(emptyBranch)+len(remoteCandidates), dismissed)
	return nil
}

func (d Daemon) logf(format string, args ...any) {
	if d.Logf != nil {
		d.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// pullRequestHeadIsLocal reports whether a pull request's head branch lives in
// the watched repository. HeadRef text can collide with a local branch name
// without being that branch, so every consumer that resolves a task, stores a
// mirror row, or writes a status from HeadRef must reject a fork head through
// this one predicate. An empty HeadRepoFullName fails closed: GitHub returns
// head.repo: null when a fork repository has been deleted (#1729). The
// comparison is case-INSENSITIVE because GitHub repo names are, and rejecting a
// legitimate same-repo pull request over letter case would silently disable
// routing for ordinary work.
func (d Daemon) pullRequestHeadIsLocal(pull github.PullRequest) bool {
	headRepo := strings.TrimSpace(pull.HeadRepoFullName)
	return headRepo != "" && strings.EqualFold(headRepo, d.Repo.FullName())
}

// reconcilePROpenTasks promotes implementing/blocked tasks whose branch carries
// an open same-repo pull request back to pr_open (#920). It is a catch-up for
// missed or mis-sequenced PR-open events: without it a wedged task hides its PR
// from every "needs you" surface, which filters on pr_open. The promotion mirrors
// what HandlePullRequestOpened would have recorded and cannot trigger a merge —
// the merge gate acts only on ready_to_merge tasks. Fork heads are skipped:
// HeadRef text can collide with a local branch name without being that branch.
func (d Daemon) reconcilePROpenTasks(ctx context.Context, pulls []github.PullRequest) error {
	if len(pulls) == 0 {
		return nil
	}
	tasks, err := d.Store.ListTasksByRepo(ctx, d.Repo.FullName())
	if err != nil {
		return err
	}
	byBranch := map[string][]db.Task{}
	for _, task := range tasks {
		if task.State != string(workflow.TaskImplementing) && task.State != string(workflow.TaskBlocked) {
			continue
		}
		branch := strings.TrimSpace(task.Branch)
		if branch == "" {
			continue
		}
		byBranch[branch] = append(byBranch[branch], task)
	}
	var firstErr error
	for _, pull := range pulls {
		if !d.pullRequestHeadIsLocal(pull) {
			continue
		}
		// #2374: a task the merge gate blocked TRANSIENTLY on this PR (dirty
		// worktree, stale branch, ...) is not wedged; it waits for
		// reconcileTransientlyBlockedMergeGates to return it to ready_to_merge.
		// Promoting it to pr_open here would strand an approved task: neither
		// that retry (blocked only) nor `/gitmoot merge` (ready_to_merge /
		// awaiting_human_merge only) acts on pr_open. Only a task the retry
		// would release is held: the gate's block must be transient AND own the
		// task's current block (mergeGateOwnsCurrentBlock). A task blocked by
		// another blocker, a quality block, or a missing gate row promotes
		// exactly as before. A lookup error holds the task for this tick only.
		tasks := byBranch[strings.TrimSpace(pull.HeadRef)]
		var transientGate *db.MergeGate
		if len(tasks) > 0 {
			gate, transient, gateErr := d.transientMergeGate(ctx, pull.Number)
			switch {
			case gateErr != nil:
				if firstErr == nil {
					firstErr = gateErr
				}
				transientGate = &db.MergeGate{}
			case transient:
				transientGate = &gate
			}
		}
		for _, task := range tasks {
			if transientGate != nil && task.State == string(workflow.TaskBlocked) {
				held := true
				if transientGate.State != "" {
					attributed, unattributed, _, attrErr := d.mergeGateOwnsCurrentBlock(ctx, task.ID, transientGate.Reason)
					if attrErr != nil {
						if firstErr == nil {
							firstErr = attrErr
						}
					} else {
						held = attributed || unattributed
					}
				}
				if held {
					continue
				}
			}
			changed, _, err := d.Store.TransitionTaskStateWithEvent(ctx, task.ID,
				[]string{string(workflow.TaskImplementing), string(workflow.TaskBlocked)},
				string(workflow.TaskPullRequestOpen), "task_pr_open_auto",
				fmt.Sprintf("open PR #%d found for branch %s", pull.Number, pull.HeadRef))
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if changed {
				d.logf("task %s promoted %s -> pr_open: open PR #%d on %s", task.ID, task.State, pull.Number, pull.HeadRef)
			}
		}
		// This is deliberately attempted on every open-PR observation, including
		// the replay after task promotion. The structured receipt makes it
		// at-most-once and lets a transient journal failure heal next tick.
		if _, err := workflow.RecordPullRequestWorkflowTransition(ctx, d.Store, workflow.PullRequestEvent{
			Repo:        d.Repo.FullName(),
			Branch:      pull.HeadRef,
			PullRequest: int(pull.Number),
		}, workflow.PullRequestJournalOpened); err != nil {
			d.logf("workflow journal PR-open breadcrumb failed for %s#%d: %v", d.Repo.FullName(), pull.Number, err)
		}
	}
	return firstErr
}

// reconcileTransientlyBlockedMergeGates gives a TRANSIENTLY blocked task an exit
// (#1562). The merge gate already separates an operational/branch-staleness/infra
// condition from an authoritative quality rejection, but that classification used
// to live only on the returned decision, so nothing outside the blocking call
// stack could act on it: daemon.lookupReadyPullRequestTask admits ready_to_merge
// only and engine_pr_lifecycle's non-merged close branch omits blocked, so a
// transiently blocked task had no exit at all. Measured on review-pr-1699-3f3a1026, whose
// dirty-worktree block outlived the dirt by 95 minutes and cleared only when a
// human merged the PR by hand.
//
// Release requires BOTH halves. The persisted class is the SELECTION filter — the
// gate's own statement that this condition is self-clearing — and returning the
// row to ready_to_merge is what restores it to the population that is
// re-evaluated, which is the same remedy the engine already applies to a deferred
// decision for the identical wedge ("a state that poll does not re-evaluate",
// engine_routing_merge.go). The gate is NOT re-run here: it runs on the
// ready_to_merge path, so a condition that has not actually cleared blocks again
// and the row simply returns here next tick. A quality-classed row is never
// selected, so an authoritative rejection stays blocked by construction rather
// than by a re-evaluation happening to agree.
//
// PR-number resolution mirrors reconcileExternallyMergedTasks exactly, because
// the wedged population is precisely the branchless local review task: a
// pull.HeadRef lookup cannot find it, which is why the branch-keyed poll predicate
// is the wrong seam for this exit.
const transientMergeGateRetryInterval = time.Minute

// transientMergeGate returns this repo's merge gate for the PR and whether it
// currently holds a TRANSIENT block (#2374): the same test
// reconcileTransientlyBlockedMergeGates uses to select a row for re-evaluation.
// No gate row is not a block.
func (d Daemon) transientMergeGate(ctx context.Context, number int64) (db.MergeGate, bool, error) {
	gate, err := d.Store.GetMergeGate(ctx, d.Repo.FullName(), number)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return db.MergeGate{}, false, nil
		}
		return db.MergeGate{}, false, err
	}
	return gate, gate.State == "blocked" && gate.BlockClass == int(workflow.MergeBlockTransient), nil
}

func (d Daemon) reconcileTransientlyBlockedMergeGates(ctx context.Context, openPullNumbers map[int64]struct{}) error {
	tasks, err := d.Store.ListTasksByRepo(ctx, d.Repo.FullName())
	if err != nil {
		return err
	}
	var firstErr error
	for _, task := range tasks {
		if task.State != string(workflow.TaskBlocked) {
			continue
		}
		branch := strings.TrimSpace(task.Branch)
		var number int64
		if branch == "" {
			var ok bool
			number, ok = workflow.ReviewRecordPRNumber(task.ID)
			if !ok {
				continue
			}
		} else {
			stored, storedErr := d.Store.GetPullRequestByRepoBranch(ctx, d.Repo.FullName(), branch)
			if storedErr != nil {
				if errors.Is(storedErr, sql.ErrNoRows) {
					continue
				}
				return storedErr
			}
			number = stored.Number
		}
		if number <= 0 {
			continue
		}
		// Only a still-open PR can clear a transient condition. A closed or merged
		// PR belongs to the external-merge and closed-reviewing reconcilers.
		if _, open := openPullNumbers[number]; !open {
			continue
		}
		gate, gateErr := d.Store.GetMergeGate(ctx, d.Repo.FullName(), number)
		if gateErr != nil {
			if errors.Is(gateErr, sql.ErrNoRows) {
				continue
			}
			return gateErr
		}
		if gate.State != "blocked" || gate.BlockClass != int(workflow.MergeBlockTransient) {
			continue
		}
		// The latest blocking event owns the current state. Retry its unchanged
		// transient condition indefinitely, but no more than once per interval.
		// The release transition preserves tasks.updated_at, so retries cannot
		// disguise the original blocked age.
		attributed, unattributed, lastRetryAt, attrErr := d.mergeGateOwnsCurrentBlock(ctx, task.ID, gate.Reason)
		if attrErr != nil {
			if firstErr == nil {
				firstErr = attrErr
			}
			continue
		}
		if !attributed && !unattributed {
			continue
		}
		now := d.now()
		if !lastRetryAt.IsZero() && now.Before(lastRetryAt.Add(transientMergeGateRetryInterval)) {
			continue
		}
		changed, _, transitionErr := d.Store.TransitionTaskStateWithEventPreserveAgeAt(ctx, task.ID,
			[]string{string(workflow.TaskBlocked)},
			string(workflow.TaskReadyToMerge), "merge_gate_transient_retry",
			fmt.Sprintf("re-evaluating transient merge-gate block on open PR #%d: %s", number, gate.Reason), now)
		if transitionErr != nil {
			if firstErr == nil {
				firstErr = transitionErr
			}
			continue
		}
		if changed {
			d.logf("task %s released blocked -> ready_to_merge: transient merge-gate block on open PR #%d (%s)", task.ID, number, gate.Reason)
		}
	}
	return firstErr
}

// mergeGateOwnsCurrentBlock reports whether the merge gate owns the task's
// current block, whether the task predates block attribution, and the most
// recent retry in the unchanged condition episode. Another blocker supersedes
// the merge gate; a changed reason permits an immediate retry.
func (d Daemon) mergeGateOwnsCurrentBlock(ctx context.Context, taskID string, currentGateReason string) (attributed bool, unattributed bool, lastRetryAt time.Time, err error) {
	events, err := d.Store.ListTaskEvents(ctx, taskID)
	if err != nil {
		return false, false, time.Time{}, err
	}
	currentOwner := -1
	for i := len(events) - 1; i >= 0; i-- {
		if taskEventIsBlocking(events[i]) {
			currentOwner = i
			break
		}
	}
	if currentOwner < 0 {
		for _, event := range events {
			if event.Kind != "merge_gate_transient_retry" {
				continue
			}
			parsed, parseErr := parseTaskStoreTime(event.CreatedAt)
			if parseErr != nil {
				return false, false, time.Time{}, fmt.Errorf("parse transient retry time for task %s: %w", taskID, parseErr)
			}
			if parsed.After(lastRetryAt) {
				lastRetryAt = parsed
			}
		}
		return false, true, lastRetryAt, nil
	}
	if events[currentOwner].Kind != "merge_gate_blocked" {
		return false, false, time.Time{}, nil
	}
	if strings.TrimSpace(events[currentOwner].Reason) != strings.TrimSpace(currentGateReason) {
		return true, false, time.Time{}, nil
	}

	episodeActive := false
	episodeReason := ""
	for _, event := range events {
		if taskEventIsBlocking(event) {
			if event.Kind != "merge_gate_blocked" {
				episodeActive = false
				episodeReason = ""
				lastRetryAt = time.Time{}
				continue
			}
			if !episodeActive || event.Reason != episodeReason {
				episodeActive = true
				episodeReason = event.Reason
				lastRetryAt = time.Time{}
			}
			continue
		}
		if event.Kind != "merge_gate_transient_retry" || !episodeActive {
			continue
		}
		parsed, parseErr := parseTaskStoreTime(event.CreatedAt)
		if parseErr != nil {
			return false, false, time.Time{}, fmt.Errorf("parse transient retry time for task %s: %w", taskID, parseErr)
		}
		if parsed.After(lastRetryAt) {
			lastRetryAt = parsed
		}
	}
	return true, false, lastRetryAt, nil
}

func taskEventIsBlocking(event db.TaskEvent) bool {
	if event.ToState == string(workflow.TaskBlocked) {
		return true
	}
	switch event.Kind {
	case "merge_gate_blocked", "review_auto_fix_blocked", workflow.TaskEventPullRequestClosedUnmerged,
		"delegation_vote_unmet", "delegation_quorum_unmet", "delegation_child_failed",
		"block_parent", "quorum_unmet":
		return true
	default:
		return false
	}
}

// reconcileExternallyMergedTasks advances PR lifecycle tasks, plus blocked
// tasks, whose PR was merged outside Gitmoot. It uses targeted single-PR reads
// rather than a closed list, so old wedged tasks are not hidden by GitHub
// pagination. Empty-branch local review tasks are keyed by their durable
// review-pr-<number>-<hash> id. A closed-unmerged response resolves only what
// no other pass reaches: a branchless ready task's retained merge claim, and a
// review record that is blocked, branchless, or pinned by its id to exactly
// this PR, which is retired (#2668, #2787). Branch-bearing implementation tasks
// keep the reviewing/ready-to-merge paths' semantics.
func (d Daemon) reconcileExternallyMergedTasks(ctx context.Context, openPullNumbers map[int64]struct{}) error {
	if d.Workflow == nil {
		return nil
	}
	tasks, err := d.Store.ListTasksByRepo(ctx, d.Repo.FullName())
	if err != nil {
		return err
	}
	type candidateGroup struct {
		number int64
		tasks  []db.Task
	}
	groups := make([]candidateGroup, 0)
	groupByNumber := make(map[int64]int)
	for _, task := range tasks {
		if !externalMergeCandidateState(task.State) {
			continue
		}
		branch := strings.TrimSpace(task.Branch)
		// A review record's id pins the pull request it reviews, and that pin
		// wins over the branch: the branch's stored mirror is the highest-numbered
		// PR on it, which can be a different PR than the one reviewed. Reading
		// the branch first let a closed sibling retire the record of a PR that
		// was still open (#2787). The branch guard after the lookup still refuses
		// a PR whose head is not this task's branch.
		number, pinned := workflow.ReviewRecordPRNumber(task.ID)
		if !pinned {
			if branch == "" {
				continue
			}
			stored, err := d.Store.GetPullRequestByRepoBranch(ctx, d.Repo.FullName(), branch)
			switch {
			case err == nil:
				number = stored.Number
			case errors.Is(err, sql.ErrNoRows):
				continue
			default:
				return err
			}
		}
		if number <= 0 {
			continue
		}
		if _, open := openPullNumbers[number]; open {
			continue
		}
		if index, ok := groupByNumber[number]; ok {
			groups[index].tasks = append(groups[index].tasks, task)
			continue
		}
		groupByNumber[number] = len(groups)
		groups = append(groups, candidateGroup{number: number, tasks: []db.Task{task}})
	}

	var firstErr error
	if len(groups) > externalMergeReconcileLookupLimit {
		// Rotate the capped window per poll (#2493): always taking the first
		// N by task id left every later candidate unread forever once a repo
		// held more than N stale tasks. The start is a cursor persisted per
		// repo and advanced by N each poll, so every candidate is read within
		// ceil(G/N) polls whatever the poll cadence (a clock-derived start
		// skipped candidates at multi-minute cadences). A cursor that cannot
		// be read starts at 0; one that cannot be saved is logged.
		cursor, cursorErr := d.Store.ExternalMergeReconcileCursor(ctx, d.Repo.FullName())
		if cursorErr != nil {
			d.logf("external merge reconcile cursor read failed for %s: %v", d.Repo.FullName(), cursorErr)
			cursor = 0
		}
		if cursor < 0 {
			cursor = 0
		}
		start := int(cursor % int64(len(groups)))
		next := int64((start + externalMergeReconcileLookupLimit) % len(groups))
		if err := d.Store.SetExternalMergeReconcileCursor(ctx, d.Repo.FullName(), next); err != nil {
			d.logf("external merge reconcile cursor write failed for %s: %v", d.Repo.FullName(), err)
		}
		window := make([]candidateGroup, 0, externalMergeReconcileLookupLimit)
		for i := 0; i < externalMergeReconcileLookupLimit; i++ {
			window = append(window, groups[(start+i)%len(groups)])
		}
		groups = window
	}
	for _, group := range groups {
		pull, err := d.GitHub.GetPullRequest(ctx, d.Repo, group.number)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		// A fork pull request can carry the same HeadRef as a local task's branch,
		// and a MERGED fork PR must never advance that task. The stored mirror row
		// is keyed on branch text alone, so identity is re-checked here against
		// the freshly fetched pull request.
		if !d.pullRequestHeadIsLocal(pull) {
			continue
		}
		// A number taken from a review task's id (no stored row, #2493) is only
		// trusted when the fetched PR's head is that task's branch. Branchless
		// tasks and tasks found through the stored row keep their old meaning.
		matched := group.tasks[:0:0]
		for _, task := range group.tasks {
			branch := strings.TrimSpace(task.Branch)
			if branch == "" || strings.EqualFold(branch, strings.TrimSpace(pull.HeadRef)) {
				matched = append(matched, task)
			}
		}
		if len(matched) == 0 {
			continue
		}
		group.tasks = matched
		if !pullRequestListedAsMerged(pull) {
			// The PR left the open set without merging. Closed branch-bearing
			// lifecycle implementation tasks remain owned by their dedicated
			// reconciliation passes. A branchless ready task has no path through
			// those branch indexes, so resolve its retained merge claim here
			// before applying the terminal non-merge transition. A review record
			// that is blocked or branchless is handed to the close handler here,
			// which retires it once no job is live (#2668); a later poll retires
			// one whose job was still live. So is a branch-bearing review record
			// whose id pins exactly this PR: the closed-list passes reach only
			// tasks with a stored PR row, so without this arm it was re-read
			// every poll (#2787). When that record is ready_to_merge it takes the
			// claim-aware #2687 settlement, as the closed ready-to-merge retry
			// would if a mirror row existed.
			if strings.EqualFold(strings.TrimSpace(pull.State), "closed") {
				if _, err := workflow.RecordPullRequestWorkflowTransition(ctx, d.Store, workflow.PullRequestEvent{
					Repo:        d.Repo.FullName(),
					Branch:      strings.TrimSpace(pull.HeadRef),
					PullRequest: int(group.number),
				}, workflow.PullRequestJournalClosed); err != nil {
					d.logf("workflow journal PR-closed breadcrumb failed for %s#%d: %v", d.Repo.FullName(), group.number, err)
				}
				for _, task := range group.tasks {
					branchless := strings.TrimSpace(task.Branch) == ""
					pinnedNumber, pinned := workflow.ReviewRecordPRNumber(task.ID)
					exactReview := pinned && pinnedNumber == group.number
					if exactReview && !branchless && task.State == string(workflow.TaskReadyToMerge) {
						if settleErr := d.settleClosedUnmergedReadyToMerge(ctx, pull, task); settleErr != nil && firstErr == nil {
							firstErr = settleErr
						}
						continue
					}
					retainedClaim := task.State == string(workflow.TaskReadyToMerge) && branchless
					closedReview := workflow.IsReviewRecordTask(task) &&
						(task.State == string(workflow.TaskBlocked) ||
							((branchless || exactReview) && task.State != string(workflow.TaskReadyToMerge)))
					if !retainedClaim && !closedReview {
						continue
					}
					event, eventErr := d.reconciledPullRequestEvent(ctx, pull, task, group.number)
					if eventErr != nil {
						if firstErr == nil {
							firstErr = eventErr
						}
						continue
					}
					if retainedClaim {
						if _, _, recoverErr := d.Store.RecoverClaimedTaskState(ctx, task.ID,
							string(workflow.TaskBlocked), workflow.TaskEventPullRequestClosedUnmerged,
							fmt.Sprintf("pull request #%d closed without merging while holding a retained merge claim", group.number)); recoverErr != nil {
							if firstErr == nil {
								firstErr = recoverErr
							}
							continue
						}
					}
					if closeErr := d.Workflow.HandleReviewPullRequestClosed(ctx, event, false); closeErr != nil && firstErr == nil {
						firstErr = closeErr
					}
				}
			}
			continue
		}
		canonicalTask, selectErr := d.selectCanonicalMergedTask(ctx, group.tasks)
		if selectErr != nil {
			if firstErr == nil {
				firstErr = selectErr
			}
			continue
		}
		taskIDs := make([]string, 0, len(group.tasks))
		for _, task := range group.tasks {
			taskIDs = append(taskIDs, task.ID)
		}
		reconciliation, reconcileErr := d.Store.BeginPullRequestTerminalReconciliation(ctx, db.PullRequestTerminalReconciliation{
			RepoFullName: d.Repo.FullName(),
			PullRequest:  group.number,
			HeadSHA:      strings.TrimSpace(pull.HeadSHA),
			OwnerTaskID:  canonicalTask.ID,
		}, taskIDs)
		if reconcileErr != nil {
			if firstErr == nil {
				firstErr = reconcileErr
			}
			continue
		}
		if reconciliation.OwnerTaskID != canonicalTask.ID {
			if reconciliation.EffectsCompleted {
				canonicalTask = db.Task{ID: reconciliation.OwnerTaskID}
			} else {
				canonicalTask, reconcileErr = d.Store.GetTask(ctx, reconciliation.OwnerTaskID)
				if reconcileErr != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("load canonical terminal-effects owner %s: %w", reconciliation.OwnerTaskID, reconcileErr)
					}
					continue
				}
			}
		}
		if !reconciliation.EffectsCompleted {
			event, eventErr := d.reconciledPullRequestEvent(ctx, pull, canonicalTask, group.number)
			if eventErr != nil {
				if firstErr == nil {
					firstErr = eventErr
				}
				continue
			}
			if canonicalTask.State == string(workflow.TaskReadyToMerge) && d.Workflow.MergeGate != nil {
				// Exactly one ready identity owns the per-PR boundary: atomic claim
				// recovery, merge-gate finalization, branch/worktree cleanup,
				// harvesting and detached signals, and continuation.
				if readyErr := d.handleReadyToMergeWorkflow(ctx, pull, canonicalTask); readyErr != nil {
					if firstErr == nil {
						firstErr = readyErr
					}
					continue
				}
				canonicalTask, reconcileErr = d.Store.GetTask(ctx, canonicalTask.ID)
				if reconcileErr != nil {
					if firstErr == nil {
						firstErr = reconcileErr
					}
					continue
				}
				if canonicalTask.State != string(workflow.TaskMerged) {
					// The wrapper's authoritative re-read did not confirm the
					// daemon's merged hint. Retain owner/debt and retry; never
					// apply terminal effects or settle another identity.
					continue
				}
			} else if canonicalTask.State == string(workflow.TaskReadyToMerge) && strings.TrimSpace(canonicalTask.Branch) == "" {
				// Defensive fallback for a gate removed between polls. There is no
				// configured canonical continuation to run, but the retained claim
				// must still resolve into the authoritative merged state.
				if _, _, recoverErr := d.Store.RecoverClaimedTaskState(ctx, canonicalTask.ID,
					string(workflow.TaskMerged), "pull_request_merged",
					fmt.Sprintf("recovered merged pull request #%d from retained branchless PR-state claim", group.number)); recoverErr != nil {
					if firstErr == nil {
						firstErr = recoverErr
					}
					continue
				}
			} else if canonicalTask.State != string(workflow.TaskReadyToMerge) {
				// An external merge can become uncertain while the canonical task
				// is still reviewing. The fresh forge result is authoritative, so
				// release only that retained claim before the ordinary merged
				// transition. HandleReviewPullRequestClosed must own the transition:
				// it also releases the branch lock and removes the task worktree.
				_, currentState, releaseErr := d.Store.ReleaseRetainedTaskStateClaim(ctx,
					canonicalTask.ID, canonicalTask.State, db.TaskStateClaimKindExternalMergeUncertain)
				if releaseErr != nil {
					if firstErr == nil {
						firstErr = releaseErr
					}
					continue
				}
				if currentState != canonicalTask.State {
					// A concurrent transition won the expected-state check. Re-read
					// the task on the next poll instead of applying this stale branch.
					continue
				}
			}
			if closeErr := d.Workflow.HandleReviewPullRequestClosed(ctx, event, true); closeErr != nil {
				if firstErr == nil {
					firstErr = closeErr
				}
				continue
			}
			if completeErr := d.Store.CompletePullRequestTerminalEffects(ctx, reconciliation); completeErr != nil {
				if firstErr == nil {
					firstErr = completeErr
				}
				continue
			}
			reconciliation.EffectsCompleted = true
			if d.AfterCanonicalTerminalEffects != nil {
				if interruptErr := d.AfterCanonicalTerminalEffects(ctx, reconciliation); interruptErr != nil {
					if firstErr == nil {
						firstErr = interruptErr
					}
					continue
				}
			}
		}
		if repairErr := d.settleReopenedMergedReviewRecord(ctx, reconciliation, group.number); repairErr != nil {
			if firstErr == nil {
				firstErr = repairErr
			}
			continue
		}
		settlements, settlementErr := d.Store.ListPullRequestTerminalSettlements(ctx, reconciliation)
		if settlementErr != nil {
			if firstErr == nil {
				firstErr = settlementErr
			}
			continue
		}
		for _, taskID := range settlements {
			task, taskErr := d.Store.GetTask(ctx, taskID)
			if errors.Is(taskErr, sql.ErrNoRows) {
				taskErr = d.Store.ResolvePullRequestTerminalSettlement(ctx, reconciliation, taskID)
			}
			if taskErr != nil {
				if firstErr == nil {
					firstErr = taskErr
				}
				continue
			}
			if task.ID == "" {
				continue
			}
			if taskErr := d.reconcileAdditionalMergedTask(ctx, task, reconciliation.OwnerTaskID, group.number); taskErr != nil {
				if firstErr == nil {
					firstErr = taskErr
				}
				continue
			}
			if resolveErr := d.Store.ResolvePullRequestTerminalSettlement(ctx, reconciliation, task.ID); resolveErr != nil && firstErr == nil {
				firstErr = resolveErr
			}
		}
	}
	return firstErr
}

// selectCanonicalMergedTask chooses one identity to own per-PR terminal effects.
// A ready task with a durable merge claim wins, followed by a branch-owning
// ready task, then another ready task. Groups without a ready identity preserve
// the branch-owning lifecycle task as the canonical cleanup owner.
func (d Daemon) selectCanonicalMergedTask(ctx context.Context, tasks []db.Task) (db.Task, error) {
	claimedReady := -1
	branchReady := -1
	anyReady := -1
	branchFallback := -1
	anyFallback := -1
	for index := range tasks {
		task := tasks[index]
		if anyFallback < 0 || task.ID < tasks[anyFallback].ID {
			anyFallback = index
		}
		if strings.TrimSpace(task.Branch) != "" &&
			(branchFallback < 0 || task.ID < tasks[branchFallback].ID) {
			branchFallback = index
		}
		if task.State != string(workflow.TaskReadyToMerge) {
			continue
		}
		if anyReady < 0 || task.ID < tasks[anyReady].ID {
			anyReady = index
		}
		if strings.TrimSpace(task.Branch) != "" &&
			(branchReady < 0 || task.ID < tasks[branchReady].ID) {
			branchReady = index
		}
		claimed, err := d.Store.HasTaskStateClaim(ctx, task.ID)
		if err != nil {
			return db.Task{}, fmt.Errorf("inspect merge claim for task %s: %w", task.ID, err)
		}
		if claimed && (claimedReady < 0 || task.ID < tasks[claimedReady].ID) {
			claimedReady = index
		}
	}
	for _, index := range []int{claimedReady, branchReady, anyReady, branchFallback, anyFallback} {
		if index >= 0 {
			return tasks[index], nil
		}
	}
	return db.Task{}, errors.New("select canonical merged task from empty PR group")
}

// reconcileAdditionalMergedTask advances an additional local identity without
// replaying per-PR cleanup, harvesting, detached legs, or continuation.
func (d Daemon) reconcileAdditionalMergedTask(ctx context.Context, task db.Task, canonicalTaskID string, number int64) error {
	reason := fmt.Sprintf("reconciled merged pull request #%d; canonical terminal effects owned by PR record %s", number, canonicalTaskID)
	changed, current, err := d.Store.RecoverClaimedTaskState(ctx, task.ID,
		string(workflow.TaskMerged), "pull_request_merged", reason)
	if err != nil {
		return err
	}
	if changed || current == string(workflow.TaskMerged) {
		return nil
	}
	changed, current, err = d.Store.TransitionTaskStateWithEvent(ctx, task.ID, []string{
		string(workflow.TaskPullRequestOpen),
		string(workflow.TaskReviewing),
		string(workflow.TaskChangesRequested),
		string(workflow.TaskReadyToMerge),
		string(workflow.TaskAwaitingHumanMerge),
		string(workflow.TaskBlocked),
	}, string(workflow.TaskMerged), "pull_request_merged", reason)
	if err != nil {
		return err
	}
	if !changed && current != string(workflow.TaskMerged) {
		return fmt.Errorf("%w: additional task %s reached %q while reconciling merged PR #%d",
			db.ErrTaskStateConflict, task.ID, current, number)
	}
	return nil
}

// settleReopenedMergedReviewRecord restores merged to a review record that owns
// a completed terminal reconciliation but is open again. Before #2787 a review
// that finished after the merge could write its verdict over the merged row; a
// completed reconciliation never re-ran the transition, so the PR was re-read
// from GitHub on every poll and the record stayed open for good. The write guard
// now refuses that regression; this settles rows it left behind.
//
// It is a state CAS on the exact owner and nothing else: the terminal effects
// (worktree cleanup, PR mirror, journal) already ran once and are not replayed.
// ready_to_merge is excluded on the write itself, so a record the merge gate
// holds stays with the ready-to-merge paths and their claims.
func (d Daemon) settleReopenedMergedReviewRecord(ctx context.Context, reconciliation db.PullRequestTerminalReconciliation, number int64) error {
	if !reconciliation.EffectsCompleted {
		return nil
	}
	if pinned, ok := workflow.ReviewRecordPRNumber(reconciliation.OwnerTaskID); !ok || pinned != number {
		return nil
	}
	from := make([]string, 0, len(workflow.ReviewRecordOpenStates()))
	for _, state := range workflow.ReviewRecordOpenStates() {
		if state != workflow.TaskReadyToMerge {
			from = append(from, string(state))
		}
	}
	_, _, _, err := d.Store.TransitionTaskStateWithEventObserved(ctx, reconciliation.OwnerTaskID, from,
		string(workflow.TaskMerged), workflow.TaskEventReviewRecordMergedRestored,
		fmt.Sprintf("pull request #%d already merged and its terminal effects completed; restored merged over a later open-state write", number))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (d Daemon) reconciledPullRequestEvent(ctx context.Context, pull github.PullRequest, task db.Task, number int64) (workflow.PullRequestEvent, error) {
	branch := strings.TrimSpace(pull.HeadRef)
	if branch == "" {
		branch = strings.TrimSpace(task.Branch)
	}
	if branch == "" {
		return workflow.PullRequestEvent{}, fmt.Errorf("reconcile terminal PR #%d: head branch is empty", number)
	}
	leadAgent := "github"
	return workflow.PullRequestEvent{
		Repo:        d.Repo.FullName(),
		Branch:      branch,
		PullRequest: int(number),
		HeadSHA:     pull.HeadSHA,
		GoalID:      task.GoalID,
		TaskID:      task.ID,
		TaskTitle:   task.Title,
		LeadAgent:   leadAgent,
		Sender:      "github",
	}, nil
}

func externalMergeCandidateState(state string) bool {
	switch workflow.TaskState(strings.TrimSpace(state)) {
	case workflow.TaskPullRequestOpen, workflow.TaskReviewing, workflow.TaskChangesRequested, workflow.TaskReadyToMerge, workflow.TaskAwaitingHumanMerge, workflow.TaskBlocked:
		return true
	default:
		return false
	}
}

// PollIssuesOnce is the opt-in issue-comment workflow (#389, bounded by #566). It
// lists open non-PR issues (PRs are filtered out by github.ListIssues so the
// PR-watcher is not duplicated) and routes `@<agent> ask …` comments to jobs via
// the shared comment->job->reply core, reusing the seen_comments dedup, the
// authorize-commenter gate, and PostIssueComment exactly like the PR path; an
// `ask` needs no branch/HeadSHA, so those are left empty.
//
// #566 collapses the former O(open-issues) per-issue ListIssueComments fan-out
// (one full paginated gh call per open issue every tick) into ONE repo-wide
// ListRepoIssueComments(repo, since) call per tick: it fetches only comments
// updated since the persisted cursor, groups them back by issue number, and feeds
// each open non-PR issue's comments through the UNCHANGED handleIssueComment path.
// The repo-wide endpoint also returns PR conversation comments; those are owned by
// PollOnce, which reads the same feed under its own cursor (#2791), and are
// skipped here (their number is not in the open non-PR issue set). NEW-issue
// enumeration still uses ListIssues, so nothing that depends on issue listing
// changes — only the comment pagination is collapsed.
//
// FIRST-POLL SEMANTICS (intentional #566 difference): with no persisted cursor the
// `since` window is seeded from `now` (minus the skew overlap), so a fresh watcher
// does NOT backfill the entire repo's comment history. The prior code paginated
// every open issue's full comment thread on the first tick (acting only on unseen
// comments); the new code instead ignores comments older than daemon start. In
// steady state both behave identically because every processed comment is recorded
// in seen_comments and the cursor advances monotonically.
func (d Daemon) PollIssuesOnce(ctx context.Context) error {
	if err := d.validate(); err != nil {
		return err
	}
	issues, err := d.GitHub.ListIssues(ctx, d.Repo, "open")
	if err != nil {
		return err
	}
	// Index open non-PR issues by number so repo-wide comments can be routed back
	// to their issue (handleIssueComment needs the issue's title). PR comments and
	// comments on issues not in this set are skipped.
	openIssues := make(map[int64]github.Issue, len(issues))
	for _, issue := range issues {
		if issue.IsPullRequest {
			continue
		}
		openIssues[issue.Number] = issue
	}

	// Resolve the `since` bound. base is the prior cursor, or `now` on the first
	// ever poll (bounded initial fetch — no history backfill). since re-fetches a
	// small overlap window for clock skew; seen_comments dedups the replay.
	base, hasCursor, err := d.Store.GetIssueCommentPollCursor(ctx, d.Repo.FullName())
	if err != nil {
		return err
	}
	if !hasCursor {
		base = d.now()
	}
	since := base.Add(-issueCommentPollOverlap)

	comments, err := d.GitHub.ListRepoIssueComments(ctx, d.Repo, since)
	if err != nil {
		return err
	}

	var firstErr error
	newCursor := base // monotonic: never regress below the prior cursor / seed
	for _, comment := range comments {
		if t, ok := parseCommentUpdatedAt(comment.UpdatedAt); ok && t.After(newCursor) {
			newCursor = t
		}
		issue, ok := openIssues[comment.IssueNumber]
		if !ok {
			// PR comment (owned by the PR loop) or a comment on a closed/unknown
			// issue: not routed here.
			continue
		}
		if err := d.handleIssueComment(ctx, issue, comment); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	// Persist the advanced cursor so the next tick's `since` moves forward. Done
	// even on an error above so a single bad comment never re-scans the backlog.
	if err := d.Store.UpsertIssueCommentPollCursor(ctx, d.Repo.FullName(), newCursor); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// parseCommentUpdatedAt parses a GitHub comment updated_at (RFC3339) timestamp.
// It returns ok=false for an empty/unparseable value so the cursor simply does
// not advance on that comment rather than regressing.
func parseCommentUpdatedAt(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// now returns the daemon's clock, defaulting to time.Now when unset.
func (d Daemon) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// PollRecoveryCommandsOnce handles only job-recovery commands (cancel/retry) on
// open PRs. It selects threads from the repo-wide comment feed under its own
// cursor (#2819) and keeps its own record of the threads it has read while
// open, pr_recovery_comment_threads, so it never moves PollOnce's cursor or
// writes a short record to pr_comment_threads: either would tell PollOnce that
// non-recovery commands this pass ignored were handled.
func (d Daemon) PollRecoveryCommandsOnce(ctx context.Context) error {
	if err := d.validate(); err != nil {
		return err
	}
	listedAt := d.now()
	pulls, err := d.GitHub.ListPullRequests(ctx, d.Repo, "open")
	if err != nil {
		return err
	}
	feed, err := d.recoveryCommentFeed(ctx, len(pulls) > 0, listedAt)
	if err != nil {
		// Only a failed remote feed read falls back: a store error reading or
		// seeding the cursor or consulting seen_comments is returned. So is a rate
		// limit or an ended context, which would fail every thread read too. Any
		// other feed read failure reads every open thread, as this pass did before
		// the feed, and holds the cursor so the next pass reads the same window.
		var readErr commentFeedReadError
		if !errors.As(err, &readErr) || github.IsRateLimit(err) || ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		d.logf("recovery comment feed for %s: %v; reading every open PR's thread", d.Repo.FullName(), err)
		feed.activity = pullRequestCommentActivity{all: true}
		feed.save = false
	}
	// Loaded even with no open PR, so closed PRs' records are dropped below.
	recovered, err := d.Store.ListRecoveryCommentThreads(ctx, d.Repo.FullName())
	if err != nil {
		return err
	}
	// pr_comment_threads is read here only for its long marks.
	var threads map[int64]bool
	if len(pulls) > 0 {
		threads, err = d.Store.ListCommentThreads(ctx, d.Repo.FullName())
		if err != nil {
			return err
		}
	}
	open := make(map[int64]bool, len(pulls))
	for _, pull := range pulls {
		open[pull.Number] = true
		if !feed.activity.shouldReadThread(pull.Number, threads[pull.Number], recovered[pull.Number]) {
			continue
		}
		comments, err := d.GitHub.ListIssueComments(ctx, d.Repo, pull.Number)
		if err != nil {
			return err
		}
		// A thread that has grown to at least one full page is marked long in
		// pr_comment_threads before handling, so both passes re-read it for
		// offset-page deletion shifts. Recovery may promote a thread to long but
		// never writes a short record there: PollOnce reads a long thread every
		// poll, so it still handles the non-recovery commands in it, whereas a
		// short record would tell it they were handled.
		if len(comments) >= github.CommentPageSize && !threads[pull.Number] {
			if err := d.Store.SetCommentThread(ctx, d.Repo.FullName(), pull.Number, true); err != nil {
				return err
			}
		}
		for _, comment := range comments {
			if err := d.handleRecoveryComment(ctx, pull, comment); err != nil {
				return err
			}
		}
		// Recorded only after every comment was handled: the read may be
		// recovering a command the recovery cursor has already passed.
		if !recovered[pull.Number] {
			if err := d.Store.SetRecoveryCommentThread(ctx, d.Repo.FullName(), pull.Number); err != nil {
				return err
			}
		}
	}
	// A closed PR's record is dropped, so reopening it reads the whole thread
	// once: a command posted while it was closed sits behind the recovery cursor.
	// A record that could not be dropped holds the cursor, so the feed still
	// shows comments made while the PR was closed.
	var firstErr error
	for number := range recovered {
		if open[number] {
			continue
		}
		if err := d.Store.ForgetRecoveryCommentThread(ctx, d.Repo.FullName(), number); err != nil {
			feed.save = false
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if err := feed.commit(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (d Daemon) validate() error {
	if d.Store == nil {
		return errors.New("daemon store is required")
	}
	if d.GitHub == nil {
		return errors.New("daemon github client is required")
	}
	if d.Repo.FullName() == "" {
		return errors.New("daemon repo is required")
	}
	return nil
}

// reviewJobLister is the narrow store dependency reviewJobsMemo needs (satisfied by
// *db.Store). It exists purely so a counting fake can pin the once-per-poll fetch
// property in tests; production always threads the real *db.Store.
type reviewJobLister interface {
	ListReviewJobsForPullPoll(ctx context.Context, repo string, pull int64) ([]db.Job, error)
}

// reviewJobsMemo fetches each pull request's review-job list AT MOST ONCE per
// PollOnce and shares that snapshot across the poll's review-job consumers
// (pullRequestWorkflowRouting, supersedeStaleReviewJobs, reconcileReviewingPullRequest).
// Those consumers previously each ran ListJobsByType("review") per open PR — up to
// ~2× per PR — re-decoding every review payload each time (#619). The list is a
// point-in-time snapshot for the duration of ONE poll: the same staleness class as
// the old per-call fetches, which likewise observed only whatever review rows existed
// at their moment of call. Like the per-tick candidate memo it caches SUCCESS only — a
// failed fetch is returned and left unset so a later consumer re-fetches (in practice
// a fetch error aborts the whole poll). Lazy: a poll that reaches no consumer fetches
// nothing. Consumed only on the synchronous poll goroutine, so it needs no locking.
//
// The list is per pull request (#3073) because every consumer matches
// payload.pull_request against the one PR it is handling: a repo-wide list read
// and held the repo's whole review history on every poll (190 MB of payload for
// one repository on the live store), which was the daemon's peak memory.
type reviewJobsMemo struct {
	store     reviewJobLister
	repo      string
	snapshots map[int64]*reviewJobSnapshot
	// lifecycleRuns records the head each PR's workflow lifecycle already ran at in
	// THIS poll. It is not part of the snapshot: it is the one fact that makes the
	// snapshot's staleness harmless, without re-fetching it.
	lifecycleRuns map[int64]string
}

func (m *reviewJobsMemo) get(ctx context.Context, pull int64) (*reviewJobSnapshot, error) {
	if snapshot, ok := m.snapshots[pull]; ok {
		return snapshot, nil
	}
	jobs, err := m.store.ListReviewJobsForPullPoll(ctx, m.repo, pull)
	if err != nil {
		return nil, err
	}
	if m.snapshots == nil {
		m.snapshots = map[int64]*reviewJobSnapshot{}
	}
	snapshot := newReviewJobSnapshot(jobs)
	m.snapshots[pull] = snapshot
	return snapshot, nil
}

// reviewJobSnapshot is one poll's review-job list with each payload decoded at most
// once (#2530). Sharing the list (#619) was not enough: every open PR's consumers
// still re-decoded every review payload, and the list was host-wide, so a poll cost
// open PRs x every review job on the host in JSON decodes. On the live store (10,158
// review jobs, 169 MB of payload) that was 59% of daemon CPU, in
// pullRequestWorkflowRouting alone. The list is now also scoped to the polled repo
// and pull request (see db.ListReviewJobsForPullPoll); every consumer requires
// payload.repo and payload.pull_request to equal them, so no consumer can observe
// the rows that dropped out.
//
// Decoding is lazy per job, so each consumer still reaches exactly the jobs of its
// pull request, and therefore the first malformed payload among them, it reached
// before. A malformed row of ANOTHER pull request no longer fails this PR's poll; a
// row the projection could not parse (empty repo) is still in every list. The cached value is
// the decode of the snapshot's payload text, which is what every consumer decoded
// before too: a job advanced mid-poll was never re-read. Consumers must treat the
// returned payload as read-only; its slices and pointers are shared.
type reviewJobSnapshot struct {
	jobs     []db.Job
	payloads []decodedReviewPayload
}

type decodedReviewPayload struct {
	decoded bool
	payload workflow.JobPayload
	err     error
}

func newReviewJobSnapshot(jobs []db.Job) *reviewJobSnapshot {
	return &reviewJobSnapshot{jobs: jobs, payloads: make([]decodedReviewPayload, len(jobs))}
}

// decode is json.Unmarshal of job i's payload: an empty payload is an error.
func (s *reviewJobSnapshot) decode(i int) (workflow.JobPayload, error) {
	cached := &s.payloads[i]
	if !cached.decoded {
		cached.decoded = true
		if err := json.Unmarshal([]byte(s.jobs[i].Payload), &cached.payload); err != nil {
			cached.payload = workflow.JobPayload{}
			cached.err = fmt.Errorf("parse job payload %q: %w", s.jobs[i].ID, err)
		}
	}
	return cached.payload, cached.err
}

// workflowPayload is workflowPayload(job) for job i: an empty payload is a zero
// payload rather than an error.
func (s *reviewJobSnapshot) workflowPayload(i int) (workflow.JobPayload, error) {
	if strings.TrimSpace(s.jobs[i].Payload) == "" {
		return workflow.JobPayload{}, nil
	}
	return s.decode(i)
}

// noteLifecycleRun records that this PR's workflow lifecycle ran at this head in the
// current poll. The dispatch it may have performed is invisible to the snapshot taken
// before it, so a later consumer must not treat "no review at this head" as an
// instruction to derive the round again.
func (m *reviewJobsMemo) noteLifecycleRun(pull github.PullRequest) {
	if m.lifecycleRuns == nil {
		m.lifecycleRuns = map[int64]string{}
	}
	m.lifecycleRuns[pull.Number] = strings.TrimSpace(pull.HeadSHA)
}

// lifecycleRanAtHead reports whether noteLifecycleRun already recorded this PR at this
// exact head during this poll.
func (m *reviewJobsMemo) lifecycleRanAtHead(pull github.PullRequest) bool {
	if m == nil || len(m.lifecycleRuns) == 0 {
		return false
	}
	head, ok := m.lifecycleRuns[pull.Number]
	return ok && head == strings.TrimSpace(pull.HeadSHA)
}

// newReviewJobsMemo is a package var (not a plain func) only so the once-per-poll
// regression test can substitute a memo backed by a counting store; production never
// reassigns it.
var newReviewJobsMemo = func(store reviewJobLister, repo string) *reviewJobsMemo {
	return &reviewJobsMemo{store: store, repo: repo}
}

// reviewJobs returns the poll's shared review-job snapshot via memo when one is
// threaded (the PollOnce path), and otherwise fetches fresh from the store. The nil
// case covers standalone/test calls to a single consumer, which fetch exactly as they
// did before the per-poll memo (#619).
func (d Daemon) reviewJobs(ctx context.Context, memo *reviewJobsMemo, pull int64) (*reviewJobSnapshot, error) {
	if memo != nil {
		return memo.get(ctx, pull)
	}
	jobs, err := d.Store.ListReviewJobsForPullPoll(ctx, d.Repo.FullName(), pull)
	if err != nil {
		return nil, err
	}
	return newReviewJobSnapshot(jobs), nil
}

func (d Daemon) pullRequestChanged(ctx context.Context, pull github.PullRequest, memo *reviewJobsMemo) (bool, error) {
	previous, err := d.Store.GetPullRequest(ctx, d.Repo.FullName(), pull.Number)
	switch {
	case err == nil:
		if previous.HeadSHA != pull.HeadSHA {
			return true, nil
		}
		routing, err := d.pullRequestWorkflowRouting(ctx, pull, memo)
		if err != nil {
			return false, err
		}
		return routing.stale, nil
	case errors.Is(err, sql.ErrNoRows):
		return true, nil
	default:
		return false, err
	}
}

type pullRequestRouting struct {
	stale bool
}

func (d Daemon) pullRequestWorkflowRouting(ctx context.Context, pull github.PullRequest, memo *reviewJobsMemo) (pullRequestRouting, error) {
	// Only review jobs are inspected below; ListReviewJobsForPullPoll filters in SQL so this
	// poll path stops materializing every non-review job's payload (#619). The list is
	// shared across the poll's review-job consumers via memo (fetched once per PR per poll).
	snapshot, err := d.reviewJobs(ctx, memo, pull.Number)
	if err != nil {
		return pullRequestRouting{}, err
	}
	routing := pullRequestRouting{}
	for i, job := range snapshot.jobs {
		if job.Type != "review" {
			continue
		}
		payload, err := snapshot.decode(i)
		if err != nil {
			return pullRequestRouting{}, err
		}
		if workflowReviewJobMatchesPull(d.Repo.FullName(), pull, payload) {
			if strings.TrimSpace(payload.HeadSHA) == pull.HeadSHA {
				return pullRequestRouting{}, nil
			}
			routing.stale = true
		}
	}
	return routing, nil
}

func (d Daemon) recordPullRequest(ctx context.Context, pull github.PullRequest) error {
	return d.Store.UpsertPullRequest(ctx, db.PullRequest{
		RepoFullName: d.Repo.FullName(),
		Number:       pull.Number,
		URL:          pull.URL,
		HeadBranch:   pull.HeadRef,
		BaseBranch:   pull.BaseRef,
		HeadSHA:      pull.HeadSHA,
		State:        pull.State,
	})
}

// ensureMergeGateStatus reconciles the visible status for one managed PR head.
// Its exact-head observation is independent of both pull-request routing and the
// merge-gate decision, so a bookkeeping failure retries without changing either.
func (d Daemon) ensureMergeGateStatus(ctx context.Context, pull github.PullRequest) {
	if d.Workflow == nil || d.Workflow.MergeGate == nil {
		return
	}
	// A fork head must never resolve a local task by branch text, or an unrelated
	// contributor's pull request inherits a marker no Gitmoot workflow resolves.
	if !d.pullRequestHeadIsLocal(pull) {
		return
	}
	headSHA := strings.TrimSpace(pull.HeadSHA)
	if headSHA == "" {
		return
	}
	task, err := d.lookupPolledPullRequestTask(ctx, pull)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			d.logf("merge-gate marker task lookup failed for %s#%d: %v", d.Repo.FullName(), pull.Number, err)
		}
		return
	}

	observation, observationErr := d.Store.GetMergeGateStatusObservation(ctx, d.Repo.FullName(), pull.Number)
	if observationErr != nil && !errors.Is(observationErr, sql.ErrNoRows) {
		d.logf("merge-gate status observation lookup failed for %s#%d: %v", d.Repo.FullName(), pull.Number, observationErr)
	}
	// An operator who handed the merge decision away (either kill-switch) gets no
	// marker: a status describing a gate that will never run is a permanent
	// pending nothing in Gitmoot can resolve.
	gateOwnsDecision := !workflow.NativeMergeGateDisabled() &&
		(d.AutoMergeEnabled == nil || d.AutoMergeEnabled(d.Repo.FullName()))
	applies := gateOwnsDecision && mergeGateMarkerApplies(task.State)
	if observationErr == nil && observation.HeadSHA == headSHA {
		if applies && (observation.Kind == mergeGateStatusMarker || observation.Kind == mergeGateStatusObserved) {
			return
		}
		// ONLY `cleared` SHORT-CIRCUITS THE NOT-APPLICABLE CASE (#2148).
		//
		// `inactive` used to skip here, which is what made a leftover owned
		// pending status permanent: the head was never looked at again, so the
		// status Gitmoot itself had written could never be resolved. A legacy
		// `inactive` row therefore falls through exactly once, costs one
		// combined-status read, and is upgraded to `cleared` below.
		if !applies && observation.Kind == mergeGateStatusCleared {
			return
		}
	}

	combined, err := d.GitHub.GetCombinedStatus(ctx, d.Repo, headSHA)
	if err != nil {
		d.logf("merge-gate marker status lookup failed for %s#%d at %s: %v", d.Repo.FullName(), pull.Number, headSHA, err)
		return
	}
	status, found := latestStatusForContext(combined.Statuses, workflow.GitmootMergeGateContext)
	if applies {
		if found && !(status.State == "success" && status.Description == mergeGateNotAppliedDescription) {
			kind := mergeGateStatusObserved
			if status.State == "pending" && status.Description == mergeGateUnclearedDescription {
				kind = mergeGateStatusMarker
			}
			d.recordMergeGateStatusObservation(ctx, pull.Number, headSHA, kind)
			return
		}
		if _, err := d.GitHub.CreateCommitStatus(ctx, github.CommitStatusInput{
			Repo:        d.Repo,
			SHA:         headSHA,
			State:       "pending",
			Context:     workflow.GitmootMergeGateContext,
			Description: mergeGateUnclearedDescription,
		}); err != nil {
			d.logf("merge-gate marker write failed for %s#%d at %s: %v", d.Repo.FullName(), pull.Number, headSHA, err)
			return
		}
		d.recordMergeGateStatusObservation(ctx, pull.Number, headSHA, mergeGateStatusMarker)
		return
	}

	// CLEAR ANY PENDING STATUS GITMOOT OWNS, WHATEVER IT SAYS (#2148).
	//
	// This matched one literal description, `mergeGateUnclearedDescription`. Every
	// other pending status Gitmoot writes in this context carries a SPECIFIC
	// reason - "external CI check ... is pending", "waiting to confirm no external
	// CI at head ...", "repository has GitHub Actions workflows but no check run
	// has ..." - and none of them matched, so the clearance branch did not
	// recognise Gitmoot's own earlier output and fell through. The head then kept
	// a pending status forever and reported `mergeable_state: unstable` on green
	// check-runs. Measured before this change: 4 OPEN pull requests across 4
	// repositories, each with a different reason text.
	//
	// Ownership of the context is the right predicate. The lookup above only
	// returns statuses whose context is GitmootMergeGateContext, so a pending one
	// is ours by construction and ours to resolve once the gate no longer applies.
	// Matching on message text meant every future reason was unclearable the day
	// it was introduced.
	if found && status.State == "pending" {
		if _, err := d.GitHub.CreateCommitStatus(ctx, github.CommitStatusInput{
			Repo:        d.Repo,
			SHA:         headSHA,
			State:       "success",
			Context:     workflow.GitmootMergeGateContext,
			Description: mergeGateNotAppliedDescription,
		}); err != nil {
			d.logf("merge-gate marker clearance failed for %s#%d at %s: %v", d.Repo.FullName(), pull.Number, headSHA, err)
			// NOT recorded as cleared: the pending status is still live, so a
			// later pass must look again rather than short-circuit past it.
			return
		}
	}
	// `cleared` rather than `inactive`: reaching here means either there was no
	// owned pending status, or the write above succeeded. Both are proof that
	// nothing of ours is outstanding, which is what makes the short-circuit safe.
	d.recordMergeGateStatusObservation(ctx, pull.Number, headSHA, mergeGateStatusCleared)
}

func mergeGateMarkerApplies(state string) bool {
	switch workflow.TaskState(strings.TrimSpace(state)) {
	case workflow.TaskPullRequestOpen,
		workflow.TaskReviewing,
		workflow.TaskChangesRequested,
		workflow.TaskReadyToMerge,
		workflow.TaskBlocked,
		workflow.TaskAwaitingHuman:
		return true
	default:
		return false
	}
}

func (d Daemon) recordMergeGateStatusObservation(ctx context.Context, pullRequest int64, headSHA string, kind string) {
	if err := d.Store.UpsertMergeGateStatusObservation(ctx, db.MergeGateStatusObservation{
		RepoFullName: d.Repo.FullName(),
		PullRequest:  pullRequest,
		HeadSHA:      headSHA,
		Kind:         kind,
	}); err != nil {
		d.logf("merge-gate status observation write failed for %s#%d at %s: %v", d.Repo.FullName(), pullRequest, headSHA, err)
	}
}

func (d Daemon) pullRequestStoredMerged(ctx context.Context, pull github.PullRequest) (bool, error) {
	stored, err := d.Store.GetPullRequest(ctx, d.Repo.FullName(), pull.Number)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return strings.TrimSpace(stored.State) == "merged", nil
}

// handlePullRequestWorkflow runs the PR-watcher's per-change workflow step:
// superseding review jobs that target an older head, then the #2977 approval
// carry for a head that only merged the base branch in (a no-op unless the
// repository opted in). The watcher no longer arms a native review fanout;
// that arm was gated on a branch lock, retired in #2591.
func (d Daemon) handlePullRequestWorkflow(ctx context.Context, pull github.PullRequest, memo *reviewJobsMemo) error {
	if d.Workflow == nil {
		return nil
	}
	if err := d.supersedeStaleReviewJobs(ctx, pull, memo); err != nil {
		return err
	}
	return d.Workflow.CarryApprovalOnObservedHead(ctx, d.Repo.FullName(), int(pull.Number), pull.BaseRef, pull.HeadSHA)
}

func (d Daemon) supersedeStaleReviewJobs(ctx context.Context, pull github.PullRequest, memo *reviewJobsMemo) error {
	// Only review jobs can be superseded here; ListReviewJobsForPullPoll filters in SQL so this
	// poll path stops materializing every non-review job's payload (#619). The list is
	// shared across the poll's review-job consumers via memo (fetched once per PR per poll).
	snapshot, err := d.reviewJobs(ctx, memo, pull.Number)
	if err != nil {
		return err
	}
	for i, job := range snapshot.jobs {
		if job.Type != "review" {
			continue
		}
		payload, err := snapshot.workflowPayload(i)
		if err != nil {
			return err
		}
		if !reviewJobTargetsPull(d.Repo.FullName(), pull, payload) {
			continue
		}
		if strings.TrimSpace(payload.HeadSHA) == pull.HeadSHA {
			continue
		}
		reason := fmt.Sprintf("review job superseded_stale_head: PR #%d moved from head %q to %q", pull.Number, strings.TrimSpace(payload.HeadSHA), pull.HeadSHA)
		if _, _, err := workflow.SupersedeStaleHeadJob(ctx, d.Store, job.ID, reason); err != nil {
			return err
		}
	}
	return nil
}

// supersedeQueuedJobsForClosedPullRequests terminates queued jobs bound to a pull
// request that is no longer open (#1673). A merged or closed PR cannot be
// implemented or reviewed, so those legs are not waiting for capacity — they wait
// for a condition that has become impossible, and they wait forever: nothing else
// in the poll selects them (supersedeStaleReviewJobs only fires per OPEN pull, and
// the task reconcilers write task state, never job state). The cost is quiet: the
// queued count gains a floor it never drops below, so a real backlog hides behind a
// constant and any "is the queue empty" readiness check can never pass again.
//
// The selection is deliberately narrow, because the failure mode of a sweep that is
// too wide is silently discarding work somebody asked for:
//   - the job's payload repo must be THIS daemon's repo. PR numbers are not
//     repo-qualified, so PR #42 exists in every repo and payload.Repo is the only
//     binding.
//   - payload.PullRequest must be > 0. jobs.pull_request was never backfilled, so
//     pre-#843 rows read 0; 0 means "no PR recorded", never "PR zero".
//   - four PR-bound classes are exempt and enumerated in queuedJobSurvivesClosedPullRequest.
func (d Daemon) supersedeQueuedJobsForClosedPullRequests(ctx context.Context, openPullNumbers map[int64]struct{}) error {
	// Repo-scoped in SQL. ListQueuedJobs is HOME-WIDE and projects neither repo nor
	// pull_request, so selecting candidates from it meant decoding every payload in
	// the home — and one undecodable row in ANY repo then failed EVERY watched repo's
	// poll, permanently, because that condition never clears. This query never reads a
	// foreign row, and keeps the literal 'queued' predicate so the partial index
	// idx_jobs_queued_created still applies.
	jobs, err := d.Store.ListQueuedJobsForRepo(ctx, d.Repo.FullName())
	if err != nil {
		return err
	}
	// One forge answer per number per poll. Without it, N queued jobs bound to the
	// same unrecorded number cost N identical GetPullRequest calls in a single poll,
	// and an issue-bound job — which can never be terminated — repeats that cost on
	// every poll forever.
	evidence := map[int]forgeClosureAnswer{}
	var firstErr error
	for _, job := range jobs {
		payload, err := workflowPayload(job)
		if err != nil {
			// This repo's own row, and it cannot be parsed. Skip it — an unparseable
			// payload is not evidence the work is pointless — but do NOT fail the poll:
			// the condition is permanent, so returning it here would wedge every later
			// reconciler in the chain on every tick. The log line is the trace.
			d.logf("queued-job sweep: skipping %s: %v", job.ID, err)
			continue
		}
		// The PAYLOAD is authoritative for the number, not the projection.
		// jobs.pull_request was never backfilled, so a pre-#843 row carries 0 there
		// while its payload names a real PR — reading the projection alone left exactly
		// those legacy rows invisible, which is the population this sweep exists for.
		// The projection's job is done: it kept the SQL from ever reading another
		// repo's row.
		number := payload.PullRequest
		if number <= 0 {
			continue
		}
		// Case-insensitive, because forge repository identity is. A row projected
		// `Gitmoot/Gitmoot` against a daemon registered as `gitmoot/gitmoot` would
		// otherwise never be selected by any poll, forever.
		if !strings.EqualFold(strings.TrimSpace(payload.Repo), d.Repo.FullName()) {
			continue
		}
		if _, open := openPullNumbers[int64(number)]; open {
			continue
		}
		// Cheapest-first, and the order is load-bearing rather than cosmetic: the
		// exemption check reads job events from the local store, while the
		// pull-request-evidence check can reach the forge. Testing evidence first
		// would spend an API call on a job this sweep would never touch anyway.
		survives, err := d.queuedJobSurvivesClosedPullRequest(ctx, job, payload)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if survives {
			continue
		}
		// The open-PR listing is only a prefilter: it is a snapshot from the top of the
		// poll and it cannot separate a closed PR from an ISSUE number. Ask the forge
		// for the authoritative answer — is this a pull request, and is it not open
		// right now — before terminating anything.
		answer := d.pullRequestIsClosedOnTheForge(ctx, number, evidence)
		if answer.err != nil {
			if firstErr == nil {
				firstErr = answer.err
			}
			continue
		}
		if unresolved := answer.unresolved; unresolved != nil {
			// Recorded on the JOB, once, keyed on the event kind so repeated polls do not
			// append: an issue-bound job is a permanent condition, so this must be a fact a
			// reader can find rather than an error the dashboard shows forever.
			d.recordPullRequestUnresolvedOnce(ctx, job.ID, number, unresolved)
			continue
		}
		if !answer.closed {
			continue
		}
		reason := fmt.Sprintf("queued %s job superseded: %s pull request #%d is no longer open",
			job.Type, payload.Repo, number)
		if _, _, err := workflow.SupersedeClosedPullRequestJob(ctx, d.Store, job, reason); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// completePendingSupersedeFinalizations pays supersession debt that a previous
// poll recorded and did not finish (#1673).
//
// The terminal state write moves a superseded job out of `queued`, and
// supersedeQueuedJobsForClosedPullRequests selects only queued jobs — so before
// this pass, a job whose cleanup failed after the transition was UNREACHABLE by
// any later sweep. The pending marker written inside that transition is what
// makes the window recoverable, and this is the pass that closes it.
//
// Bounded by the store's marker query, so a poll with no outstanding debt costs
// one indexed read.
func (d Daemon) completePendingSupersedeFinalizations(ctx context.Context) error {
	ids, err := d.Store.JobIDsWithPendingSupersedeFinalization(ctx)
	if err != nil {
		return err
	}
	var firstErr error
	for _, id := range ids {
		job, err := d.Store.GetJob(ctx, id)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		// The PAYLOAD names the repo. GetJob does not project the denormalized
		// jobs.repo column, so comparing job.Repo here would compare against an
		// always-empty string: a filter that can never match, silently skipping
		// every candidate and reporting a clean poll.
		payload, perr := workflowPayload(job)
		if perr != nil {
			d.logf("supersede-finalization recovery: skipping %s: %v", id, perr)
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(payload.Repo), d.Repo.FullName()) {
			// Another watched repo's row. Its own daemon owns it, and the marker
			// query is home-wide.
			continue
		}
		engine, err := d.workflowForJob(ctx, job)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if _, err := engine.CompletePendingSupersedeFinalization(ctx, id); err != nil {
			var blocked workflow.BlockedError
			if !errors.As(err, &blocked) && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// pullRequestIsClosedOnTheForge reports whether this number names a pull request in
// this repo that is NOT open, memoized per number for the caller's poll.
//
// It answers the whole question in one place, because splitting it was wrong twice
// over. Absence from the poll's open-PR listing is a cheap PREFILTER and nothing more:
// it cannot tell a closed PR from an ISSUE number (payload.PullRequest carries those
// too, and delegationRequest copies them onto children), and it is a SNAPSHOT taken at
// the top of the poll, so a PR reopened before the sweep runs still looks absent. A
// recorded pull_requests row proves the number is a PR but says nothing current about
// its state.
//
// So the forge decides, and it must say BOTH things: this number is a pull request,
// and it is not open right now. Any error — including the 404 an issue number produces
// — is NO EVIDENCE and leaves the job queued, because a transient forge failure must
// never read as licence to terminate somebody's work. The memo caches negatives too:
// an issue-bound job can never be terminated, so without that every job sharing the
// number re-asks on every poll, forever.
func (d Daemon) pullRequestIsClosedOnTheForge(ctx context.Context, number int, memo map[int]forgeClosureAnswer) forgeClosureAnswer {
	if memo != nil {
		if answer, seen := memo[number]; seen {
			return answer
		}
	}
	answer := forgeClosureAnswer{}
	pull, err := d.GitHub.GetPullRequest(ctx, d.Repo, int64(number))
	switch {
	case err == nil:
		answer.closed = pull.Number == int64(number) && !strings.EqualFold(strings.TrimSpace(pull.State), "open")
	case !isPullRequestNotFound(err):
		// NO EVIDENCE, AND SAID OUT LOUD - and this is now the DEFAULT arm, which is the
		// direction that fails safe. A swallowed forge error makes a sweep that does
		// nothing on every poll look exactly like a sweep with nothing to do (#1673).
		//
		// The first version keyed the quiet arm on "not transient", which review measured
		// as swallowing 403 permission loss, 401 bad credentials, 429 rate limit,
		// context.Canceled and gh output parse failures - every one of them recording a
		// permanent "this number is not a pull request" claim about a real PR and
		// returning a clean poll. transientSignatures is deliberately narrow (transport,
		// DNS, TLS, gateway 5xx, and by its own comment NOT rate limits), so anything
		// unrecognised must surface rather than be classified as an answer.
		answer.err = fmt.Errorf("revalidate pull request #%d before superseding queued work: %w", number, err)
	default:
		// DEFINITIVE NOT-FOUND, SO NOT AN ERROR TO REPORT FOREVER. A 404 is the normal
		// answer for a number that is not a pull request in this repo, and
		// payload.PullRequest carries issue numbers - delegationRequest copies them onto
		// children. Nothing else reaches this arm. Reporting it would
		// stamp repos.last_error on EVERY poll for the life of the job and, because
		// firstErr is first-wins and this sweep runs before the finalization sweep and the
		// reconcilers, mask a genuine error from every later stage. That is the same
		// argument this file already makes about BlockedError a few lines up, applied to
		// the forge read instead of to the DAG's decisions.
		//
		// It is NOT silence: the fact is recorded once per job, keyed on the event so
		// repeated polls do not append. And it is still fail-closed - a number that cannot
		// be proven to name a non-open pull request never terminates anything.
		answer.closed = false
		answer.unresolved = err
	}
	if memo != nil {
		// The ERROR is memoized alongside the answer, which is what keeps the cost bound
		// at one ask per number per poll: an issue-bound job produces a failure every
		// time it is asked, so re-asking per job would repeat it once per job forever.
		memo[number] = answer
	}
	// Return the ANSWER, not two of its three fields: the first version returned
	// (closed, err) and left the caller to fish `unresolved` back out of the memo, so a
	// nil memo would have dropped the fact silently and fallen through to the
	// "not closed -> continue" path with no record at all.
	return answer
}

// pullRequestUnresolvedEvent records that the forge answered definitively that a job's
// pull_request number does not name a pull request in this repo - an issue number, a
// deleted PR, a transferred repo. It is the observability half of NOT reporting that as
// a poll error.
const pullRequestUnresolvedEvent = "pull_request_unresolved"

// recordPullRequestUnresolvedOnce records, once, that the forge answered definitively
// that this job's pull_request number does not name a pull request in this repo.
//
// ONE ATOMIC STATEMENT, because "once" is the requirement and a read-then-write cannot
// enforce it. The first version listed the job's events, scanned for the kind and then
// appended - which two daemons polling the same home (the restart footgun AGENTS.md
// warns about) both pass, both finding nothing and both appending. It also paid an
// O(events) read per unresolved job per poll, forever, which is the exact cost class the
// per-poll forge memo above exists to avoid. AddJobEventIfAbsent dedupes on
// (job_id, kind) inside a single INSERT ... WHERE NOT EXISTS.
//
// Best-effort by design: this is a note for a reader, and failing the poll over it would
// reintroduce the permanent red this whole path exists to avoid.
func (d Daemon) recordPullRequestUnresolvedOnce(ctx context.Context, jobID string, number int, cause error) {
	_ = d.Store.AddJobEventIfAbsent(ctx, db.JobEvent{
		JobID:   jobID,
		Kind:    pullRequestUnresolvedEvent,
		Message: fmt.Sprintf("#%d does not name a pull request in %s, so this job can never be superseded by a closed pull request: %v", number, d.Repo.FullName(), cause),
	})
}

// isPullRequestNotFound reports whether a forge read answered DEFINITIVELY that the
// number does not name a pull request in this repository.
//
// It matches the 404 signature only. Every other failure - 401, 403, 429, a
// cancellation, a parse error - is NOT an answer and must surface, because classifying
// it as "not a pull request" writes a permanent false claim about a real PR and returns
// a clean poll. The safe direction here is fail-loud: an unrecognised failure is treated
// as no evidence, which costs a red poll until it clears, while the opposite mistake
// costs a silently stranded job forever (#1673).
//
// The whole-repo case is covered earlier and independently: ListPullRequests runs at the
// top of the poll and hard-returns, so a repo-wide permission loss never reaches this
// function at all. What this predicate has to get right is the MID-POLL failure - a rate
// limit exhausted after that listing succeeded, or a shutdown cancellation.
func isPullRequestNotFound(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	if strings.Contains(text, "http 404") || strings.Contains(text, "(404)") {
		return true
	}
	// gh reports a missing pull request as "not found" without always carrying the
	// status; require the phrase AND the absence of a competing status so a 403 body
	// mentioning "not found" is not misread.
	if !strings.Contains(text, "not found") {
		return false
	}
	for _, competing := range []string{"401", "403", "429", "rate limit"} {
		if strings.Contains(text, competing) {
			return false
		}
	}
	return true
}

// forgeClosureAnswer is one number's memoized revalidation outcome for a single poll.
// closed is only meaningful when both errors are nil.
//
// The two error fields are DIFFERENT FACTS and the distinction is the whole point: err
// means "could not read the forge" and is reported so a broken poll cannot look like a
// quiet one, while unresolved means "the forge answered, and this number is not a pull
// request here" - a permanent, expected condition that is recorded once rather than
// reported on every tick forever.
type forgeClosureAnswer struct {
	closed     bool
	err        error
	unresolved error
}

// workflowForJob resolves the engine to advance THIS job with. Every other daemon
// path that reaches AdvanceJob does this (reconcileReviewingPullRequest), because
// WorkflowForJob binds the exec backend recorded on the job; using the repo-default
// engine instead would advance a job on the wrong runner.
func (d Daemon) workflowForJob(ctx context.Context, job db.Job) (*workflow.Engine, error) {
	if d.WorkflowForJob == nil {
		return d.Workflow, nil
	}
	engine, err := d.WorkflowForJob(ctx, job)
	if err != nil {
		return nil, fmt.Errorf("resolve workflow for job %q: %w", job.ID, err)
	}
	if engine == nil {
		return nil, fmt.Errorf("resolve workflow for job %q: workflow is nil", job.ID)
	}
	return engine, nil
}

// queuedJobSurvivesClosedPullRequest reports whether a queued PR-bound job must be
// left alone even though its pull request is closed. Each class is here because
// killing it would discard work whose purpose outlives the PR:
//
//   - a job routed from a PR COMMENT is an explicit human request. An `ask` posted
//     minutes before a merge is still worth answering, and the operator who asked
//     has no way to see it was silently dropped. The `routed` event the comment path
//     writes is the durable marker.
//   - a CLI-DISPATCHED job is the same request arriving through a different door.
//     `gitmoot agent review <r> --repo o/r --pr N --head-sha <sha> --background`
//     enqueues with Sender "local" and writes no `routed` event, and a retrospective
//     review of a just-merged PR is legitimate work somebody asked for by name. The
//     stranded population this sweep exists for is ENGINE fan-out (Sender "github"),
//     never an operator's own dispatch, so exempting Sender "local" costs the fix
//     nothing and removes its only way to discard an explicit request.
//   - a job an operator RETRIED after this sweep terminated it. `gitmoot job retry`
//     accepts `cancelled` and writes the row back to `queued` with a `retry_queued`
//     event, so without this the sweep re-cancelled it on the very next poll, forever:
//     an operator's explicit instruction silently undone in a loop, which is the exact
//     failure this sweep was built to remove rather than create. The test is ORDER, not
//     mere presence: a retry NEWER than the newest supersede means "I know, do it
//     anyway", while a retry older than the supersede is history.
func (d Daemon) queuedJobSurvivesClosedPullRequest(ctx context.Context, job db.Job, payload workflow.JobPayload) (bool, error) {
	if payload.Sender == "local" {
		return true, nil
	}
	events, err := d.Store.ListJobEvents(ctx, job.ID)
	if err != nil {
		return false, err
	}
	for _, event := range events {
		if event.Kind == "routed" {
			return true, nil
		}
	}
	// Newest-first: the last word between a supersede and a retry decides.
	for i := len(events) - 1; i >= 0; i-- {
		switch events[i].Kind {
		case "retry_queued":
			return true, nil
		case workflow.JobEventSupersededPullRequestClosed:
			return false, nil
		}
	}
	return false, nil
}

// reviewJobTargetsPull is deliberately broader than
// workflowReviewJobMatchesPull: supersession applies to every queued/running
// review pinned to an obsolete head, including deliberate review roots that do
// not carry native fanout metadata.
func reviewJobTargetsPull(repoFullName string, pull github.PullRequest, payload workflow.JobPayload) bool {
	return payload.Repo == repoFullName &&
		payload.PullRequest == int(pull.Number) &&
		payload.Branch == pull.HeadRef
}

func workflowReviewJobMatchesPull(repoFullName string, pull github.PullRequest, payload workflow.JobPayload) bool {
	return payload.Repo == repoFullName &&
		payload.PullRequest == int(pull.Number) &&
		payload.Branch == pull.HeadRef &&
		strings.TrimSpace(payload.LeadAgent) != "" &&
		strings.TrimSpace(payload.ReviewRound) != "" &&
		len(payload.Reviewers) > 0
}

// lookupReadyPullRequestTask resolves exactly one ready task for the current PR
// head. A ready branch owner is canonical only when the stored PR mirror binds
// that branch to this PR number and head SHA. A branchless local-review task is
// eligible only when a succeeded review job supplies the same exact binding.
// Multiple eligible branchless rows fail closed.
func (d Daemon) lookupReadyPullRequestTask(ctx context.Context, pull github.PullRequest, memo *reviewJobsMemo) (db.Task, error) {
	if !d.pullRequestHeadIsLocal(pull) {
		return db.Task{}, sql.ErrNoRows
	}
	branchTask, branchErr := d.lookupPullRequestTask(ctx, d.Repo.FullName(), pull.HeadRef)
	if branchErr != nil && !errors.Is(branchErr, sql.ErrNoRows) {
		return db.Task{}, branchErr
	}
	if branchErr == nil && branchTask.State == string(workflow.TaskReadyToMerge) {
		stored, err := d.Store.GetPullRequestByRepoBranch(ctx, d.Repo.FullName(), pull.HeadRef)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return db.Task{}, err
		}
		if err == nil && stored.Number == pull.Number &&
			strings.TrimSpace(stored.HeadSHA) == strings.TrimSpace(pull.HeadSHA) {
			return branchTask, nil
		}
	}

	tasks, err := d.Store.ListTasksByRepo(ctx, d.Repo.FullName())
	if err != nil {
		return db.Task{}, err
	}
	snapshot, err := d.reviewJobs(ctx, memo, pull.Number)
	if err != nil {
		return db.Task{}, err
	}
	candidates := make([]db.Task, 0, 1)
	for _, candidate := range tasks {
		if strings.TrimSpace(candidate.Branch) != "" ||
			candidate.State != string(workflow.TaskReadyToMerge) {
			continue
		}
		number, ok := workflow.ReviewRecordPRNumber(candidate.ID)
		if !ok || number != pull.Number {
			continue
		}
		bound, err := reviewTaskBoundToPullHead(candidate, d.Repo.FullName(), pull, snapshot)
		if err != nil {
			return db.Task{}, err
		}
		if bound {
			candidates = append(candidates, candidate)
		}
	}
	switch len(candidates) {
	case 0:
		return db.Task{}, sql.ErrNoRows
	case 1:
		return candidates[0], nil
	default:
		ids := make([]string, 0, len(candidates))
		for _, candidate := range candidates {
			ids = append(ids, candidate.ID)
		}
		return db.Task{}, fmt.Errorf("ambiguous ready tasks for %s#%d at head %s: %s",
			d.Repo.FullName(), pull.Number, pull.HeadSHA, strings.Join(ids, ", "))
	}
}

func reviewTaskBoundToPullHead(task db.Task, repoFullName string, pull github.PullRequest, snapshot *reviewJobSnapshot) (bool, error) {
	for i, job := range snapshot.jobs {
		if job.State != string(workflow.JobSucceeded) {
			continue
		}
		payload, err := snapshot.decode(i)
		if err != nil {
			return false, err
		}
		if payload.TaskID == task.ID &&
			payload.Repo == repoFullName &&
			payload.PullRequest == int(pull.Number) &&
			payload.Branch == pull.HeadRef &&
			strings.TrimSpace(payload.HeadSHA) == strings.TrimSpace(pull.HeadSHA) {
			return true, nil
		}
	}
	return false, nil
}

func (d Daemon) handleReadyToMergeWorkflow(ctx context.Context, pull github.PullRequest, task db.Task) error {
	if d.Workflow == nil {
		return nil
	}
	ready, _, err := d.Store.RevalidateTaskState(ctx, task.ID, string(workflow.TaskReadyToMerge))
	if err != nil {
		return err
	}
	if !ready {
		return nil
	}
	leadAgent := "github"
	branch := task.Branch
	if branch == "" {
		branch = pull.HeadRef
	}
	err = d.Workflow.HandlePullRequestReadyToMerge(ctx, workflow.PullRequestEvent{
		Repo:                    d.Repo.FullName(),
		Branch:                  branch,
		PullRequest:             int(pull.Number),
		PullRequestDraft:        pull.Draft,
		PullRequestDraftUnknown: pull.DraftUnknown,
		PullRequestMerged:       pullRequestListedAsMerged(pull),
		HeadSHA:                 pull.HeadSHA,
		GoalID:                  task.GoalID,
		TaskID:                  task.ID,
		TaskTitle:               task.Title,
		LeadAgent:               leadAgent,
		Sender:                  "github",
	})
	if errors.Is(err, workflow.ErrMergeTaskStateChanged) {
		return nil
	}
	return err
}

func (d Daemon) reconcileReviewingPullRequest(ctx context.Context, pull github.PullRequest, memo *reviewJobsMemo) error {
	if d.Workflow == nil {
		return nil
	}
	task, err := d.lookupPolledPullRequestTask(ctx, pull)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if task.State != string(workflow.TaskReviewing) {
		return nil
	}
	// Only review jobs advance the reviewing PR here; ListReviewJobsForPullPoll filters in SQL
	// so this poll path stops materializing every non-review job's payload (#619). The
	// list is shared across the poll's review-job consumers via memo (once per PR per poll).
	snapshot, err := d.reviewJobs(ctx, memo, pull.Number)
	if err != nil {
		return err
	}
	hasCurrentReview := false
	for i, job := range snapshot.jobs {
		if job.Type != "review" {
			continue
		}
		payload, err := snapshot.workflowPayload(i)
		if err != nil {
			return err
		}
		if !workflowReviewJobMatchesPull(d.Repo.FullName(), pull, payload) {
			continue
		}
		if strings.TrimSpace(payload.TaskID) != "" && payload.TaskID != task.ID {
			continue
		}
		if strings.TrimSpace(payload.HeadSHA) != pull.HeadSHA {
			// BEHAVIOUR UNCHANGED and no head is written. A headless review
			// still does not set hasCurrentReview, correctly: it names no head
			// to be current AT. Until now it also left no trace of why the poll
			// passed over it, on a path that runs every tick (#2008).
			if reason, excluded := workflow.HeadBoundExclusion(job.ExternallyDriven, payload.HeadSHA); excluded {
				if err := workflow.RecordHeadBoundExclusion(ctx, d.Store, job.ID, "daemon.reconcileReviewingPullRequest", reason); err != nil {
					return err
				}
			}
			continue
		}
		hasCurrentReview = true
		switch job.State {
		case string(workflow.JobQueued), string(workflow.JobRunning):
			return nil
		}
		if payload.Result == nil {
			continue
		}
		engine := d.Workflow
		if d.WorkflowForJob != nil {
			engine, err = d.WorkflowForJob(ctx, job)
			if err != nil {
				return fmt.Errorf("resolve workflow for job %q: %w", job.ID, err)
			}
			if engine == nil {
				return fmt.Errorf("resolve workflow for job %q: workflow is nil", job.ID)
			}
		}
		if err := engine.AdvanceJob(ctx, job.ID); err != nil {
			var blocked workflow.BlockedError
			if errors.As(err, &blocked) {
				return nil
			}
			return err
		}
		updated, err := d.Store.GetTask(ctx, task.ID)
		if err != nil {
			return err
		}
		if updated.State != string(workflow.TaskReviewing) {
			return nil
		}
	}
	// Either a review already exists at this head, or the lifecycle already ran for
	// this PR at this head earlier in THIS poll — in which case any job it dispatched
	// is invisible to the snapshot above, and re-entering would derive the same round
	// twice.
	if hasCurrentReview || memo.lifecycleRanAtHead(pull) {
		return nil
	}
	return d.handlePullRequestWorkflow(ctx, pull, memo)
}

func (d Daemon) retryClosedReadyToMerge(ctx context.Context, openBranches map[string]struct{}) error {
	tasks, err := d.Store.ListTasksByRepoState(ctx, d.Repo.FullName(), string(workflow.TaskReadyToMerge))
	if err != nil {
		return err
	}
	if len(tasks) == 0 {
		return nil
	}
	type readyPullRequest struct {
		number  int64
		headSHA string
		task    db.Task
	}
	readyBranches := map[string]readyPullRequest{}
	for _, task := range tasks {
		if task.Branch == "" {
			continue
		}
		if _, open := openBranches[task.Branch]; open {
			continue
		}
		stored, err := d.Store.GetPullRequestByRepoBranch(ctx, d.Repo.FullName(), task.Branch)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		readyBranches[task.Branch] = readyPullRequest{number: stored.Number, headSHA: stored.HeadSHA, task: task}
	}
	if len(readyBranches) == 0 {
		return nil
	}
	closed, err := d.GitHub.ListPullRequests(ctx, d.Repo, "closed")
	if err != nil {
		return err
	}
	for _, pull := range closed {
		if !d.pullRequestHeadIsLocal(pull) {
			continue
		}
		ready, ok := readyBranches[pull.HeadRef]
		if !ok {
			continue
		}
		if pull.Number != ready.number {
			continue
		}
		if ready.headSHA != "" && pull.HeadSHA != ready.headSHA {
			continue
		}
		if pullRequestListedAsMerged(pull) {
			if err := d.handleReadyToMergeWorkflow(ctx, pull, ready.task); err != nil {
				return err
			}
		} else if err := d.settleClosedUnmergedReadyToMerge(ctx, pull, ready.task); err != nil {
			return err
		}
		delete(readyBranches, pull.HeadRef)
	}
	return nil
}

// settleClosedUnmergedReadyToMerge ends a ready_to_merge task whose pull
// request closed without merging (#2687). Running the merge gate for it changed
// nothing, so retryClosedReadyToMerge re-ran the whole gate every poll, forever.
// The engine dismisses a review record with no live job and parks anything else
// blocked, so the task leaves ready_to_merge once. A retained merge claim would
// fence that transition; the PR closing unmerged is the authoritative terminal
// fact the claim awaits, so it is recovered to blocked first, exactly as the
// branchless external-merge reconcile does.
func (d Daemon) settleClosedUnmergedReadyToMerge(ctx context.Context, pull github.PullRequest, task db.Task) error {
	if d.Workflow == nil {
		return nil
	}
	ready, _, err := d.Store.RevalidateTaskState(ctx, task.ID, string(workflow.TaskReadyToMerge))
	if err != nil || !ready {
		return err
	}
	claimed, err := d.Store.HasTaskStateClaim(ctx, task.ID)
	if err != nil {
		return err
	}
	if claimed {
		if _, _, err := d.Store.RecoverClaimedTaskState(ctx, task.ID,
			string(workflow.TaskBlocked), workflow.TaskEventPullRequestClosedUnmerged,
			fmt.Sprintf("pull request #%d closed without merging while holding a retained merge claim", pull.Number)); err != nil {
			return err
		}
	}
	return d.Workflow.HandleReadyToMergePullRequestClosedUnmerged(ctx, workflow.PullRequestEvent{
		Repo:        d.Repo.FullName(),
		Branch:      task.Branch,
		PullRequest: int(pull.Number),
		HeadSHA:     pull.HeadSHA,
		GoalID:      task.GoalID,
		TaskID:      task.ID,
		TaskTitle:   task.Title,
		LeadAgent:   "github",
		Sender:      "github",
	})
}

// reconcileClosedReviewingTasks self-heals tasks wedged in `reviewing` whose PR
// is no longer open on GitHub (#543). The main poll loop only iterates OPEN PRs,
// and the closed-PR retry path (retryClosedReadyToMerge) only covers
// `ready_to_merge` tasks, so a `reviewing` task whose duplicate/superseded PR was
// closed (e.g. by a cleanup job) is never reconciled and stays stuck forever with
// a stale local `open` PR row.
//
// It mirrors retryClosedReadyToMerge's shape and cheap short-circuit: it only
// consults GitHub's closed-PR list when a pr_open, reviewing, or
// changes_requested task has a branch with NO currently-open PR (the wedge), so
// the healthy path — where the task's PR is open and thus present in openBranches
// — makes zero extra GitHub reads.
// A genuinely-open PR is in openBranches and skipped, so the normal review path
// is never disturbed. Matching is by branch + PR number (+ head SHA when known);
// the engine CAS is a no-op unless the task is still one of those three states.
func (d Daemon) reconcileClosedReviewingTasks(ctx context.Context, openBranches map[string]struct{}) error {
	if d.Workflow == nil {
		return nil
	}
	var tasks []db.Task
	for _, state := range []workflow.TaskState{
		workflow.TaskPullRequestOpen,
		workflow.TaskReviewing,
		workflow.TaskChangesRequested,
		workflow.TaskAwaitingHumanMerge,
	} {
		stateTasks, err := d.Store.ListTasksByRepoState(ctx, d.Repo.FullName(), string(state))
		if err != nil {
			return err
		}
		tasks = append(tasks, stateTasks...)
	}
	if len(tasks) == 0 {
		return nil
	}
	type reviewingPullRequest struct {
		task    db.Task
		number  int64
		headSHA string
	}
	candidates := map[string]reviewingPullRequest{}
	for _, task := range tasks {
		if task.Branch == "" {
			continue
		}
		if _, open := openBranches[task.Branch]; open {
			continue
		}
		stored, err := d.Store.GetPullRequestByRepoBranch(ctx, d.Repo.FullName(), task.Branch)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		candidates[task.Branch] = reviewingPullRequest{task: task, number: stored.Number, headSHA: stored.HeadSHA}
	}
	if len(candidates) == 0 {
		return nil
	}
	closed, err := d.GitHub.ListPullRequests(ctx, d.Repo, "closed")
	if err != nil {
		return err
	}
	// Group the closed list by head ref so a candidate branch sees ALL of its
	// closed PRs at once. This is essential for the literal #543 scenario: the
	// real PR was MERGED while a duplicate on the SAME branch was closed unmerged.
	// The local row only ever recorded the duplicate (GetPullRequestByRepoBranch
	// returns the highest number = the duplicate), so matching only the pinned
	// number would resolve to `blocked` and re-surface already-merged work to a
	// human, even though the merge signal is already in this same list.
	closedByBranch := map[string][]github.PullRequest{}
	for _, pull := range closed {
		if _, ok := candidates[pull.HeadRef]; !ok {
			continue
		}
		// Fork heads are excluded outright: the fuzzy same-branch resolution below
		// is keyed on branch text, so a merged fork PR would otherwise drive a
		// local reviewing task to merged and delete its worktree.
		if !d.pullRequestHeadIsLocal(pull) {
			continue
		}
		closedByBranch[pull.HeadRef] = append(closedByBranch[pull.HeadRef], pull)
	}
	for branch, candidate := range candidates {
		pull, merged, ok := selectReconciledPull(candidate.number, candidate.headSHA, closedByBranch[branch])
		if !ok {
			continue
		}
		task := candidate.task
		// The fuzzy same-branch merged-sibling resolution (#543) is only safe for
		// `reviewing`, whose merged case this pass has always owned. pr_open and
		// changes_requested are folded in (#1054) ONLY for the closed-unmerged ->
		// blocked arm; their merged resolution stays with the precise, pinned-PR-
		// number reconcileExternallyMergedTasks pass. Otherwise an unrelated merged
		// PR that merely shares a (fork) branch name — with the head-SHA guard
		// skipped on an empty stored SHA — could drive a still-open task to a
		// spurious `merged` and delete its worktree.
		if merged && workflow.TaskState(task.State) != workflow.TaskReviewing {
			continue
		}
		leadAgent := "github"
		if err := d.Workflow.HandleReviewPullRequestClosed(ctx, workflow.PullRequestEvent{
			Repo:        d.Repo.FullName(),
			Branch:      task.Branch,
			PullRequest: int(pull.Number),
			HeadSHA:     pull.HeadSHA,
			GoalID:      task.GoalID,
			TaskID:      task.ID,
			TaskTitle:   task.Title,
			LeadAgent:   leadAgent,
			Sender:      "github",
		}, merged); err != nil {
			return err
		}
	}
	return nil
}

// selectReconciledPull picks which closed PR resolves a wedged reviewing task and
// whether that resolution is a merge (#543). A MERGED PR on the task's branch
// wins over the pinned-but-closed PR the stale local row points at: in the bug,
// the real PR was merged while a duplicate on the same branch was closed
// unmerged, so resolving only the pinned duplicate would drive the task to a
// spurious `blocked` and report completed work as unfinished. Head SHA is matched
// only when known on BOTH sides (a duplicate on the same branch normally shares
// the head SHA); a merged sibling whose SHA is unknown on either side is still
// preferred over a closed-unmerged pin. When no merged PR is present it falls
// back to reconciling the exact pinned PR (closed-unmerged -> blocked).
func selectReconciledPull(pinnedNumber int64, pinnedHeadSHA string, pulls []github.PullRequest) (github.PullRequest, bool, bool) {
	for _, pull := range pulls {
		if !pullRequestListedAsMerged(pull) {
			continue
		}
		if pinnedHeadSHA != "" && pull.HeadSHA != "" && pull.HeadSHA != pinnedHeadSHA {
			continue
		}
		return pull, true, true
	}
	for _, pull := range pulls {
		if pull.Number != pinnedNumber {
			continue
		}
		if pinnedHeadSHA != "" && pull.HeadSHA != "" && pull.HeadSHA != pinnedHeadSHA {
			continue
		}
		return pull, false, true
	}
	return github.PullRequest{}, false, false
}

// pullRequestListedAsMerged reports whether a PR from the GitHub list endpoint is
// merged. That endpoint reports merged PRs as state="closed" and omits the
// top-level `merged` boolean, carrying `merged_at` as the only reliable merge
// signal — so any of those three is treated as merged and the rest as
// closed-unmerged.
func pullRequestListedAsMerged(pull github.PullRequest) bool {
	return strings.TrimSpace(pull.MergedAt) != "" || pull.Merged ||
		strings.EqualFold(strings.TrimSpace(pull.State), "merged")
}

// lookupPolledPullRequestTask resolves the managed task for a POLLED pull
// request. A fork head whose HeadRef merely COLLIDES with a local branch name
// must resolve nothing: routing it as that task lets an outside contributor's
// pull request drive a local task's review, gate and merge. The identity check
// lives here, in the one resolver every polled-PR consumer calls, rather than at
// each call site, so a consumer added later cannot reintroduce the hole. A fork
// head reports sql.ErrNoRows, which every caller already handles as "this pull
// request has no managed task".
func (d Daemon) lookupPolledPullRequestTask(ctx context.Context, pull github.PullRequest) (db.Task, error) {
	repo := d.Repo.FullName()
	if !d.pullRequestHeadIsLocal(pull) {
		// #1909: a refusal that names only the branch is undiagnosable — three
		// reproductions on gitmoot/gitmoot#1783 could not say WHICH input
		// mismatched, because the ack text carries pull.HeadRef and nothing else.
		// Log every value the decision was made on, at the one site that makes it.
		d.logf("task resolution refused for %s#%d: reason=fork_head repo=%q head_repo=%q head_ref=%q",
			repo, pull.Number, repo, pull.HeadRepoFullName, pull.HeadRef)
		return db.Task{}, sql.ErrNoRows
	}
	task, err := d.lookupPullRequestTask(ctx, repo, pull.HeadRef)
	// The repo-mismatch arm below already logged the values it decided on. Adding
	// no_task_for_branch on top would give ONE refusal TWO contradictory reason
	// tags — the exact ambiguity #1909 exists to remove — so log this reason only
	// when the inner resolver refused for want of a task row.
	if errors.Is(err, sql.ErrNoRows) && !errors.Is(err, errTaskRepoMismatch) {
		d.logf("task resolution refused for %s#%d: reason=no_task_for_branch repo=%q head_repo=%q head_ref=%q",
			repo, pull.Number, repo, pull.HeadRepoFullName, pull.HeadRef)
	}
	return task, err
}

// errTaskRepoMismatch marks the refusal arm where the branch string resolved a
// task BY ID whose task belongs to another repository. It always accompanies
// sql.ErrNoRows, so every caller's "this pull request has no managed task"
// branch is unchanged; it exists only so the resolver above can tell that arm
// apart from an absent task row and emit exactly one reason per refusal.
var errTaskRepoMismatch = errors.New("task belongs to another repository")

func (d Daemon) lookupPullRequestTask(ctx context.Context, repoFullName string, branch string) (db.Task, error) {
	task, err := d.Store.GetTaskByRepoBranch(ctx, repoFullName, branch)
	if err == nil {
		return task, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return db.Task{}, err
	}
	task, err = d.Store.GetTask(ctx, branch)
	if err != nil {
		return db.Task{}, err
	}
	if task.RepoFullName != "" && task.RepoFullName != repoFullName {
		// The branch string resolved a task BY ID, but that task belongs to another
		// repository. Distinguishable from "no such task" only when both values are
		// logged (#1909).
		d.logf("task resolution refused for %s: reason=task_repo_mismatch lookup_repo=%q task=%q task_repo=%q",
			branch, repoFullName, task.ID, task.RepoFullName)
		return db.Task{}, fmt.Errorf("%w: %w", errTaskRepoMismatch, sql.ErrNoRows)
	}
	return task, nil
}

func (d Daemon) workflowReviewers(ctx context.Context) ([]string, error) {
	if d.Workflow != nil && len(d.Workflow.RequiredReviewers) > 0 {
		return append([]string{}, d.Workflow.RequiredReviewers...), nil
	}
	agents, err := d.Store.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	reviewers := []string{}
	for _, agent := range agents {
		allowed, err := d.Store.AgentCanAccessRepo(ctx, agent.Name, d.Repo.FullName())
		if err != nil {
			return nil, err
		}
		if allowed && hasCapability(agent.Capabilities, "review") {
			reviewers = append(reviewers, agent.Name)
		}
	}
	return reviewers, nil
}

func (d Daemon) handleComment(ctx context.Context, pull github.PullRequest, comment github.IssueComment) error {
	input := prepareCommentCommandInput(comment.Body)
	if !input.addressed {
		return nil
	}

	seen, err := d.Store.HasCommentSeen(ctx, d.Repo.FullName(), comment.ID)
	if err != nil {
		return err
	}
	if seen {
		return nil
	}

	authorized, err := d.authorizeCommenter(ctx, comment.Author)
	if err != nil {
		return err
	}
	if !authorized {
		if err := d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot ignored comment %d from `%s`: `/gitmoot` commands require write, maintain, or admin repository permission.", comment.ID, comment.Author)); err != nil {
			return err
		}
		return d.markCommentSeen(ctx, pull, comment)
	}

	commands := parseCommentCommands(input, d.commentCommandParser())
	for sequence, parsed := range commands {
		if parsed.err != nil {
			ack, err := d.shouldAckMalformedCommand(ctx, parsed)
			if err != nil {
				return err
			}
			if !ack {
				d.logf("ignored unroutable mention in PR #%d comment %d: %v", pull.Number, comment.ID, parsed.err)
				continue
			}
			if err := d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot could not route comment %d: %v.", comment.ID, parsed.err)); err != nil {
				return err
			}
			continue
		}
		if err := d.handleCommand(ctx, pull, comment, sequence, parsed.command); err != nil {
			return err
		}
	}
	return d.markCommentSeen(ctx, pull, comment)
}

// handleIssueComment is the issue-side analogue of handleComment (#389). It
// reuses the same seen_comments dedup and authorize-commenter gate, but routes
// only `@<agent> ask …` commands: an `ask` needs no branch/HeadSHA, so plain
// issues carry no PR-specific actions (implement/review/merge/status/etc. are
// ignored on issues). Non-ask commands never mark the comment seen, so a later
// real ask in the same thread is still picked up.
func (d Daemon) handleIssueComment(ctx context.Context, issue github.Issue, comment github.IssueComment) error {
	input := prepareCommentCommandInput(comment.Body)
	if !input.addressed {
		return nil
	}

	seen, err := d.Store.HasCommentSeen(ctx, d.Repo.FullName(), comment.ID)
	if err != nil {
		return err
	}
	if seen {
		return nil
	}

	authorized, err := d.authorizeCommenter(ctx, comment.Author)
	if err != nil {
		return err
	}
	if !authorized {
		if err := d.ack(ctx, issue.Number, fmt.Sprintf("Gitmoot ignored comment %d from `%s`: `/gitmoot` commands require write, maintain, or admin repository permission.", comment.ID, comment.Author)); err != nil {
			return err
		}
		return d.markIssueCommentSeen(ctx, issue, comment)
	}

	commands := parseCommentCommands(input, d.commentCommandParser())
	handled := false
	for sequence, parsed := range commands {
		if parsed.err != nil {
			ack, err := d.shouldAckMalformedCommand(ctx, parsed)
			if err != nil {
				return err
			}
			if !ack {
				d.logf("ignored unroutable mention in issue #%d comment %d: %v", issue.Number, comment.ID, parsed.err)
				continue
			}
			if err := d.ack(ctx, issue.Number, fmt.Sprintf("Gitmoot could not route comment %d: %v.", comment.ID, parsed.err)); err != nil {
				return err
			}
			handled = true
			continue
		}
		if parsed.command.Action != "ask" {
			continue
		}
		if err := d.handleIssueAsk(ctx, issue, comment, sequence, parsed.command); err != nil {
			return err
		}
		handled = true
	}
	if !handled {
		return nil
	}
	return d.markIssueCommentSeen(ctx, issue, comment)
}

// handleIssueAsk enqueues a deduped `ask` job for an issue comment and posts an
// acknowledgement, mirroring the agent branch of handleCommand but with an
// issue-comment job id (so issue jobs never collide with PR jobs) and empty
// branch/HeadSHA.
func (d Daemon) handleIssueAsk(ctx context.Context, issue github.Issue, comment github.IssueComment, sequence int, command Command) error {
	// Validate is still load-bearing here for the empty-agent case
	// (`/gitmoot ask @ something` parses with Agent == ""), but it can never
	// return ErrUnsupportedAction: handleIssueComment filters to
	// Action == "ask" before dispatching, and "ask" is an allowed action. An
	// unrecognized action on an issue is dropped at that filter instead (#1355).
	if err := command.Validate(); err != nil {
		return d.ack(ctx, issue.Number, fmt.Sprintf("Gitmoot could not route comment %d: %v.", comment.ID, err))
	}
	agent, err := d.Store.GetAgent(ctx, command.Agent)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return d.ack(ctx, issue.Number, fmt.Sprintf("Gitmoot could not find subscribed reviewer `%s` for this repository.", command.Agent))
		}
		return err
	}
	allowed, err := d.Store.AgentCanAccessRepo(ctx, agent.Name, d.Repo.FullName())
	if err != nil {
		return err
	}
	if !allowed {
		return d.ack(ctx, issue.Number, fmt.Sprintf("Gitmoot reviewer `%s` is not allowed on `%s`.", agent.Name, d.Repo.FullName()))
	}
	if !hasCapability(agent.Capabilities, command.Action) {
		return d.ack(ctx, issue.Number, fmt.Sprintf("Gitmoot reviewer `%s` does not advertise `%s` capability.", agent.Name, command.Action))
	}

	job, created, err := d.enqueueJob(ctx, workflow.JobRequest{
		PolicyExempt: "auto-only",
		ID:           issueJobID(d.Repo, issue.Number, comment.ID, sequence, command.Agent, command.Action),
		Agent:        agent.Name,
		Action:       command.Action,
		Repo:         d.Repo.FullName(),
		PullRequest:  int(issue.Number),
		TaskID:       fmt.Sprintf("issue-%d-comment-%d", issue.Number, comment.ID),
		TaskTitle:    issue.Title,
		Sender:       comment.Author,
		Instructions: command.Instructions,
		Constraints: []string{
			"Respond using the gitmoot_result JSON contract.",
			"Keep the work scoped to answering the issue question.",
		},
	})
	if err != nil {
		return err
	}

	if created {
		if err := d.Store.AddJobEvent(ctx, db.JobEvent{
			JobID:   job.ID,
			Kind:    "routed",
			Message: fmt.Sprintf("routed from issue #%d comment %d by %s", issue.Number, comment.ID, comment.Author),
		}); err != nil {
			return err
		}
	}
	return d.ack(ctx, issue.Number, fmt.Sprintf("Gitmoot queued `%s` run `%s` for `%s`.", command.Action, job.ID, agent.Name))
}

func (d Daemon) handleRecoveryComment(ctx context.Context, pull github.PullRequest, comment github.IssueComment) error {
	input := prepareCommentCommandInput(comment.Body)
	if !input.addressed {
		return nil
	}

	seen, err := d.Store.HasCommentSeen(ctx, d.Repo.FullName(), comment.ID)
	if err != nil {
		return err
	}
	if seen {
		return nil
	}

	authorized, err := d.authorizeCommenter(ctx, comment.Author)
	if err != nil {
		return err
	}
	if !authorized {
		if err := d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot ignored comment %d from `%s`: `/gitmoot` commands require write, maintain, or admin repository permission.", comment.ID, comment.Author)); err != nil {
			return err
		}
		return d.markCommentSeen(ctx, pull, comment)
	}

	parsedCommands := parseCommentCommands(input, d.commentCommandParser())
	commands := make([]Command, 0, len(parsedCommands))
	for _, parsed := range parsedCommands {
		if parsed.err != nil {
			ack, err := d.shouldAckMalformedCommand(ctx, parsed)
			if err != nil {
				return err
			}
			if !ack {
				d.logf("ignored unroutable mention in recovery PR #%d comment %d: %v", pull.Number, comment.ID, parsed.err)
				continue
			}
			if err := d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot could not route comment %d: %v.", comment.ID, parsed.err)); err != nil {
				return err
			}
			return d.markCommentSeen(ctx, pull, comment)
		}
		commands = append(commands, parsed.command)
	}
	if len(commands) == 0 || !onlyJobRecoveryCommands(commands) {
		return nil
	}

	for sequence, command := range commands {
		if err := d.handleCommand(ctx, pull, comment, sequence, command); err != nil {
			return err
		}
	}
	return d.markCommentSeen(ctx, pull, comment)
}

// shouldAckMalformedCommand reports whether a malformed comment command should
// receive a public GitHub reply (#1380). Explicit /gitmoot commands always get
// a reply; bare @-mentions only get a reply when the mentioned name is a known
// agent in the store, so ordinary prose annotations like @Override never
// pollute threads with parser errors.
func (d Daemon) shouldAckMalformedCommand(ctx context.Context, parsed parsedCommentCommand) (bool, error) {
	fields := strings.Fields(strings.TrimSpace(parsed.line))
	if len(fields) == 0 {
		return false, nil
	}
	if fields[0] == "/gitmoot" {
		return true, nil
	}
	if !strings.HasPrefix(fields[0], "@") || len(fields[0]) <= 1 {
		return false, nil
	}
	name := mention.Clean(fields[0])
	if name == "" || d.Store == nil {
		return false, nil
	}
	if _, err := d.Store.GetAgent(ctx, name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (d Daemon) commentCommandParser() func(string) (Command, bool) {
	if d.parseCommentCommand != nil {
		return d.parseCommentCommand
	}
	return ParseCommand
}

func onlyJobRecoveryCommands(commands []Command) bool {
	for _, command := range commands {
		if command.Action != "retry" && command.Action != "cancel" && command.Action != "help" {
			return false
		}
	}
	return true
}

func (d Daemon) handleCommand(ctx context.Context, pull github.PullRequest, comment github.IssueComment, sequence int, command Command) error {
	if err := command.Validate(); err != nil {
		if errors.Is(err, ErrUnsupportedAction) {
			d.logf("comment %d on %s#%d addressed Gitmoot but names no known action, ignoring: %v",
				comment.ID, d.Repo.FullName(), pull.Number, err)
			return nil
		}
		return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot could not route comment %d: %v.", comment.ID, err))
	}
	switch command.Action {
	case "help":
		return d.handleHelpCommand(ctx, pull)
	case "status":
		return d.handleStatusCommand(ctx, pull, comment)
	case "merge":
		return d.handleMergeCommand(ctx, pull, comment)
	case "retry":
		return d.handleRetryCommand(ctx, pull, command)
	case "cancel":
		return d.handleCancelCommand(ctx, pull, command)
	}

	agent, err := d.Store.GetAgent(ctx, command.Agent)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot could not find subscribed reviewer `%s` for this repository.", command.Agent))
		}
		return err
	}
	allowed, err := d.Store.AgentCanAccessRepo(ctx, agent.Name, d.Repo.FullName())
	if err != nil {
		return err
	}
	if !allowed {
		return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot reviewer `%s` is not allowed on `%s`.", agent.Name, d.Repo.FullName()))
	}
	if !hasCapability(agent.Capabilities, command.Action) {
		return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot reviewer `%s` does not advertise `%s` capability.", agent.Name, command.Action))
	}

	if command.Action == "review" {
		fullRequested, trimmedInstructions := consumeCommentFullReviewFlag(command.Instructions)
		if fullRequested {
			command.Instructions = trimmedInstructions
		} else if d.Workflow != nil {
			if standing, ok := d.Workflow.CheckStandingBaseMergeObjection(ctx, d.Repo.FullName(), int(pull.Number), pull.BaseRef, pull.HeadSHA, db.DefaultReviewPurpose); ok {
				return d.ack(ctx, pull.Number, formatStandingObjectionComment(agent.Name, pull.HeadSHA, standing))
			}
		}
	}

	var filtered []db.JobEvent
	if command.Action == "review" && d.FilterReviewText != nil {
		text, events, err := d.FilterReviewText(ctx, d.Repo.FullName(), command.Instructions)
		if err != nil {
			// The reason can name host paths, so only the log gets it.
			d.logf("comment %d on %s#%d: %v", comment.ID, d.Repo.FullName(), pull.Number, err)
			return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot did not queue the review for `%s`: this repository's privacy settings could not be applied to the request.", agent.Name))
		}
		command.Instructions, filtered = text, events
	}

	ref, err := d.commentTaskRef(ctx, pull, comment)
	if err != nil {
		return err
	}
	job, created, err := d.enqueueJob(ctx, workflow.JobRequest{
		PolicyExempt: "auto-only",
		ID:           jobID(d.Repo, pull.Number, comment.ID, sequence, command.Agent, command.Action),
		Agent:        agent.Name,
		Action:       command.Action,
		Repo:         d.Repo.FullName(),
		Branch:       pull.HeadRef,
		PullRequest:  int(pull.Number),
		HeadSHA:      pull.HeadSHA,
		GoalID:       ref.goalID,
		TaskID:       ref.id,
		TaskTitle:    ref.title,
		Sender:       comment.Author,
		Instructions: command.Instructions,
		Constraints: []string{
			"Respond using the gitmoot_result JSON contract.",
			"Keep the work scoped to the pull request and requested action.",
		},
		RequiredEvents: filtered,
	})
	if err != nil {
		return err
	}

	if created {
		if err := d.Store.AddJobEvent(ctx, db.JobEvent{
			JobID:   job.ID,
			Kind:    "routed",
			Message: fmt.Sprintf("routed from PR #%d comment %d by %s", pull.Number, comment.ID, comment.Author),
		}); err != nil {
			return err
		}
	}
	return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot queued `%s` run `%s` for `%s`.", command.Action, job.ID, agent.Name))
}

func consumeCommentFullReviewFlag(instructions string) (bool, string) {
	trimmed := strings.TrimSpace(instructions)
	if trimmed == "--full" {
		return true, ""
	}
	if strings.HasPrefix(trimmed, "--full") {
		rest := trimmed[len("--full"):]
		if len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n' || rest[0] == '\r') {
			return true, strings.TrimSpace(rest)
		}
	}
	return false, instructions
}

func formatStandingObjectionComment(agentName, headSHA string, standing workflow.StandingBaseMergeObjection) string {
	shortHead := strings.TrimSpace(headSHA)
	if len(shortHead) > 12 {
		shortHead = shortHead[:12]
	}
	shortPrior := strings.TrimSpace(standing.PriorHead)
	if len(shortPrior) > 12 {
		shortPrior = shortPrior[:12]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Gitmoot skipped a new review at `%s`: this head only merged the base branch with no own changes since `%s`, where blocking `changes_requested` run `%s` still stands (%d open blocking finding(s)).\n",
		shortHead, shortPrior, standing.Job.ID, len(standing.FormattedList))
	for _, finding := range standing.FormattedList {
		fmt.Fprintf(&b, "- %s\n", finding)
	}
	fmt.Fprintf(&b, "\nFix the open findings first, or comment `/gitmoot %s review --full` to force a fresh review.", agentName)
	return b.String()
}

func (d Daemon) handleHelpCommand(ctx context.Context, pull github.PullRequest) error {
	lines := []string{
		fmt.Sprintf("Gitmoot help for `%s` PR #%d:", d.Repo.FullName(), pull.Number),
		"- `/gitmoot help`",
		"- `/gitmoot status`",
		"- `/gitmoot retry <job-id>`",
		"- `/gitmoot cancel <job-id>`",
		"- `/gitmoot merge`",
	}
	agents, err := d.Store.ListAgents(ctx)
	if err != nil {
		return err
	}
	allowed := []string{}
	for _, agent := range agents {
		canAccess, err := d.Store.AgentCanAccessRepo(ctx, agent.Name, d.Repo.FullName())
		if err != nil {
			return err
		}
		if !canAccess {
			continue
		}
		caps := strings.Join(agent.Capabilities, ",")
		if caps == "" {
			caps = "none"
		}
		allowed = append(allowed, fmt.Sprintf("- `%s`: %s", agent.Name, caps))
	}
	if len(allowed) == 0 {
		lines = append(lines, "- reviewers: none allowed for this repo")
	} else {
		lines = append(lines, "- reviewers:")
		lines = append(lines, allowed...)
		lines = append(lines, "- reviewer command: `/gitmoot <reviewer> <review|ask> <instructions>`")
	}
	return d.ack(ctx, pull.Number, strings.Join(lines, "\n"))
}

func (d Daemon) handleRetryCommand(ctx context.Context, pull github.PullRequest, command Command) error {
	if err := d.validateJobCommandScope(ctx, pull, command.JobID); err != nil {
		return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot could not retry job `%s`: %v.", command.JobID, err))
	}
	job, err := workflow.RetryJob(ctx, d.Store, command.JobID)
	if err != nil {
		return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot could not retry job `%s`: %v.", command.JobID, err))
	}
	return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot queued retry for job `%s`.", job.ID))
}

func (d Daemon) handleCancelCommand(ctx context.Context, pull github.PullRequest, command Command) error {
	if err := d.validateJobCommandScope(ctx, pull, command.JobID); err != nil {
		return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot could not cancel job `%s`: %v.", command.JobID, err))
	}
	job, err := workflow.CancelJob(ctx, d.Store, command.JobID)
	if err != nil {
		return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot could not cancel job `%s`: %v.", command.JobID, err))
	}
	return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot cancelled job `%s`.", job.ID))
}

func (d Daemon) validateJobCommandScope(ctx context.Context, pull github.PullRequest, jobID string) error {
	job, err := d.Store.GetJob(ctx, jobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("job not found")
		}
		return err
	}
	payload, err := workflowPayload(job)
	if err != nil {
		return err
	}
	if payload.Repo != d.Repo.FullName() || int64(payload.PullRequest) != pull.Number {
		return fmt.Errorf("job belongs to %s PR #%d", payload.Repo, payload.PullRequest)
	}
	return nil
}

func (d Daemon) handleStatusCommand(ctx context.Context, pull github.PullRequest, comment github.IssueComment) error {
	ref, err := d.commentTaskRef(ctx, pull, comment)
	if err != nil {
		return err
	}
	statusTaskID := ""
	lines := []string{fmt.Sprintf("Gitmoot status for PR #%d:", pull.Number)}
	if task, err := d.Store.GetTask(ctx, ref.id); err == nil {
		statusTaskID = task.ID
		lines = append(lines, fmt.Sprintf("- pr: `%s` `%s`", task.ID, task.State))
		if strings.TrimSpace(task.Branch) != "" {
			lines = append(lines, fmt.Sprintf("- branch: `%s`", task.Branch))
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		lines = append(lines, fmt.Sprintf("- pr: `%s` not registered", ref.id))
	} else {
		return err
	}
	if strings.TrimSpace(pull.HeadSHA) != "" {
		lines = append(lines, fmt.Sprintf("- head: `%s`", pull.HeadSHA))
	}
	counts, err := d.jobStateCounts(ctx, pull, statusTaskID)
	if err != nil {
		return err
	}
	lines = append(lines, "- jobs: "+formatJobCounts(counts))
	if gate, err := d.Store.GetMergeGate(ctx, d.Repo.FullName(), pull.Number); err == nil {
		lines = append(lines, fmt.Sprintf("- merge_gate: `%s` %s", gate.State, strings.TrimSpace(gate.Reason)))
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return d.ack(ctx, pull.Number, strings.Join(lines, "\n"))
}

type ambiguousMergeCommandTasksError struct {
	repo    string
	taskIDs []string
}

func (e *ambiguousMergeCommandTasksError) Error() string {
	return fmt.Sprintf("ambiguous merge-command tasks for %s: %s",
		e.repo, strings.Join(e.taskIDs, ", "))
}

// lookupMergeCommandTask extends ordinary branch routing for branchless local
// review tasks. Their stable id carries the PR number; the merge gate still
// revalidates the current head and exact-head approval before any merge.
func (d Daemon) lookupMergeCommandTask(ctx context.Context, pull github.PullRequest) (db.Task, error) {
	repo := d.Repo.FullName()
	if !d.pullRequestHeadIsLocal(pull) {
		d.logf("task resolution refused for %s#%d: reason=fork_head repo=%q head_repo=%q head_ref=%q",
			repo, pull.Number, repo, pull.HeadRepoFullName, pull.HeadRef)
		return db.Task{}, sql.ErrNoRows
	}
	task, err := d.lookupPullRequestTask(ctx, repo, pull.HeadRef)
	if err == nil || !errors.Is(err, sql.ErrNoRows) || errors.Is(err, errTaskRepoMismatch) {
		return task, err
	}
	tasks, listErr := d.Store.ListTasksByRepo(ctx, d.Repo.FullName())
	if listErr != nil {
		return db.Task{}, listErr
	}
	candidates := make([]db.Task, 0, 1)
	for _, candidate := range tasks {
		if strings.TrimSpace(candidate.Branch) != "" {
			continue
		}
		if candidate.State != string(workflow.TaskReadyToMerge) &&
			candidate.State != string(workflow.TaskAwaitingHumanMerge) {
			continue
		}
		number, ok := workflow.ReviewRecordPRNumber(candidate.ID)
		if ok && number == pull.Number {
			candidates = append(candidates, candidate)
		}
	}
	switch len(candidates) {
	case 0:
		d.logf("task resolution refused for %s#%d: reason=no_task_for_branch repo=%q head_repo=%q head_ref=%q",
			repo, pull.Number, repo, pull.HeadRepoFullName, pull.HeadRef)
		return db.Task{}, sql.ErrNoRows
	case 1:
		return candidates[0], nil
	default:
		ids := make([]string, 0, len(candidates))
		for _, candidate := range candidates {
			ids = append(ids, candidate.ID)
		}
		return db.Task{}, &ambiguousMergeCommandTasksError{
			repo: repo, taskIDs: ids,
		}
	}
}

func (d Daemon) handleMergeCommand(ctx context.Context, pull github.PullRequest, comment github.IssueComment) error {
	if d.Workflow == nil {
		return d.ack(ctx, pull.Number, "Gitmoot cannot merge this PR because the workflow engine is not configured.")
	}
	task, err := d.lookupMergeCommandTask(ctx, pull)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot cannot merge PR #%d because branch `%s` is not registered as a PR.", pull.Number, pull.HeadRef))
		}
		var ambiguous *ambiguousMergeCommandTasksError
		if errors.As(err, &ambiguous) {
			return d.ack(ctx, pull.Number, fmt.Sprintf(
				"Gitmoot cannot merge PR #%d because multiple branchless PR records match it: `%s`. Gitmoot cannot pick which record owns the pull request, so merge PR #%d from GitHub.",
				pull.Number, strings.Join(ambiguous.taskIDs, "`, `"), pull.Number))
		}
		return err
	}
	if task.State == string(workflow.TaskMerged) {
		return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot merged PR #%d.", pull.Number))
	}
	if task.State != string(workflow.TaskReadyToMerge) && task.State != string(workflow.TaskAwaitingHumanMerge) {
		return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot cannot merge PR #%d because PR `%s` is `%s`, not `%s` or `%s`.", pull.Number, task.ID, task.State, workflow.TaskReadyToMerge, workflow.TaskAwaitingHumanMerge))
	}
	// merge_rule is enforced against the PR implementer's recorded acting role
	// (`gitmoot job record --acting-role`); an unattributed PR stays allowed.
	actingOrgRole, err := d.Store.PullRequestActingRole(ctx, d.Repo.FullName(), int(pull.Number))
	if err != nil {
		return err
	}
	reviewers, err := d.workflowReviewers(ctx)
	if err != nil {
		return err
	}
	decision, err := d.Workflow.HandlePullRequestReadyToMergeDecision(ctx, workflow.PullRequestEvent{
		Repo:                    d.Repo.FullName(),
		Branch:                  firstNonEmpty(task.Branch, pull.HeadRef),
		PullRequest:             int(pull.Number),
		PullRequestDraft:        pull.Draft,
		PullRequestDraftUnknown: pull.DraftUnknown,
		HeadSHA:                 pull.HeadSHA,
		GoalID:                  task.GoalID,
		TaskID:                  task.ID,
		TaskTitle:               task.Title,
		LeadAgent:               "github",
		Sender:                  comment.Author,
		RequiredReviewers:       reviewers,
		ActingOrgRole:           actingOrgRole,
		HumanMergeRequested:     true,
	})
	// The gate just evaluated this head and may have published a
	// gitmoot/merge-gate status on it (#2654). With auto-merge off the marker
	// pass had recorded the head `cleared`, which skips it on every later poll,
	// so a "pending CI" status written by this request would stay pending forever
	// after CI went green. Recording `observed` makes the next marker pass read
	// the head again: where the gate does not own the decision it resolves our
	// pending status (#2148); where it does, `observed` is what the marker pass
	// itself records for a head carrying a gate verdict.
	if head := strings.TrimSpace(pull.HeadSHA); head != "" {
		d.recordMergeGateStatusObservation(ctx, pull.Number, head, mergeGateStatusObserved)
	}
	if err != nil {
		var blocked workflow.BlockedError
		if errors.As(err, &blocked) {
			return d.ack(ctx, pull.Number, d.mergeCommandRefusal(pull.Number, blocked.Reason, true))
		}
		return err
	}
	task, err = d.Store.GetTask(ctx, task.ID)
	if err != nil {
		return err
	}
	if task.State == string(workflow.TaskMerged) {
		return d.ack(ctx, pull.Number, fmt.Sprintf("Gitmoot merged PR #%d.", pull.Number))
	}
	return d.ack(ctx, pull.Number, d.mergeCommandRefusal(pull.Number, decision.Reason.Render(), false))
}

func (d Daemon) mergeCommandRefusal(pullRequest int64, reason string, taskBlocked bool) string {
	reason = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(reason), "."))
	if reason == "" {
		reason = "the merge gate did not report a reason; inspect `/gitmoot status` and daemon logs"
	}
	summary := fmt.Sprintf("Gitmoot did not merge PR #%d.", pullRequest)
	if taskBlocked {
		summary = fmt.Sprintf("Gitmoot did not merge PR #%d; the PR is now `blocked`.", pullRequest)
	}
	message := fmt.Sprintf("%s\n\nCause: %s.", summary, reason)
	if d.AutoMergeEnabled != nil && !d.AutoMergeEnabled(d.Repo.FullName()) {
		message += "\n\nNote: `merge_gate.auto_merge = false`, so no prior `gitmoot/merge-gate` marker was expected. Its absence does not mean the gate passed; this explicit `/gitmoot merge` request ran the gate now."
	}
	return message
}

func (d Daemon) jobStateCounts(ctx context.Context, pull github.PullRequest, taskID string) (map[string]int, error) {
	// Only rows whose payload names this repo and pull request are counted, and
	// ListJobsForPull keeps every such row (#3073).
	jobs, err := d.Store.ListJobsForPull(ctx, d.Repo.FullName(), int64(pull.Number))
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, job := range jobs {
		payload, err := workflowPayload(job)
		if err != nil {
			return nil, err
		}
		if payload.Repo != d.Repo.FullName() || payload.PullRequest != int(pull.Number) {
			continue
		}
		if strings.TrimSpace(taskID) != "" && strings.TrimSpace(payload.TaskID) != "" && payload.TaskID != taskID {
			continue
		}
		state := strings.TrimSpace(job.State)
		if state == "" {
			state = "unknown"
		}
		counts[state]++
	}
	return counts, nil
}

func workflowPayload(job db.Job) (workflow.JobPayload, error) {
	var payload workflow.JobPayload
	if strings.TrimSpace(job.Payload) == "" {
		return payload, nil
	}
	if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
		return workflow.JobPayload{}, fmt.Errorf("parse job payload %q: %w", job.ID, err)
	}
	return payload, nil
}

func formatJobCounts(counts map[string]int) string {
	states := []string{
		string(workflow.JobQueued),
		string(workflow.JobRunning),
		string(workflow.JobSucceeded),
		string(workflow.JobFailed),
		string(workflow.JobBlocked),
		string(workflow.JobCancelled),
	}
	parts := make([]string, 0, len(states))
	for _, state := range states {
		parts = append(parts, fmt.Sprintf("%s=%d", state, counts[state]))
	}
	return strings.Join(parts, " ")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (d Daemon) commentTaskRef(ctx context.Context, pull github.PullRequest, comment github.IssueComment) (workflowTaskRef, error) {
	ref := workflowTaskRef{
		id:     fmt.Sprintf("pr-%d-comment-%d", pull.Number, comment.ID),
		title:  pull.Title,
		branch: pull.HeadRef,
	}
	task, err := d.lookupPolledPullRequestTask(ctx, pull)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ref, nil
		}
		return workflowTaskRef{}, err
	}
	ref.id = task.ID
	ref.goalID = task.GoalID
	ref.title = task.Title
	if task.Branch != "" {
		ref.branch = task.Branch
	}
	return ref, nil
}

func (d Daemon) authorizeCommenter(ctx context.Context, author string) (bool, error) {
	if strings.TrimSpace(author) == "" {
		return false, nil
	}
	permission, err := d.GitHub.GetUserPermission(ctx, d.Repo, author)
	if err != nil {
		return false, err
	}
	return hasWritePermission(permission.Permission), nil
}

func hasWritePermission(permission string) bool {
	switch permission {
	case "admin", "maintain", "write":
		return true
	default:
		return false
	}
}

// commentEnqueueMailbox is the mailbox the PR-comment producer enqueues through.
//
// It is a named seam rather than an inline construction so the property that
// collided in #2186 can be asserted directly: the engine's config-bearing
// resolvers ARE inherited (the pool resolver was silently dropped by a
// three-field copy list, round 4).
func (d Daemon) commentEnqueueMailbox() workflow.Mailbox {
	if d.Workflow == nil {
		return workflow.NewMailbox(d.Store)
	}
	return d.Workflow.EnqueueMailbox()
}

func (d Daemon) enqueueJob(ctx context.Context, request workflow.JobRequest) (db.Job, bool, error) {
	existing, err := d.Store.GetJob(ctx, request.ID)
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return db.Job{}, false, err
	}
	// #2186 round 4: take the ENGINE'S OWN mailbox rather than rebuilding one and
	// forwarding fields by name. The old three-field copy list silently dropped
	// ReviewModelPool, so this producer enqueued reviews resolved against the
	// wrong config home - and because the built-in router settings seed a default
	// pool, the result was a plausible-but-wrong pool with no advisory, which is
	// worse than the empty pool that announced itself.
	//
	// A nil Workflow keeps the previous unconfigured construction: this path must
	// enqueue even on a daemon with no engine wired.
	job, err := d.commentEnqueueMailbox().Enqueue(ctx, request)
	return job, true, err
}

func (d Daemon) markCommentSeen(ctx context.Context, pull github.PullRequest, comment github.IssueComment) error {
	_, err := d.Store.MarkCommentSeenIfNew(ctx, db.Comment{
		RepoFullName: d.Repo.FullName(),
		CommentID:    comment.ID,
		PullRequest:  pull.Number,
		Body:         comment.Body,
	})
	return err
}

func (d Daemon) markIssueCommentSeen(ctx context.Context, issue github.Issue, comment github.IssueComment) error {
	_, err := d.Store.MarkCommentSeenIfNew(ctx, db.Comment{
		RepoFullName: d.Repo.FullName(),
		CommentID:    comment.ID,
		PullRequest:  issue.Number,
		Body:         comment.Body,
	})
	return err
}

func (d Daemon) ack(ctx context.Context, issueNumber int64, body string) error {
	_, err := d.GitHub.PostIssueComment(ctx, d.Repo, issueNumber, body)
	return err
}

type workflowTaskRef struct {
	id     string
	goalID string
	title  string
	branch string
}

func hasCapability(capabilities []string, target string) bool {
	for _, capability := range capabilities {
		if capability == target {
			return true
		}
	}
	return false
}

func jobID(repo github.Repository, pullNumber, commentID int64, sequence int, agent, action string) string {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(repo.FullName()))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(strconv.FormatInt(pullNumber, 10)))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(strconv.FormatInt(commentID, 10)))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(strconv.Itoa(sequence)))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(agent))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(action))
	return "pr-comment-" + strconv.FormatUint(hash.Sum64(), 36)
}

// issueJobID is the issue-comment analogue of jobID. It hashes the same fields
// (repo + issue number + comment id + sequence + agent + action) but emits an
// `issue-comment-` prefix so an issue ask job never collides with a PR-comment
// job, even for the same numbers.
func issueJobID(repo github.Repository, issueNumber, commentID int64, sequence int, agent, action string) string {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(repo.FullName()))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(strconv.FormatInt(issueNumber, 10)))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(strconv.FormatInt(commentID, 10)))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(strconv.Itoa(sequence)))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(agent))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(action))
	return "issue-comment-" + strconv.FormatUint(hash.Sum64(), 36)
}
