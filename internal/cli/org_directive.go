package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

var orgDirectiveStdin io.Reader = os.Stdin

func runOrgDirective(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || helpRequested(args[:1]) {
		printOrgDirectiveUsage(stdout)
		return 0
	}
	switch args[0] {
	case "send":
		return runOrgDirectiveSend(args[1:], stdout, stderr)
	case "ack":
		return runOrgDirectiveReceipt("ack", args[1:], stdout, stderr)
	case "cancel":
		return runOrgDirectiveReceipt("cancel", args[1:], stdout, stderr)
	case "done":
		return runOrgDirectiveReceipt("done", args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown message directive command %q\n", args[0])
		printOrgDirectiveUsage(stderr)
		return 2
	}
}

func printOrgDirectiveUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  gitmoot message directive send --to ROLE [--campaign LABEL] [--role ROLE] [--done-ttl DURATION] [--replaces ID]... [--json] [--home DIR] (--stdin | -F FILE | TEXT)")
	fmt.Fprintln(w, "  gitmoot message directive ack ID [--role ROLE] [--json] [--home DIR]")
	fmt.Fprintln(w, "  gitmoot message directive cancel ID [--role ROLE] [--json] [--home DIR]")
	fmt.Fprintln(w, "  gitmoot message directive done ID [--role ROLE] [--json] [--home DIR]")
	fmt.Fprintln(w, "Ack records receipt only. The target accepts ownership with gitmoot message handoff accept ID.")
	fmt.Fprintln(w, "`done` records COMPLETION and ends the obligation, including its TTL nudges;")
	fmt.Fprintln(w, "it is restricted to the TARGET SUBTREE -- the addressed role or one below it.")
	fmt.Fprintln(w, "Ancestors cannot complete (a sender is always an ancestor, so that would be")
	fmt.Fprintln(w, "self-certification); they may cancel instead. Only the sender may cancel.")
	fmt.Fprintln(w, "If a new directive takes over the work of an earlier one, send it with --replaces ID:")
	fmt.Fprintln(w, "that cancels the earlier one, which would otherwise be nudged until it is exhausted.")
	fmt.Fprintln(w, "-h, -help or --help prints this usage and saves nothing. A TEXT body that is a")
	fmt.Fprintln(w, "single flag-like word, such as -x, is refused; put -- before it to send it anyway.")
}

