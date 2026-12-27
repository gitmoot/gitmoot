package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/hubclient"
	"github.com/gitmoot/gitmoot/internal/jev"
	"github.com/gitmoot/gitmoot/internal/keychain"
	"github.com/gitmoot/gitmoot/internal/pathglob"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const reviewLevelAPIKeyName = "OPENROUTER_API_KEY"

var reviewLevelModel = jev.DefaultModel

type reviewLevelGitHubClient interface {
	GetPullRequest(ctx context.Context, repo github.Repository, number int64) (github.PullRequest, error)
	ListPullRequestFiles(ctx context.Context, repo github.Repository, number int64) ([]github.PullRequestFile, error)
	CreateCommitStatus(ctx context.Context, input github.CommitStatusInput) (github.CommitStatus, error)
}

var newReviewLevelGitHubClient = func() reviewLevelGitHubClient {
	return github.NewClient("")
}

// newReviewLevelJudge returns nil when no key is available, which decides
// review before merge.
var newReviewLevelJudge = func(key string) reviewlevel.Judge {
	if key == "" {
		return nil
	}
	return &jev.Client{
		Endpoint:   jev.DefaultEndpoint,
		APIKey:     key,
		HTTP:       http.DefaultClient,
		Timeout:    jev.DefaultTimeout,
		MaxRetries: jev.DefaultMaxRetries,
	}
}

func runReviewLevel(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("review level", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoFlag := fs.String("repo", "", "OWNER/REPO")
	pr := fs.Int("pr", 0, "pull request number")
	asJSON := fs.Bool("json", false, "print the decision as JSON")
	gate := fs.Bool("gate", false, "exit 1 when the level requires review before merge and the head has no approved review yet (chain a merge with &&)")
	fresh := fs.Bool("fresh", false, "ask the judge again instead of reusing a recorded answer")
	home := fs.String("home", "", "gitmoot home")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	repo, err := github.ParseRepository(*repoFlag)
	if err != nil || *pr <= 0 || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "review level requires --repo OWNER/REPO and --pr NUMBER")
		return 2
	}
	var decision reviewlevel.Decision
	var verdict *reviewLevelGateResult
	handled, code := withHubClient(*home, "", "review level", stderr, func(ctx context.Context, client *hubclient.Client, role string) error {
		// The hub judges with its own settings only.
		withheld, err := judgeWithheldPaths(*home, repo.FullName())
		if err != nil {
			return fmt.Errorf("nothing was sent to the hub: the repository's privacy settings are unreadable: %w", err)
		}
		if len(withheld) > 0 {
			return fmt.Errorf("the hub picks the level and does not get this machine's judge_withheld_paths for %s: set it in the hub's config and remove it here", repo.FullName())
		}
		var answer struct {
			Decision reviewlevel.Decision   `json:"decision"`
			Gate     *reviewLevelGateResult `json:"gate"`
			Warnings []string               `json:"warnings"`
		}
		payload := map[string]any{"repo": repo.FullName(), "pr": *pr}
		if *fresh {
			payload["fresh"] = true
		}
		if err := client.Do(ctx, http.MethodPost, "/v1/reviews/level", role, payload, &answer); err != nil {
			return err
		}
		for _, warning := range answer.Warnings {
			fmt.Fprintln(stderr, warning)
		}
		decision = answer.Decision
		verdict = answer.Gate
		return nil
	})
	if handled && code != 0 {
		return code
	}
	if !handled {
		var err error
		decision, err = decideReviewLevelWithOptions(context.Background(), *home, repo, *pr, *fresh, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "review level: %v\n", err)
			return 1
		}
		if *gate {
			result := reviewLevelGate(context.Background(), *home, repo.FullName(), *pr, decision)
			verdict = &result
		}
	}
	gateCode := 0
	if *gate {
		switch {
		case decision.Level != reviewlevel.LevelRequired:
		case verdict == nil:
			// A hub from before #3006 reports no gate: closed, never assumed open.
			fmt.Fprintf(stderr, "review level: gate closed: %s requires review before merge and the hub did not report whether head %s is approved\n", decision.Level, decision.HeadSHA)
			gateCode = 1
		case !verdict.Passed:
			fmt.Fprintf(stderr, "review level: gate closed: %s requires an approved review at head %s before merge (%s)\n", decision.Level, decision.HeadSHA, verdict.Reason)
			gateCode = 1
		}
	}

	if *asJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(decision); err != nil {
			fmt.Fprintf(stderr, "review level: %v\n", err)
			return 1
		}
		return gateCode
	}
	fmt.Fprintf(stdout, "level: %s\n", decision.Level)
	fmt.Fprintf(stdout, "head: %s\n", decision.HeadSHA)
	fmt.Fprintf(stdout, "reason: %s: %s\n", decision.Source, decision.Reason)
	if decision.AnswerReused {
		fmt.Fprintln(stdout, "answer: reused recorded judge answer")
	}
	if decision.Level == reviewlevel.LevelBackground {
		fmt.Fprintf(stdout, "after merging: gitmoot review request --repo %s --pr %d --head %s --role <your role> --post-merge\n",
			repo.FullName(), *pr, decision.HeadSHA)
	}
	return gateCode
}

