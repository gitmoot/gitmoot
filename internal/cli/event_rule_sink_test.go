package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/org"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

type fakeEventWake struct {
	availableCalls int
	promptCalls    int
	pane           string
	prompt         string
	panes          []string
	prompts        []string
	pendingIDs     []int64
	labelToPane    map[string]string
	stalled        bool
	promptErr      error
	oddNonDelivery bool
	onPrompt       func() error
	unavailable    bool
}

func (f *fakeEventWake) Available(context.Context) bool {
	f.availableCalls++
	return !f.unavailable
}

func (f *fakeEventWake) AgentNotify(_ context.Context, target cockpit.NotificationTarget, notice cockpit.Notification) (bool, bool, error) {
	prompt := notice.Prompt
	f.pendingIDs = append(f.pendingIDs, notice.PendingDirectiveID)
	f.promptCalls++
	f.pane, f.prompt = target.Selector, prompt
	f.panes = append(f.panes, target.Selector)
	f.prompts = append(f.prompts, prompt)
	if f.onPrompt != nil {
		if err := f.onPrompt(); err != nil {
			return false, false, err
		}
	}
	if f.stalled {
		return false, true, nil
	}
	if f.promptErr != nil {
		return false, false, f.promptErr
	}
	if f.oddNonDelivery {
		return false, false, nil
	}
	return true, false, nil
}

func (f *fakeEventWake) ResolveNotificationTarget(_ context.Context, label string) (cockpit.NotificationTarget, bool) {
	pane, ok := f.labelToPane[label]
	if !ok && strings.Contains(label, ":") {
		return cockpit.NotificationTarget{Selector: label}, true
	}
	return cockpit.NotificationTarget{Selector: pane}, ok
}

