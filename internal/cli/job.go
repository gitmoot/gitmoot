package cli

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/evidence"
	"github.com/gitmoot/gitmoot/internal/shellquote"
	"github.com/gitmoot/gitmoot/internal/transcript"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func runJob(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		printJobUsage(stdout)
		return 0
	}
	switch args[0] {
	case "list":
		return runJobList(args[1:], stdout, stderr)
	case "show":
		return runJobShow(args[1:], stdout, stderr)
	case "events":
		return runJobEvents(args[1:], stdout, stderr)
	case "watch":
		return runJobWatch(args[1:], stdout, stderr)
	case "transcript":
		return runJobTranscript(args[1:], stdout, stderr)
	case "start":
		return runJobRun(args[1:], stdout, stderr)
	case "retry":
		return runJobRetry(args[1:], stdout, stderr)
	case "cleanup":
		return runJobCleanup(args[1:], stdout, stderr)
	case "gates":
		return runJobGates(args[1:], stdout, stderr)
	case "cancel":
		return runJobCancel(args[1:], stdout, stderr)
	case "open":
		return runJobOpen(args[1:], stdout, stderr)
	case "close":
		return runJobClose(args[1:], stdout, stderr)
	case "record":
		return runJobRecord(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown run command %q\n\n", args[0])
		printJobUsage(stderr)
		return 2
	}
}

func printJobUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  gitmoot run list [--repo owner/repo] [--pr n] [--state state] [--campaign label] [--killed] [--limit n] [--json]")
	fmt.Fprintln(w, "  gitmoot run show <id> [--json]")
	fmt.Fprintln(w, "  gitmoot run events <id>")
	fmt.Fprintln(w, "  gitmoot run watch <id> [--poll 1s] [--json] [--transcript [--log-path path] [--runtime runtime]]")
	fmt.Fprintln(w, "  gitmoot run transcript <id> --export md|jsonl [--output path] [--log-path path] [--runtime runtime]")
	fmt.Fprintln(w, "  gitmoot run transcript --all [--state succeeded,failed] [--since 720h] --export jsonl [--output path]")
	fmt.Fprintln(w, "  gitmoot run start <id>")
	fmt.Fprintln(w, "  gitmoot run retry <id>")
	fmt.Fprintln(w, "  gitmoot run cleanup list [--state pending|retryable|removed|quarantined] [--json]")
	fmt.Fprintln(w, "  gitmoot run cleanup reopen <resource-id>")
	fmt.Fprintln(w, "  gitmoot run gates <id> [--json]")
	fmt.Fprintln(w, "  gitmoot run gates clear <id> --need \"<text>\"|--all")
	fmt.Fprintln(w, "  gitmoot run cancel <id>")
	fmt.Fprintln(w, "  gitmoot run cancel --state blocked [--older-than 168h|7d] [--repo owner/repo] [--reviewer name] [--yes]")
	fmt.Fprintf(w, "  gitmoot run open --implementer name --repo owner/repo --type %s [--title ...] [--pr-id id] [--parent-run id] [--pr n] [--head-sha sha] [--campaign label] [--json]\n", strings.Join(workflow.SessionJobActions, "|"))
	fmt.Fprintf(w, "  gitmoot run close <id> --decision %s [--summary ...] [--pr n] [--head-sha sha] [--branch name] [--model name] [--input-tokens n] [--output-tokens n] [--cache-read-tokens n] [--cache-write-tokens n] [--json]\n", strings.Join(workflow.ResultDecisions, "|"))
	fmt.Fprintf(w, "  gitmoot run record (--implementer name | --acting-role role) --repo owner/repo --type %s --decision ... [--title ...] [--summary ...] [--pr-id id] [--parent-run id] [--pr n] [--head-sha sha] [--branch name] [--model name] [--input-tokens n] [--output-tokens n] [--cache-read-tokens n] [--cache-write-tokens n] [--json]\n", strings.Join(workflow.SessionJobActions, "|"))
}

func runJobList(args []string, stdout, stderr io.Writer) int {
	return listRuns(args, stdout, stderr, "run list", "")
}

// listRuns backs `run list` and `review list`; a non-empty onlyType keeps only
// runs of that type.
func listRuns(args []string, stdout, stderr io.Writer, command, onlyType string) (code int) {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	repo := fs.String("repo", "", "repo scope as owner/repo")
	state := fs.String("state", "", "run state filter")
	workflowID := fs.String("campaign", "", "campaign label")
	// #1726: the abandoned population is otherwise reachable only by grepping
	// failure messages for two different renderings of the same fact.
	killed := fs.Bool("killed", false, "only runs whose delivery was killed by a signal and which nothing requeued")
	jsonOutput := fs.Bool("json", false, "print runs (with operational detail) as JSON")
	pr := fs.Int("pr", 0, "only runs for this pull request number (combine with --repo)")
	limit := fs.Int("limit", 0, "after all filters, keep only the n newest runs (by created_at, then id), printed in id order; 0 means all")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "run list does not accept positional arguments")
		return 2
	}
	if flagWasSupplied(fs, "campaign") && strings.TrimSpace(*workflowID) == "" {
		fmt.Fprintln(stderr, "run list: --campaign requires a non-blank value")
		return 2
	}
	if flagWasSupplied(fs, "pr") && *pr <= 0 {
		fmt.Fprintf(stderr, "%s: --pr must be a positive pull request number\n", command)
		return 2
	}
	if *limit < 0 {
		fmt.Fprintf(stderr, "%s: --limit must be 0 (all) or a positive count\n", command)
		return 2
	}
	if err := workflow.ValidateWorkflowID(*workflowID); err != nil {
		fmt.Fprintf(stderr, "run list: %v\n", err)
		return 2
	}
	var jobs []db.Job
	// preflightFailed maps a coordinator job id -> the reason its delegation
	// fan-out could not be routed (#451). A delegation preflight failure no longer
	// terminal-blocks the coordinator, so its job state and overall-latest event do
	// not reveal it; this surfaces the reason as a trailing column so a zero-child
	// fan-out is not invisible. Best-effort: a lookup error leaves the column off.
	var preflightFailed map[string]string
	// reasonEvents / locks feed the why-stuck surface (#552): the latest
	// reason-bearing event per job and the live resource locks, both fetched in a
	// single query so the derived reason costs no per-job lookup. Best-effort: a
	// lookup error leaves the reason off rather than failing the listing.
	var reasonEvents map[string]db.JobEvent
	var locks []db.ResourceLock
	var reviewStatuses map[string]reviewStatusDisplay
	// killedErr is kept so a campaign listing's evidence lookup failure refuses
	// the listing rather than widening it.
	var killedErr error
	var paths config.Paths
	if err := withStoreAndPaths(*home, func(resolvedPaths config.Paths, store *db.Store) error {
		paths = resolvedPaths
		ctx := context.Background()
		var err error
		if strings.TrimSpace(*workflowID) != "" {
			jobs, err = store.ListDetailedJobsByWorkflow(ctx, strings.TrimSpace(*workflowID), 0)
			if err != nil {
				return err
			}
			if *killed {
				// A LOOKUP FAILURE MUST NOT SILENTLY WIDEN THE FILTER. Every
				// other map here is best-effort because losing it only drops a
				// column; losing this one would list every job as killed, the
				// wrong direction for a filter that finds abandoned work.
				var signalKilled map[string]string
				signalKilled, killedErr = store.JobIDsWithEventKind(ctx, workflow.DeliverySignalKilledEvent)
				if killedErr != nil {
					return nil
				}
				jobs = retainJobsWithID(jobs, signalKilled)
			}
			// Filter before the per-job derivations: each is a pure function
			// of one job, so deriving only the listed rows changes no output.
			jobs = filterJobs(jobs, *repo, *state, onlyType, *pr)
			if *limit > 0 {
				jobs = newestJobs(jobs, *limit)
			}
		} else {
			// #2914: every filter and the limit are applied in SQL, so a
			// listing reads only its own rows' payloads.
			filter := db.JobListFilter{
				State: strings.TrimSpace(*state), Type: onlyType,
				Repo: strings.TrimSpace(*repo), PullRequest: *pr, Newest: *limit,
				ForListing: true,
			}
			if *killed {
				filter.EventKind = workflow.DeliverySignalKilledEvent
			}
			if jobs, err = store.ListJobsFiltered(ctx, filter); err != nil {
				return err
			}
		}
		preflightFailed, _ = store.JobIDsWithEventKind(ctx, "delegation_preflight_failed")
		reasonEvents, _ = store.LatestJobEventsOfKinds(context.Background(), stuckReasonEventKinds)
		locks, _ = store.ListResourceLocks(context.Background())
		reviewStatuses = deriveReviewStatuses(context.Background(), store, jobs, time.Now().UTC())
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "run list: %v\n", err)
		return 1
	}
	if killedErr != nil {
		fmt.Fprintf(stderr, "run list: --killed could not read signal-kill evidence: %v\n", killedErr)
		return 1
	}
	filtered := jobs
	for jobID, status := range deriveDispatchedReviewStatuses(paths, filtered) {
		reviewStatuses[jobID] = status
	}
	// One /proc snapshot serves every row, taken only if some row needs it.
	liveness := lazyWorktreeLiveness(jobWorktreeLivenessSnapshot)
	out := bufio.NewWriter(stdout)
	// Flush on every return path; a failed flush is a failed listing, because
	// small output never reaches the underlying writer before it.
	defer func() {
		if err := out.Flush(); err != nil && code == 0 {
			fmt.Fprintf(stderr, "%s: %v\n", command, err)
			code = 1
		}
	}()
	stdout = out
	if *jsonOutput {
		entries := make([]jobListEntry, 0, len(filtered))
		for _, job := range filtered {
			payload, _ := jobListPayload(job)
			ev, ok := reasonEvents[job.ID]
			reason := deriveStuckReason(job, ev, ok, locks)
			processActive := payloadWorktreeProcessActive(job.State, payload, liveness)
			runtimeProcessActive := deriveRuntimeProcessActive(job, jobRuntimeProcessLiveness)
			reviewStatus := reviewStatuses[job.ID]
			entries = append(entries, jobListEntry{
				ID:                            job.ID,
				State:                         job.State,
				Type:                          job.Type,
				Agent:                         job.Agent,
				Repo:                          payload.Repo,
				PullRequest:                   payload.PullRequest,
				HeadSHA:                       firstNonEmpty(reviewStatus.HeadSHA, payload.HeadSHA),
				WorkflowID:                    job.WorkflowID,
				ReviewStatus:                  reviewStatus.Status,
				ReviewStatusGrade:             reviewStatus.Grade,
				ReviewStatusAuthority:         reviewStatus.Authority,
				PreflightFailed:               strings.TrimSpace(preflightFailed[job.ID]),
				WhyStuck:                      reason.Reason,
				NextRetryAt:                   reason.NextRetryAt,
				SuggestedAction:               reason.SuggestedAction,
				ProcessActive:                 processActive,
				RuntimeProcessActive:          runtimeProcessActive,
				ReadOnlyWorktreeDiff:          payload.ReadOnlyWorktreeDiff,
				ReadOnlyWorktreeDiffTruncated: payload.ReadOnlyWorktreeDiffTruncated,
				ReadOnlyWorktreeDiffError:     payload.ReadOnlyWorktreeDiffError,
			})
		}
		if err := writeJSON(stdout, entries); err != nil {
			fmt.Fprintf(stderr, "run list: %v\n", err)
			return 1
		}
		return 0
	}
	for _, job := range filtered {
		payload, _ := jobListPayload(job)
		fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%s\t#%d", job.ID, job.State, job.Type, job.Agent, payload.Repo, payload.PullRequest)
		if job.WorkflowID != "" {
			fmt.Fprintf(stdout, "\tcampaign=%s", job.WorkflowID)
		}
		if headSHA := firstNonEmpty(reviewStatuses[job.ID].HeadSHA, payload.HeadSHA); headSHA != "" {
			fmt.Fprintf(stdout, "\thead=%s", headSHA)
		}
		if status := reviewStatuses[job.ID]; status.Status != "" {
			fmt.Fprintf(stdout, "\tREVIEW (%s; non-authoritative): %s", status.Grade, status.Status)
		}
		if reason, ok := preflightFailed[job.ID]; ok && strings.TrimSpace(reason) != "" {
			fmt.Fprintf(stdout, "\tPREFLIGHT_FAILED: %s", reason)
		}
		ev, ok := reasonEvents[job.ID]
		if reason := deriveStuckReason(job, ev, ok, locks); !reason.empty() {
			fmt.Fprintf(stdout, "\tWHY: %s", reason.Reason)
			if reason.NextRetryAt != "" {
				fmt.Fprintf(stdout, " (next retry %s)", reason.NextRetryAt)
			}
			if reason.SuggestedAction != "" {
				fmt.Fprintf(stdout, " [action: %s]", reason.SuggestedAction)
			}
		}
		if payloadWorktreeProcessActive(job.State, payload, liveness) {
			fmt.Fprint(stdout, "\tLIVE PROCESS: worktree still has an active process")
		}
		printReadOnlyWorktreeDiffSummary(stdout, payload, "\t")
		fmt.Fprintln(stdout)
	}
	return 0
}

