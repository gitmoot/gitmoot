package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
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
	if got, _, err := memo.render(ctx, store, repo, clock); err != nil || !bytes.Equal(got, freshPriorVerdicts(t, store, repo, now)) {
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
		got, decoded, err := memo.render(ctx, store, repo, clock)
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
		got, _, err := memo.render(ctx, store, repo, clock)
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
	if got, _, err := memo.render(ctx, store, repo, late); err != nil || bytes.Contains(got, []byte("review-late")) {
		t.Fatalf("a verdict recorded after the jobs were read is in the list (err %v)", err)
	}
	if !strings.Contains(string(freshPriorVerdicts(t, store, repo, now)), "review-") {
		t.Fatal("no seeded verdict reached the artifact; the comparison proves nothing")
	}
}

// #2963: past its budget the memo forgets the least recently rendered other
// repo, never the one just rendered, and a forgotten repo renders cold and
// correct.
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
	repos := []string{"acme/a", "acme/b", "acme/c"}
	for _, repo := range repos {
		if err := store.CreateJob(ctx, db.Job{ID: "review-" + repo, Agent: "reviewer", Type: "review", State: "succeeded",
			Payload: fmt.Sprintf(`{"repo":%q,"pull_request":1,"result":{"decision":"approved","summary":"s"}}`, repo)}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	memo := &priorVerdictMemo{lists: map[string]*priorVerdictMemoList{}, budget: 1}
	render := func(repo string) int {
		t.Helper()
		got, decoded, err := memo.render(ctx, store, repo, clock)
		if err != nil || !bytes.Equal(got, freshPriorVerdicts(t, store, repo, now)) {
			t.Fatalf("%s: memo artifact %q, err %v; want the full render's", repo, got, err)
		}
		return decoded
	}
	for _, repo := range repos {
		render(repo)
	}
	if len(memo.lists) != 1 {
		t.Fatalf("a one-byte budget kept %d repos; want only the last rendered", len(memo.lists))
	}
	if decoded := render("acme/c"); decoded != 0 {
		t.Fatalf("the last rendered repo decoded %d payloads; it should have been kept", decoded)
	}
	if decoded := render("acme/a"); decoded != 1 {
		t.Fatalf("a forgotten repo decoded %d payloads; want a cold render of 1", decoded)
	}
}
