package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// reviewChecksRoute is a repository's [repos."o/r".review] checks_backend
// routing (#2316) as review producers apply it. A configured repository sends
// EVERY review, policy-routed or explicit, to its checks_provider with its
// checks_template, and skips the remote_routing_enabled spend gates: the reason
// is capability, its checks need a toolchain only the remote image has. A
// review that would run anywhere else is refused rather than quietly reviewed
// without that toolchain; the only way back to local review is removing
// checks_backend.
//
// Two places apply it: the dispatch verbs (applyReviewChecksRoute), which
// refuse early and record the route on the request, and the worker
// (routeReviewChecks), which every review job passes through whichever
// producer enqueued it.
type reviewChecksRoute struct {
	config.ReviewChecksRoute
	repo string
}

// selector is Provider as a payload stores it: absent for e2b, the
// convention requestExecProvider uses. It is derived on every read, so a
// route whose Provider changes cannot keep a stale selector.
func (r reviewChecksRoute) selector() string {
	if r.Provider == config.RemoteExecProviderE2B {
		return ""
	}
	return r.Provider
}

// loadReviewChecksRoute reads repo's checks routing and reports whether it
// routes reviews remotely.
func loadReviewChecksRoute(paths config.Paths, repo string) (reviewChecksRoute, bool, error) {
	// The joined error covers every [review] field; only this repository's
	// checks routing decides here, and its error is kept per repository.
	reviewConfig, _ := config.LoadReviewConfig(paths)
	return reviewChecksRouteFrom(reviewConfig, repo)
}

// reviewChecksRouteFrom is loadReviewChecksRoute over an already read
// configuration.
func reviewChecksRouteFrom(reviewConfig config.ReviewConfig, repo string) (reviewChecksRoute, bool, error) {
	route, err := reviewConfig.ChecksRoute(repo)
	if err != nil {
		return reviewChecksRoute{}, false, fmt.Errorf("review of %s refused: its checks routing is invalid: %w", repo, err)
	}
	if !route.Enabled() {
		return reviewChecksRoute{}, false, nil
	}
	return reviewChecksRoute{ReviewChecksRoute: route, repo: repo}, true, nil
}

func (r reviewChecksRoute) setting() string {
	return fmt.Sprintf("[repos.%q.review] checks_backend = %q", r.repo, r.Backend)
}

// reason is the review_backend_route_selected message of a routed review.
func (r reviewChecksRoute) reason() string {
	template := r.Template
	if template == "" {
		template = "provider default"
	}
	reason := fmt.Sprintf("backend=remote source=repo_checks reason=%s provider=%s template=%s", r.setting(), r.Provider, template)
	if r.RouterPrefer != "" {
		reason += " router_prefer=" + r.RouterPrefer
	}
	return reason
}

// selectionError refuses a review whose own backend or provider selection
// contradicts the route. An absent provider adopts checks_provider; only an
// explicit different one is refused. flags names the selectors as the dispatch
// flags that set them rather than as payload fields.
func (r reviewChecksRoute) selectionError(backend string, backendSet bool, provider string, flags bool) error {
	backendName, providerName := "exec_backend", "exec_provider"
	if flags {
		backendName, providerName = "--exec-backend", "--exec-provider"
	}
	if backend = strings.TrimSpace(backend); backendSet && backend != string(execbackend.Remote) {
		return fmt.Errorf("%s %s refused for %s: %s runs every review of this repository remotely so its checks have their toolchain; remove that setting to review it locally", backendName, firstNonEmptyRemoteReview(backend, `""`), r.repo, r.setting())
	}
	// A named provider, E2B included, is compared by its canonical name; the
	// stored payload form (selector) matters only where a payload is written.
	if provider = strings.TrimSpace(provider); provider != "" && provider != r.Provider {
		return fmt.Errorf("%s %s refused for %s: %s routes every review of this repository to checks_provider %q", providerName, provider, r.repo, r.setting(), r.Provider)
	}
	return nil
}

