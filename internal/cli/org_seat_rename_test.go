package cli

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/org"
)

// #2502: the owner renamed the Herdr agent behind seat enyo-worker to "tino".
// The binding "agent:enyo-worker" then resolved to nothing and every message
// to the seat queued silently for hours. Each case runs the daemon's real org
// pass over a sequence of Herdr snapshots and checks the seat's binding in the
// org config and the notices its parent ("owner") received.
func TestOrgSeatFollowsRenamedAgentBySameSession(t *testing.T) {
	const pane, session = "w1:pCK", "/root/.omp/agent/sessions/-lenscale/s1.jsonl"
	resolvedAs := func(agent, sess string) seatTick {
		return seatTick{binding: org.PaneBinding{PaneID: pane, AgentName: agent, Session: sess}, agents: []org.LiveAgent{{Name: agent, PaneID: pane, Session: sess}}}
	}
	unresolved := func(agents ...org.LiveAgent) seatTick {
		return seatTick{binding: org.PaneBinding{Detail: "no Herdr pane bound"}, agents: agents}
	}
	renamed := org.LiveAgent{Name: "tino", PaneID: pane, Session: session}
	// #2546: `herdr agent restart` keeps the pane and session but reports the
	// agent with no name until it is detected again and renamed.
	restarting := org.LiveAgent{PaneID: pane, Session: session}
	// Past the five-minute restart grace (seatRestartGrace).
	afterGrace := func(tick seatTick) seatTick {
		tick.after = 6 * time.Minute
		return tick
	}
	// #2554: Herdr lists the agent but failed to start it after a restore.
	unrestored := seatTick{binding: org.PaneBinding{Detail: "Herdr could not restart the agent in pane w1:pCK: ghostty error -2", Unavailable: true}}
	// #2777: Herdr's federation missed one or two polls of the seat's
	// machine, or three and more.
	degraded := seatTick{binding: org.PaneBinding{Detail: `Herdr reports the machine of studio/worker as "degraded"`, Unavailable: true, Degraded: true}}
	unreachable := seatTick{binding: org.PaneBinding{Detail: `Herdr reports the machine of studio/worker as "unreachable"`, Unavailable: true}}
	cases := []struct {
		name        string
		ticks       []seatTick
		wantBinding string
		wantNotices []string
	}{
		{"same pane and session is followed",
			[]seatTick{resolvedAs("worker", session), unresolved(renamed), resolvedAs("tino", session)},
			"agent:tino", []string{`renamed from "worker" to "tino"`}},
		{"another session in that pane is not followed",
			[]seatTick{resolvedAs("worker", session), unresolved(org.LiveAgent{Name: "fresh", PaneID: pane, Session: "/s2.jsonl"}), unresolved(org.LiveAgent{Name: "fresh", PaneID: pane, Session: "/s2.jsonl"})},
			"agent:worker", []string{`agent "fresh" runs there now, not provably the same agent`}},
		{"no agent left is reported on the second tick in a row",
			[]seatTick{resolvedAs("worker", session), unresolved(), unresolved()},
			"agent:worker", []string{`no agent runs there now`}},
		{"no agent for one tick is not reported",
			[]seatTick{resolvedAs("worker", session), unresolved(), resolvedAs("worker", session), unresolved()},
			"agent:worker", nil},
		{"in-place restart is not reported",
			[]seatTick{resolvedAs("worker", session), unresolved(), unresolved(org.LiveAgent{PaneID: pane}), unresolved(restarting), resolvedAs("worker", session)},
			"agent:worker", nil},
		{"restart that never gets its name back is reported after the grace",
			[]seatTick{resolvedAs("worker", session), unresolved(restarting), afterGrace(unresolved(restarting))},
			"agent:worker", []string{`agent "" runs there now, not provably the same agent`}},
		{"unnamed agent on another session is reported at once",
			[]seatTick{resolvedAs("worker", session), unresolved(org.LiveAgent{PaneID: pane, Session: "/s2.jsonl"})},
			"agent:worker", []string{`agent "" runs there now, not provably the same agent`}},
		{"agent Herdr failed to restore is reported at once, once",
			[]seatTick{resolvedAs("worker", session), unrestored, unrestored},
			"agent:worker", []string{`seat worker is unreachable: Herdr could not restart the agent in pane w1:pCK: ghostty error -2`}},
		{"resumed after a failed restore ends the episode",
			[]seatTick{resolvedAs("worker", session), unrestored, resolvedAs("worker", session), unrestored},
			"agent:worker", []string{`ghostty error -2`, `ghostty error -2`}},
		{"a degraded machine that recovers is not reported",
			[]seatTick{resolvedAs("worker", session), degraded, degraded, resolvedAs("worker", session), degraded},
			"agent:worker", nil},
		{"a machine degraded past the grace is reported once",
			[]seatTick{resolvedAs("worker", session), degraded, degraded, degraded, degraded},
			"agent:worker", []string{`as "degraded"`}},
		{"an unreachable machine is reported at once",
			[]seatTick{resolvedAs("worker", session), unreachable},
			"agent:worker", []string{`as "unreachable"`}},
		{"a degraded machine never seen reachable is reported",
			[]seatTick{degraded},
			"agent:worker", []string{`as "degraded"`}},
		// #2503 review: a seat already unreachable when gitmoot first sees it
		// has no recorded identity; it is still reported, once.
		{"already unreachable with no record is reported once",
			[]seatTick{unresolved(renamed), unresolved(renamed)},
			"agent:worker", []string{`gitmoot has no record of where it last ran`}},
		// #2503 review: a resolution WITHOUT a session ends the alert episode
		// and replaces the old proof, so a later rename is not followed and
		// the new outage is reported again.
		{"resolution without session ends the episode and the proof",
			[]seatTick{resolvedAs("worker", session), afterGrace(unresolved()), resolvedAs("worker", ""), unresolved(renamed)},
			"agent:worker", []string{`no agent runs there now`, `agent "tino" runs there now, not provably the same agent`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			home, store, paths := orgSeatRenameStore(t)
			at := time.Date(2026, 11, 3, 6, 0, 0, 0, time.UTC)
			for _, tick := range tc.ticks {
				if tick.after == 0 {
					tick.after = time.Minute
				}
				at = at.Add(tick.after)
				runOrgSeatTick(ctx, t, store, home, tick, at)
			}
			cfg, err := config.LoadOrg(paths)
			if err != nil {
				t.Fatal(err)
			}
			if role, _ := cfg.Role("worker"); role.Pane != tc.wantBinding {
				t.Fatalf("worker binding = %q, want %q", role.Pane, tc.wantBinding)
			}
			messages, err := store.ListMessages(ctx, "owner", 0, 20)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for i := len(messages) - 1; i >= 0; i-- {
				if strings.Contains(messages[i].Body, "seat worker") {
					if unreachable := strings.Contains(messages[i].Body, "unreachable"); messages[i].Urgent != unreachable {
						t.Fatalf("urgent = %v, want %v: %q", messages[i].Urgent, unreachable, messages[i].Body)
					}
					got = append(got, messages[i].Body)
				}
			}
			if len(got) != len(tc.wantNotices) {
				t.Fatalf("owner got %d notices about worker, want %d: %q", len(got), len(tc.wantNotices), got)
			}
			for i, want := range tc.wantNotices {
				if !strings.Contains(got[i], want) {
					t.Fatalf("notice %d = %q, want %q", i, got[i], want)
				}
			}
		})
	}
}

