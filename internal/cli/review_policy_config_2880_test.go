package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/reviewseverity"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #2880: every reader of a repository's review policy reads the config of the
// store it serves. A raw --home that also holds a config.toml directly under
// it, a file the store never opens, must not change any reader's answer: the
// guess that preferred it let the single-repo daemon and the result comment
// fold a verdict by one policy while the store's own readers used another.
func TestEveryReviewPolicyReaderReadsTheStoresConfig(t *testing.T) {
	const repo = "owner/repo"
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(paths.Home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte("[review]\nblocking_severity = \"P1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, config.ConfigName), []byte("[review]\nblocking_severity = \"P3\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store := daemonWorkerStore(t)

	readers := map[string]func() string{
		// runDaemon's single-repo engine, built from the raw --home.
		"single-repo daemon": func() string {
			var engine workflow.Engine
			applyReviewPolicy(&engine, storeConfigFile(home))
			return engine.ReviewBlockingSeverity(repo)
		},
		// The registered-repo and local-dispatch engines, built from the root.
		"workflow engine": func() string {
			return daemonWorkflowEngine(store, nil, t.TempDir(), paths.Home).ReviewBlockingSeverity(repo)
		},
		"result comment": func() string {
			worker := jobWorker{Store: store, ConfigHome: home}
			return worker.reviewBlockingSeverityForComment(db.Job{Type: "review"}, workflow.JobPayload{Repo: repo})
		},
		"stalled sweep": func() string {
			return newPRStalledEnv(ctx, store, paths.Home, &fakeStalledGitHub{}).blockingSeverity(repo)
		},
	}
	for name, read := range readers {
		if got := read(); got != reviewseverity.P1 {
			t.Errorf("%s reads blocking severity %q, want the store config's %q", name, got, reviewseverity.P1)
		}
	}
}
