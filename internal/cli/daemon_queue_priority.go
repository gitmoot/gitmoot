package cli

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
)

// orderBumpedQueuedJobs moves bumped jobs (#3012, `gitmoot review prioritize`)
// ahead of the other queued jobs of their own repo and changes nothing else:
// each repo keeps exactly the slots it held in jobs, so the interleaving across
// repos, and with it every repo's share of the queue, is the same as without
// bumps. Bumped jobs go first-bumped first; the rest keep queue order.
//
// A job that moves also takes the queue position (created_at, rowid) of the
// slot it lands in (Job.QueueSlotCreatedAt/QueueSlotSeq), so host-slot
// arbitration between repos (jobQueueOrder) sees the repo at the same age as
// without the bump: a bump neither raises nor lowers the repo against others.
func orderBumpedQueuedJobs(ctx context.Context, store *db.Store, jobs []db.Job) ([]db.Job, error) {
	if len(jobs) < 2 {
		return jobs, nil
	}
	bumps, err := store.QueuedJobPriorityBumps(ctx)
	if err != nil {
		return nil, fmt.Errorf("read queued job priority bumps: %w", err)
	}
	return orderBumpedFirstWithinRepo(jobs, bumps), nil
}

func orderBumpedFirstWithinRepo(jobs []db.Job, bumps map[string]time.Time) []db.Job {
	if len(bumps) == 0 {
		return jobs
	}
	positions := map[string][]int{}
	repos := []string{}
	for i, job := range jobs {
		if _, seen := positions[job.Repo]; !seen {
			repos = append(repos, job.Repo)
		}
		positions[job.Repo] = append(positions[job.Repo], i)
	}
	out := make([]db.Job, len(jobs))
	for _, repo := range repos {
		slots := positions[repo]
		members := make([]db.Job, len(slots))
		for k, i := range slots {
			members[k] = jobs[i]
		}
		sort.SliceStable(members, func(a, b int) bool {
			at, aBumped := bumps[members[a].ID]
			bt, bBumped := bumps[members[b].ID]
			if aBumped != bBumped {
				return aBumped
			}
			return aBumped && at.Before(bt)
		})
		for k, i := range slots {
			job := members[k]
			if job.ID != jobs[i].ID {
				job.QueueSlotCreatedAt, job.QueueSlotSeq = jobs[i].CreatedAt, jobs[i].QueueSeq
			}
			out[i] = job
		}
	}
	return out
}
