package toolchain

import (
	"crypto/sha256"
	"encoding/binary"
	"io"
	"io/fs"
	"sync"
	"sync/atomic"
	"time"
)

// CONTENT DIGESTS ARE MEMOIZED BY FILE VERSION (#2964). Every read-only review
// dispatch digests the runtime source, the published runtime copy and the Go
// toolchain's executables; on the live host that re-read the same unchanged
// bytes at about 18 s of CPU per 120 s under review load. A digest is now kept
// against the fstat of the descriptor that was read, and an unchanged tree
// costs the stats the walk already makes.
//
// WHAT MAKES A KEY NAME ONE CONTENT, and the guard it needs:
//
//   - The key is (dev, inode, size, mode, mtime, ctime) from fstat of the open
//     descriptor, the same object the digest reads. No unprivileged write or
//     chmod leaves ctime alone, and ctime cannot be set from user space, so a
//     changed file presents a new key and is read again.
//   - The kernel stamps ctime from a coarse clock, so two writes inside one
//     tick share it. A version is therefore memoized only when its ctime and
//     mtime are older than contentSettle at a clock read taken AFTER the fstat
//     and BEFORE the read: every write that could share that ctime happened
//     before the read, so the bytes read are the last bytes that key can name.
//     A newer file is digested in full every time until it settles (git's
//     racily-clean rule).
//   - The settle test compares file timestamps with this host's clock, which
//     holds for local filesystems. A network filesystem whose server clock
//     runs more than contentSettle behind could admit a version whose tick is
//     still open; the trees this package reads are local installations and
//     the engine's own home.
//   - A miss of any kind, including a platform without these stat fields, is a
//     full read. The memo can only skip work, never change a result that a
//     full read of the same descriptors would give.
const contentSettle = 2 * time.Second

// contentKey identifies one version of a regular file.
type contentKey struct {
	dev, ino     uint64
	size         int64
	mode         uint32
	mtime, ctime int64
}

// settledContentKey returns info's key and whether a digest of it may be
// memoized: info must come from fstat of the descriptor about to be read, and
// now must be read after that fstat.
func settledContentKey(info fs.FileInfo, now time.Time) (contentKey, bool) {
	key, ok := statContentKey(info)
	if !ok {
		return contentKey{}, false
	}
	settled := now.Add(-contentSettle).UnixNano()
	return key, key.ctime < settled && key.mtime < settled
}

// memoTable is a bounded map; reaching the bound forgets every entry, which
// costs one full digest per tree and keeps a host that stages many trees from
// growing without limit.
type memoTable[K comparable, V any] struct {
	mu      sync.Mutex
	limit   int
	entries map[K]V
}

func (m *memoTable[K, V]) load(key K) (V, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.entries[key]
	return value, ok
}

func (m *memoTable[K, V]) store(key K, value V) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil || len(m.entries) >= m.limit {
		m.entries = make(map[K]V)
	}
	m.entries[key] = value
}

// fileDigests holds per-file sha256 sums for fingerprintExecutables.
var fileDigests = &memoTable[contentKey, [sha256.Size]byte]{limit: 1 << 16}

// treeDigests holds stageSource digests by treeContentKey.
var treeDigests = &memoTable[[sha256.Size]byte, string]{limit: 256}

// treeContentKey names the exact member list a stageSource digest covers: the
// count, then each member's relative name, length-framed, and content key. It
// is memoizable only when every member is.
func treeContentKey(members []stagedMember, now time.Time) ([sha256.Size]byte, bool) {
	sum := sha256.New()
	var scratch [8]byte
	word := func(value uint64) {
		binary.BigEndian.PutUint64(scratch[:], value)
		sum.Write(scratch[:])
	}
	word(uint64(len(members)))
	for _, member := range members {
		key, ok := settledContentKey(member.info, now)
		if !ok {
			return [sha256.Size]byte{}, false
		}
		word(uint64(len(member.relative)))
		_, _ = io.WriteString(sum, member.relative)
		for _, value := range []uint64{key.dev, key.ino, uint64(key.size), uint64(key.mode), uint64(key.mtime), uint64(key.ctime)} {
			word(value)
		}
	}
	return [sha256.Size]byte(sum.Sum(nil)), true
}

// contentClock is time.Now unless a test installs contentClockHook, which is
// how a test reaches a settled file without waiting contentSettle.
func contentClock() time.Time {
	if hook := contentClockHook.Load(); hook != nil {
		return (*hook)()
	}
	return time.Now()
}

// contentClockHook is unset in production. Single-installer and atomic for the
// same reason as openWindowHook.
var contentClockHook atomic.Pointer[func() time.Time]

func installContentClockHook(fn func() time.Time) (release func()) {
	if !contentClockHook.CompareAndSwap(nil, &fn) {
		panic("toolchain: contentClockHook is already installed; this seam admits one installer at a time")
	}
	return func() { contentClockHook.Store(nil) }
}

// contentReadHook is unset in production and fires before a digest reads a
// file's content, so a test can tell a memoized digest from a full one.
var contentReadHook atomic.Pointer[func(name string)]

func installContentReadHook(fn func(name string)) (release func()) {
	if !contentReadHook.CompareAndSwap(nil, &fn) {
		panic("toolchain: contentReadHook is already installed; this seam admits one installer at a time")
	}
	return func() { contentReadHook.Store(nil) }
}

func noteContentRead(name string) {
	if hook := contentReadHook.Load(); hook != nil {
		(*hook)(name)
	}
}
