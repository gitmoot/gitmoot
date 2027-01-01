package cockpit

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// NotificationCapabilityUnavailable is the pending reason for a recipient
	// whose runtime cannot be notified directly: an unsupported runtime kind, an
	// OMP session without the Gitmoot inbox add-on, or a registration that fails
	// the ownership checks.
	NotificationCapabilityUnavailable = "runtime notification capability unavailable"
	// NotificationAwaitingNextTurn is the pending reason for Claude Code and
	// Codex recipients. They have no safe external wake; their own turn hooks
	// collect the mail.
	NotificationAwaitingNextTurn = "waiting for recipient's next turn"
	// NotificationRemotePending is the pending reason for a role bound to an
	// agent on another machine (agent:<machine>/<name>). Its runtime's inbox
	// add-on is not reachable from here, and nothing is typed into a remote
	// pane, so the message waits for that machine's gitmoot client.
	NotificationRemotePending = "recipient is on another machine; delivery waits for that machine's gitmoot client"
	// NotificationRecipientWaking is the pending reason for a recipient whose
	// Herdr pane was hibernated. Its runtime is relaunched with `herdr pane
	// wake`, and the next attempt finds the endpoint it registers on start.
	NotificationRecipientWaking = "recipient pane was hibernated; woke it, delivery retries"
	// NotificationRecipientWakeFailed is the pending reason prefix when `herdr
	// pane wake` returned an error instead of starting or confirming a wake.
	NotificationRecipientWakeFailed = "recipient pane was hibernated; wake failed, delivery retries"

	ompRegistrationVersion = 1
	ompProtocolVersion     = 1
	ompConnectTimeout      = 2 * time.Second
	// ompReplyTimeout bounds the add-on's synchronous admission reply. Admission
	// never waits for a turn, so a slow reply means the receipt is lost.
	ompReplyTimeout       = 5 * time.Second
	ompReplyLimit         = 64 << 10
	ompRegistrationLimit  = 64 << 10
	ompRegistrationSuffix = ".json"
)

// NotificationCapability reports why a Herdr agent kind cannot receive a direct
// notification. The empty string means the kind supports direct runtime
// notification (OMP via its inbox add-on, or Antigravity CLI `agy` via its
// registered local language server).
func NotificationCapability(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "omp", "agy":
		return ""
	case "claude", "codex":
		return NotificationAwaitingNextTurn
	default:
		return NotificationCapabilityUnavailable
	}
}

// ompTarget pins one OMP session. The add-on refuses a deliver request whose
// target is not its current runtime, session and generation.
type ompTarget struct {
	RuntimeID  string `json:"runtimeId"`
	SessionID  string `json:"sessionId"`
	Generation uint64 `json:"generation"`
}

// ompRegistration is the file the add-on writes under the OMP runtime dir.
type ompRegistration struct {
	Version     int     `json:"version"`
	RuntimeID   string  `json:"runtimeId"`
	SessionID   string  `json:"sessionId"`
	Generation  *uint64 `json:"generation"`
	PID         int     `json:"pid"`
	Endpoint    string  `json:"endpoint"`
	HerdrPane   string  `json:"herdrPaneId"`
	HerdrSocket string  `json:"herdrSocket"`
}

func (r ompRegistration) target() ompTarget {
	return ompTarget{RuntimeID: r.RuntimeID, SessionID: r.SessionID, Generation: *r.Generation}
}

type ompDeliverRequest struct {
	V                  int       `json:"v"`
	ID                 string    `json:"id"`
	Method             string    `json:"method"`
	Target             ompTarget `json:"target"`
	Content            string    `json:"content"`
	MessageIDs         []string  `json:"messageIds,omitempty"`
	PendingDirectiveID int64     `json:"pendingDirectiveId,string,omitempty"`
	MailboxReadyAtMS   int64     `json:"mailboxReadyAtMs,omitempty"`
	LocalMail          bool      `json:"localMail,omitempty"`
}

type ompDeliverReply struct {
	V      int    `json:"v"`
	ID     string `json:"id"`
	Status string `json:"status"`
	Mode   string `json:"mode"`
	Reason string `json:"reason"`
	// Detail names the add-on gate branch that deferred, e.g. "no_tui_handle".
	// Older add-ons omit it.
	Detail string `json:"detail"`
}

