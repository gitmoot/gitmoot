package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/org"
)

const mailboxTestSocket = "/run/test/herdr.sock"

type mailboxTestResult struct {
	messageTestResult
	RecipientState string `json:"recipient_state"`
	Notice         string `json:"notice"`
}

// mailboxTestSync replaces the agents herdrup reports for one Herdr server.
// Seats keep their names.
func mailboxTestSync(t *testing.T, home string, agents ...db.Mailbox) {
	t.Helper()
	paths := config.PathsForHome(home)
	cfg, err := config.LoadOrg(paths)
	if err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var reserved []string
	for _, member := range loadOrgRoster(context.Background(), store, cfg).Members() {
		reserved = append(reserved, member.Name)
	}
	if _, err := store.SyncMailboxes(context.Background(), "host", mailboxTestSocket, agents, nil, reserved); err != nil {
		t.Fatal(err)
	}
}

// mailboxTestAgent is a live agent with id and pane derived from the same word.
func mailboxTestAgent(id, name string) db.Mailbox {
	return db.Mailbox{ID: id, Session: "session-" + id, Name: name, Kind: "codex", Pane: "pane-" + id, State: "live"}
}

// inMailboxPane makes the following commands run in the pane of agent id.
func inMailboxPane(t *testing.T, id string) {
	t.Helper()
	t.Setenv("HERDR_SOCKET_PATH", mailboxTestSocket)
	t.Setenv("HERDR_PANE_ID", "pane-"+id)
	t.Setenv("GITMOOT_ORG_ROLE", "")
}

// asSeat makes the following commands run as an org role outside Herdr.
func asSeat(t *testing.T, role string) {
	t.Helper()
	t.Setenv("HERDR_SOCKET_PATH", "")
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("GITMOOT_ORG_ROLE", role)
}

// messageOK runs a message command that must succeed and never show a mailbox key.
func messageOK(t *testing.T, home string, args ...string) string {
	t.Helper()
	code, out, diag := runCLI(t, append(append([]string{"message"}, args...), "--home", home)...)
	if code != 0 {
		t.Fatalf("message %v exit=%d: %s", args, code, diag)
	}
	if strings.Contains(out+diag, "@mailbox") {
		t.Fatalf("message %v shows an internal mailbox key:\n%s%s", args, out, diag)
	}
	return out
}

func messageRefused(t *testing.T, home, want string, args ...string) {
	t.Helper()
	code, out, diag := runCLI(t, append(append([]string{"message"}, args...), "--home", home)...)
	if code == 0 || !strings.Contains(diag, want) || strings.Contains(out+diag, "@mailbox") {
		t.Fatalf("message %v exit=%d out=%q diag=%q, want a refusal with %q and no key", args, code, out, diag, want)
	}
}

func mailboxTestMessage(t *testing.T, out string) mailboxTestResult {
	t.Helper()
	var message mailboxTestResult
	if err := json.Unmarshal([]byte(out), &message); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	return message
}

func mailboxTestInbox(t *testing.T, home string) []messageTestResult {
	t.Helper()
	var messages []messageTestResult
	if err := json.Unmarshal([]byte(messageOK(t, home, "inbox", "--json")), &messages); err != nil {
		t.Fatal(err)
	}
	return messages
}

// Two agents on a home without an org talk to each other, and a rename in the
// middle neither loses the conversation nor the old name.
func TestMessageMailboxConversationSurvivesRename(t *testing.T) {
	home := t.TempDir()
	seedEmptyStore(t, home)
	builder := mailboxTestAgent("b", "builder")
	mailboxTestSync(t, home, mailboxTestAgent("a", "designer"), builder)

	inMailboxPane(t, "a")
	sent := mailboxTestMessage(t, messageOK(t, home, "send", "Builder", "Which port does it use?", "--json"))
	if sent.Sender != "designer" || sent.Recipient != "builder" || sent.Notice != "" {
		t.Fatalf("sent = %+v", sent)
	}

	mailboxTestSync(t, home, mailboxTestAgent("a", "ux-lead"), builder)
	inMailboxPane(t, "b")
	if inbox := mailboxTestInbox(t, home); len(inbox) != 1 || inbox[0].ID != sent.ID || inbox[0].Sender != "ux-lead" {
		t.Fatalf("builder's inbox = %+v, want message %d from the renamed agent", inbox, sent.ID)
	}
	reply := mailboxTestMessage(t, messageOK(t, home, "reply", fmt.Sprint(sent.ID), "Port 8080.", "--json"))
	if reply.Recipient != "ux-lead" || reply.ThreadID != sent.ID {
		t.Fatalf("reply = %+v", reply)
	}
	byOldName := mailboxTestMessage(t, messageOK(t, home, "send", "designer", "Also open 8081.", "--json"))

	inMailboxPane(t, "a")
	if inbox := mailboxTestInbox(t, home); len(inbox) != 2 || inbox[0].ID != byOldName.ID || inbox[1].ID != reply.ID {
		t.Fatalf("renamed agent's inbox = %+v, want the reply and the mail to its old name", inbox)
	}
	thread := messageOK(t, home, "show", fmt.Sprint(reply.ID), "--thread")
	if !strings.Contains(thread, "from ux-lead to builder") || !strings.Contains(thread, "from builder to ux-lead") {
		t.Fatalf("thread does not name both agents:\n%s", thread)
	}
}

