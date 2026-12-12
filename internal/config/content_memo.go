package config

import "sync"

// contentMemo remembers one loader's last parse, keyed by the config path and
// the file's exact bytes. The daemon re-reads some sections on every worker
// tick and for every queued job so that an edit applies on the next tick; the
// read stays, but an unchanged file is not parsed again (#2913). Any change to
// the bytes, however small, parses afresh, so freshness is exactly that of an
// uncached load. The parse must depend on nothing but the bytes, and clone
// must copy everything a caller could mutate, so no caller sees another's
// edits to a returned value. Only a successful parse is kept: an error chain
// can hold mutable values (a *strconv.NumError, a joined tree), so bytes that
// fail to parse are parsed afresh on every load, as without the memo.
type contentMemo[T any] struct {
	mu      sync.Mutex
	valid   bool
	path    string
	content string
	value   T
}

func (m *contentMemo[T]) load(path string, content []byte, parse func([]byte) (T, error), clone func(T) T) (T, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.valid || m.path != path || m.content != string(content) {
		value, err := parse(content)
		if err != nil {
			var zero T
			return zero, err
		}
		m.value, m.path, m.content, m.valid = value, path, string(content), true
	}
	return clone(m.value), nil
}
