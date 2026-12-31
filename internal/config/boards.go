package config

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/gitmoot/gitmoot/internal/boardid"
	"github.com/gitmoot/gitmoot/internal/orgrole"
)

// BoardConfig authorizes one attempt, not a repository-wide audience. A seat
// pin is independent of membership: removing either denies local access.
type BoardConfig struct {
	Mode         string                  `toml:"mode"`
	Activation   int64                   `toml:"activation"`
	Attempt      string                  `toml:"attempt"`
	Owner        string                  `toml:"owner"`
	Members      []string                `toml:"members"`
	RosterSource string                  `toml:"roster_source"`
	Reviewers    []string                `toml:"reviewers"`
	AllowExport  bool                    `toml:"allow_export"`
	Preserve     []string                `toml:"preserve"`
	Seats        map[string]BoardSeatPin `toml:"seats"`
	InScope      func(string) bool       `toml:"-"`
}

// BoardSeatPin identifies one operator-verified local process incarnation.
type BoardSeatPin struct {
	BootID string `toml:"boot_id"`
	PID    int    `toml:"pid"`
	Start  uint64 `toml:"start_ticks"`
}

var (
	boardMemo      contentMemo[map[string]BoardConfig]
	errBoardConfig = errors.New("invalid release board configuration")
)

// LoadBoard reads the opt-in and the current org scopes from the same bytes.
// A read or parse error is NOT an explicit instruction to retire stored work.
func LoadBoard(paths Paths, project string) (BoardConfig, error) {
	content, err := readConfigFile(paths.ConfigFile)
	if err != nil {
		return BoardConfig{}, err
	}
	boards := boardMemo.loadShared(paths.ConfigFile, []byte(content), parseBoards, func(b map[string]BoardConfig) bool { return b != nil })
	if boards == nil {
		return BoardConfig{}, errBoardConfig
	}
	b, ok := boards[project]
	if !ok {
		return BoardConfig{Mode: "off"}, nil
	}
	b.Members = slices.Clone(b.Members)
	b.Reviewers = slices.Clone(b.Reviewers)
	b.Preserve = slices.Clone(b.Preserve)
	b.Seats = maps.Clone(b.Seats)
	return b, nil
}

// nil means invalid. Do not pass through TOML diagnostics: the file also
// contains unrelated, potentially sensitive settings.
func parseBoards(content []byte) map[string]BoardConfig {
	var file struct {
		Boards map[string]BoardConfig `toml:"boards"`
	}
	meta, err := toml.Decode(string(content), &file)
	if err != nil {
		return nil
	}
	for _, key := range meta.Undecoded() {
		if strings.EqualFold(key[0], "boards") {
			return nil
		}
	}
	// The decoder otherwise accepts case variants of struct fields, including
	// two spellings of a single switch. Only canonical keys are authoritative.
	for _, key := range meta.Keys() {
		if strings.EqualFold(key[0], "boards") {
			for _, part := range key {
				if part != strings.ToLower(part) {
					return nil
				}
			}
		}
	}
	if file.Boards == nil {
		return map[string]BoardConfig{}
	}
	org, err := parseOrgContent(content)
	if err != nil {
		return nil
	}
	for project, b := range file.Boards {
		if _, err := normalizeOrgScope(project); err != nil || strings.Contains(project, "*") {
			return nil
		}
		for _, id := range b.Preserve {
			if !boardid.Valid(id) {
				return nil
			}
		}
		switch b.Mode {
		case "off":
			// A full, disabled roster can still prove the owner for retirement.
			// A minimal stop switch never grants that authority.
			if b.Owner == "" || b.Attempt == "" || b.RosterSource == "" || len(b.Members) == 0 || b.Activation <= 0 {
				continue
			}
		case "shadow", "shared", "selective":
		default:
			return nil
		}
		if b.Activation <= 0 || !boardid.Valid(b.Attempt) || !boardid.Valid(b.RosterSource) || !slices.Contains(b.Members, b.Owner) {
			return nil
		}
		seen := make(map[string]bool, len(b.Members))
		for _, name := range b.Members {
			if !orgrole.Valid(name) || seen[name] {
				return nil
			}
			seen[name] = true
		}
		// Direct handoffs outlive board opt-in. Look up one role in this
		// policy snapshot without exposing the org roster to the board.
		b.InScope = func(name string) bool {
			role, ok := org.Role(name)
			return ok && ScopeMatches(role.Scope, project)
		}
		for _, name := range b.Reviewers {
			if !orgrole.Valid(name) {
				return nil
			}
		}
		pins := make(map[BoardSeatPin]bool, len(b.Seats))
		for name, pin := range b.Seats {
			if !orgrole.Valid(name) || pin.PID <= 1 || pin.Start == 0 || pin.BootID == "" || pins[pin] {
				return nil
			}
			pins[pin] = true
		}
		file.Boards[project] = b
	}
	return file.Boards
}
