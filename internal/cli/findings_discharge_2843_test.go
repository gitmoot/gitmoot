package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #2843: a prior finding that a stop round at head H deferred into a filed
// issue holds nothing at H. The ledger never records a deferral, so its last
// row still reads open; the merge gate drops it through its own verdict
// selection (#2814), and `findings --at-head` and `review request --supersede`
// must drop it the same way, at H only.
func TestFindingsAtHeadMarksAStopRoundDischargeAsTheGateDoes(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	earlier := strings.Repeat("a", 40)
	deferredAt := strings.Repeat("b", 40)
	elsewhere := strings.Repeat("c", 40)

	store := openCLIJobStore(t, home)
	uid, err := store.RecordReviewFindingObservation(ctx, db.ReviewFindingObservation{
		Repo: "owner/repo", PullRequest: 7, HeadSHA: earlier,
		ObserverJob: "review-1", SourceJob: "review-1", State: db.FindingOpen, Severity: "P1",
		Title: "a real defect", Detail: "with a concern", EvidenceKind: db.EvidenceQuoted,
	})
	if err != nil {
		t.Fatalf("RecordReviewFindingObservation: %v", err)
	}
	seedDaemonMergeGateJob(t, store, db.Job{
		ID: "review-stop", Agent: "auditor", Type: "review", State: string(workflow.JobSucceeded),
	}, workflow.JobPayload{
		Repo: "owner/repo", PullRequest: 7, HeadSHA: deferredAt, Result: &workflow.AgentResult{
			Decision: "approved", Summary: "stop round", Evidence: "static_only",
			Findings: []json.RawMessage{json.RawMessage(`{"severity":"P2","title":"a real defect","detail":"still there","continues_uid":"` + uid + `","regression_vs_base":false}`)},
			RoundCap: &workflow.ReviewRoundCap{Round: 6, Cap: 4, Stop: 6, Deferred: []int{0}, Issues: []string{"https://github.com/owner/repo/issues/9"}},
		},
	})

	report := func(head string) findingsObligationsReport {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := runFindings([]string{"--home", home, "--repo", "owner/repo", "--pr", "7", "--at-head", head, "--json"}, &stdout, &stderr); code != 0 {
			t.Fatalf("findings --at-head %s exited %d: %s", head, code, stderr.String())
		}
		var out findingsObligationsReport
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("decode report: %v\nraw: %s", err, stdout.String())
		}
		return out
	}

	at := report(deferredAt)
	if len(at.Obligations) != 1 || at.Obligations[0].FindingUID != uid || !at.Obligations[0].Discharged {
		t.Fatalf("obligations at the deferral head = %+v, want %s listed and marked discharged", at.Obligations, uid)
	}
	if other := report(elsewhere); len(other.Obligations) != 1 || other.Obligations[0].Discharged {
		t.Fatalf("obligations at another head = %+v, want %s still blocking: a deferral discharges only its own head", other.Obligations, uid)
	}

	obligations, err := ledgerObligationsAtHead(ctx, store, home, "owner/repo", 7, deferredAt)
	if err != nil || len(obligations) != 0 {
		t.Fatalf("supersede obligations at the deferral head = %+v, %v; want none, as the gate holds none", obligations, err)
	}
	if obligations, err := ledgerObligationsAtHead(ctx, store, home, "owner/repo", 7, elsewhere); err != nil || len(obligations) != 1 {
		t.Fatalf("supersede obligations at another head = %+v, %v; want the open finding", obligations, err)
	}
}
