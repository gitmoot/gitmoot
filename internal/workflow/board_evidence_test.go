package workflow

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	be "github.com/gitmoot/gitmoot/internal/boardevidence"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
)

func TestBoardApprovalRequiresIndependentWholeHead(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*db.Job, *JobPayload, *JobPayload)
		want string
	}{
		{"tested", nil, "verdict"},
		{"self", func(j *db.Job, _, _ *JobPayload) { j.Agent = "author" }, ""},
		{"other head", func(_ *db.Job, r, _ *JobPayload) { r.HeadSHA = approvalOther }, ""},
		{"unknown author at head", func(_ *db.Job, _, i *JobPayload) { i.HeadSHA = approvalOther }, ""},
		{"unrun", func(_ *db.Job, r, _ *JobPayload) { r.Result.TestsRun = []string{"could not run go test ./..."} }, ""},
		{"part", func(_ *db.Job, r, _ *JobPayload) { r.ReviewPart = "api" }, ""},
		{"post-merge", func(_ *db.Job, r, _ *JobPayload) { r.PostMergeReview = true }, ""},
		{"other purpose", func(_ *db.Job, r, _ *JobPayload) { r.ReviewPurpose = "diagnose" }, ""},
		{"outside claim", func(j *db.Job, _, _ *JobPayload) { j.ExternallyDriven = true }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := db.Job{ID: "verdict", Agent: "tester", Type: "review", State: "succeeded"}
			i := JobPayload{Repo: "demo/repo", PullRequest: 1, HeadSHA: approvalHead, Result: &AgentResult{Decision: "implemented"}}
			r := i
			r.Result = &AgentResult{Decision: "approved", TestsRun: []string{"go test ./internal/db"}}
			if tc.edit != nil {
				tc.edit(&j, &r, &i)
			}
			var err error
			if j.Payload, err = marshalPayload(r); err != nil {
				t.Fatal(err)
			}
			payload, err := marshalPayload(i)
			if err != nil {
				t.Fatal(err)
			}
			jobs := []db.Job{j, {ID: "build", Agent: "author", Type: "implement", State: "succeeded", Payload: payload}}
			if got := BoardApproval(jobs, "demo/repo", 1, approvalHead, "P2"); got != tc.want {
				t.Fatalf("approval %q, want %q", got, tc.want)
			}
		})
	}
}

// A job that skipped the work also succeeds. It names no author of the head,
// so nothing shows that the reviewer is independent of one.
func TestBoardApprovalRequiresImplementedOutcome(t *testing.T) {
	for decision, want := range map[string]string{"implemented": "verdict", "skipped": "", "": ""} {
		jobs := approvalJobs(t, []approvalRow{
			{"build", "author", "succeeded", approvalHead, decision, "", nil},
			{"verdict", "reviewer", "succeeded", approvalHead, "approved", "", []string{"go test ./internal/db"}},
		})
		jobs[0].Type = "implement"
		if got := BoardApproval(jobs, "gitmoot/gitmoot", 7, approvalHead, "P2"); got != want {
			t.Errorf("implementation %q: got witness %q, want %q", decision, got, want)
		}
	}
}

// Skipping the work does not make an agent an author of the head that another
// agent implemented. Any other outcome may have written part of it.
func TestBoardApprovalSkippedImplementerIsIndependent(t *testing.T) {
	for decision, want := range map[string]string{"skipped": "verdict", "implemented": "", "failed": "", "": ""} {
		jobs := approvalJobs(t, []approvalRow{
			{"build", "author", "succeeded", approvalHead, "implemented", "", nil},
			{"other", "reviewer", "succeeded", approvalHead, decision, "", nil},
			{"verdict", "reviewer", "succeeded", approvalHead, "approved", "", []string{"go test ./internal/db"}},
		})
		jobs[0].Type, jobs[1].Type = "implement", "implement"
		if got := BoardApproval(jobs, "gitmoot/gitmoot", 7, approvalHead, "P2"); got != want {
			t.Errorf("reviewer's own implementation %q: got witness %q, want %q", decision, got, want)
		}
	}
}

