package remote

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
)

// A remote command's envd stream can drop and be reattached (#3047), and
// Connect does not replay what the process wrote while detached. A command
// whose output is read at its end (no live Output writer, which is how the
// runtimes run) therefore streams as before while tee keeps a copy of its
// stdout and stderr in the sandbox. A stream that was detached at any point is
// answered from that copy once the process has ended, so the caller never
// parses output with a hole in it; output streamed before an interruption the
// copy cannot repair (cancellation, a lost sandbox) is still returned. A
// command with a live Output writer is not wrapped, and a gap in its stream
// fails it.
//
// The capture completes only when every writer has closed the pipes, as a
// direct envd stream does, so a descendant's late output is in the copy. A
// copy that could not be written fails the command with exit 125 rather than
// leave a replay with less than was streamed; otherwise the command's own
// status is the wrapper's. $1 names the capture directory below $TMPDIR; the
// rest is the command. The files stay until the sandbox is destroyed.
const captureExecScript = `d="${TMPDIR:-/tmp}/gitmoot-exec-$1"; shift
mkdir -m 700 -p "$d" || exit 125
{ { "$@" 2>&1 1>&3 3>&-; echo "$?" >"$d/status"; } | { tee "$d/err" >&2 3>&-; echo "$?" >"$d/err.tee"; }; } 3>&1 | tee "$d/out"
o=$?
read -r s <"$d/status" && read -r e <"$d/err.tee" && [ "$o" = 0 ] && [ "$e" = 0 ] || { echo "gitmoot-exec: could not keep a copy of this command's output" >&2; exit 125; }
exit "$s"`

const captureReplayScript = `d="${TMPDIR:-/tmp}/gitmoot-exec-$1"; cat "$d/out" && cat "$d/err" >&2`

// captureExecRequest wraps request so the sandbox keeps a complete copy of its
// output under id.
func captureExecRequest(request e2b.StartRequest, id string) e2b.StartRequest {
	wrapped := request
	wrapped.Name = "sh"
	wrapped.Args = append([]string{"-c", captureExecScript, "gitmoot-exec", id, request.Name}, request.Args...)
	return wrapped
}

// newCaptureID names one command's capture directory.
func newCaptureID() string { return rand.Text() }

// capturedStream answers a wrapped command. A stream that never detached is
// complete as streamed; one that did is answered from the sandbox's copy.
type capturedStream struct {
	ctx     context.Context
	envd    *e2b.Envd
	request e2b.StartRequest
	id      string
	stream  *e2b.Stream
}

func (s *capturedStream) Wait() (execbackend.ExecResult, error) {
	result, err := s.stream.Wait()
	result.Command, result.Args = s.request.Name, append([]string(nil), s.request.Args...)
	var gap *e2b.StreamGapError
	if !errors.As(err, &gap) {
		return result, err
	}
	replayed, replayErr := runEnvd(s.ctx, s.envd, e2b.StartRequest{
		Name:           "sh",
		Args:           []string{"-c", captureReplayScript, "gitmoot-replay", s.id},
		Dir:            s.request.Dir,
		Env:            s.request.Env,
		MaxOutputBytes: s.request.MaxOutputBytes,
	})
	if replayErr != nil {
		return result, fmt.Errorf("%w; reading the sandbox's copy of its output failed: %w", gap, replayErr)
	}
	result.Stdout, result.Stderr = replayed.Stdout, replayed.Stderr
	return result, gap.ProcessErr
}
