package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	gitutil "github.com/gitmoot/gitmoot/internal/git"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/hubclient"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// Review router (#2171). A seat names the pull request; Gitmoot decides the
// reviewer, runtime and model, deduplicates concurrent requests on the exact
// head, and wakes the requester through the durable awaited-fact channel when
// the verdict is saved. The reviewing job itself is an ordinary review job, so
// every existing gate, evidence and recovery rule applies unchanged.

const (
	reviewRequestExecutionPath = "review_request"
	defaultReviewRequestTTL    = 12 * time.Hour
	// reviewRequestDispatchWindow bounds how long a claim may hold no readable
	// job row before another requester may take it over. Dispatch does real work
	// (read-only worktree allocation, runtime preflight, GitHub reads) before
	// Mailbox.Enqueue, so a claim younger than this is presumed live. It is a
	// LIVENESS bound, not a timeout: exceeding it only permits takeover once the
	// job row is still absent, which means Enqueue never happened.
	reviewRequestDispatchWindow = 10 * time.Minute
)

// reviewRequestState names what the router did with one request. It is part
// of the CLI surface: a requester reads it to know whether anything was spent.
const (
	reviewRequestDispatched    = "dispatched"
	reviewRequestAttached      = "attached"
	reviewRequestVerdictExists = "verdict_exists"
)

type reviewRequestOutput struct {
	State       string   `json:"state"`
	Repo        string   `json:"repo"`
	PullRequest int      `json:"pull_request"`
	HeadSHA     string   `json:"head_sha"`
	Purpose     string   `json:"purpose"`
	Requester   string   `json:"requester"`
	JobID       string   `json:"run_id"`
	JobState    string   `json:"run_state,omitempty"`
	Reviewer    string   `json:"reviewer,omitempty"`
	Model       string   `json:"model,omitempty"`
	ModelPool   []string `json:"model_pool,omitempty"`
	Verdict     string   `json:"verdict,omitempty"`
	// Baseline is the prior head a delta review was bounded to; BaselineSkipped
	// names why a full review was dispatched instead (#2177). Exactly one is set
	// on a dispatch, and neither on an attach or a reused verdict.
	Runtime         string `json:"runtime,omitempty"`
	Baseline        string `json:"baseline,omitempty"`
	BaselineSkipped string `json:"baseline_skipped,omitempty"`
	// Supersedes names the settled part-review job this dispatch replaces
	// (#2405); its verdict keeps blocking until this job lands its own.
	Supersedes string `json:"supersedes,omitempty"`
	// PreMergeReview names the pre-merge review whose saved verdict answers
	// this post-merge request at the same head (#2854): no new review is spent.
	PreMergeReview string `json:"pre_merge_review,omitempty"`
	// StandingObjectionHead names the prior reviewed ancestor head whose
	// blocking changes_requested verdict still stands at this base-merge-only
	// head (#2904): no new review is spent and StandingFindings lists its open
	// blocking findings.
	StandingObjectionHead string   `json:"standing_objection_head,omitempty"`
	StandingFindings      []string `json:"standing_findings,omitempty"`
	// RelatedPRs names each related pull request and the exact head whose tree
	// the review receives read-only (#2509).
	RelatedPRs    []workflow.ReviewRelatedPR `json:"related_prs,omitempty"`
	AwaitedFactID int64                      `json:"awaited_fact_id"`
	NotifyBy      string                     `json:"notify_by"`
	Holds         []string                   `json:"holds,omitempty"`
	WatchCommand  string                     `json:"watch_command,omitempty"`
	// The fields below repeat the names `agent review --json` prints, so a
	// caller that parsed that object reads the same keys here (#2314). `state`
	// above keeps its router meaning (dispatched, attached, verdict_exists);
	// the run's own state is `run_state`.
	Action               string   `json:"action"`
	SelectedAction       string   `json:"selected_action,omitempty"`
	SelectedActionReason string   `json:"selected_action_reason,omitempty"`
	ExecutionPath        string   `json:"execution_path,omitempty"`
	RawOutputCount       int      `json:"raw_output_count"`
	DaemonRunning        bool     `json:"daemon_running,omitempty"`
	SubscriptionHolds    []string `json:"subscription_holds,omitempty"`
}

func runReview(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		printReviewUsage(stdout)
		return 0
	}
	switch args[0] {
	case "request":
		return runReviewRequest(args[1:], stdout, stderr)
	case "list":
		return runReviewList(args[1:], stdout, stderr)
	case "show":
		return runReviewShow(args[1:], stdout, stderr)
	case "watch":
		return runReviewWatch(args[1:], stdout, stderr)
	case "cancel":
		return runReviewCancel(args[1:], stdout, stderr)
	case "status":
		return runReviewStatus(args[1:], stdout, stderr)
	case "level":
		return runReviewLevel(args[1:], stdout, stderr)
	case "prioritize":
		return runReviewPrioritize(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown review subcommand %q\n\n", args[0])
		printReviewUsage(stderr)
		return 2
	}
}

func printReviewUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  gitmoot review request --pr NUMBER [--repo OWNER/REPO] [--head SHA] [--branch NAME] [--purpose code|security|ui|architecture] [--role ROLE] [--ttl DURATION] [--reviewer NAME] [--message TEXT] [--runtime NAME] [--exec-backend local|remote] [--exec-provider e2b|sandboxd|sandboxd-linux] [--model PROVIDER/MODEL] [--effort LEVEL] [--campaign LABEL] [--session REF] [--full] [--post-merge] [--no-execution] [--part NAME [--supersede RUN --reason TEXT]] [--related-pr N]... [--allow-prompt-head-mismatch] [--beyond-round-ceiling REASON] [--background] [--json] [--home DIR] [-- \"review instructions\"]")
	fmt.Fprintln(w, "  gitmoot review status --pr NUMBER [--repo OWNER/REPO] [--json] [--home DIR]")
	fmt.Fprintln(w, "  gitmoot review level --repo OWNER/REPO --pr NUMBER [--gate] [--fresh] [--json] [--home DIR]")
	fmt.Fprintln(w, "  gitmoot review list [--repo owner/repo] [--pr n] [--state state] [--campaign label] [--killed] [--limit n] [--json]")
	fmt.Fprintln(w, "  gitmoot review show <id> [--json]")
	fmt.Fprintln(w, "  gitmoot review watch <id> [--poll 1s] [--json] [--transcript [--log-path path] [--runtime runtime]]")
	fmt.Fprintln(w, "  gitmoot review cancel <id>")
	fmt.Fprintln(w, "  gitmoot review cancel --state blocked [--older-than 168h|7d] [--repo owner/repo] [--reviewer name] [--yes]")
	fmt.Fprintln(w, "  gitmoot review prioritize <id> [--role ROLE] [--home DIR]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "request routes one independent review of the pull request's current (or --head) commit.")
	fmt.Fprintln(w, "Gitmoot picks a review-capable reviewer (or --reviewer), runs it on omp with the [review_router] model pool")
	fmt.Fprintln(w, "for the purpose, falls back to the next model on a provider quota/auth failure, an unknown")
	fmt.Fprintln(w, "model or one the provider will not serve (`code=model_not_found`), or a provider content")
	fmt.Fprintln(w, "refusal (`code=cyber_policy`; the verdict and gitmoot/review-level name the switch, and with")
	fmt.Fprintln(w, "no usable model left, or [repos.\"o/r\".review] policy_refusal = \"stop\", the review ends as")
	fmt.Fprintln(w, "\"policy refusal, no verdict\" with a re-request command in the wake), and")
	fmt.Fprintln(w, "wakes --role (default $GITMOOT_ORG_ROLE) when the verdict is saved. A second request for")
	fmt.Fprintln(w, "the same head attaches to the running review or to its saved verdict; it never spends")
	fmt.Fprintln(w, "another reviewer. No verdict ever triggers a model change.")
	fmt.Fprintln(w, "A quota failure also cools that model down for every review until the provider's reset")
	fmt.Fprintln(w, "(15 minutes when it names none): queued reviews start on the next pool model, and a")
	fmt.Fprintln(w, "fallback passes over cooling models (event review_model_cooldown_skip).")
	fmt.Fprintln(w, "run show lists each model a review fell back from with its failure class, in order, and")
	fmt.Fprintln(w, "names the first one's class primary_cause; payload blocker_class is only the latest.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "A request at a later head of a pull request with a saved verdict is a follow-up: it reviews")
	fmt.Fprintln(w, "only the files whose own change (merge base to head) moved since that verdict, read against")
	fmt.Fprintln(w, "the pull request's merge base, so files a merge of the base branch brought in are not in")
	fmt.Fprintln(w, "it. Findings outside the pull request's own diff never block and are not carried forward.")
	fmt.Fprintln(w, "--full re-reads the whole diff instead.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "prioritize moves a queued review ahead of its repo's other queued jobs, first-moved first,")
	fmt.Fprintln(w, "and records who moved it (event priority_bumped). Other repos keep their place in the queue.")
}

type reviewRequestOptions struct {
	// message exists so `agent review` can route THROUGH this command instead
	// of beside it (#2196). Without it delegation would silently drop the
	// caller's review instructions.
	message string
	// noExecution asks for a no-execution review (#2364). It can only turn
	// the mode on: a repository declaring execution = "none" is a
	// no-execution review whether or not the flag is passed.
	noExecution bool
	// part names one part of a split review (#2372): several reviews of the
	// same head and purpose, each covering a different slice of the change.
	// It scopes the claim, verdict and awaited fact; the same part twice is
	// still one review.
	part string
	// supersede names a settled part-review job whose verdict this request
	// re-reviews at the same head (#2405), and supersedeReason says why. See
	// takeSupersededPartClaim for the contract.
	supersede       string
	supersedeReason string
	// model, effort, workflowID and session are carried so delegation from
	// `agent review` drops NOTHING the caller supplied (#2196 review). --model
	// is load-bearing: every dispatch on this campaign passes
	// --model devin/swe-2, and a review that loses it still runs and still
	// returns a verdict - a STATIC one. That failure is invisible, which is the
	// exact shape this work exists to remove.
	model                   string
	effort                  string
	workflowID              string
	session                 string
	home                    string
	repo                    string
	pr                      int
	head                    string
	branch                  string
	purpose                 string
	role                    string
	ttl                     time.Duration
	reviewer                string
	full                    bool
	allowPromptHeadMismatch bool
	// postMerge reviews an already-merged head (#2265 level 2): findings become
	// follow-ups for the requesting role instead of blocking a merge.
	postMerge      bool
	execBackend    string
	execBackendSet bool
	// execProvider opts this review into a remote provider other than the
	// default E2B ("sandboxd", "sandboxd-linux" or "anysandbox"); it implies --exec-backend
	// remote.
	execProvider string
	// runtime is the operator escape from the omp pin below (#2180). A pinned
	// runtime with no override is a dead end whenever an unavailability hold is
	// written for that runtime: the caller has no second choice to reach for.
	runtime string
	// evidenceManifest pins private evidence files for a remote E2B review
	// (#2476): read, bounded and hash-verified at request time, delivered and
	// re-verified inside the sandbox at provisioning.
	evidenceManifest string
	// relatedPRs are same-repository pull requests whose exact head trees the
	// review receives read-only at .gitmoot-related/pr-N (#2509).
	relatedPRs []int
	// beyondRoundCeiling is the requester's reason for a pre-merge review past
	// the review round ceiling, stop_round + 2 (#3086); without it such a
	// request is refused.
	beyondRoundCeiling    string
	beyondRoundCeilingSet bool
	json                  bool
}

func runReviewRequest(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("review request", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts reviewRequestOptions
	fs.StringVar(&opts.home, "home", "", "home directory to use instead of the current user's home")
	fs.StringVar(&opts.repo, "repo", "", "repository in owner/repo form (defaults to the current checkout)")
	fs.IntVar(&opts.pr, "pr", 0, "pull request number")
	fs.StringVar(&opts.head, "head", "", "exact 40-hex head to review (defaults to the pull request's current head)")
	fs.StringVar(&opts.branch, "branch", "", "pull request head branch (defaults to the pull request's branch)")
	fs.StringVar(&opts.purpose, "purpose", "code", "review purpose: code, security, ui, or architecture")
	fs.StringVar(&opts.role, "role", "", "requesting organization role notified with the verdict (defaults to GITMOOT_ORG_ROLE)")
	fs.DurationVar(&opts.ttl, "ttl", defaultReviewRequestTTL, "how long the requester waits before the wait expires to its parent")
	fs.StringVar(&opts.reviewer, "reviewer", "", "registered reviewer to use instead of the router's choice")
	fs.StringVar(&opts.model, "model", "", "provider/model the review runs on, overriding the pool head")
	fs.StringVar(&opts.effort, "effort", "", "reasoning effort for runtimes that accept one")
	fs.StringVar(&opts.workflowID, "campaign", "", "campaign the review run is filed under")
	fs.StringVar(&opts.session, "session", "", "runtime session the review reuses")
	fs.StringVar(&opts.runtime, "runtime", "", "override the runtime this review dispatches on (default omp)")
	fs.BoolVar(&opts.allowPromptHeadMismatch, "allow-prompt-head-mismatch", false, "dispatch even when a carried finding cites a commit outside this pull request's history")
	fs.StringVar(&opts.execBackend, "exec-backend", "", "execution backend for this review: local or remote (default local)")
	fs.StringVar(&opts.execProvider, "exec-provider", "", "remote provider for this review: e2b (default), sandboxd, sandboxd-linux or anysandbox; a provider other than e2b implies --exec-backend remote and requires its [remote_exec.<provider>] section")
	fs.BoolVar(&opts.full, "full", false, "review the full diff against the PR base even when a prior verdict at an ancestor head could bound the review")
	fs.BoolVar(&opts.postMerge, "post-merge", false, "review an already-merged head; findings become follow-ups instead of blocking a merge. A plain request at a head with an executed pre-merge verdict attaches to that verdict instead of reviewing the same tree again")
	fs.StringVar(&opts.part, "part", "", "one part of a split review of the same head: a slug of letters, digits and dashes (e.g. mm-12-mm-15)")
	fs.StringVar(&opts.supersede, "supersede", "", "re-review at the same head: the settled review (of this --part, or the whole-head review without --part) whose verdict this request replaces once it lands; it must be blocking, an approval whose reviewer declared no evidence mode (stored static_only by default), an approval whose tests_run names no check that ran, or an approval while the findings ledger still lists obligations at that head (see gitmoot findings --at-head); same reviewer only; requires --reason")
	fs.StringVar(&opts.supersedeReason, "reason", "", "why --supersede re-reviews the part; recorded on both runs")
	fs.BoolVar(&opts.noExecution, "no-execution", false, "review by reading code and the exact-head CI evidence only; the reviewer seat cannot run any program (omp, local backend, linux/amd64)")
	fs.StringVar(&opts.beyondRoundCeiling, "beyond-round-ceiling", "", "request a pre-merge review past the review round ceiling (stop_round + 2) anyway; the reason is recorded on the review. Past the ceiling the seat ships with a follow-up issue or redesigns")
	fs.StringVar(&opts.evidenceManifest, "evidence-manifest", "", "absolute path of a JSON manifest (schema_version 1, head_sha, files[{path,bytes,sha256}]) of private files to install read-only into this remote E2B review's sandbox; every file is hash-verified now and again inside the sandbox; requires --exec-backend remote")
	fs.Func("related-pr", "same-repository pull request whose exact head tree the reviewer gets read-only at .gitmoot-related/pr-N; repeatable; the daemon fetches refs/pull/N/head on this host and pins its head now", func(value string) error {
		number, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("want a pull request number, got %q", value)
		}
		opts.relatedPRs = append(opts.relatedPRs, number)
		return nil
	})
	fs.BoolVar(&opts.json, "json", false, "print the request as JSON")
	// Spellings `agent review` uses for the same inputs (#2314), so a caller
	// can move to this command by changing only the verb.
	var headSHA, orgRole string
	fs.StringVar(&headSHA, "head-sha", "", "same as --head")
	fs.StringVar(&orgRole, "org-role", "", "same as --role")
	// --no-fix-target is accepted and ignored (#2586): fix-target routing is
	// gone, and every seat's review command still passes the flag.
	fs.Bool("no-fix-target", false, "accepted for compatibility and ignored: a review never routes a fix")
	fs.Bool("background", false, "accepted for compatibility: the router always queues the review for the daemon")
	var message string
	fs.StringVar(&message, "message", "", "review instructions passed verbatim to the reviewer (same as a trailing positional)")
	if helpRequested(args) {
		return printFlagSetHelp(fs, stdout)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fs.Visit(func(current *flag.Flag) {
		switch current.Name {
		case "exec-backend":
			opts.execBackendSet = true
		case "beyond-round-ceiling":
			opts.beyondRoundCeilingSet = true
		}
	})
	if fs.NArg() == 1 {
		if strings.TrimSpace(message) != "" {
			fmt.Fprintln(stderr, "review request: pass the review instructions once, as --message or as a trailing positional")
			return 2
		}
		opts.message = strings.TrimSpace(fs.Arg(0))
	} else {
		opts.message = strings.TrimSpace(message)
	}
	if fs.NArg() > 1 || opts.pr <= 0 {
		fmt.Fprintln(stderr, "review request requires --pr NUMBER")
		return 2
	}
	if err := workflow.ValidateReviewRelatedPRNumbers(opts.pr, opts.relatedPRs); err != nil {
		fmt.Fprintf(stderr, "review request: %v\n", err)
		return 2
	}
	opts.supersede = strings.TrimSpace(opts.supersede)
	opts.supersedeReason = strings.TrimSpace(opts.supersedeReason)
	if opts.supersede != "" && opts.supersedeReason == "" {
		fmt.Fprintln(stderr, "review request: --supersede re-reviews a settled review at the same head and requires --reason")
		return 2
	}
	if opts.supersede == "" && opts.supersedeReason != "" {
		fmt.Fprintln(stderr, "review request: --reason is only meaningful with --supersede")
		return 2
	}
	for _, alias := range []struct {
		name, alias string
		value       *string
		aliasValue  string
	}{
		{"--head", "--head-sha", &opts.head, headSHA},
		{"--role", "--org-role", &opts.role, orgRole},
	} {
		aliasValue := strings.TrimSpace(alias.aliasValue)
		if aliasValue == "" {
			continue
		}
		if current := strings.TrimSpace(*alias.value); current != "" && !strings.EqualFold(current, aliasValue) {
			fmt.Fprintf(stderr, "review request: %s %q and %s %q disagree; pass one\n", alias.name, current, alias.alias, aliasValue)
			return 2
		}
		*alias.value = aliasValue
	}
	// Refused here, before hub routing, repository resolution or any store
	// access, so an abbreviated head never reaches a dispatch path (#2901).
	if err := dispatchHeadSHAError(opts.head); err != nil {
		fmt.Fprintf(stderr, "review request: %v\n", err)
		return 2
	}
	if part := strings.TrimSpace(opts.part); part != "" && !db.ValidReviewPart(part) {
		fmt.Fprintf(stderr, "review request: --part %q must be 1-64 letters, digits or dashes, starting and ending with a letter or digit\n", part)
		return 2
	}
	opts.part = db.NormalizeReviewPart(opts.part)
	if opts.ttl <= 0 {
		fmt.Fprintln(stderr, "review request: --ttl must be positive")
		return 2
	}
	opts.purpose = strings.ToLower(strings.TrimSpace(opts.purpose))
	opts.role = strings.ToLower(strings.TrimSpace(opts.role))
	// A hub client is routed first: the hub resolves the role ([client] role,
	// or the machine's only hub role), so the local pane and org lookups below
	// apply only to a local request.
	var output reviewRequestOutput
	handled, code := withHubClient(opts.home, opts.role, "review request", stderr, func(ctx context.Context, client *hubclient.Client, role string) error {
		// Refuse what the hub does not take rather than drop it silently.
		var unsupported []string
		for flagName, set := range map[string]bool{
			"--part": opts.part != "", "--supersede": opts.supersede != "", "--effort": opts.effort != "",
			"--campaign": opts.workflowID != "", "--session": opts.session != "", "--branch": opts.branch != "",
			"--ttl": opts.ttl != defaultReviewRequestTTL, "--full": opts.full, "--allow-prompt-head-mismatch": opts.allowPromptHeadMismatch,
			"--exec-backend": opts.execBackendSet, "--exec-provider": opts.execProvider != "", "--runtime": opts.runtime != "",
			"--evidence-manifest": opts.evidenceManifest != "", "--related-pr": len(opts.relatedPRs) != 0, "--beyond-round-ceiling": opts.beyondRoundCeilingSet,
		} {
			if set {
				unsupported = append(unsupported, flagName)
			}
		}
		if len(unsupported) != 0 {
			slices.Sort(unsupported)
			return fmt.Errorf("not available through the hub: %s", strings.Join(unsupported, ", "))
		}
		// The hub applies its own settings; this machine's apply before the
		// text leaves it (#3270).
		paths, err := pathsFromFlag(opts.home)
		if err != nil {
			return err
		}
		repo, err := github.ParseRepository(opts.repo)
		if err != nil {
			return fmt.Errorf("--repo: %w", err)
		}
		events, err := applyReviewPrivacy(ctx, paths, repo.FullName(), false, &opts.message)
		if err != nil {
			return err
		}
		for _, event := range events {
			fmt.Fprintf(stderr, "review request: %s\n", event.Message)
		}
		var answer struct {
			Review   reviewRequestOutput `json:"review"`
			Warnings []string            `json:"warnings"`
		}
		if err := client.Do(ctx, http.MethodPost, "/v1/reviews", role, map[string]any{
			"repo": repo.FullName(), "pr": opts.pr, "head_sha": opts.head, "message": opts.message, "purpose": opts.purpose,
			"reviewer": opts.reviewer, "model": opts.model, "post_merge": opts.postMerge, "no_execution": opts.noExecution,
		}, &answer); err != nil {
			return err
		}
		for _, warning := range answer.Warnings {
			fmt.Fprintln(stderr, warning)
		}
		output = answer.Review
		return nil
	})
	if handled && code != 0 {
		return code
	}
	if !handled {
		if !resolveAgentOrgRole(&opts.role, opts.home, "review request", stderr) {
			return 2
		}
		if opts.role == "" {
			fmt.Fprintln(stderr, "review request: set --role or GITMOOT_ORG_ROLE, or run from a registered seat's pane; the verdict is delivered to that organization role")
			return 2
		}
		err := withStore(opts.home, func(store *db.Store) error {
			var err error
			output, err = requestReview(context.Background(), store, opts, stderr)
			return err
		})
		if err != nil {
			fmt.Fprintf(stderr, "review request: %v\n", err)
			return 1
		}
	}
	if opts.json {
		if err := writeJSON(stdout, output); err != nil {
			fmt.Fprintf(stderr, "review request: %v\n", err)
			return 1
		}
		return 0
	}
	printReviewRequestOutput(stdout, output)
	return 0
}

// effectiveReviewRuntime is the runtime the review will RUN on, which is not
// always the value written to the request: the router emits no override when
// its choice is the agent's own runtime. Model gating must follow the former.
func effectiveReviewRuntime(override, selected string) string {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed
	}
	if trimmed := strings.TrimSpace(selected); trimmed != "" {
		return trimmed
	}
	return runtime.OmpRuntime
}

// reviewRequestRuntime applies the router's omp pin unless the operator named a
// runtime. One site for the pin, so a future caller cannot lose the override.
// reviewRequestInstructions composes the router brief and appends the caller's
// own message when one is given (#2196). The router text comes FIRST so the
// scope, purpose and head framing cannot be displaced by a caller's prose, and
// the caller's message is labelled so a reviewer can tell operator instructions
// from generated framing.
// reviewRequestModel resolves the model a review runs on: an explicit --model
// wins, otherwise the pool head for the effective runtime (#2196 review).
// applyLaterRoundsReviewModel prepends a repository's configured
// later_rounds_model to pool on pre-merge review rounds >= 2 (#3089) and
// returns the routing round computed via ReviewRoundAtHead. Round 1, expired
// trials, other repositories, and invalid settings leave pool unchanged (an
// invalid setting prints the shared decision diagnostic to stderr).
func applyLaterRoundsReviewModel(ctx context.Context, store *db.Store, paths config.Paths, repo string, pr int, head string, pool []string, now time.Time, stderr io.Writer) ([]string, int, error) {
	decision := workflow.ResolveLaterRoundsReviewPool(ctx, store, repo, pr, head, false, pool, now, func(r string, t time.Time) (string, error) {
		return config.LoadLaterRoundsModel(paths, r, t)
	})
	if decision.RoundErr != nil {
		return nil, 0, decision.RoundErr
	}
	if decision.Diagnostic != "" && stderr != nil {
		fmt.Fprintf(stderr, "review request: warning: %s\n", decision.Diagnostic)
	}
	return decision.Pool, decision.Round, nil
}

func reviewRequestModel(opts reviewRequestOptions, runtimeName string, pool []string) string {
	if explicit := strings.TrimSpace(opts.model); explicit != "" {
		return explicit
	}
	return reviewModelForRuntime(runtimeName, pool)
}

func reviewRequestInstructions(opts reviewRequestOptions, repo string, head string, scope *workflow.ReviewScope, noExecution bool) string {
	brief := reviewRouterInstructions(opts.purpose, repo, opts.pr, head, scope, noExecution)
	message := strings.TrimSpace(opts.message)
	if message == "" {
		return brief
	}
	return brief + "\n\nREQUESTER INSTRUCTIONS (verbatim from the dispatching operator):\n" + message
}

func reviewRequestRuntime(override, selected, registered string) string {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed
	}
	// NO OVERRIDE WHEN THE CHOICE IS THE AGENT'S OWN RUNTIME (#2189 round 2).
	// Setting one is not merely redundant: an override must be expressible as
	// `--runtime X`, and a runtime whose sessions are commands cannot be, so a
	// shell candidate the router legitimately selected was refused with
	// "--runtime shell requires --session". The agent already runs on it.
	if trimmed := strings.TrimSpace(selected); trimmed != "" {
		if trimmed == strings.TrimSpace(registered) {
			return ""
		}
		return trimmed
	}
	return runtime.OmpRuntime
}

func requestReview(ctx context.Context, store *db.Store, opts reviewRequestOptions, stderr io.Writer) (reviewRequestOutput, error) {
	output, err := requestReviewJob(ctx, store, opts, stderr)
	if err == nil && !opts.postMerge {
		postFixedReviewLevel(ctx, opts.home, output, stderr)
	}
	return output, err
}

func requestReviewJob(ctx context.Context, store *db.Store, opts reviewRequestOptions, stderr io.Writer) (reviewRequestOutput, error) {
	paths, err := pathsFromFlag(opts.home)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	routerSettings, err := config.LoadReviewRouterSettings(paths)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	pool, err := routerSettings.Models(opts.purpose)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	orgConfig, err := config.LoadOrg(paths)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	if _, ok := orgConfig.Role(opts.role); !ok {
		return reviewRequestOutput{}, fmt.Errorf("unknown organization role %q: the requester must be a registered role so the verdict can be delivered", opts.role)
	}
	// A review with no job-scoped selector is local regardless of process-wide
	// configuration. This makes one remote review unable to reroute another.
	execProvider, selectedExecBackend, err := requestExecProvider(opts.execProvider, optionalStringPointer(opts.execBackend, opts.execBackendSet))
	if err != nil {
		return reviewRequestOutput{}, err
	}
	if err := validateRequestExecProvider(opts.home, execProvider); err != nil {
		return reviewRequestOutput{}, err
	}
	execBackend, err := reviewDispatchExecBackend(selectedExecBackend)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	runner, err := jobSubprocessRunnerForBackend(execBackend)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	repo, record, _, _, err := resolveDispatchRepoIdentity(ctx, store, localAgentDispatchRequest{Action: "review", RepoFlag: opts.repo, jobRunner: runner})
	if err != nil {
		return reviewRequestOutput{}, err
	}
	head := strings.ToLower(strings.TrimSpace(opts.head))
	// Resolved before any claim is taken, so a repository whose policy cannot
	// be read refuses without leaving a claim behind (#2364).
	noExecution, err := reviewRequiresNoExecution(paths, repo.FullName(), opts.noExecution)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	// Every free text of the request, before any of it is stored or sent.
	filterEvents, err := applyReviewPrivacy(ctx, paths, repo.FullName(), strings.TrimSpace(opts.evidenceManifest) != "",
		&opts.message, &opts.supersedeReason, &opts.beyondRoundCeiling)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	for _, event := range filterEvents {
		fmt.Fprintf(stderr, "review request: %s\n", event.Message)
	}
	branch := strings.TrimSpace(opts.branch)
	if head == "" || branch == "" {
		pr, err := jobGitHubClient("", newAgentDispatchGitHubClient(""), runner).GetPullRequest(ctx, repo, int64(opts.pr))
		if err != nil {
			return reviewRequestOutput{}, fmt.Errorf("resolve pull request #%d: %w", opts.pr, err)
		}
		if head == "" {
			head = strings.ToLower(strings.TrimSpace(pr.HeadSHA))
		}
		if branch == "" {
			branch = strings.TrimSpace(pr.HeadRef)
		}
	}
	if err := dispatchHeadSHAError(head); err != nil {
		return reviewRequestOutput{}, err
	}
	var evidence *workflow.ReviewEvidence
	if manifest := strings.TrimSpace(opts.evidenceManifest); manifest != "" {
		// Private evidence travels only through the E2B provisioning path that
		// installs and reads it back; a local or sandboxd review would never
		// receive it, so it is refused rather than silently dropped.
		if execBackend != execbackend.Remote || (execProvider != "" && !strings.EqualFold(execProvider, "e2b")) {
			return reviewRequestOutput{}, errors.New("--evidence-manifest requires a remote E2B review (--exec-backend remote)")
		}
		if noExecution {
			return reviewRequestOutput{}, errors.New("--evidence-manifest cannot be used with a no-execution review: the reviewer could not read the files")
		}
		evidence, err = workflow.LoadReviewEvidence(manifest, head)
		if err != nil {
			return reviewRequestOutput{}, err
		}
	}
	// Related pull requests (#2509) are fetched and pinned on this host NOW,
	// before any claim exists, so a pull request that cannot be fetched refuses
	// the request instead of queueing a review that would miss its tree.
	var related []workflow.ReviewRelatedPR
	if len(opts.relatedPRs) > 0 {
		if err := workflow.ValidateReviewRelatedPRNumbers(opts.pr, opts.relatedPRs); err != nil {
			return reviewRequestOutput{}, err
		}
		if execBackend == execbackend.Remote && !reviewEvidenceProviderAllowed(execProvider) {
			return reviewRequestOutput{}, fmt.Errorf("--related-pr trees are delivered only to local and E2B reviews; this review targets provider %q", execProvider)
		}
		related, err = reviewRelatedPRsResolver(ctx, reviewRelatedPRFetchURL(record, repo), repo.FullName(), opts.relatedPRs)
		if err != nil {
			return reviewRequestOutput{}, err
		}
	}
	// claimPurpose is the purpose component for everything keyed on the review
	// question: claim, subscription, verdict history, loop guard, baseline.
	claimPurpose := db.ReviewRequestPurpose(opts.purpose, opts.postMerge, opts.part)
	subjectKey, err := db.ReviewRequestSubjectKey(repo.FullName(), opts.pr, head, claimPurpose)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	holds, daemonRunning := reviewRequestHolds(paths, opts.home)
	output := reviewRequestOutput{
		Repo:                 repo.FullName(),
		PullRequest:          opts.pr,
		HeadSHA:              head,
		Purpose:              opts.purpose,
		Requester:            opts.role,
		ModelPool:            pool,
		NotifyBy:             "awaited fact wake to " + opts.role,
		Holds:                holds,
		Action:               "review",
		RelatedPRs:           related,
		SelectedAction:       "review",
		SelectedActionReason: reviewRequestSelectedActionReason(opts.purpose),
		ExecutionPath:        reviewRequestExecutionPath,
		DaemonRunning:        daemonRunning,
	}
	// A plain post-merge request at a head that already holds an executed
	// pre-merge verdict attaches to that verdict (#2854) before any claim:
	// the merged tree is the tree it reviewed.
	source, err := postMergeAttachSource(ctx, store, opts, repo.FullName(), head, noExecution, evidence != nil || len(related) > 0)
	if err != nil {
		return reviewRequestOutput{}, err
	}
	if source.ID != "" {
		attached, ok, err := finishPostMergeAttach(ctx, store, output, source, opts)
		if err != nil || ok {
			return attached, err
		}
	}
	// A pre-merge request at a base-merge-only head whose latest effective
	// verdict is still a blocking changes_requested with open blocking findings
	// reports that verdict and wakes the requester without spending a new
	// review (#2904). Anything uncertain falls through to a normal review.
	if standing, blockingSeverity, found, err := standingBaseMergeObjectionSource(ctx, store, opts, record, repo, head, execBackend, runner, claimPurpose, evidence != nil || len(related) > 0); err != nil {
		return reviewRequestOutput{}, err
	} else if found {
		attached, ok, err := finishStandingObjectionAttach(ctx, store, output, standing, opts, claimPurpose, blockingSeverity)
		if err != nil || ok {
			return attached, err
		}
	}
	// One snapshot of the pre-merge round, taken here at the pre-claim
	// boundary after related inputs are fetched and attachments resolved,
	// decides both the model routing and the ceiling (#3115 r7): a verdict
	// settling earlier in this request can no longer split the two.
	var reviewRoutingRound int
	if !opts.postMerge {
		pool, reviewRoutingRound, err = applyLaterRoundsReviewModel(ctx, store, paths, repo.FullName(), opts.pr, head, pool, time.Now().UTC(), stderr)
		if err != nil {
			return reviewRequestOutput{}, err
		}
		output.ModelPool = pool
	}
	// Past the round ceiling a review loop is not converging (#3086): a request
	// that would create a review job is refused unless the seat says why it
	// wants one more round. The check comes before this request publishes or
	// replaces a claim, so no concurrent requester can attach to a claim that
	// is about to be refused. A refused request may still attach to a review
	// another request already holds for this head (queued, dispatching or
	// decided), which creates none.
	ceilingRound, ceilingErr := reviewRoundCeilingCheck(paths, repo.FullName(), opts, reviewRoutingRound)
	if ceilingErr != nil {
		return attachOnlyPastRoundCeiling(ctx, store, output, subjectKey, opts, ceilingErr)
	}
	// The claim is taken on a job id minted here. The claim row — NOT the jobs
	// row — is the mutual exclusion: dispatch takes seconds (worktree allocation,
	// runtime preflight) before Mailbox.Enqueue inserts the job, so during that
	// window the winner's job id is not readable. A loser that treats "job row
	// absent" as "claim is dead" steals the claim and both requesters dispatch,
	// which is the duplicate this table exists to prevent.
	jobID := localAgentJobID("review", "review-router")
	// abandonClaim undoes this request's claim when dispatch fails before a job
	// exists. A normal request releases it; a superseding request moves it back
	// to the job it took it from, so a failed re-review never leaves the part
	// unclaimed (#2405). Either way the old verdict was never touched.
	abandonClaim := func() { releaseUnenqueuedReviewClaim(ctx, store, subjectKey, jobID) }
	var supersededJob db.Job
	if opts.supersede != "" {
		supersededJob, err = takeSupersededPartClaim(ctx, store, subjectKey, repo.FullName(), head, opts, jobID)
		if err != nil {
			return reviewRequestOutput{}, err
		}
		// The re-review runs on the SAME reviewer: the merge gate retires a part
		// objection only with a later verdict from the same reviewer identity
		// for the same part (#2372), so any other reviewer could never clear it.
		opts.reviewer = supersededJob.Agent
		abandonClaim = func() { restoreSupersededPartClaim(ctx, store, subjectKey, jobID, supersededJob.ID, opts.role) }
	} else {
		claim, won, err := store.ClaimReviewRequest(ctx, subjectKey, jobID, claimPurpose, opts.role, reviewRequestOwner())
		if err != nil {
			return reviewRequestOutput{}, err
		}
		if !won {
			attach, takeover, err := resolveLostReviewClaim(ctx, store, claim, time.Now().UTC())
			if err != nil {
				return reviewRequestOutput{}, err
			}
			if !takeover {
				return finishReviewAttach(ctx, store, output, attach, claim, opts)
			}
			// The holder is provably gone: its job ended without a verdict, or it
			// never enqueued one and its claim has aged past the dispatch window.
			// Move the claim; a concurrent requester that wins this CAS instead is
			// the one that dispatches, and this caller attaches to its job.
			moved, err := store.ReplaceReviewRequestJob(ctx, subjectKey, claim.JobID, jobID, opts.role, reviewRequestOwner())
			if err != nil {
				return reviewRequestOutput{}, err
			}
			if !moved {
				current, err := store.GetReviewRequest(ctx, subjectKey)
				if err != nil {
					return reviewRequestOutput{}, err
				}
				attach, takeover, err := resolveLostReviewClaim(ctx, store, current, time.Now().UTC())
				if err != nil || takeover {
					return reviewRequestOutput{}, fmt.Errorf("review request for %s is contended: the claim moved to review %s while this request was resolving; re-run it", subjectKey, current.JobID)
				}
				return finishReviewAttach(ctx, store, output, attach, current, opts)
			}
		}
	}
	reviewer, selectedRuntime, err := selectReviewRouterAgent(ctx, store, repo.FullName(), opts.pr, head, claimPurpose, opts.reviewer, opts.role)
	if err != nil {
		abandonClaim()
		return reviewRequestOutput{}, err
	}
	if opts.supersede != "" {
		newIdentity, _ := workflow.ReviewerIdentity(reviewer.Name, opts.role)
		oldIdentity, _ := workflow.ReviewerIdentity(supersededJob.Agent, supersededPayloadRole(supersededJob))
		if newIdentity == "" || newIdentity != oldIdentity {
			abandonClaim()
			return reviewRequestOutput{}, fmt.Errorf("review request --supersede: reviewer identity %q differs from the superseded review's %q; the merge gate would never let it replace that verdict", newIdentity, oldIdentity)
		}
	}
	effectiveRuntime := effectiveReviewRuntime(opts.runtime, selectedRuntime)
	if err := validateRuntimeExecutionBackend(effectiveRuntime, execBackend); err != nil {
		abandonClaim()
		return reviewRequestOutput{}, err
	}
	if noExecution {
		// Refused here, before a job exists, for what the worker would refuse
		// anyway: the worker re-checks all of it on the job it claims.
		if err := noExecutionReviewDispatchError(effectiveRuntime, execBackend); err != nil {
			abandonClaim()
			return reviewRequestOutput{}, err
		}
	}
	request := localAgentDispatchRequest{
		RepoFlag:   repo.FullName(),
		Agent:      reviewer.Name,
		Action:     "review",
		Background: true,
		// Gated on the EFFECTIVE runtime, not on whether an override was
		// emitted: a review running on the agent's own non-omp runtime must not
		// carry an omp pool model either.
		// AN EXPLICIT --model WINS over the pool head, the same precedence an
		// explicit payload timeout has over the review class floor (#2192): a
		// stated operator choice is not a default to be improved on.
		Model:          reviewRequestModel(opts, effectiveReviewRuntime(opts.runtime, selectedRuntime), pool),
		Effort:         strings.TrimSpace(opts.effort),
		WorkflowID:     strings.TrimSpace(opts.workflowID),
		RuntimeSession: strings.TrimSpace(opts.session),
		ExecBackend:    selectedExecBackend,
		ExecProvider:   execProvider,
		// "e2b" is stored as empty; a named E2B still overrides the
		// [review] remote_provider default (#3095).
		ExecProviderNamed: strings.TrimSpace(opts.execProvider) != "",
		// The router SELECTS the reviewer, so it also chooses the runtime: omp
		// unless the operator names another. The escape matters because a pinned
		// runtime with no override is refused outright whenever an availability
		// hold is written for that runtime (#2181), with nothing to fall back to.
		Runtime:               reviewRequestRuntime(opts.runtime, selectedRuntime, reviewer.Runtime),
		ActingOrgRole:         opts.role,
		OperatorOrigin:        true,
		Home:                  opts.home,
		PullRequest:           opts.pr,
		HeadSHA:               head,
		Branch:                branch,
		PostMergeReview:       opts.postMerge,
		ReviewNoExecution:     noExecution,
		ReviewPart:            opts.part,
		ReviewSupersedes:      opts.supersede,
		ReviewSupersedeReason: opts.supersedeReason,
		ReviewEvidence:        evidence,
		ReviewRelatedPRs:      related,
		SelectedAction:        "review",
		SelectedActionReason:  reviewRequestSelectedActionReason(opts.purpose),
		ExecutionPath:         reviewRequestExecutionPath,
		JobID:                 jobID,
		ReviewPurpose:         opts.purpose,
		ReviewModelPool:       pool,
		ReviewRoutingRound:    reviewRoutingRound,
		ReviewRequester:       opts.role,
		// A carried finding may legitimately cite a commit outside this PR
		// (#2178 round 1): the citation classifier scans the delta brief, and
		// the refusal it prints names this flag, so the flag must exist here.
		AllowPromptHeadMismatch: opts.allowPromptHeadMismatch,
		DispatchWarning: func(warning string) {
			fmt.Fprintf(stderr, "review request: warning: %s\n", warning)
		},
	}
	var scope *workflow.ReviewScope
	if opts.full {
		output.BaselineSkipped = "flag --full"
	} else {
		scope, output.BaselineSkipped, err = resolveDispatchReviewScope(ctx, store, record, repo, request, effectiveRuntime, claimPurpose)
		if err != nil {
			abandonClaim()
			return reviewRequestOutput{}, err
		}
		if scope != nil {
			output.Baseline = scope.PreviousHeadSHA
		}
	}
	request.ReviewScope = scope
	request.Instructions = reviewRequestInstructions(opts, repo.FullName(), head, scope, noExecution)
	if block := reviewEvidenceInstructions(evidence); block != "" {
		request.Instructions += "\n\n" + block
	}
	request.RequiredJobEvents = append(request.RequiredJobEvents, filterEvents...)
	if ceilingRound > 0 {
		// Committed with the queued job, so no review runs past the ceiling
		// without its recorded reason.
		request.RequiredJobEvents = append(request.RequiredJobEvents, db.JobEvent{Kind: workflow.ReviewRoundCeilingOverriddenEventKind,
			Message: fmt.Sprintf("review round %d is past the round ceiling; requested by %s anyway: %s", ceilingRound, opts.role, opts.beyondRoundCeiling)})
	}
	dispatched, err := dispatchLocalAgentJobFromCLI(ctx, store, request)
	if err != nil {
		abandonClaim()
		return reviewRequestOutput{}, err
	}
	if opts.supersede != "" {
		// The new job carries the linkage in its payload from the moment it
		// exists; this event makes it visible from the old job too.
		output.Supersedes = supersededJob.ID
		if err := store.AddJobEvent(ctx, db.JobEvent{JobID: supersededJob.ID, Kind: reviewPartSupersededEventKind,
			Message: fmt.Sprintf("%s re-review %s dispatched by %s at head %s: %s; this verdict stays effective until that job lands its own", supersedeScope(opts.part), dispatched.JobID, opts.role, head, opts.supersedeReason)}); err != nil {
			fmt.Fprintf(stderr, "review request: warning: re-review %s dispatched, but recording it on %s failed: %v\n", dispatched.JobID, supersededJob.ID, err)
		}
	}
	output.State = reviewRequestDispatched
	output.JobID = dispatched.JobID
	output.JobState = dispatched.State
	output.Reviewer = reviewer.Name
	// THE DISPATCHED VALUES, NOT THE POOL HEAD. output.Model was pool[0], which
	// misreports an explicit --model and made a working override look dropped
	// (#2196 review). request.Model and request.Runtime are what the job carries.
	output.Model = request.Model
	// THE RESOLVED RUNTIME, NOT THE OVERRIDE FIELD. request.Runtime is
	// deliberately EMPTY when the router's choice equals the reviewer's
	// registered runtime, which is the normal case for a named reviewer - so
	// reporting it left the printer fabricating "omp" for a review running on
	// claude (#2196 review, P2).
	output.Runtime = effectiveReviewRuntime(opts.runtime, selectedRuntime)
	output.WatchCommand = jobWatchCommand(dispatched.JobID, opts.home)
	if err := subscribeReviewRequester(ctx, store, &output, opts); err != nil {
		return reviewRequestOutput{}, err
	}
	return output, nil
}

// reviewJobStillAnswers reports whether an earlier claimed job can still answer
// the request: it is queued or running, it is blocked awaiting a human, or it
// saved a verdict. A stored result is NOT enough on its own: the daemon's
// dead-runtime recovery writes a synthetic `failed` result, and an agent may
// report `failed` itself, and neither answers "is this head acceptable".
func reviewJobStillAnswers(job db.Job) bool {
	switch job.State {
	case string(workflow.JobQueued), string(workflow.JobRunning), string(workflow.JobBlocked):
		return true
	}
	payload, err := workflow.DecodeJobPayload(job)
	if err != nil {
		return false
	}
	return reviewVerdictDecision(job, payload) != ""
}

// reviewVerdictDecision returns the saved verdict, or "" when the stored result
// is not one (absent, failed, blocked, skipped).
//
// It also requires the JOB to have succeeded. A failed or cancelled job can
// carry a stored verdict, and honouring it pinned the claim forever while
// reporting verdict_exists to every later requester — yet the awaited fact is
// only satisfied from a SUCCEEDED transition, so the waiter timed out against a
// verdict the router said existed (#2172 review round 2). The two must agree,
// and the producer's rule is the authority.
func reviewVerdictDecision(job db.Job, payload workflow.JobPayload) string {
	if strings.TrimSpace(job.State) != string(workflow.JobSucceeded) {
		return ""
	}
	if payload.Result == nil {
		return ""
	}
	switch decision := strings.ToLower(strings.TrimSpace(payload.Result.Decision)); decision {
	case "approved", "changes_requested":
		return decision
	}
	return ""
}

// releaseUnenqueuedReviewClaim frees a claim ONLY when its job was never
// enqueued. dispatchLocalAgentJobFromCLI can fail AFTER Mailbox.Enqueue commits
// — a post-enqueue step erroring on an already-queued review — and releasing
// then would leave a live job with no claim, so the next requester dispatches a
// second reviewer for the same head. Absence of the row is the only safe
// evidence; any read error leaves the claim in place, costing at most one
// dispatch-window wait.
func releaseUnenqueuedReviewClaim(ctx context.Context, store *db.Store, subjectKey, jobID string) {
	if _, err := store.GetJob(ctx, jobID); !errors.Is(err, sql.ErrNoRows) {
		return
	}
	_ = store.ReleaseReviewRequest(ctx, subjectKey, jobID)
}

// reviewPartSupersededEventKind is recorded on a settled review job when
// `review request --supersede` dispatches its re-review (#2405 for parts,
// #2515 for whole-head reviews; the kind keeps its original name so existing
// event queries still find every supersession).
const reviewPartSupersededEventKind = "review_part_superseded"

// supersedeScope names what a --supersede request re-reviews.
func supersedeScope(part string) string {
	if part = strings.TrimSpace(part); part != "" {
		return fmt.Sprintf("part %q", part)
	}
	return "the whole-head review"
}

// takeSupersededPartClaim moves the claim of one part of a split review, or of
// the whole-head review when there is no part (#2515), at one exact head from a
// SETTLED review job to newJobID (#2405).
//
// WHY THIS EXISTS. The merge gate retires a part's objection only with a later
// verdict from the same reviewer identity for the same part at the evaluated
// head (#2372). But the claim outlives its job and a settled verdict counts as
// an answer, so a second request for that part attached to the old verdict
// (local) or was refused as a duplicate (remote): an objection that came from
// a mis-scoped prompt could only be cleared by a new head, which resets every
// other part. --supersede is the audited exit. The same dead end applies to a
// whole-head review (no part): the gate retires its objection only with the
// same reviewer's later whole-head verdict, and a new part can never approve
// the head, so #2515 lets --supersede name a whole-head review too.
//
// CONTRACT (Jarvis 365409):
//   - the named job must hold the claim for EXACTLY this repo, PR, full head,
//     purpose and normalized part (the claim key is all of those);
//   - it must be settled: not queued, running or scheduled for an automatic
//     retry, and carry a BLOCKING verdict, an approval whose reviewer declared
//     no evidence mode, an approval that ran no check (#1247), or an approval
//     at a head where the findings ledger still lists obligations (#2653); any
//     other approval blocks nothing, so there is nothing to supersede;
//   - the claim moves by compare-and-set from that exact job, so of two
//     competing superseders exactly one wins;
//   - NOTHING here touches the old job, its result or findings. Its objection
//     stays effective at the gate until the new job lands a verdict of its
//     own; a queued, failed, cancelled or crashed re-review clears nothing.
func takeSupersededPartClaim(ctx context.Context, store *db.Store, subjectKey, repo, head string, opts reviewRequestOptions, newJobID string) (db.Job, error) {
	claim, err := store.GetReviewRequest(ctx, subjectKey)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Job{}, fmt.Errorf("review request --supersede: no review holds %s at head %s; request it without --supersede", supersedeScope(opts.part), head)
	}
	if err != nil {
		return db.Job{}, err
	}
	if claim.JobID != opts.supersede {
		return db.Job{}, fmt.Errorf("review request --supersede: %s at head %s is held by review %s, not %s", supersedeScope(opts.part), head, claim.JobID, opts.supersede)
	}
	job, err := store.GetJob(ctx, opts.supersede)
	if err != nil {
		return db.Job{}, fmt.Errorf("review request --supersede: review %s: %w", opts.supersede, err)
	}
	payload, err := workflow.DecodeJobPayload(job)
	if err != nil {
		return db.Job{}, fmt.Errorf("review request --supersede: review %s payload: %w", job.ID, err)
	}
	// The claim key already binds repo, PR, head, purpose and part; checking the
	// job's own fields as well refuses a claim row that does not match its job.
	if !strings.EqualFold(strings.TrimSpace(payload.HeadSHA), head) || payload.ReviewPart != strings.ToLower(strings.TrimSpace(opts.part)) || payload.PullRequest != opts.pr {
		return db.Job{}, fmt.Errorf("review request --supersede: review %s reviewed PR %d part %q at head %s, not PR %d part %q at %s", job.ID, payload.PullRequest, payload.ReviewPart, payload.HeadSHA, opts.pr, opts.part, head)
	}
	switch workflow.JobState(job.State) {
	case workflow.JobSucceeded, workflow.JobFailed, workflow.JobCancelled:
	case workflow.JobBlocked:
		if strings.TrimSpace(payload.BlockerRetryAt) != "" {
			return db.Job{}, fmt.Errorf("review request --supersede: review %s is blocked with an automatic retry scheduled at %s; it is not settled", job.ID, payload.BlockerRetryAt)
		}
	default:
		return db.Job{}, fmt.Errorf("review request --supersede: review %s is %s; only a settled review can be superseded", job.ID, job.State)
	}
	decision := ""
	if payload.Result != nil {
		decision = strings.TrimSpace(payload.Result.Decision)
	}
	switch decision {
	case "changes_requested", "blocked", "failed":
	case "approved":
		// An approval whose reviewer declared NO evidence mode stored the
		// engine's static_only default, which is not a claim. A merge gate that
		// requires executed evidence refuses it, and a plain request attaches to
		// it, so without this exit the head could never be approved by that
		// reviewer: jerryfane/herdr#513 ran its checks, wrote evidence beside
		// the gitmoot_result object where it was dropped, and was stuck. A
		// DECLARED static_only, or an executed claim the engine clamped, is the
		// reviewer's own statement and stays outside this route while it names a
		// check that ran.
		if !workflow.EvidenceWasDeclared(*payload.Result) && !workflow.EvidenceWasExecuted(*payload.Result) {
			break
		}
		// #1247: an approval that ran no check approves nothing, and a plain
		// request attaches to it, so this is its only exit at the same head.
		if !workflow.RanACheck(*payload.Result) {
			break
		}
		// #2653: an approval normally blocks nothing, but the findings ledger can
		// still owe obligations at its head - an approval that declared answers
		// recorded as QUOTED, which never discharge. Only a later verdict at this
		// head clears those, and a plain request attaches to this one, so the
		// approval is supersedable exactly when the gate's own predicate still
		// lists an obligation here.
		obligations, err := ledgerObligationsAtHead(ctx, store, opts.home, repo, opts.pr, head)
		if err != nil {
			return db.Job{}, fmt.Errorf("review request --supersede: reading the findings ledger for %s#%d at %s: %w", repo, opts.pr, head, err)
		}
		if len(obligations) == 0 {
			return db.Job{}, fmt.Errorf("review request --supersede: review %s approved %s with recorded evidence=%s and the findings ledger owes nothing at head %s (see `gitmoot findings --repo %s --pr %d --at-head %s`); an approval with no obligations blocks nothing, so there is nothing to supersede", job.ID, supersedeScope(opts.part), strings.TrimSpace(payload.Result.Evidence), head, repo, opts.pr, head)
		}
	default:
		return db.Job{}, fmt.Errorf("review request --supersede: review %s carries no blocking verdict (decision %q); request it without --supersede", job.ID, decision)
	}
	if explicit := strings.TrimSpace(opts.reviewer); explicit != "" && explicit != job.Agent {
		return db.Job{}, fmt.Errorf("review request --supersede: --reviewer %s differs from %s, who reviewed %s; the merge gate retires an objection only with the same reviewer's later verdict", explicit, job.Agent, supersedeScope(opts.part))
	}
	moved, err := store.ReplaceReviewRequestJob(ctx, subjectKey, job.ID, newJobID, opts.role, reviewRequestOwner())
	if err != nil {
		return db.Job{}, err
	}
	if !moved {
		return db.Job{}, fmt.Errorf("review request --supersede: the claim for %s moved away from review %s while this request ran (another re-review won); nothing was dispatched", supersedeScope(opts.part), job.ID)
	}
	return job, nil
}

