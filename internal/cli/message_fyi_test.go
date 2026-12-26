package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

const fyiWait = config.DefaultFYIMaxWait

func (f deferralNoticeFixture) setWorker(state org.LifecycleState) {
	f.snapshot.States["worker"] = org.RoleLiveState{State: state}
}

// requireDelivered checks that every message reached its recipient, and that
// the wakes named each of them exactly once.
func (f deferralNoticeFixture) requireDelivered(messages ...db.Message) {
	f.t.Helper()
	for _, message := range messages {
		if got := f.messageStatus(message); got != "submitted" {
			f.t.Fatalf("message %d status = %q, want submitted", message.ID, got)
		}
		named := 0
		for _, prompt := range f.wake.prompts {
			if strings.Contains(prompt, fmt.Sprintf("message show %d:", message.ID)) {
				named++
			}
		}
		if named != 1 {
			f.t.Fatalf("message %d is in %d wakes, want 1: %q", message.ID, named, f.wake.prompts)
		}
	}
}

func (f deferralNoticeFixture) messageStatus(message db.Message) string {
	f.t.Helper()
	stored, err := f.store.GetMessage(context.Background(), message.ID, message.Recipient)
	if err != nil {
		f.t.Fatal(err)
	}
	return stored.Status
}

func (f deferralNoticeFixture) requireNoWake(when string) {
	f.t.Helper()
	if len(f.wake.prompts) != 0 {
		f.t.Fatalf("%s: wakes = %q, want none", when, f.wake.prompts)
	}
}

// --fyi mail starts no turn: an idle recipient gets all of it as one notice at
// the limit, and its sender is not told that it was undelivered. That holds for
// mail from the recipient's parent too.
func TestFYIMailWaitsForTheLimitThenArrivesAsOneNotice(t *testing.T) {
	for _, sender := range []string{"seat", "owner"} {
		t.Run("from "+sender, func(t *testing.T) {
			f := newDeferralNoticeFixtureWith(t, "agent:worker", nil, "[org.roles.\"seat\"]\nscope=[\"*\"]\nparent=\"owner\"\n")
			f.bindWorker()
			var sent []db.Message
			var first time.Time
			for index := range 3 {
				message, at := f.sendViaCLI(sender, "worker", fmt.Sprintf("report %d is done", index), "--fyi")
				if index == 0 {
					first = at
				}
				sent = append(sent, message)
			}
			for _, wait := range []time.Duration{0, 4 * time.Minute, fyiWait - time.Minute} {
				f.tick(first.Add(wait))
			}
			f.requireNoWake("before the limit")
			if notices := f.notices(); len(notices) != 0 {
				t.Fatalf("notices to the sender = %+v, want none", notices)
			}
			f.tick(first.Add(fyiWait + time.Second))
			requireOneWakeCarrying(t, f, sent)
			f.requireDelivered(sent...)
			f.tick(first.Add(fyiWait + time.Hour))
			if len(f.wake.prompts) != 1 {
				t.Fatalf("delivered again: %q", f.wake.prompts)
			}
		})
	}
}

// Without the flag nothing changes: an idle seat is woken at once, and the
// waiting --fyi mail comes along in the same notice.
func TestOrdinaryMailWakesAtOnceAndCarriesWaitingFYIMail(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	f.bindWorker()
	fyi, at := f.sendViaCLI("owner", "worker", "the deploy is done", "--fyi")
	f.tick(at.Add(time.Minute))
	f.requireNoWake("with only --fyi mail")
	plain, _ := f.sendViaCLI("owner", "worker", "rebase onto main")
	f.tick(at.Add(time.Minute + time.Second))
	requireOneWakeCarrying(t, f, []db.Message{fyi, plain})
	f.requireDelivered(fyi, plain)
}

