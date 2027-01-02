package cockpit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/org"
	"github.com/gitmoot/gitmoot/internal/shellquote"
)

type herdrOrgProvider struct {
	run   runner
	roles []config.OrgRole
	now   func() time.Time
}

const (
	// herdr marks a managed start ready only once the agent is idle, and on
	// timeout it drops the agent's name. Recycle therefore starts the agent
	// with no prompt (idle as soon as its TUI is up) and sends the boot prompt
	// afterwards, so this bound covers launch alone, never the boot turn (#2774).
	herdrOrgRecycleTimeoutMS = 60000
	// The subprocess deadline is derived from herdr's own budget, so herdr can
	// always report its outcome before gitmoot gives up on the client.
	herdrOrgRecycleDeadline = herdrOrgRecycleTimeoutMS*time.Millisecond + herdrOrgClientGrace
	// herdrOrgRecyclePromptTimeoutMS bounds observing that the boot prompt was
	// submitted and the agent's first state change after it.
	herdrOrgRecyclePromptTimeoutMS = 30000
	herdrOrgRecyclePromptDeadline  = herdrOrgRecyclePromptTimeoutMS*time.Millisecond + herdrOrgClientGrace
	herdrOrgClientGrace            = 5 * time.Second
)

// NewHerdrOrgProvider returns the v1 organization live-state provider.
func NewHerdrOrgProvider(roles []config.OrgRole) org.Provider {
	return newHerdrOrgProvider(newExecRunner("herdr"), roles, time.Now)
}

func newHerdrOrgProvider(run runner, roles []config.OrgRole, now func() time.Time) *herdrOrgProvider {
	roles = append([]config.OrgRole(nil), roles...)
	sort.Slice(roles, func(i, j int) bool { return roles[i].Name < roles[j].Name })
	return &herdrOrgProvider{run: run, roles: roles, now: now}
}

type herdrOrgSnapshotResult struct {
	Result struct {
		Snapshot struct {
			Version json.RawMessage `json:"version"`
			Panes   []herdrOrgPane  `json:"panes"`
		} `json:"snapshot"`
	} `json:"result"`
}

// Only a current wait is evidence. stop_reason describes a previous turn,
// and a reset time neither starts nor ends a wait.
type herdrProviderWait struct {
	// Optional display fields must not invalidate agent list for wake delivery.
	ProviderWait        json.RawMessage `json:"provider_wait"`
	ProviderResetUnixMS json.RawMessage `json:"provider_reset_unix_ms"`
}

func (w herdrProviderWait) apply(state *org.RoleLiveState) {
	if len(w.ProviderWait) == 0 || (state.State != org.StateWorking && state.State != org.StateBlocked) {
		return
	}
	var wait string
	if json.Unmarshal(w.ProviderWait, &wait) != nil || wait != "usage_limit" {
		return
	}
	state.ProviderWait = wait
	if len(w.ProviderResetUnixMS) != 0 {
		if ms, err := strconv.ParseInt(string(w.ProviderResetUnixMS), 10, 64); err == nil && ms > 0 {
			state.ProviderResetUnixMS = ms
		}
	}
}

type herdrOrgPane struct {
	PaneID            string                  `json:"pane_id"`
	Label             string                  `json:"label"`
	CWD               string                  `json:"cwd"`
	ForegroundCWD     string                  `json:"foreground_cwd"`
	Agent             string                  `json:"agent"`
	AgentStatus       string                  `json:"agent_status"`
	StatusSinceUnixMS *json.Number            `json:"status_since_unix_ms"`
	InputPending      bool                    `json:"input_pending"`
	TerminalTitle     string                  `json:"terminal_title"`
	TerminalTitleText string                  `json:"terminal_title_stripped"`
	Turn              *json.Number            `json:"turn"`
	LastCompletedTurn *herdrCompletedTurnWire `json:"last_completed_turn"`
	herdrProviderWait
	// RestoreError is set when Herdr kept the pane after a restore but could
	// not start its process; the agent it still lists there is not running.
	RestoreError string `json:"restore_error"`
}

type herdrCompletedTurnWire struct {
	Turn            *json.Number `json:"turn"`
	TurnEpoch       *json.Number `json:"turn_epoch"`
	CompletedUnixMS *json.Number `json:"completed_unix_ms"`
}

