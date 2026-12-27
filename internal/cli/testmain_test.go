package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	gitutil "github.com/gitmoot/gitmoot/internal/git"
	"github.com/gitmoot/gitmoot/internal/sandbox"
	"github.com/gitmoot/gitmoot/internal/workflow"
	"golang.org/x/sys/unix"
)

// TestMain MUST stay in the default build (#1760 step 3). It is the package's
// only TestMain and it does two things before m.Run that untagged tests depend
// on: it dispatches the hidden `sandbox-exec` shim, and it re-execs as a real
// `gitmoot daemon run` child when the env var below is set. Under `go test` the
// current executable IS cli.test, so a test that re-execs itself without this
// dispatch restarts the whole package suite recursively - measured as a
// 38-minute hang in TestRuntimeCredentialCurationForegroundAndDaemonE2E when
// this function briefly sat behind the e2e tag.

// daemonRunChildHomeEnv, when set, flips the re-exec'd test binary into a REAL
// `gitmoot daemon run --home <value>` process (see TestMain). flock(2) is
// process-scoped — two goroutines cannot exercise it — so the #556 singleton
// E2E must launch genuine child processes, and re-exec'ing the already-built
// test binary is how it gets them without shelling out to `go build`.
const daemonRunChildHomeEnv = "GITMOOT_TEST_DAEMON_RUN_CHILD_HOME"

// operatorGitmootHome is the real <home>/.gitmoot of the user running the
// tests. It is captured at package initialisation, before TestMain or any
// test can move HOME, and independently of the redirect below, so a test
// guarding the redirect fails rather than skips when the redirect is gone
// (#2911).
var operatorGitmootHome = func() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, config.DirName)
}()

