package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// herdrViewDrain runs one drain pass against a fake herdr binary on PATH,
// through the production readiness probe, org provider and Cockpit sink, and
// returns the herdr invocations it made. owner runs agy and lane runs omp
// (both idle, so each group is probed and its wake attempted); far is bound to
// a federated machine. Neither runtime has a registration, so every attempted
// wake is deferred and its rows stay pending. laneKinds answers the lane
// pane's agent kind for the nth api snapshot (the last one repeats).
func herdrViewDrain(t *testing.T, facts map[string]int64, laneKinds ...string) (*db.Store, map[string]int) {
	t.Helper()
	store, sink, _, _ := replyWakeTestHarness(t, []replyWakeTestRole{
		{"owner", "agent:owner"}, {"lane", "agent:lane"}, {"far", "agent:m1/far"},
	})
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	snapshots := filepath.Join(dir, "snapshots")
	var kinds strings.Builder
	for n, kind := range laneKinds {
		fmt.Fprintf(&kinds, "[ \"$n\" -ge %d ] && kind=%s\n", n+1, kind)
	}
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %[1]q
case "$*" in
"status --json") echo '{"server":{"running":true}}' ;;
"api snapshot")
  n=$(( $(cat %[2]q 2>/dev/null || echo 0) + 1 )); echo "$n" > %[2]q
  kind=omp
%[3]s  echo '{"result":{"snapshot":{"version":"1","panes":[{"pane_id":"w1:p1","label":"owner","agent":"agy","agent_status":"idle"},{"pane_id":"w1:p2","label":"lane","agent":"'"$kind"'","agent_status":"idle"}]}}}' ;;
"agent list") echo '{"result":{"agents":[{"name":"owner","pane_id":"w1:p1","agent":"agy"},{"name":"lane","pane_id":"w1:p2","agent":"omp"},{"name":"m1/far","pane_id":"w9:p1","agent":"omp","machine_id":"m1","agent_status":"idle","reachability":"reachable"}]}}' ;;
"machine list --json") echo '[{"id":"m1","label":"far-box"}]' ;;
"pane process-info --pane "*) echo '{"result":{"process_info":{"pane_id":"'"$4"'","foreground_processes":[{"pid":4242}]}}}' ;;
*) echo "unexpected herdr call: $*" >&2; exit 2 ;;
esac
`, log, snapshots, kinds.String())
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	original := newOrgProvider
	newOrgProvider = func(roles []config.OrgRole) org.Provider { return cockpit.NewHerdrOrgProvider(roles) }
	t.Cleanup(func() { newOrgProvider = original })
	sink.sink.wake = cockpit.New(cockpit.Options{HerdrBin: "herdr", OMPRuntimeDir: t.TempDir(), AgyRuntimeDir: t.TempDir()})

	id := int64(0)
	for _, role := range []string{"owner", "lane", "far"} {
		for range facts[role] {
			id++
			insertAwaitedFactWakeForTest(t, store, db.AwaitedFactWakePayload{
				ID: id, WaiterRole: role, SubjectKind: db.AwaitedFactSubjectReviewVerdict,
				SubjectKey: fmt.Sprintf("acme/widget#%d@head", id), State: db.AwaitedFactStateSatisfied,
			})
		}
	}
	base := replyWakeTestDeliveryResolver(sink)
	ready := messageRecipientReadiness(sink.sink.home)
	resolve := func(ctx context.Context) (replyWakeDelivery, error) {
		delivery, err := base(ctx)
		delivery.ready = ready
		return delivery, err
	}
	if _, err := drainReplyWakeOutboxWithHealth(context.Background(), store, time.Now().Add(time.Hour), time.Second, resolve); err != nil &&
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
	return store, calls
}

// TestReplyWakeDrainTakesOneHerdrViewPerPass pins #2830: eleven pending groups
// across three recipients made one drain pass run the agent list, machine list
// and snapshot once per group (plus one agent list per attempted wake), ~600
// herdr subprocesses per 75s live, so live seats' wakes waited 1-3 minutes.
// A pass now reads each once for its group loop and once more for its fresh
// closing view, and each pane's process info once.
func TestReplyWakeDrainTakesOneHerdrViewPerPass(t *testing.T) {
	store, calls := herdrViewDrain(t, map[string]int64{"owner": 4, "lane": 4, "far": 3})
	for _, read := range []string{"api snapshot", "agent list", "machine list --json"} {
		if calls[read] > 2 {
			t.Fatalf("%q ran %d times in one pass, want at most 2 (group loop + closing view); calls=%v", read, calls[read], calls)
		}
	}
	for _, pane := range []string{"w1:p1", "w1:p2"} {
		if got := calls["pane process-info --pane "+pane]; got != 1 {
			t.Fatalf("process info of %s ran %d times in one pass, want 1 (its four wakes were attempted); calls=%v", pane, got, calls)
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
	store, calls := herdrViewDrain(t, map[string]int64{"lane": 3}, "claude", "omp")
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
