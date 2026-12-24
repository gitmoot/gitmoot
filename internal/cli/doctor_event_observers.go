package cli

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/doctor"
)

// wakeTargetRoleProducer groups source families for observer diagnostics.
// Durable event decoding replays these sources; it does not add a new family.
type wakeTargetRoleProducer struct {
	File     string
	Function string
	Kinds    func() []string
}

var wakeTargetRoleProducers = []wakeTargetRoleProducer{
	{
		File:     "internal/cli/blocked_since.go",
		Function: "buildDirectiveNudgeEvent",
		Kinds:    directiveNudgeDirectedKinds,
	},
	{
		File:     "internal/cli/blocked_since.go",
		Function: "buildDirectiveEscalationEvent",
		Kinds:    directiveEscalationDirectedKinds,
	},
	{
		// #1979: the same escalation route as the ladder's terminal escalation,
		// taken when a completion nag would otherwise interrupt a working seat.
		File:     "internal/cli/blocked_since.go",
		Function: "buildDirectiveWorkingEscalationEvent",
		Kinds:    directiveEscalationDirectedKinds,
	},
	{
		File:     "internal/cli/event_rule_sink.go",
		Function: "addressBlockedEvent",
		Kinds:    blockedWakeDirectedKinds,
	},
	{
		File:     "internal/cli/event_sink.go",
		Function: "emitDaemonTerminalEvent",
		Kinds:    daemonTerminalWakeDirectedKinds,
	},
	{
		File:     "internal/cli/blocked_since.go",
		Function: "emitInputPendingEpisode",
		Kinds:    inputPendingDirectedKinds,
	},
	{
		File:     "internal/cli/reply_wake_outbox.go",
		Function: "wakeOutboxEvent",
		Kinds:    wakeOutboxDirectedKinds,
	},
	{
		File:     "internal/daemon/task_disposal.go",
		Function: "strandTask",
		Kinds:    taskDisposalDirectedKinds,
	},
	{
		File:     "internal/workflow/engine_types.go",
		Function: "mailbox",
		Kinds:    engineTerminalWakeDirectedKinds,
	},
}

func directiveNudgeDirectedKinds() []string {
	return []string{db.WakeOutboxKindDirective}
}

func directiveEscalationDirectedKinds() []string {
	return []string{db.WakeOutboxKindEscalation}
}

func blockedWakeDirectedKinds() []string {
	return []string{db.WakeOutboxKindBlocked}
}

func engineTerminalWakeDirectedKinds() []string {
	return []string{"job-terminal", eventRuleKindReviewVerdict, db.WakeOutboxKindBlocked}
}

func inputPendingDirectedKinds() []string {
	return []string{"pane_input_pending"}
}

func taskDisposalDirectedKinds() []string {
	return []string{db.WakeOutboxKindEscalation}
}

func wakeTargetRoleKinds() []string {
	kindSet := make(map[string]struct{})
	for _, producer := range wakeTargetRoleProducers {
		for _, rawKind := range producer.Kinds() {
			kind := strings.ToLower(strings.TrimSpace(rawKind))
			if kind != "" {
				kindSet[kind] = struct{}{}
			}
		}
	}
	kinds := make([]string, 0, len(kindSet))
	for kind := range kindSet {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	return kinds
}

func eventObserverDoctorCheck(paths config.Paths) (doctor.Check, bool) {
	if strings.TrimSpace(paths.Database) == "" {
		return unreadableEventObserverCheck("database path is empty"), true
	}
	store, err := db.OpenReadOnly(paths.Database)
	if err != nil {
		return unreadableEventObserverCheck(fmt.Sprintf("open event rule store: %v", err)), true
	}
	defer store.Close()
	rules, err := store.ListEventRules(context.Background())
	if err != nil {
		return unreadableEventObserverCheck(fmt.Sprintf("list event rules: %v", err)), true
	}
	return buildEventObserverDoctorCheck(rules)
}

func unreadableEventObserverCheck(detail string) doctor.Check {
	return doctor.Check{
		Name:     "event observers",
		Required: false,
		Detail:   "observer coverage unverified: " + detail,
	}
}

// buildEventObserverDoctorCheck stays silent only when every event kind with a
// registered addressee producer has at least one enabled observer rule. An
// empty rule set therefore warns rather than vacuously reading as safe.
func buildEventObserverDoctorCheck(rules []db.EventRule) (doctor.Check, bool) {
	covered := make(map[string]bool)
	for _, rule := range rules {
		if rule.Enabled && rule.Scope == db.EventRuleScopeObserver {
			covered[strings.ToLower(strings.TrimSpace(rule.OnKind))] = true
		}
	}
	kinds := wakeTargetRoleKinds()
	missing := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		if !covered[kind] {
			missing = append(missing, kind)
		}
	}
	if len(missing) == 0 {
		return doctor.Check{}, false
	}
	return doctor.Check{
		Name:     "event observers",
		Required: false,
		Detail: fmt.Sprintf(
			"directed event kind(s) have no enabled observer-scoped rule: %s — run: gitmoot org events rule set-scope <id> observer",
			strings.Join(missing, ", "),
		),
	}, true
}

