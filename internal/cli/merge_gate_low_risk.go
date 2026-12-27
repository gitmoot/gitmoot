package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/jev"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// lowRiskClassifierRetryAfter is how long a classifier failure recorded for a
// head is reused before the low-risk gate asks the classifier again. Until
// then the head stays level 3 (leave open) without a new model call per poll.
const lowRiskClassifierRetryAfter = time.Hour

// lowRiskPostMergeReviewEventKind marks the task once its level-2 post-merge
// review was requested, so daemon retries and restarts never request it twice.
const lowRiskPostMergeReviewEventKind = "low_risk_post_merge_review_requested"

// lowRiskPostMergeReviewOwedEventKind records a level-2 post-merge review that
// could not be requested automatically and is owed by a seat.
const lowRiskPostMergeReviewOwedEventKind = "low_risk_post_merge_review_owed"

// lowRiskReviewLevelGitHub is the gate's client: on top of the decider's
// calls it reads the head's statuses to reconcile the review-level status.
type lowRiskReviewLevelGitHub interface {
	reviewLevelGitHubClient
	GetCombinedStatus(ctx context.Context, repo github.Repository, ref string) (github.CombinedStatus, error)
}

// daemonLowRiskReviewLevel binds lowRiskReviewLevel to the daemon's GitHub
// client, the configured JEV key and the wall clock.
func daemonLowRiskReviewLevel(resolvedHome string, gh lowRiskReviewLevelGitHub) func(ctx context.Context, repo string, pr int, headSHA string) (reviewlevel.Decision, error) {
	home := rawHomeFromResolved(resolvedHome)
	return func(ctx context.Context, repo string, pr int, headSHA string) (reviewlevel.Decision, error) {
		judge := func() reviewlevel.Judge { return newReviewLevelJudge(reviewLevelAPIKey(ctx, home)) }
		return lowRiskReviewLevel(home, gh, judge, time.Now)(ctx, repo, pr, headSHA)
	}
}

// rawHomeFromResolved turns the daemon gate's RESOLVED <home>/.gitmoot root
// (the #459 convention for daemonMergeGate.Home) back into the --home value
// that pathsFromFlag, withStore and requestReview expect, so the low-risk paths
// read and write the real review-levels.jsonl, keychain and org config.
func rawHomeFromResolved(home string) string {
	home = strings.TrimSpace(home)
	if home != "" && filepath.Base(filepath.Clean(home)) == config.DirName {
		return filepath.Dir(filepath.Clean(home))
	}
	return home
}

