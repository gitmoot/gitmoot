package cli

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// herdrViewFixture describes one drain pass against a fake herdr binary.
// owner runs agy and lane runs omp, both idle unless lane says otherwise; far
// is bound to a federated machine. owner has no agy registration, so its
// wakes are deferred before anything is sent.
type herdrViewFixture struct {
	facts map[string]int64
	// lane answers the lane pane for the nth api snapshot (the last one
	// repeats): "<agent> <status>", "fail" for a snapshot that fails, or
	// "envelope" for an exit-0 error envelope.
	lane []string
	// messages is how many messages owner sends lane.
	messages int
	// lanePIDs is the lane pane's foreground process for the nth process info
	// read (the last one repeats); 4242 when empty.
	lanePIDs []int
	// runtimes are the processes with a registered OMP inbox runtime that
	// accepts every wake. Without one, lane's wakes are deferred unsent.
	runtimes []int
	// young drains right after the rows were made, with the two-minute hold
	// for working recipients; otherwise every row is an hour past its hold.
	young bool
}

// fakeOMPRuntime is a registered OMP inbox add-on that accepts every wake.
type fakeOMPRuntime struct {
	mu       sync.Mutex
	accepted int
}

func (r *fakeOMPRuntime) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.accepted
}

func startFakeOMPRuntime(t *testing.T, dir string, pid int) *fakeOMPRuntime {
	t.Helper()
	endpoint := filepath.Join(dir, fmt.Sprintf("rt%d.sock", pid))
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: endpoint, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	if err := os.Chmod(endpoint, 0o600); err != nil {
		t.Fatal(err)
	}
	registration, err := json.Marshal(map[string]any{
		"version": 1, "runtimeId": fmt.Sprintf("rt%d", pid), "sessionId": fmt.Sprintf("session-%d", pid),
		"generation": 1, "pid": pid, "endpoint": endpoint,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("rt%d.json", pid)), registration, 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := &fakeOMPRuntime{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				line, err := bufio.NewReader(conn).ReadBytes('\n')
				if err != nil {
					return
				}
				var request struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(line, &request) != nil {
					return
				}
				runtime.mu.Lock()
				runtime.accepted++
				runtime.mu.Unlock()
				_, _ = fmt.Fprintf(conn, `{"v":1,"id":%q,"status":"accepted","mode":"idle"}`+"\n", request.ID)
			}()
		}
	}()
	return runtime
}

// herdrViewDrain runs one drain pass through the production readiness probe,
// org provider and Cockpit sink, and returns the herdr invocations it made
// and the registered runtimes by pid.
func herdrViewDrain(t *testing.T, fixture herdrViewFixture) (*db.Store, map[string]int, map[int]*fakeOMPRuntime) {
	t.Helper()
	store, sink, _, _ := replyWakeTestHarness(t, []replyWakeTestRole{
		{"owner", "agent:owner"}, {"lane", "agent:lane"}, {"far", "agent:m1/far"},
	})
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	var lane, pids strings.Builder
	for n, answer := range fixture.lane {
		kind, status := answer, ""
		if answer != "fail" && answer != "envelope" {
			kind, status, _ = strings.Cut(answer, " ")
		}
		fmt.Fprintf(&lane, "  [ \"$n\" -ge %d ] && kind=%s status=%s\n", n+1, kind, status)
	}
	for n, pid := range fixture.lanePIDs {
		fmt.Fprintf(&pids, "  [ \"$n\" -ge %d ] && pid=%d\n", n+1, pid)
	}
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %[1]q
count() { n=$(( $(cat "%[2]s/$1" 2>/dev/null || echo 0) + 1 )); echo "$n" > "%[2]s/$1"; }
case "$*" in
"status --json") echo '{"server":{"running":true}}' ;;
"api snapshot")
  count snapshots
  kind=omp status=idle
%[3]s  [ "$kind" = fail ] && { echo "herdr api snapshot timed out" >&2; exit 1; }
  [ "$kind" = envelope ] && { echo '{"error":{"code":"busy","message":"server busy"}}'; exit 0; }
  echo '{"result":{"snapshot":{"version":"1","panes":[{"pane_id":"w1:p1","label":"owner","agent":"agy","agent_status":"idle"},{"pane_id":"w1:p2","label":"lane","agent":"'"$kind"'","agent_status":"'"$status"'"}]}}}' ;;
