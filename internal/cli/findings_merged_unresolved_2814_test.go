package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #2814: a stop-round filing the merge gate counted at the merged head
// discharges the uid it continued, so the merged-unresolved report must not
// list it as shipped unresolved - but only when the filing's receipt was
// recorded by the merge. A receipt recorded after the merge is not what the
// merge shipped with, and the uid stays listed.
func TestMergedUnresolvedAppliesStopRoundReceiptsRecordedByTheMerge(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mergedAt string
		listed   bool
	}{
		{name: "receipt before merge", mergedAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339), listed: false},
		{name: "receipt after merge", mergedAt: "2020-01-01T00:00:00Z", listed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			ctx := context.Background()
			reviewedHead := strings.Repeat("a", 40)
			mergedHead := strings.Repeat("e", 40)

			store := openCLIJobStore(t, home)
			uid, err := store.RecordReviewFindingObservation(ctx, db.ReviewFindingObservation{
				Repo: "owner/repo", PullRequest: 11, HeadSHA: reviewedHead,
				ObserverJob: "review-1", State: db.FindingOpen, Severity: "P1",
				RoundLabel: "f1", Title: "parser drops the last row", Detail: "a real concern",
				File: "internal/run.go", Line: 1,
				EvidenceKind: db.EvidenceExecuted, ExecutedCommands: []string{"go test ./..."}, ExecutedCount: 1,
			})
			if err != nil {
				t.Fatalf("RecordReviewFindingObservation returned error: %v", err)
			}
			// The stop round at the merged head deferred the continuation into a
			// filed issue; the ledger writer leaves a deferred finding out of the
			// ledger, so the receipt on the stored verdict is the only record.
			payload, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", PullRequest: 11, HeadSHA: mergedHead,
				Result: &workflow.AgentResult{
					Decision: "approved", Severity: "P1", Summary: "stop round", Evidence: "static_only",
					Findings: []json.RawMessage{json.RawMessage(`{"severity":"P1","title":"parser still drops the last row","detail":"unchanged","continues_uid":"` + uid + `"}`)},
					RoundCap: &workflow.ReviewRoundCap{Round: 6, Cap: 4, Stop: 6, Deferred: []int{0}, Issues: []string{"https://github.com/owner/repo/issues/901"}},
				}})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateJobWithEvent(ctx, db.Job{ID: "stop-review", Agent: "audit", Type: "review", State: "succeeded",
				Repo: "owner/repo", PullRequest: 11, Payload: string(payload)}, db.JobEvent{Kind: "succeeded", Message: "done"}); err != nil {
				t.Fatalf("CreateJobWithEvent returned error: %v", err)
			}

			installMergedUnresolvedClient(t, map[int64]github.PullRequest{
				11: {Number: 11, Merged: true, MergedAt: tc.mergedAt, HeadSHA: mergedHead, MergeSHA: strings.Repeat("b", 40)},
			})
			var stdout, stderr bytes.Buffer
			if code := runFindings([]string{"--home", home, "--merged-unresolved", "--json"}, &stdout, &stderr); code != 0 {
				t.Fatalf("findings --merged-unresolved exited %d: %s", code, stderr.String())
			}
			var report findingsMergedUnresolvedReport
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatalf("decode report: %v\nraw: %s", err, stdout.String())
			}
			listed := false
			for _, row := range report.Unresolved {
				for _, obligation := range row.Obligations {
					listed = listed || obligation.FindingUID == uid
				}
			}
			if listed != tc.listed {
				t.Fatalf("uid %s listed = %t, want %t (merged at %s): %+v", uid, listed, tc.listed, tc.mergedAt, report)
			}
		})
	}
}
