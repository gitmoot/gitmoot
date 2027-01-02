package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// followRenamedOrgSeats keeps "agent:NAME" seat bindings attached to their
// agent across a Herdr rename (#2502). Herdr has no stable agent id, so the
// daemon records the pane and session reference each binding resolves to.
// When the name stops resolving but exactly one live agent sits in that same
// pane with that same session, it is the same agent under a new name: the
// seat's binding in the org config is rewritten to it (owner decision,
// 2026-11-03), only while the config still reads the old binding, and the
// seat's parent is told. Any other unresolved binding is never rebound; the
// parent is told once per unresolved binding instead, because messages to the
// seat only queue until someone rebinds it.
func followRenamedOrgSeats(ctx context.Context, store *db.Store, configFile string, roles []config.OrgRole, snapshot org.Snapshot, stdout io.Writer, now time.Time) {
	if store == nil || configFile == "" {
		return
	}
	agents := restoredLiveAgents(snapshot.Agents)
	for _, role := range roles {
		binding := strings.TrimSpace(role.Pane)
		if binding == "" {
			continue
		}
		if _, observed := snapshot.States[role.Name]; !observed {
			// Not in this snapshot (archived or not a roster member): not ours
			// to judge.
			continue
		}
		resolved := snapshot.PaneBindings[role.Name]
		if resolved.PaneID != "" && !resolved.Ambiguous {
			if name, ok := localAgentBindingName(binding); ok {
				known, found, err := store.GetOrgSeatAgentIdentity(ctx, role.Name)
				if err != nil {
					writeLine(stdout, "org seat %s identity read failed: %v", role.Name, err)
					continue
				}
				if found && known.AgentName == name && (resolved.PaneID != known.PaneID || resolved.Session != known.Session) {
					if renamed, ok := renamedSeatAgent(snapshot.Agents, known); ok {
						followSeatRename(ctx, store, configFile, role, name, renamed, known, stdout, now)
						continue
					}
				}
			}
			// Any resolution replaces the proof and ends an alert episode; one
			// without a session leaves no proof, so it is never followed.
			if err := store.RecordOrgSeatAgentIdentity(ctx, role.Name, resolved.AgentName, resolved.PaneID, resolved.Session, resolved.SessionLocalFile, now); err != nil {
				writeLine(stdout, "org seat %s identity record failed: %v", role.Name, err)
			}
			continue
		}
		if resolved.Unavailable {
			if resolved.Degraded && degradedWithinGrace(ctx, store, role.Name, stdout, now) {
				// Herdr missed a poll or two of the seat's machine and will
				// clear that itself; not an outage yet (#2777).
				continue
			}
			// Herdr already failed to restart this seat's agent or lost its
			// machine, whatever the binding form: no restart is in progress,
			// so the parent is told now, with Herdr's reason (#2554).
			alertUnavailableSeat(ctx, store, roles, role, resolved.Detail, stdout, now)
			continue
		}
		name, ok := strings.CutPrefix(binding, "agent:")
		if !ok || strings.TrimSpace(name) == "" {
			continue
		}
		known, found, err := store.GetOrgSeatAgentIdentity(ctx, role.Name)
		if err != nil {
			writeLine(stdout, "org seat %s identity read failed: %v", role.Name, err)
			continue
		}
		_, _, remote := cockpit.RemoteBinding(binding)
		// Prefer a canonical name for legacy labels. If the machine list
		// itself is missing, an exact ID binding still matches its history.
		identity := name
		if remote && resolved.AgentName != "" {
			identity = resolved.AgentName
		}
		matches := found && known.AgentName == identity
		if matches {
			// The rename candidates are local only. Never transfer a remote
			// seat to a local agent, even on a pane/session collision.
			if !remote {
				if renamed, ok := renamedSeatAgent(snapshot.Agents, known); ok {
					followSeatRename(ctx, store, configFile, role, name, renamed, known, stdout, now)
					continue
				}
			}
			if restartingInPlace(agents, known, now) {
				continue
			}
		}
		alertUnreachableSeat(ctx, store, roles, role, name, known, matches, agents, stdout, now)
	}
}

