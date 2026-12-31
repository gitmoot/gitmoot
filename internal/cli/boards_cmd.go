package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardid"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

// boardNow is the clock seam for release board CLI commands.
var boardNow = func() time.Time { return time.Now().UTC() }

const boardUsageNotes = `Release boards expose scoped work claims, blockers, questions and direct handoffs.
Default is off. A board post never authorizes another agent, overrides a hold, passes
a merge gate or completes a directive. Keep ordinary messages (gitmoot message) for
private conversations and authoritative handoffs.

Caller identity is authenticated from the locally pinned process and current org scope;
role flags and environment variables are never trusted.

Retired generations remain inspectable and reconcilable only by the configured release
owner through "unresolved" and "reconcile", including while mode is explicitly off.`

func runBoard(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		printBoardUsage(stdout)
		return 0
	}
	switch args[0] {
	case "open":
		return runBoardOpen(args[1:], stdout, stderr)
	case "close":
		return runBoardClose(args[1:], stdout, stderr)
	case "claim":
		return runBoardClaim(args[1:], stdout, stderr)
	case "post":
		return runBoardPost(args[1:], stdout, stderr)
	case "current":
		return runBoardCurrent(args[1:], stdout, stderr)
	case "changes":
		return runBoardChanges(args[1:], stdout, stderr)
	case "attach":
		return runBoardAttach(args[1:], stdout, stderr)
	case "confirm":
		return runBoardConfirm(args[1:], stdout, stderr)
	case "wait", "waits", "cancel":
		return runBoardWait(args[0], args[1:], stdout, stderr)
	case "subscribe":
		return runBoardSubscribe(args[1:], stdout, stderr)
	case "revoke":
		return runBoardRevoke(args[1:], stdout, stderr)
	case "unresolved":
		return runBoardUnresolved(args[1:], stdout, stderr)
	case "reconcile":
		return runBoardReconcile(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown board subcommand %q\n\n", args[0])
		printBoardUsage(stderr)
		return 2
	}
}

func printBoardUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  gitmoot board open [flags]")
	fmt.Fprintln(w, "  gitmoot board close [flags]")
	fmt.Fprintln(w, "  gitmoot board claim reserve|release|abandon|transfer [flags]")
	fmt.Fprintln(w, "  gitmoot board post [flags]")
	fmt.Fprintln(w, "  gitmoot board current [flags]")
	fmt.Fprintln(w, "  gitmoot board changes [flags]")
	fmt.Fprintln(w, "  gitmoot board attach [flags]")
	fmt.Fprintln(w, "  gitmoot board confirm [flags]")
	fmt.Fprintln(w, "  gitmoot board subscribe [flags]")
	fmt.Fprintln(w, "  gitmoot board wait [flags]")
	fmt.Fprintln(w, "  gitmoot board waits [flags]")
	fmt.Fprintln(w, "  gitmoot board cancel [flags]")
	fmt.Fprintln(w, "  gitmoot board revoke [flags]")
	fmt.Fprintln(w, "  gitmoot board unresolved [flags]")
	fmt.Fprintln(w, "  gitmoot board reconcile [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, boardUsageNotes)
}

func printBoardClaimUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  gitmoot board claim reserve [flags]")
	fmt.Fprintln(w, "  gitmoot board claim release [flags]")
	fmt.Fprintln(w, "  gitmoot board claim abandon [flags]")
	fmt.Fprintln(w, "  gitmoot board claim transfer [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Manage scoped work reservations on an open release board.")
	fmt.Fprintln(w, "Exclusive claims reject overlapping exclusive claims atomically; advisory claims")
	fmt.Fprintln(w, "report overlaps without excluding. Transfers require an active offer from the holder.")
}

func isHelpArg(arg string) bool {
	return arg == "-h" || arg == "-help" || arg == "--help" || arg == "help"
}

// boardListFlag parses repeatable or comma-separated identifier flags,
// rejecting empty elements rather than dropping them silently.
type boardListFlag struct {
	values []string
}

func (f *boardListFlag) String() string { return strings.Join(f.values, ",") }

func (f *boardListFlag) Set(raw string) error {
	if raw == "" {
		return errors.New("value must not be empty")
	}
	for _, part := range strings.Split(raw, ",") {
		if part == "" {
			return fmt.Errorf("empty item in %q", raw)
		}
		f.values = append(f.values, part)
	}
	return nil
}

// boardMemberFlag parses repeatable --member role=scope1,scope2 flags.
type boardMemberFlag struct {
	members []db.BoardMemberInput
}

func (f *boardMemberFlag) String() string { return "" }

func (f *boardMemberFlag) Set(raw string) error {
	role, scopesCSV, ok := strings.Cut(raw, "=")
	if !ok || role == "" || scopesCSV == "" {
		return fmt.Errorf("member %q must be formatted as role=scope1,scope2", raw)
	}
	var scopes []string
	for _, part := range strings.Split(scopesCSV, ",") {
		if part == "" {
			return fmt.Errorf("member %q contains an empty scope", raw)
		}
		scopes = append(scopes, part)
	}
	f.members = append(f.members, db.BoardMemberInput{Role: role, Scopes: scopes})
	return nil
}

// boardFallbackFlag parses repeatable --fallback event_id=source_kind:source_id flags.
type boardFallbackFlag struct {
	fallbacks []db.BoardFallback
}

func (f *boardFallbackFlag) String() string { return "" }

