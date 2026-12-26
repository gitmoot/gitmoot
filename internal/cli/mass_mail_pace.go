package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

const (
	// Mail whose same text went to more recipients than this is mass mail.
	massMailRecipients = 8
	// Mass mail starts the turn of one resting seat per interval.
	massMailInterval = 15 * time.Second
	// The interval while the host is short of memory. Pacing slows down but
	// never stops: a host can stay short of memory for hours, and the mail must
	// still arrive.
	massMailPressureInterval = time.Minute
	// massMailPressure is the share of time, in percent over the last minute,
	// that some process waited for memory, above which the host is short of it.
	massMailPressure = 20.0
	// --fyi mail that reached its limit still starts a turn nobody waits for,
	// so it needs a host with memory to spare. After overdueFYIWait it goes out
	// even without, one seat per massMailPressureInterval.
	overdueFYIPressure = 10.0
	overdueFYIWait     = 12 * time.Hour
	// A hibernated seat whose agent the pacer already started gets its mail
	// without a second slot for this long.
	massMailWokenFor = 10 * time.Minute
	// How long ordinary mail waits at most while the host has more working
	// agents than [org].max_working_agents. It leaves room for the one-by-one
	// start before notification_stale_after (30m by default).
	busyHostMaxWait = 25 * time.Minute
	// massMailLongest is longer than one slot a minute takes for all seats.
	massMailLongest = 4 * time.Hour
	// massMailKnownLimit bounds the remembered messages.
	massMailKnownLimit = 4096
)

// massMailPacer starts the turns that mass mail and overdue --fyi mail cause one
// after the other.
// One text to 61 seats otherwise woke about 60 agents at once, and all of them
// came back from swap together.
//
// Only the drain loop's goroutine uses it. Its state is in memory: a restart
// may start one turn early.
type massMailPacer struct {
	store    *db.Store
	pressure func() float64
	last     time.Time
	// known holds the messages already found to be mass mail, so a waiting row
	// is counted once. It is only a memory: forgetting it costs a query.
	known map[int64]bool
	// woken holds when a hibernated role's agent was started by a paced wake
	// that its runtime then put off.
	woken map[string]time.Time
	// held names the roles whose ordinary mail waited for a busy host. Their
	// turns start one after the other, or all would start when it calms down.
	held map[string]bool
}

func newMassMailPacer(store *db.Store) *massMailPacer {
	return &massMailPacer{store: store, pressure: hostMemoryPressure, known: map[int64]bool{}, woken: map[string]time.Time{}, held: map[string]bool{}}
}

// massMailTurn is what the pacer makes of one recipient's waiting mail.
type massMailTurn struct {
	// paced mail needs a slot; wait means that none is free yet.
	paced, wait bool
}

// turn looks at all of a recipient's waiting mail, not only at the batch that
// would go first: one urgent or ordinary message releases the rest. A working
// recipient has a turn already, so its mail is never slowed. A nil pacer slows
// nothing.
func (p *massMailPacer) turn(ctx context.Context, group []db.WakeOutboxObligation, status messageRecipientStatus, now time.Time) (massMailTurn, error) {
	if p == nil || status.state == org.StateWorking {
		return massMailTurn{}, nil
	}
	woken, again := p.woken[massMailRole(group)]
	if again && now.Before(woken.Add(massMailWokenFor)) {
		return massMailTurn{}, nil
	}
	// A seat that used a slot and still does not take its mail waits twice as
	// long for the next one, so every seat not started yet goes before it.
	slot := func(interval time.Duration) time.Time {
		if again {
			interval *= 2
		}
		return p.last.Add(interval)
	}
	oldest, err := time.Parse(time.RFC3339Nano, group[0].CreatedAt)
	if err != nil {
		return massMailTurn{}, fmt.Errorf("parse wake outbox created_at for row %d: %w", group[0].ID, err)
	}
	if !slices.ContainsFunc(group, func(row db.WakeOutboxObligation) bool { return !status.routine.fyiRow(row) }) {
		short := (status.hostBusy || p.pressure() > overdueFYIPressure) && now.Before(oldest.Add(status.routine.fyi+overdueFYIWait))
		return massMailTurn{paced: true, wait: short || now.Before(slot(massMailPressureInterval))}, nil
	}
	role := massMailRole(group)
	if status.hostBusy || p.held[role] {
		ordinary, err := p.ordinaryMail(ctx, group)
		if err != nil {
			return massMailTurn{}, err
		}
		if !ordinary {
			return massMailTurn{}, nil
		}
		p.held[role] = true
		if status.hostBusy && now.Before(oldest.Add(busyHostMaxWait)) {
			return massMailTurn{paced: true, wait: true}, nil
		}
	}
	mass, err := p.massMail(ctx, group, status)
	if err != nil || !mass && !p.held[role] {
		return massMailTurn{}, err
	}
	interval := massMailInterval
	if p.pressure() > massMailPressure {
		interval = massMailPressureInterval
	}
	return massMailTurn{paced: true, wait: now.Before(slot(interval))}, nil
}

