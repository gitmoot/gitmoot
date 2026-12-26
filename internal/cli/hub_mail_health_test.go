package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
	roles   []string
	resolve replyWakeDeliveryResolver
	start   time.Time
}

// deimos's machine is "m"; its parent and the held-wake watcher differ.
func newHubMailFixture(t *testing.T) *hubMailFixture {
	t.Helper()
	return newHubMailFixtureRoles(t, "deimos")
}

func newHubMailFixtureRoles(t *testing.T, roles ...string) *hubMailFixture {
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
	f := &hubMailFixture{t: t, home: home, roles: roles, start: time.Now()}
	certs := filepath.Join(t.TempDir(), "m")
	args := []string{"machine", "add", "m"}
	for _, role := range roles {
		args = append(args, "--role", role)
	}
	args = append(args, "--out", certs)
	if code, _, diag := hubCLI(t, home, args...); code != 0 {
		t.Fatalf("machine add exit=%d: %s", code, diag)
	}
	f.client, f.base = hubTestClient(t, certs, "m"), hubTestServer(t, home)
	if f.store, err = db.Open(config.PathsForHome(home).Database); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	f.resolve = func(context.Context) (replyWakeDelivery, error) {
		return replyWakeDelivery{loadOrg: func() (config.OrgConfig, error) { return config.LoadOrg(config.PathsForHome(home)) }}, nil
	}
	return f
}

func (f *hubMailFixture) claimRole(role string) []hubOMPClaimed {
	f.t.Helper()
	status, body := hubCall(f.t, f.client, http.MethodPost, f.base+"/v1/notifications/omp/claim", role, `{}`)
	if status != http.StatusOK {
		f.t.Fatalf("omp claim %s: %d %s", role, status, body)
	}
	var response hubOMPClaimResponse
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		f.t.Fatal(err)
	}
	return response.Claimed
}

func (f *hubMailFixture) finishRole(role, outcome, reason string) {
	f.t.Helper()
	claimed := f.claimRole(role)
	if len(claimed) == 0 {
		f.t.Fatalf("nothing was claimed for %s", role)
	}
	for _, row := range claimed {
		if status, body := hubCall(f.t, f.client, http.MethodPost, f.base+"/v1/notifications/omp/finish", role,
			fmt.Sprintf(`{"id":%d,"attempt":%q,"outcome":%q,"reason":%q}`, row.ID, row.Attempt, outcome, reason)); status != http.StatusOK {
			f.t.Fatalf("finish %s: %d %s", role, status, body)
		}
	}
}

func (f *hubMailFixture) finish(outcome, reason string) {
	f.t.Helper()
	f.finishRole("", outcome, reason)
}

// claimedAt stands for the client's requests between now and at.
func (f *hubMailFixture) claimedAt(at time.Time) {
	f.t.Helper()
	f.claimedAtRole("deimos", at)
}

