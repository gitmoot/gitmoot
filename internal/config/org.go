package config

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gitmoot/gitmoot/internal/orgrole"
)

// DefaultNotificationStaleAfter is how long a notification may stay pending
// before the dashboard, `gitmoot doctor` and `gitmoot daemon status` flag it
// as waiting too long. Configurable through [org].notification_stale_after.
const DefaultNotificationStaleAfter = 30 * time.Minute

// DefaultWakeCoalesceWindow is how long routine messages to a coordinator wait
// so that they arrive together as one wake (#3239). Configurable through
// [org].wake_coalesce_window and per role.
// It must be shorter than notification_stale_after, so that a held routine
// message is delivered before it is flagged as waiting too long.
const DefaultWakeCoalesceWindow = 10 * time.Minute

// DefaultFYIMaxWait is how long a message marked --fyi waits at most for the
// recipient's next turn. Configurable through [org].fyi_max_wait; "0s" turns
// the waiting off, so that such a message is ordinary mail.
const DefaultFYIMaxWait = 2 * time.Hour

// maxFYIMaxWait caps [org].fyi_max_wait so --fyi mail cannot be held for days
// by misconfiguration; an idle seat still gets it within half a day.
const maxFYIMaxWait = 12 * time.Hour

// OrgRole is one role in the local organization registry. MergeRule is enforced
// for explicit /gitmoot merge commands and advisory on other paths.
type OrgRole struct {
	Name        string
	DisplayName string
	Parent      string
	Scope       []string
	MergeRule   string
	Model       string
	// Pane optionally binds this role to a Herdr pane for live presence and
	// event-rule wakes.
	Pane         string
	RecycleAfter time.Duration
	// WakeCoalesceWindow is the role's own wake_coalesce_window, which wins
	// over the [org] one when WakeCoalesceWindowSet: "0s" opts the role out,
	// and a positive value opts in a role that coordinates nobody.
	WakeCoalesceWindow    time.Duration
	WakeCoalesceWindowSet bool
}

// OrgConfig is the local organization registry. Its fields stay private so the
// loader remains the single place that establishes its invariants.
type OrgConfig struct {
	enforce                string
	recycleAfter           time.Duration
	recycleEnforce         string
	directiveAckTTL        time.Duration
	directiveAckTTLSet     bool
	directiveDoneTTL       time.Duration
	directiveDoneTTLSet    bool
	directiveMaxNudges     int
	notificationStaleAfter time.Duration
	notificationRecipients recipientTable
	prStallRecipients      recipientTable
	heldWakeWatcher        string
	wakeCoalesceWindow     time.Duration
	wakeCoalesceWindowSet  bool
	fyiMaxWait             time.Duration
	fyiMaxWaitSet          bool
	maxWorkingAgents       int
	roles                  map[string]OrgRole
}

func (c OrgConfig) Enabled() bool { return len(c.roles) > 0 }

// NotificationRecipient is an opt-in preference, not an owner or a grant.
// The caller must intersect it with the current tied claimants.
func (c OrgConfig) NotificationRecipient(repo string) string {
	return c.notificationRecipients.get(repo)
}

// NotificationRepositories lists declarations for org validate. Bad routing
// data disables the table, not the registry used by permission checks.
func (c OrgConfig) NotificationRepositories() ([]string, error) {
	return c.notificationRecipients.repositories()
}

// PRStallRecipient selects only an unattributed PR reminder. The sink checks
// live exact scope; this declaration is not evidence of ownership.
func (c OrgConfig) PRStallRecipient(repo string) string {
	return c.prStallRecipients.get(repo)
}

// PRStallRepositories lists PR reminder declarations for org validate.
func (c OrgConfig) PRStallRepositories() ([]string, error) {
	return c.prStallRecipients.repositories()
}

// Each table fails independently. A typo in one must not disable the other.
type recipientTable struct {
	section string
	roles   map[string]string
	err     error
}

func (t recipientTable) get(repo string) string {
	if t.err != nil {
		return ""
	}
	return t.roles[strings.ToLower(strings.TrimSpace(repo))]
}

