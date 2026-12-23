//go:build e2e

package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
)

// #3279: a check that is red on a merged head cannot be run again, so a
// post-merge review of it starts. Everything else keeps waiting for its checks.
func TestPostMergeReviewDoesNotWaitForChecks3279(t *testing.T) {
	red := []github.PullRequestCheck{{Name: "mac", State: "FAILURE", Bucket: "fail"}}
	for name, tc := range map[string]struct {
		postMerge, merged, staleHead, headMoves bool
		route                                   string
		checks                                  []github.PullRequestCheck
		provisions                              int
	}{
		"merged, red":                      {postMerge: true, merged: true, checks: red, provisions: 1},
		"merged, no checks":                {postMerge: true, merged: true, provisions: 1},
		"asked post-merge but still open":  {postMerge: true, checks: red},
		"merged, asked as a normal review": {merged: true, checks: red},
		"merged at another head":           {postMerge: true, merged: true, staleHead: true, checks: red},
		"merged, repository requires CI":   {postMerge: true, merged: true, route: "remote_require_ci_green = true\n", checks: red},
		"merged, that rule unreadable":     {postMerge: true, merged: true, route: "remote_require_ci_green = \"maybe\"\n", checks: red},
		// #3306: a head that moved is not waiting for its checks.
		"merged, that rule unreadable, head moves": {postMerge: true, merged: true, headMoves: true, route: "remote_require_ci_green = \"maybe\"\n",
			checks: []github.PullRequestCheck{{Name: "build", State: "success"}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := checksRoutedAdmissionFixture(t, tc.route)
			payload, err := daemonJobPayload(f.job)
			if err != nil {
				t.Fatal(err)
			}
			payload.PostMergeReview = tc.postMerge
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := f.store.RerouteQueuedJobPayload(f.ctx, f.job.ID, string(encoded), f.job.LifecycleGeneration, db.JobEvent{JobID: f.job.ID, Kind: "test_post_merge", Message: "test"}); err != nil || !ok {
				t.Fatalf("mark job post-merge: ok=%v err=%v", ok, err)
			}
			if f.job, err = f.store.GetJob(f.ctx, f.job.ID); err != nil {
				t.Fatal(err)
			}
			f.github.pull.Merged = tc.merged
			if tc.staleHead {
				f.github.pull.HeadSHA = "ffffffffffffffffffffffffffffffffffffffff"
			}
			f.github.checks = tc.checks
			if tc.headMoves {
				f.worker.ReviewAdmissionGitHubFactory = func(string) remoteReviewAdmissionGitHub {
					return &protectionMovesHead3133{stub: f.github, moveHeadAtRead: 2}
				}
			}
			f.run(t)
			if f.backend.provisionCalls != tc.provisions {
				t.Fatalf("provision calls = %d, want %d", f.backend.provisionCalls, tc.provisions)
			}
			events, err := f.store.ListJobEvents(f.ctx, f.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			named := strings.Contains(fmt.Sprint(events), "only because remote_require_ci_green cannot be read")
			if want := name == "merged, that rule unreadable"; named != want {
				t.Errorf("the wait names the unreadable setting = %v, want %v: %+v", named, want, events)
			}
		})
	}
}
