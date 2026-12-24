package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/doctor"
	"github.com/gitmoot/gitmoot/internal/events"
)

func TestRunRepoAddListDoctorRemove(t *testing.T) {
	home := t.TempDir()
	repoDir := t.TempDir()
	runGit(t, repoDir, "init")
	runGit(t, repoDir, "branch", "-m", "main")
	runGit(t, repoDir, "remote", "add", "origin", "https://github.com/gitmoot/gitmoot.git")

	var stdout, stderr bytes.Buffer
	code := Run([]string{"repo", "add", "gitmoot/gitmoot", "--home", home, "--path", repoDir, "--poll", "45s"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo add exit code = %d, stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "registered gitmoot/gitmoot") {
		t.Fatalf("repo add output = %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = Run([]string{"repo", "list", "--home", home}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo list exit code = %d, stderr=%s", code, stderr.String())
	}
	for _, want := range []string{"gitmoot/gitmoot", "enabled", "45s", filepath.Clean(repoDir)} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("repo list missing %q:\n%s", want, stdout.String())
		}
	}

	stdout.Reset()
	stderr.Reset()
	code = Run([]string{"repo", "doctor", "gitmoot/gitmoot", "--home", home}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo doctor exit code = %d, stderr=%s", code, stderr.String())
	}
	for _, want := range []string{"repo: gitmoot/gitmoot ok", "remote: https://github.com/gitmoot/gitmoot.git", "branch: main"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("repo doctor missing %q:\n%s", want, stdout.String())
		}
	}

	stdout.Reset()
	stderr.Reset()
	code = Run([]string{"repo", "remove", "gitmoot/gitmoot", "--home", home}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo remove exit code = %d, stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "removed gitmoot/gitmoot") {
		t.Fatalf("repo remove output = %q", stdout.String())
	}
}

func TestRunRepoAddAcceptsFlagsBeforeOrAfterPositional(t *testing.T) {
	cases := []struct {
		name string
		args func(home, repoDir string) []string
	}{
		{
			name: "flags after positional",
			args: func(home, repoDir string) []string {
				return []string{"repo", "add", "gitmoot/gitmoot", "--home", home, "--path", repoDir}
			},
		},
		{
			name: "flags before positional",
			args: func(home, repoDir string) []string {
				return []string{"repo", "add", "--home", home, "--path", repoDir, "gitmoot/gitmoot"}
			},
		},
		{
			name: "positional between flags",
			args: func(home, repoDir string) []string {
				return []string{"repo", "add", "--home", home, "gitmoot/gitmoot", "--path", repoDir}
			},
		},
		{
			name: "agents-md after positional",
			args: func(home, repoDir string) []string {
				return []string{"repo", "add", "gitmoot/gitmoot", "--home", home, "--path", repoDir, "--agents-md"}
			},
		},
		{
			name: "agents-md before positional",
			args: func(home, repoDir string) []string {
				return []string{"repo", "add", "--agents-md", "--home", home, "--path", repoDir, "gitmoot/gitmoot"}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			repoDir := t.TempDir()
			runGit(t, repoDir, "init")
			runGit(t, repoDir, "branch", "-m", "main")
			runGit(t, repoDir, "remote", "add", "origin", "https://github.com/gitmoot/gitmoot.git")

			var stdout, stderr bytes.Buffer
			code := Run(tc.args(home, repoDir), &stdout, &stderr)
			if code != 0 {
				t.Fatalf("repo add exit code = %d, stderr=%s", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), "registered gitmoot/gitmoot") {
				t.Fatalf("repo add output = %q", stdout.String())
			}
		})
	}
}

func TestRunRepoAddPollExplicitVsInherited(t *testing.T) {
	home := t.TempDir()
	repoDir := t.TempDir()
	runGit(t, repoDir, "init")
	runGit(t, repoDir, "branch", "-m", "main")
	runGit(t, repoDir, "remote", "add", "origin", "https://github.com/owner/repo.git")
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"repo", "add", "owner/repo", "--home", home, "--path", repoDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("repo add inherited code=%d stderr=%s", code, stderr.String())
	}
	store := openCLIJobStore(t, home)
	record, err := store.GetRepo(context.Background(), "owner/repo")
	if err != nil {
		t.Fatal(err)
	}
	if record.PollInterval != "" {
		t.Fatalf("omitted --poll stored %q, want inherit sentinel", record.PollInterval)
	}
	store.Close()
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"repo", "list", "--home", home}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "inherit") {
		t.Fatalf("repo list code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"repo", "add", "owner/repo", "--home", home, "--path", repoDir, "--poll", "45s"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repo add explicit code=%d stderr=%s", code, stderr.String())
	}
	store = openCLIJobStore(t, home)
	defer store.Close()
	record, err = store.GetRepo(context.Background(), "owner/repo")
	if err != nil || record.PollInterval != "45s" {
		t.Fatalf("explicit --poll record=%+v err=%v", record, err)
	}
}