func (p *herdrOrgProvider) Snapshot(ctx context.Context) (org.Snapshot, error) {
	if p == nil || p.run == nil {
		return org.Snapshot{}, fmt.Errorf("herdr org provider is not configured")
	}
	out, err := p.run(ctx, "api", "snapshot")
	if err != nil {
		return org.Snapshot{}, fmt.Errorf("herdr api snapshot: %w", err)
	}
	var decoded herdrOrgSnapshotResult
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		return org.Snapshot{}, fmt.Errorf("parse herdr api snapshot: %w", err)
	}
	version, err := herdrProviderVersion(decoded.Result.Snapshot.Version)
	if err != nil {
		return org.Snapshot{}, err
	}
	if version == "" || decoded.Result.Snapshot.Panes == nil {
		return org.Snapshot{}, fmt.Errorf("herdr api snapshot returned an incomplete snapshot shape")
	}

	labelToPaneIDs := map[string][]string{}
	paneByID := map[string]herdrOrgPane{}
	panes := make([]org.LivePane, 0, len(decoded.Result.Snapshot.Panes))
	for _, pane := range decoded.Result.Snapshot.Panes {
		panes = append(panes, org.LivePane{
			PaneID: pane.PaneID, Label: pane.Label,
			CWD: pane.CWD, ForegroundCWD: pane.ForegroundCWD,
		})
		// Mirror the wake resolver (herdr.go resolvePaneByLabel, which matches only
		// `p.PaneID != ""`): a pane with an empty pane_id is not a resolvable
		// target. Seeding it would collide every empty-id pane on the "" key of
		// paneByID and let a binding read the wrong pane's live state.
		if pane.PaneID != "" {
			paneByID[pane.PaneID] = pane
			if pane.Label != "" {
				labelToPaneIDs[pane.Label] = append(labelToPaneIDs[pane.Label], pane.PaneID)
			}
		}
	}
	var agents []registeredAgent
	for _, role := range p.roles {
		if strings.TrimSpace(role.Pane) != "" {
			agents, err = (herdrClient{run: p.run}).registeredAgents(ctx)
			if err != nil {
				return org.Snapshot{}, fmt.Errorf("resolve registered org seats: %w", err)
			}
			break
		}
	}
	snapshot, err := p.resolveRoles(ctx, paneByID, labelToPaneIDs, agents)
	if err != nil {
		return org.Snapshot{}, err
	}
	snapshot.ProviderVersion, snapshot.Panes = version, panes
	return snapshot, nil
}

// AgentSnapshot is Snapshot read from `herdr agent list` alone. Herdr reads
// every pane's screen to answer either command, and twice per agent for
// `api snapshot`, so a caller that polls uses this one. It resolves roles bound
// to a registered agent (AgentBinding); a role bound to a pane id or label
// stays unresolved, and ProviderVersion and Panes are empty.
func (p *herdrOrgProvider) AgentSnapshot(ctx context.Context) (org.Snapshot, error) {
	if p == nil || p.run == nil {
		return org.Snapshot{}, fmt.Errorf("herdr org provider is not configured")
	}
	agents, err := (herdrClient{run: p.run}).registeredAgents(ctx)
	if err != nil {
		return org.Snapshot{}, fmt.Errorf("resolve registered org seats: %w", err)
	}
	paneByID := make(map[string]herdrOrgPane, len(agents))
	for _, agent := range agents {
		if !agent.localInPane() {
			continue
		}
		paneByID[agent.PaneID] = herdrOrgPane{
			PaneID: agent.PaneID, Agent: agent.Agent, AgentStatus: agent.AgentStatus,
			StatusSinceUnixMS: agent.StatusSinceUnixMS,
			herdrProviderWait: agent.herdrProviderWait,
			InputPending:      agent.InputPending, RestoreError: agent.RestoreError,
			TerminalTitle: agent.TerminalTitle, TerminalTitleText: agent.TerminalTitleText,
			Turn: agent.Turn, LastCompletedTurn: agent.LastCompletedTurn,
		}
	}
	return p.resolveRoles(ctx, paneByID, nil, agents)
}

// AgentBinding reports whether a role's pane binding names a registered agent,
// which AgentSnapshot can resolve, rather than a pane id or label.
func AgentBinding(binding string) bool {
	return strings.HasPrefix(strings.TrimSpace(binding), "agent:")
}

