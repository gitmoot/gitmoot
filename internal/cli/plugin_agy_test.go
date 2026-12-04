package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/agyaddon"
	"github.com/gitmoot/gitmoot/internal/shellquote"
)

func agyDoctorChecks(t *testing.T, home string) (int, map[string]pluginCheck, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run([]string{"plugin", "doctor", "agy", "--home", home, "--json"}, &stdout, &stderr)
	var output pluginDoctorOutput
	if err := json.Unmarshal(stdout.Bytes(), &output); err != nil {
		t.Fatalf("doctor JSON did not parse: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if len(output.Runtimes) != 1 || output.Runtimes[0].Runtime != "agy" {
		t.Fatalf("doctor runtimes = %+v", output.Runtimes)
	}
	checks := make(map[string]pluginCheck, len(output.Runtimes[0].Checks))
	for _, check := range output.Runtimes[0].Checks {
		checks[check.Name] = check
	}
	return code, checks, stderr.String()
}

func TestPluginInstallPathAndDoctorAgy(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(t.TempDir(), "gemini-config")
	t.Setenv(agyaddon.ConfigDirEnv, configDir)
	defer stubPluginLookPath(map[string]string{"agy": "/opt/bin/agy"})()

	origPlatform := agyPlatformCheck
	agyPlatformCheck = func() error { return nil }
	t.Cleanup(func() { agyPlatformCheck = origPlatform })

	code, checks, _ := agyDoctorChecks(t, home)
	if code != 1 || checks["addon"].Status != "fail" || !strings.Contains(checks["addon"].Detail, "missing") {
		t.Fatalf("doctor before install: exit %d, addon %+v", code, checks["addon"])
	}

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"plugin", "install", "agy", "--home", home}, &stdout, &stderr); code != 0 {
		t.Fatalf("install exit %d: %s", code, stderr.String())
	}
	wantDir := filepath.Join(configDir, "plugins", agyaddon.PluginName)
	for _, name := range []string{"plugin.json", "hooks.json"} {
		if _, err := os.Stat(filepath.Join(wantDir, name)); err != nil {
			t.Fatalf("missing installed file %s: %v", name, err)
		}
	}

	// Global hooks.json must never be created or modified.
	if _, err := os.Stat(filepath.Join(configDir, "hooks.json")); !os.IsNotExist(err) {
		t.Fatalf("install must not touch global hooks.json: %v", err)
	}

	stdout.Reset()
	if code := Run([]string{"plugin", "path", "agy", "--home", home}, &stdout, &stderr); code != 0 || strings.TrimSpace(stdout.String()) != wantDir {
		t.Fatalf("plugin path agy = %q (exit %d), want %s", stdout.String(), code, wantDir)
	}

	stdout.Reset()
	if code := Run([]string{"plugin", "install", "agy", "--home", home}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "already up to date") {
		t.Fatalf("second install exit %d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	code, checks, _ = agyDoctorChecks(t, home)
	if code != 0 || checks["addon"].Status != "ok" || !strings.Contains(checks["addon"].Detail, agyaddon.Version) || checks["platform"].Status != "ok" {
		t.Fatalf("doctor after install: exit %d, checks %+v", code, checks)
	}

	// Unsupported platform must fail doctor even when files and agy binary exist.
	agyPlatformCheck = func() error { return errors.New("agy process inspection and push delivery require Linux") }
	code, checks, _ = agyDoctorChecks(t, home)
	if code != 1 || checks["platform"].Status != "fail" {
		t.Fatalf("doctor on unsupported platform: exit %d, platform %+v", code, checks["platform"])
	}
	agyPlatformCheck = func() error { return nil }

	otherHome := t.TempDir()
	code, checks, _ = agyDoctorChecks(t, otherHome)
	if code != 1 || checks["addon"].Status != "fail" || !strings.Contains(checks["addon"].Detail, "outdated") {
		t.Fatalf("doctor for other home: exit %d, addon %+v", code, checks["addon"])
	}
}

func TestPluginAgyRelativeHomeWorksEndToEnd(t *testing.T) {
	base := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	configDir := filepath.Join(base, "gemini-config")
	t.Setenv(agyaddon.ConfigDirEnv, configDir)
	defer stubPluginLookPath(map[string]string{"agy": "/opt/bin/agy"})()

	origPlatform := agyPlatformCheck
	origFind := agyFindAncestor
	origPort := agyVerifyPort
	origMeta := agyVerifyMeta
	t.Cleanup(func() {
		agyPlatformCheck = origPlatform
		agyFindAncestor = origFind
		agyVerifyPort = origPort
		agyVerifyMeta = origMeta
	})
	agyPlatformCheck = func() error { return nil }
	agyFindAncestor = func() (int, uint64, error) { return 6161, 444555, nil }
	agyVerifyPort = func(int, string) (string, error) { return "127.0.0.1:42222", nil }
	agyVerifyMeta = func(context.Context, string, string, string) (string, int, error) {
		return agyaddon.InteractiveMode, 0, nil
	}

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"plugin", "install", "agy", "--home", "./profile"}, &stdout, &stderr); code != 0 {
		t.Fatalf("install with relative --home failed (exit %d): %s", code, stderr.String())
	}
	code, checks, _ := agyDoctorChecks(t, "./profile")
	if code != 0 || checks["addon"].Status != "ok" {
		t.Fatalf("doctor with relative --home failed: exit %d, addon %+v", code, checks["addon"])
	}

	t.Setenv(agyaddon.EnvLSAddress, "localhost:42222")
	t.Setenv(agyaddon.EnvCSRFToken, "rel-tok")
	t.Setenv(agyaddon.EnvConversationID, "conv-rel")
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"plugin", "agy-register", "--home", "./profile"}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-register with relative --home failed (exit %d): %s", code, stderr.String())
	}
	absReg := filepath.Join(base, "profile", ".gitmoot", "run", "agy", "6161.json")
	if _, err := os.Stat(absReg); err != nil {
		t.Fatalf("expected registration at %s: %v", absReg, err)
	}
}