func flagWasSupplied(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

// jobListEntry is the JSON shape for `job list --json`: the existing table
// columns plus additive operational fields (#552, #1132). Zero-value detail is
// omitted so a healthy job's JSON is not bloated.
type jobListEntry struct {
	ID                            string         `json:"id"`
	State                         string         `json:"state"`
	Type                          string         `json:"type"`
	Agent                         string         `json:"reviewer"`
	Repo                          string         `json:"repo"`
	PullRequest                   int            `json:"pull_request"`
	HeadSHA                       string         `json:"head_sha,omitempty"`
	WorkflowID                    string         `json:"campaign,omitempty"`
	ReviewStatus                  string         `json:"review_status,omitempty"`
	ReviewStatusGrade             evidence.Grade `json:"review_status_grade,omitempty"`
	ReviewStatusAuthority         string         `json:"review_status_authority,omitempty"`
	PreflightFailed               string         `json:"preflight_failed,omitempty"`
	WhyStuck                      string         `json:"why_stuck,omitempty"`
	NextRetryAt                   string         `json:"next_retry_at,omitempty"`
	SuggestedAction               string         `json:"suggested_action,omitempty"`
	ProcessActive                 bool           `json:"process_active,omitempty"`
	RuntimeProcessActive          *bool          `json:"runtime_process_active,omitempty"`
	ReadOnlyWorktreeDiff          string         `json:"read_only_worktree_diff,omitempty"`
	ReadOnlyWorktreeDiffTruncated bool           `json:"read_only_worktree_diff_truncated,omitempty"`
	ReadOnlyWorktreeDiffError     string         `json:"read_only_worktree_diff_error,omitempty"`
}

func runJobShow(args []string, stdout, stderr io.Writer) int {
	return showRun(args, stdout, stderr, "run show", "")
}

// showRun backs `run show` and `review show`; a non-empty onlyType refuses a
// run of any other type, checked on the same run the command prints.
func showRun(args []string, stdout, stderr io.Writer, command, onlyType string) int {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print the run (with operational detail) as JSON")
	jobID, ok := parseSingleJobID(fs, args, stderr, command)
	if !ok {
		return parseSingleJobIDExitCode(args)
	}
	var job db.Job
	var payload workflow.JobPayload
	var reason stuckReason
	var reviewStatus reviewStatusDisplay
	var attempts []reviewFallbackAttempt
	if err := withStore(*home, func(store *db.Store) error {
		var err error
		job, err = store.GetJob(context.Background(), jobID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("run %q not found", jobID)
			}
			return err
		}
		if err := checkRunType(job, onlyType, command); err != nil {
			return err
		}
		payload, err = daemonJobPayload(job)
		if err != nil {
			return err
		}
		reason = loadStuckReason(store, job)
		reviewStatus = deriveReviewStatus(context.Background(), store, job, time.Now().UTC())
		// Only a review falls back across models. The rest of the run stays
		// readable when its fallback history is not, but the gap is reported
		// rather than shown as "no fallbacks".
		if job.Type == "review" {
			if attempts, err = loadReviewFallbackAttempts(store, job.ID); err != nil {
				fmt.Fprintf(stderr, "%s: warning: could not read review fallback history: %v\n", command, err)
			}
		}
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", command, err)
		return 1
	}
	processActive := deriveWorktreeProcessActive(job, jobWorktreeLiveness)
	runtimeProcessActive := deriveRuntimeProcessActive(job, jobRuntimeProcessLiveness)
	if *jsonOutput {
		out := jobShowOutput{
			Job:                           newRunJSON(job),
			Payload:                       payload,
			HeadSHA:                       firstNonEmpty(reviewStatus.HeadSHA, payload.HeadSHA),
			ReviewStatus:                  reviewStatus.Status,
			ReviewStatusGrade:             reviewStatus.Grade,
			ReviewStatusAuthority:         reviewStatus.Authority,
			WhyStuck:                      reason.Reason,
			NextRetryAt:                   reason.NextRetryAt,
			SuggestedAction:               reason.SuggestedAction,
			ProcessActive:                 processActive,
			RuntimeProcessActive:          runtimeProcessActive,
			ReadOnlyWorktreeDiff:          payload.ReadOnlyWorktreeDiff,
			ReadOnlyWorktreeDiffTruncated: payload.ReadOnlyWorktreeDiffTruncated,
			ReadOnlyWorktreeDiffError:     payload.ReadOnlyWorktreeDiffError,
			FallbackAttempts:              attempts,
			PrimaryCause:                  reviewFallbackPrimaryCause(attempts),
		}
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", command, err)
			return 1
		}
		return 0
	}
	printJob(stdout, job, payload, reason, processActive, reviewStatus, attempts)
	return 0
}

