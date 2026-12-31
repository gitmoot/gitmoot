package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/hub"
	"github.com/gitmoot/gitmoot/internal/org"
)

// clientTestHome registers machine NAME for role on the hub home and returns a
// separate client home whose [client] points at a running hub.
func clientTestHome(t *testing.T, hubHome, name, role, agent string) (string, string) {
	t.Helper()
	certs := filepath.Join(t.TempDir(), "certs")
	if code, _, diag := hubCLI(t, hubHome, "machine", "add", name, "--role", role, "--out", certs); code != 0 {
		t.Fatalf("machine add exit=%d: %s", code, diag)
	}
	base := hubTestServer(t, hubHome)
	clientHome := t.TempDir()
	paths := config.PathsForHome(clientHome)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("[client]\nhub = %q\ncerts = %q\nname = %q\n", base, certs, name)
	if agent != "" {
		body += fmt.Sprintf("agent = %q\n", agent)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return clientHome, base
}

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, diag bytes.Buffer
	code := Run(args, &out, &diag)
	return code, out.String(), diag.String()
}

// The ordinary commands on a client home talk to the hub: a message sent from
// the client arrives on the hub, a reply on the hub reaches the client's
// inbox, and the org brief is the hub's.
func TestClientHomeCommandsUseTheHub(t *testing.T) {
	t.Setenv("GITMOOT_ORG_ROLE", "")
	hubHome := messageTestHome(t)
	clientHome, _ := clientTestHome(t, hubHome, "mac", "gm-omp-nag", "")

	code, out, diag := runCLI(t, "message", "send", "deimos", "sent from the mac", "--home", clientHome, "--json")
	if code != 0 {
		t.Fatalf("client send exit=%d: %s", code, diag)
	}
	var sent messageTestResult
	if err := json.Unmarshal([]byte(out), &sent); err != nil || sent.Sender != "gm-omp-nag" || sent.Recipient != "deimos" {
		t.Fatalf("client send: %+v %v", sent, err)
	}
	var hubInbox []messageTestResult
	if err := json.Unmarshal(messageCLI(t, hubHome, "deimos", "inbox"), &hubInbox); err != nil || len(hubInbox) != 1 || hubInbox[0].ID != sent.ID {
		t.Fatalf("hub inbox = %+v %v", hubInbox, err)
	}
	messageCLI(t, hubHome, "deimos", "reply", fmt.Sprint(sent.ID), "answered on the hub")

	code, out, diag = runCLI(t, "message", "inbox", "--home", clientHome)
	if code != 0 || !strings.Contains(out, "answered on the hub") {
		t.Fatalf("client inbox exit=%d out=%s diag=%s", code, out, diag)
	}
	code, out, diag = runCLI(t, "org", "brief", "--role", "gm-omp-nag", "--home", clientHome, "--json")
	if code != 0 || !strings.Contains(out, `"gm-omp-nag"`) {
		t.Fatalf("client brief exit=%d out=%s diag=%s", code, out, diag)
	}
	if _, err := os.Stat(config.PathsForHome(clientHome).Database); !os.IsNotExist(err) {
		t.Fatalf("the client home grew a local database: %v", err)
	}
}

// A command the hub does not serve refuses on a client home instead of
// answering from an empty local database.
func TestClientHomeRefusesLocalOnlyCommands(t *testing.T) {
	hubHome := messageTestHome(t)
	clientHome, _ := clientTestHome(t, hubHome, "mac", "gm-omp-nag", "")
	code, _, diag := runCLI(t, "pr", "list", "--home", clientHome)
	if code == 0 || !strings.Contains(diag, "hub client") {
		t.Fatalf("pr list on a client home: exit=%d %s", code, diag)
	}
	if _, err := os.Stat(config.PathsForHome(clientHome).Database); !os.IsNotExist(err) {
		t.Fatalf("a refused command created a local database: %v", err)
	}
	code, _, diag = runCLI(t, "review", "request", "--repo", "gitmoot/implementation", "--pr", "7", "--head-sha", strings.Repeat("a", 40),
		"--role", "gm-omp-nag", "--evidence-manifest", "/etc/hostname", "--home", clientHome)
	if code == 0 || !strings.Contains(diag, "not available through the hub: --evidence-manifest") {
		t.Fatalf("host-path flag on a client: exit=%d %s", code, diag)
	}
}

