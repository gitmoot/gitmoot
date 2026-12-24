package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/creachadair/tomledit"
	"github.com/creachadair/tomledit/parser"
	"github.com/creachadair/tomledit/scanner"
	"github.com/gitmoot/gitmoot/internal/pathglob"
)

const backgroundPathsKey = "background_paths"

// backgroundPathsPolicy is every background_paths declaration in the config
// (#3090). The key waives review before merge, so unlike the line-by-line
// review settings it is read by a strict TOML parse: multi-line arrays and
// quoted keys read as TOML defines them, and anything doubtful is an error
// that leaves the normal level rules in force.
type backgroundPathsPolicy struct {
	// repos maps a section's repository name, as written, to its globs.
	repos map[string][]string
	// repoErr maps a section's repository name to why its declaration could
	// not be read.
	repoErr map[string]error
	// err is a doubt about the whole file: background_paths is declared
	// somewhere other than directly under a [repos."owner/repo".review]
	// table, or a valid file hides a declaration gitmoot cannot locate. It
	// applies to every repository.
	err error
	// withheld is why no declaration was read from a file TOML rejects. The
	// waiver needs a valid file, so none applies and the normal level rules
	// decide; it is only a warning, and the carry is decided as it is
	// without background_paths (#3090 r7: detecting a declaration in an
	// invalid file can only be a guess, so no behavior may rest on it).
	withheld error
	// levels maps a repository name, as written, to the level value a full
	// TOML decode read under its review table (nil when the file is not
	// valid TOML): the line loader's level must agree with it.
	levels map[string]any
}

// doubtful reports whether any declaration could not be read.
func (p backgroundPathsPolicy) doubtful() bool {
	return p.err != nil || len(p.repoErr) > 0
}

// parseBackgroundPaths reads every background_paths declaration in file;
// items is the loader's reading of the same file.
func parseBackgroundPaths(file reviewTOML, items []reviewConfigItem) backgroundPathsPolicy {
	policy := backgroundPathsPolicy{repos: map[string][]string{}, repoErr: map[string]error{}}
	// Every TOML rule applies (redefined tables and keys, inline tables,
	// subtables of array elements): a full decode decides validity, and the
	// structural parse below only locates the declarations.
	if file.err != nil {
		// No declaration is read from an invalid file, so no waiver applies.
		// Detection only decides whether to warn: tomledit's boundaries,
		// where it can parse the file, keep text inside a multi-line string
		// or array from reading as a declaration.
		declarations := items
		if file.lenient != nil {
			declarations = tomlReviewConfigItems(file.lenient)
		}
		if itemsDeclareKey(declarations, backgroundPathsKey) {
			policy.withheld = fmt.Errorf("background_paths ignored: the config is not valid TOML: %w", file.err)
		}
		return policy
	}
	policy.levels = decodedReviewLevels(file.decoded)
	doc := file.doc
	if doc == nil {
		if valueNamesKey(file.decoded, backgroundPathsKey) {
			policy.err = fmt.Errorf("background_paths cannot be read: the config uses TOML gitmoot cannot locate declarations in: %w", file.docErr)
		}
		return policy
	}
	// A table array whose name is a prefix of the declaration's table makes
	// it a table of an array element, which is no repository's.
	var arrays []parser.Key
	for _, section := range doc.Sections {
		if heading := section.Heading; heading != nil && heading.IsArray {
			arrays = append(arrays, heading.Name)
		}
	}
	misplaced := fmt.Errorf("background_paths is set only as `background_paths = [\"glob\", ...]` directly under [repos.\"owner/repo\".review]")
	doc.Scan(func(key parser.Key, entry *tomledit.Entry) bool {
		if entry.KeyValue != nil && inlineNamesKey(entry.KeyValue.Value.X, backgroundPathsKey) {
			policy.err = misplaced
			return false
		}
		if !slices.Contains(key, backgroundPathsKey) {
			return true
		}
		if entry.KeyValue == nil || len(key) != 4 || key[0] != "repos" || key[2] != "review" || key[3] != backgroundPathsKey {
			policy.err = misplaced
			return false
		}
		table := key[:len(key)-1]
		heading := entry.Section.Heading
		if heading == nil || !heading.Name.Equals(table) || len(entry.KeyValue.Name) != 1 ||
			slices.ContainsFunc(arrays, func(array parser.Key) bool { return array.IsPrefixOf(table) }) {
			policy.err = misplaced
			return false
		}
		repo := key[1]
		if _, seen := policy.repos[repo]; seen || policy.repoErr[repo] != nil {
			delete(policy.repos, repo)
			policy.repoErr[repo] = errors.New("background_paths is declared more than once")
			return true
		}
		globs, err := backgroundPathsValue(entry.KeyValue.Value.X)
		if err != nil {
			policy.repoErr[repo] = fmt.Errorf("background_paths: %w", err)
			return true
		}
		policy.repos[repo] = globs
		return true
	})
	// Spellings of one repository that disagree are an unreadable declaration,
	// so they also refuse the carry (doubtful, #3119).
	spelled := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(policy.repos)) {
		key := strings.ToLower(strings.TrimSpace(name))
		if first, seen := spelled[key]; !seen {
			spelled[key] = name
		} else if !slices.Equal(policy.repos[first], policy.repos[name]) {
			policy.repoErr[name] = fmt.Errorf("and [repos.%q.review] set different background_paths for the same repository", first)
		}
	}
	return policy
}