// runtimeError refuses a reviewer runtime the route cannot run: one that
// cannot run remotely at all, or one the provider has no template for (#2316:
// omp reviews provision e2b_omp_template, the others e2b_template).
func (r reviewChecksRoute) runtimeError(paths config.Paths, agentName, runtimeName string) error {
	if !remoteCapableRuntime(runtimeName) {
		// Refused before [remote_exec] matters, so it is not read.
		return r.runtimeErrorWithRemote(config.RemoteExecConfig{}, nil, agentName, runtimeName)
	}
	remote, err := config.LoadRemoteExecConfig(paths)
	return r.runtimeErrorWithRemote(remote, err, agentName, runtimeName)
}

// runtimeErrorWithRemote is runtimeError against a [remote_exec] reading the
// caller already holds, so one scan judges every review by one reading.
func (r reviewChecksRoute) runtimeErrorWithRemote(remote config.RemoteExecConfig, remoteErr error, agentName, runtimeName string) error {
	if !remoteCapableRuntime(runtimeName) {
		// The repository opted every review into remote execution because its
		// checks need the remote toolchain, so a local fallback would be the
		// static review the operator configured away from.
		return fmt.Errorf("review of %s refused: reviewer %s runs on runtime %q, which cannot run remotely, and %s sends every review of %s to remote execution; use a reviewer or --runtime on %s",
			r.repo, agentName, runtimeName, r.setting(), r.repo, remoteCapableRuntimeNames())
	}
	if remoteErr != nil {
		return fmt.Errorf("review of %s refused: %s: load [remote_exec]: %w", r.repo, r.setting(), remoteErr)
	}
	if err := remote.ReviewChecksTemplateError(r.ReviewChecksRoute, runtimeName == runtime.OmpRuntime); err != nil {
		return fmt.Errorf("review of %s refused: %s, but reviewer %s runs on runtime %q: %w", r.repo, r.setting(), agentName, runtimeName, err)
	}
	return nil
}

// routed reports whether payload already carries exactly this route,
// including its router preference, its whole upload policy and, for a
// merged-tree upload, the workspace notice.
func (r reviewChecksRoute) routed(payload workflow.JobPayload) bool {
	backend, set := payload.ExecBackendOverride()
	return set && strings.TrimSpace(backend) == string(execbackend.Remote) && payload.ReviewChecksRouted &&
		strings.TrimSpace(payload.ExecProvider) == r.selector() && strings.TrimSpace(payload.ExecTemplate) == r.Template &&
		payload.ExecRouterPrefer == r.RouterPrefer &&
		uploadPolicyMatches(payload, r.ReviewChecksRoute) &&
		(r.Upload != config.ReviewChecksUploadMergedTree || strings.Contains(payload.Instructions, mergedTreeReviewNotice))
}

// uploadPolicyMatches reports whether the upload policy payload was routed
// with (#2861) is exactly route's: mode, excluded paths in order, and gate.
func uploadPolicyMatches(payload workflow.JobPayload, route config.ReviewChecksRoute) bool {
	return payload.ReviewChecksUpload == route.Upload &&
		slices.Equal(payload.ReviewChecksUploadExclude, route.UploadExclude) &&
		payload.ReviewChecksUploadGate == route.UploadGateCommand
}

// uploadPolicyChangedError refuses a review routed with an upload policy its
// repository's configuration no longer sets. Neither the routed nor the
// current policy is applied: the routed one may name a gate or exclusions the
// operator withdrew, and the current one is not the policy the review was
// admitted under.
func uploadPolicyChangedError(repo string) error {
	return fmt.Errorf("review of %s was routed with a checks_upload policy (checks_upload, checks_upload_exclude, checks_upload_gate_command) that its configuration no longer sets; re-dispatch it", repo)
}

