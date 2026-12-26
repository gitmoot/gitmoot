package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHubMachineLookupHonoursExpiryRevocationAndOneActivePerName(t *testing.T) {
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Date(2026, 11, 20, 1, 0, 0, 0, time.UTC)
	fingerprint := func(c byte) string { return strings.Repeat(string(c), 64) }

	mac, err := store.AddHubMachine(ctx, HubMachine{Name: "mac", Fingerprint: fingerprint('a'), Roles: []string{"b-role", "a-role", "b-role"},
		CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(mac.Roles, ",") != "a-role,b-role" {
		t.Fatalf("roles = %v, want sorted and deduplicated", mac.Roles)
	}
	found, err := store.ActiveHubMachineByFingerprint(ctx, fingerprint('a'), now)
	if err != nil || found.Name != "mac" || strings.Join(found.Roles, ",") != "a-role,b-role" {
		t.Fatalf("lookup = %+v %v", found, err)
	}
	if _, err := store.ActiveHubMachineByFingerprint(ctx, fingerprint('a'), now.Add(24*time.Hour)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired certificate: %v", err)
	}
	if _, err := store.AddHubMachine(ctx, HubMachine{Name: "mac", Fingerprint: fingerprint('b'), Roles: []string{"a-role"},
		CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); !errors.Is(err, ErrHubMachineExists) {
		t.Fatalf("second active machine with the same name: %v", err)
	}
	if _, err := store.RevokeHubMachine(ctx, "mac", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActiveHubMachineByFingerprint(ctx, fingerprint('a'), now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("revoked certificate: %v", err)
	}
	if _, err := store.RevokeHubMachine(ctx, "mac", now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("second revoke: %v", err)
	}
	if _, err := store.AddHubMachine(ctx, HubMachine{Name: "mac", Fingerprint: fingerprint('b'), Roles: []string{"a-role"},
		CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatalf("re-add after revoke: %v", err)
	}
	all, err := store.ListHubMachines(ctx, true)
	if err != nil || len(all) != 2 || all[0].RevokedAt.IsZero() || !all[1].RevokedAt.IsZero() {
		t.Fatalf("list --all = %+v %v", all, err)
	}
}

// A hub message and its attribution commit together: when the attribution
// cannot be written, no message and no notification obligation remain.
func TestCreateHubMessageRollsBackWithoutItsAttribution(t *testing.T) {
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	sent, err := store.CreateHubMessage(ctx, Message{Sender: "mac", Recipient: "deimos", Body: "attributed"}, HubWriteOrigin{MachineID: 7, Action: "message.send"})
	if err != nil {
		t.Fatal(err)
	}
	var ref string
	if err := store.db.QueryRowContext(ctx, `SELECT ref FROM hub_writes WHERE machine_id = 7 AND role = 'mac' AND action = 'message.send'`).Scan(&ref); err != nil || ref != fmt.Sprintf("message:%d", sent.ID) {
		t.Fatalf("attribution ref = %q %v", ref, err)
	}

	if _, err := store.db.ExecContext(ctx, `DROP TABLE hub_writes`); err != nil {
		t.Fatal(err)
	}
	var before, beforeWakes int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM wake_outbox`).Scan(&beforeWakes); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateHubMessage(ctx, Message{Sender: "mac", Recipient: "deimos", Body: "unattributed"}, HubWriteOrigin{MachineID: 7, Action: "message.send"}); err == nil {
		t.Fatal("a hub message was saved without its attribution")
	}
	var after, afterWakes int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM wake_outbox`).Scan(&afterWakes); err != nil {
		t.Fatal(err)
	}
	if after != before || afterWakes != beforeWakes {
		t.Fatalf("messages %d -> %d, wake rows %d -> %d: the failed attribution left a write behind", before, after, beforeWakes, afterWakes)
	}
}

func TestHubMailRoleRefusalStalled(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	limit := 15 * time.Minute
	if (HubMailRole{}).RefusalStalled(limit) {
		t.Fatal("zero role reported stalled")
	}
	if (HubMailRole{RefusingSince: base, RefusedAt: base.Add(limit)}).RefusalStalled(limit) {
		t.Fatal("exact limit reported stalled")
	}
	if !(HubMailRole{RefusingSince: base, RefusedAt: base.Add(limit + time.Second)}).RefusalStalled(limit) {
		t.Fatal("run longer than limit not reported stalled")
	}
}

func TestAddHubMachineInheritsNewestRevokedMailReport(t *testing.T) {
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	fp := func(c byte) string { return strings.Repeat(string(c), 64) }

	m1, err := store.AddHubMachine(ctx, HubMachine{Name: "m", Fingerprint: fp('a'), Roles: []string{"deimos", "gm-omp-impl"}, CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if sent, err := store.SendHubMailNotice(ctx, m1.ID, []string{"deimos"}, true, []string{"jarvis"}, "stalled", now); err != nil || !sent {
		t.Fatalf("report m1: sent=%v err=%v", sent, err)
	}
	if _, err := store.RevokeHubMachine(ctx, "m", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Re-enrolled machine inherits the open report only for the reported role.
	m2, err := store.AddHubMachine(ctx, HubMachine{Name: "m", Fingerprint: fp('b'), Roles: []string{"deimos", "gm-omp-impl"}, CreatedAt: now.Add(2 * time.Minute), ExpiresAt: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"deimos", "gm-omp-impl"} {
		if err := store.RecordHubMailClaim(ctx, m2.ID, role, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	machines, err := store.ListHubMailMachines(ctx)
	if err != nil || len(machines) != 1 || len(machines[0].Roles) != 2 || !machines[0].Roles[0].Reported || machines[0].Roles[1].Reported {
		t.Fatalf("m2 = %+v, %v; want deimos Reported=true, gm-omp-impl Reported=false", machines, err)
	}

	// Clear the report on m2, revoke m2, and re-enroll m3: m3 must inherit
	// m2's cleared state, not m1's older open report.
	if sent, err := store.SendHubMailNotice(ctx, m2.ID, []string{"deimos"}, false, []string{"jarvis"}, "recovered", now.Add(3*time.Minute)); err != nil || !sent {
		t.Fatalf("clear m2: sent=%v err=%v", sent, err)
	}
	if _, err := store.RevokeHubMachine(ctx, "m", now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	m3, err := store.AddHubMachine(ctx, HubMachine{Name: "m", Fingerprint: fp('c'), Roles: []string{"deimos"}, CreatedAt: now.Add(5 * time.Minute), ExpiresAt: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordHubMailClaim(ctx, m3.ID, "deimos", now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	machines, err = store.ListHubMailMachines(ctx)
	if err != nil || len(machines) != 1 || len(machines[0].Roles) != 1 || machines[0].Roles[0].Reported {
		t.Fatalf("m3 = %+v, %v; want Reported=false", machines, err)
	}
}

func TestHubMailRoleStallReportedMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pre-role-report.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	previous := &Store{db: raw}
	before := migrationsBefore(t, "ALTER TABLE hub_machine_roles ADD COLUMN mail_stall_reported_at")
	for version, migration := range before {
		if err := previous.applyMigration(ctx, version+1, migration); err != nil {
			t.Fatal(err)
		}
	}
	fp := func(c byte) string { return strings.Repeat(string(c), 64) }
	_, err = raw.Exec(`
INSERT INTO hub_machines(id, name, fingerprint, created_at, expires_at, revoked_at, mail_stall_reported_at) VALUES
	(1, 'reported-m', '` + fp('a') + `', '2026-12-26T10:00:00.000000000Z', '2027-12-26T10:00:00.000000000Z', '', '2026-12-26T12:00:00.000000000Z'),
	(2, 'clean-m', '` + fp('b') + `', '2026-12-26T10:00:00.000000000Z', '2027-12-26T10:00:00.000000000Z', '', ''),
	(3, 'revoked-m', '` + fp('c') + `', '2026-12-26T10:00:00.000000000Z', '2027-12-26T10:00:00.000000000Z', '2026-12-26T12:05:00.000000000Z', '2026-12-26T12:00:00.000000000Z');
INSERT INTO hub_machine_roles(machine_id, role, mail_claimed_at) VALUES
	(1, 'deimos', '2026-12-26T11:30:00.000000000Z'),
	(1, 'gm-omp-impl', ''),
	(2, 'jarvis', '2026-12-26T11:59:00.000000000Z'),
	(3, 'deimos', '2026-12-26T11:30:00.000000000Z');
`)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := openRealTestStore(t, path)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()

	machines, err := upgraded.ListHubMailMachines(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(machines) != 2 {
		t.Fatalf("machines = %+v, want 2", machines)
	}
	if machines[0].Name != "reported-m" || len(machines[0].Roles) != 1 || !machines[0].Roles[0].Reported {
		t.Fatalf("reported-m = %+v, want deimos Reported=true", machines[0])
	}
	if machines[1].Name != "clean-m" || len(machines[1].Roles) != 1 || machines[1].Roles[0].Reported {
		t.Fatalf("clean-m = %+v, want jarvis Reported=false", machines[1])
	}

	// Re-enrolling a machine revoked with an open report before the migration
	// inherits that open report on its role.
	now := time.Date(2026, 12, 26, 12, 10, 0, 0, time.UTC)
	reenrolled, err := upgraded.AddHubMachine(ctx, HubMachine{
		Name: "revoked-m", Fingerprint: fp('d'), Roles: []string{"deimos"},
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := upgraded.RecordHubMailClaim(ctx, reenrolled.ID, "deimos", now); err != nil {
		t.Fatal(err)
	}
	machines, err = upgraded.ListHubMailMachines(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range machines {
		if m.Name == "revoked-m" {
			found = true
			if len(m.Roles) != 1 || !m.Roles[0].Reported {
				t.Fatalf("re-enrolled revoked-m = %+v, want deimos Reported=true", m)
			}
		}
	}
	if !found {
		t.Fatalf("revoked-m missing from %+v", machines)
	}
}

// Both RecordHubMailRefusal and DeferRemoteNotifications must take the write
// lock before reading, so a concurrent commit from another connection makes
// them wait and succeed instead of failing immediately on upgrade.
func TestHubMailWritesWaitForConcurrentCommit(t *testing.T) {
	hold := DurableWriteBudget / 18
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, store *Store, now time.Time) (call func() error, verify func(t *testing.T))
	}{
		{
			name: "RecordHubMailRefusal",
			run: func(t *testing.T, store *Store, now time.Time) (func() error, func(*testing.T)) {
				ctx := context.Background()
				m, err := store.AddHubMachine(ctx, HubMachine{
					Name: "m", Fingerprint: strings.Repeat("a", 64), Roles: []string{"deimos"},
					CreatedAt: now, ExpiresAt: now.Add(time.Hour),
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := store.RecordHubMailClaim(ctx, m.ID, "deimos", now); err != nil {
					t.Fatal(err)
				}
				return func() error {
						return store.RecordHubMailRefusal(ctx, m.ID, "deimos", "dialog", now.Add(time.Minute), 15*time.Minute)
					}, func(t *testing.T) {
						machines, err := store.ListHubMailMachines(ctx)
						if err != nil || len(machines) != 1 || machines[0].Roles[0].RefusingReason != "dialog" {
							t.Fatalf("after refusal: %+v, %v", machines, err)
						}
					}
			},
		},
		{
			name: "DeferRemoteNotifications",
			run: func(t *testing.T, store *Store, now time.Time) (func() error, func(*testing.T)) {
				ctx := context.Background()
				stamp := now.UTC().Format(BlockedEpisodeTimeLayout)
				res, err := store.db.ExecContext(ctx, `
INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key, state,
	attempt_count, last_error, created_at, updated_at)
VALUES ('message', 1, 'deimos', 'msg:deimos', 'pending', 0, '', ?, ?)`, stamp, stamp)
				if err != nil {
					t.Fatal(err)
				}
				id, err := res.LastInsertId()
				if err != nil {
					t.Fatal(err)
				}
				var reasons map[int64]string
				return func() error {
						var err error
						reasons, err = store.DeferRemoteNotifications(ctx, []int64{id}, "remote pending", now.Add(-15*time.Minute))
						return err
					}, func(t *testing.T) {
						if reasons[id] != "remote pending" {
							t.Fatalf("reasons = %v, want remote pending", reasons)
						}
					}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "gitmoot.db")
			store, err := openCachedTestStore(t, path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			now := time.Now().UTC()
			call, verify := tc.run(t, store, now)

			wait := holdWriteLock(t, path, hold)
			defer wait()

			started := time.Now()
			if err := call(); err != nil {
				t.Fatalf("%s under a %s held write lock: %v", tc.name, hold, err)
			}
			if waited := time.Since(started); waited < hold/2 {
				t.Fatalf("%s returned after %s, less than half the %s hold: it did not wait for the write lock",
					tc.name, waited, hold)
			}
			verify(t)
		})
	}
}
