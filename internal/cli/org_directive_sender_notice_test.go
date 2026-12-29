package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/org"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func directiveSystemMail(t *testing.T, store *db.Store, role string) []db.Message {
	t.Helper()
	all, err := store.ListMessages(context.Background(), role, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var mail []db.Message
	for _, message := range all {
		if message.Sender == db.MessageSystemSender {
			mail = append(mail, message)
		}
	}
	return mail
}

func sweepDirectives(t *testing.T, store *db.Store, sink events.Sink, cfg config.OrgConfig, now time.Time) {
	t.Helper()
	if err := evaluateOrgDirectiveTTLs(context.Background(), store, sink, cfg, io.Discard, now, directiveTTLDependencies{}); err != nil {
		t.Fatal(err)
	}
}

// #3447: the sender hears at the first overdue completion, once, and the
// target's reminders and the escalation to the sender's parent stay as they are.
func TestDirectiveSenderToldOnceAtFirstOverdueCompletion(t *testing.T) {
	home := t.TempDir()
	cfg := writeDirectiveTTLConfig(t, home, "supervisor", 10*time.Minute, time.Hour, 3)
	store := openDirectiveTTLStore(t, home)
	directive := seedDirectiveTTLNote(t, store, "carry this to completion", 0, false)
	acknowledgeDirectiveTTLNote(t, store, directive)
	start := time.Now().UTC()
	sink := &recordingSink{}
	sweepDirectives(t, store, sink, cfg, start.Add(59*time.Minute))
	if mail := directiveSystemMail(t, store, "sender"); len(mail) != 0 {
		t.Fatalf("sender told before the completion time: %+v", mail)
	}

	sweepDirectives(t, store, sink, cfg, start.Add(61*time.Minute))
	mail := directiveSystemMail(t, store, "sender")
	if len(mail) != 1 {
		t.Fatalf("sender notices at the first overdue completion = %d, want 1", len(mail))
	}
	for _, want := range []string{
		fmt.Sprintf("Your directive %d to worker is overdue", directive.ID),
		"receipt only shows that it arrived",
		"does not show that nothing was done",
		fmt.Sprintf("gitmoot message show %d", directive.ID),
		"blocker",
		fmt.Sprintf("gitmoot message directive cancel %d --role sender", directive.ID),
	} {
		if !strings.Contains(mail[0].Body, want) {
			t.Fatalf("sender notice misses %q:\n%s", want, mail[0].Body)
		}
	}
	if strings.Contains(mail[0].Body, "working right now") {
		t.Fatalf("notice claims an idle target works: %s", mail[0].Body)
	}
	if got := sink.byType(events.EventJobNeedsAttention); len(got) != 0 {
		t.Fatalf("escalated at the first overdue completion: %+v", got)
	}

	// Later ticks, also after a daemon restart, run the ladder to its end.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openDirectiveTTLStore(t, home)
	defer store.Close()
	for hours := 1; hours <= 6; hours++ {
		sweepDirectives(t, store, sink, cfg, start.Add(time.Duration(hours)*62*time.Minute))
	}
	if got := len(directiveSystemMail(t, store, "sender")); got != 1 {
		t.Fatalf("sender notices after the whole ladder = %d, want 1", got)
	}
	reminders := 0
	for _, wake := range sink.byType(events.EventOrgDirective) {
		if wake.Cause == directiveCompletionOverdueCause && wake.WakeTargetRole == "worker" {
			reminders++
		}
	}
	escalations := sink.byType(events.EventJobNeedsAttention)
	if reminders != 3 || len(escalations) != 1 || escalations[0].WakeTargetRole != "supervisor" {
		t.Fatalf("target reminders=%d escalations=%+v, want 3 and one to supervisor", reminders, escalations)
	}
	if item := readDirectiveTTLObligation(t, store, directive.ID); item.ExhaustedAt == "" {
		t.Fatal("directive not exhausted, or no longer open")
	}
}

// A working target is not interrupted and spends no reminder, but its sender
// still hears before the sender's parent does.
func TestDirectiveSenderToldWhileTargetWorks(t *testing.T) {
	home := t.TempDir()
	cfg := writeDirectiveTTLConfig(t, home, "supervisor", 10*time.Minute, time.Hour, 3)
	store := openDirectiveTTLStore(t, home)
	defer store.Close()
	directive := seedDirectiveTTLNote(t, store, "a long build", 0, false)
	acknowledgeDirectiveTTLNote(t, store, directive)
	start := time.Now().UTC()
	sink := &recordingSink{}
	tick := func(after time.Duration) {
		now := start.Add(after)
		if err := store.UpsertRoleLivePresence(context.Background(), "worker", string(org.StateWorking), now); err != nil {
			t.Fatal(err)
		}
		sweepDirectives(t, store, sink, cfg, now)
	}
	tick(61 * time.Minute)
	tick(62 * time.Minute)
	mail := directiveSystemMail(t, store, "sender")
	if len(mail) != 1 || !strings.Contains(mail[0].Body, "worker is working right now") {
		t.Fatalf("sender notices for a working target = %+v, want one that says so", mail)
	}
	if len(sink.events) != 0 || readDirectiveTTLObligation(t, store, directive.ID).DoneNudgeCount != 0 {
		t.Fatalf("working target reminded or escalated: %+v", sink.events)
	}
	tick(4*time.Hour + time.Minute)
	if got := sink.byType(events.EventJobNeedsAttention); len(got) != 1 || got[0].WakeTargetRole != "supervisor" {
		t.Fatalf("bounded escalation = %+v, want one to supervisor", got)
	}
	if got := len(directiveSystemMail(t, store, "sender")); got != 1 {
		t.Fatalf("sender notices after the escalation = %d, want 1", got)
	}
}