// reviewLevelGateResult is whether a decision lets the head merge now (#3006).
type reviewLevelGateResult struct {
	Passed bool   `json:"passed"`
	Reason string `json:"reason"`
}

// reviewLevelGate passes levels 1 and 2. Level 3 passes only when the
// gitmoot/review-level status for this pull request's own decision would be
// success: an approved, tested review at exactly the decided head.
func reviewLevelGate(ctx context.Context, home, repo string, pr int, decision reviewlevel.Decision) reviewLevelGateResult {
	return reviewLevelGateFrom(reviewLevelStatus(ctx, home, repo, pr, decision))
}

func reviewLevelGateFrom(state, description string) reviewLevelGateResult {
	return reviewLevelGateResult{Passed: state == "success", Reason: description}
}

// fixedReviewLevelTimeout bounds the GitHub calls a review request makes to
// post its pull request's level.
const fixedReviewLevelTimeout = 30 * time.Second

// postFixedReviewLevel posts gitmoot/review-level for a review just requested
// before the merge, so that a branch rule that requires the status is not left
// waiting for a separate `review level` (#3360). It acts only where the level
// is fixed, by a built-in rule or the configuration: elsewhere the decision
// sends the diff to JEV, which a review request must not start on its own.
// A failure is a warning; the review is already requested.
func postFixedReviewLevel(ctx context.Context, home string, request reviewRequestOutput, warn io.Writer) {
	if !reviewlevel.AlwaysReviewRepo(request.Repo) {
		// A setting that cannot be read fixes no level; `review level` reports it.
		if level, err, _, _ := configuredReviewLevelSettings(home, request.Repo); err != nil || level == "" {
			return
		}
	}
	repo, err := github.ParseRepository(request.Repo)
	if err == nil {
		var history []reviewLevelLogEntry
		if history, err = reviewLevelHistory(home, request.Repo, request.PullRequest); err == nil {
			if _, decided := latestReviewLevelEntryAtHead(history, request.HeadSHA); decided {
				return
			}
			ctx, cancel := context.WithTimeout(ctx, fixedReviewLevelTimeout)
			defer cancel()
			_, err = decideReviewLevel(ctx, home, repo, request.PullRequest, warn)
		}
	}
	if err != nil {
		fmt.Fprintf(warn, "warning: the review is requested, but its level was not posted: %v; run gitmoot review level --repo %s --pr %d\n", err, request.Repo, request.PullRequest)
	}
}

// decideReviewLevel classifies a pull request, saves the decision and posts
// the commit status. `review level` and the hub API both call it; warnings
// about the log and the status go to warn and do not fail the decision.
func decideReviewLevel(ctx context.Context, home string, repo github.Repository, pr int, warn io.Writer) (reviewlevel.Decision, error) {
	return decideReviewLevelWithOptions(ctx, home, repo, pr, false, warn)
}

func decideReviewLevelWithOptions(ctx context.Context, home string, repo github.Repository, pr int, fresh bool, warn io.Writer) (reviewlevel.Decision, error) {
	decision, _, err := decideAndPostReviewLevelWithOptions(ctx, home, repo, pr, fresh, warn)
	return decision, err
}

// decideAndPostReviewLevel is decideReviewLevel that also reports whether the
// status is settled: false when it should have been posted and was not, so a
// caller that retries (the #2977 carried-status reconciler) can tell a warning
// from a post.
func decideAndPostReviewLevel(ctx context.Context, home string, repo github.Repository, pr int, warn io.Writer) (reviewlevel.Decision, bool, error) {
	return decideAndPostReviewLevelWithOptions(ctx, home, repo, pr, false, warn)
}

