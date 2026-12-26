package cli

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

type hubMailFixture struct {
	t       *testing.T
	home    string
	store   *db.Store
	client  *http.Client
	base    string
	resolve replyWakeDeliveryResolver
	start   time.Time
}

// deimos's machine is "m"; its parent and the held-wake watcher differ.
func newHubMailFixture(t *testing.T) *hubMailFixture {
	t.Helper()
	home := messageTestHome(t)
	file := config.PathsForHome(home).ConfigFile
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(raw), "[org.roles.\"deimos\"]\nparent=\"owner\"", "[org.roles.\"deimos\"]\nparent=\"gitmoot\"", 1)
	text = "[org]\nheld_wake_watcher=\"jarvis\"\n" + text
	if !strings.Contains(text, "[org.roles.\"deimos\"]\nparent=\"gitmoot\"") {
		t.Fatalf("org fixture changed:\n%s", raw)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &hubMailFixture{t: t, home: home, start: time.Now()}
	f.client, f.base = hubWorkClient(t, home, "deimos")
	if f.store, err = db.Open(config.PathsForHome(home).Database); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	f.resolve = func(context.Context) (replyWakeDelivery, error) {
		return replyWakeDelivery{loadOrg: func() (config.OrgConfig, error) { return config.LoadOrg(config.PathsForHome(home)) }}, nil
	}
	return f
}

func (f *hubMailFixture) finish(outcome, reason string) {
	f.t.Helper()
	claimed := hubOMPClaim(f.t, f.client, f.base)
	if len(claimed) == 0 {
		f.t.Fatal("nothing was claimed")
	}
	for _, row := range claimed {
		if status, body := hubCall(f.t, f.client, http.MethodPost, f.base+"/v1/notifications/omp/finish", "",
			fmt.Sprintf(`{"id":%d,"attempt":%q,"outcome":%q,"reason":%q}`, row.ID, row.Attempt, outcome, reason)); status != http.StatusOK {
			f.t.Fatalf("finish %d %s", status, body)
		}
	}
}

