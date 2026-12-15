package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

// freshPriorVerdicts renders repo's artifact the way staging did before
// #2963: every review job of the repo, decoded, projected and marshalled as
// one document.
func freshPriorVerdicts(t *testing.T, store *db.Store, repo string, now time.Time) []byte {
	t.Helper()
	jobs, err := store.ListJobsByRepo(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	list := priorVerdictList{Repo: repo, AsOf: now.UTC().Format(time.RFC3339), Note: priorVerdictNote, Verdicts: []priorVerdict{}}
	for _, job := range jobs {
		if job.Type != "review" {
			continue
		}
		if verdict, ok := priorVerdictFromPayload(job.ID, job.Agent, job.Payload); ok {
			list.Verdicts = append(list.Verdicts, verdict)
		}
	}
	body, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(body, '\n')
}

// renderedPriorVerdicts renders repo through memo and reads the document.
func renderedPriorVerdicts(t *testing.T, memo *priorVerdictMemo, ctx context.Context, store *db.Store, repo string, clock func() time.Time) ([]byte, int, error) {
	t.Helper()
	doc, decoded, err := memo.render(ctx, store, repo, clock)
	if err != nil {
		return nil, decoded, err
	}
	body, err := io.ReadAll(doc.Reader())
	if err != nil {
		t.Fatal(err)
	}
	return body, decoded, nil
}

// #3073: the document is read from the memo's segments without assembling a
// copy, so every way of reading it - sequentially in any chunk size, at any
// offset and length, through Seek - must give exactly the assembled bytes.
func TestPriorVerdictDocumentReadsAsItsAssembledBytes(t *testing.T) {
	rng := rand.New(rand.NewSource(3073))
	asOf := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)
	for iteration := 0; iteration < 300; iteration++ {
		elements := make([][]byte, rng.Intn(6))
		for i := range elements {
			element := make([]byte, rng.Intn(40))
			for j := range element {
				element[j] = byte('a' + rng.Intn(26))
			}
			elements[i] = element
		}
		doc, err := assemblePriorVerdicts("acme/widget", asOf, elements)
		if err != nil {
			t.Fatal(err)
		}
		var want bytes.Buffer
		for _, segment := range doc.segments {
			want.Write(segment)
		}
		if doc.Size() != int64(want.Len()) {
			t.Fatalf("iteration %d: Size %d, want %d", iteration, doc.Size(), want.Len())
		}
		reader := doc.Reader()
		var got bytes.Buffer
		for {
			chunk := make([]byte, 1+rng.Intn(17))
			n, err := reader.Read(chunk)
			got.Write(chunk[:n])
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatalf("iteration %d: sequential read differs\ngot:  %q\nwant: %q", iteration, got.Bytes(), want.Bytes())
		}
		for probe := 0; probe < 20; probe++ {
			off := rng.Int63n(doc.Size() + 2)
			p := make([]byte, rng.Intn(60))
			n, err := doc.ReadAt(p, off)
			var expect []byte
			if off < int64(want.Len()) {
				expect = want.Bytes()[off:]
			}
			if len(expect) > len(p) {
				expect = expect[:len(p)]
			}
			if n != len(expect) || !bytes.Equal(p[:n], expect) {
				t.Fatalf("iteration %d: ReadAt(%d bytes, %d) = %q, want %q", iteration, len(p), off, p[:n], expect)
			}
			if (n < len(p)) != (err == io.EOF) {
				t.Fatalf("iteration %d: ReadAt(%d bytes, %d) read %d with err %v; io.EOF exactly when short", iteration, len(p), off, n, err)
			}
		}
		if _, err := reader.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		again, err := io.ReadAll(reader)
		if err != nil || !bytes.Equal(again, want.Bytes()) {
			t.Fatalf("iteration %d: re-read after Seek differs (err %v)", iteration, err)
		}
	}
}

