package toolchain

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"
)

// A field added to contentKey must reach the tree key, or two trees that
// differ only in that field share a memoized digest (#2969).
func TestContentKeyEncodingCoversEveryField2969(t *testing.T) {
	base := contentKey{dev: 1, ino: 2, size: 3, mode: 4, mtime: 5, ctime: 6}
	encoded := base.appendBinary(nil)
	if fields, words := reflect.TypeOf(base).NumField(), len(encoded)/8; fields != words {
		t.Fatalf("contentKey has %d fields but appendBinary writes %d words", fields, words)
	}
	for name, changed := range map[string]contentKey{
		"dev":   {dev: 9, ino: 2, size: 3, mode: 4, mtime: 5, ctime: 6},
		"ino":   {dev: 1, ino: 9, size: 3, mode: 4, mtime: 5, ctime: 6},
		"size":  {dev: 1, ino: 2, size: 9, mode: 4, mtime: 5, ctime: 6},
		"mode":  {dev: 1, ino: 2, size: 3, mode: 9, mtime: 5, ctime: 6},
		"mtime": {dev: 1, ino: 2, size: 3, mode: 4, mtime: 9, ctime: 6},
		"ctime": {dev: 1, ino: 2, size: 3, mode: 4, mtime: 5, ctime: 9},
	} {
		if bytes.Equal(changed.appendBinary(nil), encoded) {
			t.Errorf("changing %s does not change the encoding", name)
		}
	}
}

// The tree key costs a fixed number of allocations however many members the
// tree has (#2969: it used to allocate once per member).
func TestTreeContentKeyAllocationsDoNotGrowWithMembers2969(t *testing.T) {
	dir := t.TempDir()
	members := make([]stagedMember, 0, 50)
	for i := range 50 {
		path := filepath.Join(dir, strconv.Itoa(i))
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		members = append(members, stagedMember{relative: strconv.Itoa(i), info: info})
	}
	now := time.Now().Add(time.Hour)
	if _, ok := treeContentKey(members, now); !ok {
		t.Fatal("tree is not memoizable; the test proves nothing")
	}
	one := testing.AllocsPerRun(50, func() { treeContentKey(members[:1], now) })
	all := testing.AllocsPerRun(50, func() { treeContentKey(members, now) })
	if all > one {
		t.Fatalf("tree key allocates %.0f times for 1 member and %.0f for %d", one, all, len(members))
	}
}