func pathIsUnder(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// seedEmptyStore copies the cached migrated schema into home's database so CLI
// commands and withStore calls under test do not replay all migrations per case.
func seedEmptyStore(t testing.TB, home string) {
	t.Helper()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "sandbox-exec" {
		// Review jobs wrap every runtime through the current executable. Under
		// go test that executable is cli.test, so dispatch the hidden shim before
		// m.Run instead of recursively starting the package suite.
		os.Exit(Run(os.Args[1:], os.Stdout, os.Stderr))
	}
	if home := os.Getenv(daemonRunChildHomeEnv); home != "" {
		os.Exit(Run([]string{"daemon", "run", "--home", home}, os.Stdout, os.Stderr))
	}
	if os.Getenv(workspaceCLIChildEnv) != "" {
		// A real `gitmoot workspace ...` process for the exec signal tests,
		// with the offline fake provider's seams (workspace_fake_test.go).
		os.Exit(runWorkspaceCLIChild(os.Args[1:]))
	}
	// No test may contact a fixture's origin by dispatching an ask.
	fetchDispatchAskRemote = func(context.Context, gitutil.Client) error {
		return errors.New("tests do not fetch")
	}
	// Read-only seats (#2314) make a private temp dir under the daemon's
	// TMPDIR when that is short, else under /tmp. Tests compose many seats and
	// not all of them run the job-end cleanup, so point TMPDIR at this run's own
	// short parent and remove it afterwards.
	//
	// No such parent is NOT fatal. Inside a read-only review seat the only
	// writable temp dir is the seat's own TMPDIR and /tmp is denied, so the
	// suite keeps that TMPDIR: the seat's job-end cleanup removes whatever the
	// tests leave there. Nested seats then use that TMPDIR as their parent when
	// it is short (/tmp/gmr-<8 hex>), else <cache root>/tmp.
	//
	// A run that dies before m.Run returns (timeout panic, signal, killed
	// seat) never reaches the removal below, so each run first sweeps the
	// roots such runs leaked (#2644) and marks its own with its owner.
	parents := slices.Compact([]string{os.TempDir(), "/tmp"})
	owner, ownerKnown := currentTestTempRootOwner()
	if ownerKnown {
		if err := sweepLeakedTestTempRoots(parents, newTestTempRootSweep(owner)); err != nil {
			fmt.Fprintf(os.Stderr, "sweep leaked test temp roots: %v\n", err)
		}
	}
	tempRoot, err := makeShortTestTempRoot(parents)
	if err != nil {
		fmt.Fprintf(os.Stderr, "no short test temp root, keeping TMPDIR=%s: %v\n", os.TempDir(), err)
	} else {
		if ownerKnown {
			if err := writeTestTempRootOwner(tempRoot, owner); err != nil {
				fmt.Fprintf(os.Stderr, "mark test temp root owner: %v\n", err)
			}
		}
		if err := os.Setenv("TMPDIR", tempRoot); err != nil {
			fmt.Fprintf(os.Stderr, "set TMPDIR: %v\n", err)
			os.Exit(1)
		}
	}
	// The disk floor applies to every direct dispatch, so tests must not depend
	// on how full the machine running them is. Default to a healthy reading of
	// any existing path; a missing path still fails closed. Disk-guard tests
	// install their own measurement with replaceDiskGuardMeasurement.
	measureDiskGuardFilesystem = func(path string) (diskFilesystemUsage, error) {
		if _, err := os.Stat(path); err != nil {
			return diskFilesystemUsage{}, err
		}
		return diskFilesystemUsage{TotalBytes: 1_000_000_000_000, FreeBytes: 500_000_000_000}, nil
	}
	// A worker built without a home resolves the operator's real home, whose
	// drain sentinel the live daemon sets on every deploy (#2911). Redirect any
	// sentinel inside that home to this run's temp dir; a test that moves HOME
	// with t.Setenv resolves elsewhere and is untouched.
	if operatorGitmootHome != "" {
		redirected := filepath.Join(os.TempDir(), "operator-home-drain-redirected")
		drainSentinelRedirect = func(path string) string {
			if pathIsUnder(path, operatorGitmootHome) {
				return redirected
			}
			return path
		}
	}
	// The stub directory is created once, under TMPDIR as it is now, and
	// teardown removes it through a handle on the directory it was made in:
	// tests may move TMPDIR and an alias may disappear, so cleanup never
	// resolves TMPDIR again.
	ghInstall, err := isolateTestsFromGitHub(os.TempDir())
	// One teardown for both exits. The owned short root contains the stub
	// directory, so removing it removes both; without one, only the stub
	// directory is removed from the shared temp dir.
	teardown := func() {
		if tempRoot != "" {
			if err := removeTestTempRoot(tempRoot); err != nil {
				fmt.Fprintf(os.Stderr, "clean test temp root: %v\n", err)
			}
			return
		}
		if err := ghInstall.remove(); err != nil {
			fmt.Fprintf(os.Stderr, "clean gh stub dir: %v\n", err)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolate tests from GitHub: %v\n", err)
		teardown()
		os.Exit(1)
	}
	code := m.Run()
	teardown()
	if err := cleanupSharedGitmootTestBinary(); err != nil {
		fmt.Fprintf(os.Stderr, "clean shared gitmoot test binary: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// hermeticGHStubMarker is what the stub prints; setup and the guard test check
// for it before trusting that `gh` is the stub.
const hermeticGHStubMarker = "disabled under go test (#2918)"

// hermeticGHStub answers every `gh` invocation the way an unreachable,
// unauthenticated GitHub would: a non-zero exit and nothing on stdout.
const hermeticGHStub = "#!/bin/sh\necho 'gh: " + hermeticGHStubMarker + ": tests must install a fake gh or inject a runner' >&2\nexit 1\n"

// hermeticGHPath is the stub this process installed; the guard test checks
// that `gh` resolves to it before executing anything.
var hermeticGHPath string

// hermeticGHDirPrefix names the per-process stub directory under the temp root.
const hermeticGHDirPrefix = "gh-hermetic-"

// hermeticGHInstall is one installed stub directory. Cleanup goes through a
// handle on the temp root it was made in, so it needs neither TMPDIR nor the
// alias it was spelled by, nor a physical path that may be too long to name.
type hermeticGHInstall struct {
	root *os.Root // the temp root, opened by the spelling the stub was made under
	name string   // the stub directory's name inside root
	dir  string   // the stub directory as PATH spells it
}

// remove deletes the stub directory. name is computed, so only a single
// element carrying the stub prefix is removed; anything else is refused.
func (inst *hermeticGHInstall) remove() error {
	if inst == nil || inst.root == nil {
		return nil
	}
	root := inst.root
	inst.root = nil
	if !strings.HasPrefix(inst.name, hermeticGHDirPrefix) || filepath.Base(inst.name) != inst.name {
		return errors.Join(fmt.Errorf("refusing to remove %q: not a %s* directory name", inst.name, hermeticGHDirPrefix), root.Close())
	}
	return errors.Join(root.RemoveAll(inst.name), root.Close())
}

// isolateTestsFromGitHub keeps the package's tests off real GitHub (#2918).
// Many paths exec `gh` by name (the github client runner, doctor, update,
// remote review source), and tests that drive them against fake repositories
// were spending the operator's shared REST quota on 404s. Two layers:
//   - a failing gh stub first on PATH, so `gh` resolves to it unless a test
//     prepends its own fake, which still wins;
//   - no GitHub credential: an empty GH_CONFIG_DIR and no token variables, so a
//     test that rebuilds PATH and reaches the real binary is unauthenticated
//     and cannot spend the operator's quota.
//
// The directory is fresh for each process (os.MkdirTemp): root may be shared
// by concurrent test binaries when no private temp root could be made, and a
// shared stub is rewritten under a running exec ("text file busy") and keeps
// whatever config an earlier run left. Each spelling of root that can carry
// the stub is tried in turn until one installs and checks out.
//
// Tests that need a credential or a gh answer set them with t.Setenv.
func isolateTestsFromGitHub(root string) (*hermeticGHInstall, error) {
	candidates, err := tempRootPATHSpellings(root)
	if err != nil {
		return nil, err
	}
	basePATH := os.Getenv("PATH")
	var errs []error
	for _, candidate := range candidates {
		inst, err := installHermeticGH(candidate, basePATH)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", candidate, err))
			continue
		}
		hermeticGHPath = filepath.Join(inst.dir, "bin", "gh")
		if err := os.Setenv("GH_CONFIG_DIR", filepath.Join(inst.dir, "config")); err != nil {
			return inst, err
		}
		if err := os.Setenv("GH_PROMPT_DISABLED", "1"); err != nil {
			return inst, err
		}
		for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
			if err := os.Unsetenv(name); err != nil {
				return inst, err
			}
		}
		return inst, nil
	}
	return nil, errors.Join(errs...)
}

// installHermeticGH makes a stub directory under candidate and puts its bin
// first on PATH, after checking what a child process actually sees: a
// spelling can name the stub here and nothing for a child in another working
// directory (/proc/self/cwd, directly or through a link), so the stub is run
// from its config directory and must answer as the stub. A failed attempt is
// removed and PATH is left as it was.
func installHermeticGH(candidate, basePATH string) (*hermeticGHInstall, error) {
	spelled, err := os.MkdirTemp(candidate, hermeticGHDirPrefix)
	if err != nil {
		return nil, err
	}
	handle, err := os.OpenRoot(candidate)
	if err != nil {
		return nil, errors.Join(err, os.Remove(spelled))
	}
	inst := &hermeticGHInstall{root: handle, name: filepath.Base(spelled), dir: spelled}
	fail := func(err error) (*hermeticGHInstall, error) {
		return nil, errors.Join(err, inst.remove())
	}
	bin, configDir := filepath.Join(spelled, "bin"), filepath.Join(spelled, "config")
	if err := os.Mkdir(bin, 0o755); err != nil {
		return fail(err)
	}
	if err := os.Mkdir(configDir, 0o700); err != nil {
		return fail(err)
	}
	stub := filepath.Join(bin, "gh")
	if err := os.WriteFile(stub, []byte(hermeticGHStub), 0o755); err != nil {
		return fail(err)
	}
	check := exec.Command(stub)
	check.Dir = configDir
	if out, err := check.CombinedOutput(); !strings.Contains(string(out), hermeticGHStubMarker) {
		// The stub exits non-zero by design, so err matters only when the
		// marker is missing: it names why the stub did not run (#2938).
		return fail(fmt.Errorf("stub %s does not run from another working directory: %q (%v)", stub, out, err))
	}
	if err := os.Setenv("PATH", bin+string(os.PathListSeparator)+basePATH); err != nil {
		return fail(err)
	}
	if resolved, err := exec.LookPath("gh"); err != nil || resolved != stub {
		return fail(errors.Join(fmt.Errorf("gh resolves to %q (err %v), not the stub %q", resolved, err, stub), os.Setenv("PATH", basePATH)))
	}
	return inst, nil
}

// tempRootPATHSpellings returns the spellings of a temp root that can carry
// the stub on PATH (#2923 review), best first. A spelling qualifies only if it
// names the directory the kernel opens for root (os.SameFile), contains no
// PATH list separator (it would split into two entries), and resolves without
// passing through /proc (resolvesThroughProc): /proc/self/cwd names a
// different directory for a child in another working directory, however it is
// reached. Two are considered:
//   - the physical path, which is stable for every child. The kernel resolves
//     a relative root against the PHYSICAL working directory and a `..` after
//     a symlink against the link's target; EvalSymlinks expands each link
//     before the next `..`, and a relative root is joined uncleaned to getcwd.
//   - the lexically cleaned spelling, anchored to that working directory, so
//     an operator's alias stays usable when its target carries the separator
//     or is too long for the stub's name.
//
// None qualifying is refused, before any test runs.
func tempRootPATHSpellings(root string) ([]string, error) {
	want, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	path := root
	if !filepath.IsAbs(path) {
		cwd, err := syscall.Getwd()
		if err != nil {
			// A physical cwd past PATH_MAX is still reachable through the
			// short absolute spelling the shell recorded, if it names the
			// same directory; the candidates below are re-checked against root.
			pwd := os.Getenv("PWD")
			dot, dotErr := os.Stat(".")
			info, pwdErr := os.Stat(pwd)
			if !filepath.IsAbs(pwd) || dotErr != nil || pwdErr != nil || !os.SameFile(info, dot) {
				return nil, err
			}
			cwd = pwd
		}
		path = cwd + string(os.PathSeparator) + path
	}
	// The physical spelling is one candidate, not a precondition: expanding a
	// short alias can exceed PATH_MAX while the alias itself stays usable.
	candidates := []string{filepath.Clean(path)}
	physical, physicalErr := filepath.EvalSymlinks(path)
	if physicalErr == nil {
		candidates = []string{physical, filepath.Clean(path)}
	}
	var spellings []string
	for _, spelling := range candidates {
		if slices.Contains(spellings, spelling) || strings.ContainsRune(spelling, os.PathListSeparator) {
			continue
		}
		if viaProc, err := resolvesThroughProc(spelling); err != nil || viaProc {
			continue
		}
		if info, err := os.Stat(spelling); err != nil || !os.SameFile(info, want) {
			continue
		}
		spellings = append(spellings, spelling)
	}
	if len(spellings) == 0 {
		return nil, errors.Join(fmt.Errorf("temp root %q has no spelling PATH can carry the gh stub in (it contains the PATH list separator %q or depends on the working directory); set TMPDIR to a plain absolute path", root, os.PathListSeparator), physicalErr)
	}
	return spellings, nil
}

// resolvesThroughProc reports whether resolving path, component by component
// as the kernel does (a link's target replaces it, and a later ".." applies to
// that target), reaches /proc at any step. A spelling that does depends on
// the resolving process, directly or through any chain of links (#2938: a
// link to /proc/self/cwd followed by enough ".." to climb back out passed a
// check made from one working directory and named nothing from a deeper one).
// Each step is relative to an open directory, so a physical path past
// PATH_MAX that a short alias reaches is still walked.
func resolvesThroughProc(path string) (bool, error) {
	if !filepath.IsAbs(path) {
		return false, fmt.Errorf("%q is not absolute", path)
	}
	if !procfsWalk {
		return false, nil
	}
	const dirFlags = searchDirFlags
	dir, err := unix.Open("/", dirFlags, 0)
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(dir) }()
	enter := func(name string, flags int) error {
		next, err := unix.Openat(dir, name, flags, 0)
		if err != nil {
			return fmt.Errorf("%q: open %q: %w", path, name, err)
		}
		_ = unix.Close(dir)
		dir = next
		return nil
	}
	under := func(at string) bool { return at == "/proc" || strings.HasPrefix(at, "/proc/") }
	// current is the physical location of dir: links are expanded, never
	// entered, so ".." is its lexical parent.
	current, pending, links := "/", strings.Split(path, "/"), 0
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if err := enter("..", dirFlags); err != nil {
				return false, err
			}
			current = filepath.Dir(current)
			continue
		}
		next := filepath.Join(current, name)
		if under(next) {
			return true, nil
		}
		var stat unix.Stat_t
		if err := unix.Fstatat(dir, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return false, fmt.Errorf("%q: stat %q: %w", path, name, err)
		}
		if stat.Mode&unix.S_IFMT != unix.S_IFLNK {
			if err := enter(name, dirFlags|unix.O_NOFOLLOW); err != nil {
				return false, err
			}
			current = next
			continue
		}
		if links++; links > 255 {
			return false, fmt.Errorf("%q: too many levels of symbolic links", path)
		}
		buf := make([]byte, unix.PathMax)
		n, err := unix.Readlinkat(dir, name, buf)
		if err != nil {
			return false, fmt.Errorf("%q: readlink %q: %w", path, name, err)
		}
		target := string(buf[:n])
		if filepath.IsAbs(target) {
			if err := enter("/", dirFlags); err != nil {
				return false, err
			}
			current = "/"
		}
		pending = append(strings.Split(target, "/"), pending...)
	}
	return false, nil
}

