package agyaddon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gitmoot/gitmoot/internal/shellquote"
)

func TestInstallAndInspectPlugin(t *testing.T) {
	tmp := t.TempDir()
	pluginDir := filepath.Join(tmp, "plugins", PluginName)
	registryDir := filepath.Join(tmp, ".gitmoot", "run", "agy")
	gitmootBin := "/usr/local/bin/gitmoot"

	insp, err := Inspect(pluginDir, registryDir, gitmootBin)
	if err != nil {
		t.Fatal(err)
	}
	if insp.Status != StatusMissing {
		t.Fatalf("before install: status=%q, want missing", insp.Status)
	}

	gotDir, changed, err := Install(pluginDir, registryDir, gitmootBin)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if gotDir != pluginDir || !changed {
		t.Fatalf("Install = (%q, %v), want (%q, true)", gotDir, changed, pluginDir)
	}

	hooksRaw, err := os.ReadFile(filepath.Join(pluginDir, hooksFile))
	if err != nil {
		t.Fatal(err)
	}
	var hooks map[string]any
	if err := json.Unmarshal(hooksRaw, &hooks); err != nil {
		t.Fatalf("hooks.json invalid JSON: %v", err)
	}
	if !strings.Contains(string(hooksRaw), "agy-hook") || !strings.Contains(string(hooksRaw), registryDir) {
		t.Fatalf("hooks.json missing agy-hook or registryDir:\n%s", string(hooksRaw))
	}

	_, changed, err = Install(pluginDir, registryDir, gitmootBin)
	if err != nil || changed {
		t.Fatalf("second Install = (changed=%v, err=%v), want (false, nil)", changed, err)
	}

	insp, err = Inspect(pluginDir, registryDir, gitmootBin)
	if err != nil || insp.Status != StatusInstalled || insp.Version != Version {
		t.Fatalf("Inspect after install = %+v, err=%v", insp, err)
	}

	otherRegistry := filepath.Join(tmp, "other", ".gitmoot", "run", "agy")
	insp, err = Inspect(pluginDir, otherRegistry, gitmootBin)
	if err != nil || insp.Status != StatusOutdated || insp.RegistryDir != registryDir {
		t.Fatalf("Inspect for other registry = %+v, err=%v", insp, err)
	}

	if err := os.WriteFile(filepath.Join(pluginDir, hooksFile), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	insp, err = Inspect(pluginDir, registryDir, gitmootBin)
	if err != nil || insp.Status != StatusOutdated {
		t.Fatalf("Inspect after edit = %+v, err=%v", insp, err)
	}
}

func TestRegisterFromEnvValidationAndFastPath(t *testing.T) {
	registryDir := filepath.Join(t.TempDir(), "run", "agy")
	envMap := map[string]string{
		EnvLSAddress:      "localhost:43883",
		EnvCSRFToken:      "00000000-1111-2222-3333-444444444444",
		EnvConversationID: "conv-1",
		EnvHerdrPaneID:    "w1:p1",
	}
	getenv := func(k string) string { return envMap[k] }

	metaCalls := 0
	portCalls := 0
	opts := RegisterOptions{
		RegistryDir:  registryDir,
		Getenv:       getenv,
		FindAncestor: func() (int, uint64, error) { return 4242, 999001, nil },
		VerifyPort: func(pid int, addr string) (string, error) {
			portCalls++
			if pid != 4242 || addr != envMap[EnvLSAddress] {
				return "", errors.New("wrong pid/addr")
			}
			// Resolves localhost to the concrete verified numeric loopback address.
			return "127.0.0.1:43883", nil
		},
		VerifyMetadata: func(_ context.Context, addr, token, conv string) (string, int, error) {
			metaCalls++
			if addr != "127.0.0.1:43883" {
				t.Errorf("VerifyMetadata got %q, want concrete 127.0.0.1:43883", addr)
			}
			return InteractiveMode, 0, nil
		},
		Now: func() time.Time { return time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC) },
	}

	wrote, err := RegisterFromEnv(context.Background(), opts)
	if err != nil || !wrote {
		t.Fatalf("first RegisterFromEnv = (%v, %v), want (true, nil)", wrote, err)
	}
	if metaCalls != 1 || portCalls != 1 {
		t.Fatalf("expected 1 verify call each, got meta=%d port=%d", metaCalls, portCalls)
	}

	dirInfo, err := os.Lstat(registryDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("registry dir mode = %v, err=%v; want 0700", dirInfo.Mode().Perm(), err)
	}
	reg, fileInfo, err := ReadRegistration(RegistrationPath(registryDir, 4242))
	if err != nil {
		t.Fatalf("ReadRegistration: %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("registration file mode = %04o, want 0600", fileInfo.Mode().Perm())
	}
	if reg.PID != 4242 || reg.StartTimeTicks != 999001 || reg.ConversationID != "conv-1" || reg.LSAddress != "127.0.0.1:43883" {
		t.Fatalf("unexpected registration: %+v", reg)
	}

	// Second call hits fast path without re-verifying metadata once port owner matches concrete address.
	wrote, err = RegisterFromEnv(context.Background(), opts)
	if err != nil || wrote {
		t.Fatalf("second RegisterFromEnv = (%v, %v), want (false, nil)", wrote, err)
	}
	if metaCalls != 1 || portCalls != 2 {
		t.Fatalf("fast path should check concrete port and skip metadata: meta=%d port=%d", metaCalls, portCalls)
	}

	// Same port moving from IPv4 to IPv6 must NOT be treated as unchanged.
	v6Opts := opts
	v6Opts.VerifyPort = func(pid int, addr string) (string, error) {
		portCalls++
		return "[::1]:43883", nil
	}
	v6Opts.VerifyMetadata = func(_ context.Context, addr, _, _ string) (string, int, error) {
		metaCalls++
		if addr != "[::1]:43883" {
			t.Errorf("expected concrete IPv6 addr, got %q", addr)
		}
		return InteractiveMode, 0, nil
	}
	wrote, err = RegisterFromEnv(context.Background(), v6Opts)
	if err != nil || !wrote {
		t.Fatalf("IPv4->IPv6 endpoint change = (%v, %v), want (true, nil)", wrote, err)
	}
	reg, _, err = ReadRegistration(RegistrationPath(registryDir, 4242))
	if err != nil || reg.LSAddress != "[::1]:43883" {
		t.Fatalf("expected updated IPv6 lsAddress, got %+v err=%v", reg, err)
	}

	// Subagent (nestingDepth > 0) is refused.
	subOpts := opts
	subOpts.Getenv = func(k string) string {
		if k == EnvConversationID {
			return "sub-conv"
		}
		return envMap[k]
	}
	subOpts.VerifyMetadata = func(_ context.Context, _, _, _ string) (string, int, error) {
		return InteractiveMode, 1, nil
	}
	if wrote, err := RegisterFromEnv(context.Background(), subOpts); err == nil || wrote {
		t.Fatalf("subagent should be rejected, got (%v, %v)", wrote, err)
	}

	// Non-interactive print mode is refused.
	printOpts := subOpts
	printOpts.VerifyMetadata = func(_ context.Context, _, _, _ string) (string, int, error) {
		return "INTERACTION_MODE_NON_INTERACTIVE", 0, nil
	}
	if wrote, err := RegisterFromEnv(context.Background(), printOpts); err == nil || wrote {
		t.Fatalf("non-interactive session should be rejected, got (%v, %v)", wrote, err)
	}

	// Non-loopback lsAddress is refused.
	remoteOpts := opts
	remoteOpts.Getenv = func(k string) string {
		if k == EnvLSAddress {
			return "192.168.1.50:43883"
		}
		return envMap[k]
	}
	if wrote, err := RegisterFromEnv(context.Background(), remoteOpts); err == nil || wrote {
		t.Fatalf("non-loopback lsAddress should be rejected, got (%v, %v)", wrote, err)
	}
}

func TestHandleHookConversationRejectsUnregisteredAndSubagents(t *testing.T) {
	registryDir := filepath.Join(t.TempDir(), "run", "agy")
	now := func() time.Time { return time.Date(2026, 11, 27, 8, 5, 0, 0, time.UTC) }

	// Unregistered PID is ignored cleanly.
	res, err := HandleHookConversation(context.Background(), HookConversationOptions{
		RegistryDir:    registryDir,
		PID:            4242,
		StartTimeTicks: 999001,
		ConversationID: "conv-new",
		Event:          "SessionStart",
		VerifyPort:     func(int, string) (string, error) { return "127.0.0.1:43883", nil },
		VerifyMetadata: func(context.Context, string, string, string) (string, int, error) { return InteractiveMode, 0, nil },
		Now:            now,
	})
	if err != nil || res.Status != RegistrationMissing || res.Pinned {
		t.Fatalf("unregistered hook = (%+v, %v), want (missing, false, nil)", res, err)
	}

	// Register PID 4242 at baseTime.
	baseTime := time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)
	_, err = RegisterFromEnv(context.Background(), RegisterOptions{
		RegistryDir: registryDir,
		Getenv: func(k string) string {
			return map[string]string{
				EnvLSAddress:      "127.0.0.1:43883",
				EnvCSRFToken:      "tok",
				EnvConversationID: "conv-1",
			}[k]
		},
		FindAncestor:   func() (int, uint64, error) { return 4242, 999001, nil },
		VerifyPort:     func(int, string) (string, error) { return "127.0.0.1:43883", nil },
		VerifyMetadata: func(context.Context, string, string, string) (string, int, error) { return InteractiveMode, 0, nil },
		Now:            func() time.Time { return baseTime },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Subagent hook under the same PID (nestingDepth == 1) must NOT write a pin.
	res, err = HandleHookConversation(context.Background(), HookConversationOptions{
		RegistryDir:    registryDir,
		PID:            4242,
		StartTimeTicks: 999001,
		ConversationID: "conv-subagent",
		Event:          "SessionStart",
		VerifyPort:     func(int, string) (string, error) { return "127.0.0.1:43883", nil },
		VerifyMetadata: func(context.Context, string, string, string) (string, int, error) { return InteractiveMode, 1, nil },
		Now:            now,
	})
	if err != nil || res.Status != RegistrationValid || res.Pinned {
		t.Fatalf("subagent hook = (%+v, %v), want (valid, false, nil)", res, err)
	}
	if _, err := os.Stat(ConvPinPath(registryDir, 4242)); !os.IsNotExist(err) {
		t.Fatalf("subagent hook created conv pin: %v", err)
	}

	// Mismatched startTime is ignored.
	res, err = HandleHookConversation(context.Background(), HookConversationOptions{
		RegistryDir:    registryDir,
		PID:            4242,
		StartTimeTicks: 111111,
		ConversationID: "conv-wrong",
		Event:          "SessionStart",
		VerifyPort:     func(int, string) (string, error) { return "127.0.0.1:43883", nil },
		VerifyMetadata: func(context.Context, string, string, string) (string, int, error) { return InteractiveMode, 0, nil },
		Now:            now,
	})
	if err != nil || res.Status != RegistrationMissing || res.Pinned {
		t.Fatalf("mismatched startTime = (%+v, %v), want (missing, false, nil)", res, err)
	}

	// Interactive top-level conversation (nestingDepth == 0) writes 0600 <pid>.conv.json.
	res, err = HandleHookConversation(context.Background(), HookConversationOptions{
		RegistryDir:    registryDir,
		PID:            4242,
		StartTimeTicks: 999001,
		ConversationID: "conv-2",
		Event:          "PreInvocation",
		VerifyPort:     func(int, string) (string, error) { return "127.0.0.1:43883", nil },
		VerifyMetadata: func(context.Context, string, string, string) (string, int, error) { return InteractiveMode, 0, nil },
		Now:            now,
	})
	if err != nil || res.Status != RegistrationValid || !res.Pinned {
		t.Fatalf("matching top-level hook = (%+v, %v), want (valid, true, nil)", res, err)
	}
	pin, info, err := ReadConvPin(ConvPinPath(registryDir, 4242))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || pin.ConversationID != "conv-2" || pin.Event != "PreInvocation" {
		t.Fatalf("unexpected pin: %+v mode=%04o", pin, info.Mode().Perm())
	}

	// An older hook event finishing after a newer one must NOT overwrite the newer pin.
	res, err = HandleHookConversation(context.Background(), HookConversationOptions{
		RegistryDir:    registryDir,
		PID:            4242,
		StartTimeTicks: 999001,
		ConversationID: "conv-stale-late",
		Event:          "SessionStart",
		VerifyPort:     func(int, string) (string, error) { return "127.0.0.1:43883", nil },
		VerifyMetadata: func(context.Context, string, string, string) (string, int, error) { return InteractiveMode, 0, nil },
		Now:            func() time.Time { return baseTime.Add(2 * time.Minute) }, // older than 8:05 conv-2
	})
	if err != nil || res.Status != RegistrationValid || res.Pinned {
		t.Fatalf("stale out-of-order hook = (%+v, %v), want (valid, false, nil)", res, err)
	}
	pin, _, err = ReadConvPin(ConvPinPath(registryDir, 4242))
	if err != nil || pin.ConversationID != "conv-2" {
		t.Fatalf("stale hook overwrote newer pin: %+v err=%v", pin, err)
	}
}

func TestPruneDeadRegistrations(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agy")
	if err := EnsureRegistryDir(dir); err != nil {
		t.Fatal(err)
	}
	writeReg := func(pid int, start uint64) string {
		p := RegistrationPath(dir, pid)
		data, _ := json.Marshal(Registration{Version: RegistrationVersion, PID: pid, StartTimeTicks: start, LSAddress: "127.0.0.1:1234", CSRFToken: "t", ConversationID: "c"})
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	deadPath := writeReg(1001, 50)
	reusedPath := writeReg(1002, 50)
	livePath := writeReg(1003, 77)

	PruneDeadRegistrationsWith(
		dir,
		func(pid int) bool { return pid != 1001 },
		func(pid int) (uint64, error) {
			if pid == 1002 {
				return 99, nil
			}
			return 77, nil
		},
	)
	if _, err := os.Stat(deadPath); !os.IsNotExist(err) {
		t.Fatalf("dead PID file was not pruned: %v", err)
	}
	if _, err := os.Stat(reusedPath); !os.IsNotExist(err) {
		t.Fatalf("reused PID file was not pruned: %v", err)
	}
	if _, err := os.Stat(livePath); err != nil {
		t.Fatalf("live PID file was wrongly removed: %v", err)
	}
}

func TestVerifyPIDOwnsLoopbackPortConcreteAddressBinding(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("procfs port ownership verification is Linux-only")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}

	// Exact IPv4 loopback succeeds and returns concrete 127.0.0.1:<port>.
	got, err := VerifyPIDOwnsLoopbackPort(os.Getpid(), addr)
	if err != nil || got != addr {
		t.Fatalf("VerifyPIDOwnsLoopbackPort(self, %s) = (%q, %v), want (%q, nil)", addr, got, err, addr)
	}

	// Querying localhost:<port> resolves to the concrete 127.0.0.1:<port> owned by this PID.
	got, err = VerifyPIDOwnsLoopbackPort(os.Getpid(), net.JoinHostPort("localhost", portStr))
	if err != nil || got != addr {
		t.Fatalf("VerifyPIDOwnsLoopbackPort(self, localhost:%s) = (%q, %v), want (%q, nil)", portStr, got, err, addr)
	}

	// Querying [::1]:<port> MUST fail because this PID only listens on IPv4 127.0.0.1!
	if gotV6, err := VerifyPIDOwnsLoopbackPort(os.Getpid(), net.JoinHostPort("::1", portStr)); err == nil {
		t.Fatalf("expected [::1]:%s to be rejected for IPv4-only listener, got %q", portStr, gotV6)
	}

	// PID 1 does not own our test server's ephemeral port.
	if _, err := VerifyPIDOwnsLoopbackPort(1, addr); err == nil {
		t.Fatalf("expected PID 1 not to own %s", addr)
	}
	// Non-loopback address is rejected before touching procfs.
	if _, err := VerifyPIDOwnsLoopbackPort(os.Getpid(), "10.0.0.1:443"); err == nil {
		t.Fatal("expected non-loopback address to be rejected")
	}
}

// An installed plugin written by v1 (5s hook timeout and v1 layout version) is
// reported outdated, so `gitmoot plugin doctor agy` tells the operator to
// reinstall the longer budget (#2816).
func TestInspectFlagsHooksWithTheOldTimeoutOutdated(t *testing.T) {
	dir := t.TempDir()
	registryDir := filepath.Join(dir, "run", "agy")
	gitmootBin := "/usr/local/bin/gitmoot"
	pluginDir := filepath.Join(dir, "plugins", PluginName)
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Reconstruct the exact v1 plugin fixture (timeout=5, v1 version hash),
	// independent of the current Version and hookTimeoutSeconds values.
	v1Sum := sha256.Sum256([]byte("gitmoot-agy-plugin-v1:SessionStart+PreInvocation:agy-hook"))
	v1Version := hex.EncodeToString(v1Sum[:6])

	v1Manifest := "{\n  \"name\": \"gitmoot\"\n}\n"
	hookCmd := fmt.Sprintf("%s plugin agy-hook --registry-dir %s",
		shellquote.Posix(gitmootBin), shellquote.Posix(registryDir))
	v1Handler := []map[string]any{
		{
			"type":    "command",
			"command": hookCmd,
			"timeout": 5,
		},
	}
	v1Hooks, err := json.MarshalIndent(map[string]any{
		"gitmoot-inbox": map[string]any{
			"SessionStart":  v1Handler,
			"PreInvocation": v1Handler,
		},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	v1Hooks = append(v1Hooks, '\n')
	v1Meta, err := json.MarshalIndent(pluginMeta{
		Version:     v1Version,
		RegistryDir: registryDir,
		GitmootBin:  gitmootBin,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	v1Meta = append(v1Meta, '\n')

	if err := os.WriteFile(filepath.Join(pluginDir, pluginManifestFile), []byte(v1Manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, hooksFile), v1Hooks, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, metaFile), v1Meta, 0o644); err != nil {
		t.Fatal(err)
	}

	insp, err := Inspect(pluginDir, registryDir, gitmootBin)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if insp.Status != StatusOutdated {
		t.Fatalf("Inspect status for v1 fixture = %q, want %q", insp.Status, StatusOutdated)
	}
	if insp.Version != v1Version || insp.ExpectedVersion != Version || insp.Version == insp.ExpectedVersion {
		t.Fatalf("Inspect versions = (have=%q, want=%q), expected distinct v1=%q vs current=%q",
			insp.Version, insp.ExpectedVersion, v1Version, Version)
	}
}

func TestDefaultVerifyMetadataInnerTimeoutSubprocess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake agy script")
	}
	if metadataProbeTimeout < 15*time.Second {
		t.Fatalf("default metadataProbeTimeout = %v, want >= 15s", metadataProbeTimeout)
	}
	if !(MetadataProbeTimeout < RegistrationTimeout && RegistrationTimeout < time.Duration(hookTimeoutSeconds)*time.Second) {
		t.Fatalf("timeout ordering violated: probe=%v registration=%v hook=%ds",
			MetadataProbeTimeout, RegistrationTimeout, hookTimeoutSeconds)
	}

	fakeAgy := filepath.Join(t.TempDir(), "fake-agy")
	script := "#!/bin/sh\nsleep 0.15\nprintf '%s\\n' '{\"response\":{\"conversationMetadata\":{\"metadata\":{\"interactionMode\":\"INTERACTION_MODE_INTERACTIVE\",\"nestingDepth\":0}}}}'\n"
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	origTimeout := metadataProbeTimeout
	t.Cleanup(func() { metadataProbeTimeout = origTimeout })

	// Sleeping past a shortened inner timeout fails at the subprocess boundary.
	metadataProbeTimeout = 50 * time.Millisecond
	if _, _, err := DefaultVerifyMetadata(context.Background(), fakeAgy, "127.0.0.1:41234", "tok", "conv-1"); err == nil {
		t.Fatal("expected DefaultVerifyMetadata to time out under 50ms budget")
	}

	// Sleeping within an expanded inner timeout succeeds and parses the metadata response.
	metadataProbeTimeout = 2 * time.Second
	mode, depth, err := DefaultVerifyMetadata(context.Background(), fakeAgy, "127.0.0.1:41234", "tok", "conv-1")
	if err != nil || mode != InteractiveMode || depth != 0 {
		t.Fatalf("DefaultVerifyMetadata under 2s budget = (%q, %d, %v), want (%q, 0, nil)", mode, depth, err, InteractiveMode)
	}
}

// A failed metadata probe names what agy printed (#2833), with the CSRF token
// redacted, instead of only "exit status 2".
func TestDefaultVerifyMetadataReportsProbeStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake agy script")
	}
	fakeAgy := filepath.Join(t.TempDir(), "fake-agy")
	script := "#!/bin/sh\nprintf 'exec: /root/.local/bin/agy.123.old: not found\\n  token %s\\n' \"$ANTIGRAVITY_CSRF_TOKEN\" >&2\nexit 2\n"
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err := DefaultVerifyMetadata(context.Background(), fakeAgy, "127.0.0.1:41234", "secret-csrf", "conv-1")
	if err == nil {
		t.Fatal("DefaultVerifyMetadata succeeded, want the probe failure")
	}
	msg := err.Error()
	if !strings.Contains(msg, "exit status 2") || !strings.Contains(msg, "agy.123.old: not found token [redacted]") {
		t.Fatalf("error = %q, want the exit status and the probe's stderr on one line", msg)
	}
	if strings.Contains(msg, "secret-csrf") {
		t.Fatalf("error = %q leaks the CSRF token", msg)
	}
}

func TestProbeStderrDetailStripsControlsAndHonorsTheCap(t *testing.T) {
	got := probeStderrDetail("\x1b[31mred\x1b[0m\x07 alert\n", "")
	if strings.ContainsRune(got, 0x1b) || strings.ContainsRune(got, 0x07) || got != "[31mred[0m alert" {
		t.Fatalf("detail = %q, want control characters dropped", got)
	}
	long := probeStderrDetail(strings.Repeat("x", 400)+strings.Repeat("é", 200), "")
	if len(long) > maxProbeStderrDetail || !strings.HasSuffix(long, "…") || !utf8.ValidString(long) {
		t.Fatalf("detail is %d bytes (cap %d), suffix/validity wrong: %q", len(long), maxProbeStderrDetail, long)
	}
}

// A session whose agy binary was replaced on disk is told to restart instead
// of getting a bare probe failure (#2833).
func TestRegisterFromEnvNamesAReplacedAgyBinary(t *testing.T) {
	envMap := map[string]string{
		EnvLSAddress:      "127.0.0.1:43883",
		EnvCSRFToken:      "tok",
		EnvConversationID: "conv-1",
	}
	probeErr := errors.New("agentapi get-conversation-metadata: exit status 2")
	for _, replaced := range []bool{false, true} {
		_, err := RegisterFromEnv(context.Background(), RegisterOptions{
			RegistryDir:  filepath.Join(t.TempDir(), "run", "agy"),
			Getenv:       func(k string) string { return envMap[k] },
			FindAncestor: func() (int, uint64, error) { return 4242, 999001, nil },
			VerifyPort:   func(int, string) (string, error) { return "127.0.0.1:43883", nil },
			VerifyMetadata: func(context.Context, string, string, string) (string, int, error) {
				return "", 0, probeErr
			},
			ExeReplaced: func(pid int) bool { return replaced && pid == 4242 },
		})
		if !errors.Is(err, probeErr) {
			t.Fatalf("replaced=%v: err = %v, want it to wrap the probe error", replaced, err)
		}
		if got := strings.Contains(err.Error(), "restart the session"); got != replaced {
			t.Fatalf("replaced=%v: err = %q, restart advice present = %v", replaced, err, got)
		}
	}
}

func TestInteractiveAgyProcessClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		want bool
	}{
		{name: "live_interactive_seat", argv: []string{"agy", "--dangerously-skip-permissions", "--conversation", "07be3266-751c-4443-97e7-83af9cb3bbb1"}, want: false},
		{name: "short_interactive_flag", argv: []string{"agy", "-i", "hello"}, want: false},
		{name: "long_interactive_flag", argv: []string{"agy", "--prompt-interactive", "hello"}, want: false},
		{name: "long_interactive_equals", argv: []string{"agy", "--prompt-interactive=hello"}, want: false},
		{name: "positional_after_double_dash", argv: []string{"agy", "--", "-p"}, want: false},
		{name: "short_print_flag", argv: []string{"agy", "-p", "hello"}, want: true},
		{name: "short_print_equals", argv: []string{"agy", "-p=hello"}, want: true},
		{name: "long_print_flag", argv: []string{"agy", "--print", "hello"}, want: true},
		{name: "long_print_equals", argv: []string{"agy", "--print=hello"}, want: true},
		{name: "long_prompt_flag", argv: []string{"agy", "--prompt", "hello"}, want: true},
		{name: "long_prompt_equals", argv: []string{"agy", "--prompt=hello"}, want: true},
		{name: "input_format_stream_json", argv: []string{"agy", "--input-format", "stream-json"}, want: true},
		{name: "input_format_stream_json_equals", argv: []string{"agy", "--input-format=stream-json"}, want: true},
		{name: "output_format_stream_json", argv: []string{"agy", "--output-format", "stream-json"}, want: true},
		{name: "output_format_stream_json_equals", argv: []string{"agy", "--output-format=stream-json"}, want: true},
		{name: "input_format_non_stream", argv: []string{"agy", "--input-format", "text"}, want: false},
		{name: "output_format_non_stream", argv: []string{"agy", "--output-format=text"}, want: false},
		{name: "stream_json_after_double_dash", argv: []string{"agy", "--", "--output-format=stream-json"}, want: false},
		{name: "dangling_output_format", argv: []string{"agy", "--output-format"}, want: false},
	} {
		t.Run("argv/"+tc.name, func(t *testing.T) {
			if got := agyArgvHasHeadlessFlag(tc.argv); got != tc.want {
				t.Fatalf("agyArgvHasHeadlessFlag(%v) = %v, want %v", tc.argv, got, tc.want)
			}
		})
	}

	if got := parseProcCmdline([]byte("agy\x00--conversation\x00abc\x00")); len(got) != 3 || got[0] != "agy" || got[2] != "abc" {
		t.Fatalf("parseProcCmdline = %v", got)
	}
	if got := parseProcCmdline([]byte{0}); len(got) != 0 {
		t.Fatalf("parseProcCmdline empty = %v, want empty", got)
	}

	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{
			name: "space_separated_uuid",
			argv: []string{"agy", "--dangerously-skip-permissions", "--conversation", "2f2a046e-ca40-42c1-9b47-712a25312fbe"},
			want: "2f2a046e-ca40-42c1-9b47-712a25312fbe",
		},
		{
			name: "equals_form_uuid",
			argv: []string{"agy", "--dangerously-skip-permissions", "--conversation=2f2a046e-ca40-42c1-9b47-712a25312fbe"},
			want: "2f2a046e-ca40-42c1-9b47-712a25312fbe",
		},
		{
			name: "absent",
			argv: []string{"agy", "--dangerously-skip-permissions"},
			want: "",
		},
		{
			name: "empty_argv",
			argv: nil,
			want: "",
		},
		{
			name: "dangling_flag",
			argv: []string{"agy", "--conversation"},
			want: "",
		},
		{
			name: "dangling_before_other_flag",
			argv: []string{"agy", "--conversation", "--dangerously-skip-permissions"},
			want: "",
		},
		{
			name: "empty_equals_value",
			argv: []string{"agy", "--conversation="},
			want: "",
		},
		{
			name: "after_double_dash_space",
			argv: []string{"agy", "--", "--conversation", "2f2a046e-ca40-42c1-9b47-712a25312fbe"},
			want: "",
		},
		{
			name: "after_double_dash_equals",
			argv: []string{"agy", "--", "--conversation=2f2a046e-ca40-42c1-9b47-712a25312fbe"},
			want: "",
		},
		{
			name: "last_flag_wins",
			argv: []string{"agy", "--conversation", "conv-first", "--conversation=conv-second"},
			want: "conv-second",
		},
	} {
		t.Run("conversation/"+tc.name, func(t *testing.T) {
			if got := agyArgvConversationID(tc.argv); got != tc.want {
				t.Fatalf("agyArgvConversationID(%v) = %q, want %q", tc.argv, got, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		target string
		mode   fs.FileMode
		want   bool
	}{
		{name: "pts_char_device", target: "/dev/pts/134", mode: fs.ModeCharDevice | 0o620, want: true},
		{name: "tty_char_device", target: "/dev/tty", mode: fs.ModeCharDevice | 0o666, want: true},
		{name: "tty1_char_device", target: "/dev/tty1", mode: fs.ModeCharDevice | 0o620, want: true},
		{name: "dev_null_not_terminal", target: "/dev/null", mode: fs.ModeCharDevice | 0o666, want: false},
		{name: "pipe_not_terminal", target: "pipe:[12345]", mode: fs.ModeNamedPipe | 0o600, want: false},
		{name: "socket_not_terminal", target: "socket:[12345]", mode: fs.ModeSocket | 0o777, want: false},
		{name: "regular_file_not_terminal", target: "/dev/pts/134", mode: 0o644, want: false},
		{name: "deleted_pts_not_terminal", target: "/dev/pts/134 (deleted)", mode: fs.ModeCharDevice | 0o620, want: false},
	} {
		t.Run("fd0/"+tc.name, func(t *testing.T) {
			if got := isTerminalFD(tc.target, tc.mode); got != tc.want {
				t.Fatalf("isTerminalFD(%q, %v) = %v, want %v", tc.target, tc.mode, got, tc.want)
			}
		})
	}

	if runtime.GOOS == "linux" {
		cmd := exec.Command("sleep", "30")
		cmd.Stdin = nil // /dev/null
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		proc, err := IsInteractiveAgyProcess(cmd.Process.Pid)
		if err != nil || proc.Interactive || proc.ConversationID != "" {
			t.Fatalf("IsInteractiveAgyProcess(headless child) = (%+v, %v), want ({Interactive:false ConversationID:}, nil)", proc, err)
		}
	}
}

func TestHandleHookConversationReturnsClassification(t *testing.T) {
	registryDir := filepath.Join(t.TempDir(), "run", "agy")
	baseTime := time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)

	res, err := HandleHookConversation(context.Background(), HookConversationOptions{
		RegistryDir:    registryDir,
		PID:            5252,
		StartTimeTicks: 333444,
		ConversationID: "conv-1",
		Event:          HookEventPreInvocation,
		VerifyPort: func(int, string) (string, error) {
			t.Fatal("VerifyPort must not be called when registration is missing")
			return "", nil
		},
		VerifyMetadata: func(context.Context, string, string, string) (string, int, error) {
			t.Fatal("VerifyMetadata must not be called when registration is missing")
			return "", 0, nil
		},
	})
	if err != nil || res.Status != RegistrationMissing || res.Pinned {
		t.Fatalf("unregistered HandleHookConversation = (%+v, %v), want (missing, false, nil)", res, err)
	}

	_, err = RegisterFromEnv(context.Background(), RegisterOptions{
		RegistryDir: registryDir,
		Getenv: func(k string) string {
			return map[string]string{
				EnvLSAddress:      "127.0.0.1:43883",
				EnvCSRFToken:      "tok",
				EnvConversationID: "conv-1",
			}[k]
		},
		FindAncestor:   func() (int, uint64, error) { return 5252, 333444, nil },
		VerifyPort:     func(int, string) (string, error) { return "127.0.0.1:43883", nil },
		VerifyMetadata: func(context.Context, string, string, string) (string, int, error) { return InteractiveMode, 0, nil },
		Now:            func() time.Time { return baseTime },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Valid registration with empty conversationID classifies as valid without probing or pinning.
	res, err = HandleHookConversation(context.Background(), HookConversationOptions{
		RegistryDir:    registryDir,
		PID:            5252,
		StartTimeTicks: 333444,
		ConversationID: "",
		Event:          HookEventPreInvocation,
		VerifyPort: func(int, string) (string, error) {
			t.Fatal("VerifyPort must not be called when conversationID is empty")
			return "", nil
		},
	})
	if err != nil || res.Status != RegistrationValid || res.Pinned {
		t.Fatalf("empty convID HandleHookConversation = (%+v, %v), want (valid, false, nil)", res, err)
	}

	// Valid registration with non-empty conversationID pins and classifies as valid.
	res, err = HandleHookConversation(context.Background(), HookConversationOptions{
		RegistryDir:    registryDir,
		PID:            5252,
		StartTimeTicks: 333444,
		ConversationID: "conv-2",
		Event:          HookEventPreInvocation,
		VerifyPort:     func(int, string) (string, error) { return "127.0.0.1:43883", nil },
		VerifyMetadata: func(context.Context, string, string, string) (string, int, error) { return InteractiveMode, 0, nil },
		Now:            func() time.Time { return baseTime.Add(time.Minute) },
	})
	if err != nil || res.Status != RegistrationValid || !res.Pinned {
		t.Fatalf("valid HandleHookConversation = (%+v, %v), want (valid, true, nil)", res, err)
	}
}
