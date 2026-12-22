//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #3048 review: native fan-out enqueues a review with no backend; its
// repository's checks route must put it on its provider's lane before lanes
// are chosen, not only once a worker (and a host slot) already took it.
func TestDispatchScanRoutesChecksReviewsOntoTheirLane(t *testing.T) {
	f := newRouterPreferFixture(t)
	if lane := queuedJobRemoteLane(f.job); lane != "" {
		t.Fatalf("enqueued lane = %q; the fixture must start unrouted", lane)
	}
	pending, err := listPendingQueuedJobs(f.ctx, f.worker, "owner/repo", "", true)
	if err != nil {
		t.Fatal(err)
	}
	var scanned *db.Job
	for i := range pending {
		if pending[i].ID == f.job.ID {
			scanned = &pending[i]
		}
	}
	if scanned == nil {
		t.Fatalf("dispatch scan of %d jobs lacks the queued review %s", len(pending), f.job.ID)
	}
	if lane := queuedJobRemoteLane(*scanned); lane != config.RemoteExecProviderAnySandbox {
		t.Fatalf("scanned lane = %q; want anysandbox before lane selection", lane)
	}
	stored, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil || queuedJobRemoteLane(stored) != config.RemoteExecProviderAnySandbox {
		t.Fatalf("stored lane = %q (%v); want the route persisted", queuedJobRemoteLane(stored), err)
	}
}

// #3048 review round 2: a route the scan derived for a review enqueued
// without selectors is not a pin. While the review waits it follows a
// changed checks_provider instead of being refused as a contradicting
// request.
func TestDispatchScanReroutesADerivedRouteWhenTheProviderChanges(t *testing.T) {
	f := newRouterPreferFixture(t)
	scanLane := func() string {
		t.Helper()
		if _, err := listPendingQueuedJobs(f.ctx, f.worker, "owner/repo", "", true); err != nil {
			t.Fatal(err)
		}
		stored, err := f.store.GetJob(f.ctx, f.job.ID)
		if err != nil {
			t.Fatal(err)
		}
		return queuedJobRemoteLane(stored)
	}
	if lane := scanLane(); lane != config.RemoteExecProviderAnySandbox {
		t.Fatalf("first scan lane = %q; want anysandbox", lane)
	}
	rewriteRouterPreferConfig(t, f, "checks_provider = \"anysandbox\"\n"+routerPreferLine, "checks_provider = \"e2b\"\nchecks_template = \"swift-tmpl\"\n")
	if lane := scanLane(); lane != config.RemoteExecProviderE2B {
		t.Fatalf("lane after checks_provider moved to e2b = %q; want the derived route to follow it", lane)
	}
	stored, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := daemonJobPayload(stored)
	if err != nil {
		t.Fatal(err)
	}
	if !payload.ReviewChecksRouteDerived || payload.ExecRouterPrefer != "" {
		t.Fatalf("derived=%v router_prefer=%q; want a derived e2b route without the anysandbox preference", payload.ReviewChecksRouteDerived, payload.ExecRouterPrefer)
	}
	if _, _, _, err := f.worker.routeReviewChecks(f.ctx, stored, payload); err != nil {
		t.Fatalf("worker refused the re-routed review: %v", err)
	}
}

// scanStoredJob3048 runs a dispatch scan of owner/repo and returns the stored
// review with its payload.
func scanStoredJob3048(t *testing.T, f *producerReviewFixture) (db.Job, workflow.JobPayload) {
	t.Helper()
	if _, err := listPendingQueuedJobs(f.ctx, f.worker, "owner/repo", "", true); err != nil {
		t.Fatal(err)
	}
	stored, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := daemonJobPayload(stored)
	if err != nil {
		t.Fatal(err)
	}
	return stored, payload
}

