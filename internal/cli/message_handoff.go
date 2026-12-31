package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func printMessageHandoffUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, `  gitmoot message handoff send ROLE "TEXT" [--campaign LABEL] [--role ROLE] [--json] [--home DIR]`)
	fmt.Fprintln(w, `  gitmoot message handoff accept ID [--role ROLE] [--json] [--home DIR]`)
	fmt.Fprintln(w, `  gitmoot message handoff refused ID "REASON" [--role ROLE] [--json] [--home DIR]`)
	fmt.Fprintln(w, `  gitmoot message handoff done ID [--role ROLE] [--json] [--home DIR]`)
	fmt.Fprintln(w, `  gitmoot message handoff cancel ID [--role ROLE] [--json] [--home DIR]`)
	fmt.Fprintln(w, `  gitmoot message handoff update ID "TEXT" [--until RFC3339] [--role ROLE] [--json] [--home DIR]`)
	fmt.Fprintln(w, `  gitmoot message handoff wait ID "TEXT" --until RFC3339 [--role ROLE] [--json] [--home DIR]`)
	fmt.Fprintln(w, `  gitmoot message handoff blocked ID "TEXT" [--until RFC3339] [--role ROLE] [--json] [--home DIR]`)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Handoffs record explicit tracked peer handoffs and status updates.")
	fmt.Fprintln(w, "Ordinary `message send` and `message reply` remain untracked conversation.")
	fmt.Fprintln(w, "`done` and `cancel` apply to peer handoffs only. `accept` takes ownership. Other responses")
	fmt.Fprintln(w, "apply to both. `blocked` or `refused` is not acceptance. `wait` requires `--until RFC3339`.")
	fmt.Fprintln(w, "Only the recipient may accept, update, wait, block or complete; only the sender may cancel.")
	fmt.Fprintln(w, "Flags follow positional arguments. -h, -help or --help anywhere prints usage and saves nothing.")
	fmt.Fprintln(w, "Text that is a single flag-like word, such as --help or -x, is refused.")
	fmt.Fprintln(w, "Recipient responses (`accept`, `refused`, `done`, `update`, `wait`, `blocked`) route through the hub on a client home; `send` and `cancel` run on the local home only.")
}