func (t recipientTable) repositories() ([]string, error) {
	if t.err != nil {
		return nil, t.err
	}
	var repos []string
	for repo := range t.roles {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	return repos, nil
}

func (t *recipientTable) add(line string) error {
	key, value, ok := strings.Cut(line, "=")
	raw, keyErr := parseOrgTOMLString(key)
	repo, scopeErr := normalizeOrgScope(raw)
	role, valueErr := parseOrgTOMLString(value)
	role = strings.ToLower(role)
	if !ok || keyErr != nil || valueErr != nil || scopeErr != nil || strings.Contains(repo, "*") || !orgrole.Valid(role) {
		return fmt.Errorf(`[%s]: invalid key or role for %q; expected "owner/repo" = "role"`, t.section, strings.TrimSpace(key))
	}
	if _, exists := t.roles[repo]; exists {
		return fmt.Errorf("[%s]: duplicate repository %q", t.section, repo)
	}
	t.roles[repo] = role
	return nil
}

func (c OrgConfig) Enforce() string {
	if c.enforce == "" {
		return "block"
	}
	return c.enforce
}

func (c OrgConfig) Role(name string) (OrgRole, bool) {
	r, ok := c.roles[strings.ToLower(strings.TrimSpace(name))]
	return r, ok
}

func (c OrgConfig) RecycleAfterFor(role string) time.Duration {
	if configured, ok := c.Role(role); ok && configured.RecycleAfter != 0 {
		return configured.RecycleAfter
	}
	return c.recycleAfter
}

func (c OrgConfig) RecycleEnforce() string {
	if c.recycleEnforce == "" {
		return "off"
	}
	return c.recycleEnforce
}

func (c OrgConfig) DirectiveAckTTL() time.Duration {
	if c.directiveAckTTL <= 0 {
		return 10 * time.Minute
	}
	return c.directiveAckTTL
}

// DirectiveAckTTLSet reports whether [org].directive_ack_ttl was explicitly set.
func (c OrgConfig) DirectiveAckTTLSet() bool {
	return c.directiveAckTTLSet
}

func (c OrgConfig) DirectiveDoneTTL() time.Duration {
	return c.directiveDoneTTL
}

// DirectiveDoneTTLSet reports whether [org].directive_done_ttl was explicitly
// set (including explicit "0s" to keep completion reminders off).
func (c OrgConfig) DirectiveDoneTTLSet() bool {
	return c.directiveDoneTTLSet
}

func (c OrgConfig) DirectiveMaxNudges() int {
	if c.directiveMaxNudges <= 0 {
		return 3
	}
	return c.directiveMaxNudges
}

// NotificationStaleAfter is how long a notification may stay pending before it
// is reported as waiting too long. Flagging is read-only: it never resends a
// notification or changes its delivery state.
func (c OrgConfig) NotificationStaleAfter() time.Duration {
	if c.notificationStaleAfter <= 0 {
		return DefaultNotificationStaleAfter
	}
	return c.notificationStaleAfter
}

// FYIMaxWaitFor is how long mail marked --fyi waits at most for role's next
// turn, or 0 when it is ordinary mail: the wait is off, or role is no agent
// (unknown, or the owner, whose mail goes out as Grams).
func (c OrgConfig) FYIMaxWaitFor(name string) time.Duration {
	role, ok := c.Role(name)
	if !ok || role.Parent == "" {
		return 0
	}
	return c.FYIMaxWait()
}

// FYIMaxWait is [org].fyi_max_wait, or its default.
func (c OrgConfig) FYIMaxWait() time.Duration {
	if c.fyiMaxWaitSet {
		return c.fyiMaxWait
	}
	return DefaultFYIMaxWait
}

// MaxWorkingAgents is [org].max_working_agents: above it, ordinary mail starts
// no further resting seat on this host. 0 (the default) is no limit.
func (c OrgConfig) MaxWorkingAgents() int { return c.maxWorkingAgents }

// WakeCoalesceWindowFor is how long routine messages to role wait before they
// are delivered together as one wake (#3239); 0 delivers them as they come.
// The role's own wake_coalesce_window wins. Otherwise a role that coordinates
// another role gets [org] wake_coalesce_window (default 10m), and every other
// role, including the owner (whose wakes go out as Grams), gets 0.
func (c OrgConfig) WakeCoalesceWindowFor(name string) time.Duration {
	role, ok := c.Role(name)
	if !ok {
		return 0
	}
	if role.WakeCoalesceWindowSet {
		return role.WakeCoalesceWindow
	}
	if role.Parent == "" || !c.coordinates(role.Name) {
		return 0
	}
	if c.wakeCoalesceWindowSet {
		return c.wakeCoalesceWindow
	}
	return DefaultWakeCoalesceWindow
}

// coordinates reports whether some role names name as its parent.
func (c OrgConfig) coordinates(name string) bool {
	for _, role := range c.roles {
		if strings.EqualFold(strings.TrimSpace(role.Parent), name) {
			return true
		}
	}
	return false
}

// HeldWakeWatcher is the role ([org] held_wake_watcher) that gets a copy of
// every held-message notice a sender gets (#3136), or "" for none.
func (c OrgConfig) HeldWakeWatcher() string {
	return c.heldWakeWatcher
}

// Ancestors returns name's parent chain, nearest parent first. The cycle guard
// keeps this safe for callers holding a manually constructed config too, even
// though LoadOrg rejects parent cycles.
func (c OrgConfig) Ancestors(name string) []string {
	seen := map[string]bool{}
	var out []string
	role, ok := c.Role(name)
	for ok && role.Parent != "" && !seen[role.Parent] {
		seen[role.Parent] = true
		out = append(out, role.Parent)
		role, ok = c.Role(role.Parent)
	}
	return out
}

func (c OrgConfig) Roots() []string {
	roots := make([]string, 0, len(c.roles))
	for name, role := range c.roles {
		if role.Parent == "" {
			roots = append(roots, name)
		}
	}
	sort.Strings(roots)
	return roots
}

// sortedRoles is deliberately unexported (#1635 / PR #1637 round 3): the only
// cross-package enumeration path is ResolveOrgRoster, so a consumer that
// bypasses lifecycle classification does not compile. See org_roster.go for
// the stated limits of this boundary.
func (c OrgConfig) sortedRoles() []OrgRole {
	names := make([]string, 0, len(c.roles))
	for name := range c.roles {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]OrgRole, 0, len(names))
	for _, name := range names {
		out = append(out, c.roles[name])
	}
	return out
}