// mergedTreeReviewNotice tells a reviewer of a merged-tree upload (#2861) what
// its workspace is, so a HEAD that is not the dispatched head and parentless
// commits read as the design rather than as a broken checkout. The workspace
// cannot reproduce a follow-up's generated delta comparison (its commits are
// not uploaded, and rebuilding it over the scrubbed target misstates the
// change, #2865 round 3), so the notice replaces generated baselines and diff
// commands with the whole delivered comparison and asks for an explicit
// account of each named finding. A scope the requester stated (a part, a
// package) still applies to that comparison (#2865 round 4).
const mergedTreeReviewNotice = "MERGED-TREE WORKSPACE (#2861): the workspace is not a clone; both commits in it are parentless, with the repository's excluded paths removed, and their messages name the original SHAs. " +
	"HEAD is this pull request's exact head merged into the current tip of its target branch (for an already merged pull request: its head), and its upstream (@{upstream}) is that tip (or its merge base). " +
	"`git diff @{upstream} HEAD` is what merging the pull request changes now. " +
	"Any baseline commit, delta file list or diff command generated elsewhere in these instructions (for example `git diff <merge-base> <head> -- <file>`) names commits that are not in this workspace: review that whole comparison in their place. " +
	"A scope the requester stated (for example a review part, or a message limiting the review to a package) still applies: apply it to that comparison. " +
	"For every prior finding these instructions name, state whether it is still present, fixed, or no longer applicable because its code is absent from that comparison (for example the target branch already made the change); never carry one forward unchecked. " +
	"HEAD's own SHA differs from the dispatched head by design: never report that, the missing history, or the excluded paths as findings, and report the dispatched head in your verdict."

// routeReviewChecks applies the repository's checks routing to a review job
// before its backend is resolved. Every review reaches the worker here,
// whichever producer enqueued it (dispatch verbs, native PR fan-out,
// and comment-triggered reviews), so a review of a
// configured repository can never silently run locally. The route is
// persisted onto the queued job, with its review_backend_route_selected event,
// so admission, the provider cap wait, the cost ledger and every later backend
// resolution see the remote job it is.
//
// owned is false when the job left the queued state before the route was
// written: cancellation or another worker owns it, and run returns. err is a
// refusal the caller fails the job with.
func (w jobWorker) routeReviewChecks(ctx context.Context, job db.Job, payload workflow.JobPayload) (db.Job, workflow.JobPayload, bool, error) {
	if !strings.EqualFold(strings.TrimSpace(job.Type), "review") {
		return job, payload, true, nil
	}
	paths, err := w.configPaths()
	if err != nil {
		return job, payload, true, err
	}
	// The joined error covers every [review] field; only this repository's
	// checks routing and remote default decide here, each with its own
	// diagnostics.
	reviewConfig, _ := config.LoadReviewConfig(paths)
	remoteConfig, remoteErr := config.LoadRemoteExecConfig(paths)
	route, enabled, err := reviewChecksRouteForPayload(reviewConfig, payload)
	if err != nil {
		return job, payload, true, err
	}
	return w.applyReviewChecksRouteToJob(ctx, job, payload, reviewConfig, remoteConfig, remoteErr, route, enabled)
}

