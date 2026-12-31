package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
)

type handoffTestResult struct {
	ID         int64  `json:"id"`
	ThreadID   int64  `json:"thread_id"`
	ReplyTo    int64  `json:"reply_to"`
	Sender     string `json:"from"`
	Recipient  string `json:"to"`
	Body       string `json:"message"`
	WorkflowID string `json:"campaign"`
	Status     string `json:"notification_status"`
	Kind       string `json:"kind"`
	Lifecycle  string `json:"lifecycle"`
}

func handoffTestConfigHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	body := `[org.roles."owner"]
scope=["*"]
[org.roles."coord"]
parent="owner"
scope=["*"]
[org.roles."worker-a"]
parent="coord"
scope=["synthetic/a"]
[org.roles."worker-b"]
parent="coord"
scope=["synthetic/b"]
[org.roles."outsider"]
parent="owner"
scope=["synthetic/c"]
`
	if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func handoffTestHome(t *testing.T) string {
	t.Helper()
	home := handoffTestConfigHome(t)
	seedEmptyStore(t, home)
	return home
}

func handoffCLI(t *testing.T, home, role string, args ...string) []byte {
	t.Helper()
	var out, diag bytes.Buffer
	command := append([]string{"message", "handoff"}, args...)
	command = append(command, "--role", role, "--home", home, "--json")
	if code := Run(command, &out, &diag); code != 0 {
		t.Fatalf("%v exit=%d: %s", args, code, diag.String())
	}
	return out.Bytes()
}

func TestMessageHandoffHelpAndValidationSaveNothing(t *testing.T) {
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("GITMOOT_ORG_ROLE", "")

	helpCases := []struct {
		name string
		args func(home, help string) []string
	}{
		{"root", func(home, help string) []string {
			return []string{"handoff", help}
		}},
		{"send", func(home, help string) []string {
			return []string{"handoff", "send", "worker-b", help, "--role", "worker-a", "--home", home}
		}},
		{"accept", func(home, help string) []string {
			return []string{"handoff", "accept", "1", help, "--role", "worker-b", "--home", home}
		}},
		{"done", func(home, help string) []string {
			return []string{"handoff", "done", help, "--role", "worker-b", "--home", home}
		}},
		{"cancel", func(home, help string) []string {
			return []string{"handoff", "cancel", "1", "--role", "worker-a", "--home", home, help}
		}},
		{"update", func(home, help string) []string {
			return []string{"handoff", "update", "1", help, "--role", "worker-b", "--home", home}
		}},
		{"wait", func(home, help string) []string {
			return []string{"handoff", "wait", "1", "waiting", "--until", help, "--role", "worker-b", "--home", home}
		}},
		{"blocked", func(home, help string) []string {
			return []string{"handoff", "blocked", "1", help, "--role", "worker-b", "--home", home}
		}},
	}
	for _, tc := range helpCases {
		for _, help := range []string{"-h", "-help", "--help"} {
			t.Run(tc.name+help, func(t *testing.T) {
				home := handoffTestConfigHome(t)
				var out, diag bytes.Buffer
				code := Run(append([]string{"message"}, tc.args(home, help)...), &out, &diag)
				_, statErr := os.Stat(config.PathsForHome(home).Database)
				if code != 0 || !strings.Contains(out.String(), "gitmoot message handoff send ROLE") {
					t.Fatalf("exit=%d, want 0 with usage on stdout; stdout=%q stderr=%q", code, out.String(), diag.String())
				}
				if !os.IsNotExist(statErr) {
					t.Fatalf("help opened or created database: stat err=%v", statErr)
				}
			})
		}
	}

	home := handoffTestHome(t)
	invalidCases := []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{"unknown-subcommand", []string{"handoff", "bogus", "--home", home}, 2, "unknown message handoff command"},
		{"send-flag-like-text", []string{"handoff", "send", "worker-b", "-x", "--role", "worker-a", "--home", home}, 2, "looks like a flag"},
		{"update-flag-like-text", []string{"handoff", "update", "1", "--json", "--role", "worker-b", "--home", home}, 2, "looks like a flag"},
		{"wait-flag-like-text", []string{"handoff", "wait", "1", "-x", "--until", "2027-01-02T15:04:05Z", "--role", "worker-b", "--home", home}, 2, "looks like a flag"},
		{"blocked-flag-like-text", []string{"handoff", "blocked", "1", "-x", "--role", "worker-b", "--home", home}, 2, "looks like a flag"},
		{"wait-missing-until", []string{"handoff", "wait", "1", "waiting on fixture", "--role", "worker-b", "--home", home}, 2, "requires --until RFC3339"},
		{"wait-bad-until", []string{"handoff", "wait", "1", "waiting on fixture", "--until", "2027-01-02", "--role", "worker-b", "--home", home}, 2, "expected RFC3339"},
		{"update-bad-until", []string{"handoff", "update", "1", "progress note", "--until", "tomorrow", "--role", "worker-b", "--home", home}, 2, "expected RFC3339"},
		{"blocked-bad-until", []string{"handoff", "blocked", "1", "missing fixture", "--until", "not-a-time", "--role", "worker-b", "--home", home}, 2, "expected RFC3339"},
		{"invalid-id-zero", []string{"handoff", "accept", "0", "--role", "worker-b", "--home", home}, 2, "invalid message ID"},
		{"invalid-id-text", []string{"handoff", "done", "abc", "--role", "worker-b", "--home", home}, 2, "invalid message ID"},
		{"empty-text", []string{"handoff", "send", "worker-b", "   ", "--role", "worker-a", "--home", home}, 2, "non-empty text"},
		{"invalid-campaign", []string{"handoff", "send", "worker-b", "handoff text", "--campaign", "bad label!", "--role", "worker-a", "--home", home}, 2, ""},
		{"unknown-recipient", []string{"handoff", "send", "ghost", "handoff text", "--role", "worker-a", "--home", home}, 1, "unknown recipient role"},
		{"self-recipient", []string{"handoff", "send", "worker-a", "handoff text", "--role", "worker-a", "--home", home}, 1, "distinct recipient"},
		{"unknown-acting-role", []string{"handoff", "send", "worker-b", "handoff text", "--role", "ghost", "--home", home}, 1, "unknown role"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			var out, diag bytes.Buffer
			code := Run(append([]string{"message"}, tc.args...), &out, &diag)
			if code != tc.wantCode {
				t.Fatalf("exit=%d, want %d; stdout=%q stderr=%q", code, tc.wantCode, out.String(), diag.String())
			}
			if tc.wantErr != "" && !strings.Contains(diag.String(), tc.wantErr) {
				t.Fatalf("stderr=%q, want substring %q", diag.String(), tc.wantErr)
			}
		})
	}
	messages, wakes := messageHelpStoreCounts(t, home)
	if messages != 0 || wakes != 0 {
		t.Fatalf("invalid commands saved %d messages and %d wakes", messages, wakes)
	}
}

