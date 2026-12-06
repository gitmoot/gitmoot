package github

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

func resetConditionalState() {
	conditionalRequests.Lock()
	conditionalRequests.enabled = true
	conditionalRequests.entries = map[string]conditionalCacheEntry{}
	conditionalRequests.Unlock()
}

func TestConditionalRequestKeyIncludesLiteralArguments(t *testing.T) {
	t.Setenv("GH_HOST", "github.example.com")
	repo := Repository{Owner: "owner", Name: "repo"}
	base := conditionalRequestKey(repo, []string{"api", "-X", "GET", "repos/owner/repo/issues", "-f", "state=open", "-f", "per_page=100"})
	for name, args := range map[string][]string{
		"state":    {"api", "-X", "GET", "repos/owner/repo/issues", "-f", "state=closed", "-f", "per_page=100"},
		"since":    {"api", "-X", "GET", "repos/owner/repo/issues", "-f", "state=open", "-f", "per_page=100", "-f", "since=2026-07-14T00:00:00Z"},
		"per_page": {"api", "-X", "GET", "repos/owner/repo/issues", "-f", "state=open", "-f", "per_page=50"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := conditionalRequestKey(repo, args); got == base {
				t.Fatalf("key did not distinguish %s: %q", name, got)
			}
		})
	}
	if !strings.HasPrefix(base, "github.example.com|owner/repo|") {
		t.Fatalf("key = %q, want host and repo prefix", base)
	}
}

func TestParseConditionalResponseHeaderBlocks(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		status int
		etag   string
		body   string
	}{
		{
			name:   "http1 crlf",
			input:  "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nETag: W/\"abc\"\r\n\r\n[{\"number\":1}]",
			status: 200,
			etag:   `W/"abc"`,
			body:   `[{"number":1}]`,
		},
		{
			name:   "http2 case insensitive",
			input:  "HTTP/2.0 304 Not Modified\neTaG: \"quoted\"\n\n",
			status: 304,
			etag:   `"quoted"`,
		},
		{
			name:   "multiple blocks",
			input:  "HTTP/1.1 100 Continue\r\nX-One: yes\r\n\r\nHTTP/2 200 OK\r\netag: \"final\"\r\n\r\n[]",
			status: 200,
			etag:   `"final"`,
			body:   `[]`,
		},
		{
			name:   "missing etag",
			input:  "HTTP/2 200 OK\nContent-Type: application/json\n\n[]",
			status: 200,
			body:   `[]`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseConditionalResponse([]byte(tc.input))
			if !got.headers || got.status != tc.status || got.etag != tc.etag || string(got.body) != tc.body {
				t.Fatalf("parsed = %+v body=%q", got, got.body)
			}
		})
	}
}

func TestConditionalRunStoresAndReplays304(t *testing.T) {
	resetConditionalState()
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stdout: "HTTP/2.0 200 OK\r\nETag: W/\"etag-1\"\r\n\r\n[{\"number\":7}]"},
			{Stdout: "HTTP/2.0 304 Not Modified\r\n\r\n"},
		},
		errs: []error{nil, errors.New("exit status 1")},
	}
	repo := Repository{Owner: "owner", Name: "repo"}
	first := GhClient{Runner: runner}
	if pulls, err := first.ListPullRequests(context.Background(), repo, "open"); err != nil || len(pulls) != 1 || pulls[0].Number != 7 {
		t.Fatalf("first pulls=%+v err=%v", pulls, err)
	}
	second := GhClient{Runner: runner}
	pulls, err := second.ListPullRequests(context.Background(), repo, "open")
	if err != nil || len(pulls) != 1 || pulls[0].Number != 7 {
		t.Fatalf("304 replay pulls=%+v err=%v", pulls, err)
	}
	runner.wantArgs(t, 1, "api", "-i", "-H", `If-None-Match: W/"etag-1"`, "-X", "GET", "repos/owner/repo/pulls", "-f", "state=open", "-f", "per_page=100")
	if got := second.ConditionalRequestStats(); got.Calls != 1 || got.Misses != 0 {
		t.Fatalf("304 stats = %+v, want one hit", got)
	}
}

