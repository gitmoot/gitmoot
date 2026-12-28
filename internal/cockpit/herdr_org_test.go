package cockpit

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/org"
)

func TestHerdrOrgProviderSnapshotMapping(t *testing.T) {
	observed := time.Date(2026, 7, 22, 8, 0, 0, 0, time.UTC)
	run := func(_ context.Context, args ...string) (string, error) {
		if strings.Join(args, " ") != "api snapshot" {
			t.Fatalf("args = %v", args)
		}
		return `{"result":{"snapshot":{"version":"0.7.5","panes":[
	{"pane_id":"w1:p1","label":"owner","agent":"claude","agent_status":"working","terminal_title":"✳ Owner task","terminal_title_stripped":"Owner task","turn":2,"last_completed_turn":{"turn":1,"turn_epoch":1785163074397066532,"completed_unix_ms":1785163510704}},
{"pane_id":"w1:p2","label":"review","agent_status":"blocked"},
{"pane_id":"w1:p3","label":"done","agent_status":"done"},
	{"pane_id":"w1:p4","label":"idle","agent":"codex","agent_status":"idle","terminal_title":"Idle task","turn":0},
{"pane_id":"w1:p5","label":"future","agent_status":"paused"},
{"pane_id":"w1:p6","label":"duplicate","agent_status":"working"},
{"pane_id":"w1:p7","label":"duplicate","agent_status":"idle"},
{"pane_id":"w1:p8","label":"claude","agent_status":"working"},
{"pane_id":"w1:p9","label":" whitespace-label ","agent_status":"working"},
{"pane_id":"w1:p10","label":"whitespace-status","agent_status":" working "},
{"pane_id":"w1:p11","label":"pending-working","agent_status":"working","input_pending":true},
{"pane_id":"w1:p12","label":"pending-idle","agent_status":"idle","input_pending":true},
{"pane_id":"w1:p13","label":"pending-unknown","agent_status":"unknown","input_pending":true}
]}}}`, nil
	}
	provider := newHerdrOrgProvider(snapshotWithRegisteredPanes(t, run), []config.OrgRole{
		{Name: "owner", Pane: "owner"}, {Name: "review", Pane: "review"}, {Name: "done", Pane: "done"},
		{Name: "idle", Pane: "idle"}, {Name: "future", Pane: "future"}, {Name: "duplicate", Pane: "duplicate"},
		{Name: "missing", Pane: "missing"}, {Name: "whitespace-label", Pane: "whitespace-label"},
		{Name: "whitespace-status", Pane: "whitespace-status"}, {Name: "pending-working", Pane: "pending-working"},
		{Name: "pending-idle", Pane: "pending-idle"}, {Name: "pending-unknown", Pane: "pending-unknown"},
	}, func() time.Time { return observed })
	snapshot, err := provider.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	if snapshot.ProviderVersion != "0.7.5" || !snapshot.ObservedAt.Equal(observed) {
		t.Fatalf("snapshot metadata = %+v", snapshot)
	}
	wants := map[string]org.LifecycleState{
		"owner": org.StateWorking, "review": org.StateBlocked, "done": org.StateIdle,
		"idle": org.StateIdle, "future": org.StateUnknown, "duplicate": org.StateUnknown,
		"missing": org.StateUnknown, "whitespace-label": org.StateUnknown, "whitespace-status": org.StateUnknown,
		"pending-working": org.StateInputPending, "pending-idle": org.StateInputPending, "pending-unknown": org.StateInputPending,
	}
	for role, want := range wants {
		if got := snapshot.States[role].State; got != want {
			t.Errorf("state[%s] = %q, want %q (%+v)", role, got, want, snapshot.States[role])
		}
	}
	if _, inferred := snapshot.States["claude"]; inferred {
		t.Fatal("provider inferred a runtime label that was not a configured role")
	}
	ownerSession, ok := snapshot.Sessions["owner"]
	if !ok || ownerSession.PaneID != "w1:p1" || ownerSession.Agent != "claude" ||
		ownerSession.TaskTitle != "Owner task" || ownerSession.CurrentTurn == nil || *ownerSession.CurrentTurn != 2 {
		t.Fatalf("owner session = %+v, present=%t", ownerSession, ok)
	}
	idleSession, ok := snapshot.Sessions["idle"]
	if !ok || idleSession.CurrentTurn == nil || *idleSession.CurrentTurn != 0 || idleSession.TaskTitle != "Idle task" {
		t.Fatalf("idle session = %+v, present=%t", idleSession, ok)
	}
	for _, role := range []string{"review", "done", "future", "duplicate", "missing"} {
		if session, present := snapshot.Sessions[role]; present {
			t.Errorf("session[%s] = %+v, want absent", role, session)
		}
	}
	ownerActivity := snapshot.States["owner"].Activity
	if ownerActivity == nil {
		t.Fatal("owner activity is absent")
	}
	if ownerActivity.Turn != 1 || ownerActivity.TurnEpoch != 1785163074397066532 ||
		!ownerActivity.CompletedAt.Equal(time.UnixMilli(1785163510704).UTC()) {
		t.Errorf("owner activity = %+v", ownerActivity)
	}
	for _, role := range []string{"review", "done", "idle", "future", "duplicate", "missing"} {
		if activity := snapshot.States[role].Activity; activity != nil {
			t.Errorf("activity[%s] = %+v, want absent", role, activity)
		}
	}
}