// jobShowOutput is the JSON shape for `job show --json`: the job, its decoded
// payload, and additive operational detail (#552, #1132). Zero-value detail is
// omitted so a healthy job's JSON is unchanged in spirit.
type jobShowOutput struct {
	Job                           runJSON             `json:"run"`
	Payload                       workflow.JobPayload `json:"payload"`
	HeadSHA                       string              `json:"head_sha,omitempty"`
	ReviewStatus                  string              `json:"review_status,omitempty"`
	ReviewStatusGrade             evidence.Grade      `json:"review_status_grade,omitempty"`
	ReviewStatusAuthority         string              `json:"review_status_authority,omitempty"`
	WhyStuck                      string              `json:"why_stuck,omitempty"`
	NextRetryAt                   string              `json:"next_retry_at,omitempty"`
	SuggestedAction               string              `json:"suggested_action,omitempty"`
	ProcessActive                 bool                `json:"process_active,omitempty"`
	RuntimeProcessActive          *bool               `json:"runtime_process_active,omitempty"`
	ReadOnlyWorktreeDiff          string              `json:"read_only_worktree_diff,omitempty"`
	ReadOnlyWorktreeDiffTruncated bool                `json:"read_only_worktree_diff_truncated,omitempty"`
	ReadOnlyWorktreeDiffError     string              `json:"read_only_worktree_diff_error,omitempty"`
	// FallbackAttempts are the review models this run gave up on, in order,
	// each with the failure class that moved it on (#3070); PrimaryCause is
	// the first one's class. The payload's blocker_class is only the latest.
	FallbackAttempts []reviewFallbackAttempt `json:"fallback_attempts,omitempty"`
	PrimaryCause     string                  `json:"primary_cause,omitempty"`
}

// reviewFallbackAttempt is one review model a run fell back from.
type reviewFallbackAttempt struct {
	Model string `json:"model"`
	Class string `json:"class"`
}

// loadReviewFallbackAttempts lists a run's review model fallbacks in event
// order. An event that names no model (one written before #3070 recorded the
// delivered model) lists it as unknown.
func loadReviewFallbackAttempts(store *db.Store, jobID string) ([]reviewFallbackAttempt, error) {
	events, err := store.ListJobEventsByKind(context.Background(), jobID, reviewModelFallbackEventKind)
	if err != nil {
		return nil, err
	}
	var attempts []reviewFallbackAttempt
	for _, event := range events {
		class, model, ok := parseReviewModelFallbackMessage(event.Message)
		if !ok {
			return nil, fmt.Errorf("decode review_model_fallback event: %q", event.Message)
		}
		attempts = append(attempts, reviewFallbackAttempt{Model: firstNonEmpty(model, "-"), Class: class})
	}
	return attempts, nil
}

// reviewFallbackPrimaryCause is the class of the first model a run fell back
// from: the failure that started the fallbacks, not the latest one.
func reviewFallbackPrimaryCause(attempts []reviewFallbackAttempt) string {
	if len(attempts) == 0 {
		return ""
	}
	return attempts[0].Class
}

// loadStuckReason derives a queued/blocked job's why-stuck reason from its full
// event history (scanning for the LATEST reason-bearing event, which is more
// authoritative than the overall-latest event) and the live resource locks. It is
// best-effort: a lookup error yields the zero reason rather than failing `job
// show`. Non-queued/blocked jobs short-circuit without any query.
func loadStuckReason(store *db.Store, job db.Job) stuckReason {
	state := strings.TrimSpace(job.State)
	if state != string(workflow.JobQueued) && state != string(workflow.JobBlocked) {
		return stuckReason{}
	}
	events, err := store.ListJobEvents(context.Background(), job.ID)
	if err != nil {
		return stuckReason{}
	}
	ev, ok := latestReasonEvent(events)
	locks, _ := store.ListResourceLocks(context.Background())
	return deriveStuckReason(job, ev, ok, locks)
}

// latestReasonEvent returns the last event whose kind is a stuck-reason kind.
func latestReasonEvent(events []db.JobEvent) (db.JobEvent, bool) {
	var found db.JobEvent
	var ok bool
	for _, event := range events {
		for _, kind := range stuckReasonEventKinds {
			if event.Kind == kind {
				found, ok = event, true
				break
			}
		}
	}
	return found, ok
}

func runJobEvents(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run events", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jobID, ok := parseSingleJobID(fs, args, stderr, "run events")
	if !ok {
		return parseSingleJobIDExitCode(args)
	}
	var events []db.JobEvent
	if err := withStore(*home, func(store *db.Store) error {
		var err error
		if _, err = store.GetJob(context.Background(), jobID); err != nil {
			return err
		}
		events, err = store.ListJobEvents(context.Background(), jobID)
		return err
	}); err != nil {
		fmt.Fprintf(stderr, "run events: %v\n", err)
		return 1
	}
	for _, event := range events {
		fmt.Fprintf(stdout, "%s\t%s\n", event.Kind, event.Message)
	}
	return 0
}

type jobWatchOutput struct {
	Job    runJSON        `json:"run"`
	Events []runEventJSON `json:"events"`
	// Held* describe the LAST HOLD OBSERVED WHILE WATCHING, not the settled state
	// (#1887). Named for that distinction deliberately: by the time this object is
	// emitted the job has settled, so a field called why_stuck would assert a
	// present condition that is no longer true. Empty means no hold was seen.
	HeldReason          string `json:"held_reason,omitempty"`
	HeldNextRetryAt     string `json:"held_next_retry_at,omitempty"`
	HeldSuggestedAction string `json:"held_suggested_action,omitempty"`
}

func runJobWatch(args []string, stdout, stderr io.Writer) int {
	return watchRun(args, stdout, stderr, "run watch", "")
}

// watchRun backs `run watch` and `review watch`; a non-empty onlyType refuses
// a run of any other type, checked on the same run the watch loads.
func watchRun(args []string, stdout, stderr io.Writer, command, onlyType string) int {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	poll := fs.Duration("poll", time.Second, "poll interval")
	jsonOutput := fs.Bool("json", false, "print final run and events as JSON")
	transcriptOutput := fs.Bool("transcript", false, "render the retained runtime log as a human-readable transcript")
	logPath := fs.String("log-path", "", "transcript log path override, such as a compressed log (LOG.zst) you unpacked with zstd -dc")
	runtimeName := fs.String("runtime", "", "runtime used to render the transcript")
	jobID, ok := parseSingleJobID(fs, args, stderr, command)
	if !ok {
		return parseSingleJobIDExitCode(args)
	}
	if *poll <= 0 {
		fmt.Fprintf(stderr, "%s poll interval must be positive\n", command)
		return 2
	}
	if *transcriptOutput && *jsonOutput {
		fmt.Fprintf(stderr, "%s: --transcript is incompatible with --json\n", command)
		return 2
	}
	if *transcriptOutput {
		return runJobTranscriptWatch(jobID, *home, *logPath, *runtimeName, *poll, command, onlyType, stdout, stderr)
	}
	return runJobEventWatch(jobID, *home, *poll, *jsonOutput, command, onlyType, stdout, stderr)
}

