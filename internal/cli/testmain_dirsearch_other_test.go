//go:build !linux

package cli

import "golang.org/x/sys/unix"

// searchDirFlags opens a directory for resolving names in it. Without
// O_PATH this needs read permission on each directory walked.
const searchDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