// A wake for another reason brings waiting --fyi mail along, also when the
// idle recipient has more of it than one notice holds.
func TestAnotherWakeBringsWaitingFYIMailAlong(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	f.bindWorker()
	var sent []db.Message
	var at time.Time
	for index := range replyWakeMaxCoalescedItems + 2 {
		var message db.Message
		message, at = f.sendViaCLI("owner", "worker", fmt.Sprintf("report %d is done", index), "--fyi")
		sent = append(sent, message)
	}
	f.tick(at.Add(time.Minute))
	f.requireNoWake("a full notice of --fyi mail")

	var out, diag bytes.Buffer
	if code := Run([]string{"message", "directive", "send", "--to", "worker", "--role", "owner", "--home", f.home, "review the queue"}, &out, &diag); code != 0 {
		t.Fatalf("directive: %d %s", code, diag.String())
	}
	now := time.Now().Add(time.Minute)
	f.tick(now)
	f.requireDelivered(sent...)
	if len(f.wake.prompts) != 3 {
		t.Fatalf("wakes = %d %q, want the directive and two notices", len(f.wake.prompts), f.wake.prompts)
	}
	f.tick(now.Add(time.Hour))
	if len(f.wake.prompts) != 3 {
		t.Fatalf("delivered again: %q", f.wake.prompts)
	}
}

// A working recipient gets --fyi mail inside the turn it is taking, batched
// like ordinary mail.
func TestFYIMailReachesAWorkingRecipientInItsTurn(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	f.bindWorker()
	message, at := f.sendViaCLI("owner", "worker", "the deploy is done", "--fyi")
	f.tick(at.Add(time.Minute))
	f.setWorker(org.StateWorking)
	f.tick(at.Add(replyWakeCoalescingWindow - time.Second))
	f.requireNoWake("inside the batching window")
	f.tick(at.Add(replyWakeCoalescingWindow + time.Second))
	f.requireDelivered(message)
}

// Neither a daemon restart nor a recipient that is away in between loses or
// repeats a waiting message, and the sender hears nothing about the wait.
func TestFYIMailSurvivesRestarts(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	f.bindWorker()
	message, at := f.sendViaCLI("owner", "worker", "the deploy is done", "--fyi")
	f.tick(at.Add(time.Minute))

	// The recipient's pane is gone at the limit.
	binding, session := f.snapshot.PaneBindings["worker"], f.snapshot.Sessions["worker"]
	delete(f.snapshot.PaneBindings, "worker")
	delete(f.snapshot.Sessions, "worker")
	f.setWorker(org.StateUnknown)
	f.tick(at.Add(time.Hour))
	f.tick(at.Add(fyiWait + 10*time.Minute))
	f.requireNoWake("while the recipient is away")
	if got := f.messageStatus(message); got != "queued" {
		t.Fatalf("status while away = %q, want queued", got)
	}
	if notices := f.notices(); len(notices) != 0 {
		t.Fatalf("notices to the sender = %+v, want none", notices)
	}

	// The daemon restarts, then the recipient is back.
	f.snapshot.PaneBindings["worker"], f.snapshot.Sessions["worker"] = binding, session
	f.setWorker(org.StateIdle)
	store, err := db.Open(f.store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sink := &eventRuleSink{store: store, wake: f.wake, home: f.home}
	worker := defaultJobWorker(store, io.Discard, f.home)
	installReplyWakeProductionSink(t, worker, sink)
	for _, wait := range []time.Duration{11 * time.Minute, 12 * time.Minute, time.Hour} {
		runReplyWakeOutboxDrainOnce(context.Background(), store, worker, io.Discard, at.Add(fyiWait+wait), nil)
	}
	f.requireDelivered(message)
}

// A reply to --fyi mail is ordinary mail; so is --fyi mail while the setting
// is off, and --fyi mail to the owner.
func TestMailThatIsNotFYIStaysOrdinary(t *testing.T) {
	t.Run("reply", func(t *testing.T) {
		f := newDeferralNoticeFixture(t, "agent:worker")
		fyi, _ := f.sendViaCLI("owner", "worker", "the deploy is done", "--fyi")
		var out, diag bytes.Buffer
		if code := Run([]string{"message", "reply", fmt.Sprint(fyi.ID), "thanks", "--role", "worker", "--home", f.home}, &out, &diag); code != 0 {
			t.Fatalf("reply: %d %s", code, diag.String())
		}
		if strings.Contains(out.String(), "no answer needed") {
			t.Fatalf("reply = %q, want ordinary mail", out.String())
		}
	})
	t.Run("switched off", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker", nil, "[org]\nfyi_max_wait = \"0s\"\n")
		f.bindWorker()
		message, at := f.sendViaCLI("owner", "worker", "the deploy is done", "--fyi")
		f.tick(at.Add(time.Second))
		f.requireDelivered(message)
	})
	t.Run("to the owner", func(t *testing.T) {
		f := newDeferralNoticeFixture(t, "agent:worker")
		message, _ := f.sendViaCLI("worker", "owner", "the deploy is done", "--fyi")
		stored, err := f.store.GetMessage(context.Background(), message.ID, message.Recipient)
		if err != nil || stored.FYI {
			t.Fatalf("stored = %+v, %v, want ordinary mail", stored, err)
		}
	})
}