func decideAndPostReviewLevelWithOptions(ctx context.Context, home string, repo github.Repository, pr int, fresh bool, warn io.Writer) (reviewlevel.Decision, bool, error) {
	gh := newReviewLevelGitHubClient()
	pull, err := gh.GetPullRequest(ctx, repo, int64(pr))
	if err != nil {
		return reviewlevel.Decision{}, false, err
	}
	input := newReviewLevelInput(repo, pr, pull.Title, pull.HeadSHA)
	// The level and background_paths come from one config snapshot.
	configured, configuredErr, background, backgroundErr := configuredReviewLevelSettings(home, repo.FullName())
	if configuredErr != nil {
		fmt.Fprintf(warn, "warning: ignoring the configured review level: %v\n", configuredErr)
	}
	input.ConfiguredLevel = configured
	var judge reviewlevel.Judge
	if configured == "" {
		// A configured level needs neither the diff nor JEV.
		files, err := gh.ListPullRequestFiles(ctx, repo, int64(pr))
		if err != nil {
			return reviewlevel.Decision{}, false, err
		}
		// The file list has no head or base of its own: re-read the pull
		// request so the files judged are the comparison the status is
		// posted on.
		after, err := gh.GetPullRequest(ctx, repo, int64(pr))
		if err != nil {
			return reviewlevel.Decision{}, false, err
		}
		if moved := reviewLevelComparisonMoved(pull, after); moved != "" {
			return reviewlevel.Decision{}, false, fmt.Errorf("comparison of %s#%d %s during classification; run it again", repo.FullName(), pr, moved)
		}
		var newJudge func() reviewlevel.Judge
		input.Files, newJudge = reviewLevelFiles(home, repo.FullName(), files, func() reviewlevel.Judge {
			return newReviewLevelJudge(reviewLevelAPIKey(ctx, home))
		})
		if backgroundErr != nil {
			fmt.Fprintf(warn, "warning: ignoring the configured background_paths: %v\n", backgroundErr)
		}
		input.BackgroundPaths = background
		judge = newJudge()
		if !fresh {
			if _, refused := judge.(refusingJudge); !refused {
				input.LookupAnswer = func(digest string) (jev.Response, bool) {
					return lookupRecordedReviewLevelAnswer(home, repo.FullName(), pr, digest)
				}
			}
		}
	}

	decision := reviewlevel.Decide(ctx, judge, reviewLevelModel, input)
	dedupe := decision.AnswerReused
	decision, recorded, publish, err := settleReviewLevel(home, repo.FullName(), pr, decision, time.Now(), dedupe)
	if err != nil {
		fmt.Fprintf(warn, "warning: could not save the decision to %s: %v\n", reviewLevelLogName, err)
	} else if !recorded && (!dedupe || decision.Source == reviewlevel.SourceHistoryLocked || decision.Source == reviewlevel.SourceHistoryUnreadable) {
		fmt.Fprintf(warn, "warning: the decision was not saved to %s: %s\n", reviewLevelLogName, decision.Reason)
	}
	if !publish {
		// Unpublished on a lock or write failure is retryable, not posted.
		return decision, err == nil, nil
	}
	// The head shows the strictest open pull request's decision there, judged
	// for that pull request (#2908); an unreadable sibling leaves it as it is.
	shown, shownPR, err := sharedHeadReviewLevel(ctx, gh, home, repo, pr, decision)
	if err != nil {
		fmt.Fprintf(warn, "warning: left the %s status as it is: %v\n", workflow.GitmootReviewLevelContext, err)
		return decision, false, nil
	}
	state, description := reviewLevelStatus(ctx, home, repo.FullName(), shownPR, shown)
	if _, err := gh.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        repo,
		SHA:         decision.HeadSHA,
		State:       state,
		Context:     workflow.GitmootReviewLevelContext,
		Description: description,
	}); err != nil {
		fmt.Fprintf(warn, "warning: could not post %s status: %v\n", workflow.GitmootReviewLevelContext, err)
		return decision, false, nil
	}
	return decision, true, nil
}

// reviewLevelStatus is the gitmoot/review-level state and description for
// decision (#2908). Level 1 and 2 are success. Level 3 is success only once
// the head carries an approved, tested review (workflow.ReviewApprovalAtHead),
// and pending otherwise, so a required check holds the merge until then. An
// unreadable store reads as pending: the status must not pass on no evidence.
func reviewLevelStatus(ctx context.Context, home, repo string, pr int, decision reviewlevel.Decision) (state, description string) {
	if decision.Level != reviewlevel.LevelRequired {
		return "success", reviewLevelStatusDescription(decision)
	}
	err := withStore(home, func(store *db.Store) error {
		state, description = reviewLevelStatusFromStore(ctx, store, home, repo, pr, decision)
		return nil
	})
	if err != nil {
		return "pending", truncateStatusDescription(reviewLevelStatusDescription(decision) + "; waiting: reviews unreadable (" + err.Error() + ")")
	}
	return state, description
}

