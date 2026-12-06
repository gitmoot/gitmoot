package toolchain

import (
	"crypto/sha256"
	"encoding/binary"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// SOURCE DIGESTS ARE MEMOIZED BY FILE VERSION (#2964). Every read-only review
// dispatch digests the runtime source, the published runtime copy and the Go
// toolchain's executables; on the live host that re-read the same unchanged
// bytes at about 18 s of CPU per 120 s under review load, 13 s of it on the
// sources. A source digest is now kept against the fstat of the descriptor
// that was read, so an unchanged source costs the stats the walk already
// makes. Published copies are still read in full on every verification.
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
//   - A digest is cached only if the descriptor still presents the same key
//     after the read, so bytes read across a concurrent write are never
//     filed under the version that preceded it.
//   - Timestamps are not a complete change record: a store through a shared
//     writable mapping whose page is already dirty does not stamp the file
//     again (and tmpfs never writes back to re-arm the stamp). So the memo
//     serves only IDENTITY - the name a source is published under - and never
//     VERIFICATION (see contentReuse). A source changed that way keeps its
//     previous identity for up to contentMemoLifetime, which selects the
//     previous genuine copy, itself verified by a full read; publishing a new
//     copy hashes the bytes it writes and must match the name.
//   - A miss of any kind, including a platform without these stat fields, is a
//     full read.
const contentSettle = 2 * time.Second

// contentReuse says whether a digest may come from the memo.
type contentReuse bool

const (
	// reuseSettledDigests: deriving the identity of a source installation.
	reuseSettledDigests contentReuse = true
	// readEveryByte: verifying a published copy, which is the check that a
	// tampered or crash-truncated copy is never handed to a seat.
	readEveryByte contentReuse = false
)

// contentMemoLifetime bounds how long a memoized digest is trusted: the
// longest a source changed without a timestamp update can keep its previous
// identity. Review dispatches run several times a minute under load, so most
// still hit; an idle daemon reads in full on its next dispatch.
const contentMemoLifetime = time.Minute

// contentKey identifies one version of a regular file.
type contentKey struct {
	dev, ino     uint64
	size         int64
	mode         uint32
	mtime, ctime int64
}

// appendBinary appends every field of k as one big-endian word, in
// declaration order, without allocating (#2969: binary.Append's reflection
// allocated once per tree member). TestContentKeyEncodingCoversEveryField2969
// fails when a field is added to contentKey and not here.
func (k contentKey) appendBinary(b []byte) []byte {
	for _, word := range [...]uint64{k.dev, k.ino, uint64(k.size), uint64(k.mode), uint64(k.mtime), uint64(k.ctime)} {
		b = binary.BigEndian.AppendUint64(b, word)
	}
	return b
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

// descriptorStillAt re-stats an open descriptor and reports whether it still
// presents key.
func descriptorStillAt(handle *os.File, key contentKey) bool {
	info, err := handle.Stat()
	if err != nil {
		return false
	}
	now, ok := statContentKey(info)
	return ok && now == key
}

// memoTable is a bounded map of entries that expire after
// contentMemoLifetime; reaching the bound forgets every entry, which costs
// one full digest per tree and keeps a host that stages many trees from
// growing without limit.
type memoTable[K comparable, V any] struct {
	mu      sync.Mutex
	limit   int
	entries map[K]memoEntry[V]
}

type memoEntry[V any] struct {
	value  V
	stored time.Time
}

// load returns the value stored for key, unless it was stored more than
// contentMemoLifetime before now or after now (a clock that moved back).
func (m *memoTable[K, V]) load(key K, now time.Time) (V, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[key]
	if !ok || now.Before(entry.stored) || now.Sub(entry.stored) > contentMemoLifetime {
		var zero V
		return zero, false
	}
	return entry.value, true
}

func (m *memoTable[K, V]) store(key K, value V, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil || len(m.entries) >= m.limit {
		m.entries = make(map[K]memoEntry[V])
	}
	m.entries[key] = memoEntry[V]{value: value, stored: now}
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
	// One buffer per tree, reused for each member's whole record (#2969):
	// encoding the key and converting the name each allocated per member.
	record := binary.BigEndian.AppendUint64(make([]byte, 0, 256), uint64(len(members)))
	sum.Write(record)
	for _, member := range members {
		key, ok := settledContentKey(member.info, now)
		if !ok {
			return [sha256.Size]byte{}, false
		}
		record = binary.BigEndian.AppendUint64(record[:0], uint64(len(member.relative)))
		record = append(record, member.relative...)
		record = key.appendBinary(record)
		sum.Write(record)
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