func TestPluginAgyRegisterAndHookCommands(t *testing.T) {
	home := t.TempDir()
	registryDir := filepath.Join(home, ".gitmoot", "run", "agy")

	origFind := agyFindAncestor
	origPort := agyVerifyPort
	origMeta := agyVerifyMeta
	origInput := agyHookInput
	t.Cleanup(func() {
		agyFindAncestor = origFind
		agyVerifyPort = origPort
		agyVerifyMeta = origMeta
		agyHookInput = origInput
	})

	agyFindAncestor = func() (int, uint64, error) { return 5150, 777123, nil }
	agyVerifyPort = func(int, string) (string, error) { return "127.0.0.1:41234", nil }
	agyVerifyMeta = func(context.Context, string, string, string) (string, int, error) {
		return agyaddon.InteractiveMode, 0, nil
	}

	t.Setenv(agyaddon.EnvLSAddress, "127.0.0.1:41234")
	t.Setenv(agyaddon.EnvCSRFToken, "test-token-value")
	t.Setenv(agyaddon.EnvConversationID, "conv-initial")

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"plugin", "agy-register", "--home", home}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-register exit %d: %s", code, stderr.String())
	}
	reg, _, err := agyaddon.ReadRegistration(agyaddon.RegistrationPath(registryDir, 5150))
	if err != nil {
		t.Fatalf("registration not written: %v", err)
	}
	if reg.ConversationID != "conv-initial" || reg.PID != 5150 {
		t.Fatalf("unexpected registration: %+v", reg)
	}

	// Hook updates conversation pin for top-level conversation and outputs `{}` with exit 0.
	agyHookInput = strings.NewReader(`{"conversationId":"conv-switched","hookEventName":"SessionStart"}`)
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"plugin", "agy-hook", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-hook exit %d: %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "{}" {
		t.Fatalf("agy-hook stdout = %q, want {}", stdout.String())
	}
	pin, _, err := agyaddon.ReadConvPin(agyaddon.ConvPinPath(registryDir, 5150))
	if err != nil {
		t.Fatalf("conv pin not written: %v", err)
	}
	if pin.ConversationID != "conv-switched" || pin.Event != "SessionStart" {
		t.Fatalf("unexpected conv pin: %+v", pin)
	}
}

