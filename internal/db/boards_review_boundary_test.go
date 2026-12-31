package db_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	be "github.com/gitmoot/gitmoot/internal/boardevidence"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	boundaryRepo = "demo/repo"
	boundaryHead = "0123456789abcdef0123456789abcdef01234567"
)

// boundaryMerge is the whole second of the merge; row times are offsets.
var boundaryMerge = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

type boundaryReview struct {
	id, agent, round, decision string
	state                      string // empty is succeeded
	created, done              time.Duration
	undated                    bool          // no succeeded event
	kind                       string        // of the last event; empty is state
	prior                      string        // state before that event, if any
	priorAt                    time.Duration // when it entered it
	priorUndated               bool
}

type boundaryCase struct {
	name     string
	open     bool          // no merge is asserted
	fraction time.Duration // of the merge second
	reviews  []boundaryReview
	want     string // the cited review
}

// checkBoundary reads the reviews of one train member through the production
// selector and compares the approval that the board then shows as current.
func checkBoundary(t *testing.T, cases []boundaryCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := dbtest.Open(t, filepath.Join(t.TempDir(), "board.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			raw, err := sql.Open("sqlite", store.DatabasePath())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = raw.Close() })
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := raw.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			stamp := func(offset time.Duration) string { return boundaryMerge.Add(offset).Format(time.DateTime) }
			insert := func(kind string, r boundaryReview) {
				t.Helper()
				if r.state == "" {
					r.state = "succeeded"
				}
				payload := workflow.JobPayload{Repo: boundaryRepo, PullRequest: 7, HeadSHA: boundaryHead, ReviewRound: r.round}
				if r.decision != "" {
					payload.Result = &workflow.AgentResult{Decision: r.decision, TestsRun: []string{"go test ./internal/db"}}
				}
				if r.decision == "changes_requested" {
					payload.Result.Severity = "P1"
				}
				encoded, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				if r.kind == "" {
					r.kind = r.state
				}
				events := []db.JobEvent{{Kind: r.kind, Message: "synthetic"}}
				if r.prior != "" {
					events = []db.JobEvent{{Kind: r.prior, Message: "synthetic"}, events[0]}
				}
				if err := store.CreateJobWithEvent(ctx, db.Job{ID: r.id, Agent: r.agent, Type: kind, State: r.state, Payload: string(encoded)},
					events[0], events[1:]...); err != nil {
					t.Fatal(err)
				}
				exec(`UPDATE jobs SET created_at=?, updated_at=? WHERE id=?`, stamp(r.created), stamp(max(r.created, r.done)), r.id)
				if r.undated {
					exec(`DELETE FROM job_events WHERE job_id=? AND kind='succeeded'`, r.id)
				} else {
					exec(`UPDATE job_events SET created_at=? WHERE job_id=?`, stamp(r.done), r.id)
				}
				if r.prior != "" {
					at := stamp(r.priorAt)
					if r.priorUndated {
						at = ""
					}
					exec(`UPDATE job_events SET created_at=? WHERE job_id=? AND kind=?`, at, r.id, r.prior)
				}
			}
			insert("implement", boundaryReview{id: "build", agent: "author", decision: "implemented", created: -2 * time.Hour, done: -time.Hour})
			for _, r := range tc.reviews {
				insert("review", r)
			}

			store.SetBoardPolicy(func(context.Context, string) (db.BoardPolicy, error) {
				return db.BoardPolicy{Mode: db.BoardModeShadow, Activation: 1, Attempt: "r1", Owner: "lead", LocalRole: "lead",
					Members: []string{"lead"}, RosterSource: "opt-in", InScope: func(role string) bool { return role == "lead" }}, nil
			})
			lead, err := store.AuthenticateLocalBoard(ctx, boundaryRepo)
			if err != nil {
				t.Fatal(err)
			}
			const workflowPath = ".github/workflows/ci.yml"
			base, train, start := strings.Repeat("a", 40), strings.Repeat("d", 40), boundaryMerge.Add(-3*time.Hour)
			b, err := store.OpenBoard(ctx, lead, db.BoardOpen{OperationID: "open", Project: boundaryRepo, Attempt: "r1", Revision: train,
				AssignmentBlock: "trial", Scopes: []string{"api"}, Members: []db.BoardMemberInput{{Role: "lead", Scopes: []string{"api"}}},
				ExpiresAt: start.Add(24 * time.Hour)}, start)
			if err != nil {
				t.Fatal(err)
			}
			target := be.Target{Project: boundaryRepo, Attempt: "r1", Epoch: b.Ref.Epoch, Revision: train}
			blob := map[string]string{workflowPath: strings.Repeat("e", 40)}
			cut := be.Snapshot{Target: target, Position: 1, Complete: true, Train: be.TrainHistory{
				Source: be.TrainSource{Delivery: "delivery", Roster: "controller", CI: "ci", Git: "git", MainRef: "refs/heads/main",
					Workflow: workflowPath, Event: "push", AppID: 15368, Required: []string{"test"}},
				Bindings: []be.TrainBinding{{Producer: "delivery", ID: "binding", Seq: 1, Target: target, Release: "rel", Train: train}},
				Snapshots: []be.TrainSnapshot{{Producer: "controller", ID: "roster", Schema: 1, Repo: boundaryRepo, Release: "rel", Seq: 1,
					Base: base, Train: train, Members: []be.TrainMember{{PR: 7, Head: boundaryHead}}, State: "open", Run: 111, Attempt: 1, At: start}},
				Runs: []be.TrainRun{{Producer: "ci", Repo: boundaryRepo, Run: 111, Attempt: 1, Workflow: workflowPath, Event: "push", Head: train,
					Status: "completed", Conclusion: "success", CompletedAt: start,
					Checks: []be.TrainCheck{{Name: "test", AppID: 15368, Head: train, Conclusion: "success"}}}},
				Main:  []be.TrainMain{{Producer: "git", ID: "tip", Seq: 1, Repo: boundaryRepo, Ref: "refs/heads/main", Tip: base, At: start}},
				Bases: []be.TrainBase{{Producer: "git", Repo: boundaryRepo, Train: train, Main: 1}},
				Commits: []be.TrainCommit{{Producer: "git", Commit: base, Workflows: blob},
					{Producer: "git", Commit: train, Parents: []string{base, boundaryHead}, Workflows: blob}},
			}}
			if !tc.open {
				cut.Pulls = []be.Pull{{Repo: boundaryRepo, PR: github.PullRequest{Number: 7, State: "closed", Merged: true, HeadSHA: boundaryHead,
					MergeSHA: train, MergedAt: boundaryMerge.Add(tc.fraction).Format(time.RFC3339Nano)}}}
			}
			store.SetBoardEvidenceReader(func(context.Context, *sql.Tx, be.Target, int64) (be.Snapshot, error) { return cut, nil }, workflow.BoardApproval)

			now := boundaryMerge.Add(time.Hour)
			if complete, err := store.ReconcileBoardEvidence(ctx, b.Ref, now); err != nil || !complete {
				t.Fatalf("reconcile: complete=%t, %v", complete, err)
			}
			page, err := store.BoardCurrent(ctx, lead, db.BoardRead{Ref: b.Ref}, now)
			if err != nil {
				t.Fatal(err)
			}
			got, merged := "", false
			for _, c := range page.Items {
				switch c.Outcome {
				case "approved":
					got = c.SourceID
				case "merged":
					merged = true
				}
			}
			if merged == tc.open {
				t.Fatalf("merge shown=%t with open=%t", merged, tc.open)
			}
			if got != tc.want {
				t.Fatalf("cited approval %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBoardReviewUndatedVerdictLeavesObjection(t *testing.T) {
	objection := boundaryReview{id: "objection", agent: "strict", round: "review-1", decision: "changes_requested", created: -40 * time.Minute, done: -30 * time.Minute}
	undated := boundaryReview{id: "undated", agent: "strict", round: "review-2", decision: "approved", created: -20 * time.Minute, undated: true}
	independent := boundaryReview{id: "independent", agent: "reviewer", decision: "approved", created: -10 * time.Minute, done: -5 * time.Minute}
	dated := undated
	dated.id, dated.undated, dated.done = "dated", false, -15*time.Minute
	undatedObjection := objection
	undatedObjection.undated = true
	checkBoundary(t, []boundaryCase{
		{name: "merged", reviews: []boundaryReview{objection, undated, independent}},
		{name: "still open", open: true, reviews: []boundaryReview{objection, undated, independent}},
		{name: "both undated", reviews: []boundaryReview{undatedObjection, undated, independent}},
		{name: "undated objection", reviews: []boundaryReview{undatedObjection, independent}},
		{name: "undated approval alone", reviews: []boundaryReview{undated}},
		{name: "nothing to clear", reviews: []boundaryReview{undated, independent}, want: "independent"},
		{name: "dated withdrawal", reviews: []boundaryReview{objection, dated, independent}, want: "independent"},
	})
}

func TestBoardReviewMergeSecondIsAmbiguous(t *testing.T) {
	const half = 500 * time.Millisecond
	objection := boundaryReview{id: "objection", agent: "strict", round: "review-1", decision: "changes_requested", created: -40 * time.Minute, done: -30 * time.Minute}
	independent := boundaryReview{id: "independent", agent: "reviewer", decision: "approved", created: -10 * time.Minute, done: -time.Second}
	atMerge := func(r boundaryReview) boundaryReview {
		r.done = 0
		return r
	}
	withdrawal := boundaryReview{id: "withdrawal", agent: "strict", round: "review-2", decision: "approved", created: -20 * time.Minute}
	reversed := independent
	reversed.created, reversed.done = 5*time.Minute, -5*time.Minute
	checkBoundary(t, []boundaryCase{
		{name: "second before", fraction: half, reviews: []boundaryReview{independent}, want: "independent"},
		{name: "approval", fraction: half, reviews: []boundaryReview{atMerge(independent)}},
		{name: "withdrawal", fraction: half, reviews: []boundaryReview{objection, withdrawal, independent}},
		{name: "objection", reviews: []boundaryReview{atMerge(objection), independent}},
		{name: "completed before it was requested", reviews: []boundaryReview{reversed}},
	})
}

// A request that was outstanding at the merge stays so, whatever became of it
// afterwards. Otherwise a later event would create a pre-merge approval.
func TestBoardReviewOutstandingAtMergeStaysOutstanding(t *testing.T) {
	independent := boundaryReview{id: "independent", agent: "reviewer", decision: "approved", created: -10 * time.Minute, done: -5 * time.Minute}
	with := func(r boundaryReview) []boundaryReview {
		r.id, r.agent, r.created = "request", "strict", -20*time.Minute
		return []boundaryReview{independent, r}
	}
	checkBoundary(t, []boundaryCase{
		{name: "still queued", reviews: with(boundaryReview{state: "queued", done: -20 * time.Minute})},
		{name: "approved after", reviews: with(boundaryReview{decision: "approved", done: time.Minute, prior: "queued", priorAt: -20 * time.Minute})},
		{name: "approved in the merge second", reviews: with(boundaryReview{decision: "approved", prior: "running", priorAt: -time.Minute})},
		{name: "objected after", reviews: with(boundaryReview{decision: "changes_requested", done: time.Minute})},
		{name: "cancelled after", reviews: with(boundaryReview{state: "cancelled", done: time.Minute, prior: "running", priorAt: -time.Minute})},
		{name: "swept after", reviews: with(boundaryReview{state: "cancelled", kind: "superseded_pr_closed", done: time.Minute, prior: "queued", priorAt: -20 * time.Minute})},
		{name: "swept before", reviews: with(boundaryReview{state: "cancelled", kind: "superseded_stale_head", done: -time.Minute}), want: "independent"},
		{name: "retried after a cancellation", reviews: with(boundaryReview{state: "queued", kind: "retry_queued", done: time.Minute, prior: "cancelled", priorAt: -time.Minute}), want: "independent"},
		{name: "retried after undated cancellation", reviews: with(boundaryReview{state: "queued", kind: "retry_queued", done: time.Minute, prior: "cancelled", priorUndated: true})},
		{name: "retried after undated sweep", reviews: with(boundaryReview{state: "queued", kind: "retry_queued", done: time.Minute, prior: "superseded_pr_closed", priorUndated: true})},
		{name: "cancelled before creation", reviews: with(boundaryReview{state: "cancelled", done: -time.Hour})},
		{name: "retried before the merge", reviews: with(boundaryReview{state: "cancelled", done: time.Minute, prior: "retry_queued", priorAt: -time.Minute})},
	})
}

// Verdicts without a round are ordered by their terminal events. The listed
// order is the event order; all verdicts share one recorded second.
func TestBoardReviewRoundlessVerdictsFollowEventOrder(t *testing.T) {
	const done = -5 * time.Minute
	first, second := -20*time.Minute, -10*time.Minute
	verdict := func(id, decision string, created time.Duration) boundaryReview {
		return boundaryReview{id: id, agent: "strict", decision: decision, created: created, done: done}
	}
	checkBoundary(t, []boundaryCase{
		{name: "objection last", reviews: []boundaryReview{verdict("approval", "approved", second), verdict("objection", "changes_requested", first)}},
		{name: "approval last", reviews: []boundaryReview{verdict("objection", "changes_requested", second), verdict("approval", "approved", first)}, want: "approval"},
		{name: "still open", open: true, reviews: []boundaryReview{verdict("approval", "approved", second), verdict("objection", "changes_requested", first)}},
	})
}

func TestBoardReviewRequestAfterMergeCannotVeto(t *testing.T) {
	independent := boundaryReview{id: "independent", agent: "reviewer", decision: "approved", created: -10 * time.Minute, done: -5 * time.Minute}
	request := func(state string, created time.Duration) []boundaryReview {
		return []boundaryReview{independent, {id: "request", agent: "strict", state: state, created: created, done: created}}
	}
	checkBoundary(t, []boundaryCase{
		{name: "queued", reviews: request("queued", time.Minute), want: "independent"},
		{name: "running", reviews: request("running", time.Minute), want: "independent"},
		{name: "failed", reviews: request("failed", time.Minute), want: "independent"},
		{name: "objected", reviews: []boundaryReview{independent, {id: "request", agent: "strict", decision: "changes_requested",
			created: time.Minute, done: 2 * time.Minute}}, want: "independent"},
		{name: "requested before", reviews: request("queued", -time.Minute)},
		{name: "requested in the merge second", reviews: request("queued", 0)},
	})
}
