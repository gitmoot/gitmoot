package subprocess

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunnersRetainOnlyKeptStdoutLines runs a real child through every local
// runner that buffers stdout (#3222): under WithStdoutRetention the buffered
// Result.Stdout holds only the kept lines, byte for byte with their own line
// endings, a final unterminated line is still judged, a live tee receives every
// byte unchanged, stderr is untouched, and MaxOutputBytes tails the retained
// lines.
func TestRunnersRetainOnlyKeptStdoutLines(t *testing.T) {
	drop := "drop " + strings.Repeat("x", 256<<10)
	stream := "keep 1\n" + drop + "\n" + drop + "\r\n" + "keep 2\r\n\n" + drop + "\nkeep last"
	const kept = "keep 1\nkeep 2\r\nkeep last"
	path := filepath.Join(t.TempDir(), "stream")
	if err := os.WriteFile(path, []byte(stream), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-c", `cat "$1"; printf 'drop on stderr\n' >&2`, "sh", path}
	curated := CuratedGroupRunner{BaseEnv: []string{"PATH=" + os.Getenv("PATH")}}

	var keptLines []string
	keep := func(line []byte) bool {
		keptLines = append(keptLines, string(line))
		return bytes.HasPrefix(line, []byte("keep"))
	}

	for _, test := range []struct {
		name string
		tee  bool
		max  int
		run  func(ctx context.Context, out *bytes.Buffer) (Result, error)
	}{
		{name: "ExecRunner.Run", run: func(ctx context.Context, _ *bytes.Buffer) (Result, error) {
			return ExecRunner{}.Run(ctx, "", "sh", args...)
		}},
		{name: "ExecRunner.RunEnvWithPID", run: func(ctx context.Context, _ *bytes.Buffer) (Result, error) {
			return ExecRunner{}.RunEnvWithPID(ctx, "", []string{"X=1"}, func(int) {}, "sh", args...)
		}},
		{name: "ExecRunner.RunStream", tee: true, run: func(ctx context.Context, out *bytes.Buffer) (Result, error) {
			return ExecRunner{}.RunStream(ctx, "", out, "sh", args...)
		}},
		{name: "GroupRunner.Run", run: func(ctx context.Context, _ *bytes.Buffer) (Result, error) {
			return GroupRunner{}.Run(ctx, "", "sh", args...)
		}},
		{name: "GroupRunner bounded", max: 10, run: func(ctx context.Context, _ *bytes.Buffer) (Result, error) {
			return GroupRunner{MaxOutputBytes: 10}.RunWithPID(ctx, "", func(int) {}, "sh", args...)
		}},
		{name: "TeeRunner over GroupRunner", tee: true, run: func(ctx context.Context, out *bytes.Buffer) (Result, error) {
			return TeeRunner{Out: out}.RunEnvWithPID(ctx, "", []string{"X=1"}, func(int) {}, "sh", args...)
		}},
		{name: "CuratedGroupRunner.Run", run: func(ctx context.Context, _ *bytes.Buffer) (Result, error) {
			return curated.Run(ctx, "", "sh", args...)
		}},
		{name: "CuratedGroupRunner bounded", max: 10, run: func(ctx context.Context, _ *bytes.Buffer) (Result, error) {
			bounded := curated
			bounded.MaxOutputBytes = 10
			return bounded.RunEnvWithPID(ctx, "", nil, func(int) {}, "sh", args...)
		}},
		{name: "TeeRunner over CuratedGroupRunner", tee: true, run: func(ctx context.Context, out *bytes.Buffer) (Result, error) {
			return TeeRunner{Inner: curated, Out: out}.Run(ctx, "", "sh", args...)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			keptLines = nil
			var out bytes.Buffer
			result, err := test.run(WithStdoutRetention(context.Background(), keep), &out)
			if err != nil {
				t.Fatalf("run: %v (stderr %q)", err, result.Stderr)
			}
			want, wantStderr := kept, "drop on stderr\n"
			if test.max > 0 {
				want, wantStderr = want[len(want)-test.max:], wantStderr[len(wantStderr)-test.max:]
			}
			if result.Stdout != want {
				t.Fatalf("Stdout has %d bytes %.80q, want the retained lines %q", len(result.Stdout), result.Stdout, want)
			}
			if result.Stderr != wantStderr {
				t.Fatalf("Stderr = %q, want it unfiltered: %q", result.Stderr, wantStderr)
			}
			if len(keptLines) != 7 || keptLines[6] != "keep last" || keptLines[2] != drop+"\r" {
				t.Fatalf("keep saw %d lines, want all 7 without their newlines", len(keptLines))
			}
			// The tee interleaves the stderr line at a line boundary and ends the
			// final unterminated line with a newline.
			if test.tee && strings.Replace(out.String(), "drop on stderr\n", "", 1) != stream+"\n" {
				t.Fatalf("tee got %d bytes, want every stdout byte unchanged", out.Len())
			}
		})
	}

	t.Run("without retention", func(t *testing.T) {
		result, err := GroupRunner{}.Run(context.Background(), "", "sh", args...)
		if err != nil || result.Stdout != stream {
			t.Fatalf("Stdout has %d bytes, %v; want the whole stream", len(result.Stdout), err)
		}
	})
}
