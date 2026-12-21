package e2b

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// #3249: a provider request that got no response (a control-plane timeout,
// a refused connection) is a transport failure a retry can fix; an HTTP
// answer and the caller's own cancellation are not.
func TestIsTransportFailure3249(t *testing.T) {
	// It answers only after the client gave up, and returns within a bound so
	// Close never waits on it for long.
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expiring, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	t.Cleanup(stop)
	for _, tc := range []struct {
		name    string
		baseURL string
		ctx     context.Context
		want    bool
	}{
		{"request timeout", slow.URL, context.Background(), true},
		{"connection refused", closedURL, context.Background(), true},
		{"HTTP 500 answer", failing.URL, context.Background(), false},
		{"caller cancelled", slow.URL, cancelled, false},
		{"caller deadline", slow.URL, expiring, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timeout := 200 * time.Millisecond
			if tc.ctx == expiring {
				timeout = 5 * time.Second // the caller's deadline fires first
			}
			client, err := NewClient(testAPIKey, Options{BaseURL: tc.baseURL, RequestTimeout: timeout, CreateTimeout: timeout})
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = client.Create(tc.ctx, "base", time.Minute, CreateOptions{})
			if err == nil {
				t.Fatal("Create succeeded")
			}
			wrapped := fmt.Errorf("provision remote execution sandbox: %w", err)
			if got := IsTransportFailure(wrapped); got != tc.want {
				t.Fatalf("IsTransportFailure(%v) = %v, want %v", err, got, tc.want)
			}
		})
	}
}