func (f *boardFallbackFlag) Set(raw string) error {
	eventID, target, ok := strings.Cut(raw, "=")
	if !ok || eventID == "" || target == "" {
		return fmt.Errorf("fallback %q must be formatted as event_id=source_kind:source_id", raw)
	}
	sourceKind, sourceID, ok := strings.Cut(target, ":")
	if !ok || sourceKind == "" || sourceID == "" {
		return fmt.Errorf("fallback %q must be formatted as event_id=source_kind:source_id", raw)
	}
	f.fallbacks = append(f.fallbacks, db.BoardFallback{
		EventID:    eventID,
		SourceKind: sourceKind,
		SourceID:   sourceID,
	})
	return nil
}

func parseBoardFlags(fs *flag.FlagSet, usageLine, notes string, args []string, stdout, stderr io.Writer) (int, bool) {
	fs.SetOutput(io.Discard)
	printHelp := func(w io.Writer) {
		fmt.Fprintln(w, "Usage:")
		fmt.Fprintln(w, "  "+usageLine)
		if notes != "" {
			fmt.Fprintln(w)
			fmt.Fprintln(w, notes)
		}
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Flags:")
		fs.SetOutput(w)
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printHelp(stdout)
			return 0, false
		}
		fmt.Fprintf(stderr, "%s\n\n", boardSafeText(err.Error()))
		printHelp(stderr)
		return 2, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected positional arguments: %s\n\n", boardSafeText(strings.Join(fs.Args(), " ")))
		printHelp(stderr)
		return 2, false
	}
	return 0, true
}

func resolveBoardOpID(raw string) (string, error) {
	if raw == "" {
		var buf [16]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return "", fmt.Errorf("generate operation ID: %w", err)
		}
		return "op-" + hex.EncodeToString(buf[:]), nil
	}
	if !boardid.Valid(raw) {
		return "", fmt.Errorf("%w: operation ID", db.ErrBoardInvalid)
	}
	return raw, nil
}

func parseBoardDeadline(expiresStr string, ttl time.Duration, ttlSet, required bool) (time.Time, time.Duration, error) {
	if expiresStr != "" && ttlSet {
		return time.Time{}, 0, fmt.Errorf("%w: use either --expires or --ttl, not both", db.ErrBoardInvalid)
	}
	if ttlSet && ttl <= 0 {
		return time.Time{}, 0, fmt.Errorf("%w: --ttl must be positive", db.ErrBoardInvalid)
	}
	if ttlSet {
		return time.Time{}, ttl, nil
	}
	if expiresStr != "" {
		parsed, err := time.Parse(time.RFC3339Nano, expiresStr)
		if err != nil {
			return time.Time{}, 0, fmt.Errorf("%w: invalid --expires timestamp (use RFC3339 UTC)", db.ErrBoardInvalid)
		}
		return parsed.UTC(), 0, nil
	}
	if required {
		return time.Time{}, 0, fmt.Errorf("%w: --expires or --ttl is required", db.ErrBoardInvalid)
	}
	return time.Time{}, 0, nil
}

func boardFlagWasSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func parseBoardOptionalTime(raw, flagName string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: invalid %s timestamp (use RFC3339 UTC)", db.ErrBoardInvalid, flagName)
	}
	return parsed.UTC(), nil
}

func withBoardReadOnlyStore(home string, fn func(*db.Store) error) error {
	paths, err := pathsFromFlag(home)
	if err != nil {
		return err
	}
	if err := verifyBoardLocalFile(paths.ConfigFile); err != nil {
		return err
	}
	if err := verifyBoardLocalFile(paths.Database); err != nil {
		return err
	}
	store, err := openOrgDatabaseReadOnly(paths)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return db.ErrBoardUnavailable
		}
		return err
	}
	defer store.Close()
	return fn(store)
}

func withBoardWriteStore(home string, fn func(*db.Store) error) error {
	paths, err := pathsFromFlag(home)
	if err != nil {
		return err
	}
	if err := verifyBoardLocalFile(paths.ConfigFile); err != nil {
		return err
	}
	if _, err := os.Lstat(paths.Database); err == nil {
		if err := verifyBoardLocalFile(paths.Database); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return db.ErrBoardUnavailable
	}
	return withStoreAndPaths(home, func(_ config.Paths, store *db.Store) error {
		return fn(store)
	})
}

type boardErrorPayload struct {
	Code      string           `json:"code"`
	Message   string           `json:"message"`
	Conflicts []db.BoardChange `json:"conflicts,omitempty"`
}

func reportBoardError(stdout, stderr io.Writer, jsonOutput bool, err error) int {
	payload := classifyBoardError(err)
	if jsonOutput {
		if encErr := writeJSON(stdout, struct {
			Error boardErrorPayload `json:"error"`
		}{Error: payload}); encErr != nil {
			fmt.Fprintf(stderr, "board: %v\n", encErr)
		}
		return 1
	}
	fmt.Fprintln(stderr, boardSafeText(payload.Message))
	for _, conflict := range payload.Conflicts {
		fmt.Fprintf(stderr, "  conflict %s\n", formatBoardChangeLine(conflict, false))
	}
	return 1
}

