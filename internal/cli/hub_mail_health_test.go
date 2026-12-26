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
	if err := pass.deferRows(ctx, "deimos", []int64{refused}, cockpit.NotificationRemotePending, time.Now().Add(16*time.Minute)); err != nil {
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

// refusedFor stands for a client that asks and refuses every five minutes from
// one minute to another.
func (f *hubMailFixture) refusedFor(from, to int) {
	f.t.Helper()
	for minute := from; minute <= to; minute += 5 {
		at := f.start.Add(time.Duration(minute) * time.Minute)
		f.claimedAt(at)
		machines, err := f.store.ListHubMailMachines(context.Background())
		if err != nil {
			f.t.Fatal(err)
		}
		if err := f.store.RecordHubMailRefusal(context.Background(), machines[0].ID, "deimos", "dialog (no_tui_handle)", at.UTC(), hubMailStallAfter); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *hubMailFixture) checkAsking(minute int) {
	f.t.Helper()
	at := time.Duration(minute) * time.Minute
	f.claimedAt(f.start.Add(at))
	f.check(at)
}

// The case of 26 December: the client asks and the add-on refuses every
// message (#3347). Only a delivery ends the report, not that nothing waits.
func TestHubMailRefusalIsReportedOncePerMachine(t *testing.T) {
	f := newHubMailFixture(t)
	hubOMPClaim(t, f.client, f.base)
	f.refusedFor(0, 15)
	f.check(15 * time.Minute)
	f.wantNotices("after 15 minutes", 0)
	f.refusedFor(20, 20)
	f.check(20 * time.Minute)
	f.wantNotices("after 20 minutes", 1, "machine m (deimos)", "dialog (no_tui_handle)")
	f.refusedFor(25, 60)
	f.check(60 * time.Minute)
	f.wantNotices("still refusing", 1)

	if claimed := hubOMPClaim(t, f.client, f.base); len(claimed) != 0 {
		t.Fatalf("claimed = %+v", claimed)
	}
	f.checkAsking(90)
	f.wantNotices("nothing waits", 1)
	f.check(3 * time.Hour)
	f.wantNotices("switched off", 1)
	f.refusedFor(200, 200)
	f.checkAsking(220)
	f.wantNotices("back, and refuses again", 1)

	sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Waiting mail.")
	f.finish("delivered", "")
	f.checkAsking(221)
	f.wantNotices("delivered", 2, "works again")
	f.checkAsking(222)
	f.wantNotices("over once", 2)
}

// The endpoint counts a refusal, but not mail held for the operator, and a
// delivery ends the run.
func TestHubMailOutcomesThatCount(t *testing.T) {
	f := newHubMailFixture(t)
	role := func() db.HubMailRole {
		machines, err := f.store.ListHubMailMachines(context.Background())
		if err != nil || len(machines) != 1 {
			t.Fatalf("machines = %+v, %v", machines, err)
		}
		return machines[0].Roles[0]
	}
	sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Waiting mail.")
	for _, reason := range []string{"operator_active (recent_key)", "draft", "busy"} {
		if f.finish("deferred", reason); !role().RefusingSince.IsZero() {
			t.Fatalf("%q counted as a refusal", reason)
		}
	}
	f.finish("deferred", "dialog")
	first := role()
	if first.RefusingSince.IsZero() || first.RefusingReason != "dialog" {
		t.Fatalf("after a refusal: %+v", first)
	}
	if f.finish("deferred", "busy"); role().RefusedAt != first.RefusedAt {
		t.Fatalf("held mail changed the run: %+v", role())
	}
	f.finish("deferred", "unavailable")
	if again := role(); again.RefusingSince != first.RefusingSince || !again.RefusedAt.After(first.RefusedAt) || again.RefusingReason != "unavailable" {
		t.Fatalf("second refusal: %+v after %+v", again, first)
	}
	if f.finish("delivered", ""); !role().RefusingSince.IsZero() || !role().RefusedAt.IsZero() {
		t.Fatalf("after a delivery: %+v", role())
	}
}

// One refusal proves nothing about the time after it, whether the operator
// then held the mail, nothing was offered, the machine slept or the hub was down.
func TestHubMailSingleRefusalsAreNoStall(t *testing.T) {
	f := newHubMailFixture(t)
	hubOMPClaim(t, f.client, f.base)
	f.refusedFor(0, 0)
	f.checkAsking(30)
	f.wantNotices("one refusal", 0)
	f.refusedFor(31, 31)
	f.check(31 * time.Minute)
	f.wantNotices("another half an hour later", 0)
	f.refusedFor(36, 46)
	f.check(46 * time.Minute)
	f.wantNotices("15 minutes of refusals", 0)
	f.refusedFor(47, 47)
	f.check(47 * time.Minute)
	f.wantNotices("16 minutes of refusals", 1)
}

func TestClientDeliverRefusesAnIntervalTheHubWouldReport(t *testing.T) {
	var stdout, stderr strings.Builder
	if code := runClient([]string{"deliver", "--interval", "6m", "--home", t.TempDir()}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "5m") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}
