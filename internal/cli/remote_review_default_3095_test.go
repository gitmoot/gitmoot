//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// remoteReviewDefaultFixture is a local review the disk guard is about to
// move, on a host whose [review] remote_provider default is AnySandbox via
// Lizard (#3095). repoSection, when set, is appended as the repository's
// own review section.
func remoteReviewDefaultFixture(t *testing.T, repoSection string, edit func(*workflow.JobPayload)) *remoteReviewAdmissionFixture {
	t.Helper()
	f := diskRoutedAdmissionFixture(t)
	configureRemoteReviewDefault(t, f.paths, repoSection)
	payload, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	// Waiting locally, as the guard finds it.
	payload.ClearExecBackendOverride()
	payload.PolicyRoutedReview, payload.DiskGuardRouted = false, false
	if edit != nil {
		edit(&payload)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateJobPayload(f.ctx, f.job.ID, string(encoded)); err != nil {
		t.Fatal(err)
	}
	if f.job, err = f.store.GetJob(f.ctx, f.job.ID); err != nil {
		t.Fatal(err)
	}
	return f
}

// configureRemoteReviewDefault sets [review] remote_provider = "anysandbox"
// via Lizard and configures AnySandbox, then appends repoSection.
func configureRemoteReviewDefault(t *testing.T, paths config.Paths, repoSection string) {
	t.Helper()
	key := filepath.Join(t.TempDir(), "anysandbox-key")
	if err := os.WriteFile(key, []byte("test-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	const defaults = "remote_provider = \"anysandbox\"\nremote_router_prefer = \"lizard\"\n"
	if strings.Contains(string(contents), "\n[review]\n") {
		contents = []byte(strings.Replace(string(contents), "\n[review]\n", "\n[review]\n"+defaults, 1))
	} else {
		contents = append(contents, []byte("\n[review]\n"+defaults)...)
	}
	if err := os.WriteFile(paths.ConfigFile, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	appendConfig(t, paths, "\n[remote_exec.anysandbox]\napi_key_file = \""+key+"\"\ntemplate = \"omp-review-v2\"\nomp_template = \"omp-review-v2\"\nbase_url = \"https://anysandbox.example/e2b\"\ndomain = \"anysandbox.example\"\ncost_max_reserved_usd = 24.0\ncost_per_attempt_usd = 1.2\n"+repoSection)
}

// A requested remote review that names no provider takes the default and
// stays a review the admission gates apply to; a named provider wins.
func TestARemoteReviewRequestTakesTheDefaultProviderUnlessItNamesOne(t *testing.T) {
	home, store, head := reviewRouterHome(t)
	paths := config.PathsForHome(home)
	appendConfig(t, paths, "\n[remote_exec]\nbackend = \"local\"\ncost_max_reserved_usd = 100\ncost_per_attempt_usd = 1\ncost_max_concurrent = 2\n")
	configureRemoteReviewDefault(t, paths, "")
	// E2B is stored as the empty provider.
	for pr, want := range map[int][2]string{12: {config.RemoteExecProviderAnySandbox, "lizard"}, 13: {"", ""}} {
		args := []string{"--home", home, "--repo", "owner/repo", "--pr", strconv.Itoa(pr), "--head", head, "--branch", "feature/review",
			"--role", "joltra", "--full", "--no-fix-target", "--exec-backend", "remote", "--json"}
		if want[0] == "" {
			args = append(args, "--exec-provider", "e2b")
		}
		output, failure := runReviewRequestJSON(t, args...)
		if failure != "" {
			t.Fatal(failure)
		}
		job, err := store.GetJob(context.Background(), output.JobID)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := daemonJobPayload(job)
		if err != nil {
			t.Fatal(err)
		}
		if payload.ExecProvider != want[0] || payload.ExecRouterPrefer != want[1] || payload.ReviewChecksRouted {
			t.Fatalf("PR %d review provider %q prefer %q checks-routed %v, want %q/%q and not checks-routed",
				pr, payload.ExecProvider, payload.ExecRouterPrefer, payload.ReviewChecksRouted, want[0], want[1])
		}
	}
}

func (f *remoteReviewAdmissionFixture) diskGuardRoute(t *testing.T) workflow.JobPayload {
	t.Helper()
	routed := diskGuardRemoteReviews(f.ctx, f.worker, []db.Job{f.job}, "low disk", nil)
	if len(routed) != 1 {
		t.Fatalf("disk guard routed %d reviews, want 1", len(routed))
	}
	payload, err := daemonJobPayload(routed[0])
	if err != nil {
		t.Fatal(err)
	}
	f.job = routed[0]
	return payload
}

// The default sends a disk-routed review to AnySandbox via Lizard, and the
// review keeps the stale-head gate a checks route would have skipped: the
// ordstudio shape, admitted at a head the PR had already left.
func TestDiskRoutedReviewTakesTheDefaultRemoteProviderAndKeepsItsGates(t *testing.T) {
	f := remoteReviewDefaultFixture(t, "", nil)
	payload := f.diskGuardRoute(t)
	if payload.ExecProvider != config.RemoteExecProviderAnySandbox || payload.ExecRouterPrefer != "lizard" {
		t.Fatalf("routed provider %q prefer %q, want anysandbox via lizard", payload.ExecProvider, payload.ExecRouterPrefer)
	}
	if payload.ReviewChecksRouted || !payload.PolicyRoutedReview {
		t.Fatalf("routed payload %+v: want policy-routed, not checks-routed", payload)
	}
	if lane := queuedJobRemoteLane(f.job); lane != config.RemoteExecProviderAnySandbox {
		t.Fatalf("lane %q, want anysandbox", lane)
	}
	f.github.pull.HeadSHA = strings.Repeat("a", 40)
	f.run(t)
	if f.backend.provisionCalls != 0 {
		t.Fatal("a review of a moved head reached AnySandbox")
	}
	f.assertWaitingLocallyAgain(t)
}

func TestARepositoryRemoteProviderPinsItsReviewsToE2B(t *testing.T) {
	f := remoteReviewDefaultFixture(t, "\n[repos.\"owner/repo\".review]\nremote_provider = \"e2b\"\n", nil)
	if payload := f.diskGuardRoute(t); payload.ExecProvider != "" || payload.ExecRouterPrefer != "" {
		t.Fatalf("pinned repository routed to %q prefer %q, want E2B", payload.ExecProvider, payload.ExecRouterPrefer)
	}
}

func TestAReviewWithEvidenceStaysOnE2BUnderTheDefault(t *testing.T) {
	f := remoteReviewDefaultFixture(t, "", func(payload *workflow.JobPayload) {
		payload.ReviewRelatedPRs = []workflow.ReviewRelatedPR{{PR: 7, HeadSHA: strings.Repeat("b", 40)}}
	})
	if payload := f.diskGuardRoute(t); payload.ExecProvider != "" {
		t.Fatalf("related-PR review routed to %q, want E2B", payload.ExecProvider)
	}
}

// #3095 r4: the default is a reading of the configuration, not a selector.
// With no route the worker keeps the default's router preference (it never
// came from a route). A checks route enabled while the review waits applies
// as it would to any remote review naming no provider, upload policy
// included, and removing it again restores the default and the admission
// gates the route had replaced.
func TestAChecksRouteReplacesTheDefaultWhileItLastsAndRestoresItsGates(t *testing.T) {
	f := remoteReviewDefaultFixture(t, "", nil)
	original, err := os.ReadFile(f.paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	payload := f.diskGuardRoute(t)
	keptDefault := func(stage string, got workflow.JobPayload) {
		t.Helper()
		if got.ExecProvider != config.RemoteExecProviderAnySandbox || got.ExecRouterPrefer != "lizard" || !got.ExecProviderDefaulted ||
			got.ReviewChecksRouted || !got.PolicyRoutedReview || !got.DiskGuardRouted || got.ReviewChecksUpload != "" {
			t.Fatalf("%s: %+v, want the default with its policy and disk-guard gates", stage, got)
		}
	}
	keptDefault("disk guard", payload)
	_, routed, owned, err := f.worker.routeReviewChecks(f.ctx, f.job, payload)
	if err != nil || !owned {
		t.Fatalf("unrouted worker pass: owned %v err %v", owned, err)
	}
	keptDefault("unrouted worker pass", routed)

	appendConfig(t, f.paths, "\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\nchecks_upload = \"merged-tree\"\nchecks_upload_exclude = [\"secrets/**\"]\n")
	if scanned := routeQueuedReviewChecks(f.ctx, f.worker, []db.Job{f.job}, nil); len(scanned) != 1 {
		t.Fatalf("dispatch scan kept %d jobs, want 1", len(scanned))
	}
	stored, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	routed, err = daemonJobPayload(stored)
	if err != nil {
		t.Fatal(err)
	}
	if routed.ExecProvider != "" || routed.ExecProviderDefaulted || !routed.ReviewChecksRouted || !routed.ReviewChecksRouteDerived ||
		routed.ReviewChecksUpload != config.ReviewChecksUploadMergedTree || len(routed.ReviewChecksUploadExclude) != 1 {
		t.Fatalf("route enabled while queued: %+v, want the E2B merged-tree route in place of the default", routed)
	}
	if lane := queuedJobRemoteLane(stored); lane != config.RemoteExecProviderE2B {
		t.Fatalf("lane %q, want e2b", lane)
	}

	if err := os.WriteFile(f.paths.ConfigFile, original, 0o600); err != nil {
		t.Fatal(err)
	}
	_, restored, owned, err := f.worker.routeReviewChecks(f.ctx, stored, routed)
	if err != nil || !owned {
		t.Fatalf("route removed: owned %v err %v", owned, err)
	}
	keptDefault("route removed", restored)
}

// A review already remote when a merged-tree route reached it keeps that
// upload boundary while the route stays enabled (#3105): removing only the
// upload settings refuses it, as base refused a fixed route, instead of
// rerouting it with no upload policy.
func TestAnAlreadyRemoteReviewKeepsItsUploadBoundaryWhileTheRouteStays(t *testing.T) {
	f := remoteReviewDefaultFixture(t, "", nil)
	payload := f.diskGuardRoute(t)
	appendConfig(t, f.paths, "\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\nchecks_upload = \"merged-tree\"\nchecks_upload_exclude = [\"secrets/**\"]\n")
	routeQueuedReviewChecks(f.ctx, f.worker, []db.Job{f.job}, nil)
	stored, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if payload, err = daemonJobPayload(stored); err != nil || !payload.ReviewChecksRouteKeptBackend || payload.ReviewChecksUpload != config.ReviewChecksUploadMergedTree {
		t.Fatalf("route enabled: %+v %v, want a kept-backend merged-tree route", payload, err)
	}
	contents, err := os.ReadFile(f.paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(contents), "checks_upload = \"merged-tree\"\nchecks_upload_exclude = [\"secrets/**\"]\n", "", 1)
	if edited == string(contents) {
		t.Fatal("fixture upload policy not found")
	}
	if err := os.WriteFile(f.paths.ConfigFile, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	_, rerouted, _, err := f.worker.routeReviewChecks(f.ctx, stored, payload)
	if err == nil || !strings.Contains(err.Error(), "no longer sets") {
		t.Fatalf("upload removed: err %v, want the review refused", err)
	}
	if rerouted.ReviewChecksUpload != config.ReviewChecksUploadMergedTree || len(rerouted.ReviewChecksUploadExclude) != 1 {
		t.Fatalf("upload removed: policy rewritten to %q %v", rerouted.ReviewChecksUpload, rerouted.ReviewChecksUploadExclude)
	}
}

// An E2B pin keeps the review on E2B, and a checks route enabled and removed
// while it waits gives its admission gates back as it does for the default.
func TestAnE2BPinnedReviewGetsItsGatesBackWhenATemporaryRouteGoes(t *testing.T) {
	f := remoteReviewDefaultFixture(t, "\n[repos.\"owner/repo\".review]\nremote_provider = \"e2b\"\n", nil)
	original, err := os.ReadFile(f.paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	payload := f.diskGuardRoute(t)
	appendConfig(t, f.paths, "checks_backend = \"remote\"\n")
	routeQueuedReviewChecks(f.ctx, f.worker, []db.Job{f.job}, nil)
	stored, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if payload, err = daemonJobPayload(stored); err != nil || !payload.ReviewChecksRouted || payload.PolicyRoutedReview {
		t.Fatalf("route enabled: %+v %v, want checks-routed", payload, err)
	}
	if err := os.WriteFile(f.paths.ConfigFile, original, 0o600); err != nil {
		t.Fatal(err)
	}
	routeQueuedReviewChecks(f.ctx, f.worker, []db.Job{stored}, nil)
	if stored, err = f.store.GetJob(f.ctx, f.job.ID); err != nil {
		t.Fatal(err)
	}
	payload, err = daemonJobPayload(stored)
	if err != nil || payload.ReviewChecksRouted || !payload.PolicyRoutedReview || !payload.DiskGuardRouted || payload.ExecProvider != "" || queuedJobRemoteLane(stored) != config.RemoteExecProviderE2B {
		t.Fatalf("route removed: %+v %v, want the E2B disk-guard review with its gates", payload, err)
	}
}

// The worker re-reading the default moves only a remote review whose caller
// provably named no provider: a named E2B keeps it, and so does a remote
// review queued before #3095 recorded intent, whose stored shape is the same
// as an explicit --exec-provider e2b.
func TestTheWorkerDefaultsOnlyAReviewThatProvablyNamedNoProvider(t *testing.T) {
	for intent, want := range map[string]string{
		workflow.ExecProviderIntentNamed: "",
		"":                               "",
		workflow.ExecProviderIntentOpen:  config.RemoteExecProviderAnySandbox,
	} {
		t.Run("intent "+strconv.Quote(intent), func(t *testing.T) {
			f := remoteReviewDefaultFixture(t, "", func(payload *workflow.JobPayload) {
				payload.ExecBackend, payload.ExecProviderIntent, payload.PolicyRoutedReview = "remote", intent, true
			})
			payload, err := daemonJobPayload(f.job)
			if err != nil {
				t.Fatal(err)
			}
			_, routed, owned, err := f.worker.routeReviewChecks(f.ctx, f.job, payload)
			if err != nil || !owned || routed.ExecProvider != want || routed.ExecProviderDefaulted != (want != "") {
				t.Fatalf("provider %q defaulted %v owned %v err %v, want provider %q", routed.ExecProvider, routed.ExecProviderDefaulted, owned, err, want)
			}
		})
	}
}

// A checks route applied to a review whose caller named E2B is that
// caller's route: a later route to another provider is refused, not
// followed.
func TestAChangedChecksRouteNeverMovesANamedE2BReview(t *testing.T) {
	f := remoteReviewDefaultFixture(t, "", func(payload *workflow.JobPayload) {
		payload.ExecBackend, payload.ExecProviderIntent, payload.PolicyRoutedReview = "remote", workflow.ExecProviderIntentNamed, true
	})
	appendConfig(t, f.paths, "\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\nchecks_provider = \"anysandbox\"\n")
	payload, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	if _, routed, _, err := f.worker.routeReviewChecks(f.ctx, f.job, payload); err == nil {
		t.Fatalf("named E2B review routed to %q, want refused", routed.ExecProvider)
	}
}

// A defaulted review waiting in the old provider's lane moves to the new
// default at the next scan, before lane selection needs a slot there.
func TestAScanMovesAReviewToAChangedDefaultBeforeLaneSelection(t *testing.T) {
	f := remoteReviewDefaultFixture(t, "", func(payload *workflow.JobPayload) {
		payload.ExecBackend, payload.ExecProviderIntent, payload.PolicyRoutedReview = "remote", workflow.ExecProviderIntentOpen, true
		payload.ExecProvider, payload.ExecRouterPrefer, payload.ExecProviderDefaulted = config.RemoteExecProviderAnySandbox, "lizard", true
	})
	contents, err := os.ReadFile(f.paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(contents), "remote_provider = \"anysandbox\"\nremote_router_prefer = \"lizard\"\n", "", 1)
	if edited == string(contents) {
		t.Fatal("fixture default not found")
	}
	if err := os.WriteFile(f.paths.ConfigFile, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	kept := routeQueuedReviewChecks(f.ctx, f.worker, []db.Job{f.job}, nil)
	if len(kept) != 1 || queuedJobRemoteLane(kept[0]) != config.RemoteExecProviderE2B {
		t.Fatalf("scan kept %d jobs, lane %q, want the review in the E2B lane", len(kept), queuedJobRemoteLane(kept[0]))
	}
}
