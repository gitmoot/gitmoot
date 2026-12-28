package cockpit

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/agyaddon"
)

const agyPromptGitmootBin = "/opt/gitmoot bin/gitmoot"

// agyPromptPane fakes herdr for an agy pane: process-info lists pid, and every
// `agent prompt` call is recorded and answered by prompt.
type agyPromptPane struct {
	t       *testing.T
	pid     int
	prompt  func() (string, error)
	prompts [][]string
}

func (p *agyPromptPane) client(ledger *agyPromptLedger) herdrClient {
	return herdrClient{
		gitmootBin: agyPromptGitmootBin,
		agyPrompts: ledger,
		run: func(_ context.Context, args ...string) (string, error) {
			switch {
			case strings.Join(args, " ") == "pane process-info --pane "+testPane:
				return fmt.Sprintf(`{"result":{"process_info":{"foreground_processes":[{"pid":%d}],"pane_id":%q}}}`, p.pid, testPane), nil
			case len(args) > 2 && args[0] == "agent" && args[1] == "prompt":
				p.prompts = append(p.prompts, args)
				return p.prompt()
			default:
				p.t.Errorf("unexpected herdr call %q", args)
				return "", errors.New("unexpected herdr call")
			}
		},
	}
}

func submitted() (string, error) {
	return `{"result":{"type":"agent_prompted","delivery":"submitted"}}`, nil
}

// liveAgyDeps reports the recipient's pid as an interactive agy seat launched
// with --conversation and started at *startTime.
func liveAgyDeps(startTime *uint64) agyNotifyDeps {
	return agyNotifyDeps{
		processIdentity: func(int) (string, uint64, error) { return "agy", *startTime, nil },
		interactiveAgy: func(int) (agyaddon.InteractiveAgyProcess, error) {
			return agyaddon.InteractiveAgyProcess{Interactive: true, ConversationID: "conv-seat"}, nil
		},
		processStartTime: func(int) (uint64, error) { return *startTime, nil },
	}
}

func notifyDeferral(t *testing.T, client herdrClient, dir string, deps agyNotifyDeps) string {
	t.Helper()
	delivered, uncertain, err := client.agentNotifyAgy(context.Background(), dir, agyTestTarget(), Notification{Prompt: "secret message body"}, deps)
	var deferred *NotificationDeferred
	if delivered || uncertain || !errors.As(err, &deferred) {
		t.Fatalf("delivered=%v uncertain=%v err=%v; want a deferral", delivered, uncertain, err)
	}
	return deferred.Reason
}

// A woken or restarted agy seat is a new, unregistered process that takes no
// turn by itself (#3225): it is prompted once per process to register, without
// the message content, and the obligation stays deferred for the retry that
// delivers through the new registration.
func TestUnregisteredAgySeatIsPromptedOncePerProcess(t *testing.T) {
	dir := newAgyRegistry(t)
	pane := &agyPromptPane{t: t, pid: testPID, prompt: submitted}
	client := pane.client(newAgyPromptLedger(agyPromptLedgerLimit))
	startTime := uint64(100)
	deps := liveAgyDeps(&startTime)

	if reason := notifyDeferral(t, client, dir, deps); reason != NotificationRecipientRegistering {
		t.Fatalf("first attempt reason = %q, want %q", reason, NotificationRecipientRegistering)
	}
	if len(pane.prompts) != 1 {
		t.Fatalf("prompts = %d, want 1", len(pane.prompts))
	}
	args := pane.prompts[0]
	if args[2] != testPane {
		t.Fatalf("prompted pane %q, want %q", args[2], testPane)
	}
	text := args[3]
	if !strings.Contains(text, agyaddon.RegisterCommand(agyPromptGitmootBin, dir)) || !strings.Contains(text, "message inbox") {
		t.Fatalf("prompt %q lacks the register command or the inbox check", text)
	}
	if strings.Contains(strings.Join(args, " "), "secret message body") {
		t.Fatalf("prompt carries the message content: %q", args)
	}
	if got := strings.Join(args[4:], " "); got != "--wait --until working --until idle --until blocked --until done --timeout 5000" {
		t.Fatalf("prompt flags = %q", got)
	}

	if reason := notifyDeferral(t, client, dir, deps); reason != NotificationRecipientRegistering {
		t.Fatalf("retry reason = %q, want %q", reason, NotificationRecipientRegistering)
	}
	if len(pane.prompts) != 1 {
		t.Fatalf("retry for the same process prompted again: prompts = %d", len(pane.prompts))
	}

	startTime = 200 // the pid now belongs to a new agy process
	notifyDeferral(t, client, dir, deps)
	if len(pane.prompts) != 2 {
		t.Fatalf("new process was not prompted: prompts = %d", len(pane.prompts))
	}
}