func TestRunRepoSetIntervalSingleDefaultAndAll(t *testing.T) {
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	ctx := context.Background()
	for _, repo := range []db.Repo{{Owner: "owner", Name: "a"}, {Owner: "owner", Name: "b"}} {
		if err := store.UpsertRepo(ctx, repo); err != nil {
			t.Fatal(err)
		}
	}
	store.Close()
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"repo", "set-interval", "owner/a", "45s", "--home", home}, &stdout, &stderr); code != 0 {
		t.Fatalf("set single code=%d stderr=%s", code, stderr.String())
	}
	store = openCLIJobStore(t, home)
	record, err := store.GetRepo(ctx, "owner/a")
	if err != nil || record.PollInterval != "45s" {
		t.Fatalf("single record=%+v err=%v", record, err)
	}
	store.Close()
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"repo", "set-interval", "owner/a", "default", "--home", home}, &stdout, &stderr); code != 0 {
		t.Fatalf("set default code=%d stderr=%s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"repo", "set-interval", "--all", "2m", "--home", home}, &stdout, &stderr); code != 0 {
		t.Fatalf("set all code=%d stderr=%s", code, stderr.String())
	}
	store = openCLIJobStore(t, home)
	defer store.Close()
	for _, name := range []string{"owner/a", "owner/b"} {
		record, err := store.GetRepo(ctx, name)
		if err != nil || record.PollInterval != "2m0s" {
			t.Fatalf("%s record=%+v err=%v", name, record, err)
		}
	}
}

func TestRunRepoAddRejectsWrongOrigin(t *testing.T) {
	home := t.TempDir()
	repoDir := t.TempDir()
	runGit(t, repoDir, "init")
	runGit(t, repoDir, "remote", "add", "origin", "https://github.com/jerryfane/other.git")

	var stdout, stderr bytes.Buffer
	code := Run([]string{"repo", "add", "gitmoot/gitmoot", "--home", home, "--path", repoDir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("repo add exit code = %d, want 1; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "not gitmoot/gitmoot") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestRunRepoAddRefusesLinkedWorktreeUnlessForced(t *testing.T) {
	home := t.TempDir()
	primary, linked := setupLinkedWorktreeRepo(t)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"repo", "add", "owner/repo", "--home", home, "--path", primary}, &stdout, &stderr); code != 0 {
		t.Fatalf("primary repo add exit code = %d, stderr=%s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"repo", "add", "owner/repo", "--home", home, "--path", linked}, &stdout, &stderr); code != 1 {
		t.Fatalf("linked repo add exit code = %d, want 1; stderr=%s", code, stderr.String())
	}
	for _, want := range []string{"linked worktree", primary, "--force"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("linked refusal missing %q: %s", want, stderr.String())
		}
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"repo", "add", "owner/repo", "--home", home, "--path", linked, "--force"}, &stdout, &stderr); code != 0 {
		t.Fatalf("forced linked repo add exit code = %d, stderr=%s", code, stderr.String())
	}
	store := openCLIJobStore(t, home)
	defer store.Close()
	record, err := store.GetRepo(context.Background(), "owner/repo")
	if err != nil {
		t.Fatalf("GetRepo returned error: %v", err)
	}
	if record.CheckoutPath != linked || record.PrimaryCheckoutPath != primary {
		t.Fatalf("forced record = %+v", record)
	}
}

