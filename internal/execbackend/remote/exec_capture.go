package remote

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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
// captureDir is the one definition of a capture's location: the capture id,
// $1, below the guest's $TMPDIR. Capture and replay both run with the
// command's environment, so it resolves to the same absolute path.
// captureHelperPATH finds the wrapper's own helpers (mkdir, tee, cat) whatever
// PATH the caller passed. The wrapper keeps its bookkeeping in positional
// parameters, never in a shell variable: an assignment to a variable the
// caller exported would change the command's environment.
const (
	captureDir        = `"${TMPDIR:-/tmp}/gitmoot-exec-$1"`
	captureHelperPATH = `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`
	// captureShell starts both scripts by absolute path: a request runs
	// under the caller's PATH, which need not find a shell.
	captureShell = "/bin/sh"
)

// captureExecScript runs the command its arguments name, under the caller's
// own PATH (unset if the caller left it unset): exec starts the external
// executable envd would have started, never a shell builtin of the same name,
// with its argv as requested and the environment the shell passes on. A
// shell passes on only entries whose names are shell identifiers, and some
// shells read a command name starting with "-" as an option to exec, so such
// a request is never wrapped (captureExecWrappable).
// The capture completes only when every writer has closed the pipes, as a
// direct envd stream does, so a descendant's late output is in the copy. The
// copy is marked complete only after both tees succeeded; a copy that could
// not be written fails the command with exit 125 instead of reporting its
// status, and a replay refuses an unmarked copy. Otherwise the command's own
// status is the wrapper's. The files stay until the sandbox is destroyed.
//
// Arguments: the capture id, the command and its arguments. After the set:
// $1 directory, $2 PATH set or empty, $3 PATH, $4 id, then the command.
// Every helper takes the capture path after "--": a relative $TMPDIR may
// begin with "-" and must not read as options.
const captureExecScript = `set -- ` + captureDir + ` "${PATH+set}" "${PATH-}" "$@"; ` + captureHelperPATH + `
mkdir -m 700 -p -- "$1" || exit 125
{ { ( if [ -n "$2" ]; then PATH=$3; else unset PATH; fi; shift 4; exec "$@" ) 2>&1 1>&3 3>&-; echo "$?" >"$1/status"; } | { tee -- "$1/err" >&2 3>&-; echo "$?" >"$1/err.tee"; }; } 3>&1 | tee -- "$1/out"
o=$?
read -r s <"$1/status" && read -r e <"$1/err.tee" && [ "$o" = 0 ] && [ "$e" = 0 ] && : >"$1/complete" || { echo "gitmoot-exec: could not keep a copy of this command's output" >&2; exit 125; }
exit "$s"`

// captureReplayScript prints a complete copy, or fails if the copy was never
// marked complete.
const captureReplayScript = `set -- ` + captureDir + `; ` + captureHelperPATH + `
[ -f "$1/complete" ] && cat -- "$1/out" && cat -- "$1/err" >&2`

// captureExecWrappable reports whether the wrapper starts request exactly as
// envd would. It fails safe: anything the shell could change runs unwrapped,
// as it would without the capture. That is a name exec could read as an
// option, an environment name that is not a shell identifier (a shell drops
// it), and a variable a shell manages (captureShellManaged), whose requested
// value may not reach the command.
func captureExecWrappable(request e2b.StartRequest) bool {
	if strings.HasPrefix(request.Name, "-") {
		return false
	}
	for _, entry := range request.Env {
		name, _, _ := strings.Cut(entry, "=")
		if name == "" || name[0] >= '0' && name[0] <= '9' || captureShellManaged(name) {
			return false
		}
		for i := 0; i < len(name); i++ {
			c := name[i]
			if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
				return false
			}
		}
	}
	return true
}

