package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

func TestRepositoryExists(t *testing.T) {
	repo := Repository{Owner: "o", Name: "r"}

	t.Run("exists", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{{Stdout: `{"nameWithOwner":"o/r"}`}}}
		client := GhClient{Runner: runner}
		ok, err := client.RepositoryExists(context.Background(), repo)
		if err != nil || !ok {
			t.Fatalf("RepositoryExists = (%v, %v), want (true, nil)", ok, err)
		}
		runner.wantArgs(t, 0, "repo", "view", "o/r", "--json", "nameWithOwner")
	})

	t.Run("not found", func(t *testing.T) {
		runner := &fakeRunner{
			results: []subprocess.Result{{Stderr: "HTTP 404: Not Found (https://api.github.com/repos/o/r)"}},
			errs:    []error{errors.New("exit status 1")},
		}
		client := GhClient{Runner: runner}
		ok, err := client.RepositoryExists(context.Background(), repo)
		if err != nil || ok {
			t.Fatalf("RepositoryExists = (%v, %v), want (false, nil)", ok, err)
		}
	})

	t.Run("graphql could-not-resolve maps to not found", func(t *testing.T) {
		// `gh repo view` reports a missing repo via the GraphQL resolver rather
		// than HTTP 404; this is the phrasing that previously dead-ended the
		// setup pickers' create offer.
		runner := &fakeRunner{
			results: []subprocess.Result{{Stderr: "GraphQL: Could not resolve to a Repository with the name 'o/r'. (repository)"}},
			errs:    []error{errors.New("exit status 1")},
		}
		client := GhClient{Runner: runner}
		ok, err := client.RepositoryExists(context.Background(), repo)
		if err != nil || ok {
			t.Fatalf("RepositoryExists = (%v, %v), want (false, nil) for could-not-resolve", ok, err)
		}
	})

	t.Run("auth error propagates", func(t *testing.T) {
		runner := &fakeRunner{
			results: []subprocess.Result{{Stderr: "gh: To get started with GitHub CLI, please run: gh auth login"}},
			errs:    []error{errors.New("exit status 4")},
		}
		client := GhClient{Runner: runner}
		ok, err := client.RepositoryExists(context.Background(), repo)
		if err == nil || ok {
			t.Fatalf("RepositoryExists = (%v, %v), want (false, non-nil) on auth error", ok, err)
		}
	})

	t.Run("empty repo", func(t *testing.T) {
		client := GhClient{Runner: &fakeRunner{}}
		if _, err := client.RepositoryExists(context.Background(), Repository{}); err == nil {
			t.Fatal("expected error for empty repo")
		}
	})
}

func TestCreateRepository(t *testing.T) {
	repo := Repository{Owner: "o", Name: "r"}

	t.Run("private", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{{}}}
		client := GhClient{Runner: runner}
		if err := client.CreateRepository(context.Background(), repo, true); err != nil {
			t.Fatalf("CreateRepository: %v", err)
		}
		runner.wantArgs(t, 0, "repo", "create", "o/r", "--private", "--add-readme")
	})

	t.Run("public", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{{}}}
		client := GhClient{Runner: runner}
		if err := client.CreateRepository(context.Background(), repo, false); err != nil {
			t.Fatalf("CreateRepository: %v", err)
		}
		runner.wantArgs(t, 0, "repo", "create", "o/r", "--public", "--add-readme")
	})

	t.Run("error propagates", func(t *testing.T) {
		runner := &fakeRunner{
			results: []subprocess.Result{{Stderr: "name already exists"}},
			errs:    []error{errors.New("exit status 1")},
		}
		client := GhClient{Runner: runner}
		if err := client.CreateRepository(context.Background(), repo, true); err == nil {
			t.Fatal("expected error to propagate")
		}
	})
}

func TestDeleteFile(t *testing.T) {
	repo := Repository{Owner: "o", Name: "r"}

	t.Run("deletes existing file", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{{Stdout: `{"sha":"blob-sha"}`}, {Stdout: `{}`}}}
		client := GhClient{Runner: runner, MaxRetries: 1}
		file, err := client.DeleteFile(context.Background(), DeleteFileInput{
			Repo: repo, Path: "pipelines/nightly/old.md", Message: "Publish pipeline nightly", Branch: "main",
		})
		if err != nil {
			t.Fatalf("DeleteFile: %v", err)
		}
		if file.Path != "pipelines/nightly/old.md" || file.SHA != "blob-sha" {
			t.Fatalf("DeleteFile result = %+v", file)
		}
		runner.wantArgs(t, 0, "api", "-X", "GET", "repos/o/r/contents/pipelines/nightly/old.md", "-f", "ref=main")
		runner.wantArgs(t, 1, "api", "-X", "DELETE", "repos/o/r/contents/pipelines/nightly/old.md", "-f", "message=Publish pipeline nightly", "-f", "sha=blob-sha", "-f", "branch=main")
	})

	t.Run("already missing is idempotent", func(t *testing.T) {
		runner := &fakeRunner{
			results: []subprocess.Result{{Stderr: "gh: Not Found (HTTP 404)"}},
			errs:    []error{errors.New("exit status 1")},
		}
		client := GhClient{Runner: runner, MaxRetries: 1}
		file, err := client.DeleteFile(context.Background(), DeleteFileInput{Repo: repo, Path: "gone.md"})
		if err != nil || file.Path != "gone.md" {
			t.Fatalf("DeleteFile missing = (%+v, %v)", file, err)
		}
		if len(runner.calls) != 1 {
			t.Fatalf("DeleteFile missing calls = %d", len(runner.calls))
		}
	})
}

func TestCloneRepository(t *testing.T) {
	repo := Repository{Owner: "o", Name: "r"}

	t.Run("clones to dir", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{{}}}
		client := GhClient{Runner: runner}
		if err := client.CloneRepository(context.Background(), repo, "/tmp/o-r"); err != nil {
			t.Fatalf("CloneRepository: %v", err)
		}
		runner.wantArgs(t, 0, "repo", "clone", "o/r", "/tmp/o-r")
	})

	t.Run("requires a destination", func(t *testing.T) {
		client := GhClient{Runner: &fakeRunner{results: []subprocess.Result{{}}}}
		if err := client.CloneRepository(context.Background(), repo, ""); err == nil {
			t.Fatal("expected an error for an empty destination")
		}
	})
}

func TestDeleteRepository(t *testing.T) {
	repo := Repository{Owner: "o", Name: "r"}

	t.Run("deletes", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{{}}}
		client := GhClient{Runner: runner}
		if err := client.DeleteRepository(context.Background(), repo); err != nil {
			t.Fatalf("DeleteRepository: %v", err)
		}
		runner.wantArgs(t, 0, "repo", "delete", "o/r", "--yes")
	})

	t.Run("missing delete_repo scope maps to remedy", func(t *testing.T) {
		runner := &fakeRunner{
			results: []subprocess.Result{{Stderr: "HTTP 403: Must have admin rights... This API operation needs the \"delete_repo\" scope"}},
			errs:    []error{errors.New("exit status 1")},
		}
		client := GhClient{Runner: runner}
		err := client.DeleteRepository(context.Background(), repo)
		if err == nil || !strings.Contains(err.Error(), "gh auth refresh -h github.com -s delete_repo") {
			t.Fatalf("expected the scope remedy in the error, got %v", err)
		}
	})

	t.Run("other errors propagate unchanged", func(t *testing.T) {
		runner := &fakeRunner{
			results: []subprocess.Result{{Stderr: "HTTP 404: Not Found"}},
			errs:    []error{errors.New("exit status 1")},
		}
		client := GhClient{Runner: runner}
		err := client.DeleteRepository(context.Background(), repo)
		if err == nil || strings.Contains(err.Error(), "delete_repo") {
			t.Fatalf("non-scope error should propagate without the remedy, got %v", err)
		}
	})

	t.Run("empty repo", func(t *testing.T) {
		client := GhClient{Runner: &fakeRunner{}}
		if err := client.DeleteRepository(context.Background(), Repository{}); err == nil {
			t.Fatal("expected error for empty repo")
		}
	})
}

func TestListIssueCommentsDedupesByID(t *testing.T) {
	conditionalOff(t)
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `[
				{"id": 11, "body": "first", "html_url": "https://example.com/1", "user": {"login": "alice"}},
				{"id": 11, "body": "duplicate", "html_url": "https://example.com/1", "user": {"login": "alice"}}
			]
			[
				{"id": 12, "body": "second", "html_url": "https://example.com/2", "user": {"login": "bob"}}
			]`,
		}},
	}
	client := GhClient{Runner: runner}

	comments, err := client.ListIssueComments(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 2)

	if err != nil {
		t.Fatalf("ListIssueComments returned error: %v", err)
	}
	if len(comments) != 2 {
		t.Fatalf("comments length = %d, want 2", len(comments))
	}
	if comments[0].Body != "first" || comments[1].Author != "bob" {
		t.Fatalf("comments were not decoded in first-seen order: %+v", comments)
	}
	runner.wantArgs(t, 0, "api", "--paginate", "repos/gitmoot/gitmoot/issues/2/comments?per_page=100")
}