// ompDeferralReason renders a deferral as "reason (detail)". The detail comes
// from another process and lands in last_error, so only a short identifier is
// kept; anything else is dropped rather than echoed.
func ompDeferralReason(reply ompDeliverReply) string {
	if reply.Detail == "" || len(reply.Detail) > 32 {
		return reply.Reason
	}
	for _, r := range reply.Detail {
		if (r < 'a' || r > 'z') && r != '_' {
			return reply.Reason
		}
	}
	return reply.Reason + " (" + reply.Detail + ")"
}

// OMPHeldForOperator reports whether a deferral reason (as ompDeferralReason
// renders it) says that the message waits for the operator or a running turn,
// and not that the session cannot take mail.
func OMPHeldForOperator(reason string) bool {
	word, _, _ := strings.Cut(reason, " ")
	switch word {
	case "operator_active", "draft", "busy":
		return true
	}
	return false
}

func capabilityUnavailable(detail string) *NotificationDeferred {
	if detail == "" {
		return &NotificationDeferred{Reason: NotificationCapabilityUnavailable}
	}
	return &NotificationDeferred{Reason: NotificationCapabilityUnavailable + ": " + detail}
}

// privateEntry refuses a symlink, an entry owned by another user, or one that
// group or others can access. The registry directory is the trust boundary:
// only its owner can create or swap the files the daemon reads and dials.
func privateEntry(info fs.FileInfo, want fs.FileMode) error {
	if info.Mode()&fs.ModeSymlink != 0 {
		return errors.New("is a symlink")
	}
	if info.Mode().Type() != want {
		return fmt.Errorf("has file type %v", info.Mode().Type())
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("owner is unavailable")
	}
	if uid := uint32(os.Geteuid()); stat.Uid != uid {
		return fmt.Errorf("is owned by uid %d, not %d", stat.Uid, uid)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("has mode %04o; group and other access must be off", perm)
	}
	return nil
}

// OMPInboxPanes provides a registration hint only. Sync may be called by
// Herdr itself, so never call back into it or dial an agent here. Delivery
// still checks the foreground PID, mailbox identity and pinned session.
func OMPInboxPanes(dir string) func(socket, pane string) bool {
	type binding struct{ socket, pane string }
	active := make(map[binding]bool)
	entries, _ := ompRegistryEntries(dir)
	for _, entry := range entries {
		r, info, err := readOMPRegistration(filepath.Join(dir, entry.Name()))
		if err != nil || r.HerdrPane == "" || r.PID <= 0 || privateEntry(info, 0) != nil ||
			validateOMPRegistration(dir, r) != nil || errors.Is(syscall.Kill(r.PID, 0), syscall.ESRCH) {
			continue
		}
		active[binding{r.HerdrSocket, r.HerdrPane}] = true
	}
	return func(socket, pane string) bool {
		// Older add-ons recorded only the pane.
		return active[binding{socket, pane}] || active[binding{"", pane}]
	}
}

func ompRegistryEntries(dir string) ([]os.DirEntry, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, capabilityUnavailable("no OMP inbox add-on registry: " + err.Error())
	}
	if err := privateEntry(info, fs.ModeDir); err != nil {
		return nil, capabilityUnavailable(fmt.Sprintf("registry %s %v", dir, err))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, capabilityUnavailable("read registry: " + err.Error())
	}
	files := entries[:0]
	for _, entry := range entries {
		if name := entry.Name(); strings.HasSuffix(name, ompRegistrationSuffix) && !strings.HasPrefix(name, ".") {
			files = append(files, entry)
		}
	}
	return files, nil
}