func TestMessageHandoffHubClientRejectedWithoutLocalWrites(t *testing.T) {
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("GITMOOT_ORG_ROLE", "")

	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := `[client]
hub = "https://127.0.0.1:1"
certs = "/synthetic/certs"
name = "remote-worker"
role = "worker-a"
`
	if err := os.WriteFile(paths.ConfigFile, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	localOnly := [][]string{
		{"message", "handoff", "send", "worker-b", "handoff text", "--role", "worker-a", "--home", home},
		{"message", "handoff", "cancel", "1", "--role", "worker-a", "--home", home},
	}
	for _, cmd := range localOnly {
		var out, diag bytes.Buffer
		code := Run(cmd, &out, &diag)
		if code != 1 || !strings.Contains(diag.String(), errHubClientHome.Error()) {
			t.Fatalf("%v: exit=%d stderr=%q, want 1 with hub client refusal", cmd, code, diag.String())
		}
	}
	routed := [][]string{
		{"message", "handoff", "accept", "1", "--role", "worker-b", "--home", home},
		{"message", "handoff", "refused", "1", "outside scope", "--role", "worker-b", "--home", home},
		{"message", "handoff", "done", "1", "--role", "worker-b", "--home", home},
		{"message", "handoff", "update", "1", "working", "--role", "worker-b", "--home", home},
		{"message", "handoff", "wait", "1", "waiting", "--until", "2027-01-02T15:04:05Z", "--role", "worker-b", "--home", home},
		{"message", "handoff", "blocked", "1", "blocked", "--role", "worker-b", "--home", home},
	}
	for _, cmd := range routed {
		var out, diag bytes.Buffer
		code := Run(cmd, &out, &diag)
		if code != 1 || !strings.Contains(diag.String(), "hub client:") {
			t.Fatalf("%v: exit=%d stderr=%q, want 1 from hub client routing", cmd, code, diag.String())
		}
	}
	for _, forbidden := range []string{paths.Database, paths.Logs, paths.Workspaces, paths.Evals, paths.ArtifactBlobs} {
		if _, err := os.Stat(forbidden); !os.IsNotExist(err) {
			t.Fatalf("hub client refusal wrote local path %s (stat err=%v)", forbidden, err)
		}
	}
}

func TestMessageHandoffPeerLifecycleAndAuthority(t *testing.T) {
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("GITMOOT_ORG_ROLE", "")

	home := handoffTestHome(t)
	var sent handoffTestResult
	if err := json.Unmarshal(handoffCLI(t, home, "worker-a", "send", "worker-b", "Take over synthetic check"), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Kind != "handoff" || sent.Sender != "worker-a" || sent.Recipient != "worker-b" || sent.ThreadID != sent.ID || sent.Status != "queued" {
		t.Fatalf("unexpected sent handoff: %+v", sent)
	}
	idStr := fmt.Sprint(sent.ID)

	// No sender bypass: sender cannot accept, update, wait, block or complete.
	for _, args := range [][]string{
		{"accept", idStr},
		{"update", idStr, "sender update"},
		{"wait", idStr, "sender wait", "--until", "2027-01-02T15:04:05Z"},
		{"blocked", idStr, "sender blocked"},
		{"done", idStr},
	} {
		var out, diag bytes.Buffer
		cmd := append([]string{"message", "handoff"}, args...)
		cmd = append(cmd, "--role", "worker-a", "--home", home)
		if code := Run(cmd, &out, &diag); code == 0 {
			t.Fatalf("sender bypass succeeded for %v: stdout=%q", args, out.String())
		}
	}

	// Recipient cannot cancel; outsider cannot act at all.
	for _, tc := range []struct {
		role string
		args []string
	}{
		{"worker-b", []string{"cancel", idStr}},
		{"outsider", []string{"accept", idStr}},
		{"outsider", []string{"update", idStr, "outsider update"}},
		{"outsider", []string{"done", idStr}},
		{"outsider", []string{"cancel", idStr}},
	} {
		var out, diag bytes.Buffer
		cmd := append([]string{"message", "handoff"}, tc.args...)
		cmd = append(cmd, "--role", tc.role, "--home", home)
		if code := Run(cmd, &out, &diag); code == 0 {
			t.Fatalf("unauthorized %s %v succeeded: stdout=%q", tc.role, tc.args, out.String())
		}
	}

	// Recipient drives accept -> update -> wait -> blocked -> done; explicit responses go to original sender.
	for _, args := range [][]string{
		{"accept", idStr},
		{"update", idStr, "Started synthetic verification"},
		{"wait", idStr, "Waiting on synthetic fixture", "--until", time.Now().Add(time.Hour).Format(time.RFC3339)},
		{"blocked", idStr, "Missing synthetic input", "--until", time.Now().Add(2 * time.Hour).Format(time.RFC3339)},
		{"done", idStr},
	} {
		var res handoffTestResult
		if err := json.Unmarshal(handoffCLI(t, home, "worker-b", args...), &res); err != nil {
			t.Fatalf("%v: decode JSON: %v", args, err)
		}
		if res.ThreadID != sent.ID || res.Sender != "worker-b" || res.Recipient != "worker-a" {
			t.Fatalf("%v: unexpected response routing: %+v", args, res)
		}
	}

	// Sender cancels a second open peer handoff.
	var second handoffTestResult
	if err := json.Unmarshal(handoffCLI(t, home, "worker-a", "send", "worker-b", "Second synthetic handoff"), &second); err != nil {
		t.Fatal(err)
	}
	var cancelled handoffTestResult
	if err := json.Unmarshal(handoffCLI(t, home, "worker-a", "cancel", fmt.Sprint(second.ID)), &cancelled); err != nil {
		t.Fatal(err)
	}
	if cancelled.ThreadID != second.ID || cancelled.Sender != "worker-a" || cancelled.Recipient != "worker-b" {
		t.Fatalf("unexpected cancel result: %+v", cancelled)
	}
}

func TestMessageHandoffDirectiveStatusUpdatesAndPeerOnlyVerbs(t *testing.T) {
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("GITMOOT_ORG_ROLE", "")

	home := handoffTestHome(t)
	var out, diag bytes.Buffer
	if code := Run([]string{"message", "directive", "send", "--to", "worker-a", "--role", "coord", "--home", home, "--json", "Verify synthetic build"}, &out, &diag); code != 0 {
		t.Fatalf("directive send exit=%d: %s", code, diag.String())
	}
	var directive handoffTestResult
	if err := json.Unmarshal(out.Bytes(), &directive); err != nil {
		t.Fatal(err)
	}
	idStr := fmt.Sprint(directive.ID)

	// done and cancel are peer-only and must reject directives.
	for _, tc := range []struct {
		role   string
		action string
	}{
		{"worker-a", "done"},
		{"coord", "cancel"},
	} {
		out.Reset()
		diag.Reset()
		if code := Run([]string{"message", "handoff", tc.action, idStr, "--role", tc.role, "--home", home}, &out, &diag); code == 0 {
			t.Fatalf("peer-only verb %s succeeded on directive %d: %s", tc.action, directive.ID, out.String())
		}
	}

	// Recipient acks directive via existing verb, then sends update/wait/blocked via handoff.
	out.Reset()
	diag.Reset()
	if code := Run([]string{"message", "directive", "ack", idStr, "--role", "worker-a", "--home", home}, &out, &diag); code != 0 {
		t.Fatalf("directive ack exit=%d: %s", code, diag.String())
	}
	for _, args := range [][]string{
		{"accept", idStr},
		{"update", idStr, "Halfway through synthetic build"},
		{"wait", idStr, "Waiting on synthetic fixture", "--until", time.Now().Add(time.Hour).Format(time.RFC3339)},
		{"blocked", idStr, "Synthetic dependency missing"},
	} {
		var res handoffTestResult
		if err := json.Unmarshal(handoffCLI(t, home, "worker-a", args...), &res); err != nil {
			t.Fatalf("%v: decode JSON: %v", args, err)
		}
		if res.ThreadID != directive.ID || res.Sender != "worker-a" || res.Recipient != "coord" {
			t.Fatalf("%v: unexpected directive status update result: %+v", args, res)
		}
	}

	// Sender cannot bypass recipient-only status updates on a directive.
	out.Reset()
	diag.Reset()
	if code := Run([]string{"message", "handoff", "update", idStr, "sender note", "--role", "coord", "--home", home}, &out, &diag); code == 0 {
		t.Fatalf("sender update on directive succeeded: %s", out.String())
	}
}

func TestMessageHandoffOrdinaryMailStaysUntrackedAndEnvRoleWorks(t *testing.T) {
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("GITMOOT_ORG_ROLE", "")

	home := handoffTestHome(t)
	var plain handoffTestResult
	if err := json.Unmarshal(messageCLI(t, home, "worker-a", "send", "worker-b", "Plain synthetic note"), &plain); err != nil {
		t.Fatal(err)
	}
	if plain.Kind != "message" {
		t.Fatalf("ordinary mail kind=%q, want message", plain.Kind)
	}

	// Ordinary mail never opts into handoff tracking.
	var out, diag bytes.Buffer
	if code := Run([]string{"message", "handoff", "accept", fmt.Sprint(plain.ID), "--role", "worker-b", "--home", home}, &out, &diag); code == 0 {
		t.Fatalf("handoff accept succeeded on ordinary mail: %s", out.String())
	}

	// Acting role resolves from GITMOOT_ORG_ROLE when --role is omitted.
	t.Setenv("GITMOOT_ORG_ROLE", "worker-a")
	out.Reset()
	diag.Reset()
	if code := Run([]string{"message", "handoff", "send", "worker-b", "Env role handoff", "--home", home, "--json"}, &out, &diag); code != 0 {
		t.Fatalf("env role handoff send exit=%d: %s", code, diag.String())
	}
	var envSent handoffTestResult
	if err := json.Unmarshal(out.Bytes(), &envSent); err != nil {
		t.Fatal(err)
	}
	if envSent.Kind != "handoff" || envSent.Sender != "worker-a" || envSent.Recipient != "worker-b" {
		t.Fatalf("unexpected env-role handoff: %+v", envSent)
	}
}