func TestListRepoIssueCommentsPassesSinceAndGroupsByIssue(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			// Single-page (apiPageJSON) repo-wide payload: comments for a plain issue
			// (#41) AND a PR (#42, every PR is an issue), each carrying issue_url.
			Stdout: `[
				{"id": 11, "body": "@a ask on issue", "issue_url": "https://api.github.com/repos/gitmoot/gitmoot/issues/41", "updated_at": "2026-06-27T10:00:00Z", "user": {"login": "alice"}},
				{"id": 12, "body": "@a ask on PR", "issue_url": "https://api.github.com/repos/gitmoot/gitmoot/issues/42", "updated_at": "2026-06-27T11:00:00Z", "user": {"login": "bob"}},
				{"id": 11, "body": "duplicate", "issue_url": "https://api.github.com/repos/gitmoot/gitmoot/issues/41", "updated_at": "2026-06-27T10:00:00Z", "user": {"login": "alice"}}
			]`,
		}},
	}
	client := GhClient{Runner: runner}

	since := time.Date(2026, 6, 27, 9, 30, 0, 0, time.UTC)
	comments, err := client.ListRepoIssueComments(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, since)
	if err != nil {
		t.Fatalf("ListRepoIssueComments returned error: %v", err)
	}
	if len(comments) != 2 {
		t.Fatalf("comments length = %d, want 2 (deduped by id): %+v", len(comments), comments)
	}
	// PR conversation comments are INCLUDED (the @mention command channel).
	if comments[0].IssueNumber != 41 || comments[1].IssueNumber != 42 {
		t.Fatalf("IssueNumber not parsed from issue_url: %+v", comments)
	}
	if comments[1].Author != "bob" {
		t.Fatalf("author decode: %+v", comments[1])
	}
	// One bounded page (no --paginate), since passthrough as RFC3339, oldest-first.
	runner.wantArgs(t, 0, "api", "-i", "-X", "GET", "repos/gitmoot/gitmoot/issues/comments",
		"-f", "sort=updated", "-f", "direction=asc", "-f", "per_page=100",
		"-f", "since=2026-06-27T09:30:00Z")
}

func TestListRepoIssueCommentsZeroSinceOmitsFilter(t *testing.T) {
	runner := &fakeRunner{results: []subprocess.Result{{Stdout: `[]`}}}
	client := GhClient{Runner: runner}

	if _, err := client.ListRepoIssueComments(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, time.Time{}); err != nil {
		t.Fatalf("ListRepoIssueComments returned error: %v", err)
	}
	// A zero since omits the since= arg entirely (no whole-history backfill trigger).
	runner.wantArgs(t, 0, "api", "-i", "-X", "GET", "repos/gitmoot/gitmoot/issues/comments",
		"-f", "sort=updated", "-f", "direction=asc", "-f", "per_page=100")
}

func TestPostIssueCommentUsesIssueCommentsEndpoint(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"id": 21, "body": "done", "html_url": "https://github.com/gitmoot/gitmoot/pull/2#issuecomment-21", "user": {"login": "gitmoot"}}`,
		}},
	}
	client := GhClient{Runner: runner}

	comment, err := client.PostIssueComment(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 2, "done")

	if err != nil {
		t.Fatalf("PostIssueComment returned error: %v", err)
	}
	if comment.ID != 21 || comment.Body != "done" {
		t.Fatalf("comment = %+v", comment)
	}
	runner.wantArgs(t, 0, "api", "repos/gitmoot/gitmoot/issues/2/comments", "-f", "body=done")
}

func TestCreateIssueUsesIssuesEndpoint(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"number": 8, "title": "Review run-1", "state": "open", "html_url": "https://github.com/gitmoot/gitmoot/issues/8"}`,
		}},
	}
	client := GhClient{Runner: runner}

	issue, err := client.CreateIssue(context.Background(), CreateIssueInput{
		Repo:  Repository{Owner: "gitmoot", Name: "gitmoot"},
		Title: "Review run-1",
		Body:  "body",
	})

	if err != nil {
		t.Fatalf("CreateIssue returned error: %v", err)
	}
	if issue.Number != 8 || issue.URL != "https://github.com/gitmoot/gitmoot/issues/8" {
		t.Fatalf("issue = %+v", issue)
	}
	runner.wantArgs(t, 0, "api", "repos/gitmoot/gitmoot/issues", "-f", "title=Review run-1", "-f", "body=body")
}

func TestCreateIssueAppliesLabelsBestEffort(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stdout: `{"number": 8, "title": "Bug", "state": "open", "html_url": "https://github.com/gitmoot/gitmoot/issues/8"}`},
			{Stderr: "HTTP 422: Validation Failed"},
			{Stderr: "HTTP 422: Validation Failed"},
			{Stderr: "HTTP 422: Validation Failed"},
		},
		errs: []error{
			nil,
			errors.New("exit status 1"),
			errors.New("exit status 1"),
			errors.New("exit status 1"),
		},
	}
	client := GhClient{Runner: runner}
	resetKnownLabels()

	issue, err := client.CreateIssue(context.Background(), CreateIssueInput{
		Repo:   Repository{Owner: "gitmoot", Name: "gitmoot"},
		Title:  "Bug",
		Body:   "body",
		Labels: []string{"gitmoot-dashboard-report", "bug"},
	})

	if err != nil {
		t.Fatalf("CreateIssue returned error: %v", err)
	}
	if issue.Number != 8 {
		t.Fatalf("issue = %+v", issue)
	}
	runner.wantArgs(t, 0, "api", "repos/gitmoot/gitmoot/issues", "-f", "title=Bug", "-f", "body=body")
	runner.wantArgs(t, 1, "api", "repos/gitmoot/gitmoot/labels", "-f", "name=gitmoot-dashboard-report", "-f", "color=5319e7", "-f", "description=Gitmoot-generated bug report")
	runner.wantArgs(t, 2, "api", "repos/gitmoot/gitmoot/labels", "-f", "name=bug", "-f", "color=d73a4a", "-f", "description=Something is not working")
	runner.wantArgs(t, 3, "api", "repos/gitmoot/gitmoot/issues/8/labels", "-f", "labels[]=gitmoot-dashboard-report", "-f", "labels[]=bug")
	if issue.Labels != nil {
		t.Fatalf("labels = %v, want none reported when the add failed", issue.Labels)
	}
}

// #2821: AddIssueLabels reports the labels the issue carries after the add, so
// a caller that requires them can confirm them, and a failed add is an error.
func TestAddIssueLabelsReportsTheIssueLabels(t *testing.T) {
	resetKnownLabels()
	repo := Repository{Owner: "gitmoot", Name: "gitmoot"}
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stderr: "HTTP 422: Validation Failed"},
			{Stdout: `[{"name":"bug"},{"name":"review-deferred"}]`},
			{Stderr: "HTTP 422: Validation Failed"},
			{Stderr: "HTTP 403: Forbidden"},
		},
		errs: []error{errors.New("exit status 1"), nil, errors.New("exit status 1"), errors.New("exit status 1")},
	}
	client := GhClient{Runner: runner}

	labels, err := client.AddIssueLabels(context.Background(), repo, 5, []string{"review-deferred", " review-deferred "})
	if err != nil || strings.Join(labels, ",") != "bug,review-deferred" {
		t.Fatalf("labels = %v err = %v, want the issue's labels after the add", labels, err)
	}
	runner.wantArgs(t, 0, "api", "repos/gitmoot/gitmoot/labels", "-f", "name=review-deferred", "-f", "color=ededed")
	runner.wantArgs(t, 1, "api", "repos/gitmoot/gitmoot/issues/5/labels", "-f", "labels[]=review-deferred")

	if _, err := client.AddIssueLabels(context.Background(), repo, 5, []string{"review-deferred"}); err == nil {
		t.Fatal("a failed add returned no error")
	}
}

// AddIssueLabels skips the label create for a label GitHub already confirmed
// in this process (#2841): a repeat is a 422 that only spends core quota.
func TestAddIssueLabelsCreatesAConfirmedLabelOncePerProcess(t *testing.T) {
	resetKnownLabels()
	t.Cleanup(resetKnownLabels)
	repo := Repository{Owner: "o", Name: "r"}
	runner := &fakeRunner{results: []subprocess.Result{
		{}, {Stdout: `[{"name":"review-deferred"}]`},
		{Stdout: `[{"name":"review-deferred"}]`},
	}}
	// A fresh GhClient per call, as the daemon makes them.
	for i := range 2 {
		if _, err := (&GhClient{Runner: runner}).AddIssueLabels(context.Background(), repo, int64(5+i), []string{"review-deferred"}); err != nil {
			t.Fatalf("AddIssueLabels #%d: %v", i, err)
		}
	}
	if len(runner.calls) != 3 {
		t.Fatalf("calls = %v, want one label create and two issue-label adds", runner.calls)
	}
	runner.wantArgs(t, 0, "api", "repos/o/r/labels", "-f", "name=review-deferred", "-f", "color=ededed")
	runner.wantArgs(t, 1, "api", "repos/o/r/issues/5/labels", "-f", "labels[]=review-deferred")
	runner.wantArgs(t, 2, "api", "repos/o/r/issues/6/labels", "-f", "labels[]=review-deferred")
}

