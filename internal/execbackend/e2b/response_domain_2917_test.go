package e2b

import (
	"context"
	"encoding/json"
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
// response that names none. A response domain that is not a bare DNS name is
// refused by NewEnvd, before any request carries the token, while Create still
// returns the sandbox ID so the caller can delete what it allocated (#2917).
func TestEnvdHostFollowsTheResponseDomain2917(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		domainJSON string
		wantHost   string
		refused    bool
	}{
		{name: "e2b-run sandbox", domainJSON: `"e2b.app"`, wantHost: "49983-sbx-1.e2b.app"},
		{name: "provider-run sandbox", domainJSON: `"anysandbox.app"`, wantHost: "49983-sbx-1.anysandbox.app"},
		{name: "no domain falls back", domainJSON: `null`, wantHost: "49983-sbx-1.fallback.example"},
		{name: "absolute dns name", domainJSON: `"example.test."`, wantHost: "49983-sbx-1.example.test."},
		{name: "userinfo redirect refused", domainJSON: `"e2b.app@evil.example"`, refused: true},
		{name: "path refused", domainJSON: `"e2b.app/x"`, refused: true},
		{name: "secret-bearing domain refused unechoed", domainJSON: `"e2b.app/?token=SECRET-IN-DOMAIN"`, refused: true},
		{name: "whitespace before root dot refused unechoed", domainJSON: `"SECRET-KEY-0123 ."`, refused: true},
		{name: "root-only domain refused", domainJSON: `"."`, refused: true},
		{name: "padded domain refused", domainJSON: `"\t example.test "`, refused: true},
		{name: "blank domain refused", domainJSON: `" "`, refused: true},
		{name: "empty domain falls back", domainJSON: `""`, wantHost: "49983-sbx-1.fallback.example"},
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
			created, credential, err := client.Create(context.Background(), "t", time.Minute, CreateOptions{})
			if err != nil || created.ID != "sbx-1" {
				t.Fatalf("Create = %+v, %v; want the sandbox ID whatever its domain", created, err)
			}
			connected, _, _, err := client.Connect(context.Background(), "sbx-1")
			if err != nil || connected.Domain != created.Domain {
				t.Fatalf("Connect domain %q (err %v), want Create's %q", connected.Domain, err, created.Domain)
			}

			var host, token string
			envdHTTP := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				host, token = request.URL.Host, request.Header.Get("X-Access-Token")
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`[]`)), Request: request}, nil
			})}
			envd, err := NewEnvd(created, credential, EnvdOptions{HTTPClient: envdHTTP})
			if tc.refused {
				if err == nil || envd != nil {
					t.Fatalf("NewEnvd(domain %s) = %+v, %v; want refusal", tc.domainJSON, envd, err)
				}
				// The raw provider value may carry anything; the refusal names
				// the reason, never the value. Blank padding alone is not a
				// value, so only the non-blank content is checked.
				var raw string
				if err := json.Unmarshal([]byte(tc.domainJSON), &raw); err != nil {
					t.Fatal(err)
				}
				if content := strings.TrimSpace(raw); (content != "" && strings.Contains(err.Error(), content)) || strings.Contains(err.Error(), "SECRET") {
					t.Fatalf("refusal echoes the provider's raw domain: %v", err)
				}
				return
			}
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
