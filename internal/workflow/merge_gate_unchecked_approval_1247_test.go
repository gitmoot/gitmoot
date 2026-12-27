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
		{"command without a path", []string{"cargo test -> 129 passed"}, true},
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
