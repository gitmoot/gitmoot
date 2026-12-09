package e2b

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// reattachTestServer serves envd Start and Connect. start writes the Start
// stream and connect the n-th (1-based) Connect stream; returning true from
// either aborts the connection mid-stream, the way a provider proxy restart
// cut a live review on 2026-12-09 (#3047).
type reattachTestServer struct {
	start    func(w http.ResponseWriter) (drop bool)
	connect  func(w http.ResponseWriter, n int32) (drop bool)
	connects atomic.Int32
}

func (s *reattachTestServer) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var drop bool
		switch r.URL.Path {
		case "/process.Process/Start":
			w.Header().Set("Content-Type", connectProtocolMediaType)
			drop = s.start(w)
		case "/process.Process/Connect":
			assertEnvdRequest(t, r, "/process.Process/Connect", connectProtocolMediaType)
			flag, body, err := readConnectFrame(r.Body)
			if err != nil || flag != 0 {
				t.Errorf("Connect request frame = flag %d, %v", flag, err)
				return
			}
			var request struct {
				Process processSelector `json:"process"`
			}
			if err := json.Unmarshal(body, &request); err != nil || request.Process.PID != 42 {
				t.Errorf("Connect request = %s (%v); want pid 42", body, err)
			}
			n := s.connects.Add(1)
			w.Header().Set("Content-Type", connectProtocolMediaType)
			drop = s.connect(w, n)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			return
		}
		if drop {
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func startThenDrop(t *testing.T) func(http.ResponseWriter) bool {
	return func(w http.ResponseWriter) bool {
		writeConnectTestFrame(t, w, 0, `{"event":{"start":{"pid":42}}}`)
		writeConnectTestFrame(t, w, 0, `{"event":{"data":{"stdout":"YmVmb3JlLQ=="}}}`) // "before-"
		return true
	}
}

func connectAndFinish(t *testing.T, w http.ResponseWriter) {
	writeConnectTestFrame(t, w, 0, `{"event":{"start":{"pid":42}}}`)
	writeConnectTestFrame(t, w, 0, `{"event":{"data":{"stdout":"YWZ0ZXI="}}}`) // "after"
	writeConnectTestFrame(t, w, 0, `{"event":{"end":{"exitCode":0,"exited":true,"status":"exit status 0"}}}`)
	writeConnectTestFrame(t, w, connectEndStreamFlag, `{}`)
}

func startReattachTest(t *testing.T, ctx context.Context, s *reattachTestServer, configure func(*Envd)) (string, int32, error) {
	t.Helper()
	envd := newTestEnvd(t, s.serve(t), EnvdCredential{token: testEnvdToken})
	envd.reattachBackoff = time.Millisecond
	if configure != nil {
		configure(envd)
	}
	var output bytes.Buffer
	var starts atomic.Int32
	stream, err := envd.Start(ctx, StartRequest{Name: "omp", Output: &output, OnStart: func(int) { starts.Add(1) }})
	if err != nil {
		t.Fatal(err)
	}
	_, err = stream.Wait()
	if got := starts.Load(); got != 1 {
		t.Fatalf("OnStart called %d times, want 1", got)
	}
	return output.String(), s.connects.Load(), err
}

// requireGap asserts err reports a process that ended while its stream had
// been detached gaps times, with processErr as its own result.
func requireGap(t *testing.T, err error, gaps int) *StreamGapError {
	t.Helper()
	var gap *StreamGapError
	if !errors.As(err, &gap) || gap.PID != 42 || gap.Gaps != gaps {
		t.Fatalf("Wait = %v; want a StreamGapError for pid 42 after %d gap(s)", err, gaps)
	}
	return gap
}

func TestEnvdReattachesToRunningProcessAfterStreamDrop(t *testing.T) {
	t.Parallel()
	s := &reattachTestServer{
		start:   startThenDrop(t),
		connect: func(w http.ResponseWriter, _ int32) bool { connectAndFinish(t, w); return false },
	}
	output, connects, err := startReattachTest(t, context.Background(), s, nil)
	if gap := requireGap(t, err, 1); gap.ProcessErr != nil {
		t.Fatalf("gap process result = %v; want the zero exit", gap.ProcessErr)
	}
	if output != "before-after" || connects != 1 {
		t.Fatalf("output %q after %d Connect calls; want before-after after 1", output, connects)
	}
}

// A process reattached after a gap may have written its decisive output while
// detached, so even a zero exit is not reported as success (#3047 review).
func TestEnvdReportsAGapEvenWhenTheProcessExitsNonZero(t *testing.T) {
	t.Parallel()
	s := &reattachTestServer{
		start: startThenDrop(t),
		connect: func(w http.ResponseWriter, _ int32) bool {
			writeConnectTestFrame(t, w, 0, `{"event":{"end":{"exitCode":3,"exited":true,"status":"exit status 3"}}}`)
			writeConnectTestFrame(t, w, connectEndStreamFlag, `{}`)
			return false
		},
	}
	_, _, err := startReattachTest(t, context.Background(), s, nil)
	var exit *ExitError
	if gap := requireGap(t, err, 1); !errors.As(gap.ProcessErr, &exit) || exit.Code != 3 {
		t.Fatalf("gap process result = %v; want exit 3", gap.ProcessErr)
	}
	if errors.As(err, &exit) {
		t.Fatalf("Wait = %v; a gap must not unwrap to a trustworthy exit status", err)
	}
}

func TestEnvdReattachRetriesGatewayAnswers(t *testing.T) {
	t.Parallel()
	s := &reattachTestServer{
		start: startThenDrop(t),
		connect: func(w http.ResponseWriter, n int32) bool {
			if n < 3 {
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusBadGateway)
				return false
			}
			connectAndFinish(t, w)
			return false
		},
	}
	output, connects, err := startReattachTest(t, context.Background(), s, nil)
	requireGap(t, err, 1)
	if output != "before-after" || connects != 3 {
		t.Fatalf("output %q after %d Connect calls; want before-after after 3", output, connects)
	}
}