// reviewLevelStatusFromStore is reviewLevelStatus over an open store.
func reviewLevelStatusFromStore(ctx context.Context, store *db.Store, home, repo string, pr int, decision reviewlevel.Decision) (state, description string) {
	if decision.Level != reviewlevel.LevelRequired {
		return "success", reviewLevelStatusDescription(decision)
	}
	jobs, err := store.ListReviewJobsForPullRequest(ctx, repo, pr)
	var approval workflow.HeadApproval
	if err == nil {
		cfg := loadReviewConfigFile(storeConfigFile(home))
		severity := cfg.For(repo).BlockingSeverity
		// A recorded carry counts only while the repository still opts in
		// (#2977): turning the opt-in off revokes every carry, not just new
		// ones. An exact-head approval never depends on it.
		if cfg.CarryApprovalAcrossBaseMerge(repo) {
			approval, err = workflow.ReviewApprovalAtHeadOrCarried(ctx, jobs, repo, pr, decision.HeadSHA, severity, store.ListJobEvents)
		} else {
			approval, err = workflow.ReviewApprovalAtHead(jobs, repo, pr, decision.HeadSHA, severity)
		}
	}
	description = reviewLevelStatusDescription(decision)
	switch {
	case err != nil:
		return "pending", truncateStatusDescription(description + "; waiting: reviews unreadable (" + err.Error() + ")")
	case approval.Approved:
		// A folded verdict passes the gate the same way, but it is not a raw
		// approval, and the status must not read as one (#2925). Within GitHub's
		// limit the marker is kept whole: the level description gives way first,
		// then the variable-length job ID.
		approved := "; approved by "
		switch {
		case approval.CarriedFrom != "" && approval.Folded:
			// Both facts stand (#2977, #2925): the stored verdict was
			// changes_requested, and it was carried across a base merge.
			approved = "; approved (folded from changes_requested, carried from " + shortSHA(approval.CarriedFrom) + ") by "
		case approval.CarriedFrom != "":
			// Carried across a base-branch merge (#2977): say so, and from where.
			approved = "; approved (carried from " + shortSHA(approval.CarriedFrom) + ") by "
		case approval.Folded:
			approved = "; approved (folded from changes_requested) by "
		}
		if n := len(approval.ModelFallbacks); n > 0 {
			// #3253: the status must say the verdict came from another model
			// after a content refusal. The note is kept whole first, then the
			// approval marker; the job ID and the level description give way.
			tail := approved + approval.JobID + "; " + approval.ModelFallbacks[n-1]
			if len(tail) > statusDescriptionLimit {
				tail = strings.TrimSuffix(approved, " by ") + "; " + approval.ModelFallbacks[n-1]
			}
			if room := statusDescriptionLimit - len(tail); len(description) > room {
				description = description[:max(room, 0)]
			}
			return "success", truncateStatusDescription(strings.TrimPrefix(description+tail, "; "))
		}
		if approval.Folded || approval.CarriedFrom != "" {
			if room := statusDescriptionLimit - len(approved); len(description) > room {
				description = description[:room]
			}
		}
		return "success", truncateStatusDescription(description + approved + approval.JobID)
	default:
		return "pending", truncateStatusDescription(description + "; waiting: " + approval.Reason)
	}
}

// refreshReviewLevelStatus re-posts gitmoot/review-level for a review's head
// when that review settles (#2908), so an approval turns a pending level-3
// status to success without a poll. Where `review level` recorded level 3 at
// that exact head it re-posts from that decision. A pull request with an
// earlier decision but none at this head (the author pushed since) has its
// level decided again here, which records it and posts the status, so an
// approval on a new head needs no second `review level` (#2915). A pull
// request never classified keeps no status. Best effort, like the comment.
func (w jobWorker) refreshReviewLevelStatus(ctx context.Context, job db.Job, payload workflow.JobPayload, repo github.Repository) {
	if job.Type != "review" {
		return
	}
	switch workflow.JobState(job.State) {
	case workflow.JobSucceeded, workflow.JobFailed, workflow.JobBlocked, workflow.JobCancelled:
	default:
		return
	}
	w.refreshReviewLevelStatusAt(ctx, job.ID, repo, payload.PullRequest, payload.HeadSHA, reviewLevelSettled)
}

