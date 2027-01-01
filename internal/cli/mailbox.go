package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/gitmoot/gitmoot/internal/buildinfo"
	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

func runMailbox(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || helpRequested(args[:1]) {
		fmt.Fprintln(stdout, `Usage:
  gitmoot mailbox capabilities --json [--home DIR]
  gitmoot mailbox sync --json [--home DIR]

Sync reads the complete version 1 agent list for one Herdr server from stdin.
Missing agents go offline. Their messages are kept.`)
		return 0
	}
	if args[0] != "capabilities" && args[0] != "sync" {
		fmt.Fprintf(stderr, "unknown mailbox command %q\n", args[0])
		return 2
	}
	fs := flag.NewFlagSet("mailbox "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	asJSON := fs.Bool("json", false, "use the versioned JSON protocol")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || !*asJSON {
		fs.Usage()
		return 2
	}
	paths, err := pathsFromFlag(*home)
	if err == nil {
		if args[0] == "capabilities" {
			err = writeJSON(stdout, map[string]any{"mailbox": 1, "version": buildinfo.Current().Version, "home": paths.Home})
		} else {
			err = syncMailbox(context.Background(), paths, os.Stdin, stdout)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "mailbox %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

type mailboxSnapshot struct {
	Version int    `json:"v"`
	Host    string `json:"host"`
	Socket  string `json:"socket"`
	Agents  []struct {
		ID      string `json:"id"`
		Session string `json:"session"`
		Name    string `json:"name"`
		Kind    string `json:"kind"`
		Pane    string `json:"pane"`
		State   string `json:"state"`
		OwnerMS int64  `json:"owner_ms"`
	} `json:"agents"`
}

func mailboxText(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}
func (s mailboxSnapshot) mailboxes() ([]db.Mailbox, error) {
	if s.Version != 1 || !mailboxText(s.Host) || !mailboxText(s.Socket) || s.Agents == nil {
		return nil, errors.New("expected v=1, host, socket and a complete agents array")
	}
	agents := make([]db.Mailbox, len(s.Agents))
	ids := map[string]bool{}
	panes := map[string]bool{}
	for i, a := range s.Agents {
		if !mailboxText(a.ID) || !mailboxText(a.Session) || strings.Contains(a.ID, "/") || strings.Contains(a.Session, "/") || !mailboxText(a.Name) || strings.HasPrefix(a.Name, "@") || !mailboxText(a.Kind) || a.OwnerMS < 0 || ids[a.ID] {
			return nil, fmt.Errorf("invalid or duplicate agent at index %d", i)
		}
		ids[a.ID] = true
		if a.State != "live" && a.State != "asleep" && a.State != "closed" {
			return nil, fmt.Errorf("invalid state for agent %q", a.ID)
		}
		if a.Pane != "" || a.State == "live" {
			if !mailboxText(a.Pane) || strings.HasPrefix(a.Pane, "-") || panes[a.Pane] {
				return nil, fmt.Errorf("invalid or duplicate pane for agent %q", a.ID)
			}
			panes[a.Pane] = true
		}
		agents[i] = db.Mailbox{ID: a.ID, Session: a.Session, Name: a.Name, Kind: strings.ToLower(a.Kind), Pane: a.Pane, State: a.State, OwnerMS: a.OwnerMS}
	}
	return agents, nil
}

func syncMailbox(ctx context.Context, paths config.Paths, in io.Reader, out io.Writer) error {
	var snapshot mailboxSnapshot
	dec := json.NewDecoder(in)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snapshot); err != nil {
		return err
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("expected one complete snapshot")
	}
	agents, err := snapshot.mailboxes()
	if err != nil {
		return err
	}
	cfg, err := config.LoadOrg(paths)
	if err != nil {
		return err
	}
	if err := ensureLocalOrgHome(paths); err != nil {
		return err
	}
	if err := os.MkdirAll(paths.Home, 0700); err != nil {
		return err
	}
	store, err := openOrgDatabase(paths)
	if err != nil {
		return err
	}
	defer store.Close()
	roster := loadOrgRoster(ctx, store, cfg)
	seats, err := cockpit.MailboxSeats(ctx, snapshot.Socket, roster.Members())
	if err != nil {
		return fmt.Errorf("resolve seats: %w", err)
	}
	var reserved []string
	for _, r := range roster.Members() {
		reserved = append(reserved, r.Name)
	}
	for _, r := range roster.Archived() {
		reserved = append(reserved, r.Role.Name)
	}
	result, err := store.SyncMailboxes(ctx, snapshot.Host, snapshot.Socket, agents, seats, reserved)
	if err != nil {
		return err
	}
	inbox := mailboxInbox{paths: paths}
	for i, agent := range agents {
		if !result[i].Seat {
			result[i].Inbox = inbox.status(snapshot.Socket, agent.Pane, agent.Kind, agent.State)
		}
	}
	return writeJSON(out, map[string]any{"v": 1, "mailboxes": result})
}

// Inspect the registry at most once per command, never for a seat or a
// sleeping agent. Registration is not proof of readiness or delivery.
type mailboxInbox struct {
	paths      config.Paths
	registered func(socket, pane string) bool
}

func (in *mailboxInbox) status(socket, pane, kind, state string) string {
	if kind != "omp" || state != "live" {
		return ""
	}
	if in.registered == nil {
		in.registered = cockpit.OMPInboxPanes(in.paths.OMPRuntimeDir())
	}
	if !in.registered(socket, pane) {
		return "unregistered"
	}
	return ""
}

// Some commands permit an unassigned local operator. A known mailbox is
// deliberately not that operator, even if it supplies an explicit role.
func (cmd command) checkMailboxCommand(args []string) error {
	socket, pane := os.Getenv("HERDR_SOCKET_PATH"), os.Getenv("HERDR_PANE_ID")
	if socket == "" || pane == "" {
		return nil
	}
	if cmd.mailboxActions != nil && (len(cmd.mailboxActions) == 0 || len(args) == 0 ||
		args[0] == "-h" || args[0] == "--help" || slices.Contains(cmd.mailboxActions, args[0])) {
		return nil
	}
	var home string
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--home" || arg == "-home" {
			if i+1 < len(args) {
				home = args[i+1]
			}
		} else if v, ok := strings.CutPrefix(strings.TrimPrefix(arg, "-"), "-home="); ok {
			home = v
		} else if v, ok := strings.CutPrefix(arg, "-home="); ok {
			home = v
		}
	}
	paths, err := pathsFromFlag(home)
	if err != nil {
		return err
	}
	if _, err := os.Stat(paths.Database); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	store, err := openOrgDatabaseReadOnly(paths)
	if errors.Is(err, errHubClientHome) {
		return nil
	}
	if err != nil {
		return err
	}
	defer store.Close()
	ctx := context.Background()
	ok, err := store.HasTable(ctx, "mailboxes")
	if err != nil || !ok {
		return err
	}
	_, err = store.MailboxByPane(ctx, socket, pane)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("mailbox is mail-only; use message send, inbox, show, reply or peers")
}
