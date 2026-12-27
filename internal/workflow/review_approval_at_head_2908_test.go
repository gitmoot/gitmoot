package workflow

import (
	"encoding/json"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
)

const (
	approvalHead  = "0123456789abcdef0123456789abcdef01234567"
	approvalOther = "fedcba9876543210fedcba9876543210fedcba98"
)

type approvalRow struct {
	id, agent, state, head, decision, part string
	tests                                  []string
}

func approvalJobs(t *testing.T, rows []approvalRow) []db.Job {
	t.Helper()
	jobs := make([]db.Job, 0, len(rows))
	for _, row := range rows {
		payload := JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 7, HeadSHA: row.head, ReviewPart: row.part}
		if row.decision != "" {
			payload.Result = &AgentResult{Decision: row.decision, TestsRun: row.tests}
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, db.Job{ID: row.id, Agent: row.agent, Type: "review", State: row.state, Payload: string(encoded)})
	}
	return jobs
}

// TestReviewApprovalAtHead2908 pins what turns the gitmoot/review-level status
// green for a level-3 head: an approved, tested, whole-head review at exactly
// that head, with nothing at the head still running or objecting.
func TestReviewApprovalAtHead2908(t *testing.T) {
	tested := []string{"go test ./internal/cli/"}
	for _, tc := range []struct {
		name string
		rows []approvalRow
		want bool
	}{
		{"no review", nil, false},
		{"approved and tested", []approvalRow{{"r1", "rev-a", "succeeded", approvalHead, "approved", "", tested}}, true},
		{"approved with empty tests_run", []approvalRow{{"r1", "rev-a", "succeeded", approvalHead, "approved", "", nil}}, false},
		{"approved at another head", []approvalRow{{"r1", "rev-a", "succeeded", approvalOther, "approved", "", tested}}, false},
		{"only a part approved", []approvalRow{{"r1", "rev-a", "succeeded", approvalHead, "approved", "security", tested}}, false},
		{"second review still running", []approvalRow{
			{"r1", "rev-a", "succeeded", approvalHead, "approved", "", tested},
			{"r2", "rev-b", "running", approvalHead, "", "", nil},
		}, false},
		{"approval that only says what could not run", []approvalRow{
			{"r1", "rev-a", "succeeded", approvalHead, "approved", "", []string{"could not run go test ./..."}},
		}, false},
		{"another reviewer objects", []approvalRow{
			{"r1", "rev-a", "succeeded", approvalHead, "approved", "", tested},
			{"r2", "rev-b", "succeeded", approvalHead, "changes_requested", "", tested},
		}, false},
		{"failed review at head", []approvalRow{
			{"r1", "rev-a", "succeeded", approvalHead, "approved", "", tested},
			{"r2", "rev-b", "failed", approvalHead, "", "", nil},
		}, false},
		{"cancelled review is ignored", []approvalRow{
			{"r1", "rev-a", "succeeded", approvalHead, "approved", "", tested},
			{"r2", "rev-b", "cancelled", approvalHead, "", "", nil},
		}, true},
		{"objection at an older head does not count", []approvalRow{
			{"r1", "rev-a", "succeeded", approvalHead, "approved", "", tested},
			{"r2", "rev-b", "succeeded", approvalOther, "changes_requested", "", tested},
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReviewApprovalAtHead(approvalJobs(t, tc.rows), "gitmoot/gitmoot", 7, approvalHead, "")
			if err != nil {
				t.Fatal(err)
			}
			if got.Approved != tc.want {
				t.Fatalf("Approved = %v (%+v), want %v", got.Approved, got, tc.want)
			}
			if !got.Approved && got.Reason == "" {
				t.Fatalf("an unapproved head carries no reason: %+v", got)
			}
		})
	}
}

// A changes_requested below the blocking severity passes the gate like an
// approval, but gitmoot/review-level must say it was folded (#2925), and a raw
// approval at the same head is the one named.
func TestReviewApprovalAtHeadNamesTheFold2925(t *testing.T) {
	job := func(id, decision string) db.Job {
		payload := JobPayload{Repo: "gitmoot/gitmoot", PullRequest: 7, HeadSHA: approvalHead,
			Result: &AgentResult{Decision: decision, Severity: "P3", TestsRun: []string{"go test ./..."}}}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return db.Job{ID: id, Agent: "rev-" + id, Type: "review", State: "succeeded", Payload: string(encoded)}
	}
	for _, tc := range []struct {
		name       string
		jobs       []db.Job
		wantJob    string
		wantFolded bool
	}{
		{"only a folded verdict", []db.Job{job("f1", "changes_requested")}, "f1", true},
		{"a raw approval is named over a fold", []db.Job{job("f1", "changes_requested"), job("a1", "approved")}, "a1", false},
		{"only a raw approval", []db.Job{job("a1", "approved")}, "a1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReviewApprovalAtHead(tc.jobs, "gitmoot/gitmoot", 7, approvalHead, "P2")
			if err != nil {
				t.Fatal(err)
			}
			if !got.Approved || got.JobID != tc.wantJob || got.Folded != tc.wantFolded {
				t.Fatalf("got %+v, want approved by %s folded=%v", got, tc.wantJob, tc.wantFolded)
			}
		})
	}
}