func runJobEventWatch(jobID, home string, poll time.Duration, jsonOutput bool, command, onlyType string, stdout, stderr io.Writer) int {
	var settled db.Job
	var settledEvents []db.JobEvent
	var held stuckReason
	if err := withStore(home, func(store *db.Store) error {
		lastEvent := int64(0)
		// lastHold suppresses repetition: this loop polls every interval, so an
		// unconditional print would emit the same line for the whole life of a
		// deferral. Only a CHANGE is news.
		lastHold := ""
		// pendingClass/pendingAttempt name the deferral this loop has ALREADY
		// rendered as HOLD, and they are CONSUMED by the one event that deferral
		// pairs with. Two earlier shapes were wrong in opposite directions and each
		// hid or duplicated something: guarding only on the current poll's events
		// could not retract a HOLD already emitted, so a deferral was stated twice;
		// latching on the CLASS then swallowed every later blocker_deferred of that
		// class, so a distinct `attempt 2/3` retry vanished from a live watch, and
		// the class survived even when its own paired event never arrived at all.
		// Identifying the pair by class AND attempt is what closes the split-write
		// window without hiding the retries that follow it.
		pendingClass := ""
		pendingAttempt := 0
		for {
			job, err := store.GetJob(context.Background(), jobID)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("run %q not found", jobID)
				}
				return err
			}
			if err := checkRunType(job, onlyType, command); err != nil {
				return err
			}
			events, err := store.ListJobEvents(context.Background(), jobID)
			if err != nil {
				return err
			}
			if !jsonOutput {
				for _, event := range events {
					if event.ID <= lastEvent {
						continue
					}
					lastEvent = event.ID
					// THE PAYLOAD AND THE EVENT ARE WRITTEN IN SEPARATE STORE
					// OPERATIONS (job_blocker_checkout.go:212 then :217), so a watcher
					// can attach INSIDE that window: it sees the payload, prints HOLD,
					// and the event lands on a later poll. Guarding only on the current
					// poll's events cannot retract a HOLD already emitted, so one
					// deferral was still stated twice under two labels (#1943 F4). Once
					// HOLD has spoken for a deferral, the event it pairs with is
					// redundant - and ONLY that one: consuming the match is what lets a
					// later retry of the same class still be reported.
					// Suppress ONLY the event paired with the hold already announced,
					// matched against the CANONICAL PREFIX the classifiers write:
					// "<class>: attempt <n>/" (job_blocker_checkout.go:215,
					// job_blocker.go:504). Anchoring is load-bearing, not tidiness.
					// Searching the whole message with Contains was wrong twice over:
					// on the class alone it swallowed every later retry once the paired
					// event was missing, and even with the attempt added, the FREE-FORM
					// checkout error is appended after that prefix - so a valid attempt-2
					// message whose detail happens to read ".../tmp/attempt 1/stale has
					// uncommitted changes" matched the stale attempt-1 token and the
					// retry vanished (#1943 f6, twice). The prefix is the only part of
					// the message this code writes the format for; the tail is data.
					// A zero attempt identifies nothing and so suppresses nothing -
					// stating a deferral twice is a smaller fault than hiding a retry.
					if pendingClass != "" && pendingAttempt > 0 &&
						event.Kind == blockerDeferredEventKind &&
						strings.HasPrefix(event.Message, fmt.Sprintf("%s: attempt %d/", pendingClass, pendingAttempt)) {
						pendingClass = ""
						pendingAttempt = 0
						continue
					}
					fmt.Fprintf(stdout, "%s\t%s\n", event.Kind, event.Message)
				}
			}
			if workflow.IsSettledJobState(job.State) {
				settled, settledEvents = job, events
				return nil
			}
			// A DEFERRED JOB NEVER SETTLES, SO THIS LOOP IS WHERE AN OPERATOR SITS
			// BLIND (#1887). Streamed events only help someone already attached when
			// the deferral fired; anyone attaching afterwards sees nothing until the
			// job settles, which is how a review sat queued 16 minutes with no
			// visible cause. The reason is already persisted, so surface it.
			// SURFACE THE HOLD ONLY WHEN NO REASON-BEARING EVENT EXISTS, and the
			// previous version of this was wrong in a way a reviewer caught: the
			// watcher replays EVERY event from index zero, so when a deferral has a
			// blocker_deferred event the operator has already been told, and deriving
			// HOLD from that same event printed the identical quota detail twice under
			// two different labels. It also disproves the comment that used to sit
			// here claiming an operator attaching afterwards "sees nothing" - the
			// events replay, so they see it. What they genuinely cannot see is a hold
			// that lives ONLY in the payload, which is #1887's actual case and the
			// only one this line now speaks for.
			if _, hasReason := latestReasonEvent(events); !hasReason {
				if reason := loadStuckReason(store, job); !reason.empty() {
					held = reason
					line := holdLine(reason)
					if line != lastHold {
						lastHold = line
						// Arm the one-event suppression for the deferral just
						// announced. Re-arming on each CHANGE is what makes a later
						// retry work: attempt 2 renders its own HOLD and then consumes
						// its own paired event.
						pendingClass = reason.Class
						pendingAttempt = reason.Attempt
						if !jsonOutput {
							fmt.Fprintln(stdout, line)
						}
					}
				}
			}
			time.Sleep(poll)
		}
	}); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", command, err)
		return 1
	}
	if jsonOutput {
		output := jobWatchOutput{
			Job:                 newRunJSON(settled),
			Events:              newRunEventsJSON(settledEvents),
			HeldReason:          held.Reason,
			HeldNextRetryAt:     held.NextRetryAt,
			HeldSuggestedAction: held.SuggestedAction,
		}
		if err := writeJSON(stdout, output); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", command, err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "state: %s\n", settled.State)
	return 0
}

// holdLine renders a hold for the watch surfaces. It exists so `job watch` and
// `job watch --transcript` cannot drift: #1887 asks for the hold on `job watch`
// without excluding transcript mode, and two copies of this formatting would let
// one mode gain a field the other silently lacks.
func holdLine(reason stuckReason) string {
	line := "HOLD: " + reason.Reason
	if reason.NextRetryAt != "" {
		line += " (next retry " + reason.NextRetryAt + ")"
	}
	if reason.SuggestedAction != "" {
		line += " [action: " + reason.SuggestedAction + "]"
	}
	return line
}

func runJobTranscriptWatch(jobID, home, requestedLogPath, requestedRuntime string, poll time.Duration, command, onlyType string, stdout, stderr io.Writer) int {
	logPath := strings.TrimSpace(requestedLogPath)
	if logPath == "" {
		paths, err := pathsFromFlag(home)
		if err != nil {
			fmt.Fprintf(stderr, "%s transcript: %v\n", command, err)
			return 1
		}
		logPath = transcript.ResolveJobLogPath(paths.Logs, jobID)
		if _, err := os.Stat(logPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if packed, ok := transcript.CompressedJobLogPath(paths.Logs, jobID); ok {
					fmt.Fprintln(stderr, compressedLogHint(packed))
				}
				fmt.Fprintln(stdout, "transcript unavailable; showing run events")
				return runJobEventWatch(jobID, home, poll, false, command, onlyType, stdout, stderr)
			}
			fmt.Fprintf(stderr, "%s transcript: stat log: %v\n", command, err)
			return 1
		}
	}

	var translator transcript.Translator
	renderer := transcript.NewRenderer(stdout)
	if transcriptStyleTerminal(stdout) {
		renderer = transcript.NewStyledRenderer(stdout)
	}
	err := withStore(home, func(store *db.Store) error {
		job, err := store.GetJob(context.Background(), jobID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("run %q not found", jobID)
			}
			return err
		}
		if err := checkRunType(job, onlyType, command); err != nil {
			return err
		}
		payload, err := daemonJobPayload(job)
		if err != nil {
			return err
		}
		runtimeName, err := resolveTranscriptRuntime(context.Background(), store, job, payload, requestedRuntime)
		if err != nil {
			return err
		}
		translator, err = transcript.NewTranslator(runtimeName)
		if err != nil {
			return err
		}
		if err := renderer.RenderHeader(transcriptHeader(context.Background(), store, job, payload, runtimeName)); err != nil {
			return err
		}
		// THE HOLD IS OBSERVED EVERY POLL, NOT ONCE, and the first version of this
		// got it wrong in the exact way a reviewer proved: it sampled the hold once
		// before Follow, so a hold that BEGAN AFTER startup never printed. Extracting
		// holdLine had made the two watch modes share their FORMATTING and I reported
		// that as non-divergence - it was not, because the POLLING was still
		// different, and the no-log arm passed only because it delegates to the event
		// path, which does poll. Settled already runs on every interval, so the
		// observation belongs here.
		//
		// AND UNLIKE THE EVENT PATH, THERE IS NO NO-REASON-EVENT GUARD HERE ON
		// PURPOSE: transcript mode renders LOG LINES, never job events, so a hold
		// derived from a blocker_deferred event is the only way this operator learns
		// of it and is not the duplicate the event path had to suppress.
		lastHold := ""
		return transcript.Follow(context.Background(), logPath, transcript.FollowOptions{
			PollInterval: poll,
			Settled: func(ctx context.Context) (bool, error) {
				current, err := store.GetJob(ctx, jobID)
				if err != nil {
					return false, err
				}
				if reason := loadStuckReason(store, current); !reason.empty() {
					if line := holdLine(reason); line != lastHold {
						lastHold = line
						fmt.Fprintln(stdout, line)
					}
				}
				return workflow.IsSettledJobState(current.State), nil
			},
		}, func(line string) error {
			return renderer.Render(translator.Translate(line)...)
		})
	})
	if err != nil {
		fmt.Fprintf(stderr, "%s transcript: %v\n", command, err)
		return 1
	}
	if err := renderer.Render(translator.Flush()...); err != nil {
		fmt.Fprintf(stderr, "%s transcript: %v\n", command, err)
		return 1
	}
	return 0
}