// resolveRoles joins the provider's roles with the live panes and agents.
func (p *herdrOrgProvider) resolveRoles(ctx context.Context, paneByID map[string]herdrOrgPane, labelToPaneIDs map[string][]string, agents []registeredAgent) (org.Snapshot, error) {
	unrestored := map[string]bool{}
	for id, pane := range paneByID {
		if strings.TrimSpace(pane.RestoreError) != "" {
			unrestored[id] = true
		}
	}
	states := make(map[string]org.RoleLiveState, len(p.roles))
	var machines []SavedMachine
	var err error
	for _, role := range p.roles {
		if _, _, remote := RemoteBinding(role.Pane); remote {
			machines, err = (herdrClient{run: p.run}).savedMachines(ctx)
			if err != nil {
				return org.Snapshot{}, fmt.Errorf("resolve remote org seats: %w", err)
			}
			break
		}
	}
	bindings := make(map[string]org.PaneBinding, len(p.roles))
	sessions := make(map[string]org.SessionActivity, len(p.roles))
	for _, role := range p.roles {
		binding := strings.TrimSpace(role.Pane)
		if binding == "" {
			detail := "Herdr pane binding is unset"
			states[role.Name] = org.RoleLiveState{State: org.StateUnknown, Detail: detail}
			bindings[role.Name] = org.PaneBinding{Detail: detail}
			continue
		}
		if _, _, remote := RemoteBinding(binding); remote {
			p.remoteRole(role.Name, binding, agents, machines, states, bindings, sessions)
			continue
		}
		paneID, _ := config.ResolveRolePaneBinding(ctx, binding, func(_ context.Context, label string) (string, bool) {
			if _, present := paneByID[label]; present {
				return registeredRecipient(agents, label)
			}
			if strings.HasPrefix(label, "agent:") {
				return registeredRecipient(agents, label)
			}
			ids := labelToPaneIDs[label]
			if len(ids) == 1 {
				return registeredRecipient(agents, ids[0])
			}
			return "", false
		})
		pane, present := paneByID[paneID]
		if !present {
			ambiguous := len(labelToPaneIDs[binding]) > 1
			detail := fmt.Sprintf("no Herdr pane bound as %q", binding)
			if ambiguous {
				detail = fmt.Sprintf("multiple Herdr panes labeled %q", binding)
			}
			states[role.Name] = org.RoleLiveState{State: org.StateUnknown, Detail: detail}
			bindings[role.Name] = org.PaneBinding{Detail: detail, Ambiguous: ambiguous}
			continue
		}
		if restoreError := strings.TrimSpace(pane.RestoreError); restoreError != "" {
			// #2554: Herdr still lists the agent as idle, but nothing runs in
			// the pane, so nothing delivered to it can be read.
			detail := fmt.Sprintf("Herdr could not restart the agent in pane %s: %s", paneID, restoreError)
			states[role.Name] = org.RoleLiveState{State: org.StateUnknown, Detail: detail}
			bindings[role.Name] = org.PaneBinding{Detail: detail, Unavailable: true}
			continue
		}
		states[role.Name] = mapHerdrPaneState(pane)
		resolved := org.PaneBinding{PaneID: paneID}
		if strings.HasPrefix(binding, "agent:") {
			if agent, ok := registeredAgentForBinding(agents, binding); ok {
				resolved.AgentName = agent.Name
				resolved.Session = strings.TrimSpace(agent.AgentSession.Value)
				resolved.SessionLocalFile = resolved.Session != "" && isLocalOMPSessionKind(agent.AgentSession.Kind)
			}
		}
		bindings[role.Name] = resolved
		if strings.TrimSpace(pane.Agent) != "" {
			title := strings.TrimSpace(pane.TerminalTitleText)
			if title == "" {
				title = strings.TrimSpace(pane.TerminalTitle)
			}
			sessions[role.Name] = org.SessionActivity{
				PaneID:      paneID,
				Agent:       strings.TrimSpace(pane.Agent),
				TaskTitle:   title,
				CurrentTurn: herdrTurnNumber(pane.Turn),
			}
		}
	}
	now := time.Now
	if p.now != nil {
		now = p.now
	}
	return org.Snapshot{
		States: states, ObservedAt: now().UTC(),
		PaneBindings: bindings, Sessions: sessions,
		Agents: liveLocalAgents(agents, unrestored),
	}, nil
}