// reviewLevelPostCause is why gitmoot/review-level is posted from the store.
type reviewLevelPostCause int

const (
	// reviewLevelSettled: a review of the head ended. A level that needs no
	// review keeps the status `review level` posted, and a pull request never
	// classified gets none.
	reviewLevelSettled reviewLevelPostCause = iota
	// reviewLevelRetried: an earlier post at the head failed (#3158), so every
	// level is posted; one never classified still gets none.
	reviewLevelRetried
	// reviewLevelCarried: an approval was carried to the head (#2977). No
	// review settles there, so an unclassified pull request is judged now.
	reviewLevelCarried
)

// refreshReviewLevelStatusAt is refreshReviewLevelStatus for head of
// repo#pullRequest, with failures recorded on jobID. The #2977 carried-status
// reconciler re-posts through it, and so does the retry of a failed post.
// It reports false when a read or the post failed and a retry may succeed,
// and true once the status is posted or there is nothing to post.
func (w jobWorker) refreshReviewLevelStatusAt(ctx context.Context, jobID string, repo github.Repository, pullRequest int, head string, cause reviewLevelPostCause) bool {
	failure, posted := w.postReviewLevelStatusAt(ctx, repo, pullRequest, head, cause)
	if failure != "" || posted || cause == reviewLevelRetried {
		_ = w.Store.RecordReviewLevelStatus(ctx, jobID, failure)
	}
	return failure == ""
}

// postReviewLevelStatusAt is refreshReviewLevelStatusAt without its record:
// failure says why the status could not be posted, and posted that it was.
func (w jobWorker) postReviewLevelStatusAt(ctx context.Context, repo github.Repository, pullRequest int, head string, cause reviewLevelPostCause) (failure string, posted bool) {
	head = strings.TrimSpace(head)
	if head == "" {
		return "", false
	}
	history, err := reviewLevelHistory(w.ConfigHome, repo.FullName(), pullRequest)
	if err != nil {
		return "read recorded review levels: " + err.Error(), false
	}
	entry, ok := latestReviewLevelEntryAtHead(history, head)
	if !ok {
		if len(history) == 0 && cause != reviewLevelCarried {
			return "", false
		}
		// Only a review of the pull request's current head decides its level
		// again. A review of a superseded head (cancelled, failed, or raced by
		// a push) costs this one lookup and decides nothing: otherwise every
		// such settle would re-judge and re-post the current head.
		pull, err := newReviewLevelGitHubClient().GetPullRequest(ctx, repo, int64(pullRequest))
		if err != nil {
			return err.Error(), false
		}
		if !strings.EqualFold(strings.TrimSpace(pull.HeadSHA), head) {
			return "", false
		}
		var warnings strings.Builder
		_, posted, err := decideAndPostReviewLevel(ctx, w.ConfigHome, repo, pullRequest, &warnings)
		switch {
		case err != nil:
			return err.Error(), false
		case !posted:
			return cmp.Or(strings.TrimSpace(warnings.String()), "the status was not posted"), false
		}
		return "", true
	}
	if entry.Level != reviewlevel.LevelRequired && cause == reviewLevelSettled {
		return "", false
	}
	gh := newReviewLevelGitHubClient()
	shown, shownPR, err := sharedHeadReviewLevel(ctx, gh, w.ConfigHome, repo, pullRequest, entry.Decision)
	if err != nil {
		return err.Error(), false
	}
	state, description := reviewLevelStatusFromStore(ctx, w.Store, w.ConfigHome, repo.FullName(), shownPR, shown)
	if _, err := gh.CreateCommitStatus(ctx, github.CommitStatusInput{
		Repo:        repo,
		SHA:         head,
		State:       state,
		Context:     workflow.GitmootReviewLevelContext,
		Description: description,
	}); err != nil {
		return err.Error(), false
	}
	return "", true
}

// statusDescriptionLimit is GitHub's commit status description limit.
const statusDescriptionLimit = 140

// truncateStatusDescription keeps a description within GitHub's 140 characters.
func truncateStatusDescription(text string) string {
	if len(text) > statusDescriptionLimit {
		return text[:statusDescriptionLimit]
	}
	return text
}

// configuredReviewLevelSettings is repo's configured level and
// background_paths (#3090), read from one snapshot of home's config. Each
// error leaves its setting unset, and the caller applies the normal rules.
func configuredReviewLevelSettings(home, repo string) (level string, levelErr error, background []string, backgroundErr error) {
	paths, err := pathsFromFlag(home)
	if err != nil {
		return "", err, nil, err
	}
	return config.LoadReviewLevelSettings(paths, repo)
}

