package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

// routineWakeOrg makes worker a coordinator: seat reports to it. owner is
// worker's parent, so owner mail is direction and never routine.
const routineWakeOrg = "[org]\nwake_coalesce_window = \"10m\"\n[org.roles.\"seat\"]\nscope=[\"*\"]\nparent=\"worker\"\n"

// sendViaCLI sends one message through `gitmoot message send` on the
// fixture's home and returns it with its wake row's creation time.
func (f deferralNoticeFixture) sendViaCLI(sender, recipient, text string, flags ...string) (db.Message, time.Time) {
	f.t.Helper()
	var out, diag bytes.Buffer
	args := append([]string{"message", "send", recipient, text}, flags...)
	args = append(args, "--home", f.home, "--role", sender, "--json")
	if code := Run(args, &out, &diag); code != 0 {
		f.t.Fatalf("message send %v: code %d: %s", flags, code, diag.String())
	}
	var sent struct {
		ID     int64 `json:"id"`
		Urgent bool  `json:"urgent"`
	}
	if err := json.Unmarshal(out.Bytes(), &sent); err != nil {
		f.t.Fatalf("decode %q: %v", out.String(), err)
	}
	if want := len(flags) > 0 && flags[0] == "--urgent"; sent.Urgent != want {
		f.t.Fatalf("sent message urgent = %v, want %v", sent.Urgent, want)
	}
	message := db.Message{ID: sent.ID, Recipient: recipient}
	return message, f.wakeRow(message).createdAt
}

func requireOneWakeCarrying(t *testing.T, f deferralNoticeFixture, messages []db.Message) {
	t.Helper()
	if len(f.wake.prompts) != 1 {
		t.Fatalf("wakes = %d %q, want exactly one", len(f.wake.prompts), f.wake.prompts)
	}
	ids := make([]string, len(messages))
	for index, message := range messages {
		ids[index] = fmt.Sprint(message.ID)
	}
	prompt := f.wake.prompts[0]
	if want := fmt.Sprintf("%d messages: %s.", len(ids), strings.Join(ids, ", ")); !strings.Contains(prompt, want) {
		t.Fatalf("wake %q does not name %q", prompt, want)
	}
	for _, message := range messages {
		if !strings.Contains(prompt, fmt.Sprintf("gitmoot message show %d", message.ID)) {
			t.Fatalf("wake %q does not carry message %d", prompt, message.ID)
		}
	}
}

// #3239: a remote omp seat's hub claim is its wake, so routine mail to a
// coordinator (gitmoot coordinates gm-omp-nag) is not handed out inside the
// window, and is handed out once it passes.
func TestHubOMPClaimHoldsRoutineMailToACoordinator3239(t *testing.T) {
	home := messageTestHome(t)
	routine := sendTestMessage(t, home, "gm-omp-nag", "gitmoot", "hourly report: nothing to act on")
	original := turnHookNow
	t.Cleanup(func() { turnHookNow = original })

	coordinator, base := hubWorkClient(t, home, "gitmoot")
	if claimed := hubOMPClaim(t, coordinator, base); len(claimed) != 0 {
		t.Fatalf("claimed inside the window = %+v, want none", claimed)
	}

	turnHookNow = func() time.Time { return time.Now().Add(config.DefaultWakeCoalesceWindow + time.Minute) }
	if claimed := hubOMPClaim(t, coordinator, base); len(claimed) != 1 || claimed[0].MessageID != routine {
		t.Fatalf("claimed after the window = %+v, want message %d", claimed, routine)
	}
}

// #3239: routine mail to a coordinator waits, even while the coordinator is
// idle, and arrives as one wake that names every message; an urgent message
// releases the batch at once, and mail from the recipient's parent chain
// never waits.
func TestRoutineMailToACoordinatorArrivesAsOneWake3239(t *testing.T) {
	t.Run("five routine messages inside the window give one wake listing all five", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker", nil, routineWakeOrg)
		f.bindWorker()
		var sent []db.Message
		var first time.Time
		for index := range 5 {
			message, createdAt := f.sendViaCLI("seat", "worker", fmt.Sprintf("hourly stock report %d: nothing to act on", index))
			if index == 0 {
				first = createdAt
			}
			sent = append(sent, message)
		}
		f.tick(first.Add(9 * time.Minute))
		if len(f.wake.prompts) != 0 {
			t.Fatalf("wakes inside the window = %q, want none", f.wake.prompts)
		}
		for _, message := range sent {
			if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending || row.lastError != "" {
				t.Fatalf("held row for message %d = %+v, want pending with no reason", message.ID, row)
			}
		}
		f.tick(first.Add(10*time.Minute + time.Second))
		requireOneWakeCarrying(t, f, sent)
	})

	t.Run("an urgent message mid-window wakes at once and carries the held ones", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker", nil, routineWakeOrg)
		f.bindWorker()
		var sent []db.Message
		var first time.Time
		for index := range 3 {
			message, createdAt := f.sendViaCLI("seat", "worker", fmt.Sprintf("daily disk report %d", index))
			if index == 0 {
				first = createdAt
			}
			sent = append(sent, message)
		}
		f.tick(first.Add(2 * time.Minute))
		if len(f.wake.prompts) != 0 {
			t.Fatalf("wakes before the urgent message = %q, want none", f.wake.prompts)
		}
		urgent, _ := f.sendViaCLI("seat", "worker", "main is red", "--urgent")
		f.tick(first.Add(3 * time.Minute))
		requireOneWakeCarrying(t, f, append(sent, urgent))
	})

	t.Run("owner mail is never held", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker", nil, routineWakeOrg)
		f.bindWorker()
		message, createdAt := f.sendViaCLI("owner", "worker", "ship it")
		f.tick(createdAt.Add(time.Second))
		if len(f.wake.prompts) != 1 || !strings.Contains(f.wake.prompts[0], fmt.Sprintf("gitmoot message show %d", message.ID)) {
			t.Fatalf("wakes for owner mail = %q, want one at once", f.wake.prompts)
		}
	})

	t.Run("a coordinator that opts out gets routine mail at once", func(t *testing.T) {
		f := newDeferralNoticeFixtureWith(t, "agent:worker", nil, strings.Replace(routineWakeOrg, `"10m"`, `"0s"`, 1))
		f.bindWorker()
		message, createdAt := f.sendViaCLI("seat", "worker", "hourly stock report")
		f.tick(createdAt.Add(time.Second))
		if len(f.wake.prompts) != 1 || !strings.Contains(f.wake.prompts[0], fmt.Sprintf("gitmoot message show %d", message.ID)) {
			t.Fatalf("wakes with the window off = %q, want one at once", f.wake.prompts)
		}
	})
}
