package config

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

type AgentType struct {
	Name           string
	Runtime        string
	Model          string
	Effort         string
	Role           string
	Capabilities   []string
	AutonomyPolicy string
	JobTimeout     string
}

func LoadAgentTypes(paths Paths) (map[string]AgentType, error) {
	content, err := readConfigFile(paths.ConfigFile)
	if err != nil {
		return nil, err
	}
	types := map[string]AgentType{}
	var current string
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(stripConfigComment(raw))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.TrimSuffix(strings.TrimPrefix(line, "["), "]")
			current = ""
			if strings.HasPrefix(section, "agents.") {
				current = strings.TrimSpace(strings.TrimPrefix(section, "agents."))
				// A remainder containing a '.' is a SUBSECTION (e.g. a retired
				// [agents.x.heartbeats.y] left in an existing config), not an agent:
				// clearing current skips both the registration and its fields, so
				// such a section is ignored instead of becoming a phantom agent.
				if strings.Contains(current, ".") {
					current = ""
				}
				if current != "" {
					entry := types[current]
					entry.Name = current
					types[current] = entry
				}
			}
			continue
		}
		if current == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		entry := types[current]
		if err := applyAgentTypeField(&entry, strings.TrimSpace(key), strings.TrimSpace(value)); err != nil {
			return nil, fmt.Errorf("parse [agents.%s].%s: %w", current, strings.TrimSpace(key), err)
		}
		types[current] = entry
	}
	for name, entry := range types {
		entry.Name = name
		applyAgentTypeDefaults(&entry)
		types[name] = entry
	}
	return types, nil
}

// SaveAgentType persists the complete agent-type registry through a
// same-directory temporary file and rename, so a failed write cannot leave a
// truncated config behind.
//
// #2134 F1 round three: this used plain os.WriteFile, which truncates the live
// file BEFORE writing and can return after a short write. Review demonstrated
// it: with a 64 KiB file-size limit imposed on a 123,395-byte config, the
// command returned rc=1 and reported that no plane had changed while
// config.toml was left at 65,536 bytes and no longer parsed. Every caller that
// treats a returned error as "nothing was written" was wrong, including this
// change's own cross-plane barrier, whose entire guarantee rests on that.
//
// An atomic variant already existed alongside it and only one of three callers
// used it. A writer whose failure corrupts the file is not a variant worth
// choosing between, so the pair is collapsed rather than the safe one being
// selected at each call site.
func SaveAgentType(paths Paths, entry AgentType) error {
	return saveAgentType(paths, entry, writeConfigAtomic)
}

func saveAgentType(paths Paths, entry AgentType, write func(string, []byte) error) error {
	// #2510: every read-modify-write of the config holds the config edit
	// lock, so it cannot interleave with the daemon's automatic seat rebind
	// (or any other gitmoot edit) and write back a stale copy.
	release, err := lockConfigEdits(paths)
	if err != nil {
		return err
	}
	defer release()
	types, err := LoadAgentTypes(paths)
	if err != nil {
		return err
	}
	applyAgentTypeDefaults(&entry)
	types[entry.Name] = entry
	// An edit reads the file itself, never the shared read cache.
	content, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		return err
	}
	base := removeAgentTypeBlocks(string(content))
	var builder strings.Builder
	builder.WriteString(strings.TrimRight(base, "\n"))
	builder.WriteString("\n")
	names := make([]string, 0, len(types))
	for name := range types {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		writeAgentTypeBlock(&builder, types[name])
	}
	return write(paths.ConfigFile, []byte(builder.String()))
}

func applyAgentTypeDefaults(entry *AgentType) {
	entry.Name = strings.TrimSpace(entry.Name)
	entry.Runtime = strings.TrimSpace(entry.Runtime)
	entry.Model = strings.TrimSpace(entry.Model)
	entry.Effort = strings.TrimSpace(entry.Effort)
	entry.Role = strings.TrimSpace(entry.Role)
	if entry.Role == "" {
		entry.Role = entry.Name
	}
	entry.Capabilities = compactConfigStrings(entry.Capabilities)
	if len(entry.Capabilities) == 0 {
		entry.Capabilities = []string{"ask"}
	}
	if strings.TrimSpace(entry.AutonomyPolicy) == "" {
		entry.AutonomyPolicy = "auto"
	}
	if strings.TrimSpace(entry.JobTimeout) == "" {
		// Long enough that a new agent type does not abort real jobs (#1724).
		entry.JobTimeout = strconv.Itoa(int(DefaultReviewJobTimeout.Hours())) + "h"
	}
}

func applyAgentTypeField(entry *AgentType, key string, value string) error {
	switch key {
	case "runtime":
		parsed, err := parseConfigString(value)
		entry.Runtime = parsed
		return err
	case "model":
		parsed, err := parseConfigString(value)
		entry.Model = parsed
		return err
	case "effort":
		parsed, err := parseConfigString(value)
		entry.Effort = parsed
		return err
	case "role":
		parsed, err := parseConfigString(value)
		entry.Role = parsed
		return err
	case "capabilities":
		parsed, err := parseConfigStringArray(value)
		entry.Capabilities = parsed
		return err
	case "autonomy_policy":
		parsed, err := parseConfigString(value)
		if err != nil {
			return err
		}
		parsed = strings.TrimSpace(parsed)
		if err := validateAgentTypeAutonomyPolicy(parsed); err != nil {
			return err
		}
		entry.AutonomyPolicy = parsed
		return nil
	case "job_timeout":
		parsed, err := parseConfigString(value)
		entry.JobTimeout = parsed
		return err
	default:
		// Unknown keys are ignored, so a home that still carries the retired
		// instance-pool knobs max_background and idle_timeout (#2590) loads;
		// the next SaveAgentType rewrites the block without them.
		return nil
	}
}

