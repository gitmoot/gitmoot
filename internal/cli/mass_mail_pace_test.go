package cli

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// massMailFixture has count resting seats besides the worker, and a drain loop
// whose host reports the given memory pressure.
func massMailFixture(t *testing.T, count int, pressure float64) (deferralNoticeFixture, *replyWakeDrainLoop, []string) {
	t.Helper()
	var extra []replyWakeTestRole
	var seats []string
	for index := range count {
		seat := fmt.Sprintf("seat%02d", index)
		seats = append(seats, seat)
		extra = append(extra, replyWakeTestRole{seat, "agent:" + seat})
	}
	f := newDeferralNoticeFixtureWith(t, "agent:worker", extra, "")
	f.bindWorker()
	for index, seat := range seats {
		pane := fmt.Sprintf("w2:p%d", index+1)
		f.snapshot.States[seat] = org.RoleLiveState{State: org.StateIdle}
		f.snapshot.PaneBindings[seat] = org.PaneBinding{PaneID: pane}
		f.snapshot.Sessions[seat] = org.SessionActivity{PaneID: pane, Agent: "omp"}
		f.wake.labelToPane["agent:"+seat] = pane
	}
	loop := newReplyWakeDrainLoop(f.store, defaultJobWorker(f.store, io.Discard, f.home), nil, io.Discard)
	loop.worker.massMail.pressure = func() float64 { return pressure }
	return f, loop, seats
}

func (f deferralNoticeFixture) sendToAll(seats []string, body string, urgent bool) time.Time {
	f.t.Helper()
	var last time.Time
	for _, seat := range seats {
		message, err := f.store.CreateMessage(context.Background(), db.Message{Sender: "owner", Recipient: seat, Body: body, Urgent: urgent})
		if err != nil {
			f.t.Fatal(err)
		}
		last = f.wakeRow(message).createdAt
	}
	return last
}

func requireWakes(t *testing.T, f deferralNoticeFixture, when string, want int) {
	t.Helper()
	if got := len(f.wake.prompts); got != want {
		t.Fatalf("%s: %d seats were woken, want %d", when, got, want)
	}
}

func TestMassMailStartsRestingSeatsOneAfterTheOther(t *testing.T) {
	for _, test := range []struct {
		name     string
		pressure float64
		interval time.Duration
	}{
		{"normal", 20, 15 * time.Second},
		{"short of memory", 20.01, time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, loop, seats := massMailFixture(t, 9, test.pressure)
			start := f.sendToAll(seats, "one text", false)
			for index := range seats {
				at := start.Add(time.Duration(index) * test.interval)
				loop.tick(context.Background(), at)
				requireWakes(t, f, "when due", index+1)
				loop.tick(context.Background(), at.Add(test.interval-time.Millisecond))
				requireWakes(t, f, "before the next is due", index+1)
			}
			loop.tick(context.Background(), start.Add(24*time.Hour))
			requireWakes(t, f, "a day later", len(seats))
		})
	}
}

func TestOnlyMassMailToRestingSeatsIsPaced(t *testing.T) {
	t.Run("eight recipients", func(t *testing.T) {
		f, loop, seats := massMailFixture(t, 8, 90)
		loop.tick(context.Background(), f.sendToAll(seats, "one text", false))
		requireWakes(t, f, "at once", 8)
	})
	t.Run("urgent", func(t *testing.T) {
		f, loop, seats := massMailFixture(t, 9, 90)
		loop.tick(context.Background(), f.sendToAll(seats, "one text", true))
		requireWakes(t, f, "at once", 9)
	})
	t.Run("different texts", func(t *testing.T) {
		f, loop, seats := massMailFixture(t, 9, 90)
		var last time.Time
		for _, seat := range seats {
			last = f.sendToAll([]string{seat}, "text for "+seat, false)
		}
		loop.tick(context.Background(), last)
		requireWakes(t, f, "at once", 9)
	})
	t.Run("working seats", func(t *testing.T) {
		f, loop, seats := massMailFixture(t, 9, 90)
		// The first seat rests: starting its turn must not slow the others.
		for _, seat := range seats[1:] {
			f.snapshot.States[seat] = org.RoleLiveState{State: org.StateWorking}
		}
		start := f.sendToAll(seats, "one text", false)
		loop.tick(context.Background(), start.Add(replyWakeCoalescingWindow))
		requireWakes(t, f, "after the working seat's own window", 9)
	})
	t.Run("another mail takes mass mail along", func(t *testing.T) {
		f, loop, seats := massMailFixture(t, 9, 90)
		start := f.sendToAll(seats, "one text", false)
		loop.tick(context.Background(), start)
		requireWakes(t, f, "first pass", 1)
		later := f.sendToAll(seats[8:], "only for you", false)
		loop.tick(context.Background(), later)
		requireWakes(t, f, "ordinary mail to a waiting seat", 2)
	})
}

