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

// wakeOutboxGroupBatches maps each notification group of pending to its first
// batch, the rows drainGroup decides a hold for (at most
// replyWakeMaxCoalescedItems, oldest first), so every reader of the routine
// hold applies it to the same rows.
func wakeOutboxGroupBatches(pending []db.WakeOutboxObligation) (map[string][]db.WakeOutboxObligation, error) {
	groups := make(map[string][]db.WakeOutboxObligation)
	for _, row := range pending {
		key, err := wakeOutboxGroupKey(row)
		if err != nil {
			return nil, err
		}
		if len(groups[key]) < replyWakeMaxCoalescedItems {
			groups[key] = append(groups[key], row)
		}
	}
	return groups, nil
}

// routineHeldUntil returns, for each pending row whose group the recipient's
// routine policy holds, when that hold ends: the group's oldest row plus the
// window. A row absent from the map is not held.
func routineHeldUntil(pending []db.WakeOutboxObligation, policyFor func(role string) routineWakePolicy) (map[int64]time.Time, error) {
	groups, err := wakeOutboxGroupBatches(pending)
	if err != nil {
		return nil, err
	}
	policies := make(map[string]routineWakePolicy)
	held := make(map[int64]time.Time)
	for _, batch := range groups {
		role := strings.ToLower(strings.TrimSpace(batch[0].TargetRole))
		policy, ok := policies[role]
		if !ok {
			policy = policyFor(role)
			policies[role] = policy
		}
		hold := policy.hold(batch)
		if hold <= 0 {
			continue
		}
		anchor, err := time.Parse(time.RFC3339Nano, batch[0].CreatedAt)
		if err != nil {
			return nil, err
		}
		for _, row := range batch {
			held[row.ID] = anchor.Add(hold)
		}
	}
	return held, nil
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