// restoreSupersededPartClaim gives the claim back to the superseded job when a
// re-review fails before its job exists, so the part is never left unclaimed.
// Like releaseUnenqueuedReviewClaim it acts only when the new job row is
// provably absent; a job that did enqueue keeps the claim it runs under.
func restoreSupersededPartClaim(ctx context.Context, store *db.Store, subjectKey, newJobID, supersededJobID, role string) {
	if _, err := store.GetJob(ctx, newJobID); !errors.Is(err, sql.ErrNoRows) {
		return
	}
	_, _ = store.ReplaceReviewRequestJob(ctx, subjectKey, newJobID, supersededJobID, role, reviewRequestOwner())
}

// supersededPayloadRole is the acting org role stored on a review job, the
// second input of its reviewer identity.
func supersededPayloadRole(job db.Job) string {
	payload, err := workflow.DecodeJobPayload(job)
	if err != nil {
		return ""
	}
	return payload.ActingOrgRole
}

// reviewRequestOwner identifies this process as the claim holder.
func reviewRequestOwner() db.ReviewRequestOwner {
	pid := os.Getpid()
	return db.ReviewRequestOwner{
		PID:          pid,
		PIDStartTime: workflow.RuntimeProcessIdentity(pid),
		BootID:       db.BootID(),
	}
}