func TestClassifyEventRuleKinds(t *testing.T) {
	tests := []struct {
		name  string
		event events.Event
		want  []string
	}{
		{name: "escalation", event: events.Event{Type: events.EventJobNeedsAttention, Cause: "escalation"}, want: []string{"escalation"}},
		{name: "attention", event: events.Event{Type: events.EventJobNeedsAttention, Cause: "ask_gate"}, want: []string{"attention"}},
		{name: "merge guard", event: events.Event{Type: events.EventJobBlocked, Cause: "merge_guard"}, want: []string{"guard"}},
		{name: "permission guard", event: events.Event{Type: events.EventJobBlocked, Cause: "permission_guard"}, want: []string{"guard"}},
		{name: "blocked since only", event: events.Event{Type: events.EventJobBlocked, Cause: "blocked_since"}, want: []string{"blocked"}},
		{name: "pane input pending", event: events.Event{Type: events.EventOrgInputPending, Cause: "input_pending_since"}, want: []string{"pane_input_pending"}},
		{name: "addressed reply", event: events.Event{Type: events.EventOrgReply, Cause: "addressed_note"}, want: []string{"reply"}},
		{name: "addressed directive", event: events.Event{Type: events.EventOrgDirective, Cause: "addressed_directive"}, want: []string{"directive"}},
		{name: "addressed awaited fact", event: events.Event{Type: events.EventOrgFact, Cause: "awaited_fact_satisfied"}, want: []string{"fact"}},
		{name: "finished terminal", event: events.Event{Type: events.EventJobFinished}, want: []string{"job-terminal"}},
		{name: "failed terminal", event: events.Event{Type: events.EventJobFailed, Cause: "unrelated"}, want: []string{"job-terminal"}},
		{name: "review verdict", event: events.Event{Type: events.EventJobFinished, Cause: events.EventCauseReviewVerdict}, want: []string{"job-terminal", eventRuleKindReviewVerdict}},
		{name: "plain blocked terminal and blocked", event: events.Event{Type: events.EventJobBlocked}, want: []string{"job-terminal", "blocked"}},
		{name: "advance blocked terminal and blocked", event: events.Event{Type: events.EventJobBlocked, Cause: "advance_blocked"}, want: []string{"job-terminal", "blocked"}},
		{name: "unknown blocked cause", event: events.Event{Type: events.EventJobBlocked, Cause: "other"}},
		{name: "unknown attention cause", event: events.Event{Type: events.EventJobNeedsAttention, Cause: "other"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyEventRuleKinds(tt.event); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

func TestJobTerminalAddressedScopeMatchesDispatcherOnly(t *testing.T) {
	author := db.EventRule{WakeRole: "author", Scope: db.EventRuleScopeAddressed}
	other := db.EventRule{WakeRole: "other", Scope: db.EventRuleScopeAddressed}
	observer := db.EventRule{WakeRole: "auditor", Scope: db.EventRuleScopeObserver}
	addressed := events.Event{Type: events.EventJobFinished, Cause: events.EventCauseReviewVerdict, WakeTargetRole: "author"}
	if !eventRuleMatchesAddressee(author, addressed) ||
		eventRuleMatchesAddressee(other, addressed) ||
		!eventRuleMatchesAddressee(observer, addressed) {
		t.Fatal("addressed terminal event did not match author and observer only")
	}
	roleless := events.Event{Type: events.EventJobFinished}
	if eventRuleMatchesAddressee(author, roleless) ||
		eventRuleMatchesAddressee(other, roleless) ||
		!eventRuleMatchesAddressee(observer, roleless) {
		t.Fatal("roleless terminal event did not match observer only")
	}
}

func TestEventRuleAddresseeGateIsKindAgnosticAndObserverExempt(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	configBody := `
[org.roles."owner"]
scope=["*"]
pane="w1:p1"
[org.roles."other"]
parent="owner"
scope=["*"]
pane="w1:p2"
[org.roles."auditor"]
parent="owner"
scope=["*"]
pane="w1:p3"
`
	if err := os.WriteFile(paths.ConfigFile, []byte(configBody), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wake := &fakeEventWake{}
	sink := &eventRuleSink{store: store, home: home, wake: wake}
	rules := []db.EventRule{
		{ID: "target", OnKind: "escalation", WakeRole: "owner", Scope: db.EventRuleScopeAddressed, Enabled: true},
		{ID: "wrong-target", OnKind: "escalation", WakeRole: "other", Scope: db.EventRuleScopeAddressed, Enabled: true},
		{ID: "observer", OnKind: "escalation", WakeRole: "auditor", Scope: db.EventRuleScopeObserver, Enabled: true},
	}
	event := events.Event{
		Type: events.EventJobNeedsAttention, Cause: "escalation",
		JobID: "job-1", WakeTargetRole: "owner",
	}
	if err := sink.evaluateRules(context.Background(), event, rules); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(wake.panes, ","), "w1:p1,w1:p3"; got != want {
		t.Fatalf("woken panes = %q, want %q", got, want)
	}
}

func TestAddresslessBlockedWakeMatchesObserversOnly(t *testing.T) {
	store := daemonWorkerStore(t)
	ctx := context.Background()
	for _, rule := range []db.EventRule{
		{ID: "addressed-uninvolved", OnKind: "blocked", WakeRole: "uninvolved", Scope: db.EventRuleScopeAddressed, Enabled: true},
		{ID: "observer-jarvis", OnKind: "blocked", WakeRole: "jarvis", Scope: db.EventRuleScopeObserver, Enabled: true},
		{ID: "observer-audit", OnKind: "blocked", WakeRole: "audit", Scope: db.EventRuleScopeObserver, Enabled: true},
	} {
		if err := store.AddEventRule(ctx, rule); err != nil {
			t.Fatal(err)
		}
	}

	(&eventRuleSink{store: store}).Emit(ctx, events.Event{
		Type: events.EventJobBlocked, Cause: "blocked_since", JobID: "task-without-owner",
	})

	if got, want := pendingWakeTargetRoles(t, store), []string{"audit", "jarvis"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("address-less blocked wake targets = %v, want observer roles %v", got, want)
	}
}

func TestBlockedWakeTargetsRecordedOrResolvedOwnerPlusObservers(t *testing.T) {
	tests := []struct {
		name           string
		repo           string
		jobRole        string
		wantRoles      []string
		useTerminal    bool
		archiveJobRole bool
	}{
		{name: "terminal uses current recorded workflow role", repo: "gitmoot/gitmoot", jobRole: "lane", useTerminal: true, wantRoles: []string{"jarvis", "lane"}},
		{name: "terminal falls back from removed workflow role", repo: "gitmoot/gitmoot", jobRole: "retired", useTerminal: true, wantRoles: []string{"jarvis", "lane"}},
		{name: "terminal falls back from archived workflow role", repo: "gitmoot/gitmoot", jobRole: "lane", useTerminal: true, archiveJobRole: true, wantRoles: []string{"jarvis", "owner"}},
		{name: "blocked-since resolves repo owner", repo: "gitmoot/gitmoot", wantRoles: []string{"jarvis", "lane"}},
		{name: "repo without owner is observers only", repo: "unknown/repo", wantRoles: []string{"jarvis"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			paths := config.PathsForHome(home)
			if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
				t.Fatal(err)
			}
			const orgConfig = `
[org.roles."owner"]
scope=["gitmoot/*", "other/*", "oversight/*"]
pane="w1:p1"
[org.roles."lane"]
parent="owner"
scope=["gitmoot/gitmoot"]
pane="w1:p2"
[org.roles."other"]
parent="owner"
scope=["other/*"]
pane="w1:p3"
[org.roles."jarvis"]
parent="owner"
scope=["oversight/*"]
pane="w1:p4"
`
			if err := os.WriteFile(paths.ConfigFile, []byte(orgConfig), 0o600); err != nil {
				t.Fatal(err)
			}
			store, err := dbtest.Open(t, paths.Database)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx := context.Background()
			for _, rule := range []db.EventRule{
				{ID: "addressed-lane", OnKind: "blocked", WakeRole: "lane", Scope: db.EventRuleScopeAddressed, Enabled: true},
				{ID: "addressed-owner", OnKind: "blocked", WakeRole: "owner", Scope: db.EventRuleScopeAddressed, Enabled: true},
				{ID: "addressed-other", OnKind: "blocked", WakeRole: "other", Scope: db.EventRuleScopeAddressed, Enabled: true},
				{ID: "observer-jarvis", OnKind: "blocked", WakeRole: "jarvis", Scope: db.EventRuleScopeObserver, Enabled: true},
			} {
				if err := store.AddEventRule(ctx, rule); err != nil {
					t.Fatal(err)
				}
			}
			sink := &eventRuleSink{store: store, home: home}
			if test.archiveJobRole {
				if err := store.UpsertOrgRoleArchived(ctx, db.OrgRoleArchived{
					Role: test.jobRole, ArchivedAt: "2026-08-31T00:00:00Z",
					ArchivedBy: "herdr-app", ObservedAt: "2026-08-31T00:00:00Z",
				}); err != nil {
					t.Fatalf("UpsertOrgRoleArchived: %v", err)
				}
			}
			if test.useTerminal {
				if err := store.CreateJob(ctx, db.Job{
					ID: "blocked-job", Agent: "worker", Type: "ask", State: string(workflow.JobBlocked),
					Payload: mustJobPayload(t, workflow.JobPayload{Repo: test.repo, ActingOrgRole: test.jobRole}),
				}); err != nil {
					t.Fatal(err)
				}
				emitDaemonTerminalEvent(ctx, sink, store, "blocked-job", daemonTerminalBlocked, string(workflow.JobBlocked), "blocked")
			} else {
				sink.Emit(ctx, events.Event{Type: events.EventJobBlocked, Cause: "blocked_since", JobID: "blocked-task", Repo: test.repo})
			}
			if got := pendingWakeTargetRoles(t, store); !reflect.DeepEqual(got, test.wantRoles) {
				t.Fatalf("blocked wake targets = %v, want %v", got, test.wantRoles)
			}
		})
	}
}

// TestBlockedWakeOnTiedRepoIsNotGuessedAndIsRecorded reproduces #2363: a
// role-less blocked job on a repo that no seat scopes explicitly. Two global
// roles tie; the pre-fix resolver woke the alphabetically first one. Now the
// notice reaches observers only, and the job records once why no owner was
// addressed.
func TestBlockedWakeOnTiedRepoIsNotGuessedAndIsRecorded(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	const orgConfig = `
[org.roles."owner"]
scope=["*"]
pane="w1:p1"
[org.roles."deimos"]
parent="owner"
scope=["*"]
pane="w1:p2"
[org.roles."jarvis"]
parent="owner"
scope=["*"]
pane="w1:p3"
[org.roles."audit"]
parent="owner"
scope=["oversight/*"]
pane="w1:p4"
`
	if err := os.WriteFile(paths.ConfigFile, []byte(orgConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	for _, rule := range []db.EventRule{
		{ID: "addressed-deimos", OnKind: "blocked", WakeRole: "deimos", Scope: db.EventRuleScopeAddressed, Enabled: true},
		{ID: "addressed-jarvis", OnKind: "blocked", WakeRole: "jarvis", Scope: db.EventRuleScopeAddressed, Enabled: true},
		{ID: "observer-audit", OnKind: "blocked", WakeRole: "audit", Scope: db.EventRuleScopeObserver, Enabled: true},
	} {
		if err := store.AddEventRule(ctx, rule); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateJob(ctx, db.Job{
		ID: "docus-review", Agent: "reviewer", Type: "review", State: string(workflow.JobBlocked),
		Payload: mustJobPayload(t, workflow.JobPayload{Repo: "acme/docus"}),
	}); err != nil {
		t.Fatal(err)
	}
	sink := &eventRuleSink{store: store, home: home}
	for range 2 {
		emitDaemonTerminalEvent(ctx, sink, store, "docus-review", daemonTerminalBlocked, string(workflow.JobBlocked), "blocked")
	}

	for _, row := range mustListWakeOutbox(t, store) {
		if row.TargetRole == "deimos" || row.TargetRole == "jarvis" {
			t.Fatalf("tied global role %q was woken for an unowned repo", row.TargetRole)
		}
	}
	jobEvents, err := store.ListJobEvents(ctx, "docus-review")
	if err != nil {
		t.Fatal(err)
	}
	var unowned []string
	for _, event := range jobEvents {
		if event.Kind == "wake_target_unowned" {
			unowned = append(unowned, event.Message)
		}
	}
	if len(unowned) != 1 || !strings.Contains(unowned[0], "deimos, jarvis") || !strings.Contains(unowned[0], "acme/docus") {
		t.Fatalf("unowned records = %q, want exactly one naming the tied roles and repo", unowned)
	}
}

func TestTiedRepoNotificationRecipient(t *testing.T) {
	const registry = `
[org.roles."owner"]
scope=["*"]
[org.roles."app"]
parent="owner"
scope=["acme/widget","acme/widget-plus"]
pane="w1:p1"
merge_rule="self"
[org.roles."sender"]
parent="owner"
scope=["acme/widget","acme/widget-plus"]
merge_rule="none"
[org.roles."other"]
parent="owner"
scope=["acme/other"]
pane="w1:p2"
[org.roles."audit"]
parent="owner"
scope=["oversight/*"]
pane="w1:p3"
`
	const mapping = `
[org.notification_recipients]
"Acme/Widget" = "app"
`
	const repo = "acme/widget"
	for _, tc := range []struct {
		name, table, repo, cause, target, recorded, archive, want string
		multiple, wrongRepo, noJob                                bool
	}{
		{name: "blocked job", table: mapping, want: "app,audit"},
		{name: "poll merge guard", table: mapping, cause: "merge_guard", noJob: true, want: "app,audit"},
		{name: "merge guard recorded", table: mapping, cause: "merge_guard", recorded: "other", want: "audit,other"},
		{name: "merge guard other job", table: mapping, cause: "merge_guard", wrongRepo: true, want: "audit"},
		{name: "missing job", table: mapping, noJob: true, want: "audit"},
		{name: "enterprise owner alongside", table: mapping + `"alice_acme/tool" = "other"`, want: "app,audit"},
		{name: "stalled", table: mapping, cause: prStallCause, want: "app,audit"},
		{name: "checkout", table: mapping, cause: repoCheckoutMissingCause, want: "app,audit"},
		{name: "verdict", table: mapping, cause: events.EventCauseReviewVerdict, want: "app,audit"},
		{name: "requester retained by engine", table: mapping, cause: events.EventCauseReviewVerdict, recorded: "other", want: "audit"},
		{name: "explicit", table: mapping, target: "other", want: "audit,other"},
		{name: "multiple targets", table: mapping, multiple: true, want: "audit,other"},
		{name: "recorded", table: mapping, recorded: "other", want: "audit,other"},
		{name: "other job", table: mapping, wrongRepo: true, want: "audit"},
		{name: "other review", table: mapping, cause: events.EventCauseReviewVerdict, wrongRepo: true, want: "audit"},
		{name: "no table", want: "audit"},
		{name: "different tie", table: mapping, repo: "acme/widget-plus", want: "audit"},
		{name: "outside tie", table: strings.Replace(mapping, `"app"`, `"other"`, 1), want: "audit"},
		{name: "unknown", table: strings.Replace(mapping, `"app"`, `"absent"`, 1), want: "audit"},
		{name: "invalid wildcard", table: strings.Replace(mapping, "Widget", "*", 1), want: "audit"},
		{name: "duplicate", table: mapping + `"acme/widget" = "sender"`, want: "audit"},
		{name: "archived choice", table: mapping, archive: "app", want: "audit,sender"},
		{name: "unique ignores stale choice", table: strings.Replace(mapping, `"app"`, `"sender"`, 1), archive: "sender", want: "app,audit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			home := t.TempDir()
			paths := config.PathsForHome(home)
			store, err := dbtest.Open(t, paths.Database)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := os.WriteFile(paths.ConfigFile, []byte(registry+tc.table), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadOrg(paths)
			if err != nil {
				t.Fatal(err)
			}
			if tc.archive != "" {
				if err := store.UpsertOrgRoleArchived(ctx, db.OrgRoleArchived{
					Role: tc.archive, ArchivedAt: "2026-08-31T00:00:00Z",
					ArchivedBy: "herdr-app", ObservedAt: "2026-08-31T00:00:00Z",
				}); err != nil {
					t.Fatal(err)
				}
			}
			event := events.Event{Type: events.EventJobBlocked, Repo: firstNonEmpty(tc.repo, repo), JobID: "notice",
				Cause: tc.cause, WakeTargetRole: tc.target, Detail: "needs attention"}
			if tc.multiple {
				event.WakeTargetRoles = []string{"other", "audit"}
			}
			switch tc.cause {
			case repoCheckoutMissingCause:
				event.Type = events.EventJobNeedsAttention
			case events.EventCauseReviewVerdict:
				event.Type, event.PullRequest, event.ReviewDecision = events.EventJobFinished, 7, "changes_requested"
			}
			if tc.noJob {
				event.JobID = "task-7"
			} else {
				jobRepo := event.Repo
				if tc.wrongRepo {
					jobRepo = "acme/other"
				}
				if err := store.CreateJob(ctx, db.Job{ID: event.JobID, Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded),
					Payload: mustJobPayload(t, workflow.JobPayload{Repo: jobRepo, PullRequest: event.PullRequest, ActingOrgRole: tc.recorded}),
				}); err != nil {
					t.Fatal(err)
				}
			}
			for _, role := range []string{"app", "other", "audit"} {
				scope := db.EventRuleScopeAddressed
				if role == "audit" {
					scope = db.EventRuleScopeObserver
				}
				if err := store.AddEventRule(ctx, db.EventRule{ID: role, OnKind: classifyEventRuleKinds(event)[0], WakeRole: role, Scope: scope, Enabled: true}); err != nil {
					t.Fatal(err)
				}
			}
			(&eventRuleSink{store: store, home: home}).Emit(ctx, event)
			if got := strings.Join(pendingWakeTargetRoles(t, store), ","); got != tc.want {
				t.Fatalf("durable recipients = %q, want %q", got, tc.want)
			}
			if tc.name == "blocked job" {
				msg, err := sendMessage(ctx, store, cfg, "sender", "app", "explicit notice", "", messageMarks{urgent: true}, nil)
				if err != nil || msg.Sender != "sender" || msg.Recipient != "app" {
					t.Fatalf("explicit sender route changed: %q → %q, err=%v", msg.Sender, msg.Recipient, err)
				}
				options := orgSeatRoleOptions{ActingRole: "sender", Scope: []string{repo}, ScopeSet: true, MergeRule: "none"}
				if _, _, err := orgSeatDesiredRole(cfg, org.Snapshot{}, "child", "", "", options); err != nil {
					t.Fatalf("sender lost its existing scope: %v", err)
				}
				options.MergeRule = "self"
				if _, _, err := orgSeatDesiredRole(cfg, org.Snapshot{}, "child", "", "", options); err == nil {
					t.Fatal("sender gained merge delegation")
				}
				options.MergeRule, options.Scope = "none", []string{"acme/other"}
				if _, _, err := orgSeatDesiredRole(cfg, org.Snapshot{}, "child", "", "", options); err == nil {
					t.Fatal("sender gained cross-repository delegation")
				}
				if got := unownedReposWarning(ctx, store, cfg, time.Now()); !strings.Contains(got, "acme/widget (tied: app, sender; notices: app)") {
					t.Fatalf("status lost the distinction between authority and notification: %s", got)
				}
			}
			if tc.archive == "" {
				roster := loadOrgRoster(ctx, store, cfg)
				if _, owned := repoOrgOwner(roster, cfg, repo); owned || prDismissAllowed(ctx, store, cfg, true, "app", "", repo) {
					t.Fatal("notification preference granted ownership or dismissal")
				}
				if prDismissAllowed(ctx, store, cfg, true, "sender", "", repo) || !prDismissAllowed(ctx, store, cfg, true, "app", "app", repo) {
					t.Fatal("sender gained dismissal or attributed owner lost it")
				}
			}
		})
	}
}

func TestUnattributedPRStallRecipient(t *testing.T) {
	const registry = `
[org.roles."owner"]
scope=["*"]
[org.roles."app"]
parent="owner"
scope=["acme/widget","acme/other","acme/tie"]
merge_rule="none"
[org.roles."team"]
parent="owner"
scope=["acme/*","acme/tie"]
[org.roles."helper"]
parent="team"
scope=["acme/widget","acme/other"]
merge_rule="self"
[org.roles."audit"]
parent="owner"
scope=["audit/*"]
[org.notification_recipients]
"acme/tie" = "team"
`
	const mapping = `
[org.pr_stall_recipients]
"Acme/Widget" = "app"
"acme/tie" = "app"
`
	for _, tc := range []struct {
		name, table, repo, target, cause, want string
		multiple, archived                     bool
	}{
		{name: "unassigned", table: mapping, want: "app,audit"},
		{name: "default", want: "audit,helper"},
		{name: "recorded", table: mapping, target: "helper", want: "audit,helper"},
		{name: "departed", table: mapping, target: "gone", want: "audit,owner"},
		{name: "mixed", table: mapping, target: "team", multiple: true, want: "audit,helper,team"},
		{name: "list only", table: mapping, multiple: true, want: "audit,helper"},
		{name: "other cause", table: mapping, cause: "blocked_since", want: "audit,helper"},
		{name: "other repo", table: mapping, repo: "acme/other", want: "audit,helper"},
		{name: "tie policy", table: mapping, repo: "acme/tie", want: "audit,team"},
		{name: "archived", table: mapping, archived: true, want: "audit,helper"},
		{name: "unknown", table: strings.Replace(mapping, `"app"`, `"gone"`, 1), want: "audit,helper"},
		{name: "wildcard scope", table: strings.Replace(mapping, `"app"`, `"team"`, 1), want: "audit,helper"},
		{name: "duplicate", table: mapping + `"acme/widget" = "helper"`, want: "audit,helper"},
		{name: "bad key", table: mapping + `"acme/*" = "app"`, want: "audit,helper"},
		{name: "invalid table preserves ties", table: mapping + mapping, repo: "acme/tie", want: "audit,team"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			home := t.TempDir()
			paths := config.PathsForHome(home)
			store, err := dbtest.Open(t, paths.Database)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := os.WriteFile(paths.ConfigFile, []byte(registry+tc.table), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.archived {
				if err := store.UpsertOrgRoleArchived(ctx, db.OrgRoleArchived{
					Role: "app", ArchivedAt: "2026-08-31T00:00:00Z",
					ArchivedBy: "herdr-app", ObservedAt: "2026-08-31T00:00:00Z",
				}); err != nil {
					t.Fatal(err)
				}
			}
			for _, role := range []string{"app", "helper", "team", "owner", "audit"} {
				scope := db.EventRuleScopeAddressed
				if role == "audit" {
					scope = db.EventRuleScopeObserver
				}
				if err := store.AddEventRule(ctx, db.EventRule{ID: role, OnKind: "blocked", WakeRole: role, Scope: scope, Enabled: true}); err != nil {
					t.Fatal(err)
				}
			}
			event := buildPRStalledEvent(prStalledRow{
				Repo: firstNonEmpty(tc.repo, "acme/widget"), PullRequest: 7, State: prStallDraftStale,
				Since: time.Now().Add(-time.Hour), attributed: tc.target,
			}, 1, time.Now())
			if tc.multiple {
				event.WakeTargetRoles = []string{"helper", "audit"}
			}
			if tc.cause != "" {
				event.Cause = tc.cause
			}
			(&eventRuleSink{store: store, home: home}).Emit(ctx, event)
			if got := strings.Join(pendingWakeTargetRoles(t, store), ","); got != tc.want {
				t.Fatalf("durable recipients = %q, want %q", got, tc.want)
			}
			if tc.name == "unassigned" {
				env := newPRStalledEnv(ctx, store, paths.Home, nil)
				if owner, source, _ := env.resolveOwner("", event.Repo); owner != "helper" || source != ownerSourceRepoOwner {
					t.Fatalf("digest owner = %q (%s)", owner, source)
				}
				if prDismissAllowed(ctx, store, env.org, true, "app", "", event.Repo) || !prDismissAllowed(ctx, store, env.org, true, "helper", "", event.Repo) {
					t.Fatal("reminder changed dismissal authority")
				}
				options := orgSeatRoleOptions{ActingRole: "app", Scope: []string{event.Repo}, ScopeSet: true, MergeRule: "self"}
				if _, _, err := orgSeatDesiredRole(env.org, org.Snapshot{}, "child", "", "", options); err == nil {
					t.Fatal("reminder granted merge delegation")
				}
			}
		})
	}
}

func mustListWakeOutbox(t *testing.T, store *db.Store) []db.WakeOutboxEntry {
	t.Helper()
	rows, err := store.ListWakeOutbox(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func pendingWakeTargetRoles(t *testing.T, store *db.Store) []string {
	t.Helper()
	rows, err := store.ListWakeOutbox(context.Background(), db.WakeOutboxStatePending)
	if err != nil {
		t.Fatal(err)
	}
	roles := make([]string, 0, len(rows))
	for _, row := range rows {
		roles = append(roles, row.TargetRole)
	}
	sort.Strings(roles)
	return roles
}

func TestReplyObserverDoesNotConsumeAddressedTargetAttempt(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	configBody := `
[org.roles."owner"]
scope=["*"]
pane="w1:p1"
[org.roles."auditor"]
parent="owner"
scope=["*"]
pane="w1:p2"
`
	if err := os.WriteFile(paths.ConfigFile, []byte(configBody), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wake := &fakeEventWake{}
	sink := &eventRuleSink{store: store, home: home, wake: wake}
	rules := []db.EventRule{
		{ID: "observer", OnKind: "reply", WakeRole: "auditor", Scope: db.EventRuleScopeObserver, Enabled: true},
		{ID: "target", OnKind: "reply", WakeRole: "owner", Scope: db.EventRuleScopeAddressed, Enabled: true},
		{ID: "target-duplicate", OnKind: "reply", WakeRole: "owner", Scope: db.EventRuleScopeAddressed, Enabled: true},
	}
	event, err := wakeOutboxEvent([]db.WakeOutboxObligation{{
		SourceKind: "workflow_note", SourceID: "note-1", TargetRole: "owner",
	}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.evaluateRules(context.Background(), event, rules); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(wake.panes, ","), "w1:p2,w1:p1"; got != want {
		t.Fatalf("woken panes = %q, want %q", got, want)
	}
}

func TestEventRuleMatchUsesExactRepositoryAndSubstringJobID(t *testing.T) {
	event := events.Event{Repo: "Acme/Widget", JobID: "Job-AbC"}
	for _, filter := range []string{"", "acme/widget", "WIDGET", "job-a", "ABC"} {
		if !eventRuleMatches(filter, event) {
			t.Fatalf("filter %q did not match", filter)
		}
	}
	for _, filter := range []string{"acme/w", "acme/widget-plus", "missing"} {
		if eventRuleMatches(filter, event) {
			t.Fatalf("filter %q unexpectedly matched", filter)
		}
	}
	delegated := events.Event{Repo: "owner/repo", JobID: "root/delegation/check"}
	for _, filter := range []string{"root/delegation/check", "delegation/check"} {
		if !eventRuleMatches(filter, delegated) {
			t.Fatalf("slash-bearing job-id filter %q did not match %q", filter, delegated.JobID)
		}
	}
	prefixCollision := events.Event{Repo: "acme/widget-plus", JobID: "other"}
	if eventRuleMatches("acme/widget", prefixCollision) {
		t.Fatal("exact repo filter matched a prefix-colliding repository")
	}
}

func TestEventRuleEvaluatorResolvesPaneAndWakes(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte("[org.roles.\"owner\"]\nscope=[\"*\"]\npane=\"w1:p1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.AddEventRule(context.Background(), db.EventRule{ID: "rule-1", OnKind: "attention", MatchFilter: "WIDGET", WakeRole: "owner", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	wake := &fakeEventWake{}
	sink := &eventRuleSink{store: store, home: home, wake: wake}
	sink.evaluate(context.Background(), events.Event{Type: events.EventJobNeedsAttention, Cause: "ask_gate", Repo: "acme/widget", JobID: "job-1", Detail: "Please choose", WakeTargetRole: "owner"})
	if wake.availableCalls != 1 || wake.pane != "w1:p1" {
		t.Fatalf("wake=%+v", wake)
	}
}

func TestEventRuleUncertainWakePreservesAndDeliveryResetsCounter(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte("[org.roles.\"owner\"]\nscope=[\"*\"]\npane=\"w1:p1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.IncrementRoleMissedWake(ctx, "owner", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.AddEventRule(ctx, db.EventRule{ID: "rule-counter", OnKind: "attention", WakeRole: "OWNER", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	wake := &fakeEventWake{stalled: true}
	sink := &eventRuleSink{store: store, home: home, wake: wake}
	event := events.Event{Type: events.EventJobNeedsAttention, Cause: "ask_gate", JobID: "job-counter", WakeTargetRole: "owner"}
	sink.evaluate(ctx, event)
	misses, err := store.ListRoleMissedWakes(ctx)
	if err != nil || len(misses) != 1 || misses[0].Role != "owner" || misses[0].Consecutive != 1 {
		t.Fatalf("misses after stalled wake = %+v, err=%v", misses, err)
	}

	wake.stalled = false
	sink.evaluate(ctx, event)
	misses, err = store.ListRoleMissedWakes(ctx)
	if err != nil || len(misses) != 0 {
		t.Fatalf("misses after delivered wake = %+v, err=%v", misses, err)
	}
}

func TestEventRuleEvaluatorResolvesPaneLabel(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	// A binding without ':' is a herdr pane LABEL, resolved to the live id at wake time.
	if err := os.WriteFile(paths.ConfigFile, []byte("[org.roles.\"owner\"]\nscope=[\"*\"]\npane=\"coordinator-a\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.AddEventRule(context.Background(), db.EventRule{ID: "rule-lbl", OnKind: "guard", WakeRole: "owner", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	wake := &fakeEventWake{labelToPane: map[string]string{"coordinator-a": "w2:p5"}}
	sink := &eventRuleSink{store: store, home: home, wake: wake}
	sink.evaluate(context.Background(), events.Event{Type: events.EventJobBlocked, Cause: "merge_guard", JobID: "job-9", WakeTargetRole: "owner"})
	if wake.pane != "w2:p5" {
		t.Fatalf("label did not resolve to live pane id: %+v", wake)
	}
}

func TestEventRuleEvaluatorCountsUnresolvedRoleBinding(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte("[org.roles.\"owner\"]\nscope=[\"*\"]\npane=\"missing-label\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.AddEventRule(context.Background(), db.EventRule{
		ID: "rule-unresolved", OnKind: "attention", WakeRole: "owner", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	wake := &fakeEventWake{}
	sink := &eventRuleSink{store: store, home: home, wake: wake}
	if err := sink.evaluate(context.Background(), events.Event{
		Type: events.EventJobNeedsAttention, Cause: "ask_gate", JobID: "job-unresolved", WakeTargetRole: "owner",
	}); err != nil {
		t.Fatal(err)
	}
	missed, err := store.ListRoleMissedWakes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(missed) != 1 || missed[0].Role != "owner" || missed[0].Consecutive != 1 {
		t.Fatalf("unresolved binding missed wakes = %+v, want owner count 1", missed)
	}
	if wake.promptCalls != 0 {
		t.Fatalf("unresolved binding prompted %d times", wake.promptCalls)
	}
}

func TestDurableWakeWithUnresolvedPaneParksAsStalled(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte("[org.roles.\"owner\"]\nscope=[\"*\"]\npane=\"missing-pane\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.AddEventRule(ctx, db.EventRule{
		ID: "blocked-owner", OnKind: "blocked", WakeRole: "owner", Scope: db.EventRuleScopeAddressed, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	ruleSink := &eventRuleSink{store: store, home: home, wake: &fakeEventWake{}}
	ruleSink.Emit(ctx, events.Event{
		Type: events.EventJobBlocked, Cause: "blocked_since", JobID: "blocked-task", Repo: "owner/repo", WakeTargetRole: "owner",
	})
	if err := drainReplyWakeAfterAllRowsAreDueResult(t, store, synchronousEventRuleTestSink{sink: ruleSink}); err == nil {
		t.Fatal("unresolved recipient must remain unhealthy")
	}
	stalled, err := store.ListWakeOutbox(ctx, db.WakeOutboxStateStalled)
	if err != nil || len(stalled) != 1 || stalled[0].TargetRole != "owner" || stalled[0].LastError != "role pane binding unresolved" {
		t.Fatalf("stalled unresolved wake = %+v, err=%v", stalled, err)
	}
	failed, err := store.ListWakeOutbox(ctx, db.WakeOutboxStateFailed)
	if err != nil || len(failed) != 0 {
		t.Fatalf("failed unresolved wake rows = %+v, err=%v", failed, err)
	}
	missed, err := store.ListRoleMissedWakes(ctx)
	if err != nil || len(missed) != 1 || missed[0].Role != "owner" || missed[0].Consecutive != 1 {
		t.Fatalf("unresolved wake counter = %+v, err=%v", missed, err)
	}
}

func TestEventRuleEvaluatorZeroRulesDoesNotProbeHerdr(t *testing.T) {
	store, err := dbtest.Open(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wake := &fakeEventWake{}
	(&eventRuleSink{store: store, wake: wake}).evaluate(context.Background(), events.Event{Type: events.EventJobFinished, JobID: "job-1"})
	if wake.availableCalls != 0 {
		t.Fatalf("availability probed %d times with zero rules", wake.availableCalls)
	}
}

func TestReviewVerdictWakeTargetsRequesterImplementerAndObservers(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	configBody := `
[org.roles."owner"]
scope=["*"]
pane="w1:p0"
[org.roles."author"]
parent="owner"
scope=["*"]
pane="w1:p1"
[org.roles."requester"]
parent="owner"
scope=["*"]
pane="w1:p4"
[org.roles."other"]
parent="owner"
scope=["*"]
pane="w1:p2"
[org.roles."auditor"]
parent="owner"
scope=["*"]
pane="w1:p3"
`
	if err := os.WriteFile(paths.ConfigFile, []byte(configBody), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, rule := range []db.EventRule{
		{ID: "requester-terminal", OnKind: "job-terminal", WakeRole: "requester", Scope: db.EventRuleScopeAddressed, Enabled: true},
		{ID: "author", OnKind: eventRuleKindReviewVerdict, WakeRole: "author", Scope: db.EventRuleScopeAddressed, Enabled: true},
		{ID: "requester", OnKind: eventRuleKindReviewVerdict, WakeRole: "requester", Scope: db.EventRuleScopeAddressed, Enabled: true},
		{ID: "requester-duplicate", OnKind: eventRuleKindReviewVerdict, WakeRole: "requester", Scope: db.EventRuleScopeAddressed, Enabled: true},
		{ID: "other", OnKind: eventRuleKindReviewVerdict, WakeRole: "other", Scope: db.EventRuleScopeAddressed, Enabled: true},
		{ID: "auditor", OnKind: eventRuleKindReviewVerdict, WakeRole: "auditor", Scope: db.EventRuleScopeObserver, Enabled: true},
	} {
		if err := store.AddEventRule(context.Background(), rule); err != nil {
			t.Fatal(err)
		}
	}
	wake := &fakeEventWake{}
	sink := &eventRuleSink{store: store, home: home, wake: wake}
	sink.evaluate(context.Background(), events.Event{
		Type:            events.EventJobFinished,
		Cause:           events.EventCauseReviewVerdict,
		JobID:           "review-42",
		Repo:            "owner/repo",
		WakeTargetRole:  "author",
		WakeTargetRoles: []string{"requester", "author"},
		PullRequest:     42,
		ReviewDecision:  "approved",
	})

	requesterPrompts := make([]string, 0, 2)
	for i, pane := range wake.panes {
		if pane == "w1:p4" {
			requesterPrompts = append(requesterPrompts, wake.prompts[i])
		}
	}
	sort.Strings(wake.panes)
	if got, want := fmt.Sprint(wake.panes), "[w1:p1 w1:p3 w1:p4 w1:p4]"; got != want {
		t.Fatalf("woken panes = %s, want %s", got, want)
	}
	if len(requesterPrompts) != 2 {
		t.Fatalf("requester prompts = %d, want generic and verdict-specific prompts", len(requesterPrompts))
	}
	hasVerdictPrompt := false
	hasGenericPrompt := false
	for _, prompt := range requesterPrompts {
		hasVerdictPrompt = hasVerdictPrompt || strings.Contains(prompt, "review verdict approved")
		hasGenericPrompt = hasGenericPrompt || strings.Contains(prompt, "job-terminal event")
	}
	if !hasVerdictPrompt || !hasGenericPrompt {
		t.Fatalf("requester prompts = %q, want generic and verdict-specific prompts", requesterPrompts)
	}
}

// TestUnaddressedReviewVerdictWakesSingleRepoOwner reproduces #2363's verdict
// gap: a review dispatched without --org-role, no lead, and no implement job
// emitted a changes_requested verdict addressed to nobody. The repo's single
// owner now receives it; a job that carries its own requester keeps the
// engine's addressing, and a repo with tied owners still gets no guess.
func TestUnaddressedReviewVerdictWakesSingleRepoOwner(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	const orgConfig = `
[org.roles."owner"]
scope=["*"]
pane="w1:p0"
[org.roles."deimos"]
parent="owner"
scope=["*"]
pane="w1:p1"
[org.roles."jarvis"]
parent="owner"
scope=["*"]
pane="w1:p2"
[org.roles."app"]
parent="jarvis"
scope=["acme/docus"]
pane="w1:p3"
`
	if err := os.WriteFile(paths.ConfigFile, []byte(orgConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	for _, role := range []string{"app", "deimos", "jarvis"} {
		if err := store.AddEventRule(ctx, db.EventRule{ID: "verdict-" + role, OnKind: eventRuleKindReviewVerdict, WakeRole: role, Scope: db.EventRuleScopeAddressed, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	addJob := func(id, repo, actingRole string) {
		t.Helper()
		if err := store.CreateJob(ctx, db.Job{
			ID: id, Agent: "reviewer", Type: "review", State: string(workflow.JobSucceeded),
			Payload: mustJobPayload(t, workflow.JobPayload{Repo: repo, PullRequest: 72, ActingOrgRole: actingRole}),
		}); err != nil {
			t.Fatal(err)
		}
	}
	addJob("unattributed", "acme/docus", "")
	addJob("attributed", "acme/docus", "deimos")
	addJob("tied", "acme/other", "")
	verdict := func(jobID, repo string) events.Event {
		return events.Event{Type: events.EventJobFinished, Cause: events.EventCauseReviewVerdict, JobID: jobID, Repo: repo, PullRequest: 72, ReviewDecision: "changes_requested"}
	}
	// Driven through Emit and checked on the durable wake recipients it persists:
	// the pre-fix sink left the unattributed verdict unaddressed, so the
	// addressed-scope rules woke nobody. Outbox rows accumulate, so the cases
	// that must wake nobody run first.
	sink := &eventRuleSink{store: store, home: home}

	sink.Emit(ctx, verdict("tied", "acme/other"))
	if got := pendingWakeTargetRoles(t, store); len(got) != 0 {
		t.Fatalf("tied repo verdict woke %v, want no guess", got)
	}
	// The engine emptied this target because the real requester holds a durable
	// subscription; the repo owner must not be woken in its place.
	sink.Emit(ctx, verdict("attributed", "acme/docus"))
	if got := pendingWakeTargetRoles(t, store); len(got) != 0 {
		t.Fatalf("attributed verdict re-addressed to %v, want engine addressing kept", got)
	}
	sink.Emit(ctx, verdict("unattributed", "acme/docus"))
	if got := pendingWakeTargetRoles(t, store); !reflect.DeepEqual(got, []string{"app"}) {
		t.Fatalf("unattributed verdict woke %v, want the repo owner app", got)
	}
}

func TestTruncateForWakeRuneSafe(t *testing.T) {
	// A multibyte run whose byte length exceeds the cap; a naive detail[:max] would
	// split a rune and emit invalid UTF-8 into the herdr prompt.
	long := strings.Repeat("é", 400) // 800 bytes, 400 runes
	out := truncateForWake(long, 320)
	if !utf8.ValidString(out) {
		t.Fatalf("truncated prompt is not valid UTF-8: %q", out)
	}
	if !strings.HasSuffix(out, "…") {
		t.Fatalf("expected ellipsis on truncation, got %q", out)
	}
	// A short ASCII string is returned unchanged (no ellipsis).
	if got := truncateForWake("ok", 320); got != "ok" {
		t.Fatalf("short string altered: %q", got)
	}
	// An invalid byte EARLY in the string must not collapse the tail: we shave
	// only the partial rune at the cut boundary, not react to bytes elsewhere.
	bad := "\xff" + strings.Repeat("b", 400)
	if got := truncateForWake(bad, 320); len(got) < 300 {
		t.Fatalf("early invalid byte over-trimmed the detail to %d bytes: %q", len(got), got)
	}
}