// A label create refused as already_exists confirms the label as well as one
// that succeeded; a create that failed any other way is tried again, and a
// label the attach did not carry is created again (#2841).
func TestAddIssueLabelsRetriesAnUnconfirmedLabelCreate(t *testing.T) {
	repo := Repository{Owner: "o", Name: "r"}
	attached := subprocess.Result{Stdout: `[{"name":"review-deferred"}]`}
	cases := []struct {
		name    string
		create  subprocess.Result
		err     error
		attach  subprocess.Result
		creates int
	}{
		{name: "already_exists confirms", create: subprocess.Result{Stdout: `{"message":"Validation Failed","errors":[{"resource":"Label","code":"already_exists","field":"name"}]}`, Stderr: "gh: Validation Failed (HTTP 422)"}, err: errors.New("exit status 1"), attach: attached, creates: 1},
		{name: "a failed create is retried", create: subprocess.Result{Stderr: "gh: HTTP 403: Resource not accessible"}, err: errors.New("exit status 1"), attach: attached, creates: 2},
		{name: "a label the attach lacks is created again", create: subprocess.Result{}, attach: subprocess.Result{Stdout: `[]`}, creates: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetKnownLabels()
			t.Cleanup(resetKnownLabels)
			runner := &labelRunner{create: tc.create, createErr: tc.err, attach: tc.attach}
			for i := range 2 {
				_, _ = (&GhClient{Runner: runner}).AddIssueLabels(context.Background(), repo, int64(5+i), []string{"review-deferred"})
			}
			if runner.creates != tc.creates {
				t.Fatalf("label creates = %d, want %d", runner.creates, tc.creates)
			}
		})
	}
}

// A label GitHub confirmed earlier but that was deleted since: the create is
// skipped, the attach comes back without it, so the label is created and
// attached again on the same call and the issue that exposed the deletion
// carries it (#2842 round 2).
func TestAddIssueLabelsRepairsTheIssueWhenAKnownLabelWasDeleted(t *testing.T) {
	resetKnownLabels()
	t.Cleanup(resetKnownLabels)
	repo := Repository{Owner: "o", Name: "r"}
	setLabelKnown(repo, "review-deferred", true)
	runner := &labelRunner{attaches: []subprocess.Result{
		{Stdout: `[{"name":"other"}]`},
		{Stdout: `[{"name":"other"},{"name":"review-deferred"}]`},
	}}
	names, err := (&GhClient{Runner: runner}).AddIssueLabels(context.Background(), repo, 5, []string{"review-deferred"})
	if err != nil {
		t.Fatal(err)
	}
	if runner.creates != 1 || runner.attachCalls != 2 || !slices.Contains(names, "review-deferred") {
		t.Fatalf("creates = %d attaches = %d labels = %v, want one create, a second attach, and the label carried", runner.creates, runner.attachCalls, names)
	}
	if !labelKnown(repo, "review-deferred") {
		t.Fatal("the recreated label is not known again")
	}
}

// labelRunner answers AddIssueLabels' two kinds of request by endpoint.
// attaches, when set, answers the issue-labels POSTs in order (the last one
// repeats); otherwise every attach gets attach.
type labelRunner struct {
	create      subprocess.Result
	createErr   error
	attach      subprocess.Result
	attaches    []subprocess.Result
	creates     int
	attachCalls int
}

func (r *labelRunner) LookPath(file string) (string, error) { return (&fakeRunner{}).LookPath(file) }

func (r *labelRunner) Run(_ context.Context, _ string, _ string, args ...string) (subprocess.Result, error) {
	if slices.Contains(args, "repos/o/r/labels") {
		r.creates++
		return r.create, r.createErr
	}
	r.attachCalls++
	if len(r.attaches) > 0 {
		return r.attaches[min(r.attachCalls, len(r.attaches))-1], nil
	}
	return r.attach, nil
}

func TestIssueDecodesLabelNames(t *testing.T) {
	var issue Issue
	if err := json.Unmarshal([]byte(`{"number":5,"labels":[{"name":"review-deferred"},{"name":" "},{"name":"agent:gitmoot"}]}`), &issue); err != nil {
		t.Fatal(err)
	}
	if strings.Join(issue.Labels, ",") != "review-deferred,agent:gitmoot" {
		t.Fatalf("labels = %v", issue.Labels)
	}
}

func TestSearchOpenIssuesUsesIssueSearchEndpoint(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"items":[{"number":8,"title":"Bug","state":"open","html_url":"https://github.com/gitmoot/gitmoot/issues/8","body":"<!-- gitmoot:dashboard-report fingerprint:abc -->"}]}`,
		}},
	}
	client := GhClient{Runner: runner}

	issues, err := client.SearchOpenIssues(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, "<!-- gitmoot:dashboard-report fingerprint:abc -->")

	if err != nil {
		t.Fatalf("SearchOpenIssues returned error: %v", err)
	}
	if len(issues) != 1 || issues[0].Number != 8 || !strings.Contains(issues[0].Body, "fingerprint:abc") {
		t.Fatalf("issues = %+v", issues)
	}
	runner.wantArgs(t, 0, "api", "-X", "GET", "search/issues", "-f", `q=repo:gitmoot/gitmoot is:issue is:open in:body "<!-- gitmoot:dashboard-report fingerprint:abc -->"`)
}

func TestSearchIssuesByTitleKeepsOnlyExactTitles(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"items":[
				{"number":8,"title":"[design-notes] o/r 2026-W45","state":"closed","html_url":"https://github.com/o/r/issues/8"},
				{"number":9,"title":"[design-notes] o/r 2026-W45 follow-up","state":"open","html_url":"https://github.com/o/r/issues/9"},
				{"number":10,"title":"[design-notes] o/r 2026-W45","state":"open","html_url":"https://github.com/o/r/pull/10","pull_request":{"url":"x"}}
			]}`,
		}},
	}
	client := GhClient{Runner: runner}

	issues, err := client.SearchIssuesByTitle(context.Background(), Repository{Owner: "o", Name: "r"}, "[design-notes] o/r 2026-W45")
	if err != nil {
		t.Fatalf("SearchIssuesByTitle returned error: %v", err)
	}
	if len(issues) != 1 || issues[0].Number != 8 {
		t.Fatalf("issues = %+v, want only the exact-title issue #8", issues)
	}
	// No label in the query (#2566): labels are applied best effort after the
	// issue is created, so an issue whose labels never landed is still found.
	runner.wantArgs(t, 0, "api", "-X", "GET", "search/issues", "-f", `q=repo:o/r is:issue in:title "[design-notes] o/r 2026-W45"`)
}

func TestSearchIssuesByBodyDropsPullRequests(t *testing.T) {
	runner := &fakeRunner{results: []subprocess.Result{{
		Stdout: `{"items":[
			{"number":8,"title":"a","state":"closed","html_url":"https://github.com/o/r/issues/8","body":"x\n\nfinding-uid: u1\n"},
			{"number":10,"title":"b","state":"open","html_url":"https://github.com/o/r/pull/10","body":"finding-uid: u1","pull_request":{"url":"x"}}
		]}`,
	}}}
	client := GhClient{Runner: runner}
	issues, complete, err := client.SearchIssuesByBody(context.Background(), Repository{Owner: "o", Name: "r"}, "finding-uid: u1")
	if err != nil {
		t.Fatalf("SearchIssuesByBody returned error: %v", err)
	}
	if len(issues) != 1 || issues[0].Number != 8 || !complete {
		t.Fatalf("issues = %+v complete = %v, want only issue #8 from a complete search", issues, complete)
	}
	runner.wantArgs(t, 0, "api", "-X", "GET", "search/issues", "-f", `q=repo:o/r is:issue in:body "finding-uid: u1"`, "-f", "per_page=100")
}

// A search GitHub flags incomplete reports so: a miss in it proves nothing.
func TestSearchIssuesByBodyReportsAnIncompleteSearch(t *testing.T) {
	runner := &fakeRunner{results: []subprocess.Result{{Stdout: `{"incomplete_results":true,"items":[]}`}}}
	_, complete, err := (&GhClient{Runner: runner}).SearchIssuesByBody(context.Background(), Repository{Owner: "o", Name: "r"}, "finding-uid: u1")
	if err != nil || complete {
		t.Fatalf("complete = %v err = %v, want an incomplete search", complete, err)
	}
}

func TestListNewestIssuesReadsOnePageNewestFirst(t *testing.T) {
	previous := conditionalEnabled()
	ConfigureConditional(false)
	t.Cleanup(func() { ConfigureConditional(previous) })
	runner := &fakeRunner{results: []subprocess.Result{{Stdout: `[
		{"number":11,"html_url":"https://github.com/o/r/pull/11","pull_request":{"url":"x"}},
		{"number":10,"html_url":"https://github.com/o/r/issues/10"}
	]`}}}
	issues, err := (&GhClient{Runner: runner}).ListNewestIssues(context.Background(), Repository{Owner: "o", Name: "r"}, 100)
	if err != nil || len(issues) != 1 || issues[0].Number != 10 {
		t.Fatalf("issues = %+v err = %v, want only issue #10", issues, err)
	}
	runner.wantArgs(t, 0, "api", "-X", "GET", "repos/o/r/issues", "-f", "state=all", "-f", "sort=created", "-f", "direction=desc", "-f", "per_page=100")
}