func (f *hubMailFixture) claimedAtRole(role string, at time.Time) {
	f.t.Helper()
	machines, err := f.store.ListHubMailMachines(context.Background())
	if err != nil || len(machines) != 1 {
		f.t.Fatalf("machines = %+v, %v", machines, err)
	}
	if err := f.store.RecordHubMailClaim(context.Background(), machines[0].ID, role, at.UTC()); err != nil {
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
	for _, role := range f.roles {
		if role == "gitmoot" { // a healthy parent on the machine, counted above
			continue
		}
		if got := f.notices(role); len(got) != 0 {
			f.t.Fatalf("%s: the stuck role %s itself was told: %q", step, role, got)
		}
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

// A stuck role is never told, not even as another role's parent: its mail is
// what does not arrive.
func TestHubMailNoticeSkipsStuckRoles(t *testing.T) {
	f := newHubMailFixture(t)
	org, err := config.LoadOrg(config.PathsForHome(f.home))
	if err != nil {
		t.Fatal(err)
	}
	for _, stuck := range []struct {
		roles []string
		want  string
	}{
		{[]string{"deimos", "gitmoot"}, "owner jarvis"},
		{[]string{"deimos", "jarvis"}, "gitmoot owner"},
	} {
		if got := strings.Join(hubMailNoticeRecipients(org, stuck.roles), " "); got != stuck.want {
			t.Fatalf("%v stuck: recipients = %q, want %q", stuck.roles, got, stuck.want)
		}
	}
}

// refusedFor stands for a client that asks and refuses every five minutes from
// one minute to another.
func (f *hubMailFixture) refusedFor(from, to int) {
	f.t.Helper()
	f.refusedForRole("deimos", from, to)
}

func (f *hubMailFixture) refusedForRole(role string, from, to int) {
	f.t.Helper()
	for minute := from; minute <= to; minute += 5 {
		at := f.start.Add(time.Duration(minute) * time.Minute)
		f.claimedAtRole(role, at)
		machines, err := f.store.ListHubMailMachines(context.Background())
		if err != nil {
			f.t.Fatal(err)
		}
		if err := f.store.RecordHubMailRefusal(context.Background(), machines[0].ID, role, "dialog (no_tui_handle)", at.UTC(), hubMailStallAfter); err != nil {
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
	f.wantNotices("after 20 minutes", 1, "machine m has stopped for deimos:", "dialog (no_tui_handle)")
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

func TestHubMailMultiRoleOneStopsAsking(t *testing.T) {
	f := newHubMailFixtureRoles(t, "deimos", "gm-omp-impl")
	f.claimRole("deimos")
	f.claimRole("gm-omp-impl")

	// gm-omp-impl keeps asking while deimos stops.
	f.claimedAtRole("gm-omp-impl", f.start.Add(16*time.Minute))
	f.check(16 * time.Minute)
	f.wantNotices("one role silent", 1, "deimos has not asked for mail since")

	// gm-omp-impl asking again does not clear the report while deimos is still silent.
	f.claimedAtRole("gm-omp-impl", f.start.Add(20*time.Minute))
	f.check(20 * time.Minute)
	f.wantNotices("still silent", 1)

	// Once deimos asks again too, the closing notice goes out.
	f.claimedAtRole("deimos", f.start.Add(25*time.Minute))
	f.claimedAtRole("gm-omp-impl", f.start.Add(25*time.Minute))
	f.check(25 * time.Minute)
	f.wantNotices("both ask again", 2, "works again")
}

// A role that left the machine stays reported once there and does not hide a
// later stall of the remaining roles, even within 24 hours (#3370).
func TestHubMailRoleThatLeftTheMachineIsNoLongerJudged(t *testing.T) {
	f := newHubMailFixtureRoles(t, "deimos", "gm-omp-impl")
	f.claimRole("deimos")
	f.claimRole("gm-omp-impl")
	f.claimedAtRole("gm-omp-impl", f.start.Add(16*time.Minute))
	f.check(16 * time.Minute)
	f.wantNotices("one role silent", 1, "has stopped for deimos:")

	// The remaining role stops within 24 hours: still reported on its own.
	f.claimedAtRole("gm-omp-impl", f.start.Add(time.Hour))
	f.check(time.Hour + 16*time.Minute)
	f.wantNotices("remaining role silent within 24h", 2, "has stopped for gm-omp-impl:")

	// When the remaining role returns, only its own report closes; the retired
	// role stays reported and gets no closing notice even after 24 hours.
	f.claimedAtRole("gm-omp-impl", f.start.Add(2*time.Hour))
	f.check(2 * time.Hour)
	f.wantNotices("remaining role asks again", 3, "machine m (gm-omp-impl) works again.")

	f.claimedAtRole("gm-omp-impl", f.start.Add(25*time.Hour))
	f.check(25 * time.Hour)
	f.wantNotices("retired role stays reported past 24h", 3)
}

// When all roles on a machine stop together, one stall notice names them all;
// when one recovers (even after >24h), only its own report closes and goes to
// its own parent and the watcher, while the still-down role stays reported
// until it asks again (#3370).
func TestHubMailAllRolesStopTogetherAndPartialRecovery(t *testing.T) {
	f := newHubMailFixtureRoles(t, "deimos", "gm-omp-impl")
	// Give gm-omp-impl a distinct parent ("owner") from deimos ("gitmoot") so
	// we can verify each closing notice goes only to the recovered role's parent.
	file := config.PathsForHome(f.home).ConfigFile
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(raw), "[org.roles.\"gm-omp-impl\"]\nparent=\"gitmoot\"", "[org.roles.\"gm-omp-impl\"]\nparent=\"owner\"", 1)
	if !strings.Contains(text, "[org.roles.\"gm-omp-impl\"]\nparent=\"owner\"") {
		t.Fatalf("org fixture changed:\n%s", raw)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	f.claimRole("deimos")
	f.claimRole("gm-omp-impl")

	// Both roles stop together: ONE notice naming both goes to gitmoot, owner and jarvis.
	f.check(16 * time.Minute)
	for _, recipient := range []string{"gitmoot", "owner", "jarvis"} {
		got := f.notices(recipient)
		if len(got) != 1 || !strings.Contains(got[0], "has stopped for deimos, gm-omp-impl:") {
			t.Fatalf("both stopped: %s notices = %q", recipient, got)
		}
	}

	// After an outage > 24h, only gm-omp-impl returns: only its report closes,
	// and only its parent (owner) and the watcher (jarvis) are told.
	f.claimedAtRole("gm-omp-impl", f.start.Add(25*time.Hour))
	f.check(25 * time.Hour)
	for _, recipient := range []string{"owner", "jarvis"} {
		got := f.notices(recipient)
		if len(got) != 2 || !strings.Contains(got[0], "machine m (gm-omp-impl) works again.") {
			t.Fatalf("gm-omp-impl recovered: %s notices = %q", recipient, got)
		}
	}
	if got := f.notices("gitmoot"); len(got) != 1 {
		t.Fatalf("deimos parent told of gm-omp-impl recovery: %q", got)
	}

	// While gm-omp-impl stays healthy, deimos's report remains open and closes
	// only when deimos itself asks again (telling gitmoot and jarvis, not owner).
	f.claimedAtRole("gm-omp-impl", f.start.Add(25*time.Hour+30*time.Minute))
	f.check(25*time.Hour + 30*time.Minute)
	if got := f.notices("gitmoot"); len(got) != 1 {
		t.Fatalf("deimos still down: gitmoot notices = %q", got)
	}
	f.claimedAtRole("deimos", f.start.Add(26*time.Hour))
	f.claimedAtRole("gm-omp-impl", f.start.Add(26*time.Hour))
	f.check(26 * time.Hour)
	for _, want := range []struct {
		recipient string
		count     int
		contains  string
	}{
		{"gitmoot", 2, "machine m (deimos) works again."},
		{"jarvis", 3, "machine m (deimos) works again."},
		{"owner", 2, "machine m (gm-omp-impl) works again."},
	} {
		got := f.notices(want.recipient)
		if len(got) != want.count || !strings.Contains(got[0], want.contains) {
			t.Fatalf("deimos recovered: %s has %d notices (%q), want %d with %q", want.recipient, len(got), got, want.count, want.contains)
		}
	}

	// If both stop together again and both ask again in the same pass, ONE
	// recovery notice names both roles.
	f.check(26*time.Hour + 16*time.Minute)
	f.claimedAtRole("deimos", f.start.Add(27*time.Hour))
	f.claimedAtRole("gm-omp-impl", f.start.Add(27*time.Hour))
	f.check(27 * time.Hour)
	for _, want := range []struct {
		recipient string
		count     int
	}{
		{"gitmoot", 4},
		{"owner", 4},
		{"jarvis", 5},
	} {
		got := f.notices(want.recipient)
		if len(got) != want.count || !strings.Contains(got[0], "machine m (deimos, gm-omp-impl) works again.") {
			t.Fatalf("both recovered together: %s has %d notices (%q), want %d", want.recipient, len(got), got, want.count)
		}
	}
}

// A stuck role's parent on the same machine gets its mail, so it is told; the
// stuck role itself is not.
func TestHubMailNoticeTellsAHealthyParentOnTheSameMachine(t *testing.T) {
	f := newHubMailFixtureRoles(t, "deimos", "gitmoot")
	f.claimRole("deimos")
	f.claimRole("gitmoot")
	f.claimedAtRole("gitmoot", f.start.Add(16*time.Minute))
	f.check(16 * time.Minute)
	f.wantNotices("deimos silent", 1, "has stopped for deimos:")
}

func TestHubMailMultiRoleOneRefusesWhileOtherDelivers(t *testing.T) {
	f := newHubMailFixtureRoles(t, "deimos", "gm-omp-impl")
	f.claimRole("deimos")
	f.claimRole("gm-omp-impl")

	// deimos refuses for >15m while gm-omp-impl delivers a message.
	f.refusedForRole("deimos", 0, 20)
	sendTestMessage(t, f.home, "gm-omp-nag", "gm-omp-impl", "Healthy role mail.")
	f.finishRole("gm-omp-impl", "delivered", "")
	f.claimedAtRole("gm-omp-impl", f.start.Add(20*time.Minute))
	f.check(20 * time.Minute)
	f.wantNotices("one role refuses", 1, "deimos", "dialog (no_tui_handle)")

	// Another delivery on the healthy role does not end the report.
	sendTestMessage(t, f.home, "gm-omp-nag", "gm-omp-impl", "More healthy mail.")
	f.finishRole("gm-omp-impl", "delivered", "")
	f.claimedAtRole("deimos", f.start.Add(25*time.Minute))
	f.claimedAtRole("gm-omp-impl", f.start.Add(25*time.Minute))
	f.check(25 * time.Minute)
	f.wantNotices("only healthy role delivered", 1)

	// A delivery on the refusing role clears its run and closes the report.
	sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Recovery mail.")
	f.finishRole("deimos", "delivered", "")
	f.claimedAtRole("deimos", f.start.Add(30*time.Minute))
	f.claimedAtRole("gm-omp-impl", f.start.Add(30*time.Minute))
	f.check(30 * time.Minute)
	f.wantNotices("refusing role delivered", 2, "works again")
}

// A machine reported for silence that comes back, refuses briefly, and then
// has nothing to claim stays reported until a delivery proves it works again.
func TestHubMailSilenceThenShortRefusalStaysReportedUntilDelivery(t *testing.T) {
	f := newHubMailFixture(t)
	hubOMPClaim(t, f.client, f.base)
	f.check(16 * time.Minute)
	f.wantNotices("silent", 1, "has not asked for mail since")

	// Returns and refuses a single message through the hub endpoint.
	refused := wakeOutboxIDForMessage(t, f.home, "deimos", sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Refused once."))
	f.finish("deferred", "dialog")
	if _, err := f.store.SupersedePendingWakeRows(context.Background(), "deimos", []int64{refused}, "cleared for test", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if claimed := hubOMPClaim(t, f.client, f.base); len(claimed) != 0 {
		t.Fatalf("claimed = %+v, want empty", claimed)
	}

	// Keeps asking with nothing to claim well past hubMailStallAfter: still reported.
	f.checkAsking(40)
	f.wantNotices("after short refusal and nothing to claim", 1)
	f.checkAsking(60)
	f.wantNotices("still no delivery", 1)

	// Only a real delivery closes the report.
	sendTestMessage(t, f.home, "gm-omp-nag", "deimos", "Delivered at last.")
	f.finish("delivered", "")
	f.checkAsking(61)
	f.wantNotices("delivered", 2, "works again")
}

// Revoking and re-enrolling a reported machine carries over each role's open
// report so the new certificate triggers the closing notice only for the
// reported role.
func TestHubMailReenrolledMachineGetsClosingNotice(t *testing.T) {
	f := newHubMailFixtureRoles(t, "deimos", "gm-omp-impl")
	f.claimRole("deimos")
	f.claimRole("gm-omp-impl")
	f.claimedAtRole("gm-omp-impl", f.start.Add(16*time.Minute))
	f.check(16 * time.Minute)
	f.wantNotices("deimos silent", 1, "has stopped for deimos:")

	if code, _, diag := hubCLI(t, f.home, "machine", "revoke", "m"); code != 0 {
		t.Fatalf("machine revoke exit=%d: %s", code, diag)
	}
	certs := filepath.Join(t.TempDir(), "m2")
	if code, _, diag := hubCLI(t, f.home, "machine", "add", "m", "--role", "deimos", "--role", "gm-omp-impl", "--out", certs); code != 0 {
		t.Fatalf("machine re-add exit=%d: %s", code, diag)
	}
	client2 := hubTestClient(t, certs, "m")
	if status, body := hubCall(t, client2, http.MethodPost, f.base+"/v1/notifications/omp/claim", "gm-omp-impl", `{}`); status != http.StatusOK {
		t.Fatalf("omp claim gm-omp-impl: %d %s", status, body)
	}
	f.check(time.Minute)
	f.wantNotices("healthy role re-enrolled and asks", 1)

	if status, body := hubCall(t, client2, http.MethodPost, f.base+"/v1/notifications/omp/claim", "deimos", `{}`); status != http.StatusOK {
		t.Fatalf("omp claim deimos: %d %s", status, body)
	}
	f.check(time.Minute)
	f.wantNotices("reported role re-enrolled and asks again", 2, "machine m (deimos) works again.")
}

func TestClientDeliverRefusesAnIntervalTheHubWouldReport(t *testing.T) {
	var stdout, stderr strings.Builder
	want := clientDeliverMaxInterval.String()
	if code := runClient([]string{"deliver", "--interval", "6m", "--home", t.TempDir()}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), want) {
		t.Fatalf("exit %d, stderr %q, want %q", code, stderr.String(), want)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runClient([]string{"deliver", "--help"}, &stdout, &stderr); code != 0 || !strings.Contains(stderr.String(), want) {
		t.Fatalf("help exit %d, stderr %q, want %q", code, stderr.String(), want)
	}
}

// A parent that moved elsewhere keeps an open report on its old machine. It is
// still told when a role it leads stops there.
func TestHubMailNoticeTellsAParentThatLeftTheMachine(t *testing.T) {
	f := newHubMailFixtureRoles(t, "deimos", "gitmoot")
	f.claimRole("deimos")
	f.claimRole("gitmoot")
	f.claimedAtRole("deimos", f.start.Add(16*time.Minute))
	f.check(16 * time.Minute)
	if got := f.notices("gitmoot"); len(got) != 0 {
		t.Fatalf("gitmoot was told about its own mail: %q", got)
	}
	f.check(32 * time.Minute)
	if got := f.notices("gitmoot"); len(got) != 1 || !strings.Contains(got[0], "has stopped for deimos:") {
		t.Fatalf("notices to the parent = %q, want one about deimos", got)
	}
}
