package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func TestHubHandoffRemoteAcceptanceSuppressesSweepForDirectiveAndPeer(t *testing.T) {
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("GITMOOT_ORG_ROLE", "")

	ctx := t.Context()
	hubHome := t.TempDir()
	cfg := writeDirectiveTTLConfig(t, hubHome, "supervisor", 10*time.Minute, time.Hour, 2)
	store := openDirectiveTTLStore(t, hubHome)
	defer func() { _ = store.Close() }()

	directive, _, err := store.InsertReplacingOrgDirective(ctx, db.WorkflowNote{
		Author:            "sender",
		Body:              workflow.FormatOrgDirectiveNote("sender", "worker", "", "verify remote directive"),
		AddressedTarget:   "worker",
		AddressedWakeKind: db.WakeOutboxKindDirective,
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := store.CreateHandoff(ctx, db.Message{
		Sender:    "sender",
		Recipient: "worker",
		Body:      "verify remote peer handoff",
	})
	if err != nil {
		t.Fatal(err)
	}

	clientHome, _ := clientTestHome(t, hubHome, "remote-worker", "worker", "")

	// Remote recipient accepts both the directive and the peer handoff via CLI.
	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"directive", directive.ID},
		{"peer", peer.ID},
	} {
		code, out, diag := runCLI(t, "message", "handoff", "accept", fmt.Sprint(tc.id), "--home", clientHome, "--json")
		if code != 0 {
			t.Fatalf("%s remote accept exit=%d: %s", tc.name, code, diag)
		}
		var res handoffTestResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("%s decode: %v", tc.name, err)
		}
		if res.ThreadID != tc.id || res.Sender != "worker" || res.Recipient != "sender" || res.Kind != "handoff_accept" {
			t.Fatalf("%s unexpected accept result: %+v", tc.name, res)
		}
	}

	// A lost HTTP response may cause the client to retry. It must not
	// create a second audit entry for the same acceptance.
	if code, _, diag := runCLI(t, "message", "handoff", "accept", fmt.Sprint(peer.ID), "--home", clientHome); code != 0 {
		t.Fatalf("replayed remote acceptance exit=%d: %s", code, diag)
	}
	if n := hubWriteCount(t, hubHome, "message.handoff.accept"); n != 2 {
		t.Fatalf("hub_writes message.handoff.accept=%d, want 2", n)
	}

	// Sweep past directive_ack_ttl: remote acceptance suppresses both acceptance ladders and escalations.
	at := parseTranscriptStoreTime(directive.CreatedAt)
	sink := &recordingSink{}
	sweepDirectives(t, store, sink, cfg, at.Add(11*time.Minute))
	handoffMail(t, store, directive.ID, 0)
	handoffMail(t, store, peer.ID, 0)
	supInbox, err := store.ListMessages(ctx, "supervisor", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(supInbox) != 0 {
		t.Fatalf("unexpected supervisor escalation after remote acceptance: %+v", supInbox)
	}

	// Remote update and wait suppress progress reminders until --until.
	code, _, diag := runCLI(t, "message", "handoff", "update", fmt.Sprint(directive.ID), "started verification", "--home", clientHome, "--json")
	if code != 0 {
		t.Fatalf("remote update exit=%d: %s", code, diag)
	}
	until := time.Now().UTC().Add(4 * time.Hour).Truncate(time.Second)
	code, _, diag = runCLI(t, "message", "handoff", "wait", fmt.Sprint(directive.ID), "waiting on fixture", "--until", until.Format(time.RFC3339), "--home", clientHome, "--json")
	if code != 0 {
		t.Fatalf("remote wait exit=%d: %s", code, diag)
	}
	sweepDirectives(t, store, sink, cfg, until)
	handoffMail(t, store, directive.ID, 0)

	// Directive done remains rejected; peer handoff done succeeds remotely.
	code, _, _ = runCLI(t, "message", "handoff", "done", fmt.Sprint(directive.ID), "--home", clientHome)
	if code == 0 {
		t.Fatalf("remote directive done unexpectedly succeeded")
	}
	code, out, diag := runCLI(t, "message", "handoff", "done", fmt.Sprint(peer.ID), "--home", clientHome, "--json")
	if code != 0 {
		t.Fatalf("remote peer done exit=%d: %s", code, diag)
	}
	var doneRes handoffTestResult
	if err := json.Unmarshal([]byte(out), &doneRes); err != nil {
		t.Fatal(err)
	}
	if doneRes.ThreadID != peer.ID || doneRes.Kind != "handoff_done" || doneRes.Sender != "worker" || doneRes.Recipient != "sender" {
		t.Fatalf("unexpected remote done result: %+v", doneRes)
	}

	// Sender-only send and cancel stay local-only on the client home.
	for _, cmd := range [][]string{
		{"message", "handoff", "send", "sender", "remote send", "--home", clientHome},
		{"message", "handoff", "cancel", fmt.Sprint(peer.ID), "--home", clientHome},
	} {
		code, _, diag := runCLI(t, cmd...)
		if code != 1 || !strings.Contains(diag, errHubClientHome.Error()) {
			t.Fatalf("%v: exit=%d stderr=%q, want local-only hub client refusal", cmd, code, diag)
		}
	}

	// Client home never creates a local database.
	if _, err := os.Stat(config.PathsForHome(clientHome).Database); !os.IsNotExist(err) {
		t.Fatalf("client home created local database: %v", err)
	}
}

