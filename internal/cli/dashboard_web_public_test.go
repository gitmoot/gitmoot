package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	dashboard "github.com/gitmoot/gitmoot-dashboard"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
)

// jsonFieldPaths lists every JSON leaf a type can marshal.
func jsonFieldPaths(typ reflect.Type, prefix string) []string {
	switch typ.Kind() {
	case reflect.Pointer:
		return jsonFieldPaths(typ.Elem(), prefix)
	case reflect.Slice, reflect.Array:
		return jsonFieldPaths(typ.Elem(), prefix+"[]")
	case reflect.Struct:
		var paths []string
		for i := range typ.NumField() {
			field := typ.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "-" || !field.IsExported() {
				continue
			}
			if name == "" && field.Anonymous {
				paths = append(paths, jsonFieldPaths(field.Type, prefix)...)
				continue
			}
			if name == "" {
				name = field.Name
			}
			paths = append(paths, jsonFieldPaths(field.Type, prefix+"."+name)...)
		}
		return paths
	default:
		return []string{prefix}
	}
}

// A field the full dashboard adds to one of the public payloads fails here
// until someone decides whether it is a repository, a job title or a count
// (add it to the public type) or anything else (add it to private below).
func TestPublicDashboardDecidesEveryField(t *testing.T) {
	for _, payload := range []struct {
		route        string
		full, public any
		private      []string
	}{
		{"runs", []dashboardJobAPIEntry{}, []publicDashboardRun{}, nil},
		{"prs", []dashboard.TaskSummary{}, []publicDashboardPR{}, []string{"[].blocked_reason"}},
		{"reviewers", []dashboard.AgentSummary{}, []publicDashboardReviewer{}, []string{"[].role", "[].model", "[].health", "[].capabilities[]", "[].autonomyPolicy"}},
		{"overview", dashboardOverviewAPIResponse{}, publicDashboardOverview{}, []string{
			".needs_you[].kind", ".needs_you[].repo", ".needs_you[].ref", ".needs_you[].title", ".needs_you[].age_s",
			".needs_you[].ci", ".needs_you[].link", ".needs_you[].label", ".needs_you[].pane", ".needs_you[].session_id",
			".needs_you[].last_note", ".activity.unattended_note",
			".activity.campaigns[].label", ".activity.campaigns[].namespace", ".activity.campaigns[].name",
			".activity.campaigns[].running", ".activity.campaigns[].reviewers[]", ".activity.campaigns[].started_ago_s",
		}},
		{"charts", dashboardChartsAPIResponse{}, publicDashboardCharts{}, nil},
	} {
		full := jsonFieldPaths(reflect.TypeOf(payload.full), "")
		public := jsonFieldPaths(reflect.TypeOf(payload.public), "")
		for _, path := range full {
			if slices.Contains(public, path) == slices.Contains(payload.private, path) {
				t.Errorf("/api/%s field %s must be in exactly one of the public type and the private list", payload.route, path)
			}
		}
		for _, path := range append(public, payload.private...) {
			if !slices.Contains(full, path) {
				t.Errorf("/api/%s field %s does not exist in the full payload", payload.route, path)
			}
		}
	}
}