// captureShellManaged reports whether name is a variable a shell used as
// /bin/sh (dash, busybox ash, or bash in any version) may assign, reset,
// unset or regenerate itself, so the command could see another value than
// the caller requested. The set is the shells' documented variables, not a
// probe of one version: every name in bash's "Shell Variables" that bash
// sets (all BASH*, EPOCH*, COMP_* and READLINE_* names among them), and the
// POSIX shell parameters dash and busybox set. Variables a shell only reads
// (HOME, LANG, TERM, TMPDIR, MAIL, HISTFILE...) pass through unchanged and
// are not in it, so ordinary runtime environments keep their capture.
func captureShellManaged(name string) bool {
	for _, prefix := range []string{"BASH", "EPOCH", "COMP_", "READLINE_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return slices.Contains(captureShellManagedNames, name)
}

// captureShellManagedNames are the managed variables captureShellManaged's
// prefixes do not cover. Probed with env NAME=value sh -c 'exec printenv
// NAME', dash changes IFS, PWD, PPID and OPTIND, busybox also SHLVL, and bash
// 5.2 PWD, SHLVL, PPID, SHELLOPTS, UID, EUID, GROUPS and FUNCNAME; the rest
// are variables the manuals say the shell sets.
var captureShellManagedNames = []string{
	"_", "CHILD_MAX", "COPROC", "COMPREPLY", "DIRSTACK", "ENV", "EUID", "FUNCNAME", "FUNCNEST", "GROUPS",
	"HISTCMD", "HOSTNAME", "HOSTTYPE", "IFS", "LINENO", "MACHTYPE", "MAPFILE", "OLDPWD", "OPTARG", "OPTERR",
	"OPTIND", "OSTYPE", "PIPESTATUS", "POSIXLY_CORRECT", "PPID", "PS1", "PS2", "PS4", "PWD", "RANDOM",
	"REPLY", "SECONDS", "SHELLOPTS", "SHLVL", "SRANDOM", "UID",
}

// captureExecRequest wraps request so the sandbox keeps a complete copy of its
// output under id. The environment stays in the request's environment only.
func captureExecRequest(request e2b.StartRequest, id string) e2b.StartRequest {
	wrapped := request
	wrapped.Name = captureShell
	args := make([]string, 0, 5+len(request.Args))
	args = append(args, "-c", captureExecScript, "gitmoot-exec", id, request.Name)
	wrapped.Args = append(args, request.Args...)
	return wrapped
}

// capturedStream answers a wrapped command. A stream that never detached is
// complete as streamed; one that did is answered from the sandbox's copy when
// that copy is complete, and otherwise keeps what was streamed.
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
		return result, commandLost(err)
	}
	replayed, replayErr := runEnvd(s.ctx, s.envd, e2b.StartRequest{
		Name:           captureShell,
		Args:           []string{"-c", captureReplayScript, "gitmoot-replay", s.id},
		Dir:            s.request.Dir,
		Env:            s.request.Env,
		MaxOutputBytes: s.request.MaxOutputBytes,
	})
	// A caller that cancelled while the copy was read back sees its
	// cancellation, even when the read finished before noticing it.
	if replayErr == nil {
		replayErr = s.ctx.Err()
	}
	if replayErr != nil {
		// The command ended; only the read-back failed. A loss of the
		// replay helper stays in the chain for diagnosis and is never
		// marked as a loss of the command.
		return result, fmt.Errorf("%w; reading the sandbox's copy of its output failed: %w", gap, replayErr)
	}
	result.Stdout, result.Stderr = replayed.Stdout, replayed.Stderr
	return result, gap.ProcessErr
}

// commandStream answers a command that runs unwrapped: its stream is the
// command's own, so a provider loss on it is the command's.
type commandStream struct {
	stream *e2b.Stream
}

func (s commandStream) Wait() (execbackend.ExecResult, error) {
	result, err := s.stream.Wait()
	return result, commandLost(err)
}

// commandLost marks a provider loss on the requested command's own stream as
// execbackend.CommandLostError (#3141). Callers pass only that stream's
// error, never a helper's.
func commandLost(err error) error {
	var lost *e2b.ProviderLostError
	if !errors.As(err, &lost) {
		return err
	}
	return &execbackend.CommandLostError{Reason: lost.Reason, Err: err}
}