func (c OrgConfig) Children(name string) []OrgRole {
	var children []OrgRole
	for _, role := range c.roles {
		if role.Parent == name {
			children = append(children, role)
		}
	}
	sort.Slice(children, func(i, j int) bool { return children[i].Name < children[j].Name })
	return children
}

func (c OrgConfig) Path(name string) []string {
	role, ok := c.Role(name)
	if !ok {
		return nil
	}
	path := []string{role.Name}
	visited := map[string]bool{role.Name: true}
	for role.Parent != "" {
		parent, ok := c.Role(role.Parent)
		if !ok {
			return nil
		}
		if visited[parent.Name] {
			break
		}
		visited[parent.Name] = true
		path = append(path, parent.Name)
		role = parent
	}
	for left, right := 0, len(path)-1; left < right; left, right = left+1, right-1 {
		path[left], path[right] = path[right], path[left]
	}
	return path
}

// LoadOrg reads the optional [org] registry. A missing file means org has not
// been configured; any other IO or parse error is intentionally returned so the
// enqueue resolver can fail closed.
func LoadOrg(paths Paths) (OrgConfig, error) {
	content, err := readConfigFile(paths.ConfigFile)
	if err != nil {
		if os.IsNotExist(err) {
			return OrgConfig{roles: map[string]OrgRole{}}, nil
		}
		return OrgConfig{}, err
	}
	return parseOrgContent([]byte(content))
}