// #3048 review round 3: removing the route returns a derived route's review
// to the unrouted review it was enqueued as, as if no scan had reached it.
// The route first drops its router preference, so the removal is what clears
// the route, not the #3033 preference rule.
func TestDispatchScanClearsADerivedRouteWhenTheRouteIsRemoved(t *testing.T) {
	f := newRouterPreferFixture(t)
	rewriteRouterPreferConfig(t, f, routerPreferLine, "")
	if stored, payload := scanStoredJob3048(t, f); queuedJobRemoteLane(stored) != config.RemoteExecProviderAnySandbox || payload.ExecRouterPrefer != "" {
		t.Fatalf("first scan lane = %q prefer %q; want anysandbox without a preference", queuedJobRemoteLane(stored), payload.ExecRouterPrefer)
	}
	// It waited at AnySandbox's full cap (#3079 r9): leaving the lane gives
	// its place up, or it would hold the slot of a review still competing.
	remoteCapWaiters.wait(config.RemoteExecProviderAnySandbox, f.job.ID, time.Now())
	t.Cleanup(func() { remoteCapWaiters.leaveAll(f.job.ID) })
	rewriteRouterPreferConfig(t, f, routerPreferRoute[:len(routerPreferRoute)-len(routerPreferLine)], "")
	stored, payload := scanStoredJob3048(t, f)
	if _, set := payload.ExecBackendOverride(); set || payload.ExecProvider != "" || payload.ReviewChecksRouted || payload.ReviewChecksRouteDerived || payload.ExecRouterPrefer != "" {
		t.Fatalf("payload after removing the route = %+v; want the derived route cleared", payload)
	}
	if lane := queuedJobRemoteLane(stored); lane != "" {
		t.Fatalf("lane after removing the route = %q; want none", lane)
	}
	if provider, ok := capPlaceOf(f.job.ID); ok {
		t.Fatalf("review back on the host lane still holds its %s capacity place", provider)
	}
	// r10: the worker that recorded the cap refusal can register the place
	// again after the scan dropped it. A newcomer's reservation reads the job
	// and does not count a place whose review left the lane.
	remoteCapWaiters.wait(config.RemoteExecProviderAnySandbox, f.job.ID, time.Now())
	headroom := -1
	probe := errors.New("probe")
	_ = remoteCapWaiters.reserve(config.RemoteExecProviderAnySandbox, "newcomer-probe", time.Now(), time.Minute, func(id string) bool {
		return remoteCapWaiterCompetes(f.ctx, f.store, id, config.RemoteExecProviderAnySandbox)
	}, func(h int) error { headroom = h; return probe })
	if headroom != 0 {
		t.Fatalf("newcomer headroom = %d; want 0: the re-registered place belongs to a review on the host lane", headroom)
	}
}

// capPlaceOf reports a provider on which jobID holds a capacity place.
func capPlaceOf(jobID string) (string, bool) {
	remoteCapWaiters.mu.Lock()
	defer remoteCapWaiters.mu.Unlock()
	for provider, byJob := range remoteCapWaiters.waiters {
		if _, ok := byJob[jobID]; ok {
			return provider, true
		}
	}
	return "", false
}

// #3048 review round 3: a review admitted on one remote lane whose derived
// route moved to another before it ran does not run against the lane it was
// admitted on; it stays queued for the next selection.
func TestWorkerReturnsAReviewWhoseRouteChangedLaneToSelection(t *testing.T) {
	f := newRouterPreferFixture(t)
	scanned, _ := scanStoredJob3048(t, f)
	if lane := queuedJobRemoteLane(scanned); lane != config.RemoteExecProviderAnySandbox {
		t.Fatalf("scanned lane = %q; want anysandbox", lane)
	}
	rewriteRouterPreferConfig(t, f, "checks_provider = \"anysandbox\"\n"+routerPreferLine, "checks_provider = \"e2b\"\nchecks_template = \"swift-tmpl\"\n")
	if err := f.worker.run(withSchedulerLaneAdmission(f.ctx), scanned); !errors.Is(err, errReviewLaneReselect) {
		t.Fatalf("run = %v; want the review returned to lane selection", err)
	}
	stored, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != string(workflow.JobQueued) || queuedJobRemoteLane(stored) != config.RemoteExecProviderE2B {
		t.Fatalf("review after its lane moved: state %q lane %q; want queued on e2b", stored.State, queuedJobRemoteLane(stored))
	}
}

// #3048 review round 4: a review admitted on a host slot whose route was
// added before it ran goes back to selection rather than running past the
// remote lane's admission. Round 5: only a scheduler delivery does; run start
// admitted no lane and delivers the review as routed, as on main.
func TestWorkerReturnsAHostAdmittedReviewNowRoutedRemoteToSelection(t *testing.T) {
	for _, scheduled := range []bool{true, false} {
		t.Run(fmt.Sprintf("scheduled=%t", scheduled), func(t *testing.T) {
			f := newRouterPreferFixture(t)
			unscanned, err := f.store.GetJob(f.ctx, f.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if lane := queuedJobRemoteLane(unscanned); lane != "" {
				t.Fatalf("fixture lane = %q; want a host-admitted review", lane)
			}
			ctx := f.ctx
			if scheduled {
				ctx = withSchedulerLaneAdmission(ctx)
			}
			runErr := f.worker.run(ctx, unscanned)
			stored, err := f.store.GetJob(f.ctx, f.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if queuedJobRemoteLane(stored) != config.RemoteExecProviderAnySandbox {
				t.Fatalf("lane after a route was added = %q; want anysandbox", queuedJobRemoteLane(stored))
			}
			returned := errors.Is(runErr, errReviewLaneReselect) && stored.State == string(workflow.JobQueued)
			if returned != scheduled {
				t.Fatalf("scheduled=%t: run = %v, state %q; want returned to selection only for a scheduler delivery", scheduled, runErr, stored.State)
			}
		})
	}
}

// #3048 review round 5: a scan under a removed route does not write a route
// fixed at dispatch either; its router preference is the worker's to clear.
func TestDispatchScanLeavesAFixedRouteUnwrittenWhenTheRouteIsRemoved(t *testing.T) {
	f := newRouterPreferFixture(t)
	_, payload := scanStoredJob3048(t, f)
	payload.ReviewChecksRouteDerived = false
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}
	rewriteRouterPreferConfig(t, f, routerPreferRoute, "")
	if stored, _ := scanStoredJob3048(t, f); stored.Payload != string(encoded) {
		t.Fatalf("scan rewrote a route fixed at dispatch after the route was removed:\n%s", stored.Payload)
	}
}

// #3048 review round 4: a scan does not write a configuration it sees during
// the wait onto a route fixed at dispatch. An upload policy enabled and then
// reverted before the worker runs leaves the review as it was dispatched.
func TestDispatchScanLeavesARouteFixedAtDispatchUnwritten(t *testing.T) {
	f := newRouterPreferFixture(t)
	_, payload := scanStoredJob3048(t, f)
	payload.ReviewChecksRouteDerived = false
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}
	rewriteRouterPreferConfig(t, f, routerPreferLine, routerPreferLine+"checks_upload = \"merged-tree\"\n")
	stored, scanned := scanStoredJob3048(t, f)
	if stored.Payload != string(encoded) {
		t.Fatalf("scan rewrote a route fixed at dispatch: upload %q\n%s", scanned.ReviewChecksUpload, stored.Payload)
	}
}