func classifyBoardError(err error) boardErrorPayload {
	if errors.Is(err, db.ErrBoardUnavailable) {
		return boardErrorPayload{Code: "unavailable", Message: db.ErrBoardUnavailable.Error()}
	}
	var claimConflict *db.BoardClaimConflict
	if errors.As(err, &claimConflict) {
		return boardErrorPayload{
			Code:      "conflict",
			Message:   claimConflict.Error(),
			Conflicts: claimConflict.Claims,
		}
	}
	switch {
	case errors.Is(err, db.ErrBoardConflict):
		return boardErrorPayload{Code: "conflict", Message: err.Error()}
	case errors.Is(err, db.ErrBoardStale):
		return boardErrorPayload{Code: "stale", Message: err.Error()}
	case errors.Is(err, db.ErrBoardClosed):
		return boardErrorPayload{Code: "closed", Message: err.Error()}
	case errors.Is(err, db.ErrBoardInvalid):
		return boardErrorPayload{Code: "invalid", Message: err.Error()}
	default:
		return boardErrorPayload{Code: "error", Message: err.Error()}
	}
}

func runBoardOpen(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board open", flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	expectedEpoch := fs.Int64("expected-epoch", 0, "expected current epoch (0 for first generation; current epoch to replace)")
	revision := fs.String("revision", "", "full 40- or 64-hex lowercase revision SHA")
	assignmentBlock := fs.String("assignment-block", "", "opaque recorded assignment block ID")
	var scopes boardListFlag
	fs.Var(&scopes, "scope", "`id` allowed board scope ID (repeatable or comma-separated)")
	var members boardMemberFlag
	fs.Var(&members, "member", "`role=scope1,scope2` enrolled member and assigned scopes (repeatable)")
	expires := fs.String("expires", "", "RFC3339 UTC expiry timestamp (mutually exclusive with --ttl)")
	ttl := fs.Duration("ttl", 0, "duration until expiry, up to 30d (mutually exclusive with --expires)")
	opID := fs.String("op", "", "stable caller operation ID for idempotent retries")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board open --project owner/repo --attempt id --revision sha --assignment-block id --scope id --member role=scope --ttl 1h [flags]",
		"Open a release board or replace the attempt's current generation (release owner only).",
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	op, err := resolveBoardOpID(*opID)
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	expiresAt, resolvedTTL, err := parseBoardDeadline(*expires, *ttl, boardFlagWasSet(fs, "ttl"), true)
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}

	var out db.BoardOpened
	err = withBoardWriteStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		p, err := store.AuthenticateLocalBoard(ctx, *project)
		if err != nil {
			return err
		}
		out, err = store.OpenBoard(ctx, p, db.BoardOpen{
			OperationID:     op,
			Project:         *project,
			Attempt:         *attempt,
			ExpectedEpoch:   *expectedEpoch,
			Revision:        *revision,
			AssignmentBlock: *assignmentBlock,
			Scopes:          scopes.values,
			Members:         members.members,
			ExpiresAt:       expiresAt,
			TTL:             resolvedTTL,
		}, now)
		return err
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	if *jsonOutput {
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "board open: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "opened board %s attempt=%s epoch=%d revision=%s\n",
		boardSafeToken(out.Ref.Project), boardSafeToken(out.Ref.Attempt), out.Ref.Epoch, boardSafeToken(*revision))
	if out.ReplacedEpoch > 0 {
		fmt.Fprintf(stdout, "replaced_epoch=%d replaced_unresolved=%d\n", out.ReplacedEpoch, out.ReplacedUnresolved)
	}
	return 0
}

func runBoardClose(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board close", flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	epoch := fs.Int64("epoch", 0, "board epoch to close")
	opID := fs.String("op", "", "stable caller operation ID for idempotent retries")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board close --project owner/repo --attempt id --epoch n [flags]",
		"Close an open release board and list unresolved items still owed (release owner only).",
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	if *epoch <= 0 {
		return reportBoardError(stdout, stderr, *jsonOutput, fmt.Errorf("%w: --epoch must be positive", db.ErrBoardInvalid))
	}
	op, err := resolveBoardOpID(*opID)
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}

	var out db.BoardClosed
	err = withBoardWriteStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		p, err := store.AuthenticateLocalBoard(ctx, *project)
		if err != nil {
			return err
		}
		out, err = store.CloseBoard(ctx, p, db.BoardClose{
			OperationID: op,
			Ref:         db.BoardRef{Project: *project, Attempt: *attempt, Epoch: *epoch},
		}, now)
		return err
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	if *jsonOutput {
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "board close: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "closed board %s attempt=%s epoch=%d state=%s unresolved=%d\n",
		boardSafeToken(out.Ref.Project), boardSafeToken(out.Ref.Attempt), out.Ref.Epoch, boardSafeToken(out.State), len(out.Unresolved))
	for _, item := range out.Unresolved {
		fmt.Fprintf(stdout, "  unresolved %s\n", formatBoardChangeLine(item, true))
	}
	return 0
}

func runBoardClaim(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		printBoardClaimUsage(stdout)
		return 0
	}
	switch args[0] {
	case db.BoardClaimReserve:
		return runBoardClaimReserve(args[1:], stdout, stderr)
	case db.BoardClaimRelease, db.BoardClaimAbandon, db.BoardClaimTransfer:
		return runBoardClaimAction(args[0], args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown board claim action %q\n\n", args[0])
		printBoardClaimUsage(stderr)
		return 2
	}
}

