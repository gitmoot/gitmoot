package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/org"
)

// #1785: only a few commands recorded a sign of life, so a seat that worked
// through messages alone read as idle for weeks and as due for recycling.
func TestSentMessageCountsAsLastSeen(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(paths.ConfigFile, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(`
[org]
recycle_after = "24h"
recycle_enforce = "block"
[org.roles."owner"]
scope = ["*"]
[org.roles."writes"]
parent = "owner"
scope = ["*"]
[org.roles."silent"]
parent = "owner"
scope = ["*"]
[org.roles."newcomer"]
parent = "owner"
scope = ["*"]
[org.roles."commands"]
parent = "owner"
scope = ["*"]
`)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	idle := org.RoleLiveState{State: org.StateIdle}
	withOrgProvider(t, orgFixtureProvider{snapshot: org.Snapshot{States: map[string]org.RoleLiveState{
		"owner": idle, "writes": idle, "silent": idle, "newcomer": idle, "commands": idle,
	}}})
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	old := time.Now().UTC().Add(-72 * time.Hour)
	seedOrgRolePresenceAt(t, paths, "writes", old, "org brief")
	seedOrgRolePresenceAt(t, paths, "silent", old, "org brief")
	for _, args := range [][]string{
		{"send", "owner", "long ago", "--role", "writes", "--home", home},
		// silent receives mail: that is no sign of life of its own.
		{"send", "silent", "are you there", "--role", "writes", "--home", home},
		{"send", "owner", "hello", "--role", "newcomer", "--home", home},
		{"send", "owner", "long ago", "--role", "commands", "--home", home},
	} {
		var stdout, stderr bytes.Buffer
		if code := runMessage(args, &stdout, &stderr); code != 0 {
			t.Fatalf("%v: exit = %d, stderr = %s", args, code, stderr.String())
		}
	}
	raw, err := sql.Open("sqlite", paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE workflow_notes SET created_at = ? WHERE body LIKE '%long ago'`, old.Format("2006-01-02 15:04:05")); err != nil {
		t.Fatal(err)
	}
	seedOrgRolePresenceAt(t, paths, "commands", time.Now().UTC(), "org brief")

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"org", "status", "--home", home, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("org status exit = %d, stderr = %s", code, stderr.String())
	}
	var rows []orgStatusOutput
	if err := json.Unmarshal(stdout.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		"owner":    {"", "off"},
		"writes":   {"message", "fresh"},
		"silent":   {"org brief", "eligible"},
		"newcomer": {"message", "fresh"},
		"commands": {"org brief", "fresh"},
	}
	if len(rows) != len(want) {
		t.Fatalf("status has %d rows, want %d: %+v", len(rows), len(want), rows)
	}
	for _, row := range rows {
		if got := [2]string{row.LastCommand, row.RecycleStatus}; got != want[row.Role] {
			t.Errorf("%s: last command and recycle = %q, want %q (last seen %s)", row.Role, got, want[row.Role], row.LastSeenAt)
		}
	}

	if err := validateAndTouchActingOrgRole(t.Context(), store, home, "writes", "agent_run"); err != nil {
		t.Errorf("the seat that writes messages was refused: %v", err)
	}
	if err := validateAndTouchActingOrgRole(t.Context(), store, home, "silent", "agent_run"); err == nil || !strings.Contains(err.Error(), "overdue for recycling") {
		t.Errorf("silent seat: err = %v, want it to stay overdue", err)
	}
}