func runJobTranscript(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run transcript", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	exportFormat := fs.String("export", "", "export format (md or jsonl)")
	outputPath := fs.String("output", "", "write export to this file instead of stdout")
	logPathFlag := fs.String("log-path", "", "transcript log path override, such as a compressed log (LOG.zst) you unpacked with zstd -dc")
	runtimeNameFlag := fs.String("runtime", "", "runtime used to render the transcript")
	all := fs.Bool("all", false, "export every run matching the bulk filters")
	stateFilter := fs.String("state", "", "bulk mode: comma-separated run states")
	sinceValue := fs.String("since", "", "bulk mode: runs created within this duration")
	jobID := ""
	parseArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		jobID = args[0]
		parseArgs = args[1:]
	}
	if err := fs.Parse(parseArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "run transcript accepts one id or --all")
		return 2
	}
	if jobID == "" && !*all {
		fmt.Fprintln(stderr, "run transcript: provide one id or use --all for bulk export")
		return 2
	}
	if jobID != "" && *all {
		fmt.Fprintln(stderr, "run transcript: an id and --all are mutually exclusive")
		return 2
	}
	format := strings.TrimSpace(*exportFormat)
	if format != "md" && format != "jsonl" {
		fmt.Fprintln(stderr, "run transcript: --export md or --export jsonl is required")
		return 2
	}
	if *all && format != "jsonl" {
		fmt.Fprintln(stderr, "run transcript: --all requires --export jsonl")
		return 2
	}
	if !*all && (strings.TrimSpace(*stateFilter) != "" || strings.TrimSpace(*sinceValue) != "") {
		fmt.Fprintln(stderr, "run transcript: --state and --since require --all")
		return 2
	}
	if *all && (strings.TrimSpace(*logPathFlag) != "" || strings.TrimSpace(*runtimeNameFlag) != "") {
		fmt.Fprintln(stderr, "run transcript: --log-path and --runtime are single-job options")
		return 2
	}

	var bulkExported, bulkMissing, bulkCompressed int
	render := func(w io.Writer) error {
		return withStore(*home, func(store *db.Store) error {
			if *all {
				var err error
				bulkExported, bulkMissing, bulkCompressed, err = exportAllJobTranscripts(context.Background(), store, *home, strings.TrimSpace(*stateFilter), strings.TrimSpace(*sinceValue), w)
				return err
			}
			return exportOneJobTranscript(context.Background(), store, *home, jobID, format, strings.TrimSpace(*logPathFlag), strings.TrimSpace(*runtimeNameFlag), w)
		})
	}
	path := strings.TrimSpace(*outputPath)
	var err error
	if path != "" && path != "-" {
		err = writeTranscriptExport(path, render)
	} else {
		err = render(stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "run transcript: %v\n", err)
		return 1
	}
	if *all {
		fmt.Fprintf(stderr, "run transcript: exported %d runs; skipped %d missing logs\n", bulkExported, bulkMissing)
		if bulkCompressed > 0 {
			fmt.Fprintf(stderr, "run transcript: skipped %d compressed logs; export one by its run id to see how to read it\n", bulkCompressed)
		}
	}
	return 0
}

// compressedLogHint says how to read a job log that is kept compressed.
func compressedLogHint(packed string) string {
	return fmt.Sprintf("the log of this run is compressed; to read it, run: zstd -dc %s > run.log, then repeat this command with --log-path run.log", shellquote.Posix(packed))
}

func exportOneJobTranscript(ctx context.Context, store *db.Store, home, jobID, format, requestedLogPath, requestedRuntime string, w io.Writer) error {
	job, err := store.GetJob(ctx, jobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("run %q not found", jobID)
		}
		return err
	}
	payload, err := daemonJobPayload(job)
	if err != nil {
		return err
	}
	runtimeName, err := resolveTranscriptRuntime(ctx, store, job, payload, requestedRuntime)
	if err != nil {
		return err
	}
	logPath, packed := requestedLogPath, ""
	if logPath == "" {
		paths, err := pathsFromFlag(home)
		if err != nil {
			return err
		}
		logPath = transcript.ResolveJobLogPath(paths.Logs, job.ID)
		packed, _ = transcript.CompressedJobLogPath(paths.Logs, job.ID)
	}
	translator, err := transcript.NewSnapshotTranslator(runtimeName)
	if err != nil {
		return err
	}
	events, err := readTranscriptEvents(logPath, translator)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if packed != "" {
				return errors.New(compressedLogHint(packed))
			}
			return fmt.Errorf("transcript log unavailable at %s", logPath)
		}
		return err
	}
	if format == "md" {
		return transcript.RenderMarkdown(w, transcriptHeader(ctx, store, job, payload, runtimeName), events)
	}
	attempts, err := transcriptAttemptCount(ctx, store, job.ID)
	if err != nil {
		return err
	}
	return transcript.ExportJSONL(w, transcriptExportMetadata(job, payload, runtimeName, attempts), events)
}

func exportAllJobTranscripts(ctx context.Context, store *db.Store, home, stateValue, sinceValue string, w io.Writer) (int, int, int, error) {
	states, err := parseTranscriptStates(stateValue)
	if err != nil {
		return 0, 0, 0, err
	}
	var since time.Time
	if sinceValue != "" {
		duration, err := parseOlderThanDuration(sinceValue)
		if err != nil || duration <= 0 {
			if err == nil {
				err = errors.New("must be positive")
			}
			return 0, 0, 0, fmt.Errorf("invalid --since %q: %w", sinceValue, err)
		}
		since = time.Now().UTC().Add(-duration)
	}
	jobs, err := store.ListTranscriptJobs(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	filtered := jobs[:0]
	for _, job := range jobs {
		if len(states) > 0 && !states[job.State] {
			continue
		}
		if !since.IsZero() {
			created := parseTranscriptStoreTime(job.CreatedAt)
			if created.IsZero() || created.Before(since) {
				continue
			}
		}
		filtered = append(filtered, job)
	}
	sort.Slice(filtered, func(i, j int) bool {
		left, right := parseTranscriptStoreTime(filtered[i].CreatedAt), parseTranscriptStoreTime(filtered[j].CreatedAt)
		if left.Equal(right) {
			return filtered[i].ID < filtered[j].ID
		}
		return left.Before(right)
	})
	paths, err := pathsFromFlag(home)
	if err != nil {
		return 0, 0, 0, err
	}
	exported, missing, compressed := 0, 0, 0
	for _, entry := range filtered {
		job, err := store.GetJob(ctx, entry.ID)
		if err != nil {
			return exported, missing, compressed, err
		}
		payload, err := daemonJobPayload(job)
		if err != nil {
			return exported, missing, compressed, err
		}
		runtimeName, err := resolveTranscriptRuntime(ctx, store, job, payload, "")
		if err != nil {
			return exported, missing, compressed, err
		}
		translator, err := transcript.NewSnapshotTranslator(runtimeName)
		if err != nil {
			return exported, missing, compressed, err
		}
		events, err := readTranscriptEvents(transcript.ResolveJobLogPath(paths.Logs, job.ID), translator)
		if errors.Is(err, os.ErrNotExist) {
			if _, ok := transcript.CompressedJobLogPath(paths.Logs, job.ID); ok {
				compressed++
			} else {
				missing++
			}
			continue
		}
		if err != nil {
			return exported, missing, compressed, err
		}
		attempts, err := transcriptAttemptCount(ctx, store, job.ID)
		if err != nil {
			return exported, missing, compressed, err
		}
		if err := transcript.ExportJSONL(w, transcriptExportMetadata(job, payload, runtimeName, attempts), events); err != nil {
			return exported, missing, compressed, err
		}
		exported++
	}
	return exported, missing, compressed, nil
}

func parseTranscriptStates(value string) (map[string]bool, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	allowed := map[string]bool{
		string(workflow.JobQueued): true, string(workflow.JobRunning): true,
		string(workflow.JobBlocked): true, string(workflow.JobFailed): true,
		string(workflow.JobSucceeded): true, string(workflow.JobCancelled): true,
	}
	states := make(map[string]bool)
	for _, state := range strings.Split(value, ",") {
		state = strings.TrimSpace(state)
		if !allowed[state] {
			return nil, fmt.Errorf("invalid --state value %q", state)
		}
		states[state] = true
	}
	return states, nil
}

func transcriptAttemptCount(ctx context.Context, store *db.Store, jobID string) (int, error) {
	events, err := store.ListJobEvents(ctx, jobID)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, event := range events {
		if event.Kind == string(workflow.JobRunning) {
			count++
		}
	}
	return count, nil
}

func transcriptExportMetadata(job db.Job, payload workflow.JobPayload, runtimeName string, attempts int) transcript.ExportMetadata {
	root := payload.RootJobID
	if strings.TrimSpace(root) == "" {
		root = job.ID
	}
	decision := ""
	if payload.Result != nil {
		decision = payload.Result.Decision
	}
	ended := ""
	if workflow.IsSettledJobState(job.State) {
		ended = job.UpdatedAt
	}
	return transcript.ExportMetadata{
		JobID: job.ID, RootJobID: root, ParentJobID: job.ParentJobID,
		DelegationID: job.DelegationID, Runtime: runtimeName, Agent: job.Agent,
		Action: job.Type, Repo: payload.Repo, Outcome: job.State, Decision: decision,
		AttemptCount: attempts, CreatedAt: job.CreatedAt, EndedAt: ended,
	}
}

func readTranscriptEvents(path string, translator transcript.Translator) ([]transcript.Event, error) {
	log, err := transcript.OpenJobLog(path)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	return transcript.ReadSnapshotEvents(log, translator)
}

func writeTranscriptExport(path string, render func(io.Writer) error) error {
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	keep := false
	defer func() {
		_ = temp.Close()
		if !keep {
			_ = os.Remove(tempPath)
		}
	}()
	if err := temp.Chmod(0o600); err != nil {
		return err
	}
	if err := render(temp); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		return err
	}
	keep = true
	return nil
}

