package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// messageUsage lists each message subcommand's usage line in display order, so
// the full usage and a single subcommand's usage never drift apart.
var messageUsage = []struct{ action, line string }{
	{"send", `gitmoot message send ROLE|ADDRESS "TEXT" [--urgent|--fyi] [--campaign LABEL] [--role ROLE] [--json] [--home DIR]`},
	{"inbox", `gitmoot message inbox [--before ID] [--limit 20] [--role ROLE] [--json] [--home DIR]`},
	{"show", `gitmoot message show ID [--thread] [--before ID] [--limit 20] [--role ROLE] [--json] [--home DIR]`},
	{"reply", `gitmoot message reply ID "TEXT" [--urgent|--fyi] [--role ROLE] [--json] [--home DIR]`},
	{"peers", `gitmoot message peers [--role ROLE] [--json] [--home DIR]`},
	{"escalate", `gitmoot message escalate [--campaign LABEL] [--to ROLE] [--repo OWNER/REPO] [--role ROLE] [--json] [--home DIR] "QUESTION"`},
	{"resolve", `gitmoot message resolve ID [--answer TEXT | --note ID] [--role ROLE] [--json] [--home DIR]`},
	{"pending", `gitmoot message pending --claim --hook UserPromptSubmit|PostToolUse|Stop --runtime claude|codex`},
	{"directive", `gitmoot message directive send|ack|done|cancel --help`},
	{"handoff", `gitmoot message handoff send|accept|refused|done|cancel|update|wait|blocked --help`},
}

const messageUsageNotes = `Messages are durable ordinary conversation between registered fleet roles and local agent mailboxes.
No campaign, run, subscription or acknowledgment is required. Flags follow positional arguments.
-h, -help or --help anywhere prints usage and saves nothing.
Message text that is a single flag-like word, such as --help or -x, is refused.
Sender defaults to GITMOOT_ORG_ROLE, then the current registered Herdr pane.
--role is an operator attribution override, not an authentication credential.
In the pane of an agent with a mailbox, the sender is always that mailbox: --role and GITMOOT_ORG_ROLE
are refused there. A mailbox can send, reply, show, and list its inbox and peers, and nothing else.
"message peers" lists who you can write to. Mail to a closed or sleeping agent waits until it is back.
Mail to or from a mailbox has no --campaign, and --fyi does not delay mail to a mailbox.
Saved mail, notification submission, reading and task completion are separate facts.
A coordinator's routine mail waits up to [org] wake_coalesce_window (default 10m) and arrives
as one wake; --urgent wakes the recipient at once. Mail from the recipient's parent chain never waits.
--fyi marks mail that needs no answer, such as status or thanks: it is in the inbox at once but starts
no turn. The recipient gets it with its next turn, after [org] fyi_max_wait (default 2h) at the latest.
Escalations track decisions; directives retain issuer and recipient authority checks.`

func printMessageUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	for _, usage := range messageUsage {
		fmt.Fprintln(w, "  "+usage.line)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, messageUsageNotes)
}

// printMessageActionUsage prints one subcommand's usage line plus the shared
// message notes.
func printMessageActionUsage(w io.Writer, action string) {
	fmt.Fprintln(w, "Usage:")
	for _, usage := range messageUsage {
		if usage.action == action {
			fmt.Fprintln(w, "  "+usage.line)
		}
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, messageUsageNotes)
}

func messageActingRole(ctx context.Context, cfg config.OrgConfig, explicit string) (string, error) {
	role := strings.ToLower(strings.TrimSpace(explicit))
	if role == "" {
		role = strings.ToLower(strings.TrimSpace(os.Getenv("GITMOOT_ORG_ROLE")))
	}
	if role == "" {
		paneRole, err := callerPaneOrgRole(ctx, cfg)
		if err != nil {
			return "", fmt.Errorf("cannot resolve current sender: %w", err)
		}
		role = paneRole
	}
	if role == "" {
		return "", errors.New("sender role unavailable; set GITMOOT_ORG_ROLE or use --role")
	}
	if _, ok := cfg.Role(role); !ok {
		return "", fmt.Errorf("unknown role %q", role)
	}
	return role, nil
}