func parseOrgContent(content []byte) (OrgConfig, error) {
	cfg := OrgConfig{roles: map[string]OrgRole{}}
	roleFields := map[string]map[string]bool{}
	seenOrgSection := false
	var recipients *recipientTable
	seenEnforce := false
	seenRecycleAfter := false
	seenRecycleEnforce := false
	seenDirectiveAckTTL := false
	seenDirectiveDoneTTL := false
	seenDirectiveMaxNudges := false
	seenNotificationStaleAfter := false
	seenHeldWakeWatcher := false
	seenWakeCoalesceWindow := false
	seenFYIMaxWait := false
	current := ""
	inOrg := false
	lines := strings.Split(string(content), "\n")
	for index := 0; index < len(lines); index++ {
		line := strings.TrimSpace(stripOrgConfigComment(lines[index]))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && !strings.HasSuffix(line, "]") {
			// Match the other narrowly-scoped config loaders: a typo in an
			// unrelated section must not make an absent org policy fail closed.
			inOrg, current = false, ""
			recipients = nil
			// Fail closed ONLY for a genuinely org-shaped header — "org" as a
			// complete token (end, a "." path separator, or a stray-space typo
			// of [org.roles...]) — so a typo in the registry cannot silently
			// disable the gate. Unrelated sections whose name merely starts with
			// "org" ([organization], [orgs], [org_settings]) stay tolerated: an
			// unrelated typo must not brick dispatch.
			body := strings.TrimSpace(strings.TrimPrefix(line, "["))
			if strings.HasPrefix(body, "org") && (len(body) == 3 || body[3] == '.' || unicode.IsSpace(rune(body[3]))) {
				return OrgConfig{}, fmt.Errorf("parse org section: missing closing ]")
			}
			continue
		}
		if header, isHeader := sectionHeader(line); isHeader {
			switch header {
			case "org.notification_recipients":
				recipients = &cfg.notificationRecipients
			case "org.pr_stall_recipients":
				recipients = &cfg.prStallRecipients
			default:
				recipients = nil
			}
			if recipients != nil {
				inOrg, current = false, ""
				if recipients.roles != nil {
					recipients.err = fmt.Errorf("duplicate [%s] section", header)
				} else {
					*recipients = recipientTable{section: header, roles: make(map[string]string)}
				}
				continue
			}
			name, role, ok, err := parseOrgSection(header)
			if err != nil {
				return OrgConfig{}, err
			}
			inOrg, current = name, role
			if inOrg && current == "" && ok {
				if seenOrgSection {
					return OrgConfig{}, fmt.Errorf("duplicate [org] section")
				}
				seenOrgSection = true
			}
			if current != "" && ok {
				if _, exists := cfg.roles[current]; exists {
					return OrgConfig{}, fmt.Errorf("org role %q: duplicate section", current)
				}
				cfg.roles[current] = OrgRole{Name: current}
				roleFields[current] = map[string]bool{}
			}
			continue
		}
		if recipients != nil {
			if recipients.err == nil {
				recipients.err = recipients.add(line)
			}
			continue
		}
		if !inOrg {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return OrgConfig{}, fmt.Errorf("parse [org]: expected key = value")
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if current == "" {
			// Recycle fields are binary-first: binaries predating this switch
			// fail closed on a config that uses either field.
			switch key {
			case "enforce":
				if seenEnforce {
					return OrgConfig{}, fmt.Errorf("duplicate [org].enforce")
				}
				seenEnforce = true
				v, err := parseOrgTOMLString(value)
				if err != nil {
					return OrgConfig{}, fmt.Errorf("parse [org].enforce: %w", err)
				}
				cfg.enforce = v
			case "recycle_after":
				if seenRecycleAfter {
					return OrgConfig{}, fmt.Errorf("duplicate [org].recycle_after")
				}
				seenRecycleAfter = true
				v, err := parseOrgDuration(value)
				if err != nil {
					return OrgConfig{}, fmt.Errorf("parse [org].recycle_after: %w", err)
				}
				cfg.recycleAfter = v
			case "recycle_enforce":
				if seenRecycleEnforce {
					return OrgConfig{}, fmt.Errorf("duplicate [org].recycle_enforce")
				}
				seenRecycleEnforce = true
				v, err := parseOrgTOMLString(value)
				if err != nil {
					return OrgConfig{}, fmt.Errorf("parse [org].recycle_enforce: %w", err)
				}
				cfg.recycleEnforce = v
			case "directive_ack_ttl":
				if seenDirectiveAckTTL {
					return OrgConfig{}, fmt.Errorf("duplicate [org].directive_ack_ttl")
				}
				seenDirectiveAckTTL = true
				v, err := parseOrgDuration(value)
				if err != nil {
					return OrgConfig{}, fmt.Errorf("parse [org].directive_ack_ttl: %w", err)
				}
				if v <= 0 {
					return OrgConfig{}, fmt.Errorf("message directive_ack_ttl must be positive")
				}
				cfg.directiveAckTTL, cfg.directiveAckTTLSet = v, true
			case "directive_done_ttl":
				if seenDirectiveDoneTTL {
					return OrgConfig{}, fmt.Errorf("duplicate [org].directive_done_ttl")
				}
				seenDirectiveDoneTTL = true
				v, err := parseOrgDuration(value)
				if err != nil {
					return OrgConfig{}, fmt.Errorf("parse [org].directive_done_ttl: %w", err)
				}
				cfg.directiveDoneTTL, cfg.directiveDoneTTLSet = v, true
			case "directive_max_nudges":
				if seenDirectiveMaxNudges {
					return OrgConfig{}, fmt.Errorf("duplicate [org].directive_max_nudges")
				}
				seenDirectiveMaxNudges = true
				v, err := strconv.Atoi(strings.TrimSpace(value))
				if err != nil {
					return OrgConfig{}, fmt.Errorf("parse [org].directive_max_nudges: expected integer")
				}
				if v <= 0 {
					return OrgConfig{}, fmt.Errorf("message directive_max_nudges must be positive")
				}
				cfg.directiveMaxNudges = v
			case "notification_stale_after":
				if seenNotificationStaleAfter {
					return OrgConfig{}, fmt.Errorf("duplicate [org].notification_stale_after")
				}
				seenNotificationStaleAfter = true
				v, err := parseOrgDuration(value)
				if err != nil {
					return OrgConfig{}, fmt.Errorf("parse [org].notification_stale_after: %w", err)
				}
				if v <= 0 {
					return OrgConfig{}, fmt.Errorf("org notification_stale_after must be positive")
				}
				cfg.notificationStaleAfter = v
			case "held_wake_watcher":
				if seenHeldWakeWatcher {
					return OrgConfig{}, fmt.Errorf("duplicate [org].held_wake_watcher")
				}
				seenHeldWakeWatcher = true
				v, err := parseOrgTOMLString(value)
				if err != nil {
					return OrgConfig{}, fmt.Errorf("parse [org].held_wake_watcher: %w", err)
				}
				v = strings.ToLower(strings.TrimSpace(v))
				if v != "" && !orgrole.Valid(v) {
					return OrgConfig{}, fmt.Errorf("org held_wake_watcher %q is not a role name", v)
				}
				cfg.heldWakeWatcher = v
			case "max_working_agents":
				if cfg.maxWorkingAgents != 0 {
					return OrgConfig{}, fmt.Errorf("duplicate [org].max_working_agents")
				}
				v, err := strconv.Atoi(strings.TrimSpace(value))
				if err != nil || v < 1 {
					return OrgConfig{}, fmt.Errorf("org max_working_agents must be a number of at least 1; leave it out for no limit")
				}
				cfg.maxWorkingAgents = v
			case "fyi_max_wait":
				if seenFYIMaxWait {
					return OrgConfig{}, fmt.Errorf("duplicate [org].fyi_max_wait")
				}
				seenFYIMaxWait = true
				v, err := parseOrgDuration(value)
				if err != nil {
					return OrgConfig{}, fmt.Errorf("parse [org].fyi_max_wait: %w", err)
				}
				cfg.fyiMaxWait, cfg.fyiMaxWaitSet = v, true
			case "wake_coalesce_window":
				if seenWakeCoalesceWindow {
					return OrgConfig{}, fmt.Errorf("duplicate [org].wake_coalesce_window")
				}
				seenWakeCoalesceWindow = true
				v, err := parseOrgDuration(value)
				if err != nil {
					return OrgConfig{}, fmt.Errorf("parse [org].wake_coalesce_window: %w", err)
				}
				cfg.wakeCoalesceWindow, cfg.wakeCoalesceWindowSet = v, true
			default:
				return OrgConfig{}, fmt.Errorf("unknown [org] field %q", key)
			}
			continue
		}
		if key != "display_name" && key != "parent" && key != "scope" && key != "merge_rule" && key != "pane" && key != "model" && key != "recycle_after" && key != "wake_coalesce_window" {
			return OrgConfig{}, fmt.Errorf("unknown field %q for org role %q", key, current)
		}
		if roleFields[current][key] {
			return OrgConfig{}, fmt.Errorf("duplicate field %q for org role %q", key, current)
		}
		roleFields[current][key] = true
		role := cfg.roles[current]
		switch key {
		case "display_name":
			v, err := parseOrgTOMLString(value)
			if err != nil {
				return OrgConfig{}, fmt.Errorf("org role %q: parse display_name: %w", current, err)
			}
			role.DisplayName = v
		case "parent":
			v, err := parseOrgTOMLString(value)
			if err != nil {
				return OrgConfig{}, fmt.Errorf("org role %q: parse parent: %w", current, err)
			}
			role.Parent = v
		case "scope":
			for !strings.HasSuffix(strings.TrimSpace(value), "]") {
				index++
				if index >= len(lines) {
					return OrgConfig{}, fmt.Errorf("org role %q: parse scope: unterminated array", current)
				}
				value += "\n" + strings.TrimSpace(stripOrgConfigComment(lines[index]))
			}
			v, err := parseOrgScopeArray(value)
			if err != nil {
				return OrgConfig{}, fmt.Errorf("org role %q: parse scope: %w", current, err)
			}
			for i := range v {
				normalized, err := normalizeOrgScope(v[i])
				if err != nil {
					return OrgConfig{}, fmt.Errorf("org role %q: %w", current, err)
				}
				v[i] = normalized
			}
			role.Scope = v
		case "merge_rule":
			v, err := parseOrgTOMLString(value)
			if err != nil {
				return OrgConfig{}, fmt.Errorf("org role %q: parse merge_rule: %w", current, err)
			}
			role.MergeRule = v
		case "pane":
			v, err := parseOrgTOMLString(value)
			if err != nil {
				return OrgConfig{}, fmt.Errorf("org role %q: parse pane: %w", current, err)
			}
			role.Pane = strings.TrimSpace(v)
		case "model":
			v, err := parseOrgTOMLString(value)
			if err != nil {
				return OrgConfig{}, fmt.Errorf("org role %q: parse model: %w", current, err)
			}
			role.Model = strings.TrimSpace(v)
		case "recycle_after":
			v, err := parseOrgDuration(value)
			if err != nil {
				return OrgConfig{}, fmt.Errorf("org role %q: parse recycle_after: %w", current, err)
			}
			role.RecycleAfter = v
		case "wake_coalesce_window":
			v, err := parseOrgDuration(value)
			if err != nil {
				return OrgConfig{}, fmt.Errorf("org role %q: parse wake_coalesce_window: %w", current, err)
			}
			role.WakeCoalesceWindow, role.WakeCoalesceWindowSet = v, true
		}
		cfg.roles[current] = role
	}
	if err := ValidateOrg(cfg); err != nil {
		return OrgConfig{}, err
	}
	return cfg, nil
}

func parseOrgSection(section string) (inOrg bool, role string, ok bool, err error) {
	if section == "org" {
		return true, "", true, nil
	}
	if section == "org.roles" {
		return false, "", false, fmt.Errorf("parse org role section: expected [org.roles.\"name\"]")
	}
	const prefix = "org.roles."
	if !strings.HasPrefix(section, prefix) {
		return false, "", false, nil
	}
	tail := strings.TrimSpace(strings.TrimPrefix(section, prefix))
	name, err := parseOrgTOMLString(tail)
	if err != nil {
		return false, "", false, fmt.Errorf("parse org role section: %w", err)
	}
	if name == "" {
		return false, "", false, fmt.Errorf("parse org role section: empty role name")
	}
	return true, name, true, nil
}

func parseOrgScopeArray(value string) ([]string, error) {
	value = strings.TrimSpace(value)
	if len(value) < 2 || value[0] != '[' || value[len(value)-1] != ']' {
		return nil, fmt.Errorf("scope must be a single-line array")
	}
	body := strings.TrimSpace(value[1 : len(value)-1])
	if body == "" {
		return []string{}, nil
	}
	parts := strings.Split(body, ",")
	out := make([]string, 0, len(parts))
	for index, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" && index == len(parts)-1 {
			continue // TOML permits a trailing comma in an array.
		}
		item, err := parseOrgTOMLString(part)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func parseOrgTOMLString(value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
		return value[1 : len(value)-1], nil
	}
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		return strconv.Unquote(value)
	}
	return "", fmt.Errorf("expected quoted TOML string")
}

