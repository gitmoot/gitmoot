package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"
)

func readConfigForTest(t *testing.T, path string) string {
	t.Helper()
	content, err := readConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func rewriteConfigByteInPlace(t *testing.T, path string, offset int64, b byte) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte{b}, offset); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// settledConfig writes body and waits until its status change time is older
// than the racy window, so readConfigFile may keep it.
func settledConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, changed, ok := statConfigFile(path)
	if !ok {
		t.Fatal("stat failed")
	}
	time.Sleep(time.Until(changed.Add(configFileRacyWindow + 50*time.Millisecond)))
	return path
}

// #3073: an unchanged config file is read once, and a same-size in-place
// edit is seen on the next read even when the editor restores the old
// modification time (touch -r, cp -p): the status change time moved anyway.
func TestReadConfigFileReusesAnUnchangedFileAndSeesEveryEdit(t *testing.T) {
	path := settledConfig(t, "[daemon]\nworkers = 1\n")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	first := readConfigForTest(t, path)
	second := readConfigForTest(t, path)
	if second != "[daemon]\nworkers = 1\n" {
		t.Fatalf("cached read = %q", second)
	}
	if unsafe.StringData(first) != unsafe.StringData(second) {
		t.Fatal("an unchanged, settled file was read again instead of reused")
	}
	if third := readConfigForTest(t, path); unsafe.StringData(third) != unsafe.StringData(second) {
		t.Fatal("an unchanged, settled file was read again instead of reused")
	}

	rewriteConfigByteInPlace(t, path, int64(len("[daemon]\nworkers = ")), '2')
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got := readConfigForTest(t, path); got != "[daemon]\nworkers = 2\n" {
		t.Fatalf("read after a same-size edit that restored the mtime = %q, want the new bytes", got)
	}
}

// A file changed moments ago is never kept: a second write inside the same
// coarse timestamp tick could leave its whole stat unchanged.
func TestReadConfigFileNeverKeepsARecentlyChangedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("a = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	readConfigForTest(t, path)
	second := readConfigForTest(t, path)
	if third := readConfigForTest(t, path); unsafe.StringData(third) == unsafe.StringData(second) {
		t.Fatal("a file changed moments ago was served from the cache")
	}
}
