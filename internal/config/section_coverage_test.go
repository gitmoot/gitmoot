package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// sectionHeaderCoverage is the SINGLE authority for which sectionHeader call
// sites exist and which of them are pinned. Everything else in this package
// points here instead of restating a number: section.go's doc, and the COVERAGE
// block above TestMalformedHeaderRoutingPerCallSite.
//
// WHY THIS IS A TEST RATHER THAN A COMMENT (#1795 review P3-2). Consolidating to
// one prose derivation made the count auditable in one read but not
// self-checking, so it could go stale silently three ways: a 26th call site left
// the prose wrong with the suite green; the hand-maintained file:line citations
// misaimed on any edit above a cited line, while the behavioural subtests kept
// passing because they pin BEHAVIOUR and never line numbers; and the pointer
// named a test function with nothing tying the two together. This test turns all
// three into a failing test.
//
// CITATIONS ARE BY SYMBOL, NEVER BY LINE, deliberately: enforcing line numbers
// would make an ordinary edit above a call site fail, which is a guard that
// punishes unrelated work. file::function survives reordering and reformatting
// and still names one site unambiguously, because no function in this package
// calls sectionHeader twice.
var (
	// pinnedSectionHeaderSites are MUTATION-PROVEN: reverting the site to the
	// pre-#1759 two-bracket form fails a named subtest. 4 guard loaders by
	// refusal, 7 by routing, 3 in TestMalformedHeaderRoutingRemainingLoaders,
	// and review_router.go by TestReviewRouterMalformedHeaderEndsSection.
	pinnedSectionHeaderSites = []string{
		"cleanup_budget.go::LoadCleanupBudget", // TestCleanupBudgetMalformedHeaderRefuses (#2360)
		"worktrees.go::singleSectionValues",    // TestWorktreeRootMalformedHeaderRefuses (#2375), TestLoadJanitorCapacityRefusesInvalidSections (#2359), TestWorktreeRootHeaderSpellings (#2763)
		"worktrees.go::arrayTableValues",       // TestLoadWorktreeRootRetiredRoots, TestWorktreeRootHeaderSpellings (#2763)
		"admission.go::LoadAdmissionPolicy",
		"credentials.go::LoadCredentialsConfig",
		"daemon_runtime.go::LoadDaemonRuntimeConfig",
		"github_limiter.go::LoadGitHubLimiterPolicy",
		"merge_gate.go::LoadMergeGatePolicy",
		"client.go::LoadClientConfig", // TestLoadClientConfig malformed-header case (#2710)
		"hub.go::LoadHubConfig",       // TestLoadHubConfig malformed-header case (#2710)
		"orchestrate.go::LoadReviewConfig",
		// The line-by-line fallback for a file TOML rejects (#3090).
		"review_config_items.go::reviewConfigItems",
		"pr_stalled.go::LoadPRStalledPolicy", // TestLoadPRStalledPolicyRefusesInvalidValues (#2677)
		"remote_exec.go::parseRemoteExecConfig",
		"repo_concurrency.go::parseRepoConcurrency",
		"require_workflow.go::LoadRequireWorkflow",
		"result_checks.go::LoadResultChecksMode",
		"review_router.go::LoadReviewRouterSettings",
		"runtime_registry.go::LoadRuntimeOverrides",
		"transcripts.go::LoadTranscriptsConfig",
		"workspaces.go::LoadRepoWorkspaces",   // TestLoadRepoWorkspacesRefusesMalformedHeader (#2704)
		"workspaces.go::LoadWorkspacesPolicy", // TestLoadWorkspacesPolicyRefusesInvalidValues (#2678)
	}

	// unpinnedSectionHeaderSites key off prefixes, repo-scoped names or no fixed
	// section string, so each needs its own observable field. A revert at one of
	// these would NOT fail this package's suite today. Named so the next reader
	// does not re-derive them, and enforced so the list cannot rot.
	unpinnedSectionHeaderSites = []string{
		"edit_compat.go::configSectionAtParseError",
		"orchestrate.go::LoadOrchestratePolicy",
		"org.go::parseOrgContent",
		"stale_tasks.go::LoadDelegationWorktreeTTL",
		"stale_tasks.go::LoadPlannedTaskTTL",
		"stale_tasks.go::LoadStaleTaskTTL",
		// Reads headings tomledit rendered from a parsed document (#3090), so a
		// malformed two-bracket heading never reaches it.
		"review_config_items.go::reviewTablesSetKey",
		// Only collects header lines of a file the full decode accepted; the
		// decode, not this reading, decides each table (#3109).
		"review_config_items.go::decodedReviewConfigItems",
		"workflow_lifecycle.go::LoadWorkflowLifecycle",
	}
)