// reviewLevelComparisonMoved names what changed between two reads of a pull
// request that a file list taken between them depends on: its head, base
// branch or base commit ("" when none did).
func reviewLevelComparisonMoved(before, after github.PullRequest) string {
	for _, field := range [][3]string{
		{"head", before.HeadSHA, after.HeadSHA},
		{"base branch", before.BaseRef, after.BaseRef},
		{"base", before.BaseSHA, after.BaseSHA},
	} {
		if from, to := strings.TrimSpace(field[1]), strings.TrimSpace(field[2]); !strings.EqualFold(from, to) {
			return fmt.Sprintf("moved: %s %s to %s", field[0], from, to)
		}
	}
	return ""
}

// newReviewLevelInput starts the judged input of one pull request. Its title
// is masked here and its patches in reviewLevelFiles, because the judge is an
// outside model.
func newReviewLevelInput(repo github.Repository, pr int, title, headSHA string) reviewlevel.Input {
	return reviewlevel.Input{Repo: repo.FullName(), PR: pr, Title: maskTitleForJudge(title), HeadSHA: headSHA}
}

// reviewLevelFiles is GitHub's changed files as the level decision reads
// them, a renamed file's old path included, with secrets masked, and the judge
// that may see them. The content of a file whose old or new path matches
// repo's judge_withheld_paths is kept from the judge; when that setting cannot
// be read, the judge returned sends nothing.
func reviewLevelFiles(home, repo string, files []github.PullRequestFile, judge func() reviewlevel.Judge) ([]reviewlevel.File, func() reviewlevel.Judge) {
	withheld, err := judgeWithheldPaths(home, repo)
	if err != nil {
		judge = func() reviewlevel.Judge { return refusingJudge{err} }
	}
	out := make([]reviewlevel.File, 0, len(files))
	for _, file := range files {
		_, private := pathglob.MatchAny(file.Filename, withheld)
		if !private && file.PreviousFilename != "" {
			_, private = pathglob.MatchAny(file.PreviousFilename, withheld)
		}
		out = append(out, reviewlevel.File{Path: file.Filename, PreviousPath: file.PreviousFilename, ShownPath: maskPathForJudge(file.Filename), Patch: maskPatchForJudge(file.Filename, file.Patch), Withheld: private})
	}
	return out, judge
}

// judgeWithheldPaths is repo's judge_withheld_paths.
func judgeWithheldPaths(home, repo string) ([]string, error) {
	paths, err := pathsFromFlag(home)
	if err != nil {
		return nil, err
	}
	privacy, err := config.LoadReviewPrivacy(paths, repo)
	return privacy.JudgeWithheldPaths, err
}

// refusingJudge sends nothing and fails with err, so the level is
// level3_required and says why.
type refusingJudge struct{ err error }

func (j refusingJudge) Evaluate(context.Context, jev.Request) (jev.Exchange, error) {
	return jev.Exchange{}, fmt.Errorf("nothing was sent to the judge: the repository's privacy settings are unreadable: %w", j.err)
}

// reviewLevelLogName is the file, in the Gitmoot home, that keeps every level
// decision. The commit status shows only the latest decision per head, and
// only on GitHub; without this record nobody could count how many changes
// skipped review, by which rule, or how often JEV was unavailable (#2265).
const reviewLevelLogName = "review-levels.jsonl"

type reviewLevelLogEntry struct {
	Time string `json:"time"`
	Repo string `json:"repo"`
	PR   int    `json:"pr"`
	reviewlevel.Decision
}

// reviewLevelHistory returns every recorded decision for repo/pr, oldest
// first. A missing log is no history and a malformed line is skipped; any
// other read failure is an error, which fails closed to level 3.
func reviewLevelHistory(home, repo string, pr int) ([]reviewLevelLogEntry, error) {
	var history []reviewLevelLogEntry
	err := scanReviewLevelLog(home, func(entry reviewLevelLogEntry) {
		if entry.PR == pr && strings.EqualFold(strings.TrimSpace(entry.Repo), strings.TrimSpace(repo)) {
			history = append(history, entry)
		}
	})
	if err != nil {
		return nil, err
	}
	return history, nil
}

