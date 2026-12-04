package cockpit

import (
	"context"
	"strings"
	"sync"
)

// HerdrView is one read of Herdr shared by every caller that carries it in its
// context (WithHerdrView): the agent list, the saved machine list, the API
// snapshot and each pane's process info are each asked of Herdr at most once,
// on first need, and every later caller resolves against that answer (#2830).
// A reply-wake drain pass resolves the readiness and the delivery target of
// every pending group, and before the view each group paid its own agent list,
// machine list and snapshot, so a pass of ~135 groups took one to two minutes.
//
// A failed read is remembered for the life of the view, like a successful one.
// Herdr that failed or timed out once in a pass almost always does so again,
// and asking again per group is exactly the per-group subprocess cost the view
// removes, at up to the call timeout each. Readiness and delivery then also
// agree within the view: a recipient whose state could not be read is never
// claimed through a target resolved from a later, different answer. The caller
// owns freshness by taking a new view: the drain takes one for its group loop
// and a fresh one for its closing confirmation, and its next pass asks again.
//
// Only reads go through the view; every call that changes Herdr state runs
// directly. A view belongs to one Herdr server and is safe for concurrent use.
type HerdrView struct {
	mu    sync.Mutex
	reads map[string]herdrViewRead
}

type herdrViewRead struct {
	out string
	err error
}

// NewHerdrView returns an empty view. It asks Herdr nothing until first used.
func NewHerdrView() *HerdrView {
	return &HerdrView{reads: make(map[string]herdrViewRead)}
}

type herdrViewKey struct{}

// WithHerdrView returns ctx carrying view, so Herdr reads made under it resolve
// against the view. A nil view leaves ctx unchanged.
func WithHerdrView(ctx context.Context, view *HerdrView) context.Context {
	if view == nil {
		return ctx
	}
	return context.WithValue(ctx, herdrViewKey{}, view)
}

// viewRead runs one Herdr read, through the view ctx carries when it has one.
// The lock is held across the call so concurrent callers of one view share a
// single subprocess rather than racing to start their own.
func viewRead(ctx context.Context, run runner, args ...string) (string, error) {
	view, _ := ctx.Value(herdrViewKey{}).(*HerdrView)
	if view == nil {
		return run(ctx, args...)
	}
	key := strings.Join(args, "\x00")
	view.mu.Lock()
	defer view.mu.Unlock()
	if read, ok := view.reads[key]; ok {
		return read.out, read.err
	}
	out, err := run(ctx, args...)
	view.reads[key] = herdrViewRead{out: out, err: err}
	return out, err
}