func parseOrgDuration(value string) (time.Duration, error) {
	parsed, err := parseOrgTOMLString(value)
	if err != nil {
		return 0, err
	}
	duration, err := time.ParseDuration(parsed)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", parsed, err)
	}
	return duration, nil
}

// stripOrgConfigComment understands both TOML basic and literal strings. The
// repo's older scanners only need basic strings; org also accepts TOML literals.
func stripOrgConfigComment(value string) string {
	var quote rune
	escaped := false
	for index, r := range value {
		switch {
		case quote != 0 && quote == '\'' && r == '\'':
			quote = 0
		case quote != 0 && quote == '"' && escaped:
			escaped = false
		case quote != 0 && quote == '"' && r == '\\':
			escaped = true
		case quote != 0 && quote == '"' && r == '"':
			quote = 0
		case quote == 0 && (r == '\'' || r == '"'):
			quote = r
		case quote == 0 && r == '#':
			return value[:index]
		}
	}
	return value
}

// ValidateOrg verifies the registry invariants before it is exposed to a
// permission gate.
func ValidateOrg(cfg OrgConfig) error {
	if cfg.Enforce() != "block" && cfg.Enforce() != "warn" {
		return fmt.Errorf("org enforce must be \"block\" or \"warn\"")
	}
	if mode := cfg.RecycleEnforce(); mode != "off" && mode != "warn" && mode != "block" {
		return fmt.Errorf("org recycle_enforce must be \"off\", \"warn\", or \"block\"")
	}
	if cfg.recycleAfter < 0 {
		return fmt.Errorf("org recycle_after must not be negative")
	}
	if cfg.directiveAckTTL < 0 {
		return fmt.Errorf("message directive_ack_ttl must not be negative")
	}
	if cfg.directiveDoneTTL < 0 {
		return fmt.Errorf("message directive_done_ttl must not be negative")
	}
	if cfg.directiveMaxNudges < 0 {
		return fmt.Errorf("message directive_max_nudges must not be negative")
	}
	if cfg.notificationStaleAfter < 0 {
		return fmt.Errorf("org notification_stale_after must not be negative")
	}
	if cfg.fyiMaxWait < 0 || cfg.fyiMaxWait > maxFYIMaxWait {
		return fmt.Errorf("org fyi_max_wait must be between 0s and %s", maxFYIMaxWait)
	}
	if cfg.wakeCoalesceWindow < 0 || cfg.wakeCoalesceWindow >= cfg.NotificationStaleAfter() {
		return fmt.Errorf("org wake_coalesce_window must be at least 0s and shorter than notification_stale_after (%s)", cfg.NotificationStaleAfter())
	}
	// Validate in sorted, structural passes so malformed registries return the
	// same error regardless of Go map iteration order. Root naming deliberately
	// precedes parent-reference checks, matching the retired Registry validator.
	names := make([]string, 0, len(cfg.roles))
	for name := range cfg.roles {
		names = append(names, name)
	}
	sort.Strings(names)

	roots := 0
	for _, name := range names {
		role := cfg.roles[name]
		if !orgrole.Valid(name) {
			return fmt.Errorf("org role %q: invalid name", name)
		}
		if role.Name != "" && role.Name != name {
			return fmt.Errorf("org role %q: name mismatch", name)
		}
		if len(role.Scope) == 0 {
			return fmt.Errorf("org role %q: scope must not be empty", name)
		}
		if role.MergeRule != "" && role.MergeRule != "owner" && role.MergeRule != "self" && role.MergeRule != "none" {
			return fmt.Errorf("org role %q: invalid merge_rule %q", name, role.MergeRule)
		}
		if role.RecycleAfter < 0 {
			return fmt.Errorf("org role %q: recycle_after must not be negative", name)
		}
		if role.WakeCoalesceWindow < 0 || role.WakeCoalesceWindow >= cfg.NotificationStaleAfter() {
			return fmt.Errorf("org role %q: wake_coalesce_window must be at least 0s and shorter than notification_stale_after (%s)", name, cfg.NotificationStaleAfter())
		}
		seenScope := map[string]bool{}
		for _, scope := range role.Scope {
			if _, err := normalizeOrgScope(scope); err != nil {
				return fmt.Errorf("org role %q: %w", name, err)
			}
			if seenScope[scope] {
				return fmt.Errorf("org role %q: duplicate scope %q", name, scope)
			}
			seenScope[scope] = true
		}
		if role.Parent == "" {
			roots++
			if name != "owner" {
				return fmt.Errorf("root org role must be named %q; got %q", "owner", name)
			}
		}
	}
	if len(cfg.roles) == 0 {
		return nil
	}
	if roots != 1 {
		return fmt.Errorf("org: expected exactly one root role, got %d", roots)
	}
	for _, name := range names {
		role := cfg.roles[name]
		if role.Parent != "" {
			if _, ok := cfg.roles[role.Parent]; !ok {
				return fmt.Errorf("org role %q: parent %q is not declared", name, role.Parent)
			}
		}
	}
	for _, name := range names {
		seen := map[string]bool{}
		for current := name; current != ""; {
			if seen[current] {
				return fmt.Errorf("org role %q: parent cycle", name)
			}
			seen[current] = true
			current = cfg.roles[current].Parent
		}
	}
	for _, name := range names {
		role := cfg.roles[name]
		if role.Parent == "" {
			continue
		}
		if !ScopeSubset(role.Scope, cfg.roles[role.Parent].Scope) {
			return fmt.Errorf("org role %q: scope is not a subset of parent %q", name, role.Parent)
		}
	}
	return nil
}