func TestListIssuesFiltersOutPullRequests(t *testing.T) {
	// GET /repos/{o}/{r}/issues returns issues AND PRs; PRs carry a
	// `pull_request` object. ListIssues must drop those so the issue-comment
	// watcher does not duplicate the PR-watcher.
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `[
				{"number":42,"title":"A real issue","state":"open","html_url":"https://github.com/gitmoot/gitmoot/issues/42","body":"please help"},
				{"number":43,"title":"A pull request","state":"open","html_url":"https://github.com/gitmoot/gitmoot/pull/43","pull_request":{"url":"https://api.github.com/repos/gitmoot/gitmoot/pulls/43"}}
			]`,
		}},
	}
	client := GhClient{Runner: runner}

	issues, err := client.ListIssues(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, "open")
	if err != nil {
		t.Fatalf("ListIssues returned error: %v", err)
	}
	if len(issues) != 1 {
		t.Fatalf("ListIssues returned %d issues, want 1 (PR filtered out): %+v", len(issues), issues)
	}
	if issues[0].Number != 42 || issues[0].IsPullRequest {
		t.Fatalf("issues[0] = %+v, want plain issue #42", issues[0])
	}
	runner.wantArgs(t, 0, "api", "-i", "-X", "GET", "repos/gitmoot/gitmoot/issues", "-f", "state=open", "-f", "per_page=100")
}

func TestListOpenIssuesWithLabelsSharesListIssuesPath(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `[
				{"number":51,"title":"Batch cleanup","state":"open","created_at":"2026-11-25T10:00:00Z"},
				{"number":52,"title":"PR with same labels","state":"open","pull_request":{"url":"https://api.github.com/repos/gitmoot/gitmoot/pulls/52"}}
			]`,
		}},
	}
	client := GhClient{Runner: runner}

	issues, err := client.ListOpenIssuesWithLabels(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, []string{" review-p2 ", "", "agent:builder"})
	if err != nil {
		t.Fatalf("ListOpenIssuesWithLabels returned error: %v", err)
	}
	if len(issues) != 1 || issues[0].Number != 51 || issues[0].IsPullRequest {
		t.Fatalf("issues = %+v, want only non-PR issue #51", issues)
	}
	runner.wantArgs(t, 0, "api", "-i", "-X", "GET", "repos/gitmoot/gitmoot/issues", "-f", "state=open", "-f", "labels=review-p2,agent:builder", "-f", "per_page=100")
}

func TestGetIssueReturnsCanonicalIssueAndRejectsPullRequest(t *testing.T) {
	repo := Repository{Owner: "gitmoot", Name: "gitmoot"}
	t.Run("issue", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{{Stdout: `{"number":42,"title":"Task disposal","state":"closed","html_url":"https://github.com/gitmoot/gitmoot/issues/42"}`}}}
		issue, err := (&GhClient{Runner: runner}).GetIssue(context.Background(), repo, 42)
		if err != nil || issue.Number != 42 || issue.State != "closed" || issue.IsPullRequest {
			t.Fatalf("GetIssue = %+v, err=%v", issue, err)
		}
		runner.wantArgs(t, 0, "api", "repos/gitmoot/gitmoot/issues/42")
	})
	t.Run("pull request", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{{Stdout: `{"number":43,"state":"closed","pull_request":{"url":"https://api.github.com/repos/gitmoot/gitmoot/pulls/43"}}`}}}
		if _, err := (&GhClient{Runner: runner}).GetIssue(context.Background(), repo, 43); err == nil || !strings.Contains(err.Error(), "pull request, not an issue") {
			t.Fatalf("GetIssue(PR) error = %v", err)
		}
	})
}

func TestPreflightChecksGhAuthAndRepoAccess(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stdout: "gh version 2.45.0"},
			{Stdout: "Logged in to github.com"},
			{Stdout: `{"nameWithOwner":"gitmoot/gitmoot"}`},
		},
	}
	client := GhClient{Runner: runner}

	if err := client.Preflight(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}); err != nil {
		t.Fatalf("Preflight returned error: %v", err)
	}

	runner.wantArgs(t, 0, "--version")
	runner.wantArgs(t, 1, "auth", "status", "--hostname", "github.com")
	runner.wantArgs(t, 2, "repo", "view", "gitmoot/gitmoot", "--json", "nameWithOwner")
}

func TestPreflightReportsAuthLoginHint(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stdout: "gh version 2.45.0"},
			{Stderr: "not logged in"},
		},
		errs: []error{nil, errors.New("exit status 1")},
	}
	client := GhClient{Runner: runner}

	err := client.Preflight(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"})

	if err == nil || !strings.Contains(err.Error(), "gh auth login --hostname github.com") {
		t.Fatalf("Preflight error = %v, want auth login hint", err)
	}
	runner.wantArgs(t, 1, "auth", "status", "--hostname", "github.com")
}

func TestPreflightReportsExpectedRepoAccess(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stdout: "gh version 2.45.0"},
			{Stdout: "Logged in to github.com"},
			{Stderr: "Could not resolve repository"},
		},
		errs: []error{nil, nil, errors.New("exit status 1")},
	}
	client := GhClient{Runner: runner}

	err := client.Preflight(context.Background(), Repository{Owner: "owner", Name: "previews"})

	if err == nil || !strings.Contains(err.Error(), "cannot view expected repo owner/previews") {
		t.Fatalf("Preflight error = %v, want expected repo access error", err)
	}
	runner.wantArgs(t, 2, "repo", "view", "owner/previews", "--json", "nameWithOwner")
}

func TestCloseIssueUsesIssueEndpoint(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"number": 8, "title": "Review run-1", "state": "closed", "html_url": "https://github.com/gitmoot/gitmoot/issues/8"}`,
		}},
	}
	client := GhClient{Runner: runner}

	issue, err := client.CloseIssue(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 8)

	if err != nil {
		t.Fatalf("CloseIssue returned error: %v", err)
	}
	if issue.Number != 8 || issue.State != "closed" {
		t.Fatalf("issue = %+v", issue)
	}
	runner.wantArgs(t, 0, "api", "-X", "PATCH", "repos/gitmoot/gitmoot/issues/8", "-f", "state=closed")
}

func TestGetUserPermissionUsesCollaboratorPermissionEndpoint(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"permission": "write", "role_name": "write"}`,
		}},
	}
	client := GhClient{Runner: runner}

	permission, err := client.GetUserPermission(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, "alice")

	if err != nil {
		t.Fatalf("GetUserPermission returned error: %v", err)
	}
	if permission.Permission != "write" || permission.RoleName != "write" {
		t.Fatalf("permission = %+v", permission)
	}
	runner.wantArgs(t, 0, "api", "repos/gitmoot/gitmoot/collaborators/alice/permission")
}

func TestGetUserPermissionMapsNotFoundToNone(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{Stderr: "HTTP 404: Not Found"}},
		errs:    []error{errors.New("exit status 1")},
	}
	client := GhClient{Runner: runner}

	permission, err := client.GetUserPermission(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, "mallory")

	if err != nil {
		t.Fatalf("GetUserPermission returned error: %v", err)
	}
	if permission.Permission != "none" {
		t.Fatalf("permission = %+v, want none", permission)
	}
}

func TestCreateCommitStatusUsesStatusesEndpoint(t *testing.T) {
	conditionalOff(t)
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"id": 31, "state": "success", "context": "gitmoot/task", "description": "ok", "target_url": "https://example.com"}`,
		}},
	}
	client := GhClient{Runner: runner}

	status, err := client.CreateCommitStatus(context.Background(), CommitStatusInput{
		Repo:        Repository{Owner: "gitmoot", Name: "gitmoot"},
		SHA:         "abc123",
		State:       "success",
		Context:     "gitmoot/task",
		Description: "ok",
		TargetURL:   "https://example.com",
	})

	if err != nil {
		t.Fatalf("CreateCommitStatus returned error: %v", err)
	}
	if status.ID != 31 || status.State != "success" {
		t.Fatalf("status = %+v", status)
	}
	runner.wantArgs(t, 0,
		"api",
		"repos/gitmoot/gitmoot/statuses/abc123",
		"-f", "state=success",
		"-f", "context=gitmoot/task",
		"-f", "description=ok",
		"-f", "target_url=https://example.com",
	)
}

func TestGetPullRequestDecodesBaseSHA(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"number": 2, "title": "Task", "state": "open", "html_url": "https://github.com/gitmoot/gitmoot/pull/2", "head": {"ref": "task", "sha": "head123"}, "base": {"ref": "main", "sha": "base123"}}`,
		}},
	}
	client := GhClient{Runner: runner}

	pr, err := client.GetPullRequest(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 2)

	if err != nil {
		t.Fatalf("GetPullRequest returned error: %v", err)
	}
	if pr.HeadSHA != "head123" || pr.BaseSHA != "base123" {
		t.Fatalf("pull request = %+v", pr)
	}
	runner.wantArgs(t, 0, "api", "-i", "repos/gitmoot/gitmoot/pulls/2")
}

func TestGetPullRequestDecodesHeadRepository(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"number": 2, "state": "open", "head": {"ref": "task", "sha": "head123", "repo": {"full_name": "gitmoot/gitmoot"}}, "base": {"ref": "main"}}`,
		}},
	}
	client := GhClient{Runner: runner}

	pr, err := client.GetPullRequest(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 2)
	if err != nil {
		t.Fatalf("GetPullRequest returned error: %v", err)
	}
	if pr.HeadRepoFullName != "gitmoot/gitmoot" {
		t.Fatalf("head repository = %q, want gitmoot/gitmoot", pr.HeadRepoFullName)
	}
}

// The design-notes sweep (#2566) compares a merged PR's merge commit with the
// repository's default branch, both read from the single-PR payload.
func TestGetPullRequestDecodesMergeCommitAndBaseDefaultBranch(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"number": 2, "state": "closed", "merged": true, "merge_commit_sha": "merge123", "head": {"ref": "task", "sha": "head123"}, "base": {"ref": "release", "repo": {"full_name": "neworg/moved", "default_branch": "main"}}}`,
		}},
	}
	client := GhClient{Runner: runner}

	pr, err := client.GetPullRequest(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 2)
	if err != nil {
		t.Fatalf("GetPullRequest returned error: %v", err)
	}
	if pr.MergeSHA != "merge123" || pr.BaseRef != "release" || pr.BaseRepoDefaultBranch != "main" || pr.BaseRepoFullName != "neworg/moved" {
		t.Fatalf("merge sha %q, base ref %q, base default branch %q, base repo %q", pr.MergeSHA, pr.BaseRef, pr.BaseRepoDefaultBranch, pr.BaseRepoFullName)
	}
}