func runOrgDirectiveSend(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("message directive send", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	toFlag := fs.String("to", "", "descendant organization role receiving the directive")
	workflowID := fs.String("campaign", "", "campaign label for the directive note")
	roleFlag := fs.String("role", "", "acting issuer role")
	doneTTLFlag := fs.String("done-ttl", "", "per-directive completion nudge TTL duration (e.g. 0s to disable, 2h to override)")
	var replacesFlag repeatedFlag
	fs.Var(&replacesFlag, "replaces", "id of an earlier directive of yours that this one takes over, repeatable")
	jsonOutput := fs.Bool("json", false, "JSON output")
	stdin := fs.Bool("stdin", false, "read directive body from stdin")
	file := fs.String("F", "", "read directive body from file")
	if helpRequested(args) {
		printOrgDirectiveUsage(stdout)
		return 0
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	// A lone flag-like body is refused unless "--" marks it as explicit text.
	rest := fs.Args()
	explicit := len(rest) == 1 && len(args) >= 2 && args[len(args)-2] == "--"
	if len(rest) == 1 && !explicit && refuseFlagLikeText("message directive send", rest[0], stderr) {
		return 2
	}
	body, err := readOrgDirectiveBody(fs.Args(), *stdin, *file)
	if err != nil {
		fmt.Fprintf(stderr, "message directive send: %v\n", err)
		return 2
	}
	paths, err := pathsFromFlag(*home)
	if err != nil {
		fmt.Fprintf(stderr, "message directive send: resolve paths: %v\n", err)
		return 1
	}
	cfg, err := config.LoadOrg(paths)
	if err != nil {
		fmt.Fprintf(stderr, "message directive send: %v\n", err)
		return 1
	}
	from, err := messageActingRole(context.Background(), cfg, *roleFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	to := strings.ToLower(strings.TrimSpace(*toFlag))
	if _, ok := cfg.Role(to); !ok {
		fmt.Fprintf(stderr, "message directive send: unknown target org role %q\n", to)
		return 2
	}
	if from == to || !slicesContains(cfg.Ancestors(to), from) {
		fmt.Fprintf(stderr, "message directive send: role %q is not an ancestor of target %q; peer and upward directives are refused\n", from, to)
		return 2
	}
	label := strings.TrimSpace(*workflowID)
	if err := workflow.ValidateWorkflowID(label); label != "" && err != nil {
		fmt.Fprintf(stderr, "message directive send: %v\n", err)
		return 2
	}
	noteBody := workflow.FormatOrgDirectiveNote(from, to, label, body)
	if noteBody == "" || len(noteBody) > workflowNoteBodyMax {
		fmt.Fprintf(stderr, "message directive send: body must produce a note of at most %d bytes\n", workflowNoteBodyMax)
		return 2
	}
	doneTTLSet := false
	var doneTTLSeconds int64
	if raw := strings.TrimSpace(*doneTTLFlag); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			fmt.Fprintf(stderr, "message directive send: invalid --done-ttl %q: %v\n", raw, err)
			return 2
		}
		if parsed < 0 {
			fmt.Fprintln(stderr, "message directive send: --done-ttl must not be negative")
			return 2
		}
		if parsed > 0 && parsed < time.Second {
			fmt.Fprintln(stderr, "message directive send: --done-ttl must be 0 or at least 1s")
			return 2
		}
		doneTTLSet = true
		doneTTLSeconds = int64(parsed / time.Second)
	}
	var replaces []int64
	for _, raw := range replacesFlag {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			fmt.Fprintf(stderr, "message directive send: invalid --replaces id %q\n", raw)
			return 2
		}
		if !slices.Contains(replaces, id) {
			replaces = append(replaces, id)
		}
	}
	var note db.WorkflowNote
	var settled, stillOpen []int64
	if err := withStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		for _, id := range replaces {
			if err := checkDirectiveReplaceable(ctx, store, id, from); err != nil {
				return err
			}
		}
		var err error
		note, settled, err = store.InsertReplacingOrgDirective(ctx, db.WorkflowNote{
			WorkflowID: label, Author: from, Body: noteBody,
			AddressedTarget: to, AddressedWakeKind: db.WakeOutboxKindDirective,
			DirectiveDoneTTLSeconds: doneTTLSeconds, DirectiveDoneTTLSet: doneTTLSet,
		}, replaces, func(replaced, by int64) string {
			return workflow.FormatOrgDirectiveReplacedNote(replaced, from, by)
		})
		if err != nil {
			return err
		}
		// The directive is saved: a failed hint must not look like a failed send.
		stillOpen, err = openDirectivesBetween(ctx, store, from, to, note.ID)
		if err != nil {
			fmt.Fprintf(stderr, "message directive send: directive %d is saved; list earlier open directives: %v\n", note.ID, err)
		}
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "message directive send: %v\n", err)
		return 1
	}
	for _, id := range settled {
		fmt.Fprintf(stderr, "directive %d was already done or cancelled; nothing changed on it\n", id)
	}
	if len(stillOpen) > 0 {
		fmt.Fprintf(stderr, "still open from %s to %s: %s. If directive %d takes over one of them, run: gitmoot message directive cancel ID\n",
			from, to, strings.Trim(fmt.Sprint(stillOpen), "[]"), note.ID)
	}
	if *jsonOutput {
		return writeMessageResult(*home, note.ID, from, stdout, stderr)
	}
	fmt.Fprintf(stdout, "directive message %d queued from %s to %s\n", note.ID, from, to)
	return 0
}

// checkDirectiveReplaceable refuses an id that is no directive or that by may
// not cancel.
func checkDirectiveReplaceable(ctx context.Context, store *db.Store, id int64, by string) error {
	note, err := store.GetWorkflowNote(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("--replaces %d: directive not found", id)
	}
	if err != nil {
		return err
	}
	from, _, _, _, ok := workflow.ParseOrgDirectiveNote(note.Body)
	if !ok {
		return fmt.Errorf("--replaces %d: not a directive", id)
	}
	if err := checkDirectiveCancel(id, from, by); err != nil {
		return fmt.Errorf("--replaces %d: %w", id, err)
	}
	return nil
}

// checkDirectiveCancel is the rule of `cancel` and `--replaces`: only the
// sender of a directive may end it.
func checkDirectiveCancel(id int64, from, by string) error {
	if by != from {
		return fmt.Errorf("role %q cannot cancel directive %d sent by %q", by, id, from)
	}
	return nil
}

// openDirectivesBetween lists the directives from one role to another that are
// still being nudged, without the one just sent.
func openDirectivesBetween(ctx context.Context, store *db.Store, from, to string, sent int64) ([]int64, error) {
	// The list is oldest first and covers all roles, so a fixed window would
	// hide a newer directive behind older ones.
	count, err := store.CountOpenOrgDirectiveObligations(ctx)
	if err != nil {
		return nil, err
	}
	open, err := store.ListOpenOrgDirectiveObligations(ctx, count)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, item := range open {
		issuer, target, _, _, ok := workflow.ParseOrgDirectiveNote(item.Body)
		if ok && item.ID != sent && issuer == from && target == to && item.ExhaustedAt == "" {
			ids = append(ids, item.ID)
		}
	}
	return ids, nil
}