// findOMPRegistration returns the one registration whose pid is a foreground
// process of the recipient's pane. Every failure is a pre-write deferral.
func findOMPRegistration(ctx context.Context, dir string, pids []int) (ompRegistration, error) {
	dir = filepath.Clean(dir)
	entries, err := ompRegistryEntries(dir)
	if err != nil {
		return ompRegistration{}, err
	}
	foreground := make(map[int]bool, len(pids))
	for _, pid := range pids {
		foreground[pid] = true
	}
	var matches []ompRegistration
	var refusals []string
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		registration, info, err := readOMPRegistration(path)
		if err != nil || !foreground[registration.PID] {
			// Unreadable or foreign registrations belong to other runtimes.
			continue
		}
		refusal := privateEntry(info, 0)
		if refusal == nil {
			refusal = validateOMPRegistration(dir, registration)
		}
		if refusal != nil {
			if errors.Is(refusal, errOMPEndpointGone) {
				// A leftover of a runtime that exited without cleanup.
				continue
			}
			refusals = append(refusals, fmt.Sprintf("%s %v", path, refusal))
			continue
		}
		matches = append(matches, registration)
	}
	if len(matches) > 1 && len(refusals) == 0 {
		matches = listeningOMPRegistrations(ctx, matches)
	}
	switch {
	case len(matches) == 1 && len(refusals) == 0:
		return matches[0], nil
	case len(refusals) > 0:
		return ompRegistration{}, capabilityUnavailable("refused " + strings.Join(refusals, "; "))
	case len(matches) > 1:
		return ompRegistration{}, capabilityUnavailable(fmt.Sprintf("%d registrations claim the recipient's process", len(matches)))
	default:
		return ompRegistration{}, capabilityUnavailable("")
	}
}

// errOMPEndpointGone marks a registration whose socket no longer exists.
var errOMPEndpointGone = errors.New("endpoint is gone")

// listeningOMPRegistrations drops registrations nobody listens on (#2550). The
// add-on writes its registration only after its socket listens and removes it
// before closing the socket, so a refused connection is a leftover of a runtime
// that died without cleanup, for example before a reboot that reused its pid.
// The probe connects and closes without writing, which the add-on ignores. Any
// other outcome keeps the registration, so a real ambiguity still defers.
func listeningOMPRegistrations(ctx context.Context, registrations []ompRegistration) []ompRegistration {
	live := make([]ompRegistration, 0, len(registrations))
	dialer := net.Dialer{Timeout: ompConnectTimeout}
	for _, registration := range registrations {
		conn, err := dialer.DialContext(ctx, "unix", registration.Endpoint)
		if err == nil {
			_ = conn.Close()
		} else if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, fs.ErrNotExist) {
			continue
		}
		live = append(live, registration)
	}
	return live
}

