package remote

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
)

// A remote command's envd stream can drop and be reattached (#3047), and
// Connect does not replay what the process wrote while detached. A command
// whose output is only read at its end (no live Output writer, which is how
// the runtimes run) therefore writes stdout and stderr to files in the sandbox
// and prints them once it exits. A stream that was detached at any point is
// then answered from those files, so the caller never parses output with a
// hole in it. A command with a live Output writer streams as before, and a gap
// in its stream fails it.
//
// $1 names the capture directory below $TMPDIR; the rest is the command. The
// files stay until the sandbox is destroyed: a replay may need them after the
// command has printed them.
const (
	captureExecScript   = `d="${TMPDIR:-/tmp}/gitmoot-exec-$1"; shift; mkdir -m 700 -p "$d" || exit 125; "$@" >"$d/out" 2>"$d/err"; s=$?; cat "$d/out"; cat "$d/err" >&2; exit "$s"`
	captureReplayScript = `d="${TMPDIR:-/tmp}/gitmoot-exec-$1"; cat "$d/out" && cat "$d/err" >&2`
)

// captureExecRequest wraps request so the sandbox keeps a complete copy of its
// output under id.
func captureExecRequest(request e2b.StartRequest, id string) e2b.StartRequest {
	wrapped := request
	wrapped.Name = "sh"
	wrapped.Args = append([]string{"-c", captureExecScript, "gitmoot-exec", id, request.Name}, request.Args...)
	return wrapped
}

func newCaptureID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate remote output capture id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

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
		return result, fmt.Errorf("%w; reading the sandbox's copy of its output failed: %v", gap, replayErr)
	}
	result.Stdout, result.Stderr = replayed.Stdout, replayed.Stderr
	return result, gap.ProcessErr
}