// resolveLostReviewClaim answers what a requester that LOST the claim should do.
// It returns the job to attach to (zero when the holder is still dispatching and
// has no job row yet) and whether the claim may be taken over.
//
// Takeover requires PROOF the holder is gone, never an absence a live dispatch
// also produces:
//   - job row readable and still answering  -> attach, no takeover
//   - job row readable and dead without a verdict -> takeover
//   - job row absent, holder process PROVABLY DEAD (same boot, recorded
//     starttime identity gone) -> takeover
//   - job row absent, holder recorded on a DIFFERENT boot -> takeover: the host
//     restarted, so that dispatch cannot still be running
//   - job row absent, holder alive or liveness unknowable -> attach, no takeover
//
// THE AGE BOUND IS A FALLBACK, NOT THE RULE (#2172 review round 2). A clock in
// front of the original race is still that race: a dispatch stalled on a cold
// PR-ref fetch, or stopped by a signal, is SLOW rather than dead, and stealing
// its claim dispatches a second reviewer. The bound now applies only where
// liveness cannot be evaluated at all — a claim written by a binary that
// recorded no owner, or a host with no readable process table.
func resolveLostReviewClaim(ctx context.Context, store *db.Store, claim db.ReviewRequest, now time.Time) (db.Job, bool, error) {
	job, err := store.GetJob(ctx, claim.JobID)
	switch {
	case err == nil:
		return job, !reviewJobStillAnswers(job), nil
	case !errors.Is(err, sql.ErrNoRows):
		return db.Job{}, false, err
	}
	if boot, current := strings.TrimSpace(claim.OwnerBootID), db.BootID(); boot != "" && current != "" {
		if boot != current {
			return db.Job{}, true, nil
		}
		if live, known := workflow.RuntimeProcessLiveness(claim.OwnerPID, claim.OwnerPIDStartTime); known {
			return db.Job{}, !live, nil
		}
	}
	claimed, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(claim.UpdatedAt))
	if parseErr != nil {
		// An unreadable timestamp must not authorize a takeover: failing closed
		// costs one re-run, failing open costs a duplicate reviewer.
		return db.Job{}, false, nil
	}
	return db.Job{}, now.Sub(claimed) > reviewRequestDispatchWindow, nil
}