// readOMPRegistration never follows a symlink. An insecure file is still parsed
// so its refusal is reported only when it claims the recipient's process.
func readOMPRegistration(path string) (ompRegistration, fs.FileInfo, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ompRegistration{}, nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return ompRegistration{}, nil, err
	}
	if !info.Mode().IsRegular() {
		return ompRegistration{}, nil, errors.New("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, ompRegistrationLimit+1))
	if err != nil {
		return ompRegistration{}, nil, err
	}
	if len(data) > ompRegistrationLimit {
		return ompRegistration{}, nil, errors.New("registration is too large")
	}
	var registration ompRegistration
	if err := json.Unmarshal(data, &registration); err != nil {
		return ompRegistration{}, nil, err
	}
	return registration, info, nil
}

func validateOMPRegistration(dir string, registration ompRegistration) error {
	if registration.Version != ompRegistrationVersion {
		return fmt.Errorf("has unsupported version %d", registration.Version)
	}
	if registration.RuntimeID == "" || registration.SessionID == "" || registration.Generation == nil {
		return errors.New("does not pin a runtime, session and generation")
	}
	endpoint := filepath.Clean(registration.Endpoint)
	if !filepath.IsAbs(endpoint) || filepath.Dir(endpoint) != dir {
		return fmt.Errorf("endpoint %q is outside the registry", registration.Endpoint)
	}
	info, err := os.Lstat(endpoint)
	if errors.Is(err, fs.ErrNotExist) {
		return errOMPEndpointGone
	}
	if err != nil {
		return fmt.Errorf("endpoint %v", err)
	}
	if err := privateEntry(info, fs.ModeSocket); err != nil {
		return fmt.Errorf("endpoint %s %v", endpoint, err)
	}
	return nil
}

func ompRequestID() (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// deliverOMPNotification sends one pinned deliver request.
func deliverOMPNotification(ctx context.Context, registration ompRegistration, notice Notification) (delivered bool, uncertain bool, err error) {
	method := "deliver"
	if notice.IdleOnly {
		// Old sessions ignore unknown fields on deliver, but defer unknown
		// methods. Never let a reminder join a turn during a rolling upgrade.
		method = "deliver_idle"
	}
	return sendOMPRequest(ctx, registration, ompDeliverRequest{
		Method: method, Content: notice.Prompt,
		MessageIDs: notice.MessageIDs, PendingDirectiveID: notice.PendingDirectiveID,
	}, nil)
}

// sendOMPRequest pins request to registration and sends it once. Nothing
// written means the obligation is deferred; once any byte is written, only a
// valid receipt settles it and everything else is unknown. beforeWrite, when
// set, runs on the open connection and stops the write by returning an error.
func sendOMPRequest(ctx context.Context, registration ompRegistration, request ompDeliverRequest, beforeWrite func(net.Conn) error) (delivered bool, uncertain bool, err error) {
	id, err := ompRequestID()
	if err != nil {
		return false, false, &NotificationDeferred{Reason: "notification request id: " + err.Error()}
	}
	request.V, request.ID, request.Target = ompProtocolVersion, id, registration.target()
	line, err := json.Marshal(request)
	if err != nil {
		return false, false, &NotificationDeferred{Reason: "encode notification: " + err.Error()}
	}
	line = append(line, '\n')
	dialer := net.Dialer{Timeout: ompConnectTimeout}
	conn, err := dialer.DialContext(ctx, "unix", registration.Endpoint)
	if err != nil {
		return false, false, &NotificationDeferred{Reason: "runtime notification endpoint unreachable: " + err.Error()}
	}
	defer conn.Close()
	if beforeWrite != nil {
		if err := beforeWrite(conn); err != nil {
			return false, false, err
		}
	}
	deadline := time.Now().Add(ompReplyTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return false, false, &NotificationDeferred{Reason: "runtime notification endpoint: " + err.Error()}
	}
	written, err := conn.Write(line)
	if err != nil {
		if written == 0 {
			return false, false, &NotificationDeferred{Reason: "runtime notification endpoint refused the request: " + err.Error()}
		}
		return false, true, fmt.Errorf("notification request %s partially written: %w", id, err)
	}
	line, err = bufio.NewReader(io.LimitReader(conn, ompReplyLimit)).ReadBytes('\n')
	if err != nil && !(errors.Is(err, io.EOF) && len(bytes.TrimSpace(line)) > 0) {
		return false, true, fmt.Errorf("notification receipt %s missing: %w", id, err)
	}
	var reply ompDeliverReply
	if err := json.Unmarshal(line, &reply); err != nil {
		return false, true, fmt.Errorf("notification receipt %s unreadable: %w", id, err)
	}
	if reply.V != ompProtocolVersion || reply.ID != id {
		return false, true, fmt.Errorf("notification receipt v=%d id=%q does not answer request %s", reply.V, reply.ID, id)
	}
	switch {
	case reply.Status == "accepted" && (reply.Mode == "idle" || reply.Mode == "working" && request.Method == "deliver"):
		return true, false, nil
	case reply.Status == "deferred" && reply.Reason != "":
		return false, false, &NotificationDeferred{Reason: ompDeferralReason(reply)}
	default:
		return false, true, fmt.Errorf("notification receipt %s status=%q mode=%q reason=%q is not a decision", id, reply.Status, reply.Mode, reply.Reason)
	}
}

// wakeHibernatedPane relaunches a hibernated recipient and always defers: no
// runtime is registered until the relaunched agent starts, and nothing is typed
// into the pane. Herdr waits up to 30 s for the agent to start, so the call is
// cut at herdrCallTimeout; the relaunch it requested goes on regardless, and
// the error code (pane_waking, pane_wake_failed, ...) is kept in the reason.
func (c herdrClient) wakeHibernatedPane(ctx context.Context, paneID string) *NotificationDeferred {
	wakeCtx, cancel := context.WithTimeout(ctx, herdrCallTimeout)
	defer cancel()
	if _, err := c.run(wakeCtx, "pane", "wake", paneID); err != nil {
		detail := herdrErrorCode(err)
		if detail == "pane_waking" {
			return &NotificationDeferred{Reason: NotificationRecipientWaking + " (" + detail + ")"}
		}
		if detail == "" && wakeCtx.Err() != nil {
			return &NotificationDeferred{Reason: NotificationRecipientWaking + " (wake still running)"}
		}
		if detail != "" {
			return &NotificationDeferred{Reason: NotificationRecipientWakeFailed + " (" + detail + ")"}
		}
		return &NotificationDeferred{Reason: NotificationRecipientWakeFailed}
	}
	return &NotificationDeferred{Reason: NotificationRecipientWaking}
}

// processInfoResult mirrors `herdr pane process-info --pane ID`.
type processInfoResult struct {
	Result struct {
		ProcessInfo struct {
			PaneID              string `json:"pane_id"`
			ForegroundProcesses []struct {
				PID int `json:"pid"`
			} `json:"foreground_processes"`
		} `json:"process_info"`
	} `json:"result"`
}

// paneForegroundPIDs lists the processes in the pane's foreground process group.
func (c herdrClient) paneForegroundPIDs(ctx context.Context, paneID string) ([]int, error) {
	out, err := c.run(ctx, "pane", "process-info", "--pane", paneID)
	if err != nil {
		return nil, fmt.Errorf("herdr pane process-info: %w", err)
	}
	var info processInfoResult
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return nil, fmt.Errorf("parse pane process-info: %w", err)
	}
	if info.Result.ProcessInfo.PaneID != paneID {
		return nil, fmt.Errorf("pane process-info answered for pane %q, not %q", info.Result.ProcessInfo.PaneID, paneID)
	}
	pids := make([]int, 0, len(info.Result.ProcessInfo.ForegroundProcesses))
	for _, process := range info.Result.ProcessInfo.ForegroundProcesses {
		if process.PID > 0 {
			pids = append(pids, process.PID)
		}
	}
	if len(pids) == 0 {
		return nil, errors.New("pane has no foreground process")
	}
	return pids, nil
}

// paneOMPRegistration returns the registration of the OMP session running in
// the pane's foreground.
func (c herdrClient) paneOMPRegistration(ctx context.Context, registryDir, paneID string) (ompRegistration, error) {
	if paneID == "" || registryDir == "" {
		return ompRegistration{}, capabilityUnavailable("")
	}
	pids, err := c.paneForegroundPIDs(ctx, paneID)
	if err != nil {
		return ompRegistration{}, &NotificationDeferred{Reason: "recipient process unavailable: " + err.Error()}
	}
	return findOMPRegistration(ctx, registryDir, pids)
}

// agentNotify delivers to the notification endpoint of the process running in
// the recipient's pane (OMP inbox add-on or registered Antigravity `agy`
// language server). A hibernated target triggers a bounded (herdrCallTimeout,
// 5 s) `herdr pane wake` and always defers so the next attempt finds the
// relaunched endpoint. It types into the pane only once per unregistered
// interactive agy process, to prompt it to register (never the message);
// unsupported runtimes and other unregistered processes stay deferred.
func (c herdrClient) agentNotify(ctx context.Context, ompRegistryDir, agyRegistryDir string, target NotificationTarget, notice Notification) (delivered bool, uncertain bool, err error) {
	if target.Machine != "" {
		return false, false, &NotificationDeferred{Reason: NotificationRemotePending}
	}
	if reason := NotificationCapability(target.Kind); reason != "" {
		return false, false, &NotificationDeferred{Reason: reason}
	}
	if target.Hibernated && target.PaneID != "" {
		return false, false, c.wakeHibernatedPane(ctx, target.PaneID)
	}
	switch strings.ToLower(strings.TrimSpace(target.Kind)) {
	case "agy":
		return c.agentNotifyAgy(ctx, agyRegistryDir, target, notice, agyNotifyDeps{})
	default:
		registration, err := c.paneOMPRegistration(ctx, ompRegistryDir, target.PaneID)
		if err != nil {
			return false, false, err
		}
		return deliverOMPNotification(ctx, registration, notice)
	}
}
