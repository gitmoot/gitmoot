package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// sessionJobActions are the job types a session ("here"/prompt-import) job may be
// opened as. It is workflow.SessionJobActions, NOT DelegationActions: a seat
// records the implement work it did in its own session, while nothing dispatches
// an implement job any more (#2203).
var sessionJobActions = workflow.SessionJobActions

// jobSessionOutput is the shared JSON/text shape printed by `job open`, `job
// close`, and `job record` (#657). Decision/summary/PR fields are omitted when
// empty so an `open` result (no decision yet) is clean.
type jobSessionOutput struct {
	JobID            string `json:"run_id"`
	State            string `json:"state"`
	Agent            string `json:"implementer"`
	Type             string `json:"type"`
	Repo             string `json:"repo"`
	ExternallyDriven bool   `json:"externally_driven"`
	Decision         string `json:"decision,omitempty"`
	Severity         string `json:"severity,omitempty"`
	Summary          string `json:"summary,omitempty"`
	PullRequest      int    `json:"pull_request,omitempty"`
	HeadSHA          string `json:"head_sha,omitempty"`
	// HeadSHAPlane names which plane HeadSHA above came from, because the two are
	// not interchangeable and printing the value alone is what made #1990
	// invisible for three days. "display" means the value lives in a
	// session_job_display event and NOT in the job payload: no merge policy reads
	// it, and it cannot satisfy an exact-head review requirement. It is emitted
	// only when a head was supplied, so a record without one is unchanged.
	HeadSHAPlane string `json:"head_sha_plane,omitempty"`
}

func runJobOpen(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run open", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	agent := fs.String("implementer", "", "registered reviewer that performs the session work (must exist)")
	repo := fs.String("repo", "", "repo scope as owner/repo (must be tracked)")
	typeName := fs.String("type", "", "run type: "+strings.Join(workflow.SessionJobActions, "|"))
	title := fs.String("title", "", "optional human title for the run")
	task := fs.String("pr-id", "", "optional pr id (review-pr-N-...) to associate; usually unneeded, --repo and --pr identify the pr")
	parentJobID := fs.String("parent-run", "", "optional existing parent run id")
	pr := fs.Int("pr", 0, "optional pull request number")
	headSHA := fs.String("head-sha", "", "optional caller-asserted head SHA, recorded as display metadata only: it is NOT stored in the run payload and no merge policy reads it (#1990)")
	workflowID := fs.String("campaign", "", "campaign label")
	jsonOutput := fs.Bool("json", false, "print the created run as JSON")
	if helpRequested(args) {
		return printFlagSetHelp(fs, stdout)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "run open does not accept positional arguments")
		return 2
	}
	action, ok := validateSessionAction(*typeName, stderr)
	if !ok {
		return 2
	}
	if strings.TrimSpace(*agent) == "" || strings.TrimSpace(*repo) == "" {
		fmt.Fprintln(stderr, "run open requires --implementer and --repo")
		return 2
	}
	if flagWasSupplied(fs, "campaign") && strings.TrimSpace(*workflowID) == "" {
		fmt.Fprintln(stderr, "run open: --campaign requires a non-blank value")
		return 2
	}
	if err := workflow.ValidateWorkflowID(*workflowID); err != nil {
		fmt.Fprintf(stderr, "run open: %v\n", err)
		return 2
	}
	if refuseFlagLikeText("run open", *title, stderr) {
		return 2
	}

	var out jobSessionOutput
	if err := withStoreAndPaths(*home, func(paths config.Paths, store *db.Store) error {
		fullName, err := validateSessionAgentRepo(context.Background(), store, *agent, *repo)
		if err != nil {
			return err
		}
		if err := validateSessionParentJob(context.Background(), store, *parentJobID); err != nil {
			return err
		}
		engine := sessionWorkflowEngine(store, paths.Home)
		job, err := engine.OpenExternalJob(context.Background(), workflow.JobRequest{
			ID:          sessionJobID(action, *agent),
			Agent:       *agent,
			Action:      action,
			Repo:        fullName,
			TaskID:      strings.TrimSpace(*task),
			TaskTitle:   strings.TrimSpace(*title),
			ParentJobID: strings.TrimSpace(*parentJobID),
			PullRequest: *pr,
			HeadSHA:     strings.TrimSpace(*headSHA),
			Sender:      "session",
			WorkflowID:  strings.TrimSpace(*workflowID),
		})
		if err != nil {
			return err
		}
		out = jobSessionOutput{
			JobID:            job.ID,
			State:            job.State,
			Agent:            job.Agent,
			Type:             job.Type,
			Repo:             fullName,
			ExternallyDriven: true,
			PullRequest:      *pr,
			HeadSHA:          strings.TrimSpace(*headSHA),
		}
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "run open: %v\n", err)
		return 1
	}
	printJobSessionOutput(stdout, out, *jsonOutput)
	return 0
}

