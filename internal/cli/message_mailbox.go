package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// messageCaller is who runs a message command: an org role, or the mailbox of
// the agent in the calling pane.
type messageCaller struct {
	id      string // the participant recorded on messages
	mailbox *db.Mailbox
}

// resolveMessageCaller prefers the mailbox of the calling pane. An agent with a
// mailbox never acts as a role, so a role named there is an error, not a choice.
func resolveMessageCaller(ctx context.Context, store *db.Store, cfg config.OrgConfig, explicit string) (messageCaller, error) {
	socket, pane := os.Getenv("HERDR_SOCKET_PATH"), os.Getenv("HERDR_PANE_ID")
	named := strings.TrimSpace(explicit) != "" || strings.TrimSpace(os.Getenv("GITMOOT_ORG_ROLE")) != ""
	if socket != "" && pane != "" {
		box, err := store.MailboxByPane(ctx, socket, pane)
		if err == nil {
			if named {
				return messageCaller{}, fmt.Errorf("this pane is the mailbox of %q; remove --role and unset GITMOOT_ORG_ROLE", box.Address)
			}
			return messageCaller{id: box.Key, mailbox: &box}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return messageCaller{}, fmt.Errorf("find the mailbox of this pane: %w", err)
		}
		boxes, err := store.ListMailboxes(ctx)
		if err != nil {
			return messageCaller{}, fmt.Errorf("find the mailbox of this pane: %w", err)
		}
		for _, box := range boxes {
			// A closed mailbox no longer owns its pane; a seat may run there now.
			if box.Socket == socket && box.Pane == pane && box.State == "asleep" {
				return messageCaller{}, fmt.Errorf("the mailbox of %q is asleep; try again when herdrup has synced it as live", box.Address)
			}
		}
	}
	if !named && !cfg.Enabled() {
		return messageCaller{}, errors.New("this pane has no mailbox; herdrup registers its agents with gitmoot mailbox sync")
	}
	role, err := messageActingRole(ctx, cfg, explicit)
	return messageCaller{id: role}, err
}

// sendLocalMessage sends to a seat or a mailbox on this machine. A seat wins
// over a mailbox with the same name.
func sendLocalMessage(ctx context.Context, store *db.Store, cfg config.OrgConfig, caller messageCaller, recipient, body, workflowID string, marks messageMarks) (db.Message, error) {
	address := strings.TrimSpace(recipient)
	role, isSeat := cfg.Role(strings.ToLower(address))
	if isSeat && caller.mailbox == nil {
		return sendMessage(ctx, store, cfg, caller.id, recipient, body, workflowID, marks, nil)
	}
	input := db.Message{Sender: caller.id, Recipient: role.Name, Body: body, Mailbox: caller.mailbox}
	if !isSeat {
		if db.IsMailboxKey(address) {
			return db.Message{}, errors.New("that is an internal mailbox id, not an address; gitmoot message peers lists the addresses")
		}
		box, err := store.MailboxByAddress(ctx, address)
		if errors.Is(err, sql.ErrNoRows) {
			return db.Message{}, fmt.Errorf("unknown recipient %q; gitmoot message peers lists who you can write to", address)
		}
		if err != nil {
			return db.Message{}, fmt.Errorf("find recipient %q: %w", address, err)
		}
		input.Recipient, input.MailboxAddress = box.Key, address
	}
	if workflowID != "" {
		return db.Message{}, errors.New("mail to or from a mailbox cannot have a --campaign")
	}
	return createMessage(ctx, store, cfg, input.Recipient, input, marks, nil)
}

// replyLocalMessage answers a message on this machine, where the other side may
// be a mailbox.
func replyLocalMessage(ctx context.Context, store *db.Store, cfg config.OrgConfig, caller messageCaller, id int64, body string, marks messageMarks) (db.Message, error) {
	recipient, input, err := prepareReply(ctx, store, cfg, caller.id, id, body)
	if err != nil {
		return db.Message{}, err
	}
	input.Mailbox = caller.mailbox
	return createMessage(ctx, store, cfg, recipient, input, marks, nil)
}

// showMailboxNames replaces mailbox keys with current addresses in messages that
// are about to be printed. Its result must not go back to the store, which knows
// participants by key only.
func showMailboxNames(ctx context.Context, store *db.Store, messages []db.Message) error {
	names := map[string]string{}
	for i := range messages {
		for _, participant := range []*string{&messages[i].Sender, &messages[i].Recipient} {
			if !db.IsMailboxKey(*participant) {
				continue
			}
			name, ok := names[*participant]
			if !ok {
				box, err := store.MailboxByKey(ctx, *participant)
				if err != nil {
					return fmt.Errorf("read the name of a mailbox: %w", err)
				}
				name = box.Address
				names[*participant] = name
			}
			*participant = name
		}
	}
	return nil
}

// mailboxNames is the part of the store that names a mailbox in wake text.
type mailboxNames interface {
	MailboxByKey(ctx context.Context, key string) (db.Mailbox, error)
}