func runBoardClaimReserve(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board claim reserve", flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	epoch := fs.Int64("epoch", 0, "open board epoch")
	var scopes boardListFlag
	fs.Var(&scopes, "scope", "`id` scope ID to claim (repeatable or comma-separated)")
	mode := fs.String("mode", db.BoardClaimExclusive, "claim mode: exclusive or advisory")
	expires := fs.String("expires", "", "optional RFC3339 UTC claim expiry timestamp")
	ttl := fs.Duration("ttl", 0, "optional claim duration until expiry")
	opID := fs.String("op", "", "stable caller operation ID for idempotent retries")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board claim reserve --project owner/repo --attempt id --epoch n --scope id [--mode exclusive|advisory] [flags]",
		"Atomically reserve one or more assigned scopes on an open release board.",
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	if *epoch <= 0 {
		return reportBoardError(stdout, stderr, *jsonOutput, fmt.Errorf("%w: --epoch must be positive", db.ErrBoardInvalid))
	}
	op, err := resolveBoardOpID(*opID)
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	expiresAt, resolvedTTL, err := parseBoardDeadline(*expires, *ttl, boardFlagWasSet(fs, "ttl"), false)
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}

	var out db.BoardClaimed
	err = withBoardWriteStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		p, err := store.AuthenticateLocalBoard(ctx, *project)
		if err != nil {
			return err
		}
		out, err = store.ClaimBoardWork(ctx, p, db.BoardClaim{
			OperationID: op,
			Ref:         db.BoardRef{Project: *project, Attempt: *attempt, Epoch: *epoch},
			Action:      db.BoardClaimReserve,
			Scopes:      scopes.values,
			Mode:        *mode,
			ExpiresAt:   expiresAt,
			TTL:         resolvedTTL,
		}, now)
		return err
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	return writeBoardClaimed(stdout, stderr, *jsonOutput, out)
}

func runBoardClaimAction(action string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board claim "+action, flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	epoch := fs.Int64("epoch", 0, "open board epoch")
	claimID := fs.String("claim-id", "", "claim ID to "+action)
	opID := fs.String("op", "", "stable caller operation ID for idempotent retries")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	notes := map[string]string{
		db.BoardClaimRelease:  "Release a claim you hold (or an unowned claim if you are the release owner).",
		db.BoardClaimAbandon:  "Abandon a held claim so it stays visibly unowned rather than done.",
		db.BoardClaimTransfer: "Accept an active claim transfer offer addressed to your role.",
	}[action]

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board claim "+action+" --project owner/repo --attempt id --epoch n --claim-id id [flags]",
		notes,
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	if *epoch <= 0 {
		return reportBoardError(stdout, stderr, *jsonOutput, fmt.Errorf("%w: --epoch must be positive", db.ErrBoardInvalid))
	}
	op, err := resolveBoardOpID(*opID)
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}

	var out db.BoardClaimed
	err = withBoardWriteStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		p, err := store.AuthenticateLocalBoard(ctx, *project)
		if err != nil {
			return err
		}
		out, err = store.ClaimBoardWork(ctx, p, db.BoardClaim{
			OperationID: op,
			Ref:         db.BoardRef{Project: *project, Attempt: *attempt, Epoch: *epoch},
			Action:      action,
			ClaimID:     *claimID,
		}, now)
		return err
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	return writeBoardClaimed(stdout, stderr, *jsonOutput, out)
}

