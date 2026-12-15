package cockpit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/agyaddon"
	"github.com/gitmoot/gitmoot/internal/shellquote"
)

// NotificationRecipientRegistering is the pending reason for an interactive
// agy seat whose process has no notification registration, as after a wake or
// restart. Registration needs the language server address and token that only
// the session's own run_command children receive, so Gitmoot prompts the
// session once through Herdr to register; the next attempt then finds the
// registration and delivers the message itself.
const NotificationRecipientRegistering = "agy recipient is not registered; prompted it to register, delivery retries"

const (
	// agyRegisterPromptTimeoutMS bounds herdr's wait for the register prompt's
	// submission and the session's next state change. Delivery runs on the
	// outbox drain, so it follows the per-call herdr bound, not the boot
	// prompt's 30 s.
	agyRegisterPromptTimeoutMS = int(herdrCallTimeout / time.Millisecond)
	// agyRegisterPromptDeadline lets herdr report its own timeout first.
	agyRegisterPromptDeadline = herdrCallTimeout + herdrOrgClientGrace
	// agyPromptLedgerLimit bounds the per-process memory of sent prompts. A
	// host runs a handful of agy seats; the oldest identities go first.
	agyPromptLedgerLimit = 1024
)

// processAgyPrompts is shared by every Cockpit in the process, so each agy
// process is prompted at most once per daemon lifetime.
var processAgyPrompts = newAgyPromptLedger(agyPromptLedgerLimit)

// agyProcessKey identifies one agy process; a restart or wake is a new key.
type agyProcessKey struct {
	pid       int
	startTime uint64
}

// agyPromptLedger records the outcome of the single register prompt sent to
// each agy process. Every outcome, including a refused or unconfirmed prompt,
// is final for that process: typing the prompt again could hand the session
// the same instruction twice.
type agyPromptLedger struct {
	mu      sync.Mutex
	limit   int
	reasons map[agyProcessKey]string
	order   []agyProcessKey
}

func newAgyPromptLedger(limit int) *agyPromptLedger {
	return &agyPromptLedger{limit: limit, reasons: make(map[agyProcessKey]string)}
}

// claim reserves the prompt for key. It reports false with the recorded reason
// when the process was already prompted (or a prompt is in flight).
func (l *agyPromptLedger) claim(key agyProcessKey) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if reason, ok := l.reasons[key]; ok {
		return reason, false
	}
	if len(l.order) >= l.limit {
		delete(l.reasons, l.order[0])
		l.order = l.order[1:]
	}
	l.reasons[key] = NotificationRecipientRegistering
	l.order = append(l.order, key)
	return "", true
}

// settle records the prompt's outcome for later attempts on the same process.
func (l *agyPromptLedger) settle(key agyProcessKey, reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.reasons[key]; ok {
		l.reasons[key] = reason
	}
}

// promptableAgyProcess returns the pane's single foreground agy process when it
// is an interactive seat launched with `--conversation`, the same positive
// root signal the hook's first-turn nudge requires. Anything else (no agy,
// several, a headless or ad-hoc agy, an unreadable process) is never typed
// into.
func promptableAgyProcess(pids []int, deps agyNotifyDeps) (agyProcessKey, bool) {
	identity := deps.processIdentity
	if identity == nil {
		identity = agyaddon.ProcessIdentity
	}
	interactive := deps.interactiveAgy
	if interactive == nil {
		interactive = agyaddon.IsInteractiveAgyProcess
	}
	var found agyProcessKey
	agys := 0
	for _, pid := range pids {
		comm, startTime, err := identity(pid)
		if err != nil || comm != "agy" {
			continue
		}
		agys++
		found = agyProcessKey{pid: pid, startTime: startTime}
	}
	if agys != 1 || found.startTime == 0 {
		return agyProcessKey{}, false
	}
	proc, err := interactive(found.pid)
	if err != nil || !proc.Interactive || strings.TrimSpace(proc.ConversationID) == "" {
		return agyProcessKey{}, false
	}
	return found, true
}

// formatAgyRegisterPrompt tells the session how to register and where its mail
// is. It never carries the message itself, which is delivered through the
// registered endpoint once the session registered.
func formatAgyRegisterPrompt(gitmootBin, registryDir string) string {
	bin := strings.TrimSpace(gitmootBin)
	if bin == "" {
		bin = "gitmoot"
	}
	return sanitizeHerdrAgentArg(fmt.Sprintf(
		"Gitmoot: this Antigravity session is not registered for inbox notifications, so Gitmoot cannot deliver a message waiting for you. Run `%s` once in a shell command, then run `%s message inbox` to read your messages.",
		agyaddon.RegisterCommand(bin, registryDir), shellquote.Posix(bin)))
}

// promptUnregisteredAgy sends an unregistered interactive agy seat its one
// register prompt and returns the deferral for this attempt. It returns nil
// when the pane holds no promptable agy process, so the caller keeps its own
// deferral and nothing is typed.
func (c herdrClient) promptUnregisteredAgy(ctx context.Context, registryDir, paneID string, pids []int, deps agyNotifyDeps) *NotificationDeferred {
	if c.agyPrompts == nil {
		return nil
	}
	key, ok := promptableAgyProcess(pids, deps)
	if !ok {
		return nil
	}
	if reason, first := c.agyPrompts.claim(key); !first {
		return &NotificationDeferred{Reason: reason}
	}
	reason := c.sendAgyRegisterPrompt(ctx, registryDir, paneID)
	c.agyPrompts.settle(key, reason)
	return &NotificationDeferred{Reason: reason}
}

// sendAgyRegisterPrompt types the register prompt with `herdr agent prompt
// --wait`. Only delivery=submitted (or herdr's proof of submission without an
// observed state change) counts as prompted; a refusal or an unconfirmed
// delivery is named in the reason and never resent for the same process.
func (c herdrClient) sendAgyRegisterPrompt(ctx context.Context, registryDir, paneID string) string {
	args := []string{
		"agent", "prompt", paneID, formatAgyRegisterPrompt(c.gitmootBin, registryDir),
		"--wait", "--until", "working", "--until", "idle", "--until", "blocked", "--until", "done",
		"--timeout", strconv.Itoa(agyRegisterPromptTimeoutMS),
	}
	promptCtx, cancel := context.WithTimeout(ctx, agyRegisterPromptDeadline)
	defer cancel()
	out, err := c.run(promptCtx, args...)
	if err != nil {
		switch code := herdrErrorCode(err); {
		case code == "agent_status_unobserved_after_submit":
			return NotificationRecipientRegistering
		case code != "":
			return NotificationRecipientRegistering + " (register prompt refused: " + code + ")"
		case errors.Is(promptCtx.Err(), context.DeadlineExceeded):
			return NotificationRecipientRegistering + " (register prompt unconfirmed: timed out)"
		default:
			return NotificationRecipientRegistering + " (register prompt unconfirmed: herdr failed)"
		}
	}
	if delivery := herdrPromptDelivery(out); delivery != "submitted" {
		if delivery == "" {
			delivery = "unreported"
		}
		return NotificationRecipientRegistering + " (register prompt unconfirmed: delivery=" + delivery + ")"
	}
	return NotificationRecipientRegistering
}