// lowRiskReviewLevel is the PolicyMergeGate.ReviewLevel hook for repos with
// auto_merge = "low_risk". A level configured for the repository
// ([repos."owner/repo".review] level) is the decision, recorded once per head.
// Otherwise it reuses the newest decision recorded for the exact head in
// review-levels.jsonl and otherwise classifies that head exactly as
// `gitmoot review level` does, recording the result in the same log and status.
// Either way the decision goes through settleReviewLevel, so the gate never
// sees a level below an earlier real judgement of the pull request, including
// one recorded while this head was being classified; an unreadable log is
// level 3 without classifying.
func lowRiskReviewLevel(home string, gh lowRiskReviewLevelGitHub, judge func() reviewlevel.Judge, now func() time.Time) func(ctx context.Context, repo string, pr int, headSHA string) (reviewlevel.Decision, error) {
	return func(ctx context.Context, repoName string, pr int, headSHA string) (reviewlevel.Decision, error) {
		headSHA = strings.ToLower(strings.TrimSpace(headSHA))
		repo, err := github.ParseRepository(repoName)
		if err != nil {
			return reviewlevel.Decision{}, err
		}
		// settle records the decision under the record lock and makes the
		// head's status match it, so a failed status write, or a status
		// another writer replaced, is corrected on the next poll whatever the
		// audit record says. A configured level that could not be recorded
		// is not published.
		settle := func(fresh reviewlevel.Decision, dedupe bool) reviewlevel.Decision {
			decision, _, publish, err := settleReviewLevel(home, repo.FullName(), pr, fresh, now(), dedupe)
			if err != nil {
				log.Printf("low-risk merge gate: could not save review level for %s#%d: %v", repo.FullName(), pr, err)
			}
			if !publish {
				return decision
			}
			publishLowRiskReviewLevel(ctx, gh, home, repo, pr, decision)
			return decision
		}
		// The level and background_paths come from one config snapshot.
		configured, err, background, backgroundErr := configuredReviewLevelSettings(home, repo.FullName())
		if err != nil {
			log.Printf("low-risk merge gate: ignoring the configured review level for %s#%d: %v", repo.FullName(), pr, err)
		}
		if configured != "" {
			// Recorded once per head: settleReviewLevel skips a matching
			// configured record under the record lock. The status is
			// reconciled with GitHub on every poll, apart from the record.
			input := reviewlevel.Input{Repo: repo.FullName(), PR: pr, HeadSHA: headSHA, ConfiguredLevel: configured}
			return settle(reviewlevel.Decide(ctx, nil, jev.DefaultModel, input), true), nil
		}
		history, err := reviewLevelHistory(home, repoName, pr)
		if err != nil {
			return reviewLevelHistoryUnreadable(reviewlevel.Decision{HeadSHA: headSHA}, err), nil
		}
		// A configured level recorded earlier is not reused once the setting
		// is gone: the head is judged by the normal rules. Nor is a
		// background_paths level: it stands only while the current globs
		// still cover the head, so it is decided again (no JEV call while
		// they do), and the earlier record still holds the ratchet. A cached
		// level 1 is reused only after the current globs are checked: ones
		// added since may cover the head, which needs its review after merge.
		entry, found := latestJudgedEntryAtHead(history, headSHA)
		reuse := found && entry.Source != reviewlevel.SourceBackgroundPaths &&
			!(failedClosed(entry.Source) && reviewLevelEntryAge(entry, now()) >= lowRiskClassifierRetryAfter)
		if reuse && (entry.Level != reviewlevel.LevelNoReview || len(background) == 0) {
			// A level recorded before the ratchet existed, or before a higher
			// one was recorded, is raised and recorded once.
			return settle(entry.Decision, true), nil
		}
		redecided := found && entry.Source == reviewlevel.SourceBackgroundPaths
		pull, err := gh.GetPullRequest(ctx, repo, int64(pr))
		if err != nil {
			return reviewlevel.Decision{}, err
		}
		if !strings.EqualFold(strings.TrimSpace(pull.HeadSHA), headSHA) {
			return reviewlevel.Decision{}, fmt.Errorf("head moved to %s before classification", strings.TrimSpace(pull.HeadSHA))
		}
		files, err := gh.ListPullRequestFiles(ctx, repo, int64(pr))
		if err != nil {
			return reviewlevel.Decision{}, err
		}
		// The file list has no head or base of its own: re-read the pull
		// request so the diff judged is the comparison of headSHA.
		after, err := gh.GetPullRequest(ctx, repo, int64(pr))
		if err != nil {
			return reviewlevel.Decision{}, err
		}
		if moved := reviewLevelComparisonMoved(pull, after); moved != "" {
			return reviewlevel.Decision{}, fmt.Errorf("comparison %s during classification", moved)
		}
		input := newReviewLevelInput(repo, pr, pull.Title, headSHA)
		var allowedJudge func() reviewlevel.Judge
		input.Files, allowedJudge = reviewLevelFiles(home, repo.FullName(), files, judge)
		input.BackgroundPaths = background
		if backgroundErr != nil {
			log.Printf("low-risk merge gate: ignoring the configured background_paths for %s#%d: %v", repo.FullName(), pr, backgroundErr)
		}
		if reuse {
			// The cached level 1 stands unless the current globs decide
			// the head without JEV.
			if decision, ok := reviewlevel.DecideWithoutJudge(input); ok {
				return settle(decision, false), nil
			}
			return settle(entry.Decision, true), nil
		}
		judgeInstance := allowedJudge()
		if _, refused := judgeInstance.(refusingJudge); !refused {
			input.LookupAnswer = func(digest string) (jev.Response, bool) {
				return lookupRecordedReviewLevelAnswer(home, repo.FullName(), pr, digest)
			}
		}
		decision := reviewlevel.Decide(ctx, judgeInstance, reviewLevelModel, input)
		// A background_paths level is decided again on every poll; it is
		// recorded again only when it changes.
		return settle(decision, decision.AnswerReused || (redecided && decision.Source == reviewlevel.SourceBackgroundPaths && decision.Level == entry.Level)), nil
	}
}

