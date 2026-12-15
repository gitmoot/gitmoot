package e2b

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

// TestEnvdStartRetainsOnlyKeptStdoutLines is the remote half of #3222: the e2b
// stream buffers stdout the same way the local runners do, so under
// WithStdoutRetention the ExecResult holds only the kept lines, even when a line
// is split across Connect frames, while the live Output receives every byte.
func TestEnvdStartRetainsOnlyKeptStdoutLines(t *testing.T) {
	t.Parallel()

	drop := "drop " + strings.Repeat("x", 64<<10)
	stdout := "keep 1\n" + drop + "\r\nkeep 2\n" + drop + "\nkeep last"
	var stream bytes.Buffer
	writeConnectTestFrame(t, &stream, 0, `{"event":{"start":{"pid":42}}}`)
	for rest := stdout; rest != ""; {
		n := min(len(rest), 4093)
		writeConnectTestFrame(t, &stream, 0, `{"event":{"data":{"stdout":"`+base64.StdEncoding.EncodeToString([]byte(rest[:n]))+`"}}}`)
		rest = rest[n:]
	}
	writeConnectTestFrame(t, &stream, 0, `{"event":{"data":{"stderr":"ZHJvcCBlcnI="}}}`)
	writeConnectTestFrame(t, &stream, 0, `{"event":{"end":{"exitCode":0,"exited":true,"status":"exit status 0"}}}`)
	writeConnectTestFrame(t, &stream, connectEndStreamFlag, `{}`)

	ctx := subprocess.WithStdoutRetention(context.Background(), func(line []byte) bool {
		return bytes.HasPrefix(line, []byte("keep"))
	})
	var output bytes.Buffer
	envd := &Envd{credential: EnvdCredential{token: testEnvdToken}}
	result, err := envd.readStartStream(ctx, &stream, StartRequest{Name: "sh", Output: &output})
	if err != nil {
		t.Fatal(err)
	}
	if want := "keep 1\nkeep 2\nkeep last"; result.Stdout != want {
		t.Fatalf("Stdout has %d bytes %.80q, want the retained lines %q", len(result.Stdout), result.Stdout, want)
	}
	if result.Stderr != "drop err" {
		t.Fatalf("Stderr = %q, want it unfiltered", result.Stderr)
	}
	if output.String() != stdout+"drop err" {
		t.Fatalf("live output has %d bytes, want every stdout and stderr byte unchanged", output.Len())
	}
}