func TestOrgSeatRemoteLabelSurvivesHandover(t *testing.T) {
	ctx := context.Background()
	home, store, paths := orgSeatStoreWithBinding(t, "agent:studio/worker")
	bin := t.TempDir()
	writeExecutableGitHelper(t, bin, "herdr", `#!/bin/sh
case "$1 $2" in
  "machine list") echo "$SAVED_MACHINES" ;;
  "agent list") echo "$AGENT_LIST" ;;
  "api snapshot") echo '{"result":{"snapshot":{"version":"1","panes":[]}}}' ;;
  *) exit 1 ;;
esac
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SAVED_MACHINES", `[{"id":"peer","label":"studio"}]`)
	const live = `{"result":{"agents":[{"machine_id":"peer","name":"peer/worker","pane_id":"peer/w1:p1","agent_session":{"value":"s1"},"reachability":"reachable","agent_status":"idle"}]}}`
	t.Setenv("AGENT_LIST", live)
	worker := func() config.OrgRole {
		t.Helper()
		cfg, err := config.LoadOrg(paths)
		if err != nil {
			t.Fatal(err)
		}
		role, ok := cfg.Role("worker")
		if !ok {
			t.Fatal("lost worker")
		}
		return role
	}
	at := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	tick := func(offset time.Duration, wantAlerts int) {
		t.Helper()
		role := worker()
		snapshot, err := cockpit.NewHerdrOrgProvider([]config.OrgRole{role}).Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		followRenamedOrgSeats(ctx, store, paths.ConfigFile, []config.OrgRole{role}, snapshot, io.Discard, at.Add(offset))
		messages, err := store.ListMessages(ctx, "owner", 0, 20)
		if err != nil || len(messages) != wantAlerts {
			t.Errorf("at %v: got %d owner messages, want %d: %v", offset, len(messages), wantAlerts, err)
		}
		for _, msg := range messages {
			if !strings.Contains(msg.Body, "it last ran in pane peer/w1:p1") {
				t.Errorf("at %v: missing last known pane: %s", offset, msg.Body)
			}
		}
	}
	// A legacy label does not lose restart grace when the federated list
	// briefly omits the agent, but a lasting outage must still page the parent.
	tick(0, 0)
	t.Setenv("AGENT_LIST", `{"result":{"agents":[]}}`)
	tick(time.Minute, 0)
	tick(2*time.Minute, 1)
	if got := worker().Pane; got != "agent:studio/worker" {
		t.Fatalf("snapshot rewrote legacy binding to %q", got)
	}

	t.Setenv("AGENT_LIST", live)
	bind := func(want int) {
		t.Helper()
		var out, diag strings.Builder
		if code := runOrg([]string{"seat", "bind", "--home", home, "--name", "worker", "--agent", "studio/worker"}, &out, &diag); code != want {
			t.Fatalf("bind exit %d: %s %s", code, out.String(), diag.String())
		}
	}
	t.Setenv("SAVED_MACHINES", `[{"id":"peer","label":"studio"},{"id":"other","label":"peer"}]`)
	bind(1)
	if got := worker().Pane; got != "agent:studio/worker" {
		t.Fatalf("ambiguous canonical ID changed binding to %q", got)
	}
	t.Setenv("SAVED_MACHINES", `[{"id":"peer","label":"studio"}]`)
	bind(0)
	t.Setenv("SAVED_MACHINES", `[{"id":"peer","label":"renamed"},{"id":"other","label":"studio"}]`)
	role := worker()
	snapshot, err := cockpit.NewHerdrOrgProvider([]config.OrgRole{role}).Snapshot(ctx)
	if err != nil || snapshot.PaneBindings["worker"].PaneID != "peer/w1:p1" {
		t.Fatalf("label reuse lost original peer: %q, %+v, %v", role.Pane, snapshot.PaneBindings["worker"], err)
	}

	// Once pinned, the same history survives a missing machine list too.
	tick(3*time.Minute, 1)
	t.Setenv("SAVED_MACHINES", `[]`)
	t.Setenv("AGENT_LIST", `{"result":{"agents":[]}}`)
	tick(4*time.Minute, 1)
	tick(5*time.Minute, 2)
}

// #2555 review: literal pane-id and exact-label bindings remain supported, so a
// failed restore behind one is reported too, and resolving ends the episode.
func TestOrgSeatUnrestoredAgentIsReportedForEveryBindingForm(t *testing.T) {
	for _, binding := range []string{"w1:pCK", "Lenscale Worker"} {
		t.Run(binding, func(t *testing.T) {
			ctx := context.Background()
			home, store, _ := orgSeatStoreWithBinding(t, binding)
			resolved := seatTick{binding: org.PaneBinding{PaneID: "w1:pCK"}}
			unrestored := seatTick{binding: org.PaneBinding{Detail: "Herdr could not restart the agent in pane w1:pCK: ghostty error -2", Unavailable: true}}
			at := time.Date(2026, 11, 8, 20, 0, 0, 0, time.UTC)
			for i, tick := range []seatTick{resolved, unrestored, unrestored, resolved, unrestored} {
				runOrgSeatTick(ctx, t, store, home, tick, at.Add(time.Duration(i)*time.Minute))
			}
			messages, err := store.ListMessages(ctx, "owner", 0, 20)
			if err != nil {
				t.Fatal(err)
			}
			notices := 0
			for _, message := range messages {
				if strings.Contains(message.Body, "seat worker is unreachable: Herdr could not restart") {
					notices++
				}
			}
			if notices != 2 {
				t.Fatalf("owner got %d unavailable notices, want one per outage (2)", notices)
			}
		})
	}
}

type seatTick struct {
	binding org.PaneBinding
	agents  []org.LiveAgent
	// after is the gap since the previous tick; zero means one minute.
	after time.Duration
}

func orgSeatRenameStore(t *testing.T) (string, *db.Store, config.Paths) {
	t.Helper()
	return orgSeatStoreWithBinding(t, "agent:worker")
}

func orgSeatStoreWithBinding(t *testing.T, binding string) (string, *db.Store, config.Paths) {
	t.Helper()
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(paths.ConfigFile, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("\n[org.roles.\"owner\"]\nscope = [\"*\"]\npane = \"agent:owner\"\n[org.roles.\"worker\"]\nparent = \"owner\"\nscope = [\"*\"]\npane = \"" + binding + "\"\n"); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return home, store, paths
}

func runOrgSeatTick(ctx context.Context, t *testing.T, store *db.Store, home string, tick seatTick, at time.Time) {
	t.Helper()
	owner := org.LiveAgent{Name: "owner", PaneID: "w1:pL", Session: "/s/owner.jsonl"}
	workerState := org.StateIdle
	if tick.binding.PaneID == "" {
		workerState = org.StateUnknown
	}
	snapshot := org.Snapshot{
		States: map[string]org.RoleLiveState{"owner": {State: org.StateIdle}, "worker": {State: workerState}},
		PaneBindings: map[string]org.PaneBinding{
			"owner":  {PaneID: owner.PaneID, AgentName: owner.Name, Session: owner.Session},
			"worker": tick.binding,
		},
		Agents:     append([]org.LiveAgent{owner}, tick.agents...),
		ObservedAt: at, ProviderVersion: "test-v1",
	}
	runBlockedRoleWakeOnce(ctx, store, home, io.Discard, at, blockedRoleWakeDependencies{
		availability: &fakeBlockedRoleAvailability{available: true},
		provider:     func([]config.OrgRole) org.Provider { return orgFixtureProvider{snapshot: snapshot} },
		eventSink:    func(context.Context, *db.Store, string) (events.Sink, error) { return nil, nil },
		archiveList: func(context.Context) ([]byte, error) {
			return []byte(`{"result":{"agents":[]}}`), nil
		},
	})
}

func TestFollowRenamedOrgSeatsPersistsObservedSessionLocalFile(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for _, want := range []bool{false, true} {
		home, store, _ := orgSeatStoreWithBinding(t, "agent:worker")
		runOrgSeatTick(context.Background(), t, store, home, seatTick{
			binding: org.PaneBinding{
				PaneID:           "w1:pCK",
				AgentName:        "worker",
				Session:          "/tmp/session.jsonl",
				SessionLocalFile: want,
			},
			agents: []org.LiveAgent{{Name: "worker", PaneID: "w1:pCK", Session: "/tmp/session.jsonl"}},
		}, now)
		got, found, err := store.GetOrgSeatAgentIdentity(context.Background(), "worker")
		if err != nil || !found {
			t.Fatalf("GetOrgSeatAgentIdentity() = %+v, %v, %v", got, found, err)
		}
		if got.SessionLocalFile != want {
			t.Fatalf("persisted SessionLocalFile = %v, want %v", got.SessionLocalFile, want)
		}
	}
}

func TestOrgSeatFollowsRenamedAgentWhenOldNameReused3028(t *testing.T) {
	const (
		origPane    = "w1:p2"
		origSession = "/root/.omp/agent/sessions/orig.jsonl"
		newPane     = "w1:p3"
		newSession  = "/root/.omp/agent/sessions/impostor.jsonl"
	)
	ctx := context.Background()
	at := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)

	t.Run("follows rename when another agent reuses old name before next tick", func(t *testing.T) {
		home, store, paths := orgSeatRenameStore(t)
		runOrgSeatTick(ctx, t, store, home, seatTick{
			binding: org.PaneBinding{PaneID: origPane, AgentName: "worker", Session: origSession},
			agents:  []org.LiveAgent{{Name: "worker", PaneID: origPane, Session: origSession}},
		}, at)
		// Before the next tick, origPane is renamed to "workbench" and a new
		// agent in newPane takes the old name "worker".
		runOrgSeatTick(ctx, t, store, home, seatTick{
			binding: org.PaneBinding{PaneID: newPane, AgentName: "worker", Session: newSession},
			agents: []org.LiveAgent{
				{Name: "workbench", PaneID: origPane, Session: origSession},
				{Name: "worker", PaneID: newPane, Session: newSession},
			},
		}, at.Add(time.Minute))

		cfg, err := config.LoadOrg(paths)
		if err != nil {
			t.Fatal(err)
		}
		if role, _ := cfg.Role("worker"); role.Pane != "agent:workbench" {
			t.Fatalf("worker binding = %q, want %q", role.Pane, "agent:workbench")
		}
		ident, found, err := store.GetOrgSeatAgentIdentity(ctx, "worker")
		if err != nil || !found {
			t.Fatalf("GetOrgSeatAgentIdentity() = %+v, %v, %v", ident, found, err)
		}
		if ident.PaneID != origPane || ident.Session != origSession || ident.AgentName != "workbench" {
			t.Fatalf("recorded identity = %+v, want agent=workbench pane=%s session=%s", ident, origPane, origSession)
		}
	})

	t.Run("records new agent when original identity is gone", func(t *testing.T) {
		home, store, paths := orgSeatRenameStore(t)
		runOrgSeatTick(ctx, t, store, home, seatTick{
			binding: org.PaneBinding{PaneID: origPane, AgentName: "worker", Session: origSession},
			agents:  []org.LiveAgent{{Name: "worker", PaneID: origPane, Session: origSession}},
		}, at)
		// Original agent is gone; a replacement agent runs under "worker".
		runOrgSeatTick(ctx, t, store, home, seatTick{
			binding: org.PaneBinding{PaneID: newPane, AgentName: "worker", Session: newSession},
			agents:  []org.LiveAgent{{Name: "worker", PaneID: newPane, Session: newSession}},
		}, at.Add(time.Minute))

		cfg, err := config.LoadOrg(paths)
		if err != nil {
			t.Fatal(err)
		}
		if role, _ := cfg.Role("worker"); role.Pane != "agent:worker" {
			t.Fatalf("worker binding = %q, want %q", role.Pane, "agent:worker")
		}
		ident, found, err := store.GetOrgSeatAgentIdentity(ctx, "worker")
		if err != nil || !found {
			t.Fatalf("GetOrgSeatAgentIdentity() = %+v, %v, %v", ident, found, err)
		}
		if ident.PaneID != newPane || ident.Session != newSession || ident.AgentName != "worker" {
			t.Fatalf("recorded identity = %+v, want agent=worker pane=%s session=%s", ident, newPane, newSession)
		}
	})
}

// The top agent seat gets a copy only while the seat is still gone ten minutes
// after its parent was told, once per outage, and never the human owner.
func TestOrgSeatStillGoneIsReportedToTheTopSeat(t *testing.T) {
	ctx := context.Background()
	_, store, paths := orgSeatRenameStore(t)
	roles := []config.OrgRole{
		{Name: "owner"},
		{Name: "top", Parent: "owner", Pane: "agent:top"},
		{Name: "lead", Parent: "top", Pane: "agent:lead"},
		{Name: "worker", Parent: "lead", Pane: "agent:worker"},
		{Name: "direct", Parent: "top", Pane: "agent:direct"},
	}
	start := time.Date(2026, 12, 27, 3, 41, 0, 0, time.UTC)
	tick := func(minute int, alive bool) {
		snapshot := org.Snapshot{States: map[string]org.RoleLiveState{"worker": {}, "direct": {}}, PaneBindings: map[string]org.PaneBinding{}}
		if alive {
			for _, name := range []string{"worker", "direct"} {
				pane, session := "w1:"+name, "/s/"+name+".jsonl"
				snapshot.PaneBindings[name] = org.PaneBinding{PaneID: pane, AgentName: name, Session: session}
				snapshot.Agents = append(snapshot.Agents, org.LiveAgent{Name: name, PaneID: pane, Session: session})
			}
		}
		followRenamedOrgSeats(ctx, store, paths.ConfigFile, roles, snapshot, io.Discard, start.Add(time.Duration(minute)*time.Minute))
	}
	count := func(recipient, seat string) int {
		t.Helper()
		messages, err := store.ListMessages(ctx, recipient, 0, 50)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, message := range messages {
			if strings.Contains(message.Body, "seat "+seat+" is unreachable") {
				if !message.Urgent {
					t.Fatalf("notice to %s is not urgent: %q", recipient, message.Body)
				}
				n++
			}
		}
		return n
	}
	want := func(when string, lead, top, direct int) {
		t.Helper()
		if l, u, d := count("lead", "worker"), count("top", "worker"), count("top", "direct"); l != lead || u != top || d != direct {
			t.Fatalf("%s: lead %d, top %d, direct %d; want %d, %d, %d", when, l, u, d, lead, top, direct)
		}
	}

	tick(0, true)
	tick(1, false)
	want("gone for one tick", 0, 0, 0)
	tick(2, false)
	want("gone for two ticks", 1, 0, 1)
	tick(11, false)
	want("nine minutes after the notice", 1, 0, 1)
	tick(12, false)
	tick(13, false)
	tick(40, false)
	want("ten minutes after the notice", 1, 1, 1)
	tick(41, true)
	tick(43, false)
	tick(44, true)
	tick(60, true)
	want("a second, short outage", 2, 1, 2)
	if got := count("owner", "worker") + count("owner", "direct"); got != 0 {
		t.Fatalf("the human owner got %d notices", got)
	}
}