func TestHerdrOrgProviderPresenceWakePaneBindingParity(t *testing.T) {
	const panes = `[
{"pane_id":"w1:p1","label":"unique-label","agent_status":"working"},
{"pane_id":"w1:p2","label":"duplicate-label","agent_status":"idle"},
{"pane_id":"w1:p3","label":"duplicate-label","agent_status":"blocked"},
{"pane_id":"w1:p4","label":"literal-label","agent_status":"done"},
{"pane_id":"w1:p5","label":"empty-binding","agent_status":"working"},
{"pane_id":"w1:p6","label":"w1:p8","agent_status":"idle"},
{"pane_id":"w1:p7","label":"w1:p8","agent_status":"blocked"},
{"pane_id":"w1:p8","label":"id-target","agent_status":"working"}
]`
	run := func(_ context.Context, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "api snapshot":
			return `{"result":{"snapshot":{"version":"0.7.5","panes":` + panes + `}}}`, nil
		case "pane list":
			return `{"result":{"panes":` + panes + `}}`, nil
		case "agent list":
			return `{"result":{"agents":` + panes + `}}`, nil
		default:
			t.Fatalf("unexpected Herdr args: %v", args)
			return "", nil
		}
	}
	client := herdrClient{run: run}
	resolveWake := func(binding string) (string, bool) {
		paneID, ok := config.ResolveRolePaneBinding(context.Background(), binding, func(_ context.Context, label string) (string, bool) {
			resolved, found, err := client.resolvePaneByLabel(context.Background(), label)
			if err != nil {
				t.Fatal(err)
			}
			if !found {
				return "", false
			}
			return resolved, true
		})
		return paneID, ok
	}
	tests := []struct {
		name          string
		binding       string
		wantPane      string
		wantState     org.LifecycleState
		wantDetail    string
		wantOK        bool
		wantAmbiguous bool
	}{
		{name: "empty binding", binding: "", wantState: org.StateUnknown, wantDetail: "Herdr pane binding is unset"},
		{name: "binding matching one label", binding: "unique-label", wantPane: "w1:p1", wantState: org.StateWorking, wantOK: true},
		{name: "binding matching multiple labels", binding: "duplicate-label", wantState: org.StateUnknown, wantAmbiguous: true},
		{name: "literal pane id", binding: "w1:p4", wantPane: "w1:p4", wantState: org.StateIdle, wantOK: true},
		{name: "literal pane id precedes duplicate labels", binding: "w1:p8", wantPane: "w1:p8", wantState: org.StateWorking, wantOK: true},
		{name: "absent literal pane id", binding: "w9:p9", wantState: org.StateUnknown},
		{name: "binding matching nothing", binding: "missing-label", wantState: org.StateUnknown},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			snapshot, err := newHerdrOrgProvider(run, []config.OrgRole{{
				Name: "empty-binding", Pane: test.binding,
			}}, time.Now).Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			wakePane, wakeOK := resolveWake(test.binding)
			if wakePane != test.wantPane || wakeOK != test.wantOK {
				t.Fatalf("wake resolution = (%q, %t), want (%q, %t)", wakePane, wakeOK, test.wantPane, test.wantOK)
			}
			if got := snapshot.States["empty-binding"].State; got != test.wantState {
				t.Fatalf("presence state = %q, want %q; wake resolution = (%q, %t)", got, test.wantState, wakePane, wakeOK)
			}
			if got := snapshot.PaneBindings["empty-binding"].Ambiguous; got != test.wantAmbiguous {
				t.Fatalf("binding ambiguous = %t, want %t", got, test.wantAmbiguous)
			}
			if test.wantDetail != "" && snapshot.States["empty-binding"].Detail != test.wantDetail {
				t.Fatalf("presence detail = %q, want %q", snapshot.States["empty-binding"].Detail, test.wantDetail)
			}
			if (snapshot.States["empty-binding"].State != org.StateUnknown) != wakeOK {
				t.Fatalf("presence/wake parity: presence = %+v, wake resolution = (%q, %t)", snapshot.States["empty-binding"], wakePane, wakeOK)
			}
		})
	}
}