"agent list") echo '{"result":{"agents":[{"name":"owner","pane_id":"w1:p1","agent":"agy"},{"name":"lane","pane_id":"w1:p2","agent":"omp"},{"name":"m1/far","pane_id":"w9:p1","agent":"omp","machine_id":"m1","agent_status":"idle","reachability":"reachable"}]}}' ;;
"machine list --json") echo '[{"id":"m1","label":"far-box"}]' ;;
"pane process-info --pane w1:p2")
  count lane-process-info
  pid=4242
%[4]s  echo '{"result":{"process_info":{"pane_id":"w1:p2","foreground_processes":[{"pid":'"$pid"'}]}}}' ;;
"pane process-info --pane "*) echo '{"result":{"process_info":{"pane_id":"'"$4"'","foreground_processes":[{"pid":4242}]}}}' ;;
*) echo "unexpected herdr call: $*" >&2; exit 2 ;;
esac
`, log, dir, lane.String(), pids.String())
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	original := newOrgProvider
	newOrgProvider = func(roles []config.OrgRole) org.Provider { return cockpit.NewHerdrOrgProvider(roles) }
	t.Cleanup(func() { newOrgProvider = original })
	// A short private registry: socket paths are limited to ~100 bytes.
	registry, err := os.MkdirTemp("", "gmwake")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(registry) })
	if err := os.Chmod(registry, 0o700); err != nil {
		t.Fatal(err)
	}
	runtimes := make(map[int]*fakeOMPRuntime, len(fixture.runtimes))
	for _, pid := range fixture.runtimes {
		runtimes[pid] = startFakeOMPRuntime(t, registry, pid)
	}
	sink.sink.wake = cockpit.New(cockpit.Options{HerdrBin: "herdr", OMPRuntimeDir: registry, AgyRuntimeDir: t.TempDir()})

	id := int64(0)
	for _, role := range []string{"owner", "lane", "far"} {
		for range fixture.facts[role] {
			id++
			insertAwaitedFactWakeForTest(t, store, db.AwaitedFactWakePayload{
				ID: id, WaiterRole: role, SubjectKind: db.AwaitedFactSubjectReviewVerdict,
				SubjectKey: fmt.Sprintf("acme/widget#%d@head", id), State: db.AwaitedFactStateSatisfied,
			})
		}
	}
	for range fixture.messages {
		if _, err := store.CreateMessage(context.Background(), db.Message{Sender: "owner", Recipient: "lane", Body: "please rebase"}); err != nil {
			t.Fatal(err)
		}
	}
	base := replyWakeTestDeliveryResolver(sink)
	ready := messageRecipientReadiness(sink.sink.home)
	resolve := func(ctx context.Context) (replyWakeDelivery, error) {
		delivery, err := base(ctx)
		delivery.ready = ready
		return delivery, err
	}
	now, hold := time.Now().Add(time.Hour), time.Second
	if fixture.young {
		now, hold = time.Now(), replyWakeCoalescingWindow
	}
	if _, err := drainReplyWakeOutboxWithHealth(context.Background(), store, now, hold, resolve); err != nil &&
		!strings.Contains(err.Error(), "outstanding obligations:") {
		t.Fatalf("drain: %v", err)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		calls[line]++
	}
	return store, calls, runtimes
}

// TestReplyWakeDrainTakesOneHerdrViewPerPass pins #2830: eleven pending groups
// across three recipients made one drain pass run the agent list, machine list
// and snapshot once per group, ~600 herdr subprocesses per 75s live, so live
// seats' wakes waited 1-3 minutes. No wake here reaches a runtime, so the
// readiness reads are asked once for the group loop and once for the fresh
// closing view. Delivery reads stay live: each attempted wake resolves its
// target (agent list) and its pane's foreground process itself.
func TestReplyWakeDrainTakesOneHerdrViewPerPass(t *testing.T) {
	store, calls, _ := herdrViewDrain(t, herdrViewFixture{facts: map[string]int64{"owner": 4, "lane": 4, "far": 3}})
	const attempted = 8 // owner's and lane's wakes; far's wait for its machine
	for _, read := range []string{"api snapshot", "machine list --json"} {
		if calls[read] > 2 {
			t.Fatalf("%q ran %d times in one pass, want at most 2 (group loop + closing view); calls=%v", read, calls[read], calls)
		}
	}
	if got := calls["agent list"]; got > 2+attempted {
		t.Fatalf("agent list ran %d times in one pass, want at most 2 readiness reads + %d live target resolutions; calls=%v", got, attempted, calls)
	}
	for _, pane := range []string{"w1:p1", "w1:p2"} {
		if got := calls["pane process-info --pane "+pane]; got != 4 {
			t.Fatalf("process info of %s ran %d times in one pass, want 4 (live, once per attempted wake); calls=%v", pane, got, calls)
		}
	}
	for _, role := range []string{"owner", "lane"} {
		for _, row := range pendingRowsFor(t, store, role) {
			if !strings.Contains(row.LastError, cockpit.NotificationCapabilityUnavailable) {
				t.Fatalf("%s row %d last error = %q, want its deferred attempt", role, row.ID, row.LastError)
			}
		}
	}
	far := pendingRowsFor(t, store, "far")
	if len(far) != 3 {
		t.Fatalf("far rows pending = %d, want 3", len(far))
	}
	for _, row := range far {
		if row.LastError != cockpit.NotificationRemotePending {
			t.Fatalf("far row %d reason = %q, want the remote reason the closing view confirmed", row.ID, row.LastError)
		}
	}
}

// TestReplyWakeDrainConfirmsSkippedRecipientWithAFreshView: the lane seat
// answers as claude in the group loop's view and as omp afterwards. Its later
// groups are skipped on the first answer, and the closing confirmation must
// read Herdr again rather than reuse the loop's view, so no reason is recorded
// for them and the next pass delivers them.
func TestReplyWakeDrainConfirmsSkippedRecipientWithAFreshView(t *testing.T) {
	store, calls, _ := herdrViewDrain(t, herdrViewFixture{facts: map[string]int64{"lane": 3}, lane: []string{"claude idle", "omp idle"}})
	if calls["api snapshot"] != 2 {
		t.Fatalf("api snapshot ran %d times, want 2 (group loop + closing view); calls=%v", calls["api snapshot"], calls)
	}
	withReason := 0
	for _, row := range pendingRowsFor(t, store, "lane") {
		if row.LastError != "" {
			withReason++
			if row.LastError != cockpit.NotificationAwaitingNextTurn {
				t.Fatalf("lane row %d reason = %q", row.ID, row.LastError)
			}
		}
	}
	if withReason != 1 {
		t.Fatalf("lane rows with a recorded reason = %d, want 1 (only the group probed in the loop)", withReason)
	}
}

// TestReplyWakeDrainDeliversToThePaneForegroundRuntimeNow: the lane pane's
// foreground switches from runtime 4242 to 5151 after the first wake, while
// 4242 stays alive and would still accept. Every wake must go to the runtime
// in the pane when it is sent, never to one remembered from earlier in the
// pass.
func TestReplyWakeDrainDeliversToThePaneForegroundRuntimeNow(t *testing.T) {
	store, calls, runtimes := herdrViewDrain(t, herdrViewFixture{
		facts: map[string]int64{"lane": 3}, lanePIDs: []int{4242, 5151}, runtimes: []int{4242, 5151},
	})
	if old, current := runtimes[4242].count(), runtimes[5151].count(); old != 1 || current != 2 {
		t.Fatalf("wakes accepted by the old runtime = %d, by the current one = %d; want 1 and 2; calls=%v", old, current, calls)
	}
	if pending := pendingRowsFor(t, store, "lane"); len(pending) != 0 {
		t.Fatalf("lane rows still pending = %d, want 0", len(pending))
	}
}

// TestReplyWakeDrainHoldsYoungWakesOnceTheFirstStartsATurn: lane is idle
// when the pass starts and working once its first wake lands. Its later
// groups are young, so they wait out the hold for a working recipient rather
// than ride the idle answer from before the first wake.
func TestReplyWakeDrainHoldsYoungWakesOnceTheFirstStartsATurn(t *testing.T) {
	store, calls, runtimes := herdrViewDrain(t, herdrViewFixture{
		facts: map[string]int64{"lane": 3}, lane: []string{"omp idle", "omp working"}, runtimes: []int{4242}, young: true,
	})
	if got := runtimes[4242].count(); got != 1 {
		t.Fatalf("wakes delivered = %d, want 1 (the rest are held while lane works); calls=%v", got, calls)
	}
	pending := pendingRowsFor(t, store, "lane")
	if len(pending) != 2 {
		t.Fatalf("lane rows pending = %d, want 2 held", len(pending))
	}
	for _, row := range pending {
		if row.LastError != "" {
			t.Fatalf("held lane row %d reason = %q, want none (held, not deferred)", row.ID, row.LastError)
		}
	}
}

// TestReplyWakeDrainRetriesAFailedSnapshotForLaterGroups: the first readiness
// snapshot fails once. That group is deferred, but the failure is not the
// pass's answer: the later groups read Herdr again and are delivered.
func TestReplyWakeDrainRetriesAFailedSnapshotForLaterGroups(t *testing.T) {
	store, calls, runtimes := herdrViewDrain(t, herdrViewFixture{
		facts: map[string]int64{"lane": 4}, lane: []string{"fail", "omp idle"}, runtimes: []int{4242},
	})
	if got := runtimes[4242].count(); got != 3 {
		t.Fatalf("wakes delivered = %d, want 3 (every group after the failed snapshot); calls=%v", got, calls)
	}
	pending := pendingRowsFor(t, store, "lane")
	if len(pending) != 1 || pending[0].LastError != "recipient state unavailable; notification deferred" {
		t.Fatalf("lane rows pending = %+v, want only the group probed during the failure", pending)
	}
}

// TestReplyWakeDrainDefersViewAnswersToTheClosingRecheck: far's probe opens
// the pass's view while lane is blocked, and lane is idle by the time the
// closing view reads Herdr. Every lane answer in the group loop came from
// the view, so none may record its stale reason or earn the sender a notice
// citing it; the fresh closing read finds lane ready and leaves the rows for
// the next pass.
func TestReplyWakeDrainDefersViewAnswersToTheClosingRecheck(t *testing.T) {
	store, calls, _ := herdrViewDrain(t, herdrViewFixture{
		facts: map[string]int64{"far": 1, "lane": 2}, messages: 1, lane: []string{"omp blocked", "omp idle"},
	})
	if calls["api snapshot"] > 2 {
		t.Fatalf("api snapshot ran %d times, want at most 2 (group loop + closing view); calls=%v", calls["api snapshot"], calls)
	}
	pending := pendingRowsFor(t, store, "lane")
	if len(pending) != 3 {
		t.Fatalf("lane rows pending = %d, want 3 (2 facts, 1 message)", len(pending))
	}
	for _, row := range pending {
		if row.LastError != "" {
			t.Fatalf("lane row %d reason = %q, want none: the loop's blocked answer was stale", row.ID, row.LastError)
		}
	}
	raw, err := sql.Open("sqlite", store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var notices int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM messages WHERE sender = ? AND body LIKE 'Your message %'`, db.MessageSystemSender).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices != 0 {
		t.Fatalf("deferral notices = %d, want 0", notices)
	}
}

// TestReplyWakeDrainRereadsAfterAnExitZeroErrorEnvelope: the first snapshot
// exits 0 with an error envelope. The provider rejects it, so the view must
// not keep it: the next probe reads Herdr again and the later groups are
// delivered.
func TestReplyWakeDrainRereadsAfterAnExitZeroErrorEnvelope(t *testing.T) {
	store, calls, runtimes := herdrViewDrain(t, herdrViewFixture{
		facts: map[string]int64{"lane": 3}, lane: []string{"envelope", "omp idle"}, runtimes: []int{4242},
	})
	if got := runtimes[4242].count(); got != 2 {
		t.Fatalf("wakes delivered = %d, want 2 (every group after the envelope); calls=%v", got, calls)
	}
	if pending := pendingRowsFor(t, store, "lane"); len(pending) != 1 {
		t.Fatalf("lane rows pending = %+v, want only the group probed against the envelope", pending)
	}
}