func resolveTranscriptRuntime(ctx context.Context, store *db.Store, job db.Job, payload workflow.JobPayload, requested string) (string, error) {
	if runtimeName := strings.TrimSpace(requested); runtimeName != "" {
		return runtimeName, nil
	}
	if runtimeName := strings.TrimSpace(payload.RuntimeOverride); runtimeName != "" {
		return runtimeName, nil
	}
	agent, err := store.GetAgent(ctx, job.Agent)
	if err == nil {
		if runtimeName := strings.TrimSpace(agent.Runtime); runtimeName != "" {
			return runtimeName, nil
		}
	}
	if payload.Ephemeral != nil {
		if runtimeName := strings.TrimSpace(payload.Ephemeral.Runtime); runtimeName != "" {
			return runtimeName, nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("resolve runtime for reviewer %q: %w", job.Agent, err)
	}
	return "", fmt.Errorf("resolve runtime for reviewer %q: runtime is empty", job.Agent)
}

func runJobRun(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run start", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jobID, ok := parseSingleJobID(fs, args, stderr, "run start")
	if !ok {
		return parseSingleJobIDExitCode(args)
	}
	var latest db.Job
	if err := withStore(*home, func(store *db.Store) error {
		job, err := store.GetJob(context.Background(), jobID)
		if err != nil {
			return err
		}
		if job.State != string(workflow.JobQueued) {
			return fmt.Errorf("run %s is %s; start requires queued", job.ID, job.State)
		}
		payload, err := daemonJobPayload(job)
		if err != nil {
			return err
		}
		// #1641/#1952: refuse only when the walled runtime is the one this job will
		// run as. selectedJobDispatchRuntime mirrors the claiming worker's own
		// precedence — per-job override, then an EPHEMERAL job's spec, then the
		// registered agent row — and an unresolvable runtime yields "" and fails
		// closed inside refuseUnavailableOrgRole. The earlier wording here said
		// "stored agent, then the payload override", which described neither the
		// worker nor this code once the spec took precedence.
		if err := refuseUnavailableOrgRole(context.Background(), store, payload.ActingOrgRole,
			selectedJobDispatchRuntime(context.Background(), store, job, payload), time.Now().UTC()); err != nil {
			return err
		}
		worker := defaultJobWorker(store, stdout, *home)
		// #2359: running a queued job by hand is new heavy work like any dispatch.
		if paths, pathsErr := diskGuardPaths(worker); pathsErr != nil {
			return fmt.Errorf("resolve config paths for janitor admission: %w", pathsErr)
		} else if err := janitorPressureRefusal(context.Background(), store, paths, payload.Repo); err != nil {
			return err
		}
		worker.CommenterFactory = worker.defaultCommenter
		if err := worker.run(context.Background(), job); err != nil {
			return err
		}
		latest, err = store.GetJob(context.Background(), jobID)
		return err
	}); err != nil {
		fmt.Fprintf(stderr, "run start: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "run %s: %s\n", latest.ID, latest.State)
	return 0
}

func runJobRetry(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run retry", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jobID, ok := parseSingleJobID(fs, args, stderr, "run retry")
	if !ok {
		return parseSingleJobIDExitCode(args)
	}
	var job db.Job
	if err := withStore(*home, func(store *db.Store) error {
		var err error
		job, err = workflow.RetryJob(context.Background(), store, jobID)
		return err
	}); err != nil {
		fmt.Fprintf(stderr, "run retry: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "queued retry for run %s\n", job.ID)
	return 0
}

// runJobCancel dismisses jobs (#631). It has two forms sharing the abandon verb
// workflow.CancelJob (which releases the job's locks — a bulk sweep must never
// bypass it with a raw store write):
//
//	single: gitmoot job cancel <id>
//	bulk:   gitmoot job cancel --state blocked [--older-than DUR] [--repo R] [--agent A] [--yes]
//
// Bulk mode activates when --state is set; a positional <id> is then mutually
// exclusive with it. The bulk sub-filters (--older-than/--repo/--agent) require
// --state. Bulk mode is a DRY-RUN by default (prints the selection); --yes commits.
func runJobCancel(args []string, stdout, stderr io.Writer) int {
	return cancelRun(args, stdout, stderr, "run cancel", "")
}

// cancelRun backs `run cancel` and `review cancel`; a non-empty onlyType
// refuses a single run of any other type (checked on the run it cancels) and
// limits the bulk selection to that type.
func cancelRun(args []string, stdout, stderr io.Writer, command, onlyType string) int {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printJobUsage(stderr) }
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	state := fs.String("state", "", "bulk mode: cancel every run in this state (only \"blocked\" is supported)")
	olderThan := fs.String("older-than", "", "bulk mode: only runs at least this old (Go duration like 168h, or a <N>d days suffix)")
	repo := fs.String("repo", "", "bulk mode: only runs whose payload repo is owner/repo")
	agent := fs.String("reviewer", "", "bulk mode: only runs for this reviewer")
	yes := fs.Bool("yes", false, "bulk mode: actually cancel the selection (default is a dry-run preview)")

	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fs.Usage()
		return 0
	}
	// The single form allows flags after the positional id (job cancel <id>
	// --home X), matching the other single-id job subcommands, so pull a leading
	// positional out before flag parsing lets those trailing flags bind. A
	// positional that trails the flags (bulk-flag ordering) is caught by NArg below.
	positional := ""
	parseArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positional = args[0]
		parseArgs = args[1:]
	}
	if err := fs.Parse(parseArgs); err != nil {
		return 2
	}
	extra := fs.Args()
	if positional == "" && len(extra) > 0 {
		positional = extra[0]
		extra = extra[1:]
	}
	if len(extra) > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", command, extra[0])
		printJobUsage(stderr)
		return 2
	}

	if strings.TrimSpace(*state) != "" {
		if strings.TrimSpace(positional) != "" {
			fmt.Fprintf(stderr, "%s: <id> and --state are mutually exclusive (bulk mode cancels a selection, not one run)\n", command)
			return 2
		}
		return runJobCancelBulk(*home, *state, *olderThan, *repo, *agent, onlyType, *yes, stdout, stderr)
	}

	// Single form. The bulk sub-filters only make sense alongside --state.
	if strings.TrimSpace(*olderThan) != "" || strings.TrimSpace(*repo) != "" || strings.TrimSpace(*agent) != "" {
		fmt.Fprintf(stderr, "%s: --older-than, --repo, and --reviewer require --state\n", command)
		return 2
	}
	if strings.TrimSpace(positional) == "" {
		fmt.Fprintf(stderr, "%s requires exactly one id (or --state for bulk mode)\n", command)
		printJobUsage(stderr)
		return 2
	}
	var job db.Job
	if err := withStore(*home, func(store *db.Store) error {
		var err error
		if onlyType != "" {
			found, err := store.GetJob(context.Background(), positional)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("run %q not found", positional)
			}
			if err != nil {
				return err
			}
			if err := checkRunType(found, onlyType, command); err != nil {
				return err
			}
		}
		job, err = workflow.CancelJob(context.Background(), store, positional)
		return err
	}); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", command, err)
		return 1
	}
	fmt.Fprintf(stdout, "cancelled run %s\n", job.ID)
	return 0
}

