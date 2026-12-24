package config

import (
	"iter"
	"maps"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// configFileRacyWindow is how much older than the read a file's status change
// time must be before its bytes are kept. Every write, rename or chmod sets
// the change time to the current time and userspace cannot set it back, so a
// later change always carries a different one, whatever the filesystem's
// timestamp granularity, and an unchanged stat proves unchanged bytes (Git's
// racy-clean rule). The modification time is in the key too, but it alone is
// not enough: touch -r or cp -p can restore it after an edit. A file changed
// moments ago is simply read again each time.
const configFileRacyWindow = 2 * time.Second

// configFileStat is what identifies one version of a config file.
type configFileStat struct {
	dev, ino     uint64
	size         int64
	mtime, ctime int64
}

// configFile is the one config file the process reads; a read of another
// path replaces it, as contentMemo does.
var configFile struct {
	sync.Mutex
	path    string
	stat    configFileStat
	content string
}

func statConfigFile(path string) (configFileStat, time.Time, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return configFileStat{}, time.Time{}, false
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() {
		return configFileStat{}, time.Time{}, false
	}
	ctime := statChangeTime(sys)
	return configFileStat{
		dev: uint64(sys.Dev), ino: uint64(sys.Ino),
		size: info.Size(), mtime: info.ModTime().UnixNano(), ctime: ctime,
	}, time.Unix(0, ctime), true
}

// repoTable is the entry of a loader's [repos."owner/repo"...] tables that
// applies to repo, with the name it was written under. GitHub repository names
// are case-insensitive, so another spelling matches when the exact one is not
// declared; of several such spellings the first in order is used.
func repoTable[T any](repos map[string]T, repo string) (entry T, name string, ok bool) {
	repo = strings.TrimSpace(repo)
	if entry, ok = repos[repo]; ok {
		return entry, repo, true
	}
	if name, ok = repoSpelling(maps.Keys(repos), repo); ok {
		entry = repos[name]
	}
	return entry, name, ok
}

// repoSpelling is the name among names that stands for repo: the exact one,
// else the first in order that differs only in capitalization or padding.
func repoSpelling(names iter.Seq[string], repo string) (found string, ok bool) {
	for name := range names {
		if name == repo {
			return name, true
		}
		if strings.EqualFold(strings.TrimSpace(name), repo) && (!ok || name < found) {
			found, ok = name, true
		}
	}
	return found, ok
}

// readConfigFile returns a config file's contents as an immutable string,
// re-reading the file only when its stat changed (#3073, #3190). The daemon
// loads several config sections on every worker tick for every repository, and
// each load used to read the whole file again: on the live fleet that was most
// of the daemon's allocation. Returning a string lets callers share the cached
// text without copying or aliasing hazards; a caller that edits the file reads
// it with os.ReadFile instead. A leading UTF-8 byte order mark is dropped: the
// line readers would take it for part of the first heading (#3130).
func readConfigFile(path string) (string, error) {
	before, changed, ok := statConfigFile(path)
	if ok {
		configFile.Lock()
		hit := configFile.path == path && configFile.stat == before
		content := configFile.content
		configFile.Unlock()
		if hit {
			return content, nil
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	content := strings.TrimPrefix(string(raw), "\ufeff")
	if !ok || time.Since(changed) < configFileRacyWindow {
		return content, nil
	}
	// Keep the string only if the file did not change while it was read.
	if after, _, ok := statConfigFile(path); !ok || after != before || int64(len(raw)) != before.size {
		return content, nil
	}
	configFile.Lock()
	configFile.path, configFile.stat, configFile.content = path, before, content
	configFile.Unlock()
	return content, nil
}
