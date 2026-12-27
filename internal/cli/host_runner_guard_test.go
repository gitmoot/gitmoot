package cli

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

type hostRunnerAllowance struct {
	execRunners int
	rawCommands int
	reason      string
}

type hostRunnerSite struct {
	key      string
	kind     string
	position token.Position
}

var hostRunnerAllowlist = map[string]hostRunnerAllowance{
	"internal/cli/agent.go:<package>": {
		execRunners: 1,
		reason:      "operator-side agent doctor uses a replaceable local-runtime probe seam",
	},
	"internal/cli/agent_dispatch.go:localDispatchJobRunner": {
		execRunners: 1,
		reason:      "operator and test helper fallback; admitted jobs install the resolved backend runner before dispatch",
	},
	"internal/cli/findings.go:runFindingsMergedUnresolved": {
		execRunners: 1,
		reason:      "operator-side ledger scan; it reads each registered host checkout to resolve obligations at merged heads and dispatches no job, so there is no resolved backend runner to inherit",
	},
	"internal/cli/findings.go:findingsLedgerScope": {
		execRunners: 1,
		reason:      "operator-side ledger query shared by `findings --at-head` and `review request --supersede` (#2653); it reads the registered host checkout to resolve obligations and dispatches no job, so there is no resolved backend runner to inherit",
	},
	"internal/cli/daemon_lifecycle.go:preflightDaemonRepoCheckout": {
		execRunners: 1,
		reason:      "daemon preflight inspects the registered host checkout before any job backend is provisioned",
	},
	"internal/cli/daemon_lifecycle.go:processArgv": {
		rawCommands: 1,
		reason:      "daemon operator lifecycle falls back to host ps when procfs argv is unavailable",
	},
	"internal/cli/daemon_lifecycle.go:runDaemonRun": {
		execRunners: 1,
		reason:      "host-mode daemon merge gate is the compatibility default; backend jobs inject their instance runner",
	},
	"internal/cli/daemon_lifecycle.go:startDaemonChild": {
		rawCommands: 1,
		reason:      "daemon operator lifecycle starts the detached gitmoot daemon process on the host",
	},
	"internal/cli/daemon_worker.go:defaultWorkflow": {
		execRunners: 1,
		reason:      "legacy host-mode workflow factory; backend jobs use defaultWorkflowForRunner with the instance runner",
	},
	"internal/cli/daemon_workflow.go:daemonWorkflowEngine": {
		execRunners: 1,
		reason:      "legacy host-mode engine wrapper; backend jobs call daemonWorkflowEngineForRunner",
	},
	"internal/cli/daemon_workflow.go:daemonWorkflowEngineCached": {
		execRunners: 1,
		reason:      "same host-mode engine wrapper as daemonWorkflowEngine, taking the poll pass's config memo (#1758); backend jobs call daemonWorkflowEngineForRunner",
	},
	"internal/cli/dashboard_web.go:execBinaryBuild": {
		rawCommands: 2,
		reason:      "dashboard probes the deployed gitmoot binary version on the host",
	},
	"internal/cli/janitor_capacity.go:<package>": {
		rawCommands: 1,
		reason:      "default-off pressure admission (#2359) reads the host's own workspace-janitor status with a fixed argv; never job work - runJanitorStatus is the injectable seam tests replace",
	},
	"internal/cli/org.go:<package>": {
		execRunners: 2,
		reason:      "operator org doctor and seat-management commands use replaceable host runner seams",
	},
	"internal/cli/org_archive_ingest.go:defaultHerdrAgentList": {
		rawCommands: 1,
		reason:      "daemon org lane reads host-local herdr archive state (#1635); never job work — an injectable dependency tests override, wired to the real binary only in production deps",
	},
	"internal/cli/org_archive_ingest.go:defaultHerdrMachineList": {
		rawCommands: 1,
		reason:      "daemon org lane lazily reads host-local herdr saved machines to resolve remote machine-label bindings during archive refresh (#3382); never job work — an injectable dependency tests override, wired to the real binary only in production deps",
	},
	"internal/cli/owner_gram.go:runHerdrGramSend": {
		rawCommands: 1,
		reason:      "daemon wake drain sends owner alerts as a host-local Herdr Gram (owner decision 2026-10-08); never job work — jobWorker.OwnerGram is an injectable sender tests replace, wired to the real binary only by the daemon supervisors",
	},
	"internal/cli/plugin.go:<package>": {
		execRunners: 1,
		reason:      "operator plugin install command uses a replaceable host runner seam",
	},
	"internal/cli/remote_review_source.go:resolveReviewSourceCredential": {
		rawCommands: 1,
		reason:      "credential gateway resolves host GitHub auth locally; only the scoped Git-read lease reaches the review instance, never the host credential or its lookup command",
	},
	"internal/cli/review_privacy.go:runReviewMessageFilter": {
		rawCommands: 1,
		reason:      "the repository's message filter (#3270) masks a requester's text on the host before any job exists; running it anywhere else would send the unmasked text there",
	},
	"internal/cli/review_related_pr.go:reviewRelatedGit": {
		rawCommands: 1,
		reason:      "related pull request trees (#2509) are fetched by host git with the daemon's own credential into a private temp repository; only plain file bytes reach a review, never the repository, URL or credential",
	},
	"internal/cli/review_related_pr.go:walkReviewRelatedTree": {
		rawCommands: 1,
		reason:      "reads the related tree's blobs from the host-private fetch repository with git cat-file; same host-only boundary as reviewRelatedGit",
	},
	"internal/cli/repo.go:resolveRegisteredRepoRecord": {
		execRunners: 1,
		reason:      "operator repo registration inspects and repairs the selected host checkout",
	},
	"internal/cli/repo.go:repoRecordFromStablePath": {
		execRunners: 1,
		reason:      "operator and daemon-start repo resolution inspect a host checkout; backend dispatch calls repoRecordFromStablePathWithDefaultSource with its resolved runner",
	},
	"internal/cli/update.go:runDaemonRestartFromExecutable": {
		rawCommands: 1,
		reason:      "operator update lifecycle restarts the local daemon executable",
	},
	"internal/cli/workspace.go:workspaceGit": {
		rawCommands: 1,
		reason:      "workspace open (#2678) fetches and resolves the workspace's commits in the registered host clone with the host's own credentials before any sandbox exists; it is host-side source preparation for a workspace, not a job, so there is no resolved backend runner, and only the credential-free object store derived from it reaches the sandbox",
	},
	"internal/cli/workspace_sync.go:workspaceMirrorBase": {
		rawCommands: 2,
		reason:      "workspace mirror (#2678) writes the workspace's base commit into the seat's host mirror from the registered host clone (git ls-tree + cat-file --batch, read-only), so the VM sends only what differs; it is host-side file sync for a seat's mirror, not a job, so there is no resolved backend runner",
	},
	"internal/cli/workspace_sync.go:workspacePushGit": {
		rawCommands: 1,
		reason:      "workspace push (#2678) applies the VM's bundle to the registered host clone, checks the commits descend from the recorded base and fast-forward-pushes only the workspace branch from the HOST with the host's own identity and credentials, so the VM never holds a GitHub token; it is host-side commit-out for a workspace, not a job, so there is no resolved backend runner",
	},
	"internal/cli/review_merged_tree_source.go:mergedTreeCacheGitEnv": {
		rawCommands: 1,
		reason:      "merged-tree upload (#2861) builds the review source in the daemon-owned bare cache under ~/.gitmoot/review-sources on the HOST, with the host's own GitHub credential, so the E2B sandbox receives only scrubbed parentless commits and never a token; it prepares the upload before any backend runs, so there is no resolved job runner to inherit",
	},
}

