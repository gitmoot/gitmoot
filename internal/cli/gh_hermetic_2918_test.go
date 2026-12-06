package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// Production code execs `gh` by name with the inherited environment. Under
// go test that must reach TestMain's failing stub with no credential in
// sight, never the operator's authenticated gh: tests driving fake
// repositories spent ~420 REST calls of the shared quota in 20 minutes (#2918).
// Everything is checked before anything is executed, so a regressed isolation
// fails here without the guard itself making an authenticated request.
func TestGHUnderGoTestIsTheHermeticStub2918(t *testing.T) {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if _, set := os.LookupEnv(name); set {
			t.Fatalf("%s is visible to tests; a gh reached by a rebuilt PATH would spend the operator's quota", name)
		}
	}
	configDir := os.Getenv("GH_CONFIG_DIR")
	if configDir == "" {
		t.Fatal("GH_CONFIG_DIR is unset; a real gh would read the operator's ~/.config/gh credentials")
	}
	if entries, err := os.ReadDir(configDir); err != nil || len(entries) != 0 {
		t.Fatalf("GH_CONFIG_DIR %s = %d entries, %v; want an empty, readable dir", configDir, len(entries), err)
	}
	resolved, err := exec.LookPath("gh")
	if err != nil || hermeticGHPath == "" || resolved != hermeticGHPath {
		t.Fatalf("gh resolves to %q (err %v), not this run's stub %q; refusing to execute it", resolved, err, hermeticGHPath)
	}
	output, err := exec.Command(resolved, "auth", "status").CombinedOutput()
	if err == nil || !strings.Contains(string(output), hermeticGHStubMarker) {
		t.Fatalf("gh under go test is not the hermetic stub: %v\n%s", err, output)
	}
}

// isolateForTest runs setup with PATH, GH_CONFIG_DIR and the recorded stub
// restored afterwards, so a case cannot leak into the rest of the package.
func isolateForTest(t *testing.T, root string) (*hermeticGHInstall, error) {
	t.Helper()
	for _, name := range []string{"PATH", "GH_CONFIG_DIR", "GH_PROMPT_DISABLED"} {
		t.Setenv(name, os.Getenv(name))
	}
	saved := hermeticGHPath
	t.Cleanup(func() { hermeticGHPath = saved })
	inst, err := isolateTestsFromGitHub(root)
	if inst != nil {
		t.Cleanup(func() { _ = inst.remove() })
	}
	return inst, err
}

// requireSameDir fails unless a and b name the same directory.
func requireSameDir(t *testing.T, what, a, b string) {
	t.Helper()
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	if aerr != nil || berr != nil || !os.SameFile(ai, bi) {
		t.Fatalf("%s: %s is not the directory %s (%v, %v)", what, a, b, aerr, berr)
	}
}

// requireRemoved removes inst and checks its directory is gone.
func requireRemoved(t *testing.T, what string, inst *hermeticGHInstall, physical string) {
	t.Helper()
	if err := inst.remove(); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if _, err := os.Stat(physical); !os.IsNotExist(err) {
		t.Fatalf("%s: %s still exists: %v", what, physical, err)
	}
}