// #3073: a warm render of a repo the memo holds must not copy the list. On the
// live store a large repo renders to tens of MB, and each review start used to
// assemble a fresh copy of it, the second-largest live heap peak.
func TestWarmPriorVerdictRenderDoesNotCopyTheList3073(t *testing.T) {
	ctx := context.Background()
	paths := config.PathsForHome(t.TempDir())
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const repo = "acme/widget"
	summary := strings.Repeat("evidence ", 400)
	for i := 0; i < 200; i++ {
		if err := store.CreateJob(ctx, db.Job{ID: fmt.Sprintf("review-%03d", i), Agent: "reviewer", Type: "review", State: "succeeded",
			Payload: fmt.Sprintf(`{"repo":%q,"pull_request":%d,"result":{"decision":"approved","summary":%q}}`, repo, i, summary)}); err != nil {
			t.Fatal(err)
		}
	}
	memo := &priorVerdictMemo{lists: map[string]*priorVerdictMemoList{}, budget: priorVerdictMemoBudget}
	clock := func() time.Time { return time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC) }
	if _, _, err := memo.render(ctx, store, repo, clock); err != nil {
		t.Fatal(err)
	}
	var before, after goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&before)
	doc, decoded, err := memo.render(ctx, store, repo, clock)
	goruntime.ReadMemStats(&after)
	if err != nil || decoded != 0 {
		t.Fatalf("warm render decoded %d payloads (err %v); want 0", decoded, err)
	}
	size := doc.Size()
	if size < 500_000 {
		t.Fatalf("list is only %d bytes; the measurement needs a list well above the render's own overhead", size)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > uint64(size)/4 {
		t.Fatalf("warm render allocated %d bytes for a %d-byte list; want it to reference the memo's elements, not copy them", allocated, size)
	}
}