// runJobCancelBulk selects the blocked jobs matching the filters and either
// previews them (dry-run default) or cancels each via workflow.CancelJob (#631).
// Only "blocked" is accepted for --state: a blocked job is paused awaiting a
// human, so a stale backlog of them is the intended abandon target; other states
// have their own verbs (queued/running -> single cancel, terminal -> retry).
func runJobCancelBulk(home, stateFilter, olderThanArg, repoFilter, agentFilter, onlyType string, apply bool, stdout, stderr io.Writer) int {
	stateFilter = strings.TrimSpace(stateFilter)
	if !strings.EqualFold(stateFilter, string(workflow.JobBlocked)) {
		fmt.Fprintf(stderr, "run cancel: --state %q is not supported; only \"blocked\" runs can be bulk-cancelled (blocked = paused awaiting a human)\n", stateFilter)
		return 2
	}
	var (
		filterByAge  bool
		cutoffMillis int64
	)
	now := time.Now()
	if arg := strings.TrimSpace(olderThanArg); arg != "" {
		age, err := parseOlderThanDuration(arg)
		if err != nil {
			fmt.Fprintf(stderr, "run cancel: invalid --older-than %q: %v\n", arg, err)
			return 2
		}
		if age > 0 {
			filterByAge = true
			cutoffMillis = now.Add(-age).UnixMilli()
		}
	}
	repoFilter = strings.TrimSpace(repoFilter)
	agentFilter = strings.TrimSpace(agentFilter)

	var (
		selected []db.Job
		results  []jobCancelResult
	)
	if err := withStore(home, func(store *db.Store) error {
		jobs, err := store.ListJobsFiltered(context.Background(), db.JobListFilter{State: string(workflow.JobBlocked)})
		if err != nil {
			return err
		}
		selected = selectBlockedJobsForCancel(jobs, repoFilter, agentFilter, onlyType, filterByAge, cutoffMillis)
		if apply {
			for _, job := range selected {
				_, cerr := workflow.CancelJob(context.Background(), store, job.ID)
				results = append(results, jobCancelResult{id: job.ID, err: cerr})
			}
		}
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "run cancel: %v\n", err)
		return 1
	}

	if len(selected) == 0 {
		fmt.Fprintln(stdout, "no blocked runs match the filter")
		return 0
	}

	if !apply {
		fmt.Fprintln(stdout, "ID\tREVIEWER\tREPO\tAGE")
		for _, job := range selected {
			payload, _ := workflow.DecodeJobPayload(job)
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", job.ID, job.Agent, payload.Repo, humanizeJobAge(job, now))
		}
		fmt.Fprintf(stdout, "run again with --yes to cancel %d runs\n", len(selected))
		return 0
	}

	failed := 0
	for _, res := range results {
		if res.err != nil {
			fmt.Fprintf(stdout, "%s\tERROR: %v\n", res.id, res.err)
			failed++
			continue
		}
		fmt.Fprintf(stdout, "%s\tcancelled\n", res.id)
	}
	fmt.Fprintf(stdout, "cancelled %d of %d\n", len(results)-failed, len(results))
	if failed > 0 {
		return 1
	}
	return 0
}

// jobCancelResult pairs a bulk-cancelled job id with the outcome of its
// per-job workflow.CancelJob call.
type jobCancelResult struct {
	id  string
	err error
}

// selectBlockedJobsForCancel filters the job set to blocked jobs matching the
// optional repo/agent filters and (when filterByAge) an updated_at at or before
// cutoffMillis, ordered oldest-first with an id tie-break for a deterministic
// preview and cancel order. Age falls back to created_at when updated_at is
// absent; a job with no parseable timestamp is excluded once an age filter is set.
func selectBlockedJobsForCancel(jobs []db.Job, repoFilter, agentFilter, onlyType string, filterByAge bool, cutoffMillis int64) []db.Job {
	selected := make([]db.Job, 0, len(jobs))
	for _, job := range jobs {
		if job.State != string(workflow.JobBlocked) {
			continue
		}
		if onlyType != "" && job.Type != onlyType {
			continue
		}
		if agentFilter != "" && job.Agent != agentFilter {
			continue
		}
		if repoFilter != "" {
			payload, err := workflow.DecodeJobPayload(job)
			if err != nil || payload.Repo != repoFilter {
				continue
			}
		}
		if filterByAge {
			age := blockedJobAgeMillis(job)
			if age <= 0 || age > cutoffMillis {
				continue
			}
		}
		selected = append(selected, job)
	}
	sort.Slice(selected, func(i, j int) bool {
		ai, aj := blockedJobAgeMillis(selected[i]), blockedJobAgeMillis(selected[j])
		if ai != aj {
			return ai < aj
		}
		return selected[i].ID < selected[j].ID
	})
	return selected
}

// blockedJobAgeMillis is a blocked job's age basis in epoch ms: updated_at
// (stamped by the blocked transition) with a created_at fallback. Returns 0 when
// neither timestamp parses.
func blockedJobAgeMillis(job db.Job) int64 {
	if ms := parseJobTimeMillis(job.UpdatedAt); ms > 0 {
		return ms
	}
	return parseJobTimeMillis(job.CreatedAt)
}

// humanizeJobAge renders how long a job has sat as a compact "24d"/"3h"/"5m"/"2s"
// label relative to now. Unknown (unparseable) ages render "?".
func humanizeJobAge(job db.Job, now time.Time) string {
	ms := blockedJobAgeMillis(job)
	if ms <= 0 {
		return "?"
	}
	d := now.Sub(time.UnixMilli(ms))
	if d < 0 {
		d = 0
	}
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours())/24)
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
}

// parseOlderThanDuration parses a --older-than value: a Go duration (e.g. 168h)
// plus a convenience "<N>d" days suffix (N*24h). A negative value is rejected.
func parseOlderThanDuration(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	if days, ok := strings.CutSuffix(value, "d"); ok {
		n, err := strconv.Atoi(strings.TrimSpace(days))
		if err != nil {
			return 0, fmt.Errorf("expected <N>d days, got %q", value)
		}
		if n < 0 {
			return 0, fmt.Errorf("must not be negative")
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("must not be negative")
	}
	return d, nil
}

func parseSingleJobID(fs *flag.FlagSet, args []string, stderr io.Writer, command string) (string, bool) {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fs.Usage()
		if len(args) == 0 {
			fmt.Fprintf(stderr, "%s requires exactly one id\n", command)
			return "", false
		}
		return "", false
	}
	jobID := args[0]
	if err := fs.Parse(args[1:]); err != nil {
		return "", false
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "%s requires exactly one id\n", command)
		return "", false
	}
	return jobID, true
}

func parseSingleJobIDExitCode(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		return 0
	}
	return 2
}

// retainJobsWithID keeps only the jobs named in keep, preserving input order.
// An empty keep set yields an empty result, which is the correct answer for a
// filter: no matching evidence means no matching jobs, never all of them.
func retainJobsWithID(jobs []db.Job, keep map[string]string) []db.Job {
	retained := make([]db.Job, 0, len(keep))
	for _, job := range jobs {
		if _, ok := keep[job.ID]; ok {
			retained = append(retained, job)
		}
	}
	return retained
}

// filterJobs keeps the jobs matching every non-empty filter, sorted by id. A
// pullRequest of 0 matches any; the payload is decoded at most once per job.
func filterJobs(jobs []db.Job, repoFilter, stateFilter, typeFilter string, pullRequest int) []db.Job {
	stateFilter = strings.TrimSpace(stateFilter)
	filtered := make([]db.Job, 0, len(jobs))
	for _, job := range jobs {
		if (stateFilter == "" || job.State == stateFilter) && (typeFilter == "" || job.Type == typeFilter) {
			filtered = append(filtered, job)
		}
	}
	filtered = retainPayloadMatches(filtered, repoFilter, pullRequest)
	sort.Slice(filtered, func(i, j int) bool {
		return filtered[i].ID < filtered[j].ID
	})
	return filtered
}

// retainPayloadMatches keeps, in order and in place, the jobs whose payload
// names repoFilter (when non-blank) and pullRequest (when non-zero). A payload
// that does not decode matches neither.
func retainPayloadMatches(jobs []db.Job, repoFilter string, pullRequest int) []db.Job {
	repoFilter = strings.TrimSpace(repoFilter)
	if repoFilter == "" && pullRequest == 0 {
		return jobs
	}
	return slices.DeleteFunc(jobs, func(job db.Job) bool {
		payload, err := jobListPayload(job)
		return err != nil ||
			(repoFilter != "" && payload.Repo != repoFilter) ||
			(pullRequest != 0 && payload.PullRequest != pullRequest)
	})
}

// newestJobs keeps the n newest of jobs, then restores filterJobs' id order.
// Job ids are not chronological (they embed the agent, action and a random or
// hashed suffix), so "newest" is decided by created_at, with id breaking ties
// between jobs created in the same second.
func newestJobs(jobs []db.Job, n int) []db.Job {
	if n <= 0 || len(jobs) <= n {
		return jobs
	}
	byAge := slices.Clone(jobs)
	sort.SliceStable(byAge, func(i, j int) bool {
		if byAge[i].CreatedAt != byAge[j].CreatedAt {
			return byAge[i].CreatedAt < byAge[j].CreatedAt
		}
		return byAge[i].ID < byAge[j].ID
	})
	kept := byAge[len(byAge)-n:]
	sort.Slice(kept, func(i, j int) bool { return kept[i].ID < kept[j].ID })
	return kept
}

