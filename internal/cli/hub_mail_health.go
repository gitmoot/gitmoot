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

// hubMailStall describes a stall that a machine without an open notice has to
// be reported for, or is "". A silence before watchStart does not count: the
// hub was down and no client could ask.
func hubMailStall(machine db.HubMailMachine, watchStart, now time.Time) string {
	last := hubMailLastClaim(machine)
	if now.Sub(laterTime(last, watchStart)) > hubMailStallAfter {
		return fmt.Sprintf("its gitmoot client has not asked for mail since %s", last.UTC().Format("2006-01-02 15:04Z"))
	}
	for _, role := range machine.Roles {
		if hubMailRefusing(role) {
			return fmt.Sprintf("its gitmoot client asks for mail but has handed back every message to %s since %s; its reason: %s",
				role.Role, role.RefusingSince.UTC().Format("2006-01-02 15:04Z"), role.RefusingReason)
		}
	}
	return ""
}

// hubMailRefusing reports a run of refusals longer than hubMailStallAfter. It
// is measured between two real refusals and only a delivery ends it, so time
// in which nothing was offered or the operator held the mail proves nothing.
func hubMailRefusing(role db.HubMailRole) bool {
	return role.RefusedAt.Sub(role.RefusingSince) > hubMailStallAfter
}

// hubMailRecovered reports whether a reported machine is well again: its
// client asks for mail and has not just refused any.
func hubMailRecovered(machine db.HubMailMachine, now time.Time) bool {
	for _, role := range machine.Roles {
		if hubMailRefusing(role) || now.Sub(role.RefusedAt) <= hubMailStallAfter {
			return false
		}
	}
	return now.Sub(hubMailLastClaim(machine)) <= hubMailStallAfter
}

func hubMailLastClaim(machine db.HubMailMachine) time.Time {
	var last time.Time
	for _, role := range machine.Roles {
		last = laterTime(last, role.LastClaimAt)
	}
	return last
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
		stall := ""
		if !machine.Reported {
			if stall = hubMailStall(machine, watchStart, now); stall == "" {
				continue
			}
		} else if !hubMailRecovered(machine, now) {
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
		body := fmt.Sprintf("Mail delivery to the machine %s (%s) works again.", machine.Name, strings.Join(roles, ", "))
		if stall != "" {
			body = fmt.Sprintf("Mail delivery to the machine %s (%s) has stopped: %s. Messages to it wait in the queue. "+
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