// callerPaneOrgRole returns the org role registered for the calling Herdr pane
// (HERDR_PANE_ID), or "" when the process is not in a pane or the pane is not
// a registered seat. A pane bound to more than one role is an error rather than
// a choice. Dispatch and messaging share this so a seat that runs work from its
// own pane is attributed without having to remember --org-role (#2363).
// errPaneMapsToMultipleRoles is returned when the calling pane is bound to more
// than one org role.
var errPaneMapsToMultipleRoles = errors.New("current pane maps to multiple roles; use --role")

func callerPaneOrgRole(ctx context.Context, cfg config.OrgConfig) (string, error) {
	pane := strings.TrimSpace(os.Getenv("HERDR_PANE_ID"))
	if pane == "" {
		return "", nil
	}
	snapshot, err := orgProviderSnapshot(ctx, cfg)
	if err != nil {
		return "", err
	}
	role := ""
	for name, binding := range snapshot.PaneBindings {
		if binding.PaneID == pane {
			if role != "" {
				return "", errPaneMapsToMultipleRoles
			}
			role = name
		}
	}
	return role, nil
}

// resolveDispatchOrgRole fills an empty requester role for an operator
// dispatch: explicit flag, then GITMOOT_ORG_ROLE, then the calling pane's
// registered seat. It runs before any routing choice that depends on the role.
// It only fills; an unresolved role stays empty so the org gate refuses it with
// one consistent message. A pane lookup failure is not fatal here for the same
// reason, but an ambiguous pane is: guessing between two roles is the defect
// this fixes.
func resolveDispatchOrgRole(ctx context.Context, home, explicit string) (string, error) {
	role := strings.ToLower(strings.TrimSpace(explicit))
	if role == "" {
		role = strings.ToLower(strings.TrimSpace(os.Getenv("GITMOOT_ORG_ROLE")))
	}
	if role != "" {
		return role, nil
	}
	cfg, ok := loadMergeGateOrgConfig(home)
	if !ok || !cfg.Enabled() {
		return "", nil
	}
	paneRole, err := callerPaneOrgRole(ctx, cfg)
	if errors.Is(err, errPaneMapsToMultipleRoles) {
		return "", err
	}
	return paneRole, nil
}

// resolveAgentOrgRole applies resolveDispatchOrgRole to a parsed command's role
// and reports a usage failure for an ambiguous pane.
func resolveAgentOrgRole(role *string, home, label string, stderr io.Writer) bool {
	resolved, err := resolveDispatchOrgRole(context.Background(), home, *role)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", label, err)
		return false
	}
	*role = resolved
	return true
}