func runMessageHandoff(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || helpRequested(args[:1]) {
		printMessageHandoffUsage(stdout)
		return 0
	}
	action := args[0]
	positional := 0
	hasText := false
	hasUntil := false
	switch action {
	case "send":
		positional = 2
		hasText = true
	case "accept", "done", "cancel":
		positional = 1
	case "refused":
		positional = 2
		hasText = true
	case "update", "wait", "blocked":
		positional = 2
		hasText = true
		hasUntil = true
	default:
		fmt.Fprintf(stderr, "unknown message handoff command %q\n", action)
		printMessageHandoffUsage(stderr)
		return 2
	}
	if helpRequested(args[1:]) {
		printMessageHandoffUsage(stdout)
		return 0
	}
	if len(args) < positional+1 {
		printMessageHandoffUsage(stderr)
		return 2
	}
	if hasText && refuseFlagLikeText("message handoff "+action, args[2], stderr) {
		return 2
	}
	fs := flag.NewFlagSet("message handoff "+action, flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory")
	roleFlag := fs.String("role", "", "operator attribution override")
	jsonOutput := fs.Bool("json", false, "JSON output")
	workflowID := ""
	untilFlag := ""
	if action == "send" {
		fs.StringVar(&workflowID, "campaign", "", "optional registered campaign")
	}
	if hasUntil {
		fs.StringVar(&untilFlag, "until", "", "RFC3339 timestamp for wait or status update")
	}
	if err := fs.Parse(args[positional+1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "unexpected message handoff argument")
		return 2
	}
	var id int64
	if action != "send" {
		var err error
		id, err = strconv.ParseInt(args[1], 10, 64)
		if err != nil || id <= 0 {
			fmt.Fprintln(stderr, "invalid message ID")
			return 2
		}
	}
	text := ""
	if hasText {
		text = args[2]
		if strings.TrimSpace(text) == "" {
			fmt.Fprintf(stderr, "message handoff %s requires non-empty text\n", action)
			return 2
		}
	}
	if workflowID != "" {
		if err := workflow.ValidateWorkflowID(workflowID); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	var until time.Time
	if hasUntil {
		var err error
		until, err = parseHandoffUntil(action, untilFlag)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	if isRemoteHandoffResponseAction(action) {
		if handled, code := runMessageHandoffViaHub(*home, *roleFlag, action, id, text, until, *jsonOutput, stdout, stderr); handled {
			return code
		}
	}
	// Reject hub client homes before withStoreAndPaths runs config.Initialize,
	// so no local directories or database files are created on a hub client.
	paths, err := pathsFromFlag(*home)
	if err != nil {
		fmt.Fprintf(stderr, "message handoff %s: %v\n", action, err)
		return 1
	}
	if err := ensureLocalOrgHome(paths); err != nil {
		fmt.Fprintf(stderr, "message handoff %s: %v\n", action, err)
		return 1
	}
	err = withStoreAndPaths(*home, func(paths config.Paths, store *db.Store) error {
		cfg, err := config.LoadOrg(paths)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), orgSeatExternalTimeout)
		defer cancel()
		role, err := messageActingRole(ctx, cfg, *roleFlag)
		if err != nil {
			return err
		}
		var message db.Message
		if action == "send" {
			recipient := strings.ToLower(strings.TrimSpace(args[1]))
			if _, ok := cfg.Role(recipient); !ok {
				return fmt.Errorf("unknown recipient role %q", recipient)
			}
			if recipient == role {
				return errors.New("handoff requires a distinct recipient")
			}
			message, err = store.CreateHandoff(ctx, db.Message{
				Sender:     role,
				Recipient:  recipient,
				Body:       text,
				WorkflowID: workflowID,
			})
		} else {
			message, err = store.UpdateHandoff(ctx, id, role, action, text, until)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("message not found or not visible to this role")
		}
		if err != nil {
			return err
		}
		return printMessageHandoffResult(stdout, action, message, *jsonOutput)
	})
	if err != nil {
		fmt.Fprintf(stderr, "message handoff %s: %v\n", action, err)
		return 1
	}
	maybeRegisterAgyForHome(*home)
	return 0
}

func printMessageHandoffResult(stdout io.Writer, action string, message db.Message, jsonOutput bool) error {
	if jsonOutput {
		return writeJSON(stdout, newMessageJSON(message))
	}
	lifecycle := message.Lifecycle
	if action == "send" {
		if lifecycle == "" {
			lifecycle = "pending"
		}
		fmt.Fprintf(stdout, "saved handoff %d from %s to %s; notification=%s; lifecycle=%s\n",
			message.ID, message.Sender, message.Recipient, messageNotification(message), lifecycle)
		return nil
	}
	if lifecycle == "" {
		lifecycle = action
	}
	fmt.Fprintf(stdout, "saved handoff %s %d (thread %d) from %s to %s; notification=%s; lifecycle=%s\n",
		action, message.ID, message.ThreadID, message.Sender, message.Recipient, messageNotification(message), lifecycle)
	return nil
}

func isRemoteHandoffResponseAction(action string) bool {
	switch action {
	case "accept", "refused", "done", "update", "wait", "blocked":
		return true
	default:
		return false
	}
}

func parseHandoffUntil(action, rawUntil string) (time.Time, error) {
	rawUntil = strings.TrimSpace(rawUntil)
	if action == "wait" && rawUntil == "" {
		return time.Time{}, errors.New("message handoff wait requires --until RFC3339")
	}
	if rawUntil == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339, rawUntil)
	if err != nil {
		return time.Time{}, fmt.Errorf("message handoff %s: invalid --until %q (expected RFC3339)", action, rawUntil)
	}
	return parsed.UTC(), nil
}