// #2963: across seeded rounds of new jobs and rewritten payloads, the memo's
// artifact is byte-identical to a full render, and a round decodes only the
// jobs that are new or changed since the last one.
func TestPriorVerdictMemoMatchesFullRender2963(t *testing.T) {
	ctx := context.Background()
	paths := config.PathsForHome(t.TempDir())
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const repo = "acme/widget"
	rng := rand.New(rand.NewSource(2963))
	summaries := []string{"plain", "<html> & \u2028 escapes", "unicode é ☃", `quote " backslash \`, ""}
	findings := []string{`[]`, `[{"severity":"P2","title":"<b>x</b>"}]`, `[{"severity":"P1","detail":"a\u0026b"},{"note":"é"}]`}
	payload := func(i int) string {
		switch rng.Intn(6) {
		case 0:
			return fmt.Sprintf(`{"repo":%q,"pull_request":%d}`, repo, i) // no result
		case 1:
			return fmt.Sprintf(`{"repo":%q,"result":null}`, repo)
		case 2:
			return fmt.Sprintf(`{"repo":%q,"result":{"decision":7}}`, repo) // undecodable result
		default:
			return fmt.Sprintf(`{"repo":%q,"pull_request":%d,"head_sha":"%040d","result":{"decision":%q,"severity":"P%d","evidence":"executed","summary":%q,"findings":%s}}`,
				repo, i, rng.Intn(1000), []string{"approved", "changes_requested"}[rng.Intn(2)], rng.Intn(4), summaries[rng.Intn(len(summaries))]+fmt.Sprint(rng.Intn(1000)), findings[rng.Intn(len(findings))])
		}
	}
	memo := &priorVerdictMemo{lists: map[string]*priorVerdictMemoList{}, budget: priorVerdictMemoBudget}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	if got, _, err := renderedPriorVerdicts(t, memo, ctx, store, repo, clock); err != nil || !bytes.Equal(got, freshPriorVerdicts(t, store, repo, now)) {
		t.Fatalf("empty store: memo artifact %q, err %v; want the full render's", got, err)
	}
	var ids []string
	for round := 0; round < 6; round++ {
		changed := 0
		for n := rng.Intn(15); n > 0; n-- {
			id := fmt.Sprintf("review-%03d", len(ids))
			kind := "review"
			if rng.Intn(5) == 0 {
				kind = "implement" // same repo, never in the artifact
			}
			if err := store.CreateJob(ctx, db.Job{ID: id, Agent: "reviewer", Type: kind, State: "succeeded", Payload: payload(len(ids))}); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
			if kind == "review" {
				changed++
			}
		}
		if err := store.CreateJob(ctx, db.Job{ID: fmt.Sprintf("other-%d", round), Agent: "reviewer", Type: "review", State: "succeeded",
			Payload: `{"repo":"other/repo","result":{"decision":"approved"}}`}); err != nil {
			t.Fatal(err)
		}
		// Rewrites change the result, so a full render shows each.
		for n := rng.Intn(4); n > 0 && len(ids) > 0; n-- {
			id := ids[rng.Intn(len(ids))]
			job, err := store.GetJob(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if job.Type != "review" {
				continue
			}
			next := fmt.Sprintf(`{"repo":%q,"pull_request":1,"result":{"decision":"approved","summary":"rewrite %d %d"}}`, repo, round, rng.Intn(1e6))
			if err := store.UpdateJobPayload(ctx, id, next); err != nil {
				t.Fatal(err)
			}
			changed++
		}
		got, decoded, err := renderedPriorVerdicts(t, memo, ctx, store, repo, clock)
		if err != nil {
			t.Fatal(err)
		}
		if want := freshPriorVerdicts(t, store, repo, now); !bytes.Equal(got, want) {
			t.Fatalf("round %d: memo artifact differs from a full render\ngot:\n%s\nwant:\n%s", round, got, want)
		}
		// A rewrite may hit a job created this round, so decodes are at
		// most the changes, and never the whole history.
		if decoded > changed {
			t.Fatalf("round %d decoded %d payloads for %d new or changed jobs", round, decoded, changed)
		}
	}
	// A rewrite that moves only the attribution - same result, same length,
	// most likely the same second - is still a new version of the payload.
	attributed := func(pr int) string {
		return fmt.Sprintf(`{"repo":%q,"pull_request":%d,"head_sha":"%040d","result":{"decision":"approved","summary":"same"}}`, repo, pr, pr)
	}
	if err := store.CreateJob(ctx, db.Job{ID: "review-attributed", Agent: "reviewer", Type: "review", State: "succeeded", Payload: attributed(100)}); err != nil {
		t.Fatal(err)
	}
	for _, pr := range []int{101, 102} {
		if _, _, err := memo.render(ctx, store, repo, clock); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateJobPayload(ctx, "review-attributed", attributed(pr)); err != nil {
			t.Fatal(err)
		}
		got, _, err := renderedPriorVerdicts(t, memo, ctx, store, repo, clock)
		if err != nil {
			t.Fatal(err)
		}
		if want := freshPriorVerdicts(t, store, repo, now); !bytes.Equal(got, want) {
			t.Fatalf("attribution rewrite to PR %d: memo artifact differs from a full render\ngot:\n%s\nwant:\n%s", pr, got, want)
		}
	}
	if _, decoded, err := memo.render(ctx, store, repo, clock); err != nil || decoded != 0 {
		t.Fatalf("an unchanged store decoded %d payloads (err %v); want 0", decoded, err)
	}
	// as_of is read after the jobs: a verdict recorded while the clock is
	// read is later than the list and must not be in it.
	late := func() time.Time {
		if err := store.CreateJob(ctx, db.Job{ID: "review-late", Agent: "reviewer", Type: "review", State: "succeeded", Payload: attributed(200)}); err != nil {
			t.Fatal(err)
		}
		return now
	}
	if got, _, err := renderedPriorVerdicts(t, memo, ctx, store, repo, late); err != nil || bytes.Contains(got, []byte("review-late")) {
		t.Fatalf("a verdict recorded after the jobs were read is in the list (err %v)", err)
	}
	if !strings.Contains(string(freshPriorVerdicts(t, store, repo, now)), "review-") {
		t.Fatal("no seeded verdict reached the artifact; the comparison proves nothing")
	}
}

// #2963: past its budget the memo forgets the least recently rendered idle
// other repo, never the one just rendered nor one a render is using, and a
// forgotten repo renders cold and correct. #2967: every entry is charged, and
// a repo whose memo alone exceeds the budget renders without retaining it.
// #2970 review: what a busy repo kept over budget is trimmed when it goes idle.
func TestPriorVerdictMemoForgetsIdleReposPastBudget2963(t *testing.T) {
	ctx := context.Background()
	paths := config.PathsForHome(t.TempDir())
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	repos := []string{"acme/a", "acme/b", "acme/c", "acme/d"}
	for _, repo := range repos {
		if err := store.CreateJob(ctx, db.Job{ID: "review-" + repo, Agent: "reviewer", Type: "review", State: "succeeded",
			Payload: fmt.Sprintf(`{"repo":%q,"pull_request":1,"result":{"decision":"approved","summary":"s"}}`, repo)}); err != nil {
			t.Fatal(err)
		}
		// A job with no verdict still costs its entry.
		if err := store.CreateJob(ctx, db.Job{ID: "review-none-" + repo, Agent: "reviewer", Type: "review", State: "queued",
			Payload: fmt.Sprintf(`{"repo":%q,"pull_request":1}`, repo)}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	memo := &priorVerdictMemo{lists: map[string]*priorVerdictMemoList{}, budget: priorVerdictMemoBudget}
	render := func(repo string) int {
		t.Helper()
		got, decoded, err := renderedPriorVerdicts(t, memo, ctx, store, repo, clock)
		if err != nil || !bytes.Equal(got, freshPriorVerdicts(t, store, repo, now)) {
			t.Fatalf("%s: memo artifact %q, err %v; want the full render's", repo, got, err)
		}
		return decoded
	}
	scope := func(repo string) string { return store.DatabasePath() + "\x00" + repo }
	render("acme/a")
	size := memo.lists[scope("acme/a")].bytes
	if element := len(memo.lists[scope("acme/a")].elements["review-acme/a"].element); size < element+2*priorVerdictMemoEntryCost {
		t.Fatalf("a repo of one verdict and one empty job retained %d bytes; want both entries charged above the %d-byte element", size, element)
	}
	// The budget bounds real memory only if a retained element holds no more
	// bytes than it is charged for (#3073).
	for id, entry := range memo.lists[scope("acme/a")].elements {
		if cap(entry.element) != len(entry.element) {
			t.Fatalf("%s retains a %d-byte element in a %d-byte buffer; the budget charges only its length", id, len(entry.element), cap(entry.element))
		}
	}

	// Room for one repo: rendering the others forgets all but the last,
	// except a repo another render is using.
	memo.budget = 2*size - 1
	busy := memo.acquire(scope("acme/a"))
	for _, repo := range repos[1:] {
		render(repo)
	}
	if _, ok := memo.lists[scope("acme/a")]; !ok || len(memo.lists) != 2 {
		t.Fatalf("a budget for one repo kept %d repos (busy acme/a kept: %v); want the busy one and the last rendered", len(memo.lists), ok)
	}
	memo.release(busy)
	if _, ok := memo.lists[scope("acme/d")]; !ok || len(memo.lists) != 1 {
		t.Fatalf("after the busy repo went idle the memo kept %d repos (acme/d kept: %v); want it trimmed back to the last rendered", len(memo.lists), ok)
	}
	if decoded := render("acme/d"); decoded != 0 {
		t.Fatalf("the last rendered repo decoded %d payloads; it should have been kept", decoded)
	}
	if decoded := render("acme/b"); decoded != 2 {
		t.Fatalf("a forgotten repo decoded %d payloads; want a cold render of 2", decoded)
	}

	// Smaller than one repo: every render is correct and retains nothing.
	memo.budget = size - 1
	for range 2 {
		if decoded := render("acme/c"); decoded != 2 {
			t.Fatalf("an oversized repo decoded %d payloads; want every render cold", decoded)
		}
	}
	if list := memo.lists[scope("acme/c")]; list.bytes != 0 || list.elements != nil {
		t.Fatalf("an oversized repo retained %d bytes and %d entries; want none", list.bytes, len(list.elements))
	}
}
