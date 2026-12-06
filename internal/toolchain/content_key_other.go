//go:build !linux

package toolchain

import "io/fs"

// statContentKey memoizes nothing outside Linux: every digest is a full read.
func statContentKey(fs.FileInfo) (contentKey, bool) {
	return contentKey{}, false
}