type fakeClientNotifier struct {
	found      bool
	hibernated bool
	delivered  bool
	deferred   string
	prompts    []string
	notices    []cockpit.Notification
}

func (f *fakeClientNotifier) ResolveNotificationTarget(context.Context, string) (cockpit.NotificationTarget, bool) {
	return cockpit.NotificationTarget{Kind: "omp", Hibernated: f.hibernated}, f.found
}

func (f *fakeClientNotifier) AgentNotify(_ context.Context, _ cockpit.NotificationTarget, notice cockpit.Notification) (bool, bool, error) {
	f.prompts = append(f.prompts, notice.Prompt)
	f.notices = append(f.notices, notice)
	if f.deferred != "" {
		return false, false, &cockpit.NotificationDeferred{Reason: f.deferred}
	}
	return f.delivered, !f.delivered, nil
}

// The omp loop hands each claimed message to the local add-on and reports the
// outcome the add-on gave: refused goes back to pending, admitted is
// delivered with this machine's receipt.
func TestClientDeliverOnceReportsTheAddOnsOutcome(t *testing.T) {
	withOrgProvider(t, nil)
	hubHome := messageTestHome(t)
	first := sendTestMessage(t, hubHome, "gm-omp-nag", "deimos", "Check the release.")
	clientHome, _ := clientTestHome(t, hubHome, "mac", "deimos", "mac-studio")
	client, cfg, ok, err := hubClientFor(clientHome)
	if err != nil || !ok {
		t.Fatalf("hub client: ok=%t %v", ok, err)
	}
	defer client.Close()
	var out bytes.Buffer

	refusing := &fakeClientNotifier{found: true, deferred: "omp inbox add-on not listening"}
	if err := clientDeliverOnce(context.Background(), client, refusing, cfg, defaultClientMaxAge, &out); err != nil {
		t.Fatal(err)
	}
	if len(refusing.prompts) != 1 || !strings.Contains(refusing.prompts[0], fmt.Sprintf("gitmoot message show %d", first)) {
		t.Fatalf("prompts = %q", refusing.prompts)
	}
	if got := turnHookWakeReceipts(t, hubHome, "deimos")[fmt.Sprint(first)]; !strings.HasPrefix(got, "pending|") {
		t.Fatalf("after a refusal: %q, want pending", got)
	}

	admitting := &fakeClientNotifier{found: true, delivered: true}
	if err := clientDeliverOnce(context.Background(), client, admitting, cfg, defaultClientMaxAge, &out); err != nil {
		t.Fatal(err)
	}
	if got := turnHookWakeReceipts(t, hubHome, "deimos")[fmt.Sprint(first)]; got != "delivered|omp-client:mac" {
		t.Fatalf("after admission: %q", got)
	}
	if err := clientDeliverOnce(context.Background(), client, admitting, cfg, defaultClientMaxAge, &out); err != nil || len(admitting.prompts) != 1 {
		t.Fatalf("a delivered message was sent again: %d prompts, %v", len(admitting.prompts), err)
	}

	// Unknown outcome: the add-on may have shown it, so it is never resent.
	second := sendTestMessage(t, hubHome, "gm-omp-nag", "deimos", "Second: confirm the deploy window.")
	unsure := &fakeClientNotifier{found: true}
	if err := clientDeliverOnce(context.Background(), client, unsure, cfg, defaultClientMaxAge, &out); err != nil || len(unsure.prompts) != 1 {
		t.Fatalf("uncertain pass: %d prompts, %v", len(unsure.prompts), err)
	}
	if got := turnHookWakeReceipts(t, hubHome, "deimos")[fmt.Sprint(second)]; !strings.HasPrefix(got, "attempted|") {
		t.Fatalf("after an unknown outcome: %q, want attempted", got)
	}
	if err := clientDeliverOnce(context.Background(), client, admitting, cfg, defaultClientMaxAge, &out); err != nil || len(admitting.prompts) != 1 {
		t.Fatalf("an unknown-outcome message was resent: %d prompts, %v", len(admitting.prompts), err)
	}
}