// Ten rows fill the first notification; what stands behind them still counts.
func TestMailBehindPacedMailReleasesAllOfIt(t *testing.T) {
	for _, flags := range [][]string{{"--urgent"}, nil} {
		for _, kind := range []string{"fyi", "mass"} {
			t.Run(fmt.Sprint(kind, flags), func(t *testing.T) {
				f, loop, seats := massMailFixture(t, 9, 90)
				loop.worker.massMail.last = time.Now().Add(time.Hour)
				var at time.Time
				for index := range replyWakeMaxCoalescedItems {
					if kind == "fyi" {
						f.sendViaCLI("owner", seats[0], fmt.Sprintf("report %d", index), "--fyi")
					} else {
						f.sendToAll(seats, fmt.Sprintf("text %d", index), false)
					}
				}
				_, at = f.sendViaCLI("owner", seats[0], "please look now", flags...)
				loop.tick(context.Background(), at)
				requireWakes(t, f, "both batches at once", 2)
			})
		}
	}
}

func TestSeatThatPutsItsMailOffDoesNotKeepOthersWaiting(t *testing.T) {
	t.Run("draft", func(t *testing.T) {
		f, loop, seats := massMailFixture(t, 9, 0)
		start := f.sendToAll(seats, "one text", false)
		f.wake.onPrompt = func() error {
			if f.wake.pane == "w2:p1" {
				return &cockpit.NotificationDeferred{Reason: "draft"}
			}
			return nil
		}
		for step := range 8 {
			loop.tick(context.Background(), start.Add(time.Duration(step)*massMailInterval))
			if got := f.reached(); got != step+1 {
				t.Fatalf("step %d: %d seats have the mail, want %d", step, got, step+1)
			}
		}
	})
	t.Run("hibernated", func(t *testing.T) {
		f, loop, seats := massMailFixture(t, 9, 0)
		start := f.sendToAll(seats, "one text", false)
		started := map[string]bool{}
		f.wake.onPrompt = func() error {
			if started[f.wake.pane] {
				return nil
			}
			started[f.wake.pane] = true
			return &cockpit.NotificationDeferred{Reason: cockpit.NotificationRecipientWaking}
		}
		for step := range 9 {
			at := start.Add(time.Duration(step) * massMailInterval)
			loop.tick(context.Background(), at)
			if len(started) != step+1 {
				t.Fatalf("step %d: %d agents were started, want %d", step, len(started), step+1)
			}
			loop.tick(context.Background(), at.Add(5*time.Second))
			if got := f.reached(); got != step+1 || len(started) != step+1 {
				t.Fatalf("step %d: %d seats have the mail and %d agents were started, want %d", step, got, len(started), step+1)
			}
		}
	})
}

// reached counts the seats whose mail is out of the outbox.
func (f deferralNoticeFixture) reached() int {
	f.t.Helper()
	rows, err := f.store.ListWakeOutbox(context.Background(), db.WakeOutboxStateDelivered)
	if err != nil {
		f.t.Fatal(err)
	}
	return len(rows)
}

func TestStaleReportLeavesPacedMassMailOut(t *testing.T) {
	f, _, seats := massMailFixture(t, 9, 90)
	at := f.sendToAll(seats, "one text", false)
	const threshold = 30 * time.Minute
	for wait, want := range map[time.Duration]int{8*time.Minute + threshold: 0, 10*time.Minute + threshold: 9} {
		report, err := loadStaleNotificationReport(context.Background(), f.store, threshold, fyiWait, at.Add(wait))
		if err != nil {
			t.Fatal(err)
		}
		if report.Total != want {
			t.Fatalf("after %s: %d stale notifications, want %d", wait, report.Total, want)
		}
	}
}

func TestOverdueFYIMailStartsOneSeatAMinuteAndNeedsFreeMemory(t *testing.T) {
	f, loop, seats := massMailFixture(t, 3, 0)
	var start time.Time
	for _, seat := range seats {
		_, start = f.sendViaCLI("owner", seat, "report for "+seat, "--fyi")
	}
	due := start.Add(fyiWait)
	loop.tick(context.Background(), due)
	requireWakes(t, f, "at the limit", 1)
	loop.tick(context.Background(), due.Add(time.Minute-time.Millisecond))
	requireWakes(t, f, "within the minute", 1)
	loop.worker.massMail.pressure = func() float64 { return 10.01 }
	loop.tick(context.Background(), due.Add(time.Hour))
	requireWakes(t, f, "short of memory", 1)
	loop.worker.massMail.pressure = func() float64 { return 10 }
	loop.tick(context.Background(), due.Add(time.Hour))
	requireWakes(t, f, "memory to spare", 2)
	loop.worker.massMail.pressure = func() float64 { return 90 }
	loop.tick(context.Background(), due.Add(overdueFYIWait-time.Minute))
	requireWakes(t, f, "before the last limit", 2)
	loop.tick(context.Background(), due.Add(overdueFYIWait))
	requireWakes(t, f, "at the last limit", 3)
}

func TestParseMemoryPressure(t *testing.T) {
	for raw, want := range map[string]float64{
		"some avg10=55.76 avg60=55.11 avg300=35.45 total=48706458205\nfull avg10=25.42 avg60=24.26 avg300=14.06 total=1\n": 55.11,
		"some avg10=0.00 avg60=0.00 avg300=0.00 total=0":                                                                   0,
		"":        0,
		"garbage": 0,
	} {
		if got := parseMemoryPressure(raw); got != want {
			t.Fatalf("parseMemoryPressure(%q) = %v, want %v", raw, got, want)
		}
	}
}
