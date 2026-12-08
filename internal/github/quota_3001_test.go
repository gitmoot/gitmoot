package github

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

func ok200(etag, body string) subprocess.Result {
	return subprocess.Result{Stdout: "HTTP/2.0 200 OK\r\nETag: " + etag + "\r\n\r\n" + body}
}

var notModified = subprocess.Result{Stdout: "HTTP/2.0 304 Not Modified\r\n\r\n"}

// A status the commit already carries is not posted again: the daemon
// re-asserts the same review-level status every poll (#3001).
func TestCreateCommitStatusSkipsAnIdenticalStatus(t *testing.T) {
	resetConditionalState()
	input := CommitStatusInput{Repo: Repository{Owner: "o", Name: "r"}, SHA: "abc", State: "pending", Context: "gitmoot/review-level", Description: "waiting", TargetURL: "https://t"}
	combined := `{"state":"pending","statuses":[{"id":1,"context":"other","state":"success"},{"id":2,"context":"gitmoot/review-level","state":"pending","description":"waiting","target_url":"https://t"}]}`
	runner := &fakeRunner{results: []subprocess.Result{ok200(`W/"s1"`, combined)}}
	status, err := (&GhClient{Runner: runner}).CreateCommitStatus(context.Background(), input)
	if err != nil || status.ID != 2 {
		t.Fatalf("CreateCommitStatus = %+v, %v; want the existing status 2", status, err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("calls = %v, want only the status read", runner.calls)
	}
	runner.wantArgs(t, 0, "api", "-i", "repos/o/r/commits/abc/status?per_page=100")
}

// Any difference in state, description or target URL, or a missing context,
// still posts.
func TestCreateCommitStatusPostsAChangedStatus(t *testing.T) {
	base := CommitStatusInput{Repo: Repository{Owner: "o", Name: "r"}, SHA: "abc", State: "pending", Context: "gitmoot/review-level", Description: "waiting", TargetURL: "https://t"}
	for name, existing := range map[string]string{
		"state":       `{"id":2,"context":"gitmoot/review-level","state":"success","description":"waiting","target_url":"https://t"}`,
		"description": `{"id":2,"context":"gitmoot/review-level","state":"pending","description":"other","target_url":"https://t"}`,
		"target url":  `{"id":2,"context":"gitmoot/review-level","state":"pending","description":"waiting","target_url":"https://u"}`,
		"absent":      `{"id":2,"context":"gitmoot/other","state":"pending","description":"waiting","target_url":"https://t"}`,
	} {
		t.Run(name, func(t *testing.T) {
			resetConditionalState()
			runner := &fakeRunner{results: []subprocess.Result{
				ok200(`W/"s1"`, `{"state":"pending","statuses":[`+existing+`]}`),
				{Stdout: `{"id":9,"state":"pending","context":"gitmoot/review-level"}`},
			}}
			status, err := (&GhClient{Runner: runner}).CreateCommitStatus(context.Background(), base)
			if err != nil || status.ID != 9 {
				t.Fatalf("CreateCommitStatus = %+v, %v; want the posted status 9", status, err)
			}
			if len(runner.calls) != 2 || runner.calls[1][2] != "repos/o/r/statuses/abc" {
				t.Fatalf("calls = %v, want the read then the post", runner.calls)
			}
		})
	}
}

// A short thread is one ETag request; an unchanged thread is then a 304 that
// replays the cached body.
func TestListIssueCommentsReadsAShortThreadConditionally(t *testing.T) {
	resetConditionalState()
	page := `[{"id":1,"body":"a","user":{"login":"x"}},{"id":2,"body":"b","user":{"login":"y"}}]`
	runner := &fakeRunner{results: []subprocess.Result{ok200(`W/"c1"`, page), notModified}}
	client := &GhClient{Runner: runner}
	for i := 0; i < 2; i++ {
		comments, err := client.ListIssueComments(context.Background(), Repository{Owner: "o", Name: "r"}, 5)
		if err != nil || len(comments) != 2 || comments[1].Body != "b" {
			t.Fatalf("read %d = %+v, %v", i, comments, err)
		}
	}
	runner.wantArgs(t, 0, "api", "-i", "repos/o/r/issues/5/comments?per_page=100")
	runner.wantArgs(t, 1, "api", "-i", "-H", `If-None-Match: W/"c1"`, "repos/o/r/issues/5/comments?per_page=100")
}

// A thread that fills a page is read batched, and later reads skip the probe,
// so a long thread costs no more than before.
func TestListIssueCommentsReadsALongThreadBatched(t *testing.T) {
	resetConditionalState()
	var full []string
	for i := 1; i <= CommentPageSize; i++ {
		full = append(full, fmt.Sprintf(`{"id":%d,"body":"c%d","user":{"login":"x"}}`, i, i))
	}
	page := "[" + strings.Join(full, ",") + "]"
	all := page + "\n" + `[{"id":101,"body":"last","user":{"login":"x"}}]`
	runner := &fakeRunner{results: []subprocess.Result{ok200(`W/"c1"`, page), {Stdout: all}, {Stdout: all}}}
	client := &GhClient{Runner: runner}
	for i := 0; i < 2; i++ {
		comments, err := client.ListIssueComments(context.Background(), Repository{Owner: "o", Name: "r"}, 5)
		if err != nil || len(comments) != CommentPageSize+1 {
			t.Fatalf("read %d: %d comments, %v", i, len(comments), err)
		}
	}
	runner.wantArgs(t, 1, "api", "--paginate", "repos/o/r/issues/5/comments?per_page=100")
	runner.wantArgs(t, 2, "api", "--paginate", "repos/o/r/issues/5/comments?per_page=100")
	if cachedConditionalEntries() != 0 {
		t.Fatal("a long thread's first page stayed cached")
	}
}

// A commit's check runs that fit one page are an ETag read, decoded like the
// batched read (app id included, superseded cancelled run dropped).
func TestListCheckRunsForRefReadsOnePageConditionally(t *testing.T) {
	resetConditionalState()
	body := `{"total_count":2,"check_runs":[
		{"app":{"id":7},"name":"test","status":"completed","conclusion":"cancelled","html_url":"u/old","started_at":"2026-10-27T18:00:00Z"},
		{"app":{"id":7},"name":"test","status":"completed","conclusion":"success","html_url":"u/new","started_at":"2026-10-27T19:00:00Z","completed_at":"2026-10-27T19:05:00Z"}]}`
	runner := &fakeRunner{results: []subprocess.Result{ok200(`W/"k1"`, body), notModified}}
	client := &GhClient{Runner: runner}
	for i := 0; i < 2; i++ {
		checks, err := client.ListCheckRunsForRef(context.Background(), Repository{Owner: "o", Name: "r"}, "abc")
		if err != nil || len(checks) != 1 || checks[0].Link != "u/new" || checks[0].State != "success" {
			t.Fatalf("read %d = %+v, %v; want only the newer run", i, checks, err)
		}
	}
	runner.wantArgs(t, 1, "api", "-i", "-H", `If-None-Match: W/"k1"`, "repos/o/r/commits/abc/check-runs?per_page=100")
}

// More runs than one page fall back to the batched read, and later reads go
// straight to it.
func TestListCheckRunsForRefFallsBackForAMultiPageCommit(t *testing.T) {
	resetConditionalState()
	body := `{"total_count":101,"check_runs":[{"app":{"id":7},"name":"a","status":"completed","conclusion":"success"}]}`
	batched := "{\"app_id\":7,\"name\":\"a\",\"status\":\"completed\",\"conclusion\":\"success\"}\n{\"app_id\":7,\"name\":\"b\",\"status\":\"completed\",\"conclusion\":\"success\"}\n"
	runner := &fakeRunner{results: []subprocess.Result{ok200(`W/"k1"`, body), {Stdout: batched}, {Stdout: batched}}}
	client := &GhClient{Runner: runner}
	for i := 0; i < 2; i++ {
		checks, err := client.ListCheckRunsForRef(context.Background(), Repository{Owner: "o", Name: "r"}, "abc")
		if err != nil || len(checks) != 2 {
			t.Fatalf("read %d = %+v, %v; want both batched runs", i, checks, err)
		}
	}
	if len(runner.calls) != 3 || runner.calls[1][2] != "--paginate" || runner.calls[2][2] != "--paginate" {
		t.Fatalf("calls = %v, want probe, batched, batched", runner.calls)
	}
}

// The process cache stays within its byte bound however many commits it sees.
func TestConditionalCacheStaysWithinItsByteBound(t *testing.T) {
	resetConditionalState()
	t.Cleanup(resetConditionalState)
	body := []byte(`"` + strings.Repeat("x", maxConditionalBodyBytes-2) + `"`)
	for i := 0; i < maxConditionalCacheBytes/len(body)*2; i++ {
		storeConditionalEntry(fmt.Sprintf("key-%d", i), `"e"`, body)
	}
	conditionalRequests.RLock()
	total, entries := conditionalRequests.bytes, len(conditionalRequests.entries)
	conditionalRequests.RUnlock()
	if total > maxConditionalCacheBytes || total != entries*len(body) {
		t.Fatalf("cache holds %d bytes in %d entries, bound %d", total, entries, maxConditionalCacheBytes)
	}
	if _, ok := loadConditionalEntry(fmt.Sprintf("key-%d", maxConditionalCacheBytes/len(body)*2-1)); !ok {
		t.Fatal("the entry just stored was dropped")
	}
}

// A body that is not a check-runs page fails the read instead of reporting a
// commit with no CI.
func TestListCheckRunsForRefRefusesAPageWithoutTotalCount(t *testing.T) {
	resetConditionalState()
	runner := &fakeRunner{results: []subprocess.Result{ok200(`W/"k1"`, `{"name":"build","status":"completed","conclusion":"success"}`)}}
	checks, err := (&GhClient{Runner: runner}).ListCheckRunsForRef(context.Background(), Repository{Owner: "o", Name: "r"}, "abc")
	if err == nil {
		t.Fatalf("ListCheckRunsForRef = %+v, nil; want an error", checks)
	}
	if cachedConditionalEntries() != 0 {
		t.Fatal("the malformed page stayed cached")
	}
}
