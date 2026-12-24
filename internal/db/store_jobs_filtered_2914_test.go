package db

import (
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// #2914: ListJobsFiltered must list exactly what filtering ListJobs in Go
// lists: the same jobs, in id order, with --limit's newest-by-created_at-then-id
// rule, and an event kind no job has matching nothing rather than everything.
func TestListJobsFilteredMatchesFilteringListJobs2914(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(2914))
	states := []string{"queued", "running", "succeeded", "failed", "blocked"}
	types := []string{"review", "implement", "ask"}
	repos := []string{"o/r", "o/other"}
	type scope struct {
		repo string
		pull int
	}
	scopes := map[string]scope{}
	var ids []string
	for i := 0; i < 120; i++ {
		// Ids are not chronological, and created_at repeats, so the id
		// tie-break of --limit is exercised.
		id := fmt.Sprintf("job-%03d", rng.Intn(1000)*1000+i)
		ids = append(ids, id)
		created := fmt.Sprintf("2026-12-0%d 10:00:0%d", 1+rng.Intn(3), rng.Intn(3))
		in := scope{repos[rng.Intn(len(repos))], rng.Intn(3)}
		payload := fmt.Sprintf(`{"repo":%q,"pull_request":%d,"head_sha":"abc","result":{"decision":"approved"},"raw_outputs":["x"]}`, in.repo, in.pull)
		column := in
		switch rng.Intn(4) {
		case 0: // a row from before the columns existed
			column = scope{}
		case 1: // a payload nothing can read names no pull request
			payload, column, in = `{"repo":`, scope{}, scope{}
		}
		scopes[id] = in
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO jobs (id, agent, type, state, payload, repo, pull_request, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?)`,
			id, "a", types[rng.Intn(len(types))], states[rng.Intn(len(states))], payload, column.repo, column.pull, created, created); err != nil {
			t.Fatal(err)
		}
	}
	// #2946: a job carries zero to two events of each recorded kind.
	kinds := []string{"delivery_signal_killed", "queued", "never_recorded"}
	events := map[string]map[string]bool{}
	for _, id := range ids {
		for _, kind := range kinds[:2] {
			for range rng.Intn(3) {
				if _, err := store.db.ExecContext(ctx, `INSERT INTO job_events (job_id, kind, message) VALUES (?, ?, '')`, id, kind); err != nil {
					t.Fatal(err)
				}
				if events[kind] == nil {
					events[kind] = map[string]bool{}
				}
				events[kind][id] = true
			}
		}
	}
	all, err := store.ListJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reference := func(filter JobListFilter) []string {
		var matched []Job
		for _, job := range all {
			if (filter.State == "" || job.State == filter.State) &&
				(filter.Type == "" || job.Type == filter.Type) &&
				(filter.Repo == "" || scopes[job.ID].repo == filter.Repo) &&
				(filter.PullRequest == 0 || scopes[job.ID].pull == filter.PullRequest) &&
				(!filter.Unfinished || job.State != "succeeded" && job.State != "failed") &&
				(filter.EventKind == "" || events[filter.EventKind][job.ID]) {
				matched = append(matched, job)
			}
		}
		if filter.Newest > 0 && len(matched) > filter.Newest {
			sort.SliceStable(matched, func(i, j int) bool {
				if matched[i].CreatedAt != matched[j].CreatedAt {
					return matched[i].CreatedAt < matched[j].CreatedAt
				}
				return matched[i].ID < matched[j].ID
			})
			matched = matched[len(matched)-filter.Newest:]
		}
		out := []string{}
		for _, job := range matched {
			out = append(out, job.ID)
		}
		sort.Strings(out)
		return out
	}
	for run := 0; run < 300; run++ {
		var filter JobListFilter
		if rng.Intn(2) == 0 {
			filter.State = states[rng.Intn(len(states))]
		}
		if rng.Intn(2) == 0 {
			filter.Type = types[rng.Intn(len(types))]
		}
		if rng.Intn(2) == 0 {
			filter.Repo = repos[rng.Intn(len(repos))]
		}
		if rng.Intn(2) == 0 {
			filter.PullRequest = 1 + rng.Intn(3)
		}
		filter.Unfinished = rng.Intn(4) == 0
		if rng.Intn(2) == 0 {
			filter.OmitPayloadKeys = []string{"result", "raw_outputs"}
		}
		if rng.Intn(3) == 0 {
			filter.EventKind = kinds[rng.Intn(len(kinds))]
		}
		if rng.Intn(2) == 0 {
			filter.Newest = 1 + rng.Intn(15)
		}
		jobs, err := store.ListJobsFiltered(ctx, filter)
		if err != nil {
			t.Fatalf("run %d %+v: %v", run, filter, err)
		}
		got := []string{}
		for _, job := range jobs {
			got = append(got, job.ID)
			want := scopes[job.ID].repo != "" && filter.OmitPayloadKeys == nil
			if strings.Contains(job.Payload, "decision") != want || strings.Contains(job.Payload, "raw_outputs") != want {
				t.Fatalf("run %d %+v: payload %s", run, filter, job.Payload)
			}
			if scopes[job.ID].repo != "" && !strings.Contains(job.Payload, `"head_sha":"abc"`) {
				t.Fatalf("run %d %+v: payload %s lost a key", run, filter, job.Payload)
			}
		}
		if want := reference(filter); !reflect.DeepEqual(got, want) {
			t.Fatalf("run %d %+v:\ngot  %v\nwant %v", run, filter, got, want)
		}
	}
}