// applyReviewChecksRouteToJob is routeReviewChecks for a configuration the
// caller has already read, so a dispatch scan applies the same configuration
// it classified the review by.
//
// The [review] remote_provider default (#3095) is not a selector the review
// was queued with but a reading of the configuration: checks routing sees the
// review as the remote review with no provider it stands for, exactly as one
// queued before the default existed, and the current default is stamped
// again only when no checks route applies. A route enabled while the review
// waits replaces the default with its upload policy and gates, a route
// removed restores it, and a changed default moves the review's lane.
func (w jobWorker) applyReviewChecksRouteToJob(ctx context.Context, job db.Job, payload workflow.JobPayload, reviewConfig config.ReviewConfig, remoteConfig config.RemoteExecConfig, remoteErr error, route reviewChecksRoute, enabled bool) (db.Job, workflow.JobPayload, bool, error) {
	queued := payload
	if payload.ExecProviderDefaulted {
		payload.ExecProvider, payload.ExecRouterPrefer, payload.ExecProviderDefaulted = "", "", false
	}
	payload, reason, err := w.reviewChecksRoutedPayload(ctx, job, payload, remoteConfig, remoteErr, route, enabled)
	if err != nil {
		return job, queued, true, err
	}
	defaultReason := w.stampRemoteReviewDefault(reviewConfig, &payload)
	switch {
	case defaultReason != "" && (!queued.ExecProviderDefaulted || payload.ExecProvider != queued.ExecProvider || payload.ExecRouterPrefer != queued.ExecRouterPrefer):
		reason = strings.TrimPrefix(reason+"; remote review default:"+defaultReason, "; ")
	case defaultReason == "" && queued.ExecProviderDefaulted && reason == "":
		reason = "remote review default cleared: provider=e2b"
	}
	if reason == "" {
		return job, queued, true, nil
	}
	return w.persistReviewRoute(ctx, job, payload, reason)
}

// stampRemoteReviewDefault gives a remote review that names no provider and
// carries no checks route the current [review] remote_provider default, and
// returns the reason suffix naming it ("" when the review keeps E2B). A
// default naming a provider this daemon has no configuration for keeps E2B.
func (w jobWorker) stampRemoteReviewDefault(reviewConfig config.ReviewConfig, payload *workflow.JobPayload) string {
	backend, set := payload.ExecBackendOverride()
	if !set || strings.TrimSpace(backend) != string(execbackend.Remote) || payload.ReviewChecksRouted || strings.TrimSpace(payload.ExecProvider) != "" {
		return ""
	}
	provider, prefer := remoteReviewPayloadDefault(reviewConfig, *payload)
	if provider == "" || !w.remoteProviderConfigured(provider) {
		return ""
	}
	payload.ExecProvider, payload.ExecRouterPrefer, payload.ExecProviderDefaulted = provider, prefer, true
	return remoteReviewDefaultReason(provider, prefer)
}

// remoteProviderConfigured reports whether this daemon's remote execution
// configuration has provider.
func (w jobWorker) remoteProviderConfigured(provider string) bool {
	_, cfg, err := daemonJobExecBackendFor(w, string(execbackend.Remote), true)
	if err != nil {
		return false
	}
	_, err = cfg.ForProvider(provider)
	return err == nil
}

// remoteDefaultStale reports whether a queued remote review whose provider
// the configuration chooses carries another one than the current default
// would give it (stampRemoteReviewDefault), so a dispatch scan re-stamps it
// before lane selection: left in the old provider's lane, it would wait for
// a slot there before the worker could move it. configured answers
// remoteProviderConfigured.
func remoteDefaultStale(reviewConfig config.ReviewConfig, payload workflow.JobPayload, configured func(string) bool) bool {
	backend, set := payload.ExecBackendOverride()
	if !set || strings.TrimSpace(backend) != string(execbackend.Remote) || payload.ReviewChecksRouted {
		return false
	}
	queuedProvider, queuedPrefer := strings.TrimSpace(payload.ExecProvider), strings.TrimSpace(payload.ExecRouterPrefer)
	if payload.ExecProviderDefaulted {
		payload.ExecProvider, payload.ExecRouterPrefer = "", ""
	} else if queuedProvider != "" {
		return false
	}
	provider, prefer := remoteReviewPayloadDefault(reviewConfig, payload)
	if provider != "" && !configured(provider) {
		provider, prefer = "", ""
	}
	if provider == "" {
		// E2B: a defaulted review returns to it, and one already on it is
		// current.
		return payload.ExecProviderDefaulted
	}
	return provider != queuedProvider || prefer != queuedPrefer
}