// parseConfigBool parses a bare TOML boolean scalar (true|false), tolerating
// surrounding whitespace. Any other value is an error so a typo cannot silently
// leave an agent unenrolled (or enrolled).
func parseConfigBool(value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("expected true or false, got %q", strings.TrimSpace(value))
	}
}

func validateAgentTypeAutonomyPolicy(policy string) error {
	switch strings.TrimSpace(policy) {
	case "", "auto", "read-only", "workspace-write", "danger-full-access":
		return nil
	default:
		return fmt.Errorf("unsupported autonomy policy %q; use auto, read-only, workspace-write, or danger-full-access", strings.TrimSpace(policy))
	}
}

// stripConfigComment drops a trailing # comment, never a # inside a "basic"
// or 'literal' TOML string: a literal glob such as 'docs/C#/**' once lost the
// rest of its line, and with it the end of a multi-line array (#3090).
func stripConfigComment(value string) string {
	var quote rune
	escaped := false
	for index, r := range value {
		switch {
		case escaped:
			escaped = false
		case r == '\\' && quote == '"':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '"' || r == '\'':
			quote = r
		case r == '#':
			return value[:index]
		}
	}
	return value
}

// parseConfigString decodes a TOML string value: a "basic" string with its
// escapes, or a 'literal' string taken verbatim.
func parseConfigString(value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
		inner := value[1 : len(value)-1]
		if strings.ContainsAny(inner, "'\n") {
			return "", fmt.Errorf("invalid literal string %s", value)
		}
		return inner, nil
	}
	parsed, err := strconv.Unquote(value)
	if err != nil {
		return "", err
	}
	return parsed, nil
}

func parseConfigStringArray(value string) ([]string, error) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "[") || !strings.HasSuffix(value, "]") {
		return nil, fmt.Errorf("expected string array")
	}
	inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(value, "["), "]"))
	if inner == "" {
		return nil, nil
	}
	parts := splitConfigArrayElements(inner)
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		parsed, err := parseConfigString(part)
		if err != nil {
			return nil, err
		}
		values = append(values, parsed)
	}
	return compactConfigStrings(values), nil
}

// splitConfigArrayElements splits an array body on the commas between its
// elements, never on a comma inside a quoted element ("a,b", `a,b` or ','),
// so a label such as "area: db,cache" stays one element (#2855). Inside a
// double- or single-quoted element a backslash escapes the next character,
// as strconv.Unquote reads it. Input with no comma inside quotes splits
// exactly as strings.Split(inner, ",") did.
func splitConfigArrayElements(inner string) []string {
	var parts []string
	start := 0
	var quote byte
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		switch {
		case quote != 0:
			if c == '\\' && quote != '`' {
				i++ // the escaped byte cannot close the element
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '`' || c == '\'':
			quote = c
		case c == ',':
			parts = append(parts, inner[start:i])
			start = i + 1
		}
	}
	return append(parts, inner[start:])
}

func removeAgentTypeBlocks(content string) string {
	lines := strings.Split(content, "\n")
	kept := make([]string, 0, len(lines))
	skip := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			section := strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
			// Only strip TOP-LEVEL agent-type blocks. Mirror the LoadAgentTypes
			// guard: a dotted remainder is a subsection that SaveAgentType does not
			// re-append, so it is left in place rather than silently deleted.
			rest := strings.TrimPrefix(section, "agents.")
			skip = strings.HasPrefix(section, "agents.") && !strings.Contains(rest, ".")
		}
		if !skip {
			kept = append(kept, line)
		}
	}
	return strings.TrimRight(strings.Join(kept, "\n"), "\n") + "\n"
}

func writeAgentTypeBlock(builder *strings.Builder, entry AgentType) {
	builder.WriteString("\n[agents.")
	builder.WriteString(entry.Name)
	builder.WriteString("]\n")
	builder.WriteString("runtime = ")
	builder.WriteString(strconv.Quote(entry.Runtime))
	builder.WriteString("\n")
	if entry.Model != "" {
		builder.WriteString("model = ")
		builder.WriteString(strconv.Quote(entry.Model))
		builder.WriteString("\n")
	}
	if entry.Effort != "" {
		builder.WriteString("effort = ")
		builder.WriteString(strconv.Quote(entry.Effort))
		builder.WriteString("\n")
	}
	builder.WriteString("role = ")
	builder.WriteString(strconv.Quote(entry.Role))
	builder.WriteString("\ncapabilities = [")
	for index, capability := range entry.Capabilities {
		if index > 0 {
			builder.WriteString(", ")
		}
		builder.WriteString(strconv.Quote(capability))
	}
	builder.WriteString("]\nautonomy_policy = ")
	builder.WriteString(strconv.Quote(entry.AutonomyPolicy))
	builder.WriteString("\njob_timeout = ")
	builder.WriteString(strconv.Quote(entry.JobTimeout))
	builder.WriteString("\n")
}

func compactConfigStrings(values []string) []string {
	compacted := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			compacted = append(compacted, value)
		}
	}
	return compacted
}