// attachDiscardedInputs names what an ATTACHING request supplied and did not
// get (#2196 review, P2). A caller whose request attached to someone else's
// running review is told it is awaiting a verdict; without this it is NOT told
// that its own reviewer and message were discarded, so it waits on a
// review it believes it commissioned. That is this campaign's central defect at
// the dispatch surface, and the remedy is the one #2194 already uses: say what
// did not happen.
func attachDiscardedInputs(output reviewRequestOutput, opts reviewRequestOptions) []string {
	var holds []string
	if reviewer := strings.TrimSpace(opts.reviewer); reviewer != "" && !strings.EqualFold(reviewer, output.Reviewer) {
		holds = append(holds, fmt.Sprintf("your --reviewer %s was NOT used: this attached to %s's running review", reviewer, output.Reviewer))
	}
	if strings.TrimSpace(opts.message) != "" {
		holds = append(holds, "your review instructions were NOT sent: the running review carries the instructions of whoever dispatched it")
	}
	if wanted := strings.TrimSpace(opts.runtime); wanted != "" && !strings.EqualFold(wanted, output.Runtime) {
		holds = append(holds, fmt.Sprintf("your --runtime %s was NOT used: the running review is on %s", wanted, firstNonEmpty(output.Runtime, "an unreported runtime")))
	}
	if model := strings.TrimSpace(opts.model); model != "" && !strings.EqualFold(model, output.Model) {
		holds = append(holds, fmt.Sprintf("your --model %s was NOT used: the running review carries %s", model, output.Model))
	}
	return holds
}

func finishReviewAttach(ctx context.Context, store *db.Store, output reviewRequestOutput, job db.Job, claim db.ReviewRequest, opts reviewRequestOptions) (reviewRequestOutput, error) {
	// Private evidence is pinned into the job a request CREATES (#2476). An
	// existing review cannot receive it, so attaching would report a review
	// the caller believes has the files when no file reaches any sandbox.
	// Refuse, naming the holder, before subscribing to its verdict.
	if strings.TrimSpace(opts.evidenceManifest) != "" {
		return reviewRequestOutput{}, fmt.Errorf("--evidence-manifest cannot attach to existing review %s (%s) for this head: evidence is pinned only into a newly dispatched review; settle or cancel that review first", firstNonEmpty(job.ID, claim.JobID), firstNonEmpty(job.State, "dispatching"))
	}
	// Related trees are likewise pinned only into a dispatched job (#2509): an
	// attach is honest only when the running review already carries exactly
	// the requested pull requests at the same heads.
	var existingRelated []workflow.ReviewRelatedPR
	if payload, err := workflow.DecodeJobPayload(job); err == nil && job.ID != "" {
		existingRelated = payload.ReviewRelatedPRs
	}
	if len(output.RelatedPRs) > 0 && !sameReviewRelatedPRs(output.RelatedPRs, existingRelated) {
		return reviewRequestOutput{}, fmt.Errorf("--related-pr cannot attach to existing review %s (%s) for this head: it carries related pull requests %s, not the requested %s; settle or cancel that review first", firstNonEmpty(job.ID, claim.JobID), firstNonEmpty(job.State, "dispatching"), describeReviewRelatedPRs(existingRelated), describeReviewRelatedPRs(output.RelatedPRs))
	}
	output.RelatedPRs = existingRelated
	output.State = reviewRequestAttached
	output.JobID = firstNonEmpty(job.ID, claim.JobID)
	output.JobState = job.State
	output.Reviewer = job.Agent
	output.Model = job.Model
	output.Runtime = job.Runtime
	output.WatchCommand = jobWatchCommand(output.JobID, opts.home)
	if job.ID == "" {
		// The holder is inside its dispatch window: the job is real and coming,
		// it is simply not insertable-and-readable yet.
		output.JobState = "dispatching"
	}
	if payload, err := workflow.DecodeJobPayload(job); err == nil {
		if decision := reviewVerdictDecision(job, payload); decision != "" {
			output.State = reviewRequestVerdictExists
			output.Verdict = decision
		}
		if len(payload.ReviewModelPool) > 0 {
			output.ModelPool = payload.ReviewModelPool
		}
		if strings.TrimSpace(payload.Model) != "" {
			output.Model = payload.Model
		}
		// The job's OVERRIDE wins over its registered runtime: that is what it
		// is running on. Left unset, every attach printed the fabricated "omp".
		if strings.TrimSpace(payload.RuntimeOverride) != "" {
			output.Runtime = payload.RuntimeOverride
		}
	}
	// NO OVERRIDE MEANS THE AGENT'S OWN RUNTIME, which is what the job will run
	// on - resolved from the agent row rather than guessed, because the job row
	// carries the override and not the registered runtime (#2196 review, P2).
	if strings.TrimSpace(output.Runtime) == "" && strings.TrimSpace(output.Reviewer) != "" {
		if agent, err := store.GetAgent(ctx, output.Reviewer); err == nil {
			output.Runtime = agent.Runtime
		}
	}
	output.Holds = append(output.Holds, attachDiscardedInputs(output, opts)...)
	if err := subscribeReviewRequester(ctx, store, &output, opts); err != nil {
		return reviewRequestOutput{}, err
	}
	return output, nil
}

// subscribeReviewRequester registers the requester's durable interest in the
// exact-head verdict. The subscription rechecks canonical state on insert, so a
// verdict that already exists wakes the requester immediately, and one saved
// later wakes it from the job's own state transition — never from gate
// advancement and never from a process that has to still be alive.
func subscribeReviewRequester(ctx context.Context, store *db.Store, output *reviewRequestOutput, opts reviewRequestOptions) error {
	factID, holds, err := subscribeRoleToReviewVerdict(ctx, store, opts.role, output.Repo, output.PullRequest, output.HeadSHA, db.ReviewRequestPurpose(output.Purpose, opts.postMerge, opts.part), opts.ttl)
	if err != nil {
		return err
	}
	output.Holds = append(output.Holds, holds...)
	output.SubscriptionHolds = holds
	output.AwaitedFactID = factID
	return nil
}

// subscribeRoleToReviewVerdict registers a role's wait on ONE review verdict at
// ONE exact head. Extracted from `review request` so `agent review` can attach
// the same wait (#2194): 687 of 688 reviews on this box were dispatched by
// `agent review`, which subscribed nobody, so every verdict reached its
// requester by a coordinator relaying it BY HAND. Twice on 2026-09-15 a verdict
// was published and the requester went on waiting for it - invisible from both
// ends, which is the failure the subscription exists to prevent.
//
// The subscription is PURPOSE-SCOPED: a code verdict must not satisfy a security
// request at the same head, which is exactly what the bare verdict key does.
// `gitmoot org await review` keeps the bare key and its any-purpose semantics;
// the producer resolves both.
func subscribeRoleToReviewVerdict(ctx context.Context, store *db.Store, role string, repo string, pullRequest int, headSHA string, purpose string, ttl time.Duration) (int64, []string, error) {
	return subscribeRoleToReviewVerdictWhen(ctx, store, role, repo, pullRequest, headSHA, purpose, ttl, nil)
}

