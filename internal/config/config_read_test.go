package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeAgedConfig(t *testing.T, path, body string, age time.Duration) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func readConfigForTest(t *testing.T, path string) []byte {
	t.Helper()
	content, err := readConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// #3073: an unchanged config file is read once, and every change to it,
// including a same-size rewrite in place, is seen on the next read.
func TestReadConfigFileReusesAnUnchangedFileAndSeesEveryChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeAgedConfig(t, path, "[daemon]\nworkers = 1\n", time.Minute)

	first := readConfigForTest(t, path)
	second := readConfigForTest(t, path)
	if string(second) != "[daemon]\nworkers = 1\n" {
		t.Fatalf("cached read = %q", second)
	}
	if &first[0] == &second[0] {
		t.Fatal("the first read returned the cache's own bytes; the reader that loaded them could alias the cache")
	}
	if third := readConfigForTest(t, path); &third[0] != &second[0] {
		t.Fatal("an unchanged, settled file was read again instead of reused")
	}

	// Same size, same inode, written in place: the new modification time
	// alone must invalidate the cached bytes.
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("2"), int64(len("[daemon]\nworkers = "))); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if got := readConfigForTest(t, path); string(got) != "[daemon]\nworkers = 2\n" {
		t.Fatalf("read after an in-place same-size rewrite = %q, want the new bytes", got)
	}
}

// A file written moments ago is never kept: a second write inside the same
// timestamp tick could otherwise leave its stat unchanged.
func TestReadConfigFileNeverKeepsARecentlyWrittenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("a = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stat, modTime, ok := statConfigFile(path)
	if !ok {
		t.Fatal("stat failed")
	}
	readConfigForTest(t, path)
	// Rewrite in place with the same size and force the same timestamp, as a
	// second write inside one coarse filesystem tick would leave it.
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("2"), 4); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	if again, _, _ := statConfigFile(path); again != stat {
		t.Fatalf("setup: stat changed (%+v -> %+v); the case needs an identical stat", stat, again)
	}
	if got := readConfigForTest(t, path); string(got) != "a = 2\n" {
		t.Fatalf("read of a racily rewritten file = %q, want the new bytes", got)
	}
}
