package cli

import "golang.org/x/sys/unix"

// procfsWalk: linux has /proc/self/cwd, so temp-root spellings are walked.
const procfsWalk = true

// searchDirFlags opens a directory for resolving names in it only. O_PATH
// needs search permission, not read, so a seat that may traverse / but not
// list it can still walk a path (#2970 review).
const searchDirFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC
