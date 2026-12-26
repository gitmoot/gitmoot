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
// hand every message back, before the role is reported (#3347, #3370).
const hubMailStallAfter = 15 * time.Minute

// hubMailWatchStart is when this process began to listen: clients cannot ask
// while the hub is down, so a silence is counted from here at the earliest.
var hubMailWatchStart = time.Now()

func hubMailRoleStall(role db.HubMailRole, watchStart, now time.Time) string {
	if now.Sub(laterTime(role.LastClaimAt, watchStart)) > hubMailStallAfter {
		return fmt.Sprintf("%s has not asked for mail since %s", role.Role, role.LastClaimAt.UTC().Format("2006-01-02 15:04Z"))
	}
	if role.RefusalStalled(hubMailStallAfter) {
		return fmt.Sprintf("%s asks for mail but has handed back every message since %s (reason: %s)",
			role.Role, role.RefusingSince.UTC().Format("2006-01-02 15:04Z"), role.RefusingReason)
	}
	return ""
}

// hubMailRoleRecovered reports whether a reported role is well again: it asked
// within hubMailStallAfter and has no open refusal run (RefusingSince is zero,
// so a delivery ended it).
func hubMailRoleRecovered(role db.HubMailRole, now time.Time) bool {
	return role.RefusingSince.IsZero() && now.Sub(role.LastClaimAt) <= hubMailStallAfter
}

// noticeStalledHubMail reports each role on a machine that stopped delivering
// mail once, whatever number of messages wait for it, and once more when it is
// over. Roles on the same machine that change state in one pass are named in
// one message. The parents of the named roles and [org] held_wake_watcher are
// told. A failure is logged and leaves the notice owed to the next pass.
func noticeStalledHubMail(ctx context.Context, store *db.Store, resolve replyWakeDeliveryResolver, watchStart, now time.Time) {
	machines, err := store.ListHubMailMachines(ctx)
	if err != nil {
		slog.Warn("machine mail check failed", "error", err)
		return
	}
	var org *config.OrgConfig
	loadOrg := func() (config.OrgConfig, bool) {
		if org != nil {
			return *org, true
		}
		loaded, err := hubMailOrg(ctx, resolve)
		if err != nil {
			slog.Warn("machine mail notice: load org registry", "error", err)
			return config.OrgConfig{}, false
		}
		org = &loaded
		return *org, true
	}
	for _, machine := range machines {
		var stalled, reasons, recovered []string
		for _, role := range machine.Roles {
			if !role.Reported {
				if reason := hubMailRoleStall(role, watchStart, now); reason != "" {
					stalled = append(stalled, role.Role)
					reasons = append(reasons, reason)
				}
			} else if hubMailRoleRecovered(role, now) {
				recovered = append(recovered, role.Role)
			}
		}
		if len(stalled) > 0 {
			orgCfg, ok := loadOrg()
			if !ok {
				return
			}
			stall := strings.Join(reasons, "; ")
			body := fmt.Sprintf("Mail delivery to the machine %s has stopped for %s: %s. Messages to them wait in the queue. "+
				"Check `gitmoot client deliver` and the omp session on that machine; an omp session loads an updated add-on only when it is restarted. "+
				"This is reported once; one more notice follows when it works again.",
				machine.Name, strings.Join(stalled, ", "), stall)
			recipients := hubMailNoticeRecipients(orgCfg, stalled)
			sent, err := store.SendHubMailNotice(ctx, machine.ID, stalled, true, recipients, body, now)
			if err != nil {
				slog.Warn("machine mail notice failed", "machine", machine.Name, "error", err)
			} else if sent {
				slog.Warn("machine mail state changed", "machine", machine.Name, "stall", stall, "told", recipients)
			}
		}
		if len(recovered) > 0 {
			orgCfg, ok := loadOrg()
			if !ok {
				return
			}
			body := fmt.Sprintf("Mail delivery to the machine %s (%s) works again.", machine.Name, strings.Join(recovered, ", "))
			recipients := hubMailNoticeRecipients(orgCfg, recovered)
			sent, err := store.SendHubMailNotice(ctx, machine.ID, recovered, false, recipients, body, now)
			if err != nil {
				slog.Warn("machine mail notice failed", "machine", machine.Name, "error", err)
			} else if sent {
				slog.Warn("machine mail state changed", "machine", machine.Name, "recovered", recovered, "told", recipients)
			}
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

// hubMailNoticeRecipients names the registered roles to tell about roles,
// without these themselves: a notice about their own mail is no use to them.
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
