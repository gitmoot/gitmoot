package cli

import (
	"fmt"
	"strings"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// remoteReviewDefault is the provider and router preference a remote review
// of repo that names no provider runs on: [review] remote_provider and
// remote_router_prefer, repository section first (#3095). It returns "" for
// E2B, the value such a payload has always carried, and so does any selector
// in repo's scope that cannot be read (diag says why). A review carrying
// pinned private evidence or related pull request trees stays on E2B, the
// only provider those are delivered to.
func remoteReviewDefault(reviewConfig config.ReviewConfig, repo string, e2bOnly bool) (provider, routerPrefer string, diag error) {
	provider, routerPrefer, diag = reviewConfig.RemoteReviewDefault(repo)
	if e2bOnly {
		return "", "", diag
	}
	return provider, routerPrefer, diag
}

// applyRemoteReviewDefaultToRequest gives a remote review dispatch that names
// no provider the configured default, so its first lane admission already
// counts against that provider. The review stays a policy or explicit remote
// review, not a checks-routed one, so admission still applies its stale-head
// and CI gates. The worker re-reads the default whenever it routes the
// review (applyReviewChecksRouteToJob).
func applyRemoteReviewDefaultToRequest(request *localAgentDispatchRequest, repo string) error {
	paths, err := pathsFromFlag(request.Home)
	if err != nil {
		return err
	}
	reviewConfig, _ := config.LoadReviewConfig(paths)
	provider, prefer, diag := remoteReviewDefault(reviewConfig, repo, request.ReviewEvidence != nil || len(request.ReviewRelatedPRs) > 0)
	if diag != nil && request.DispatchWarning != nil {
		request.DispatchWarning(fmt.Sprintf("review remote provider default for %s is unreadable, so this review uses e2b: %v", repo, diag))
	}
	if provider == "" {
		return nil
	}
	if err := validateRequestExecProvider(request.Home, provider); err != nil {
		return fmt.Errorf("review of %s refused: [review] remote_provider = %q: %w", repo, provider, err)
	}
	request.ExecProvider, request.ExecRouterPrefer, request.ExecProviderDefaulted = provider, prefer, true
	request.ReviewRouteReason += remoteReviewDefaultReason(provider, prefer)
	return nil
}

// remoteReviewDefaultReason is the route-reason suffix naming a defaulted
// provider.
func remoteReviewDefaultReason(provider, prefer string) string {
	reason := " provider=" + provider + " (review remote_provider)"
	if prefer != "" {
		reason += " router_prefer=" + prefer
	}
	return reason
}

// remoteReviewPayloadDefault is remoteReviewDefault for a queued review (the
// disk guard's switch, or the worker re-reading it), from the caller's one
// review config snapshot. Only a review its caller provably left without a
// provider takes it (reviewProviderUnnamed), and never one its provider lost
// and that fell back to E2B (#3132).
func remoteReviewPayloadDefault(reviewConfig config.ReviewConfig, payload workflow.JobPayload) (provider, routerPrefer string) {
	if !reviewProviderUnnamed(payload) || strings.TrimSpace(payload.ExecProvider) != "" || payload.ExecProviderFallback != "" {
		return "", ""
	}
	provider, routerPrefer, _ = remoteReviewDefault(reviewConfig, payload.Repo, payload.ReviewEvidence != nil || len(payload.ReviewRelatedPRs) > 0)
	return provider, routerPrefer
}

// reviewExecProviderIntent is the ExecProviderIntent a dispatch records for a
// review ("" for any other job).
func reviewExecProviderIntent(action string, named bool) string {
	switch {
	case action != "review":
		return ""
	case named:
		return workflow.ExecProviderIntentNamed
	default:
		return workflow.ExecProviderIntentOpen
	}
}

// reviewProviderUnnamed reports whether a queued review's caller provably
// named no provider, so the configuration may choose one: the dispatch
// recorded it, or the review was queued with no backend at all, which no
// provider can be named without. A remote review queued before #3095
// recorded intent carries neither and keeps its provider, E2B included: its
// stored shape cannot tell "--exec-provider e2b" from no provider.
func reviewProviderUnnamed(payload workflow.JobPayload) bool {
	switch payload.ExecProviderIntent {
	case workflow.ExecProviderIntentOpen:
		return true
	case workflow.ExecProviderIntentNamed:
		return false
	}
	_, set := payload.ExecBackendOverride()
	return !set
}

// reviewNamedProvider is the provider a queued review's caller named, for a
// conflict check: a named E2B is stored as empty, and is still E2B.
func reviewNamedProvider(payload workflow.JobPayload) string {
	if payload.ExecProviderIntent == workflow.ExecProviderIntentNamed && strings.TrimSpace(payload.ExecProvider) == "" {
		return config.RemoteExecProviderE2B
	}
	return payload.ExecProvider
}
