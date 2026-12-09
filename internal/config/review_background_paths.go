package config

import (
	"bytes"
	"errors"
	"fmt"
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
	// err is a doubt about the whole file: it is not valid TOML, or
	// background_paths is declared somewhere other than directly under a
	// [repos."owner/repo".review] table. It applies to every repository.
	err error
}

// doubtful reports whether any declaration could not be read.
func (p backgroundPathsPolicy) doubtful() bool {
	return p.err != nil || len(p.repoErr) > 0
}

// parseBackgroundPaths reads every background_paths declaration in content.
func parseBackgroundPaths(content []byte) backgroundPathsPolicy {
	policy := backgroundPathsPolicy{repos: map[string][]string{}, repoErr: map[string]error{}}
	doc, err := tomledit.Parse(bytes.NewReader(content))
	if err != nil {
		policy.err = fmt.Errorf("background_paths cannot be read: the config is not valid TOML: %w", err)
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
	if err := tomlRedefinition(doc, arrays); err != nil {
		policy.err = fmt.Errorf("background_paths cannot be read: the config is not valid TOML: %w", err)
		return policy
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
	return policy
}

// tomlRedefinition is the TOML rule tomledit's structural parse does not
// apply: a table defined twice, or a key set twice in one table, makes the
// document invalid. Without it a second [repos."o/r".review] could add
// settings to a table background_paths was read from. Keys inside an array
// of tables repeat by design and are skipped.
func tomlRedefinition(doc *tomledit.Document, arrays []parser.Key) error {
	tables := map[string]bool{}
	for _, section := range doc.Sections {
		heading := section.Heading
		if heading == nil || heading.IsArray {
			continue
		}
		name := strings.Join(heading.Name, "\x00")
		if tables[name] {
			return fmt.Errorf("table [%s] is defined more than once", strings.Join(heading.Name, "."))
		}
		tables[name] = true
	}
	keys := map[string]bool{}
	var err error
	doc.Scan(func(key parser.Key, entry *tomledit.Entry) bool {
		if entry.KeyValue == nil || slices.ContainsFunc(arrays, func(array parser.Key) bool { return array.IsPrefixOf(key) }) {
			return true
		}
		name := strings.Join(key, "\x00")
		if keys[name] {
			err = fmt.Errorf("key %s is set more than once", strings.Join(key, "."))
			return false
		}
		keys[name] = true
		return true
	})
	return err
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
			if err != nil || bytes.ContainsRune(decoded, utf8.RuneError) {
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
// case-insensitively. A declaration that could not be read, sections in
// different casing that disagree, or any doubt about the file is an error;
// the caller then uses none.
func (c ReviewConfig) ReviewBackgroundPaths(repo string) ([]string, error) {
	if c.background.err != nil {
		return nil, c.background.err
	}
	repo = strings.TrimSpace(repo)
	for name, err := range c.background.repoErr {
		if strings.EqualFold(name, repo) {
			return nil, fmt.Errorf("[repos.%q.review] %w", name, err)
		}
	}
	var paths []string
	declared := ""
	for name, globs := range c.background.repos {
		if !strings.EqualFold(name, repo) {
			continue
		}
		if declared != "" && !slices.Equal(paths, globs) {
			return nil, fmt.Errorf("[repos.%q.review] and [repos.%q.review] set different background_paths for the same repository", declared, name)
		}
		paths, declared = globs, name
	}
	return slices.Clone(paths), nil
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
	background, backgroundErr = cfg.ReviewBackgroundPaths(repo)
	return level, levelErr, background, backgroundErr
}
