package remote

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/subprocess"
)

// A remote command's envd stream can drop and be reattached (#3047), and
// Connect does not replay what the process wrote while detached. A command
// therefore streams as before while tee keeps a copy of its stdout and stderr
// in the sandbox. A stream that was detached at any point is answered from
// that copy once the process has ended, so the caller never parses output with
// a hole in it; output streamed before an interruption the copy cannot repair
// (cancellation, a lost sandbox) is still returned. A live Output writer, which
// every runtime delivery has for its transcript, sees only what was streamed:
// it can miss what the command wrote while detached, and the result does not
// (#3262). Once such a command has ended, subprocess.OutputGapNotice says so
// at the end of the live output.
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
// The copy is bounded (#3052). Each stream passes through a tee whose copy
// goes down an anonymous pipe (fd 5, opened as /proc/self/fd/5, or /dev/fd/5
// where there is no /proc) to gitmoot_exec_copy, which keeps
// only what a replay could use: in "tail" mode the last $5 bytes, which is
// all a replay returns under the request's MaxOutputBytes, and in "head" mode
// (no MaxOutputBytes) the first $5 bytes, where a copy that reached $5 is one
// byte over captureCopyLimit and never complete. It drains the rest, so a
// copy it cannot write never stops the stream. The copy and the stream share
// one pipeline, with no named FIFO: no step waits to open anything, and a tee
// that cannot open its copy still passes the stream on, leaving the copy
// unmarked. The tee's stream goes to the wrapper's own stdout or stderr, kept
// as fd 4 and fd 2 and never reopened by name.
//
// The copy of stdout leaves out the rows the caller's stdout retention names as
// skippable, before the bound applies (#3262): an omp run writes up to
// gigabytes of partial-message rows that no reader keeps. A filter that ends
// early drains its input as the copy does, and leaves the copy unmarked.
// The filter and the copy write whole lines as they come where stdbuf exists:
// a command stopped at its deadline is answered from the unfinished copy
// (#3314), whose last lines name what was still running.
//
// The capture completes only when every writer has closed the pipes, as a
// direct envd stream does, so a descendant's late output is in the copy. The
// copy is marked complete only after both tees and both copies succeeded
// within the bound, and a replay refuses an unmarked copy. A copy that could
// not be made or kept never changes the command's result: the status file is
// written before the command starts, so its exit status is recorded without
// new disk space, and a capture that cannot be set up runs the command
// unwrapped. The host retires the directory once it has the output
// (captureRetireScript).
//
// Arguments: the capture id, the bound, the mode, the sed script that drops
// skippable stdout rows (or nothing), the command and its arguments. After the
// set: $1 directory, $2 PATH set or empty, $3 PATH, $4 id, $5 bound, $6 mode,
// $7 sed script, then the command; gitmoot_exec_run is the one place
// that turns them into the command, wrapped or not. The id stays in $4 once
// the directory is derived: dropping a middle positional parameter takes a
// shell variable, which the command could inherit. Every helper takes the
// capture path after "--": a relative $TMPDIR may begin with "-" and must not
// read as options. Capture bookkeeping never writes to the command's stderr,
// the command inherits none of the wrapper's extra descriptors, and nothing
// that touches the capture runs as a special builtin in the main shell, whose
// failed redirection would end the wrapper before it reports the command's
// status.
const captureExecScript = `set -- ` + captureDir + ` "${PATH+set}" "${PATH-}" "$@"; ` + captureHelperPATH + `
gitmoot_exec_run() { if [ -n "$2" ]; then PATH=$3; else unset PATH; fi; shift 7; exec "$@"; }
gitmoot_exec_lines() { if command -v stdbuf >/dev/null 2>&1; then LC_ALL=C stdbuf -oL "$@"; else LC_ALL=C "$@"; fi; }
gitmoot_exec_skip() { if [ -n "$2" ]; then gitmoot_exec_lines sed -e "$2"; else cat; fi; echo "$?" >"$1/out.skip"; cat >/dev/null; }
gitmoot_exec_copy() { if [ "$3" = tail ]; then tail -c "$2"; else gitmoot_exec_lines head -c "$2"; fi >"$1/$4"; echo "$?" >"$1/$4.copy"; cat >/dev/null; }
gitmoot_exec_tee() { if [ -d /proc/self/fd ]; then tee -- /proc/self/fd/5; else tee -- /dev/fd/5; fi; }
{ mkdir -m 700 -p -- "$1" && echo 999 >"$1/status"; } 2>/dev/null || gitmoot_exec_run "$@"
{ { { ( gitmoot_exec_run "$@" ) 2>&1 1>&3 3>&- 4>&-; printf '%3d\n' "$?" 1<>"$1/status" 2>/dev/null; } | { gitmoot_exec_tee 5>&1 >&2 2>/dev/null 3>&- 4>&-; echo "$?" >"$1/err.tee" 2>/dev/null; } | gitmoot_exec_copy "$1" "$5" "$6" err >/dev/null 2>&1 3>&- 4>&-; } 3>&1 | { gitmoot_exec_tee 5>&1 >&4 2>/dev/null 4>&-; echo "$?" >"$1/out.tee" 2>/dev/null; } | gitmoot_exec_skip "$1" "$7" 2>/dev/null 4>&- | gitmoot_exec_copy "$1" "$5" "$6" out >/dev/null 2>&1 4>&-; } 4>&1
{ read -r s <"$1/status" && [ "$s" != 999 ]; } 2>/dev/null || { echo "gitmoot-exec: lost this command's exit status" >&2; exit 125; }
{ read -r o <"$1/out.tee" && read -r e <"$1/err.tee" && read -r a <"$1/out.copy" && read -r b <"$1/err.copy" && read -r k <"$1/out.skip" && [ "$o$e$a$b$k" = 00000 ] && { [ "$6" = tail ] || { x=$(wc -c <"$1/out") && y=$(wc -c <"$1/err") && [ "${x##* }" -lt "$5" ] && [ "${y##* }" -lt "$5" ]; }; } && ( : >"$1/complete" ); } 2>/dev/null
exit "$s"`

