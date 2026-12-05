package e2b

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A provider fronting several clouds (AnySandbox) names, per sandbox, the
// domain whose envd serves it. The envd request carrying the sandbox token
// must go to that domain; the configured domain is only the fallback for a
// response that names none, and a response domain that is not a bare DNS
// name is refused before any token is sent (#2917).
func TestEnvdHostFollowsTheResponseDomain2917(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		domainJSON string
		wantHost   string
		wantErr    string
	}{
		{name: "e2b-run sandbox", domainJSON: `"e2b.app"`, wantHost: "49983-sbx-1.e2b.app"},
		{name: "provider-run sandbox", domainJSON: `"anysandbox.app"`, wantHost: "49983-sbx-1.anysandbox.app"},
		{name: "no domain falls back", domainJSON: `null`, wantHost: "49983-sbx-1.fallback.example"},
		{name: "userinfo redirect refused", domainJSON: `"e2b.app@evil.example"`, wantErr: "malformed response"},
		{name: "path refused", domainJSON: `"e2b.app/x"`, wantErr: "malformed response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			body := `{"sandboxID":"sbx-1","templateID":"t","envdAccessToken":"sandbox-envd-secret","domain":` + tc.domainJSON + `}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.EscapedPath() {
				case "POST /sandboxes":
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(body))
				case "GET /sandboxes/sbx-1":
					_, _ = w.Write([]byte(body))
				default:
					http.Error(w, "unexpected route", http.StatusNotFound)
				}
			}))
			defer server.Close()

			client, err := NewClient(testAPIKey, Options{BaseURL: server.URL, HTTPClient: server.Client(), RequestTimeout: time.Second, SandboxDomain: "fallback.example"})
			if err != nil {
				t.Fatal(err)
			}
			created, credential, createErr := client.Create(context.Background(), "t", time.Minute, CreateOptions{})
			connected, _, _, connectErr := client.Connect(context.Background(), "sbx-1")
			if tc.wantErr != "" {
				for op, err := range map[string]error{"Create": createErr, "Connect": connectErr} {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("%s(domain %s) err = %v, want %q", op, tc.domainJSON, err, tc.wantErr)
					}
				}
				return
			}
			if createErr != nil || connectErr != nil {
				t.Fatalf("Create err = %v, Connect err = %v", createErr, connectErr)
			}
			if connected.Domain != created.Domain {
				t.Fatalf("Connect domain %q != Create domain %q", connected.Domain, created.Domain)
			}

			var host, token string
			envdHTTP := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				host, token = request.URL.Host, request.Header.Get("X-Access-Token")
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`[]`)), Request: request}, nil
			})}
			envd, err := NewEnvd(created, credential, EnvdOptions{HTTPClient: envdHTTP})
			if err != nil {
				t.Fatal(err)
			}
			if err := envd.Upload(context.Background(), "/home/user/input", strings.NewReader("x")); err != nil {
				t.Fatal(err)
			}
			if host != tc.wantHost || token != "sandbox-envd-secret" {
				t.Fatalf("envd request went to %q (token %q), want %q", host, token, tc.wantHost)
			}
		})
	}
}

func TestNewClientRefusesAnInvalidFallbackDomain2917(t *testing.T) {
	t.Parallel()

	if _, err := NewClient(testAPIKey, Options{SandboxDomain: "x@evil.example"}); err == nil {
		t.Fatal("NewClient accepted a fallback domain that is not a DNS name")
	}
}