// pinnedChecksRouteMoved reports whether payload's checks route was fixed at
// dispatch to another provider than route now names, which refuses it.
func pinnedChecksRouteMoved(payload workflow.JobPayload, route reviewChecksRoute) bool {
	return payload.ReviewChecksRouted && !payload.ReviewChecksRouteDerived && strings.TrimSpace(payload.ExecProvider) != route.selector()
}

// reviewChecksRoutedPayload is payload under the repository's current checks
// route, with the reason for the change ("" when there is none).
func (w jobWorker) reviewChecksRoutedPayload(ctx context.Context, job db.Job, payload workflow.JobPayload, remoteConfig config.RemoteExecConfig, remoteErr error, route reviewChecksRoute, enabled bool) (workflow.JobPayload, string, error) {
	if !enabled {
		// A route the daemon derived (#3048) leaves with the configuration
		// that set it: the review waits as the review it was before the
		// route, which is what it would have been had no scan reached it
		// before the route was removed.
		if payload.ReviewChecksRouteDerived {
			clearDerivedReviewChecksRoute(&payload)
			payload.ReviewChecksRouted, payload.ReviewChecksRouteDerived = false, false
			return payload, fmt.Sprintf("checks routing cleared: [repos.%q.review] no longer routes reviews remotely", strings.TrimSpace(payload.Repo)), nil
		}
		// A router preference exists only while its repository opts in
		// (#3033): a queued review routed under a since-removed route loses it
		// and keeps every other selector it was given.
		if payload.ExecRouterPrefer == "" {
			return payload, "", nil
		}
		payload.ExecRouterPrefer = ""
		return payload, fmt.Sprintf("router_prefer cleared: [repos.%q.review] no longer routes reviews remotely", strings.TrimSpace(payload.Repo)), nil
	}
	// A route the daemon derived for a review enqueued without selectors
	// (#3048) is not the requester's choice: while the review waits it follows
	// the repository's current route, provider and upload policy included,
	// instead of being refused as if it had been pinned.
	derived := payload.ReviewChecksRouteDerived
	if derived && !route.routed(payload) {
		// A review that was already remote before the route reached it
		// keeps the upload boundary it was routed with, as a fixed route
		// does: clearing first would let a removed policy go unnoticed.
		if payload.ReviewChecksRouteKeptBackend && payload.ReviewChecksUpload != "" && !uploadPolicyMatches(payload, route.ReviewChecksRoute) {
			return payload, "", uploadPolicyChangedError(payload.Repo)
		}
		clearDerivedReviewChecksRoute(&payload)
		payload.ReviewChecksRouted = false
	}
	// A route fixed at dispatch keeps its provider, E2B included: a dispatch
	// stores E2B as an empty provider, which selectionError would otherwise
	// read as "none named" and let the current route replace.
	if pinnedChecksRouteMoved(payload, route) {
		return payload, "", fmt.Errorf("review of %s refused: it was routed at dispatch to provider %q, but %s now routes to %q; re-dispatch it", strings.TrimSpace(payload.Repo), firstNonEmptyRemoteReview(strings.TrimSpace(payload.ExecProvider), config.RemoteExecProviderE2B), route.setting(), route.Provider)
	}
	backend, backendSet := payload.ExecBackendOverride()
	if err := route.selectionError(backend, backendSet, reviewNamedProvider(payload), false); err != nil {
		return payload, "", err
	}
	// A review whose caller provably named no provider follows the route
	// only while it lasts (#3095): one queued with no backend returns to it,
	// and one queued for the remote backend (a policy, disk-guard or explicit
	// remote review on E2B or the remote default) gets its admission gates
	// back. A named provider, E2B included, and a remote review queued before
	// #3095 recorded intent keep the route fixed, as base did.
	keepBackend := false
	if !payload.ReviewChecksRouted && strings.TrimSpace(payload.ExecProvider) == "" && reviewProviderUnnamed(payload) {
		derived, keepBackend = true, backendSet
	}
	// Checked on every run, routed or not: a model-pool fallback can move a
	// routed review onto a runtime this route has no template for.
	if agent, ok := selectedJobRuntimeAgent(ctx, w.Store, job, payload); ok {
		if err := route.runtimeErrorWithRemote(remoteConfig, remoteErr, agent.Name, agent.Runtime); err != nil {
			return payload, "", err
		}
	}
	// A review keeps the upload policy it was routed with: one whose
	// configured policy changed or was removed since is refused, never
	// rebuilt from another source.
	if payload.ReviewChecksUpload != "" && !uploadPolicyMatches(payload, route.ReviewChecksRoute) {
		return payload, "", uploadPolicyChangedError(payload.Repo)
	}
	if route.routed(payload) {
		return payload, "", nil
	}
	if keepBackend {
		payload.ReviewChecksRouteKeptBackend = true
		payload.ReviewChecksRoutePriorPolicy, payload.ReviewChecksRoutePriorDiskGuard = payload.PolicyRoutedReview, payload.DiskGuardRouted
	}
	payload.ExecBackend = string(execbackend.Remote)
	payload.ExecProvider = route.selector()
	payload.ExecTemplate = route.Template
	payload.ExecRouterPrefer = route.RouterPrefer
	payload.ReviewChecksRouted = true
	payload.ReviewChecksRouteDerived = derived
	// The route is capability, not spend: neither the policy CI gate nor the
	// disk guard's undo-to-local applies to it.
	payload.PolicyRoutedReview = false
	payload.DiskGuardRouted = false
	payload.ReviewChecksUpload = route.Upload
	payload.ReviewChecksUploadExclude = slices.Clone(route.UploadExclude)
	payload.ReviewChecksUploadGate = route.UploadGateCommand
	if route.Upload == config.ReviewChecksUploadMergedTree && !strings.Contains(payload.Instructions, mergedTreeReviewNotice) {
		payload.Instructions = strings.TrimSpace(payload.Instructions + "\n\n" + mergedTreeReviewNotice)
	}
	return payload, route.reason(), nil
}