func TestJobPathsDoNotHardcodeHostRunners(t *testing.T) {
	repoRoot := hostRunnerGuardRepoRoot()
	sites := collectHardcodedHostRunnerSites(t, repoRoot)
	var execRunnerSites, rawCommandSites int

	byKey := make(map[string][]hostRunnerSite)
	for _, site := range sites {
		byKey[site.key] = append(byKey[site.key], site)
		switch site.kind {
		case "subprocess.ExecRunner{}", "new(subprocess.ExecRunner)":
			execRunnerSites++
		case "exec.Command", "exec.Cmd{}":
			rawCommandSites++
		}
	}

	for key, allowance := range hostRunnerAllowlist {
		if strings.TrimSpace(allowance.reason) == "" {
			t.Errorf("host runner allowlist entry %q must include a reason", key)
		}
		actual := byKey[key]
		if len(actual) == 0 {
			t.Errorf("stale host runner allowlist entry %q (%s)", key, allowance.reason)
		}
	}

	for key, actual := range byKey {
		allowance, ok := hostRunnerAllowlist[key]
		if !ok {
			for _, site := range actual {
				reportUnallowlistedHostRunner(t, site)
			}
			continue
		}
		var execRunners, rawCommands int
		for _, site := range actual {
			switch site.kind {
			case "subprocess.ExecRunner{}", "new(subprocess.ExecRunner)":
				execRunners++
			case "exec.Command", "exec.Cmd{}":
				rawCommands++
			}
		}
		if execRunners != allowance.execRunners || rawCommands != allowance.rawCommands {
			for _, site := range actual {
				t.Errorf("%s: host runner count changed in %s: got ExecRunner=%d raw-command=%d, allowlist expects ExecRunner=%d raw-command=%d (%s); pass the job's resolved runner, or update hostRunnerAllowlist with a reason",
					positionString(repoRoot, site.position), key, execRunners, rawCommands, allowance.execRunners, allowance.rawCommands, allowance.reason)
			}
		}
	}

	t.Logf("classified %d hardcoded host-runner sites (ExecRunner=%d raw-command=%d) across %d allowlisted file:function entries",
		len(sites), execRunnerSites, rawCommandSites, len(hostRunnerAllowlist))
}