// discoverSectionHeaderCallSites parses this package's PRODUCTION files and
// returns every sectionHeader call site as "file::enclosingFunc", plus how many
// files it parsed. Test files are excluded: the count documents production
// reach, and a fixture calling sectionHeader is not a call site to pin.
func discoverSectionHeaderCallSites(t *testing.T) (sites []string, filesParsed int, distinctFiles int) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			// Fail closed: an unparseable file must not silently shrink the count.
			t.Fatalf("parse %s: %v", name, err)
		}
		filesParsed++
		var enclosing string
		ast.Inspect(file, func(node ast.Node) bool {
			switch typed := node.(type) {
			case *ast.FuncDecl:
				enclosing = typed.Name.Name
			case *ast.CallExpr:
				ident, ok := typed.Fun.(*ast.Ident)
				if ok && ident.Name == "sectionHeader" {
					sites = append(sites, name+"::"+enclosing)
					seen[name] = true
				}
			}
			return true
		})
	}
	sort.Strings(sites)
	return sites, filesParsed, len(seen)
}

// TestSectionHeaderCoverageIsDerivedNotAsserted derives the call-site set from
// the AST and requires the pinned and unpinned lists to PARTITION it exactly.
// Add a 26th call site and this fails naming it, whichever file it lands in.
func TestSectionHeaderCoverageIsDerivedNotAsserted(t *testing.T) {
	sites, filesParsed, distinctFiles := discoverSectionHeaderCallSites(t)

	// Positive control, so a broken or empty derivation cannot pass quietly: the
	// walk must have parsed real files and found a site we know exists.
	if filesParsed == 0 {
		t.Fatal("parsed 0 production files: the derivation is broken, not the package")
	}
	if len(sites) == 0 {
		t.Fatal("found 0 sectionHeader call sites: the derivation is broken, not the package")
	}
	if !slicesContain(sites, "credentials.go::LoadCredentialsConfig") {
		t.Fatalf("control site credentials.go::LoadCredentialsConfig missing from %d discovered sites; the walk is not seeing real calls", len(sites))
	}

	classified := map[string]string{}
	for _, site := range pinnedSectionHeaderSites {
		classified[site] = "pinned"
	}
	for _, site := range unpinnedSectionHeaderSites {
		if existing, dup := classified[site]; dup {
			t.Fatalf("%s is listed as both %s and unpinned", site, existing)
		}
		classified[site] = "unpinned"
	}

	discovered := map[string]bool{}
	for _, site := range sites {
		discovered[site] = true
		if _, ok := classified[site]; !ok {
			t.Errorf("sectionHeader call site %s is not classified: add it to pinnedSectionHeaderSites (with a subtest that fails when the site is reverted) or to unpinnedSectionHeaderSites", site)
		}
	}
	for site := range classified {
		if !discovered[site] {
			t.Errorf("classified site %s no longer exists: remove it from its list", site)
		}
	}

	if want := len(pinnedSectionHeaderSites) + len(unpinnedSectionHeaderSites); len(sites) != want {
		t.Errorf("discovered %d sectionHeader call sites, classified %d: the lists and the package disagree", len(sites), want)
	}
	// 24 since #3090 added review_config_items.go (23 after #2710 added client.go; 22 after #2710 added hub.go; 21 after #2678 added workspaces.go; 20 after #2677 added pr_stalled.go; 19 after #2590 deleted parallel_sessions.go; 20 after #2588 deleted staged_review.go; 21 after #2585 deleted heartbeats.go; 22 after #2584 deleted router.go; 23 after #2542 deleted github_remote.go; 24 after #2375 added
	// worktrees.go::LoadWorktreeRoot; 23 after #2360 added cleanup_budget.go; 22
	// after #2203 deleted internal/config/implement_base.go).
	if distinctFiles != 24 {
		t.Errorf("sectionHeader call sites span %d files, want 24: update this expectation together with the lists above", distinctFiles)
	}
}

func slicesContain(haystack []string, needle string) bool {
	for _, candidate := range haystack {
		if candidate == needle {
			return true
		}
	}
	return false
}