func TestHerdrOrgProviderSnapshotPaneBindings(t *testing.T) {
	run := func(_ context.Context, _ ...string) (string, error) {
		return `{"result":{"snapshot":{"version":"0.7.5","panes":[
{"pane_id":"w1:p1","label":"Gitmoot Idle","agent_status":"idle","last_completed_turn":{"turn":7,"turn_epoch":99,"completed_unix_ms":1785163510704}},
{"pane_id":"w1:p2","label":"Gitmoot Working","agent_status":"working"},
{"pane_id":"w1:p3","label":"Gitmoot Blocked","agent_status":"blocked"},
{"pane_id":"w1:p4","label":"Gitmoot Done","agent_status":"done"},
{"pane_id":"w1:p5","label":"literal-pane","agent_status":"working"},
{"pane_id":"w1:p6","label":"duplicate-label","agent_status":"idle"},
{"pane_id":"w1:p7","label":"duplicate-label","agent_status":"blocked"},
{"pane_id":"","label":"Empty A","agent_status":"blocked"},
{"pane_id":"","label":"Empty B","agent_status":"idle"},
{"pane_id":"w1:p8","label":"Gitmoot Pending","agent_status":"working","input_pending":true}
]}}}`, nil
	}
	provider := newHerdrOrgProvider(snapshotWithRegisteredPanes(t, run), []config.OrgRole{
		{Name: "idle-role", Pane: "Gitmoot Idle"},
		{Name: "working-role", Pane: "Gitmoot Working"},
		{Name: "blocked-role", Pane: "Gitmoot Blocked"},
		{Name: "done-role", Pane: "Gitmoot Done"},
		{Name: "pending-role", Pane: "Gitmoot Pending"},
		{Name: "literal-role", Pane: "w1:p5"},
		{Name: "missing-role", Pane: "missing-label"},
		{Name: "ambiguous-role", Pane: "duplicate-label"},
		// #1095 regression: a pane with an empty pane_id is not a resolvable
		// target (mirrors the wake resolver). It must NOT seed statusByPaneID[""]
		// and leak another empty-id pane's status; the bound role stays Unknown.
		{Name: "empty-id-role", Pane: "Empty A"},
	}, time.Now)

	snapshot, err := provider.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	wants := map[string]org.LifecycleState{
		"idle-role": org.StateIdle, "working-role": org.StateWorking,
		"blocked-role": org.StateBlocked, "done-role": org.StateIdle,
		"pending-role": org.StateInputPending,
		"literal-role": org.StateWorking, "missing-role": org.StateUnknown,
		"ambiguous-role": org.StateUnknown, "empty-id-role": org.StateUnknown,
	}
	for role, want := range wants {
		if got := snapshot.States[role].State; got != want {
			t.Errorf("state[%s] = %q, want %q (%+v)", role, got, want, snapshot.States[role])
		}
	}
	if got := snapshot.States["missing-role"].Detail; got != `no Herdr pane bound as "missing-label"` {
		t.Errorf("missing detail = %q", got)
	}
	if got := snapshot.States["ambiguous-role"].Detail; got != `multiple Herdr panes labeled "duplicate-label"` {
		t.Errorf("ambiguous detail = %q", got)
	}
	if got := snapshot.States["empty-id-role"].Detail; got != `no Herdr pane bound as "Empty A"` {
		t.Errorf("empty-id detail = %q", got)
	}
	if activity := snapshot.States["idle-role"].Activity; activity == nil ||
		activity.Turn != 7 || activity.TurnEpoch != 99 ||
		!activity.CompletedAt.Equal(time.UnixMilli(1785163510704).UTC()) {
		t.Errorf("idle-role activity = %+v", activity)
	}
	for _, role := range []string{"working-role", "blocked-role", "done-role", "literal-role", "missing-role", "ambiguous-role", "empty-id-role"} {
		if activity := snapshot.States[role].Activity; activity != nil {
			t.Errorf("activity[%s] = %+v, want absent", role, activity)
		}
	}
}