// collectHardcodedHostRunnerSites is intentionally a syntactic guard. Direct
// exec.Command and exec.CommandContext calls, explicitly typed exec.Cmd{} and
// &exec.Cmd{} literals, explicitly typed subprocess.ExecRunner{} literals, and
// new(subprocess.ExecRunner) allocations are detected.
// The scanner does not type-check. It recognises exactly the listed syntactic
// forms. Any other syntax that yields these types is invisible to it—for example
// elided-element-type literals, zero-value declarations, new() allocations, and
// type conversions. Process-launch APIs other than the fixed forms above (for
// example, os.StartProcess or syscall.ForkExec) are also invisible to it.
// Generated files, test files, and files outside the three directories below are
// excluded from the scan.
// Production files in all three directories are scanned by default, so a new
// internal/cli file is guarded unless each detected file:function site earns an
// explicit allowance with a reason.
func collectHardcodedHostRunnerSites(t *testing.T, repoRoot string) []hostRunnerSite {
	t.Helper()
	fset := token.NewFileSet()
	var sites []hostRunnerSite
	for _, dir := range []string{"internal/cli", "internal/workflow", "internal/daemon"} {
		root := filepath.Join(repoRoot, filepath.FromSlash(dir))
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				return nil
			}
			parsed, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
			if err != nil {
				return err
			}
			if ast.IsGenerated(parsed) {
				return nil
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			file := filepath.ToSlash(rel)
			for _, decl := range parsed.Decls {
				function := "<package>"
				node := ast.Node(decl)
				if fn, ok := decl.(*ast.FuncDecl); ok {
					function = fn.Name.Name
					node = fn.Body
				}
				if node == nil {
					continue
				}
				key := file + ":" + function
				ast.Inspect(node, func(node ast.Node) bool {
					switch node := node.(type) {
					case *ast.CompositeLit:
						switch {
						case isSelector(node.Type, "subprocess", "ExecRunner"):
							sites = append(sites, hostRunnerSite{key: key, kind: "subprocess.ExecRunner{}", position: fset.Position(node.Pos())})
						case isSelector(node.Type, "exec", "Cmd"):
							sites = append(sites, hostRunnerSite{key: key, kind: "exec.Cmd{}", position: fset.Position(node.Pos())})
						}
					case *ast.CallExpr:
						switch {
						case isSelector(node.Fun, "exec", "Command") || isSelector(node.Fun, "exec", "CommandContext"):
							sites = append(sites, hostRunnerSite{key: key, kind: "exec.Command", position: fset.Position(node.Pos())})
						case isNewOfSelector(node, "subprocess", "ExecRunner"):
							sites = append(sites, hostRunnerSite{key: key, kind: "new(subprocess.ExecRunner)", position: fset.Position(node.Pos())})
						}
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scan %s for hardcoded host runners: %v", dir, err)
		}
	}
	sort.Slice(sites, func(i, j int) bool {
		if sites[i].position.Filename == sites[j].position.Filename {
			return sites[i].position.Offset < sites[j].position.Offset
		}
		return sites[i].position.Filename < sites[j].position.Filename
	})
	return sites
}

// GITMOOT-COC IMPLEMENT: these fixtures pin both newly covered constructions
// and the deliberately unsupported local-function-value indirection.
func TestHostRunnerGuardDetectsExecCmdCompositeLiterals(t *testing.T) {
	sites := collectHostRunnerFixtureSites(t, `package cli

import "os/exec"

func fixture() {
	_ = exec.Cmd{Path: "/bin/true"}
	_ = &exec.Cmd{Path: "/bin/true"}
}
`)
	assertHostRunnerFixtureKinds(t, sites, "exec.Cmd{}", "exec.Cmd{}")
}

func TestHostRunnerGuardDetectsNewExecRunner(t *testing.T) {
	sites := collectHostRunnerFixtureSites(t, `package cli

import "github.com/gitmoot/gitmoot/internal/subprocess"

func fixture() subprocess.Runner {
	return new(subprocess.ExecRunner)
}
`)
	assertHostRunnerFixtureKinds(t, sites, "new(subprocess.ExecRunner)")
}

func TestHostRunnerGuardDocumentsLocalFunctionValueBlindSpot(t *testing.T) {
	sites := collectHostRunnerFixtureSites(t, `package cli

import "os/exec"

func fixture() *exec.Cmd {
	command := exec.Command
	return command("/bin/true")
}
`)
	assertHostRunnerFixtureKinds(t, sites)
}

func collectHostRunnerFixtureSites(t *testing.T, source string) []hostRunnerSite {
	t.Helper()
	repoRoot := t.TempDir()
	for _, dir := range []string{"internal/cli", "internal/workflow", "internal/daemon"} {
		if err := os.MkdirAll(filepath.Join(repoRoot, filepath.FromSlash(dir)), 0o755); err != nil {
			t.Fatalf("create fixture directory %s: %v", dir, err)
		}
	}
	fixture := filepath.Join(repoRoot, "internal", "cli", "fixture.go")
	if err := os.WriteFile(fixture, []byte(source), 0o600); err != nil {
		t.Fatalf("write host-runner fixture: %v", err)
	}
	return collectHardcodedHostRunnerSites(t, repoRoot)
}

func assertHostRunnerFixtureKinds(t *testing.T, sites []hostRunnerSite, want ...string) {
	t.Helper()
	got := make([]string, 0, len(sites))
	for _, site := range sites {
		got = append(got, site.kind)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("hardcoded host-runner fixture sites = %v, want %v", got, want)
	}
}

func isSelector(node ast.Expr, pkg, name string) bool {
	selector, ok := node.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != name {
		return false
	}
	ident, ok := selector.X.(*ast.Ident)
	return ok && ident.Name == pkg
}

func isNewOfSelector(call *ast.CallExpr, pkg, name string) bool {
	ident, ok := call.Fun.(*ast.Ident)
	return ok && ident.Name == "new" && len(call.Args) == 1 && isSelector(call.Args[0], pkg, name)
}

func reportUnallowlistedHostRunner(t *testing.T, site hostRunnerSite) {
	t.Helper()
	t.Errorf("%s: hardcoded %s in %s; pass the job's resolved runner, or add a hostRunnerAllowlist entry with a reason",
		positionString(hostRunnerGuardRepoRoot(), site.position), site.kind, site.key)
}

func hostRunnerGuardRepoRoot() string {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		panic("locate host runner guard source")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(filename), "..", ".."))
}

func positionString(repoRoot string, position token.Position) string {
	rel, err := filepath.Rel(repoRoot, position.Filename)
	if err != nil {
		return fmt.Sprintf("%s:%d", filepath.ToSlash(position.Filename), position.Line)
	}
	return fmt.Sprintf("%s:%d", filepath.ToSlash(rel), position.Line)
}