func seedPublicDashboardHome(t *testing.T) string {
	t.Helper()
	home := dashboardTestHome(t)
	seedWebDashboardTree(t, home)
	seedDashboardComms(t, home)
	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	mustCreateJob(t, store, db.Job{ID: "public-blocked", Agent: "builder", Type: "ask", State: "queued",
		Payload: `{"repo":"acme/public","instructions":"Visible title\nPRIVATE-INSTRUCTION"}`}, "queued", "queued")
	if err := store.UpdateJobState(context.Background(), "public-blocked", "blocked"); err != nil {
		t.Fatal(err)
	}
	if err := store.AddJobEvent(context.Background(), db.JobEvent{JobID: "public-blocked", Kind: "blocked", Message: "PRIVATE-REASON"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertWorkflowNote(context.Background(), db.WorkflowNote{WorkflowID: "secret/PRIVATE-CAMPAIGN", Author: "lead", Body: "PRIVATE-NOTE"}); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestPublicDashboardServesOnlyTitlesAndCounts(t *testing.T) {
	home := seedPublicDashboardHome(t)
	ds := &webDataSource{home: home, responseCache: newDashboardJSONCache(nil)}
	full, public := newDashboardWebHandler(ds), newPublicDashboardHandler(ds)
	get := func(handler http.Handler, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	// The private texts exist and the full dashboard does show them.
	for path, text := range map[string]string{
		"/api/run/public-blocked": "PRIVATE-INSTRUCTION",
		"/api/overview":           "PRIVATE-REASON",
		"/api/campaigns":          "PRIVATE-NOTE",
	} {
		if rec := get(full, path); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), text) {
			t.Fatalf("full %s = %d without %s: %s", path, rec.Code, text, rec.Body.String())
		}
	}

	for _, path := range []string{"/api/runs", "/api/prs", "/api/reviewers", "/api/overview", "/api/charts?days=30", "/", "/runs"} {
		// Twice: the second answer comes from the kept reduction.
		for range 2 {
			rec := get(public, path)
			if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
				t.Fatalf("public %s = %d, %d bytes", path, rec.Code, rec.Body.Len())
			}
			if strings.Contains(rec.Body.String(), "PRIVATE") {
				t.Fatalf("public %s shows a private text: %s", path, rec.Body.String())
			}
		}
	}
	if body := get(public, "/api/runs").Body.String(); !strings.Contains(body, "Visible title") || !strings.Contains(body, "acme/public") {
		t.Fatalf("public /api/runs lost the title or the repository: %s", body)
	}

	for _, path := range []string{
		"/api/run/public-blocked", "/api/reviewer/builder", "/api/campaigns", "/api/campaign/secret%2FPRIVATE-CAMPAIGN",
		"/api/comms", "/api/comms/x", "/comms", "/comms/x", "/api/org", "/api/org/role/lead", "/api/config", "/api/health",
		"/api/attention", "/api/graph", "/api/fleet/activity", "/api/fleet/activity/events", "/api/stale-notifications",
		"/api/a-route-added-later",
	} {
		if rec := get(public, path); rec.Code != http.StatusNotFound {
			t.Errorf("public %s = %d, want 404", path, rec.Code)
		}
	}
	for _, path := range []string{"/api//run/public-blocked", "/api/runs/../run/public-blocked", "/api/%72un/public-blocked", "//comms", "/x/../comms"} {
		if rec := get(public, path); rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "PRIVATE") {
			t.Errorf("public %s = %d: %s", path, rec.Code, rec.Body.String())
		}
	}
}

// New data must replace the kept reduction, and a failing full handler must not
// pass its error text on.
func TestPublicDashboardReductionFollowsTheSource(t *testing.T) {
	body, status := []byte(`[{"id":"a","title":"one","prompt":"PRIVATE"}]`), http.StatusOK
	handler := publicDashboardJSON[[]publicDashboardRun](func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write(body)
	})
	get := func() string {
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodGet, "/api/runs", nil))
		return rec.Body.String()
	}
	if got := get(); !strings.Contains(got, "one") || strings.Contains(got, "PRIVATE") {
		t.Fatalf("first answer = %s", got)
	}
	body = []byte(`[{"id":"a","title":"two","prompt":"PRIVATE"}]`)
	if got := get(); !strings.Contains(got, "two") {
		t.Fatalf("answer after a change = %s", got)
	}
	body, status = []byte("open /root/PRIVATE: no such file"), http.StatusInternalServerError
	if got := get(); strings.Contains(got, "PRIVATE") {
		t.Fatalf("error text was passed on: %s", got)
	}
}

// Without a readable store every route fails; none may say where the store is.
func TestPublicDashboardErrorsNameNoPath(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".gitmoot"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ds := &webDataSource{home: home, responseCache: newDashboardJSONCache(nil)}
	full, public := newDashboardWebHandler(ds), newPublicDashboardHandler(ds)
	for _, path := range []string{"/api/events", "/api/runs", "/api/prs", "/api/reviewers", "/api/overview", "/api/charts"} {
		var bodies [2]string
		for i, handler := range []http.Handler{full, public} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("%s = %d, want 500", path, rec.Code)
			}
			bodies[i] = rec.Body.String()
		}
		if !strings.Contains(bodies[0], home) || strings.Contains(bodies[1], home) {
			t.Errorf("%s: full says %q, public says %q", path, bodies[0], bodies[1])
		}
	}
}

func TestRunDashboardWebServesBothAddresses(t *testing.T) {
	home := seedPublicDashboardHome(t)
	ctx, cancel := context.WithCancel(context.Background())
	out, outWriter := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- runDashboardWebContext(ctx, home, "127.0.0.1:0", "127.0.0.1:0", "", outWriter, io.Discard)
		_ = outWriter.Close()
	}()
	addresses := make(chan []string, 1)
	go func() {
		text, buffer := "", make([]byte, 4096)
		for {
			n, err := out.Read(buffer)
			text += string(buffer[:n])
			if found := regexp.MustCompile(`http://[0-9.:]+`).FindAllString(text, -1); len(found) == 2 {
				addresses <- found
				_, _ = io.Copy(io.Discard, out)
				return
			}
			if err != nil {
				return
			}
		}
	}()
	select {
	case found := <-addresses:
		for i, want := range []int{http.StatusOK, http.StatusNotFound} {
			resp, err := http.Get(found[i] + "/api/run/public-blocked")
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != want {
				t.Errorf("address %d: run detail = %d, want %d", i, resp.StatusCode, want)
			}
		}
	case <-time.After(60 * time.Second):
		t.Error("the server did not report two addresses")
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
}