// A gateway that sends its error headers and then stalls the body must not
// hold Wait past the reattach window (#3047 review).
func TestEnvdReattachBoundsAStalledGatewayAnswer(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	defer close(release) // before the server's Cleanup Close waits on this handler
	s := &reattachTestServer{
		start: startThenDrop(t),
		connect: func(w http.ResponseWriter, _ int32) bool {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusBadGateway)
			w.(http.Flusher).Flush()
			<-release
			return false
		},
	}
	began := time.Now()
	_, _, err := startReattachTest(t, context.Background(), s, func(e *Envd) { e.reattachWindow = 200 * time.Millisecond })
	if err == nil || !strings.Contains(err.Error(), "reattach to process 42 gave up") {
		t.Fatalf("Wait = %v; want the reattach to give up", err)
	}
	if elapsed := time.Since(began); elapsed > 2*time.Second {
		t.Fatalf("Wait took %s; want it bounded by the 200ms reattach window", elapsed)
	}
}

// A backoff longer than the window is cut to the window, and no Connect is
// attempted once it has closed (#3047 review).
func TestEnvdReattachDoesNotConnectAfterTheWindowCloses(t *testing.T) {
	t.Parallel()
	s := &reattachTestServer{
		start:   startThenDrop(t),
		connect: func(w http.ResponseWriter, _ int32) bool { connectAndFinish(t, w); return false },
	}
	began := time.Now()
	_, connects, err := startReattachTest(t, context.Background(), s, func(e *Envd) {
		e.reattachWindow = 50 * time.Millisecond
		e.reattachBackoff = time.Hour
	})
	if err == nil || connects != 0 {
		t.Fatalf("Wait = %v after %d Connect calls; want no Connect once the window closed", err, connects)
	}
	if elapsed := time.Since(began); elapsed > 2*time.Second {
		t.Fatalf("Wait took %s; want the backoff cut to the 50ms window", elapsed)
	}
}

func TestEnvdReattachStopsWhenProcessIsGone(t *testing.T) {
	t.Parallel()
	s := &reattachTestServer{
		start: startThenDrop(t),
		connect: func(w http.ResponseWriter, _ int32) bool {
			writeConnectTestFrame(t, w, connectEndStreamFlag, `{"error":{"code":"not_found","message":"process with pid 42 not found"}}`)
			return false
		},
	}
	_, connects, err := startReattachTest(t, context.Background(), s, nil)
	if err == nil || !strings.Contains(err.Error(), "not_found") || connects != 1 {
		t.Fatalf("Wait = %v after %d Connect calls; want the not_found answer after exactly 1", err, connects)
	}
}

func TestEnvdReattachGivesUpWhenWindowCloses(t *testing.T) {
	t.Parallel()
	s := &reattachTestServer{
		start: startThenDrop(t),
		connect: func(w http.ResponseWriter, _ int32) bool {
			w.WriteHeader(http.StatusServiceUnavailable)
			return false
		},
	}
	// Wide enough for several 1ms-backoff retries on a loaded host.
	_, connects, err := startReattachTest(t, context.Background(), s, func(e *Envd) { e.reattachWindow = 500 * time.Millisecond })
	if err == nil || !strings.Contains(err.Error(), "read envd Start stream") || !strings.Contains(err.Error(), "reattach to process 42 gave up") {
		t.Fatalf("Wait = %v; want the original drop and the reattach giving up", err)
	}
	if connects < 2 {
		t.Fatalf("Connect calls = %d; want retries inside the window", connects)
	}
}

