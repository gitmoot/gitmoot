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
// not wait contentSettle, and returns the clock's offset from now for a test
// to advance. It skips where no file has a content key.
func settleEverything(t *testing.T) *time.Duration {
	t.Helper()
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := statContentKey(info); !ok {
		t.Skip("no content key on this platform; every digest is a full read")
	}
	offset := time.Hour
	t.Cleanup(installContentClockHook(func() time.Time { return time.Now().Add(offset) }))
	return &offset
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

// openTestStageSource opens path as StageRuntime would.
func openTestStageSource(t *testing.T, path string) *stageSource {
	t.Helper()
	boundary, relative, packaged := runtimeBoundary(path)
	source, err := openStageSource(boundary, relative, packaged)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(source.close)
	return source
}

// #2964 review: publishing hashes the bytes it copies. A source rewritten in
// place after its name was derived - here with the member's earlier stats
// still in hand, so its digest is served from the memo - is refused.
func TestPublishRefusesBytesThatDifferFromTheIdentifiedDigest2964(t *testing.T) {
	settleEverything(t)
	source := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(source, []byte("#!/bin/sh\nprintf 'v1\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := openTestStageSource(t, source).digest(); err != nil {
		t.Fatal(err)
	}
	stale := openTestStageSource(t, source)
	identified, err := stale.digest()
	if err != nil {
		t.Fatal(err)
	}
	rewrite(t, source, "#!/bin/sh\nprintf 'v2\\n'\n")
	if again, err := stale.digest(); err != nil || again != identified {
		t.Fatalf("the stale source digested to %q (err %v); this test needs the memo to serve %q", again, err, identified)
	}
	root := t.TempDir()
	err = stale.publish(root, "claude-test", "claude", "claude", "", identified, identified)
	if !errors.Is(err, ErrRuntimeNotStageable) {
		t.Fatalf("publishing changed bytes under the earlier digest returned %v, want ErrRuntimeNotStageable", err)
	}
	if _, statErr := os.Lstat(filepath.Join(root, "claude-test")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a refused publish left the published name behind (%v)", statErr)
	}
}

// #2964 review: a memoized digest is trusted for contentMemoLifetime, then
// the content is read again even though no timestamp moved.
func TestMemoizedDigestsExpire2964(t *testing.T) {
	offset := settleEverything(t)
	source := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(source, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := goInstall(t, t.TempDir())
	reads := countContentReads(t)
	check := func(wantRead bool) {
		t.Helper()
		*reads = nil
		if _, err := openTestStageSource(t, source).digest(); err != nil {
			t.Fatal(err)
		}
		if _, err := Identify(root); err != nil {
			t.Fatal(err)
		}
		if got := len(*reads) == 2; got != wantRead || (!wantRead && len(*reads) != 0) {
			t.Fatalf("at clock offset %v read %v; want both files read=%v", *offset, *reads, wantRead)
		}
	}
	check(true)
	check(false)
	*offset += contentMemoLifetime - time.Second
	check(false)
	*offset += 2 * time.Second
	check(true)
	check(false)
}

// #2964 review: a digest whose read overlapped a write is not cached under
// the version collected before that write.
func TestDigestReadAcrossAWriteIsNotCached2964(t *testing.T) {
	settleEverything(t)
	source := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(source, []byte("#!/bin/sh\nprintf 'v1\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	first, second := openTestStageSource(t, source), openTestStageSource(t, source)
	var reads []string
	release := installContentReadHook(func(name string) {
		reads = append(reads, name)
		if len(reads) == 1 {
			rewrite(t, source, "#!/bin/sh\nprintf 'v2\\n'\n")
		}
	})
	if _, err := first.digest(); err != nil {
		t.Fatal(err)
	}
	if _, err := second.digest(); err != nil {
		t.Fatal(err)
	}
	if len(reads) != 2 {
		t.Fatalf("a caller holding the pre-write version read %v; want a full read after a digest that overlapped the write", reads)
	}
	release()

	root := goInstall(t, t.TempDir())
	compiler := filepath.Join(root, "bin", "go")
	var before contentKey
	release = installContentReadHook(func(name string) {
		if name != "bin/go" {
			return
		}
		info, err := os.Stat(compiler)
		if err != nil {
			t.Fatal(err)
		}
		before, _ = statContentKey(info)
		rewrite(t, compiler, "#!/bin/sh\necho og\n")
	})
	defer release()
	if _, err := Identify(root); err != nil {
		t.Fatal(err)
	}
	if before == (contentKey{}) {
		t.Fatal("bin/go was never read; the test proves nothing")
	}
	if _, ok := fileDigests.load(before, contentClock()); ok {
		t.Fatal("a sum read across a write was cached under the version before it")
	}
}