// messageSenderName returns what to call sender in text an agent or the owner
// reads. A wake must still go out when the name cannot be read, so it then uses
// a general word, never the key.
func messageSenderName(ctx context.Context, store any, sender string) string {
	if !db.IsMailboxKey(sender) {
		return sender
	}
	if names, ok := store.(mailboxNames); ok {
		if box, err := names.MailboxByKey(ctx, sender); err == nil {
			return box.Address
		}
	}
	return "an agent"
}

// printLocalMessageResult tells the sender why a saved message may have to wait.
func printLocalMessageResult(ctx context.Context, stdout io.Writer, paths config.Paths, store *db.Store, caller messageCaller, action string, message db.Message, jsonOutput bool) error {
	state, inbox := "", ""
	if db.IsMailboxKey(message.Recipient) && message.Sender == caller.id && message.Status == "queued" {
		box, err := store.MailboxByKey(ctx, message.Recipient)
		if err != nil {
			return fmt.Errorf("read the recipient's mailbox: %w", err)
		}
		check := mailboxInbox{paths: paths}
		inbox = check.status(box.Socket, box.Pane, box.Kind, box.State)
		if box.State != "live" || inbox != "" {
			state = box.State
		}
	}
	shown := []db.Message{message}
	if err := showMailboxNames(ctx, store, shown); err != nil {
		return err
	}
	message = shown[0]
	if state == "" {
		return printMessageResult(stdout, action, message, jsonOutput)
	}
	notice := fmt.Sprintf("%s is %s; the message waits until it is back", message.Recipient, state)
	if inbox != "" {
		notice = fmt.Sprintf("%s is live but its OMP inbox add-on is not registered. The message is saved; do not resend. If this persists, ask the owner to install or update the add-on with `gitmoot plugin install omp` and start a fresh session when safe.", message.Recipient)
	}
	if jsonOutput {
		return writeJSON(stdout, struct {
			messageJSON
			RecipientState string `json:"recipient_state"`
			Inbox          string `json:"inbox,omitempty"`
			Notice         string `json:"notice"`
		}{newMessageJSON(message), state, inbox, notice})
	}
	if err := printMessageResult(stdout, action, message, false); err != nil {
		return err
	}
	_, err := fmt.Fprintln(stdout, terminalSafeWorkflowText(notice))
	return err
}

// messagePeer is one address the caller can write to.
type messagePeer struct {
	Address string `json:"address"`
	Kind    string `json:"kind"`
	State   string `json:"state"`
	Inbox   string `json:"inbox,omitempty"`
}

func runMessagePeers(args []string, stdout, stderr io.Writer) int {
	if helpRequested(args) {
		printMessageActionUsage(stdout, "peers")
		return 0
	}
	fs := flag.NewFlagSet("message peers", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory")
	roleFlag := fs.String("role", "", "operator attribution override")
	jsonOutput := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "unexpected message argument")
		return 2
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
		peers, err := listMessagePeers(ctx, paths, store, cfg, caller)
		if err != nil {
			return err
		}
		if *jsonOutput {
			return writeJSON(stdout, peers)
		}
		if len(peers) == 0 {
			fmt.Fprintln(stdout, "No peers.")
		}
		for _, peer := range peers {
			state := peer.State
			if peer.Inbox != "" {
				state += "  OMP inbox add-on not registered"
			}
			fmt.Fprintf(stdout, "%s  %s  %s\n", terminalSafeWorkflowText(peer.Address), terminalSafeWorkflowText(peer.Kind), state)
		}
		return nil
	})
	if err != nil {
		fmt.Fprintln(stderr, "message:", err)
		return 1
	}
	return 0
}

// listMessagePeers lists every mailbox and seat except the caller. A seat whose
// state cannot be read is still an address, so it is listed as unknown.
func listMessagePeers(ctx context.Context, paths config.Paths, store *db.Store, cfg config.OrgConfig, caller messageCaller) ([]messagePeer, error) {
	boxes, err := store.ListMailboxes(ctx)
	if err != nil {
		return nil, err
	}
	peers := make([]messagePeer, 0, len(boxes))
	inbox := mailboxInbox{paths: paths}
	for _, box := range boxes {
		if box.Key != caller.id {
			peers = append(peers, messagePeer{
				Address: box.Address, Kind: box.Kind, State: box.State,
				Inbox: inbox.status(box.Socket, box.Pane, box.Kind, box.State),
			})
		}
	}
	if !cfg.Enabled() {
		return peers, nil
	}
	members := loadOrgRoster(ctx, store, cfg).Members()
	snapshot, snapshotErr := orgProviderSnapshot(ctx, cfg)
	for _, member := range members {
		if member.Name == caller.id {
			continue
		}
		state := "unknown"
		if live, ok := snapshot.States[member.Name]; snapshotErr == nil && ok && live.State != "" && live.State != org.StateUnknown {
			state = "live"
		}
		peers = append(peers, messagePeer{Address: member.Name, Kind: "seat", State: state})
	}
	return peers, nil
}
