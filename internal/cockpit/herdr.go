package cockpit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// runner executes a single herdr CLI invocation and returns its output. It is
// injectable so tests can drive the client with a fake (no real herdr server).
// The default runner (newExecRunner) execs the configured herdr binary.
//
// Contract: when herdr exits non-zero, the returned error MUST wrap the
// *exec.ExitError with its Stderr intact (errors.As must find it). Callers
// classify failures from that stderr JSON (herdrErrorCode), and prompt
// delivery relies on it: a runner that keeps only a formatted message silently
// downgrades a confirmed submission to unconfirmed (#2776).
type runner func(ctx context.Context, args ...string) (output string, err error)

// newExecRunner returns a runner that execs the herdr binary at bin and returns
// its STDOUT only. When the caller sets HERDR_SOCKET_PATH, it is passed through
// to the child process so the spike's reachability gating (a background/daemon
// context reaching the single herdr server) holds; an unset value defaults to
// herdr's own socket. Only stdout is returned so a stray herdr stderr line can
// never corrupt a success-path JSON parse. env entries override the inherited
// environment.
func newExecRunner(bin string, env ...string) runner {
	return func(ctx context.Context, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, bin, args...)
		// Inherit the daemon environment (incl. HERDR_SOCKET_PATH when set) so
		// herdr resolves the same socket the reachability check used.
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.Output()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
					return string(out), fmt.Errorf("%w: %s", err, stderr)
				}
			}
		}
		return string(out), err
	}
}

// herdrClient is a thin, typed wrapper over the verified herdr CLI surface. It
// owns no state beyond the runner and binary name; every call is a one-shot
// invocation. JSON parsing targets only the fields the spike verified.
type herdrClient struct {
	run runner
	bin string
	// env overrides the inherited environment of calls made without run.
	env []string
	// lookPath resolves the herdr binary on PATH; injectable so tests can drive
	// availability deterministically without a real herdr install.
	lookPath func(string) (string, error)
	// gitmootBin is the gitmoot binary an unregistered agy seat is told to
	// run to register; empty means "gitmoot" on the seat's PATH.
	gitmootBin string
	// agyPrompts records the one register prompt sent to each unregistered
	// agy process. Nil disables the prompt: the recipient stays deferred.
	agyPrompts *agyPromptLedger
}

// status mirrors the shape of `herdr status --json`. Only the running flag is
// load-bearing for gating; the rest is decoded best-effort.
type statusResult struct {
	Server struct {
		Running bool `json:"running"`
	} `json:"server"`
}

// available reports whether the herdr binary is on PATH and the server is
// reachable (`herdr status --json` rc 0 + .server.running == true).
func (c herdrClient) available(ctx context.Context) bool {
	if c.bin == "" {
		return false
	}
	lookPath := c.lookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if _, err := lookPath(c.bin); err != nil {
		return false
	}
	out, err := c.run(ctx, "status", "--json")
	if err != nil {
		return false
	}
	var st statusResult
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return false
	}
	return st.Server.Running
}

// NotificationDeferred proves that runtime admission did not happen.
// The durable obligation remains pending without spending delivery retry budget.
type NotificationDeferred struct {
	Reason string
}

func (e *NotificationDeferred) Error() string {
	return "notification deferred: " + e.Reason
}

// NotificationTarget is the recipient resolved from the live Herdr registry.
// Delivery re-reads the pane's foreground processes, so a replaced runtime is
// matched to its own add-on registration rather than to this snapshot.
type NotificationTarget struct {
	Selector string
	PaneID   string
	// Kind is Herdr's detected agent kind ("omp", "claude", "codex", ...).
	Kind string
	// Machine is the saved Herdr machine id of a remote recipient (an
	// "agent:<machine>/<name>" binding), or "" for a local one.
	Machine string
	// Hibernated reports Herdr's AgentInfo.hibernated: the idle agent process
	// was stopped to free memory and its pane kept, so no runtime endpoint is
	// registered until `herdr pane wake` relaunches it on its session.
	Hibernated bool
}

// paneListResult mirrors `herdr pane list`: only each pane's id is load-bearing
// for the reconcile GC (which pane rows still have a live herdr pane).
type paneListResult struct {
	Result struct {
		Panes []struct {
			PaneID string `json:"pane_id"`
			Label  string `json:"label"`
		} `json:"panes"`
	} `json:"result"`
}