func TestHerdrOrgProviderSnapshotAbsentTurnIsOmitted(t *testing.T) {
	run := func(_ context.Context, _ ...string) (string, error) {
		return `{"result":{"snapshot":{"version":"0.7.5","panes":[
{"pane_id":"w1:p1","label":"owner","agent_status":"idle"}
]}}}`, nil
	}
	provider := newHerdrOrgProvider(snapshotWithRegisteredPanes(t, run), []config.OrgRole{{Name: "owner", Pane: "owner"}}, time.Now)
	snapshot, err := provider.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	state := snapshot.States["owner"]
	if state.State != org.StateIdle || state.Detail != "" {
		t.Fatalf("owner state = %+v", state)
	}
	if state.Activity != nil {
		t.Fatalf("owner activity = %+v, want absent", state.Activity)
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if got, want := string(encoded), `{"state":"idle"}`; got != want {
		t.Fatalf("encoded state = %s, want %s", got, want)
	}
}

func TestHerdrOrgProviderSnapshotPartialTurnIsAbsent(t *testing.T) {
	run := func(_ context.Context, _ ...string) (string, error) {
		return `{"result":{"snapshot":{"version":"0.7.5","panes":[
{"pane_id":"w1:p1","label":"owner","agent_status":"working","last_completed_turn":{"turn":1,"turn_epoch":2}}
]}}}`, nil
	}
	provider := newHerdrOrgProvider(snapshotWithRegisteredPanes(t, run), []config.OrgRole{{Name: "owner", Pane: "owner"}}, time.Now)
	snapshot, err := provider.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	if activity := snapshot.States["owner"].Activity; activity != nil {
		t.Fatalf("owner activity = %+v, want absent for incomplete turn", activity)
	}
}

func TestHerdrOrgProviderSnapshotInvalidTurnValuesAreAbsent(t *testing.T) {
	tests := []struct {
		name string
		turn string
	}{
		{name: "zero turn", turn: `{"turn":0,"turn_epoch":2,"completed_unix_ms":3}`},
		{name: "zero turn epoch", turn: `{"turn":1,"turn_epoch":0,"completed_unix_ms":3}`},
		{name: "zero completion time", turn: `{"turn":1,"turn_epoch":2,"completed_unix_ms":0}`},
		{name: "all zero", turn: `{"turn":0,"turn_epoch":0,"completed_unix_ms":0}`},
		{name: "negative turn", turn: `{"turn":-1,"turn_epoch":2,"completed_unix_ms":3}`},
		{name: "negative turn epoch", turn: `{"turn":1,"turn_epoch":-2,"completed_unix_ms":3}`},
		{name: "negative completion time", turn: `{"turn":1,"turn_epoch":2,"completed_unix_ms":-3}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			run := func(_ context.Context, _ ...string) (string, error) {
				return `{"result":{"snapshot":{"version":"0.7.5","panes":[
{"pane_id":"w1:p1","label":"owner","agent_status":"working","last_completed_turn":` + test.turn + `}
]}}}`, nil
			}
			provider := newHerdrOrgProvider(snapshotWithRegisteredPanes(t, run), []config.OrgRole{{Name: "owner", Pane: "owner"}}, time.Now)
			snapshot, err := provider.Snapshot(context.Background())
			if err != nil {
				t.Fatalf("Snapshot() error = %v", err)
			}
			if activity := snapshot.States["owner"].Activity; activity != nil {
				t.Fatalf("owner activity = %+v, want absent for invalid turn", activity)
			}
		})
	}
}

func TestHerdrOrgProviderSnapshotOversizedUint64TurnEpochFailsClosedPerPane(t *testing.T) {
	run := func(_ context.Context, _ ...string) (string, error) {
		return `{"result":{"snapshot":{"version":"0.7.5","panes":[
{"pane_id":"w1:p1","label":"oversized","agent_status":"working","last_completed_turn":{"turn":1,"turn_epoch":9223372036854775808,"completed_unix_ms":3}},
{"pane_id":"w1:p2","label":"valid","agent_status":"idle","last_completed_turn":{"turn":4,"turn_epoch":5,"completed_unix_ms":6}},
{"pane_id":"w1:p3","label":"absent","agent_status":"blocked"}
]}}}`, nil
	}
	provider := newHerdrOrgProvider(snapshotWithRegisteredPanes(t, run), []config.OrgRole{
		{Name: "oversized", Pane: "oversized"}, {Name: "valid", Pane: "valid"}, {Name: "absent", Pane: "absent"},
	}, time.Now)
	snapshot, err := provider.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	if state := snapshot.States["oversized"]; state.State != org.StateWorking || state.Activity != nil {
		t.Errorf("oversized state = %+v, want working with absent activity", state)
	}
	valid := snapshot.States["valid"]
	if valid.State != org.StateIdle || valid.Activity == nil ||
		valid.Activity.Turn != 4 || valid.Activity.TurnEpoch != 5 ||
		!valid.Activity.CompletedAt.Equal(time.UnixMilli(6).UTC()) {
		t.Errorf("valid state = %+v", valid)
	}
	if state := snapshot.States["absent"]; state.State != org.StateBlocked || state.Activity != nil {
		t.Errorf("absent state = %+v, want blocked with absent activity", state)
	}
}

func TestHerdrOrgProviderFailures(t *testing.T) {
	tests := []struct {
		name string
		out  string
		err  error
		want string
	}{
		{name: "command", err: errors.New("socket unavailable"), want: "herdr api snapshot"},
		{name: "json", out: `{`, want: "parse herdr api snapshot"},
		{name: "missing version", out: `{"result":{"snapshot":{"panes":[]}}}`, want: "incomplete snapshot"},
		{name: "missing panes", out: `{"result":{"snapshot":{"version":"0.7.5"}}}`, want: "incomplete snapshot"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider := newHerdrOrgProvider(func(context.Context, ...string) (string, error) { return test.out, test.err }, []config.OrgRole{{Name: "owner"}}, time.Now)
			_, err := provider.Snapshot(context.Background())
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Snapshot() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestHerdrOrgProviderRecycleCommand(t *testing.T) {
	prompt := []string{"agent", "prompt", "w1:p2", "role: owner; handoff: ship it", "--wait", "--until", "working", "--until", "blocked", "--until", "idle", "--until", "done", "--timeout", "30000"}
	for _, test := range []struct {
		name  string
		kind  string
		model string
		want  []string
	}{
		{
			name: "unpinned starts without arguments",
			kind: "codex",
			want: []string{"agent", "start", "owner", "--kind", "codex", "--pane", "w1:p2", "--timeout", "60000"},
		},
		{
			name:  "pinned model is the only launch argument",
			kind:  "codex",
			model: "sonnet",
			want:  []string{"agent", "start", "owner", "--kind", "codex", "--pane", "w1:p2", "--timeout", "60000", "--", "--model", "sonnet"},
		},
		{
			name:  "pinned model trims stray whitespace",
			kind:  "claude",
			model: "  sonnet  ",
			want:  []string{"agent", "start", "owner", "--kind", "claude", "--pane", "w1:p2", "--timeout", "60000", "--", "--model", "sonnet"},
		},
		{
			name:  "pinned model applies for kimi",
			kind:  "kimi",
			model: "k2",
			want:  []string{"agent", "start", "owner", "--kind", "kimi", "--pane", "w1:p2", "--timeout", "60000", "--", "--model", "k2"},
		},
		{
			name:  "pinned model applies for omp",
			kind:  "omp",
			model: "claude-opus-5",
			want:  []string{"agent", "start", "owner", "--kind", "omp", "--pane", "w1:p2", "--timeout", "60000", "--", "--model", "claude-opus-5"},
		},
		{
			name:  "pinned model ignored for an unverified kind",
			kind:  "gemini",
			model: "sonnet",
			want:  []string{"agent", "start", "owner", "--kind", "gemini", "--pane", "w1:p2", "--timeout", "60000"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls [][]string
			run := func(ctx context.Context, args ...string) (string, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("Recycle runner context has no deadline")
				}
				calls = append(calls, append([]string(nil), args...))
				return herdrPromptSubmittedReply, nil
			}
			provider := newHerdrOrgProvider(run, []config.OrgRole{{Name: "owner"}}, time.Now)
			req := org.RecycleRequest{
				Role: "owner", Pane: "w1:p2", Kind: test.kind, AgentName: "owner",
				Model: test.model, BootPrompt: "role: owner\n\nhandoff: ship it",
			}
			if err := provider.Recycle(context.Background(), req); err != nil {
				t.Fatalf("Recycle() error = %v", err)
			}
			// The boot prompt must not ride on the launch: herdr waits for the
			// agent to go idle, a prompted agent stays busy for its whole boot
			// turn, and a timed-out start drops the agent's name (#2774).
			if len(calls) != 2 || strings.Join(calls[0], "\x00") != strings.Join(test.want, "\x00") || strings.Join(calls[1], "\x00") != strings.Join(prompt, "\x00") {
				t.Fatalf("Recycle() calls = %q, want %q then %q", calls, test.want, prompt)
			}
		})
	}
}

// herdrPromptSubmittedReply is herdr's reply when it observed the prompt being
// submitted, the only reply that proves the boot prompt was delivered.
const herdrPromptSubmittedReply = `{"id":"cli:agent:prompt","result":{"type":"agent_prompted","agent":{"name":"tino"},"delivery":"submitted"}}`

func TestHerdrOrgProviderRecyclePromptDeliveryVerdict(t *testing.T) {
	for _, test := range []struct {
		name    string
		out     string
		err     error
		stderr  string // a herdr exit-1 reply, delivered through the real exec runner
		wantErr []string
	}{
		{name: "submitted", out: herdrPromptSubmittedReply},
		{name: "status unobserved after a proven submission", stderr: `{"error":{"code":"agent_status_unobserved_after_submit","message":"no state change observed"},"id":"cli:agent:prompt"}`},
		// The code's words inside free text (here a socket path) are not
		// herdr's verdict: the prompt never reached a server.
		{name: "code words only in the message", stderr: `{"error":{"code":"server_not_running","message":"no server at /tmp/agent_status_unobserved_after_submit.sock"},"id":"cli:agent:prompt"}`, wantErr: []string{"server_not_running"}},
		{name: "written to pty only", out: `{"result":{"type":"agent_prompted","delivery":"written_to_pty"}}`, wantErr: []string{"delivery=written_to_pty"}},
		{name: "no delivery reported", out: `{"result":{"type":"agent_prompted"}}`, wantErr: []string{"delivery=unreported"}},
		{name: "unreadable reply", out: "not json", wantErr: []string{"delivery=unreported"}},
		{name: "client failed", err: errors.New("connection reset agent_status_unobserved_after_submit"), wantErr: []string{"connection reset"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			promptErr := test.err
			if test.stderr != "" {
				_, promptErr = newExecRunner("sh")(context.Background(), "-c", `printf '%s\n' "$1" >&2; exit 1`, "sh", test.stderr)
				if promptErr == nil {
					t.Fatal("fake herdr exited 0")
				}
			}
			provider := newHerdrOrgProvider(func(_ context.Context, args ...string) (string, error) {
				if args[1] == "prompt" {
					return test.out, promptErr
				}
				return "", nil
			}, []config.OrgRole{{Name: "owner"}}, time.Now)
			err := provider.Recycle(context.Background(), org.RecycleRequest{Role: "owner", Pane: "w1:p2", Kind: "omp", AgentName: "tino", BootPrompt: "brief"})
			if len(test.wantErr) == 0 {
				if err != nil {
					t.Fatalf("Recycle() error = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("Recycle() error = nil, want unconfirmed delivery")
			}
			// Unknown delivery must never read as a definite "not delivered":
			// a blind resend would hand the seat its boot prompt twice.
			for _, want := range append([]string{`started agent "tino"`, "delivery of the boot prompt is unconfirmed", "check the pane before resending", "herdr agent prompt w1:p2 brief"}, test.wantErr...) {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("Recycle() error = %q, want containing %q", err.Error(), want)
				}
			}
		})
	}
}

func TestHerdrOrgProviderRecycleFailureIsActionable(t *testing.T) {
	provider := newHerdrOrgProvider(func(context.Context, ...string) (string, error) {
		return "", errors.New("pane is not at shell")
	}, []config.OrgRole{{Name: "owner"}}, time.Now)
	err := provider.Recycle(context.Background(), org.RecycleRequest{Role: "owner", Pane: "w1:p2", Kind: "codex", AgentName: "owner", BootPrompt: "brief"})
	if err == nil || !strings.Contains(err.Error(), "interactive shell prompt") || !strings.Contains(err.Error(), "pane is not at shell") || !strings.Contains(err.Error(), "herdr agent start owner --kind codex --pane w1:p2") {
		t.Fatalf("Recycle() error = %v", err)
	}
}

func TestHerdrOrgProviderRecycleLeavesStderrEnrichmentToRunner(t *testing.T) {
	_, rawExitErr := exec.Command("sh", "-c", "printf 'raw-exit-stderr\\n' >&2; exit 1").Output()
	if rawExitErr == nil {
		t.Fatal("expected sh exit error")
	}
	provider := newHerdrOrgProvider(func(context.Context, ...string) (string, error) {
		return "", rawExitErr
	}, []config.OrgRole{{Name: "owner"}}, time.Now)
	err := provider.Recycle(context.Background(), org.RecycleRequest{Role: "owner", Pane: "w1:p2", Kind: "omp", AgentName: "owner", BootPrompt: "brief"})
	if err == nil {
		t.Fatal("Recycle() error = nil, want failure")
	}
	if strings.Contains(err.Error(), "raw-exit-stderr") {
		t.Fatalf("Recycle() annotated ExitError.Stderr outside runner: %v", err)
	}

	_, execErr := newExecRunner("sh")(context.Background(), "-c", "printf 'runner-owned-stderr\\n' >&2; exit 1")
	if execErr == nil || !strings.Contains(execErr.Error(), "runner-owned-stderr") {
		t.Fatalf("newExecRunner() error = %v, want runner-owned stderr", execErr)
	}
}

func TestHerdrOrgProviderRecyclePreservesHorizontalSpacing(t *testing.T) {
	var calls [][]string
	provider := newHerdrOrgProvider(func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		return herdrPromptSubmittedReply, nil
	}, []config.OrgRole{{Name: "owner"}}, time.Now)
	req := org.RecycleRequest{
		Role:       "owner",
		Pane:       "w1:p2",
		Kind:       "omp",
		AgentName:  "owner",
		BootPrompt: "  indented  line\n    two\tspaces  here\x00end",
	}
	if err := provider.Recycle(context.Background(), req); err != nil {
		t.Fatalf("Recycle() error = %v", err)
	}
	wantPrompt := "  indented  line;     two spaces  here end"
	if len(calls) != 2 || len(calls[1]) < 4 || calls[1][3] != wantPrompt {
		t.Fatalf("herdr calls = %q, want boot prompt %q", calls, wantPrompt)
	}
}

func TestHerdrOrgProviderRecycleFailureCommandUsesPOSIXQuoting(t *testing.T) {
	provider := newHerdrOrgProvider(func(_ context.Context, args ...string) (string, error) {
		if args[1] == "prompt" {
			return "", errors.New("pane busy")
		}
		return "", nil
	}, []config.OrgRole{{Name: "owner"}}, time.Now)
	req := org.RecycleRequest{
		Role:       "owner",
		Pane:       "w1:p2",
		Kind:       "omp",
		AgentName:  "owner",
		BootPrompt: "check $HOME and 'quotes' $(id)",
	}
	err := provider.Recycle(context.Background(), req)
	if err == nil {
		t.Fatal("Recycle() error = nil, want failure")
	}
	wantQuoted := `'check $HOME and '"'"'quotes'"'"' $(id)'`
	if !strings.Contains(err.Error(), wantQuoted) {
		t.Fatalf("Recycle() error = %q, want POSIX single-quoted %q", err.Error(), wantQuoted)
	}
}

// Existing lifecycle fixtures describe registered panes; expose their registry
// separately from the terminal snapshot used to report activity.
func snapshotWithRegisteredPanes(t *testing.T, run runner) runner {
	t.Helper()
	return func(ctx context.Context, args ...string) (string, error) {
		if strings.Join(args, " ") != "agent list" {
			return run(ctx, args...)
		}
		out, err := run(ctx, "api", "snapshot")
		if err != nil {
			return "", err
		}
		var snapshot herdrOrgSnapshotResult
		if err := json.Unmarshal([]byte(out), &snapshot); err != nil {
			t.Fatal(err)
		}
		agents := make([]map[string]string, 0, len(snapshot.Result.Snapshot.Panes))
		for _, pane := range snapshot.Result.Snapshot.Panes {
			agents = append(agents, map[string]string{"pane_id": pane.PaneID})
		}
		encoded, err := json.Marshal(map[string]any{"result": map[string]any{"agents": agents}})
		return string(encoded), err
	}
}

func TestHerdrPresenceRejectsUnregisteredShellBindings(t *testing.T) {
	run := func(_ context.Context, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "api snapshot":
			return `{"result":{"snapshot":{"version":"0.9.3","panes":[{"pane_id":"w1:old","label":"seat"},{"pane_id":"w1:live","agent":"omp","agent_status":"done"}]}}}`, nil
		case "agent list":
			return `{"result":{"agents":[{"name":"seat","pane_id":"w1:live"}]}}`, nil
		default:
			t.Fatalf("unexpected command %v", args)
			return "", nil
		}
	}
	snapshot, err := newHerdrOrgProvider(run, []config.OrgRole{
		{Name: "label", Pane: "seat"}, {Name: "id", Pane: "w1:old"},
		{Name: "registered", Pane: "agent:seat"},
	}, time.Now).Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"label", "id"} {
		if snapshot.PaneBindings[role].PaneID != "" || snapshot.States[role].State != org.StateUnknown {
			t.Fatalf("shell accepted for %s: %+v", role, snapshot)
		}
	}
	if snapshot.PaneBindings["registered"].PaneID != "w1:live" {
		t.Fatalf("registered seat did not resolve: %+v", snapshot)
	}
}

// AgentSnapshot answers for agent-bound roles exactly as Snapshot does, from
// one `agent list` (plus the machine list for a federated role): Herdr reads
// every pane's screen for each of the other commands.
func TestHerdrOrgProviderAgentSnapshotMatchesSnapshot(t *testing.T) {
	panes := []string{
		`{"pane_id":"w1:idle","agent":"omp","agent_status":"idle","turn":3,"last_completed_turn":{"turn":3,"turn_epoch":1,"completed_unix_ms":1700000000000},"terminal_title_stripped":"Task"`,
		`{"pane_id":"w1:busy","agent":"claude","agent_status":"working","terminal_title":"Busy","provider_wait":"usage_limit","provider_reset_unix_ms":1700000000000`,
		`{"pane_id":"w1:asks","agent":"omp","agent_status":"working","input_pending":true,"provider_wait":"usage_limit"`,
		`{"pane_id":"w1:dead","agent":"omp","agent_status":"idle","restore_error":"no shell"`,
	}
	names := []string{"idle", "busy", "asks", "dead"}
	var paneList, agentList []string
	for i, pane := range panes {
		paneList = append(paneList, pane+"}")
		agentList = append(agentList, pane+`,"name":"`+names[i]+`","agent_session":{"kind":"file","value":"/s/`+names[i]+`"}}`)
	}
	agentList = append(agentList,
		`{"name":"gone","agent_status":"unknown","archived":{"at":1}}`,
		`{"name":"m1/failed","pane_id":"w1:failed","agent":"omp","agent_status":"working","machine_id":"m1","machine_profile_id":"m1","reachability":"reachable","restore_error":"no shell","provider_wait":"usage_limit","provider_reset_unix_ms":1800000000000}`,
		`{"name":"m1/badreset","pane_id":"w1:badreset","agent":"omp","agent_status":"working","machine_id":"m1","machine_profile_id":"m1","reachability":"reachable","provider_wait":"usage_limit","provider_reset_unix_ms":"bad"}`,
		`{"name":"m1/far","pane_id":"w1:idle","agent":"omp","agent_status":"working","machine_id":"m1","machine_profile_id":"m1","reachability":"reachable","provider_wait":"usage_limit","provider_reset_unix_ms":1800000000000}`)
	var commands []string
	run := func(_ context.Context, args ...string) (string, error) {
		command := strings.Join(args, " ")
		commands = append(commands, command)
		switch command {
		case "api snapshot":
			return `{"result":{"snapshot":{"version":"0.9.5","panes":[` + strings.Join(paneList, ",") + `]}}}`, nil
		case "agent list":
			return `{"result":{"agents":[` + strings.Join(agentList, ",") + `]}}`, nil
		case "machine list --json":
			return `[{"id":"m1","label":"studio"}]`, nil
		default:
			t.Fatalf("unexpected command %v", args)
			return "", nil
		}
	}
	observed := time.Now()
	provider := newHerdrOrgProvider(run, []config.OrgRole{
		{Name: "r-idle", Pane: "agent:idle"}, {Name: "r-busy", Pane: "agent:busy"}, {Name: "r-asks", Pane: "agent:asks"},
		{Name: "r-dead", Pane: "agent:dead"}, {Name: "r-gone", Pane: "agent:gone"}, {Name: "r-none", Pane: "agent:none"},
		{Name: "r-far", Pane: "agent:studio/far"}, {Name: "r-unset"},
		{Name: "r-failed", Pane: "agent:studio/failed"}, {Name: "r-badreset", Pane: "agent:studio/badreset"},
	}, func() time.Time { return observed })
	want, err := provider.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want.States["r-idle"].State != org.StateIdle || want.States["r-asks"].State != org.StateInputPending ||
		!want.PaneBindings["r-dead"].Unavailable || want.States["r-far"].State != org.StateWorking {
		t.Fatalf("fixture does not cover the states it names: %+v", want)
	}
	for _, tc := range []struct {
		role, wait string
		reset      int64
	}{
		{"r-busy", "usage_limit", 1700000000000}, {"r-far", "usage_limit", 1800000000000},
		{"r-asks", "", 0}, {"r-failed", "", 0}, {"r-badreset", "usage_limit", 0},
	} {
		raw, err := json.Marshal(want.States[tc.role])
		if err != nil {
			t.Fatal(err)
		}
		var report struct {
			Wait  string `json:"provider_wait"`
			Reset int64  `json:"provider_reset_unix_ms"`
		}
		if err := json.Unmarshal(raw, &report); err != nil || report.Wait != tc.wait || report.Reset != tc.reset {
			t.Errorf("%s: wrong provider wait or reset: %s (%v)", tc.role, raw, err)
		}
	}
	commands = nil
	got, err := provider.AgentSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(commands, ",") != "agent list,machine list --json" {
		t.Fatalf("commands = %q", commands)
	}
	want.Panes, want.ProviderVersion = nil, ""
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AgentSnapshot() = %+v\nwant %+v", got, want)
	}
}

// #2554: after a server restore, Herdr kept a pane whose agent it could not
// start and still listed that agent as idle. The seat must not read as live.
func TestHerdrOrgProviderTreatsUnrestoredPaneAsUnavailable(t *testing.T) {
	run := func(_ context.Context, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "api snapshot":
			return `{"result":{"snapshot":{"version":"0.9.5","panes":[
{"pane_id":"w1:dead","agent":"omp","agent_status":"idle","restore_error":"Could not start the saved shell: ghostty error -2."},
{"pane_id":"w1:live","agent":"omp","agent_status":"idle"}]}}}`, nil
		case "agent list":
			return `{"result":{"agents":[
{"name":"tino","pane_id":"w1:dead","agent_session":{"value":"/s/tino.jsonl"}},
{"name":"numbra","pane_id":"w1:live","agent_session":{"value":"/s/numbra.jsonl"}}]}}`, nil
		default:
			t.Fatalf("unexpected command %v", args)
			return "", nil
		}
	}
	snapshot, err := newHerdrOrgProvider(run, []config.OrgRole{
		{Name: "enyo-worker", Pane: "agent:tino"}, {Name: "numbra", Pane: "agent:numbra"},
	}, time.Now).Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	dead := snapshot.PaneBindings["enyo-worker"]
	if dead.PaneID != "" || !dead.Unavailable || !strings.Contains(dead.Detail, "ghostty error -2") {
		t.Fatalf("unrestored seat binding = %+v, want unavailable with Herdr's reason", dead)
	}
	if state := snapshot.States["enyo-worker"].State; state != org.StateUnknown {
		t.Fatalf("unrestored seat state = %q, want unknown", state)
	}
	// The unrestored agent stays listed for name resolution (#2811), marked
	// so that no consumer treats it as running.
	var deadAgent *org.LiveAgent
	for i := range snapshot.Agents {
		if snapshot.Agents[i].PaneID == "w1:dead" {
			deadAgent = &snapshot.Agents[i]
		}
	}
	if deadAgent == nil || !deadAgent.Unrestored {
		t.Fatalf("unrestored agent = %+v, want listed with Unrestored", snapshot.Agents)
	}
	if live := snapshot.PaneBindings["numbra"]; live.PaneID != "w1:live" || live.Unavailable {
		t.Fatalf("running seat binding = %+v", live)
	}
}

func TestHerdrOrgProviderMapsStatusSince(t *testing.T) {
	const sinceMS int64 = 1798284600000
	want := time.UnixMilli(sinceMS).UTC()
	run := func(_ context.Context, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "api snapshot":
			return `{"result":{"snapshot":{"version":"0.9.5","panes":[
{"pane_id":"w1:p1","agent":"omp","agent_status":"idle","status_since_unix_ms":1798284600000},
{"pane_id":"w1:p2","agent":"omp","agent_status":"idle"},
{"pane_id":"w1:p3","agent":"omp","agent_status":"idle","status_since_unix_ms":0}]}}}`, nil
		case "agent list":
			return `{"result":{"agents":[
{"name":"stuck","pane_id":"w1:p1","agent":"omp","agent_status":"idle","status_since_unix_ms":1798284600000},
{"name":"missing","pane_id":"w1:p2","agent":"omp","agent_status":"idle"},
{"name":"zero","pane_id":"w1:p3","agent":"omp","agent_status":"idle","status_since_unix_ms":0}]}}`, nil
		default:
			t.Fatalf("unexpected command %v", args)
			return "", nil
		}
	}
	provider := newHerdrOrgProvider(run, []config.OrgRole{
		{Name: "stuck", Pane: "agent:stuck"},
		{Name: "missing", Pane: "agent:missing"},
		{Name: "zero", Pane: "agent:zero"},
	}, time.Now)
	for _, tc := range []struct {
		name string
		read func(context.Context) (org.Snapshot, error)
	}{
		{"Snapshot", provider.Snapshot},
		{"AgentSnapshot", provider.AgentSnapshot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := tc.read(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			got := snap.States["stuck"].StatusSince
			if got == nil || !got.Equal(want) {
				t.Fatalf("stuck StatusSince = %v, want %v", got, want)
			}
			for _, name := range []string{"missing", "zero"} {
				if snap.States[name].StatusSince != nil {
					t.Fatalf("%s StatusSince = %v, want nil", name, snap.States[name].StatusSince)
				}
			}
		})
	}
}