// subscribeRoleToReviewVerdictWhen is subscribeRoleToReviewVerdict that, with
// pre set, commits only when pre holds in the subscription's own transaction,
// and otherwise returns an error matching db.ErrAwaitedFactPreconditionFailed
// with nothing written.
func subscribeRoleToReviewVerdictWhen(ctx context.Context, store *db.Store, role string, repo string, pullRequest int, headSHA string, purpose string, ttl time.Duration, pre *db.AwaitedFactPrecondition) (int64, []string, error) {
	verdictKey, err := db.ReviewRequestSubjectKey(repo, pullRequest, headSHA, purpose)
	if err != nil {
		return 0, nil, err
	}
	// One live wait per role and subject: a requester that asks twice keeps its
	// original wait AND ITS ORIGINAL DEADLINE.
	//
	// THIS PRE-CHECK IS LOAD-BEARING AND NOT MERELY A FAST PATH (#2194 review).
	// SubscribeAwaitedFact's ON CONFLICT arm EXTENDS the deadline whenever the
	// joiner's is later (#2176, so a short later ask cannot expire a long
	// earlier one). Every repeat dispatch computes now+ttl, which is always
	// later - so without this short-circuit a role that re-dispatches the same
	// review would silently push its own expiry out on each attempt, and a wait
	// that never expires never escalates to its parent. Deleting this loop is a
	// behaviour change, not a simplification.
	waiting, err := store.ListAwaitedFacts(ctx, role, db.AwaitedFactStateWaiting)
	if err != nil {
		return 0, nil, err
	}
	// A conditional subscription always reaches the commit-time check: an
	// existing wait must not stand in for it. A check that fails writes
	// nothing, so the deadline is not extended either; one that holds
	// satisfies the wait at once, which makes the extension moot.
	for _, fact := range waiting {
		if pre == nil && fact.SubjectKind == db.AwaitedFactSubjectReviewVerdict && fact.SubjectKey == verdictKey {
			return fact.ID, nil, nil
		}
	}
	fact, skipped, err := store.SubscribeAwaitedFact(ctx, db.AwaitedFactSubscription{
		WaiterRole:   role,
		SubjectKind:  db.AwaitedFactSubjectReviewVerdict,
		SubjectKey:   verdictKey,
		Deadline:     time.Now().UTC().Add(ttl),
		Precondition: pre,
	})
	if err != nil {
		return 0, nil, fmt.Errorf("subscribe %s to the verdict: %w", role, err)
	}
	// A head-blind review cannot satisfy an exact-head wait, so a requester that
	// is never told about it waits the full TTL believing a review is coming.
	// Say so at request time instead (#2130 makes this shape common).
	var holds []string
	for _, skip := range skipped {
		hold := fmt.Sprintf("review %s recorded no head, so it cannot satisfy this exact-head wait", skip.JobID)
		if skip.ExternallyDriven {
			hold += " (externally driven: its attribution row is not head-bound)"
		}
		holds = append(holds, hold)
	}
	return fact.ID, holds, nil
}

// reviewRuntimeForCandidate picks the runtime this candidate will actually run
// on, given any availability hold on the REQUESTER's role (#2187).
//
// THE DEFECT THIS CLOSES: selection pinned omp without consulting availability,
// and refuseUnavailableOrgRole then tested that already-made choice at dispatch
// - one layer too late, where the only remaining move is to refuse. On
// 2026-09-14 two seats spent three dispatch attempts and two escalations
// discovering that a review they were OBLIGED to obtain could not be
// dispatched, and the remedy they were given was to type the runtime by hand.
// A router that picks a runtime it could have known was walled has handed its
// own job to the caller.
//
// Order is deliberate: the omp pin first, because the router owns the runtime
// when it selects the reviewer; then the candidate's OWN registered runtime,
// which it is provisioned for. Shell is never auto-selected - its "runtime ref"
// is a command, so a review dispatched onto it would run the agent's script
// instead of a model.
func reviewRuntimeForCandidate(agent db.Agent, incident db.OrgRoleUnavailable, held bool) (string, bool) {
	options := []string{runtime.OmpRuntime}
	if registered := strings.TrimSpace(agent.Runtime); registered != "" && registered != runtime.OmpRuntime {
		options = append(options, registered)
	}
	registered := strings.TrimSpace(agent.Runtime)
	for _, option := range options {
		if held && orgRoleUnavailableRefusesRuntime(incident, option) {
			continue
		}
		// THE TWO VERBS MUST AGREE ON IDENTICAL FLEET STATE (#2189 round 2).
		// A shell-only fleet under an omp hold used to have `review request`
		// REFUSE while `agent review` dispatched the script - same repo, same
		// PR, same holds, different answer depending on which verb was typed.
		// The cause was applying the override-usability property to the
		// candidate's OWN runtime, which needs no override at all.
		if option == registered {
			return option, true
		}
		// EXCLUDED BY PROPERTY, NOT BY NAME (#2189 review). Shell used to be
		// named here, and a name-skip is an exemption that does not look like
		// one - the shape that let Engine.Store survive seven rounds of deleting
		// exemption lists. The real constraint is that the router selects a
		// runtime WITHOUT a session, and a runtime whose sessions are commands
		// refuses exactly that. Ask the resolver instead of hardcoding which
		// runtime that is today.
		if _, _, err := resolveJobRuntimeOverride(option, ""); err != nil {
			continue
		}
		return option, true
	}
	return "", false
}

// reviewRuntimeForOperatorNamedAgent is reviewRuntimeForCandidate with the
// preference reversed: the named agent's OWN runtime first, the omp pin only as
// the escape when that runtime is walled. Same usability property, same hold
// check, opposite order - because here the operator chose the agent and its
// runtime is part of that choice (#2187).
func reviewRuntimeForOperatorNamedAgent(agent db.Agent, incident db.OrgRoleUnavailable, held bool) (string, bool) {
	// The agent's OWN runtime is checked against the hold only. The usability
	// property - "can this runtime be selected without a session?" - applies to
	// a runtime we would SET AS AN OVERRIDE, not to the runtime the agent is
	// already registered on: a shell agent runs its own command and needs no
	// override, so testing it as one rerouted script agents onto omp and would
	// have run a model instead of the operator's script.
	registered := strings.TrimSpace(agent.Runtime)
	if registered != "" && !(held && orgRoleUnavailableRefusesRuntime(incident, registered)) {
		return registered, true
	}
	// A HELD SCRIPT AGENT REFUSES; IT DOES NOT ESCAPE TO omp (#2189 round 2).
	// A shell-scoped hold is reachable - any known runtime name can be walled,
	// and a shell job failing with a quota signature writes one - and taking the
	// omp escape would run a MODEL review under the script agent's identity,
	// which is the exact harm this function exists to prevent. A script has no
	// model fallback, so there is nothing to fall back to.
	if registered == runtime.ShellRuntime {
		return "", false
	}
	for _, option := range []string{runtime.OmpRuntime} {
		if held && orgRoleUnavailableRefusesRuntime(incident, option) {
			continue
		}
		if _, _, err := resolveJobRuntimeOverride(option, ""); err != nil {
			continue
		}
		return option, true
	}
	return "", false
}

// reviewModelForRuntime enforces the invariant this work has now broken THREE
// times from three directions (#2189 review P1):
//
//		MODEL AND RUNTIME MUST BE CHOSEN TOGETHER.
//
//	 1. #2186 round 4: runtime parity forced a claude reviewer onto omp, stripping
//	    its auth profile.
//	 2. Same round: the pool head was pinned as payload.Model regardless of the
//	    effective runtime, handing an omp-qualified model to a claude reviewer.
//	 3. Here: the RUNTIME was demoted away from omp for availability while the
//	    omp-qualified pool model stayed - producing a job that runs and dies at
//	    delivery instead of a review. Demoting turned a clear refusal into a
//	    silent late failure, which is worse than what it replaced.
//
// THE GENERAL FORM, after a FOURTH arrival walked around the narrow one
// (#2189 round 2): ANY model reaching a dispatch must be resolvable by the
// runtime that dispatch will use, WHATEVER ITS SOURCE. This function binds the
// POOL model; an operator-supplied --model is bound by routerChosenReviewRuntime,
// which refuses to reroute underneath one. Stating the rule about pool models
// only was a correct rule written narrowly enough that the next arrival - an
// operator flag - walked straight past it.
//
// The pool is an OMP provider/model chain, so it may only be used when the
// review actually runs on omp. Off omp the agent's own configured model is the
// only valid choice, and the router states nothing.
func reviewModelForRuntime(selectedRuntime string, pool []string) string {
	if strings.TrimSpace(selectedRuntime) != runtime.OmpRuntime || len(pool) == 0 {
		return ""
	}
	return pool[0]
}

// selectReviewRouterAgent picks the registered agent that will carry the
// review. The agent supplies identity and repo access; runtime and model come
// from the router, so any review-capable agent scoped to the repository will
// do, and an omp-native one is preferred so the override changes nothing.
func selectReviewRouterAgent(ctx context.Context, store *db.Store, repo string, pullRequest int, headSHA, purpose, explicit, role string) (db.Agent, string, error) {
	incident, held, err := store.GetActiveOrgRoleUnavailable(ctx, role, time.Now().UTC())
	if err != nil {
		return db.Agent{}, "", err
	}
	if explicit = strings.TrimSpace(explicit); explicit != "" {
		agent, err := store.GetAgent(ctx, explicit)
		if err != nil {
			return db.Agent{}, "", fmt.Errorf("reviewer %q: %w", explicit, err)
		}
		if !agentHasCapability(agent.Capabilities, "review") {
			return db.Agent{}, "", fmt.Errorf("reviewer %q is not registered with the review capability", explicit)
		}
		// A NAMED reviewer is routed own-first on BOTH verbs (#2189 round 2).
		// The auth-profile rationale - rerouting an unwalled agent strips the
		// profile ApplyJobRuntimeOverride clears - does not depend on which verb
		// the caller typed, and a router whose answer changes with the verb is a
		// weaker guarantee than one answer. Only a reviewer the ROUTER picked is
		// routed omp-first, because there the router chose the agent too.
		selected, ok := reviewRuntimeForOperatorNamedAgent(agent, incident, held)
		if !ok {
			return db.Agent{}, "", unavailableReviewRuntimeError(role, incident)
		}
		return agent, selected, nil
	}
	agents, err := store.ListAgents(ctx)
	if err != nil {
		return db.Agent{}, "", err
	}
	candidates := make([]db.Agent, 0, len(agents))
	for _, agent := range agents {
		if !agentHasCapability(agent.Capabilities, "review") || agentHasCapability(agent.Capabilities, "implement") {
			continue
		}
		allowed, err := store.AgentCanAccessRepo(ctx, agent.Name, repo)
		if err != nil {
			return db.Agent{}, "", err
		}
		if allowed {
			candidates = append(candidates, agent)
		}
	}
	if len(candidates) == 0 {
		return db.Agent{}, "", fmt.Errorf("no review-only reviewer is registered for %s; register one with `gitmoot reviewer subscribe <name> --runtime omp --session fresh:<suffix> --role reviewer --repo %s --capability review` or pass --reviewer", repo, repo)
	}
	// A SECOND PURPOSE AT THE SAME HEAD MUST NOT BE REFUSED AS A LOOP (#2172
	// review rounds 2-4). "Answered" is scoped to the PURPOSE being requested,
	// exactly as DetectReviewLoop now is: an agent holding a code verdict here
	// has not answered a security request, so it is neither deprioritized nor
	// grounds for refusal. Round 4 caught this map still purpose-blind while
	// the guard behind it had been fixed - the refusal below fired for every
	// candidate whenever a same-head verdict of ANY purpose existed, which is
	// the documented contract failing on the selection path.
	answered := map[string]bool{}
	wantPurpose := strings.ToLower(strings.TrimSpace(purpose))
	if wantPurpose == "" {
		wantPurpose = db.DefaultReviewPurpose
	}
	if verdicts, err := store.SucceededReviewVerdicts(ctx, repo, pullRequest); err == nil {
		for _, verdict := range verdicts {
			if !strings.EqualFold(verdict.HeadSHA, headSHA) {
				continue
			}
			got := strings.ToLower(strings.TrimSpace(verdict.ReviewPurpose))
			if got == "" {
				got = db.DefaultReviewPurpose
			}
			if got != wantPurpose {
				continue
			}
			answered[strings.ToLower(strings.TrimSpace(verdict.Agent))] = true
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		leftFree, rightFree := !answered[strings.ToLower(candidates[i].Name)], !answered[strings.ToLower(candidates[j].Name)]
		if leftFree != rightFree {
			return leftFree
		}
		left, right := candidates[i].Runtime == runtime.OmpRuntime, candidates[j].Runtime == runtime.OmpRuntime
		if left != right {
			return left
		}
		return candidates[i].Name < candidates[j].Name
	})
	if answered[strings.ToLower(candidates[0].Name)] {
		return db.Agent{}, "", fmt.Errorf("every review-only reviewer for %s already holds a %s verdict at head %s, so a repeat of the same purpose would be refused as a review loop; register another review-only reviewer, ask a different purpose, or pass --reviewer", repo, wantPurpose, headSHA)
	}
	// ROUTE AROUND THE HOLD RATHER THAN REFUSE AT DISPATCH. Candidates are
	// already ordered by the loop guard and the omp preference, so a hold
	// DEMOTES a candidate instead of failing the request.
	for _, candidate := range candidates {
		if selected, ok := reviewRuntimeForCandidate(candidate, incident, held); ok {
			return candidate, selected, nil
		}
	}
	return db.Agent{}, "", unavailableReviewRuntimeError(role, incident)
}

// unavailableReviewRuntimeError names the runtime the hold is scoped to and
// when it lifts. The refusal two seats hit on 2026-09-14 named neither, which
// is why they escalated rather than routing elsewhere: a refusal that does not
// say what it is scoped to is indistinguishable from a total outage (#2181).
func unavailableReviewRuntimeError(role string, incident db.OrgRoleUnavailable) error {
	scope := strings.TrimSpace(incident.Runtime)
	if scope == "" {
		scope = "every runtime"
	}
	return fmt.Errorf("no available runtime for role %q: its %s hold (%s) lasts until %s, and no review-capable reviewer offers another runtime; wait, pass --runtime, or clear the hold",
		role, scope, strings.TrimSpace(incident.Reason), strings.TrimSpace(incident.Until))
}

