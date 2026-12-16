package e2b

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestCreateUsesItsOwnDeadline: POST /sandboxes shared the 15 s control-plane
// bound, and AnySandbox creates routed through the keyring relay died at it
// (12 of ~250 on 2026-12-14, each a failed review). The server answers every
// call after a delay longer than the control-plane timeout and shorter than
// the create timeout: Create must succeed while a status call still times out.
//
// MUTATION: pass c.requestTimeout to Create's doJSON and Create goes red with
// a deadline error.
func TestCreateUsesItsOwnDeadline(t *testing.T) {
	const controlTimeout = 50 * time.Millisecond
	const serverDelay = 250 * time.Millisecond

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(serverDelay):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/sandboxes" {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"sandboxID":"sbx-1","templateID":"template-a","clientID":"client","envdVersion":"1.0","envdAccessToken":"sandbox-envd-secret","domain":null}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	client, err := NewClient(testAPIKey, Options{
		BaseURL:        server.URL,
		HTTPClient:     server.Client(),
		RequestTimeout: controlTimeout,
		CreateTimeout:  10 * serverDelay,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	sandbox, _, err := client.Create(context.Background(), "template-a", time.Minute, CreateOptions{})
	if err != nil {
		t.Fatalf("Create with a %s server delay under a %s create bound: %v", serverDelay, 10*serverDelay, err)
	}
	if sandbox.ID != "sbx-1" {
		t.Fatalf("Create sandbox ID = %q, want sbx-1", sandbox.ID)
	}
	if observed, err := client.Get(context.Background(), "sbx-1"); err == nil {
		t.Fatalf("Get = %+v with a %s server delay over the %s control-plane bound, want a deadline error", observed, serverDelay, controlTimeout)
	}
}

func TestNewClientCreateTimeoutDefaultsAndRejectsNegative(t *testing.T) {
	if _, err := NewClient(testAPIKey, Options{CreateTimeout: -time.Second}); err == nil {
		t.Error("NewClient(CreateTimeout=-1s) succeeded, want rejection")
	}
	client, err := NewClient(testAPIKey, Options{})
	if err != nil {
		t.Fatalf("NewClient(zero options): %v", err)
	}
	if client.createTimeout != DefaultCreateTimeout {
		t.Fatalf("zero CreateTimeout selected %s, want DefaultCreateTimeout %s", client.createTimeout, DefaultCreateTimeout)
	}
}
