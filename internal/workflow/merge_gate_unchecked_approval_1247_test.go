package workflow

import (
	"context"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
)

// #1247: an approval that ran no check carried a stamp for the current head and
// nothing else, and the gate merged on it.
func TestPolicyMergeGateRefusesAnApprovalThatRanNoCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tests []string
		want  bool
	}{
		{"empty list", []string{}, false},
		{"only says what could not run", []string{"could not run go test ./...", "cargo test -> could not run, no network"}, false},
		{"tool missing", []string{"go test ./... -> bash: go: command not found"}, false},
		{"only CI ran it", []string{"CI-verified: go test ./... -> pass"}, false},
		{"one check ran beside a missing tool", []string{"cargo build ./x -> cargo: command not found", "go test ./... -> ok"}, true},
		{"skipped here", []string{"cargo test -> skipped; passed in CI"}, false},
		{"skipped here with path", []string{"go test ./... -> skipped; passed in CI"}, false},
		{"skipped here in brackets", []string{"go test ./... -> (skipped; passed in CI)"}, false},
		{"passed only in CI", []string{"go test ./... -> passed (in CI)"}, false},
		{"passed only in CI, named more closely", []string{"go test ./... -> passed in exact-head CI"}, false},
		{"passed only in CI, after a semicolon", []string{"go test ./internal/x -> passed; in CI"}, false},
		{"passed only in CI, after a full stop", []string{"go test ./internal/x -> ok. In green exact-head CI."}, false},
		{"passed only in CI, after a colon", []string{"go test ./internal/x -> passed: in CI"}, false},
		{"passed only in CI, named in several words", []string{"go test ./... -> passed on the GitHub Actions CI"}, false},
		{"passed only in host-fetched CI", []string{"go test ./internal/x -> passed in host-fetched exact-head CI"}, false},
		{"passed only in green CI", []string{"go test ./internal/x -> passed in a green exact head CI"}, false},
		{"passed only in hosted CI", []string{"go test ./internal/x -> passed in GitHub-hosted CI"}, false},
		{"passed here on a named system", []string{"go test ./internal/x -> passed on linux; CI also green"}, true},
		{"passed here and in CI", []string{"go test ./internal/x -> passed on linux and in CI"}, true},
		{"passed here in some time and CI", []string{"go test ./internal/x -> ok in 12s and CI green"}, true},
		{"passed here, a sentence on CI", []string{"go test ./internal/x -> exit 0. CI also green"}, true},
		{"passed here, a sentence on hosted CI", []string{"go test ./internal/x -> ok. On GitHub-hosted CI it also passed."}, true},
		{"passed here, a clause on hosted CI", []string{"go test ./internal/x -> ok; on GitHub-hosted CI it also passed"}, true},
		{"passed here with a trailing remark", []string{"go test ./internal/x -> ok; -race unavailable, runs in CI"}, true},
		{"passed here with a remark in brackets", []string{"go test ./internal/x -> 12 passed (CI also green)"}, true},
		{"cannot run here", []string{"cargo test -> cannot run here; ok in CI"}, false},
		{"needs another system", []string{"xcodebuild test -> requires macOS; CI success"}, false},
		{"command without a path", []string{"cargo test -> 129 passed"}, true},
		{"skipped tests beside passed ones", []string{"cargo test -> 129 passed, 2 skipped"}, true},
		{"never as a flag value", []string{"cargo nextest run --color never -> 129 passed"}, true},
		{"no failures", []string{"pytest -q -> 42 tests, 0 failures"}, true},
		{"no warnings", []string{"cargo clippy -> no warnings"}, true},
	} {
		// The gate accepts a review stamped with the head on one path, and an
		// integration-worktree review, which carries no head, on another.
		for _, path := range []string{"stamped head", "integration worktree"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				ctx := context.Background()
				store, _, gate, base := partGateFixture(t)
				base.Result = &AgentResult{Decision: "approved", Summary: "whole head reviewed", TestsRun: tc.tests, Evidence: EvidenceStaticOnly, EvidenceDeclared: true}
				if path == "integration worktree" {
					base.HeadSHA, base.DelegationID, base.WorktreePath = "", "review", t.TempDir()
				}
				insertIndependentMergeGateReview(t, store, db.Job{ID: "review-1", Agent: "reviewer", Type: "review"}, base)

				decision, err := gate.Evaluate(ctx, MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 9, TaskID: "task-9"})
				if err != nil {
					t.Fatalf("Evaluate: %v", err)
				}
				if decision.Merged != tc.want {
					t.Fatalf("merged = %v (%s), want %v", decision.Merged, decision.Reason.Render(), tc.want)
				}
				if reason := decision.Reason.Render(); !tc.want && (!strings.Contains(reason, "review-1") || !strings.Contains(reason, "names no check that ran")) {
					t.Fatalf("reason = %q, want the run and what it lacks", reason)
				}
			})
		}
	}
}

// A self-approval refuses the head even when it ran nothing and an independent
// approval that did run a check is there too.
func TestPolicyMergeGateSelfApprovalWithoutACheckStillBlocks(t *testing.T) {
	ctx := context.Background()
	store, _, gate, base := partGateFixture(t)
	base.Result = &AgentResult{Decision: "approved", Summary: "whole head reviewed"}
	insertIndependentMergeGateReview(t, store, db.Job{ID: "review-1", Agent: "reviewer", Type: "review"}, base)
	implement, err := store.GetJob(ctx, "review-1-implement-author")
	if err != nil {
		t.Fatal(err)
	}
	self := base
	self.Result = &AgentResult{Decision: "approved", Summary: "mine is fine", TestsRun: []string{}}
	insertCompletedJob(t, store, db.Job{ID: "review-self", Agent: implement.Agent, Type: "review"}, self)

	decision, err := gate.Evaluate(ctx, MergeRequest{Repo: "gitmoot/gitmoot", PullRequest: 9, TaskID: "task-9"})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if reason := decision.Reason.Render(); decision.Merged || !strings.Contains(reason, "implementing agent") {
		t.Fatalf("merged = %v (%s), want the self-approval refusal", decision.Merged, reason)
	}
}
