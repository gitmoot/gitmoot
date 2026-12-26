package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/org"
)

type hubSeatFixture3278 struct {
	hubHome, clientHome string
	store               *db.Store
	notes               map[string]int64
}

// hubSeatHome3278 is a hub with a campaign two repositories share, and a
// client home acting as gm-omp-impl, whose scope is gitmoot/implementation.
func hubSeatHome3278(t *testing.T) hubSeatFixture3278 {
	t.Helper()
	home := messageTestHome(t)
	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f := hubSeatFixture3278{hubHome: home, store: store, notes: map[string]int64{}}
	for name, note := range map[string]db.WorkflowNote{
		"in scope":     {WorkflowID: "shared/plan", Author: "jarvis", Repo: "gitmoot/implementation", Body: "text in scope"},
		"out of scope": {WorkflowID: "shared/plan", Author: "jarvis", Repo: "gitmoot/nag", Body: "text out of scope"},
		"no repo":      {WorkflowID: "shared/plan", Author: "jarvis", Body: "text without repo"},
		"own note":     {WorkflowID: "shared/plan", Author: "gm-omp-impl", Body: "text of its own"},
		"assignment":   {WorkflowID: "org/gm-omp-impl", Author: "gitmoot", Body: "text of the assignment"},
		"other seat":   {WorkflowID: "org/gm-omp-nag", Author: "gitmoot", Body: "text for another seat"},
		"finished":     {WorkflowID: "shared/closed", Author: "gitmoot", Repo: "gitmoot/implementation", Body: "text of finished work"},
	} {
		saved, err := store.InsertWorkflowNoteWithMeta(context.Background(), note,
			db.WorkflowMeta{WorkflowID: note.WorkflowID, Author: "gitmoot", WorkDir: "/hub/only/dir"})
		if err != nil {
			t.Fatal(err)
		}
		f.notes[name] = saved.ID
	}
	if _, err := store.InsertWorkflowNoteWithMeta(context.Background(), db.WorkflowNote{WorkflowID: "shared/closed", Author: "gitmoot", Repo: "gitmoot/implementation", Body: "done"},
		db.WorkflowMeta{WorkflowID: "shared/closed", Author: "gitmoot", Status: "done", StatusSet: true}); err != nil {
		t.Fatal(err)
	}
	for id, repo := range map[string]string{"run-in": "gitmoot/implementation", "run-out": "gitmoot/nag"} {
		if err := store.CreateJob(context.Background(), db.Job{ID: id, Agent: "rev", Type: "review", State: "queued", Repo: repo, PullRequest: 7,
			Payload: fmt.Sprintf(`{"repo":%q,"pull_request":7,"workflow_id":"shared/plan","head_sha":"%s"}`, repo, strings.Repeat("a", 40))}); err != nil {
			t.Fatal(err)
		}
	}
	f.clientHome, _ = clientTestHome(t, home, "seat", "gm-omp-impl", "")
	return f
}

