package cockpit

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
)

// viewHerdr answers the reads a wake drain makes and counts each invocation.
// failOnce fails the next call of that command, once.
type viewHerdr struct {
	mu       sync.Mutex
	calls    map[string]int
	failOnce string
}

func (h *viewHerdr) run(_ context.Context, args ...string) (string, error) {
	key := strings.Join(args, " ")
	h.mu.Lock()
	h.calls[key]++
	fail := key == h.failOnce
	if fail {
		h.failOnce = ""
	}
	h.mu.Unlock()
	if fail {
		return "", errors.New("herdr unreachable")
	}
	switch {
	case key == "api snapshot":
		return `{"result":{"snapshot":{"version":"1","panes":[{"pane_id":"w1:p1","label":"owner","agent":"omp","agent_status":"idle"}]}}}`, nil
	case key == "agent list":
		return `{"result":{"agents":[{"name":"owner","pane_id":"w1:p1","agent":"omp"},{"name":"m1/far","pane_id":"w9:p1","agent":"omp","machine_id":"m1","agent_status":"idle","reachability":"reachable"}]}}`, nil
	case key == "machine list --json":
		return `[{"id":"m1","label":"far-box"}]`, nil
	case strings.HasPrefix(key, "pane process-info --pane "):
		pane := strings.TrimPrefix(key, "pane process-info --pane ")
		return `{"result":{"process_info":{"pane_id":"` + pane + `","foreground_processes":[{"pid":4242}]}}}`, nil
	}
	return "", errors.New("unexpected herdr call: " + key)
}

func (h *viewHerdr) count(key string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[key]
}

func (h *viewHerdr) snapshot(ctx context.Context) error {
	provider := newHerdrOrgProvider(h.run, []config.OrgRole{{Name: "owner", Pane: "agent:owner"}, {Name: "far", Pane: "agent:m1/far"}}, nil)
	_, err := provider.Snapshot(ctx)
	return err
}

// TestHerdrViewSharesOnlyReadinessReads pins #2830 and its fail-safe scope:
// under one view the readiness snapshot's API snapshot, agent list and
// machine list are asked once however many groups probe, while delivery's
// target resolution and foreground process read Herdr every time, and a new
// view asks again.
func TestHerdrViewSharesOnlyReadinessReads(t *testing.T) {
	h := &viewHerdr{calls: map[string]int{}}
	ctx := WithHerdrView(context.Background())
	client := herdrClient{run: h.run}
	for range 5 {
		if err := h.snapshot(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"api snapshot", "agent list", "machine list --json"} {
		if got := h.count(key); got != 1 {
			t.Fatalf("readiness %q ran %d times under one view, want 1", key, got)
		}
	}
	for range 5 {
		if _, ok, err := client.resolveRegisteredRecipient(ctx, "agent:m1/far"); !ok || err != nil {
			t.Fatalf("remote target ok=%v err=%v", ok, err)
		}
		if _, err := client.paneForegroundPIDs(ctx, "w1:p1"); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.count("agent list"); got != 6 {
		t.Fatalf("agent list ran %d times, want 1 readiness + 5 live target resolutions", got)
	}
	if got := h.count("pane process-info --pane w1:p1"); got != 5 {
		t.Fatalf("process info ran %d times under the view, want 5 (always live)", got)
	}
	if err := h.snapshot(WithHerdrView(context.Background())); err != nil {
		t.Fatal(err)
	}
	if got := h.count("api snapshot"); got != 2 {
		t.Fatalf("a new view ran the snapshot %d times in total, want 2", got)
	}
}

// TestHerdrViewRetriesAFailedRead: a failed read is never kept, so the next
// probe under the same view asks Herdr again, and only its success is shared.
func TestHerdrViewRetriesAFailedRead(t *testing.T) {
	h := &viewHerdr{calls: map[string]int{}, failOnce: "api snapshot"}
	ctx := WithHerdrView(context.Background())
	if err := h.snapshot(ctx); err == nil {
		t.Fatal("a failed api snapshot read as success")
	}
	for range 3 {
		if err := h.snapshot(ctx); err != nil {
			t.Fatalf("snapshot after recovery: %v", err)
		}
	}
	if got := h.count("api snapshot"); got != 2 {
		t.Fatalf("api snapshot ran %d times, want 2 (the failure, then one shared success)", got)
	}
}

// TestHerdrViewDropsWhenANotificationIsSent: a notification handed to a
// runtime can start its turn, so the next probe reads Herdr again. A wake
// deferred before anything is sent keeps the view.
func TestHerdrViewDropsWhenANotificationIsSent(t *testing.T) {
	h := &viewHerdr{calls: map[string]int{}}
	ctx := WithHerdrView(context.Background())
	if err := h.snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	client := herdrClient{run: h.run}
	if delivered, _, err := client.agentNotify(ctx, newOMPRegistry(t), "", ompTestTarget(), "unregistered"); delivered || err == nil {
		t.Fatalf("unregistered runtime delivered=%v err=%v, want a deferral", delivered, err)
	}
	if err := h.snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if got := h.count("api snapshot"); got != 1 {
		t.Fatalf("api snapshot ran %d times after a pre-send deferral, want 1", got)
	}
	dir := newOMPRegistry(t)
	startFakeOMPAddon(t, dir, "rt1", testPID, func(id string) string {
		return `{"v":1,"id":"` + id + `","status":"accepted","mode":"idle"}`
	})
	if delivered, _, err := client.agentNotify(ctx, dir, "", ompTestTarget(), "wake"); !delivered || err != nil {
		t.Fatalf("delivered=%v err=%v", delivered, err)
	}
	if err := h.snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if got := h.count("api snapshot"); got != 2 {
		t.Fatalf("api snapshot ran %d times after a delivery, want 2", got)
	}
}
