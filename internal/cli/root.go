package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/doctor"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/sandbox"
)

type command struct {
	name        string
	summary     string
	description string
	run         func(args []string, stdout, stderr io.Writer) int
	// Allowed in a mailbox pane without a database lookup. A nil slice
	// requires operator authority; an empty one allows the whole command.
	mailboxActions []string
}

var rootCommands = []command{
	{name: "init", summary: "initialize local Gitmoot state", run: runInit},
	{name: "doctor", summary: "check local Gitmoot prerequisites", run: runDoctor, mailboxActions: []string{}},
	{name: "version", summary: "show Gitmoot version and build metadata", run: runVersion, mailboxActions: []string{}},
	{name: "config", summary: "show local Gitmoot config paths", run: runConfig, mailboxActions: []string{"path"}},
	{name: "org", summary: "org registry, attribution, and brief/chart/status (RFC #1042)", run: runOrg},
	{name: "message", summary: "send, read and reply to durable fleet messages", run: runMessage, mailboxActions: []string{"send", "reply", "inbox", "show", "peers", "pending"}},
	{name: "mailbox", summary: "discover local agent mail support and sync Herdr agents", run: runMailbox, mailboxActions: []string{"capabilities"}},
	{name: "board", summary: "coordinate scoped release claims, blockers and direct handoffs", run: runBoard},
	{name: "hub", summary: "manage machines allowed to call the hub API from other machines", run: runHub},
	{name: "client", summary: "deliver this machine's hub mail to its local omp agent", run: runClient},
	{name: "key", summary: "manage keycard registry metadata", run: runKey},
	{name: "update", summary: "check for and apply Gitmoot releases", run: runUpdate},
	{name: "setup", summary: "register a repo and initial reviewer", run: runSetup},
	{name: "repo", summary: "manage watched repositories", run: runRepo},
	{name: "daemon", summary: "run the local PR watcher", run: runDaemon},
	{name: "reviewer", summary: "manage registered reviewers", run: runAgent},
	{name: "ask", summary: "ask a registered reviewer a read-only question", run: runAgentAsk},
	{name: "review", summary: "request a routed independent review and follow its verdict", run: runReview},
	{name: "runtime", summary: "inspect runtime metadata (models, capabilities, usage)", run: runRuntime},
	{name: "sandbox", summary: "probe kernel-enforced runtime sandbox support", run: runSandbox},
	{name: "plugin", summary: "build and inspect Gitmoot agent plugins", run: runPlugin, mailboxActions: []string{"path", "doctor", "hook-context", "agy-hook", "agy-register"}},
	{name: "status", summary: "show local reviewer, pr and run counts", run: runStatus},
	{name: "pr", summary: "inspect pull requests and their review state", run: runTask},
	{name: "run", summary: "inspect and recover runs (reviews, asks, implementation records)", run: runJob},
	{name: "findings", summary: "report the review findings ledger per repository", run: runFindings},
	{name: "campaign", summary: "inspect campaigns: sets of runs and notes that belong together", run: runWorkflowJournal},
	{name: "note", summary: "add and read campaign notes", run: runNote},
	{name: "dashboard", summary: "show a snapshot of local Gitmoot state", run: runDashboard},
	{name: "workspace", summary: "open, run commands in and close remote workspaces for coding seats", run: runWorkspace},
	{name: "ws", summary: "short forms for the workspace named by $GITMOOT_WORKSPACE", run: runWS},
}

func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage(stdout)
		return 0
	}

	name := args[0]
	switch name {
	case "sandbox-exec":
		return runSandboxExec(args[1:], stdout, stderr)
	case sandbox.NoNetworkExecCommand:
		return sandbox.RunNoNetworkExec(args[1:], stderr)
	}
	for _, cmd := range rootCommands {
		if cmd.name == name {
			if err := cmd.checkMailboxCommand(args[1:]); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			return cmd.run(args[1:], stdout, stderr)
		}
	}

	fmt.Fprintf(stderr, "unknown command %q\n\n", name)
	printUsage(stderr)
	return 2
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "gitmoot coordinates local AI agent sessions through GitHub PRs.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  gitmoot <command> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	width := 0
	for _, cmd := range rootCommands {
		if len(cmd.name) > width {
			width = len(cmd.name)
		}
	}
	for _, cmd := range rootCommands {
		fmt.Fprintf(w, "  %-*s  %s\n", width, cmd.name, cmd.summary)
	}
}

func runInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	paths, err := pathsFromFlag(*home)
	if err != nil {
		fmt.Fprintf(stderr, "resolve paths: %v\n", err)
		return 1
	}
	if err := config.Initialize(paths); err != nil {
		fmt.Fprintf(stderr, "initialize config: %v\n", err)
		return 1
	}

	store, err := openOrgDatabase(paths)
	if err != nil {
		fmt.Fprintf(stderr, "initialize database: %v\n", err)
		return 1
	}
	if err := store.Close(); err != nil {
		fmt.Fprintf(stderr, "close database: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "initialized Gitmoot at %s\n", paths.Home)
	return 0
}

func runDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoDir := fs.String("repo", ".", "repository directory to check")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print the checks as a JSON array instead of the text table")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	// Resolve paths best-effort. A failure here (no initialized home) leaves
	// Paths zero, but the error is not DISCARDED (#1643 round 11): a zero Paths
	// reached every check's empty-database absent branch, so a resolution
	// FAILURE manufactured what reads as absence-by-configuration. The archive
	// mirror check receives the error and reports UNKNOWN instead of vanishing.
	paths, pathsErr := pathsFromFlag(*home)
	buildStatus := daemonBuildStatus(paths)
	stuckStatus := stuckJobsStatus(paths)
	servingStatus := runtimeServingStatus(paths)
	logStatus := daemonLogStatus(paths)
	contractResults := make([]runtime.RuntimeContractResult, 0, len(runtime.BuiltinRuntimeRegistry().All()))
	for _, meta := range runtime.BuiltinRuntimeRegistry().All() {
		contractResults = append(contractResults, runtime.DefaultRuntimeContractChecker().Inspect(context.Background(), meta.Name))
	}
	checker := doctor.Checker{
		Dir:              *repoDir,
		Paths:            paths,
		Build:            &buildStatus,
		StuckJobs:        stuckStatus,
		RuntimeServing:   servingStatus,
		LogStatus:        &logStatus,
		RuntimeContracts: contractResults,
	}
	checks := checker.Run(context.Background())
	if check, ok := remoteExecDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	if check, ok := remoteExecCostWarningDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	if check, ok := unsupportedAgentRuntimeDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	// #631: surface a stale backlog of blocked jobs (each paused awaiting a human)
	// so an operator knows they can be bulk-dismissed. Best-effort and appended to
	// both the text table and the --json array; the dashboard's cheaper
	// GlobalChecks path deliberately omits it so a refresh never opens the store.
	if check, ok := blockedBacklogDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	if check, ok := unlabeledJobsDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	if check, ok := delegationWorktreeDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	checks = append(checks, runtimeCollectionDoctorCheck(paths, time.Now().UTC()))
	if check, ok := sqliteAutoVacuumDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	if check, ok := eventObserverDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	if check, ok := orgEventRulesDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	if check, ok := orgDirectiveDoneTTLDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	if check, ok := orgRoleActivityDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	if check, ok := orgUnownedReposDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	if check, ok := staleNotificationsDoctorCheck(paths); ok {
		checks = append(checks, check)
	}
	if check, ok := orgArchiveMirrorDoctorCheck(paths, pathsErr); ok {
		checks = append(checks, check)
	}
	checks = append(checks, repoCheckoutDoctorChecks(paths)...)
	if *jsonOutput {
		type checkJSON struct {
			Name     string `json:"name"`
			Status   string `json:"status"`
			OK       bool   `json:"ok"`
			Required bool   `json:"required"`
			Detail   string `json:"detail"`
			State    string `json:"state,omitempty"`
		}
		out := make([]checkJSON, 0, len(checks))
		for _, check := range checks {
			status := "ok"
			if !check.OK {
				if check.Required {
					status = "fail"
				} else {
					status = "warn"
				}
			}
			out = append(out, checkJSON{Name: check.Name, Status: status, OK: check.OK, Required: check.Required, Detail: check.Detail, State: check.State})
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			fmt.Fprintf(stderr, "doctor: %v\n", err)
			return 1
		}
		if err := doctor.FailedRequired(checks); err != nil {
			return 1
		}
		return 0
	}
	for _, check := range checks {
		status := "ok"
		if !check.OK {
			if check.Required {
				status = "fail"
			} else {
				status = "warn"
			}
		}
		fmt.Fprintf(stdout, "%-12s %-5s %s\n", check.Name, status, check.Detail)
	}
	if err := doctor.FailedRequired(checks); err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	return 0
}