func readOrgDirectiveBody(args []string, stdin bool, file string) (string, error) {
	sources := 0
	if stdin {
		sources++
	}
	if strings.TrimSpace(file) != "" {
		sources++
	}
	if len(args) != 0 {
		sources++
	}
	if sources != 1 || len(args) > 1 {
		return "", errors.New("choose exactly one body source: --stdin, -F FILE, or one TEXT argument")
	}
	var raw []byte
	var err error
	switch {
	case stdin:
		raw, err = io.ReadAll(io.LimitReader(orgDirectiveStdin, workflowNoteBodyMax+1))
	case file != "":
		raw, err = os.ReadFile(file)
	default:
		raw = []byte(args[0])
	}
	if err != nil {
		return "", err
	}
	if len(raw) > workflowNoteBodyMax || strings.TrimSpace(string(raw)) == "" {
		return "", fmt.Errorf("body must be non-empty and at most %d bytes", workflowNoteBodyMax)
	}
	return string(raw), nil
}

func runOrgDirectiveReceipt(kind string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("message directive "+kind, flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	byFlag := fs.String("role", "", "organization role recording the "+kind)
	jsonOutput := fs.Bool("json", false, "JSON output")
	if helpRequested(args) {
		printOrgDirectiveUsage(stdout)
		return 0
	}
	idText, flagArgs, ok := orgDirectiveReceiptIDAndFlags(args)
	if !ok {
		fmt.Fprintf(stderr, "message directive %s requires exactly one directive id\n", kind)
		return 2
	}
	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	directiveID, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || directiveID <= 0 {
		fmt.Fprintf(stderr, "message directive %s: invalid directive id %q\n", kind, idText)
		return 2
	}
	paths, err := pathsFromFlag(*home)
	if err != nil {
		fmt.Fprintf(stderr, "message directive %s: resolve paths: %v\n", kind, err)
		return 1
	}
	cfg, err := config.LoadOrg(paths)
	if err != nil {
		fmt.Fprintf(stderr, "message directive %s: %v\n", kind, err)
		return 1
	}
	by, err := messageActingRole(context.Background(), cfg, *byFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var workflowID string
	var issuer string
	var recipient string
	var inserted bool
	var standingKind string
	var standingNoteID int64
	var standingRecipientAck bool
	if err := withStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		target, err := store.GetWorkflowNote(ctx, directiveID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("directive %d not found", directiveID)
		}
		if err != nil {
			return err
		}
		from, to, _, _, ok := workflow.ParseOrgDirectiveNote(target.Body)
		if !ok {
			return fmt.Errorf("note %d is not an message directive", directiveID)
		}
		issuer = from
		recipient = to
		if _, ok := cfg.Role(by); !ok {
			return fmt.Errorf("unknown org role %q", by)
		}
		var body string
		switch kind {
		case "ack":
			// Receipt: the addressed target or one of its ancestors. Unchanged, and
			// the wording is preserved byte-for-byte as an established contract.
			if by != to && !slicesContains(cfg.Ancestors(to), by) {
				return fmt.Errorf("role %q cannot acknowledge directive %d addressed to %q; only the target or an ancestor may acknowledge", by, directiveID, to)
			}
			body = workflow.FormatOrgDirectiveAckNote(directiveID, by)
		case "done":
			// #1352: COMPLETION AUTHORITY IS THE TARGET SUBTREE — the addressed role
			// or someone BELOW it, who plausibly did the work.
			//
			// Ancestors are excluded deliberately, and this is the whole point. In a
			// tree, `send` requires the sender to be an ancestor of the target, so
			// permitting ancestors IS permitting the sender under another name: a
			// role could issue a directive and then certify its own work as done.
			// That is the self-approved merge this campaign exists to stop.
			// Ancestors are not left without recourse — they hold `cancel`, and the
			// two verbs mean different things: completion asserts the work HAPPENED,
			// cancellation asserts it is no longer NEEDED.
			if by != to && !slicesContains(cfg.Ancestors(by), to) {
				return fmt.Errorf("role %q cannot record done for directive %d addressed to %q; completion is restricted to the target or a role below it — an ancestor may cancel instead", by, directiveID, to)
			}
			body = workflow.FormatOrgDirectiveDoneNote(directiveID, by)
		default:
			if err := checkDirectiveCancel(directiveID, from, by); err != nil {
				return err
			}
			body = workflow.FormatOrgDirectiveCancelNote(directiveID, by)
		}
		if body == "" {
			return errors.New("could not format directive receipt")
		}
		inserted, err = store.InsertOrgDirectiveReceipt(ctx, db.WorkflowNote{
			WorkflowID: target.WorkflowID, Author: by, Body: body, Repo: target.Repo,
		}, directiveID, kind)
		workflowID = target.WorkflowID
		if err != nil {
			return err
		}
		if !inserted {
			// The own kind first: repeating a receipt is not an error, even
			// when a later one of another kind stands beside it. For ack,
			// check for an explicit recipient receipt first; for recipient
			// ack, do not fall back to a generic ancestor/supervisor ack so a
			// cancelled directive is reported as cancelled rather than masked
			// by an ancestor receipt (#3516).
			if kind == "ack" {
				id, err := store.FindOrgDirectiveRecipientAck(ctx, target.WorkflowID, directiveID)
				if err == nil {
					standingKind = "ack"
					standingNoteID = id
					standingRecipientAck = true
					return nil
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("find the receipt that stands: %w", err)
				}
			}
			var lookupKinds []string
			switch {
			case kind == "ack" && by == to:
				lookupKinds = []string{"done", "cancel"}
			case kind == "ack":
				lookupKinds = []string{"ack", "done", "cancel"}
			default:
				lookupKinds = []string{kind, "done", "cancel"}
			}
			standingKind, standingNoteID, err = store.FindOrgDirectiveReceipt(ctx, target.WorkflowID, directiveID, lookupKinds)
			if err != nil {
				return fmt.Errorf("find the receipt that stands: %w", err)
			}
		}
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "message directive %s: %v\n", kind, err)
		return 1
	}
	// A done directive needs no ack anymore, so a late ack is not an error.
	lateAck := kind == "ack" && standingKind == "done"
	alreadyRecorded := standingKind == kind
	if !inserted && !alreadyRecorded && !lateAck {
		fmt.Fprintf(stderr, "message directive %s: directive %d already has a %s receipt (entry %d); no %s receipt recorded\n", kind, directiveID, standingKind, standingNoteID, kind)
		return 1
	}
	if *jsonOutput {
		return writeMessageResult(*home, directiveID, issuer, stdout, stderr)
	}
	if !inserted {
		switch {
		case kind == "ack" && standingRecipientAck:
			fmt.Fprintf(stdout, "directive %d already has a recipient ack receipt (entry %d); no new ack receipt recorded\n", directiveID, standingNoteID)
		case kind == "ack" && standingKind == "ack":
			fmt.Fprintf(stdout, "directive %d already has a supervisor ack receipt (entry %d); no new ack receipt recorded\n", directiveID, standingNoteID)
		default:
			fmt.Fprintf(stdout, "directive %d already has a %s receipt (entry %d); no new %s receipt recorded\n", directiveID, standingKind, standingNoteID, kind)
		}
		return 0
	}
	if kind == "ack" {
		if by == recipient {
			fmt.Fprintf(stdout, "acked directive %d in campaign %s (receipt only; use gitmoot message handoff accept %d to take ownership)\n", directiveID, workflowID, directiveID)
		} else {
			fmt.Fprintf(stdout, "acked directive %d in campaign %s (supervisor receipt only; awaiting acceptance from %s)\n", directiveID, workflowID, recipient)
		}
		return 0
	}
	fmt.Fprintf(stdout, "%s directive %d in campaign %s\n", orgDirectiveReceiptPastTense(kind), directiveID, workflowID)
	return 0
}