func TestEnvdReattachIsBoundedForStreamsThatKeepDropping(t *testing.T) {
	t.Parallel()
	s := &reattachTestServer{
		start: startThenDrop(t),
		connect: func(w http.ResponseWriter, _ int32) bool {
			writeConnectTestFrame(t, w, 0, `{"event":{"start":{"pid":42}}}`)
			return true
		},
	}
	_, connects, err := startReattachTest(t, context.Background(), s, nil)
	if err == nil || !strings.Contains(err.Error(), "read envd Connect stream") || connects != maxEnvdReattaches {
		t.Fatalf("Wait = %v after %d Connect calls; want a drop error after exactly %d", err, connects, maxEnvdReattaches)
	}
}

func TestEnvdDoesNotReattachBeforeStartOrWhenDisabled(t *testing.T) {
	t.Parallel()
	dropBeforeStart := &reattachTestServer{
		start:   func(http.ResponseWriter) bool { return true },
		connect: func(http.ResponseWriter, int32) bool { return false },
	}
	envd := newTestEnvd(t, dropBeforeStart.serve(t), EnvdCredential{token: testEnvdToken})
	stream, err := envd.Start(context.Background(), StartRequest{Name: "omp"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Wait(); err == nil || dropBeforeStart.connects.Load() != 0 {
		t.Fatalf("Wait = %v after %d Connect calls; want a drop error and no reattach without a pid", err, dropBeforeStart.connects.Load())
	}

	disabled := &reattachTestServer{
		start:   startThenDrop(t),
		connect: func(w http.ResponseWriter, _ int32) bool { connectAndFinish(t, w); return false },
	}
	_, connects, err := startReattachTest(t, context.Background(), disabled, func(e *Envd) { e.reattachWindow = -1 })
	if err == nil || connects != 0 {
		t.Fatalf("Wait = %v after %d Connect calls; want the drop error with reattach disabled", err, connects)
	}
}

func TestEnvdReattachRefusesAnotherProcess(t *testing.T) {
	t.Parallel()
	s := &reattachTestServer{
		start: startThenDrop(t),
		connect: func(w http.ResponseWriter, _ int32) bool {
			writeConnectTestFrame(t, w, 0, `{"event":{"start":{"pid":43}}}`)
			writeConnectTestFrame(t, w, 0, `{"event":{"end":{"exitCode":0,"exited":true,"status":"exit status 0"}}}`)
			writeConnectTestFrame(t, w, connectEndStreamFlag, `{}`)
			return false
		},
	}
	_, _, err := startReattachTest(t, context.Background(), s, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid start event") {
		t.Fatalf("Wait = %v; want a reattached stream for another pid refused", err)
	}
}

func TestEnvdReattachStopsWhenContextIsCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &reattachTestServer{
		start: startThenDrop(t),
		connect: func(w http.ResponseWriter, _ int32) bool {
			cancel()
			w.WriteHeader(http.StatusServiceUnavailable)
			return false
		},
	}
	_, connects, err := startReattachTest(t, ctx, s, nil)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "read envd Start stream") || strings.Contains(err.Error(), "reattach to process") || connects != 1 {
		t.Fatalf("Wait = %v after %d Connect calls; want the cancellation, keeping the original drop", err, connects)
	}
}

// A successful Connect stream may end with trailing metadata and no error
// member; that is success, not a terminal error (#3049 review round 3). An
// error member still fails it.
func TestEnvdEndStreamMetadataIsNotAnError(t *testing.T) {
	t.Parallel()
	for name, trailer := range map[string]string{
		"metadata":   `{"metadata":{"request-id":["42"]}}`,
		"null error": `{"error":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := &reattachTestServer{
				start: startThenDrop(t),
				connect: func(w http.ResponseWriter, _ int32) bool {
					writeConnectTestFrame(t, w, 0, `{"event":{"end":{"exitCode":0,"exited":true,"status":"exit status 0"}}}`)
					writeConnectTestFrame(t, w, connectEndStreamFlag, trailer)
					return false
				},
			}
			_, _, err := startReattachTest(t, context.Background(), s, nil)
			if gap := requireGap(t, err, 1); gap.ProcessErr != nil {
				t.Fatalf("gap process result = %v; want the zero exit", gap.ProcessErr)
			}
		})
	}
	for trailer, want := range map[string]string{
		`{"error":{"code":"internal"},"metadata":{"request-id":["42"]}}`: "terminal error",
		`null`: "not a JSON object",
	} {
		s := &reattachTestServer{
			start: startThenDrop(t),
			connect: func(w http.ResponseWriter, _ int32) bool {
				writeConnectTestFrame(t, w, 0, `{"event":{"end":{"exitCode":0,"exited":true,"status":"exit status 0"}}}`)
				writeConnectTestFrame(t, w, connectEndStreamFlag, trailer)
				return false
			},
		}
		if _, _, err := startReattachTest(t, context.Background(), s, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("trailer %s: Wait = %v; want %q", trailer, err, want)
		}
	}
}