func followSeatRename(ctx context.Context, store *db.Store, configFile string, role config.OrgRole, name, renamed string, known db.OrgSeatAgentIdentity, stdout io.Writer, now time.Time) {
	to := "agent:" + renamed
	if err := config.RebindOrgSeatPane(config.Paths{ConfigFile: configFile}, role.Name, role.Pane, to); err != nil {
		if errors.Is(err, config.ErrOrgSeatBindingChanged) {
			// An operator changed or removed the seat meanwhile: theirs wins;
			// the next tick works from the new config.
			writeLine(stdout, "org seat %s rename not followed: %v", role.Name, err)
			return
		}
		writeLine(stdout, "org seat %s rebind to %s failed: %v", role.Name, to, err)
		return
	}
	if err := store.RecordOrgSeatAgentIdentity(ctx, role.Name, renamed, known.PaneID, known.Session, known.SessionLocalFile, now); err != nil {
		writeLine(stdout, "org seat %s identity record failed: %v", role.Name, err)
	}
	writeLine(stdout, "org seat %s followed its agent renamed %s -> %s (pane %s, same session)", role.Name, name, renamed, known.PaneID)
	if lead := strings.TrimSpace(role.Parent); lead != "" {
		if _, err := store.CreateMessage(ctx, db.Message{Sender: db.MessageSystemSender, Recipient: lead, Body: fmt.Sprintf(
			"gitmoot: the Herdr agent of seat %s was renamed from %q to %q (same pane %s and session). The seat's org config binding now reads %s; queued messages are delivered to it. No action needed.",
			role.Name, name, renamed, known.PaneID, to)}); err != nil {
			writeLine(stdout, "org seat %s rename notice to %s failed: %v", role.Name, lead, err)
		}
	}
}

func alertUnreachableSeat(ctx context.Context, store *db.Store, roles []config.OrgRole, role config.OrgRole, name string, known db.OrgSeatAgentIdentity, matchesBinding bool, agents []org.LiveAgent, stdout io.Writer, now time.Time) {
	lead := strings.TrimSpace(role.Parent)
	if lead == "" {
		return
	}
	where := "gitmoot has no record of where it last ran"
	if matchesBinding && known.PaneID != "" {
		occupant := "no agent runs there now"
		for _, agent := range agents {
			if agent.PaneID == known.PaneID {
				occupant = fmt.Sprintf("agent %q runs there now, not provably the same agent", agent.Name)
				break
			}
		}
		where = fmt.Sprintf("it last ran in pane %s; %s", known.PaneID, occupant)
	}
	body := fmt.Sprintf(
		"gitmoot: seat %s is unreachable: no live agent is named %q (its binding); %s. Messages to %s are queued until it is rebound: gitmoot org seat bind --name %s --agent NAME.",
		role.Name, name, where, role.Name, role.Name)
	reportUnreachableSeat(ctx, store, roles, role, lead, body, stdout, now)
}

// alertUnavailableSeat tells the seat's parent, once per binding, that Herdr
// lists the seat's agent but nothing runs in its pane (#2554).
func alertUnavailableSeat(ctx context.Context, store *db.Store, roles []config.OrgRole, role config.OrgRole, detail string, stdout io.Writer, now time.Time) {
	lead := strings.TrimSpace(role.Parent)
	if lead == "" {
		return
	}
	body := fmt.Sprintf(
		"gitmoot: seat %s is unreachable: %s. Messages to %s are queued until its agent runs again; resume its session in a pane under the same name.",
		role.Name, detail, role.Name)
	reportUnreachableSeat(ctx, store, roles, role, lead, body, stdout, now)
}

// seatEscalateAfter is how long after the notice to its parent a seat that is
// still unreachable is also reported to the top seat: a parent may be unable
// to restart it.
const seatEscalateAfter = 10 * time.Minute

// reportUnreachableSeat sends body to the seat's parent once per binding, and
// a copy to the top seat when the seat is still unreachable seatEscalateAfter
// later.
func reportUnreachableSeat(ctx context.Context, store *db.Store, roles []config.OrgRole, role config.OrgRole, lead, body string, stdout io.Writer, now time.Time) {
	binding := strings.TrimSpace(role.Pane)
	sent, err := store.AlertOrgSeatUnreachableOnce(ctx, role.Name, binding, lead, body, now)
	if err != nil {
		writeLine(stdout, "org seat %s unreachable notice to %s failed (retried next tick): %v", role.Name, lead, err)
		return
	}
	top := topAgentSeat(roles, role)
	if sent || top == "" || strings.EqualFold(top, lead) {
		return
	}
	body += fmt.Sprintf(" Its parent %s was told at least %d minutes ago.", lead, int(seatEscalateAfter.Minutes()))
	if _, err := store.EscalateOrgSeatUnreachableOnce(ctx, role.Name, binding, top, body, seatEscalateAfter, now); err != nil {
		writeLine(stdout, "org seat %s unreachable copy to %s failed (retried next tick): %v", role.Name, top, err)
	}
}