func TestPluginAgyHookNudgesUnregisteredAncestor(t *testing.T) {
	home := t.TempDir()
	registryDir := filepath.Join(home, "profile dir", ".gitmoot", "run", "agy")
	customBin := "/opt/my gitmoot/bin/gitmoot"

	origExec := pluginExecutable
	origFind := agyFindAncestor
	origPort := agyVerifyPort
	origMeta := agyVerifyMeta
	origInput := agyHookInput
	t.Cleanup(func() {
		pluginExecutable = origExec
		agyFindAncestor = origFind
		agyVerifyPort = origPort
		agyVerifyMeta = origMeta
		agyHookInput = origInput
	})

	pluginExecutable = func() (string, error) { return customBin, nil }
	agyFindAncestor = func() (int, uint64, error) { return 6262, 888999, nil }
	agyVerifyPort = func(int, string) (string, error) {
		t.Fatal("VerifyPort must not be called when process is unregistered")
		return "", nil
	}
	agyVerifyMeta = func(context.Context, string, string, string) (string, int, error) {
		t.Fatal("VerifyMetadata must not be called when process is unregistered")
		return "", 0, nil
	}

	wantCmd := shellquote.Posix(customBin) + " plugin agy-register --registry-dir " + shellquote.Posix(registryDir)

	// First PreInvocation of a turn (invocationNum == 0) nudges with the hook's own executable and --registry-dir.
	agyHookInput = strings.NewReader(`{"conversationId":"conv-fresh","rootConversationId":"conv-fresh","hookEventName":"PreInvocation","invocationNum":0}`)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"plugin", "agy-hook", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-hook PreInvocation(0) exit %d: %s", code, stderr.String())
	}
	var got struct {
		InjectSteps []struct {
			SystemMessage *struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("agy-hook PreInvocation(0) stdout invalid JSON %q: %v", stdout.String(), err)
	}
	if len(got.InjectSteps) != 1 || got.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("agy-hook PreInvocation(0) output = %s, want 1 injectSteps.systemMessage", stdout.String())
	}
	msg := got.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msg, wantCmd) {
		t.Fatalf("nudge message %q does not contain exact command %q", msg, wantCmd)
	}
	if _, err := os.Stat(registryDir); !os.IsNotExist(err) {
		t.Fatalf("unregistered hook must not create registry dir: %v", err)
	}

	// Non-nudge cases that must output `{}` (single trigger per turn + subagent/child filters).
	for _, tc := range []struct {
		name  string
		input string
	}{
		{
			name:  "SessionStart",
			input: `{"conversationId":"conv-fresh","hookEventName":"SessionStart"}`,
		},
		{
			name:  "PreInvocation_subsequent_in_turn",
			input: `{"conversationId":"conv-fresh","hookEventName":"PreInvocation","invocationNum":1}`,
		},
		{
			name:  "subagent_parentConversationId",
			input: `{"conversationId":"conv-sub","parentConversationId":"conv-parent","hookEventName":"PreInvocation","invocationNum":0}`,
		},
		{
			name:  "child_rootConversationId_mismatch",
			input: `{"conversationId":"conv-sub","rootConversationId":"conv-root","hookEventName":"PreInvocation","invocationNum":0}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agyHookInput = strings.NewReader(tc.input)
			stdout.Reset()
			stderr.Reset()
			if code := Run([]string{"plugin", "agy-hook", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
				t.Fatalf("agy-hook %s exit %d: %s", tc.name, code, stderr.String())
			}
			if strings.TrimSpace(stdout.String()) != "{}" {
				t.Fatalf("agy-hook %s stdout = %q, want {}", tc.name, stdout.String())
			}
		})
	}

	// A stale registration for the same PID with a different startTimeTicks is not valid and must still nudge.
	if err := agyaddon.EnsureRegistryDir(registryDir); err != nil {
		t.Fatal(err)
	}
	staleData, err := json.Marshal(agyaddon.Registration{
		Version:        agyaddon.RegistrationVersion,
		PID:            6262,
		StartTimeTicks: 111111, // mismatched start time
		LSAddress:      "127.0.0.1:43210",
		CSRFToken:      "stale-token",
		ConversationID: "conv-stale",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyaddon.RegistrationPath(registryDir, 6262), staleData, 0o600); err != nil {
		t.Fatal(err)
	}
	agyHookInput = strings.NewReader(`{"conversationId":"conv-fresh","hookEventName":"PreInvocation","invocationNum":0}`)
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"plugin", "agy-hook", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-hook stale reg exit %d: %s", code, stderr.String())
	}
	var staleOut struct {
		InjectSteps []struct {
			SystemMessage *struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &staleOut); err != nil || len(staleOut.InjectSteps) != 1 || staleOut.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected nudge on stale startTimeTicks registration, got %q (err=%v)", stdout.String(), err)
	}

	// Running `plugin agy-register --registry-dir <dir>` writes to that explicit registry dir
	// and silences subsequent hook nudges.
	agyVerifyPort = func(int, string) (string, error) { return "127.0.0.1:43210", nil }
	agyVerifyMeta = func(context.Context, string, string, string) (string, int, error) {
		return agyaddon.InteractiveMode, 0, nil
	}
	t.Setenv(agyaddon.EnvLSAddress, "127.0.0.1:43210")
	t.Setenv(agyaddon.EnvCSRFToken, "reg-token")
	t.Setenv(agyaddon.EnvConversationID, "conv-fresh")
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"plugin", "agy-register", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-register --registry-dir exit %d: %s", code, stderr.String())
	}
	reg, _, err := agyaddon.ReadRegistration(agyaddon.RegistrationPath(registryDir, 6262))
	if err != nil || reg.StartTimeTicks != 888999 {
		t.Fatalf("expected registration in explicit registryDir, got reg=%+v err=%v", reg, err)
	}
	agyHookInput = strings.NewReader(`{"conversationId":"conv-fresh","hookEventName":"PreInvocation","invocationNum":0}`)
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"plugin", "agy-hook", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-hook after register exit %d: %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "{}" {
		t.Fatalf("agy-hook after register stdout = %q, want {}", stdout.String())
	}
}

func TestPluginAgyHookFailSafeOnErrors(t *testing.T) {
	home := t.TempDir()
	registryDir := filepath.Join(home, ".gitmoot", "run", "agy")

	origFind := agyFindAncestor
	origInput := agyHookInput
	t.Cleanup(func() {
		agyFindAncestor = origFind
		agyHookInput = origInput
	})

	// Decode error (type mismatch after hookEventName is already populated) -> `{}` and exit 0.
	agyFindAncestor = func() (int, uint64, error) { return 7373, 123456, nil }
	agyHookInput = strings.NewReader(`{"hookEventName":"PreInvocation","conversationId":123}`)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"plugin", "agy-hook", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-hook malformed JSON exit %d: %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "{}" {
		t.Fatalf("agy-hook malformed JSON stdout = %q, want {}", stdout.String())
	}

	// Ancestor lookup error -> `{}` and exit 0.
	agyFindAncestor = func() (int, uint64, error) { return 0, 0, errors.New("no agy ancestor") }
	agyHookInput = strings.NewReader(`{"conversationId":"conv-err","hookEventName":"PreInvocation","invocationNum":0}`)
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"plugin", "agy-hook", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-hook ancestor error exit %d: %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "{}" {
		t.Fatalf("agy-hook ancestor error stdout = %q, want {}", stdout.String())
	}

	// Corrupt registration file -> fail-safe `{}` and exit 0.
	if err := agyaddon.EnsureRegistryDir(registryDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyaddon.RegistrationPath(registryDir, 7373), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	agyFindAncestor = func() (int, uint64, error) { return 7373, 123456, nil }
	agyHookInput = strings.NewReader(`{"conversationId":"conv-err","hookEventName":"PreInvocation","invocationNum":0}`)
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"plugin", "agy-hook", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-hook corrupt file exit %d: %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "{}" {
		t.Fatalf("agy-hook corrupt file stdout = %q, want {}", stdout.String())
	}
}

func TestPluginAgyRegisterAndHookUseExpandedTimeoutBudget(t *testing.T) {
	home := t.TempDir()
	registryDir := filepath.Join(home, ".gitmoot", "run", "agy")

	origFind := agyFindAncestor
	origPort := agyVerifyPort
	origMeta := agyVerifyMeta
	origInput := agyHookInput
	t.Cleanup(func() {
		agyFindAncestor = origFind
		agyVerifyPort = origPort
		agyVerifyMeta = origMeta
		agyHookInput = origInput
	})

	agyFindAncestor = func() (int, uint64, error) { return 8484, 555666, nil }
	agyVerifyPort = func(int, string) (string, error) { return "127.0.0.1:44444", nil }

	var regRemaining, hookRemaining time.Duration
	agyVerifyMeta = func(ctx context.Context, _, _, _ string) (string, int, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			return "", 0, errors.New("expected context with deadline")
		}
		rem := time.Until(deadline)
		if regRemaining == 0 {
			regRemaining = rem
		} else {
			hookRemaining = rem
		}
		select {
		case <-time.After(15 * time.Millisecond):
		case <-ctx.Done():
			return "", 0, ctx.Err()
		}
		return agyaddon.InteractiveMode, 0, nil
	}

	t.Setenv(agyaddon.EnvLSAddress, "127.0.0.1:44444")
	t.Setenv(agyaddon.EnvCSRFToken, "slow-verifier-tok")
	t.Setenv(agyaddon.EnvConversationID, "conv-slow-1")

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"plugin", "agy-register", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-register exit %d: %s", code, stderr.String())
	}
	if regRemaining < 15*time.Second {
		t.Fatalf("agy-register metadata ctx budget = %v, want >= 15s", regRemaining)
	}
	if _, _, err := agyaddon.ReadRegistration(agyaddon.RegistrationPath(registryDir, 8484)); err != nil {
		t.Fatalf("expected registration written: %v", err)
	}

	agyHookInput = strings.NewReader(`{"conversationId":"conv-slow-2","hookEventName":"PreInvocation","invocationNum":0}`)
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"plugin", "agy-hook", "--registry-dir", registryDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("agy-hook exit %d: %s", code, stderr.String())
	}
	if hookRemaining < 15*time.Second {
		t.Fatalf("agy-hook metadata ctx budget = %v, want >= 15s", hookRemaining)
	}
	pin, _, err := agyaddon.ReadConvPin(agyaddon.ConvPinPath(registryDir, 8484))
	if err != nil || pin.ConversationID != "conv-slow-2" {
		t.Fatalf("expected conv pin conv-slow-2, got pin=%+v err=%v", pin, err)
	}
}
