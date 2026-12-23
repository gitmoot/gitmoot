package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// countingOrgProvider answers every snapshot with the current state of each
// role and counts how many snapshots were taken.
type countingOrgProvider struct {
	orgFixtureProvider
	state *org.LifecycleState
	calls *int
	fail  error
}

func (p countingOrgProvider) Snapshot(context.Context) (org.Snapshot, error) {
	*p.calls++
	if p.fail != nil {
		return org.Snapshot{}, p.fail
	}
	snapshot := org.Snapshot{
		States:       map[string]org.RoleLiveState{},
		PaneBindings: map[string]org.PaneBinding{},
		Sessions:     map[string]org.SessionActivity{},
	}
	for role, pane := range map[string]string{"owner": "w1:p1", "a": "w1:p2", "b": "w1:p3", "c": "w1:p4"} {
		snapshot.States[role] = org.RoleLiveState{State: *p.state}
		snapshot.PaneBindings[role] = org.PaneBinding{PaneID: pane}
		snapshot.Sessions[role] = org.SessionActivity{PaneID: pane, Agent: "omp"}
	}
	return snapshot, nil
}

// #2913: one drain pass takes one org snapshot for all the recipients it
// probes, instead of one per recipient, and still looks again after each
// delivery, because typing into a pane changes that seat's state.
func TestReplyWakeDrainPassSharesOneOrgSnapshotUntilItDelivers(t *testing.T) {
	ctx := context.Background()
	store, sink, _, home := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p1"}, {"a", "w1:p2"}, {"b", "w1:p3"}, {"c", "w1:p4"}})
	state := org.StateWorking
	calls := 0
	withOrgProvider(t, countingOrgProvider{state: &state, calls: &calls})
	worker := defaultJobWorker(store, io.Discard, home)
	installReplyWakeProductionSink(t, worker, sink.sink)
	f := deferralNoticeFixture{t: t, store: store}

	var messages []db.Message
	var newest time.Time
	for _, recipient := range []string{"a", "b", "c"} {
		message, createdAt := f.send("owner", recipient)
		messages = append(messages, message)
		newest = createdAt
	}

	// Every recipient is working and every row is inside its hold: the pass
	// and its closing health grading probe three recipients and deliver
	// nothing, so one snapshot answers all of them.
	if _, err := drainReplyWakeOutboxWithHealth(ctx, store, newest, replyWakeCoalescingWindow, worker.replyWakeDelivery); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("snapshots taken by a pass that delivered nothing = %d, want 1", calls)
	}
	for _, message := range messages {
		if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending {
			t.Fatalf("wake row of message %d = %+v, want pending inside its hold", message.ID, row)
		}
	}

	// Every recipient is idle now: each delivery forgets the snapshot, so
	// each later recipient is judged on a snapshot taken after it.
	state = org.StateIdle
	calls = 0
	if _, err := drainReplyWakeOutboxWithHealth(ctx, store, newest, replyWakeCoalescingWindow, worker.replyWakeDelivery); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatalf("snapshots taken by a pass delivering to three recipients = %d, want 3 (one before each delivery)", calls)
	}
	for _, message := range messages {
		if row := f.wakeRow(message); row.state == db.WakeOutboxStatePending {
			t.Fatalf("wake row of message %d = %+v, want delivered to an idle recipient", message.ID, row)
		}
	}
}

// A Herdr that cannot answer costs a pass one failed snapshot, not one per
// recipient, and every recipient it could not judge is deferred as such.
func TestReplyWakeDrainPassSharesAFailedOrgSnapshot(t *testing.T) {
	ctx := context.Background()
	store, sink, _, home := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p1"}, {"a", "w1:p2"}, {"b", "w1:p3"}, {"c", "w1:p4"}})
	state := org.StateIdle
	calls := 0
	withOrgProvider(t, countingOrgProvider{state: &state, calls: &calls, fail: errors.New("herdr timed out")})
	worker := defaultJobWorker(store, io.Discard, home)
	installReplyWakeProductionSink(t, worker, sink.sink)
	f := deferralNoticeFixture{t: t, store: store}

	var messages []db.Message
	var newest time.Time
	for _, recipient := range []string{"a", "b", "c"} {
		message, createdAt := f.send("owner", recipient)
		messages = append(messages, message)
		newest = createdAt
	}
	// The health grading reports the deferred rows as outstanding; that is
	// the expected result, not a failure of the pass.
	_, _ = drainReplyWakeOutboxWithHealth(ctx, store, newest, replyWakeCoalescingWindow, worker.replyWakeDelivery)
	if calls != 1 {
		t.Fatalf("snapshots attempted against a failing Herdr = %d, want 1", calls)
	}
	for _, message := range messages {
		if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending || row.lastError != messageRecipientStateUnavailableReason {
			t.Fatalf("wake row of message %d = %+v, want pending with %q", message.ID, row, messageRecipientStateUnavailableReason)
		}
	}
}