// The sender sees that the message waits on purpose, gets a hint when the text
// seems to want an answer, and cannot combine --fyi with --urgent.
func TestFYIFlagOutputHintAndRefusal(t *testing.T) {
	home := messageTestHome(t)
	send := func(text string, flags ...string) (int, string, string) {
		var out, diag bytes.Buffer
		args := append([]string{"message", "send", "deimos", text, "--home", home, "--role", "gm-omp-nag"}, flags...)
		code := Run(args, &out, &diag)
		return code, out.String(), diag.String()
	}
	code, out, diag := send("The deploy is done, see https://example.com/?a=1.", "--fyi")
	if code != 0 || !strings.Contains(out, "notification=waits, no answer needed") || diag != "" {
		t.Fatalf("plain --fyi: %d %q %q", code, out, diag)
	}
	for _, text := range []string{"Is it done?", "I am blocked here", "Urgent thing", "Please look"} {
		code, out, diag = send(text, "--fyi")
		if code != 0 || !strings.Contains(out, "saved message") || !strings.Contains(diag, "hint:") {
			t.Fatalf("%q: %d %q %q, want it sent with a hint", text, code, out, diag)
		}
	}
	if code, out, diag = send("Is it done?"); code != 0 || strings.Contains(diag, "hint:") || !strings.Contains(out, "notification=queued") {
		t.Fatalf("without the flag: %d %q %q", code, out, diag)
	}
	if code, out, diag = send("Now", "--fyi", "--urgent"); code == 0 || out != "" || !strings.Contains(diag, "use one of them") {
		t.Fatalf("--fyi --urgent: %d %q %q, want a refusal", code, out, diag)
	}
	client, base := hubWorkClient(t, home, "gm-omp-nag")
	if status, body := hubCall(t, client, http.MethodPost, base+"/v1/messages", "", `{"to":"deimos","body":"Now","urgent":true,"fyi":true}`); status < 400 || !strings.Contains(body, "use one of them") {
		t.Fatalf("hub with both: %d %s, want a refusal", status, body)
	}
	if status, body := hubCall(t, client, http.MethodPost, base+"/v1/messages", "", `{"to":"deimos","body":"Done","fyi":true}`); status >= 300 || !strings.Contains(body, `"fyi": true`) {
		t.Fatalf("hub --fyi: %d %s", status, body)
	}
}

// A remote seat's claim holds --fyi mail too; ordinary mail takes it along as
// one entry, and an idle seat gets it alone at the limit.
func TestHubOMPClaimHoldsFYIMail(t *testing.T) {
	original := turnHookNow
	t.Cleanup(func() { turnHookNow = original })
	for _, limit := range []bool{false, true} {
		home := messageTestHome(t)
		fyi := sendTestFYI(t, home, "gm-omp-nag", "deimos", "The deploy is done")
		second := int64(0)
		client, base := hubWorkClient(t, home, "deimos")
		turnHookNow = time.Now
		if claimed := hubOMPClaim(t, client, base); len(claimed) != 0 {
			t.Fatalf("claimed --fyi mail at once: %+v", claimed)
		}
		if limit {
			second = sendTestFYI(t, home, "gm-omp-nag", "deimos", "The second deploy is done")
			turnHookNow = func() time.Time { return time.Now().Add(fyiWait + time.Minute) }
		} else {
			second = sendTestMessage(t, home, "gm-omp-nag", "deimos", "Rebase onto main")
		}
		claimed := hubOMPClaim(t, client, base)
		if want := fmt.Sprintf("2 messages: %d, %d.", fyi, second); len(claimed) != 1 || !strings.Contains(claimed[0].Prompt, want) {
			t.Fatalf("limit=%v: claimed = %+v, want one entry naming %q", limit, claimed, want)
		}
	}
}