// orgDirectiveReceiptPastTense renders the confirmation verb. The previous
// "%sed" formatting would have produced "doneed" for the #1352 completion verb;
// the ack/cancel wording is preserved byte-for-byte.
func orgDirectiveReceiptPastTense(kind string) string {
	switch kind {
	case "done":
		return "completed"
	default:
		return kind + "ed"
	}
}

func orgDirectiveReceiptIDAndFlags(args []string) (string, []string, bool) {
	needsValue := map[string]bool{"--home": true, "--role": true}
	idIndex := -1
	for i := 0; i < len(args); i++ {
		if needsValue[args[i]] {
			i++
			if i >= len(args) {
				return "", nil, false
			}
			continue
		}
		if args[i] == "--json" || strings.HasPrefix(args[i], "--json=") || strings.HasPrefix(args[i], "--home=") || strings.HasPrefix(args[i], "--role=") {
			continue
		}
		if strings.HasPrefix(args[i], "-") || idIndex >= 0 {
			return "", nil, false
		}
		idIndex = i
	}
	if idIndex < 0 {
		return "", nil, false
	}
	return args[idIndex], append(append([]string{}, args[:idIndex]...), args[idIndex+1:]...), true
}

func slicesContains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func writeMessageResult(home string, id int64, role string, stdout, stderr io.Writer) int {
	err := withStore(home, func(store *db.Store) error {
		message, err := store.GetMessage(context.Background(), id, role)
		if err != nil {
			return err
		}
		return writeJSON(stdout, newMessageJSON(message))
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