// captureCopyLimit bounds the sandbox's copy of each stream of a command
// without a MaxOutputBytes, whose host side keeps all of it. 64 MiB holds a
// long runtime transcript without its skippable rows; a stream past it is still
// returned whole when it never detached, and a detached one fails as an
// unwrapped command would.
const captureCopyLimit = 64 << 20

// The read-back is many short requests rather than one long one (#3262): a
// provider may assemble a command's whole output before it answers, so a large
// single read is the least likely to survive the outage that made it needed.
const (
	// captureReadSlice is the most one request returns.
	captureReadSlice = 192 << 10
)

// captureReadTimeout bounds the whole read-back.
var captureReadTimeout = 10 * time.Minute

// capturePartialTimeout bounds reading the unfinished copy after the command's
// deadline. The daemon asks for a sandbox that outlives the run's timeout by
// runtimeLeaseTeardownGrace (2 minutes, internal/cli), which also has to cover
// the setup before the run and the teardown after it, so this stays well below.
const capturePartialTimeout = time.Minute

// captureReadAttemptTimeout bounds one attempt of one read request, so a
// response that started and then stalled is read again instead of holding the
// whole read-back. It is longer than envd's reattach window, so an attempt
// whose stream dropped can still be reattached.
var captureReadAttemptTimeout = e2b.DefaultEnvdReattachWindow + time.Minute

// captureReplayDelays are the waits before each further attempt of one read
// request. The outage that detached the command can still be going on when the
// command ends, and a read changes nothing the next one depends on.
var captureReplayDelays = []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second}

// captureRetireTimeout bounds retiring a capture end to end, apart from the
// command's own context: the command has already answered, so a stalled
// retirement must not hold its result.
const captureRetireTimeout = 5 * time.Second

