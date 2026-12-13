package config

import (
	"bytes"
	"os"
	"sync"
	"syscall"
	"time"
)

// configFileRacyWindow is how much older than the read a file's modification
// time must be before its bytes are kept. A later write then always carries a
// different modification time, whatever the filesystem's timestamp
// granularity, so an unchanged stat proves unchanged bytes (Git's racy-clean
// rule). A file written moments ago is simply read again each time.
const configFileRacyWindow = 2 * time.Second

// configFileStat is what identifies one version of a config file.
type configFileStat struct {
	dev, ino uint64
	size     int64
	mtime    int64
}

var configFiles struct {
	sync.Mutex
	byPath map[string]cachedConfigFile
}

type cachedConfigFile struct {
	stat    configFileStat
	content []byte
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
	return configFileStat{
		dev: uint64(sys.Dev), ino: uint64(sys.Ino),
		size: info.Size(), mtime: info.ModTime().UnixNano(),
	}, info.ModTime(), true
}

// readConfigFile returns a config file's bytes, re-reading the file only when
// its stat changed (#3073). The daemon loads several config sections on every
// worker tick for every repository, and each load used to read the whole file
// again: on the live fleet that was most of the daemon's allocation. The
// returned slice is shared with every other reader and must never be
// written; a caller that edits the file reads it with os.ReadFile instead.
func readConfigFile(path string) ([]byte, error) {
	before, modTime, ok := statConfigFile(path)
	if ok {
		configFiles.Lock()
		cached, hit := configFiles.byPath[path]
		configFiles.Unlock()
		if hit && cached.stat == before {
			return cached.content, nil
		}
	}
	content, err := os.ReadFile(path)
	if err != nil || !ok || time.Since(modTime) < configFileRacyWindow {
		return content, err
	}
	// Keep the bytes only if the file did not change while it was read.
	if after, _, ok := statConfigFile(path); !ok || after != before || int64(len(content)) != before.size {
		return content, nil
	}
	configFiles.Lock()
	if configFiles.byPath == nil {
		configFiles.byPath = make(map[string]cachedConfigFile)
	}
	configFiles.byPath[path] = cachedConfigFile{stat: before, content: bytes.Clone(content)}
	configFiles.Unlock()
	return content, nil
}