// remoteRole fills one role bound to an agent on a federated Herdr peer
// (agent:<machine>/<name>). Its live state comes from that agent's entry in the
// federated agent list, since the local api snapshot lists local panes only.
// An unresolved binding or an unreachable machine leaves the role unknown.
func (p *herdrOrgProvider) remoteRole(
	role, binding string,
	agents []registeredAgent,
	machines []SavedMachine,
	states map[string]org.RoleLiveState,
	bindings map[string]org.PaneBinding,
	sessions map[string]org.SessionActivity,
) {
	machineID, name, known := remoteAgentName(machines, binding)
	var agent *registeredAgent
	if known {
		agent, _ = remoteAgentByName(agents, machineID, name)
	}
	if agent == nil {
		detail := fmt.Sprintf("no agent on a federated Herdr machine bound as %q", binding)
		states[role] = org.RoleLiveState{State: org.StateUnknown, Detail: detail}
		// Existing label bindings need the same identity as the last good
		// snapshot for restart grace, but no pane or session is proven.
		bindings[role] = org.PaneBinding{Detail: detail, AgentName: name}
		return
	}
	if agent.Reachability != "reachable" {
		detail := fmt.Sprintf("Herdr reports the machine of %s as %q", agent.Name, agent.Reachability)
		states[role] = org.RoleLiveState{State: org.StateUnknown, Detail: detail}
		bindings[role] = org.PaneBinding{Detail: detail, Unavailable: true, Degraded: agent.Reachability == "degraded"}
		return
	}
	state := mapHerdrAgentStatus(agent.AgentStatus)
	state.Activity = mapHerdrCompletedTurn(agent.LastCompletedTurn)
	state.StatusSince = mapHerdrStatusSince(agent.StatusSinceUnixMS)
	if !agent.InputPending && strings.TrimSpace(agent.RestoreError) == "" {
		agent.herdrProviderWait.apply(&state)
	}
	states[role] = state
	bindings[role] = org.PaneBinding{
		PaneID:    agent.PaneID,
		AgentName: agent.Name,
		Session:   strings.TrimSpace(agent.AgentSession.Value),
		// SessionLocalFile stays false: federated sessions live on the remote machine.
	}
	if strings.TrimSpace(agent.Agent) != "" {
		title := strings.TrimSpace(agent.TerminalTitleText)
		if title == "" {
			title = strings.TrimSpace(agent.TerminalTitle)
		}
		sessions[role] = org.SessionActivity{PaneID: agent.PaneID, Agent: strings.TrimSpace(agent.Agent), TaskTitle: title, CurrentTurn: herdrTurnNumber(agent.Turn)}
	}
}

// liveLocalAgents is the registered agents a binding may resolve to: local,
// unarchived and in a pane (the registeredAgentForBinding filter). An agent
// whose pane Herdr failed to restore stays listed, marked Unrestored, so name
// uniqueness is judged over the same set the binding resolver sees (#2811).
func liveLocalAgents(agents []registeredAgent, unrestored map[string]bool) []org.LiveAgent {
	var live []org.LiveAgent
	for _, agent := range agents {
		if !agent.localInPane() {
			continue
		}
		live = append(live, org.LiveAgent{
			Name:       agent.Name,
			PaneID:     agent.PaneID,
			Session:    strings.TrimSpace(agent.AgentSession.Value),
			Unrestored: unrestored[agent.PaneID],
		})
	}
	return live
}

func isLocalOMPSessionKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", "file", "path", "file_path", "session_file":
		return true
	default:
		return false
	}
}

func herdrTurnNumber(value *json.Number) *int64 {
	if value == nil {
		return nil
	}
	parsed, err := strconv.ParseInt(value.String(), 10, 64)
	if err != nil || parsed < 0 {
		return nil
	}
	return &parsed
}

func mapHerdrCompletedTurn(turn *herdrCompletedTurnWire) *org.RoleActivity {
	if turn == nil {
		return nil
	}
	turnNumber, turnOK := positiveHerdrInt64(turn.Turn)
	turnEpoch, epochOK := positiveHerdrInt64(turn.TurnEpoch)
	completedUnixMS, completedOK := positiveHerdrInt64(turn.CompletedUnixMS)
	if !turnOK || !epochOK || !completedOK {
		return nil
	}
	return &org.RoleActivity{
		Turn:        turnNumber,
		TurnEpoch:   turnEpoch,
		CompletedAt: time.UnixMilli(completedUnixMS).UTC(),
	}
}

func positiveHerdrInt64(value *json.Number) (int64, bool) {
	if value == nil {
		return 0, false
	}
	parsed, err := strconv.ParseInt(value.String(), 10, 64)
	return parsed, err == nil && parsed > 0
}

