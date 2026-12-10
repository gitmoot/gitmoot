package remote

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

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
//
// The copy is bounded (#3052). tee feeds each stream to a FIFO whose reader
// keeps only what a replay could use: in "tail" mode the last $5 bytes, which
// is all a replay returns under the request's MaxOutputBytes, and in "head"
// mode (no MaxOutputBytes) the first $5 bytes, where a copy that reached $5
// is one byte over captureCopyLimit and never complete. The reader
// (gitmoot_exec_copy) drains the rest, so a copy it cannot write never stops
// the stream.
//
// Waiting for the readers is bounded, whatever happened to their FIFOs. Once
// the command's streams have ended, a reader that has not finished within
// captureReaderGrace seconds (its tee never opened the FIFO, so it still
// waits to open it, or its copy stalls) is killed. A killed reader never
// records its copy's status, so the copy stays unmarked. The pids live in
// shell variables only once the command has ended, or inside the readers'
// own subshell.
//
// The capture completes only when every writer has closed the pipes, as a
// direct envd stream does, so a descendant's late output is in the copy. The
// copy is marked complete only after both tees and both readers succeeded
// within the bound, and a replay refuses an unmarked copy. A copy that could
// not be made or kept never changes the command's result: the status file is
// written before the command starts, so its exit status is recorded without
// new disk space, and a capture that cannot be set up runs the command
// unwrapped. The host retires the directory once it has the output
// (captureRetireScript).
//
// Arguments: the capture id, the bound, the mode, the command and its
// arguments. After the set: $1 directory, $2 PATH set or empty, $3 PATH, $4
// id, $5 bound, $6 mode, then the command; gitmoot_exec_run is the one place
// that turns them into the command, wrapped or not. Every helper takes the
// capture path after "--": a relative $TMPDIR may begin with "-" and must not
// read as options. Capture bookkeeping never writes to the command's stderr,
// and nothing that touches the capture runs as a special builtin in the main
// shell, whose failed redirection would end the wrapper before it reports the
// command's status.
const captureExecScript = `set -- ` + captureDir + ` "${PATH+set}" "${PATH-}" "$@"; ` + captureHelperPATH + `
gitmoot_exec_run() { if [ -n "$2" ]; then PATH=$3; else unset PATH; fi; shift 6; exec "$@"; }
gitmoot_exec_copy() { if [ "$3" = tail ]; then tail -c "$2"; else head -c "$2"; fi >"$1/$4"; echo "$?" >"$1/$4.copy"; cat >/dev/null; }
{ mkdir -m 700 -p -- "$1" && echo 999 >"$1/status" && mkfifo -m 600 -- "$1/out.pipe" "$1/err.pipe"; } 2>/dev/null || gitmoot_exec_run "$@"
( gitmoot_exec_copy "$1" "$5" "$6" out <"$1/out.pipe" & p=$!; gitmoot_exec_copy "$1" "$5" "$6" err <"$1/err.pipe" & q=$!; trap 'kill $p $q' TERM; wait ) >/dev/null 2>&1 &
{ { ( gitmoot_exec_run "$@" ) 2>&1 1>&3 3>&-; printf '%3d\n' "$?" 1<>"$1/status" 2>/dev/null; } | { tee -- "$1/err.pipe" >&2 2>/dev/null 3>&-; echo "$?" >"$1/err.tee" 2>/dev/null; }; } 3>&1 | tee -- "$1/out.pipe" 2>/dev/null
o=$?
r=$!
( sleep ` + captureReaderGrace + ` && kill $r ) >/dev/null 2>&1 &
w=$!
wait $r 2>/dev/null
kill $w 2>/dev/null
{ read -r s <"$1/status" && [ "$s" != 999 ]; } 2>/dev/null || { echo "gitmoot-exec: lost this command's exit status" >&2; exit 125; }
{ read -r e <"$1/err.tee" && read -r a <"$1/out.copy" && read -r b <"$1/err.copy" && [ "$o$e$a$b" = 0000 ] && { [ "$6" = tail ] || { x=$(wc -c <"$1/out") && y=$(wc -c <"$1/err") && [ "${x##* }" -lt "$5" ] && [ "${y##* }" -lt "$5" ]; }; } && ( : >"$1/complete" ); } 2>/dev/null
exit "$s"`

// captureCopyLimit bounds the sandbox's copy of each stream of a command
// without a MaxOutputBytes, whose host side keeps all of it. 64 MiB holds a
// long runtime transcript; a stream past it is still returned whole when it
// never detached, and a detached one fails as an unwrapped command would.
const captureCopyLimit = 64 << 20

// captureRetireTimeout bounds retiring a capture end to end, apart from the
// command's own context: the command has already answered, so a stalled
// retirement must not hold its result.
const captureRetireTimeout = 5 * time.Second

// captureReaderGrace is how long, in seconds, the wrapper waits for the copy
// readers once the command's streams have ended. They then hold at most a
// pipe buffer of output each, so only a fault keeps them past it.
const captureReaderGrace = "5"

// captureReplayScript prints a complete copy, or fails if the copy was never
// marked complete.
const captureReplayScript = `set -- ` + captureDir + `; ` + captureHelperPATH + `
[ -f "$1/complete" ] && cat -- "$1/out" && cat -- "$1/err" >&2`

// captureRetireScript removes a capture once its output is no longer needed.
const captureRetireScript = `set -- ` + captureDir + `; ` + captureHelperPATH + `
rm -rf -- "$1"`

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
// output under id, bounded as captureExecScript describes. The environment
// stays in the request's environment only.
func captureExecRequest(request e2b.StartRequest, id string) e2b.StartRequest {
	bound, mode := request.MaxOutputBytes, "tail"
	if bound == 0 {
		bound, mode = captureCopyLimit+1, "head"
	}
	wrapped := request
	wrapped.Name = captureShell
	args := make([]string, 0, 7+len(request.Args))
	args = append(args, "-c", captureExecScript, "gitmoot-exec", id, strconv.Itoa(bound), mode, request.Name)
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
		// Only a command known to have ended is done with its capture: any
		// other error (a protocol error mid-run) may leave it running.
		var exit *e2b.ExitError
		if err == nil || errors.As(err, &exit) {
			s.retire()
		}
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
	// The gap is reported once the process finished, so the capture is done
	// unless the sandbox was lost or the caller cancelled.
	var lost *e2b.ProviderLostError
	if !errors.As(replayErr, &lost) && s.ctx.Err() == nil {
		s.retire()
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

// retire removes the capture of a command that has ended, once the host has
// its output from the intact stream or the replay, so captures never pile up
// in the sandbox (#3052). It runs under its own deadline, apart from the
// command's context, and its failure never changes the command's result; a
// copy left behind is bounded and goes with the sandbox.
func (s *capturedStream) retire() {
	if s.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), captureRetireTimeout)
	defer cancel()
	_, _ = runEnvd(ctx, s.envd, e2b.StartRequest{
		Name:           captureShell,
		Args:           []string{"-c", captureRetireScript, "gitmoot-retire", s.id},
		Dir:            s.request.Dir,
		Env:            s.request.Env,
		MaxOutputBytes: 256,
	})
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