// levelConflict is the decoded level of a repository spelled two ways that
// name it alike (such as a trailing space) with different values.
type levelConflict struct{}

// decodedReviewLevels is each repos."owner/repo".review level in a decoded
// document, keyed by the repository name as the review loader names it
// (trimmed, like repoTableKey).
func decodedReviewLevels(decoded map[string]any) map[string]any {
	levels := map[string]any{}
	repos, _ := decoded["repos"].(map[string]any)
	for repo, table := range repos {
		repoTable, _ := table.(map[string]any)
		review, _ := repoTable["review"].(map[string]any)
		level, ok := review["level"]
		if !ok {
			continue
		}
		name := strings.TrimSpace(repo)
		if earlier, seen := levels[name]; seen && !sameLevelString(earlier, level) {
			level = levelConflict{}
		}
		levels[name] = level
	}
	return levels
}

// sameLevelString reports whether two decoded levels are the same string as
// the level reader trims it. A decoded value may be any TOML type, and arrays
// and tables do not compare.
func sameLevelString(a, b any) bool {
	as, aok := a.(string)
	bs, bok := b.(string)
	return aok && bok && strings.TrimSpace(as) == strings.TrimSpace(bs)
}

// crossCheckReviewLevels compares every repository level the line loader
// read with the full TOML decode of the same file. A level either reader
// saw differently (a line the loader misread, or a table it never reached)
// is an error for that repository: its configured level and background_paths
// are both ignored, so the normal level rules decide its pull requests.
func (c *ReviewConfig) crossCheckReviewLevels() {
	if c.background.levels == nil {
		return
	}
	names := map[string]bool{}
	for name := range c.background.levels {
		names[name] = true
	}
	for name, override := range c.repos {
		if override.level != "" || override.levelErr != nil {
			names[name] = true
		}
	}
	for name := range names {
		override, seen := c.repos[name]
		if seen && override.levelErr != nil {
			continue
		}
		decoded, ok := c.background.levels[name].(string)
		if ok && seen && strings.TrimSpace(decoded) == override.level {
			continue
		}
		err := fmt.Errorf("level is read differently line by line and as TOML; check the [repos.%q.review] table", name)
		if c.repos == nil {
			c.repos = map[string]reviewPolicyOverride{}
		}
		override.level, override.levelErr = "", err
		c.repos[name] = override
		delete(c.background.repos, name)
		c.background.repoErr[name] = err
	}
}

