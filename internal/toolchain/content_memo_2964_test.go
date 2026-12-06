package toolchain

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// countContentReads counts the files a digest reads, by name.
func countContentReads(t *testing.T) *[]string {
	t.Helper()
	var reads []string
	t.Cleanup(installContentReadHook(func(name string) { reads = append(reads, name) }))
	return &reads
}

// settleEverything makes every existing file count as settled, so a test need
// not wait contentSettle. It skips where no file has a content key.
func settleEverything(t *testing.T) {
	t.Helper()
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := statContentKey(info); !ok {
		t.Skip("no content key on this platform; every digest is a full read")
	}
	t.Cleanup(installContentClockHook(func() time.Time { return time.Now().Add(time.Hour) }))
}

// rewrite replaces path's content in place and returns once its modification
// time has moved, which a write moves together with ctime. Writes inside one
// coarse kernel tick share both, which is the case the settle rule exists
// for; settleEverything switches that rule off, so the test must leave the
// tick itself.
func rewrite(t *testing.T, path string, content string) {
	t.Helper()
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for range 400 {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString(content); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(before, after) {
			t.Fatal("rewrite replaced the inode; the test needs an in-place change")
		}
		if !after.ModTime().Equal(before.ModTime()) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s kept its modification time across 2 s of rewrites", path)
}

// #2964: a second dispatch over an unchanged runtime reads no file content, and
// a same-size content change, a mode change, or a same-size change to the
// published copy each forces a full read again.
func TestStageRuntimeReadsUnchangedTreesOnce2964(t *testing.T) {
	settleEverything(t)
	home := t.TempDir()
	source := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(source, []byte("#!/bin/sh\nprintf 'v1\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	reads := countContentReads(t)
	first, _, err := StageRuntime(home, "claude", source)
	if err != nil {
		t.Fatal(err)
	}
	// The first dispatch publishes, so its published copy is new; a second
	// one validates that copy in full, and only a third has nothing to read.
	if _, _, err := StageRuntime(home, "claude", source); err != nil {
		t.Fatal(err)
	}
	*reads = nil
	again, _, err := StageRuntime(home, "claude", source)
	if err != nil {
		t.Fatal(err)
	}
	if again != first || len(*reads) != 0 {
		t.Fatalf("an unchanged dispatch staged %q (first %q) and read %v; want the same path and no reads", again, first, *reads)
	}

	rewrite(t, source, "#!/bin/sh\nprintf 'v2\\n'\n")
	*reads = nil
	second, _, err := StageRuntime(home, "claude", source)
	if err != nil {
		t.Fatal(err)
	}
	if len(*reads) == 0 || second == first {
		t.Fatalf("a same-size source change read %v and staged %q (first %q); want a full read and a new path", *reads, second, first)
	}
	if output, err := exec.Command(second).CombinedOutput(); err != nil || strings.TrimSpace(string(output)) != "v2" {
		t.Fatalf("staged copy ran %q (err %v), want v2", output, err)
	}

	if err := os.Chmod(source, 0o555); err != nil {
		t.Fatal(err)
	}
	*reads = nil
	if _, _, err := StageRuntime(home, "claude", source); err != nil {
		t.Fatal(err)
	}
	if len(*reads) == 0 {
		t.Fatal("a mode change was served from the memo; want a full read")
	}

	published, err := StagedRuntimeRoot(home, second)
	if err != nil {
		t.Fatal(err)
	}
	rewrite(t, filepath.Join(published, "claude"), "#!/bin/sh\nprintf 'v3\\n'\n")
	if _, _, err := StageRuntime(home, "claude", source); !errors.Is(err, ErrRuntimeNotStageable) {
		t.Fatalf("a same-size change to the published copy returned %v, want ErrRuntimeNotStageable", err)
	}
}

// #2964: without settling, a file written moments ago is read every time, so
// a second write inside the same ctime tick cannot be served a stale digest.
func TestUnsettledFilesAreAlwaysRead2964(t *testing.T) {
	home := t.TempDir()
	source := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(source, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	reads := countContentReads(t)
	for range 3 {
		if _, _, err := StageRuntime(home, "claude", source); err != nil {
			t.Fatal(err)
		}
	}
	*reads = nil
	if _, _, err := StageRuntime(home, "claude", source); err != nil {
		t.Fatal(err)
	}
	if len(*reads) == 0 {
		t.Fatal("a file younger than contentSettle was served from the memo")
	}
	*reads = nil
	toolchainRoot := goInstall(t, t.TempDir())
	if _, err := Identify(toolchainRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := Identify(toolchainRoot); err != nil {
		t.Fatal(err)
	}
	if len(*reads) < 2 {
		t.Fatalf("identifying a fresh toolchain twice read %v; want every executable both times", *reads)
	}
}

// #2964: identifying an unchanged toolchain again reads no executable, and a
// same-size change to one is read and changes the fingerprint.
func TestIdentifyReadsUnchangedExecutablesOnce2964(t *testing.T) {
	settleEverything(t)
	root := goInstall(t, t.TempDir())
	reads := countContentReads(t)
	first, err := Identify(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(*reads) == 0 {
		t.Fatal("the first identification read nothing; the test proves nothing")
	}
	*reads = nil
	again, err := Identify(root)
	if err != nil {
		t.Fatal(err)
	}
	if again != first || len(*reads) != 0 {
		t.Fatalf("an unchanged toolchain identified as %v (first %v) and read %v; want the same identity and no reads", again, first, *reads)
	}
	rewrite(t, filepath.Join(root, "bin", "go"), "#!/bin/sh\necho og\n")
	*reads = nil
	changed, err := Identify(root)
	if err != nil {
		t.Fatal(err)
	}
	if changed == first || len(*reads) != 1 {
		t.Fatalf("a same-size change to bin/go identified as %v (first %v) and read %v; want a new identity and one read", changed, first, *reads)
	}
}