// Recycle starts a fresh interactive agent in a pane that has already returned
// to its shell prompt. Herdr cannot safely prove or cause that transition, so
// winding down the prior agent remains an explicit operator precondition.
func (p *herdrOrgProvider) Recycle(ctx context.Context, req org.RecycleRequest) error {
	if p == nil || p.run == nil {
		return fmt.Errorf("herdr org provider is not configured")
	}
	role := strings.TrimSpace(req.Role)
	pane := strings.TrimSpace(req.Pane)
	kind := strings.TrimSpace(req.Kind)
	agentName := strings.TrimSpace(req.AgentName)
	bootPrompt := sanitizeHerdrAgentArg(req.BootPrompt)
	if role == "" || pane == "" || kind == "" || agentName == "" || bootPrompt == "" {
		return fmt.Errorf("herdr recycle requires role, pane, kind, agent name, and boot prompt")
	}
	start := []string{"agent", "start", agentName, "--kind", kind, "--pane", pane, "--timeout", strconv.Itoa(herdrOrgRecycleTimeoutMS)}
	// Herdr snapshots do not expose the running model, so this can enforce the
	// configured or last-recorded model at recycle. Only inject --model for
	// kinds gitmoot has verified support it (its own codex/claude/kimi/omp
	// runtimes) — herdr's other ~18 agent kinds are unverified and a rejected
	// flag would break recycle outright, so an unsupported kind silently ignores
	// the pin.
	if model := strings.TrimSpace(sanitizeHerdrAgentArg(req.Model)); model != "" && herdrKindSupportsModelFlag(kind) {
		start = append(start, "--", "--model", model)
	}
	// The boot prompt is NOT a launch argument: an agent launched with a prompt
	// starts working at once and stays non-idle for the whole boot turn, which
	// outlasts herdr's readiness wait; herdr then fails the start and clears the
	// agent's name while the agent keeps running (#2774).
	startCtx, cancelStart := context.WithTimeout(ctx, herdrOrgRecycleDeadline)
	_, err := p.run(startCtx, start...)
	cancelStart()
	if err != nil {
		return fmt.Errorf("herdr agent start for org role %q (pane %q must already be at an interactive shell prompt; command: %s): %w", role, pane, formatHerdrCommand(start), err)
	}
	// --wait makes herdr observe the submission: only delivery=submitted
	// proves the agent took the handoff. written_to_pty, an unreadable reply,
	// or a failed client all leave delivery unknown, so resending blindly
	// could hand the seat its boot prompt twice. Any state change after the
	// submission ends the wait, so it never spans the boot turn.
	prompt := []string{"agent", "prompt", pane, bootPrompt, "--wait", "--until", "working", "--until", "blocked", "--until", "idle", "--until", "done", "--timeout", strconv.Itoa(herdrOrgRecyclePromptTimeoutMS)}
	retry := formatHerdrCommand([]string{"agent", "prompt", pane, bootPrompt})
	promptCtx, cancelPrompt := context.WithTimeout(ctx, herdrOrgRecyclePromptDeadline)
	out, err := p.run(promptCtx, prompt...)
	cancelPrompt()
	submitted, delivery := herdrPromptOutcome(out, err)
	if submitted {
		return nil
	}
	if err != nil {
		return fmt.Errorf("herdr started agent %q for org role %q in pane %q, but delivery of the boot prompt is unconfirmed; check the pane before resending with: %s: %w", agentName, role, pane, retry, err)
	}
	return fmt.Errorf("herdr started agent %q for org role %q in pane %q, but delivery of the boot prompt is unconfirmed (delivery=%s); check the pane before resending with: %s", agentName, role, pane, delivery, retry)
}

// herdrPromptOutcome reads the result of a `herdr agent prompt --wait` call:
// whether herdr proved the submission, and otherwise the delivery it reported
// ("" when the call failed). An unobserved next state change after a proven
// submission counts as submitted, by herdr's structured error code only: free
// text such as a socket path can contain the same words.
func herdrPromptOutcome(out string, err error) (submitted bool, delivery string) {
	if err != nil {
		return herdrErrorCode(err) == "agent_status_unobserved_after_submit", ""
	}
	delivery = herdrPromptDelivery(out)
	if delivery == "" {
		delivery = "unreported"
	}
	return delivery == "submitted", delivery
}

