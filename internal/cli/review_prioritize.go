package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
)

// orderBumpedQueuedJobs moves bumped jobs (#3012) ahead of the other queued
// jobs of their own repo and changes nothing else: each repo keeps exactly the
// positions it held in jobs, so the interleaving across repos, and with it
// every repo's share of the queue, is the same as without bumps. Bumped jobs
// run first-bumped first; the rest keep queue order. A failed read keeps queue
// order, because a bump is a preference and never a reason to stop claiming.
func orderBumpedQueuedJobs(ctx context.Context, store *db.Store, jobs []db.Job) []db.Job {
	if len(jobs) < 2 {
		return jobs
	}
	bumps, err := store.QueuedJobPriorityBumps(ctx)
	if err != nil {
		slog.Warn("queued job priority read failed; keeping queue order", "error", err)
		return jobs
	}
	return orderBumpedFirstWithinRepo(jobs, bumps)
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
			out[i] = members[k]
		}
	}
	return out
}

func runReviewPrioritize(args []string, stdout, stderr io.Writer) int {
	const command = "review prioritize"
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	role := fs.String("role", "", "org role recorded as the one who moved the review (default: GITMOOT_ORG_ROLE, then the calling pane's seat)")
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		printReviewUsage(stdout)
		return 0
	}
	positional := ""
	parseArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positional = args[0]
		parseArgs = args[1:]
	}
	if err := fs.Parse(parseArgs); err != nil {
		return 2
	}
	if positional == "" && fs.NArg() > 0 {
		positional = fs.Arg(0)
	} else if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", command, fs.Arg(0))
		return 2
	}
	if strings.TrimSpace(positional) == "" {
		fmt.Fprintf(stderr, "%s requires exactly one review run id\n", command)
		printReviewUsage(stderr)
		return 2
	}
	if !resolveAgentOrgRole(role, *home, command, stderr) {
		return 2
	}
	var bumped bool
	if err := withStore(*home, func(store *db.Store) error {
		ctx := context.Background()
		job, err := store.GetJob(ctx, positional)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("run %q not found", positional)
		}
		if err != nil {
			return err
		}
		if err := checkRunType(job, reviewRunType, command); err != nil {
			return err
		}
		bumped, err = store.BumpQueuedJobPriority(ctx, job.ID, *role, time.Now())
		return err
	}); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", command, err)
		return 1
	}
	if bumped {
		fmt.Fprintf(stdout, "moved review %s ahead of its repo's queue\n", positional)
	} else {
		fmt.Fprintf(stdout, "review %s was already moved ahead of its repo's queue\n", positional)
	}
	return 0
}