// #3048 review round 3: a route fixed at dispatch, E2B stored as an empty
// provider, is never rewritten by a scan when the configured provider
// changes, and run refuses it instead of moving it.
func TestDispatchScanNeverRewritesARouteFixedAtDispatch(t *testing.T) {
	f := newRouterPreferFixture(t)
	stored, payload := scanStoredJob3048(t, f)
	payload.ExecProvider, payload.ExecRouterPrefer, payload.ReviewChecksRouteDerived = "", "", false
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}
	stored, payload = scanStoredJob3048(t, f)
	if lane := queuedJobRemoteLane(stored); lane != config.RemoteExecProviderE2B || payload.ExecProvider != "" {
		t.Fatalf("pinned E2B review after a scan under an AnySandbox route: lane %q provider %q; want it left on E2B", lane, payload.ExecProvider)
	}
	if _, _, _, err := f.worker.routeReviewChecks(f.ctx, stored, payload); err == nil || !strings.Contains(err.Error(), "routed at dispatch") {
		t.Fatalf("run route err = %v; want the pinned review refused", err)
	}
}

// #3048 review round 16: a disk-guard review refused on a snapshot that a
// dispatch scan has since moved to a checks route is not undone or failed:
// the new route stays queued untouched for selection. An unchanged snapshot
// is still undone to its local route.
func TestDiskGuardRefusalIsFencedOnTheEvaluatedPayload(t *testing.T) {
	const jobID = "disk-guard-review"
	ctx := context.Background()
	diskRouted := workflow.JobPayload{Repo: "owner/repo", PullRequest: 7, HeadSHA: strings.Repeat("a", 40), DiskGuardRouted: true, PolicyRoutedReview: true, ExecBackend: "remote"}
	snapshotJSON, err := json.Marshal(diskRouted)
	if err != nil {
		t.Fatal(err)
	}
	checksRouted := workflow.JobPayload{Repo: "owner/repo", PullRequest: 7, HeadSHA: strings.Repeat("a", 40), ReviewChecksRouted: true, ReviewChecksRouteDerived: true, ExecProvider: config.RemoteExecProviderE2B, ExecBackend: "remote"}
	movedJSON, err := json.Marshal(checksRouted)
	if err != nil {
		t.Fatal(err)
	}
	for _, moved := range []bool{true, false} {
		t.Run(fmt.Sprintf("moved=%t", moved), func(t *testing.T) {
			store := openExecBackendLedgerTestStore(t)
			if err := store.CreateJob(ctx, db.Job{ID: jobID, Agent: "reviewer", Type: "review", State: string(workflow.JobQueued), Payload: string(snapshotJSON)}); err != nil {
				t.Fatal(err)
			}
			snapshot, err := store.GetJob(ctx, jobID)
			if err != nil {
				t.Fatal(err)
			}
			if moved {
				if err := store.UpdateJobPayload(ctx, jobID, string(movedJSON)); err != nil {
					t.Fatal(err)
				}
			}
			w := jobWorker{Store: store, ConfigHome: t.TempDir(), Stdout: io.Discard}
			if err := w.recordRemoteReviewAdmissionRefusal(ctx, snapshot, newRemoteReviewRefusal(remoteReviewAvoidedStale, "the head moved")); err != nil {
				t.Fatalf("refusal: %v", err)
			}
			stored, err := store.GetJob(ctx, jobID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.State != string(workflow.JobQueued) {
				t.Fatalf("state = %s; want the review still queued", stored.State)
			}
			got, err := daemonJobPayload(stored)
			if err != nil {
				t.Fatal(err)
			}
			if moved && stored.Payload != string(movedJSON) {
				t.Fatalf("payload = %s; want the moved checks route untouched", stored.Payload)
			}
			if !moved && (got.DiskGuardRouted || !got.DiskGuardRouteDeclined) {
				t.Fatalf("payload = %s; want the unchanged disk-guard route undone and declined", stored.Payload)
			}
		})
	}
}
