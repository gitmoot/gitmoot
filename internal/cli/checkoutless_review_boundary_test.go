package cli

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func TestCheckoutlessReviewObservationBoundaries(t *testing.T) {
	// Multiple pages exercise the decoder through the actual poll without
	// making a request per generated record. Include valid controls.
	s, p, f, r := lifecyclePoller(t)
	rng := rand.New(rand.NewSource(3494))
	wants := make(map[string]workflow.TaskState)
	for n := 100; n < 400; n++ {
		task := lifecycleTask(t, s, n, workflow.TaskReviewing, n%2 == 0)
		lifecycleJob(t, s, task, fmt.Sprintf("r%d", n), "succeeded", checkoutlessHead, "approved", "advance_completed")
		pr := lifecyclePR(n, "MERGED")
		want := workflow.TaskReviewing
		switch rng.Intn(10) {
		case 0:
			want = workflow.TaskMerged
		case 1:
			pr["headRefOid"] = strings.Repeat("a", rng.Intn(40))
		case 2:
			pr["headRepository"] = nil
		case 3:
			pr["number"] = n + 1
		case 4:
			pr["merged"] = nil
		case 5:
			pr["merged"] = false
		case 6:
			pr["headRefName"] = ""
		case 7:
			pr["state"] = "OPEN"
		case 8:
			pr["state"] = "CLOSED"
			pr["merged"] = false
			want = workflow.TaskDismissed
		case 9:
			pr["headRefOid"] = strings.Repeat("z", 40)
		}
		r[fmt.Sprintf("p%d", n)] = pr
		wants[task.ID] = want
	}
	for i := 0; i < 8; i++ {
		pollLifecycle(t, p)
	}
	for id, want := range wants {
		requireLifecycleState(t, s, db.Task{ID: id}, want)
	}
	if f.calls != 8 {
		t.Fatalf("batched reads: %d", f.calls)
	}
}
