package workflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
)

// carryGateFixture is PR #7 reviewed last at sharedCommitOther (approved) and
// now at sharedCommitHead, a clean merge of main the carry check accepts. An
// earlier review of PR #7 objected at sharedCommitRejected, which the pull
// request still carries; the approval at sharedCommitOther answered it.
func carryGateFixture(t *testing.T) (*db.Store, *fakeMergeGateGitHub, PolicyMergeGate, MergeRequest, *[]carryCall) {
	t.Helper()
	store := openEngineStore(t)
	insertSharedCommitVerdict(t, store, "review-pr7-objection", 7, sharedCommitRejected, "changes_requested", "2026-11-25 09:00:00")
	insertIndependentMergeGateReview(t, store, db.Job{ID: "review-pr7-prev", Agent: "audit", Type: "review"}, JobPayload{
		Repo: lowRiskTestRepo, Branch: "task-7", PullRequest: 7, HeadSHA: sharedCommitOther,
		TaskID: "task-7", ReviewRound: "review-2",
		Result: &AgentResult{Decision: "approved", Summary: "ready"},
	})
	setMergeGateJobRecordedTimes(t, store, "review-pr7-prev", "2026-11-25 10:13:12", "2026-11-25 10:23:23")
	mergeable := true
	gh := &fakeMergeGateGitHub{
		pr: github.PullRequest{
			Number: 7, State: "open", HeadRef: "task-7", BaseRef: "main",
			BaseSHA: sharedCommitBase, HeadSHA: sharedCommitHead, Mergeable: &mergeable,
		},
		status:      github.CombinedStatus{State: "success"},
		checks:      []github.PullRequestCheck{{Name: "ci", Bucket: "pass", State: "SUCCESS"}},
		mergeResult: github.MergeResult{Merged: true, SHA: "merge123"},
		commits:     []string{sharedCommitRejected, sharedCommitOther, sharedCommitHead},
	}
	var calls []carryCall
	gate := PolicyMergeGate{
		AutoMerge: true, Store: store, GitHub: gh,
		Git: &fakeMergeGateGit{clean: true}, CheckoutPath: t.TempDir(),
		ReviewCarry: fakeCarry(nil, &calls),
	}
	request := MergeRequest{Repo: lowRiskTestRepo, PullRequest: 7, TaskID: "task-7", Reviewer: "audit"}
	return store, gh, gate, request, &calls
}

// #2853: the merging pull request's own objection at a commit it carries is
// judged at the head its verdicts were carried from, as the review gate judged
// it: the approval there answers it, so the carried head merges.
func TestGateJudgesOwnObjectionsAtTheCarriedHead(t *testing.T) {
	_, gh, gate, request, calls := carryGateFixture(t)
	decision, err := gate.Evaluate(context.Background(), request)
	assertSharedCommitMerged(t, decision, err, gh)
	if len(*calls) == 0 || (*calls)[0].prev != sharedCommitOther || (*calls)[0].head != sharedCommitHead {
		t.Fatalf("carry checks = %+v, want one from %s to %s", *calls, sharedCommitOther, sharedCommitHead)
	}
}

// A carried verdict needs external CI that ran and passed at the head: a
// head whose only checks were skipped, or that still reports no external CI
// after every wait for it, does not merge on it, and gitmoot stamps no
// gitmoot/ci success for it.
func TestGateRefusesACarryWithoutCIThatRan(t *testing.T) {
	for _, tc := range []struct {
		name   string
		checks []github.PullRequestCheck
	}{
		{"skipped checks only", []github.PullRequestCheck{{Name: "ci", Bucket: "skipping", State: "SKIPPED"}}},
		{"no external CI", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, gh, gate, request, _ := carryGateFixture(t)
			gh.checks, gh.noChecks = tc.checks, tc.checks == nil
			now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
			gate.Clock = func() time.Time { return now }
			// The second evaluation is past the no-CI grace and the wait for
			// CI to be created, where an ordinary no-CI head is stamped.
			for range 2 {
				decision, err := gate.Evaluate(context.Background(), request)
				if err != nil {
					t.Fatalf("Evaluate: %v", err)
				}
				if decision.Merged || len(gh.merges) != 0 {
					t.Fatalf("decision = %+v (reason %q); a carried verdict merged without CI that ran", decision, decision.Reason.Render())
				}
				now = now.Add(48 * time.Hour)
			}
			for _, status := range gh.statuses {
				if status.Context == GitmootMergeGateContext && status.State == "success" {
					t.Fatalf("statuses = %+v; gitmoot/ci was stamped for a carried verdict", gh.statuses)
				}
			}
		})
	}
}

func TestCarryCIAdmissible(t *testing.T) {
	pass := github.PullRequestCheck{Name: "ci", Bucket: "pass"}
	for _, tc := range []struct {
		name   string
		checks []github.PullRequestCheck
		want   bool
	}{
		{"a passed check", []github.PullRequestCheck{pass}, true},
		{"a running check", []github.PullRequestCheck{{Name: "ci", Bucket: "pending"}}, true},
		{"no checks", nil, false},
		{"gitmoot's own status only", []github.PullRequestCheck{{Name: GitmootMergeGateContext, Bucket: "pass"}}, false},
		{"skipped only", []github.PullRequestCheck{{Name: "ci", Bucket: "skipping"}}, false},
		{"a failure beside a pass", []github.PullRequestCheck{pass, {Name: "lint", Bucket: "fail"}}, false},
		{"a cancelled check", []github.PullRequestCheck{pass, {Name: "lint", Bucket: "cancel"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CarryCIAdmissible(tc.checks); got != tc.want {
				t.Fatalf("CarryCIAdmissible(%s) = %v, want %v", strings.TrimSpace(tc.name), got, tc.want)
			}
		})
	}
}