// The sender learns that the agent is not running, the mail waits for that
// agent, and a new agent with the same name never gets it.
func TestMessageMailboxTellsSenderAgentIsNotRunning(t *testing.T) {
	home := t.TempDir()
	seedEmptyStore(t, home)
	designer, builder := mailboxTestAgent("a", "designer"), mailboxTestAgent("b", "builder")
	mailboxTestSync(t, home, designer, builder)
	mailboxTestSync(t, home, designer) // builder closed

	inMailboxPane(t, "a")
	sent := mailboxTestMessage(t, messageOK(t, home, "send", "builder", "Read this later.", "--json"))
	if sent.RecipientState != "closed" || !strings.Contains(sent.Notice, "builder is closed") || sent.ID == 0 {
		t.Fatalf("send to a closed agent = %+v", sent)
	}
	asleep := builder
	asleep.State = "asleep"
	mailboxTestSync(t, home, designer, asleep)
	if out := messageOK(t, home, "send", "builder", "And this."); !strings.Contains(out, "builder is asleep; the message waits") {
		t.Fatalf("send to a sleeping agent does not say so:\n%s", out)
	}

	mailboxTestSync(t, home, designer, mailboxTestAgent("c", "builder"))
	inMailboxPane(t, "c")
	if inbox := mailboxTestInbox(t, home); len(inbox) != 0 {
		t.Fatalf("a new agent named builder reads the old one's mail: %+v", inbox)
	}
	messageRefused(t, home, "not visible", "show", fmt.Sprint(sent.ID))
	messageRefused(t, home, "not visible", "reply", fmt.Sprint(sent.ID), "I am not the one you meant.")

	mailboxTestSync(t, home, designer, builder)
	inMailboxPane(t, "b")
	if inbox := mailboxTestInbox(t, home); len(inbox) != 2 || inbox[1].ID != sent.ID {
		t.Fatalf("returned agent's inbox = %+v, want both waiting messages", inbox)
	}
}

// An agent with a mailbox cannot act as a seat, and a pane without one gets no
// mailbox, even with the same pane id on another Herdr server.
func TestMessageMailboxCallerIsNeverARole(t *testing.T) {
	home := messageTestHome(t)
	sleeper := mailboxTestAgent("s", "sleeper")
	sleeper.State = "asleep"
	mailboxTestSync(t, home, mailboxTestAgent("a", "designer"), sleeper)

	inMailboxPane(t, "a")
	messageRefused(t, home, `mailbox of "designer"`, "send", "deimos", "As the boss.", "--role", "owner")
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	messageRefused(t, home, `mailbox of "designer"`, "inbox")

	inMailboxPane(t, "s")
	messageRefused(t, home, "asleep", "inbox", "--role", "owner")

	empty := t.TempDir()
	seedEmptyStore(t, empty)
	mailboxTestSync(t, empty, mailboxTestAgent("a", "designer"))
	inMailboxPane(t, "a")
	t.Setenv("HERDR_SOCKET_PATH", "/run/other/herdr.sock")
	messageRefused(t, empty, "no mailbox", "inbox")
}

func TestMessageMailboxAndSeatWriteToEachOther(t *testing.T) {
	home := messageTestHome(t)
	mailboxTestSync(t, home, mailboxTestAgent("a", "designer"))

	asSeat(t, "deimos")
	sent := mailboxTestMessage(t, messageOK(t, home, "send", "designer", "Please check the page.", "--json"))
	messageRefused(t, home, "--campaign", "send", "designer", "With a campaign.", "--campaign", "release/lane")
	messageRefused(t, home, "not an address", "send", "@mailbox:1", "By key.")

	inMailboxPane(t, "a")
	if inbox := mailboxTestInbox(t, home); len(inbox) != 1 || inbox[0].ID != sent.ID || inbox[0].Sender != "deimos" {
		t.Fatalf("designer's inbox = %+v, want only message %d", inbox, sent.ID)
	}
	reply := mailboxTestMessage(t, messageOK(t, home, "reply", fmt.Sprint(sent.ID), "Checked.", "--json"))

	asSeat(t, "deimos")
	if inbox := mailboxTestInbox(t, home); len(inbox) != 1 || inbox[0].ID != reply.ID || inbox[0].Sender != "designer" {
		t.Fatalf("deimos's inbox = %+v, want the reply from designer", inbox)
	}
	asSeat(t, "jarvis")
	messageRefused(t, home, "not visible", "show", fmt.Sprint(sent.ID))
}

