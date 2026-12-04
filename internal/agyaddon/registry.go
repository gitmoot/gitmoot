// Package agyaddon manages the Antigravity CLI (`agy`) inbox notification
// plugin and private runtime registry (<gitmoot home>/run/agy).
//
// Antigravity CLI lifecycle hooks (`SessionStart`, `PreInvocation`, `Stop`,
// `PreToolUse`, `PostToolUse`) inherit `ANTIGRAVITY_CONVERSATION_ID`, but only
// `run_command` subprocesses inherit `ANTIGRAVITY_LS_ADDRESS` and
// `ANTIGRAVITY_CSRF_TOKEN`. Gitmoot therefore combines:
//  1. Opportunistic registration (`RegisterFromEnv`) after a successful
//     `gitmoot message inbox|show|send|reply` inside an interactive top-level
//     `agy` `run_command` shell (or explicitly via `gitmoot plugin agy-register`),
//     writing `<registry>/<pid>.json` (mode 0600 inside a mode 0700 dir).
//  2. A native Antigravity plugin (`~/.gemini/config/plugins/gitmoot/`) whose
//     `SessionStart` and `PreInvocation` hooks keep `<registry>/<pid>.conv.json`
//     pinned to the active interactive top-level conversation across `/new`
//     and `/resume` switches.
package agyaddon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	// RegistrationVersion is the schema version written to <pid>.json and <pid>.conv.json.
	RegistrationVersion = 1

	// RegistrationSuffix and ConvPinSuffix identify the two record types in AgyRuntimeDir.
	RegistrationSuffix = ".json"
	ConvPinSuffix      = ".conv.json"

	// MaxFileBytes bounds registration and conversation-pin reads.
	MaxFileBytes = 64 << 10

	// Environment variables exported by Antigravity CLI to run_command subprocesses.
	EnvLSAddress      = "ANTIGRAVITY_LS_ADDRESS"
	EnvCSRFToken      = "ANTIGRAVITY_CSRF_TOKEN"
	EnvConversationID = "ANTIGRAVITY_CONVERSATION_ID"
	EnvHerdrPaneID    = "HERDR_PANE_ID"

	// InteractiveMode is the interactionMode reported for interactive TUI sessions.
	InteractiveMode = "INTERACTION_MODE_INTERACTIVE"

	// MetadataProbeTimeout is the default budget for DefaultVerifyMetadata's
	// `agy agentapi get-conversation-metadata` subprocess call.
	MetadataProbeTimeout = 15 * time.Second
	// registrationOverheadMargin covers `agy` CLI startup, procfs checks, and
	// lock/file I/O around the metadata probe.
	registrationOverheadMargin = 5 * time.Second
	// RegistrationTimeout is the CLI deadline for opportunistic registration,
	// explicit agy-register, and hook conversation pinning.
	RegistrationTimeout = MetadataProbeTimeout + registrationOverheadMargin
	// hookShutdownMargin gives Antigravity's hook runner headroom beyond
	// RegistrationTimeout so the hook exits cleanly instead of being killed.
	hookShutdownMargin = 10 * time.Second
)

// metadataProbeTimeout bounds DefaultVerifyMetadata's subprocess call.
// Injectable as a var for fast subprocess timeout unit tests.
var metadataProbeTimeout = MetadataProbeTimeout

func parseProcCmdline(raw []byte) []string {
	raw = bytes.TrimRight(raw, "\x00")
	if len(raw) == 0 {
		return nil
	}
	parts := bytes.Split(raw, []byte{0})
	argv := make([]string, len(parts))
	for i, part := range parts {
		argv[i] = string(part)
	}
	return argv
}

// agyArgvHasHeadlessFlag reports whether an agy process argv contains a
// non-interactive flag: print-mode (-p, --print, --prompt, or =value forms) or
// headless streaming (--input-format stream-json, --output-format stream-json,
// or their =value forms). Interactive flags (-i, --prompt-interactive) return false.
func agyArgvHasHeadlessFlag(argv []string) bool {
	if len(argv) <= 1 {
		return false
	}
	args := argv[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "-p" || strings.HasPrefix(arg, "-p=") ||
			arg == "--print" || strings.HasPrefix(arg, "--print=") ||
			arg == "--prompt" || strings.HasPrefix(arg, "--prompt=") ||
			arg == "--input-format=stream-json" ||
			arg == "--output-format=stream-json" {
			return true
		}
		if (arg == "--input-format" || arg == "--output-format") && i+1 < len(args) && args[i+1] == "stream-json" {
			return true
		}
	}
	return false
}