// reviewLevelHistories is reviewLevelHistory for every pull request at once,
// keyed by lower-cased repo and then pull request, from ONE read of the log:
// the stalled-PR evaluator (#2677) needs the level of every open pull request.
func reviewLevelHistories(home string) (map[string]map[int][]reviewLevelLogEntry, error) {
	histories := map[string]map[int][]reviewLevelLogEntry{}
	err := scanReviewLevelLog(home, func(entry reviewLevelLogEntry) {
		repo := strings.ToLower(strings.TrimSpace(entry.Repo))
		if histories[repo] == nil {
			histories[repo] = map[int][]reviewLevelLogEntry{}
		}
		histories[repo][entry.PR] = append(histories[repo][entry.PR], entry)
	})
	if err != nil {
		return nil, err
	}
	return histories, nil
}

// lookupRecordedReviewLevelAnswer returns the newest complete, valid judge
// answer recorded in review-levels.jsonl for repo/pr with the exact request
// digest (#3399). Lines that do not contain the digest bytes are skipped
// before JSON unmarshaling so scanning a multi-megabyte log stays fast.
func lookupRecordedReviewLevelAnswer(home, repo string, pr int, digest string) (jev.Response, bool) {
	digest = strings.TrimSpace(digest)
	if digest == "" {
		return jev.Response{}, false
	}
	paths, err := pathsFromFlag(home)
	if err != nil {
		return jev.Response{}, false
	}
	file, err := os.Open(filepath.Join(paths.Home, reviewLevelLogName))
	if err != nil {
		return jev.Response{}, false
	}
	defer file.Close()
	needle := []byte(digest)
	var (
		best  jev.Response
		found bool
	)
	reader := bufio.NewReader(file)
	for {
		line, readErr := reader.ReadBytes('\n')
		if bytes.Contains(line, needle) {
			var entry reviewLevelLogEntry
			if json.Unmarshal(line, &entry) == nil &&
				entry.PR == pr &&
				strings.EqualFold(strings.TrimSpace(entry.Repo), strings.TrimSpace(repo)) &&
				entry.RequestDigest == digest {
				if resp, ok := reviewlevel.RecordedResponse(entry.Decision); ok {
					best = resp
					found = true
				}
			}
		}
		if readErr == io.EOF {
			return best, found
		}
		if readErr != nil {
			return jev.Response{}, false
		}
	}
}

