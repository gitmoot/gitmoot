package db

import (
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"
)

// #2914: ListJobsFiltered must list exactly what filtering ListJobs in Go
// lists: the same jobs, in id order, with --limit's newest-by-created_at-then-id
// rule, and an empty id set matching nothing rather than everything.
func TestListJobsFilteredMatchesFilteringListJobs2914(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(2914))
	states := []string{"queued", "running", "succeeded", "failed", "blocked"}
	types := []string{"review", "implement", "ask"}
	var ids []string
	for i := 0; i < 120; i++ {
		// Ids are not chronological, and created_at repeats, so the id
		// tie-break of --limit is exercised.
		id := fmt.Sprintf("job-%03d", rng.Intn(1000)*1000+i)
		ids = append(ids, id)
		created := fmt.Sprintf("2026-12-0%d 10:00:0%d", 1+rng.Intn(3), rng.Intn(3))
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO jobs (id, agent, type, state, payload, created_at, updated_at) VALUES (?,?,?,?,?,?,?)`,
			id, "a", types[rng.Intn(len(types))], states[rng.Intn(len(states))], `{"repo":"o/r"}`, created, created); err != nil {
			t.Fatal(err)
		}
	}
	all, err := store.ListJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reference := func(filter JobListFilter) []string {
		keep := map[string]bool{}
		for _, id := range filter.IDs {
			keep[id] = true
		}
		var matched []Job
		for _, job := range all {
			if (filter.State == "" || job.State == filter.State) &&
				(filter.Type == "" || job.Type == filter.Type) &&
				(filter.IDs == nil || keep[job.ID]) {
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
		switch rng.Intn(4) {
		case 0:
			filter.IDs = []string{}
		case 1:
			filter.IDs = []string{ids[rng.Intn(len(ids))], ids[rng.Intn(len(ids))], "no-such-job"}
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
		}
		if want := reference(filter); !reflect.DeepEqual(got, want) {
			t.Fatalf("run %d %+v:\ngot  %v\nwant %v", run, filter, got, want)
		}
	}
}
