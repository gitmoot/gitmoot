package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
)

// runReviewPrioritize records a priority bump (#3012) for one queued review;
// orderBumpedQueuedJobs applies it at dispatch.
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
		if job.Type != reviewRunType {
			return fmt.Errorf("%s is a %s run, not a review; only queued reviews can be prioritized", job.ID, job.Type)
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
