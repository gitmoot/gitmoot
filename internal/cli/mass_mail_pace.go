package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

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
	// is counted once.
	known map[int64]bool
}

func newMassMailPacer(store *db.Store) *massMailPacer {
	return &massMailPacer{store: store, pressure: hostMemoryPressure, known: map[int64]bool{}}
}

// wait reports whether batch must wait for its turn. A working recipient has a
// turn already, so its mail is never slowed. A nil pacer slows nothing.
func (p *massMailPacer) wait(ctx context.Context, batch []db.WakeOutboxObligation, status messageRecipientStatus, now time.Time) (bool, error) {
	if p == nil || status.state == org.StateWorking {
		return false, nil
	}
	if !slices.ContainsFunc(batch, func(row db.WakeOutboxObligation) bool { return !status.routine.fyiRow(row) }) {
		oldest, err := time.Parse(time.RFC3339Nano, batch[0].CreatedAt)
		if err != nil {
			return false, fmt.Errorf("parse wake outbox created_at for row %d: %w", batch[0].ID, err)
		}
		if p.pressure() > overdueFYIPressure && now.Before(oldest.Add(status.routine.fyi+overdueFYIWait)) {
			return true, nil
		}
		return now.Before(p.last.Add(massMailPressureInterval)), nil
	}
	mass, err := p.massMail(ctx, batch, status)
	if err != nil || !mass {
		return false, err
	}
	interval := massMailInterval
	if p.pressure() > massMailPressure {
		interval = massMailPressureInterval
	}
	return now.Before(p.last.Add(interval)), nil
}

// started records that batch was handed over; when it was paced mail to a
// resting seat, the next one waits.
func (p *massMailPacer) started(batch []db.WakeOutboxObligation, status messageRecipientStatus, now time.Time) {
	if p == nil {
		return
	}
	paced := true
	for _, row := range batch {
		paced = paced && (p.known[row.MessageID] || status.routine.fyiRow(row))
		delete(p.known, row.MessageID)
	}
	if paced && status.state != org.StateWorking {
		p.last = now
	}
}

// massMail reports whether batch holds nothing but mass mail and --fyi mail.
// Urgent mail, directives and every other wake go out at once and take the rest
// along.
func (p *massMailPacer) massMail(ctx context.Context, batch []db.WakeOutboxObligation, status messageRecipientStatus) (bool, error) {
	for _, row := range batch {
		if !roleMail(row) {
			return false, nil
		}
	}
	for _, row := range batch {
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
		p.known[row.MessageID] = true
	}
	return true, nil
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