// captureReplayScript compresses a complete copy and prints the size and
// SHA-256 of each compressed stream, stdout first. It fails if the copy was
// never marked complete.
const captureReplayScript = `set -- ` + captureDir + `; ` + captureHelperPATH + `
[ -f "$1/complete" ] || exit 1
for f in out err; do gzip -c <"$1/$f" >"$1/$f.gz" && wc -c <"$1/$f.gz" && sha256sum <"$1/$f.gz" || exit 1; done`

// capturePartialScript compresses what the copy of stdout holds so far and
// prints the size and SHA-256 of the result. The command may still be writing.
// For reviews, also sample the existing markers. Read complete first: exit
// precedes completion, and the wrapper can still be advancing. Never send
// the status value or any guest-supplied marker text back to the caller.
const capturePartialScript = `set -- ` + captureDir + ` "${2-}"; ` + captureHelperPATH + `
gzip -c <"$1/out" >"$1/partial.gz" && wc -c <"$1/partial.gz" && sha256sum <"$1/partial.gz" || exit 1
if [ "$2" = review ]; then
    complete=unknown
    if [ ! -L "$1/complete" ] && [ -x "$1" ]; then
        if [ ! -e "$1/complete" ]; then complete=false
        elif [ -f "$1/complete" ] && [ -r "$1/complete" ] && [ ! -s "$1/complete" ]; then complete=true
        fi
    fi
    observed=unknown
    if [ ! -L "$1/status" ] && [ -f "$1/status" ] &&
       size=$(wc -c <"$1/status") && [ "$size" = 4 ] && IFS= read -r status <"$1/status"; then
        case "$status" in
            999) observed=false ;;
            "  "[0-9]|" "[1-9][0-9]|1[0-9][0-9]|2[0-4][0-9]|25[0-5]) observed=true ;;
        esac
    fi
    printf '%s %s\n' "$observed" "$complete"
fi`

// captureSliceScript prints $4 bytes of the compressed stream $2, starting at
// its byte $3 (the first is 1).
const captureSliceScript = `set -- ` + captureDir + ` "$2" "$3" "$4"; ` + captureHelperPATH + `
tail -c "+$3" <"$1/$2.gz" | head -c "$4"`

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

// captureSkipScript is the sed script that deletes the lines starting with one
// of prefixes, or "" without any.
func captureSkipScript(prefixes []string) string {
	var script strings.Builder
	for _, prefix := range prefixes {
		script.WriteString("/^")
		for i := 0; i < len(prefix); i++ {
			if strings.IndexByte(`\/.*[]^$`, prefix[i]) >= 0 {
				script.WriteByte('\\')
			}
			script.WriteByte(prefix[i])
		}
		script.WriteString("/d\n")
	}
	return script.String()
}

// captureExecRequest wraps request so the sandbox keeps a complete copy of its
// output under id, without the stdout lines that start with one of skip, and
// bounded as captureExecScript describes. The environment stays in the
// request's environment only.
func captureExecRequest(request e2b.StartRequest, id string, skip []string) e2b.StartRequest {
	bound, mode := request.MaxOutputBytes, "tail"
	if bound == 0 {
		bound, mode = captureCopyLimit+1, "head"
	}
	wrapped := request
	wrapped.Name = captureShell
	args := make([]string, 0, 8+len(request.Args))
	args = append(args, "-c", captureExecScript, "gitmoot-exec", id, strconv.Itoa(bound), mode, captureSkipScript(skip), request.Name)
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
	// A provider may deliver output only once the command has exited (#3314).
	// Only a command with a live reader is worth the wait past its deadline.
	if err != nil && result.Stdout == "" && s.request.Output != nil && errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
		if stdout, partialErr := s.partial(); partialErr != nil {
			err = fmt.Errorf("%w; reading the sandbox's unfinished copy of its output failed: %v", err, partialErr)
		} else {
			result.Stdout = stdout
		}
	}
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
	if s.request.Output != nil {
		// On a line of its own: the stream may have been cut inside a row.
		_, _ = io.WriteString(s.request.Output, "\n"+subprocess.OutputGapNotice+"\n")
	}
	stdout, stderr, replayErr := s.replay()
	// The gap is reported once the process finished, so the capture is done
	// unless the sandbox was lost or the caller cancelled.
	var lost *e2b.ProviderLostError
	if !errors.As(replayErr, &lost) && s.ctx.Err() == nil {
		s.retire()
	}
	if s.ctx.Err() != nil {
		return result, fmt.Errorf("%w; reading the sandbox's copy of its output failed: %w", gap, s.ctx.Err())
	}
	if replayErr != nil {
		// Only the text: the read's own deadline is not the caller's, and a
		// loss of its helper is not a loss of the command.
		return result, commandLost(fmt.Errorf("%w; reading the sandbox's copy of its output failed: %v", gap, replayErr))
	}
	result.Stdout, result.Stderr = stdout, stderr
	return result, gap.ProcessErr
}