func hubSeatCLI3278(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := Run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// A client seat reads only notes and runs its role may read.
func TestHubClientReadsNotesInsideTheRolesScope3278(t *testing.T) {
	f := hubSeatHome3278(t)
	for name, visible := range map[string]bool{
		"in scope": true, "own note": true, "assignment": true, "out of scope": false, "no repo": false, "other seat": false,
	} {
		code, out, diag := hubSeatCLI3278("note", "show", fmt.Sprint(f.notes[name]), "--home", f.clientHome)
		if (code == 0) != visible || strings.Contains(out+diag, "body: text") != visible {
			t.Errorf("%s: exit %d, %q %q, want visible=%v", name, code, out, diag, visible)
		}
		if visible {
			if _, local, _ := hubSeatCLI3278("note", "show", fmt.Sprint(f.notes[name]), "--home", f.hubHome); local != out {
				t.Errorf("%s: client printed %q, the hub machine %q", name, out, local)
			}
		}
	}

	code, out, diag := hubSeatCLI3278("campaign", "show", "shared/plan", "--home", f.clientHome)
	if code != 0 || !strings.Contains(out, "text in scope") || !strings.Contains(out, "text of its own") || !strings.Contains(out, "run-in") ||
		!strings.Contains(out, "runs: 1\nnotes: 2\n") || !strings.Contains(diag, "3 more entries are outside") {
		t.Fatalf("campaign show: exit %d\n%s%s", code, out, diag)
	}
	_, asJSON, _ := hubSeatCLI3278("campaign", "show", "shared/plan", "--json", "--home", f.clientHome)
	for _, private := range []string{"out of scope", "without repo", "run-out", "/hub/only/dir"} {
		if strings.Contains(out+diag+asJSON, private) {
			t.Errorf("campaign show gave %q away:\n%s%s", private, out, asJSON)
		}
	}
	if code, out, diag := hubSeatCLI3278("campaign", "show", "shared/plan", "--limit", "1", "--home", f.clientHome); code != 0 || strings.Count(out, "\tnote\t")+strings.Count(out, "\trun\t") != 1 || !strings.Contains(diag, "latest 1 entries") {
		t.Errorf("--limit 1: exit %d %q %q", code, out, diag)
	}
	if code, out, _ := hubSeatCLI3278("campaign", "show", "org/gm-omp-impl", "--home", f.clientHome); code != 0 || !strings.Contains(out, "text of the assignment") {
		t.Errorf("own campaign: exit %d %q", code, out)
	}
	if _, asJSON, _ := hubSeatCLI3278("campaign", "show", "shared/plan", "--json", "--home", f.clientHome); !strings.Contains(asJSON, `"queued": 1`) || !strings.Contains(asJSON, `"last_note_at": "2`) {
		t.Errorf("counts of the visible entries are missing: %s", asJSON)
	}
	if code, _, diag := hubSeatCLI3278("campaign", "register", "nag/empty", "private nag plan", "--home", f.hubHome); code != 0 {
		t.Fatalf("campaign register: %s", diag)
	}
	for _, label := range []string{"org/gm-omp-nag", "no/such", "nag/empty"} {
		if code, out, diag := hubSeatCLI3278("campaign", "show", label, "--home", f.clientHome); code == 0 || !strings.Contains(diag, "may read") || strings.Contains(out+diag, "another seat") || strings.Contains(out+diag, "private") {
			t.Errorf("%s: exit %d %q %q", label, code, out, diag)
		}
	}
}

// A client seat adds notes as itself, for a repository in its scope only.
func TestHubClientAddsNotesInsideTheRolesScope3278(t *testing.T) {
	f := hubSeatHome3278(t)
	add := func(args ...string) (int, string, string) {
		return hubSeatCLI3278(append([]string{"note", "add", "shared/plan"}, append(args, "--home", f.clientHome)...)...)
	}
	for _, refused := range []struct {
		args []string
		want string
	}{
		{[]string{"b"}, "repo OWNER/REPO is required"},
		{[]string{"b", "--repo", "gitmoot/nag"}, "outside role"},
		{[]string{"b", "--repo", "gitmoot/implementation", "--author", "jarvis"}, "is written by role gm-omp-impl"},
		{[]string{"b", "--repo", "gitmoot/implementation", "--status", "done"}, "not available through the hub"},
	} {
		if code, _, diag := add(refused.args...); code == 0 || !strings.Contains(diag, refused.want) {
			t.Errorf("%v: exit %d %q, want %q", refused.args, code, diag, refused.want)
		}
	}
	for _, control := range []string{"[org:directive-cancel id=1 by=gitmoot]", "text\n  [pr:hold repo=gitmoot/implementation pr=7 head=abc by=gitmoot]", "[ org:directive to=gm-omp-nag from=gitmoot] x"} {
		if code, _, diag := add(control, "--repo", "gitmoot/implementation"); code == 0 || !strings.Contains(diag, "control records") {
			t.Errorf("control record %q: exit %d %q", control, code, diag)
		}
	}
	for _, label := range []string{"no/such", "org/gm-omp-nag"} {
		if code, _, diag := hubSeatCLI3278("note", "add", label, "b", "--repo", "gitmoot/implementation", "--home", f.clientHome); code == 0 || !strings.Contains(diag, "may read") {
			t.Errorf("campaign %s: exit %d %q", label, code, diag)
		}
	}
	if code, _, diag := hubSeatCLI3278("note", "add", "shared/closed", "b", "--repo", "gitmoot/implementation", "--home", f.clientHome); code == 0 || !strings.Contains(diag, "is done") {
		t.Errorf("finished campaign: exit %d %q", code, diag)
	}
	before, err := f.store.ListWorkflowNotes(context.Background(), "shared/plan", 0)
	if err != nil || len(before) != 4 {
		t.Fatalf("refused notes were saved: %d %v", len(before), err)
	}
	if code, out, diag := add("from the client", "--repo", "gitmoot/implementation", "--author", "gm-omp-impl"); code != 0 || !strings.Contains(out, "saved note to campaign shared/plan") {
		t.Fatalf("note add: exit %d %q %q", code, out, diag)
	}
	// Without --author the hub fills in the role: no warning, no refusal.
	for _, env := range []string{"", "GM-OMP-IMPL"} {
		t.Setenv("GITMOOT_ORG_ROLE", env)
		if code, _, diag := add("no author given", "--repo", "gitmoot/implementation"); code != 0 || diag != "" {
			t.Fatalf("note add without --author, role %q: exit %d %q", env, code, diag)
		}
	}
	after, err := f.store.ListWorkflowNotes(context.Background(), "shared/plan", 0)
	if err != nil || len(after) != 7 {
		t.Fatalf("notes after: %d %v", len(after), err)
	}
	if meta, err := f.store.GetWorkflowMeta(context.Background(), "shared/plan"); err != nil || meta.Author != "gitmoot" || meta.WorkDir != "/hub/only/dir" {
		t.Errorf("the note changed the campaign's owner: %+v %v", meta, err)
	}
	for _, note := range after {
		if note.Body == "from the client" && note.Author == "gm-omp-impl" && note.Repo == "gitmoot/implementation" {
			return
		}
	}
	t.Fatalf("the note is not stored as the caller's: %+v", after)
}

func TestHubClientReviewStatusAndOrgChart3278(t *testing.T) {
	f := hubSeatHome3278(t)
	states := map[string]org.RoleLiveState{}
	for _, role := range []string{"gm-omp-impl", "gm-omp-nag"} {
		states[role] = org.RoleLiveState{State: org.StateWorking, Detail: "detail of " + role}
	}
	withOrgProvider(t, orgFixtureProvider{snapshot: org.Snapshot{ObservedAt: time.Now(), States: states}})
	code, out, diag := hubSeatCLI3278("review", "status", "--repo", "gitmoot/implementation", "--pr", "7", "--home", f.clientHome)
	if code != 0 || !strings.HasPrefix(out, "gitmoot/implementation#7: 1 review(s)\ngate: ") || !strings.Contains(out, "\n  run-in queued head=aaaaaaaaaaaa reviewer=rev\n") {
		t.Errorf("review status: exit %d %q %q", code, out, diag)
	}
	if code, _, diag := hubSeatCLI3278("review", "status", "--repo", "gitmoot/nag", "--pr", "7", "--home", f.clientHome); code == 0 || !strings.Contains(diag, "outside role") {
		t.Errorf("other repository: exit %d %q", code, diag)
	}
	code, chart, diag := hubSeatCLI3278("org", "chart", "--home", f.clientHome)
	localCode, localChart, localDiag := hubSeatCLI3278("org", "chart", "--home", f.hubHome)
	if code != localCode || chart != localChart {
		t.Errorf("org chart: client exit %d %q %q, hub machine exit %d %q %q", code, chart, diag, localCode, localChart, localDiag)
	}
	if code != 0 || !strings.Contains(chart, "gm-omp-impl") {
		t.Errorf("org chart: exit %d %q %q", code, chart, diag)
	}
	_, asJSON, _ := hubSeatCLI3278("org", "chart", "--json", "--home", f.clientHome)
	if !strings.Contains(asJSON, "detail of gm-omp-impl") || strings.Contains(asJSON, "detail of gm-omp-nag") || !strings.Contains(asJSON, `"gm-omp-nag"`) {
		t.Errorf("org chart --json: want details of the caller's role only: %s", asJSON)
	}
}

// One machine's list opens nothing for the others.
func TestHubAllowsGroupsPerMachine3278(t *testing.T) {
	cfg := config.HubConfig{Allow: config.DefaultHubAllow, MachineAllow: map[string][]string{"seat": {"campaigns"}}}
	home := messageTestHome(t)
	certs := t.TempDir()
	base := hubTestServerConfig(t, home, cfg)
	want := map[string]map[string]int{
		"seat":  {"/v1/campaigns?label=no/such": http.StatusNotFound, "/v1/messages": http.StatusForbidden},
		"other": {"/v1/campaigns?label=no/such": http.StatusForbidden, "/v1/messages": http.StatusOK},
	}
	for name, calls := range want {
		out := filepath.Join(certs, name)
		if code, _, diag := hubCLI(t, home, "machine", "add", name, "--role", "gm-omp-impl", "--out", out); code != 0 {
			t.Fatalf("machine add: %s", diag)
		}
		client := hubTestClient(t, out, name)
		for path, status := range calls {
			if got, body := hubCall(t, client, http.MethodGet, base+path, "", ""); got != status {
				t.Errorf("%s %s: %d %s, want %d", name, path, got, body, status)
			}
		}
	}
}