func runJobClose(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run close", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	decision := fs.String("decision", "", "result decision: "+strings.Join(workflow.ResultDecisions, "|"))
	severity := fs.String("severity", "", "review severity: "+strings.Join(workflow.ReviewSeverities, "|"))
	summary := fs.String("summary", "", "optional result summary")
	pr := fs.Int("pr", 0, "optional pull request number to record")
	headSHA := fs.String("head-sha", "", "optional caller-asserted head SHA, recorded as display metadata only: it is NOT stored in the run payload and no merge policy reads it (#1990)")
	branch := fs.String("branch", "", "optional branch to record")
	model := fs.String("model", "", "optional model used for the session work")
	inputTokens := fs.Int("input-tokens", 0, "input tokens used by the session work")
	outputTokens := fs.Int("output-tokens", 0, "output tokens used by the session work")
	cacheReadTokens := fs.Int("cache-read-tokens", 0, "cache read tokens used by the session work")
	cacheWriteTokens := fs.Int("cache-write-tokens", 0, "cache write tokens used by the session work")
	jsonOutput := fs.Bool("json", false, "print the closed run as JSON")
	// The job id is positional and precedes the flags (`job close <id> --decision
	// …`), so pull it off args[0] before flag.Parse (which stops at the first
	// non-flag token).
	if helpRequested(args) {
		return printFlagSetHelp(fs, stdout)
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "run close requires a run id")
		return 2
	}
	jobID := strings.TrimSpace(args[0])
	if jobID == "" || strings.HasPrefix(jobID, "-") {
		fmt.Fprintln(stderr, "run close requires a run id as the first argument")
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "run close accepts exactly one run id")
		return 2
	}
	if refuseFlagLikeText("run close", *summary, stderr) {
		return 2
	}
	if !validateSessionDecision(*decision, stderr) {
		return 2
	}
	if !validateSessionSeverity("", *decision, *severity, stderr) {
		return 2
	}
	if *inputTokens < 0 || *outputTokens < 0 || *cacheReadTokens < 0 || *cacheWriteTokens < 0 {
		fmt.Fprintln(stderr, "run close: --input-tokens, --output-tokens, --cache-read-tokens, and --cache-write-tokens must be non-negative")
		return 2
	}

	var out jobSessionOutput
	if err := withStoreAndPaths(*home, func(paths config.Paths, store *db.Store) error {
		engine := sessionWorkflowEngine(store, paths.Home)
		job, err := engine.CloseExternalJobWithUsage(context.Background(), jobID, workflow.AgentResult{
			Decision: *decision,
			Severity: strings.TrimSpace(*severity),
			Summary:  strings.TrimSpace(*summary),
		}, *pr, *headSHA, *branch, workflow.ExternalJobUsage{
			Model:            strings.TrimSpace(*model),
			InputTokens:      *inputTokens,
			OutputTokens:     *outputTokens,
			CacheReadTokens:  *cacheReadTokens,
			CacheWriteTokens: *cacheWriteTokens,
		})
		if err != nil {
			return err
		}
		// #1990: same rule as `job record` above - report the STORED row, never
		// the flags. `job close` had the identical echo, and leaving one verb
		// honest and its sibling lying is how the defect comes back.
		payload, _ := workflow.DecodeJobPayload(job)
		out = jobSessionOutput{
			JobID:            job.ID,
			State:            job.State,
			Agent:            job.Agent,
			Type:             job.Type,
			Repo:             payload.Repo,
			ExternallyDriven: job.ExternallyDriven,
			PullRequest:      payload.PullRequest,
		}
		if payload.Result != nil {
			out.Decision = payload.Result.Decision
			out.Severity = payload.Result.Severity
			out.Summary = payload.Result.Summary
		}
		if head := loadSessionJobDisplayHeadSHA(context.Background(), store, job.ID); strings.TrimSpace(head) != "" {
			out.HeadSHA = head
			out.HeadSHAPlane = "display"
		}
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "run close: %v\n", err)
		return 1
	}
	printJobSessionOutput(stdout, out, *jsonOutput)
	return 0
}

