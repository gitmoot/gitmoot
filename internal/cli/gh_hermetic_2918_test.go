package cli

import (
	"os"
	"os/exec"
	"path/filepath"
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
	if err == nil || !strings.Contains(string(output), "disabled under go test (#2918)") {
		t.Fatalf("gh under go test is not the hermetic stub: %v\n%s", err, output)
	}
}

// Concurrent test binaries can share a temp root (#2923 review). Each process
// must get its own stub and an empty config, whatever an earlier run left at
// the old fixed path, and cleanup removes only its own directory.
func TestHermeticGHDirIsPrivatePerProcess2918(t *testing.T) {
	for _, name := range []string{"PATH", "GH_CONFIG_DIR", "GH_PROMPT_DISABLED"} {
		t.Setenv(name, os.Getenv(name))
	}
	saved := hermeticGHPath
	t.Cleanup(func() { hermeticGHPath = saved })
	root := t.TempDir()
	stale := filepath.Join(root, "gh-hermetic", "config")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "hosts.yml"), []byte("github.com:\n  oauth_token: STALE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := isolateTestsFromGitHub(root)
	if err != nil {
		t.Fatal(err)
	}
	firstStub := hermeticGHPath
	second, err := isolateTestsFromGitHub(root)
	if err != nil {
		t.Fatal(err)
	}
	if first == second || firstStub == hermeticGHPath {
		t.Fatalf("two processes share %s (stubs %s, %s)", first, firstStub, hermeticGHPath)
	}
	if entries, err := os.ReadDir(os.Getenv("GH_CONFIG_DIR")); err != nil || len(entries) != 0 {
		t.Fatalf("GH_CONFIG_DIR = %d entries, %v; want empty", len(entries), err)
	}
	for _, bad := range []string{root, filepath.Dir(root), filepath.Join(root, "gh-hermetic"), filepath.Join(first, "bin")} {
		if err := removeHermeticGHDir(root, bad); err == nil {
			t.Fatalf("removeHermeticGHDir(%q) was allowed", bad)
		}
	}
	if err := removeHermeticGHDir(root, first); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("%s still exists: %v", first, err)
	}
	if _, err := os.Stat(hermeticGHPath); err != nil {
		t.Fatalf("removing one process's directory touched another's stub: %v", err)
	}
}

// A temp root containing the PATH list separator splits the stub directory
// into two PATH entries and `gh` falls through to whatever comes next (#2923
// review). Setup must refuse that before any test runs, not install a stub
// nothing can find.
func TestHermeticGHRefusesAnUnrepresentableStubDir2918(t *testing.T) {
	for _, name := range []string{"PATH", "GH_CONFIG_DIR", "GH_PROMPT_DISABLED"} {
		t.Setenv(name, os.Getenv(name))
	}
	saved := hermeticGHPath
	t.Cleanup(func() { hermeticGHPath = saved })
	root := filepath.Join(t.TempDir(), "with"+string(os.PathListSeparator)+"colon")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := isolateTestsFromGitHub(root)
	if err == nil {
		t.Fatalf("setup accepted stub dir %s, which PATH cannot represent; gh resolves outside it", dir)
	}
	if hermeticGHPath != saved {
		t.Fatalf("refused setup still recorded stub %q", hermeticGHPath)
	}
	if err := removeHermeticGHDir(root, dir); err != nil {
		t.Fatal(err)
	}
}

// A relative TMPDIR is a valid temp root (#2923 review): setup must install
// an absolute stub that `gh` resolves to, and cleanup must still find it.
func TestHermeticGHAcceptsARelativeTempRoot2918(t *testing.T) {
	for _, name := range []string{"PATH", "GH_CONFIG_DIR", "GH_PROMPT_DISABLED"} {
		t.Setenv(name, os.Getenv(name))
	}
	saved := hermeticGHPath
	t.Cleanup(func() { hermeticGHPath = saved })
	t.Chdir(t.TempDir())
	dir, err := isolateTestsFromGitHub(".")
	if err != nil {
		t.Fatalf("setup refused the relative temp root: %v", err)
	}
	if !filepath.IsAbs(hermeticGHPath) {
		t.Fatalf("stub %q is relative", hermeticGHPath)
	}
	if resolved, err := exec.LookPath("gh"); err != nil || resolved != hermeticGHPath {
		t.Fatalf("gh resolves to %q (err %v), want %q", resolved, err, hermeticGHPath)
	}
	if err := removeHermeticGHDir(".", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("%s still exists: %v", dir, err)
	}
}