func TestRunRepoDoctorReportsLinkedAndDanglingCheckout(t *testing.T) {
	home := t.TempDir()
	primary, linked := setupLinkedWorktreeRepo(t)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"repo", "add", "owner/repo", "--home", home, "--path", linked, "--force"}, &stdout, &stderr); code != 0 {
		t.Fatalf("forced repo add exit code = %d, stderr=%s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"repo", "doctor", "owner/repo", "--home", home}, &stdout, &stderr); code != 1 {
		t.Fatalf("linked repo doctor exit code = %d, want 1; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	for _, want := range []string{"repo: owner/repo warn", "linked worktree", "primary: " + primary} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("linked repo doctor missing %q: %s", want, stdout.String())
		}
	}
	runGit(t, primary, "worktree", "remove", "--force", linked)
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"repo", "doctor", "owner/repo", "--home", home}, &stdout, &stderr); code != 0 {
		t.Fatalf("dangling repo doctor exit code = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	for _, want := range []string{"checkout self-healed", "repo: owner/repo ok", "path: " + primary, "primary: " + primary} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("dangling repo doctor missing %q: %s", want, stdout.String())
		}
	}
	store := openCLIJobStore(t, home)
	defer store.Close()
	record, err := store.GetRepo(context.Background(), "owner/repo")
	if err != nil || record.CheckoutPath != primary || record.PrimaryCheckoutPath != primary {
		t.Fatalf("repaired repo = %+v, err=%v", record, err)
	}
}

func TestRunRepoAddForceSelfHealsDanglingRecordedCheckout(t *testing.T) {
	home := t.TempDir()
	primary, linked := setupLinkedWorktreeRepo(t)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"repo", "add", "owner/repo", "--home", home, "--path", linked, "--force"}, &stdout, &stderr); code != 0 {
		t.Fatalf("initial forced repo add exit code = %d, stderr=%s", code, stderr.String())
	}
	runGit(t, primary, "worktree", "remove", "--force", linked)
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"repo", "add", "owner/repo", "--home", home, "--path", linked, "--force"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repairing forced repo add exit code = %d, stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "checkout self-healed") || !strings.Contains(stdout.String(), "registered owner/repo at "+primary) {
		t.Fatalf("repair output stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	store := openCLIJobStore(t, home)
	defer store.Close()
	record, err := store.GetRepo(context.Background(), "owner/repo")
	if err != nil || record.CheckoutPath != primary || record.PrimaryCheckoutPath != primary {
		t.Fatalf("repaired repo = %+v, err=%v", record, err)
	}
	if _, err := os.Stat(linked); !os.IsNotExist(err) {
		t.Fatalf("removed linked checkout unexpectedly exists: %v", err)
	}
}

func TestRepoCheckoutDoctorChecksWarnAndLazyBackfill(t *testing.T) {
	home := t.TempDir()
	primary, linked := setupLinkedWorktreeRepo(t)
	writeFile(t, filepath.Join(primary, "AGENTS.md"), gitmootDisciplineMarker+"\n")
	writeFile(t, filepath.Join(linked, "AGENTS.md"), gitmootDisciplineMarker+"\n")
	store := openCLIJobStore(t, home)
	if err := store.UpsertRepoForce(context.Background(), db.Repo{Owner: "owner", Name: "repo", CheckoutPath: linked}); err != nil {
		t.Fatalf("UpsertRepoForce returned error: %v", err)
	}
	if _, err := store.HealRepoCheckout(context.Background(), "owner/repo", linked, linked, ""); err != nil {
		t.Fatalf("clear primary checkout returned error: %v", err)
	}
	store.Close()
	checks := repoCheckoutDoctorChecks(config.PathsForHome(home))
	if len(checks) != 1 || checks[0].OK || !strings.Contains(checks[0].Detail, "linked worktree") {
		t.Fatalf("checks = %+v", checks)
	}
	store = openCLIJobStore(t, home)
	defer store.Close()
	record, err := store.GetRepo(context.Background(), "owner/repo")
	if err != nil {
		t.Fatalf("GetRepo returned error: %v", err)
	}
	if record.PrimaryCheckoutPath != primary {
		t.Fatalf("lazy primary backfill = %q, want %q", record.PrimaryCheckoutPath, primary)
	}
	runGit(t, primary, "worktree", "remove", "--force", linked)
	checks = repoCheckoutDoctorChecks(config.PathsForHome(home))
	if len(checks) != 1 || !checks[0].OK || !strings.Contains(checks[0].Detail, "checkout self-healed") {
		t.Fatalf("dangling checks = %+v", checks)
	}
	record, err = store.GetRepo(context.Background(), "owner/repo")
	if err != nil || record.CheckoutPath != primary || record.PrimaryCheckoutPath != primary {
		t.Fatalf("repaired aggregate-doctor repo = %+v, err=%v", record, err)
	}
}

func setupLinkedWorktreeRepo(t *testing.T) (string, string) {
	t.Helper()
	primary := t.TempDir()
	runGit(t, primary, "init", "-b", "main")
	runGit(t, primary, "config", "user.email", "gitmoot@example.com")
	runGit(t, primary, "config", "user.name", "Gitmoot")
	runGit(t, primary, "remote", "add", "origin", "https://github.com/owner/repo.git")
	runGit(t, primary, "commit", "--allow-empty", "-m", "init")
	linked := filepath.Join(t.TempDir(), "linked")
	runGit(t, primary, "worktree", "add", "-b", "task", linked)
	return filepath.Clean(primary), filepath.Clean(linked)
}

func TestRepoCheckoutDoctorChecksSkipMissingDatabase(t *testing.T) {
	paths := config.PathsForHome(t.TempDir())
	if checks := repoCheckoutDoctorChecks(paths); len(checks) != 0 {
		t.Fatalf("checks = %+v, want none", checks)
	}
	if _, err := os.Stat(paths.Database); !os.IsNotExist(err) {
		t.Fatalf("doctor sweep created database: %v", err)
	}
}

func TestRepoCheckoutDoctorWorkflowDisciplineIsAdvisoryAndCapped(t *testing.T) {
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		checkout := t.TempDir()
		repo := db.Repo{Owner: "owner", Name: fmt.Sprintf("repo-%d", i), CheckoutPath: checkout, Enabled: true}
		if err := store.UpsertRepo(ctx, repo); err != nil {
			t.Fatal(err)
		}
	}
	store.Close()
	checks := repoCheckoutDoctorChecks(config.PathsForHome(home))
	var discipline *doctor.Check
	for i := range checks {
		if checks[i].Name == "campaign discipline" {
			discipline = &checks[i]
			break
		}
	}
	if discipline == nil || discipline.OK || discipline.Required {
		t.Fatalf("workflow discipline check = %+v", discipline)
	}
	for _, want := range []string{"advisory: 6 repo(s) missing the work-discipline section", "run: gitmoot repo add <owner/repo> --agents-md", "+1 more"} {
		if !strings.Contains(discipline.Detail, want) {
			t.Fatalf("detail missing %q: %s", want, discipline.Detail)
		}
	}
	if err := doctor.FailedRequired([]doctor.Check{*discipline}); err != nil {
		t.Fatalf("advisory failed check changed doctor exit result: %v", err)
	}
}

