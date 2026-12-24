package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/events"
)

// TestDoctorJSONOutput pins the fix for "gitmoot doctor --json advertised but
// rejected": doctor now accepts --json and emits the checks as a JSON array (each
// with name/status/ok/required/detail and contract checks with state) instead of erroring with
// "flag provided but not defined: -json".
func TestDoctorJSONOutput(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var stdout, stderr bytes.Buffer
	// --repo at a temp dir keeps the run local; individual checks may warn/fail (no
	// git remote, etc.) but the JSON shape is what this test asserts.
	Run([]string{"doctor", "--json", "--repo", t.TempDir()}, &stdout, &stderr)

	if bytes.Contains(stderr.Bytes(), []byte("flag provided but not defined")) {
		t.Fatalf("doctor still rejects --json: %s", stderr.String())
	}
	var checks []map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &checks); err != nil {
		t.Fatalf("doctor --json did not produce a JSON array: %v\nstdout=%q", err, stdout.String())
	}
	if len(checks) == 0 {
		t.Fatalf("doctor --json produced an empty array")
	}
	for _, c := range checks {
		for _, k := range []string{"name", "status", "ok", "required", "detail"} {
			if _, ok := c[k]; !ok {
				t.Errorf("doctor --json check missing key %q: %v", k, c)
			}
		}
	}
	contractChecks := 0
	for _, check := range checks {
		name, _ := check["name"].(string)
		if !strings.HasPrefix(name, "contract ") {
			continue
		}
		contractChecks++
		state, ok := check["state"].(string)
		if !ok || (state != "supported" && state != "unsupported" && state != "unknown") {
			t.Errorf("doctor --json contract check has no structured tri-state: %v", check)
		}
	}
	if contractChecks == 0 {
		t.Fatal("doctor --json produced no runtime contract checks")
	}
}

