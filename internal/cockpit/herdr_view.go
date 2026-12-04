package cockpit

import (
	"context"
	"strings"
	"sync"
)

// herdrView is one reading of Herdr shared by every readiness probe that runs
// under a context from WithHerdrView (#2830): the API snapshot, agent list and
// saved machine list behind the org provider's Snapshot are each asked of
// Herdr once, on first need, and later probes resolve against that answer. A
// reply-wake drain probes the readiness of every pending group, and asked per
// group, ~135 groups made a pass take one to two minutes.
//
// The view is fail-safe in three ways:
//   - Only a successful read is kept. A failed one is not remembered, so the
//     next probe asks Herdr again; one transient failure never decides later
//     groups.
//   - Only readiness reads through it. Delivery (target resolution, the
//     pane's foreground processes) reads Herdr live, so a wake always goes to
//     the runtime in the pane now.
//   - A notification handed to a runtime drops what the view holds
//     (dropHerdrView): it can start a turn, so later probes read the
//     recipient's activity again and an idle answer from before the send
//     never lifts the hold on a now-working recipient.
type herdrView struct {
	mu    sync.Mutex
	reads map[string]string
}

type herdrViewKey struct{}

// WithHerdrView returns ctx carrying a fresh, empty view. Readiness probes
// made under it share each successful Herdr read until a delivery drops it.
func WithHerdrView(ctx context.Context) context.Context {
	return context.WithValue(ctx, herdrViewKey{}, &herdrView{reads: make(map[string]string)})
}

// viewRunner returns run reading through the view the call's ctx carries, if
// any. The lock is held across the call so concurrent probes of one view
// share a single subprocess rather than racing to start their own.
func viewRunner(run runner) runner {
	return func(ctx context.Context, args ...string) (string, error) {
		view, _ := ctx.Value(herdrViewKey{}).(*herdrView)
		if view == nil {
			return run(ctx, args...)
		}
		key := strings.Join(args, "\x00")
		view.mu.Lock()
		defer view.mu.Unlock()
		if out, ok := view.reads[key]; ok {
			return out, nil
		}
		out, err := run(ctx, args...)
		if err == nil {
			view.reads[key] = out
		}
		return out, err
	}
}

// dropHerdrView forgets every read of the view ctx carries. Delivery calls it
// before it hands a notification to a runtime.
func dropHerdrView(ctx context.Context) {
	view, _ := ctx.Value(herdrViewKey{}).(*herdrView)
	if view == nil {
		return
	}
	view.mu.Lock()
	clear(view.reads)
	view.mu.Unlock()
}