type agentCountingOrgProvider struct {
	countingOrgProvider
	agentCalls *int
}

func (p agentCountingOrgProvider) AgentSnapshot(context.Context) (org.Snapshot, error) {
	*p.agentCalls++
	return org.Snapshot{}, nil
}

// A role bound to a registered agent never costs a full snapshot; a role bound
// to a pane still gets one, and each kind is read once per pass.
func TestReadinessSnapshotReadsAgentListForAgentBoundRole(t *testing.T) {
	state, full, agents := org.StateIdle, 0, 0
	withOrgProvider(t, agentCountingOrgProvider{countingOrgProvider{state: &state, calls: &full}, &agents})
	ctx := withOrgSnapshotMemo(context.Background(), &orgSnapshotMemo{})
	probe := func(pane string) {
		t.Helper()
		if _, err := readinessSnapshot(ctx, config.OrgConfig{}, config.OrgRole{Name: "a", Pane: pane}); err != nil {
			t.Fatal(err)
		}
	}
	probe("agent:a")
	probe("agent:studio/a")
	if full != 0 || agents != 1 {
		t.Fatalf("agent-bound roles: full=%d agents=%d, want 0 and 1", full, agents)
	}
	probe("w1:p2")
	probe("agent:a")
	if full != 1 || agents != 1 {
		t.Fatalf("after a pane-bound role: full=%d agents=%d, want 1 and 1", full, agents)
	}
}

// A shared snapshot is reused only while it is younger than the bound and
// only for the roster it was taken for.
func TestOrgSnapshotMemoBoundsAgeAndRoster(t *testing.T) {
	if orgSnapshotMemoMaxAge <= 0 || orgSnapshotMemoMaxAge > replyWakeFreshInterval {
		t.Fatalf("orgSnapshotMemoMaxAge = %s, want within (0, %s]", orgSnapshotMemoMaxAge, replyWakeFreshInterval)
	}
	_, _, _, home := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p1"}, {"a", "w1:p2"}})
	state := org.StateIdle
	calls := 0
	withOrgProvider(t, countingOrgProvider{state: &state, calls: &calls})
	paths := config.PathsForHome(home)
	cfg, err := config.LoadOrg(paths)
	if err != nil {
		t.Fatal(err)
	}
	memo := &orgSnapshotMemo{}
	ctx := withOrgSnapshotMemo(context.Background(), memo)
	probe := func(cfg config.OrgConfig) {
		t.Helper()
		role, _ := cfg.Role("a")
		if _, err := readinessSnapshot(ctx, cfg, role); err != nil {
			t.Fatal(err)
		}
	}

	probe(cfg)
	memo.full.takenAt = time.Now().Add(-orgSnapshotMemoMaxAge / 2)
	probe(cfg)
	if calls != 1 {
		t.Fatalf("snapshots within the age bound = %d, want 1", calls)
	}
	memo.full.takenAt = time.Now().Add(-orgSnapshotMemoMaxAge)
	probe(cfg)
	if calls != 2 {
		t.Fatalf("snapshots once the shared one reached the age bound = %d, want 2", calls)
	}

	repaned := "[org.roles.\"owner\"]\nscope=[\"*\"]\npane=\"w1:p1\"\n[org.roles.\"a\"]\nscope=[\"*\"]\npane=\"w1:p9\"\nparent=\"owner\"\n"
	if err := os.WriteFile(paths.ConfigFile, []byte(repaned), 0o600); err != nil {
		t.Fatal(err)
	}
	moved, err := config.LoadOrg(paths)
	if err != nil {
		t.Fatal(err)
	}
	probe(moved)
	if calls != 3 {
		t.Fatalf("snapshots after a role moved to another pane = %d, want 3", calls)
	}

	rescoped := "[org.roles.\"owner\"]\nscope=[\"*\"]\npane=\"w1:p1\"\n[org.roles.\"a\"]\nscope=[\"repo/a\"]\npane=\"w1:p9\"\nparent=\"owner\"\n"
	if err := os.WriteFile(paths.ConfigFile, []byte(rescoped), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := config.LoadOrg(paths)
	if err != nil {
		t.Fatal(err)
	}
	probe(changed)
	if calls != 4 {
		t.Fatalf("snapshots after a role field other than pane changed = %d, want 4", calls)
	}
}