// A renamed file in a compare names its old path: the design-notes sweep
// (#2566) treats a finding citing that path as removed since the merge.
func TestCompareCommitsDecodesRenamedFilesPreviousPath(t *testing.T) {
	conditionalOff(t)
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"status":"ahead","ahead_by":1,"files":[{"filename":"b.go","status":"renamed","previous_filename":"a.go","patch":"@@ -1 +1 @@"}]}`,
		}},
	}
	client := GhClient{Runner: runner}

	compare, err := client.CompareCommits(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, "merge123", "main")
	if err != nil {
		t.Fatalf("CompareCommits returned error: %v", err)
	}
	if len(compare.Files) != 1 || compare.Files[0].PreviousFilename != "a.go" || compare.Files[0].Status != "renamed" {
		t.Fatalf("files = %+v", compare.Files)
	}
	runner.wantArgs(t, 0, "api", "repos/gitmoot/gitmoot/compare/merge123...main")
}

// TestGetPullRequestDecodesBody proves PullRequest.UnmarshalJSON decodes the wire
// `body` field into the additive PullRequest.Body (#467) so the daemon's revert
// detection can read a GitHub Revert-button body (`Reverts owner/repo#NN`).
func TestGetPullRequestDecodesBody(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"number": 9, "title": "Revert \"Add feature\"", "state": "closed", "merged": true, "html_url": "https://github.com/gitmoot/gitmoot/pull/9", "body": "Reverts gitmoot/gitmoot#7", "head": {"ref": "revert-7", "sha": "rev123"}, "base": {"ref": "main", "sha": "base123"}}`,
		}},
	}
	client := GhClient{Runner: runner}

	pr, err := client.GetPullRequest(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 9)

	if err != nil {
		t.Fatalf("GetPullRequest returned error: %v", err)
	}
	if pr.Body != "Reverts gitmoot/gitmoot#7" {
		t.Fatalf("pull request body = %q, want the Reverts anchor", pr.Body)
	}
	if !pr.Merged {
		t.Fatalf("pull request merged = %v, want true", pr.Merged)
	}
}

// TestGetPullRequestBodyDefaultsEmpty proves Body defaults to "" when the wire
// payload omits `body` — the additive field is byte-identical for every existing
// caller that ignores it.
func TestGetPullRequestBodyDefaultsEmpty(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"number": 2, "title": "Task", "state": "open", "html_url": "https://github.com/gitmoot/gitmoot/pull/2", "head": {"ref": "task", "sha": "head123"}, "base": {"ref": "main", "sha": "base123"}}`,
		}},
	}
	client := GhClient{Runner: runner}

	pr, err := client.GetPullRequest(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 2)

	if err != nil {
		t.Fatalf("GetPullRequest returned error: %v", err)
	}
	if pr.Body != "" {
		t.Fatalf("pull request body = %q, want empty default", pr.Body)
	}
}

// TestListRecentClosedPullRequestsDecodesMergedAt proves the bounded closed-PR
// scan (#467) decodes the LIST endpoint's real merged shape: a merged PR comes
// back as state="closed" with merged_at set and NO `merged` boolean. revert
// detection gates on merged_at, so this field must survive decoding.
func TestListRecentClosedPullRequestsDecodesMergedAt(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `[{"number": 20, "title": "Revert \"Task 7\"", "state": "closed", "merged_at": "2026-06-27T12:00:00Z", "html_url": "https://github.com/gitmoot/gitmoot/pull/20", "body": "Reverts #7", "head": {"ref": "revert-task-7"}, "base": {"ref": "main"}}]`,
		}},
	}
	client := GhClient{Runner: runner}

	pulls, err := client.ListRecentClosedPullRequests(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"})
	if err != nil {
		t.Fatalf("ListRecentClosedPullRequests returned error: %v", err)
	}
	if len(pulls) != 1 {
		t.Fatalf("pulls = %d, want 1", len(pulls))
	}
	if pulls[0].MergedAt != "2026-06-27T12:00:00Z" {
		t.Fatalf("merged_at = %q, want the merge timestamp", pulls[0].MergedAt)
	}
	if pulls[0].Merged {
		t.Fatalf("list endpoint must not set Merged; got %v", pulls[0].Merged)
	}

	// The scan must be BOUNDED: a single page (no --paginate) sorted by recency.
	if len(runner.calls) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.calls))
	}
	args := strings.Join(runner.calls[0], " ")
	if strings.Contains(args, "--paginate") {
		t.Fatalf("recent closed scan must NOT paginate the whole history; args = %q", args)
	}
	for _, want := range []string{"state=closed", "sort=updated", "direction=desc", "per_page="} {
		if !strings.Contains(args, want) {
			t.Fatalf("recent closed scan args missing %q; args = %q", want, args)
		}
	}
}

func TestCompareCommitsUsesEscapedCompareEndpoint(t *testing.T) {
	conditionalOff(t)
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `{"status": "ahead", "ahead_by": 3, "behind_by": 0, "files": [{"filename": "internal/review.go", "status": "modified"}]}`,
		}},
	}
	client := GhClient{Runner: runner}

	compare, err := client.CompareCommits(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, "release/1.0", "head123")

	if err != nil {
		t.Fatalf("CompareCommits returned error: %v", err)
	}
	if compare.Status != "ahead" || compare.AheadBy != 3 || compare.BehindBy != 0 ||
		len(compare.Files) != 1 || compare.Files[0].Filename != "internal/review.go" {
		t.Fatalf("compare = %+v", compare)
	}
	if compare.Truncated {
		t.Fatal("a compare BELOW the file cap enumerates the whole range and must NOT be flagged truncated")
	}
	if len(runner.calls) != 1 {
		t.Fatalf("a compare below the file cap must be ONE request; calls = %v", runner.calls)
	}
	runner.wantArgs(t, 0, "api", "repos/gitmoot/gitmoot/compare/release%2F1.0...head123")
}

// comparePayload renders a compare response whose files array carries paths and
// a patch body, so a test can prove first-page metadata survives.
func comparePayload(t *testing.T, status string, aheadBy int, paths []string) string {
	t.Helper()
	files := make([]PullRequestFile, 0, len(paths))
	for _, path := range paths {
		files = append(files, PullRequestFile{Filename: path, Status: "modified", SHA: "sha-" + path, Patch: "@@ -1 +1 @@"})
	}
	payload, err := json.Marshal(CompareResult{Status: status, AheadBy: aheadBy, Files: files})
	if err != nil {
		t.Fatalf("marshal compare payload: %v", err)
	}
	return string(payload)
}

func compareCapFixture(t *testing.T) []string {
	t.Helper()
	capped := make([]string, compareFilesCap)
	for i := range capped {
		capped[i] = fmt.Sprintf("internal/capped/%04d.go", i)
	}
	return capped
}

// A compare that hits GitHub's 300-file cap has an UNKNOWN remainder, and no
// part of any compare response can make it known: the payload declares no total
// file count, and the diff media type truncates silently (measured 2026-08-31:
// five identical requests for torvalds/linux v6.5...v6.6 returned HTTP 200 with
// 8451, 12792, 13158, 13279 and 13897 `diff --git` headers, and a truncated body
// still named every path the capped page named, so any cross-check between the
// two sources reports "complete" on a body missing thousands of files). So the
// cap must be reported as Truncated, in ONE request — a caller reading only the
// object-level status must not pay a multi-megabyte second fetch for a list
// nobody can trust.
func TestCompareCommitsFlagsCappedFileListTruncatedInOneRequest(t *testing.T) {
	capped := compareCapFixture(t)
	runner := &fakeRunner{
		results: []subprocess.Result{{Stdout: comparePayload(t, "ahead", 7, capped)}},
	}
	client := GhClient{Runner: runner}

	compare, err := client.CompareCommits(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, "reviewer-head", "new-head")
	if err != nil {
		t.Fatalf("CompareCommits must not fail a status-only caller on a large range: %v", err)
	}
	if !compare.Truncated {
		t.Fatal("a compare page AT the 300-file cap has an unknown remainder and must be flagged truncated")
	}
	if compare.Status != "ahead" || compare.AheadBy != 7 || len(compare.Files) != compareFilesCap {
		t.Fatalf("compare = %s ahead_by=%d with %d files, want the capped page and its object fields preserved",
			compare.Status, compare.AheadBy, len(compare.Files))
	}
	if patch := compare.Files[0].Patch; patch != "@@ -1 +1 @@" {
		t.Fatalf("first-page file metadata lost for %s: patch = %q", capped[0], patch)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("calls = %v, want exactly the compare request and no diff-media fetch", runner.calls)
	}
}