// A turn hook shows --fyi mail inside a running turn, but it never keeps a
// finished turn going.
func TestTurnHookShowsFYIMailButDoesNotContinueForIt(t *testing.T) {
	home := messageTestHome(t)
	id := sendTestFYI(t, home, "gm-omp-nag", "deimos", "The deploy is done")
	stop := `{"session_id":"s1","turn_id":"t1","hook_event_name":"Stop","stop_hook_active":false,"last_assistant_message":"done"}`
	if stdout, _ := runTurnHook(t, home, "deimos", "codex", "Stop", stop); stdout != "" {
		t.Fatalf("Stop continued for --fyi mail: %q", stdout)
	}
	client, base := hubWorkClient(t, home, "deimos")
	if status, body := hubCall(t, client, http.MethodPost, base+"/v1/notifications/claim", "", `{"runtime":"codex","event":"Stop"}`); status != http.StatusOK || strings.Contains(body, "The deploy is done") {
		t.Fatalf("remote Stop = %d %s, want no --fyi mail", status, body)
	}
	if got := showTestMessage(t, home, "deimos", id).Status; got != "queued" {
		t.Fatalf("Stop consumed the mail: %q", got)
	}
	stdout, _ := runTurnHook(t, home, "deimos", "codex", "UserPromptSubmit",
		`{"session_id":"s1","turn_id":"t2","hook_event_name":"UserPromptSubmit","prompt":"go on"}`)
	if !strings.Contains(stdout, "The deploy is done") || !strings.Contains(stdout, "[message, no answer needed]") {
		t.Fatalf("next turn does not show the mail: %q", stdout)
	}
}

// Waiting --fyi mail is reported as stale only once it is overdue.
func TestStaleReportLeavesWaitingFYIMailOut(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	_, at := f.sendViaCLI("owner", "worker", "the deploy is done", "--fyi")
	const threshold = 30 * time.Minute
	for _, test := range []struct {
		wait time.Duration
		want int
	}{{fyiWait + overdueFYIWait + threshold - time.Minute, 0}, {fyiWait + overdueFYIWait + threshold + time.Minute, 1}} {
		report, err := loadStaleNotificationReport(context.Background(), f.store, threshold, fyiWait, at.Add(test.wait))
		if err != nil {
			t.Fatal(err)
		}
		if report.Total != test.want {
			t.Fatalf("after %s: report = %+v, want %d", test.wait, report, test.want)
		}
	}
}

// A wake its recipient put off started no turn, so --fyi mail keeps waiting.
func TestDeferredWakeDoesNotReleaseFYIMail(t *testing.T) {
	f := newDeferralNoticeFixture(t, "agent:worker")
	f.bindWorker()
	fyi, _ := f.sendViaCLI("owner", "worker", "the deploy is done", "--fyi")
	var out, diag bytes.Buffer
	if code := Run([]string{"message", "directive", "send", "--to", "worker", "--role", "owner", "--home", f.home, "review the queue"}, &out, &diag); code != 0 {
		t.Fatalf("directive: %d %s", code, diag.String())
	}
	calls := 0
	f.wake.onPrompt = func() error {
		if calls++; calls == 1 {
			return &cockpit.NotificationDeferred{Reason: "busy"}
		}
		return nil
	}
	f.tick(time.Now().Add(time.Minute))
	if calls != 1 || f.messageStatus(fyi) != "queued" {
		t.Fatalf("notifications = %d %q, --fyi status = %q, want only the deferred directive", calls, f.wake.prompts, f.messageStatus(fyi))
	}
}

