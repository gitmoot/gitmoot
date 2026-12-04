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
type viewHerdr struct {
	mu     sync.Mutex
	calls  map[string]int
	failOn string
}

func (h *viewHerdr) run(_ context.Context, args ...string) (string, error) {
	key := strings.Join(args, " ")
	h.mu.Lock()
	h.calls[key]++
	h.mu.Unlock()
	if key == h.failOn {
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

// readAll makes the reads one wake group makes: the readiness snapshot (api
// snapshot, agent list, machine list), the delivery target (agent list,
// machine list) and each pane's process info.
func readAll(ctx context.Context, t *testing.T, h *viewHerdr) {
	t.Helper()
	provider := newHerdrOrgProvider(h.run, []config.OrgRole{{Name: "owner", Pane: "agent:owner"}, {Name: "far", Pane: "agent:m1/far"}}, nil)
	if _, err := provider.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	client := herdrClient{run: h.run}
	if _, ok, err := client.resolveRegisteredRecipient(ctx, "agent:m1/far"); !ok || err != nil {
		t.Fatalf("remote target ok=%v err=%v", ok, err)
	}
	for _, pane := range []string{"w1:p1", "w1:p2"} {
		if _, err := client.paneForegroundPIDs(ctx, pane); err != nil {
			t.Fatal(err)
		}
	}
}

// TestHerdrViewReadsEachAnswerOncePerView pins #2830: under one view the
// agent list, machine list and snapshot are asked once however many groups
// resolve against them, process info once per pane, and a new view asks again.
func TestHerdrViewReadsEachAnswerOncePerView(t *testing.T) {
	h := &viewHerdr{calls: map[string]int{}}
	view := WithHerdrView(context.Background(), NewHerdrView())
	for range 5 {
		readAll(view, t, h)
	}
	for _, key := range []string{"api snapshot", "agent list", "machine list --json", "pane process-info --pane w1:p1", "pane process-info --pane w1:p2"} {
		if got := h.count(key); got != 1 {
			t.Fatalf("%q ran %d times under one view, want 1", key, got)
		}
	}
	readAll(WithHerdrView(context.Background(), NewHerdrView()), t, h)
	if got := h.count("agent list"); got != 2 {
		t.Fatalf("a new view read the agent list %d times in total, want 2", got)
	}
	readAll(context.Background(), t, h)
	if got := h.count("api snapshot"); got != 3 {
		t.Fatalf("a read without a view ran the snapshot %d times in total, want 3", got)
	}
}

// TestHerdrViewRemembersAFailedRead: a failed read is not retried within the
// view (its per-group cost is what the view removes) and never becomes a
// success; a new view asks Herdr again.
func TestHerdrViewRemembersAFailedRead(t *testing.T) {
	h := &viewHerdr{calls: map[string]int{}, failOn: "agent list"}
	ctx := WithHerdrView(context.Background(), NewHerdrView())
	client := herdrClient{run: h.run}
	for range 3 {
		if _, err := client.registeredAgents(ctx); err == nil {
			t.Fatal("a failed agent list read as success")
		}
	}
	if got := h.count("agent list"); got != 1 {
		t.Fatalf("failed agent list ran %d times under one view, want 1", got)
	}
	h.failOn = ""
	if _, err := client.registeredAgents(WithHerdrView(context.Background(), NewHerdrView())); err != nil {
		t.Fatalf("new view after recovery: %v", err)
	}
}
