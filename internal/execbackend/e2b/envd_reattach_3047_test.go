package e2b

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestEnvdReattachesToRunningProcessAfterStreamDrop(t *testing.T) {
	t.Parallel()
	s := &reattachTestServer{
		start:   startThenDrop(t),
		connect: func(w http.ResponseWriter, _ int32) bool { connectAndFinish(t, w); return false },
	}
	output, connects, err := startReattachTest(t, context.Background(), s, nil)
	if err != nil {
		t.Fatalf("Wait = %v; want the reattached process result", err)
	}
	if output != "before-after" || connects != 1 {
		t.Fatalf("output %q after %d Connect calls; want before-after after 1", output, connects)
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
	if err != nil || output != "before-after" || connects != 3 {
		t.Fatalf("Wait = %v, output %q after %d Connect calls; want success after 3", err, output, connects)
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
	_, connects, err := startReattachTest(t, context.Background(), s, func(e *Envd) { e.reattachWindow = 50 * time.Millisecond })
	if err == nil || !strings.Contains(err.Error(), "read envd Start stream") || !strings.Contains(err.Error(), "reattach to process 42 failed") || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("Wait = %v; want the original drop and the last reattach failure", err)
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
	if err == nil || strings.Contains(err.Error(), "reattach to process") || connects != 1 {
		t.Fatalf("Wait = %v after %d Connect calls; want the original drop once the run is cancelled", err, connects)
	}
}
