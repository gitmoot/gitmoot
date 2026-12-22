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

	live := func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }
	cancelled := func() (context.Context, context.CancelFunc) {
		ctx, cancel := live()
		cancel()
		return ctx, cancel
	}
	// Made as its case starts, so it expires while the request is in flight.
	expiring := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 100*time.Millisecond)
	}
	for _, tc := range []struct {
		name    string
		baseURL string
		ctx     func() (context.Context, context.CancelFunc)
		timeout time.Duration
		want    bool
	}{
		{"request timeout", slow.URL, live, 200 * time.Millisecond, true},
		{"connection refused", closedURL, live, 200 * time.Millisecond, true},
		{"HTTP 500 answer", failing.URL, live, 200 * time.Millisecond, false},
		{"caller cancelled", slow.URL, cancelled, 200 * time.Millisecond, false},
		{"caller deadline", slow.URL, expiring, 5 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.ctx()
			defer cancel()
			client, err := NewClient(testAPIKey, Options{BaseURL: tc.baseURL, RequestTimeout: tc.timeout, CreateTimeout: tc.timeout})
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = client.Create(ctx, "base", time.Minute, CreateOptions{})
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