// makeShortTestTempRoot makes <parent>/gt<8 hex> under the first parent that
// accepts it and leaves it short enough to parent seat temp dirs: /tmp/gt<8 hex>
// is 15 bytes. A parent too long for that is skipped, an unwritable one is
// tried and passed over, and the error names every parent when none works.
func makeShortTestTempRoot(parents []string) (string, error) {
	var errs []error
	for _, parent := range parents {
		dir, err := makeTestTempRootUnder(parent)
		if err == nil {
			return dir, nil
		}
		errs = append(errs, err)
	}
	return "", errors.Join(errs...)
}

func makeTestTempRootUnder(parent string) (string, error) {
	for range 16 {
		var suffix [4]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", err
		}
		dir := filepath.Join(parent, "gt"+hex.EncodeToString(suffix[:]))
		if !isSeatTempParent(dir) {
			return "", fmt.Errorf("%s: too long to parent seat temp dirs", dir)
		}
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			// Traversable but not listable by other uids, like the /tmp it
			// stands in for: a root test that runs a command as a configured
			// non-root identity (TestDefaultExecutionBackendUsesConfiguredIdentity)
			// must reach its cwd below here, or exec fails with EACCES. Each
			// t.TempDir below is still 0700.
			if err := os.Chmod(dir, 0o711); err != nil {
				_ = os.Remove(dir)
				return "", err
			}
			return dir, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("no free %s/gt<hex> name after 16 attempts", parent)
}

