package github

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"sync"
)

const maxConditionalBodyBytes = 1 << 20

// maxConditionalCacheBytes bounds the cached bodies of the whole process.
// Commit-keyed reads (check runs, combined status, compare) add a key per
// commit, so without a bound the cache grows for the daemon's lifetime
// (#3001). Over the bound, arbitrary entries are dropped down to three
// quarters of it; a dropped entry costs one full read the next time.
const maxConditionalCacheBytes = 64 << 20

// maxListPageEntries bounds listPages the same way; it is reset when full.
const maxListPageEntries = 20000

type conditionalCacheEntry struct {
	etag string
	body []byte
}

var conditionalRequests = struct {
	sync.RWMutex
	enabled bool
	entries map[string]conditionalCacheEntry
	// bytes is the total size of the cached bodies.
	bytes int
	// listPages remembers, per page-one key of a page-wise list read, how many
	// pages the last complete read of that list took (#2952).
	listPages map[string]int
}{
	enabled:   true,
	entries:   map[string]conditionalCacheEntry{},
	listPages: map[string]int{},
}

// ConditionalRequestStats describes the polling reads made by one GhClient.
// Calls counts ETag-capable requests; Misses also includes every other REST GET.
type ConditionalRequestStats struct {
	Calls  int
	Misses int
}

// ConfigureConditional enables or disables ETag conditional polling reads for
// the process. The response cache is process-global because daemon polling
// constructs a fresh GhClient for every repository tick.
func ConfigureConditional(enabled bool) {
	conditionalRequests.Lock()
	conditionalRequests.enabled = enabled
	if !enabled {
		conditionalRequests.entries = map[string]conditionalCacheEntry{}
		conditionalRequests.bytes = 0
		conditionalRequests.listPages = map[string]int{}
	}
	conditionalRequests.Unlock()
}

func conditionalEnabled() bool {
	conditionalRequests.RLock()
	defer conditionalRequests.RUnlock()
	return conditionalRequests.enabled
}

// loadListPages returns how many pages the list keyed by its first page took
// last time, or 0 when unknown.
func loadListPages(key string) int {
	conditionalRequests.RLock()
	defer conditionalRequests.RUnlock()
	return conditionalRequests.listPages[key]
}

func storeListPages(key string, pages int) {
	conditionalRequests.Lock()
	if _, known := conditionalRequests.listPages[key]; !known && len(conditionalRequests.listPages) >= maxListPageEntries {
		conditionalRequests.listPages = map[string]int{}
	}
	conditionalRequests.listPages[key] = pages
	conditionalRequests.Unlock()
}

// conditionalRequestKey is the cache key of the `gh api` call with arguments
// args (everything after "api"). It is the one key builder: the read that
// stores an entry and the eviction that drops it both pass endpoint arguments
// here, so they cannot disagree on the prefix (#2956, #2959).
func conditionalRequestKey(repo Repository, args []string) string {
	host := strings.TrimSpace(os.Getenv("GH_HOST"))
	if host == "" {
		host = "github.com"
	}
	// Length-prefix each literal arg so distinct argv lists cannot collide even
	// when values contain spaces or separators.
	var fingerprint strings.Builder
	for _, arg := range append([]string{"api"}, args...) {
		fingerprint.WriteString(strconv.Itoa(len(arg)))
		fingerprint.WriteByte(':')
		fingerprint.WriteString(arg)
	}
	return strings.ToLower(host) + "|" + repo.FullName() + "|" + fingerprint.String()
}

func loadConditionalEntry(key string) (conditionalCacheEntry, bool) {
	conditionalRequests.RLock()
	entry, ok := conditionalRequests.entries[key]
	conditionalRequests.RUnlock()
	if ok {
		entry.body = append([]byte(nil), entry.body...)
	}
	return entry, ok
}

func storeConditionalEntry(key, etag string, body []byte) {
	conditionalRequests.Lock()
	defer conditionalRequests.Unlock()
	dropConditionalEntryLocked(key)
	if etag == "" || len(body) > maxConditionalBodyBytes {
		return
	}
	conditionalRequests.entries[key] = conditionalCacheEntry{
		etag: etag,
		body: append([]byte(nil), body...),
	}
	conditionalRequests.bytes += len(body)
	if conditionalRequests.bytes <= maxConditionalCacheBytes {
		return
	}
	for other := range conditionalRequests.entries {
		if conditionalRequests.bytes <= maxConditionalCacheBytes/4*3 {
			break
		}
		if other != key {
			dropConditionalEntryLocked(other)
		}
	}
}

func evictConditionalEntry(key string) {
	conditionalRequests.Lock()
	dropConditionalEntryLocked(key)
	conditionalRequests.Unlock()
}

func dropConditionalEntryLocked(key string) {
	if entry, ok := conditionalRequests.entries[key]; ok {
		conditionalRequests.bytes -= len(entry.body)
		delete(conditionalRequests.entries, key)
	}
}

type conditionalResponse struct {
	status  int
	etag    string
	body    []byte
	headers bool
}

// parseConditionalResponse strips one or more leading HTTP status/header blocks.
// gh may emit HTTP/1.1 or HTTP/2(.0), CRLF or LF, and proxy/interim blocks before
// the final response. Header names are case-insensitive; ETag values are retained
// byte-for-byte apart from the header's optional surrounding whitespace.
func parseConditionalResponse(output []byte) conditionalResponse {
	rest := output
	parsed := conditionalResponse{body: output}
	for {
		lineEnd, _ := firstLineEnd(rest)
		if lineEnd < 0 {
			return parsed
		}
		status, ok := parseHTTPStatusLine(string(rest[:lineEnd]))
		if !ok {
			return parsed
		}
		blockEnd, blockSep := firstHeaderEnd(rest)
		if blockEnd < 0 {
			return parsed
		}
		block := rest[:blockEnd]
		etag := ""
		lines := strings.Split(strings.ReplaceAll(string(block), "\r\n", "\n"), "\n")
		for _, line := range lines[1:] {
			name, value, found := strings.Cut(line, ":")
			if found && strings.EqualFold(strings.TrimSpace(name), "etag") {
				etag = strings.TrimSpace(value)
			}
		}
		rest = rest[blockEnd+blockSep:]
		parsed = conditionalResponse{status: status, etag: etag, body: rest, headers: true}
		// Continue only when another complete HTTP block starts immediately.
		nextLineEnd, _ := firstLineEnd(rest)
		if nextLineEnd < 0 {
			return parsed
		}
		if _, ok := parseHTTPStatusLine(string(rest[:nextLineEnd])); !ok {
			return parsed
		}
	}
}

func firstLineEnd(data []byte) (int, int) {
	for i, b := range data {
		if b == '\n' {
			if i > 0 && data[i-1] == '\r' {
				return i - 1, 2
			}
			return i, 1
		}
	}
	return -1, 0
}

func firstHeaderEnd(data []byte) (int, int) {
	crlf := bytes.Index(data, []byte("\r\n\r\n"))
	lf := bytes.Index(data, []byte("\n\n"))
	if crlf >= 0 && (lf < 0 || crlf <= lf) {
		return crlf, 4
	}
	if lf >= 0 {
		return lf, 2
	}
	return -1, 0
}

func parseHTTPStatusLine(line string) (int, bool) {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 2 || !strings.HasPrefix(strings.ToUpper(fields[0]), "HTTP/") {
		return 0, false
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil || status < 100 || status > 599 {
		return 0, false
	}
	return status, true
}
