package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
)

func mailboxProtocol(t *testing.T, home, input string, success bool) []byte {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := io.WriteString(file, input); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = file
	defer func() { os.Stdin = old }()
	var out, diag bytes.Buffer
	code := Run([]string{"mailbox", "sync", "--home", home, "--json"}, &out, &diag)
	if (code == 0) != success {
		t.Fatalf("sync exit=%d: %s %s", code, out.String(), diag.String())
	}
	return out.Bytes()
}

func TestMailboxSyncAuthority(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/throwaway")
	t.Setenv("GITMOOT_ORG_ROLE", "")
	var out, diag bytes.Buffer
	if Run([]string{"mailbox", "capabilities", "--json", "--home", home}, &out, &diag) != 0 {
		t.Fatal(diag.String())
	}
	var cap struct {
		Mailbox       int
		Version, Home string
	}
	if json.Unmarshal(out.Bytes(), &cap) != nil || cap.Mailbox != 1 || cap.Home != config.PathsForHome(home).Home || cap.Version == "" {
		t.Fatal(out.String())
	}
	if _, err := os.Stat(cap.Home); !os.IsNotExist(err) {
		t.Fatalf("probe initialized home: %v", err)
	}
	const input = `{"v":1,"host":"h","socket":"/tmp/throwaway","agents":[{"id":"a","session":"s","name":"artist","kind":"omp","pane":"w1:p2","state":"live"}]}`
	got := mailboxProtocol(t, home, input, true)
	if !bytes.Equal(got, mailboxProtocol(t, home, input, true)) {
		t.Fatal("replay changed response")
	}
	for _, bad := range []string{input + input, strings.Replace(input, `"live"`, `"dead"`, 1), `{"v":1,"host":"h","socket":"/tmp/throwaway"}`, strings.Replace(input, `"s"`, `"a/b"`, 1)} {
		mailboxProtocol(t, home, bad, false)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	t.Setenv("HOME", home)
	out.Reset()
	if Run([]string{"message", "--help"}, &out, &diag) != 0 || !strings.Contains(out.String(), "message send") {
		t.Fatalf("mailbox help: %s %s", out.String(), diag.String())
	}
	for _, args := range [][]string{{"message", "directive", "send", "--to", "seat", "do it"}, {"review", "request", "--org-role", "owner"}, {"pr", "merge"}, {"org", "init"}, {"mailbox", "sync", "--json"}} {
		diag.Reset()
		if Run(append(args, "--home", home), io.Discard, &diag) == 0 || !strings.Contains(diag.String(), "mail-only") {
			t.Errorf("%v: %s", args, diag.String())
		}
	}
	if _, err := os.Stat(config.PathsForHome(home).ConfigFile); !os.IsNotExist(err) {
		t.Fatalf("unexpected org config: %v", err)
	}
}

func TestMailboxOMPRegistrationFollowsReceiver(t *testing.T) {
	// Leave room for the registry under the Unix socket path limit.
	home, err := os.MkdirTemp("/tmp", "gm-inbox-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	t.Setenv("GITMOOT_ORG_ROLE", "")
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("HERDR_SOCKET_PATH", mailboxTestSocket)
	const input = `{"v":1,"host":"h","socket":"/run/test/herdr.sock","agents":[
		{"id":"a","session":"1","name":"anna","kind":"omp","pane":"pane-a","state":"live"},
		{"id":"b","session":"1","name":"bert","kind":"omp","pane":"pane-b","state":"live"},
		{"id":"c","session":"1","name":"chris","kind":"omp","pane":"pane-c","state":"asleep"}]}`
	check := func(inbox string, waiting int) {
		t.Helper()
		t.Setenv("HERDR_PANE_ID", "")
		got := mailboxProtocol(t, home, input, true)
		var result struct {
			Mailboxes []struct {
				Inbox   string
				Waiting int
			}
		}
		if err := json.Unmarshal(got, &result); err != nil || len(result.Mailboxes) != 3 ||
			result.Mailboxes[0].Inbox != "unregistered" || result.Mailboxes[1].Inbox != inbox ||
			result.Mailboxes[1].Waiting != waiting || result.Mailboxes[2].Inbox != "" {
			t.Fatalf("sync: %s (%v)", got, err)
		}
		inMailboxPane(t, "a")
		peers := messageOK(t, home, "peers")
		if strings.Contains(peers, "bert  omp  live  OMP inbox add-on not registered") != (inbox != "") {
			t.Fatalf("peers: %s", peers)
		}
	}
	check("unregistered", 0)
	out := messageOK(t, home, "send", "bert", "Which colour?")
	if !strings.Contains(out, "notification=queued") || !strings.Contains(out, "OMP inbox add-on is not registered") {
		t.Fatalf("send: %s", out)
	}
	check("unregistered", 1)
	dir := config.PathsForHome(home).OMPRuntimeDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	endpoint := filepath.Join(dir, "b.sock")
	listener, err := net.Listen("unix", endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(endpoint, 0600); err != nil {
		t.Fatal(err)
	}
	register := func(socket string) {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"version": 1, "pid": os.Getpid(), "endpoint": endpoint, "generation": 1,
			"runtimeId": "bert", "sessionId": "s", "herdrPaneId": "pane-b", "herdrSocket": socket,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "b.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	register("/another/socket")
	check("unregistered", 1)
	register(mailboxTestSocket)
	check("", 1)
	inMailboxPane(t, "b")
	inbox := mailboxTestInbox(t, home)
	if len(inbox) != 1 || inbox[0].Body != "Which colour?" {
		t.Fatalf("waiting mail changed: %+v", inbox)
	}
	reply := mailboxTestMessage(t, messageOK(t, home, "reply", fmt.Sprint(inbox[0].ID), "Yellow.", "--json"))
	if reply.RecipientState != "live" || !strings.Contains(reply.Notice, "anna is live but its OMP inbox add-on is not registered") {
		t.Fatalf("reply: %+v", reply)
	}
}

func TestMailboxDiagnosticWithUnreadableDatabase(t *testing.T) {
	home := t.TempDir()
	inMailboxPane(t, "unknown")
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(paths.Home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Database, []byte("not a database"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	if Run([]string{"config", "path", "--home", home}, &out, &diag) != 0 || !strings.Contains(out.String(), paths.ConfigFile) {
		t.Fatalf("config path: %s %s", out.String(), diag.String())
	}
}

func TestMailboxPendingSharesDeliveryClaim(t *testing.T) {
	home := t.TempDir()
	seedEmptyStore(t, home)
	mailboxTestSync(t, home, mailboxTestAgent("a", "writer"), mailboxTestAgent("b", "reader"))
	inMailboxPane(t, "a")
	messageOK(t, home, "send", "reader", "A note for the next turn.")
	inMailboxPane(t, "b")
	previous := turnHookInput
	defer func() { turnHookInput = previous }()
	for i := range 2 {
		turnHookInput = strings.NewReader(`{}`)
		got := messageOK(t, home, "pending", "--claim", "--hook", "UserPromptSubmit", "--runtime", "codex")
		if i == 0 && !strings.Contains(got, "A note for the next turn.") || i == 1 && got != "" {
			t.Fatalf("hook %d: %s", i, got)
		}
	}
}

func TestMailboxSyncRegisteredSeat(t *testing.T) {
	home := handoffTestConfigHome(t)
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/throwaway")
	configFile := config.PathsForHome(home).ConfigFile
	original := []byte("[org.roles.\"owner\"]\nscope=[\"*\"]\npane=\"agent:registered\"\n")
	if err := os.WriteFile(configFile, original, 0600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(bin, "herdr"), []byte(`#!/bin/sh
[ "$HERDR_SOCKET_PATH" = /tmp/throwaway-two ] && [ "$*" = 'agent list' ] || exit 1
echo '{"result":{"agents":[{"name":"registered","pane_id":"w1:p1","agent":"omp"}]}}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	const input = `{"v":1,"host":"h","socket":"/tmp/throwaway-two","agents":[{"id":"a","session":"s","name":"other","kind":"omp","pane":"w1:p1","state":"live"},{"id":"b","session":"s","name":"owner","kind":"omp","pane":"w1:p2","state":"live"}]}`
	var result struct {
		Mailboxes []struct {
			ID, Address string
			Seat        bool
		}
	}
	got := mailboxProtocol(t, home, input, true)
	if json.Unmarshal(got, &result) != nil || len(result.Mailboxes) != 2 || !result.Mailboxes[0].Seat || result.Mailboxes[0].Address != "owner" || result.Mailboxes[1].Seat || result.Mailboxes[1].Address != "owner-2" {
		t.Fatalf("seat resolution: %s", got)
	}
	mailboxProtocol(t, home, strings.Replace(input, "throwaway-two", "throwaway-three", 1), false)
	if data, err := os.ReadFile(configFile); err != nil || !bytes.Equal(data, original) {
		t.Fatalf("config changed: %v", err)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/throwaway-two")
	var diag bytes.Buffer
	if Run([]string{"review", "request", "--org-role", "owner", "--home=" + home}, io.Discard, &diag) == 0 || !strings.Contains(diag.String(), "mail-only") {
		t.Fatalf("failed sync lost the binding: %s", diag.String())
	}
}