// repoCheckoutDoctorChecks is the store-aware aggregate sweep for `gitmoot
// doctor`. It stays in the CLI layer so the doctor package remains store-less.
func repoCheckoutDoctorChecks(paths config.Paths) []doctor.Check {
	if strings.TrimSpace(paths.Database) == "" {
		return nil
	}
	if _, err := os.Stat(paths.Database); err != nil {
		return nil
	}
	store, err := db.Open(paths.Database)
	if err != nil {
		return nil
	}
	defer store.Close()
	repos, err := store.ListRepos(context.Background())
	if err != nil {
		return nil
	}
	checks := make([]doctor.Check, 0, len(repos))
	missingDiscipline := make([]string, 0)
	for _, repo := range repos {
		if repo.Enabled {
			path := filepath.Join(strings.TrimSpace(repo.CheckoutPath), "AGENTS.md")
			if _, err := os.Stat(strings.TrimSpace(repo.CheckoutPath)); err == nil {
				content, readErr := os.ReadFile(path)
				if readErr != nil || !strings.Contains(string(content), gitmootDisciplineMarker) {
					missingDiscipline = append(missingDiscipline, repo.FullName())
				}
			}
		}
		originalCheckout := strings.TrimSpace(repo.CheckoutPath)
		resolved, linked, healed, err := inspectRegisteredRepoCheckout(context.Background(), store, repo)
		check := doctor.Check{Name: "repo checkout", Required: false}
		switch {
		case err != nil:
			check.Detail = fmt.Sprintf("%s: %v", repo.FullName(), err)
			if recorded := strings.TrimSpace(repo.PrimaryCheckoutPath); recorded != "" {
				if _, statErr := os.Stat(recorded); statErr == nil {
					check.Detail += fmt.Sprintf("; primary checkout %s is available", recorded)
				} else {
					check.Detail += fmt.Sprintf("; primary checkout %s is unavailable", recorded)
				}
			}
		case healed:
			check.OK = true
			check.Detail = repoCheckoutHealMessage(repo.FullName(), originalCheckout, resolved.CheckoutPath)
		case linked:
			check.Detail = fmt.Sprintf("%s: registered checkout %s is a linked worktree; use primary checkout %s", repo.FullName(), resolved.CheckoutPath, resolved.PrimaryCheckoutPath)
		default:
			check.OK = true
			check.Detail = fmt.Sprintf("%s: registered checkout %s is primary", repo.FullName(), resolved.CheckoutPath)
		}
		checks = append(checks, check)
	}
	if len(missingDiscipline) > 0 {
		sort.Strings(missingDiscipline)
		listed := missingDiscipline
		more := 0
		if len(listed) > 5 {
			listed = listed[:5]
			more = len(missingDiscipline) - len(listed)
		}
		detail := fmt.Sprintf("advisory: %d repo(s) missing the work-discipline section (run: gitmoot repo add <owner/repo> --agents-md): %s", len(missingDiscipline), strings.Join(listed, ", "))
		if more > 0 {
			detail += fmt.Sprintf(" +%d more", more)
		}
		checks = append(checks, doctor.Check{Name: "campaign discipline", Required: false, Detail: detail})
	}
	return checks
}

func pathsFromFlag(home string) (config.Paths, error) {
	if home != "" {
		return config.PathsForHome(home), nil
	}
	return config.DefaultPaths()
}