// The daemon re-reads the same pulls/N every tick; the second read must send
// the stored validator and replay the cached PR on 304 (#2920).
func TestGetPullRequestIsConditional2920(t *testing.T) {
	resetConditionalState()
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stdout: "HTTP/2.0 200 OK\r\nETag: W/\"pr-1\"\r\n\r\n{\"number\":7,\"head\":{\"sha\":\"abc\"}}"},
			{Stdout: "HTTP/2.0 304 Not Modified\r\n\r\n"},
		},
		errs: []error{nil, errors.New("exit status 1")},
	}
	repo := Repository{Owner: "owner", Name: "repo"}
	client := GhClient{Runner: runner}
	if pr, err := client.GetPullRequest(context.Background(), repo, 7); err != nil || pr.Number != 7 || pr.HeadSHA != "abc" {
		t.Fatalf("first read = %+v, %v", pr, err)
	}
	pr, err := client.GetPullRequest(context.Background(), repo, 7)
	if err != nil || pr.Number != 7 || pr.HeadSHA != "abc" {
		t.Fatalf("304 replay = %+v, %v", pr, err)
	}
	runner.wantArgs(t, 1, "api", "-i", "-H", `If-None-Match: W/"pr-1"`, "repos/owner/repo/pulls/7")
}

func conditionalPage[T any](t *testing.T, status, etag string, values []T) subprocess.Result {
	t.Helper()
	if status == "304" {
		return subprocess.Result{Stdout: "HTTP/2.0 304 Not Modified\r\n\r\n"}
	}
	body, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	return subprocess.Result{Stdout: "HTTP/2 200 OK\nETag: " + etag + "\n\n" + string(body)}
}

func numberedIssues(from, count int) []Issue {
	issues := make([]Issue, count)
	for i := range issues {
		issues[i].Number = int64(from + i)
	}
	return issues
}

// A list longer than one page used to drop its ETag and re-read every page
// with --paginate on every poll, so an unchanged 481-item list cost six
// billed requests per tick. Each page is now its own conditional read, and an
// unchanged list costs only 304s (#2952).
func TestConditionalMultiPageListReplaysEveryPageOn304_2952(t *testing.T) {
	resetConditionalState()
	runner := &fakeRunner{
		results: []subprocess.Result{
			conditionalPage(t, "200", `"p1"`, numberedIssues(1, 100)),
			conditionalPage(t, "200", `"p2"`, numberedIssues(101, 100)),
			conditionalPage(t, "200", `"p3"`, numberedIssues(201, 5)),
			conditionalPage[Issue](t, "304", "", nil),
			conditionalPage[Issue](t, "304", "", nil),
			conditionalPage[Issue](t, "304", "", nil),
		},
		errs: []error{nil, nil, nil, errors.New("exit status 1"), errors.New("exit status 1"), errors.New("exit status 1")},
	}
	repo := Repository{Owner: "owner", Name: "repo"}
	for round := 0; round < 2; round++ {
		client := GhClient{Runner: runner}
		issues, err := client.ListIssues(context.Background(), repo, "open")
		if err != nil || len(issues) != 205 || issues[0].Number != 1 || issues[204].Number != 205 {
			t.Fatalf("round %d: issues=%d err=%v", round, len(issues), err)
		}
		if round == 1 {
			if got := client.ConditionalRequestStats(); got.Calls != 3 || got.Misses != 0 {
				t.Fatalf("unchanged list stats = %+v, want 3 calls and no misses", got)
			}
		}
	}
	if len(runner.calls) != 6 {
		t.Fatalf("calls = %d, want 6: %v", len(runner.calls), runner.calls)
	}
	runner.wantArgs(t, 0, "api", "-i", "-X", "GET", "repos/owner/repo/issues", "-f", "state=open", "-f", "per_page=100")
	runner.wantArgs(t, 2, "api", "-i", "-X", "GET", "repos/owner/repo/issues", "-f", "state=open", "-f", "per_page=100", "-f", "page=3")
	runner.wantArgs(t, 3, "api", "-i", "-H", `If-None-Match: "p1"`, "-X", "GET", "repos/owner/repo/issues", "-f", "state=open", "-f", "per_page=100")
	runner.wantArgs(t, 4, "api", "-i", "-H", `If-None-Match: "p2"`, "-X", "GET", "repos/owner/repo/issues", "-f", "state=open", "-f", "per_page=100", "-f", "page=2")
	runner.wantArgs(t, 5, "api", "-i", "-H", `If-None-Match: "p3"`, "-X", "GET", "repos/owner/repo/issues", "-f", "state=open", "-f", "per_page=100", "-f", "page=3")
}