// InteractiveAgyProcess summarizes the local procfs classification of an
// ancestor `agy` process.
type InteractiveAgyProcess struct {
	Interactive    bool
	ConversationID string
}

// agyArgvConversationID extracts the `--conversation <id>` or
// `--conversation=<id>` value from an agy process argv. Parsing stops at `--`.
// Returns "" if `--conversation` is absent or has no valid value.
func agyArgvConversationID(argv []string) string {
	if len(argv) <= 1 {
		return ""
	}
	args := argv[1:]
	var convID string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "--conversation" {
			if i+1 < len(args) {
				next := strings.TrimSpace(args[i+1])
				if next == "" {
					convID = ""
					i++
				} else if !strings.HasPrefix(next, "-") {
					convID = next
					i++
				} else {
					convID = ""
				}
			} else {
				convID = ""
			}
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--conversation="); ok {
			val = strings.TrimSpace(val)
			if val != "" && !strings.HasPrefix(val, "-") {
				convID = val
			} else {
				convID = ""
			}
		}
	}
	return convID
}

// isTerminalFD reports whether a /proc/<pid>/fd/0 symlink target and stat mode
// represent a terminal character device (excluding non-tty char devices like /dev/null).
func isTerminalFD(target string, mode fs.FileMode) bool {
	if mode&fs.ModeCharDevice == 0 {
		return false
	}
	if strings.HasSuffix(target, " (deleted)") {
		return false
	}
	return strings.HasPrefix(target, "/dev/pts/") ||
		target == "/dev/tty" ||
		strings.HasPrefix(target, "/dev/tty") ||
		target == "/dev/console"
}

// Registration records one live interactive top-level `agy` process in AgyRuntimeDir.
type Registration struct {
	Version        int    `json:"version"`
	PID            int    `json:"pid"`
	StartTimeTicks uint64 `json:"startTimeTicks"`
	LSAddress      string `json:"lsAddress"`
	CSRFToken      string `json:"csrfToken"`
	ConversationID string `json:"conversationId"`
	HerdrPaneID    string `json:"herdrPaneId,omitempty"`
	UpdatedAt      string `json:"updatedAt"`
}

// ConversationPin records the most recent verified interactive top-level
// conversationId observed by an `agy` lifecycle hook for a registered `agy` process.
type ConversationPin struct {
	Version        int    `json:"version"`
	PID            int    `json:"pid"`
	StartTimeTicks uint64 `json:"startTimeTicks"`
	ConversationID string `json:"conversationId"`
	Event          string `json:"event,omitempty"`
	UpdatedAt      string `json:"updatedAt"`
}

// ValidateLoopbackAddress verifies that addr is host:port pointing strictly at
// localhost, 127.0.0.1, or ::1 with a valid non-zero port.
func ValidateLoopbackAddress(addr string) (string, uint16, error) {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return "", 0, fmt.Errorf("invalid lsAddress %q: %w", addr, err)
	}
	lowerHost := strings.ToLower(strings.TrimSpace(host))
	if lowerHost != "localhost" && lowerHost != "127.0.0.1" && lowerHost != "::1" {
		return "", 0, fmt.Errorf("lsAddress %q is not loopback", addr)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum <= 0 || portNum > 65535 {
		return "", 0, fmt.Errorf("invalid port in lsAddress %q", addr)
	}
	return lowerHost, uint16(portNum), nil
}

// RegistrationPath returns the canonical path for pid's registration file.
func RegistrationPath(dir string, pid int) string {
	return filepath.Join(filepath.Clean(dir), fmt.Sprintf("%d%s", pid, RegistrationSuffix))
}

