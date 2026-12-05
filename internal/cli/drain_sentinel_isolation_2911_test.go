package cli

import (
	"io"
	"testing"
)

// A worker built without a home (every poolSchedulerWorker, and most test
// workers) must not watch the operator's real drain sentinel: the live daemon
// is drained on every deploy, and such tests then saw no dispatch at all
// (#2911, TestSessionJobFullChainE2E failing only during a deploy).
func TestTestWorkersNeverWatchTheOperatorsDrainSentinel2911(t *testing.T) {
	if operatorGitmootHome == "" {
		t.Fatal("cannot resolve the operator's home, so this guard cannot run; UserHomeDir failed at package init")
	}
	worker := defaultJobWorker(openCLIJobStore(t, t.TempDir()), io.Discard)
	if worker.DrainSentinelPath == "" {
		t.Fatal("worker carries no sentinel path; the guard is inert")
	}
	if pathIsUnder(worker.DrainSentinelPath, operatorGitmootHome) {
		t.Fatalf("test worker watches %q, inside the operator's %q", worker.DrainSentinelPath, operatorGitmootHome)
	}
}
