package e2b

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// #3033: CreateOptions.RouterPrefer reaches the create request as
// X-Router-Prefer beside the client's own key, and an unset preference sends
// no such header, so a plain E2B create is byte-for-byte what it was.
func TestCreateSendsRouterPreferHeaderOnlyWhenSet(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var seen []http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"sandboxID":"sb-1","templateID":"template-a","envdAccessToken":"token-0123456789"}`))
	}))
	defer server.Close()
	client, err := NewClient(testAPIKey, Options{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	for _, prefer := range []string{"lizard,e2b", ""} {
		if _, _, err := client.Create(context.Background(), "template-a", time.Minute, CreateOptions{RouterPrefer: prefer}); err != nil {
			t.Fatalf("Create(%q): %v", prefer, err)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("requests = %d, want 2", len(seen))
	}
	if got := seen[0].Values(RouterPreferHeader); len(got) != 1 || got[0] != "lizard,e2b" {
		t.Fatalf("preferred create %s = %q, want exactly [lizard,e2b]", RouterPreferHeader, got)
	}
	if got := seen[0].Get("X-API-Key"); got != testAPIKey {
		t.Fatalf("preferred create X-API-Key = %q, want the client key", got)
	}
	if got, present := seen[1][http.CanonicalHeaderKey(RouterPreferHeader)]; present {
		t.Fatalf("unpreferred create sent %s = %q, want no header", RouterPreferHeader, got)
	}
}
