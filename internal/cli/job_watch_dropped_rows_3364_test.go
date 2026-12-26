package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #3364: a repeated wait drops its older rows, so the list a watch reads can
// shrink. The watch follows ids and still prints every newer row.
func TestJobWatchPrintsRowsAfterOlderOnesAreDropped(t *testing.T) {
	const jobID = "watch-dropped"
	home := t.TempDir()
	store := openCLIJobStore(t, home)
	seedSessionAgentRepo(t, store)
	seedQueuedJob(t, store, jobID, workflow.JobPayload{Repo: "owner/repo", PullRequest: 19})
	add := func(kind, message string) {
		t.Helper()
		if err := store.AddJobEvent(t.Context(), db.JobEvent{JobID: jobID, Kind: kind, Message: message}); err != nil {
			t.Fatal(err)
		}
	}
	add("running", "try one")
	add("wait", "g=1;")

	var out, stderr syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- Run([]string{"run", "watch", jobID, "--home", home, "--poll", "300ms"}, &out, &stderr)
	}()
	waitFor := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); !strings.Contains(out.String(), want); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the watch never printed %q:\n%s%s", want, out.String(), stderr.String())
			}
		}
	}
	waitFor("g=1;")
	add("running", "try two")
	add("wait", "g=2;")
	if err := store.DropRepeatedWaitEvents(t.Context(), jobID, "wait", "g=1;", "running"); err != nil {
		t.Fatal(err)
	}
	waitFor("try two")
	waitFor("g=2;")
	store.Close()
	settleWatchedJob(t, home, jobID)
	if code := <-done; code != 0 {
		t.Fatalf("watch exit = %d, stderr = %s", code, stderr.String())
	}
	if n := strings.Count(out.String(), "try one"); n != 1 {
		t.Fatalf("the first try was printed %d times:\n%s", n, out.String())
	}
}