func normalizeOrgScope(scope string) (string, error) {
	if strings.TrimSpace(scope) != scope || scope == "" {
		return "", fmt.Errorf("invalid scope %q", scope)
	}
	if scope == "*" {
		return scope, nil
	}
	parts := strings.Split(scope, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("invalid scope %q", scope)
	}
	if strings.Contains(parts[0], "*") || (parts[1] != "*" && strings.Contains(parts[1], "*")) {
		return "", fmt.Errorf("invalid scope %q", scope)
	}
	for _, part := range parts {
		for _, r := range part {
			if unicode.IsSpace(r) {
				return "", fmt.Errorf("invalid scope %q", scope)
			}
		}
	}
	return strings.ToLower(scope), nil
}

// ScopeMatches expects LoadOrg-normalized scopes. It remains harmless for raw
// case variants, but callers must validate scopes through LoadOrg before using
// this as an authorization decision.
func ScopeMatches(scope []string, repo string) bool {
	repo = strings.ToLower(strings.TrimSpace(repo))
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	for _, raw := range scope {
		entry := strings.ToLower(raw)
		if entry == "*" || entry == repo || entry == parts[0]+"/*" {
			return true
		}
	}
	return false
}

// ScopeSubset reports whether every child scope is covered by a parent scope.
// It returns false when either side contains an invalid scope.
func ScopeSubset(child, parent []string) bool {
	for _, rawChild := range child {
		c, err := normalizeOrgScope(rawChild)
		if err != nil {
			return false
		}
		covered := false
		for _, rawParent := range parent {
			p, err := normalizeOrgScope(rawParent)
			if err != nil {
				continue
			}
			if p == "*" || p == c {
				covered = true
				break
			}
			if strings.HasSuffix(p, "/*") && strings.HasPrefix(c, strings.TrimSuffix(p, "*")) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}