func TestHubHandoffRemoteRefusedAndBlockedSuppressSweep(t *testing.T) {
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("GITMOOT_ORG_ROLE", "")

	ctx := t.Context()
	hubHome := t.TempDir()
	cfg := writeDirectiveTTLConfig(t, hubHome, "supervisor", 10*time.Minute, time.Hour, 2)
	store := openDirectiveTTLStore(t, hubHome)
	defer func() { _ = store.Close() }()

	directive, _, err := store.InsertReplacingOrgDirective(ctx, db.WorkflowNote{
		Author:            "sender",
		Body:              workflow.FormatOrgDirectiveNote("sender", "worker", "", "blocked remote directive"),
		AddressedTarget:   "worker",
		AddressedWakeKind: db.WakeOutboxKindDirective,
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := store.CreateHandoff(ctx, db.Message{
		Sender:    "sender",
		Recipient: "worker",
		Body:      "refused remote peer handoff",
	})
	if err != nil {
		t.Fatal(err)
	}

	clientHome, _ := clientTestHome(t, hubHome, "remote-worker", "worker", "")

	code, out, diag := runCLI(t, "message", "handoff", "refused", fmt.Sprint(peer.ID), "outside my scope", "--home", clientHome, "--json")
	if code != 0 {
		t.Fatalf("remote refused exit=%d: %s", code, diag)
	}
	var refused handoffTestResult
	if err := json.Unmarshal([]byte(out), &refused); err != nil {
		t.Fatal(err)
	}
	if refused.ThreadID != peer.ID || refused.Kind != "handoff_refused" || refused.Sender != "worker" || refused.Recipient != "sender" {
		t.Fatalf("unexpected refused result: %+v", refused)
	}

	code, out, diag = runCLI(t, "message", "handoff", "blocked", fmt.Sprint(directive.ID), "waiting on missing secret", "--home", clientHome, "--json")
	if code != 0 {
		t.Fatalf("remote blocked exit=%d: %s", code, diag)
	}
	var blocked handoffTestResult
	if err := json.Unmarshal([]byte(out), &blocked); err != nil {
		t.Fatal(err)
	}
	if blocked.ThreadID != directive.ID || blocked.Kind != "handoff_blocked" || blocked.Sender != "worker" || blocked.Recipient != "sender" {
		t.Fatalf("unexpected blocked result: %+v", blocked)
	}

	at := parseTranscriptStoreTime(directive.CreatedAt)
	sink := &recordingSink{}
	sweepDirectives(t, store, sink, cfg, at.Add(11*time.Minute))
	sweepDirectives(t, store, sink, cfg, at.Add(2*time.Hour))
	handoffMail(t, store, peer.ID, 0)
	handoffMail(t, store, directive.ID, 0)
}

func TestHubHandoffAuthorizationAndMalformedRequests(t *testing.T) {
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("GITMOOT_ORG_ROLE", "")

	home := handoffTestHome(t)
	var peer handoffTestResult
	if err := json.Unmarshal(handoffCLI(t, home, "worker-a", "send", "worker-b", "Peer handoff"), &peer); err != nil {
		t.Fatal(err)
	}
	var plain handoffTestResult
	if err := json.Unmarshal(messageCLI(t, home, "worker-a", "send", "worker-b", "Ordinary mail"), &plain); err != nil {
		t.Fatal(err)
	}
	code, out, diag := runCLI(t, "message", "directive", "send", "--to", "worker-a", "--role", "coord", "--home", home, "--json", "Directive work")
	if code != 0 {
		t.Fatalf("directive send exit=%d: %s", code, diag)
	}
	var directive handoffTestResult
	if err := json.Unmarshal([]byte(out), &directive); err != nil {
		t.Fatal(err)
	}

	certsA := filepath.Join(t.TempDir(), "mach-a")
	certsB := filepath.Join(t.TempDir(), "mach-b")
	certsOut := filepath.Join(t.TempDir(), "mach-out")
	for _, m := range []struct {
		name, role, dir string
	}{
		{"mach-a", "worker-a", certsA},
		{"mach-b", "worker-b", certsB},
		{"mach-out", "outsider", certsOut},
	} {
		if code, _, diag := hubCLI(t, home, "machine", "add", m.name, "--role", m.role, "--out", m.dir); code != 0 {
			t.Fatalf("machine add %s exit=%d: %s", m.name, code, diag)
		}
	}

	// Allow group enforcement: requires the existing messages group.
	noMessagesBase := hubTestServerAllow(t, home, []string{"notifications"})
	clientB := hubTestClient(t, certsB, "mach-b")
	if status, body := hubCall(t, clientB, http.MethodPost, fmt.Sprintf("%s/v1/messages/%d/handoff", noMessagesBase, peer.ID), "", `{"action":"accept"}`); status != http.StatusForbidden || !strings.Contains(body, "messages") {
		t.Fatalf("without messages allow group: status=%d body=%s, want 403 naming messages", status, body)
	}

	base := hubTestServerAllow(t, home, []string{"messages"})
	clientA := hubTestClient(t, certsA, "mach-a")
	clientOut := hubTestClient(t, certsOut, "mach-out")
	peerURL := fmt.Sprintf("%s/v1/messages/%d/handoff", base, peer.ID)
	directiveURL := fmt.Sprintf("%s/v1/messages/%d/handoff", base, directive.ID)
	plainURL := fmt.Sprintf("%s/v1/messages/%d/handoff", base, plain.ID)

	cases := []struct {
		name       string
		client     *http.Client
		url        string
		roleHeader string
		body       string
		wantStatus int
	}{
		{"impersonate-other-role-header", clientA, peerURL, "worker-b", `{"action":"accept"}`, http.StatusForbidden},
		{"unknown-role-field-in-body", clientB, peerURL, "", `{"action":"accept","role":"worker-a"}`, http.StatusBadRequest},
		{"unknown-from-field-in-body", clientB, peerURL, "", `{"action":"accept","from":"worker-a"}`, http.StatusBadRequest},
		{"sender-cannot-accept", clientA, peerURL, "", `{"action":"accept"}`, http.StatusForbidden},
		{"sender-cannot-update", clientA, peerURL, "", `{"action":"update","text":"sender update"}`, http.StatusForbidden},
		{"sender-cannot-done", clientA, peerURL, "", `{"action":"done"}`, http.StatusForbidden},
		{"sender-cancel-not-served", clientA, peerURL, "", `{"action":"cancel"}`, http.StatusBadRequest},
		{"send-action-not-served", clientA, peerURL, "", `{"action":"send","text":"new"}`, http.StatusBadRequest},
		{"outsider-not-found", clientOut, peerURL, "", `{"action":"accept"}`, http.StatusNotFound},
		{"ordinary-mail-not-found", clientB, plainURL, "", `{"action":"accept"}`, http.StatusNotFound},
		{"directive-done-rejected", clientA, directiveURL, "", `{"action":"done"}`, http.StatusBadRequest},
		{"invalid-id-zero", clientB, base + "/v1/messages/0/handoff", "", `{"action":"accept"}`, http.StatusBadRequest},
		{"invalid-id-text", clientB, base + "/v1/messages/abc/handoff", "", `{"action":"accept"}`, http.StatusBadRequest},
		{"unknown-action", clientB, peerURL, "", `{"action":"bogus"}`, http.StatusBadRequest},
		{"accept-with-text", clientB, peerURL, "", `{"action":"accept","text":"extra"}`, http.StatusBadRequest},
		{"accept-with-until", clientB, peerURL, "", `{"action":"accept","until":"2027-01-02T15:04:05Z"}`, http.StatusBadRequest},
		{"refused-without-text", clientB, peerURL, "", `{"action":"refused"}`, http.StatusBadRequest},
		{"refused-with-until", clientB, peerURL, "", `{"action":"refused","text":"no","until":"2027-01-02T15:04:05Z"}`, http.StatusBadRequest},
		{"wait-without-until", clientB, peerURL, "", `{"action":"wait","text":"waiting"}`, http.StatusBadRequest},
		{"wait-bad-until", clientB, peerURL, "", `{"action":"wait","text":"waiting","until":"tomorrow"}`, http.StatusBadRequest},
		{"wait-past-until", clientB, peerURL, "", `{"action":"wait","text":"waiting","until":"2020-01-01T00:00:00Z"}`, http.StatusBadRequest},
		{"update-empty-text", clientB, peerURL, "", `{"action":"update","text":"   "}`, http.StatusBadRequest},
		{"update-before-acceptance", clientB, peerURL, "", `{"action":"update","text":"not accepted"}`, http.StatusBadRequest},
		{"blocked-empty-text", clientB, peerURL, "", `{"action":"blocked","text":""}`, http.StatusBadRequest},
		{"trailing-json", clientB, peerURL, "", `{"action":"accept"}{"action":"accept"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := hubCall(t, tc.client, http.MethodPost, tc.url, tc.roleHeader, tc.body)
			if status != tc.wantStatus {
				t.Fatalf("status=%d, want %d; body=%s", status, tc.wantStatus, body)
			}
		})
	}

	// None of the rejected or malformed calls recorded a hub write or changed the thread.
	for _, action := range []string{"accept", "refused", "done", "update", "wait", "blocked", "cancel", "send"} {
		if n := hubWriteCount(t, home, "message.handoff."+action); n != 0 {
			t.Fatalf("rejected calls recorded %d hub_writes for message.handoff.%s", n, action)
		}
	}
}