// backgroundPathsValue decodes a background_paths value: a non-empty array
// of one-line strings, each a valid glob.
func backgroundPathsValue(datum parser.Datum) ([]string, error) {
	array, ok := datum.(parser.Array)
	if !ok {
		return nil, fmt.Errorf("want an array of glob strings, got %s", datum.String())
	}
	var globs []string
	for _, item := range array {
		value, ok := item.(parser.Value)
		if !ok {
			continue // a comment between elements
		}
		token, ok := value.X.(parser.Token)
		if !ok {
			return nil, fmt.Errorf("want a glob string, got %s", value.X.String())
		}
		text := token.String()
		var glob string
		switch token.Type {
		case scanner.String:
			decoded, err := scanner.Unescape([]byte(strings.TrimSuffix(strings.TrimPrefix(text, `"`), `"`)))
			if err != nil || !utf8.Valid(decoded) {
				return nil, fmt.Errorf("unreadable string %s", text)
			}
			glob = string(decoded)
		case scanner.LString:
			glob = strings.TrimSuffix(strings.TrimPrefix(text, "'"), "'")
		default:
			return nil, fmt.Errorf("want a one-line glob string, got %s", text)
		}
		if strings.TrimSpace(glob) == "" {
			return nil, errors.New("an empty glob matches nothing; remove it")
		}
		if !pathglob.Valid(glob) {
			return nil, fmt.Errorf("invalid glob %q", glob)
		}
		globs = append(globs, glob)
	}
	if len(globs) == 0 {
		return nil, errors.New("an empty list waives nothing; remove the key instead")
	}
	return globs, nil
}

// inlineNamesKey reports whether an array or inline table value names key
// anywhere inside it.
func inlineNamesKey(datum parser.Datum, key string) bool {
	switch value := datum.(type) {
	case parser.Array:
		for _, item := range value {
			if element, isValue := item.(parser.Value); isValue && inlineNamesKey(element.X, key) {
				return true
			}
		}
	case parser.Inline:
		for _, kv := range value {
			if slices.Contains(kv.Name, key) || inlineNamesKey(kv.Value.X, key) {
				return true
			}
		}
	}
	return false
}

// ReviewBackgroundPaths is repo's [repos."owner/repo".review] background_paths
// (#3090): globs whose changes alone are level 2 without asking JEV, while the
// fixed paths still decide level 3. The repository name matches
// case-insensitively and trimmed, as the level loader names it (#3116), so a
// padded spelling is the same repository. A declaration that could not be
// read, spellings that disagree, or any doubt about the file is an error; the
// caller then uses none.
func (c ReviewConfig) ReviewBackgroundPaths(repo string) ([]string, error) {
	if c.background.err != nil {
		return nil, c.background.err
	}
	if c.background.withheld != nil {
		return nil, c.background.withheld
	}
	repo = strings.TrimSpace(repo)
	sameRepo := func(name string) bool {
		return strings.EqualFold(strings.TrimSpace(name), repo)
	}
	for name, err := range c.background.repoErr {
		if sameRepo(name) {
			return nil, fmt.Errorf("[repos.%q.review] %w", name, err)
		}
	}
	for name, globs := range c.background.repos {
		if sameRepo(name) {
			return slices.Clone(globs), nil
		}
	}
	return nil, nil
}

// LoadReviewLevelSettings reads repo's configured level and background_paths
// from one snapshot of the config file. A file that cannot be read is an
// error for both; a field error elsewhere does not affect either.
func LoadReviewLevelSettings(paths Paths, repo string) (level string, levelErr error, background []string, backgroundErr error) {
	cfg, err := LoadReviewConfig(paths)
	if err != nil && cfg.repos == nil {
		err = fmt.Errorf("load review config: %w", err)
		return "", err, nil, err
	}
	level, levelErr = cfg.ReviewLevel(repo)
	if levelErr != nil {
		// An explicit level that cannot be read or reconciled may be level 3:
		// the waiver is withheld and the normal rules classify the head.
		return "", levelErr, nil, fmt.Errorf("background_paths withheld: the configured level cannot be read: %w", levelErr)
	}
	background, backgroundErr = cfg.ReviewBackgroundPaths(repo)
	return level, nil, background, backgroundErr
}