// scanReviewLevelLog calls visit for every well-formed entry, oldest first.
func scanReviewLevelLog(home string, visit func(reviewLevelLogEntry)) error {
	paths, err := pathsFromFlag(home)
	if err != nil {
		return err
	}
	file, err := os.Open(filepath.Join(paths.Home, reviewLevelLogName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var entry reviewLevelLogEntry
			if json.Unmarshal(line, &entry) == nil {
				visit(entry)
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func reviewLevelHistoryUnreadable(fresh reviewlevel.Decision, err error) reviewlevel.Decision {
	return reviewlevel.HistoryUnavailable(fresh, reviewlevel.SourceHistoryUnreadable,
		fmt.Sprintf("earlier review levels of this pull request could not be read (%v)", err))
}

// reviewLevelLockWait bounds how long a writer waits for the record lock
// before failing closed.
var reviewLevelLockWait = 10 * time.Second

// lockReviewLevelLog takes the exclusive flock on review-levels.jsonl.lock,
// next to the log, waiting at most reviewLevelLockWait. The lock is on the
// open file, so separate goroutines and processes exclude each other; unlock
// closes it.
func lockReviewLevelLog(home string) (unlock func(), err error) {
	paths, err := pathsFromFlag(home)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(paths.Home, reviewLevelLogName+".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(reviewLevelLockWait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, err
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("still held by another writer after %s", reviewLevelLockWait)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// settleReviewLevel is the one critical section both deciders (`review
// level` and the low-risk merge gate) use to apply the pull request ratchet
// (#2674) and record the result: under the record lock it reads the
// pull request's history, raises fresh to the highest earlier real judgement,
// and appends the result, so no writer records a lower level after another
// recorded a higher one. Callers judge BEFORE calling it: the lock is never
// held across GitHub or JEV. With dedupe (a polling caller re-settling a
// decision it already holds), a decision that would only repeat the record is
// not appended: a judged level is appended when the ratchet raised it or when
// it follows a configured record at the same head (the setting was removed,
// so the status stops showing the configured level), and a configured level
// when it differs from the newest record at its head, whichever way its rank
// moves. A lock or history that cannot be read fails closed to level 3 and is
// not appended. recorded reports that the decision was appended (or the
// append attempted; err is its failure). publish reports that the caller
// posts the matching commit status.
//
// A configured level (source config) is never raised. A lock, history or
// append failure keeps the configured level, is returned as err and reports
// publish=false, so no status goes out for an unsaved level; every other
// outcome is published.
func settleReviewLevel(home, repo string, pr int, fresh reviewlevel.Decision, now time.Time, dedupe bool) (decision reviewlevel.Decision, recorded, publish bool, err error) {
	configured := fresh.Source == reviewlevel.SourceConfig
	unlock, err := lockReviewLevelLog(home)
	if err != nil {
		if configured {
			return fresh, false, false, fmt.Errorf("the review-level record could not be locked: %w", err)
		}
		return reviewlevel.HistoryUnavailable(fresh, reviewlevel.SourceHistoryLocked,
			fmt.Sprintf("the review-level record could not be locked (%v)", err)), false, true, nil
	}
	defer unlock()
	history, err := reviewLevelHistory(home, repo, pr)
	if err != nil {
		if configured {
			return fresh, false, false, fmt.Errorf("earlier review levels could not be read: %w", err)
		}
		return reviewLevelHistoryUnreadable(fresh, err), false, true, nil
	}
	newest, newestFound := latestReviewLevelEntryAtHead(history, fresh.HeadSHA)
	newestConfigured := newestFound && newest.Source == reviewlevel.SourceConfig
	if configured {
		if dedupe && newestConfigured && newest.Level == fresh.Level {
			return newest.Decision, false, true, nil
		}
		if err := appendReviewLevelLog(home, repo, pr, fresh, now); err != nil {
			return fresh, false, false, err
		}
		return fresh, true, true, nil
	}
	records := make([]reviewlevel.Record, len(history))
	for i, entry := range history {
		records[i] = reviewlevel.Record{Time: entry.Time, Decision: entry.Decision}
	}
	decision = reviewlevel.Ratchet(fresh, records)
	if dedupe && !newestConfigured {
		if fresh.AnswerReused {
			if newestFound && newest.Level == decision.Level && newest.Source == decision.Source && newest.RequestDigest == decision.RequestDigest {
				return decision, false, true, nil
			}
		} else if decision.Level == fresh.Level {
			return decision, false, true, nil
		}
	}
	return decision, true, true, appendReviewLevelLog(home, repo, pr, decision, now)
}

// appendReviewLevelLog adds one JSON line per decision. It never blocks the
// answer: a failure is a warning, since the decision itself is still sound.
// Deciders append through settleReviewLevel, under the record lock.
func appendReviewLevelLog(home, repo string, pr int, decision reviewlevel.Decision, now time.Time) error {
	paths, err := pathsFromFlag(home)
	if err != nil {
		return err
	}
	line, err := json.Marshal(reviewLevelLogEntry{Time: now.UTC().Format(time.RFC3339), Repo: repo, PR: pr, Decision: decision})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(paths.Home, reviewLevelLogName), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	// One write of a short line with O_APPEND: concurrent runs do not interleave.
	_, err = f.Write(append(line, '\n'))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// reviewLevelAPIKey prefers the process environment, then the Gitmoot keychain.
// Any keychain failure yields "" (review before merge), never an error.
func reviewLevelAPIKey(ctx context.Context, home string) string {
	if key := strings.TrimSpace(os.Getenv(reviewLevelAPIKeyName)); key != "" {
		return key
	}
	var key string
	_ = withStore(home, func(store *db.Store) error {
		_, values, err := keychain.LoadValidated(ctx, store, home)
		if err != nil {
			return err
		}
		key = strings.TrimSpace(values[reviewLevelAPIKeyName])
		return nil
	})
	return key
}

func reviewLevelStatusDescription(decision reviewlevel.Decision) string {
	var text string
	switch decision.Level {
	case reviewlevel.LevelNoReview:
		text = "L1 no review: merge after checks pass"
	case reviewlevel.LevelBackground:
		text = "L2 background review: merge after checks pass, then run gitmoot review request --post-merge"
	default:
		text = "L3 review before merge (" + decision.Source + ")"
	}
	if held := decision.HeldBy; decision.Source == reviewlevel.SourceRatchet && held != nil {
		suffix := "ratchet: held by " + held.Source + " at " + shortReviewLevelHead(held.HeadSHA)
		if decision.Level == reviewlevel.LevelRequired {
			text = "L3 review before merge (" + suffix + ")"
		} else {
			text += " (" + suffix + ")"
		}
	}
	if len(text) > 140 {
		text = text[:140]
	}
	return text
}

func shortReviewLevelHead(head string) string {
	head = strings.TrimSpace(head)
	if len(head) > 8 {
		return head[:8]
	}
	return head
}