func runJobRecord(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run record", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	agent := fs.String("implementer", "", "registered reviewer that performed the session work (must exist)")
	actingRole := fs.String("acting-role", "", "org role that performed the session work in place of a registered reviewer (must exist)")
	repo := fs.String("repo", "", "repo scope as owner/repo (must be tracked)")
	typeName := fs.String("type", "", "run type: "+strings.Join(workflow.SessionJobActions, "|"))
	decision := fs.String("decision", "", "result decision: "+strings.Join(workflow.ResultDecisions, "|"))
	severity := fs.String("severity", "", "review severity: "+strings.Join(workflow.ReviewSeverities, "|"))
	title := fs.String("title", "", "optional human title for the run")
	summary := fs.String("summary", "", "optional result summary")
	task := fs.String("pr-id", "", "optional pr id (review-pr-N-...) to associate; usually unneeded, --repo and --pr identify the pr")
	parentJobID := fs.String("parent-run", "", "optional existing parent run id")
	pr := fs.Int("pr", 0, "optional pull request number")
	headSHA := fs.String("head-sha", "", "optional caller-asserted head SHA, recorded as display metadata only: it is NOT stored in the run payload and no merge policy reads it (#1990)")
	branch := fs.String("branch", "", "optional branch to record")
	model := fs.String("model", "", "optional model used for the session work")
	inputTokens := fs.Int("input-tokens", 0, "input tokens used by the session work")
	outputTokens := fs.Int("output-tokens", 0, "output tokens used by the session work")
	cacheReadTokens := fs.Int("cache-read-tokens", 0, "cache read tokens used by the session work")
	cacheWriteTokens := fs.Int("cache-write-tokens", 0, "cache write tokens used by the session work")
	jsonOutput := fs.Bool("json", false, "print the recorded run as JSON")
	if helpRequested(args) {
		return printFlagSetHelp(fs, stdout)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "run record does not accept positional arguments")
		return 2
	}
	if refuseFlagLikeText("run record", *title, stderr) || refuseFlagLikeText("run record", *summary, stderr) {
		return 2
	}
	action, ok := validateSessionAction(*typeName, stderr)
	if !ok {
		return 2
	}
	// EXACTLY ONE ACTOR, NAMED HONESTLY. An org role is not an agent (#1718): the
	// two are separate namespaces, and the documented remedy for an attribution gap
	// was unrunnable for in-session coordinator work because only --agent existed.
	// Accepting BOTH at once would let a caller record work as an agent's while
	// claiming a role did it, which is the false attribution this guards against.
	hasAgent := strings.TrimSpace(*agent) != ""
	hasRole := strings.TrimSpace(*actingRole) != ""
	switch {
	case hasAgent && hasRole:
		fmt.Fprintln(stderr, "run record accepts --implementer or --acting-role, not both: one run has one implementer")
		return 2
	case !hasAgent && !hasRole, strings.TrimSpace(*repo) == "":
		fmt.Fprintln(stderr, "run record requires --implementer or --acting-role, and --repo")
		return 2
	}
	if !validateSessionDecision(*decision, stderr) {
		return 2
	}
	if !validateSessionSeverity(action, *decision, *severity, stderr) {
		return 2
	}
	if *inputTokens < 0 || *outputTokens < 0 || *cacheReadTokens < 0 || *cacheWriteTokens < 0 {
		fmt.Fprintln(stderr, "run record: --input-tokens, --output-tokens, --cache-read-tokens, and --cache-write-tokens must be non-negative")
		return 2
	}

	var out jobSessionOutput
	if err := withStoreAndPaths(*home, func(paths config.Paths, store *db.Store) error {
		fullName, err := validateSessionActorRepo(context.Background(), store, paths, *agent, *actingRole, *repo)
		if err != nil {
			return err
		}
		if err := validateSessionParentJob(context.Background(), store, *parentJobID); err != nil {
			return err
		}
		engine := sessionWorkflowEngine(store, paths.Home)
		opened, err := engine.OpenExternalJob(context.Background(), workflow.JobRequest{
			ID:            sessionJobID(action, firstNonEmptySessionActor(*agent, *actingRole)),
			Agent:         strings.TrimSpace(*agent),
			ActingOrgRole: strings.TrimSpace(*actingRole),
			Action:        action,
			Repo:          fullName,
			TaskID:        strings.TrimSpace(*task),
			TaskTitle:     strings.TrimSpace(*title),
			ParentJobID:   strings.TrimSpace(*parentJobID),
			PullRequest:   *pr,
			HeadSHA:       strings.TrimSpace(*headSHA),
			Sender:        "session",
		})
		if err != nil {
			return err
		}
		job, err := engine.CloseExternalJobWithUsage(context.Background(), opened.ID, workflow.AgentResult{
			Decision: *decision,
			Severity: strings.TrimSpace(*severity),
			Summary:  strings.TrimSpace(*summary),
		}, *pr, *headSHA, *branch, workflow.ExternalJobUsage{
			Model:            strings.TrimSpace(*model),
			InputTokens:      *inputTokens,
			OutputTokens:     *outputTokens,
			CacheReadTokens:  *cacheReadTokens,
			CacheWriteTokens: *cacheWriteTokens,
		})
		if err != nil {
			return err
		}
		// #1990: REPORT WHAT WAS STORED, NEVER WHAT WAS GIVEN.
		//
		// This is the reason the defect survived: --head-sha was accepted, echoed
		// here, and stored nowhere in the payload, so the operator read their own
		// input back as confirmation. gm-staged found it on their own verdict row
		// and named the right test for it - assert the output equals the stored
		// record, not that a field is non-empty, because the second passes with
		// the echo still in place.
		//
		// The echo was wider than the head. Decision, Severity and Summary were
		// all printed from the FLAG values too, so any normalisation or refusal
		// applied between here and the store would have been invisible in exactly
		// the same way. Every field below now comes from the stored row.
		payload, _ := workflow.DecodeJobPayload(job)
		storedDecision, storedSeverity, storedSummary := "", "", ""
		if payload.Result != nil {
			storedDecision = payload.Result.Decision
			storedSeverity = payload.Result.Severity
			storedSummary = payload.Result.Summary
		}
		displayHead := loadSessionJobDisplayHeadSHA(context.Background(), store, job.ID)
		headPlane := ""
		if strings.TrimSpace(displayHead) != "" {
			headPlane = "display"
		}
		out = jobSessionOutput{
			JobID:            job.ID,
			State:            job.State,
			Agent:            job.Agent,
			Type:             job.Type,
			Repo:             fullName,
			ExternallyDriven: job.ExternallyDriven,
			Decision:         storedDecision,
			Severity:         storedSeverity,
			Summary:          storedSummary,
			PullRequest:      payload.PullRequest,
			HeadSHA:          displayHead,
			HeadSHAPlane:     headPlane,
		}
		// Terminal emission saved its inbox and outbox rows synchronously.
		// The daemon owns later delivery after this producer closes its store.
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "run record: %v\n", err)
		return 1
	}
	printJobSessionOutput(stdout, out, *jsonOutput)
	return 0
}

