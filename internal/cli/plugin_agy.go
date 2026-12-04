package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gitmoot/gitmoot/internal/agyaddon"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/shellquote"
)

const (
	pluginAgy = "agy"
	// agyRegistrationTimeout bounds opportunistic registration, explicit
	// agy-register, and hook conversation pinning. Derived in agyaddon from
	// MetadataProbeTimeout + margin so probe < CLI deadline < hook timeout.
	agyRegistrationTimeout = agyaddon.RegistrationTimeout
	// agyHookMaxInputBytes bounds hook stdin reads independently of
	// agyaddon.MaxFileBytes (64 KiB for registry files) so long prompts in
	// PreInvocation payloads are not rejected.
	agyHookMaxInputBytes = 8 << 20
)

// Injectable seams for unit tests.
var (
	agyHookInput      io.Reader = os.Stdin
	agyFindAncestor             = func() (int, uint64, error) { return agyaddon.FindAncestorAgyPID(os.Getppid()) }
	agyIsInteractive            = agyaddon.IsInteractiveAgyProcess
	agyVerifyPort               = agyaddon.VerifyPIDOwnsLoopbackPort
	agyExeReplaced              = agyaddon.ProcessExeReplaced
	agyVerifyMeta     agyaddon.MetadataVerifier
	agyPlatformCheck  = agyaddon.PlatformSupported
	agyAutoRegisterMu sync.Mutex
	agyAutoRegDone    bool
)

// maybeRegisterAgyForHome performs best-effort opportunistic registration once
// per CLI process after a command has validated its request and selected its
// home. Skipped in go test binaries so tests never touch the operator's home.
func maybeRegisterAgyForHome(home string) {
	if testing.Testing() {
		return
	}
	if strings.TrimSpace(os.Getenv(agyaddon.EnvLSAddress)) == "" ||
		strings.TrimSpace(os.Getenv(agyaddon.EnvCSRFToken)) == "" ||
		strings.TrimSpace(os.Getenv(agyaddon.EnvConversationID)) == "" {
		return
	}
	agyAutoRegisterMu.Lock()
	if agyAutoRegDone {
		agyAutoRegisterMu.Unlock()
		return
	}
	agyAutoRegDone = true
	agyAutoRegisterMu.Unlock()

	paths, err := pathsFromFlag(home)
	if err != nil {
		return
	}
	registryDir, err := absAgyRegistryDir(paths)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), agyRegistrationTimeout)
	defer cancel()
	_, _ = agyaddon.RegisterFromEnv(ctx, agyaddon.RegisterOptions{
		RegistryDir: registryDir,
		PruneDead:   true,
	})
}

func absAgyRegistryDir(paths config.Paths) (string, error) {
	return filepath.Abs(paths.AgyRuntimeDir())
}

type agyPluginLocation struct {
	paths       config.Paths
	pluginDir   string
	registryDir string
	gitmootBin  string
}

func parseAgyPluginArgs(args []string, fs *flag.FlagSet, commandName string, stderr io.Writer) (agyPluginLocation, bool, bool) {
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	if err := fs.Parse(args); err != nil {
		return agyPluginLocation{}, false, errors.Is(err, flag.ErrHelp)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "%s does not accept extra positional arguments\n", commandName)
		return agyPluginLocation{}, false, false
	}
	paths, err := pathsFromFlag(*home)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", commandName, err)
		return agyPluginLocation{}, false, false
	}
	absHome, err := filepath.Abs(paths.Home)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", commandName, err)
		return agyPluginLocation{}, false, false
	}
	paths.Home = absHome
	registryDir, err := absAgyRegistryDir(paths)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", commandName, err)
		return agyPluginLocation{}, false, false
	}
	pluginDir, err := agyaddon.PluginDir(filepath.Dir(paths.Home), os.Getenv)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", commandName, err)
		return agyPluginLocation{}, false, false
	}
	return agyPluginLocation{
		paths:       paths,
		pluginDir:   pluginDir,
		registryDir: registryDir,
		gitmootBin:  resolveGitmootBinary(),
	}, true, false
}