func TestBoardApprovalIgnoresOutsideRequest(t *testing.T) {
	payload := func(head string, result *AgentResult) string {
		t.Helper()
		raw, err := marshalPayload(JobPayload{Repo: "demo/repo", PullRequest: 1, HeadSHA: head, Result: result})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	jobs := []db.Job{
		{ID: "outside", Agent: "external", Type: "review", State: "queued", ExternallyDriven: true, Payload: payload(approvalOther, nil)},
		{ID: "review", Agent: "tester", Type: "review", State: "succeeded", Payload: payload(approvalHead, &AgentResult{Decision: "approved", TestsRun: []string{"go test ./internal/db"}})},
		{ID: "build", Agent: "author", Type: "implement", State: "succeeded", Payload: payload(approvalHead, &AgentResult{Decision: "implemented"})},
	}
	if got := BoardApproval(jobs, "demo/repo", 1, approvalHead, "P2"); got != "review" {
		t.Fatalf("unrelated outside request displaced tested approval: %q", got)
	}
}

func TestBoardApprovalSelectsIndependentWitness(t *testing.T) {
	tested := []string{"go test ./internal/db"}
	rows := []approvalRow{
		{"build", "author", "succeeded", approvalHead, "implemented", "", nil},
		{"self", "author", "succeeded", approvalHead, "approved", "", tested},
		{"independent", "reviewer", "succeeded", approvalHead, "approved", "", tested},
	}
	for _, decision := range []string{"approved", "changes_requested"} {
		rows[1].decision = decision
		jobs := approvalJobs(t, rows)
		jobs[0].Type = "implement"
		want := "independent"
		if decision == "changes_requested" {
			want = ""
		}
		for range 2 {
			if got := BoardApproval(jobs, "gitmoot/gitmoot", 7, approvalHead, "P2"); got != want {
				t.Fatalf("author %s: got witness %q, want %q", decision, got, want)
			}
			jobs[1], jobs[2] = jobs[2], jobs[1]
		}
	}
}

func TestBoardEvidenceExactRelease(t *testing.T) {
	ctx, store := context.Background(), openEngineStore(t)
	const repo, other, wf = "demo/repo", "demo/other", ".github/workflows/ci.yml"
	at := time.Now().UTC()
	store.SetBoardPolicy(func(context.Context, string) (db.BoardPolicy, error) {
		return db.BoardPolicy{Mode: db.BoardModeShadow, Activation: 1, Attempt: "r1", Owner: "lead", LocalRole: "lead",
			Members: []string{"lead"}, RosterSource: "opt-in", InScope: func(role string) bool { return role == "lead" }}, nil
	})
	p, err := store.AuthenticateLocalBoard(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	train, base := strings.Repeat("d", 40), strings.Repeat("a", 40)
	open := db.BoardOpen{OperationID: "open", Project: repo, Attempt: "r1", Revision: train, AssignmentBlock: "trial",
		Scopes: []string{"api"}, Members: []db.BoardMemberInput{{Role: "lead", Scopes: []string{"api"}}}, ExpiresAt: at.Add(time.Hour)}
	b, err := store.OpenBoard(ctx, p, open, at)
	if err != nil {
		t.Fatal(err)
	}
	target := be.Target{Project: repo, Attempt: "r1", Epoch: b.Ref.Epoch, Revision: train}
	blob := map[string]string{wf: strings.Repeat("e", 40)}
	run := be.TrainRun{Producer: "ci", Repo: repo, Run: 111, Attempt: 1, Workflow: wf, Event: "push", Head: train,
		Status: "completed", Conclusion: "failure", CompletedAt: at, Checks: []be.TrainCheck{{Name: "test", AppID: 15368, Head: train, Conclusion: "failure"}}}
	cut := be.Snapshot{Target: target, Position: 1, Complete: true, Train: be.TrainHistory{
		Source: be.TrainSource{Delivery: "delivery", Roster: "controller", CI: "ci", Git: "git", MainRef: "refs/heads/main", Workflow: wf,
			Event: "push", AppID: 15368, Required: []string{"test"}},
		Bindings: []be.TrainBinding{{Producer: "delivery", ID: "binding", Seq: 1, Target: target, Release: "rel", Train: train}},
		Snapshots: []be.TrainSnapshot{{Producer: "controller", ID: "roster", Schema: 1, Repo: repo, Release: "rel", Seq: 1, Base: base, Train: train,
			Members: []be.TrainMember{{PR: 7, Head: approvalHead}}, State: "open", Run: 111, Attempt: 1, At: at}},
		Runs: []be.TrainRun{run}, Main: []be.TrainMain{{Producer: "git", ID: "tip", Seq: 1, Repo: repo, Ref: "refs/heads/main", Tip: base, At: at}},
		Bases:   []be.TrainBase{{Producer: "git", Repo: repo, Train: train, Main: 1}},
		Commits: []be.TrainCommit{{Producer: "git", Commit: base, Workflows: blob}, {Producer: "git", Commit: train, Parents: []string{base, approvalHead}, Workflows: blob}},
	}}
	store.SetBoardEvidenceReader(func(context.Context, *sql.Tx, be.Target, int64) (be.Snapshot, error) { return cut, nil }, BoardApproval)
	now := at.Add(15 * time.Minute)
	check := func(want ...string) {
		t.Helper()
		if complete, err := store.ReconcileBoardEvidence(ctx, b.Ref, now); err != nil || !complete {
			t.Fatalf("snapshot: complete=%v %v", complete, err)
		}
		page, err := store.BoardCurrent(ctx, p, db.BoardRead{Ref: b.Ref}, now)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range page.Items {
			got = append(got, c.Outcome)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("current: %v, want %v", got, want)
		}
	}
	check("check_failed")
	retry := run
	retry.Attempt, retry.Conclusion, retry.CompletedAt = 2, "success", at.Add(time.Minute)
	retry.Checks = []be.TrainCheck{{Name: "test", AppID: 15368, Head: train, Conclusion: "success"}}
	cut.Position, cut.Train.Runs = 2, []be.TrainRun{retry, run, retry}
	pr := github.PullRequest{Number: 7, State: "closed", Merged: true, HeadSHA: approvalHead, MergeSHA: train, MergedAt: at.Add(5 * time.Minute).Format(time.RFC3339)}
	cut.Pulls = []be.Pull{{Repo: other, PR: pr}}
	approve := func(project string) {
		insertIndependentMergeGateReview(t, store, db.Job{ID: "review-" + project, Agent: "reviewer", Type: "review"},
			JobPayload{Repo: project, PullRequest: 7, HeadSHA: approvalHead, Result: &AgentResult{Decision: "approved", TestsRun: []string{"go test ./internal/db"}}})
	}
	approve(other)
	check("check_passed")
	approve("Demo/Repo")
	check("check_passed", "approved")
	cut.Position++
	pending := github.PullRequest{Number: 7, State: "open", HeadSHA: approvalHead}
	cut.Pulls = append(cut.Pulls, be.Pull{Repo: repo, PR: pending}, be.Pull{Repo: repo, PR: pr})
	check("check_passed", "approved", "merged")
	check("check_passed", "approved", "merged")
	page, err := store.BoardChanges(ctx, p, db.BoardRead{Ref: b.Ref}, now)
	if err != nil || len(page.Items) != 4 || page.Items[1].Replaces != page.Items[0].EventID || page.Items[0].RetiredBy != page.Items[1].Seq {
		t.Fatalf("history must contain exactly four linked events: %+v %v", page.Items, err)
	}
	cut.Position++
	cut.Pulls[1], cut.Pulls[2] = cut.Pulls[2], cut.Pulls[1]
	check("check_passed", "approved", "merged")
	cut.Position++
	// A correction to the merge boundary puts the otherwise valid review
	// after the merge. A new merge identity avoids rewriting its source.
	pr.MergeSHA, pr.MergedAt = base, at.Add(-time.Hour).Format(time.RFC3339)
	cut.Pulls = []be.Pull{{Repo: repo, PR: pr}}
	check("check_passed", "merged")
	// The otherwise eligible late verdict must not hide another reviewer's
	// timely approval, even with mixed casing in the recorded repository.
	insertIndependentMergeGateReview(t, store, db.Job{ID: "early", Agent: "second-reviewer", Type: "review"},
		JobPayload{Repo: repo, PullRequest: 7, HeadSHA: approvalHead, Result: &AgentResult{Decision: "approved", TestsRun: []string{"go test ./internal/db"}}})
	raw, err := sql.Open("sqlite", store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	early := at.Add(-2 * time.Hour).Format(time.DateTime)
	if _, err := raw.ExecContext(ctx, `UPDATE jobs SET created_at=? WHERE id='early'`, early); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `UPDATE job_events SET created_at=? WHERE job_id='early' AND kind='succeeded'`, early); err != nil {
		t.Fatal(err)
	}
	check("check_passed", "merged", "approved")
	cut.Position++
	conflict := pr
	conflict.MergeSHA = train
	cut.Pulls = append(cut.Pulls, be.Pull{Repo: repo, PR: conflict})
	check("check_passed")
	cut.Position++
	conflict = pr
	conflict.HeadSHA = approvalOther
	cut.Pulls = []be.Pull{{Repo: repo, PR: pr}, {Repo: other, PR: conflict}}
	// Restoring both in one cut records the merge before the review it bounds.
	check("check_passed", "merged", "approved")
	cut.Pulls[1].Repo = "Demo/Repo"
	for range 2 {
		cut.Position++
		check("check_passed")
		slices.Reverse(cut.Pulls)
	}
	cut.Position++
	cut.Train.Snapshots = nil
	check("check_passed")
	open.OperationID, open.Revision, open.ExpectedEpoch = "rebase", approvalOther, b.Ref.Epoch
	b, err = store.OpenBoard(ctx, p, open, now)
	if err != nil {
		t.Fatal(err)
	}
	cut.Position++
	cut.Target.Revision, cut.Target.Epoch = open.Revision, b.Ref.Epoch
	check() // the old green retry arrived after the rebase
}
