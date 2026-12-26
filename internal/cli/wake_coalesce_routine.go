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
//
// Mail marked --fyi, for any recipient, waits longer: up to fyi, but only while
// the recipient is idle. It starts no turn, and joins one that runs anyway.
type routineWakePolicy struct {
	window time.Duration
	fyi    time.Duration
	// bosses is the recipient's parent chain, owner included: their plain
	// messages are direction, never routine.
	bosses []string
}

func newRoutineWakePolicy(cfg config.OrgConfig, role string) routineWakePolicy {
	policy := routineWakePolicy{fyi: cfg.FYIMaxWaitFor(role)}
	if window := cfg.WakeCoalesceWindowFor(role); window > 0 {
		policy.window, policy.bosses = window, cfg.Ancestors(role)
	}
	return policy
}

// active reports whether the policy may hold any row.
func (p routineWakePolicy) active() bool { return p.window > 0 || p.fyi > 0 }

// roleMail reports whether row is a plain conversation message from another
// role that its sender did not mark urgent. Directives, escalations, verdicts,
// facts, blocks, @system notices and every other wake kind are never held.
func roleMail(row db.WakeOutboxObligation) bool {
	if row.MessageID == 0 || row.MessageUrgent || row.MessageKind != "message" ||
		row.SourceKind != db.WakeOutboxSourceWorkflowNote ||
		!strings.HasPrefix(strings.ToLower(row.CoalesceKey), db.WakeOutboxReplyCoalescePrefix) {
		return false
	}
	sender := strings.TrimSpace(row.MessageSender)
	return sender != "" && sender != db.MessageSystemSender && !strings.EqualFold(sender, strings.TrimSpace(row.TargetRole))
}

// onlyFYI reports whether group holds nothing but --fyi mail, so that a wake for
// another reason may take it along.
func onlyFYI(group []db.WakeOutboxObligation) bool {
	return !slices.ContainsFunc(group, func(row db.WakeOutboxObligation) bool { return !row.MessageFYI || !roleMail(row) })
}

// fyiRow reports whether row waits for its recipient's next turn.
func (p routineWakePolicy) fyiRow(row db.WakeOutboxObligation) bool {
	return p.fyi > 0 && row.MessageFYI && roleMail(row)
}

// routine reports whether row is mail a coordinator's window may hold: role
// mail from outside the recipient's parent chain.
func (p routineWakePolicy) routine(row db.WakeOutboxObligation) bool {
	return p.window > 0 && roleMail(row) && !slices.ContainsFunc(p.bosses, func(boss string) bool {
		return strings.EqualFold(boss, strings.TrimSpace(row.MessageSender))
	})
}

// routineHeldUntil returns, for each pending row whose group the recipient's
// routine policy holds, when that hold ends at the latest. A row absent from
// the map is not held.
func routineHeldUntil(pending []db.WakeOutboxObligation, policyFor func(role string) routineWakePolicy) (map[int64]time.Time, error) {
	groups, _, err := groupWakeOutboxObligations(pending)
	if err != nil {
		return nil, err
	}
	policies := make(map[string]routineWakePolicy)
	held := make(map[int64]time.Time)
	for _, group := range groups {
		role := strings.ToLower(strings.TrimSpace(group[0].TargetRole))
		policy, ok := policies[role]
		if !ok {
			policy = policyFor(role)
			policies[role] = policy
		}
		hold := policy.hold(group, false)
		if hold <= 0 {
			continue
		}
		anchor, err := time.Parse(time.RFC3339Nano, group[0].CreatedAt)
		if err != nil {
			return nil, err
		}
		for _, row := range group {
			held[row.ID] = anchor.Add(hold)
		}
	}
	return held, nil
}

// hold is how long a notification group, oldest row first, waits after its
// oldest row: until the first of its rows is due. It is 0 when any row must
// wake at once (that wake carries the held rows along), or when the routine
// rows alone fill a wake, since waiting cannot make it carry more. A working
// recipient is taking a turn already, so --fyi mail does not wait for one.
func (p routineWakePolicy) hold(group []db.WakeOutboxObligation, working bool) time.Duration {
	if !p.active() || len(group) == 0 {
		return 0
	}
	anchor, err := time.Parse(time.RFC3339Nano, group[0].CreatedAt)
	if err != nil {
		return 0
	}
	var hold time.Duration
	routine := 0
	for index, row := range group {
		var wait time.Duration
		switch {
		case p.fyiRow(row) && !working:
			wait = p.fyi
		case p.routine(row):
			wait = p.window
			if p.fyiRow(row) {
				wait = min(p.fyi, p.window)
			}
			routine++
		default:
			return 0
		}
		created, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
		if err != nil {
			return 0
		}
		if due := created.Add(wait).Sub(anchor); index == 0 || due < hold {
			hold = due
		}
	}
	if routine >= replyWakeMaxCoalescedItems {
		return 0
	}
	return hold
}
