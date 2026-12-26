package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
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

func TestBusyHostHoldsOrdinaryMailToRestingSeats(t *testing.T) {
	setup := func(t *testing.T, working int) (deferralNoticeFixture, *replyWakeDrainLoop, []string) {
		f, loop, seats := massMailFixture(t, 6, 0)
		f.setMaxWorkingAgents(2)
		for index := range working {
			f.snapshot.States[seats[3+index]] = org.RoleLiveState{State: org.StateWorking}
		}
		return f, loop, seats
	}
	send := func(f deferralNoticeFixture, seats []string) time.Time {
		var last time.Time
		for _, seat := range seats {
			last = f.sendToAll([]string{seat}, "text for "+seat, false)
		}
		return last
	}
	t.Run("at the limit nothing waits", func(t *testing.T) {
		f, loop, seats := setup(t, 2)
		loop.tick(context.Background(), send(f, seats[:3]))
		requireWakes(t, f, "at once", 3)
	})
	t.Run("one after the other when it calms down", func(t *testing.T) {
		f, loop, seats := setup(t, 3)
		start := send(f, seats[:3])
		loop.tick(context.Background(), start)
		loop.tick(context.Background(), start.Add(20*time.Minute))
		requireWakes(t, f, "busy", 0)
		f.snapshot.States[seats[3]] = org.RoleLiveState{State: org.StateIdle}
		for index := range 3 {
			at := start.Add(20*time.Minute + time.Duration(index)*massMailInterval)
			loop.tick(context.Background(), at)
			loop.tick(context.Background(), at.Add(massMailInterval-time.Millisecond))
			requireWakes(t, f, "calm", index+1)
		}
		loop.tick(context.Background(), send(f, seats[:2]).Add(time.Hour))
		requireWakes(t, f, "later mail is ordinary again", 5)
	})
	t.Run("after 25 minutes at the latest", func(t *testing.T) {
		f, loop, seats := setup(t, 3)
		start := send(f, seats[:2])
		loop.tick(context.Background(), start.Add(busyHostMaxWait-time.Second))
		requireWakes(t, f, "before", 0)
		loop.tick(context.Background(), start.Add(busyHostMaxWait))
		requireWakes(t, f, "first", 1)
		loop.tick(context.Background(), start.Add(busyHostMaxWait+massMailInterval))
		requireWakes(t, f, "second", 2)
	})
	t.Run("urgent mail, answers and working seats", func(t *testing.T) {
		f, loop, seats := setup(t, 3)
		f.sendToAll(seats[:1], "urgent", true)
		question, err := f.store.CreateMessage(context.Background(), db.Message{Sender: seats[1], Recipient: "owner", Body: "may I?"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.CreateMessage(context.Background(), db.Message{Sender: "owner", Body: "yes", ReplyTo: question.ID}); err != nil {
			t.Fatal(err)
		}
		at := send(f, seats[2:4])
		before := f.woken(seats)
		loop.tick(context.Background(), at.Add(replyWakeCoalescingWindow))
		got := f.woken(seats)
		if len(before) != 0 || !got[seats[0]] || !got[seats[1]] || got[seats[2]] || !got[seats[3]] {
			t.Fatalf("woken = %v, want all but %s", got, seats[2])
		}
	})
}

// woken names the seats that got a prompt.
func (f deferralNoticeFixture) woken(seats []string) map[string]bool {
	got := map[string]bool{}
	for _, pane := range f.wake.panes {
		for index, seat := range seats {
			if pane == fmt.Sprintf("w2:p%d", index+1) {
				got[seat] = true
			}
		}
	}
	return got
}

func (f deferralNoticeFixture) setMaxWorkingAgents(limit int) {
	f.t.Helper()
	path := config.PathsForHome(f.home).ConfigFile
	content, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, append(fmt.Appendf(nil, "[org]\nmax_working_agents = %d\n", limit), content...), 0o600); err != nil {
		f.t.Fatal(err)
	}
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

// Seats that never finish waking use one slot each; after that the seats that
// were not started yet always go first, or ten such seats would take every
// slot of a host short of memory.
func TestSeatsThatNeverWakeDoNotTakeEverySlot(t *testing.T) {
	f, loop, seats := massMailFixture(t, 14, 90)
	start := f.sendToAll(seats, "one text", false)
	stuck := map[string]bool{}
	for index := range 11 {
		stuck[fmt.Sprintf("w2:p%d", index+1)] = true
	}
	tries := map[string]int{}
	f.wake.onPrompt = func() error {
		if !stuck[f.wake.pane] {
			return nil
		}
		tries[f.wake.pane]++
		return &cockpit.NotificationDeferred{Reason: cockpit.NotificationRecipientWaking}
	}
	// The healthy seats are blocked on the first pass, so they count as tried
	// like the stuck ones and sort behind them.
	for _, seat := range seats[11:] {
		f.snapshot.States[seat] = org.RoleLiveState{State: org.StateBlocked}
	}
	for minute := range 15 {
		loop.tick(context.Background(), start.Add(time.Duration(minute)*massMailPressureInterval))
		for _, seat := range seats[11:] {
			f.snapshot.States[seat] = org.RoleLiveState{State: org.StateIdle}
		}
	}
	if got := f.reached(); got != 3 {
		t.Fatalf("%d healthy seats have the mail, want 3", got)
	}
	// A stuck seat is still tried again once nobody else waits.
	before := tries["w2:p11"]
	for minute := 15; minute < 60; minute++ {
		loop.tick(context.Background(), start.Add(time.Duration(minute)*massMailPressureInterval))
	}
	if tries["w2:p11"] <= before {
		t.Fatalf("the last stuck seat was not tried again: %v", tries)
	}
}

func TestStaleReportLeavesPacedMassMailOut(t *testing.T) {
	const threshold = 30 * time.Minute
	total := func(f deferralNoticeFixture, at time.Time) int {
		t.Helper()
		report, err := loadStaleNotificationReport(context.Background(), f.store, threshold, fyiWait, at)
		if err != nil {
			t.Fatal(err)
		}
		return report.Total
	}
	f, _, seats := massMailFixture(t, 9, 90)
	at := f.sendToAll(seats, "one text", false)
	// One seat was tried while it was blocked, and waits for its slot since.
	pending, err := f.store.ListWakeOutboxObligations(context.Background(), at)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.DeferMessageNotifications(context.Background(), []int64{pending.Pending[0].ID}, "state blocked"); err != nil {
		t.Fatal(err)
	}
	for wait, want := range map[time.Duration]int{8 * time.Minute: 0, 10 * time.Minute: 9} {
		if got := total(f, at.Add(wait+threshold)); got != want {
			t.Fatalf("after %s: %d stale notifications, want %d", wait, got, want)
		}
	}

	fyi, _, seats := massMailFixture(t, 9, 90)
	for _, seat := range seats {
		_, at = fyi.sendViaCLI("owner", seat, "one report", "--fyi")
	}
	for wait, want := range map[time.Duration]int{8 * time.Minute: 0, 10 * time.Minute: 9} {
		if got := total(fyi, at.Add(fyiWait+overdueFYIWait+wait+threshold)); got != want {
			t.Fatalf("--fyi after %s: %d stale notifications, want %d", wait, got, want)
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