// sessionWorkflowEngine builds the workflow engine used by the session-job
// commands. It needs no checkout or GitHub work (a session job never dispatches a
// runtime), so it passes an empty checkout; the only engine seam it exercises is
// the wired EventSink, which lets CloseExternalJobWithUsage emit the outbound
// job.finished/failed/blocked event exactly as an engine-run job does.
func sessionWorkflowEngine(store *db.Store, home string) workflow.Engine {
	return daemonWorkflowEngine(store, github.NewClient(""), "", home)
}

// validateSessionAction validates a `--type` flag against the allowed job actions.
func validateSessionAction(value string, stderr io.Writer) (string, bool) {
	action := strings.TrimSpace(value)
	for _, a := range sessionJobActions {
		if action == a {
			return action, true
		}
	}
	fmt.Fprintf(stderr, "invalid --type %q; want one of %s\n", value, strings.Join(sessionJobActions, ", "))
	return "", false
}

// validateSessionDecision validates a `--decision` flag against ResultDecisions.
func validateSessionDecision(value string, stderr io.Writer) bool {
	decision := strings.TrimSpace(value)
	for _, d := range workflow.ResultDecisions {
		if decision == d {
			return true
		}
	}
	fmt.Fprintf(stderr, "invalid --decision %q; want one of %s\n", value, strings.Join(workflow.ResultDecisions, ", "))
	return false
}

