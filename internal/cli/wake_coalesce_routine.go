package cli

import (
	"slices"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

// routineWakePolicy is how one recipient's routine mail is held (#3239).
// Every routine message to a coordinator would otherwise be a wake of its own,
// and each wake costs the coordinator a model turn: about 15 hourly stock
// reports woke jarvis one by one overnight with nothing to act on. Held mail
// waits up to window from the oldest held row and then goes out as ONE wake
// naming every message, so nothing is lost and the count is kept (#2222).
type routineWakePolicy struct {
	window time.Duration
	// bosses is the recipient's parent chain, owner included: their plain
	// messages are direction, never routine.
	bosses []string
}

func newRoutineWakePolicy(cfg config.OrgConfig, role string) routineWakePolicy {
	window := cfg.WakeCoalesceWindowFor(role)
	if window <= 0 {
		return routineWakePolicy{}
	}
	return routineWakePolicy{window: window, bosses: cfg.Ancestors(role)}
}

// routine reports whether row is a routine message this policy may hold: a
// plain conversation message from a role outside the recipient's parent chain
// that its sender did not mark urgent. Directives, escalations, verdicts,
// facts, blocks, @system notices and every other wake kind are never routine.
func (p routineWakePolicy) routine(row db.WakeOutboxObligation) bool {
	if p.window <= 0 || row.MessageID == 0 || row.MessageUrgent || row.MessageKind != "message" ||
		row.SourceKind != db.WakeOutboxSourceWorkflowNote ||
		!strings.HasPrefix(strings.ToLower(row.CoalesceKey), db.WakeOutboxReplyCoalescePrefix) {
		return false
	}
	sender := strings.ToLower(strings.TrimSpace(row.MessageSender))
	if sender == "" || sender == db.MessageSystemSender || strings.EqualFold(sender, strings.TrimSpace(row.TargetRole)) {
		return false
	}
	return !slices.ContainsFunc(p.bosses, func(boss string) bool { return strings.EqualFold(boss, sender) })
}

// hold is how long batch waits after its oldest row: the window when every
// member is routine, and 0 when any member must wake at once (it carries the
// held routine rows along) or the batch is already full, since waiting cannot
// make a full batch carry more.
func (p routineWakePolicy) hold(batch []db.WakeOutboxObligation) time.Duration {
	if p.window <= 0 || len(batch) == 0 || len(batch) >= replyWakeMaxCoalescedItems {
		return 0
	}
	for _, row := range batch {
		if !p.routine(row) {
			return 0
		}
	}
	return p.window
}
