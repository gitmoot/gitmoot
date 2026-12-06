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
// not wait contentSettle, and returns an offset a test advances the clock by.
// The clock is fixed apart from that offset, so scheduling delays cannot move
// it. It skips where no file has a content key.
func settleEverything(t *testing.T) *time.Duration {
	t.Helper()
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := statContentKey(info); !ok {
		t.Skip("no content key on this platform; every digest is a full read")
	}
	start := time.Now().Add(time.Hour)
	var offset time.Duration
	t.Cleanup(installContentClockHook(func() time.Time { return start.Add(offset) }))
	return &offset
}

// sourceDigestReads digests path as a runtime source and returns what that
// digest alone read, so a published copy's verification cannot satisfy it.
func sourceDigestReads(t *testing.T, path string) []string {
	t.Helper()
	var reads []string
	release := installContentReadHook(func(name string) { reads = append(reads, name) })
	defer release()
	if _, err := openTestStageSource(t, path).digest(); err != nil {
		t.Fatal(err)
	}
	return reads
}

// rewrite replaces path's content in place and returns once its modification
// time has moved, which a write moves together with ctime. Writes inside one
// coarse kernel tick share both, which is the case the settle rule exists
// for; settleEverything switches that rule off, so the test must leave the
// tick itself. A read-only file (a published copy) is made writable for the
// write and given its mode back, since only root may write it as it is.
func rewrite(t *testing.T, path string, content string) {
	t.Helper()
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := before.Mode().Perm(); mode&0o200 == 0 {
		if err := os.Chmod(path, mode|0o200); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
		}()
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

// #2964: a second dispatch over an unchanged runtime reads only its published
// copy, and a same-size content change, a mode change, or a same-size change
// to the published copy each forces a full read again.
func TestStageRuntimeReadsUnchangedSourcesOnce2964(t *testing.T) {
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
	// A repeat dispatch takes the source's identity from the memo and reads
	// only the published copy, which verification always reads in full.
	for range 2 {
		*reads = nil
		again, _, err := StageRuntime(home, "claude", source)
		if err != nil {
			t.Fatal(err)
		}
		if again != first || len(*reads) != 1 {
			t.Fatalf("an unchanged dispatch staged %q (first %q) and read %v; want the same path and one read, of the published copy", again, first, *reads)
		}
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
	if _, err := openTestStageSource(t, source).digest(); err != nil || len(*reads) != 1 {
		t.Fatalf("a mode change read the source %v (err %v); want a full read", *reads, err)
	}
	if _, _, err := StageRuntime(home, "claude", source); err != nil {
		t.Fatal(err)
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
	// A clock fixed before the fixtures exist keeps them younger than
	// contentSettle however long the test is paused.
	start := time.Now()
	t.Cleanup(installContentClockHook(func() time.Time { return start }))
	home := t.TempDir()
	source := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(source, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	toolchainRoot := goInstall(t, t.TempDir())
	for range 3 {
		if _, _, err := StageRuntime(home, "claude", source); err != nil {
			t.Fatal(err)
		}
		if _, err := Identify(toolchainRoot); err != nil {
			t.Fatal(err)
		}
	}
	if got := sourceDigestReads(t, source); len(got) != 1 {
		t.Fatalf("a source younger than contentSettle read %v; want a full read", got)
	}
	reads := countContentReads(t)
	if _, err := Identify(toolchainRoot); err != nil {
		t.Fatal(err)
	}
	if len(*reads) == 0 {
		t.Fatal("a toolchain younger than contentSettle was served from the memo")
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
// place after its name was derived is refused rather than published under
// that name.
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
	root := t.TempDir()
	err = stale.publish(root, "claude-test", "claude", "claude", "", identified, identified)
	if !errors.Is(err, ErrRuntimeNotStageable) {
		t.Fatalf("publishing changed bytes under the earlier digest returned %v, want ErrRuntimeNotStageable", err)
	}
	if _, statErr := os.Lstat(filepath.Join(root, "claude-test")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a refused publish left the published name behind (%v)", statErr)
	}
}

// #2964 review: a memo hit is accepted only while every descriptor still
// presents the version it was collected at.
func TestMemoHitRechecksDescriptorVersions2964(t *testing.T) {
	settleEverything(t)
	source := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(source, []byte("#!/bin/sh\nprintf 'v1\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	identified, err := openTestStageSource(t, source).digest()
	if err != nil {
		t.Fatal(err)
	}
	collected := openTestStageSource(t, source)
	rewrite(t, source, "#!/bin/sh\nprintf 'v2\\n'\n")
	reads := countContentReads(t)
	got, err := collected.digest()
	if err != nil {
		t.Fatal(err)
	}
	if got == identified || len(*reads) != 1 {
		t.Fatalf("a source collected before a write digested to %q (before the write %q) and read %v; want the new bytes read", got, identified, *reads)
	}
}

// #2964 review: verifying a published toolchain copy reads every byte, so a
// same-size change to a warm, settled copy is restaged rather than served.
func TestStageVerifiesAWarmPublishedCopyInFull2964(t *testing.T) {
	settleEverything(t)
	base := t.TempDir()
	home := filepath.Join(base, "home")
	source := goInstall(t, filepath.Join(base, "src"))
	staged, err := Stage(home, source)
	if err != nil {
		t.Fatal(err)
	}
	reads := countContentReads(t)
	for range 2 {
		*reads = nil
		if _, err := Stage(home, source); err != nil {
			t.Fatal(err)
		}
		if len(*reads) != 1 || (*reads)[0] != "bin/go" {
			t.Fatalf("a warm Stage read %v; want only the published bin/go, read in full", *reads)
		}
	}
	compiler := filepath.Join(staged, "bin", "go")
	original, err := os.ReadFile(compiler)
	if err != nil {
		t.Fatal(err)
	}
	rewrite(t, compiler, strings.Replace(string(original), "echo go", "echo og", 1))
	restaged, err := Stage(home, source)
	if err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(filepath.Join(restaged, "bin", "go")); err != nil || string(content) != string(original) {
		t.Fatalf("Stage served bin/go %q (err %v), want the source's %q", content, err, original)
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
	t.Run("runtime tree", func(t *testing.T) {
		source := filepath.Join(t.TempDir(), "claude")
		if err := os.WriteFile(source, []byte("#!/bin/sh\nprintf 'v1\\n'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		collected := openTestStageSource(t, source)
		before, ok := treeContentKey(collected.members, contentClock())
		if !ok {
			t.Fatal("the collected source is not memoizable; the test proves nothing")
		}
		var reads []string
		t.Cleanup(installContentReadHook(func(name string) {
			reads = append(reads, name)
			if len(reads) == 1 {
				rewrite(t, source, "#!/bin/sh\nprintf 'v2\\n'\n")
			}
		}))
		if _, err := collected.digest(); err != nil {
			t.Fatal(err)
		}
		if len(reads) != 1 {
			t.Fatalf("the digest read %v; want one read, across the write", reads)
		}
		if _, ok := treeDigests.load(before, contentClock()); ok {
			t.Fatal("a tree digest read across a write was cached under the version before it")
		}
	})
	t.Run("go executable", func(t *testing.T) {
		root := goInstall(t, t.TempDir())
		compiler := filepath.Join(root, "bin", "go")
		var before contentKey
		t.Cleanup(installContentReadHook(func(name string) {
			if name != "bin/go" {
				return
			}
			info, err := os.Stat(compiler)
			if err != nil {
				t.Fatal(err)
			}
			before, _ = statContentKey(info)
			rewrite(t, compiler, "#!/bin/sh\necho og\n")
		}))
		if _, err := Identify(root); err != nil {
			t.Fatal(err)
		}
		if before == (contentKey{}) {
			t.Fatal("bin/go was never read; the test proves nothing")
		}
		if _, ok := fileDigests.load(before, contentClock()); ok {
			t.Fatal("a sum read across a write was cached under the version before it")
		}
	})
}

// #2964 review: an executable's memo hit is accepted only while its open
// descriptor still presents the version the walk stat'ed, so a write between
// that stat and the lookup is read.
func TestExecutableHitRechecksItsDescriptor2964(t *testing.T) {
	settleEverything(t)
	root := goInstall(t, t.TempDir())
	first, err := Identify(root)
	if err != nil {
		t.Fatal(err)
	}
	compiler := filepath.Join(root, "bin", "go")
	release := installMemberWindowHook(func(name string) {
		if name == "bin/go" {
			rewrite(t, compiler, "#!/bin/sh\necho og\n")
		}
	})
	defer release()
	reads := countContentReads(t)
	changed, err := Identify(root)
	if err != nil {
		t.Fatal(err)
	}
	if changed == first || len(*reads) != 1 {
		t.Fatalf("bin/go written after its stat identified as %v (before %v) and read %v; want it read and a new identity", changed, first, *reads)
	}
}
