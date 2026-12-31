//go:build linux

package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/agyaddon"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
)

func TestBoardLocalSeatReauthorization(t *testing.T) {
	ctx := t.Context()
	paths := config.PathsForHome(t.TempDir())
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	seed, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := openOrgDatabase(paths)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const project = "example/widget"
	t.Setenv("GITMOOT_ORG_ROLE", "lead")
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	denied := func(s *db.Store) {
		t.Helper()
		if _, err := s.AuthenticateLocalBoard(ctx, project); !errors.Is(err, db.ErrBoardUnavailable) {
			t.Fatalf("untrusted local caller got %v", err)
		}
	}
	denied(store)
	pid := os.Getppid()
	start, err := agyaddon.ProcessStartTime(pid)
	if err != nil || db.BootID() == "" || pid <= 1 {
		t.Fatalf("need a live test runner: %v", err)
	}
	const policy = `[org.roles."owner"]
scope = ["*"]
[org.roles."lead"]
parent = "owner"
scope = ["example/widget"]
pane = "w1:p2"
[boards."example/widget"]
mode = "shadow"
activation = 1
attempt = "r7"
owner = "lead"
roster_source = "roster-7"
members = ["lead"]
reviewers = []
[boards."example/widget".seats.lead]
boot_id = %q
pid = %d
start_ticks = %d
`
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	valid := fmt.Sprintf(policy, db.BootID(), pid, start)
	write(fmt.Sprintf(policy, db.BootID(), pid, start+1))
	denied(store)
	write(fmt.Sprintf(policy, "old-boot", pid, start))
	denied(store)
	write(valid)
	p, err := store.AuthenticateLocalBoard(ctx, project)
	if err != nil || p.Role() != "lead" {
		t.Fatalf("pinned caller: %v, %v", p.Role(), err)
	}
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	open := db.BoardOpen{
		OperationID: "open-7", Project: project, Attempt: "r7", AssignmentBlock: "triple-1",
		Revision: strings.Repeat("a", 40), ExpiresAt: now.Add(time.Hour), Scopes: []string{"api"},
		Members: []db.BoardMemberInput{{Role: "lead", Scopes: []string{"api"}}},
	}
	for _, changed := range []string{
		strings.Replace(valid, `scope = ["example/widget"]`, `scope = ["example/other"]`, 1),
		strings.Replace(valid, "reviewers = []", `reviewers = ["lead"]`, 1),
		strings.Replace(valid, "activation = 1", "activation = 2", 1),
		strings.Replace(valid, "r7", "r8", 1),
		fmt.Sprintf(policy, db.BootID(), os.Getpid(), start),
		valid + "malformed = [",
	} {
		write(changed)
		if _, err := store.OpenBoard(ctx, p, open, now); !errors.Is(err, db.ErrBoardUnavailable) {
			t.Fatalf("principal survived policy change: %v", err)
		}
	}
	write(valid)
	opened, err := store.OpenBoard(ctx, p, open, now)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := openOrgDatabaseReadOnly(paths)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := reader.AuthenticateLocalBoard(ctx, project); err != nil {
		t.Fatal(err)
	}
	// A linked store in a second home must not trust that home's policy.
	alias := config.PathsForHome(t.TempDir())
	if err := config.Initialize(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(alias.ConfigFile, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(paths.Database, alias.Database); err != nil {
		t.Fatal(err)
	}
	linked, err := openOrgDatabaseReadOnly(alias)
	if err != nil {
		t.Fatal(err)
	}
	defer linked.Close()
	denied(linked)
	write(strings.Replace(valid, "shadow", "off", 1))
	denied(reader)
	var last time.Time
	runBoardMaintenance(ctx, store, now.Add(time.Minute), &last, io.Discard)
	owner, err := reader.AuthenticateBoardReconciler(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	retired, err := reader.UnresolvedBoard(ctx, owner, opened.Ref, last)
	if err != nil || retired.State != db.BoardStateRolledBack || retired.Remaining != 0 {
		t.Fatalf("retired owner lookup: %+v, %v", retired, err)
	}
	write(strings.Replace(valid, "shadow", "off", 1) + "invalid = [")
	if _, err := reader.UnresolvedBoard(ctx, owner, opened.Ref, last); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("reconciliation through broken policy: %v", err)
	}
	write("[boards.\"example/widget\"]\nmode = \"off\"\nactivation = 1\n")
	if _, err := reader.AuthenticateBoardReconciler(ctx, project); !errors.Is(err, db.ErrBoardUnavailable) {
		t.Fatalf("minimal stop switch authorized reconciliation: %v", err)
	}
	// If the sweep missed the off transition this board will instead expire.
	write(valid)
	got, err := store.MaintainBoards(ctx, now.Add(31*24*time.Hour))
	if err != nil || got.Purged != 1 || got.Expired != 0 {
		t.Fatalf("disabled board was not retired: %+v, %v", got, err)
	}

	// Org roles do not have the 64-byte limit of opaque board IDs. A role
	// accepted by the registry and seat pin must also be able to enroll.
	longRole := strings.Repeat("x", 65)
	write(strings.ReplaceAll(strings.Replace(valid, "activation = 1", "activation = 2", 1), "lead", longRole))
	p, err = store.AuthenticateLocalBoard(ctx, project)
	if err != nil || p.Role() != longRole {
		t.Fatalf("long org role: %q, %v", p.Role(), err)
	}
	open.Members[0].Role = longRole
	open.OperationID = "open-again"
	now = now.Add(32 * 24 * time.Hour)
	open.ExpiresAt = now.Add(time.Hour)
	if _, err := store.OpenBoard(ctx, p, open, now); err != nil {
		t.Fatalf("enroll authorized org role: %v", err)
	}
}