// herdrPromptDelivery reads `delivery` from a `herdr agent prompt` reply, or
// returns "" when the reply is unreadable or carries none.
func herdrPromptDelivery(out string) string {
	var reply struct {
		Result struct {
			Delivery string `json:"delivery"`
		} `json:"result"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &reply) != nil {
		return ""
	}
	return reply.Result.Delivery
}

// herdrErrorCode returns `error.code` from the JSON reply a failed herdr
// command writes to stderr, or "" when the failure carries no such reply.
func herdrErrorCode(err error) string {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return ""
	}
	var reply struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(bytes.TrimSpace(exitErr.Stderr), &reply) != nil {
		return ""
	}
	return reply.Error.Code
}

// sanitizeHerdrAgentArg removes Unicode control characters (including newlines,
// carriage returns, and tabs) from text gitmoot types into a pane through
// herdr: a `herdr agent start` AGENT_ARG, which herdr rejects when it holds a
// control character (#2767), and the boot prompt sent with `herdr agent
// prompt`, where an embedded newline would submit the prompt early (#2774).
// Valid horizontal spacing (indentation and repeated spaces) is preserved.
func sanitizeHerdrAgentArg(value string) string {
	rawLines := strings.FieldsFunc(value, func(r rune) bool {
		return r == '\n' || r == '\r'
	})
	lines := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		cleaned := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, line)
		if strings.TrimSpace(cleaned) != "" {
			lines = append(lines, cleaned)
		}
	}
	return strings.Join(lines, "; ")
}

func formatHerdrCommand(args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, "herdr")
	for _, arg := range args {
		parts = append(parts, shellquote.Posix(arg))
	}
	return strings.Join(parts, " ")
}

// herdrKindSupportsModelFlag reports whether the named herdr agent kind's CLI
// is verified to accept a startup `-m/--model <value>` flag. Restricted to
// gitmoot's own driven runtimes (codex, claude, kimi, omp — omp verified
// against omp 17.2.4, whose CLI accepts `--model=<value>` with fuzzy matching,
// #1467) — herdr supports many more kinds, but their model-flag support has
// not been checked.
func herdrKindSupportsModelFlag(kind string) bool {
	switch kind {
	case "codex", "claude", "kimi", "omp":
		return true
	default:
		return false
	}
}

func mapHerdrStatusSince(value *json.Number) *time.Time {
	ms, ok := positiveHerdrInt64(value)
	if !ok {
		return nil
	}
	t := time.UnixMilli(ms).UTC()
	return &t
}

func mapHerdrPaneState(pane herdrOrgPane) org.RoleLiveState {
	state := mapHerdrAgentStatus(pane.AgentStatus)
	state.Activity = mapHerdrCompletedTurn(pane.LastCompletedTurn)
	state.StatusSince = mapHerdrStatusSince(pane.StatusSinceUnixMS)
	// input_pending is orthogonal to Herdr's agent_status enum
	// (idle/working/blocked/done/unknown). It wins whenever true because an
	// interactive dialog prevents forward progress even if the last activity
	// detector still reports idle or working.
	if pane.InputPending {
		state.State = org.StateInputPending
		state.Detail = ""
	} else {
		pane.herdrProviderWait.apply(&state)
	}
	return state
}

func mapHerdrAgentStatus(raw string) org.RoleLiveState {
	switch raw {
	case string(org.StateIdle):
		return org.RoleLiveState{State: org.StateIdle}
	case string(org.StateWorking):
		return org.RoleLiveState{State: org.StateWorking}
	case string(org.StateBlocked):
		return org.RoleLiveState{State: org.StateBlocked}
	case string(org.StateDone):
		// Herdr's "done" is an attention bit, not workflow completion: it means
		// the pane is idle and its last completed turn has not been viewed. Gitmoot
		// must not expose that as completion of the role's durable obligations.
		return org.RoleLiveState{State: org.StateIdle, Detail: "Herdr pane is idle with an unseen completed turn"}
	case "":
		return org.RoleLiveState{State: org.StateUnknown, Detail: "Herdr pane has no agent_status"}
	default:
		return org.RoleLiveState{State: org.StateUnknown, Detail: fmt.Sprintf("unknown Herdr agent_status %q", raw)}
	}
}

func herdrProviderVersion(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.TrimSpace(text), nil
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err == nil {
		return number.String(), nil
	}
	return "", fmt.Errorf("parse herdr snapshot version")
}