// validateSessionSeverity checks the optional review-severity flag before a
// one-shot record creates durable state. Close operations repeat this validation
// in the workflow layer after resolving the stored job action.
func validateSessionSeverity(action, decision, value string, stderr io.Writer) bool {
	severity := strings.TrimSpace(value)
	if severity != "" {
		valid := false
		for _, candidate := range workflow.ReviewSeverities {
			if severity == candidate {
				valid = true
				break
			}
		}
		if !valid {
			fmt.Fprintf(stderr, "invalid --severity %q; want one of %s\n", value, strings.Join(workflow.ReviewSeverities, ", "))
			return false
		}
	}
	if action == "review" && decision == "changes_requested" && severity == "" {
		fmt.Fprintln(stderr, "review changes_requested requires --severity")
		return false
	}
	return true
}

// validateSessionAgentRepo confirms the agent and repo exist, returning the
// canonical owner/repo full name. The agent must be a registered agent (or a
// managed instance); the repo must be a well-formed owner/repo that gitmoot
// tracks. It does NOT run capability/access checks: a session job is a
// record-keeping surface for work the caller already did, not a dispatch.
func validateSessionAgentRepo(ctx context.Context, store *db.Store, agentName, repoFlag string) (string, error) {
	if _, err := store.GetAgent(ctx, strings.TrimSpace(agentName)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("reviewer %q not found", agentName)
		}
		return "", err
	}
	return validateSessionRepo(ctx, store, repoFlag)
}

