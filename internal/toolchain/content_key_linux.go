//go:build linux

package toolchain

import (
	"io/fs"
	"syscall"
)

// statContentKey reads the key fields from an fstat result.
func statContentKey(info fs.FileInfo) (contentKey, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return contentKey{}, false
	}
	return contentKey{
		dev:   uint64(stat.Dev),
		ino:   uint64(stat.Ino),
		size:  stat.Size,
		mode:  uint32(stat.Mode),
		mtime: stat.Mtim.Nano(),
		ctime: stat.Ctim.Nano(),
	}, true
}