// settle records what became of a wake. A paced wake uses its slot unless the
// runtime put it off without starting anything (a draft, a dialog): otherwise
// one seat that always puts its mail off would keep all others waiting.
// Starting a hibernated seat's agent is the expensive part, so that uses the
// slot although the mail itself follows later.
func (p *massMailPacer) settle(group []db.WakeOutboxObligation, turn massMailTurn, outcome db.WakeOutboxEntry, now time.Time) {
	role := massMailRole(group)
	if outcome.State != db.WakeOutboxStatePending {
		delete(p.woken, role)
		delete(p.held, role)
	} else if !turn.paced || !strings.Contains(outcome.LastError, cockpit.NotificationRecipientWaking) {
		return
	} else {
		p.woken[role] = now
	}
	if turn.paced {
		p.last = now
	}
}

func massMailRole(group []db.WakeOutboxObligation) string {
	return strings.ToLower(strings.TrimSpace(group[0].TargetRole))
}

// ordinaryMail reports whether nobody waits for any of group: all of it is
// plain mail that is not urgent and does not answer the recipient's own message.
func (p *massMailPacer) ordinaryMail(ctx context.Context, group []db.WakeOutboxObligation) (bool, error) {
	for _, row := range group {
		if !roleMail(row) {
			return false, nil
		}
	}
	for _, row := range group {
		answer, err := p.store.MessageAnswersRecipient(ctx, row.MessageID)
		if err != nil {
			return false, fmt.Errorf("read what message %d answers: %w", row.MessageID, err)
		}
		if answer {
			return false, nil
		}
	}
	return true, nil
}

// massMail reports whether group holds nothing but mass mail and --fyi mail.
// Urgent mail, directives and every other wake go out at once and take the rest
// along.
func (p *massMailPacer) massMail(ctx context.Context, group []db.WakeOutboxObligation, status messageRecipientStatus) (bool, error) {
	for _, row := range group {
		if !roleMail(row) {
			return false, nil
		}
	}
	for _, row := range group {
		if p.known[row.MessageID] || status.routine.fyiRow(row) {
			continue
		}
		recipients, err := p.store.CountMessageRecipients(ctx, row.MessageID)
		if err != nil {
			return false, fmt.Errorf("count recipients of message %d: %w", row.MessageID, err)
		}
		if recipients <= massMailRecipients {
			return false, nil
		}
		if len(p.known) >= massMailKnownLimit {
			clear(p.known)
		}
		p.known[row.MessageID] = true
	}
	return true, nil
}

// massMailPacedUntil is how long a mail that may go out from start on can wait
// for its slot on purpose: one slot a minute for every seat that got the same
// text. It is start itself for other mail, and for mail that waits longer than
// any fan-out takes, so an old backlog costs no queries.
func massMailPacedUntil(ctx context.Context, store *db.Store, row db.WakeOutboxObligation, start, now time.Time) (time.Time, error) {
	if !roleMail(row) || now.Sub(start) > massMailLongest {
		return start, nil
	}
	recipients, err := store.CountMessageRecipients(ctx, row.MessageID)
	if err != nil {
		return start, fmt.Errorf("count recipients of message %d: %w", row.MessageID, err)
	}
	if recipients <= massMailRecipients {
		return start, nil
	}
	return start.Add(time.Duration(recipients) * massMailPressureInterval), nil
}

// hostMemoryPressure is the "some avg60" value of /proc/pressure/memory, or 0
// where the kernel does not report it.
func hostMemoryPressure() float64 {
	raw, err := os.ReadFile("/proc/pressure/memory")
	if err != nil {
		return 0
	}
	return parseMemoryPressure(string(raw))
}

func parseMemoryPressure(raw string) float64 {
	var avg10, avg60 float64
	line, _, _ := strings.Cut(raw, "\n")
	if _, err := fmt.Sscanf(line, "some avg10=%f avg60=%f", &avg10, &avg60); err != nil {
		return 0
	}
	return avg60
}