// Concurrent test binaries can share a temp root (#2923 review). Each process
// must get its own stub and an empty config, whatever an earlier run left at
// the old fixed path, and cleanup removes only its own directory.
func TestHermeticGHDirIsPrivatePerProcess2918(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, "gh-hermetic", "config")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "hosts.yml"), []byte("github.com:\n  oauth_token: STALE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := isolateForTest(t, root)
	if err != nil {
		t.Fatal(err)
	}
	firstStub := hermeticGHPath
	second, err := isolateTestsFromGitHub(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = second.remove() })
	if first.dir == second.dir || firstStub == hermeticGHPath {
		t.Fatalf("two processes share %s (stubs %s, %s)", first.dir, firstStub, hermeticGHPath)
	}
	if entries, err := os.ReadDir(os.Getenv("GH_CONFIG_DIR")); err != nil || len(entries) != 0 {
		t.Fatalf("GH_CONFIG_DIR = %d entries, %v; want empty", len(entries), err)
	}
	for _, bad := range []string{"", ".", "..", "gh-hermetic", "gh-hermetic-x/..", "../" + filepath.Base(first.dir)} {
		handle, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := (&hermeticGHInstall{root: handle, name: bad}).remove(); err == nil {
			t.Fatalf("remove of name %q was allowed", bad)
		}
	}
	requireRemoved(t, "first", first, first.dir)
	if _, err := os.Stat(hermeticGHPath); err != nil {
		t.Fatalf("removing one process's directory touched another's stub: %v", err)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("cleanup touched a directory it did not make: %v", err)
	}
}

// A temp root containing the PATH list separator splits the stub directory
// into two PATH entries and `gh` falls through to whatever comes next (#2923
// review). Setup must refuse that before any test runs, not install a stub
// nothing can find.
func TestHermeticGHRefusesAnUnrepresentableStubDir2918(t *testing.T) {
	root := filepath.Join(t.TempDir(), "with"+string(os.PathListSeparator)+"colon")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	saved := hermeticGHPath
	inst, err := isolateForTest(t, root)
	if err == nil {
		t.Fatalf("setup accepted stub dir %s, which PATH cannot represent; gh resolves outside it", inst.dir)
	}
	if hermeticGHPath != saved {
		t.Fatalf("refused setup still recorded stub %q", hermeticGHPath)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("refused setup left %d entries in %s (%v)", len(entries), root, err)
	}
}

// A relative TMPDIR is a valid temp root (#2923 review): setup must install
// an absolute stub that `gh` resolves to, and cleanup must still find it.
func TestHermeticGHAcceptsARelativeTempRoot2918(t *testing.T) {
	t.Chdir(t.TempDir())
	inst, err := isolateForTest(t, ".")
	if err != nil {
		t.Fatalf("setup refused the relative temp root: %v", err)
	}
	if !filepath.IsAbs(hermeticGHPath) {
		t.Fatalf("stub %q is relative", hermeticGHPath)
	}
	if resolved, err := exec.LookPath("gh"); err != nil || resolved != hermeticGHPath {
		t.Fatalf("gh resolves to %q (err %v), want %q", resolved, err, hermeticGHPath)
	}
	requireRemoved(t, "relative", inst, inst.dir)
}

