//go:build linux

package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ExecNoNetwork replaces the calling process with argv after installing a
// seccomp filter that leaves it no way to open a network endpoint (#2866):
// socket, io_uring_setup and pidfd_getfd fail with EACCES for it and every
// descendant, as does any x32 or foreign-architecture syscall. It needs no
// privilege (no_new_privs makes the filter unprivileged), so it holds for a
// root daemon and an unprivileged test runner alike, and it returns an error
// instead of running argv unconfined wherever it cannot be installed.
//
// The boundary is the process's own sockets. A root process can still act
// through other host services (files another service reads, for example),
// so it confines an owner-configured program from reaching the network
// directly; it is not a container.
func ExecNoNetwork(argv []string) error {
	if len(argv) == 0 || !filepath.IsAbs(argv[0]) {
		return fmt.Errorf("no-network exec needs an absolute program path, got %q", argv)
	}
	arch, ok := seccompArches[runtime.GOARCH]
	if !ok {
		return fmt.Errorf("no-network sandbox is not supported on linux/%s; proven only on linux/amd64", runtime.GOARCH)
	}
	// The filter binds to the calling thread, which is the one that execs.
	runtime.LockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs: %w", err)
	}
	filter := noNetworkFilter(arch)
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if _, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, 0, uintptr(unsafe.Pointer(&program))); errno != 0 {
		return fmt.Errorf("install no-network seccomp filter: %w", errno)
	}
	return fmt.Errorf("exec %s: %w", argv[0], unix.Exec(argv[0], argv, os.Environ()))
}

// noNetworkFilter fails socket, io_uring_setup and pidfd_getfd, every x32
// syscall and any foreign architecture with EACCES, and allows the rest.
func noNetworkFilter(arch seccompArch) []unix.SockFilter {
	deny := seccompRetErrno | uint32(unix.EACCES)
	prog := []unix.SockFilter{
		stmt(bpfLD|bpfW|bpfABS, seccompDataArch),
		jump(bpfJMP|bpfJEQ|bpfK, arch.audit, 1, 0),
		stmt(bpfRET|bpfK, deny),
		stmt(bpfLD|bpfW|bpfABS, seccompDataNR),
	}
	if arch.x32Bit != 0 {
		prog = append(prog,
			jump(bpfJMP|bpfJGE|bpfK, arch.x32Bit, 0, 1),
			stmt(bpfRET|bpfK, deny),
		)
	}
	return append(prog,
		jump(bpfJMP|bpfJEQ|bpfK, arch.socket, 3, 0),
		jump(bpfJMP|bpfJEQ|bpfK, arch.ioUringSetup, 2, 0),
		jump(bpfJMP|bpfJEQ|bpfK, arch.pidfdGetfd, 1, 0),
		stmt(bpfRET|bpfK, seccompRetAllow),
		stmt(bpfRET|bpfK, deny),
	)
}
