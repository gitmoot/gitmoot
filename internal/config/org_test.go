package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadOrgAndScopeMatching(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	content := "[org]\nenforce = \"block\"\n[org.roles.\"owner\"]\ndisplay_name = \"Owner\"\nscope = [\"*\"]\n[org.roles.\"maintainer\"]\nparent = \"owner\"\nscope = [\"Acme/*\", \"other/repo\"]\nmerge_rule = \"self\"\npane = \"w1:p2\"\n"
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadOrg(paths)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled() || cfg.Enforce() != "block" || len(cfg.Roots()) != 1 || cfg.Roots()[0] != "owner" {
		t.Fatalf("cfg=%+v roots=%v", cfg, cfg.Roots())
	}
	if owner, ok := cfg.Role("owner"); !ok || owner.DisplayName != "Owner" {
		t.Fatalf("owner=%+v ok=%v", owner, ok)
	}
	role, ok := cfg.Role("maintainer")
	if !ok || role.Scope[0] != "acme/*" || role.Pane != "w1:p2" {
		t.Fatalf("role=%+v ok=%v", role, ok)
	}
	if !ScopeMatches(role.Scope, "ACME/one") || !ScopeMatches([]string{"*"}, "any/repo") || ScopeMatches(role.Scope, "acme") || ScopeMatches(role.Scope, "wrong/repo") {
		t.Fatal("scope matching mismatch")
	}
}