type registeredAgent struct {
	Name             string          `json:"name"`
	PaneID           string          `json:"pane_id"`
	Agent            string          `json:"agent"`
	MachineID        string          `json:"machine_id"`
	MachineProfileID string          `json:"machine_profile_id"`
	Archived         json.RawMessage `json:"archived"`
	Hibernated       bool            `json:"hibernated"`
	AgentSession     struct {
		Kind  string `json:"kind"`
		Value string `json:"value"`
	} `json:"agent_session"`
	// Live state, read for remote agents, which the local api snapshot does not list.
	AgentStatus       string       `json:"agent_status"`
	StatusSinceUnixMS *json.Number `json:"status_since_unix_ms"`
	herdrProviderWait
	Turn              *json.Number            `json:"turn"`
	LastCompletedTurn *herdrCompletedTurnWire `json:"last_completed_turn"`
	TerminalTitle     string                  `json:"terminal_title"`
	TerminalTitleText string                  `json:"terminal_title_stripped"`
	// Reachability is Herdr's view of a remote agent's machine ("reachable" when live).
	Reachability string `json:"reachability"`
	InputPending bool   `json:"input_pending"`
	// RestoreError is set when Herdr could not restart the agent in its pane.
	RestoreError string `json:"restore_error"`
}

// localInPane reports an unarchived agent of this machine that has a pane.
func (a registeredAgent) localInPane() bool {
	return a.PaneID != "" && a.MachineID == "" && a.MachineProfileID == "" &&
		(len(a.Archived) == 0 || string(a.Archived) == "null")
}

// SavedMachine is one entry of `herdr machine list --json`.
type SavedMachine struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// ParseSavedMachines parses the JSON output of `herdr machine list --json`.
func ParseSavedMachines(raw []byte) ([]SavedMachine, error) {
	var machines []SavedMachine
	if err := json.Unmarshal(raw, &machines); err != nil {
		return nil, fmt.Errorf("parse machine list: %w", err)
	}
	return machines, nil
}

// ResolveSavedMachineID resolves a remote binding's machine reference (saved
// machine id or label) to its unique saved machine id. Unknown or ambiguous
// references return "", false.
func ResolveSavedMachineID(machines []SavedMachine, ref string) (string, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", false
	}
	machineID := ""
	for _, m := range machines {
		if m.ID == "" || (m.ID != ref && m.Label != ref) {
			continue
		}
		if machineID != "" && machineID != m.ID {
			return "", false
		}
		machineID = m.ID
	}
	return machineID, machineID != ""
}

func (c herdrClient) savedMachines(ctx context.Context) ([]SavedMachine, error) {
	out, err := c.run(ctx, "machine", "list", "--json")
	if err != nil {
		return nil, err
	}
	return ParseSavedMachines([]byte(out))
}

// RemoteBinding splits an "agent:<machine>/<name>" binding: a role bound to an
// agent on a federated Herdr peer. <machine> is a saved machine's id or label.
// Any other binding (local agent:name, pane id or label) is not remote.
func RemoteBinding(binding string) (machine, name string, ok bool) {
	rest, isAgent := strings.CutPrefix(strings.TrimSpace(binding), "agent:")
	if !isAgent {
		return "", "", false
	}
	machine, name, found := strings.Cut(rest, "/")
	machine, name = strings.TrimSpace(machine), strings.TrimSpace(name)
	if !found || machine == "" || name == "" || strings.Contains(name, "/") {
		return "", "", false
	}
	return machine, name, true
}

// remoteAgentName resolves the saved machine independently of agent presence.
// A label must round-trip to an unambiguous ID before we can persist it.
func remoteAgentName(machines []SavedMachine, binding string) (string, string, bool) {
	ref, name, ok := RemoteBinding(binding)
	if !ok {
		return "", "", false
	}
	id, ok := ResolveSavedMachineID(machines, ref)
	if !ok {
		return "", "", false
	}
	if ref != id {
		if strings.Contains(id, "/") || strings.TrimSpace(id) != id {
			return "", "", false
		}
		if _, unique := ResolveSavedMachineID(machines, id); !unique {
			return "", "", false
		}
	}
	return id, id + "/" + name, true
}

