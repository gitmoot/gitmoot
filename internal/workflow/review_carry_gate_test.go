package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/reviewcarry"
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
		{"a neutral check the rollup buckets as pass", []github.PullRequestCheck{{Name: "ci", Bucket: "pass", State: "NEUTRAL"}}},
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

// compareHookGitHub runs hook when the gate compares the head with its base,
// after the review gate and before the merge.
type compareHookGitHub struct {
	*fakeMergeGateGitHub
	hook func()
}

func (h compareHookGitHub) CompareCommits(ctx context.Context, repo github.Repository, base, head string) (github.CompareResult, error) {
	h.hook()
	return h.fakeMergeGateGitHub.CompareCommits(ctx, repo, base, head)
}

// A carried verdict decides only while the head has no review of its own. A
// review of the head queued while the gate proves the carry, or after the
// review gate passed and before the merge, stops the merge: it decides.
func TestGateDoesNotMergeACarryPastAReviewQueuedAtTheHead(t *testing.T) {
	queueReviewOfHead := func(t *testing.T, store *db.Store) {
		seed1799Review(t, store, "review-pr7-head", "audit", JobQueued, JobPayload{
			Repo: lowRiskTestRepo, Branch: "task-7", PullRequest: 7, HeadSHA: sharedCommitHead,
			TaskID: "task-7", ReviewRound: "review-3",
		})
	}
	t.Run("during the carry proof", func(t *testing.T) {
		store, gh, gate, request, _ := carryGateFixture(t)
		gate.ReviewCarry = func(ctx context.Context, repo string, pr int, prev, head, base string) (reviewcarry.Evidence, error) {
			queueReviewOfHead(t, store)
			return reviewcarry.Evidence{Prev: prev, Head: head, Base: base, DiffID: "d", Merges: []string{head}}, nil
		}
		decision, err := gate.Evaluate(context.Background(), request)
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if decision.Merged || len(gh.merges) != 0 {
			t.Fatalf("decision = %+v (reason %q); merged on a carry past a queued review of the head", decision, decision.Reason.Render())
		}
		// The review gate itself refuses, on the snapshot it decides from,
		// before CI is read; the merge-boundary re-check is a second line.
		if gh.checkCalls != 0 {
			t.Fatalf("CI was read %d time(s): the review gate let a carry past a queued review of the head", gh.checkCalls)
		}
	})
	t.Run("before the merge", func(t *testing.T) {
		store, gh, gate, request, _ := carryGateFixture(t)
		queued := false
		gate.GitHub = compareHookGitHub{fakeMergeGateGitHub: gh, hook: func() {
			if !queued {
				queued = true
				queueReviewOfHead(t, store)
			}
		}}
		decision, err := gate.Evaluate(context.Background(), request)
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if !queued {
			t.Fatal("the gate never compared the head with its base")
		}
		if decision.Merged || len(gh.merges) != 0 {
			t.Fatalf("decision = %+v (reason %q); merged on a carry past a queued review of the head", decision, decision.Reason.Render())
		}
	})
}

func TestCarryCIAdmissible(t *testing.T) {
	pass := github.PullRequestCheck{Name: "ci", Bucket: "pass", State: "SUCCESS"}
	statuses := func(items ...github.CommitStatus) github.CombinedStatus {
		return github.CombinedStatus{Statuses: items}
	}
	for _, tc := range []struct {
		name   string
		status github.CombinedStatus
		checks []github.PullRequestCheck
		want   bool
	}{
		{"a passed check", github.CombinedStatus{}, []github.PullRequestCheck{pass}, true},
		{"a running check", github.CombinedStatus{}, []github.PullRequestCheck{{Name: "ci", Bucket: "pending"}}, true},
		{"a successful external status", statuses(github.CommitStatus{Context: "ci/ext", State: "success"}), nil, true},
		{"a pending external status", statuses(github.CommitStatus{Context: "ci/ext", State: "pending"}), nil, true},
		{"no CI", github.CombinedStatus{}, nil, false},
		{"gitmoot's own status only", statuses(github.CommitStatus{Context: GitmootMergeGateContext, State: "success"}), []github.PullRequestCheck{{Name: GitmootMergeGateContext, Bucket: "pass"}}, false},
		{"skipped only", github.CombinedStatus{}, []github.PullRequestCheck{{Name: "ci", Bucket: "skipping"}}, false},
		{"neutral only, bucketed as pass", github.CombinedStatus{}, []github.PullRequestCheck{{Name: "ci", Bucket: "pass", State: "NEUTRAL"}}, false},
		{"a failure beside a pass", github.CombinedStatus{}, []github.PullRequestCheck{pass, {Name: "lint", Bucket: "fail"}}, false},
		{"a cancelled check", github.CombinedStatus{}, []github.PullRequestCheck{pass, {Name: "lint", Bucket: "cancel"}}, false},
		{"a failed external status beside a pass", statuses(github.CommitStatus{Context: "ci/ext", State: "failure"}), []github.PullRequestCheck{pass}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CarryCIAdmissible(tc.status, tc.checks); got != tc.want {
				t.Fatalf("CarryCIAdmissible = %v, want %v", got, tc.want)
			}
		})
	}
}
