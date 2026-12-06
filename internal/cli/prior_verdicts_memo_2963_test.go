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
	memo := &priorVerdictMemo{lists: map[string]map[string]priorVerdictMemoEntry{}}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	if got, err := memo.render(ctx, store, paths.Database, repo, now); err != nil || !bytes.Equal(got, freshPriorVerdicts(t, store, repo, now)) {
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
		// Rewrites change the result, so each is visible to the key even
		// within the second the job was written in.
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
		before := memo.decoded
		got, err := memo.render(ctx, store, paths.Database, repo, now)
		if err != nil {
			t.Fatal(err)
		}
		if want := freshPriorVerdicts(t, store, repo, now); !bytes.Equal(got, want) {
			t.Fatalf("round %d: memo artifact differs from a full render\ngot:\n%s\nwant:\n%s", round, got, want)
		}
		// A rewrite may hit a job created this round, so decodes are at
		// most the changes, and never the whole history.
		if decoded := memo.decoded - before; decoded > changed {
			t.Fatalf("round %d decoded %d payloads for %d new or changed jobs", round, decoded, changed)
		}
	}
	before := memo.decoded
	if _, err := memo.render(ctx, store, paths.Database, repo, now); err != nil || memo.decoded != before {
		t.Fatalf("an unchanged store decoded %d payloads (err %v); want 0", memo.decoded-before, err)
	}
	if !strings.Contains(string(freshPriorVerdicts(t, store, repo, now)), "review-") {
		t.Fatal("no seeded verdict reached the artifact; the comparison proves nothing")
	}
}