// When a claim cannot hold everything, --fyi mail stays back and the mail that
// must go out now does not.
func TestFYIMailDoesNotCrowdOutUrgentMail(t *testing.T) {
	setup := func(t *testing.T) (string, int64) {
		home := messageTestHome(t)
		for index := range turnHookMaxItems + 1 {
			sendTestFYI(t, home, "gm-omp-nag", "deimos", fmt.Sprintf("report %d is done", index))
		}
		return home, sendTestMessage(t, home, "gm-omp-nag", "deimos", "Stop the deploy")
	}
	t.Run("hub claim", func(t *testing.T) {
		home, id := setup(t)
		client, base := hubWorkClient(t, home, "deimos")
		claimed := hubOMPClaim(t, client, base)
		if len(claimed) != 1 || !strings.Contains(claimed[0].Prompt, fmt.Sprintf("message show %d:", id)) && !strings.Contains(claimed[0].Prompt, fmt.Sprintf(", %d. ", id)) {
			t.Fatalf("claimed = %+v, want one entry naming message %d", claimed, id)
		}
	})
	t.Run("stop hook", func(t *testing.T) {
		home, id := setup(t)
		stdout, _ := runTurnHook(t, home, "deimos", "codex", "Stop",
			`{"session_id":"s1","turn_id":"t1","hook_event_name":"Stop","stop_hook_active":false,"last_assistant_message":"done"}`)
		if !strings.Contains(stdout, "Stop the deploy") {
			t.Fatalf("Stop does not show message %d: %q", id, stdout)
		}
	})
	t.Run("user prompt submit hook", func(t *testing.T) {
		home, id := setup(t)
		stdout, _ := runTurnHook(t, home, "deimos", "codex", "UserPromptSubmit",
			`{"session_id":"s1","turn_id":"t1","hook_event_name":"UserPromptSubmit","prompt":"go on"}`)
		if !strings.Contains(stdout, "Stop the deploy") {
			t.Fatalf("UserPromptSubmit does not show message %d: %q", id, stdout)
		}
	})
	t.Run("post tool use hook", func(t *testing.T) {
		original := turnHookNow
		t.Cleanup(func() { turnHookNow = original })
		home, id := setup(t)
		turnHookNow = func() time.Time { return time.Now().Add(replyWakeCoalescingWindow + time.Second) }
		stdout, _ := runTurnHook(t, home, "deimos", "claude", "PostToolUse",
			`{"session_id":"s1","hook_event_name":"PostToolUse","tool_name":"Bash"}`)
		if !strings.Contains(stdout, "Stop the deploy") {
			t.Fatalf("PostToolUse does not show message %d: %q", id, stdout)
		}
	})
}

// The wait a sender asked for is not age: a client that retires mail older than
// an hour still gets --fyi mail at its limit.
func TestHubOMPMaxAgeDoesNotRetireWaitingFYIMail(t *testing.T) {
	original := turnHookNow
	t.Cleanup(func() { turnHookNow = original })
	home := messageTestHome(t)
	id := sendTestFYI(t, home, "gm-omp-nag", "deimos", "The deploy is done")
	client, base := hubWorkClient(t, home, "deimos")
	turnHookNow = func() time.Time { return time.Now().Add(fyiWait + time.Minute) }
	status, body := hubCall(t, client, http.MethodPost, base+"/v1/notifications/omp/claim", "", `{"max_age_seconds":3600}`)
	if status != http.StatusOK || !strings.Contains(body, fmt.Sprintf("message show %d", id)) {
		t.Fatalf("claim at the limit = %d %s, want message %d", status, body, id)
	}
}

// A short fyi_max_wait is the limit even for a coordinator, whose routine mail
// may wait longer.
func TestFYILimitHoldsForACoordinator(t *testing.T) {
	f := newDeferralNoticeFixtureWith(t, "agent:worker", nil, strings.Replace(routineWakeOrg, "[org]\n", "[org]\nfyi_max_wait = \"5m\"\n", 1))
	f.bindWorker()
	message, at := f.sendViaCLI("owner", "worker", "the deploy is done", "--fyi")
	f.tick(at.Add(4 * time.Minute))
	f.requireNoWake("before the limit")
	f.tick(at.Add(5*time.Minute + time.Second))
	f.requireDelivered(message)
}

// A working coordinator with fyi_max_wait shorter than wake_coalesce_window
// gets routine --fyi mail at fyi_max_wait, not after the longer window.
func TestFYILimitHoldsForAWorkingCoordinator(t *testing.T) {
	f := newDeferralNoticeFixtureWith(t, "agent:worker", nil, strings.Replace(routineWakeOrg, "[org]\n", "[org]\nfyi_max_wait = \"5m\"\n", 1))
	f.bindWorker()
	f.setWorker(org.StateWorking)
	message, at := f.sendViaCLI("seat", "worker", "the deploy is done", "--fyi")
	f.tick(at.Add(4 * time.Minute))
	f.requireNoWake("before fyi_max_wait")
	f.tick(at.Add(5*time.Minute + time.Second))
	f.requireDelivered(message)
}
