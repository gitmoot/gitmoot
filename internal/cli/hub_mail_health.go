package cli

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

// hubMailStallAfter is how long a machine's mail client may stay silent, or
// hand every message back, before the machine is reported (#3347).
const hubMailStallAfter = 15 * time.Minute

// hubMailWatchStart is when this process began to listen: clients cannot ask
// while the hub is down, so a silence is counted from here at the earliest.
var hubMailWatchStart = time.Now()

// hubMailRefusal is the reason to count against a client that deferred a
// message, or "" when the message waits for the operator or a running turn.
func hubMailRefusal(reason string) string {
	word, _, _ := strings.Cut(reason, " ")
	switch word {
	case "operator_active", "draft", "busy":
		return ""
	}
	return reason
}

// hubMailStall describes what is wrong with a machine's mail, or is "".
func hubMailStall(machine db.HubMailMachine, watchStart, now time.Time) string {
	last := watchStart
	for _, role := range machine.Roles {
		if role.LastClaimAt.After(last) {
			last = role.LastClaimAt
		}
	}
	if now.Sub(last) > hubMailStallAfter {
		return fmt.Sprintf("its gitmoot client has not asked for mail since %s", last.UTC().Format("2006-01-02 15:04Z"))
	}
	for _, role := range machine.Roles {
		if !role.RefusingSince.IsZero() && now.Sub(role.RefusingSince) > hubMailStallAfter {
			return fmt.Sprintf("its gitmoot client asks for mail but has handed back every message to %s since %s; its reason: %s",
				role.Role, role.RefusingSince.UTC().Format("2006-01-02 15:04Z"), role.RefusingReason)
		}
	}
	return ""
}

// noticeStalledHubMail reports a machine that stopped delivering mail once,
// whatever number of messages wait for it, and once more when it is over. The
// parents of its roles and [org] held_wake_watcher are told. A failure is
// logged and leaves the notice owed to the next pass.
func noticeStalledHubMail(ctx context.Context, store *db.Store, resolve replyWakeDeliveryResolver, watchStart, now time.Time) {
	machines, err := store.ListHubMailMachines(ctx)
	if err != nil {
		slog.Warn("machine mail check failed", "error", err)
		return
	}
	var org *config.OrgConfig
	for _, machine := range machines {
		stall := hubMailStall(machine, watchStart, now)
		if (stall != "") == machine.Reported {
			continue
		}
		if org == nil {
			loaded, err := hubMailOrg(ctx, resolve)
			if err != nil {
				slog.Warn("machine mail notice: load org registry", "error", err)
				return
			}
			org = &loaded
		}
		roles := make([]string, len(machine.Roles))
		for index, role := range machine.Roles {
			roles[index] = role.Role
		}
		body := fmt.Sprintf("Mail to the machine %s (%s) is delivered again.", machine.Name, strings.Join(roles, ", "))
		if stall != "" {
			body = fmt.Sprintf("Mail to the machine %s (%s) is not being delivered: %s. Messages stay queued. "+
				"Check `gitmoot client deliver` and the omp session on that machine; an omp session loads an updated add-on only when it is restarted. "+
				"This is reported once; one more notice follows when it works again.",
				machine.Name, strings.Join(roles, ", "), stall)
		}
		recipients := hubMailNoticeRecipients(*org, roles)
		sent, err := store.SendHubMailNotice(ctx, machine.ID, stall != "", recipients, body, now)
		if err != nil {
			slog.Warn("machine mail notice failed", "machine", machine.Name, "error", err)
			continue
		}
		if sent {
			slog.Warn("machine mail state changed", "machine", machine.Name, "stall", stall, "told", recipients)
		}
	}
}

func hubMailOrg(ctx context.Context, resolve replyWakeDeliveryResolver) (config.OrgConfig, error) {
	if resolve == nil {
		return config.OrgConfig{}, fmt.Errorf("no delivery resolver")
	}
	delivery, err := resolve(ctx)
	if err != nil {
		return config.OrgConfig{}, err
	}
	if delivery.loadOrg == nil {
		return config.OrgConfig{}, fmt.Errorf("no org registry")
	}
	return delivery.loadOrg()
}

// hubMailNoticeRecipients names the registered roles to tell, without the
// machine's own roles: their mail is what is stuck.
func hubMailNoticeRecipients(org config.OrgConfig, roles []string) []string {
	skip := make(map[string]bool)
	for _, role := range roles {
		skip[strings.ToLower(role)] = true
	}
	candidates := make([]string, 0, len(roles)+1)
	for _, name := range roles {
		if role, ok := org.Role(name); ok {
			candidates = append(candidates, role.Parent)
		}
	}
	var recipients []string
	for _, name := range append(candidates, org.HeldWakeWatcher()) {
		role, ok := org.Role(name)
		if !ok || skip[strings.ToLower(role.Name)] {
			continue
		}
		skip[strings.ToLower(role.Name)] = true
		recipients = append(recipients, role.Name)
	}
	return recipients
}
