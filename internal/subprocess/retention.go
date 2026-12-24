package subprocess

import (
	"bytes"
	"context"
	"io"
)

// OutputGapNotice is the line a remote runner adds to the live output of a
// captured command that ran to its end after its stream was detached for a
// while: what it wrote meanwhile is missing from that output (#3265). A command
// stopped before its end gets none; its error says so.
const OutputGapNotice = "[gitmoot: the connection to the sandbox dropped for a while; output written meanwhile is missing from this log]"

// The stdout retention travels on the context rather than as a runner field or
// option (#3222). The predicate belongs to the caller of Run (the omp adapter,
// which alone knows which rows its parser reads), while the buffers it applies to
// sit at the bottom of a stack of wrappers the caller does not build: TeeRunner,
// EnvInjectingRunner, WrappingRunner, CuratedGroupRunner, GroupRunner, ExecRunner
// and execbackend.InstanceRunner down to the e2b envd stream. An explicit option
// would take a new method on every Run/RunEnv/RunWithPID/RunStream combination of
// every one of them, while every one of them already forwards ctx unchanged. The
// value is read only where a stdout buffer is created: RetainStdout below, called
// by this package's runners and by e2b's process stream.
type stdoutRetentionKey struct{}

type stdoutRetention struct {
	keep         func(line []byte) bool
	skipPrefixes []string
}

// WithStdoutRetention returns a context under which a runner's captured stdout
// (Result.Stdout) keeps only the lines keep accepts. keep sees each line without
// its terminating newline; a kept line is retained byte for byte with its
// newline, and a final line without one is judged when the command ends. keep
// must not retain the slice it is given. A live output writer (TeeRunner.Out,
// StartRequest.Output) still receives every byte unchanged, and a runner's
// MaxOutputBytes tail applies to the retained lines.
//
// skipPrefixes names the start of lines the caller does not need, whole or cut,
// for a runner that stores output where keep cannot run (StdoutSkipPrefixes).
func WithStdoutRetention(ctx context.Context, keep func(line []byte) bool, skipPrefixes ...string) context.Context {
	return context.WithValue(ctx, stdoutRetentionKey{}, stdoutRetention{keep: keep, skipPrefixes: skipPrefixes})
}

// StdoutSkipPrefixes returns the skipPrefixes of ctx's stdout retention, or nil.
func StdoutSkipPrefixes(ctx context.Context) []string {
	retention, _ := ctx.Value(stdoutRetentionKey{}).(stdoutRetention)
	return retention.skipPrefixes
}

// OutputBuffer is a buffer a runner captures a command's output in.
type OutputBuffer interface {
	io.Writer
	String() string
}

// RetainStdout wraps buf, the buffer a runner keeps a command's stdout in, with
// ctx's stdout retention. It returns the writer to capture stdout through and a
// function that, called once the command has ended, judges the final
// unterminated line and returns the retained text. Without a retention on ctx
// it returns buf itself and buf.String.
func RetainStdout(ctx context.Context, buf OutputBuffer) (io.Writer, func() string) {
	configured, _ := ctx.Value(stdoutRetentionKey{}).(stdoutRetention)
	if configured.keep == nil {
		return buf, buf.String
	}
	retention := &lineRetention{keep: configured.keep, dst: buf}
	return retention, func() string {
		retention.flush()
		return buf.String()
	}
}

// maxIdlePartialCap bounds the capacity lineRetention keeps for its next partial
// line once a line completes, so one huge row does not pin its buffer for the
// rest of the run.
const maxIdlePartialCap = 64 << 10

// lineRetention forwards to dst only the lines keep accepts. It holds at most
// the current unterminated line; complete lines inside one Write are judged in
// place and never copied.
type lineRetention struct {
	keep    func([]byte) bool
	dst     io.Writer
	partial []byte
}

func (r *lineRetention) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			r.partial = append(r.partial, p...)
			return total, nil
		}
		line := p[:end+1]
		p = p[end+1:]
		if len(r.partial) > 0 {
			r.partial = append(r.partial, line...)
			line = r.partial
		}
		err := r.emit(line, line[:len(line)-1])
		if cap(r.partial) > maxIdlePartialCap {
			r.partial = nil
		} else {
			r.partial = r.partial[:0]
		}
		if err != nil {
			return total - len(p), err
		}
	}
	return total, nil
}

// emit writes raw, a line as it arrived, when keep accepts its text.
func (r *lineRetention) emit(raw, text []byte) error {
	if !r.keep(text) {
		return nil
	}
	_, err := r.dst.Write(raw)
	return err
}

// flush judges the final line, which ended without a newline.
func (r *lineRetention) flush() {
	if len(r.partial) > 0 {
		_ = r.emit(r.partial, r.partial)
	}
	r.partial = nil
}