// jobListPayload decodes a job's payload for display. Every caller only reads
// fields, so it takes the single-parse decoder: on the live store that is
// 4.9 s instead of 17.6 s for 39K payloads (#2914), with identical fields and
// errors. Code that rewrites a payload must use daemonJobPayload instead.
func jobListPayload(job db.Job) (workflow.JobPayload, error) {
	if job.Payload == "" {
		return workflow.JobPayload{
			Repo:        job.Repo,
			PullRequest: job.PullRequest,
			WorkflowID:  job.WorkflowID,
		}, nil
	}
	payload, err := workflow.DecodeJobPayloadForDisplay([]byte(job.Payload))
	if err != nil {
		return workflow.JobPayload{}, fmt.Errorf("parse job payload %q: %w", job.ID, err)
	}
	return payload, nil
}

func printJob(stdout io.Writer, job db.Job, payload workflow.JobPayload, reason stuckReason, processActive bool, reviewStatus reviewStatusDisplay, attempts []reviewFallbackAttempt) {
	fmt.Fprintf(stdout, "id: %s\n", job.ID)
	fmt.Fprintf(stdout, "state: %s\n", job.State)
	if !reason.empty() {
		fmt.Fprintf(stdout, "why_stuck: %s\n", reason.Reason)
		if reason.NextRetryAt != "" {
			fmt.Fprintf(stdout, "next_retry_at: %s\n", reason.NextRetryAt)
		}
		if reason.SuggestedAction != "" {
			fmt.Fprintf(stdout, "suggested_action: %s\n", reason.SuggestedAction)
		}
	}
	if processActive {
		fmt.Fprintln(stdout, "process_active: worktree still has an active process")
	}
	if reviewStatus.Status != "" {
		fmt.Fprintf(stdout, "review_status: %s\n", reviewStatus.Status)
		fmt.Fprintf(stdout, "review_status_grade: %s\n", reviewStatus.Grade)
		fmt.Fprintln(stdout, "review_status_authority: non_authoritative")
	}
	fmt.Fprintf(stdout, "type: %s\n", job.Type)
	fmt.Fprintf(stdout, "reviewer: %s\n", job.Agent)
	model := strings.TrimSpace(job.Model)
	if model == "" {
		model = "-"
	}
	fmt.Fprintf(stdout, "model: %s\n", model)
	if len(attempts) > 0 {
		fmt.Fprintf(stdout, "primary_cause: %s\n", reviewFallbackPrimaryCause(attempts))
		fmt.Fprintln(stdout, "fallback_attempts:")
		for i, attempt := range attempts {
			fmt.Fprintf(stdout, "  %d. %s: %s\n", i+1, fallbackAttemptDisplayModel(attempt.Model), attempt.Class)
		}
	}
	if payload.WorkflowID != "" {
		fmt.Fprintf(stdout, "campaign: %s\n", payload.WorkflowID)
	}
	fmt.Fprintf(stdout, "repo: %s\n", payload.Repo)
	fmt.Fprintf(stdout, "branch: %s\n", payload.Branch)
	fmt.Fprintf(stdout, "pull_request: %d\n", payload.PullRequest)
	if headSHA := firstNonEmpty(reviewStatus.HeadSHA, payload.HeadSHA); headSHA != "" {
		fmt.Fprintf(stdout, "head_sha: %s\n", headSHA)
	}
	if payload.Result != nil {
		fmt.Fprintf(stdout, "decision: %s\n", payload.Result.Decision)
		fmt.Fprintf(stdout, "summary: %s\n", payload.Result.Summary)
	}
	if len(payload.RawOutputs) > 0 {
		fmt.Fprintf(stdout, "raw_outputs: %d retained locally\n", len(payload.RawOutputs))
	}
	if strings.TrimSpace(payload.ReadOnlyWorktreeDiff) != "" {
		fmt.Fprintf(stdout, "read_only_worktree_diff: captured %d bytes", len(payload.ReadOnlyWorktreeDiff))
		if payload.ReadOnlyWorktreeDiffTruncated {
			fmt.Fprint(stdout, " (truncated)")
		}
		fmt.Fprintln(stdout)
	} else if payload.ReadOnlyWorktreeDiffError != "" {
		fmt.Fprintf(stdout, "read_only_worktree_diff_error: %s\n", payload.ReadOnlyWorktreeDiffError)
	}
	printFailureDiagnostics(stdout, payload.FailureDiagnostics)
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err == nil {
		fmt.Fprintf(stdout, "payload: %s\n", string(encoded))
	}
}

// fallbackAttemptDisplayModel is an attempt's selector as the text view shows
// it. --json carries the selector whole; here a character that is not
// printable (a control, or a line or paragraph separator such as U+2028) must
// not break the numbered layout, so such a selector is shown Go-quoted.
func fallbackAttemptDisplayModel(model string) string {
	if strings.ContainsFunc(model, func(r rune) bool { return !strconv.IsPrint(r) }) {
		return strconv.Quote(model)
	}
	return model
}

func printReadOnlyWorktreeDiffSummary(stdout io.Writer, payload workflow.JobPayload, prefix string) {
	if strings.TrimSpace(payload.ReadOnlyWorktreeDiff) != "" {
		fmt.Fprintf(stdout, "%sDIFF: %d bytes captured", prefix, len(payload.ReadOnlyWorktreeDiff))
		if payload.ReadOnlyWorktreeDiffTruncated {
			fmt.Fprint(stdout, " (truncated)")
		}
		return
	}
	if payload.ReadOnlyWorktreeDiffError != "" {
		fmt.Fprintf(stdout, "%sDIFF CAPTURE FAILED: %s", prefix, payload.ReadOnlyWorktreeDiffError)
	}
}

// printFailureDiagnostics renders the FAILURE DIAGNOSTICS block for a job whose
// runtime session ended without producing a gitmoot_result envelope (#806).
// The stderr tail was redacted and size-bounded at capture time.
func printFailureDiagnostics(stdout io.Writer, diag *workflow.FailureDiagnostics) {
	if diag == nil {
		return
	}
	fmt.Fprintln(stdout, "failure_diagnostics:")
	// A delivery that failed before the adapter reported any session evidence has
	// no phase to claim (#1620); print nothing rather than a blank "phase:" line.
	if diag.Phase != "" {
		fmt.Fprintf(stdout, "  phase: %s\n", diag.Phase)
	}
	if diag.ExitCode != nil {
		fmt.Fprintf(stdout, "  exit_code: %d\n", *diag.ExitCode)
	}
	if diag.Signal != "" {
		fmt.Fprintf(stdout, "  signal: %s\n", diag.Signal)
	}
	if diag.SessionID != "" {
		fmt.Fprintf(stdout, "  runtime_session: %s\n", diag.SessionID)
	}
	// The engine's own terminal error for the delivery, printed BEFORE the stderr
	// tail because it is the line that actually distinguishes one exit_code: 1
	// from another (#1620). Redacted and bounded at capture time, same as the tail.
	if diag.DeliveryError != "" {
		fmt.Fprintln(stdout, "  delivery_error:")
		for _, line := range strings.Split(diag.DeliveryError, "\n") {
			fmt.Fprintf(stdout, "    %s\n", line)
		}
	}
	if diag.StderrTail != "" {
		fmt.Fprintln(stdout, "  stderr_tail:")
		for _, line := range strings.Split(diag.StderrTail, "\n") {
			fmt.Fprintf(stdout, "    %s\n", line)
		}
	}
}

// transcriptStyleTerminal reports whether transcript output is going straight
// to an interactive terminal, in which case the styled renderer is safe. Pipes,
// files, and test buffers stay on the byte-stable plain renderer, and NO_COLOR
// (https://no-color.org) always wins.
func transcriptStyleTerminal(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// transcriptHeader assembles the orientation block shown before a transcript:
// job action, agent, runtime/model, workflow label, and the (capped, redacted)
// prompt. Model comes from the durable enqueue-time snapshot on the job row;
// mutable agent/runtime defaults are never re-read for historical jobs.
func transcriptHeader(ctx context.Context, store *db.Store, job db.Job, payload workflow.JobPayload, runtimeName string) transcript.Header {
	return transcript.Header{
		Action:   job.Type,
		Agent:    job.Agent,
		Runtime:  runtimeName,
		Model:    strings.TrimSpace(job.Model),
		Workflow: job.WorkflowID,
		Prompt:   payload.Instructions,
	}
}