func TestLoadOrgRoleModel(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	base := `[org.roles."owner"]
scope = ["*"]
[org.roles."g2"]
parent = "owner"
scope = ["gitmoot/*"]
`
	for _, test := range []struct {
		name      string
		suffix    string
		wantModel string
		wantErr   string
	}{
		{name: "configured", suffix: `model = "sonnet"` + "\n", wantModel: "sonnet"},
		{name: "padded value is trimmed", suffix: `model = "  sonnet  "` + "\n", wantModel: "sonnet"},
		{name: "absent", wantModel: ""},
		{name: "unknown remains rejected", suffix: "network = true\n", wantErr: "unknown field"},
		{name: "duplicate", suffix: "model = \"sonnet\"\nmodel = \"opus\"\n", wantErr: `duplicate field "model"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(paths.ConfigFile, []byte(base+test.suffix), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadOrg(paths)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("LoadOrg() error = %v, want containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadOrg() error = %v", err)
			}
			role, ok := cfg.Role("g2")
			if !ok || role.Model != test.wantModel {
				t.Fatalf("Role(g2) = %+v, %v; want model %q", role, ok, test.wantModel)
			}
		})
	}
}

func TestLoadOrgRecycleAfterPrecedence(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	content := `[org]
recycle_after = "24h"
[org.roles."owner"]
scope = ["*"]
[org.roles."platform"]
parent = "owner"
scope = ["gitmoot/*"]
recycle_after = "12h"
[org.roles."api"]
parent = "platform"
scope = ["gitmoot/api"]
[org.roles."zero"]
parent = "owner"
scope = ["gitmoot/zero"]
recycle_after = "0s"
`
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadOrg(paths)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.RecycleAfterFor("owner"); got != 24*time.Hour {
		t.Fatalf("RecycleAfterFor(owner) = %s, want 24h", got)
	}
	if got := cfg.RecycleAfterFor("platform"); got != 12*time.Hour {
		t.Fatalf("RecycleAfterFor(platform) = %s, want 12h", got)
	}
	if got := cfg.RecycleAfterFor("api"); got != 24*time.Hour {
		t.Fatalf("RecycleAfterFor(api) = %s, want inherited 24h", got)
	}
	if got := cfg.RecycleAfterFor("zero"); got != 24*time.Hour {
		t.Fatalf("RecycleAfterFor(zero) = %s, want zero override to inherit 24h", got)
	}
}

func TestLoadOrgDirectiveTTLPolicy(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		fields     string
		wantAck    time.Duration
		wantDone   time.Duration
		wantNudges int
		wantErr    string
	}{
		{name: "defaults", wantAck: 10 * time.Minute, wantNudges: 3},
		{name: "configured", fields: "directive_ack_ttl = \"15m\"\ndirective_done_ttl = \"2h\"\ndirective_max_nudges = 5\n", wantAck: 15 * time.Minute, wantDone: 2 * time.Hour, wantNudges: 5},
		{name: "done disabled", fields: "directive_done_ttl = \"0s\"\n", wantAck: 10 * time.Minute, wantNudges: 3},
		{name: "ack must be positive", fields: "directive_ack_ttl = \"0s\"\n", wantErr: "directive_ack_ttl must be positive"},
		{name: "nudges must be positive", fields: "directive_max_nudges = 0\n", wantErr: "directive_max_nudges must be positive"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := "[org]\n" + test.fields + "[org.roles.\"owner\"]\nscope=[\"*\"]\n"
			if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadOrg(paths)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("LoadOrg() error = %v, want containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DirectiveAckTTL() != test.wantAck || cfg.DirectiveDoneTTL() != test.wantDone || cfg.DirectiveMaxNudges() != test.wantNudges {
				t.Fatalf("directive policy = ack %s done %s nudges %d", cfg.DirectiveAckTTL(), cfg.DirectiveDoneTTL(), cfg.DirectiveMaxNudges())
			}
		})
	}
}

func TestLoadOrgDirectiveTTLSetFlags1387(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name        string
		fields      string
		wantAckSet  bool
		wantDoneSet bool
		wantDone    time.Duration
	}{
		{name: "neither set"},
		{name: "ack set done unset", fields: "directive_ack_ttl = \"15m\"\n", wantAckSet: true, wantDoneSet: false, wantDone: 0},
		{name: "ack set done explicit zero", fields: "directive_ack_ttl = \"15m\"\ndirective_done_ttl = \"0s\"\n", wantAckSet: true, wantDoneSet: true, wantDone: 0},
		{name: "both positive", fields: "directive_ack_ttl = \"15m\"\ndirective_done_ttl = \"1h\"\n", wantAckSet: true, wantDoneSet: true, wantDone: time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := "[org]\n" + tc.fields + "[org.roles.\"owner\"]\nscope=[\"*\"]\n"
			if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadOrg(paths)
			if err != nil {
				t.Fatalf("LoadOrg: %v", err)
			}
			if cfg.DirectiveAckTTLSet() != tc.wantAckSet || cfg.DirectiveDoneTTLSet() != tc.wantDoneSet || cfg.DirectiveDoneTTL() != tc.wantDone {
				t.Fatalf("got ackSet=%v doneSet=%v done=%s, want ackSet=%v doneSet=%v done=%s",
					cfg.DirectiveAckTTLSet(), cfg.DirectiveDoneTTLSet(), cfg.DirectiveDoneTTL(),
					tc.wantAckSet, tc.wantDoneSet, tc.wantDone)
			}
		})
	}
}

// TestLoadOrgNotificationStaleAfter pins the stale-notification threshold: it
// defaults to 30m without any [org] section, is configurable, and refuses a
// zero or garbage value that would flag every pending notice (or none).
func TestLoadOrgNotificationStaleAfter(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if cfg, err := LoadOrg(paths); err != nil || cfg.NotificationStaleAfter() != 30*time.Minute {
		t.Fatalf("no config: NotificationStaleAfter() = %s, err %v; want 30m", cfg.NotificationStaleAfter(), err)
	}
	for _, test := range []struct {
		name    string
		fields  string
		want    time.Duration
		wantErr string
	}{
		{name: "default", want: 30 * time.Minute},
		{name: "configured", fields: "notification_stale_after = \"90s\"\n", want: 90 * time.Second},
		{name: "hours", fields: "notification_stale_after = \"2h\"\n", want: 2 * time.Hour},
		{name: "zero refused", fields: "notification_stale_after = \"0s\"\n", wantErr: "notification_stale_after must be positive"},
		{name: "unparseable refused", fields: "notification_stale_after = \"later\"\n", wantErr: "parse [org].notification_stale_after"},
		{name: "duplicate refused", fields: "notification_stale_after = \"1m\"\nnotification_stale_after = \"2m\"\n", wantErr: "duplicate [org].notification_stale_after"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := "[org]\n" + test.fields + "[org.roles.\"owner\"]\nscope=[\"*\"]\n"
			if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadOrg(paths)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("LoadOrg() error = %v, want containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.NotificationStaleAfter(); got != test.want {
				t.Fatalf("NotificationStaleAfter() = %s, want %s", got, test.want)
			}
		})
	}
}

// #3136: [org] held_wake_watcher names a role by its lowercased name. A role
// missing from the roster still loads (the notice skips it); a value that is
// no role name, or a duplicate, is refused.
func TestLoadOrgHeldWakeWatcher3136(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, fields, want, wantErr string
	}{
		{name: "unset"},
		{name: "configured", fields: "held_wake_watcher = \"Jarvis\"\n", want: "jarvis"},
		{name: "not in the roster", fields: "held_wake_watcher = \"ghost\"\n", want: "ghost"},
		{name: "not a role name", fields: "held_wake_watcher = \"two words\"\n", wantErr: "is not a role name"},
		{name: "duplicate refused", fields: "held_wake_watcher = \"a\"\nheld_wake_watcher = \"b\"\n", wantErr: "duplicate [org].held_wake_watcher"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := "[org]\n" + test.fields + "[org.roles.\"owner\"]\nscope=[\"*\"]\n"
			if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadOrg(paths)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("LoadOrg() error = %v, want containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.HeldWakeWatcher(); got != test.want {
				t.Fatalf("HeldWakeWatcher() = %q, want %q", got, test.want)
			}
		})
	}
}

// #3239: routine mail is held only for a coordinator (a role some role names
// as parent), for [org] wake_coalesce_window (default 10m). A role's own value
// wins: "0s" opts a coordinator out, a positive value opts in any role. The
// owner never holds (its wakes are Grams), and a window that is not shorter
// than notification_stale_after (30m by default) is refused.
func TestLoadOrgWakeCoalesceWindow3239(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	type windows struct{ owner, lead, seat time.Duration }
	for _, test := range []struct {
		name, org, lead, seat, wantErr string
		want                           windows
	}{
		{name: "default holds only the coordinator", want: windows{lead: 10 * time.Minute}},
		{name: "org window", org: "wake_coalesce_window = \"15m\"\n", want: windows{lead: 15 * time.Minute}},
		{name: "org window off", org: "wake_coalesce_window = \"0s\"\n"},
		{name: "role opts out", lead: "wake_coalesce_window = \"0s\"\n"},
		{name: "role opts in", seat: "wake_coalesce_window = \"5m\"\n", want: windows{lead: 10 * time.Minute, seat: 5 * time.Minute}},
		{name: "role wins over org", org: "wake_coalesce_window = \"0s\"\n", lead: "wake_coalesce_window = \"20m\"\n", want: windows{lead: 20 * time.Minute}},
		{name: "stale-after or longer refused", org: "wake_coalesce_window = \"30m\"\n", wantErr: "shorter than notification_stale_after (30m0s)"},
		{name: "raised stale-after admits it", org: "notification_stale_after = \"1h\"\nwake_coalesce_window = \"45m\"\n", want: windows{lead: 45 * time.Minute}},
		{name: "role at stale-after refused", lead: "wake_coalesce_window = \"30m\"\n", wantErr: "org role \"lead\": wake_coalesce_window must be at least 0s and shorter than notification_stale_after"},
		{name: "negative role refused", lead: "wake_coalesce_window = \"-1m\"\n", wantErr: "org role \"lead\": wake_coalesce_window must be at least 0s"},
		{name: "duplicate refused", org: "wake_coalesce_window = \"1m\"\nwake_coalesce_window = \"2m\"\n", wantErr: "duplicate [org].wake_coalesce_window"},
		{name: "unparseable refused", org: "wake_coalesce_window = \"soon\"\n", wantErr: "parse [org].wake_coalesce_window"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := "[org]\n" + test.org +
				"[org.roles.\"owner\"]\nscope=[\"*\"]\n" +
				"[org.roles.\"lead\"]\nscope=[\"*\"]\nparent=\"owner\"\n" + test.lead +
				"[org.roles.\"seat\"]\nscope=[\"*\"]\nparent=\"lead\"\n" + test.seat
			if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadOrg(paths)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("LoadOrg() error = %v, want containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := windows{cfg.WakeCoalesceWindowFor("owner"), cfg.WakeCoalesceWindowFor("lead"), cfg.WakeCoalesceWindowFor("seat")}
			if got != test.want {
				t.Fatalf("windows (owner, lead, seat) = %+v, want %+v", got, test.want)
			}
			if unknown := cfg.WakeCoalesceWindowFor("ghost"); unknown != 0 {
				t.Fatalf("unregistered role window = %s, want 0", unknown)
			}
		})
	}
}

func TestLoadOrgFYIMaxWait(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		line    string
		want    time.Duration
		wantErr bool
	}{
		{"", 2 * time.Hour, false},
		{"fyi_max_wait = \"30m\"\n", 30 * time.Minute, false},
		{"fyi_max_wait = \"0s\"\n", 0, false},
		{"fyi_max_wait = \"12h\"\n", 12 * time.Hour, false},
		{"fyi_max_wait = \"13h\"\n", 0, true},
		{"fyi_max_wait = \"-1m\"\n", 0, true},
		{"fyi_max_wait = \"soon\"\n", 0, true},
	} {
		body := "[org]\n" + test.line + "[org.roles.\"owner\"]\nscope=[\"*\"]\n[org.roles.\"seat\"]\nparent=\"owner\"\nscope=[\"*\"]\n"
		if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadOrg(paths)
		if (err != nil) != test.wantErr {
			t.Fatalf("%q: err = %v, want error %v", test.line, err, test.wantErr)
		}
		if err != nil {
			continue
		}
		if got := cfg.FYIMaxWaitFor("seat"); got != test.want {
			t.Fatalf("%q: seat waits %s, want %s", test.line, got, test.want)
		}
		if cfg.FYIMaxWaitFor("owner") != 0 || cfg.FYIMaxWaitFor("ghost") != 0 {
			t.Fatalf("%q: mail to the owner or an unknown role waits", test.line)
		}
	}
}

func TestLoadOrgMaxWorkingAgents(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	for line, want := range map[string]int{
		"": 0, "max_working_agents = 25\n": 25,
		"max_working_agents = 0\n": -1, "max_working_agents = -3\n": -1, "max_working_agents = \"many\"\n": -1,
		"max_working_agents = 25\nmax_working_agents = 30\n": -1,
	} {
		body := "[org]\n" + line + "[org.roles.\"owner\"]\nscope=[\"*\"]\n"
		if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadOrg(paths)
		if (err != nil) != (want < 0) {
			t.Fatalf("%q: err = %v", line, err)
		}
		if err == nil && cfg.MaxWorkingAgents() != want {
			t.Fatalf("%q: limit = %d, want %d", line, cfg.MaxWorkingAgents(), want)
		}
	}
}

func TestLoadOrgRecycleAfterFailsClosed(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		body string
		want string
	}{
		{name: "bad global", body: "[org]\nrecycle_after=\"tomorrow\"\n[org.roles.\"owner\"]\nscope=[\"*\"]\n", want: "recycle_after"},
		{name: "negative global", body: "[org]\nrecycle_after=\"-1h\"\n[org.roles.\"owner\"]\nscope=[\"*\"]\n", want: "recycle_after must not be negative"},
		{name: "bad role", body: "[org.roles.\"owner\"]\nscope=[\"*\"]\nrecycle_after=\"often\"\n", want: "recycle_after"},
		{name: "negative role", body: "[org.roles.\"owner\"]\nscope=[\"*\"]\nrecycle_after=\"-30m\"\n", want: "recycle_after must not be negative"},
		{name: "other unknown field", body: "[org]\nrecycle_after=\"24h\"\nunknown_recycle=true\n[org.roles.\"owner\"]\nscope=[\"*\"]\n", want: "unknown [org] field"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(paths.ConfigFile, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadOrg(paths); err == nil {
				t.Fatal("LoadOrg() error = nil, want fail-closed rejection")
			} else if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("LoadOrg() error = %q, want substring %q", err, test.want)
			}
		})
	}
}

func TestLoadOrgRecycleEnforce(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		field string
		want  string
	}{
		{name: "unset defaults off", want: "off"},
		{name: "explicit off", field: "recycle_enforce = \"off\"\n", want: "off"},
		{name: "warn", field: "recycle_enforce = \"warn\"\n", want: "warn"},
		{name: "block", field: "recycle_enforce = \"block\"\n", want: "block"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := "[org]\n" + test.field + "[org.roles.\"owner\"]\nscope=[\"*\"]\n"
			if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadOrg(paths)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.RecycleEnforce(); got != test.want {
				t.Fatalf("RecycleEnforce() = %q, want %q", got, test.want)
			}
		})
	}
	for _, test := range []struct {
		name string
		body string
		want string
	}{
		{name: "invalid", body: "[org]\nrecycle_enforce=\"strict\"\n[org.roles.\"owner\"]\nscope=[\"*\"]\n", want: "recycle_enforce must be"},
		{name: "duplicate", body: "[org]\nrecycle_enforce=\"off\"\nrecycle_enforce=\"block\"\n[org.roles.\"owner\"]\nscope=[\"*\"]\n", want: "duplicate [org].recycle_enforce"},
		{name: "per role override rejected", body: "[org.roles.\"owner\"]\nscope=[\"*\"]\nrecycle_enforce=\"block\"\n", want: "unknown field"},
		{name: "unknown remains rejected", body: "[org]\nrecycle_enforce=\"off\"\nrecycle_mode=\"block\"\n[org.roles.\"owner\"]\nscope=[\"*\"]\n", want: "unknown [org] field"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(paths.ConfigFile, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadOrg(paths); err == nil {
				t.Fatal("LoadOrg() error = nil, want fail-closed rejection")
			} else if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("LoadOrg() error = %q, want substring %q", err, test.want)
			}
		})
	}
}

func TestOrgConfigAncestors(t *testing.T) {
	cfg := OrgConfig{roles: map[string]OrgRole{
		"owner":      {Name: "owner"},
		"maintainer": {Name: "maintainer", Parent: "owner"},
		"operator":   {Name: "operator", Parent: "maintainer"},
	}}
	if got, want := cfg.Ancestors("operator"), []string{"maintainer", "owner"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Ancestors(operator) = %v, want %v", got, want)
	}
	if got := cfg.Ancestors("missing"); len(got) != 0 {
		t.Fatalf("Ancestors(missing) = %v, want none", got)
	}
	cycle := OrgConfig{roles: map[string]OrgRole{
		"one": {Name: "one", Parent: "two"},
		"two": {Name: "two", Parent: "one"},
	}}
	if got, want := cycle.Ancestors("one"), []string{"two", "one"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("cycle-safe Ancestors(one) = %v, want %v", got, want)
	}
}

func TestOrgConfigChildrenAndPath(t *testing.T) {
	cfg := OrgConfig{roles: map[string]OrgRole{
		"owner":    {Name: "owner", Scope: []string{"*"}},
		"platform": {Name: "platform", Parent: "owner", Scope: []string{"gitmoot/*"}},
		"docs":     {Name: "docs", Parent: "owner", Scope: []string{"gitmoot/docs"}},
		"api":      {Name: "api", Parent: "platform", Scope: []string{"gitmoot/api"}},
	}}
	if got, want := cfg.Children("owner"), []OrgRole{cfg.roles["docs"], cfg.roles["platform"]}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Children(owner) = %+v, want %+v", got, want)
	}
	if got, want := cfg.Path("api"), []string{"owner", "platform", "api"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Path(api) = %v, want %v", got, want)
	}
	if got := cfg.Path("missing"); got != nil {
		t.Fatalf("Path(missing) = %v, want nil", got)
	}
	cycle := OrgConfig{roles: map[string]OrgRole{
		"a": {Name: "a", Parent: "b"},
		"b": {Name: "b", Parent: "a"},
	}}
	if got := cycle.Path("a"); len(got) == 0 || len(got) > len(cycle.roles) {
		t.Fatalf("cycle-safe Path(a) = %v, want a bounded non-empty path", got)
	}
}

func TestLoadOrgToleratesUnrelatedMalformedAndTOMLForms(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte("[orchestrate\nanything = nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := LoadOrg(paths); err != nil || cfg.Enabled() {
		t.Fatalf("unrelated malformed cfg=%+v err=%v", cfg, err)
	}
	content := "[org]\nenforce = 'block'\n[org.roles.'owner']\nscope = [\n  'owner/*', # comment\n]\nmerge_rule = 'owner'\n"
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadOrg(paths)
	if err != nil {
		t.Fatal(err)
	}
	role, ok := cfg.Role("OWNER")
	if !ok || cfg.Enforce() != "block" || len(role.Scope) != 1 || role.Scope[0] != "owner/*" {
		t.Fatalf("cfg=%+v role=%+v ok=%v", cfg, role, ok)
	}
	for _, content := range []string{"[org\nenforce=\"block\"\n", "[ org.roles.owner\nscope=[\"*\"]\n", "[org .roles.x\nscope=[\"*\"]\n"} {
		if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadOrg(paths); err == nil {
			t.Fatalf("malformed org header unexpectedly succeeded: %q", content)
		}
	}
	// Unrelated sections whose name merely starts with "org" must stay tolerated
	// (the org-prefix must be a complete token), not brick dispatch.
	for _, content := range []string{
		"[organization\nx = 1\n", "[orgs\nx = 1\n", "[org_settings\nx = 1\n",
		"[organization]\nx = 1\n", "[orgchart]\nx = 1\n", "[org]]\nx = 1\n",
		"[[org]]\nenforce = \"block\"\n", "[[org.roles.\"owner\"]]\nscope = [\"*\"]\n",
	} {
		if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if cfg, err := LoadOrg(paths); err != nil || cfg.Enabled() {
			t.Fatalf("org-prefixed unrelated malformed header should be tolerated: %q cfg=%+v err=%v", content, cfg, err)
		}
	}
	if err := os.WriteFile(paths.ConfigFile, []byte("[ orchestrate\nanything = nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := LoadOrg(paths); err != nil || cfg.Enabled() {
		t.Fatalf("spaced unrelated malformed cfg=%+v err=%v", cfg, err)
	}
}

func TestLoadOrgAbsentAndInvalid(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if cfg, err := LoadOrg(paths); err != nil || cfg.Enabled() {
		t.Fatalf("absent cfg=%+v err=%v", cfg, err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"bad-role":   "[org.roles.\"Upper\"]\nscope=[\"*\"]\n",
		"empty-role": "[org.roles.\"\"]\nscope=[\"*\"]\n",
		"dangling":   "[org.roles.\"owner\"]\nscope=[\"*\"]\n[org.roles.\"child\"]\nparent=\"missing\"\nscope=[\"*\"]\n",
		"cycle":      "[org.roles.\"one\"]\nparent=\"two\"\nscope=[\"*\"]\n[org.roles.\"two\"]\nparent=\"one\"\nscope=[\"*\"]\n",
		"roots":      "[org.roles.\"one\"]\nscope=[\"*\"]\n[org.roles.\"two\"]\nscope=[\"*\"]\n",
		"rule":       "[org.roles.\"owner\"]\nscope=[\"*\"]\nmerge_rule=\"bad\"\n",
		"scope":      "[org.roles.\"owner\"]\nscope=[\"owner/repo/extra\"]\n",
		"wild-owner": "[org.roles.\"owner\"]\nscope=[\"*/*\"]\n",
		"subset":     "[org.roles.\"owner\"]\nscope=[\"one/*\"]\n[org.roles.\"child\"]\nparent=\"owner\"\nscope=[\"two/repo\"]\n",
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadOrg(paths); err == nil {
				t.Fatal("LoadOrg unexpectedly succeeded")
			}
		})
	}
	if err := os.WriteFile(paths.ConfigFile, []byte("[org.roles.\"owner\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrg(paths); err == nil || !strings.Contains(err.Error(), "section") {
		t.Fatalf("malformed err=%v", err)
	}
}

func TestLoadOrgRejectsMalformedFieldsFailClosed(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	valid := "[org]\nenforce=\"block\"\n[org.roles.\"owner\"]\nscope=[\"*\"]\nmerge_rule=\"owner\"\n"
	for _, test := range []struct {
		name string
		body string
		want string
	}{
		{name: "bad enforcement", body: "[org]\nenforce=\"open\"\n[org.roles.\"owner\"]\nscope=[\"*\"]\n", want: "org enforce"},
		{name: "unquoted role header", body: "[org.roles.owner]\nscope=[\"*\"]\n", want: "quoted TOML string"},
		{name: "bare roles header", body: "[org.roles]\nscope=[\"*\"]\n", want: "org role section"},
		{name: "empty first duplicate enforcement", body: "[org]\nenforce=\"\"\nenforce=\"block\"\n[org.roles.\"owner\"]\nscope=[\"*\"]\n", want: "duplicate [org].enforce"},
		{name: "duplicate org section", body: valid + "[org]\nenforce=\"warn\"\n", want: "duplicate [org]"},
		{name: "duplicate role section", body: valid + "[org.roles.\"owner\"]\nscope=[\"*\"]\n", want: "duplicate section"},
		{name: "unknown org field", body: "[org]\nenabled=true\n[org.roles.\"owner\"]\nscope=[\"*\"]\n", want: "unknown [org] field"},
		{name: "unknown role field", body: valid + "network=true\n", want: "unknown field"},
		{name: "duplicate role field", body: "[org.roles.\"owner\"]\nscope=[\"*\"]\nscope=[\"owner/*\"]\n", want: "duplicate field"},
		{name: "malformed role field", body: "[org.roles.\"owner\"]\nscope=[\"*\"]\nmerge_rule\n", want: "expected key = value"},
		{name: "empty scope", body: "[org.roles.\"owner\"]\nscope=[]\n", want: "scope must not be empty"},
		{name: "duplicate scope", body: "[org.roles.\"owner\"]\nscope=[\"*\",\"*\"]\n", want: "duplicate scope"},
		{name: "root not owner", body: "[org.roles.\"lead\"]\nscope=[\"*\"]\n", want: "root org role must be named"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(paths.ConfigFile, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadOrg(paths)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("LoadOrg() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestLoadOrgOptionalOrgSectionEnforceAndMergeRule(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		body string
	}{
		{name: "roles without org section", body: "[org.roles.\"owner\"]\nscope=[\"*\"]\nmerge_rule=\"owner\"\n"},
		{name: "org without enforce", body: "[org]\n[org.roles.\"owner\"]\nscope=[\"*\"]\nmerge_rule=\"owner\"\n"},
		{name: "role without merge rule", body: "[org]\nenforce=\"block\"\n[org.roles.\"owner\"]\nscope=[\"*\"]\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(paths.ConfigFile, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadOrg(paths)
			if err != nil || !cfg.Enabled() || cfg.Enforce() != "block" {
				t.Fatalf("LoadOrg() cfg=%+v err=%v", cfg, err)
			}
		})
	}
}

func TestValidateOrgDeterministicRootErrorPrecedesParentReference(t *testing.T) {
	cfg := OrgConfig{roles: map[string]OrgRole{
		"a-child": {Name: "a-child", Parent: "missing", Scope: []string{"*"}},
		"lead":    {Name: "lead", Scope: []string{"*"}},
	}}
	const want = `root org role must be named "owner"; got "lead"`
	for range 100 {
		if err := ValidateOrg(cfg); err == nil || err.Error() != want {
			t.Fatalf("ValidateOrg() error = %v, want %q", err, want)
		}
	}
}

func TestScopeSubset(t *testing.T) {
	for _, tt := range []struct {
		child, parent []string
		want          bool
	}{
		{[]string{"one/repo"}, []string{"one/*"}, true}, {[]string{"one/*"}, []string{"*"}, true},
		{[]string{"one/*"}, []string{"two/*"}, false}, {[]string{"*"}, []string{"one/*"}, false},
	} {
		if got := ScopeSubset(tt.child, tt.parent); got != tt.want {
			t.Fatalf("ScopeSubset(%v,%v)=%v", tt.child, tt.parent, got)
		}
	}
}

func TestUpsertOrgSeatRoleRejectsChangedRebindSource(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := Initialize(paths); err != nil {
		t.Fatal(err)
	}
	content := "[org.roles.\"owner\"]\nscope = [\"*\"]\n[org.roles.\"worker\"]\nparent = \"owner\"\nscope = [\"*\"]\npane = \"w1:p9\"\n"
	if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, err := UpsertOrgSeatRole(paths, OrgRole{Name: "worker", Pane: "w1:p2"}, "w1:p8")
	if err == nil || !strings.Contains(err.Error(), `already binds pane "w1:p9", not expected pane "w1:p8"`) {
		t.Fatalf("UpsertOrgSeatRole error = %v", err)
	}
	unchanged, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(unchanged) != content {
		t.Fatalf("config changed after rejected rebind:\n%s", unchanged)
	}
}