// reviewRequestHolds names admission states that keep a dispatched review from
// starting. They are reported on the request itself so a requester can tell a
// held review from a slow one instead of pinging its coordinator. The second
// result is whether the daemon is known to be running.
func reviewRequestHolds(paths config.Paths, home string) ([]string, bool) {
	var holds []string
	running, err := daemonIsRunning(home)
	if err != nil {
		holds = append(holds, "daemon state unknown: "+err.Error())
	} else if !running {
		holds = append(holds, "daemon not running: the review stays queued until `gitmoot daemon start` starts the daemon")
	}
	if evaluation := evaluateConfiguredDiskGuard(paths); !evaluation.allowsDispatch() {
		holds = append(holds, "disk guard paused dispatch: "+evaluation.detail())
	}
	return holds, err == nil && running
}

func reviewRequestSelectedActionReason(purpose string) string {
	return "review router " + purpose
}

// resolveDeltaReviewScope picks the most recent terminal verdict for this repo,
// pull request and purpose whose head is an ancestor of head, and bounds the
// review to that range (#2177). A nil scope with a non-empty reason means a
// full review; the reason is REPORTED, never acted on, because every failure
// here costs one full read and must never refuse the request. Refusing would
// block the commonest shape of all - a branch rebased onto main.
// undecodableBlocks reports why a delta must be refused because an invisible
// verdict would have been SELECTED instead of the chosen baseline.
//
// Selection orders by updated_at and takes the newest ancestor matching the
// purpose, so "the reviewer last saw head X" is a RECENCY claim, not merely a
// positional one (#2178 round 3). Testing position alone missed a newer
// invisible verdict at a head that happens to be an ancestor OF the baseline:
// it would have sorted first, so the brief named the wrong head while the
// positional check saw nothing between the two commits.
//
// Each arm below mirrors one reason selection itself would have passed the row
// over, so a row that could never have been chosen never refuses:
//   - not valid JSON at all: nothing about its position is knowable, and that
//     is the ONLY shape that disqualifies unconditionally;
//   - no head: selection skips an empty baseline, so it is unselectable
//     (Mailbox.OpenExternalJob writes exactly this shape, and one such row used
//     to disable delta review for its whole pull request permanently);
//   - another purpose: a different question;
//   - not newer than the baseline: selection had already passed it;
//   - not an ancestor of the dispatch head: off this line of history.
func undecodableBlocks(ctx context.Context, git reviewAncestry, undecodable []db.UndecodableReviewVerdict, baseline, baselineUpdatedAt, baselineJobID, head, wantPurpose string) string {
	for _, invisible := range undecodable {
		if !invisible.Readable {
			return "verdict history has an unreadable row; its position cannot be established, so the baseline cannot be trusted"
		}
		if invisible.HeadSHA == "" {
			continue
		}
		got := invisible.ReviewPurpose
		if got == "" {
			got = db.DefaultReviewPurpose
		}
		if got != wantPurpose {
			continue
		}
		if invisible.HeadSHA == baseline || invisible.HeadSHA == head {
			continue
		}
		// String comparison, because SucceededReviewVerdicts orders by the same
		// column as a string: the two agree by construction.
		if invisible.UpdatedAt < baselineUpdatedAt ||
			(invisible.UpdatedAt == baselineUpdatedAt && invisible.JobID <= baselineJobID) {
			continue
		}
		reachable, err := git.IsAncestor(ctx, invisible.HeadSHA, head)
		if err != nil || !reachable {
			continue
		}
		return fmt.Sprintf("an undecodable verdict at %s is newer than the baseline and reachable from this head, so it would have been selected; baseline cannot be trusted", invisible.HeadSHA)
	}
	return ""
}

type reviewAncestry interface {
	IsAncestor(context.Context, string, string) (bool, error)
}

func resolveDeltaReviewScope(ctx context.Context, store *db.Store, git gitutil.Client, subject *reviewScopeSubject, repo string, pullRequest int, head, purpose string) (*workflow.ReviewScope, string) {
	return resolveDeltaReviewScopeUsing(ctx, store, git, func(ctx context.Context, baseline, head string) (workflow.ReviewScopeDiff, error) {
		return localReviewScopeDiff(ctx, git, subject, baseline, head)
	}, repo, pullRequest, head, purpose)
}

func resolveDeltaReviewScopeUsing(ctx context.Context, store *db.Store, git reviewAncestry, scopeDiff func(context.Context, string, string) (workflow.ReviewScopeDiff, error), repo string, pullRequest int, head, purpose string) (*workflow.ReviewScope, string) {
	// AN UNDECODABLE VERDICT IS NOT AN ABSENCE (#2179, #2178 round 1). A row
	// SucceededReviewVerdicts cannot decode is dropped silently, so the loop
	// below would walk straight past a real terminal verdict to an OLDER
	// ancestor - bounding the review against a stale baseline and telling the
	// reviewer "you last saw head X" when it did not. A false statement in the
	// brief is worse than a full re-read, so lossy history disables the delta
	// entirely rather than selecting from what survived.
	undecodable, err := store.UndecodableReviewVerdicts(ctx, repo, pullRequest)
	if err != nil {
		return nil, "scope unavailable: " + err.Error()
	}
	verdicts, err := store.SucceededReviewVerdicts(ctx, repo, pullRequest)
	if err != nil {
		return nil, "scope unavailable: " + err.Error()
	}
	want := strings.ToLower(strings.TrimSpace(purpose))
	if want == "" {
		want = db.DefaultReviewPurpose
	}
	head = strings.ToLower(strings.TrimSpace(head))
	// SucceededReviewVerdicts is already ordered updated_at DESC, id DESC and
	// already limited to succeeded jobs holding approved or changes_requested,
	// which is exactly the terminal-verdict set a baseline may come from.
	var lastUnavailable string
	candidates := 0
	for _, verdict := range verdicts {
		got := strings.ToLower(strings.TrimSpace(verdict.ReviewPurpose))
		if got == "" {
			got = db.DefaultReviewPurpose
		}
		if got != want {
			continue
		}
		baseline := strings.ToLower(strings.TrimSpace(verdict.HeadSHA))
		if baseline == "" || baseline == head {
			// The same head is the verdict-reuse path, already handled before
			// any dispatch; it is not a baseline for a delta against itself.
			continue
		}
		candidates++
		diff, err := scopeDiff(ctx, baseline, head)
		if err != nil {
			var unavailable workflow.ReviewScopeUnavailableError
			if errors.As(err, &unavailable) {
				// PROOF this head is not an ancestor. A rebase usually orphans
				// every older head too, so keep looking rather than concluding.
				lastUnavailable = unavailable.Reason
				continue
			}
			// The instrument could not RUN. Do not keep hammering git.
			return nil, "scope unavailable: " + err.Error()
		}
		if diff.EmptyAfterBaseMerge() {
			// The newest baseline IS the one the reviewer last saw; an older
			// one would drop its findings. Re-read the whole own diff instead.
			return nil, "base merged in since " + baseline + " and no own change is proven to have moved: full review against the merge base"
		}
		job, err := store.GetJob(ctx, verdict.JobID)
		if err != nil {
			return nil, "scope unavailable: " + err.Error()
		}
		payload, err := workflow.DecodeJobPayload(job)
		if err != nil {
			return nil, "scope unavailable: " + err.Error()
		}
		var findings []string
		if payload.Result != nil {
			findings = workflow.NamedReviewFindings(*payload.Result)
		}
		findings, outside := workflow.SplitOutsidePRFindings(findings, diff)
		// ANCESTRY-SCOPED, NOT PR-SCOPED (#2178 round 2). Refusing on ANY
		// undecodable row over-refuses: a row orphaned by a rebase, or one for
		// another purpose, could never have been selected as this baseline. The
		// question is narrower - is an invisible verdict sitting BETWEEN the
		// baseline and the dispatch head, where it would have been the real
		// baseline? Only then is the "you last saw X" sentence false.
		if reason := undecodableBlocks(ctx, git, undecodable, baseline, job.UpdatedAt, job.ID, head, want); reason != "" {
			return nil, reason
		}
		return &workflow.ReviewScope{
			PreviousHeadSHA:   baseline,
			MergeBase:         diff.MergeBase,
			Findings:          findings,
			OutsidePRFindings: outside,
			ChangedFiles:      diff.ChangedFiles,
		}, ""
	}
	if candidates == 0 {
		return nil, "no prior verdict for this purpose"
	}
	return nil, "not a direct follow-up: " + lastUnavailable
}

func reviewRouterInstructions(purpose, repo string, pullRequest int, head string, scope *workflow.ReviewScope, noExecution bool) string {
	var focus string
	switch purpose {
	case "security":
		focus = "Prioritize authentication, authorization, secrets, injection, unsafe deserialization, path traversal, and trust-boundary changes; treat every new external input as hostile."
	case "ui":
		focus = "Prioritize user-visible behavior: rendering, state transitions, accessibility, error and empty states, and regressions in existing flows."
	case "architecture":
		focus = "Prioritize module boundaries, data ownership, concurrency and failure semantics, migration safety, and whether the change makes future failures easier or harder to detect."
	default:
		focus = "Prioritize correctness of the changed production paths, their failure boundaries, and valid-input behavior."
	}
	// A bounded delta review replaces ONLY the diff-scope sentence; every
	// obligation after it - execute checks, declare evidence, answer prior
	// findings, do not edit - is identical on both paths (#2177).
	diffScope := "Read the full diff against its base."
	if scope != nil {
		diffScope = workflow.ReviewScopeInstructions(head, scope)
	}
	// A NO-EXECUTION REVIEW (#2364) replaces ONLY the evidence obligation: its
	// seat cannot run anything, so asking it to execute checks would be an
	// instruction it can only fail or fabricate. The worker appends the
	// exact-head CI evidence it fetched.
	//
	// A CHECK THE ENVIRONMENT CANNOT RUN (#2520). Reviews of the same kind of
	// change split on how they read "independently execute": herdrup#627 (a
	// CI-config change, Swift on a Linux image without Xcode) was blocked three
	// times with zero findings, the second time after inspecting the green
	// exact-head CI run, while herdr#362 (Windows checks, same model) approved
	// on supplied CI. Owner decision (Jarvis 396722): such a check is satisfied
	// by green exact-head CI the reviewer verifies itself, never a block on its
	// own; real execution stays required for everything the environment can
	// run and wherever CI did not run the changed code.
	//
	// A READ-ONLY SEAT CANNOT VERIFY PRIVATE CI ITSELF (#2664): it has no
	// GitHub credential, by design, so a private repository's Actions runs are
	// 404 to it. The worker appends the exact-head CI evidence the host fetched
	// with its own credentials to every review, and a green job listed there
	// counts as verified.
	evidence := "Independently execute substantive focused checks that exercise the changed production code (build, vet, and the tests covering the changed paths) wherever this review environment can run them; do not approve on static reading alone. " +
		"A check this environment cannot run (its platform toolchain or runtime is absent, for example Xcode or a Windows host) is satisfied by a green exact-head CI job listed in the host-fetched CI evidence block below, or one you verify yourself: the run's head SHA equals the head above, the job's conclusion is success, and the job actually builds or tests the changed paths. " +
		"Record each such check as its own tests_run entry in the form \"CI-verified: <check> -> success; run <run id> job <job id>\" and nothing else in that entry; put why it cannot run here in checks_blocked and the summary, list the checks you ran yourself as separate tests_run entries, and never block or request changes for that reason alone. " +
		"Real execution is still required for every check this environment can run, and a changed path that no green exact-head CI job exercised is not CI-verified. " +
		"Return evidence=executed with a nonempty tests_run naming the exact commands and outcomes, each entry in the form \"<command> -> <outcome>\", and an evidence locator for every finding."
	if noExecution {
		evidence = "This is a no-execution review: read the diff and the code, and use the exact-head CI evidence appended below as the record of what ran. Return evidence=static_only with an empty tests_run, and an evidence locator (file:line, or check name and log line) for every finding."
	}
	// A FIXED PROBLEM IS AN ANSWER, NOT A FINDING (#3243). The brief said
	// "answer" without saying how, so a review asked to re-check earlier fixes
	// reported each as "Prior ...: RESOLVED" with its severity and no state.
	// An omitted state is open, so post-merge filing opened a review-p2 issue
	// for every fix it confirmed.
	return fmt.Sprintf(`Independent review-only assessment of %s pull request #%d at exact head %s.
%s
%s %s Answer every prior finding recorded for this pull request. A problem you checked and found fixed at this head is never a new finding: when it has a recorded finding uid, cite it verbatim as continues_uid with "state":"answered", its file, and a rationale saying how you confirmed the fix; otherwise leave it out of findings and say in the summary what you checked. Every finding without a state is an open problem at this head. Do not edit files, implement or apply fixes, merge, deploy, or perform live-service actions.`, repo, pullRequest, head, focus, diffScope, evidence)
}