func runMessage(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || helpRequested(args[:1]) {
		printMessageUsage(stdout)
		return 0
	}
	action := args[0]
	positional := 0
	switch action {
	case "escalate":
		return runOrgEscalate(args[1:], stdout, stderr)
	case "resolve":
		return runOrgEscalateResolve(args[1:], stdout, stderr)
	case "directive":
		return runOrgDirective(args[1:], stdout, stderr)
	case "handoff":
		return runMessageHandoff(args[1:], stdout, stderr)
	case "pending":
		return runMessagePending(args[1:], stdout, stderr)
	case "peers":
		return runMessagePeers(args[1:], stdout, stderr)
	}
	switch action {
	case "send", "reply":
		positional = 2
	case "show":
		positional = 1
	case "inbox":
	default:
		fmt.Fprintln(stderr, "unknown message command")
		return 2
	}
	if helpRequested(args[1:]) {
		printMessageActionUsage(stdout, action)
		return 0
	}
	if len(args) < positional+1 {
		printMessageActionUsage(stderr, action)
		return 2
	}
	if positional == 2 && refuseFlagLikeText("message "+action, args[2], stderr) {
		return 2
	}
	fs := flag.NewFlagSet("message "+action, flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory")
	roleFlag := fs.String("role", "", "operator attribution override")
	jsonOutput := fs.Bool("json", false, "JSON output")
	workflowID := ""
	before := int64(0)
	limit := 20
	thread := false
	var marks messageMarks
	if action == "show" {
		fs.BoolVar(&thread, "thread", false, "show the conversation thread")
	}
	if action == "send" || action == "reply" {
		fs.BoolVar(&marks.urgent, "urgent", false, "wake the recipient at once; never held with routine mail")
		fs.BoolVar(&marks.fyi, "fyi", false, "no answer needed: wait for the recipient's next turn")
	}
	if action == "send" {
		fs.StringVar(&workflowID, "campaign", "", "optional registered campaign")
	}
	if action == "inbox" || action == "show" {
		fs.Int64Var(&before, "before", 0, "older than this message ID")
		fs.IntVar(&limit, "limit", 20, "page size 1–100")
	}
	if err := fs.Parse(args[positional+1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "unexpected message argument")
		return 2
	}
	var id int64
	if action == "show" || action == "reply" {
		var err error
		id, err = strconv.ParseInt(args[1], 10, 64)
		if err != nil || id <= 0 {
			fmt.Fprintln(stderr, "invalid message ID")
			return 2
		}
	}
	if workflowID != "" {
		if err := workflow.ValidateWorkflowID(workflowID); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	if before < 0 || limit < 1 || limit > 100 {
		fmt.Fprintln(stderr, "inbox requires --before >= 0 and --limit 1–100")
		return 2
	}
	if err := marks.validate(); err != nil {
		fmt.Fprintln(stderr, "message:", err)
		return 2
	}
	request := messageRequest{action: action, id: id, args: args, workflowID: workflowID, before: before, limit: limit, thread: thread, marks: marks}
	if handled, code := runMessageViaHub(*home, *roleFlag, request, *jsonOutput, stdout, stderr); handled {
		if code == 0 {
			hintFYIText(stderr, request)
			maybeRegisterAgyForHome(*home)
		}
		return code
	}
	err := withStoreAndPaths(*home, func(paths config.Paths, store *db.Store) error {
		cfg, err := config.LoadOrg(paths)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), orgSeatExternalTimeout)
		defer cancel()
		caller, err := resolveMessageCaller(ctx, store, cfg, *roleFlag)
		if err != nil {
			return err
		}
		if action == "inbox" || thread {
			var messages []db.Message
			if thread {
				messages, err = store.ListMessageThread(ctx, id, caller.id, before, limit)
			} else {
				messages, err = store.ListMessages(ctx, caller.id, before, limit)
			}
			if err != nil {
				return err
			}
			if err := showMailboxNames(ctx, store, messages); err != nil {
				return err
			}
			return printMessageList(stdout, request, messages, *jsonOutput)
		}
		var message db.Message
		if action == "show" {
			message, err = store.GetMessage(ctx, id, caller.id)
		} else if action == "reply" {
			message, err = replyLocalMessage(ctx, store, cfg, caller, id, args[2], marks)
		} else {
			message, err = sendLocalMessage(ctx, store, cfg, caller, args[1], args[2], workflowID, marks)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("message not found or not visible to this role")
		}
		if err != nil {
			return err
		}
		err = printLocalMessageResult(ctx, stdout, paths, store, caller, action, message, *jsonOutput)
		if err != nil && action != "show" {
			// Without this the sender would take the message for lost and send it again.
			return fmt.Errorf("message %d is saved, but its result cannot be shown: %w", message.ID, err)
		}
		return err
	})
	if err != nil {
		fmt.Fprintln(stderr, "message:", err)
		return 1
	}
	hintFYIText(stderr, request)
	maybeRegisterAgyForHome(*home)
	return 0
}

// messageMarks is how the sender wants a message delivered. The zero value is
// ordinary mail.
type messageMarks struct {
	urgent bool // wake the recipient at once
	fyi    bool // needs no answer: wait for the recipient's next turn
}

func (m messageMarks) validate() error {
	if m.urgent && m.fyi {
		return errors.New("--urgent wakes the recipient at once and --fyi never wakes it; use one of them")
	}
	return nil
}