func writeBoardClaimed(stdout, stderr io.Writer, jsonOutput bool, out db.BoardClaimed) int {
	if jsonOutput {
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "board claim: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "%s\n", formatBoardChangeLine(out.Claim, true))
	for _, overlap := range out.Overlaps {
		fmt.Fprintf(stdout, "  overlap %s\n", formatBoardChangeLine(overlap, false))
	}
	return 0
}

func runBoardPost(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board post", flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	epoch := fs.Int64("epoch", 0, "open board epoch")
	kind := fs.String("kind", "", "change kind: finding|warning|question|blocked|ready|done|superseded")
	basis := fs.String("basis", db.BoardBasisObserved, "evidence basis: observed or hypothesis (verified is reserved for trusted evidence)")
	var scopes boardListFlag
	fs.Var(&scopes, "scope", "`id` impacted scope ID (repeatable or comma-separated; omit for superseded)")
	responsible := fs.String("responsible", "", "optional responsible role")
	recipient := fs.String("recipient", "", "addressed recipient role (required for question and ready)")
	unblocker := fs.String("unblocker", "", "role that can unblock (required for blocked)")
	nextAction := fs.String("next-action", "", "next action: answer|fix|install|merge|retry|roll_back|unblock|verify|accept_transfer")
	claimID := fs.String("claim-id", "", "claim ID to offer (requires --kind ready --next-action accept_transfer)")
	var dependsOn boardListFlag
	fs.Var(&dependsOn, "depends-on", "`event_id` dependency event ID (repeatable or comma-separated)")
	sourceKind := fs.String("source-kind", "", "source kind: awaited_fact|check|directive|install|issue|job|merge|message|note|pull_request|review|rollback|verification")
	sourceID := fs.String("source-id", "", "scoped source identifier paired with --source-kind")
	subject := fs.String("subject", "", "optional scoped subject identifier")
	replaces := fs.String("replaces", "", "current event ID retired by this post (required for superseded; answers a question)")
	occurredAt := fs.String("occurred-at", "", "optional RFC3339 UTC source occurrence timestamp")
	expires := fs.String("expires", "", "optional RFC3339 UTC item expiry timestamp")
	ttl := fs.Duration("ttl", 0, "optional item duration until expiry")
	opID := fs.String("op", "", "stable caller operation ID for idempotent retries")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board post --project owner/repo --attempt id --epoch n --kind kind [flags]",
		"Post a typed change (finding, warning, question, blocked, ready, done, superseded). Free text and basis=verified are refused.",
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	if *epoch <= 0 {
		return reportBoardError(stdout, stderr, *jsonOutput, fmt.Errorf("%w: --epoch must be positive", db.ErrBoardInvalid))
	}
	op, err := resolveBoardOpID(*opID)
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	occurred, err := parseBoardOptionalTime(*occurredAt, "--occurred-at")
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	expiresAt, resolvedTTL, err := parseBoardDeadline(*expires, *ttl, boardFlagWasSet(fs, "ttl"), false)
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}

	var out db.BoardChange
	err = withBoardWriteStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		p, err := store.AuthenticateLocalBoard(ctx, *project)
		if err != nil {
			return err
		}
		out, err = store.PostBoardChange(ctx, p, db.BoardPost{
			OperationID: op,
			Ref:         db.BoardRef{Project: *project, Attempt: *attempt, Epoch: *epoch},
			Kind:        *kind,
			Basis:       *basis,
			Scope:       scopes.values,
			Responsible: *responsible,
			Recipient:   *recipient,
			Unblocker:   *unblocker,
			NextAction:  *nextAction,
			ClaimID:     *claimID,
			DependsOn:   dependsOn.values,
			SourceKind:  *sourceKind,
			SourceID:    *sourceID,
			Subject:     *subject,
			Replaces:    *replaces,
			OccurredAt:  occurred,
			ExpiresAt:   expiresAt,
			TTL:         resolvedTTL,
		}, now)
		return err
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	if *jsonOutput {
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "board post: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "%s\n", formatBoardChangeLine(out, true))
	return 0
}

func runBoardCurrent(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board current", flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	epoch := fs.Int64("epoch", 0, "board epoch (0 reads the newest generation)")
	cursor := fs.String("cursor", "", "opaque continuation cursor from a previous page")
	limit := fs.Int("limit", 50, "page size (1 to 200)")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board current --project owner/repo --attempt id [flags]",
		"Read the current actionable items of a release board (read-only; confirms no receipts).",
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	var page db.BoardPage
	err := withBoardReadOnlyStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		p, err := store.AuthenticateLocalBoard(ctx, *project)
		if err != nil {
			return err
		}
		page, err = store.BoardCurrent(ctx, p, db.BoardRead{
			Ref:    db.BoardRef{Project: *project, Attempt: *attempt, Epoch: *epoch},
			Cursor: *cursor,
			Limit:  *limit,
		}, now)
		return err
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	return writeBoardPage(stdout, stderr, *jsonOutput, "current", page)
}

// runBoardAttach is a synchronous local turn hook, not a notification route.
// No implicit home creation, role override or network fallback.
func runBoardAttach(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board attach", flag.ContinueOnError)
	project := fs.String("project", "", "subscribed project (owner/repo)")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	if code, ok := parseBoardFlags(fs, "gitmoot board attach --project OWNER/REPO [--home DIR]",
		"Claim one bounded unread addition for an existing local turn. It starts no turn and marks nothing seen.", args, stdout, stderr); !ok {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), turnHookClaimBudget)
	defer cancel()
	err := withBoardWriteStore(*home, func(s *db.Store) error {
		p, err := s.AuthenticateLocalBoard(ctx, *project)
		if err != nil {
			return err
		}
		return s.AttachBoardTurn(ctx, p, stdout, boardNow)
	})
	if err != nil {
		return reportBoardError(stdout, stderr, false, db.ErrBoardUnavailable)
	}
	return 0
}

func runBoardChanges(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board changes", flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	epoch := fs.Int64("epoch", 0, "board epoch (0 reads the newest generation)")
	cursor := fs.String("cursor", "", "opaque continuation cursor from a previous page or current view")
	limit := fs.Int("limit", 50, "page size (1 to 200)")
	unread := fs.Bool("unread", false, "list only current items from others not yet confirmed seen (requires subscription)")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board changes --project owner/repo --attempt id [flags]",
		"Read ordered board history since a cursor, or unread items with --unread (read-only; confirms no receipts).",
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	var page db.BoardPage
	err := withBoardReadOnlyStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		p, err := store.AuthenticateLocalBoard(ctx, *project)
		if err != nil {
			return err
		}
		page, err = store.BoardChanges(ctx, p, db.BoardRead{
			Ref:    db.BoardRef{Project: *project, Attempt: *attempt, Epoch: *epoch},
			Cursor: *cursor,
			Limit:  *limit,
			Unread: *unread,
		}, now)
		return err
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	view := "changes"
	if *unread {
		view = "unread"
	}
	return writeBoardPage(stdout, stderr, *jsonOutput, view, page)
}