func printReviewRequestOutput(w io.Writer, output reviewRequestOutput) {
	fmt.Fprintf(w, "state: %s\n", output.State)
	fmt.Fprintf(w, "repo: %s#%d head: %s purpose: %s\n", output.Repo, output.PullRequest, output.HeadSHA, output.Purpose)
	fmt.Fprintf(w, "run: %s", output.JobID)
	if output.JobState != "" {
		fmt.Fprintf(w, " (%s)", output.JobState)
	}
	fmt.Fprintln(w)
	if output.Reviewer != "" {
		// THE RUNTIME IS REPORTED, NOT ASSUMED (#2196 review). This line
		// hardcoded "on omp" and printed pool[0], so an operator passing
		// --model or --runtime saw neither and concluded the override was
		// dropped. That is worse than a silent drop: a silent drop produces no
		// evidence, this produced POSITIVE FALSE EVIDENCE, and someone would
		// have re-fixed a bug that was already fixed.
		// NO FALLBACK. A default that is also a legal value cannot be told from
		// a choice, and "omp" was BOTH the fallback and a real runtime - so the
		// line read identically whether the runtime was known or invented. An
		// unknown runtime now says so (#2196 review, P2).
		fmt.Fprintf(w, "reviewer: %s on %s model %s\n", output.Reviewer, firstNonEmpty(output.Runtime, "an unreported runtime"), output.Model)
	}
	if output.Verdict != "" {
		if output.StandingObjectionHead != "" {
			fmt.Fprintf(w, "verdict: %s (standing objection from head %s; base-merge-only head has no own changes; no new review spent)\n", output.Verdict, output.StandingObjectionHead)
		} else {
			fmt.Fprintf(w, "verdict: %s (already saved; no new review spent)\n", output.Verdict)
		}
	}
	if output.PreMergeReview != "" {
		fmt.Fprintf(w, "post-merge: answered by pre-merge review %s at this exact head\n", output.PreMergeReview)
	}
	if output.StandingObjectionHead != "" {
		fmt.Fprintf(w, "standing_objection: %s\n", formatStandingObjectionSummary(output.HeadSHA, output.StandingObjectionHead, output.JobID, output.StandingFindings))
		for _, finding := range output.StandingFindings {
			fmt.Fprintf(w, "  - %s\n", finding)
		}
		fmt.Fprintln(w, "next: fix the open findings first, or pass --full to force a fresh review")
	}
	if output.Baseline != "" {
		fmt.Fprintf(w, "baseline: %s (delta review; prior findings carried)\n", output.Baseline)
	}
	for _, related := range output.RelatedPRs {
		fmt.Fprintf(w, "related: #%d at %s -> %s/ (read-only)\n", related.PR, related.HeadSHA, related.Path())
	}
	if output.BaselineSkipped != "" {
		fmt.Fprintf(w, "baseline: none (%s)\n", output.BaselineSkipped)
	}
	if len(output.ModelPool) > 1 {
		fmt.Fprintf(w, "fallback models: %s\n", strings.Join(output.ModelPool[1:], ", "))
	}
	fmt.Fprintf(w, "notify: %s (awaited fact %d)\n", output.NotifyBy, output.AwaitedFactID)
	for _, hold := range output.Holds {
		fmt.Fprintf(w, "hold: %s\n", hold)
	}
	if output.WatchCommand != "" {
		fmt.Fprintf(w, "watch: %s\n", output.WatchCommand)
	}
}

// reviewGateState renders the gate's own capability for this repo. It answers
// the question a router surface must not leave to inference: if a merge does
// not happen, is that the gate refusing, or the gate declining to decide?
func reviewGateState(home, repo string) string {
	paths, err := pathsFromFlag(home)
	if err != nil {
		return "unknown: " + err.Error()
	}
	gate, err := config.LoadMergeGatePolicy(paths)
	if err != nil {
		return "unknown: " + err.Error()
	}
	policy := gate.For(repo)
	if policy.AutoMerge && policy.LowRiskOnly {
		return "native low-risk auto-merge enabled: an exact-head approval plus real green CI can merge a level 1 or 2 head without a human; level 3, unknown level, no CI and holds stay manual"
	}
	if policy.AutoMerge {
		return "native auto-merge enabled: an exact-head approval plus green CI can merge without a human"
	}
	return "native auto-merge disabled by operator kill switch: the gate publishes status but merges nothing, and a merge is a human decision"
}

type reviewStatusOutput struct {
	Repo        string `json:"repo"`
	PullRequest int    `json:"pull_request"`
	// Gate states what the native merge gate can do for this repository, in
	// words. A requester must never read an absent or kill-switched gate as an
	// approval, and "not applied to this head" alone does not say which it is.
	Gate     string              `json:"gate"`
	Requests []reviewStatusEntry `json:"requests"`
}

type reviewStatusEntry struct {
	JobID   string `json:"run_id"`
	State   string `json:"state"`
	HeadSHA string `json:"head_sha"`
	Purpose string `json:"purpose,omitempty"`
	// Baseline is the prior head this review was bounded to, empty for a full
	// review (#2177). It tells a reader which kind of review produced a verdict
	// without reading the reviewer's prompt.
	Baseline  string `json:"baseline,omitempty"`
	Requester string `json:"requester,omitempty"`
	Reviewer  string `json:"reviewer"`
	Model     string `json:"model,omitempty"`
	Verdict   string `json:"verdict,omitempty"`
	// EffectiveVerdict is what the merge gate acts on when repository policy
	// folds a sub-threshold changes_requested into an approval with notes
	// (#2809); empty when it equals Verdict. Severity is the severity that
	// decided it: the round cap's remaining blocking severity when the cap
	// stamped the verdict (RoundCapped), else the verdict's own. StopRound
	// says the stamp came from the stop round rather than the round cap.
	EffectiveVerdict string `json:"effective_verdict,omitempty"`
	Severity         string `json:"severity,omitempty"`
	BlockingSeverity string `json:"blocking_severity,omitempty"`
	RoundCapped      bool   `json:"round_capped,omitempty"`
	StopRound        bool   `json:"stop_round,omitempty"`
	Evidence         string `json:"evidence,omitempty"`
	Findings         int    `json:"findings"`
	Hold             string `json:"hold,omitempty"`
	// ChecksWait is a queued review parked until its head's checks are green
	// (pending, red or unreadable) and how long it still waits before it
	// fails: it starts by itself, so it needs no re-request.
	ChecksWait *reviewStatusChecksWait `json:"checks_wait,omitempty"`
	UpdatedAt  string                  `json:"updated_at"`
}

func runReviewStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("review status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	repoFlag := fs.String("repo", "", "repository in owner/repo form (defaults to the current checkout)")
	pr := fs.Int("pr", 0, "pull request number")
	jsonOutput := fs.Bool("json", false, "print the status as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *pr <= 0 {
		fmt.Fprintln(stderr, "review status requires --pr NUMBER")
		return 2
	}
	var output reviewStatusOutput
	handled, code := withHubClient(*home, "", "review status", stderr, func(ctx context.Context, client *hubclient.Client, role string) error {
		query := url.Values{"repo": {*repoFlag}, "pr": {strconv.Itoa(*pr)}}
		return client.Do(ctx, http.MethodGet, "/v1/reviews/status?"+query.Encode(), role, nil, &output)
	})
	if handled {
		if code != 0 {
			return code
		}
		return printReviewStatus(output, *jsonOutput, stdout, stderr)
	}
	err := withStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		execBackend, err := localAgentDispatchExecBackendFor(*home)
		if err != nil {
			return err
		}
		runner, err := jobSubprocessRunnerForBackend(execBackend)
		if err != nil {
			return err
		}
		repo, _, _, _, err := resolveLocalAgentRepo(ctx, store, *repoFlag, runner)
		if err != nil {
			return err
		}
		output, err = loadReviewStatus(ctx, *home, store, repo.FullName(), *pr)
		return err
	})
	if err != nil {
		fmt.Fprintf(stderr, "review status: %v\n", err)
		return 1
	}
	return printReviewStatus(output, *jsonOutput, stdout, stderr)
}

// loadReviewStatus is what review status prints for one pull request.
func loadReviewStatus(ctx context.Context, home string, store *db.Store, repo string, pr int) (reviewStatusOutput, error) {
	jobs, err := store.ListReviewJobsForPullRequest(ctx, repo, pr)
	if err != nil {
		return reviewStatusOutput{}, err
	}
	output := reviewStatusOutput{Repo: repo, PullRequest: pr, Gate: reviewGateState(home, repo), Requests: make([]reviewStatusEntry, 0, len(jobs))}
	policy, policyKnown := reviewStatusPolicy(home)
	for _, job := range jobs {
		entry := reviewStatusEntry{JobID: job.ID, State: job.State, Reviewer: job.Agent, Model: job.Model, UpdatedAt: job.UpdatedAt}
		if payload, err := workflow.DecodeJobPayload(job); err == nil {
			entry.HeadSHA = payload.HeadSHA
			entry.Purpose = payload.ReviewPurpose
			entry.Requester = payload.ReviewRequester
			if payload.ReviewScope != nil {
				entry.Baseline = payload.ReviewScope.PreviousHeadSHA
			}
			if payload.Model != "" {
				entry.Model = payload.Model
			}
			entry.Verdict = reviewVerdictDecision(job, payload)
			if entry.Verdict != "" {
				entry.Evidence = payload.Result.Evidence
				entry.Findings = len(payload.Result.Findings)
				// The policy is resolved for the job's own repository, the
				// identity the gate and the result writer resolve it for,
				// not the spelling status was asked with: repository
				// overrides are case-sensitive and job rows are not.
				threshold := policy.For(firstNonEmpty(payload.Repo, job.Repo)).BlockingSeverity
				if effective := workflow.EffectiveReviewDecision(payload.Result, threshold); policyKnown && effective != entry.Verdict {
					entry.EffectiveVerdict = effective
					entry.BlockingSeverity = threshold
					entry.Severity = strings.ToUpper(strings.TrimSpace(payload.Result.Severity))
					if stamp := payload.Result.RoundCap; stamp != nil {
						entry.RoundCapped = true
						entry.StopRound = stamp.Stop > 0
						entry.Severity = strings.ToUpper(strings.TrimSpace(stamp.Severity))
					}
				}
			}
		}
		if reason := loadStuckReason(store, job); reason.Reason != "" {
			entry.Hold = reason.Reason
		}
		if job.State == string(workflow.JobQueued) {
			events, err := store.ListJobEvents(ctx, job.ID)
			if err != nil {
				return reviewStatusOutput{}, err
			}
			if window, waiting := reviewChecksWaitFromEvents(events); waiting {
				max := config.DefaultReviewChecksWaitMax
				if policyKnown {
					max = policy.For(firstNonEmpty(job.Repo, output.Repo)).ChecksWaitMax
				}
				entry.ChecksWait = newReviewStatusChecksWait(window, max, time.Now().UTC())
			}
		}
		output.Requests = append(output.Requests, entry)
	}
	return output, nil
}

func printReviewStatus(output reviewStatusOutput, jsonOutput bool, stdout, stderr io.Writer) int {
	if jsonOutput {
		if err := writeJSON(stdout, output); err != nil {
			fmt.Fprintf(stderr, "review status: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "%s#%d: %d review(s)\ngate: %s\n", output.Repo, output.PullRequest, len(output.Requests), output.Gate)
	for _, entry := range output.Requests {
		line := fmt.Sprintf("  %s %s head=%s reviewer=%s", entry.JobID, entry.State, shortReviewHead(entry.HeadSHA), entry.Reviewer)
		if entry.Model != "" {
			line += " model=" + entry.Model
		}
		if entry.Baseline != "" {
			line += " baseline=" + shortReviewHead(entry.Baseline)
		}
		if entry.Verdict != "" {
			line += fmt.Sprintf(" verdict=%s", entry.Verdict)
			stage := "round cap"
			if entry.StopRound {
				stage = "stop round"
			}
			switch {
			case entry.EffectiveVerdict == "approved" && entry.RoundCapped && entry.Severity == "":
				line += fmt.Sprintf(" (effective: approved with notes, the review %s deferred every blocking finding)", stage)
			case entry.EffectiveVerdict == "approved" && entry.RoundCapped:
				line += fmt.Sprintf(" (effective: approved with notes, the review %s left %s below blocking %s)", stage, entry.Severity, entry.BlockingSeverity)
			case entry.EffectiveVerdict == "approved":
				line += fmt.Sprintf(" (effective: approved with notes, %s below blocking %s)", firstNonEmpty(entry.Severity, "no severity"), entry.BlockingSeverity)
			case entry.EffectiveVerdict != "":
				line += " (effective: " + entry.EffectiveVerdict + ")"
			}
			line += fmt.Sprintf(" evidence=%s findings=%d", firstNonEmpty(entry.Evidence, "undeclared"), entry.Findings)
		}
		if entry.Hold != "" {
			line += " hold=" + entry.Hold
		}
		if wait := entry.ChecksWait; wait != nil {
			line += fmt.Sprintf(" waiting=checks-%s (starts by itself once green; fails in %dm, at %s)", wait.Reason, wait.MinutesLeft, wait.Until)
		}
		fmt.Fprintln(stdout, line)
	}
	return 0
}

// reviewStatusPolicy is the [review] policy from the config file of the store
// review status reads (storeConfigFile), under the policy error rule the
// engine applies (loadReviewConfigFile), so status folds a verdict as the gate
// does (#2809). ok is false when that home cannot be resolved; status then
// shows the raw verdict only.
func reviewStatusPolicy(home string) (policy config.ReviewConfig, ok bool) {
	configFile := storeConfigFile(home)
	if configFile == "" {
		return config.ReviewConfig{}, false
	}
	return loadReviewConfigFile(configFile), true
}

func shortReviewHead(head string) string {
	if len(head) > 12 {
		return head[:12]
	}
	return head
}