// ConvPinPath returns the canonical path for pid's hook-tracked conversation pin.
func ConvPinPath(dir string, pid int) string {
	return filepath.Join(filepath.Clean(dir), fmt.Sprintf("%d%s", pid, ConvPinSuffix))
}

func registryLockPath(dir string) string {
	return filepath.Join(filepath.Clean(dir), ".registry.lock")
}

// EnsureRegistryDir creates dir with mode 0700 and verifies it is a private
// non-symlink directory owned by the current effective UID.
func EnsureRegistryDir(dir string) error {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("agy registry directory %q is not absolute", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("agy registry %s is a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("agy registry %s is not a directory", dir)
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
		info, err = os.Lstat(dir)
		if err != nil {
			return err
		}
	}
	return CheckPrivateEntry(info, fs.ModeDir)
}

// ReadRegistration reads and parses a registration JSON file without following symlinks.
func ReadRegistration(path string) (Registration, fs.FileInfo, error) {
	data, info, err := readBoundedFile(path)
	if err != nil {
		return Registration{}, nil, err
	}
	var reg Registration
	if err := json.Unmarshal(data, &reg); err != nil {
		return Registration{}, nil, err
	}
	return reg, info, nil
}

// ReadConvPin reads and parses a conversation-pin JSON file without following symlinks.
func ReadConvPin(path string) (ConversationPin, fs.FileInfo, error) {
	data, info, err := readBoundedFile(path)
	if err != nil {
		return ConversationPin{}, nil, err
	}
	var pin ConversationPin
	if err := json.Unmarshal(data, &pin); err != nil {
		return ConversationPin{}, nil, err
	}
	return pin, info, nil
}

func readBoundedFile(path string) ([]byte, fs.FileInfo, error) {
	file, info, err := openRegularNoFollow(path)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, MaxFileBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > MaxFileBytes {
		return nil, nil, errors.New("file is too large")
	}
	return data, info, nil
}

// PruneDeadRegistrations removes leftover <pid>.json and <pid>.conv.json files
// in dir whose owning process no longer exists or has a different kernel start
// time. Best-effort: symlinks and untrusted entries are skipped.
func PruneDeadRegistrations(dir string) {
	PruneDeadRegistrationsWith(dir, ProcessAlive, ProcessStartTime)
}

// PruneDeadRegistrationsWith is the testable form of PruneDeadRegistrations.
func PruneDeadRegistrationsWith(dir string, alive func(int) bool, startTime func(int) (uint64, error)) {
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err != nil || CheckPrivateEntry(info, fs.ModeDir) != nil {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		var (
			pidStr string
			isConv bool
		)
		switch {
		case strings.HasSuffix(name, ConvPinSuffix):
			pidStr = strings.TrimSuffix(name, ConvPinSuffix)
			isConv = true
		case strings.HasSuffix(name, RegistrationSuffix):
			pidStr = strings.TrimSuffix(name, RegistrationSuffix)
		default:
			continue
		}
		pid, err := strconv.Atoi(pidStr)
		if err != nil || pid <= 0 {
			continue
		}
		path := filepath.Join(dir, name)
		fi, err := os.Lstat(path)
		if err != nil || CheckPrivateEntry(fi, 0) != nil {
			continue
		}
		if !alive(pid) {
			_ = os.Remove(path)
			continue
		}
		liveStart, err := startTime(pid)
		if err != nil || liveStart == 0 {
			continue
		}
		var recordedStart uint64
		if isConv {
			if pin, _, err := ReadConvPin(path); err == nil {
				recordedStart = pin.StartTimeTicks
			}
		} else {
			if reg, _, err := ReadRegistration(path); err == nil {
				recordedStart = reg.StartTimeTicks
			}
		}
		if recordedStart != 0 && recordedStart != liveStart {
			_ = os.Remove(path)
		}
	}
}

// MetadataVerifier returns the interactionMode and nestingDepth of conversationID
// as reported by the local Antigravity language server.
type MetadataVerifier func(ctx context.Context, lsAddress, csrfToken, conversationID string) (interactionMode string, nestingDepth int, err error)

// PortOwnerVerifier verifies that pid owns lsAddress and returns the concrete
// numeric loopback address (`127.0.0.1:<port>` or `[::1]:<port>`) bound by pid.
type PortOwnerVerifier func(pid int, lsAddress string) (string, error)

// RegisterOptions configures RegisterFromEnv. Nil function fields use defaults.
type RegisterOptions struct {
	RegistryDir    string
	AgyBin         string
	Getenv         func(string) string
	FindAncestor   func() (pid int, startTime uint64, err error)
	VerifyPort     PortOwnerVerifier
	VerifyMetadata MetadataVerifier
	Now            func() time.Time
	PruneDead      bool
	// ExeReplaced reports whether the agy process's binary was replaced on
	// disk; nil uses ProcessExeReplaced.
	ExeReplaced func(pid int) bool
}

// RegisterFromEnv registers the current interactive top-level `agy` session
// from ANTIGRAVITY_* environment variables into RegistryDir. It returns
// (true, nil) when a registration was written or updated, and (false, nil)
// when no update was needed (e.g. already up to date, or not inside agy).
func RegisterFromEnv(ctx context.Context, opts RegisterOptions) (bool, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	lsAddress := strings.TrimSpace(getenv(EnvLSAddress))
	csrfToken := strings.TrimSpace(getenv(EnvCSRFToken))
	convID := strings.TrimSpace(getenv(EnvConversationID))
	if lsAddress == "" || csrfToken == "" || convID == "" {
		return false, nil
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	// Capture observation time before metadata verification so a slow command
	// completing after a newer pane switch cannot supersede the newer pin.
	observedAt := nowFn().UTC()

	if _, _, err := ValidateLoopbackAddress(lsAddress); err != nil {
		return false, err
	}
	findAncestor := opts.FindAncestor
	if findAncestor == nil {
		findAncestor = func() (int, uint64, error) {
			return FindAncestorAgyPID(os.Getppid())
		}
	}
	pid, startTime, err := findAncestor()
	if err != nil {
		return false, err
	}
	if startTime == 0 {
		return false, errors.New("agy process start time unavailable")
	}

	verifyPort := opts.VerifyPort
	if verifyPort == nil {
		verifyPort = VerifyPIDOwnsLoopbackPort
	}
	concreteAddr, err := verifyPort(pid, lsAddress)
	if err != nil {
		return false, err
	}
	if _, _, err := ValidateLoopbackAddress(concreteAddr); err != nil {
		return false, err
	}

	regPath := RegistrationPath(opts.RegistryDir, pid)
	paneID := strings.TrimSpace(getenv(EnvHerdrPaneID))
	if existing, info, err := ReadRegistration(regPath); err == nil && CheckPrivateEntry(info, 0) == nil {
		if existing.Version == RegistrationVersion &&
			existing.PID == pid &&
			existing.StartTimeTicks == startTime &&
			existing.LSAddress == concreteAddr &&
			existing.CSRFToken == csrfToken &&
			existing.ConversationID == convID &&
			existing.HerdrPaneID == paneID {
			return false, nil
		}
	}

	verifyMeta := opts.VerifyMetadata
	if verifyMeta == nil {
		agyBin := opts.AgyBin
		if agyBin == "" {
			agyBin = "agy"
		}
		verifyMeta = func(callCtx context.Context, addr, token, id string) (string, int, error) {
			return DefaultVerifyMetadata(callCtx, agyBin, addr, token, id)
		}
	}
	mode, depth, err := verifyMeta(ctx, concreteAddr, csrfToken, convID)
	if err != nil {
		exeReplaced := opts.ExeReplaced
		if exeReplaced == nil {
			exeReplaced = ProcessExeReplaced
		}
		if exeReplaced(pid) {
			return false, fmt.Errorf("agy session %d runs an agy binary that was replaced on disk (agy updated itself); restart the session to register: %w", pid, err)
		}
		return false, err
	}
	if mode != InteractiveMode {
		return false, fmt.Errorf("conversation %s is %q, not interactive", convID, mode)
	}
	if depth != 0 {
		return false, fmt.Errorf("conversation %s has nestingDepth %d (subagent)", convID, depth)
	}

	if err := EnsureRegistryDir(opts.RegistryDir); err != nil {
		return false, err
	}
	if opts.PruneDead {
		PruneDeadRegistrations(opts.RegistryDir)
	}
	wrote := false
	err = withLockFile(registryLockPath(opts.RegistryDir), func() error {
		effectiveConv := convID
		effectiveTime := observedAt

		// If a newer registration for this same live process already committed,
		// preserve its conversation and timestamp; refresh only endpoint/token/pane if changed.
		if existing, info, err := ReadRegistration(regPath); err == nil && CheckPrivateEntry(info, 0) == nil {
			if existing.Version == RegistrationVersion && existing.PID == pid && existing.StartTimeTicks == startTime {
				if existingTime, err := time.Parse(time.RFC3339Nano, existing.UpdatedAt); err == nil && !observedAt.After(existingTime) {
					if existing.LSAddress == concreteAddr && existing.CSRFToken == csrfToken && existing.HerdrPaneID == paneID {
						return nil
					}
					effectiveConv = existing.ConversationID
					effectiveTime = existingTime
				}
			}
		}

		// Never let an older command registration supersede a newer hook pin
		// that committed while this metadata probe was in flight.
		if existingPin, pinInfo, err := ReadConvPin(ConvPinPath(opts.RegistryDir, pid)); err == nil && CheckPrivateEntry(pinInfo, 0) == nil {
			if existingPin.Version == RegistrationVersion &&
				existingPin.PID == pid &&
				existingPin.StartTimeTicks == startTime &&
				strings.TrimSpace(existingPin.ConversationID) != "" {
				if pinTime, err := time.Parse(time.RFC3339Nano, existingPin.UpdatedAt); err == nil && !effectiveTime.After(pinTime) {
					effectiveConv = strings.TrimSpace(existingPin.ConversationID)
				}
			}
		}

		record := Registration{
			Version:        RegistrationVersion,
			PID:            pid,
			StartTimeTicks: startTime,
			LSAddress:      concreteAddr,
			CSRFToken:      csrfToken,
			ConversationID: effectiveConv,
			HerdrPaneID:    paneID,
			UpdatedAt:      effectiveTime.Format(time.RFC3339Nano),
		}
		data, err := json.Marshal(record)
		if err != nil {
			return err
		}
		data = append(data, '\n')
		if err := writeFileAtomic(regPath, data, 0o600); err != nil {
			return err
		}
		wrote = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return wrote, nil
}

// RegistrationStatus classifies the current registration state for a live
// (pid, startTimeTicks) pair in AgyRuntimeDir.
type RegistrationStatus int

const (
	// RegistrationMissing means no valid registration exists for (pid, startTimeTicks),
	// either because <pid>.json does not exist or because it is stale/incomplete.
	RegistrationMissing RegistrationStatus = iota
	// RegistrationValid means a trusted, structurally valid <pid>.json matches (pid, startTimeTicks).
	RegistrationValid
)

// lookupRegistration reads and classifies <dir>/<pid>.json for a live
// (pid, startTimeTicks) pair. It returns (reg, RegistrationValid, nil) when a
// trusted registration matches, (Registration{}, RegistrationMissing, nil) when
// no file exists or the file is stale/incomplete for this process, and a
// non-nil error on I/O, parse, symlink, or private-permission failures.
func lookupRegistration(dir string, pid int, startTimeTicks uint64) (Registration, RegistrationStatus, error) {
	if strings.TrimSpace(dir) == "" || pid <= 0 || startTimeTicks == 0 {
		return Registration{}, RegistrationMissing, errors.New("invalid registration lookup parameters")
	}
	reg, info, err := ReadRegistration(RegistrationPath(dir, pid))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Registration{}, RegistrationMissing, nil
		}
		return Registration{}, RegistrationMissing, err
	}
	if err := CheckPrivateEntry(info, 0); err != nil {
		return Registration{}, RegistrationMissing, err
	}
	if reg.Version != RegistrationVersion ||
		reg.PID != pid ||
		reg.StartTimeTicks != startTimeTicks ||
		strings.TrimSpace(reg.LSAddress) == "" ||
		strings.TrimSpace(reg.CSRFToken) == "" ||
		strings.TrimSpace(reg.ConversationID) == "" {
		return Registration{}, RegistrationMissing, nil
	}
	if _, _, err := ValidateLoopbackAddress(reg.LSAddress); err != nil {
		return Registration{}, RegistrationMissing, nil
	}
	return reg, RegistrationValid, nil
}

// HookConversationOptions configures HandleHookConversation.
type HookConversationOptions struct {
	RegistryDir    string
	PID            int
	StartTimeTicks uint64
	ConversationID string
	Event          string
	AgyBin         string
	VerifyPort     PortOwnerVerifier
	VerifyMetadata MetadataVerifier
	Now            func() time.Time
}

// HookConversationResult reports the registration classification and whether
// HandleHookConversation wrote a conversation pin.
type HookConversationResult struct {
	Status RegistrationStatus
	Pinned bool
}

// HandleHookConversation looks up the registration for (opts.PID,
// opts.StartTimeTicks) in opts.RegistryDir and returns its classification.
// When the registration is valid and opts.ConversationID is non-empty and
// verified as an interactive top-level conversation (nestingDepth == 0) on
// opts.PID's owned language server, it updates <registry>/<pid>.conv.json.
// The event timestamp is captured before metadata verification and serialized
// under a per-PID lock so an older hook finishing late never overwrites a newer
// conversation pin or registration.
func HandleHookConversation(ctx context.Context, opts HookConversationOptions) (HookConversationResult, error) {
	if strings.TrimSpace(opts.RegistryDir) == "" || opts.PID <= 0 || opts.StartTimeTicks == 0 {
		return HookConversationResult{Status: RegistrationMissing}, nil
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	observedAt := nowFn().UTC()

	reg, status, err := lookupRegistration(opts.RegistryDir, opts.PID, opts.StartTimeTicks)
	if err != nil {
		return HookConversationResult{Status: RegistrationMissing}, err
	}
	if status != RegistrationValid {
		return HookConversationResult{Status: status}, nil
	}

	conversationID := strings.TrimSpace(opts.ConversationID)
	if conversationID == "" {
		return HookConversationResult{Status: RegistrationValid}, nil
	}

	regPath := RegistrationPath(opts.RegistryDir, opts.PID)

	verifyPort := opts.VerifyPort
	if verifyPort == nil {
		verifyPort = VerifyPIDOwnsLoopbackPort
	}
	concreteAddr, err := verifyPort(opts.PID, reg.LSAddress)
	if err != nil {
		return HookConversationResult{Status: RegistrationValid}, err
	}

	verifyMeta := opts.VerifyMetadata
	if verifyMeta == nil {
		agyBin := opts.AgyBin
		if agyBin == "" {
			agyBin = "agy"
		}
		verifyMeta = func(callCtx context.Context, addr, token, id string) (string, int, error) {
			return DefaultVerifyMetadata(callCtx, agyBin, addr, token, id)
		}
	}
	mode, depth, err := verifyMeta(ctx, concreteAddr, reg.CSRFToken, conversationID)
	if err != nil {
		return HookConversationResult{Status: RegistrationValid}, err
	}
	if mode != InteractiveMode || depth != 0 {
		// Subagents (nestingDepth > 0) and non-interactive runs fire hooks under
		// the parent agy PID; never let them retarget the pane's active conversation.
		return HookConversationResult{Status: RegistrationValid}, nil
	}

	if err := EnsureRegistryDir(opts.RegistryDir); err != nil {
		return HookConversationResult{Status: RegistrationValid}, err
	}
	wrote := false
	err = withLockFile(registryLockPath(opts.RegistryDir), func() error {
		// Re-check registration and existing pin under lock to reject out-of-order
		// writes from a hook whose metadata probe finished after a newer event.
		latestReg, regInfo, err := ReadRegistration(regPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if err := CheckPrivateEntry(regInfo, 0); err != nil {
			return err
		}
		if latestReg.Version != RegistrationVersion || latestReg.PID != opts.PID || latestReg.StartTimeTicks != opts.StartTimeTicks {
			return nil
		}
		if regTime, err := time.Parse(time.RFC3339Nano, latestReg.UpdatedAt); err == nil && !observedAt.After(regTime) {
			return nil
		}
		pinPath := ConvPinPath(opts.RegistryDir, opts.PID)
		if existingPin, pinInfo, err := ReadConvPin(pinPath); err == nil && CheckPrivateEntry(pinInfo, 0) == nil {
			if existingPin.Version == RegistrationVersion &&
				existingPin.PID == opts.PID &&
				existingPin.StartTimeTicks == opts.StartTimeTicks {
				if existingTime, err := time.Parse(time.RFC3339Nano, existingPin.UpdatedAt); err == nil && !observedAt.After(existingTime) {
					return nil
				}
			}
		}
		pin := ConversationPin{
			Version:        RegistrationVersion,
			PID:            opts.PID,
			StartTimeTicks: opts.StartTimeTicks,
			ConversationID: conversationID,
			Event:          strings.TrimSpace(opts.Event),
			UpdatedAt:      observedAt.Format(time.RFC3339Nano),
		}
		data, err := json.Marshal(pin)
		if err != nil {
			return err
		}
		data = append(data, '\n')
		if err := writeFileAtomic(pinPath, data, 0o600); err != nil {
			return err
		}
		wrote = true
		return nil
	})
	if err != nil {
		return HookConversationResult{Status: RegistrationValid}, err
	}
	return HookConversationResult{Status: RegistrationValid, Pinned: wrote}, nil
}

// DefaultVerifyMetadata runs `<agyBin> agentapi get-conversation-metadata <id>`
// passing ANTIGRAVITY_LS_ADDRESS and ANTIGRAVITY_CSRF_TOKEN strictly via env.
func DefaultVerifyMetadata(ctx context.Context, agyBin, lsAddress, csrfToken, conversationID string) (string, int, error) {
	probeCtx, cancel := context.WithTimeout(ctx, metadataProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, agyBin, "agentapi", "get-conversation-metadata", conversationID)
	cmd.Env = filteredEnvWithAgy(os.Environ(), lsAddress, csrfToken)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if detail := probeStderrDetail(stderr.String(), csrfToken); detail != "" {
			return "", 0, fmt.Errorf("agentapi get-conversation-metadata: %w: %s", err, detail)
		}
		return "", 0, fmt.Errorf("agentapi get-conversation-metadata: %w", err)
	}
	var parsed struct {
		Error    string `json:"error"`
		Response struct {
			ConversationMetadata struct {
				Metadata struct {
					InteractionMode string `json:"interactionMode"`
					NestingDepth    int    `json:"nestingDepth"`
				} `json:"metadata"`
			} `json:"conversationMetadata"`
		} `json:"response"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		return "", 0, fmt.Errorf("parse conversation metadata: %w", err)
	}
	if parsed.Error != "" {
		return "", 0, fmt.Errorf("conversation metadata error: %s", parsed.Error)
	}
	meta := parsed.Response.ConversationMetadata.Metadata
	return meta.InteractionMode, meta.NestingDepth, nil
}

// maxProbeStderrDetail caps how much of the probe's stderr an error carries.
const maxProbeStderrDetail = 300

// probeStderrDetail is the probe's stderr as one line for an error message:
// control characters (terminal escapes included) dropped, whitespace
// collapsed, the CSRF token redacted, and at most maxProbeStderrDetail bytes
// including the truncation marker.
func probeStderrDetail(stderr, csrfToken string) string {
	if token := strings.TrimSpace(csrfToken); token != "" {
		stderr = strings.ReplaceAll(stderr, token, "[redacted]")
	}
	stderr = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(stderr, ""))
	detail := strings.Join(strings.Fields(stderr), " ")
	const marker = "…"
	if len(detail) > maxProbeStderrDetail {
		detail = strings.ToValidUTF8(detail[:maxProbeStderrDetail-len(marker)], "") + marker
	}
	return detail
}

func filteredEnvWithAgy(base []string, lsAddress, csrfToken string) []string {
	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		if strings.HasPrefix(entry, EnvLSAddress+"=") || strings.HasPrefix(entry, EnvCSRFToken+"=") {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, EnvLSAddress+"="+lsAddress, EnvCSRFToken+"="+csrfToken)
	return out
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	committed = true
	return nil
}