func TestDoctorWarnsWhenDirectedEventKindHasNoObserverRule(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddEventRule(context.Background(), db.EventRule{
		ID: "observer-reply", OnKind: "RePlY", WakeRole: "owner",
		Scope: db.EventRuleScopeObserver, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddEventRule(context.Background(), db.EventRule{
		ID: "addressed-blocked", OnKind: "blocked", WakeRole: "owner",
		Scope: db.EventRuleScopeAddressed, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddEventRule(context.Background(), db.EventRule{
		ID: "addressed-escalation", OnKind: "escalation", WakeRole: "owner",
		Scope: db.EventRuleScopeAddressed, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	checks := runDoctorJSONChecks(t)
	check, ok := doctorJSONCheckByName(checks, "event observers")
	if !ok {
		t.Fatalf("doctor checks = %#v, want event observers warning", checks)
	}
	detail := check["detail"].(string)
	missingKinds := make([]string, 0)
	for _, kind := range wakeTargetRoleKinds() {
		if kind != db.WakeOutboxKindReply {
			missingKinds = append(missingKinds, kind)
		}
	}
	if check["status"] != "warn" ||
		!strings.Contains(detail, strings.Join(missingKinds, ", ")) ||
		strings.Contains(detail, "reply") {
		t.Fatalf("event observers check = %#v, want derived missing kinds %v with reply covered", check, missingKinds)
	}
	t.Logf("reviewer probe: warned=true detail=%q", detail)

	store, err = dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range wakeTargetRoleKinds() {
		if kind == db.WakeOutboxKindReply {
			continue
		}
		if err := store.AddEventRule(context.Background(), db.EventRule{
			ID: "observer-" + kind, OnKind: kind, WakeRole: "owner",
			Scope: db.EventRuleScopeObserver, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	checks = runDoctorJSONChecks(t)
	if check, ok := doctorJSONCheckByName(checks, "event observers"); ok {
		t.Fatalf("event observers check = %#v, want silence when every directed kind has an enabled observer", check)
	}
}

func TestBuildEventObserverDoctorCheckWarnsForEachMissingDirectedKind(t *testing.T) {
	kinds := wakeTargetRoleKinds()
	for _, missingKind := range kinds {
		t.Run(missingKind, func(t *testing.T) {
			rules := make([]db.EventRule, 0, len(kinds)-1)
			for _, kind := range kinds {
				if kind == missingKind {
					continue
				}
				rules = append(rules, db.EventRule{
					ID:      "observer-" + kind,
					OnKind:  kind,
					Scope:   db.EventRuleScopeObserver,
					Enabled: true,
				})
			}
			check, warned := buildEventObserverDoctorCheck(rules)
			if !warned || check.OK || !strings.Contains(check.Detail, ": "+missingKind+" —") {
				t.Fatalf("drop %s: warned=%v check=%#v, want warning naming only %s", missingKind, warned, check, missingKind)
			}
			t.Logf("drop %s: warned=%v detail=%q", missingKind, warned, check.Detail)
		})
	}
}

func TestEventObserverDoctorCheckWarnsWhenCoverageIsUnreadable(t *testing.T) {
	t.Run("empty database path", func(t *testing.T) {
		check, ok := eventObserverDoctorCheck(config.Paths{})
		if !ok || check.OK || !strings.Contains(check.Detail, "database path is empty") {
			t.Fatalf("check = %#v, ok = %v, want unverified warning", check, ok)
		}
	})

	t.Run("open failure", func(t *testing.T) {
		check, ok := eventObserverDoctorCheck(config.Paths{
			Database: filepath.Join(t.TempDir(), "missing", "gitmoot.db"),
		})
		if !ok || check.OK || !strings.Contains(check.Detail, "open event rule store") {
			t.Fatalf("check = %#v, ok = %v, want unverified warning", check, ok)
		}
	})

	t.Run("list failure", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "gitmoot.db")
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`CREATE TABLE unrelated (id TEXT PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		check, ok := eventObserverDoctorCheck(config.Paths{Database: path})
		if !ok || check.OK || !strings.Contains(check.Detail, "list event rules") {
			t.Fatalf("check = %#v, ok = %v, want unverified warning", check, ok)
		}
	})
}

func runDoctorJSONChecks(t *testing.T) []map[string]any {
	t.Helper()
	var stdout, stderr bytes.Buffer
	Run([]string{"doctor", "--json", "--repo", t.TempDir()}, &stdout, &stderr)
	var checks []map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &checks); err != nil {
		t.Fatalf("doctor --json: %v\nstdout=%q\nstderr=%q", err, stdout.String(), stderr.String())
	}
	return checks
}

func doctorJSONCheckByName(checks []map[string]any, name string) (map[string]any, bool) {
	for _, check := range checks {
		if check["name"] == name {
			return check, true
		}
	}
	return nil, false
}

func TestOrgDirectiveDoneTTLDoctorCheck1387(t *testing.T) {
	writeCfg := func(t *testing.T, fields string) config.Paths {
		t.Helper()
		paths := config.PathsForHome(t.TempDir())
		if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
			t.Fatal(err)
		}
		body := "[org]\n" + fields + "[org.roles.\"owner\"]\nscope=[\"*\"]\n"
		if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return paths
	}
	// Silent when directive_ack_ttl is not set.
	if check, ok := orgDirectiveDoneTTLDoctorCheck(writeCfg(t, "")); ok {
		t.Fatalf("ack unset: got check %#v, want silent", check)
	}
	// Warns in one line when directive_ack_ttl is set and directive_done_ttl is unset.
	check, ok := orgDirectiveDoneTTLDoctorCheck(writeCfg(t, "directive_ack_ttl = \"10m\"\n"))
	if !ok || check.OK || check.Required {
		t.Fatalf("ack set, done unset: ok=%v check=%#v, want non-required warning", ok, check)
	}
	if strings.Contains(check.Detail, "\n") || !strings.Contains(check.Detail, "directive_done_ttl") || !strings.Contains(check.Detail, "off") {
		t.Fatalf("detail = %q, want one-line warning that directive_done_ttl reminder is off", check.Detail)
	}
	// Silent when directive_done_ttl is explicitly "0s" or positive.
	for _, done := range []string{"0s", "1h"} {
		if check, ok := orgDirectiveDoneTTLDoctorCheck(writeCfg(t, "directive_ack_ttl = \"10m\"\ndirective_done_ttl = \""+done+"\"\n")); ok {
			t.Fatalf("done=%s: got check %#v, want silent", done, check)
		}
	}
}

func TestOrgEventRulesDoctorCheck1373And1363(t *testing.T) {
	kinds := wakeOutboxDirectedKinds()
	roles := []config.OrgRole{
		{Name: "owner", Scope: []string{"*"}},
		{Name: "worker", Parent: "owner", Scope: []string{"gitmoot/*"}},
	}
	fullRulesFor := func(role string, omit string) []db.EventRule {
		var rules []db.EventRule
		for _, kind := range kinds {
			if kind == omit {
				continue
			}
			rules = append(rules, db.EventRule{
				ID: role + "-" + kind, OnKind: kind, WakeRole: role, Enabled: true,
			})
		}
		return rules
	}
	// Owner is exempt even with zero rules; worker with all directed kinds passes.
	if check, warned := buildOrgEventRulesDoctorCheck(roles, fullRulesFor("worker", "")); warned {
		t.Fatalf("all non-owner roles covered: warned=%v check=%#v, want silent (owner exempt)", warned, check)
	}
	// Dropping a kind for worker warns by name, unless an addressed wake of
	// that kind goes out without any rule.
	for _, missingKind := range kinds {
		t.Run("missing_"+missingKind, func(t *testing.T) {
			event := events.Event{WakeKind: missingKind, WakeTargetRole: "worker", WakeRecipientRole: "worker", RootID: db.WakeOutboxSourceWorkflowNote + ":1"}
			switch missingKind {
			case db.WakeOutboxKindFact:
				event.RootID = "awaited-fact:1"
			case db.WakeOutboxKindEvent:
				event.Type, event.Cause = events.EventJobNeedsAttention, "ask_gate"
			case db.WakeOutboxKindBlocked:
				// The producer of blocked notices stores them as events.
				event.WakeKind, event.Type, event.Cause = db.WakeOutboxKindEvent, events.EventJobBlocked, "blocked_since"
			}
			delivered := len(matchingWakeRules(nil, event)) != 0
			if delivered != wakeKindDeliversWithoutRule(missingKind) {
				t.Fatalf("a %s wake without a rule: delivered = %t, the check assumes %t", missingKind, delivered, !delivered)
			}
			check, warned := buildOrgEventRulesDoctorCheck(roles, fullRulesFor("worker", missingKind))
			if delivered {
				if warned {
					t.Fatalf("drop %s: check=%#v, want silence", missingKind, check)
				}
				return
			}
			if !warned || check.OK || check.Required {
				t.Fatalf("drop %s: warned=%v check=%#v, want non-required warning", missingKind, warned, check)
			}
			if !strings.Contains(check.Detail, "worker ("+missingKind+")") {
				t.Fatalf("drop %s: detail=%q, want worker (%s)", missingKind, check.Detail, missingKind)
			}
			if strings.Contains(check.Detail, "owner (") {
				t.Fatalf("drop %s: owner was flagged as missing rules: %q", missingKind, check.Detail)
			}
		})
	}
}