func TestMessagePeersListsEveryOtherAddressWithItsState(t *testing.T) {
	home := messageTestHome(t)
	sleeper := mailboxTestAgent("s", "sleeper")
	sleeper.State = "asleep"
	mailboxTestSync(t, home, mailboxTestAgent("a", "designer"), sleeper, mailboxTestAgent("g", "gone"))
	mailboxTestSync(t, home, mailboxTestAgent("a", "designer"), sleeper)
	provider := orgFixtureProvider{snapshot: org.Snapshot{States: map[string]org.RoleLiveState{"deimos": {State: org.StateIdle}}}}
	original := newOrgProvider
	newOrgProvider = func([]config.OrgRole) org.Provider { return provider }
	t.Cleanup(func() { newOrgProvider = original })

	list := func() map[string]string {
		t.Helper()
		var peers []messagePeer
		if err := json.Unmarshal([]byte(messageOK(t, home, "peers", "--json")), &peers); err != nil {
			t.Fatal(err)
		}
		states := map[string]string{}
		for _, peer := range peers {
			states[peer.Address] = peer.State
		}
		return states
	}
	inMailboxPane(t, "a")
	states := list()
	if _, self := states["designer"]; self || states["sleeper"] != "asleep" || states["gone"] != "closed" ||
		states["deimos"] != "live" || states["jarvis"] != "unknown" {
		t.Fatalf("designer's peers = %v", states)
	}
	// The seats stay reachable when Herdr does not answer.
	provider.err = errors.New("herdr is not running")
	if states = list(); states["deimos"] != "unknown" {
		t.Fatalf("peers without live seat states = %v", states)
	}
	asSeat(t, "deimos")
	if states = list(); states["designer"] != "live" || states["deimos"] != "" {
		t.Fatalf("deimos's peers = %v", states)
	}
}

func TestMessagePeersHelpOpensNoStore(t *testing.T) {
	home := messageTestConfigHome(t)
	asSeat(t, "")
	code, out, diag := runCLI(t, "message", "peers", "--home", home, "--help")
	if code != 0 || !strings.Contains(out, "gitmoot message peers") {
		t.Fatalf("peers --help exit=%d out=%q diag=%q", code, out, diag)
	}
}

// Mailboxes are local: a client machine can read who wrote, but not send or
// reply to a mailbox through the hub.
func TestMessageMailboxIsNotReachableThroughTheHub(t *testing.T) {
	hubHome := messageTestHome(t)
	mailboxTestSync(t, hubHome, mailboxTestAgent("a", "designer"))
	inMailboxPane(t, "a")
	sent := mailboxTestMessage(t, messageOK(t, hubHome, "send", "deimos", "The page is ready.", "--json"))

	asSeat(t, "")
	clientHome, _ := clientTestHome(t, hubHome, "mac", "deimos", "")
	if inbox := mailboxTestInbox(t, clientHome); len(inbox) != 1 || inbox[0].Sender != "designer" {
		t.Fatalf("client inbox = %+v, want the message from designer", inbox)
	}
	messageOK(t, clientHome, "show", fmt.Sprint(sent.ID))
	messageOK(t, clientHome, "show", fmt.Sprint(sent.ID), "--thread")
	messageRefused(t, clientHome, "unknown recipient", "send", "designer", "From the mac.")
	messageRefused(t, clientHome, "local agent mailbox", "reply", fmt.Sprint(sent.ID), "From the mac.")
}

// Every notice a seat or the owner reads names the agent as message show does.
func TestMailboxSenderIsNamedInWakeText(t *testing.T) {
	home := messageTestHome(t)
	mailboxTestSync(t, home, mailboxTestAgent("a", "designer"))
	inMailboxPane(t, "a")
	sent := mailboxTestMessage(t, messageOK(t, home, "send", "deimos", "The page is ready.", "--json"))

	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	box, err := store.MailboxByAddress(ctx, "designer")
	if err != nil {
		t.Fatal(err)
	}
	row := db.WakeOutboxObligation{
		SourceKind: db.WakeOutboxSourceWorkflowNote, SourceID: fmt.Sprint(sent.ID), MessageID: sent.ID,
		MessageThreadID: sent.ID, MessageKind: "message", MessageSender: box.Key, MessageBody: "The page is ready.",
	}
	var event events.Event
	inboxWakeDetail(ctx, store, []db.WakeOutboxObligation{row}, &event)
	if !strings.Contains(event.Detail, "from designer;") {
		t.Fatalf("pane wake text = %q", event.Detail)
	}
	if alert := ownerAlertFor(ctx, store, row, event); alert.who != "designer" {
		t.Fatalf("owner gram names %q, want designer", alert.who)
	}

	stdout, _ := runTurnHook(t, home, "deimos", "claude", turnHookUserPromptSubmit,
		`{"session_id":"s1","hook_event_name":"UserPromptSubmit","prompt":"continue"}`)
	output := decodeTurnHookOutput(t, stdout)
	if output.HookSpecificOutput == nil || !strings.Contains(output.HookSpecificOutput.AdditionalContext, "from designer: The page is ready.") {
		t.Fatalf("turn hook output = %s", stdout)
	}
}
