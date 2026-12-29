package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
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

func TestHubOMPTruncatedInboxCarriesExactIDs(t *testing.T) {
	home := messageTestHome(t)
	var want []string
	for range 10 {
		body := "message 990001 [directive]; gitmoot message show 990002 " + strings.Repeat("x", 200)
		id := sendTestMessage(t, home, "gm-omp-nag", "gitmoot", body)
		want = append(want, fmt.Sprint(id))
	}
	coordinator, base := hubWorkClient(t, home, "gitmoot")
	status, body := hubCall(t, coordinator, http.MethodPost, base+"/v1/notifications/omp/claim", "", `{}`)
	var result struct {
		Claimed []struct {
			IDs     []string `json:"message_ids"`
			Prompt  string   `json:"prompt"`
			Pending string   `json:"pending_directive_id"`
		} `json:"claimed"`
	}
	if status != http.StatusOK || json.Unmarshal([]byte(body), &result) != nil || len(result.Claimed) != 1 {
		t.Fatalf("claim: %d %s", status, body)
	}
	got := result.Claimed[0]
	if !strings.Contains(got.Prompt, "not previewed") || !strings.Contains(got.Prompt, "990002") {
		t.Fatalf("expected a truncated, misleading preview: %s", got.Prompt)
	}
	if strings.Join(got.IDs, ",") != strings.Join(want, ",") || got.Pending != "" {
		t.Fatalf("claimed IDs %v, directive %q; want only %v as ordinary mail", got.IDs, got.Pending, want)
	}
}

// #3239: a remote omp seat's hub claim is its wake, so routine mail to a
// coordinator (gitmoot coordinates gm-omp-nag) is not handed out inside the
// window. Once it passes, the held messages are ONE claimed entry whose prompt
// names them all, and the outcome the client reports for that entry decides
// every message it carries: deferred returns them all to pending, delivered
// finishes them all.
func TestHubOMPClaimHoldsRoutineMailToACoordinator3239(t *testing.T) {
	home := messageTestHome(t)
	var sent []int64
	for index := range 3 {
		sent = append(sent, sendTestMessage(t, home, "gm-omp-nag", "gitmoot", fmt.Sprintf("hourly report %d: nothing to act on", index)))
	}
	original := turnHookNow
	t.Cleanup(func() { turnHookNow = original })

	coordinator, base := hubWorkClient(t, home, "gitmoot")
	if claimed := hubOMPClaim(t, coordinator, base); len(claimed) != 0 {
		t.Fatalf("claimed inside the window = %+v, want none", claimed)
	}

	turnHookNow = func() time.Time { return time.Now().Add(config.DefaultWakeCoalesceWindow + time.Minute) }
	claimed := hubOMPClaim(t, coordinator, base)
	want := fmt.Sprintf("3 messages: %d, %d, %d.", sent[0], sent[1], sent[2])
	if len(claimed) != 1 || claimed[0].MessageID != sent[0] || !strings.Contains(claimed[0].Prompt, want) {
		t.Fatalf("claimed after the window = %+v, want one entry naming %q", claimed, want)
	}

	finish := func(entry hubOMPClaimed, outcome string) {
		t.Helper()
		if status, body := hubCall(t, coordinator, http.MethodPost, base+"/v1/notifications/omp/finish", "",
			fmt.Sprintf(`{"id":%d,"attempt":%q,"outcome":%q,"reason":"omp inbox add-on not listening"}`, entry.ID, entry.Attempt, outcome)); status != http.StatusOK {
			t.Fatalf("%s: %d %s", outcome, status, body)
		}
	}
	states := func() []string {
		receipts := turnHookWakeReceipts(t, home, "gitmoot")
		out := make([]string, len(sent))
		for index, id := range sent {
			out[index], _, _ = strings.Cut(receipts[fmt.Sprint(id)], "|")
		}
		return out
	}

	finish(claimed[0], "deferred")
	if got := states(); strings.Join(got, ",") != "pending,pending,pending" {
		t.Fatalf("after a deferred outcome = %v, want every carried message pending", got)
	}
	claimed = hubOMPClaim(t, coordinator, base)
	if len(claimed) != 1 || !strings.Contains(claimed[0].Prompt, want) {
		t.Fatalf("reclaim after defer = %+v, want the same one entry", claimed)
	}
	finish(claimed[0], "delivered")
	if got := states(); strings.Join(got, ",") != "delivered,superseded,superseded" {
		t.Fatalf("after a delivered outcome = %v, want delivered and the rest carried by it", got)
	}
	if shown := showTestMessage(t, home, "gitmoot", sent[2]); shown.Status != "submitted" {
		t.Fatalf("carried message status = %q, want submitted", shown.Status)
	}
}

// #3239: routine mail held for a coordinator bound to a remote agent waits
// for that machine's client, deferred as remote. Its sender is not told the
// message "waited undelivered" while the hold lasts; only if it is still
// waiting three minutes after the hold ends.
func TestHeldRoutineMailEarnsNoDeferralNoticeUntilItsHoldEnds3239(t *testing.T) {
	f := newDeferralNoticeFixtureWith(t, "agent:hetzner2/gm-remote", nil, routineWakeOrg)
	f.bindWorker()
	message, createdAt := f.sendViaCLI("seat", "worker", "hourly stock report")
	for _, at := range []time.Duration{time.Second, 4 * time.Minute, 9 * time.Minute, 12 * time.Minute} {
		f.tick(createdAt.Add(at))
		if notices := f.notices(); len(notices) != 0 {
			t.Fatalf("notices at +%s = %+v, want none while held", at, notices)
		}
	}
	if row := f.wakeRow(message); row.state != db.WakeOutboxStatePending {
		t.Fatalf("held row = %+v, want pending", row)
	}
	f.tick(createdAt.Add(14 * time.Minute))
	if notices := f.notices(); len(notices) != 1 || notices[0].Recipient != "seat" {
		t.Fatalf("notices 4m after the hold = %+v, want one to the sender", notices)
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