// publishLowRiskReviewLevel makes the review-level status on the head say what
// the gate decided. It reconciles against the status GitHub shows now rather
// than against the audit log or a record of this process's own writes: another
// writer (`gitmoot review level`) can have replaced it, and a write that failed
// is retried on the next poll. An unreadable status is written. When another
// pull request at the head cannot be read and could change the status, the
// status is left as it is.
func publishLowRiskReviewLevel(ctx context.Context, gh lowRiskReviewLevelGitHub, home string, repo github.Repository, pr int, decision reviewlevel.Decision) {
	shown, shownPR, err := sharedHeadReviewLevel(ctx, gh, home, repo, pr, decision)
	if err != nil {
		log.Printf("low-risk merge gate: skipping %s status for %s#%d: %v", workflow.GitmootReviewLevelContext, repo.FullName(), pr, err)
		return
	}
	// The state comes from the same rule `review level` posts (#2908): a level-3
	// head is pending until a tested approval of the shown pull request settles
	// there. Writing success here would undo that on every poll.
	state, description := reviewLevelStatus(ctx, home, repo.FullName(), shownPR, shown)
	if current, err := gh.GetCombinedStatus(ctx, repo, decision.HeadSHA); err == nil {
		for _, status := range current.Statuses {
			if status.Context != workflow.GitmootReviewLevelContext {
				continue
			}
			// The combined status carries the newest status per context.
			if status.State == state && status.Description == description {
				return
			}
			break
		}
	}
	if _, err := gh.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo: repo, SHA: decision.HeadSHA, State: state,
		Context: workflow.GitmootReviewLevelContext, Description: description,
	}); err != nil {
		log.Printf("low-risk merge gate: could not post %s status for %s#%d: %v", workflow.GitmootReviewLevelContext, repo.FullName(), pr, err)
	}
}

// sharedHeadReviewLevel is the decision whose status the head shows. GitHub
// keeps one status per repository, head and context, while decisions are per
// pull request, so pull requests sharing a head would each overwrite the
// other's advice. The head shows the strictest current decision among the
// open pull requests of the repository at that head, this one's included;
// ties go to the lowest pull request number, so every poll of every pull
// request at the head converges on one status.
//
// Another pull request's decision at the head is its newest judged record
// there (judgedEntryAtHead, the record its own gate reuses). It counts while
// GitHub shows the pull request open at the head; one that left the head and
// came back counts again with that record. Candidates that could outrank this
// decision are visited strictest first, then by number, and the first one
// confirmed open at the head wins. When a lookup fails before a winner is
// confirmed, it returns the contextual error and the caller logs it and leaves
// the status alone: an unknown neither replaces a stricter status nor restores
// a stale one. A configured decision is shown as is, since the policy covers
// every pull request of the repository. An unreadable record leaves this pull
// request's decision. shownPR is the pull request whose decision is shown:
// approval at the head is judged for that pull request (#2908), so a sibling's
// approval never greens a stricter pull request's status.
func sharedHeadReviewLevel(ctx context.Context, gh reviewLevelGitHubClient, home string, repo github.Repository, pr int, decision reviewlevel.Decision) (shown reviewlevel.Decision, shownPR int, err error) {
	if decision.Source == reviewlevel.SourceConfig {
		return decision, pr, nil
	}
	atHead := map[int]reviewLevelLogEntry{}
	err = scanReviewLevelLog(home, func(entry reviewLevelLogEntry) {
		if entry.PR != pr && strings.EqualFold(strings.TrimSpace(entry.Repo), repo.FullName()) && judgedEntryAtHead(entry, decision.HeadSHA) {
			atHead[entry.PR] = entry
		}
	})
	if err != nil {
		return decision, pr, nil
	}
	compare := func(aPR int, aLevel string, bPR int, bLevel string) int {
		if c := cmp.Compare(reviewlevel.Rank(bLevel), reviewlevel.Rank(aLevel)); c != 0 {
			return c
		}
		return cmp.Compare(aPR, bPR)
	}
	var candidates []int
	for other, entry := range atHead {
		if compare(other, entry.Level, pr, decision.Level) < 0 {
			candidates = append(candidates, other)
		}
	}
	slices.SortFunc(candidates, func(a, b int) int {
		return compare(a, atHead[a].Level, b, atHead[b].Level)
	})
	for _, other := range candidates {
		pull, err := gh.GetPullRequest(ctx, repo, int64(other))
		if err != nil {
			return decision, pr, fmt.Errorf("read sibling pull request #%d: %w", other, err)
		}
		if strings.EqualFold(pull.State, "open") && strings.EqualFold(strings.TrimSpace(pull.HeadSHA), decision.HeadSHA) {
			return atHead[other].Decision, other, nil
		}
	}
	return decision, pr, nil
}

// failedClosed reports a recorded level 3 that judged nothing; the gate asks
// again after lowRiskClassifierRetryAfter.
func failedClosed(source string) bool {
	switch strings.TrimSpace(source) {
	case "classifier_error", "classifier_unavailable":
		return true
	default:
		return false
	}
}

func reviewLevelEntryAge(entry reviewLevelLogEntry, now time.Time) time.Duration {
	at, err := time.Parse(time.RFC3339, entry.Time)
	if err != nil {
		return lowRiskClassifierRetryAfter
	}
	return now.Sub(at)
}

