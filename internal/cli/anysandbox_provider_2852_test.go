package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// --exec-provider anysandbox is stored on the job and implies the remote
// backend.
func TestAnySandboxOptInSelectsTheRemoteBackend2852(t *testing.T) {
	provider, backend, err := requestExecProvider("anysandbox", nil)
	if err != nil {
		t.Fatalf("requestExecProvider(anysandbox): %v", err)
	}
	if provider != config.RemoteExecProviderAnySandbox || backend == nil || *backend != "remote" {
		t.Fatalf("requestExecProvider(anysandbox) = %q, %v; want anysandbox on the remote backend", provider, backend)
	}
}

// Which host receives a sandbox's envd token, through the production client
// constructor and envd options every remote backend uses (#2917):
//   - AnySandbox follows the domain the create response names, and falls back
//     to its configured domain only when the response names none;
//   - plain E2B keeps its documented e2b_domain OVERRIDE even when E2B's
//     response names e2b.app.
func TestRemoteEnvdHostByProvider2917(t *testing.T) {
	anySandbox := func(base string) config.RemoteExecConfig {
		return config.RemoteExecConfig{AnySandbox: &config.AnySandboxProviderConfig{
			APIKeyFile: "/k", Template: "t", BaseURL: base, Domain: "anysandbox.app",
		}}
	}
	for _, tc := range []struct {
		name       string
		provider   string
		cfg        func(base string) config.RemoteExecConfig
		domainJSON string
		wantHost   string
	}{
		{name: "anysandbox e2b-run", provider: config.RemoteExecProviderAnySandbox, cfg: anySandbox, domainJSON: `"e2b.app"`, wantHost: "49983-sbx-1.e2b.app"},
		{name: "anysandbox no domain", provider: config.RemoteExecProviderAnySandbox, cfg: anySandbox, domainJSON: `null`, wantHost: "49983-sbx-1.anysandbox.app"},
		{name: "e2b override", provider: config.RemoteExecProviderE2B, domainJSON: `"e2b.app"`, wantHost: "49983-sbx-1.private.example",
			cfg: func(base string) config.RemoteExecConfig {
				return config.RemoteExecConfig{E2BBaseURL: base, E2BTemplate: "t", E2BDomain: "private.example"}
			}},
		{name: "e2b default", provider: config.RemoteExecProviderE2B, domainJSON: `null`, wantHost: "49983-sbx-1.e2b.app",
			cfg: func(base string) config.RemoteExecConfig {
				return config.RemoteExecConfig{E2BBaseURL: base, E2BTemplate: "t"}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method+" "+r.URL.EscapedPath() != "POST /sandboxes" {
					http.Error(w, "unexpected route", http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"sandboxID":"sbx-1","templateID":"t","envdAccessToken":"sandbox-envd-secret","domain":` + tc.domainJSON + `}`))
			}))
			defer server.Close()

			view, err := tc.cfg(server.URL).ForProvider(tc.provider)
			if err != nil {
				t.Fatal(err)
			}
			client, err := newRemoteE2BClient(view, "test-api-key-0123456789")
			if err != nil {
				t.Fatal(err)
			}
			sandbox, credential, err := client.Create(context.Background(), "t", time.Minute, e2b.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var host string
			options := remoteEnvdOptions(view, nil)
			options.HTTPClient = &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
				host = request.URL.Host
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`[]`)), Request: request}, nil
			})}
			envd, err := e2b.NewEnvd(sandbox, credential, options)
			if err != nil {
				t.Fatal(err)
			}
			if err := envd.Upload(context.Background(), "/home/user/input", strings.NewReader("x")); err != nil {
				t.Fatal(err)
			}
			if host != tc.wantHost {
				t.Fatalf("envd token went to %q, want %q", host, tc.wantHost)
			}
		})
	}
}