// A `..` after a symlink is resolved by the kernel against the link's target,
// whether the root is relative to a cwd reached through the link or absolute
// (#2923 review). The stub must land in the directory the kernel names, and
// cleanup must find it there.
func TestHermeticGHFollowsTheKernelThroughSymlinks2918(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work, target := filepath.Join(base, "physical", "work"), filepath.Join(base, "physical", "physical-only")
	for _, dir := range []string{work, target, filepath.Join(base, "logical")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(base, "logical", "link")
	if err := os.Symlink(work, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(link)
	t.Setenv("PWD", link)
	for _, root := range []string{"../physical-only", link + "/../physical-only"} {
		inst, err := isolateForTest(t, root)
		if err != nil {
			t.Fatalf("root %q: setup failed: %v", root, err)
		}
		requireSameDir(t, root, filepath.Dir(inst.dir), target)
		if resolved, err := exec.LookPath("gh"); err != nil || resolved != hermeticGHPath {
			t.Fatalf("root %q: gh resolves to %q (err %v), want %q", root, resolved, err, hermeticGHPath)
		}
		physical, err := filepath.EvalSymlinks(inst.dir)
		if err != nil {
			t.Fatal(err)
		}
		requireRemoved(t, root, inst, physical)
	}
}

// Any TMPDIR spelling that names the right directory and that a child in any
// working directory can execute the stub through is usable, so setup must find
// it (#2923 review); one no child can rely on is refused before tests run.
func TestHermeticGHUsesAPathSafeSpelling2918(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sep := string(os.PathListSeparator)
	colonTarget, plainTarget := filepath.Join(base, "with"+sep+"sep"), filepath.Join(base, "plain")
	alias, colonAlias := filepath.Join(base, "alias"), filepath.Join(base, "alias"+sep+"sep")
	for _, dir := range []string{colonTarget, plainTarget, filepath.Join(base, "pivot")} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{alias: colonTarget, colonAlias: plainTarget,
		filepath.Join(base, "via-proc"): "/proc/self/cwd/alias"} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(base)
	_, procErr := os.Stat("/proc/self/cwd/plain")
	for _, tc := range []struct{ root, wantPATH, wantDir string }{
		{alias, alias, colonTarget},
		{alias + string(os.PathSeparator), alias, colonTarget},
		{"alias", alias, colonTarget},
		{filepath.Join(base, "pivot") + "/../alias", alias, colonTarget},
		{colonAlias, plainTarget, plainTarget},
		// /proc/self/cwd names another directory for a child that changes
		// directory, so the stable physical spelling must win.
		{"/proc/self/cwd/plain/", plainTarget, plainTarget},
	} {
		if strings.HasPrefix(tc.root, "/proc/") && procErr != nil {
			t.Logf("skipping %s: %v", tc.root, procErr)
			continue
		}
		inst, err := isolateForTest(t, tc.root)
		if err != nil {
			t.Fatalf("root %q: setup failed: %v", tc.root, err)
		}
		if onPATH := filepath.Dir(inst.dir); onPATH != tc.wantPATH {
			t.Fatalf("root %q: stub dir %s is on PATH under %s, want %s", tc.root, inst.dir, onPATH, tc.wantPATH)
		}
		requireSameDir(t, tc.root, filepath.Dir(inst.dir), tc.wantDir)
		if resolved, err := exec.LookPath("gh"); err != nil || resolved != hermeticGHPath {
			t.Fatalf("root %q: gh resolves to %q (err %v), want %q", tc.root, resolved, err, hermeticGHPath)
		}
		physical := filepath.Join(tc.wantDir, filepath.Base(inst.dir))
		requireRemoved(t, tc.root, inst, physical)
	}
	if procErr != nil {
		return
	}
	// The only separator-free spellings depend on the working directory,
	// directly or through a link to /proc/self/cwd.
	for _, root := range []string{"/proc/self/cwd/alias/", filepath.Join(base, "via-proc")} {
		if inst, err := isolateForTest(t, root); err == nil {
			t.Fatalf("root %q: setup accepted the cwd-dependent stub dir %s", root, inst.dir)
		}
		if entries, err := os.ReadDir(colonTarget); err != nil || len(entries) != 0 {
			t.Fatalf("root %q: refused setup left %d entries in %s (%v)", root, len(entries), colonTarget, err)
		}
	}
}

// A physical temp root near PATH_MAX cannot hold the stub's directory name,
// and below a short alias it may not even be expandable, but the short alias
// still works: setup must fall back to it rather than stop the suite (#2923
// review).
func TestHermeticGHFallsBackFromALongPhysicalRoot2918(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	long := base
	for len(long) < 4080 {
		long = filepath.Join(long, strings.Repeat("d", min(200, 4080-len(long))))
	}
	if err := os.MkdirAll(long, 0o755); err != nil {
		t.Skipf("cannot make a %d-byte directory here: %v", len(long), err)
	}
	alias := filepath.Join(base, "short")
	if err := os.Symlink(long, alias); err != nil {
		t.Fatal(err)
	}
	// Made through the alias: its expanded spelling is past PATH_MAX.
	child := filepath.Join(alias, "child-beyond-path-max")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{alias, child} {
		inst, err := isolateForTest(t, root)
		if err != nil {
			t.Fatalf("root %q: setup refused a usable short spelling of a long root: %v", root, err)
		}
		if filepath.Dir(inst.dir) != root {
			t.Fatalf("root %q: stub dir %s, want it under %s", root, inst.dir, root)
		}
		if resolved, err := exec.LookPath("gh"); err != nil || resolved != hermeticGHPath {
			t.Fatalf("root %q: gh resolves to %q (err %v), want %q", root, resolved, err, hermeticGHPath)
		}
		requireRemoved(t, root, inst, inst.dir)
	}
	// A relative root from a cwd whose physical path is past PATH_MAX
	// resolves through the shell's short PWD spelling.
	t.Chdir(child)
	inst, err := isolateForTest(t, ".")
	if err != nil {
		t.Fatalf("relative root from a long physical cwd: setup refused it: %v", err)
	}
	if filepath.Dir(inst.dir) != child {
		t.Fatalf("relative root: stub dir %s, want it under %s", inst.dir, child)
	}
	requireRemoved(t, "relative", inst, inst.dir)
}

// Cleanup removes the directory setup made, even after the alias TMPDIR named
// it by is gone (#2923 review). The target carries the PATH list separator,
// so setup can only have gone through the alias (#2938).
func TestHermeticGHCleanupSurvivesAVanishedAlias2918(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target, alias := filepath.Join(base, "tar"+string(os.PathListSeparator)+"get"), filepath.Join(base, "alias")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	inst, err := isolateForTest(t, alias)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(inst.dir) != alias {
		t.Fatalf("stub dir %s was not set up through the alias %s", inst.dir, alias)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := inst.remove(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("target after cleanup = %d entries, %v; want the stub dir gone", len(entries), err)
	}
}

// #2938: a spelling that reaches the temp root through /proc/self/cwd names
// it only from working directories at the depth the check ran in, however
// many links lead there. Setup must refuse it rather than install a stub a
// deeper child cannot find.
func TestHermeticGHRefusesASpellingThroughProcSelfCwd2938(t *testing.T) {
	if _, err := os.Stat("/proc/self/cwd"); err != nil {
		t.Skip("no /proc/self/cwd here")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The root itself carries the list separator, so only the alias could
	// carry the stub.
	root := filepath.Join(base, "ro"+string(os.PathListSeparator)+"ot")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	viaCwd := filepath.Join(base, "via-cwd")
	if err := os.Symlink("/proc/self/cwd"+strings.Repeat("/..", 64)+root, viaCwd); err != nil {
		t.Fatal(err)
	}
	indirect := filepath.Join(base, "indirect")
	if err := os.Symlink(viaCwd, indirect); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{viaCwd, indirect} {
		if info, err := os.Stat(alias); err != nil || !info.IsDir() {
			t.Fatalf("%s does not reach the root from here (%v); the test proves nothing", alias, err)
		}
		if inst, err := isolateForTest(t, alias); err == nil {
			t.Fatalf("setup accepted %s, which resolves through /proc/self/cwd, as stub dir %s", alias, inst.dir)
		}
	}
}

// The /proc walk needs only search permission on the directories it passes:
// a seat may traverse an ancestor of its TMPDIR it cannot list, and its temp
// root must still be accepted (#2970 review). Root bypasses the permission,
// so only a non-root run can fail here.
func TestHermeticGHWalksAnAncestorItCannotList2970(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("search-only directory handles are linux-only here")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(base, "locked")
	root := filepath.Join(locked, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if viaProc, err := resolvesThroughProc(root); err != nil || viaProc {
		t.Fatalf("resolvesThroughProc(%s) = %v, %v; want false with no error through a search-only ancestor", root, viaProc, err)
	}
	if spellings, err := tempRootPATHSpellings(root); err != nil || !slices.Contains(spellings, root) {
		t.Fatalf("tempRootPATHSpellings(%s) = %q, %v; want the physical root accepted", root, spellings, err)
	}
}