const orgEventRulesDoctorCheckName = "org event rules"

// orgEventRulesDoctorCheck reports configured org roles that lack an enabled
// wake rule for any org event kind emitted through the wake outbox (#1373,
// #1363). The root owner role (orgChartRootRole) is deliberately exempt: owner
// wakes are delivered via Herdr Gram / coordinator sweep rather than per-role
// pane event rules (see owner_gram.go and reply_wake_outbox.go).
func orgEventRulesDoctorCheck(paths config.Paths) (doctor.Check, bool) {
	cfg, err := config.LoadOrg(paths)
	if err != nil {
		return doctor.Check{
			Name:     orgEventRulesDoctorCheckName,
			Required: false,
			Detail:   "org event rule coverage unverified: load org registry: " + err.Error(),
		}, true
	}
	if !cfg.Enabled() {
		return doctor.Check{}, false
	}
	if strings.TrimSpace(paths.Database) == "" {
		return doctor.Check{
			Name:     orgEventRulesDoctorCheckName,
			Required: false,
			Detail:   "org event rule coverage unverified: database path is empty",
		}, true
	}
	store, err := db.OpenReadOnly(paths.Database)
	if err != nil {
		return doctor.Check{
			Name:     orgEventRulesDoctorCheckName,
			Required: false,
			Detail:   fmt.Sprintf("org event rule coverage unverified: open event rule store: %v", err),
		}, true
	}
	defer store.Close()
	rules, err := store.ListEventRules(context.Background())
	if err != nil {
		return doctor.Check{
			Name:     orgEventRulesDoctorCheckName,
			Required: false,
			Detail:   fmt.Sprintf("org event rule coverage unverified: list event rules: %v", err),
		}, true
	}
	roles := loadOrgRoster(context.Background(), store, cfg).Nudgeable()
	return buildOrgEventRulesDoctorCheck(roles, rules)
}

func buildOrgEventRulesDoctorCheck(roles []config.OrgRole, rules []db.EventRule) (doctor.Check, bool) {
	kinds := wakeOutboxDirectedKinds()
	if len(roles) == 0 || len(kinds) == 0 {
		return doctor.Check{}, false
	}
	covered := make(map[string]map[string]bool)
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(rule.WakeRole))
		kind := strings.ToLower(strings.TrimSpace(rule.OnKind))
		if role == "" || kind == "" {
			continue
		}
		if covered[role] == nil {
			covered[role] = make(map[string]bool)
		}
		covered[role][kind] = true
	}
	roleNames := make([]string, 0, len(roles))
	for _, role := range roles {
		name := strings.ToLower(strings.TrimSpace(role.Name))
		// The owner role is exempt: owner wakes route through Herdr Gram /
		// coordinator sweep rather than per-role pane event rules.
		if name == "" || name == orgChartRootRole {
			continue
		}
		roleNames = append(roleNames, name)
	}
	sort.Strings(roleNames)
	var missingParts []string
	for _, role := range roleNames {
		var missingKinds []string
		for _, kind := range kinds {
			if !wakeKindDeliversWithoutRule(kind) && !covered[role][kind] {
				missingKinds = append(missingKinds, kind)
			}
		}
		if len(missingKinds) > 0 {
			missingParts = append(missingParts, fmt.Sprintf("%s (%s)", role, strings.Join(missingKinds, ", ")))
		}
	}
	if len(missingParts) == 0 {
		return doctor.Check{}, false
	}
	return doctor.Check{
		Name:     orgEventRulesDoctorCheckName,
		Required: false,
		Detail: fmt.Sprintf(
			"org role(s) missing enabled wake rule(s) (owner exempt: delivered via Gram): %s — run: gitmoot org events rule add --on <kind> --wake <role>",
			strings.Join(missingParts, "; "),
		),
	}, true
}

const orgDirectiveDoneTTLDoctorCheckName = "org directive_done_ttl"

// orgDirectiveDoneTTLDoctorCheck warns in one line when [org].directive_ack_ttl
// is configured while [org].directive_done_ttl is unset, since an unset
// directive_done_ttl means completion reminders are off (#1387). Setting
// directive_done_ttl = "0s" explicitly silences the warning.
func orgDirectiveDoneTTLDoctorCheck(paths config.Paths) (doctor.Check, bool) {
	cfg, err := config.LoadOrg(paths)
	if err != nil || !cfg.Enabled() {
		return doctor.Check{}, false
	}
	return buildOrgDirectiveDoneTTLDoctorCheck(cfg)
}

func buildOrgDirectiveDoneTTLDoctorCheck(cfg config.OrgConfig) (doctor.Check, bool) {
	if !cfg.DirectiveAckTTLSet() || cfg.DirectiveDoneTTLSet() {
		return doctor.Check{}, false
	}
	return doctor.Check{
		Name:     orgDirectiveDoneTTLDoctorCheckName,
		Required: false,
		Detail:   "directive completion reminder is off ([org].directive_ack_ttl is set, [org].directive_done_ttl is unset); set directive_done_ttl to enable or \"0s\" to keep off",
	}, true
}