// latestReviewLevelEntryAtHead returns the newest recorded decision at exactly
// headSHA.
func latestReviewLevelEntryAtHead(history []reviewLevelLogEntry, headSHA string) (reviewLevelLogEntry, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(history[i].HeadSHA), headSHA) {
			return history[i], true
		}
	}
	return reviewLevelLogEntry{}, false
}

// latestJudgedEntryAtHead is latestReviewLevelEntryAtHead without configured
// levels: a configured record says what the setting was, not how the head
// is judged once the setting is gone.
func latestJudgedEntryAtHead(history []reviewLevelLogEntry, headSHA string) (reviewLevelLogEntry, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		if judgedEntryAtHead(history[i], headSHA) {
			return history[i], true
		}
	}
	return reviewLevelLogEntry{}, false
}

// judgedEntryAtHead reports whether entry judged exactly headSHA: it is at
// that head and is not a configured level.
func judgedEntryAtHead(entry reviewLevelLogEntry, headSHA string) bool {
	return entry.Source != reviewlevel.SourceConfig && strings.EqualFold(strings.TrimSpace(entry.HeadSHA), headSHA)
}

// requestLowRiskPostMergeReview requests the AGENTS.md level-2 background
// review after a low-risk auto-merge. It is idempotent: the task event marks a
// completed request, and the review-request claim (repo, PR, head, post-merge
// purpose) attaches a repeated request to the existing job. When no role can be
// resolved, or the request fails, the obligation is recorded on the task.
func (g daemonMergeGate) requestLowRiskPostMergeReview(ctx context.Context, request workflow.MergeRequest, decision workflow.MergeDecision) {
	if decision.ReviewLevel != reviewlevel.LevelBackground || g.Store == nil {
		return
	}
	// The head that actually merged, not the task payload's recorded head.
	head := strings.ToLower(strings.TrimSpace(decision.MergedHeadSHA))
	if head == "" {
		head = strings.ToLower(strings.TrimSpace(request.HeadSHA))
	}
	taskID := strings.TrimSpace(request.TaskID)
	if taskID != "" {
		events, err := g.Store.ListTaskEvents(ctx, taskID)
		if err != nil {
			log.Printf("low-risk merge gate: read task %s events: %v", taskID, err)
			return
		}
		for _, event := range events {
			if event.Kind == lowRiskPostMergeReviewEventKind || event.Kind == lowRiskPostMergeReviewOwedEventKind {
				return
			}
		}
	}
	role, err := approvingReviewRole(ctx, g.Store, request.Repo, request.PullRequest, head)
	if err == nil && role == "" {
		err = errors.New("no acting organization role on an exact-head review job")
	}
	if err == nil {
		_, err = requestReview(ctx, g.Store, reviewRequestOptions{
			home: rawHomeFromResolved(g.Home), repo: request.Repo, pr: request.PullRequest, head: head,
			purpose: "code", role: role, ttl: defaultReviewRequestTTL, postMerge: true,
		}, io.Discard)
	}
	kind, note := lowRiskPostMergeReviewEventKind, fmt.Sprintf("level 2 post-merge review requested for %s#%d at %s for role %s", request.Repo, request.PullRequest, head, role)
	if err != nil {
		kind = lowRiskPostMergeReviewOwedEventKind
		note = fmt.Sprintf("level 2 post-merge review is owed for %s#%d at %s: gitmoot review request --repo %s --pr %d --head %s --role <role> --post-merge (automatic request failed: %v)",
			request.Repo, request.PullRequest, head, request.Repo, request.PullRequest, head, err)
	}
	log.Printf("low-risk merge gate: %s", note)
	if taskID != "" {
		if err := g.Store.AddTaskEvent(ctx, db.TaskEvent{TaskID: taskID, Kind: kind, Reason: note}); err != nil {
			log.Printf("low-risk merge gate: record %s for task %s: %v", kind, taskID, err)
		}
	}
}

// approvingReviewRole is the acting organization role of the newest
// pre-merge review job at the exact head: the seat the verdict reaches.
func approvingReviewRole(ctx context.Context, store *db.Store, repo string, pr int, head string) (string, error) {
	jobs, err := store.ListReviewJobsForPullRequest(ctx, repo, pr)
	if err != nil {
		return "", err
	}
	for _, job := range jobs {
		payload, err := workflow.DecodeJobPayload(job)
		if err != nil || payload.PostMergeReview || !strings.EqualFold(strings.TrimSpace(payload.HeadSHA), head) {
			continue
		}
		if role := workflow.NormalizeActingOrgRole(payload.ActingOrgRole); role != "" {
			return role, nil
		}
	}
	return "", nil
}
