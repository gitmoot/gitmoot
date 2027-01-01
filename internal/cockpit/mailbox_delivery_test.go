package cockpit

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/agyaddon"
)

var idleTestAgent = IdleAgent{Pane: testPane, Kind: "omp", ID: "term_1", Session: "3"}

func TestDeliverIdleOMPChecksTheAgent(t *testing.T) {
	const same = `"pane_id":"w1:p1","mailbox":{"id":"term_1","session":"3"}`
	for _, tc := range []struct {
		name, agent, receipt string
		claimErr             error
		claimed              bool
		requests             int
		delivered, uncertain bool
	}{
		{name: "same agent", agent: same, receipt: `"status":"accepted","mode":"idle"`, claimed: true, requests: 1, delivered: true},
		{name: "verified prompt", agent: `"pane_id":"w1:p1","mailbox":{"id":"term_1","session":"3","ready":true}`, receipt: `"status":"accepted","mode":"idle"`, claimed: true, requests: 1, delivered: true},
		{name: "busy", agent: same, receipt: `"status":"deferred","reason":"busy"`, claimed: true, requests: 1},
		{name: "no receipt", agent: same, claimed: true, requests: 1, uncertain: true},
		{name: "claim lost", agent: same, claimErr: errors.New("gone"), claimed: true},
		{name: "other agent", agent: `"pane_id":"w1:p1","mailbox":{"id":"term_10","session":"3"}`},
		{name: "other session", agent: `"pane_id":"w1:p1","mailbox":{"id":"term_1","session":"31"}`},
		{name: "session not reported", agent: `"pane_id":"w1:p1","terminal_id":"term_1"`},
		{name: "asleep", agent: same + `,"hibernated":true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newOMPRegistry(t)
			addon := startFakeOMPAddon(t, dir, "runtime", testPID, func(id string) string {
				if tc.receipt == "" {
					return ""
				}
				return fmt.Sprintf(`{"v":1,"id":%q,%s}`, id, tc.receipt)
			})
			processes := paneProcesses(t, testPane, testPID)
			client := herdrClient{run: func(ctx context.Context, args ...string) (string, error) {
				if strings.Join(args, " ") == "agent get "+testPane {
					return `{"id":"x","result":{"agent":{` + tc.agent + `}}}`, nil
				}
				return processes.run(ctx, args...)
			}}
			claimed := false
			delivered, uncertain, err := (&Cockpit{client: client, ompRuntimeDir: dir}).DeliverIdle(context.Background(), idleTestAgent,
				Notification{Prompt: "hello", MessageIDs: []string{"7"}}, func(context.Context) error { claimed = true; return tc.claimErr })
			_, requests := addon.seen()
			if delivered != tc.delivered || uncertain != tc.uncertain || (err == nil) != tc.delivered || claimed != tc.claimed || len(requests) != tc.requests {
				t.Fatalf("delivered=%v uncertain=%v err=%v claimed=%v requests=%v", delivered, uncertain, err, claimed, requests)
			}
			if len(requests) == 1 && (requests[0]["mailboxReadyAtMs"] != nil) != (tc.name == "verified prompt") {
				t.Fatalf("unexpected prompt observation: %v", requests[0])
			}
			if len(requests) == 1 && requests[0]["method"] != "deliver_idle" {
				t.Fatalf("method = %v; a busy agent could take it into its turn", requests[0]["method"])
			}
		})
	}
}

func TestDeliverIdleAgyLeavesARunningTurnAlone(t *testing.T) {
	for _, tc := range []struct {
		state string
		sent  bool
	}{{"RUN_STATE_IDLE", true}, {"RUN_STATE_RUNNING", false}} {
		t.Run(tc.state, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"id":"conversation","state":{"runState":%q}}`, tc.state)
			}))
			defer srv.Close()
			sent := false
			deps := agyNotifyDeps{sendMessage: func(context.Context, string, string, string, string, string) agySendResult {
				sent = true
				return agySendResult{stdout: []byte(`{"response":{"sendMessage":{"recipientId":"conversation"}}}`)}
			}}
			delivered, uncertain, err := deliverAgyNotification(context.Background(), agyaddon.Registration{
				LSAddress: strings.TrimPrefix(srv.URL, "http://"), CSRFToken: "token", ConversationID: "conversation",
			}, false, Notification{Prompt: "hello", IdleOnly: true}, func(context.Context) error { return nil }, deps)
			if sent != tc.sent || delivered != tc.sent || uncertain || (err == nil) != tc.sent {
				t.Fatalf("sent=%v delivered=%v uncertain=%v err=%v", sent, delivered, uncertain, err)
			}
		})
	}
}

func TestDeliverIdleReadsHerdrsAnswer(t *testing.T) {
	const delivered, deferred, refused, uncertain = "delivered", "deferred", "refused", "uncertain"
	for _, tc := range []struct {
		name, script, want string
	}{
		{"delivered", `echo '{"delivered":true}'`, delivered},
		{"busy", `echo '{"delivered":false,"retry":true,"reason":"working"}'; exit 1`, deferred},
		{"other agent", `echo '{"delivered":false,"retry":false,"reason":"other_agent"}'; exit 1`, refused},
		{"unconfirmed", `echo '{"delivered":null,"reason":"unconfirmed"}'; exit 1`, uncertain},
		{"no retry given", `echo '{"delivered":false}'; exit 1`, uncertain},
		{"died without an answer", `exit 1`, uncertain},
		{"command unknown", `echo 'usage: herdr agent' >&2; exit 2`, deferred},
		{"method unknown", `echo '{"id":"x","error":{"code":"unknown_method","message":"m"}}' >&2; exit 1`, deferred},
		{"server gone", `echo '{"id":"x","error":{"code":"server_not_running","message":"m"}}' >&2; exit 1`, deferred},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "herdr")
			script := "#!/bin/sh\n{ echo \"$HERDR_SOCKET_PATH\"; echo \"$*\"; cat; } > '" + dir + "/call'\n" + tc.script + "\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HERDR_SOCKET_PATH", "/tmp/example/other.sock")
			agent := idleTestAgent
			agent.Kind = "claude"
			ok, unknown, err := New(Options{HerdrBin: bin, Socket: "/tmp/example/own.sock"}).DeliverIdle(context.Background(), agent,
				Notification{Prompt: "hello"}, func(context.Context) error { return nil })
			var deferral *NotificationDeferred
			var refusal *NotificationRefused
			got := "error without an outcome"
			switch {
			case ok:
				got = delivered
			case unknown:
				got = uncertain
			case errors.As(err, &refusal):
				got = refused
			case errors.As(err, &deferral):
				got = deferred
			}
			if got != tc.want {
				t.Fatalf("outcome = %s (%v), want %s", got, err, tc.want)
			}
			call, err := os.ReadFile(filepath.Join(dir, "call"))
			want := "/tmp/example/own.sock\nagent deliver w1:p1 --text-file - --expect term_1/3 --json\nhello"
			if err != nil || string(call) != want {
				t.Fatalf("call = %q, %v; want %q", call, err, want)
			}
		})
	}
}