// A `..` after a symlink is resolved by the kernel against the link's target,
// whether the root is relative to a cwd reached through the link or absolute
// (#2923 review). The stub must land in the directory the kernel names, and
// cleanup must find it there.
func TestHermeticGHFollowsTheKernelThroughSymlinks2918(t *testing.T) {
	for _, name := range []string{"PATH", "GH_CONFIG_DIR", "GH_PROMPT_DISABLED"} {
		t.Setenv(name, os.Getenv(name))
	}
	saved := hermeticGHPath
	t.Cleanup(func() { hermeticGHPath = saved })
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
		dir, err := isolateTestsFromGitHub(root)
		if err != nil {
			t.Fatalf("root %q: setup failed: %v", root, err)
		}
		if filepath.Dir(dir) != target {
			t.Fatalf("root %q: stub dir %s, want it in %s", root, dir, target)
		}
		if resolved, err := exec.LookPath("gh"); err != nil || resolved != hermeticGHPath {
			t.Fatalf("root %q: gh resolves to %q (err %v), want %q", root, resolved, err, hermeticGHPath)
		}
		if err := removeHermeticGHDir(root, dir); err != nil {
			t.Fatalf("root %q: %v", root, err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("root %q: %s still exists: %v", root, dir, err)
		}
	}
}

// Any absolute TMPDIR spelling that names the right directory and fits in PATH
// is usable, so the setup must find it: a clean alias whose target's name
// carries the PATH separator, the same alias with a trailing slash, and an
// alias carrying the separator whose physical target does not.
func TestHermeticGHUsesAPathSafeSpelling2918(t *testing.T) {
	for _, name := range []string{"PATH", "GH_CONFIG_DIR", "GH_PROMPT_DISABLED"} {
		t.Setenv(name, os.Getenv(name))
	}
	saved := hermeticGHPath
	t.Cleanup(func() { hermeticGHPath = saved })
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sep := string(os.PathListSeparator)
	colonTarget, plainTarget := filepath.Join(base, "with"+sep+"sep"), filepath.Join(base, "plain")
	alias, colonAlias := filepath.Join(base, "alias"), filepath.Join(base, "alias"+sep+"sep")
	for _, dir := range []string{colonTarget, plainTarget} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(colonTarget, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(plainTarget, colonAlias); err != nil {
		t.Fatal(err)
	}
	// /proc/self/cwd names a different directory for a child that changes
	// directory, so the stable physical spelling must win when it fits PATH.
	t.Chdir(base)
	cwdDependent := "/proc/self/cwd/plain/"
	for _, tc := range []struct{ root, wantParent string }{
		{alias, alias},
		{alias + string(os.PathSeparator), alias},
		{colonAlias, plainTarget},
		{cwdDependent, plainTarget},
	} {
		if tc.root == cwdDependent {
			if _, err := os.Stat(cwdDependent); err != nil {
				t.Logf("skipping %s: %v", cwdDependent, err)
				continue
			}
		}
		dir, err := isolateTestsFromGitHub(tc.root)
		if err != nil {
			t.Fatalf("root %q: setup failed: %v", tc.root, err)
		}
		if filepath.Dir(dir) != tc.wantParent {
			t.Fatalf("root %q: stub dir %s, want it in %s", tc.root, dir, tc.wantParent)
		}
		if resolved, err := exec.LookPath("gh"); err != nil || resolved != hermeticGHPath {
			t.Fatalf("root %q: gh resolves to %q (err %v), want %q", tc.root, resolved, err, hermeticGHPath)
		}
		if err := removeHermeticGHDir(tc.root, dir); err != nil {
			t.Fatalf("root %q: %v", tc.root, err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("root %q: %s still exists: %v", tc.root, dir, err)
		}
	}
}