// replay reads the sandbox's copy of the output and returns it as the intact
// stream would have: the caller's stdout retention applies.
func (s *capturedStream) replay() (stdout, stderr string, err error) {
	ctx, cancel := context.WithTimeout(s.ctx, captureReadTimeout)
	defer cancel()
	summary, err := s.readRequest(ctx, -1, captureReplayScript)
	if err != nil {
		return "", "", err
	}
	// Per stream: its size, its SHA-256, and sha256sum's "-" for stdin.
	fields := strings.Fields(summary)
	if len(fields) != 6 {
		return "", "", fmt.Errorf("unexpected summary of the copy: %.200q", summary)
	}
	var out, errOut strings.Builder
	capture, text := subprocess.RetainStdout(s.ctx, &out)
	if err := s.readCopy(ctx, "out", fields[0], fields[1], capture); err != nil {
		return "", "", err
	}
	if err := s.readCopy(ctx, "err", fields[3], fields[4], &errOut); err != nil {
		return "", "", err
	}
	return text(), errOut.String(), nil
}

// ReviewCapture is diagnostic only. A missing observation is distinct from
// a negative one. Neither marker proves that a review produced a verdict.
type ReviewCapture struct {
	ExitObserved    *bool `json:"exit_observed"`
	CaptureComplete *bool `json:"capture_complete"`
}

type reviewCaptureKey struct{}

// WithReviewCapture opts a remote review into observations on the existing
// deadline read-back. A failed read reports unknown, not a running command.
func WithReviewCapture(ctx context.Context, record func(*ReviewCapture)) context.Context {
	return context.WithValue(ctx, reviewCaptureKey{}, record)
}

func captureFlag(s string) *bool {
	switch s {
	case "true":
		return new(true)
	case "false":
		return new(false)
	}
	return nil
}

// partial reads the whole lines the sandbox's copy of stdout holds although the
// command never ended, passes them to the live reader, and returns those the
// caller's stdout retention keeps.
func (s *capturedStream) partial() (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), capturePartialTimeout)
	defer cancel()
	record, _ := s.ctx.Value(reviewCaptureKey{}).(func(*ReviewCapture))
	var args []string
	if record != nil {
		args = []string{"review"}
	}
	summary, err := s.readRequest(ctx, -1, capturePartialScript, args...)
	if record != nil {
		observation := &ReviewCapture{}
		if err == nil {
			// The first two lines are the original size and digest. A bad
			// diagnostic line must not invalidate an otherwise usable copy.
			_, rest, _ := strings.Cut(summary, "\n")
			if _, flags, ok := strings.Cut(rest, "\n"); ok {
				summary = summary[:len(summary)-len(flags)]
				if pair := strings.Fields(flags); len(pair) == 2 && !(pair[0] == "false" && pair[1] == "true") {
					observation.ExitObserved = captureFlag(pair[0])
					observation.CaptureComplete = captureFlag(pair[1])
				}
			}
		}
		record(observation)
	}
	if err != nil {
		return "", err
	}
	fields := strings.Fields(summary)
	if len(fields) != 3 {
		return "", fmt.Errorf("unexpected summary of the copy: %.200q", summary)
	}
	var copied bytes.Buffer
	if err := s.readCopy(ctx, "partial", fields[0], fields[1], &copied); err != nil {
		return "", err
	}
	// The last line may be cut: a reader would take it for a damaged one.
	lines := copied.Bytes()[:bytes.LastIndexByte(copied.Bytes(), '\n')+1]
	var out strings.Builder
	capture, text := subprocess.RetainStdout(s.ctx, &out)
	if _, err := capture.Write(lines); err != nil {
		return "", err
	}
	// The live reader is a view: its failure does not take the result.
	_, _ = s.request.Output.Write(lines)
	return text(), nil
}