// One changed page is re-read alone; the unchanged pages still replay their
// cached bodies, and a page that grew past a full page is followed by the next.
func TestConditionalMultiPageListMixesChangedAndCachedPages2952(t *testing.T) {
	resetConditionalState()
	pulls := func(from, count int) []PullRequest {
		values := make([]PullRequest, count)
		for i := range values {
			values[i].Number = int64(from + i)
		}
		return values
	}
	runner := &fakeRunner{
		results: []subprocess.Result{
			conditionalPage(t, "200", `"a1"`, pulls(1, 100)),
			conditionalPage(t, "200", `"a2"`, pulls(101, 40)),
			conditionalPage[PullRequest](t, "304", "", nil),
			conditionalPage(t, "200", `"b2"`, pulls(501, 100)),
			conditionalPage(t, "200", `"b3"`, []PullRequest{}),
		},
		errs: []error{nil, nil, errors.New("exit status 1")},
	}
	repo := Repository{Owner: "owner", Name: "repo"}
	client := GhClient{Runner: runner}
	if _, err := client.ListPullRequests(context.Background(), repo, "open"); err != nil {
		t.Fatal(err)
	}
	got, err := client.ListPullRequests(context.Background(), repo, "open")
	if err != nil || len(got) != 200 || got[99].Number != 100 || got[100].Number != 501 || got[199].Number != 600 {
		t.Fatalf("pulls=%d err=%v", len(got), err)
	}
	runner.wantArgs(t, 3, "api", "-i", "-H", `If-None-Match: "a2"`, "-X", "GET", "repos/owner/repo/pulls", "-f", "state=open", "-f", "per_page=100", "-f", "page=2")
	runner.wantArgs(t, 4, "api", "-i", "-X", "GET", "repos/owner/repo/pulls", "-f", "state=open", "-f", "per_page=100", "-f", "page=3")
}

// Each page is its own limiter admission, so an open list longer than the page
// budget falls back to one batched --paginate read and keeps no cached pages.
// Closed and all-state lists get a one-page budget: a full first page goes
// straight to --paginate, as before #2952.
func TestConditionalListOverPageBudgetFallsBackToPaginate2952(t *testing.T) {
	for _, tc := range []struct {
		state string
		pages int
	}{
		{state: "open", pages: maxConditionalOpenListPages},
		{state: "closed", pages: 1},
	} {
		t.Run(tc.state, func(t *testing.T) {
			resetConditionalState()
			var results []subprocess.Result
			for page := 0; page < tc.pages; page++ {
				results = append(results, conditionalPage(t, "200", `"full"`, numberedIssues(page*100+1, 100)))
			}
			body, err := json.Marshal(numberedIssues(1, 3))
			if err != nil {
				t.Fatal(err)
			}
			results = append(results, subprocess.Result{Stdout: string(body)})
			runner := &fakeRunner{results: results}
			client := GhClient{Runner: runner}
			repo := Repository{Owner: "owner", Name: "repo"}
			issues, err := client.ListIssues(context.Background(), repo, tc.state)
			if err != nil || len(issues) != 3 {
				t.Fatalf("issues=%d err=%v", len(issues), err)
			}
			if len(runner.calls) != tc.pages+1 {
				t.Fatalf("calls = %d, want %d page reads and one --paginate", len(runner.calls), tc.pages)
			}
			runner.wantArgs(t, tc.pages, "api", "--paginate", "-X", "GET", "repos/owner/repo/issues", "-f", "state="+tc.state)
			conditionalRequests.RLock()
			cached := len(conditionalRequests.entries)
			conditionalRequests.RUnlock()
			if cached != 0 {
				t.Fatalf("%d pages stayed cached after the batched fallback", cached)
			}
		})
	}
}