func TestListPullRequestChecksUsesGhChecksOutput(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `[
				{"name": "test", "state": "SUCCESS", "bucket": "pass", "link": "https://example.com/check", "workflow": "ci"},
				{"name": "lint", "state": "PENDING", "bucket": "pending", "workflow": "ci"}
			]`,
		}},
	}
	client := GhClient{Runner: runner}

	checks, err := client.ListPullRequestChecks(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 2)

	if err != nil {
		t.Fatalf("ListPullRequestChecks returned error: %v", err)
	}
	if len(checks) != 2 || checks[0].Bucket != "pass" || checks[1].Bucket != "pending" {
		t.Fatalf("checks = %+v", checks)
	}
	runner.wantArgs(t, 0,
		"pr", "checks", "2",
		"--repo", "gitmoot/gitmoot",
		"--json", "name,state,bucket,link,workflow,completedAt",
	)
}

func TestListCheckRunsForRefUsesExactCommitSHAAndPaginates(t *testing.T) {
	conditionalOff(t)
	runner := &fakeRunner{results: []subprocess.Result{{Stdout: `
{"name":"page-1-build","status":"completed","conclusion":"success","html_url":"https://example.test/build","completed_at":"2026-07-23T10:00:00Z"}

{"name":"page-2-lint","status":"in_progress","conclusion":"","html_url":"https://example.test/lint","completed_at":null}
`}}}
	client := GhClient{Runner: runner}

	checks, err := client.ListCheckRunsForRef(
		context.Background(),
		Repository{Owner: "gitmoot", Name: "gitmoot"},
		"head123",
	)
	if err != nil {
		t.Fatalf("ListCheckRunsForRef: %v", err)
	}
	if len(checks) != 2 ||
		checks[0].Name != "page-1-build" || checks[0].State != "success" ||
		checks[1].Name != "page-2-lint" || checks[1].State != "in_progress" {
		t.Fatalf("checks = %+v", checks)
	}
	runner.wantArgs(t, 0,
		"api", "--paginate", "--jq",
		".check_runs[] | {app_id: .app.id, name, status, conclusion, html_url, started_at, completed_at}",
		"repos/gitmoot/gitmoot/commits/head123/check-runs?per_page=100",
	)
}

// #3048 review: a ref with more status contexts than one page holds has every
// page read, so a failing context past the first page is seen.
func TestGetCombinedStatusReadsEveryPage(t *testing.T) {
	conditionalOff(t)
	runner := &fakeRunner{results: []subprocess.Result{
		{Stdout: `{"state":"failure","total_count":2,"statuses":[{"context":"page-1","state":"success"}]}`},
		{Stdout: "{\"context\":\"page-1\",\"state\":\"success\"}\n{\"context\":\"page-2\",\"state\":\"failure\"}\n"},
	}}
	client := GhClient{Runner: runner}
	status, err := client.GetCombinedStatus(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, "head123")
	if err != nil {
		t.Fatalf("GetCombinedStatus: %v", err)
	}
	if len(status.Statuses) != 2 || status.Statuses[1].Context != "page-2" || status.Statuses[1].State != "failure" {
		t.Fatalf("statuses = %+v; want both pages", status.Statuses)
	}
	runner.wantArgs(t, 1, "api", "--paginate", "--jq", ".statuses[]", "repos/gitmoot/gitmoot/commits/head123/status?per_page=100")
}

// #2413: a cancelled run superseded by a LATER-started run of the same check at the same head
// must not decide the result, and nothing else may be dropped (fail-closed, review of
// local-review-review-router-18e2806d13ce54a5-1): failures are always kept, a queued rerun
// (started_at null) is always kept and supersedes nothing, and app-less runs are never merged.
func TestListCheckRunsForRefDropsOnlySupersededCancelledRuns(t *testing.T) {
	conditionalOff(t)
	runner := &fakeRunner{results: []subprocess.Result{{Stdout: `
{"app_id":15368,"name":"test (linux)","status":"completed","conclusion":"cancelled","html_url":"u/dup-cancelled","started_at":"2026-10-27T19:00:00Z"}
{"app_id":15368,"name":"test (linux)","status":"completed","conclusion":"success","html_url":"u/dup-success","started_at":"2026-10-27T19:00:10Z"}
{"app_id":15368,"name":"lint","status":"completed","conclusion":"success","html_url":"u/lint-old","started_at":"2026-10-27T19:00:00Z"}
{"app_id":15368,"name":"lint","status":"completed","conclusion":"cancelled","html_url":"u/lint-latest-cancelled","started_at":"2026-10-27T19:02:00Z"}
{"app_id":15368,"name":"test","status":"completed","conclusion":"failure","html_url":"u/other-workflow-failure","started_at":"2026-10-27T19:00:00Z"}
{"app_id":15368,"name":"test","status":"completed","conclusion":"success","html_url":"u/other-workflow-success","started_at":"2026-10-27T19:05:00Z"}
{"app_id":15368,"name":"build","status":"completed","conclusion":"success","html_url":"u/build-old-pass","started_at":"2026-10-27T19:00:00Z"}
{"app_id":15368,"name":"build","status":"queued","conclusion":null,"html_url":"u/build-queued-rerun","started_at":null}
{"app_id":15368,"name":"race","status":"completed","conclusion":"cancelled","html_url":"u/race-cancelled","started_at":"2026-10-27T19:00:00Z"}
{"app_id":15368,"name":"race","status":"queued","conclusion":null,"html_url":"u/race-queued","started_at":null}
{"app_id":15368,"name":"same-start","status":"completed","conclusion":"cancelled","html_url":"u/same-cancelled","started_at":"2026-10-27T19:00:00Z"}
{"app_id":15368,"name":"same-start","status":"completed","conclusion":"success","html_url":"u/same-success","started_at":"2026-10-27T19:00:00Z"}
{"app_id":null,"name":"legacy","status":"completed","conclusion":"cancelled","html_url":"u/appless-cancelled","started_at":"2026-10-27T19:00:00Z"}
{"app_id":null,"name":"legacy","status":"completed","conclusion":"success","html_url":"u/appless-success","started_at":"2026-10-27T19:05:00Z"}
{"app_id":999,"name":"test (linux)","status":"completed","conclusion":"cancelled","html_url":"u/other-app-cancelled","started_at":"2026-10-27T18:00:00Z"}
`}}}
	client := GhClient{Runner: runner}
	checks, err := client.ListCheckRunsForRef(context.Background(), Repository{Owner: "o", Name: "r"}, "head")
	if err != nil {
		t.Fatalf("ListCheckRunsForRef: %v", err)
	}
	got := map[string]string{}
	for _, check := range checks {
		got[check.Link] = check.State
	}
	want := map[string]string{
		"u/dup-success":            "success",   // the superseded cancelled duplicate is dropped
		"u/lint-old":               "success",   // kept: only cancelled runs can be dropped
		"u/lint-latest-cancelled":  "cancelled", // the latest run cancelled: still reported
		"u/other-workflow-failure": "failure",   // a failure is never hidden by a same-named success
		"u/other-workflow-success": "success",
		"u/build-old-pass":         "success",
		"u/build-queued-rerun":     "queued",    // a queued rerun is kept (the gate sees it pending)
		"u/race-cancelled":         "cancelled", // a run with no start time supersedes nothing
		"u/race-queued":            "queued",
		"u/same-cancelled":         "cancelled", // equal start: not strictly later, nothing dropped
		"u/same-success":           "success",
		"u/appless-cancelled":      "cancelled", // app-less runs are never deduplicated
		"u/appless-success":        "success",
		"u/other-app-cancelled":    "cancelled", // same name, different app: independent
	}
	if len(checks) != len(want) {
		t.Fatalf("checks = %+v, want exactly %d", checks, len(want))
	}
	for link, w := range want {
		if got[link] != w {
			t.Fatalf("check %s = %q, want %q (all: %+v)", link, got[link], w, checks)
		}
	}
}

func TestListCheckRunsForRefRejectsMalformedNDJSON(t *testing.T) {
	conditionalOff(t)
	runner := &fakeRunner{results: []subprocess.Result{{Stdout: `
{"name":"build","status":"completed","conclusion":"success"}
not-json
{"name":"lint","status":"completed","conclusion":"success"}
`}}}
	client := GhClient{Runner: runner}

	_, err := client.ListCheckRunsForRef(
		context.Background(),
		Repository{Owner: "gitmoot", Name: "gitmoot"},
		"head123",
	)
	if err == nil || !strings.Contains(err.Error(), "decode gh check-run line 3") {
		t.Fatalf("error = %v, want malformed NDJSON line", err)
	}
}

func TestListPullRequestChecksAcceptsPendingExitWithJSON(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stdout: `[{"name": "test", "state": "PENDING", "bucket": "pending"}]`,
		}},
		errs: []error{errors.New("exit status 8")},
	}
	client := GhClient{Runner: runner}

	checks, err := client.ListPullRequestChecks(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 2)

	if err != nil {
		t.Fatalf("ListPullRequestChecks returned error: %v", err)
	}
	if len(checks) != 1 || checks[0].Bucket != "pending" {
		t.Fatalf("checks = %+v", checks)
	}
}

func TestListPullRequestChecksTreatsNoChecksAsEmpty(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{{
			Stderr: "no checks reported on the 'task' branch",
		}},
		errs: []error{errors.New("exit status 1")},
	}
	client := GhClient{Runner: runner}

	checks, err := client.ListPullRequestChecks(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 2)

	if err != nil {
		t.Fatalf("ListPullRequestChecks returned error: %v", err)
	}
	if len(checks) != 0 {
		t.Fatalf("checks = %+v, want empty", checks)
	}
}