// readCopy reads one compressed stream slice by slice, verifies its size and
// digest, and writes its content to dst.
func (s *capturedStream) readCopy(ctx context.Context, name, size, digest string, dst io.Writer) error {
	total, err := strconv.Atoi(size)
	if err != nil || total <= 0 || total > 2*captureCopyLimit {
		return fmt.Errorf("unexpected size of the copy of %s: %.40q", name, size)
	}
	var packed strings.Builder
	packed.Grow(total)
	for packed.Len() < total {
		count := min(captureReadSlice, total-packed.Len())
		slice, err := s.readRequest(ctx, count, captureSliceScript, name, strconv.Itoa(packed.Len()+1), strconv.Itoa(count))
		if err != nil {
			return err
		}
		packed.WriteString(slice)
	}
	if sum := sha256.Sum256([]byte(packed.String())); hex.EncodeToString(sum[:]) != digest {
		return fmt.Errorf("the copy of %s does not match its SHA-256", name)
	}
	content, err := gzip.NewReader(strings.NewReader(packed.String()))
	if err != nil {
		return fmt.Errorf("decompress the copy of %s: %w", name, err)
	}
	written, err := io.Copy(dst, io.LimitReader(content, captureCopyLimit+1))
	if err != nil {
		return fmt.Errorf("decompress the copy of %s: %w", name, err)
	}
	if written > captureCopyLimit {
		return fmt.Errorf("the copy of %s is larger than %d bytes", name, captureCopyLimit)
	}
	return nil
}

// readRequest runs one read script against the capture and returns its stdout,
// trying again after a transport failure or, when want is not negative, an
// answer that is not want bytes long. The script's own failure is final.
func (s *capturedStream) readRequest(ctx context.Context, want int, script string, args ...string) (string, error) {
	request := e2b.StartRequest{
		Name:           captureShell,
		Args:           append([]string{"-c", script, "gitmoot-replay", s.id}, args...),
		Dir:            s.request.Dir,
		Env:            s.request.Env,
		MaxOutputBytes: captureReadSlice + 1,
	}
	// The caller's retention selects lines of the output, not of a slice.
	raw := subprocess.WithStdoutRetention(ctx, nil)
	for attempt := 0; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(raw, captureReadAttemptTimeout)
		result, err := runEnvd(attemptCtx, s.envd, request)
		cancel()
		if err == nil && want >= 0 && len(result.Stdout) != want {
			err = fmt.Errorf("read %d bytes of the copy, want %d", len(result.Stdout), want)
		}
		if err == nil {
			return result.Stdout, nil
		}
		var exit *e2b.ExitError
		if errors.As(err, &exit) || attempt == len(captureReplayDelays) {
			return "", err
		}
		timer := time.NewTimer(captureReplayDelays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", fmt.Errorf("%w (last failure: %v)", ctx.Err(), err)
		case <-timer.C:
		}
	}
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

// commandLost marks what a provider took from the requested command as
// execbackend.CommandLostError: its stream before it ended (#3141), or, once it
// had ended, output the sandbox's copy could not restore (#3262). Callers pass
// only the command's own error, never a helper's alone.
func commandLost(err error) error {
	var gap *e2b.StreamGapError
	if errors.As(err, &gap) {
		return &execbackend.CommandLostError{Reason: execbackend.CommandLostOutput, Err: err}
	}
	var lost *e2b.ProviderLostError
	if !errors.As(err, &lost) {
		return err
	}
	return &execbackend.CommandLostError{Reason: lost.Reason, Err: err}
}