// fyiDoubt matches text that seems to want something from its reader.
var fyiDoubt = regexp.MustCompile(`(?i)\?(?:[\s"')]|$)|\b(?:blocked|urgent|please|asap|immediately)\b`)

// hintFYIText tells the sender of --fyi mail that its text looks like it wants
// an answer. The message is sent either way.
func hintFYIText(stderr io.Writer, request messageRequest) {
	if !request.marks.fyi {
		return
	}
	if match := strings.TrimSpace(fyiDoubt.FindString(request.args[2])); match != "" {
		fmt.Fprintf(stderr, "message: hint: the text contains %q, but --fyi mail may wait and is not answered. If you need something, send it again without --fyi.\n", match)
	}
}

// messageRequest is a parsed message inbox/show/send/reply command.
type messageRequest struct {
	action     string
	id         int64
	args       []string
	workflowID string
	before     int64
	limit      int
	thread     bool
	marks      messageMarks
}

// printMessageList prints an inbox page or a thread, from the local store or
// the hub alike.
func printMessageList(stdout io.Writer, request messageRequest, messages []db.Message, jsonOutput bool) error {
	if jsonOutput {
		return writeJSON(stdout, newMessagesJSON(messages))
	}
	if request.action == "show" {
		for _, message := range messages {
			printInboxMessage(stdout, message)
		}
		if len(messages) == request.limit {
			fmt.Fprintf(stdout, "Older thread messages: gitmoot message show %d --thread --before %d\n", request.id, messages[len(messages)-1].ID)
		}
		return nil
	}
	if len(messages) == 0 {
		fmt.Fprintln(stdout, "No messages.")
	}
	for _, m := range messages {
		fmt.Fprintf(stdout, "%d  %s  from %s  thread %d  notification=%s  lifecycle=%s\n  %s\n", m.ID, m.Kind, m.Sender, m.ThreadID, messageNotification(m), m.Lifecycle, terminalSafeWorkflowText(m.Body))
	}
	if len(messages) == request.limit {
		fmt.Fprintf(stdout, "Older messages: gitmoot message inbox --before %d\n", messages[len(messages)-1].ID)
	}
	return nil
}

// printMessageResult prints one shown, sent or replied message.
func printMessageResult(stdout io.Writer, action string, message db.Message, jsonOutput bool) error {
	if jsonOutput {
		return writeJSON(stdout, newMessageJSON(message))
	}
	if action != "show" {
		fmt.Fprintf(stdout, "saved message %d from %s to %s; notification=%s; no acknowledgment required\n", message.ID, message.Sender, message.Recipient, messageNotification(message))
		return nil
	}
	printInboxMessage(stdout, message)
	return nil
}

// sendMessage saves a message from one org role to another. The hub API sends
// through it, and local sends between seats do too, so a remote send is checked
// exactly like a local one. It never reaches a mailbox: those are local. origin
// is nil for a local send; a hub send passes its machine, and the attribution
// commits with the message.
func sendMessage(ctx context.Context, store *db.Store, cfg config.OrgConfig, role, recipient, body, workflowID string, marks messageMarks, origin *db.HubWriteOrigin) (db.Message, error) {
	recipient = strings.ToLower(strings.TrimSpace(recipient))
	if _, ok := cfg.Role(recipient); !ok {
		return db.Message{}, fmt.Errorf("unknown recipient role %q", recipient)
	}
	return createMessage(ctx, store, cfg, recipient, db.Message{Sender: role, Recipient: recipient, Body: body, WorkflowID: workflowID}, marks, origin)
}

// replyMessage answers message id, visible to role, in its thread. The hub API
// replies through it, so the other side must be an org role.
func replyMessage(ctx context.Context, store *db.Store, cfg config.OrgConfig, role string, id int64, body string, marks messageMarks, origin *db.HubWriteOrigin) (db.Message, error) {
	recipient, input, err := prepareReply(ctx, store, cfg, role, id, body)
	if err != nil {
		return db.Message{}, err
	}
	if db.IsMailboxKey(recipient) {
		return db.Message{}, errors.New("this conversation is with a local agent mailbox; answer it on that machine")
	}
	return createMessage(ctx, store, cfg, recipient, input, marks, origin)
}