// clearDerivedReviewChecksRoute removes the selectors, upload policy and
// workspace notice a derived checks route wrote. A review that was queued
// for the remote backend keeps it and gets back the policy and disk-guard
// marks the route replaced; any other returns to having no backend.
func clearDerivedReviewChecksRoute(payload *workflow.JobPayload) {
	if payload.ReviewChecksRouteKeptBackend {
		payload.ExecProvider, payload.ExecTemplate, payload.ExecRouterPrefer, payload.ExecProviderDefaulted = "", "", "", false
		payload.PolicyRoutedReview, payload.DiskGuardRouted = payload.ReviewChecksRoutePriorPolicy, payload.ReviewChecksRoutePriorDiskGuard
	} else {
		payload.ClearExecBackendOverride()
	}
	payload.ReviewChecksRouteKeptBackend, payload.ReviewChecksRoutePriorPolicy, payload.ReviewChecksRoutePriorDiskGuard = false, false, false
	payload.ReviewChecksUpload, payload.ReviewChecksUploadExclude, payload.ReviewChecksUploadGate = "", nil, ""
	payload.Instructions = strings.TrimSpace(strings.ReplaceAll(payload.Instructions, mergedTreeReviewNotice, ""))
}

// persistReviewRoute writes a queued review's rerouted payload with its
// review_backend_route_selected event. owned is false when the job left the
// queued state first.
func (w jobWorker) persistReviewRoute(ctx context.Context, job db.Job, payload workflow.JobPayload, reason string) (db.Job, workflow.JobPayload, bool, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return job, payload, true, err
	}
	moved, err := w.Store.RerouteQueuedJobPayload(ctx, job.ID, string(encoded), job.LifecycleGeneration, db.JobEvent{
		JobID: job.ID, Kind: "review_backend_route_selected", Message: reason,
	})
	if err != nil {
		return job, payload, true, fmt.Errorf("persist checks routing of review %s: %w", job.ID, err)
	}
	if !moved {
		writeLine(w.Stdout, "job %s: no longer queued at lifecycle_generation=%d; checks routing not applied", job.ID, job.LifecycleGeneration)
		return job, payload, false, nil
	}
	job.Payload = string(encoded)
	remoteCapWaiters.keepOnly(queuedJobRemoteLane(job), job.ID)
	return job, payload, true, nil
}