func TestConditional304CorruptCacheEvictsAndRetriesOnce(t *testing.T) {
	resetConditionalState()
	repo := Repository{Owner: "owner", Name: "repo"}
	args := []string{"api", "-X", "GET", "repos/owner/repo/pulls", "-f", "state=open", "-f", "per_page=100"}
	key := conditionalRequestKey(repo, args)
	conditionalRequests.Lock()
	conditionalRequests.entries[key] = conditionalCacheEntry{etag: `"bad"`, body: []byte("not-json")}
	conditionalRequests.Unlock()
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stdout: "HTTP/2.0 304 Not Modified\r\n\r\n"},
			{Stdout: "HTTP/2.0 200 OK\r\nETag: \"good\"\r\n\r\n[]"},
		},
		errs: []error{errors.New("exit status 1"), nil},
	}
	client := GhClient{Runner: runner}
	if pulls, err := client.ListPullRequests(context.Background(), repo, "open"); err != nil || len(pulls) != 0 {
		t.Fatalf("pulls=%+v err=%v", pulls, err)
	}
	runner.wantArgs(t, 0, "api", "-i", "-H", `If-None-Match: "bad"`, "-X", "GET", "repos/owner/repo/pulls", "-f", "state=open", "-f", "per_page=100")
	runner.wantArgs(t, 1, "api", "-i", "-X", "GET", "repos/owner/repo/pulls", "-f", "state=open", "-f", "per_page=100")
	if got := client.ConditionalRequestStats(); got.Calls != 2 || got.Misses != 2 {
		t.Fatalf("corrupt retry stats = %+v", got)
	}
}

func TestConditionalSkipsBodiesOverOneMiBAndMissingETag(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
		body   string
	}{
		{name: "too large", header: "ETag: \"large\"\n", body: `["` + strings.Repeat("x", maxConditionalBodyBytes) + `"]`},
		{name: "missing etag", body: `[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetConditionalState()
			runner := &fakeRunner{results: []subprocess.Result{{Stdout: "HTTP/2 200 OK\n" + tc.header + "\n" + tc.body}}}
			client := GhClient{Runner: runner}
			repo := Repository{Owner: "owner", Name: "repo"}
			_, key, err := client.conditionalRun(context.Background(), repo, "-X", "GET", "repos/owner/repo/items")
			if err != nil {
				t.Fatalf("conditionalRun: %v", err)
			}
			if _, ok := loadConditionalEntry(key); ok {
				t.Fatal("response was cached")
			}
		})
	}
}

func TestConditional304NotesLimiterSuccess(t *testing.T) {
	resetConditionalState()
	now := time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC)
	limiter := NewRateLimiter(RateLimiterConfig{
		BackoffEnabled: true,
		BaseBackoff:    time.Minute,
		MaxBackoff:     4 * time.Minute,
		Now:            func() time.Time { return now },
	})
	runner := &fakeRunner{
		results: []subprocess.Result{
			{Stdout: "HTTP/2 200 OK\nETag: \"v1\"\n\n[]"},
			{Stdout: "HTTP/2.0 304 Not Modified\n\n"},
		},
		errs: []error{nil, errors.New("exit status 1")},
	}
	repo := Repository{Owner: "owner", Name: "repo"}
	client := GhClient{Runner: runner, Limiter: limiter}
	if _, err := client.ListPullRequests(context.Background(), repo, "open"); err != nil {
		t.Fatal(err)
	}
	limiter.NoteSecondaryLimit(0)
	now = now.Add(2 * time.Minute)
	if _, err := client.ListPullRequests(context.Background(), repo, "open"); err != nil {
		t.Fatalf("304 returned error: %v", err)
	}
	limiter.NoteSecondaryLimit(0)
	state := limiter.Snapshot()
	if state.BackoffRemaining != time.Minute {
		t.Fatalf("backoff after 304 success = %s, want reset base 1m", state.BackoffRemaining)
	}
	if state.CallsInLastHour != 2 {
		t.Fatalf("CallsInLastHour = %d, want 2", state.CallsInLastHour)
	}
}