// prepareReply finds the other participant of message id, visible to sender,
// and the reply to save.
func prepareReply(ctx context.Context, store *db.Store, cfg config.OrgConfig, sender string, id int64, body string) (string, db.Message, error) {
	parent, err := store.GetMessage(ctx, id, sender)
	if err != nil {
		return "", db.Message{}, errors.New("message not found or not visible to this role")
	}
	if parent.Kind == "handoff_request" || parent.Kind == "handoff_check" {
		// A system reminder is not the other participant.
		id = parent.ThreadID
		parent, err = store.GetMessage(ctx, id, sender)
		if err != nil {
			return "", db.Message{}, err
		}
	}
	recipient := parent.Sender
	if recipient == sender {
		recipient = parent.Recipient
	}
	if _, ok := cfg.Role(recipient); !ok && recipient != db.MessageSystemSender && !db.IsMailboxKey(recipient) {
		return "", db.Message{}, fmt.Errorf("recipient role %q is retired", recipient)
	}
	// The store derives the recipient and campaign from the parent.
	return recipient, db.Message{Sender: sender, Body: body, ReplyTo: id}, nil
}

func createMessage(ctx context.Context, store *db.Store, cfg config.OrgConfig, recipient string, input db.Message, marks messageMarks, origin *db.HubWriteOrigin) (db.Message, error) {
	if err := marks.validate(); err != nil {
		return db.Message{}, err
	}
	input.Urgent = marks.urgent
	// Where no such mail waits (switched off, the owner), it is ordinary mail.
	input.FYI = marks.fyi && cfg.FYIMaxWaitFor(recipient) > 0
	if origin != nil {
		return store.CreateHubMessage(ctx, input, *origin)
	}
	return store.CreateMessage(ctx, input)
}

// messageNotification is the notification state shown to a person. --fyi mail
// that waits is not undelivered: it waits because its sender asked for it.
func messageNotification(message db.Message) string {
	if message.FYI && message.Status == "queued" {
		return "waits, no answer needed"
	}
	return message.Status
}

func printInboxMessage(stdout io.Writer, message db.Message) {
	notification := messageNotification(message)
	if message.Status == "submitted" && message.NoTurnObserved {
		notification += " (no turn seen)"
	}
	fmt.Fprintf(stdout, "Message %d · %s · thread %d · from %s to %s · notification=%s\n", message.ID, message.Kind, message.ThreadID, message.Sender, message.Recipient, notification)
	if message.Historical {
		fmt.Fprintln(stdout, "Historical record; not replayed by migration.")
	}
	if message.FYI {
		fmt.Fprintln(stdout, "No answer needed.")
	}
	if message.Lifecycle != "" {
		fmt.Fprintf(stdout, "Lifecycle: %s\n", message.Lifecycle)
	}
	if message.NotificationReason != "" {
		fmt.Fprintf(stdout, "Notification detail: %s\n", terminalSafeWorkflowText(message.NotificationReason))
	}
	if message.ReplyTo != 0 {
		fmt.Fprintf(stdout, "Reply to message %d\n", message.ReplyTo)
	}
	if message.WorkflowID != "" {
		fmt.Fprintf(stdout, "Campaign: %s\n", message.WorkflowID)
	}
	if message.SourceJobID != "" {
		fmt.Fprintf(stdout, "Source: job %s · state=%s\n", message.SourceJobID, terminalSafeWorkflowText(message.SourceState))
	}
	if message.HeadSHA != "" {
		fmt.Fprintf(stdout, "Review: %s#%d · head=%s · purpose=%s · decision=%s\n",
			terminalSafeWorkflowText(message.Repo), message.PullRequest, terminalSafeWorkflowText(message.HeadSHA),
			terminalSafeWorkflowText(message.ReviewPurpose), terminalSafeWorkflowText(message.ReviewDecision))
	}
	fmt.Fprintln(stdout, scrubWorkflowText(message.Body, 0))
}
