package github

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

func resetConditionalState() {
	conditionalRequests.Lock()
	conditionalRequests.enabled = true
	conditionalRequests.entries = map[string]conditionalCacheEntry{}
	conditionalRequests.bytes = 0
	conditionalRequests.listPages = map[string]int{}
	conditionalRequests.Unlock()
}

func TestConditionalRequestKeyIncludesLiteralArguments(t *testing.T) {
	t.Setenv("GH_HOST", "github.example.com")
	repo := Repository{Owner: "owner", Name: "repo"}
	base := conditionalRequestKey(repo, []string{"-X", "GET", "repos/owner/repo/issues", "-f", "state=open", "-f", "per_page=100"})
	for name, args := range map[string][]string{
		"state":    {"-X", "GET", "repos/owner/repo/issues", "-f", "state=closed", "-f", "per_page=100"},
		"since":    {"-X", "GET", "repos/owner/repo/issues", "-f", "state=open", "-f", "per_page=100", "-f", "since=2026-07-14T00:00:00Z"},
		"per_page": {"-X", "GET", "repos/owner/repo/issues", "-f", "state=open", "-f", "per_page=50"},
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

// listServer is a fake gh that serves one list endpoint the way GitHub does:
// pages by `-f page=N`, a content ETag per page, 304 for a matching
// If-None-Match, and every page for --paginate. billed counts the responses
// GitHub charges to the REST quota, i.e. everything except a 304.
type listServer struct {
	numbers []int
	calls   [][]string
	billed  int
	// ctx is the context poll reads with; nil means context.Background().
	ctx context.Context
	// failPaginate makes every --paginate read fail.
	failPaginate bool
	// beforePaginate, when set, runs just before a --paginate read is served.
	beforePaginate func()
}

func (s *listServer) setRange(from, count int) {
	s.numbers = s.numbers[:0]
	for i := 0; i < count; i++ {
		s.numbers = append(s.numbers, from+i)
	}
}

func (s *listServer) page(page int) string {
	parts := []string{}
	for i := (page - 1) * 100; i < page*100 && i < len(s.numbers); i++ {
		parts = append(parts, fmt.Sprintf(`{"number":%d}`, s.numbers[i]))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func (s *listServer) Run(_ context.Context, _ string, _ string, args ...string) (subprocess.Result, error) {
	s.calls = append(s.calls, args)
	if slices.Contains(args, "--paginate") {
		if s.beforePaginate != nil {
			s.beforePaginate()
		}
		if s.failPaginate {
			return subprocess.Result{Stderr: "HTTP 502"}, errors.New("exit status 1")
		}
		var out strings.Builder
		for page := 1; ; page++ {
			s.billed++
			out.WriteString(s.page(page))
			if page*100 > len(s.numbers) {
				return subprocess.Result{Stdout: out.String()}, nil
			}
		}
	}
	page, validator := 1, ""
	for i := 0; i+1 < len(args); i++ {
		switch {
		case args[i] == "-H":
			validator = strings.TrimPrefix(args[i+1], "If-None-Match: ")
		case args[i] == "-f" && strings.HasPrefix(args[i+1], "page="):
			page, _ = strconv.Atoi(strings.TrimPrefix(args[i+1], "page="))
		}
	}
	body := s.page(page)
	etag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(body)))
	if validator == etag {
		return subprocess.Result{Stdout: "HTTP/2.0 304 Not Modified\r\n\r\n"}, errors.New("exit status 1")
	}
	s.billed++
	return subprocess.Result{Stdout: "HTTP/2 200 OK\nETag: " + etag + "\n\n" + body}, nil
}

func (s *listServer) LookPath(string) (string, error) { return "/usr/bin/gh", nil }

// poll lists the server's issues and reports what that one read cost.
func (s *listServer) poll(t *testing.T, client *GhClient, state string) (calls, billed int) {
	t.Helper()
	callsBefore, billedBefore := len(s.calls), s.billed
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	issues, err := client.ListIssues(ctx, Repository{Owner: "owner", Name: "repo"}, state)
	if err != nil {
		t.Fatalf("ListIssues: %v", err)
	}
	if len(issues) != len(s.numbers) {
		t.Fatalf("ListIssues returned %d issues, want %d", len(issues), len(s.numbers))
	}
	for i, issue := range issues {
		if int(issue.Number) != s.numbers[i] {
			t.Fatalf("issue %d = #%d, want #%d", i, issue.Number, s.numbers[i])
		}
	}
	return len(s.calls) - callsBefore, s.billed - billedBefore
}

func (s *listServer) pageCalls(from int) int {
	count := 0
	for _, call := range s.calls[from:] {
		for _, arg := range call {
			if strings.HasPrefix(arg, "page=") {
				count++
			}
		}
	}
	return count
}

func cachedConditionalEntries() int {
	conditionalRequests.RLock()
	defer conditionalRequests.RUnlock()
	return len(conditionalRequests.entries)
}

// A full first page used to evict its ETag and re-read every page with
// --paginate on every poll: an unchanged 481-item list cost six billed requests
// per tick. After the first batched read the list is read page by page with an
// ETag on every page, and an unchanged list costs nothing (#2952).
func TestOpenListUnchangedCostsNoQuotaAfterFirstRead2952(t *testing.T) {
	resetConditionalState()
	server := &listServer{}
	server.setRange(1, 481)
	client := &GhClient{Runner: server}
	if calls, billed := server.poll(t, client, "open"); calls != 2 || billed != 6 {
		t.Fatalf("first read: calls=%d billed=%d, want the batched read (2 calls, 6 billed)", calls, billed)
	}
	if calls, billed := server.poll(t, client, "open"); calls != 5 || billed != 4 {
		t.Fatalf("second read: calls=%d billed=%d, want page 1 as 304 and pages 2-5 fetched", calls, billed)
	}
	if calls, billed := server.poll(t, client, "open"); calls != 5 || billed != 0 {
		t.Fatalf("unchanged read: calls=%d billed=%d, want five 304s", calls, billed)
	}
	server.numbers[250] = 9999
	if calls, billed := server.poll(t, client, "open"); calls != 5 || billed != 1 {
		t.Fatalf("one changed page: calls=%d billed=%d, want only page 3 billed", calls, billed)
	}
}

// The walk follows a list one page past its last known length; a list that
// grew further is read batched once, and the next read walks the new length.
func TestOpenListGrowthBeyondOnePageFallsBackToBatch2952(t *testing.T) {
	resetConditionalState()
	server := &listServer{}
	server.setRange(1, 250)
	client := &GhClient{Runner: server}
	server.poll(t, client, "open")
	server.poll(t, client, "open")
	server.setRange(1, 390)
	if calls, billed := server.poll(t, client, "open"); calls != 4 || billed != 2 {
		t.Fatalf("grew by one page: calls=%d billed=%d, want pages 1-4 with pages 3-4 billed", calls, billed)
	}
	server.setRange(1, 750)
	before := len(server.calls)
	if calls, _ := server.poll(t, client, "open"); calls != 6 || !slices.Contains(server.calls[len(server.calls)-1], "--paginate") {
		t.Fatalf("grew by several pages: calls=%d (%v), want pages 1-5 then one --paginate", calls, server.calls[before:])
	}
	if calls, billed := server.poll(t, client, "open"); calls != 8 || billed != 3 {
		t.Fatalf("after the batch: calls=%d billed=%d, want an 8-page walk with pages 6-8 billed", calls, billed)
	}
}

// A list that shrinks drops the cached pages past its new end.
func TestOpenListShrinkEvictsCachedTail2952(t *testing.T) {
	resetConditionalState()
	server := &listServer{}
	server.setRange(1, 481)
	client := &GhClient{Runner: server}
	server.poll(t, client, "open")
	server.poll(t, client, "open")
	if got := cachedConditionalEntries(); got != 5 {
		t.Fatalf("cached pages = %d, want 5", got)
	}
	server.setRange(1, 230)
	server.poll(t, client, "open")
	if got := cachedConditionalEntries(); got != 3 {
		t.Fatalf("cached pages after shrinking to 3 pages = %d, want 3", got)
	}
	server.setRange(1, 40)
	server.poll(t, client, "open")
	if got := cachedConditionalEntries(); got != 1 {
		t.Fatalf("cached pages after shrinking to 1 page = %d, want 1", got)
	}
}

// Lists past maxConditionalListPages, and every list while the limiter spacing
// would make a page walk slow, keep the batched read: the same cost as before
// #2952 and never one page walk per poll.
func TestOpenListPageWalkStaysWithinBudgetAndPacing2952(t *testing.T) {
	t.Run("oversized", func(t *testing.T) {
		resetConditionalState()
		server := &listServer{}
		server.setRange(1, maxConditionalListPages*100+1)
		client := &GhClient{Runner: server}
		for poll := 0; poll < 3; poll++ {
			before := len(server.calls)
			if calls, _ := server.poll(t, client, "open"); calls != 2 || server.pageCalls(before) != 0 {
				t.Fatalf("poll %d: calls=%d page calls=%d, want page 1 and one --paginate", poll, calls, server.pageCalls(before))
			}
		}
	})
	for _, tc := range []struct {
		interval time.Duration
		walk     bool
	}{
		{interval: time.Second, walk: true},
		{interval: 2 * time.Second, walk: false},
	} {
		t.Run(tc.interval.String(), func(t *testing.T) {
			resetConditionalState()
			clock := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
			limiter := NewRateLimiter(RateLimiterConfig{
				MinInterval: tc.interval,
				Now:         func() time.Time { return clock },
				Sleep: func(_ context.Context, d time.Duration) error {
					clock = clock.Add(d)
					return nil
				},
			})
			server := &listServer{}
			server.setRange(1, 481)
			client := &GhClient{Runner: server, Limiter: limiter}
			server.poll(t, client, "open")
			before := len(server.calls)
			server.poll(t, client, "open")
			if walked := server.pageCalls(before) > 0; walked != tc.walk {
				t.Fatalf("min_interval %s: walked=%v, want %v (%v)", tc.interval, walked, tc.walk, server.calls[before:])
			}
		})
	}
}

// A walk that no longer fits the caller's deadline (page one may have waited
// out a backoff) takes the batched read instead.
func TestOpenListPageWalkRespectsCallerDeadline2952(t *testing.T) {
	for _, tc := range []struct {
		remaining time.Duration
		walk      bool
	}{
		{remaining: time.Minute, walk: true},
		// 30s covers a 5-page walk (10s) and a batch of the list's current
		// length (14s), but not a batch of a list that grew to the page cap.
		{remaining: 30 * time.Second, walk: false},
		{remaining: 20 * time.Second, walk: false},
		{remaining: 3 * time.Second, walk: false},
	} {
		t.Run(tc.remaining.String(), func(t *testing.T) {
			resetConditionalState()
			server := &listServer{}
			server.setRange(1, 481)
			client := &GhClient{Runner: server}
			server.poll(t, client, "open")
			ctx, cancel := context.WithTimeout(context.Background(), tc.remaining)
			defer cancel()
			server.ctx = ctx
			before := len(server.calls)
			server.poll(t, client, "open")
			if walked := server.pageCalls(before) > 0; walked != tc.walk {
				t.Fatalf("%s left: walked=%v, want %v (%v)", tc.remaining, walked, tc.walk, server.calls[before:])
			}
		})
	}
}

// A batch that shows the list ending before the pages a walk just validated
// must drop those pages too.
func TestOpenListBatchShrinkEvictsWalkedPages2952(t *testing.T) {
	resetConditionalState()
	server := &listServer{}
	server.setRange(1, 250)
	client := &GhClient{Runner: server}
	server.poll(t, client, "open")
	server.poll(t, client, "open")
	server.setRange(1, 401)
	server.beforePaginate = func() { server.setRange(1, 40) }
	server.poll(t, client, "open")
	if got := cachedConditionalEntries(); got != 1 {
		t.Fatalf("cached pages after a batch that found 1 page = %d, want 1", got)
	}
}

// #2958: a batch that ends exactly on a page boundary keeps only the pages
// that hold rows; the empty-page probe its page count allows for is not a
// reason to keep a walked page past them.
func TestOpenListExactMultipleBatchShrinkEvictsObsoletePage2958(t *testing.T) {
	resetConditionalState()
	server := &listServer{}
	server.setRange(1, 250)
	client := &GhClient{Runner: server}
	server.poll(t, client, "open")
	server.poll(t, client, "open")
	server.setRange(1, 401)
	server.beforePaginate = func() { server.setRange(1, 200) }
	server.poll(t, client, "open")
	if got := cachedConditionalEntries(); got != 2 {
		t.Fatalf("cached pages after a batch that found exactly 2 full pages = %d, want 2", got)
	}
}

// A walk that cached a page past the list's known end and then failed its
// batched fallback must not leave that page behind once the list shrinks.
func TestOpenListFailedFallbackLeavesNoSpeculativePage2952(t *testing.T) {
	resetConditionalState()
	server := &listServer{}
	server.setRange(1, 250)
	client := &GhClient{Runner: server}
	server.poll(t, client, "open")
	server.poll(t, client, "open")
	server.setRange(1, 450)
	server.failPaginate = true
	if _, err := client.ListIssues(context.Background(), Repository{Owner: "owner", Name: "repo"}, "open"); err == nil {
		t.Fatal("ListIssues succeeded although the batched fallback failed")
	}
	if got := cachedConditionalEntries(); got != 4 {
		t.Fatalf("cached pages after the failed fallback = %d, want 4", got)
	}
	server.failPaginate = false
	server.setRange(1, 40)
	server.poll(t, client, "open")
	if got := cachedConditionalEntries(); got != 1 {
		t.Fatalf("cached pages after shrinking to 1 page = %d, want 1", got)
	}
}

// Closed and all-state lists keep the pre-#2952 read exactly: a full first page
// is evicted and the list is read with one --paginate call.
func TestClosedListKeepsBatchedRead2952(t *testing.T) {
	resetConditionalState()
	server := &listServer{}
	server.setRange(1, 481)
	client := &GhClient{Runner: server}
	for poll := 0; poll < 2; poll++ {
		before := len(server.calls)
		if calls, billed := server.poll(t, client, "closed"); calls != 2 || billed != 6 || server.pageCalls(before) != 0 {
			t.Fatalf("poll %d: calls=%d billed=%d page calls=%d, want the batched read", poll, calls, billed, server.pageCalls(before))
		}
		if got := cachedConditionalEntries(); got != 0 {
			t.Fatalf("poll %d: %d entries cached, want none", poll, got)
		}
	}
}

func TestConditional304CorruptCacheEvictsAndRetriesOnce(t *testing.T) {
	resetConditionalState()
	repo := Repository{Owner: "owner", Name: "repo"}
	args := []string{"-X", "GET", "repos/owner/repo/pulls", "-f", "state=open", "-f", "per_page=100"}
	key := conditionalRequestKey(repo, args)
	conditionalRequests.Lock()
	conditionalRequests.entries[key] = conditionalCacheEntry{etag: `"bad"`, body: []byte("not-json")}
	conditionalRequests.bytes += len("not-json")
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

func TestStoreConditionalEntryReplacesExistingKeyBytes(t *testing.T) {
	resetConditionalState()
	const key = "github.com|owner/repo|repos/owner/repo/commits/abc/check-runs"
	first := []byte(`{"total_count":1,"check_runs":[{"name":"ci"}]}`)
	second := []byte(`{"total_count":2,"check_runs":[{"name":"ci"},{"name":"lint"}]}`)
	for i := 0; i < 3; i++ {
		storeConditionalEntry(key, `"etag-1"`, first)
	}
	storeConditionalEntry(key, `"etag-2"`, second)

	conditionalRequests.RLock()
	entries := len(conditionalRequests.entries)
	bytesCount := conditionalRequests.bytes
	conditionalRequests.RUnlock()

	if entries != 1 {
		t.Fatalf("cached entries = %d, want 1", entries)
	}
	if bytesCount != len(second) {
		t.Fatalf("cached bytes = %d, want %d (re-storing an existing key must not double-count bytes)", bytesCount, len(second))
	}
}