func TestRegisteredAgySeatIsDeliveredWithoutPrompt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"conv-seat","state":{"runState":"RUN_STATE_IDLE"}}`))
	}))
	defer srv.Close()
	lsAddr := strings.TrimPrefix(srv.URL, "http://")
	dir := newAgyRegistry(t)
	writeAgyReg(t, dir, agyaddon.Registration{
		Version:        agyaddon.RegistrationVersion,
		PID:            testPID,
		StartTimeTicks: 100,
		LSAddress:      lsAddr,
		CSRFToken:      "tok",
		ConversationID: "conv-seat",
		UpdatedAt:      time.Now().UTC().Format(time.RFC3339Nano),
	})
	pane := &agyPromptPane{t: t, pid: testPID, prompt: submitted}
	startTime := uint64(100)
	deps := liveAgyDeps(&startTime)
	deps.verifyPortOwner = func(int, string) (string, error) { return lsAddr, nil }
	deps.httpClient = srv.Client()
	var sent string
	deps.sendMessage = func(_ context.Context, _, _, conv, _, content string) agySendResult {
		sent = content
		return agySendResult{stdout: []byte(`{"response":{"sendMessage":{"recipientId":"` + conv + `"}}}`)}
	}

	delivered, uncertain, err := pane.client(newAgyPromptLedger(agyPromptLedgerLimit)).agentNotifyAgy(context.Background(), dir, agyTestTarget(), Notification{Prompt: "hello"}, deps)
	if !delivered || uncertain || err != nil {
		t.Fatalf("delivered=%v uncertain=%v err=%v; want delivered", delivered, uncertain, err)
	}
	if !strings.Contains(sent, "hello") || len(pane.prompts) != 0 {
		t.Fatalf("sent %q with %d prompts; want the message and no prompt", sent, len(pane.prompts))
	}
}

// A refused or unconfirmed prompt is never reported as delivered and never
// typed again into the same process.
func TestAgyRegisterPromptFailureIsFinalForTheProcess(t *testing.T) {
	_, blocked := newExecRunner("sh")(context.Background(), "-c",
		`printf '{"error":{"code":"agent_blocked","message":"agent is blocked"}}' >&2; exit 1`)
	if blocked == nil {
		t.Fatal("fake herdr error did not fail")
	}
	for _, tc := range []struct {
		name   string
		prompt func() (string, error)
		want   string
	}{
		{"refused", func() (string, error) { return "", blocked }, NotificationRecipientRegistering + " (register prompt refused: agent_blocked)"},
		{"written to pty", func() (string, error) {
			return `{"result":{"type":"agent_prompted","delivery":"written_to_pty"}}`, nil
		}, NotificationRecipientRegistering + " (register prompt unconfirmed: delivery=written_to_pty)"},
		{"unreadable reply", func() (string, error) { return "garbage", nil }, NotificationRecipientRegistering + " (register prompt unconfirmed: delivery=unreported)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newAgyRegistry(t)
			pane := &agyPromptPane{t: t, pid: testPID, prompt: tc.prompt}
			client := pane.client(newAgyPromptLedger(agyPromptLedgerLimit))
			startTime := uint64(100)
			deps := liveAgyDeps(&startTime)
			for attempt := range 2 {
				if reason := notifyDeferral(t, client, dir, deps); reason != tc.want {
					t.Fatalf("attempt %d reason = %q, want %q", attempt, reason, tc.want)
				}
			}
			if len(pane.prompts) != 1 {
				t.Fatalf("prompts = %d, want 1", len(pane.prompts))
			}
		})
	}
}

// Only an interactive agy seat launched with --conversation, with no
// registration at all, is typed into.
func TestAgyRegisterPromptNeverTypesIntoOtherPanes(t *testing.T) {
	interactive := func(conv string) func(int) (agyaddon.InteractiveAgyProcess, error) {
		return func(int) (agyaddon.InteractiveAgyProcess, error) {
			return agyaddon.InteractiveAgyProcess{Interactive: conv != "", ConversationID: conv}, nil
		}
	}
	for _, tc := range []struct {
		name        string
		comm        string
		interactive func(int) (agyaddon.InteractiveAgyProcess, error)
		registry    func(t *testing.T) string
		want        string
	}{
		{"shell foreground", "bash", interactive("conv-seat"), newAgyRegistry, NotificationCapabilityUnavailable},
		{"headless agy", "agy", func(int) (agyaddon.InteractiveAgyProcess, error) {
			return agyaddon.InteractiveAgyProcess{}, nil
		}, newAgyRegistry, NotificationCapabilityUnavailable},
		{"agy without --conversation", "agy", func(int) (agyaddon.InteractiveAgyProcess, error) {
			return agyaddon.InteractiveAgyProcess{Interactive: true}, nil
		}, newAgyRegistry, NotificationCapabilityUnavailable},
		{"no registry", "agy", interactive("conv-seat"), func(t *testing.T) string {
			return filepath.Join(t.TempDir(), "missing")
		}, NotificationCapabilityUnavailable + ": no agy notification registry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pane := &agyPromptPane{t: t, pid: testPID, prompt: submitted}
			deps := agyNotifyDeps{
				processIdentity: func(int) (string, uint64, error) { return tc.comm, 100, nil },
				interactiveAgy:  tc.interactive,
			}
			reason := notifyDeferral(t, pane.client(newAgyPromptLedger(agyPromptLedgerLimit)), tc.registry(t), deps)
			if !strings.HasPrefix(reason, tc.want) || len(pane.prompts) != 0 {
				t.Fatalf("reason %q with %d prompts; want %q and no prompt", reason, len(pane.prompts), tc.want)
			}
		})
	}
}