func writeBoardPage(stdout, stderr io.Writer, jsonOutput bool, view string, page db.BoardPage) int {
	if page.Items == nil {
		page.Items = []db.BoardChange{}
	}
	if jsonOutput {
		if err := writeJSON(stdout, page); err != nil {
			fmt.Fprintf(stderr, "board %s: %v\n", view, err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "board: %s attempt=%s epoch=%d state=%s mode=%s view=%s\n",
		boardSafeToken(page.Ref.Project), boardSafeToken(page.Ref.Attempt), page.Ref.Epoch,
		boardSafeToken(page.State), boardSafeToken(page.Mode), boardSafeToken(view))
	fmt.Fprintf(stdout, "owner: %s revision=%s\n",
		boardSafeToken(page.Owner), boardSafeToken(page.Revision))
	fmt.Fprintf(stdout, "assignment: %s roster=%s expires=%s\n",
		boardSafeToken(page.AssignmentBlock), boardSafeToken(page.RosterSource), formatBoardTime(page.ExpiresAt))
	fmt.Fprintf(stdout, "scopes: %s\n", formatBoardTokenList(page.Scopes))
	fmt.Fprintf(stdout, "members: %s\n", formatBoardMembers(page.Members))
	fmt.Fprintf(stdout, "cursor: %s more=%t changes_cursor=%s\n",
		boardSafeToken(page.Cursor), page.More, boardSafeToken(page.ChangesCursor))
	if len(page.Items) == 0 {
		fmt.Fprintln(stdout, "items: none")
		return 0
	}
	fmt.Fprintf(stdout, "items (%d):\n", len(page.Items))
	for _, item := range page.Items {
		fmt.Fprintf(stdout, "  %s\n", formatBoardChangeLine(item, false))
	}
	return 0
}

type boardConfirmOutput struct {
	Ref      db.BoardRef `json:"ref"`
	Stage    string      `json:"stage"`
	EventIDs []string    `json:"event_ids"`
}

func runBoardConfirm(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board confirm", flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	epoch := fs.Int64("epoch", 0, "open board epoch")
	stage := fs.String("stage", "", "receipt stage: delivered|seen|acknowledged|acted")
	var events boardListFlag
	fs.Var(&events, "event", "`event_id` event ID to confirm (repeatable or comma-separated)")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board confirm --project owner/repo --attempt id --epoch n --stage seen --event b1-1 [flags]",
		"Record your own receipt stage for named board events. A receipt settles no wait or directive.",
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	if *epoch <= 0 {
		return reportBoardError(stdout, stderr, *jsonOutput, fmt.Errorf("%w: --epoch must be positive", db.ErrBoardInvalid))
	}
	ref := db.BoardRef{Project: *project, Attempt: *attempt, Epoch: *epoch}
	var out boardConfirmOutput
	err := withBoardWriteStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		p, err := store.AuthenticateLocalBoard(ctx, *project)
		if err != nil {
			return err
		}
		if err := store.ConfirmBoardChanges(ctx, p, db.BoardConfirm{
			Ref:      ref,
			EventIDs: events.values,
			Stage:    *stage,
		}, now); err != nil {
			return err
		}
		out = boardConfirmOutput{
			Ref:      db.BoardRef{Project: p.Project(), Attempt: *attempt, Epoch: *epoch},
			Stage:    *stage,
			EventIDs: events.values,
		}
		return nil
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	if *jsonOutput {
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "board confirm: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "confirmed %s stage=%s events=%s (epoch=%d)\n",
		boardSafeToken(out.Ref.Project), boardSafeToken(out.Stage), formatBoardTokenList(out.EventIDs), out.Ref.Epoch)
	return 0
}

type boardSubscribeOutput struct {
	Ref        db.BoardRef `json:"ref"`
	Subscribed bool        `json:"subscribed"`
}

func runBoardSubscribe(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board subscribe", flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	epoch := fs.Int64("epoch", 0, "open board epoch")
	on := fs.Bool("on", false, "enable your unread feed on this generation")
	off := fs.Bool("off", false, "disable your unread feed on this generation")
	opID := fs.String("op", "", "stable caller operation ID for idempotent retries")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board subscribe --project owner/repo --attempt id --epoch n --on|--off [flags]",
		"Enable or disable your own unread feed on an open generation.",
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	if *epoch <= 0 {
		return reportBoardError(stdout, stderr, *jsonOutput, fmt.Errorf("%w: --epoch must be positive", db.ErrBoardInvalid))
	}
	if *on == *off {
		return reportBoardError(stdout, stderr, *jsonOutput, fmt.Errorf("%w: specify exactly one of --on or --off", db.ErrBoardInvalid))
	}
	op, err := resolveBoardOpID(*opID)
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	ref := db.BoardRef{Project: *project, Attempt: *attempt, Epoch: *epoch}
	var out boardSubscribeOutput
	err = withBoardWriteStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		p, err := store.AuthenticateLocalBoard(ctx, *project)
		if err != nil {
			return err
		}
		if err := store.SubscribeBoard(ctx, p, db.BoardSubscribe{
			OperationID: op,
			Ref:         ref,
			Subscribed:  *on,
		}, now); err != nil {
			return err
		}
		out = boardSubscribeOutput{
			Ref:        db.BoardRef{Project: p.Project(), Attempt: *attempt, Epoch: *epoch},
			Subscribed: *on,
		}
		return nil
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	if *jsonOutput {
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "board subscribe: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "board %s attempt=%s epoch=%d subscribed=%t\n",
		boardSafeToken(out.Ref.Project), boardSafeToken(out.Ref.Attempt), out.Ref.Epoch, out.Subscribed)
	return 0
}

type boardRevokeOutput struct {
	Ref       db.BoardRef      `json:"ref"`
	Member    string           `json:"member"`
	Abandoned []db.BoardChange `json:"abandoned,omitempty"`
}

func runBoardRevoke(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board revoke", flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	epoch := fs.Int64("epoch", 0, "open board epoch")
	member := fs.String("member", "", "member role to revoke (owner may revoke any non-owner; a member may revoke itself)")
	opID := fs.String("op", "", "stable caller operation ID for idempotent retries")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board revoke --project owner/repo --attempt id --epoch n --member role [flags]",
		"Revoke one member for the rest of the generation, withdrawing offers to it and abandoning its claims.",
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	if *epoch <= 0 {
		return reportBoardError(stdout, stderr, *jsonOutput, fmt.Errorf("%w: --epoch must be positive", db.ErrBoardInvalid))
	}
	op, err := resolveBoardOpID(*opID)
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	ref := db.BoardRef{Project: *project, Attempt: *attempt, Epoch: *epoch}
	var revoked db.BoardRevoked
	err = withBoardWriteStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		p, err := store.AuthenticateLocalBoard(ctx, *project)
		if err != nil {
			return err
		}
		revoked, err = store.RevokeBoardMember(ctx, p, db.BoardRevoke{
			OperationID: op,
			Ref:         ref,
			Role:        *member,
		}, now)
		return err
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	out := boardRevokeOutput{
		Ref:       revoked.Ref,
		Member:    revoked.Role,
		Abandoned: revoked.Abandoned,
	}
	if *jsonOutput {
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "board revoke: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "revoked member=%s board=%s attempt=%s epoch=%d abandoned=%d\n",
		boardSafeToken(out.Member), boardSafeToken(out.Ref.Project), boardSafeToken(out.Ref.Attempt), out.Ref.Epoch, len(out.Abandoned))
	for _, claim := range out.Abandoned {
		fmt.Fprintf(stdout, "  abandoned %s\n", formatBoardChangeLine(claim, true))
	}
	return 0
}

func runBoardUnresolved(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board unresolved", flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	epoch := fs.Int64("epoch", 0, "retired board epoch (0 selects the oldest retired generation with owed items)")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board unresolved --project owner/repo --attempt id [flags]",
		"List unresolved items of a retired generation (release owner only; works while mode is explicitly off if the roster stays complete).",
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	var out db.BoardUnresolved
	err := withBoardReadOnlyStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		reconciler, err := store.AuthenticateBoardReconciler(ctx, *project)
		if err != nil {
			return err
		}
		out, err = store.UnresolvedBoard(ctx, reconciler, db.BoardRef{
			Project: *project,
			Attempt: *attempt,
			Epoch:   *epoch,
		}, now)
		return err
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	if out.Items == nil {
		out.Items = []db.BoardChange{}
	}
	if *jsonOutput {
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "board unresolved: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "retired board %s attempt=%s epoch=%d state=%s remaining=%d\n",
		boardSafeToken(out.Ref.Project), boardSafeToken(out.Ref.Attempt), out.Ref.Epoch, boardSafeToken(out.State), out.Remaining)
	if len(out.Items) == 0 {
		fmt.Fprintln(stdout, "items: none")
		return 0
	}
	for _, item := range out.Items {
		fmt.Fprintf(stdout, "  %s\n", formatBoardChangeLine(item, true))
	}
	return 0
}

type boardReconcileOutput struct {
	Ref       db.BoardRef        `json:"ref"`
	Remaining int                `json:"remaining"`
	Fallbacks []db.BoardFallback `json:"fallbacks"`
}

func runBoardReconcile(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board reconcile", flag.ContinueOnError)
	project := fs.String("project", "", "canonical owner/repo project")
	attempt := fs.String("attempt", "", "opaque release attempt ID")
	epoch := fs.Int64("epoch", 0, "retired board epoch")
	var fallbacks boardFallbackFlag
	fs.Var(&fallbacks, "fallback", "`event_id=source_kind:source_id` direct fallback record (repeatable)")
	opID := fs.String("op", "", "stable caller operation ID for idempotent retries")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")

	code, ok := parseBoardFlags(
		fs,
		"gitmoot board reconcile --project owner/repo --attempt id --epoch n --fallback b1-1=directive:1 [flags]",
		"Link unresolved items of a retired generation to direct fallback records (release owner only; works while mode is explicitly off if the roster stays complete).",
		args, stdout, stderr,
	)
	if !ok {
		return code
	}

	now := boardNow()
	if *epoch <= 0 {
		return reportBoardError(stdout, stderr, *jsonOutput, fmt.Errorf("%w: --epoch must be positive", db.ErrBoardInvalid))
	}
	op, err := resolveBoardOpID(*opID)
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	ref := db.BoardRef{Project: *project, Attempt: *attempt, Epoch: *epoch}
	var reconciled db.BoardReconciled
	err = withBoardWriteStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		reconciler, err := store.AuthenticateBoardReconciler(ctx, *project)
		if err != nil {
			return err
		}
		reconciled, err = store.ReconcileBoard(ctx, reconciler, db.BoardReconcile{
			OperationID: op,
			Ref:         ref,
			Fallbacks:   fallbacks.fallbacks,
		}, now)
		return err
	})
	if err != nil {
		return reportBoardError(stdout, stderr, *jsonOutput, err)
	}
	out := boardReconcileOutput{
		Ref:       reconciled.Ref,
		Remaining: reconciled.Remaining,
		Fallbacks: fallbacks.fallbacks,
	}
	if *jsonOutput {
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "board reconcile: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "reconciled board %s attempt=%s epoch=%d linked=%d remaining=%d\n",
		boardSafeToken(out.Ref.Project), boardSafeToken(out.Ref.Attempt), out.Ref.Epoch, len(out.Fallbacks), out.Remaining)
	return 0
}

