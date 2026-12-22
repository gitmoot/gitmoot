package e2b

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// #3132: the envd client alone decides that the provider lost a process, from
// what the stream said, so a caller never reads it from text. A process that
// reported its end is never lost, whatever its status, and neither is one that
// failed for any other reason.
func TestEnvdReportsAProcessTheProviderLost3132(t *testing.T) {
	t.Parallel()
	terminal := func(body string) func(http.ResponseWriter) bool {
		return func(w http.ResponseWriter) bool {
			writeConnectTestFrame(t, w, 0, `{"event":{"start":{"pid":42}}}`)
			writeConnectTestFrame(t, w, connectEndStreamFlag, body)
			return false
		}
	}
	connectAnswers := func(body string) func(http.ResponseWriter, int32) bool {
		return func(w http.ResponseWriter, _ int32) bool {
			writeConnectTestFrame(t, w, connectEndStreamFlag, body)
			return false
		}
	}
	finish := func(w http.ResponseWriter, _ int32) bool { connectAndFinish(t, w); return false }
	for _, test := range []struct {
		name      string
		server    *reattachTestServer
		configure func(*Envd)
		want      string // the ProviderLostError reason, "" for none
	}{
		{
			name:      "drop with reattach disabled",
			server:    &reattachTestServer{start: startThenDrop(t), connect: finish},
			configure: func(e *Envd) { e.reattachWindow = -1 },
			want:      ProviderLostStreamDropped,
		},
		{
			name: "drop and reattach gives up",
			server: &reattachTestServer{start: startThenDrop(t), connect: func(w http.ResponseWriter, _ int32) bool {
				w.WriteHeader(http.StatusServiceUnavailable)
				return false
			}},
			configure: func(e *Envd) { e.reattachWindow = 100 * time.Millisecond },
			want:      ProviderLostStreamDropped,
		},
		{
			name: "drop and Connect is unimplemented",
			// Valid Connect JSON spaced differently from Lizard's answer.
			server: &reattachTestServer{start: startThenDrop(t), connect: connectAnswers(`{ "error" : { "message" : "process.Process/Connect is not supported by AnySandbox", "code" : "unimplemented" } }`)},
			want:   ProviderLostReattachUnimplemented,
		},
		{
			name:   "terminal unavailable",
			server: &reattachTestServer{start: terminal(`{"error":{"code":"unavailable","message":"lizard: unavailable: terminated"}}`), connect: finish},
			want:   ProviderLostUnavailable,
		},
		{
			name:   "drop and the process is gone",
			server: &reattachTestServer{start: startThenDrop(t), connect: connectAnswers(`{"error":{"code":"not_found","message":"process with pid 42 not found"}}`)},
			want:   ProviderLostProcessGone,
		},
		{
			name:   "drop and every Connect times out",
			server: &reattachTestServer{start: startThenDrop(t), connect: connectAnswers(connectDeadlineExceeded)},
			want:   ProviderLostStreamDropped,
		},
		{
			name:   "Start answered not_found",
			server: &reattachTestServer{start: terminal(`{"error":{"code":"not_found"}}`), connect: finish},
		},
		{
			name:   "terminal internal error",
			server: &reattachTestServer{start: terminal(`{"error":{"code":"internal","message":"boom"}}`), connect: finish},
		},
		{
			name:   "Start answered unimplemented",
			server: &reattachTestServer{start: terminal(`{"error":{"code":"unimplemented"}}`), connect: finish},
		},
		{
			name: "process exited non-zero",
			server: &reattachTestServer{start: func(w http.ResponseWriter) bool {
				writeConnectTestFrame(t, w, 0, `{"event":{"start":{"pid":42}}}`)
				writeConnectTestFrame(t, w, 0, `{"event":{"end":{"exitCode":1,"exited":true,"status":"exit status 1"}}}`)
				writeConnectTestFrame(t, w, connectEndStreamFlag, `{}`)
				return false
			}, connect: finish},
		},
		{
			name: "process ended, then terminal unavailable",
			server: &reattachTestServer{start: func(w http.ResponseWriter) bool {
				writeConnectTestFrame(t, w, 0, `{"event":{"start":{"pid":42}}}`)
				writeConnectTestFrame(t, w, 0, `{"event":{"end":{"exitCode":1,"exited":true,"status":"exit status 1"}}}`)
				writeConnectTestFrame(t, w, connectEndStreamFlag, `{"error":{"code":"unavailable","message":"lizard: unavailable: terminated"}}`)
				return false
			}, connect: finish},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := startReattachTest(t, context.Background(), test.server, test.configure)
			if err == nil {
				t.Fatal("Wait succeeded; want an error")
			}
			var lost *ProviderLostError
			got := ""
			if errors.As(err, &lost) {
				got = lost.Reason
			}
			if got != test.want {
				t.Fatalf("Wait = %v; provider-lost reason %q, want %q", err, got, test.want)
			}
		})
	}
}

// connectDeadlineExceeded is AnySandbox's Connect answer when its backend did
// not respond in time (#3262).
const connectDeadlineExceeded = `{"error":{"code":"deadline_exceeded","message":"lizard: timeout: no complete answer from Lizard within 50000 ms"}}`

// #3262: a reattach whose provider timed out is tried again, and the process
// that finished meanwhile reports its end.
func TestEnvdReattachesAgainAfterAConnectTimeout3262(t *testing.T) {
	t.Parallel()
	server := &reattachTestServer{start: startThenDrop(t), connect: func(w http.ResponseWriter, n int32) bool {
		if n == 1 {
			writeConnectTestFrame(t, w, connectEndStreamFlag, connectDeadlineExceeded)
			return false
		}
		connectAndFinish(t, w)
		return false
	}}
	_, connects, err := startReattachTest(t, context.Background(), server, nil)
	var gap *StreamGapError
	if !errors.As(err, &gap) || gap.ProcessErr != nil || connects != 2 {
		t.Fatalf("Wait = %v after %d connects; want the finished process's gap after 2", err, connects)
	}
}

// #3132: a caller that cancels while the stream is dropped sees its own
// cancellation, never a provider loss.
func TestEnvdCancelledAfterADropIsNotAProviderLoss3132(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	s := &reattachTestServer{start: startThenDrop(t), connect: func(w http.ResponseWriter, _ int32) bool {
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
		return false
	}}
	_, _, err := startReattachTest(t, ctx, s, func(e *Envd) { e.reattachWindow = time.Minute })
	var lost *ProviderLostError
	if !errors.Is(err, context.Canceled) || errors.As(err, &lost) {
		t.Fatalf("Wait = %v; want the cancellation and no provider loss", err)
	}
}