// remoteAgentForBinding resolves exactly one unarchived agent of the saved
// machine. A missing agent never resolves, even when its machine is known.
func remoteAgentForBinding(agents []registeredAgent, machines []SavedMachine, binding string) (*registeredAgent, bool) {
	machineID, name, ok := remoteAgentName(machines, binding)
	if !ok {
		return nil, false
	}
	return remoteAgentByName(agents, machineID, name)
}

func remoteAgentByName(agents []registeredAgent, machineID, name string) (*registeredAgent, bool) {
	var resolved *registeredAgent
	for i := range agents {
		agent := &agents[i]
		if agent.MachineID != machineID || agent.PaneID == "" ||
			(len(agent.Archived) != 0 && string(agent.Archived) != "null") {
			continue
		}
		// Herdr lists a remote agent as "<machine id>/<name>".
		if agent.Name != name {
			continue
		}
		if resolved != nil {
			return nil, false
		}
		resolved = agent
	}
	return resolved, resolved != nil
}

func (c herdrClient) registeredAgents(ctx context.Context) ([]registeredAgent, error) {
	out, err := c.run(ctx, "agent", "list")
	if err != nil {
		return nil, err
	}
	var result struct {
		Result struct {
			Agents []registeredAgent `json:"agents"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return nil, fmt.Errorf("parse agent list: %w", err)
	}
	if result.Result.Agents == nil {
		return nil, fmt.Errorf("agent list is missing registered recipients")
	}
	return result.Result.Agents, nil
}

func registeredAgentForBinding(agents []registeredAgent, binding string) (*registeredAgent, bool) {
	name, byName := strings.CutPrefix(binding, "agent:")
	var resolved *registeredAgent
	for i := range agents {
		agent := &agents[i]
		if !agent.localInPane() {
			continue
		}
		match := agent.PaneID == binding
		if byName {
			match = name != "" && agent.Name == name
		}
		if match {
			if resolved != nil {
				return nil, false
			}
			resolved = agent
		}
	}
	return resolved, resolved != nil
}

func registeredRecipient(agents []registeredAgent, binding string) (string, bool) {
	agent, ok := registeredAgentForBinding(agents, binding)
	if !ok {
		return "", false
	}
	return agent.PaneID, true
}

func (c herdrClient) resolvePaneByLabel(ctx context.Context, binding string) (string, bool, error) {
	agent, ok, err := c.resolveRegisteredRecipient(ctx, binding)
	if !ok || err != nil {
		return "", false, err
	}
	return agent.PaneID, true, nil
}

// Explicit agent:name bindings follow registered local seats across terminal
// replacement. Legacy pane ids/labels remain pinned, but must name an agent.
// An agent:<machine>/<name> binding resolves only to that federated peer's agent.
func (c herdrClient) resolveRegisteredRecipient(ctx context.Context, binding string) (*registeredAgent, bool, error) {
	binding = strings.TrimSpace(binding)
	if binding == "" {
		return nil, false, nil
	}
	agents, err := c.registeredAgents(ctx)
	if err != nil {
		return nil, false, err
	}
	if _, _, remote := RemoteBinding(binding); remote {
		machines, err := c.savedMachines(ctx)
		if err != nil {
			return nil, false, err
		}
		agent, ok := remoteAgentForBinding(agents, machines, binding)
		return agent, ok, nil
	}
	if strings.HasPrefix(binding, "agent:") {
		agent, ok := registeredAgentForBinding(agents, binding)
		return agent, ok, nil
	}
	out, err := c.run(ctx, "pane", "list")
	if err != nil {
		return nil, false, err
	}
	var pl paneListResult
	if err := json.Unmarshal([]byte(out), &pl); err != nil {
		return nil, false, fmt.Errorf("parse pane list: %w", err)
	}
	for _, p := range pl.Result.Panes {
		if p.PaneID == binding && p.PaneID != "" {
			agent, ok := registeredAgentForBinding(agents, p.PaneID)
			return agent, ok, nil
		}
	}
	resolved := ""
	for _, p := range pl.Result.Panes {
		if p.PaneID != "" && p.Label == binding {
			if resolved != "" {
				return nil, false, nil
			}
			resolved = p.PaneID
		}
	}
	agent, ok := registeredAgentForBinding(agents, resolved)
	return agent, ok, nil
}
