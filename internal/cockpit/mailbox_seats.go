package cockpit

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
)

// MailboxSeats consults the server that supplied the snapshot, never the
// daemon's inherited socket. The name in sync input is not proof of a seat.
func MailboxSeats(ctx context.Context, socket string, roles []config.OrgRole) (map[string]string, error) {
	var local []config.OrgRole
	labels := false
	for _, r := range roles {
		binding := strings.TrimSpace(r.Pane)
		if _, _, remote := RemoteBinding(binding); remote || binding == "" {
			continue
		}
		local = append(local, r)
		if !AgentBinding(binding) {
			labels = true
		}
	}
	if len(local) == 0 {
		return nil, nil
	}
	p := newHerdrOrgProvider(newExecRunner("herdr", "HERDR_SOCKET_PATH="+socket), local, time.Now)
	snapshot := p.AgentSnapshot
	if labels {
		snapshot = p.Snapshot
	}
	live, err := snapshot(ctx)
	if err != nil {
		return nil, err
	}
	seats := make(map[string]string)
	for role, b := range live.PaneBindings {
		if b.Ambiguous {
			return nil, fmt.Errorf("ambiguous pane for seat %s", role)
		}
		if b.PaneID == "" {
			continue
		}
		if seats[b.PaneID] != "" {
			return nil, fmt.Errorf("multiple seats for pane %s", b.PaneID)
		}
		seats[b.PaneID] = role
	}
	return seats, nil
}