func TestListPullRequestChecksFallsBackToStatusCheckRollup(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stderr: "unknown flag: --json"},
			{Stdout: `{"statusCheckRollup":[
				{"name":"test","status":"COMPLETED","conclusion":"SUCCESS","detailsUrl":"https://example.com/check","workflowName":"ci"},
				{"name":"lint","status":"IN_PROGRESS","workflowName":"ci"},
				{"context":"legacy","state":"FAILURE","targetUrl":"https://example.com/status"},
				{"context":"required","state":"EXPECTED"}
			]}`},
		},
		errs: []error{errors.New("exit status 1"), nil},
	}
	client := GhClient{Runner: runner}

	checks, err := client.ListPullRequestChecks(context.Background(), Repository{Owner: "gitmoot", Name: "gitmoot"}, 2)

	if err != nil {
		t.Fatalf("ListPullRequestChecks returned error: %v", err)
	}
	if len(checks) != 4 {
		t.Fatalf("checks = %+v, want 4", checks)
	}
	if checks[0].Bucket != "pass" || checks[1].Bucket != "pending" || checks[2].Bucket != "fail" || checks[3].Bucket != "pending" {
		t.Fatalf("checks = %+v", checks)
	}
	if checks[2].Name != "legacy" || checks[2].Link != "https://example.com/status" {
		t.Fatalf("legacy status check = %+v", checks[2])
	}
	runner.wantArgs(t, 0,
		"pr", "checks", "2",
		"--repo", "gitmoot/gitmoot",
		"--json", "name,state,bucket,link,workflow,completedAt",
	)
	runner.wantArgs(t, 1,
		"pr", "view", "2",
		"--repo", "gitmoot/gitmoot",
		"--json", "statusCheckRollup",
	)
}

func TestBaseMergeQueueRuleReportsRuleset(t *testing.T) {
	runner := &fakeRunner{results: []subprocess.Result{{
		Stdout: `[{"type":"merge_queue","ruleset_id":22536038},{"type":"required_status_checks","ruleset_id":22536038}]`,
	}}}
	client := GhClient{Runner: runner}

	rule, required, known, err := client.BaseMergeQueueRule(
		context.Background(),
		Repository{Owner: "gitmoot", Name: "gitmoot"},
		"main",
	)
	if err != nil {
		t.Fatalf("BaseMergeQueueRule: %v", err)
	}
	if !known || !required || rule.RulesetID != 22536038 {
		t.Fatalf("merge queue rule = %+v, required=%v, known=%v", rule, required, known)
	}
	runner.wantArgs(t, 0, "api", "repos/gitmoot/gitmoot/rules/branches/main")
}

func TestMergePullRequestUsesSafeHeadMatch(t *testing.T) {
	runner := &fakeRunner{results: []subprocess.Result{
		{Stdout: "merged"},
		{Stdout: `{"number": 2, "title": "Task", "state": "closed", "merged": true, "html_url": "https://github.com/gitmoot/gitmoot/pull/2", "merge_commit_sha": "merge123", "head": {"ref": "task", "sha": "abc123"}, "base": {"ref": "main"}}`},
	}}
	client := GhClient{Runner: runner}

	result, err := client.MergePullRequest(context.Background(), MergePullRequestInput{
		Repo:            Repository{Owner: "gitmoot", Name: "gitmoot"},
		Number:          2,
		Method:          "squash",
		Subject:         "feat: task",
		MatchHeadCommit: "abc123",
		DeleteBranch:    true,
	})

	if err != nil {
		t.Fatalf("MergePullRequest returned error: %v", err)
	}
	if !result.Merged || result.SHA != "merge123" {
		t.Fatalf("merge result = %+v", result)
	}
	runner.wantArgs(t, 0,
		"pr", "merge", "2",
		"--repo", "gitmoot/gitmoot",
		"--squash",
		"--subject", "feat: task",
		"--match-head-commit", "abc123",
		"--delete-branch",
	)
	runner.wantArgs(t, 1, "api", "-i", "repos/gitmoot/gitmoot/pulls/2")
}

func TestMergePullRequestRequiresConfirmedMergedState(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stdout: "merged"},
			{Stderr: "HTTP 502"},
		},
		errs: []error{nil, errors.New("exit status 1")},
	}
	client := GhClient{Runner: runner}

	result, err := client.MergePullRequest(context.Background(), MergePullRequestInput{
		Repo:            Repository{Owner: "gitmoot", Name: "gitmoot"},
		Number:          2,
		MatchHeadCommit: "abc123",
	})

	if err == nil || !strings.Contains(err.Error(), "fetch merged pull request") {
		t.Fatalf("error = %v, want fetch confirmation error; result=%+v", err, result)
	}
}

func TestMergePullRequestReportsQueuedMergeAsPending(t *testing.T) {
	runner := &fakeRunner{results: []subprocess.Result{
		{Stdout: "queued"},
		{Stdout: `{"number": 2, "title": "Task", "state": "open", "html_url": "https://github.com/gitmoot/gitmoot/pull/2", "merge_commit_sha": "synthetic", "head": {"ref": "task", "sha": "abc123"}, "base": {"ref": "main"}}`},
	}}
	client := GhClient{Runner: runner}

	result, err := client.MergePullRequest(context.Background(), MergePullRequestInput{
		Repo:            Repository{Owner: "gitmoot", Name: "gitmoot"},
		Number:          2,
		MatchHeadCommit: "abc123",
	})

	if err != nil {
		t.Fatalf("MergePullRequest returned error: %v", err)
	}
	if result.Merged || !strings.Contains(result.Message, "pending") {
		t.Fatalf("merge result = %+v", result)
	}
}

func TestRateLimitBackoffRetries(t *testing.T) {
	conditionalOff(t)
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stderr: "HTTP 429: secondary rate limit"},
			{Stdout: `{"id": 42, "state": "pending", "context": "gitmoot/task"}`},
		},
		errs: []error{errors.New("exit 1"), nil},
	}
	var sleeps []time.Duration
	client := GhClient{
		Runner: runner,
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
		MaxRetries: 1,
	}

	status, err := client.CreateCommitStatus(context.Background(), CommitStatusInput{
		Repo:    Repository{Owner: "gitmoot", Name: "gitmoot"},
		SHA:     "abc123",
		State:   "pending",
		Context: "gitmoot/task",
	})

	if err != nil {
		t.Fatalf("CreateCommitStatus returned error: %v", err)
	}
	if status.ID != 42 {
		t.Fatalf("status = %+v", status)
	}
	if !reflect.DeepEqual(sleeps, []time.Duration{time.Second}) {
		t.Fatalf("sleeps = %v, want [1s]", sleeps)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("runner calls = %d, want 2", len(runner.calls))
	}
}

func TestCreatePullRequestFetchesCreatedPR(t *testing.T) {
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stdout: "https://github.com/gitmoot/gitmoot/pull/7\n"},
			{Stdout: `{"number": 7, "title": "Task 7", "state": "open", "draft": true, "html_url": "https://github.com/gitmoot/gitmoot/pull/7", "head": {"ref": "task-7", "sha": "abc123"}, "base": {"ref": "main"}}`},
		},
	}
	client := GhClient{Runner: runner}

	pr, err := client.CreatePullRequest(context.Background(), CreatePullRequestInput{
		Repo:  Repository{Owner: "gitmoot", Name: "gitmoot"},
		Title: "Task 7",
		Body:  "body",
		Head:  "task-7",
		Base:  "main",
		Draft: true,
	})

	if err != nil {
		t.Fatalf("CreatePullRequest returned error: %v", err)
	}
	if pr.Number != 7 || pr.HeadSHA != "abc123" || !pr.Draft {
		t.Fatalf("pr = %+v", pr)
	}
	runner.wantArgs(t, 0,
		"pr", "create",
		"--repo", "gitmoot/gitmoot",
		"--title", "Task 7",
		"--body", "body",
		"--head", "task-7",
		"--base", "main",
		"--draft",
	)
	runner.wantArgs(t, 1, "api", "-i", "repos/gitmoot/gitmoot/pulls/7")
}

func TestGetOpenPullRequestByHead(t *testing.T) {
	repo := Repository{Owner: "gitmoot", Name: "gitmoot"}

	t.Run("found", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{
			{Stdout: `[{"number":7,"url":"https://github.com/gitmoot/gitmoot/pull/7","headRefOid":"abc123","baseRefName":"main","state":"OPEN","isDraft":true}]`},
		}}
		client := GhClient{Runner: runner}
		pr, ok, err := client.GetOpenPullRequestByHead(context.Background(), repo, "task-7", "main")
		if err != nil || !ok {
			t.Fatalf("GetOpenPullRequestByHead = (%+v, %v, %v), want found", pr, ok, err)
		}
		if pr.Number != 7 || pr.HeadSHA != "abc123" || pr.BaseRef != "main" || pr.HeadRef != "task-7" || pr.State != "open" || !pr.Draft {
			t.Fatalf("pr = %+v", pr)
		}
		runner.wantArgs(t, 0,
			"pr", "list",
			"--repo", "gitmoot/gitmoot",
			"--head", "task-7",
			"--base", "main",
			"--state", "open",
			"--json", "number,url,headRefOid,baseRefName,state,isDraft",
		)
	})

	t.Run("none", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{{Stdout: `[]`}}}
		client := GhClient{Runner: runner}
		_, ok, err := client.GetOpenPullRequestByHead(context.Background(), repo, "task-7", "main")
		if err != nil || ok {
			t.Fatalf("GetOpenPullRequestByHead = (ok=%v, err=%v), want (false, nil)", ok, err)
		}
	})
}

