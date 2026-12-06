//go:build !linux

package cli

import "golang.org/x/sys/unix"

// Without procfs no spelling resolves through /proc, and without O_PATH the
// walk would need read permission on every ancestor, rejecting a TMPDIR a
// seat may traverse but not list (#2970 review). So it is not walked.
const procfsWalk = false

// searchDirFlags is unused here; it keeps the shared walk compiling.
const searchDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