// A client takes its role from the hub (the machine's only role) when no
// local role signal exists: the turn hook, org brief and review request all
// reach the hub instead of refusing locally (#2717 review).
func TestClientRoleDefaultsReachTheHub(t *testing.T) {
	t.Setenv("GITMOOT_ORG_ROLE", "")
	t.Setenv("HERDR_PANE_ID", "")
	hubHome := messageTestHome(t)
	sendTestMessage(t, hubHome, "gm-omp-nag", "deimos", "Mail for the remote seat.")
	clientHome, _ := clientTestHome(t, hubHome, "mac", "deimos", "")

	code, out, diag := runCLI(t, "org", "brief", "--home", clientHome, "--json")
	if code != 0 || !strings.Contains(out, `"deimos"`) {
		t.Fatalf("org brief without --role: exit=%d out=%s diag=%s", code, out, diag)
	}
	output, err := claimTurnHookNotifications(turnHookRequest{runtime: "claude", event: "UserPromptSubmit", home: clientHome}, turnHookStdin{}, nil, io.Discard)
	if err != nil || output == nil || output.HookSpecificOutput == nil || !strings.Contains(output.HookSpecificOutput.AdditionalContext, "Mail for the remote seat.") {
		t.Fatalf("hook without a local role: %+v %v", output, err)
	}
	// No --role and no --head: the request reaches the hub (which then needs
	// GitHub to resolve the head) instead of a local refusal or a 400 on the
	// missing head.
	code, _, diag = runCLI(t, "review", "request", "--repo", "gitmoot/implementation", "--pr", "7", "--home", clientHome)
	if code == 0 || strings.Contains(diag, "set --role") || strings.Contains(diag, "40-character") || !strings.Contains(diag, "hub:") {
		t.Fatalf("review request without --role/--head: exit=%d %s", code, diag)
	}
}

// pr show with an owner/repo#N ref reaches the hub's task handler: the ref
// travels in the query, because the hub refuses any escaped path (#2718).
func TestClientPRShowRefWithSlashAndHashReachesTheHub(t *testing.T) {
	hubHome := messageTestHome(t)
	clientHome, _ := clientTestHome(t, hubHome, "mac", "gm-omp-impl", "")
	code, _, diag := runCLI(t, "pr", "show", "gitmoot/implementation#7", "--home", clientHome)
	if code == 0 || !strings.Contains(diag, "not found") || strings.Contains(diag, "escape") || strings.Contains(diag, "HTTP 400") {
		t.Fatalf("pr show owner/repo#N through the hub: exit=%d %s", code, diag)
	}
}

// client whoami reports the certificate the hub knows (same fingerprint and
// expiry as hub_machines), the role, roles and allow list; with the hub gone
// it still shows the certificate and exits 1 (#2710).
func TestClientWhoamiReportsCertificateRoleAndAllow(t *testing.T) {
	t.Setenv("GITMOOT_ORG_ROLE", "")
	hubHome := messageTestHome(t)
	clientHome, _ := clientTestHome(t, hubHome, "mac", "deimos", "")
	code, out, diag := runCLI(t, "client", "whoami", "--json", "--home", clientHome)
	if code != 0 {
		t.Fatalf("whoami exit=%d out=%s diag=%s", code, out, diag)
	}
	var got clientWhoami
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	_, list, _ := hubCLI(t, hubHome, "machine", "ls", "--json")
	var machines []hubMachineJSON
	if err := json.Unmarshal([]byte(list), &machines); err != nil || len(machines) != 1 {
		t.Fatalf("machines = %s %v", list, err)
	}
	if !got.Reachable || got.Machine != "mac" || got.Role != "deimos" || got.Fingerprint != machines[0].Fingerprint ||
		got.NotAfter != machines[0].ExpiresAt || strings.Join(got.Allow, ",") != strings.Join(config.HubGroups, ",") {
		t.Fatalf("whoami = %+v, hub machine = %+v", got, machines[0])
	}
	if code, _, _ := hubCLI(t, hubHome, "machine", "revoke", "mac"); code != 0 {
		t.Fatal("revoke")
	}
	code, out, _ = runCLI(t, "client", "whoami", "--home", clientHome)
	if code != 1 || !strings.Contains(out, "fingerprint "+machines[0].Fingerprint) || !strings.Contains(out, "hub answer   none") || !strings.Contains(out, "HTTP 403") {
		t.Fatalf("whoami after revoke: exit=%d %s", code, out)
	}
}