func TestDirectiveSenderNotToldForHeldOrEndedDirective(t *testing.T) {
	ctx := context.Background()
	overdue := func(t *testing.T) (*db.Store, config.OrgConfig, db.WorkflowNote, time.Time) {
		home := t.TempDir()
		cfg := writeDirectiveTTLConfig(t, home, "supervisor", 10*time.Minute, time.Hour, 3)
		store := openDirectiveTTLStore(t, home)
		t.Cleanup(func() { store.Close() })
		directive := seedDirectiveTTLNote(t, store, "first", 0, false)
		acknowledgeDirectiveTTLNote(t, store, directive)
		return store, cfg, directive, time.Now().UTC().Add(2 * time.Hour)
	}
	end := func(t *testing.T, store *db.Store, directive db.WorkflowNote, body string) {
		t.Helper()
		if _, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{WorkflowID: directive.WorkflowID, Author: "worker", Body: body}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("no receipt yet", func(t *testing.T) {
		home := t.TempDir()
		cfg := writeDirectiveTTLConfig(t, home, "supervisor", 10*time.Minute, time.Hour, 3)
		store := openDirectiveTTLStore(t, home)
		defer store.Close()
		seedDirectiveTTLNote(t, store, "never received", 0, false)
		sink := &recordingSink{}
		sweepDirectives(t, store, sink, cfg, time.Now().UTC().Add(2*time.Hour))
		if mail := directiveSystemMail(t, store, "sender"); len(mail) != 0 || len(sink.events) != 1 {
			t.Fatalf("mail=%+v events=%+v, want only the receipt reminder to the target", mail, sink.events)
		}
	})

	t.Run("queued behind an older directive", func(t *testing.T) {
		store, cfg, first, now := overdue(t)
		second := seedDirectiveTTLNote(t, store, "second", 0, false)
		acknowledgeDirectiveTTLNote(t, store, second)
		sweepDirectives(t, store, &recordingSink{}, cfg, now)
		mail := directiveSystemMail(t, store, "sender")
		if len(mail) != 1 || !strings.Contains(mail[0].Body, fmt.Sprintf("directive %d to", first.ID)) {
			t.Fatalf("notices = %+v, want only directive %d", mail, first.ID)
		}
		// The queue moves on: now the second one is what the target owes.
		end(t, store, first, workflow.FormatOrgDirectiveDoneNote(first.ID, "worker"))
		sweepDirectives(t, store, &recordingSink{}, cfg, now.Add(time.Minute))
		if got := len(directiveSystemMail(t, store, "sender")); got != 2 {
			t.Fatalf("notices after the queue moved = %d, want 2", got)
		}
	})

	// The sweep listed the directive, then it ended: the claim must see that.
	for name, change := range map[string]func(*testing.T, *db.Store, db.WorkflowNote, time.Time){
		"done after listing": func(t *testing.T, store *db.Store, d db.WorkflowNote, _ time.Time) {
			end(t, store, d, workflow.FormatOrgDirectiveDoneNote(d.ID, "worker"))
		},
		"cancelled after listing": func(t *testing.T, store *db.Store, d db.WorkflowNote, _ time.Time) {
			end(t, store, d, workflow.FormatOrgDirectiveCancelNote(d.ID, "sender"))
		},
		"parked after listing": func(t *testing.T, store *db.Store, d db.WorkflowNote, now time.Time) {
			if parked, err := store.ParkMalformedOrgDirective(ctx, d.ID, now); err != nil || !parked {
				t.Fatalf("park = %v, %v", parked, err)
			}
		},
		"exhausted after listing": func(t *testing.T, store *db.Store, d db.WorkflowNote, now time.Time) {
			if stamped, err := store.MarkOrgDirectiveExhausted(ctx, d.ID, now); err != nil || !stamped {
				t.Fatalf("exhaust = %v, %v", stamped, err)
			}
		},
		"another sweep was first": func(t *testing.T, store *db.Store, d db.WorkflowNote, now time.Time) {
			if sent, err := store.SendOrgDirectiveOverdueNotice(ctx, d.ID, "supervisor", "x", now); err != nil || !sent {
				t.Fatalf("send = %v, %v", sent, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, cfg, directive, now := overdue(t)
			listed := []db.OrgDirectiveObligation{readDirectiveTTLObligation(t, store, directive.ID)}
			change(t, store, directive, now)
			deps := directiveTTLDependencies{list: func(context.Context, *db.Store, int) ([]db.OrgDirectiveObligation, error) { return listed, nil }}
			if err := evaluateOrgDirectiveTTLs(ctx, store, &recordingSink{}, cfg, io.Discard, now, deps); err != nil {
				t.Fatal(err)
			}
			if mail := directiveSystemMail(t, store, "sender"); len(mail) != 0 {
				t.Fatalf("sender told about a directive that ended: %+v", mail)
			}
		})
	}
}
