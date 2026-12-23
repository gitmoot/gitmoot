package e2b

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// uploadAttempts serves uploads through answer, which gets the attempt number,
// and records each attempt's body and connection.
type uploadAttempts struct {
	mu     sync.Mutex
	bodies []string
	peers  []string
}

func (u *uploadAttempts) serve(t *testing.T, answer func(n int, w http.ResponseWriter, r *http.Request)) *Envd {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.bodies = append(u.bodies, string(body))
		u.peers = append(u.peers, r.RemoteAddr)
		n := len(u.bodies)
		u.mu.Unlock()
		answer(n, w, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	envd, err := NewEnvd(Sandbox{ID: "sbx-repeat"}, EnvdCredential{token: testEnvdToken}, EnvdOptions{
		HTTPClient:       server.Client(),
		UploadTimeout:    300 * time.Millisecond,
		EndpointResolver: func(string, int) string { return server.URL },
	})
	if err != nil {
		t.Fatal(err)
	}
	envd.uploadRetryDelay = time.Millisecond
	return envd
}

func (u *uploadAttempts) seen() (bodies, peers []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.bodies...), append([]string(nil), u.peers...)
}

func okUpload(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, "[]")
}

func stall(r *http.Request) { <-r.Context().Done() }

func TestUploadSendsAStalledBodyAgainOverANewConnection3304(t *testing.T) {
	var attempts uploadAttempts
	envd := attempts.serve(t, func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			stall(r)
			return
		}
		okUpload(w)
	})
	for _, content := range []string{"first part", "second part"} {
		if err := envd.Upload(context.Background(), "/home/user/part", strings.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}
	bodies, peers := attempts.seen()
	if strings.Join(bodies, "|") != "first part|first part|second part" {
		t.Fatalf("bodies = %q", bodies)
	}
	if peers[1] == peers[0] {
		t.Error("the repeat went over the stalled connection")
	}
	if peers[2] != peers[1] {
		t.Error("the next part did not stay on the working connection")
	}
}

func TestUploadThatStallsEveryTimeIsATransportFailure3304(t *testing.T) {
	var attempts uploadAttempts
	envd := attempts.serve(t, func(_ int, _ http.ResponseWriter, r *http.Request) { stall(r) })
	err := envd.Upload(context.Background(), "/home/user/part", strings.NewReader("x"))
	if !IsTransportFailure(err) {
		t.Fatalf("Upload error = %v, want a transport failure (#3249)", err)
	}
	if bodies, _ := attempts.seen(); len(bodies) != envdUploadAttempts {
		t.Fatalf("attempts = %d, want %d", len(bodies), envdUploadAttempts)
	}
}

func TestUploadRepeatsOnlyGatewayErrors3304(t *testing.T) {
	for status, want := range map[int]int{
		http.StatusBadGateway:          envdUploadAttempts,
		http.StatusInternalServerError: envdUploadAttempts,
		524:                            envdUploadAttempts,
		http.StatusInsufficientStorage: 1,
		http.StatusBadRequest:          1,
		http.StatusUnauthorized:        1,
		http.StatusNotFound:            1,
		http.StatusTooManyRequests:     1,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var attempts uploadAttempts
			envd := attempts.serve(t, func(_ int, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
			err := envd.Upload(context.Background(), "/home/user/part", strings.NewReader("x"))
			var got *HTTPStatusError
			if !errors.As(err, &got) || got.StatusCode != status {
				t.Fatalf("Upload error = %v, want HTTP %d", err, status)
			}
			if bodies, _ := attempts.seen(); len(bodies) != want {
				t.Fatalf("attempts = %d, want %d", len(bodies), want)
			}
		})
	}
}

func TestUploadCancelledBetweenAttemptsReportsTheCancellation3304(t *testing.T) {
	var attempts uploadAttempts
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	envd := attempts.serve(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		time.AfterFunc(50*time.Millisecond, cancel)
	})
	envd.uploadRetryDelay = time.Minute
	err := envd.Upload(ctx, "/home/user/part", strings.NewReader("x"))
	var status *HTTPStatusError
	if !errors.Is(err, context.Canceled) || errors.As(err, &status) || IsTransportFailure(err) || strings.Count(err.Error(), "canceled") != 1 {
		t.Fatalf("Upload error = %v, want only the cancellation, named once", err)
	}
	if bodies, _ := attempts.seen(); len(bodies) != 1 {
		t.Fatalf("attempts = %d, want 1", len(bodies))
	}
}