// validateSessionActorRepo validates whichever actor the caller named. Exactly one
// of agentName/roleName is non-empty by the time this runs.
//
// A ROLE IS VALIDATED AGAINST THE CONFIGURED ORG REGISTRY, NOT THE PRESENCE TABLE.
// The first version of this used GetOrgRolePresence, which was the wrong existing
// source and got both directions wrong: that table records roles that have
// PREVIOUSLY ACTED, so a newly configured role was refused until some unrelated
// command happened to create its presence row, while a role deleted from the
// registry stayed acceptable forever. "Must exist" has to mean configured, and
// config.LoadOrg plus cfg.Role is what validateAndTouchActingOrgRole - the other
// ingress that takes a role - already uses.
//
// POLICY, STATED RATHER THAN IMPLIED: existence is the ONLY check applied here.
// Availability and recycle enforcement are dispatch-time policies, and this
// command records work that has ALREADY HAPPENED. Refusing to write down a
// completed implementation because its role has since gone idle or unavailable
// would destroy attribution to enforce a scheduling rule, which is backwards.
func validateSessionActorRepo(ctx context.Context, store *db.Store, paths config.Paths, agentName, roleName, repoFlag string) (string, error) {
	if role := strings.TrimSpace(roleName); role != "" {
		cfg, err := config.LoadOrg(paths)
		if err != nil {
			return "", fmt.Errorf("load org registry: %w", err)
		}
		if !cfg.Enabled() {
			return "", errors.New("--acting-role requires an enabled organization registry; run `gitmoot org init`")
		}
		if _, ok := cfg.Role(role); !ok {
			return "", fmt.Errorf("org role %q not found", roleName)
		}
		return validateSessionRepo(ctx, store, repoFlag)
	}
	return validateSessionAgentRepo(ctx, store, agentName, repoFlag)
}

// firstNonEmptySessionActor keeps the generated job id discriminated by whichever
// actor was named, so role-recorded jobs do not collide on a shared prefix.
func firstNonEmptySessionActor(agentName, roleName string) string {
	if agent := strings.TrimSpace(agentName); agent != "" {
		return agent
	}
	return strings.TrimSpace(roleName)
}

// validateSessionParentJob keeps the optional parent link factual: a supplied id
// must name a row already present in the same store. Empty preserves the
// historical unparented session-job path.
func validateSessionParentJob(ctx context.Context, store *db.Store, parentJobID string) error {
	parentJobID = strings.TrimSpace(parentJobID)
	if parentJobID == "" {
		return nil
	}
	if _, err := store.GetJob(ctx, parentJobID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("parent run %q not found", parentJobID)
		}
		return err
	}
	return nil
}

// validateSessionRepo confirms the repo is a well-formed owner/repo that gitmoot
// tracks, returning the canonical full name. It is the repo-only half of
// validateSessionAgentRepo: the bare-template `--record` path (#673) has no agent
// to validate (a template id is not a registered agent), so it validates just the
// explicitly provided repo. Requiring the repo be tracked keeps the recorded
// session job consistent with the registered-agent path and rejects typos.
func validateSessionRepo(ctx context.Context, store *db.Store, repoFlag string) (string, error) {
	repo, err := github.ParseRepository(repoFlag)
	if err != nil {
		return "", err
	}
	fullName := repo.FullName()
	if _, err := store.GetRepo(ctx, fullName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("repo %q is not tracked; add it with `gitmoot repo add %s` first", fullName, fullName)
		}
		return "", err
	}
	return fullName, nil
}

// sessionJobID mints a stable, unique id for a session job, distinct from the
// engine's `local-*` foreground ids so a session-recorded job is recognizable.
func sessionJobID(action, agent string) string {
	return fmt.Sprintf("%s%s-%s-%x", db.SessionJobIDPrefix, action, agent, time.Now().UTC().UnixNano())
}

func printJobSessionOutput(stdout io.Writer, out jobSessionOutput, jsonOutput bool) {
	if jsonOutput {
		_ = writeJSON(stdout, out)
		return
	}
	writeLine(stdout, "run: %s", out.JobID)
	writeLine(stdout, "state: %s", out.State)
	writeLine(stdout, "implementer: %s", out.Agent)
	writeLine(stdout, "type: %s", out.Type)
	writeLine(stdout, "repo: %s", out.Repo)
	if out.Decision != "" {
		writeLine(stdout, "decision: %s", out.Decision)
	}
	if out.Severity != "" {
		writeLine(stdout, "severity: %s", out.Severity)
	}
	if out.Summary != "" {
		writeLine(stdout, "summary: %s", out.Summary)
	}
	if out.PullRequest > 0 {
		writeLine(stdout, "pull_request: %d", out.PullRequest)
	}
	if out.HeadSHA != "" {
		writeLine(stdout, "head_sha: %s", out.HeadSHA)
	}
}