// removeTestTempRoot also removes directories a test made read-only (the go
// command does that to module directories).
func removeTestTempRoot(dir string) error {
	if err := os.RemoveAll(dir); err == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr == nil && entry.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// testTempRootName is exactly the name makeTestTempRootUnder produces; the
// sweep never looks at anything else in the parent.
var testTempRootName = regexp.MustCompile(`^gt[0-9a-f]{8}$`)

// testTempRootOwnerFile records which process owns a test temp root, so a
// later run can tell a root leaked by a dead run from one a live run uses.
const testTempRootOwnerFile = ".owner"

// testTempRootOwner identifies a process across pid reuse: the /proc
// starttime changes when the kernel recycles the pid, including after a
// reboot. PIDNamespace scopes the pid: a run in another pid namespace sharing
// this /tmp (a container) names pids this run cannot probe.
type testTempRootOwner struct {
	PID          int
	StartTime    string
	PIDNamespace string
}

// currentTestTempRootOwner reports this process as an owner. ok is false
// without /proc (non-Linux) or without a readable pid namespace: liveness
// cannot be proven there, so the run neither marks its root nor sweeps.
func currentTestTempRootOwner() (testTempRootOwner, bool) {
	owner := testTempRootOwner{
		PID:       os.Getpid(),
		StartTime: workflow.RuntimeProcessIdentity(os.Getpid()),
	}
	owner.PIDNamespace, _ = os.Readlink("/proc/self/ns/pid")
	return owner, owner.StartTime != "" && owner.PIDNamespace != ""
}

// writeTestTempRootOwner writes the marker through a rename, so a concurrent
// sweep reads either no marker (a root it keeps) or a whole one.
func writeTestTempRootOwner(root string, owner testTempRootOwner) error {
	marker := filepath.Join(root, testTempRootOwnerFile)
	content := fmt.Sprintf("pid=%d\nstarttime=%s\npidns=%s\n", owner.PID, owner.StartTime, owner.PIDNamespace)
	if err := os.WriteFile(marker+".tmp", []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(marker+".tmp", marker)
}

func readTestTempRootOwner(root string) (testTempRootOwner, error) {
	data, err := os.ReadFile(filepath.Join(root, testTempRootOwnerFile))
	if err != nil {
		return testTempRootOwner{}, err
	}
	fields := map[string]string{}
	for line := range strings.Lines(string(data)) {
		key, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		if !ok {
			return testTempRootOwner{}, fmt.Errorf("malformed owner marker line %q", line)
		}
		fields[key] = value
	}
	pid, err := strconv.Atoi(fields["pid"])
	if err != nil || pid <= 0 || fields["starttime"] == "" || fields["pidns"] == "" {
		return testTempRootOwner{}, fmt.Errorf("incomplete owner marker %q", data)
	}
	return testTempRootOwner{PID: pid, StartTime: fields["starttime"], PIDNamespace: fields["pidns"]}, nil
}

// testTempRootSweep decides which sibling test temp roots are leaked. self
// supplies this host's boot id and pid namespace; liveness probes an owner
// (workflow.RuntimeProcessLiveness outside tests).
type testTempRootSweep struct {
	self     testTempRootOwner
	liveness func(pid int, startTime string) (live, known bool)
}

func newTestTempRootSweep(self testTempRootOwner) testTempRootSweep {
	return testTempRootSweep{self: self, liveness: workflow.RuntimeProcessLiveness}
}

// sweepLeakedTestTempRoots removes the leaked gt<8 hex> roots directly under
// each parent. It is best-effort: a parent it cannot list (a read-only seat's
// denied /tmp) is skipped, and removal failures come back joined for one
// stderr line; nothing here may fail the run.
func sweepLeakedTestTempRoots(parents []string, sweep testTempRootSweep) error {
	var errs []error
	for _, parent := range parents {
		entries, err := os.ReadDir(parent)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			// DirEntry types come from lstat, so a symlink is never a dir here.
			if !entry.IsDir() || !testTempRootName.MatchString(entry.Name()) {
				continue
			}
			root := filepath.Join(parent, entry.Name())
			info, err := os.Lstat(root)
			if err != nil || !info.IsDir() {
				continue
			}
			// Another user's root is not ours to judge, and /tmp's sticky bit
			// would refuse its removal anyway.
			if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
				continue
			}
			if !sweep.leaked(root) {
				continue
			}
			if err := removeTestTempRoot(root); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// leaked keeps a root unless its marker proves the owner gone. Only an owner
// in this run's pid namespace is judged at all: a pid from another namespace
// (a container sharing /tmp) cannot be probed from here. Within the namespace
// the owner is gone when its pid no longer exists or names another process (a
// different /proc start time, which also covers a pid reused after a reboot).
// No boot id is compared: a container can virtualize it, so a different boot
// id does not prove a different boot. A root without a readable, complete
// marker is kept: its age says nothing about whether a run still uses it (a
// `-timeout 0` or paused run outlives any grace period, and nested writes do
// not refresh the root's mtime), so a legacy root from before markers is never
// swept.
func (s testTempRootSweep) leaked(root string) bool {
	owner, err := readTestTempRootOwner(root)
	if err != nil || owner.PIDNamespace != s.self.PIDNamespace {
		return false
	}
	live, known := s.liveness(owner.PID, owner.StartTime)
	return known && !live
}

var readOnlySeatLaunch struct {
	once   sync.Once
	reason string
}

// requireReadOnlySeatLaunchable skips a test that runs a read-only seat when
// this host cannot start one at all: a host container runtime exists and
// sandbox-exec cannot hide it here, so it refuses by design (#2318). That covers
// every hiding failure: no CAP_SYS_ADMIN for the mount namespace, or mounts
// denied because the test already runs inside a Landlock domain (a review
// seat). The CI e2e lane runs as root; locally, run as root outside any sandbox.
func requireReadOnlySeatLaunchable(t *testing.T) {
	t.Helper()
	readOnlySeatLaunch.once.Do(func() {
		executable, err := os.Executable()
		if err != nil {
			return
		}
		command := exec.Command(executable, "sandbox-exec", "--read-only-workdir", "--", "/bin/true")
		command.Dir = os.TempDir()
		output, err := command.CombinedOutput()
		if err != nil && strings.Contains(string(output), sandbox.ContainerRuntimeHidingRefusal) {
			readOnlySeatLaunch.reason = strings.TrimSpace(string(output))
		}
	})
	if readOnlySeatLaunch.reason != "" {
		t.Logf("read-only seats cannot start on this host: %s", readOnlySeatLaunch.reason)
		t.Skip("read-only seat refuses to start: a host container runtime exists and cannot be hidden here; run as root, outside any sandbox")
	}
}