func formatBoardChangeLine(c db.BoardChange, includeRevision bool) string {
	parts := []string{
		boardSafeToken(c.EventID),
		"kind=" + boardSafeToken(c.Kind),
		"basis=" + boardSafeToken(c.Basis),
		"scope=" + formatBoardTokenList(c.Scope),
	}
	if includeRevision && c.Revision != "" {
		parts = append(parts, "revision="+boardSafeToken(c.Revision))
	}
	if c.Actor != "" {
		parts = append(parts, "actor="+boardSafeToken(c.Actor))
	}
	if c.Responsible != "" {
		parts = append(parts, "owner="+boardSafeToken(c.Responsible))
	}
	if c.Recipient != "" {
		parts = append(parts, "recipient="+boardSafeToken(c.Recipient))
	}
	if c.Unblocker != "" {
		parts = append(parts, "unblocker="+boardSafeToken(c.Unblocker))
	}
	if c.NextAction != "" {
		parts = append(parts, "next_action="+boardSafeToken(c.NextAction))
	}
	if c.Kind == db.BoardKindClaim || c.ClaimID != "" {
		if c.ClaimID != "" {
			parts = append(parts, "claim="+boardSafeToken(c.ClaimID))
		}
		if c.ClaimAction != "" {
			parts = append(parts, "action="+boardSafeToken(c.ClaimAction))
		}
		if c.ClaimMode != "" {
			parts = append(parts, "mode="+boardSafeToken(c.ClaimMode))
		}
		if c.Kind == db.BoardKindClaim {
			holder := "unowned"
			if c.Holder != "" {
				holder = boardSafeToken(c.Holder)
			}
			parts = append(parts, "holder="+holder)
		}
		if c.ClaimFrom != "" {
			parts = append(parts, "from="+boardSafeToken(c.ClaimFrom))
		}
		if c.Successor != "" {
			parts = append(parts, "successor="+boardSafeToken(c.Successor))
		}
	}
	if c.SourceKind != "" || c.SourceID != "" {
		src := boardSafeToken(c.SourceKind) + ":" + boardSafeToken(c.SourceID)
		if c.SourceVersion > 0 {
			src += fmt.Sprintf("@v%d", c.SourceVersion)
		}
		parts = append(parts, "source="+src)
	}
	if c.Outcome != "" {
		parts = append(parts, "outcome="+boardSafeToken(c.Outcome))
	}
	if c.Subject != "" {
		parts = append(parts, "subject="+boardSafeToken(c.Subject))
	}
	if len(c.DependsOn) > 0 {
		parts = append(parts, "depends_on="+formatBoardTokenList(c.DependsOn))
	}
	if c.Replaces != "" {
		parts = append(parts, "replaces="+boardSafeToken(c.Replaces))
	}
	if original := c.RestoredEventID(); original != "" {
		parts = append(parts, "restored_from="+original)
	}
	if !c.OccurredAt.IsZero() {
		parts = append(parts, "occurred="+formatBoardTime(c.OccurredAt))
	}
	if !c.ObservedAt.IsZero() {
		parts = append(parts, "observed="+formatBoardTime(c.ObservedAt))
	}
	if !c.ExpiresAt.IsZero() {
		parts = append(parts, "expires="+formatBoardTime(c.ExpiresAt))
	}
	if c.RetiredBy > 0 {
		parts = append(parts, fmt.Sprintf("retired_by=%d", c.RetiredBy))
	}
	if len(c.Receipts) > 0 {
		rs := make([]string, len(c.Receipts))
		for i, r := range c.Receipts {
			rs[i] = boardSafeToken(r.Role) + ":" + boardSafeToken(r.Stage)
		}
		parts = append(parts, "receipts="+strings.Join(rs, ","))
	}
	if c.FallbackKind != "" || c.FallbackID != "" {
		parts = append(parts, "fallback="+boardSafeToken(c.FallbackKind)+":"+boardSafeToken(c.FallbackID))
	}
	return strings.Join(parts, " ")
}

func formatBoardTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func formatBoardTokenList(items []string) string {
	if len(items) == 0 {
		return "-"
	}
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = boardSafeToken(item)
	}
	return strings.Join(out, ",")
}

func formatBoardMembers(members []db.BoardMemberInput) string {
	if len(members) == 0 {
		return "-"
	}
	out := make([]string, len(members))
	for i, m := range members {
		out[i] = fmt.Sprintf("%s(%s)", boardSafeToken(m.Role), formatBoardTokenList(m.Scopes))
	}
	return strings.Join(out, " ")
}

// boardSafeToken renders an identifier for human output without allowing
// whitespace, quotes, control characters or terminal escapes to forge output.
func boardSafeToken(s string) string {
	if s == "" {
		return "-"
	}
	for _, r := range s {
		if r < 0x21 || r > 0x7e || r == '"' || r == '\\' {
			return strconv.QuoteToASCII(s)
		}
	}
	return s
}

// boardSafeText renders human-readable diagnostics on one safe line.
func boardSafeText(s string) string {
	if s == "" {
		return "-"
	}
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return strconv.QuoteToASCII(s)
		}
	}
	return s
}