// topAgentSeat returns the highest ancestor of role that is an agent seat, not
// the human owner, or "" when it has none.
func topAgentSeat(roles []config.OrgRole, role config.OrgRole) string {
	byName := make(map[string]config.OrgRole, len(roles))
	for _, candidate := range roles {
		byName[strings.ToLower(candidate.Name)] = candidate
	}
	top := ""
	// The count bounds the walk.
	for range roles {
		parent, ok := byName[strings.ToLower(strings.TrimSpace(role.Parent))]
		if !ok || humanOwnerRole(parent) {
			break
		}
		top, role = parent.Name, parent
	}
	return top
}

// seatRestartGrace is how long after its last resolution a seat may sit in an
// in-place restart before its parent is told it is unreachable (#2546).
// `herdr agent restart` keeps the pane and session but drops the name until
// the agent is detected again and renamed; messages only queue meanwhile.
const seatRestartGrace = 5 * time.Minute

// seatGoneGrace replaces seatRestartGrace while no agent at all runs in the
// seat's pane. At one-minute ticks the parent is told on the second tick in a
// row that finds the pane without an agent; just under two minutes, so a tick
// that comes a little early still counts.
const seatGoneGrace = 110 * time.Second

// seatDegradedGrace is how long after its last resolution a seat whose machine
// Herdr reports "degraded" stays unreported (#2777). Herdr calls a machine
// degraded after one or two missed 5-second federation polls and unreachable
// after three; a home-network blip or a load spike clears on the next poll.
// Measured from the last resolution at one-minute ticks, three minutes means
// the machine stayed degraded across at least two consecutive ticks.
const seatDegradedGrace = 3 * time.Minute

// degradedWithinGrace reports whether the seat resolved within
// seatDegradedGrace. No record, or one that cannot be read, is no evidence the
// seat was reachable recently, so the parent is told.
func degradedWithinGrace(ctx context.Context, store *db.Store, role string, stdout io.Writer, now time.Time) bool {
	known, found, err := store.GetOrgSeatAgentIdentity(ctx, role)
	if err != nil {
		writeLine(stdout, "org seat %s identity read failed: %v", role, err)
		return false
	}
	if !found {
		return false
	}
	resolvedAt, err := time.Parse(time.RFC3339Nano, known.ObservedAt)
	return err == nil && now.Sub(resolvedAt) < seatDegradedGrace
}

// restartingInPlace reports whether the recorded pane looks like an in-place
// restart still inside its grace period: either no agent is in it yet
// (seatGoneGrace), or only an unnamed one whose session is the recorded one or
// not yet reported (seatRestartGrace). A named or different-session occupant is never a restart.
func restartingInPlace(agents []org.LiveAgent, known db.OrgSeatAgentIdentity, now time.Time) bool {
	if strings.TrimSpace(known.PaneID) == "" || strings.TrimSpace(known.Session) == "" {
		return false
	}
	resolvedAt, err := time.Parse(time.RFC3339Nano, known.ObservedAt)
	if err != nil {
		return false
	}
	grace := seatGoneGrace
	for _, agent := range agents {
		if agent.PaneID != known.PaneID {
			continue
		}
		grace = seatRestartGrace
		if strings.TrimSpace(agent.Name) != "" {
			return false
		}
		if session := strings.TrimSpace(agent.Session); session != "" && session != known.Session {
			return false
		}
	}
	return now.Sub(resolvedAt) < grace
}

// renamedSeatAgent returns the new name of the recorded agent when exactly one
// live agent has its pane and session and that name resolves uniquely. agents
// is the provider's full list: uniqueness counts unrestored agents too, as
// the binding resolver does (#2811), while only a live agent can match.
func renamedSeatAgent(agents []org.LiveAgent, known db.OrgSeatAgentIdentity) (string, bool) {
	if strings.TrimSpace(known.Session) == "" || strings.TrimSpace(known.PaneID) == "" {
		return "", false
	}
	match := ""
	for _, agent := range agents {
		if !agent.Unrestored && agent.PaneID == known.PaneID && agent.Session == known.Session {
			if match != "" {
				return "", false
			}
			match = agent.Name
		}
	}
	if strings.TrimSpace(match) == "" || match == known.AgentName {
		return "", false
	}
	named := 0
	for _, agent := range agents {
		if agent.Name == match {
			named++
		}
	}
	return match, named == 1
}

// restoredLiveAgents is the provider's agents without those whose pane Herdr
// failed to restore: the agents actually running.
func restoredLiveAgents(agents []org.LiveAgent) []org.LiveAgent {
	restored := make([]org.LiveAgent, 0, len(agents))
	for _, agent := range agents {
		if !agent.Unrestored {
			restored = append(restored, agent)
		}
	}
	return restored
}
