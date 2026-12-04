package cockpit

import (
	"context"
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
//   - Only a read that decoded and validated is kept, as the decoded value.
//     A failed run, or an exit-0 reply the caller rejects, is not
//     remembered, so the next probe asks Herdr again; one transient failure
//     never decides later groups.
//   - Only readiness reads through it. Delivery (target resolution, the
//     pane's foreground processes) reads Herdr live, so a wake always goes to
//     the runtime in the pane now.
//   - A notification handed to a runtime drops what the view holds
//     (dropHerdrView): it can start a turn, so later probes read the
//     recipient's activity again and an idle answer from before the send
//     never lifts the hold on a now-working recipient.
type herdrView struct {
	mu    sync.Mutex
	reads map[string]any
	// served counts the reads answered from reads rather than Herdr.
	served int
}

type herdrViewKey struct{}

// WithHerdrView returns ctx carrying a fresh, empty view. Readiness probes
// made under it share each validated Herdr read until a delivery drops it.
func WithHerdrView(ctx context.Context) context.Context {
	return context.WithValue(ctx, herdrViewKey{}, &herdrView{reads: make(map[string]any)})
}

// viewRead returns the value read decodes and validates, through the view
// ctx carries, if any: a kept value is reused, and read's result is kept
// only when it returns no error. The lock is held across read so concurrent
// probes of one view share a single subprocess rather than racing to start
// their own. read must not itself read through the view.
func viewRead[T any](ctx context.Context, key string, read func() (T, error)) (T, error) {
	view, _ := ctx.Value(herdrViewKey{}).(*herdrView)
	if view == nil {
		return read()
	}
	view.mu.Lock()
	defer view.mu.Unlock()
	if kept, ok := view.reads[key].(T); ok {
		view.served++
		return kept, nil
	}
	value, err := read()
	if err == nil {
		view.reads[key] = value
	}
	return value, err
}

// HerdrViewServed reports how many reads the view ctx carries has answered
// from what it kept rather than from Herdr. A caller compares it around a
// probe: if it grew, part of the answer may predate the probe, so the
// answer may allow an attempt but must not, alone, decide a durable
// negative outcome.
func HerdrViewServed(ctx context.Context) int {
	view, _ := ctx.Value(herdrViewKey{}).(*herdrView)
	if view == nil {
		return 0
	}
	view.mu.Lock()
	defer view.mu.Unlock()
	return view.served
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
