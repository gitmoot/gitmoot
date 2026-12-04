package execbackend

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/sandbox"
)

// TestMain serves the no-network re-exec: runUploadGate starts the running
// binary as sandbox.NoNetworkExecCommand, which in tests is this test binary.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == sandbox.NoNetworkExecCommand {
		os.Exit(sandbox.RunNoNetworkExec(os.Args[2:], os.Stderr))
	}
	os.Exit(m.Run())
}

// #2866: the upload gate runs without network access. The gate below exits 0
// only when every way it tries to reach the network is refused: a TCP connect
// to a listener on the host from a descendant it execs, and, from python, a
// socket, an io_uring ring (whose operations can open sockets) and
// pidfd_getfd (which can copy a socket out of another process). Run directly,
// the same gate is the positive control: it reaches the listener.
func TestUploadGateRunsWithoutNetworkAccess(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("the no-network sandbox is proven only on linux/amd64")
	}
	for _, tool := range []string{"/bin/bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available: %v", tool, err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = conn.Close()
		}
	}()
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	gate := filepath.Join(t.TempDir(), "gate.sh")
	script := `#!/bin/bash
if /bin/bash -c 'exec 3<>/dev/tcp/127.0.0.1/` + port + `' 2>/dev/null; then echo "reached the host listener" >&2; exit 9; fi
exec python3 - <<'PY'
import ctypes, errno, socket, sys
libc = ctypes.CDLL(None, use_errno=True)
def denied(nr, *args):
    ctypes.set_errno(0)
    return libc.syscall(nr, *args) == -1 and ctypes.get_errno() == errno.EACCES
try:
    socket.socket(socket.AF_INET, socket.SOCK_DGRAM).close()
    sys.exit("opened a socket")
except PermissionError:
    pass
params = ctypes.create_string_buffer(120)
if not denied(425, 1, params):
    sys.exit("io_uring_setup was not refused")
if not denied(438, -1, 0, 0):
    sys.exit("pidfd_getfd was not refused")
PY
`
	if err := os.WriteFile(gate, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	control := exec.Command(gate, "commit")
	control.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	output, err := control.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 9 {
		t.Fatalf("unconfined control = %v (%s), want exit 9 after reaching the listener", err, output)
	}
	before := accepted.Load()
	if err := runUploadGate(context.Background(), gate, time.Minute, t.TempDir(), "commit"); err != nil {
		t.Fatalf("confined gate: %v, want every network attempt refused", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := accepted.Load(); got != before {
		t.Fatalf("listener accepted %d connections from the confined gate, want none", got-before)
	}
}

// #2866: the wrapper never runs a program it cannot confine.
func TestNoNetworkExecRefusesWhatItCannotConfine(t *testing.T) {
	var stderr strings.Builder
	if code := sandbox.RunNoNetworkExec([]string{"--", "relative-gate"}, &stderr); code == 0 || !strings.Contains(stderr.String(), "absolute program path") {
		t.Fatalf("relative program: code=%d stderr=%q, want a refusal", code, stderr.String())
	}
	if code := sandbox.RunNoNetworkExec([]string{"/bin/true"}, &stderr); code == 0 {
		t.Fatalf("missing --: code=%d, want a refusal", code)
	}
}