// A notification that waited past --max-age is retired on the hub, not handed
// to the agent; a recent one is delivered; with --max-age 0 every waiting one
// is delivered (#2725: the Mac Studio's loop restarted after 16h down).
func TestClientDeliverRetiresMailOlderThanMaxAge(t *testing.T) {
	withOrgProvider(t, nil)
	hubHome := messageTestHome(t)
	old := sendTestMessage(t, hubHome, "gm-omp-nag", "deimos", "Two days old: run the cleanup.")
	recent := sendTestMessage(t, hubHome, "jarvis", "deimos", "Five minutes old: please look.")
	backdateWake(t, hubHome, "deimos", old, 48*time.Hour)
	backdateWake(t, hubHome, "deimos", recent, 5*time.Minute)
	clientHome, _ := clientTestHome(t, hubHome, "mac", "deimos", "mac-studio")
	client, cfg, ok, err := hubClientFor(clientHome)
	if err != nil || !ok {
		t.Fatalf("hub client: ok=%t %v", ok, err)
	}
	defer client.Close()
	var out bytes.Buffer
	admitting := &fakeClientNotifier{found: true, delivered: true}
	if err := clientDeliverOnce(context.Background(), client, admitting, cfg, defaultClientMaxAge, &out); err != nil {
		t.Fatal(err)
	}
	if len(admitting.prompts) != 1 || !strings.Contains(admitting.prompts[0], fmt.Sprintf("gitmoot message show %d", recent)) {
		t.Fatalf("prompts = %q, want only message %d", admitting.prompts, recent)
	}
	if !strings.Contains(out.String(), "retired 1 notifications that waited longer than 24h0m0s") {
		t.Fatalf("output = %q", out.String())
	}
	receipts := turnHookWakeReceipts(t, hubHome, "deimos")
	if got := receipts[fmt.Sprint(old)]; !strings.HasPrefix(got, "superseded|not delivered: waited longer than 24h0m0s before a client claimed it (client mac)") {
		t.Fatalf("old notification = %q", got)
	}
	if got := receipts[fmt.Sprint(recent)]; got != "delivered|omp-client:mac" {
		t.Fatalf("recent notification = %q", got)
	}
	var inbox []messageTestResult
	if err := json.Unmarshal(messageCLI(t, hubHome, "deimos", "inbox"), &inbox); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, message := range inbox {
		found = found || message.ID == old
	}
	if !found {
		t.Fatal("the retired message is no longer in the inbox")
	}

	// --max-age 0: the guard is off, and an old notification is delivered.
	older := sendTestMessage(t, hubHome, "gm-omp-nag", "deimos", "Also old.")
	backdateWake(t, hubHome, "deimos", older, 48*time.Hour)
	unguarded := &fakeClientNotifier{found: true, delivered: true}
	if err := clientDeliverOnce(context.Background(), client, unguarded, cfg, 0, &out); err != nil || len(unguarded.prompts) != 1 {
		t.Fatalf("--max-age 0: %d prompts, %v", len(unguarded.prompts), err)
	}
}

