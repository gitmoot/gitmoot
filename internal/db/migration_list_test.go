package db

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"testing"
)

const migrationListFile = "testdata/migrations.sha256"

// A database records a migration by its position, so one that is on main must
// never change or move (#1740). This test ties the list to the code, and
// scripts/check-migration-order.sh lets CI accept only new lines at its end.
func TestMigrationListMatchesTheCode(t *testing.T) {
	content, err := os.ReadFile(migrationListFile)
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for index, migration := range migrations {
		fmt.Fprintf(&want, "%d %x\n", index+1, sha256.Sum256([]byte(migration)))
	}
	got := string(content)
	if got == want.String() {
		return
	}
	if missing, ok := strings.CutPrefix(want.String(), got); ok {
		t.Fatalf("append the new migrations to internal/db/%s:\n%s", migrationListFile, missing)
	}
	gotLines, wantLines := strings.Split(got, "\n"), strings.Split(want.String(), "\n")
	if len(gotLines) > len(wantLines) {
		t.Fatalf("internal/db/%s has %d lines, the code has only %d migrations", migrationListFile, len(gotLines)-1, len(migrations))
	}
	for index := range gotLines {
		if gotLines[index] != wantLines[index] {
			t.Fatalf("migration %d changed or moved. A migration on main stays as it is: put the change in a new one at the end.\nlist: %s\ncode: %s",
				index+1, gotLines[index], wantLines[index])
		}
	}
}