// routeQueuedReviewChecks applies the checks routing to the queued reviews of
// a dispatch scan whose payload does not carry their repository's current
// route, so lane selection sees the remote job each one is (#3048): a review
// not routed yet, and a derived route the configuration has since changed.
// It does the same for a review whose [review] remote_provider default
// changed (#3095), so the review waits in its new provider's lane. A review
// the route refuses is left as it is, for run to refuse; one that left the
// queue meanwhile is dropped. The configuration comes from snapshot, read
// only when the scan holds a review, and each review is routed by it.
func routeQueuedReviewChecks(ctx context.Context, worker jobWorker, jobs []db.Job, snapshot *reviewConfigSnapshot) []db.Job {
	if snapshot == nil {
		snapshot = &reviewConfigSnapshot{}
	}
	configured := map[string]bool{}
	providerConfigured := func(provider string) bool {
		ok, seen := configured[provider]
		if !seen {
			ok = worker.remoteProviderConfigured(provider)
			configured[provider] = ok
		}
		return ok
	}
	kept := jobs[:0]
	for _, job := range jobs {
		if strings.EqualFold(strings.TrimSpace(job.Type), "review") {
			_, reviewConfig, err := snapshot.load(worker)
			if err != nil {
				return jobs
			}
			if payload, err := daemonJobPayload(job); err == nil {
				route, enabled, err := reviewChecksRouteForPayload(reviewConfig, payload)
				if err == nil && (route.stale(payload, enabled) || (!enabled && remoteDefaultStale(reviewConfig, payload, providerConfigured))) {
					remote, remoteErr := snapshot.remoteExec(worker)
					routed, _, owned, err := worker.applyReviewChecksRouteToJob(ctx, job, payload, reviewConfig, remote, remoteErr, route, enabled)
					if !owned {
						continue
					}
					if err == nil {
						job = routed
					}
				}
			}
		}
		kept = append(kept, job)
	}
	return kept
}

// stale reports whether a dispatch scan should apply this route to payload:
// an enabled route a review does not carry exactly, or, for a disabled route,
// a derived route or a router preference (#3033) to clear. A route fixed at
// dispatch is never written by a scan in either case: its lane is already in
// the payload, and the worker applies the configuration current when it
// runs, so a configuration that changes and reverts during the wait leaves
// no trace on the row.
func (r reviewChecksRoute) stale(payload workflow.JobPayload, enabled bool) bool {
	if payload.ReviewChecksRouted && !payload.ReviewChecksRouteDerived {
		return false
	}
	if enabled {
		return !r.routed(payload)
	}
	// A defaulted preference is the [review] remote_provider default's, not a
	// removed route's; the worker re-reads it when it claims the review.
	return (payload.ExecRouterPrefer != "" && !payload.ExecProviderDefaulted) || payload.ReviewChecksRouteDerived
}

// reviewChecksRouteEnabled reports whether a review of repo is routed remote
// by its checks routing, counting an invalid routing as routed: run refuses it
// loudly instead of it waiting as a local review.
func (w jobWorker) reviewChecksRouteEnabled(repo string) bool {
	paths, err := w.configPaths()
	if err != nil {
		return false
	}
	_, enabled, err := loadReviewChecksRoute(paths, strings.TrimSpace(repo))
	return enabled || err != nil
}