func TestEnsurePullRequest(t *testing.T) {
	repo := Repository{Owner: "gitmoot", Name: "gitmoot"}
	input := CreatePullRequestInput{Repo: repo, Title: "Task 7", Body: "body", Head: "task-7", Base: "main"}

	t.Run("adopts existing open head PR without creating", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{
			{Stdout: `[{"number":9,"url":"https://github.com/gitmoot/gitmoot/pull/9","headRefOid":"def456","baseRefName":"main","state":"OPEN"}]`},
		}}
		client := GhClient{Runner: runner}
		pr, err := client.EnsurePullRequest(context.Background(), input)
		if err != nil {
			t.Fatalf("EnsurePullRequest returned error: %v", err)
		}
		if pr.Number != 9 || pr.HeadSHA != "def456" {
			t.Fatalf("pr = %+v", pr)
		}
		// Only the query ran; no create.
		if len(runner.calls) != 1 {
			t.Fatalf("calls = %v, want exactly the query call", runner.calls)
		}
		runner.wantArgs(t, 0, "pr", "list", "--repo", "gitmoot/gitmoot", "--head", "task-7", "--base", "main", "--state", "open", "--json", "number,url,headRefOid,baseRefName,state,isDraft")
	})

	t.Run("creates when absent", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{
			{Stdout: `[]`}, // query: none
			{Stdout: "https://github.com/gitmoot/gitmoot/pull/11\n"}, // create
			{Stdout: `{"number":11,"title":"Task 7","state":"open","html_url":"https://github.com/gitmoot/gitmoot/pull/11","head":{"ref":"task-7","sha":"sha11"},"base":{"ref":"main"}}`}, // getPullRequest
		}}
		client := GhClient{Runner: runner}
		pr, err := client.EnsurePullRequest(context.Background(), input)
		if err != nil {
			t.Fatalf("EnsurePullRequest returned error: %v", err)
		}
		if pr.Number != 11 || pr.HeadSHA != "sha11" {
			t.Fatalf("pr = %+v", pr)
		}
		runner.wantArgs(t, 0, "pr", "list", "--repo", "gitmoot/gitmoot", "--head", "task-7", "--base", "main", "--state", "open", "--json", "number,url,headRefOid,baseRefName,state,isDraft")
		runner.wantArgs(t, 1, "pr", "create", "--repo", "gitmoot/gitmoot", "--title", "Task 7", "--body", "body", "--head", "task-7", "--base", "main")
	})

	t.Run("re-queries and adopts on 422 already exists race", func(t *testing.T) {
		runner := &fakeRunner{
			results: []subprocess.Result{
				{Stdout: `[]`}, // query: none (TOCTOU window)
				{Stderr: "pull request create failed: GraphQL: A pull request already exists for gitmoot:task-7. (createPullRequest)"},                  // create: 422
				{Stdout: `[{"number":13,"url":"https://github.com/gitmoot/gitmoot/pull/13","headRefOid":"sha13","baseRefName":"main","state":"OPEN"}]`}, // re-query: winner
			},
			errs: []error{
				nil,
				errors.New("exit status 1"),
				nil,
			},
		}
		client := GhClient{Runner: runner}
		pr, err := client.EnsurePullRequest(context.Background(), input)
		if err != nil {
			t.Fatalf("EnsurePullRequest returned error: %v", err)
		}
		if pr.Number != 13 || pr.HeadSHA != "sha13" {
			t.Fatalf("pr = %+v", pr)
		}
		// query, create (422), re-query.
		if len(runner.calls) != 3 {
			t.Fatalf("calls = %v, want query+create+requery", runner.calls)
		}
	})

	t.Run("propagates a non-422 create error", func(t *testing.T) {
		runner := &fakeRunner{
			results: []subprocess.Result{
				{Stdout: `[]`},
				{Stderr: "HTTP 403: forbidden"},
			},
			errs: []error{nil, errors.New("exit status 1")},
		}
		client := GhClient{Runner: runner}
		if _, err := client.EnsurePullRequest(context.Background(), input); err == nil {
			t.Fatal("expected a non-422 create error to propagate")
		}
		if len(runner.calls) != 2 {
			t.Fatalf("calls = %v, want query+create only (no re-query on a hard error)", runner.calls)
		}
	})

	t.Run("returns the 422 error when the re-query still finds nothing", func(t *testing.T) {
		createErr := errors.New("pull request create failed: GraphQL: A pull request already exists for gitmoot:task-7. (createPullRequest)")
		runner := &fakeRunner{
			results: []subprocess.Result{
				{Stdout: `[]`}, // query: none
				{Stderr: "pull request create failed: A pull request already exists"}, // create: 422
				{Stdout: `[]`}, // re-query: still none (e.g. the existing PR targets a different base)
			},
			errs: []error{
				nil,
				createErr,
				nil,
			},
		}
		client := GhClient{Runner: runner}
		_, err := client.EnsurePullRequest(context.Background(), input)
		if err == nil {
			t.Fatal("expected the original 422 error when the re-query finds no adoptable PR")
		}
		if !errors.Is(err, createErr) {
			t.Fatalf("err = %v, want the original create (422) error", err)
		}
		// query, create (422), re-query — then surface the original error.
		if len(runner.calls) != 3 {
			t.Fatalf("calls = %v, want query+create+requery", runner.calls)
		}
	})
}

func TestWorkflowsExistAtRef(t *testing.T) {
	repo := Repository{Owner: "o", Name: "r"}

	t.Run("present", func(t *testing.T) {
		runner := &fakeRunner{results: []subprocess.Result{{Stdout: `[{"name":"ci.yml"}]`}}}
		client := GhClient{Runner: runner}
		exists, err := client.WorkflowsExistAtRef(context.Background(), repo, "d342f97")
		if err != nil {
			t.Fatalf("WorkflowsExistAtRef returned error: %v", err)
		}
		if !exists {
			t.Fatalf("exists = false, want true")
		}
		args := strings.Join(runner.calls[0], " ")
		if !strings.Contains(args, "repos/o/r/contents/.github/workflows") || !strings.Contains(args, "ref=d342f97") {
			t.Fatalf("call args = %q, want contents/.github/workflows at ref", args)
		}
	})

	t.Run("absent 404 is false not error", func(t *testing.T) {
		runner := &fakeRunner{
			results: []subprocess.Result{{Stderr: "HTTP 404: Not Found (https://api.github.com/repos/o/r/contents/.github/workflows)"}},
			errs:    []error{errors.New("exit status 1")},
		}
		client := GhClient{Runner: runner}
		exists, err := client.WorkflowsExistAtRef(context.Background(), repo, "d342f97")
		if err != nil {
			t.Fatalf("WorkflowsExistAtRef 404 returned error: %v", err)
		}
		if exists {
			t.Fatalf("exists = true on 404, want false")
		}
	})

	t.Run("other error surfaces", func(t *testing.T) {
		runner := &fakeRunner{
			results: []subprocess.Result{{Stderr: "HTTP 500: Server Error"}},
			errs:    []error{errors.New("exit status 1")},
		}
		client := GhClient{Runner: runner, MaxRetries: 0}
		if _, err := client.WorkflowsExistAtRef(context.Background(), repo, "d342f97"); err == nil {
			t.Fatal("WorkflowsExistAtRef swallowed a non-404 error; caller must be able to fail safe")
		}
	})
}

// conditionalOff runs the test with ETag reads off, for tests of the batched
// and unconditional wire formats.
func conditionalOff(t *testing.T) {
	t.Helper()
	previous := conditionalEnabled()
	ConfigureConditional(false)
	t.Cleanup(func() { ConfigureConditional(previous) })
}

type fakeRunner struct {
	results []subprocess.Result
	errs    []error
	calls   [][]string
}

func (f *fakeRunner) Run(_ context.Context, _ string, command string, args ...string) (subprocess.Result, error) {
	call := append([]string{command}, args...)
	f.calls = append(f.calls, call)
	index := len(f.calls) - 1
	if command != "gh" {
		return subprocess.Result{}, errors.New("unexpected command: " + command)
	}
	result := subprocess.Result{Command: command, Args: args}
	if index < len(f.results) {
		result = f.results[index]
		result.Command = command
		result.Args = args
	}
	var err error
	if index < len(f.errs) {
		err = f.errs[index]
	}
	return result, err
}

func (f *fakeRunner) LookPath(file string) (string, error) {
	if file != "gh" {
		return "", errors.New("not found")
	}
	return "/usr/bin/gh", nil
}

func (f *fakeRunner) wantArgs(t *testing.T, index int, want ...string) {
	t.Helper()
	if index >= len(f.calls) {
		t.Fatalf("missing call %d; calls=%v", index, f.calls)
	}
	got := f.calls[index]
	if !reflect.DeepEqual(got, append([]string{"gh"}, want...)) {
		t.Fatalf("call %d = %s\nwant %s", index, strings.Join(got, " "), strings.Join(append([]string{"gh"}, want...), " "))
	}
}