func TestScaffoldAgentsMD(t *testing.T) {
	checkout := t.TempDir()
	already, err := scaffoldAgentsMD(checkout)
	if err != nil || already {
		t.Fatalf("first scaffold already=%v err=%v", already, err)
	}
	content, err := os.ReadFile(filepath.Join(checkout, "AGENTS.md"))
	if err != nil || !strings.Contains(string(content), gitmootDisciplineMarker) {
		t.Fatalf("AGENTS.md=%q err=%v", content, err)
	}
	already, err = scaffoldAgentsMD(checkout)
	if err != nil || !already {
		t.Fatalf("second scaffold already=%v err=%v", already, err)
	}
}

type recordingNeedsAttentionSink struct {
	events []events.Event
}

func (s *recordingNeedsAttentionSink) Emit(_ context.Context, event events.Event) {
	s.events = append(s.events, event)
}

func TestSweepMissingRegisteredRepoCheckouts(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	store, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	enabledPath := filepath.Join(t.TempDir(), "enabled-repo")
	if err := os.MkdirAll(enabledPath, 0o755); err != nil {
		t.Fatal(err)
	}
	disabledPath := filepath.Join(t.TempDir(), "disabled-missing")
	ioErrPath := filepath.Join(t.TempDir(), "io-err-repo")
	if err := os.MkdirAll(ioErrPath, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, repo := range []db.Repo{
		{Owner: "acme", Name: "enabled", CheckoutPath: enabledPath, DefaultBranch: "main", PollInterval: "60s", Enabled: true},
		{Owner: "acme", Name: "disabled", CheckoutPath: disabledPath, DefaultBranch: "main", PollInterval: "60s", Enabled: false},
		{Owner: "acme", Name: "ioerr", CheckoutPath: ioErrPath, DefaultBranch: "main", PollInterval: "60s", Enabled: true},
	} {
		if err := store.UpsertRepo(ctx, repo); err != nil {
			t.Fatalf("UpsertRepo %s: %v", repo.FullName(), err)
		}
	}
	if err := store.SetRepoEnabled(ctx, "acme/disabled", false); err != nil {
		t.Fatalf("SetRepoEnabled: %v", err)
	}

	origStat := statRegisteredRepoCheckout
	var ioErr error
	statRegisteredRepoCheckout = func(path string) (os.FileInfo, error) {
		if path == ioErrPath && ioErr != nil {
			return nil, ioErr
		}
		return origStat(path)
	}
	t.Cleanup(func() { statRegisteredRepoCheckout = origStat })

	sink := &recordingNeedsAttentionSink{}
	tracker := newInflightJobTracker(ctx)
	worker := jobWorker{
		Store:             store,
		ConfigHome:        home,
		Stdout:            &bytes.Buffer{},
		EventSinkOverride: sink,
	}
	locks := &repoCheckoutLocks{}
	now := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)

	var sweepLog bytes.Buffer
	sweep := func() {
		t.Helper()
		if err := runEnabledRepoWorkerTicksTracked(ctx, store, worker, 1, "", &sweepLog, now, locks, tracker); err != nil {
			t.Fatalf("runEnabledRepoWorkerTicksTracked: %v", err)
		}
		now = now.Add(time.Minute)
	}

	// Present checkouts (and missing disabled repo) emit no alert.
	sweep()
	if len(sink.events) != 0 {
		t.Fatalf("initial sweep emitted %d alerts (%+v), want 0", len(sink.events), sink.events)
	}

	// Permission and I/O errors are not "missing".
	ioErr = os.ErrPermission
	sweep()
	ioErr = syscall.EIO
	sweep()
	ioErr = nil
	if len(sink.events) != 0 {
		t.Fatalf("permission/IO errors emitted %d alerts (%+v), want 0", len(sink.events), sink.events)
	}

	// Vanished enabled checkout raises one needs-attention alert.
	if err := os.RemoveAll(enabledPath); err != nil {
		t.Fatal(err)
	}
	sweep()
	if len(sink.events) != 1 {
		t.Fatalf("after removal emitted %d alerts, want 1", len(sink.events))
	}
	got := sink.events[0]
	if got.Type != events.EventJobNeedsAttention || got.Cause != repoCheckoutMissingCause || got.Repo != "acme/enabled" || !strings.Contains(got.Detail, "acme/enabled") || !strings.Contains(got.Detail, "missing") {
		t.Fatalf("unexpected alert event: %+v", got)
	}
	if !strings.Contains(sweepLog.String(), enabledPath) {
		t.Fatalf("daemon log = %q, want missing path %q", sweepLog.String(), enabledPath)
	}
	if kinds := classifyEventRuleKinds(got); len(kinds) != 1 || kinds[0] != "attention" {
		t.Fatalf("classifyEventRuleKinds = %v, want [attention]", kinds)
	}
	// The real sink gives it to the repository's own role, without any rule.
	ownerHome := t.TempDir()
	ownerPaths := config.PathsForHome(ownerHome)
	if err := os.MkdirAll(filepath.Dir(ownerPaths.ConfigFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ownerPaths.ConfigFile, []byte("[org.roles.\"owner\"]\nscope=[\"*\"]\npane=\"w1:p0\"\n[org.roles.\"acme-seat\"]\nparent=\"owner\"\nscope=[\"acme/enabled\"]\npane=\"w1:p1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	(&eventRuleSink{store: store, home: ownerHome}).Emit(ctx, got)
	pending, err := store.ListWakeOutbox(ctx, db.WakeOutboxStatePending)
	if err != nil || len(pending) != 1 || pending[0].TargetRole != "acme-seat" {
		t.Fatalf("stored wakes = %+v, err=%v, want one for acme-seat", pending, err)
	}

	// Repeated ticks during the same disappearance must not repeat the alert.
	sweep()
	if len(sink.events) != 1 {
		t.Fatalf("second tick while still missing emitted %d total alerts, want 1", len(sink.events))
	}

	// Path coming back ends the episode; a later disappearance raises a new alert.
	if err := os.MkdirAll(enabledPath, 0o755); err != nil {
		t.Fatal(err)
	}
	sweep()
	if len(sink.events) != 1 {
		t.Fatalf("recovery tick emitted %d total alerts, want 1", len(sink.events))
	}
	if err := os.RemoveAll(enabledPath); err != nil {
		t.Fatal(err)
	}
	sweep()
	if len(sink.events) != 2 {
		t.Fatalf("second episode emitted %d total alerts, want 2", len(sink.events))
	}
	// Ensure no stale references to non-missing error.
	if errors.Is(syscall.EIO, os.ErrNotExist) {
		t.Fatal("unexpected EIO match")
	}
}