// claimedAt stands for the client's requests between now and at.
func (f *hubMailFixture) claimedAt(at time.Time) {
	f.t.Helper()
	machines, err := f.store.ListHubMailMachines(context.Background())
	if err != nil || len(machines) != 1 {
		f.t.Fatalf("machines = %+v, %v", machines, err)
	}
	if err := f.store.RecordHubMailClaim(context.Background(), machines[0].ID, "deimos", at.UTC()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *hubMailFixture) notices(role string) []string {
	f.t.Helper()
	messages, err := f.store.ListMessages(context.Background(), role, 0, 50)
	if err != nil {
		f.t.Fatal(err)
	}
	var bodies []string
	for _, message := range messages {
		if message.Sender == db.MessageSystemSender {
			bodies = append(bodies, message.Body)
		}
	}
	return bodies
}

func (f *hubMailFixture) check(after time.Duration) {
	noticeStalledHubMail(context.Background(), f.store, f.resolve, f.start, f.start.Add(after))
}

func (f *hubMailFixture) wantNotices(step string, count int, last ...string) {
	f.t.Helper()
	for _, role := range []string{"gitmoot", "jarvis"} {
		got := f.notices(role)
		if len(got) != count {
			f.t.Fatalf("%s: %s has %d notices, want %d: %q", step, role, len(got), count, got)
		}
		for _, want := range last {
			if !strings.Contains(strings.Join(got, "\n"), want) {
				f.t.Fatalf("%s: %q not in %q", step, want, got)
			}
		}
	}
	if got := f.notices("deimos"); len(got) != 0 {
		f.t.Fatalf("%s: the stuck role itself was told: %q", step, got)
	}
}

// The case of 26 December: the client asks every ten seconds and the add-on
// refuses every message (#3347).
func TestHubMailRefusalIsReportedOncePerMachine(t *testing.T) {
	f := newHubMailFixture(t)
	for range 3 {
		sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Waiting mail.")
	}
	f.finish("deferred", "dialog (no_tui_handle)")
	f.claimedAt(f.start.Add(14 * time.Minute))
	f.check(14 * time.Minute)
	f.wantNotices("after 14 minutes", 0)

	f.claimedAt(f.start.Add(16 * time.Minute))
	f.check(16 * time.Minute)
	f.wantNotices("after 16 minutes", 1, "machine m (deimos)", "dialog (no_tui_handle)")
	f.finish("deferred", "dialog (no_tui_handle)")
	f.claimedAt(f.start.Add(40 * time.Minute))
	f.check(40 * time.Minute)
	f.wantNotices("still refusing", 1)

	f.finish("delivered", "")
	f.claimedAt(f.start.Add(41 * time.Minute))
	f.check(41 * time.Minute)
	f.wantNotices("delivered", 2, "works again")
	f.check(42 * time.Minute)
	f.wantNotices("over once", 2)
}

func TestHubMailSilentClientIsReported(t *testing.T) {
	f := newHubMailFixture(t)
	f.check(time.Hour)
	f.wantNotices("a machine that never asked", 0)
	hubOMPClaim(t, f.client, f.base)
	f.check(14 * time.Minute)
	f.wantNotices("after 14 minutes", 0)
	// A hub that was down until now cannot have heard from its clients.
	noticeStalledHubMail(context.Background(), f.store, f.resolve, f.start.Add(time.Hour), f.start.Add(61*time.Minute))
	f.wantNotices("just restarted", 0)
	f.check(16 * time.Minute)
	f.wantNotices("after 16 minutes", 1, "has not asked for mail since")
	f.claimedAt(f.start.Add(20 * time.Minute))
	f.check(20 * time.Minute)
	f.wantNotices("asks again", 2, "works again")
}

// Only a claim ends a reported silence, not a restarted daemon that has not
// heard from the client either.
func TestHubMailRestartDoesNotEndAReportedSilence(t *testing.T) {
	f := newHubMailFixture(t)
	hubOMPClaim(t, f.client, f.base)
	f.check(16 * time.Minute)
	f.wantNotices("silent", 1)
	for _, minutes := range []time.Duration{30, 40, 50} {
		noticeStalledHubMail(context.Background(), f.store, f.resolve, f.start.Add(30*time.Minute), f.start.Add(minutes*time.Minute))
		f.wantNotices(fmt.Sprintf("restarted, minute %d", minutes), 1)
	}
}

// A machine reported for refusing and then switched off is not well again.
func TestHubMailRefusingMachineThatGoesSilentStaysReported(t *testing.T) {
	f := newHubMailFixture(t)
	sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Waiting mail.")
	f.finish("deferred", "dialog")
	f.claimedAt(f.start.Add(16 * time.Minute))
	f.check(16 * time.Minute)
	f.wantNotices("refusing", 1)
	f.claimedAt(f.start.Add(20 * time.Minute))
	f.check(2 * time.Hour)
	f.wantNotices("switched off", 1)
}

// The minutes before a restart do not count towards a refusal either.
func TestHubMailRefusalCountsFromTheRestart(t *testing.T) {
	f := newHubMailFixture(t)
	sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Waiting mail.")
	f.finish("deferred", "dialog")
	f.claimedAt(f.start.Add(time.Hour))
	restart := f.start.Add(time.Hour)
	noticeStalledHubMail(context.Background(), f.store, f.resolve, restart, restart.Add(5*time.Minute))
	f.wantNotices("just restarted", 0)
}

// A message held for the operator neither starts a refusal nor ends one.
func TestHubMailHeldForTheOperatorIsNeutral(t *testing.T) {
	for _, reason := range []string{"operator_active (recent_key)", "draft", "busy"} {
		for before, want := range map[string]int{"": 0, "dialog": 1} {
			f := newHubMailFixture(t)
			sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Waiting mail.")
			if before != "" {
				f.finish("deferred", before)
			}
			f.finish("deferred", reason)
			f.claimedAt(f.start.Add(30 * time.Minute))
			f.check(30 * time.Minute)
			f.wantNotices(before+" then "+reason, want)
		}
	}
}

// Nothing left to deliver ends a refusal, for example when the mail was
// resolved or read elsewhere.
func TestHubMailEmptyClaimEndsARefusal(t *testing.T) {
	f := newHubMailFixture(t)
	id := sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Waiting mail.")
	f.finish("deferred", "dialog")
	row := wakeOutboxIDForMessage(t, f.home, "deimos", id)
	if _, err := f.store.SupersedePendingWakeRows(context.Background(), "deimos", []int64{row}, "read", time.Now()); err != nil {
		t.Fatal(err)
	}
	if claimed := hubOMPClaim(t, f.client, f.base); len(claimed) != 0 {
		t.Fatalf("claimed = %+v", claimed)
	}
	f.claimedAt(f.start.Add(30 * time.Minute))
	f.check(30 * time.Minute)
	f.wantNotices("nothing to deliver", 0)
}

// The daemon's own pass must not replace the client's reason, in the row or in
// what it reports, and must still record its own on a row without one.
func TestDaemonPassKeepsTheRemoteClientsReason(t *testing.T) {
	f := newHubMailFixture(t)
	ctx := context.Background()
	refused := wakeOutboxIDForMessage(t, f.home, "deimos", sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Refused."))
	f.finish("deferred", "dialog")
	fresh := wakeOutboxIDForMessage(t, f.home, "deimos", sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Not asked for yet."))
	const kept = "refused by the client on m: dialog"

	// rows as the pass listed them BEFORE the client answered.
	stale := map[int64]db.WakeOutboxObligation{refused: {ID: refused}, fresh: {ID: fresh}}
	pass := &replyWakeDrainPass{store: f.store, rows: stale, deferredReasons: map[int64]string{}}
	if err := pass.deferRows(ctx, "deimos", []int64{refused, fresh}, cockpit.NotificationRemotePending, time.Now()); err != nil {
		t.Fatal(err)
	}
	list, err := f.store.ListWakeOutboxObligations(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rows := map[int64]db.WakeOutboxObligation{}
	for _, row := range list.Pending {
		rows[row.ID] = row
	}
	if rows[refused].LastError != kept || rows[fresh].LastError != cockpit.NotificationRemotePending {
		t.Fatalf("last errors = %q and %q", rows[refused].LastError, rows[fresh].LastError)
	}
	if pass.deferredReasons[refused] != kept || pass.deferredReasons[fresh] != cockpit.NotificationRemotePending {
		t.Fatalf("the senders would be told %v", pass.deferredReasons)
	}
	// A client that stopped asking no longer explains why the message waits.
	pass = &replyWakeDrainPass{store: f.store, rows: rows, deferredReasons: map[int64]string{}}
	if err := pass.deferRows(ctx, "deimos", []int64{refused}, cockpit.NotificationRemotePending, time.Now().Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if pass.deferredReasons[refused] != cockpit.NotificationRemotePending {
		t.Fatalf("after the client went silent: %q", pass.deferredReasons[refused])
	}
	// Any other reason of the daemon still replaces it.
	if err := pass.deferRows(ctx, "deimos", []int64{refused}, "recipient busy elsewhere", time.Now()); err != nil {
		t.Fatal(err)
	}
	if list, err = f.store.ListWakeOutboxObligations(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, row := range list.Pending {
		if row.ID == refused && row.LastError != "recipient busy elsewhere" {
			t.Fatalf("last error = %q", row.LastError)
		}
	}
}

// A role on the stuck machine is never told, not even as another role's
// parent: its mail is what does not arrive.
func TestHubMailNoticeSkipsTheMachinesOwnRoles(t *testing.T) {
	f := newHubMailFixture(t)
	org, err := config.LoadOrg(config.PathsForHome(f.home))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(hubMailNoticeRecipients(org, []string{"deimos", "gitmoot"}), " "); got != "owner jarvis" {
		t.Fatalf("recipients = %q", got)
	}
	if got := strings.Join(hubMailNoticeRecipients(org, []string{"deimos", "jarvis"}), " "); got != "gitmoot owner" {
		t.Fatalf("recipients = %q", got)
	}
}

// A refusal that goes on keeps its start, with the latest reason; otherwise a
// client that asks every ten seconds would never have refused for 15 minutes.
func TestHubMailRefusalKeepsItsStart(t *testing.T) {
	f := newHubMailFixture(t)
	ctx := context.Background()
	hubOMPClaim(t, f.client, f.base)
	first := f.start.Add(time.Minute)
	for index, reason := range []string{"dialog", "dialog", "unavailable"} {
		machines, err := f.store.ListHubMailMachines(ctx)
		if err != nil || len(machines) != 1 {
			t.Fatalf("machines = %+v, %v", machines, err)
		}
		if err := f.store.SetHubMailRefusal(ctx, machines[0].ID, "deimos", reason, first.Add(time.Duration(index)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	machines, err := f.store.ListHubMailMachines(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if role := machines[0].Roles[0]; !role.RefusingSince.Equal(first) || role.RefusingReason != "unavailable" {
		t.Fatalf("role = %+v, want since %s", role, first)
	}
}