func runPluginInstallAgy(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("plugin install agy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	loc, ok, help := parseAgyPluginArgs(args, fs, "plugin install agy", stderr)
	if help {
		return 0
	}
	if !ok {
		return 2
	}
	path, changed, err := agyaddon.Install(loc.pluginDir, loc.registryDir, loc.gitmootBin)
	if err != nil {
		fmt.Fprintf(stderr, "plugin install agy: %v\n", err)
		return 1
	}
	writeLine(stdout, "plugin: %s", path)
	writeLine(stdout, "registry: %s", loc.registryDir)
	writeLine(stdout, "version: %s", agyaddon.Version)
	if !changed {
		writeLine(stdout, "agy plugin already up to date")
		return 0
	}
	writeLine(stdout, "installed agy plugin")
	writeLine(stdout, "Running agy seats register automatically after a successful `gitmoot message inbox|show|send|reply` (or run `gitmoot plugin agy-register`).")
	return 0
}

func runPluginPathAgy(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("plugin path agy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	loc, ok, help := parseAgyPluginArgs(args, fs, "plugin path agy", stderr)
	if help {
		return 0
	}
	if !ok {
		return 2
	}
	writeLine(stdout, "%s", loc.pluginDir)
	return 0
}

func runPluginDoctorAgy(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("plugin doctor agy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOutput := fs.Bool("json", false, "print doctor output as JSON")
	loc, ok, help := parseAgyPluginArgs(args, fs, "plugin doctor agy", stderr)
	if help {
		return 0
	}
	if !ok {
		return 2
	}

	runtime := pluginDoctorRuntime{Runtime: pluginAgy, Path: loc.pluginDir}
	runtime.Checks = append(runtime.Checks, checkHome(loc.paths.Home), checkAgyPlatform(), checkAgyPlugin(loc), checkAgyRegistryDir(loc.registryDir))
	agyPath, err := pluginLookPath(pluginAgy)
	if err != nil {
		runtime.Checks = append(runtime.Checks, failCheck("runtime-cli", "agy was not found on PATH", true))
	} else {
		runtime.Checks = append(runtime.Checks, okCheck("runtime-cli", agyPath, true))
	}
	runtime.Healthy = runtimeChecksHealthy(runtime.Checks)

	output := pluginDoctorOutput{Home: loc.paths.Home, Runtimes: []pluginDoctorRuntime{runtime}}
	if *jsonOutput {
		if err := writeJSON(stdout, output); err != nil {
			fmt.Fprintf(stderr, "write plugin doctor json: %v\n", err)
			return 1
		}
	} else {
		printPluginDoctor(stdout, output)
	}
	if !runtime.Healthy {
		fmt.Fprintln(stderr, "plugin doctor: agy runtime is unhealthy")
		return 1
	}
	return 0
}

func checkAgyPlatform() pluginCheck {
	if err := agyPlatformCheck(); err != nil {
		return failCheck("platform", err.Error(), true)
	}
	return okCheck("platform", "linux procfs process/socket inspection available", true)
}

func checkAgyPlugin(loc agyPluginLocation) pluginCheck {
	inspection, err := agyaddon.Inspect(loc.pluginDir, loc.registryDir, loc.gitmootBin)
	if err != nil {
		return failCheck("addon", err.Error(), true)
	}
	switch inspection.Status {
	case agyaddon.StatusInstalled:
		return okCheck("addon", fmt.Sprintf("installed, version %s", inspection.Version), true)
	case agyaddon.StatusMissing:
		return failCheck("addon", "missing; run gitmoot plugin install agy", true)
	default:
		installed := inspection.Version
		if installed == "" {
			installed = "unknown"
		}
		detail := fmt.Sprintf("outdated: installed version %s, this gitmoot installs %s", installed, inspection.ExpectedVersion)
		if inspection.RegistryDir != "" && inspection.RegistryDir != inspection.ExpectedRegistryDir {
			detail += fmt.Sprintf("; installed for registry %q, expected %q", inspection.RegistryDir, inspection.ExpectedRegistryDir)
		}
		return failCheck("addon", detail+"; run gitmoot plugin install agy", true)
	}
}

func checkAgyRegistryDir(dir string) pluginCheck {
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return okCheck("registry-dir", dir+" (created by the first agy session)", false)
	case err != nil:
		return warnCheck("registry-dir", err.Error(), false)
	case !info.IsDir():
		return failCheck("registry-dir", dir+" is not a directory", true)
	case info.Mode().Perm() != 0o700:
		return warnCheck("registry-dir", fmt.Sprintf("%s has mode %v; registration resets it to 0700", dir, info.Mode().Perm()), false)
	}
	return okCheck("registry-dir", dir, false)
}

func runPluginAgyRegister(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("plugin agy-register", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	registryDirFlag := fs.String("registry-dir", "", "explicit agy runtime registry directory")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "plugin agy-register does not accept positional arguments")
		return 2
	}
	var (
		registryDir string
		err         error
	)
	if explicit := strings.TrimSpace(*registryDirFlag); explicit != "" {
		registryDir, err = filepath.Abs(explicit)
	} else {
		var paths config.Paths
		paths, err = pathsFromFlag(*home)
		if err == nil {
			registryDir, err = absAgyRegistryDir(paths)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "plugin agy-register: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), agyRegistrationTimeout)
	defer cancel()
	wrote, err := agyaddon.RegisterFromEnv(ctx, agyaddon.RegisterOptions{
		RegistryDir:    registryDir,
		FindAncestor:   agyFindAncestor,
		VerifyPort:     agyVerifyPort,
		VerifyMetadata: agyVerifyMeta,
		PruneDead:      true,
	})
	if err != nil {
		fmt.Fprintf(stderr, "plugin agy-register: %v\n", err)
		return 1
	}
	if wrote {
		writeLine(stdout, "registered agy session in %s", registryDir)
	} else if strings.TrimSpace(os.Getenv(agyaddon.EnvLSAddress)) == "" {
		writeLine(stdout, "not inside an agy run_command session; nothing registered")
	} else {
		writeLine(stdout, "agy session registration already up to date")
	}
	return 0
}

type agyHookSystemMessage struct {
	SystemMessage string `json:"systemMessage"`
}

type agyHookInjectStep struct {
	SystemMessage *agyHookSystemMessage `json:"systemMessage,omitempty"`
}

type agyHookOutput struct {
	InjectSteps []agyHookInjectStep `json:"injectSteps,omitempty"`
}

func formatAgyRegisterCommand(gitmootBin, registryDir string) string {
	bin := strings.TrimSpace(gitmootBin)
	if bin == "" {
		bin = "gitmoot"
	}
	return fmt.Sprintf("%s plugin agy-register --registry-dir %s",
		shellquote.Posix(bin), shellquote.Posix(filepath.Clean(registryDir)))
}

func formatAgyBootstrapNudge(gitmootBin, registryDir string) string {
	cmd := formatAgyRegisterCommand(gitmootBin, registryDir)
	return fmt.Sprintf(
		"This Antigravity session is not yet registered with Gitmoot for inbox notifications. Run `%s` once in a shell command so Gitmoot can deliver inbox notifications to this session.",
		cmd,
	)
}

// agyReplacedBinaryNudge is the nudge for a session whose agy binary was
// replaced on disk (agy updated itself): registration cannot succeed until the
// session restarts, so the nudge asks for that instead of the register command.
const agyReplacedBinaryNudge = "This Antigravity session is not registered with Gitmoot for inbox notifications, and it cannot register: agy was updated on disk after this session started, so this session runs a replaced agy binary. Ask the operator to restart this session (resume it with the same `--conversation` id); it registers on its first turn after the restart."

// isTopLevelAgyHookPayload is an extra guard for subagent hook payloads based
// on optional parentConversationId and rootConversationId fields. Because hook
// payloads are not guaranteed to populate those fields, the positive root check
// compares the hook's effective conversation ID against the ancestor agy
// process's `--conversation` argv value returned by agyIsInteractive.
func isTopLevelAgyHookPayload(convID, parentConvID, rootConvID string) bool {
	if strings.TrimSpace(parentConvID) != "" {
		return false
	}
	rootConvID = strings.TrimSpace(rootConvID)
	if rootConvID != "" && rootConvID != strings.TrimSpace(convID) {
		return false
	}
	return true
}

// runPluginAgyHook handles Antigravity SessionStart and PreInvocation hook
// calls. When the owning agy process is already registered, it updates
// <registry>/<pid>.conv.json for verified interactive top-level conversations
// (nestingDepth == 0) and prints `{}`. When the owning agy process has no
// valid registration in <registry>, it injects a single systemMessage on the
// first PreInvocation of a turn (invocationNum == 0) for an interactive
// ancestor whose `--conversation` argv matches the hook's conversation ID,
// nudging the agent to run the hook's own gitmoot binary with
// `plugin agy-register --registry-dir`.
// On any error it fails safe by printing `{}` and exiting 0.
func runPluginAgyHook(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("plugin agy-hook", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	registryDir := fs.String("registry-dir", "", "explicit agy runtime registry directory")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	dir := strings.TrimSpace(*registryDir)
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	} else if paths, err := pathsFromFlag(*home); err == nil {
		if abs, err := absAgyRegistryDir(paths); err == nil {
			dir = abs
		}
	}

	var payload struct {
		ConversationID       string `json:"conversationId"`
		ParentConversationID string `json:"parentConversationId"`
		RootConversationID   string `json:"rootConversationId"`
		HookEventName        string `json:"hookEventName"`
		InvocationNum        *int   `json:"invocationNum"`
	}
	if agyHookInput != nil {
		raw, err := io.ReadAll(io.LimitReader(agyHookInput, agyHookMaxInputBytes+1))
		if err != nil || len(raw) > agyHookMaxInputBytes {
			_, _ = io.WriteString(stdout, "{}\n")
			return 0
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &payload); err != nil {
				_, _ = io.WriteString(stdout, "{}\n")
				return 0
			}
		}
	}
	convID := strings.TrimSpace(payload.ConversationID)
	if convID == "" {
		convID = strings.TrimSpace(os.Getenv(agyaddon.EnvConversationID))
	}

	nudge := false
	nudgeText := ""
	if dir != "" {
		if pid, startTime, err := agyFindAncestor(); err == nil && pid > 0 && startTime != 0 {
			ctx, cancel := context.WithTimeout(context.Background(), agyRegistrationTimeout)
			res, hookErr := agyaddon.HandleHookConversation(ctx, agyaddon.HookConversationOptions{
				RegistryDir:    dir,
				PID:            pid,
				StartTimeTicks: startTime,
				ConversationID: convID,
				Event:          payload.HookEventName,
				VerifyPort:     agyVerifyPort,
				VerifyMetadata: agyVerifyMeta,
			})
			cancel()
			if hookErr == nil && res.Status == agyaddon.RegistrationMissing &&
				strings.TrimSpace(payload.HookEventName) == agyaddon.HookEventPreInvocation &&
				payload.InvocationNum != nil && *payload.InvocationNum == 0 &&
				convID != "" &&
				isTopLevelAgyHookPayload(convID, payload.ParentConversationID, payload.RootConversationID) {
				if proc, err := agyIsInteractive(pid); err == nil && proc.Interactive {
					// Positive root signal: only inject when the ancestor
					// interactive agy was launched with `--conversation <id>`
					// matching the hook's effective conversation ID. Child
					// conversations of an unregistered parent and ad-hoc
					// interactive agy sessions started without `--conversation`
					// get no nudge; ad-hoc sessions still register automatically
					// when they run `gitmoot message`.
					if argvConvID := strings.TrimSpace(proc.ConversationID); argvConvID != "" && argvConvID == convID {
						nudge = true
						nudgeText = formatAgyBootstrapNudge(resolveGitmootBinary(), dir)
						if agyExeReplaced(pid) {
							nudgeText = agyReplacedBinaryNudge
						}
					}
				}
			}
		}
	}

	if nudge {
		out := agyHookOutput{
			InjectSteps: []agyHookInjectStep{
				{
					SystemMessage: &agyHookSystemMessage{
						SystemMessage: nudgeText,
					},
				},
			},
		}
		if encoded, err := json.Marshal(out); err == nil {
			_, _ = stdout.Write(append(encoded, '\n'))
			return 0
		}
	}
	_, _ = io.WriteString(stdout, "{}\n")
	return 0
}