// backdateWake moves the created_at of message's wake row for role back by
// age, in the column's own format.
func backdateWake(t *testing.T, home, role string, message int64, age time.Duration) {
	t.Helper()
	raw, err := sql.Open("sqlite", config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	stamp := time.Now().UTC().Add(-age).Format("2006-01-02T15:04:05.000Z")
	result, err := raw.Exec(`UPDATE wake_outbox SET created_at = ? WHERE target_role = ? AND source_id = ?`, stamp, role, fmt.Sprint(message))
	if err != nil {
		t.Fatal(err)
	}
	if changed, _ := result.RowsAffected(); changed != 1 {
		t.Fatalf("backdate message %d: %d rows", message, changed)
	}
}

func TestClientDeliverOnceHandoffIdleVsBusy(t *testing.T) {
	t.Setenv("GITMOOT_ORG_ROLE", "")
	hubHome := messageTestHome(t)
	_, reminder := queueTestHandoffReminder(t, hubHome, "jarvis", "deimos", "Check remote build.")
	clientHome, _ := clientTestHome(t, hubHome, "mac", "deimos", "mac-studio")
	client, cfg, ok, err := hubClientFor(clientHome)
	if err != nil || !ok {
		t.Fatalf("hub client: ok=%t %v", ok, err)
	}
	defer client.Close()
	var out bytes.Buffer

	originalProvider := newOrgProvider
	t.Cleanup(func() { newOrgProvider = originalProvider })
	var probedRoles []config.OrgRole
	setProvider := func(provider org.Provider) {
		probedRoles = nil
		newOrgProvider = func(roles []config.OrgRole) org.Provider {
			probedRoles = append([]config.OrgRole(nil), roles...)
			return provider
		}
	}

	// Missing target fails closed before probing provider.
	setProvider(orgFixtureProvider{snapshot: org.Snapshot{States: map[string]org.RoleLiveState{"client": {State: org.StateIdle}}}})
	missing := &fakeClientNotifier{found: false, delivered: true}
	if err := clientDeliverOnce(context.Background(), client, missing, cfg, defaultClientMaxAge, &out); err != nil {
		t.Fatal(err)
	}
	if len(probedRoles) != 0 || len(missing.prompts) != 0 {
		t.Fatalf("missing target probed=%+v prompts=%+v, want none", probedRoles, missing.prompts)
	}
	if got := turnHookWakeReceipts(t, hubHome, "deimos")[fmt.Sprint(reminder)]; !strings.HasPrefix(got, "pending|") {
		t.Fatalf("after missing-target pass: %q, want pending", got)
	}

	// Hibernated target fails closed before probing provider.
	setProvider(orgFixtureProvider{snapshot: org.Snapshot{States: map[string]org.RoleLiveState{"client": {State: org.StateIdle}}}})
	hibernated := &fakeClientNotifier{found: true, hibernated: true, delivered: true}
	if err := clientDeliverOnce(context.Background(), client, hibernated, cfg, defaultClientMaxAge, &out); err != nil {
		t.Fatal(err)
	}
	if len(probedRoles) != 0 || len(hibernated.prompts) != 0 {
		t.Fatalf("hibernated target probed=%+v prompts=%+v, want none", probedRoles, hibernated.prompts)
	}
	if got := turnHookWakeReceipts(t, hubHome, "deimos")[fmt.Sprint(reminder)]; !strings.HasPrefix(got, "pending|") {
		t.Fatalf("after hibernated pass: %q, want pending", got)
	}

	// Provider error, unknown state and busy state all fail closed.
	for _, tc := range []struct {
		name     string
		provider org.Provider
	}{
		{name: "error", provider: orgFixtureProvider{err: errors.New("herdr unavailable")}},
		{name: "unknown", provider: orgFixtureProvider{snapshot: org.Snapshot{States: map[string]org.RoleLiveState{"client": {State: org.StateUnknown}}}}},
		{name: "busy", provider: orgFixtureProvider{snapshot: org.Snapshot{States: map[string]org.RoleLiveState{"client": {State: org.StateWorking}}}}},
	} {
		setProvider(tc.provider)
		notifier := &fakeClientNotifier{found: true, delivered: true}
		if err := clientDeliverOnce(context.Background(), client, notifier, cfg, defaultClientMaxAge, &out); err != nil {
			t.Fatalf("%s pass: %v", tc.name, err)
		}
		if len(probedRoles) != 1 || probedRoles[0].Name != "client" || probedRoles[0].Pane != "agent:mac-studio" {
			t.Fatalf("%s pass probed roles = %+v", tc.name, probedRoles)
		}
		if len(notifier.prompts) != 0 {
			t.Fatalf("%s client delivered handoff reminder: %+v", tc.name, notifier.prompts)
		}
		if got := turnHookWakeReceipts(t, hubHome, "deimos")[fmt.Sprint(reminder)]; !strings.HasPrefix(got, "pending|") {
			t.Fatalf("after %s pass: %q, want pending", tc.name, got)
		}
	}

	// Verified idle probes the real org provider and delivers the reminder.
	setProvider(orgFixtureProvider{snapshot: org.Snapshot{States: map[string]org.RoleLiveState{"client": {State: org.StateIdle}}}})
	idle := &fakeClientNotifier{found: true, delivered: true}
	if err := clientDeliverOnce(context.Background(), client, idle, cfg, defaultClientMaxAge, &out); err != nil {
		t.Fatal(err)
	}
	if len(probedRoles) != 1 || probedRoles[0].Name != "client" || probedRoles[0].Pane != "agent:mac-studio" {
		t.Fatalf("idle pass probed roles = %+v", probedRoles)
	}
	if len(idle.notices) != 1 || !idle.notices[0].IdleOnly || !strings.Contains(idle.notices[0].Prompt, fmt.Sprintf("gitmoot message show %d", reminder)) {
		t.Fatalf("idle client notices = %+v, want 1 IdleOnly notice for %d", idle.notices, reminder)
	}
	if got := turnHookWakeReceipts(t, hubHome, "deimos")[fmt.Sprint(reminder)]; got != "delivered|omp-client:mac" {
		t.Fatalf("after idle delivery: %q", got)
	}
}

// An upgraded client whose local omp agent is verified idle still receives
// ordinary mail from an older hub whose claim endpoint rejects unknown JSON
// body fields and ignores query parameters.
func TestClientDeliverOnceIdleClientWorksWithLegacyStrictHub(t *testing.T) {
	t.Setenv("GITMOOT_ORG_ROLE", "")
	hubHome := messageTestHome(t)
	ordinary := sendTestMessage(t, hubHome, "gm-omp-nag", "deimos", "Ordinary mail from legacy hub.")
	_, reminder := queueTestHandoffReminder(t, hubHome, "jarvis", "deimos", "Handoff reminder.")

	certs := filepath.Join(t.TempDir(), "certs")
	if code, _, diag := hubCLI(t, hubHome, "machine", "add", "mac", "--role", "deimos", "--out", certs); code != 0 {
		t.Fatalf("machine add exit=%d: %s", code, diag)
	}

	paths := config.PathsForHome(hubHome)
	authority, err := hub.LoadOrCreateAuthority(hub.Dir(paths.Home))
	if err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	api := hubAPI(hubHome, paths, store)
	var seenQuery string
	legacyStrict := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/notifications/omp/claim" {
			raw, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				hub.WriteError(w, http.StatusBadRequest, readErr.Error())
				return
			}
			var body struct {
				MaxAgeSeconds int64 `json:"max_age_seconds"`
			}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if decErr := dec.Decode(&body); decErr != nil {
				hub.WriteError(w, http.StatusBadRequest, fmt.Sprintf("request body: %v", decErr))
				return
			}
			seenQuery = r.URL.RawQuery
			r2 := r.Clone(r.Context())
			r2.URL.RawQuery = ""
			r2.Body = io.NopCloser(bytes.NewReader(raw))
			api.ServeHTTP(w, r2)
			return
		}
		api.ServeHTTP(w, r)
	})
	handler := hub.Authenticate(store.ActiveHubMachineByFingerprint, time.Now,
		[]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		hubAllow(config.HubConfig{Allow: config.HubGroups}, legacyStrict))
	server, err := hub.Serve(listener, authority, []string{"127.0.0.1"}, handler)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)

	clientHome := t.TempDir()
	clientPaths := config.PathsForHome(clientHome)
	if err := os.MkdirAll(filepath.Dir(clientPaths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgBody := fmt.Sprintf("[client]\nhub = %q\ncerts = %q\nname = %q\nagent = %q\n", "https://"+server.Addr().String(), certs, "mac", "mac-studio")
	if err := os.WriteFile(clientPaths.ConfigFile, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	client, cfg, ok, err := hubClientFor(clientHome)
	if err != nil || !ok {
		t.Fatalf("hub client: ok=%t %v", ok, err)
	}
	defer client.Close()

	withOrgProvider(t, orgFixtureProvider{snapshot: org.Snapshot{States: map[string]org.RoleLiveState{"client": {State: org.StateIdle}}}})
	var out bytes.Buffer
	notifier := &fakeClientNotifier{found: true, delivered: true}
	if err := clientDeliverOnce(context.Background(), client, notifier, cfg, defaultClientMaxAge, &out); err != nil {
		t.Fatalf("idle client against legacy strict hub: %v", err)
	}
	if seenQuery != "idle=1" {
		t.Fatalf("claim query = %q, want idle=1", seenQuery)
	}
	if len(notifier.prompts) != 1 || !strings.Contains(notifier.prompts[0], fmt.Sprintf("gitmoot message show %d", ordinary)) {
		t.Fatalf("prompts = %+v, want only ordinary message %d", notifier.prompts, ordinary)
	}
	receipts := turnHookWakeReceipts(t, hubHome, "deimos")
	if got := receipts[fmt.Sprint(ordinary)]; got != "delivered|omp-client:mac" {
		t.Fatalf("ordinary mail receipt = %q, want delivered|omp-client:mac", got)
	}
	if got := receipts[fmt.Sprint(reminder)]; !strings.HasPrefix(got, "pending|") {
		t.Fatalf("handoff reminder receipt = %q, want pending on legacy hub", got)
	}
}
