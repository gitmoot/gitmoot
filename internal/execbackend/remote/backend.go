// Package remote implements the provider-backed execution lifecycle.
// Construction is deliberately not wired into the daemon until Slice D.
package remote

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/subprocess"
)

const (
	workspacePath   = DefaultWorkspaceGuestHome + "/workspace"
	syncArchivePath = DefaultWorkspaceGuestHome + "/.gitmoot-sync.tar.gz"

	metadataJobID               = "job_id"
	metadataAttempt             = "attempt"
	metadataLifecycleGeneration = "lifecycle_generation"
	metadataDaemonFencingToken  = "daemon_fencing_token"
	metadataBootID              = "boot_id"
	metadataOwnerPID            = "owner_pid"
	metadataOwnerPIDNamespace   = "owner_pid_namespace"
	metadataOwnerStartTime      = "owner_start_time"
)

// syncWorkspaceScript runs in /home/user with the exact host HEAD as $1 and the
// review diff base as $2. The archive carries a credential-free object store
// (objects/ plus the shallow boundary), never a host .git directory, so the
// workspace HEAD is the real commit and the base is a real local commit.
// For a review the checked-out branch tracks gitmoot-review-base, so plain
// `git status`, `git log @{upstream}..` and `git diff @{upstream}` show the
// review scope without any remote.
const syncWorkspaceScript = `set -eu
head=$1
base=$2
rm -rf workspace .gitmoot-sync
mkdir .gitmoot-sync
tar -xzf .gitmoot-sync.tar.gz -C .gitmoot-sync
git init -q workspace
rm -rf workspace/.git/objects
mv .gitmoot-sync/objects workspace/.git/objects
if [ -f .gitmoot-sync/shallow ]; then
  mv .gitmoot-sync/shallow workspace/.git/shallow
fi
cd workspace
git config user.name gitmoot
git config user.email gitmoot@localhost
git checkout -q -B gitmoot-head "$head"
if [ "$base" != "$head" ]; then
  git branch gitmoot-review-base "$base"
  git branch -q --set-upstream-to=gitmoot-review-base gitmoot-head
fi
if [ -s ../.gitmoot-sync/changes.patch ]; then
  git apply --binary --whitespace=nowarn ../.gitmoot-sync/changes.patch
fi
cd ..
rm -rf .gitmoot-sync .gitmoot-sync.tar.gz
git -C workspace rev-parse HEAD`

// Options configures a remote Backend. TemplateID is required. Envd is copied
// into each sandbox-scoped data-plane client.
type Options struct {
	TemplateID string
	Envd       e2b.EnvdOptions
	// ShouldRenewTTL is asked before each keepalive renewal for a job. Returning
	// false stops buying provider time for work nobody wants any more - a killed
	// tree's in-flight job, or one that has already left the running state. Nil
	// renews on the deadline alone.
	ShouldRenewTTL func(jobID string) bool
	// WorkspaceGuestHome is the guest home remote workspaces live under. Empty
	// is DefaultWorkspaceGuestHome; an offline fake provider sets its own.
	WorkspaceGuestHome string
	// RouterPrefer is sent on each job sandbox's create request (#3033); see
	// e2b.CreateOptions.RouterPrefer. Empty sends nothing.
	RouterPrefer string
}

// Backend owns E2B sandboxes for one daemon process.
type Backend struct {
	client     *e2b.Client
	templateID string
	envd       e2b.EnvdOptions

	bootID       string
	pidNamespace string
	ownerPID     int
	ownerStart   string
	ownerAlive   func(pid int, bootID, startTime string) bool
	// partBytes overrides envdUploadPartBytes and imageOmp overrides
	// imageOmpPath, both in tests.
	partBytes int64
	imageOmp  string

	shouldRenewTTL func(jobID string) bool
	guestHome      string
	routerPrefer   string

	mu        sync.Mutex
	sandboxes map[string]*sandboxState
}

type sandboxState struct {
	mu sync.Mutex

	sandbox    e2b.Sandbox
	envd       *e2b.Envd
	jobID      string
	generation int64
	hostBase   string

	// stopKeepalive ends the TTL refresh loop. Nil when no refresh is running,
	// which is the case whenever the requested TTL fits inside the provider's
	// ceiling in one go.
	stopKeepalive context.CancelFunc
}

var _ execbackend.ExecutionBackend = (*Backend)(nil)
var _ execbackend.InventoryReaper = (*Backend)(nil)
var _ execbackend.ObservedInstanceDestroyer = (*Backend)(nil)
var _ execbackend.CredentialMaterialInstaller = (*Backend)(nil)
var _ execbackend.InstanceFileInstaller = (*Backend)(nil)

// NewBackend constructs an unwired E2B lifecycle provider.
func NewBackend(client *e2b.Client, options Options) (*Backend, error) {
	if client == nil {
		return nil, errors.New("remote execution backend E2B client is required")
	}
	templateID := strings.TrimSpace(options.TemplateID)
	if templateID == "" {
		return nil, errors.New("remote execution backend template ID is required")
	}
	pid := os.Getpid()
	return &Backend{
		client:         client,
		templateID:     templateID,
		envd:           options.Envd,
		shouldRenewTTL: options.ShouldRenewTTL,
		guestHome:      strings.TrimSpace(options.WorkspaceGuestHome),
		routerPrefer:   options.RouterPrefer,
		bootID:         hostBootID(),
		pidNamespace:   processPIDNamespace(),
		ownerPID:       pid,
		ownerStart:     processStartTime(pid),
		ownerAlive:     processOwnerAlive,
		sandboxes:      make(map[string]*sandboxState),
	}, nil
}

func (b *Backend) Name() execbackend.Backend { return execbackend.Remote }

// ProviderMaxTTL is the largest sandbox timeout E2B accepts on create. Asking
// for more is refused outright: `POST /sandboxes` returns HTTP 400 with
// {"code":400,"message":"Timeout cannot be greater than 1 hours"}.
//
// THIS MADE REMOTE REVIEWS IMPOSSIBLE, not merely awkward. The review class
// floor (#2191) is three hours, the lifecycle adds a teardown grace, and the sum
// went to the provider verbatim - so every review was rejected before a sandbox
// existed. Measured on 658ab6ef with the job-type allowlist lifted.
const ProviderMaxTTL = time.Hour

// ttlRefreshLead is how long before expiry the keepalive renews. E2B's
// SetTimeout replaces the TTL measured from the time of the request, so renewing
// early simply moves the deadline forward; renewing late loses the sandbox.
const ttlRefreshLead = 10 * time.Minute

// ttlRetryInitialBackoff and ttlRetryMaxBackoff bound the renewal retries inside
// that lead. Ten minutes of exponential backoff from 5s gives roughly a dozen
// attempts, which covers a transient provider blip without hammering it.
const (
	ttlRetryInitialBackoff = 5 * time.Second
	ttlRetryMaxBackoff     = 2 * time.Minute
)

func (b *Backend) Provision(ctx context.Context, scope execbackend.JobScope) (*execbackend.Instance, error) {
	if b == nil {
		return nil, errors.New("remote execution backend is nil")
	}
	jobID := strings.TrimSpace(scope.JobID)
	if jobID == "" {
		return nil, errors.New("remote execution backend job id is required")
	}
	if scope.TTL <= 0 {
		return nil, errors.New("remote execution backend TTL must be positive")
	}
	attempt := scope.Attempt
	if attempt == 0 {
		attempt = 1
	}
	if attempt < 1 {
		return nil, errors.New("remote execution backend attempt must be positive")
	}
	metadata := map[string]string{
		metadataJobID:               jobID,
		metadataAttempt:             strconv.Itoa(attempt),
		metadataLifecycleGeneration: strconv.FormatInt(scope.LifecycleGeneration, 10),
		metadataBootID:              b.bootID,
		metadataOwnerPID:            strconv.Itoa(b.ownerPID),
		metadataOwnerPIDNamespace:   b.pidNamespace,
		metadataOwnerStartTime:      b.ownerStart,
	}
	if token := strings.TrimSpace(scope.DaemonFencingToken); token != "" {
		metadata[metadataDaemonFencingToken] = token
	}
	// Clamp to what the provider will accept, and remember whether the job asked
	// for longer. A clamp ALONE would be a silent downgrade: a three-hour review
	// would die at one hour with no explanation, which is worse than the refusal
	// it replaces. The keepalive below is what makes the clamp honest.
	createTTL := scope.TTL
	needsRefresh := false
	if createTTL > ProviderMaxTTL {
		createTTL = ProviderMaxTTL
		needsRefresh = true
	}
	sandbox, credential, err := b.client.Create(ctx, b.templateID, createTTL, e2b.CreateOptions{Metadata: metadata, RouterPrefer: b.routerPrefer})
	if err != nil {
		return nil, fmt.Errorf("provision remote execution sandbox: %w", err)
	}
	envd, envdErr := e2b.NewEnvd(sandbox, credential, b.envd)
	if envdErr != nil {
		_, deleteErr := b.client.Delete(context.WithoutCancel(ctx), sandbox.ID)
		return nil, errors.Join(fmt.Errorf("construct remote sandbox data plane: %w", envdErr), deleteErr)
	}
	state := &sandboxState{
		sandbox:    sandbox,
		envd:       envd,
		jobID:      jobID,
		generation: scope.LifecycleGeneration,
	}
	b.mu.Lock()
	b.sandboxes[sandbox.ID] = state
	b.mu.Unlock()
	if needsRefresh {
		var liveness func() bool
		if b.shouldRenewTTL != nil {
			liveness = func() bool { return b.shouldRenewTTL(jobID) }
		}
		b.startTTLKeepaliveWithLiveness(state, scope.TTL, liveness)
	}
	return state.instance(), nil
}

// startTTLKeepalive renews a sandbox's provider TTL for as long as the job's
// requested lifetime exceeds the provider's per-request ceiling.
//
// It is DELIBERATELY BOUNDED by the requested TTL rather than running until the
// sandbox is destroyed. An unbounded keepalive turns any lost owner into an
// immortal billed sandbox - the failure mode #1539's reaper exists to prevent -
// so the loop stops on its own at the deadline the caller asked for, and the
// provider's own timeout then collects the sandbox even if this process dies.
//
// It runs on context.Background rather than the provision context: the caller's
// context ends when Provision returns, and a refresher tied to it would stop
// immediately. stopTTLKeepalive is the only thing that ends it early.
func (b *Backend) startTTLKeepalive(state *sandboxState, requested time.Duration) {
	b.startTTLKeepaliveWithLiveness(state, requested, nil)
}

// startTTLKeepaliveWithLiveness is startTTLKeepalive with an optional predicate
// asked before each renewal.
//
// THE PREDICATE EXISTS BECAUSE THE DEADLINE IS NOT THE ONLY REASON TO STOP.
// `job kill` is graceful by contract - it stops new delegations and lets
// in-flight work finish - so a killed tree's running remote job keeps its
// sandbox. That was harmless while the sandbox lapsed at the provider's one-hour
// ceiling. Once this keepalive renews to the full requested TTL, a review-class
// job holds a billed instance for three hours after the operator killed its
// tree, which round 2 review of #2226 identified as tripling the blast radius of
// #1539.
//
// Renewing is the only thing that stops. The job still runs to completion, which
// is what kill promises; it simply stops buying more provider time.
//
// A nil predicate renews on the deadline alone, which is the correct behaviour
// for any caller that cannot observe job state.
func (b *Backend) startTTLKeepaliveWithLiveness(state *sandboxState, requested time.Duration, shouldRenew func() bool) {
	if state == nil || requested <= ProviderMaxTTL {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	state.mu.Lock()
	state.stopKeepalive = cancel
	sandboxID := state.sandbox.ID
	state.mu.Unlock()

	deadline := time.Now().Add(requested)
	interval := ProviderMaxTTL - ttlRefreshLead
	if interval <= 0 {
		interval = ProviderMaxTTL / 2
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !b.keepaliveTick(ctx, sandboxID, deadline, shouldRenew) {
					return
				}
			}
		}
	}()
}

// keepaliveTick is one iteration of the renewal loop, extracted so it can be
// tested at the depth it actually runs. The loop's own interval is 50 minutes,
// so a test driving the goroutine would either sleep for an hour or prove
// nothing about this logic.
//
// It reports whether the loop should continue.
func (b *Backend) keepaliveTick(ctx context.Context, sandboxID string, deadline time.Time, shouldRenew func() bool) bool {
	return b.keepaliveTickUsing(ctx, sandboxID, deadline, shouldRenew, func(ctx context.Context, id string, ttl time.Duration) error {
		_, err := b.client.SetTimeout(ctx, id, ttl)
		return err
	})
}

// keepaliveTickUsing is keepaliveTick with the provider call injected, so a test
// drives the same branching production takes.
func (b *Backend) keepaliveTickUsing(ctx context.Context, sandboxID string, deadline time.Time, shouldRenew func() bool, setTimeout func(context.Context, string, time.Duration) error) bool {
	if time.Until(deadline) <= 0 {
		return false
	}
	// Ask BEFORE renewing, not after: the point is to avoid buying provider time
	// for work nobody wants any more.
	if shouldRenew != nil && !shouldRenew() {
		return false
	}
	b.renewWithinLeadUsing(ctx, sandboxID, deadline, setTimeout)
	return true
}

// renewWithinLead renews the provider TTL, RETRYING UNTIL THE LEAD IS SPENT.
//
// THE RETRY IS THE WHOLE VALUE OF THE LEAD. The first version renewed once per
// tick and ignored the error, with a comment claiming the next tick would try
// again "while time remains" - which was false. Ticks are 50 minutes apart and
// the sandbox expires 60 minutes after the last successful renewal, so a single
// transient failure left the next attempt 40 minutes too late: the job died at
// ~1h regardless of its requested TTL. That is precisely the silent downgrade
// the keepalive exists to prevent, reintroduced by the keepalive itself. Round 1
// review of #2226 found it.
//
// Renewal stays BEST-EFFORT: exhausting the lead never kills the job early or
// panics the goroutine, it just leaves the sandbox on the TTL it already has.
func (b *Backend) renewWithinLead(ctx context.Context, sandboxID string, deadline time.Time) {
	b.renewWithinLeadUsing(ctx, sandboxID, deadline, func(ctx context.Context, id string, ttl time.Duration) error {
		_, err := b.client.SetTimeout(ctx, id, ttl)
		return err
	})
}

// renewWithinLeadUsing is renewWithinLead with the provider call injected. The
// seam is a PARAMETER rather than a field on Backend so production has exactly
// one path and no test-only state can be left set by accident.
func (b *Backend) renewWithinLeadUsing(ctx context.Context, sandboxID string, deadline time.Time, setTimeout func(context.Context, string, time.Duration) error) {
	leadExpiry := time.Now().Add(ttlRefreshLead)
	backoff := ttlRetryInitialBackoff
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return
		}
		extend := remaining
		if extend > ProviderMaxTTL {
			extend = ProviderMaxTTL
		}
		if err := setTimeout(ctx, sandboxID, extend); err == nil {
			return
		}
		// Stop once a further attempt could not land before the CURRENT provider
		// TTL lapses. Retrying past that point cannot save the sandbox and only
		// burns provider calls.
		if time.Now().Add(backoff).After(leadExpiry) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > ttlRetryMaxBackoff {
			backoff = ttlRetryMaxBackoff
		}
	}
}

// stopTTLKeepalive ends any refresh loop for this sandbox. Safe to call for a
// sandbox that never had one.
func (b *Backend) stopTTLKeepalive(state *sandboxState) {
	if state == nil {
		return
	}
	state.mu.Lock()
	stop := state.stopKeepalive
	state.stopKeepalive = nil
	state.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// Attach reuses only credentials retained by this process. Durable reattach is
// owned by #1539 and cannot be reconstructed from an ID alone.
func (b *Backend) Attach(_ context.Context, id string) (*execbackend.Instance, error) {
	state, err := b.stateByID(id)
	if err != nil {
		return nil, err
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.instance(), nil
}

func (b *Backend) SyncIn(ctx context.Context, instance *execbackend.Instance, materials execbackend.Materials) error {
	state, err := b.stateFor(instance)
	if err != nil {
		return err
	}
	if materials.MergedTree != nil {
		if materials.SourceWorktree != "" || materials.RemoteReview != nil {
			return errors.New("merged-tree review source cannot also name a host worktree or a remote source")
		}
		return b.syncMergedTree(ctx, instance, state, materials.MergedTree)
	}
	if materials.RemoteReview != nil {
		if materials.SourceWorktree != "" {
			return errors.New("remote review source cannot also name a host worktree")
		}
		return b.syncRemoteReview(ctx, instance, state, materials.RemoteReview)
	}
	hostWorktree := strings.TrimSpace(materials.SourceWorktree)
	if hostWorktree == "" {
		return errors.New("remote execution backend source worktree is required")
	}
	hostWorktree, err = filepath.Abs(hostWorktree)
	if err != nil {
		return fmt.Errorf("resolve remote source worktree: %w", err)
	}
	hostWorktree = filepath.Clean(hostWorktree)
	hostBase, err := hostGitOutput(ctx, hostWorktree, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("read remote execution host base HEAD: %w", err)
	}
	hostBase = strings.TrimSpace(hostBase)
	diffBase := hostBase
	if requested := strings.TrimSpace(materials.DiffBaseHEAD); requested != "" {
		resolved, err := hostGitOutput(ctx, hostWorktree, "rev-parse", "--verify", "--quiet", requested+"^{commit}")
		if err != nil {
			return fmt.Errorf("resolve remote review diff base %q: %w", requested, err)
		}
		diffBase = strings.TrimSpace(resolved)
	}
	inputChanges, err := execbackend.BuildChangeSet(ctx, hostWorktree, hostBase)
	if err != nil {
		return fmt.Errorf("capture remote execution sync input: %w", err)
	}
	// Keep bulk history on the source workspace filesystem, not the host's
	// default /tmp. Review workspaces use the verified configured worktree
	// mount. Capture input first so this disposable directory is never synced
	// as an untracked input; never fall back if its parent is unavailable.
	historyRoot, err := os.MkdirTemp(hostWorktree, ".gitmoot-remote-sync-")
	if err != nil {
		return fmt.Errorf("create remote sync history directory: %w", err)
	}
	defer os.RemoveAll(historyRoot)
	history, err := exportExactHistory(ctx, hostWorktree, historyRoot, hostBase, diffBase)
	if err != nil {
		return fmt.Errorf("export remote execution history: %w", err)
	}
	var inputPatch []byte
	if len(inputChanges.Patch) > 0 || len(inputChanges.Manifest) > 0 {
		if err := execbackend.StageAt(ctx, hostWorktree, hostBase, func(stage string) error {
			if err := execbackend.ImportChangeSet(ctx, stage, inputChanges); err != nil {
				return fmt.Errorf("materialize remote sync staging tree: %w", err)
			}
			if _, err := hostGitOutput(ctx, stage, "add", "-A"); err != nil {
				return fmt.Errorf("index remote sync input: %w", err)
			}
			var err error
			inputPatch, err = hostGitBytes(ctx, stage, "diff", "--binary", "--full-index", "--no-ext-diff", "--no-renames", "--cached", "HEAD", "--")
			if err != nil {
				return fmt.Errorf("capture remote sync patch: %w", err)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("stage remote execution workspace: %w", err)
		}
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if err := uploadWorkspaceArchive(ctx, state.envd, DefaultWorkspaceGuestHome, syncArchivePath, history, inputPatch, b.uploadPartBytes()); err != nil {
		return fmt.Errorf("upload remote execution workspace: %w", err)
	}
	result, err := runEnvd(ctx, state.envd, e2b.StartRequest{
		Name: "sh",
		Args: []string{"-c", syncWorkspaceScript, "gitmoot-sync", hostBase, diffBase},
		Dir:  DefaultWorkspaceGuestHome,
	})
	if err != nil {
		return fmt.Errorf("initialize remote execution workspace: %w", err)
	}
	// The workspace must BE the exact host commit. A reviewer handed any other
	// HEAD cannot authenticate what it read as the head it was asked about.
	if remoteHead := strings.TrimSpace(result.Stdout); remoteHead != hostBase {
		return fmt.Errorf("initialize remote execution workspace: HEAD %q is not the exact host HEAD %s", remoteHead, hostBase)
	}
	state.hostBase = hostBase
	instance.BaseHEAD = hostBase
	return nil
}

// syncMergedTree ships the two host-built commits of a merged-tree review
// (#2861) through the same objects-only archive as a worktree sync, and checks
// out the merged commit tracking the base commit, so `git diff @{upstream}`
// is exactly what merging the pull request now changes.
func (b *Backend) syncMergedTree(ctx context.Context, instance *execbackend.Instance, state *sandboxState, source *execbackend.MergedTreeSource) error {
	if strings.TrimSpace(source.History) == "" || source.Head == "" || source.Base == "" || source.Head == source.Base {
		return errors.New("merged-tree review source requires its export and two distinct commits")
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := uploadWorkspaceArchive(ctx, state.envd, DefaultWorkspaceGuestHome, syncArchivePath, source.History, nil, b.uploadPartBytes()); err != nil {
		return fmt.Errorf("upload merged-tree review source: %w", err)
	}
	result, err := runEnvd(ctx, state.envd, e2b.StartRequest{
		Name: "sh",
		Args: []string{"-c", syncWorkspaceScript, "gitmoot-sync", source.Head, source.Base},
		Dir:  DefaultWorkspaceGuestHome,
	})
	if err != nil {
		return fmt.Errorf("initialize merged-tree review workspace: %w", err)
	}
	if remoteHead := strings.TrimSpace(result.Stdout); remoteHead != source.Head {
		return fmt.Errorf("initialize merged-tree review workspace: HEAD %q is not the merged commit %s", remoteHead, source.Head)
	}
	state.hostBase = source.Head
	instance.BaseHEAD = source.Head
	return nil
}

// exportExactHistory fetches head and every commit back to base out of source
// into a fresh bare repository under root, and returns that repository. Only
// its object store and shallow boundary are shipped, so host refs, remotes,
// config, hooks and credential helpers are structurally absent from the
// instance rather than filtered out.
func exportExactHistory(ctx context.Context, source, root, head, base string) (string, error) {
	count, err := hostGitOutput(ctx, source, "rev-list", "--count", base+".."+head)
	if err != nil {
		return "", fmt.Errorf("count commits from %s to %s: %w", base, head, err)
	}
	commits, err := strconv.Atoi(strings.TrimSpace(count))
	if err != nil {
		return "", fmt.Errorf("count commits from %s to %s: %w", base, head, err)
	}
	// Each commit in base..head is reachable from head along a path inside
	// base..head, so this depth reaches base and all of base..head however
	// merges interleave. A base that is not an ancestor is never fetched, so
	// the instance cannot create gitmoot-review-base and the sync fails.
	depth := commits + 1
	repo := filepath.Join(root, "history.git")
	if _, err := hostGitOutput(ctx, root, "init", "--quiet", "--bare", "--template=", repo); err != nil {
		return "", fmt.Errorf("create history repository: %w", err)
	}
	if _, err := hostGitOutput(ctx, repo, "-c", "gc.auto=0", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
		"--depth="+strconv.Itoa(depth),
		"--upload-pack=git -c uploadpack.allowAnySHA1InWant=true upload-pack",
		source, head); err != nil {
		return "", fmt.Errorf("fetch exact history: %w", err)
	}
	return repo, nil
}

// InstallCredentialMaterial writes only the short-lived broker identity. The
// upstream model credential is never passed to this method or the sandbox.
func (b *Backend) InstallCredentialMaterial(ctx context.Context, instance *execbackend.Instance, material execbackend.CredentialMaterial) error {
	state, err := b.stateFor(instance)
	if err != nil {
		return err
	}
	files := []struct {
		path string
		data []byte
	}{
		{execbackend.CredentialCACertificatePath, material.CACertificate},
		{execbackend.CredentialClientCertificatePath, material.ClientCertificate},
		{execbackend.CredentialClientPrivateKeyPath, material.ClientPrivateKey},
		{execbackend.CredentialClientConfigPath, material.ClientConfig},
	}
	for _, file := range files {
		if len(file.data) == 0 {
			return fmt.Errorf("remote credential material %s is empty", path.Base(file.path))
		}
		if err := state.envd.Upload(ctx, file.path, bytes.NewReader(file.data)); err != nil {
			return fmt.Errorf("upload remote credential material %s: %w", path.Base(file.path), err)
		}
	}
	result, err := runEnvd(ctx, state.envd, e2b.StartRequest{
		Name: "sh", Args: []string{"-c", "chmod 700 " + execbackend.CredentialMaterialDir + " && chmod 600 " + execbackend.CredentialMaterialDir + "/*"},
		Dir: DefaultWorkspaceGuestHome, MaxOutputBytes: 256,
	})
	if err != nil {
		return fmt.Errorf("protect remote credential material: %w", err)
	}
	if strings.TrimSpace(result.Stderr) != "" {
		return errors.New("protect remote credential material returned stderr")
	}
	return nil
}

// InstallInstanceFile streams one runtime-owned file into the sandbox.
// Material is kept outside the repository, protected by the requested mode,
// and destroyed with the instance.
func (b *Backend) InstallInstanceFile(ctx context.Context, instance *execbackend.Instance, destination string, reader io.Reader, mode os.FileMode) (string, error) {
	state, err := b.stateFor(instance)
	if err != nil {
		return "", err
	}
	destination = path.Clean(strings.TrimSpace(destination))
	if !strings.HasPrefix(destination, execbackend.RuntimeMaterialDir+"/") {
		return "", fmt.Errorf("remote runtime file %q must be below %s", destination, execbackend.RuntimeMaterialDir)
	}
	if reader == nil {
		return "", errors.New("remote runtime file reader is required")
	}
	if mode != 0o600 && mode != 0o700 {
		return "", fmt.Errorf("remote runtime file %q has unsupported mode %04o", destination, mode)
	}
	relative := strings.TrimPrefix(destination, DefaultWorkspaceGuestHome+"/")
	if _, err := runEnvd(ctx, state.envd, e2b.StartRequest{
		Name: "mkdir", Args: []string{"-p", path.Dir(relative)}, Dir: DefaultWorkspaceGuestHome, MaxOutputBytes: 256,
	}); err != nil {
		return "", fmt.Errorf("create remote runtime directory: %w", err)
	}
	copied := false
	if seeker, ok := reader.(io.ReadSeeker); ok && destination == execbackend.RuntimeOmpExecutablePath {
		if copied, err = b.copyImageOmp(ctx, state.envd, destination, seeker); err != nil {
			return "", err
		}
	}
	if !copied {
		if err := uploadInParts(ctx, state.envd, DefaultWorkspaceGuestHome, destination, reader, b.uploadPartBytes()); err != nil {
			return "", fmt.Errorf("upload remote runtime file %s: %w", path.Base(destination), err)
		}
	}
	if _, err := runEnvd(ctx, state.envd, e2b.StartRequest{
		Name: "chmod", Args: []string{fmt.Sprintf("%04o", mode.Perm()), relative}, Dir: DefaultWorkspaceGuestHome, MaxOutputBytes: 256,
	}); err != nil {
		return "", fmt.Errorf("protect remote runtime file %s: %w", path.Base(destination), err)
	}
	return destination, nil
}

// imageOmpPath is where a sandbox image may hold the omp program. It is several
// hundred megabytes, so an upload for every review is most of the traffic (#3296).
const imageOmpPath = "/opt/omp/omp"

// copyImageOmpScript copies the image's omp beside its destination and prints
// the checksum of the copy. An image without one prints nothing. It never writes
// the destination: a copy that outlives its lost stream must not replace the
// program that was installed after it.
const copyImageOmpScript = `set -e
[ -f "$1" ] || exit 0
trap '[ $? = 0 ] || rm -f "$2"' EXIT
rm -f "$2"
cat "$1" >"$2"
chmod 0700 "$2"
sha256sum <"$2" | cut -d' ' -f1`

// copyImageOmp reports whether the image's omp now stands at destination and is
// the program the host would upload, byte for byte. In every other case the
// caller uploads, and source is back at its start.
func (b *Backend) copyImageOmp(ctx context.Context, envd *e2b.Envd, destination string, source io.ReadSeeker) (bool, error) {
	image := imageOmpPath
	if b.imageOmp != "" {
		image = b.imageOmp
	}
	target := strings.TrimPrefix(destination, DefaultWorkspaceGuestHome+"/")
	pending := target + ".image"
	result, err := runEnvd(ctx, envd, e2b.StartRequest{
		Name: "sh", Args: []string{"-c", copyImageOmpScript, "copy-image-omp", image, pending},
		Dir: DefaultWorkspaceGuestHome, MaxOutputBytes: 256,
	})
	if err != nil {
		b.imageOmpUnused(strings.TrimSpace(fmt.Sprintf("the copy failed: %v %s", err, strings.TrimSpace(result.Stderr))))
		return false, nil
	}
	got := strings.TrimSpace(result.Stdout)
	if got == "" {
		return false, nil
	}
	start, err := source.Seek(0, io.SeekCurrent)
	if err != nil {
		return false, fmt.Errorf("read omp executable: %w", err)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, source); err != nil {
		return false, fmt.Errorf("hash omp executable: %w", err)
	}
	if _, err := source.Seek(start, io.SeekStart); err != nil {
		return false, fmt.Errorf("rewind omp executable: %w", err)
	}
	last := e2b.StartRequest{Name: "mv", Args: []string{"-f", pending, target}, Dir: DefaultWorkspaceGuestHome, MaxOutputBytes: 256}
	same := got == hex.EncodeToString(hash.Sum(nil))
	if !same {
		b.imageOmpUnused("it is not the host's version; rebuild the image to save the upload")
		last.Name, last.Args = "rm", []string{"-f", pending}
	}
	if _, err := runEnvd(ctx, envd, last); err != nil {
		if same {
			b.imageOmpUnused(fmt.Sprintf("the copy could not be put in place: %v", err))
		}
		return false, nil
	}
	return same, nil
}

func (b *Backend) imageOmpUnused(reason string) {
	fmt.Fprintf(os.Stderr, "gitmoot: %s in sandbox image %s is not used, so omp is uploaded: %s\n", imageOmpPath, b.templateID, reason)
}

func (b *Backend) Exec(ctx context.Context, instance *execbackend.Instance, command execbackend.Command) (execbackend.Stream, error) {
	if command.LaunchDir != "" {
		// A launch dir outside the workspace exists only for the local
		// backend's no-execution seat (#2364, #2563).
		return nil, fmt.Errorf("remote execution backend does not support launch dir %q outside workspace %q", command.LaunchDir, workspacePath)
	}
	state, err := b.stateFor(instance)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(command.Name) == "" {
		return nil, errors.New("remote execution backend command is required")
	}
	dir := strings.TrimSpace(command.Dir)
	if !path.IsAbs(dir) {
		return nil, fmt.Errorf("remote execution command directory must be absolute: %q", command.Dir)
	}
	dir = path.Clean(dir)
	if dir != workspacePath && !strings.HasPrefix(dir, workspacePath+"/") {
		return nil, fmt.Errorf("remote execution command directory %q escapes workspace %q", command.Dir, workspacePath)
	}
	state.mu.Lock()
	envd := state.envd
	ready := state.hostBase != ""
	state.mu.Unlock()
	if !ready {
		return nil, errors.New("remote execution instance has not been synced")
	}
	// OnStart is intentionally not forwarded. A sandbox PID checked against host
	// /proc can alias an unrelated host process and authorize a wrong kill.
	request := e2b.StartRequest{
		Name:           command.Name,
		Args:           append([]string(nil), command.Args...),
		Dir:            dir,
		Env:            append([]string(nil), command.Env...),
		Output:         command.Output,
		MaxOutputBytes: command.MaxOutputBytes,
	}
	// A command the wrapper would not start exactly as requested
	// (captureExecWrappable) runs directly, and a gap in its stream fails it.
	// A live Output writer does not prevent the capture (#3262): it is a view,
	// and the caller reads the command's output from the result.
	capture := captureExecWrappable(request)
	outgoing, id := request, ""
	if capture {
		id = rand.Text()
		outgoing = captureExecRequest(request, id, subprocess.StdoutSkipPrefixes(ctx))
	}
	stream, err := envd.Start(ctx, outgoing)
	if err != nil {
		return nil, fmt.Errorf("start remote execution command: %w", err)
	}
	if !capture {
		return commandStream{stream: stream}, nil
	}
	return &capturedStream{ctx: ctx, envd: envd, request: request, id: id, stream: stream}, nil
}

func (b *Backend) Cancel(ctx context.Context, instance *execbackend.Instance) error {
	return b.Destroy(ctx, instance)
}

func (b *Backend) Destroy(ctx context.Context, instance *execbackend.Instance) error {
	if instance == nil || strings.TrimSpace(instance.ID) == "" {
		return nil
	}
	b.mu.Lock()
	tracked_state, tracked := b.sandboxes[instance.ID]
	b.mu.Unlock()
	if !tracked {
		return nil
	}
	// Stop renewing BEFORE deleting, so a tick cannot race the delete and hand a
	// fresh hour to a sandbox that is being torn down.
	b.stopTTLKeepalive(tracked_state)
	state, err := b.client.Delete(ctx, instance.ID)
	if err != nil {
		return fmt.Errorf("destroy remote execution sandbox %q: %w", instance.ID, err)
	}
	if state != e2b.Gone {
		return fmt.Errorf("destroy remote execution sandbox %q was inconclusive: %s", instance.ID, state)
	}
	b.mu.Lock()
	delete(b.sandboxes, instance.ID)
	b.mu.Unlock()
	return nil
}

// ReapInventory observes account-wide sandboxes without deleting any. A
// reapable observation still requires an exact local ledger match before
// DestroyObserved may delete it. E2B cannot prove all-state completeness.
//
// The sandboxd provider is reported partial too, although its list is
// complete for its worker (docs/compatibility.md in gitmoot/sandboxd: a failed
// inventory is a 503, never a short success). Gitmoot reads that list and its
// own ledger in separate steps, so an attempt this daemon reserved after the
// list was read would look absent, and a complete report orphans an absent
// attempt that has no sandbox ID yet - a billing state that would hold one of
// sandboxd's few slots for good. A destroying attempt settles by the
// provider-enforced timeout instead, which sandboxd also guarantees.
func (b *Backend) ReapInventory(ctx context.Context) (execbackend.ReapReport, error) {
	if b == nil {
		return execbackend.ReapReport{}, errors.New("remote execution backend is nil")
	}
	sandboxes, err := b.client.List(ctx)
	if err != nil {
		return execbackend.ReapReport{}, fmt.Errorf("list remote execution sandboxes for reap: %w", err)
	}
	report := execbackend.ReapReport{
		// E2B has no all-state total. A successful List proves every returned
		// sandbox exists, but absence from this inventory is not authoritative.
		InventoryObserved: true,
		Inventory:         make([]execbackend.ProviderInstance, 0, len(sandboxes)),
	}
	for _, sandbox := range sandboxes {
		metadata := sandbox.Metadata
		attempt, _ := strconv.Atoi(strings.TrimSpace(metadata[metadataAttempt]))
		generation := int64(-1)
		if parsed, parseErr := strconv.ParseInt(strings.TrimSpace(metadata[metadataLifecycleGeneration]), 10, 64); parseErr == nil && parsed >= 0 {
			generation = parsed
		}
		bootID := strings.TrimSpace(metadata[metadataBootID])
		instance := execbackend.ProviderInstance{
			ID:                  sandbox.ID,
			JobID:               strings.TrimSpace(metadata[metadataJobID]),
			Attempt:             attempt,
			LifecycleGeneration: generation,
			DaemonFencingToken:  strings.TrimSpace(metadata[metadataDaemonFencingToken]),
			BootID:              bootID,
		}
		switch {
		case bootID == "":
			// Legacy or unowned metadata is never deletion authority.
		case bootID != b.bootID:
			// A prior host boot cannot still own a running process. The ledger
			// decides whether this is OUR prior boot, not another host's.
			instance.Reapable = true
		case matchingNonEmptyIdentity(metadata[metadataOwnerPIDNamespace], b.pidNamespace):
			pid, parseErr := strconv.Atoi(strings.TrimSpace(metadata[metadataOwnerPID]))
			startTime := strings.TrimSpace(metadata[metadataOwnerStartTime])
			instance.Reapable = parseErr == nil && pid > 0 && startTime != "" && !b.ownerAlive(pid, bootID, startTime)
		}
		report.Inventory = append(report.Inventory, instance)
	}
	return report, nil
}

// DestroyObserved is called only after the ledger matches an observed
// instance's full identity to an active local attempt. An ambiguous provider
// response cannot release that attempt's cost reservation.
func (b *Backend) DestroyObserved(ctx context.Context, instance execbackend.ProviderInstance) error {
	if b == nil || !instance.Reapable || strings.TrimSpace(instance.ID) == "" {
		return errors.New("remote execution observed instance is not eligible for destruction")
	}
	state, err := b.client.Delete(ctx, instance.ID)
	if err != nil {
		return fmt.Errorf("destroy observed remote execution sandbox %q: %w", instance.ID, err)
	}
	if state != e2b.Gone {
		return fmt.Errorf("destroy observed remote execution sandbox %q was inconclusive: %s", instance.ID, state)
	}
	b.mu.Lock()
	delete(b.sandboxes, instance.ID)
	b.mu.Unlock()
	return nil
}

// providerTTLGrace bounds how long after the ledger's ttl_expires_at an E2B
// sandbox this backend created can still exist (#2282).
//
// The ledger stamps ttl_expires_at = reserve time + scope.TTL BEFORE Provision.
// Provision then creates with timeout min(scope.TTL, ProviderMaxTTL) and
// AutoPause false, so E2B kills (not pauses) the sandbox at that timeout. A TTL
// above the ceiling is reached only by the keepalive, whose deadline is
// Create-return + scope.TTL and whose every SetTimeout asks for at most the time
// left until that deadline. Nothing else in gitmoot extends an E2B timeout. So
// the provider deadline trails ttl_expires_at by at most the reserve-to-create
// gap (one SQLite write, busy_timeout 15s) plus one Create request
// (DefaultCreateTimeout 60s) and one SetTimeout request (DefaultRequestTimeout
// 15s): at most a minute and a half. The remainder is
// headroom for E2B's own enforcement latency, which gitmoot cannot measure.
const providerTTLGrace = 15 * time.Minute

// The same bound holds for the sandboxd provider. It persists each
// sandbox's deadline from the create timeout and SetTimeout, measured on its
// own clock, and a one-second sweep destroys any sandbox past it; a timeout
// above its --max-ttl is refused, never stretched. A sandbox whose kill fails stays
// in sandboxd's list, and a failed inventory fails the list, so absence from a
// successful List still means the sandbox is gone. A sandboxd restart destroys
// every guest it owns.
//
// ProviderTTLGrace reports that the provider itself kills every sandbox this
// backend creates no later than its ledger ttl_expires_at plus providerTTLGrace.
func (b *Backend) ProviderTTLGrace() time.Duration { return providerTTLGrace }

func matchingNonEmptyIdentity(left, right string) bool {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	return left != "" && right != "" && left == right
}

func (b *Backend) stateFor(instance *execbackend.Instance) (*sandboxState, error) {
	if instance == nil {
		return nil, errors.New("remote execution instance is required")
	}
	state, err := b.stateByID(instance.ID)
	if err != nil {
		return nil, err
	}
	if instance.Workspace != workspacePath || instance.JobID != state.jobID || instance.LifecycleGeneration != state.generation {
		return nil, fmt.Errorf("remote execution instance %q does not match provider state", instance.ID)
	}
	return state, nil
}

func (b *Backend) stateByID(id string) (*sandboxState, error) {
	if b == nil {
		return nil, errors.New("remote execution backend is nil")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("remote execution instance id is required")
	}
	b.mu.Lock()
	state := b.sandboxes[id]
	b.mu.Unlock()
	if state == nil {
		return nil, fmt.Errorf("remote execution instance %q is not attached", id)
	}
	return state, nil
}

func (s *sandboxState) instance() *execbackend.Instance {
	return &execbackend.Instance{
		ID:                  s.sandbox.ID,
		JobID:               s.jobID,
		LifecycleGeneration: s.generation,
		Workspace:           workspacePath,
		BaseHEAD:            s.hostBase,
	}
}

func runEnvd(ctx context.Context, envd *e2b.Envd, request e2b.StartRequest) (execbackend.ExecResult, error) {
	stream, err := envd.Start(ctx, request)
	if err != nil {
		return execbackend.ExecResult{}, err
	}
	return stream.Wait()
}

func uploadWorkspaceArchive(ctx context.Context, envd *e2b.Envd, home, archivePath, history string, inputPatch []byte, partBytes int64) error {
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		archiveErr := writeWorkspaceArchive(writer, history, inputPatch)
		_ = writer.CloseWithError(archiveErr)
		done <- archiveErr
	}()
	uploadErr := uploadInParts(ctx, envd, home, archivePath, reader, partBytes)
	_ = reader.CloseWithError(uploadErr)
	archiveErr := <-done
	return errors.Join(uploadErr, archiveErr)
}

// envdUploadPartBytes bounds the body of one envd upload request. AnySandbox
// passes a body on to its provider in writes of 4 MiB and stops reading while
// one runs; a request of several writes was reset midway and sent again from
// its start until every review failed (#3304). One write per request leaves
// nothing to stall on, and is far below Cloudflare's limit of 100 MB (#3040).
const envdUploadPartBytes int64 = 4 << 20

// A part takes a second or so. One without an answer after uploadPartTimeout,
// or answered with a server error, is sent again on a new request: a part is
// written whole, and the finished file is checked against its digest.
const (
	uploadPartTimeout  = 90 * time.Second
	uploadPartAttempts = 4
)

func uploadPart(ctx context.Context, envd *e2b.Envd, destination string, part *io.SectionReader, timeout time.Duration) error {
	for attempt := 1; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		err := envd.Upload(attemptCtx, destination, io.NewSectionReader(part, 0, part.Size()))
		stalled := attemptCtx.Err() != nil
		cancel()
		if err == nil {
			return nil
		}
		var status *e2b.HTTPStatusError
		if attempt == uploadPartAttempts || !stalled && !(errors.As(err, &status) && status.StatusCode >= 500) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(min(time.Duration(attempt)*time.Second, timeout)):
		}
	}
}

func (b *Backend) uploadPartBytes() int64 {
	if b.partBytes > 0 {
		return b.partBytes
	}
	return envdUploadPartBytes
}

// verifyUploadScript appends each later part to the first and removes it,
// then refuses the result unless it hashes to what the host streamed: a part
// lost or cut short, the first included, must fail the install, never run as a
// truncated binary. The hash reads stdin so its output never depends on how
// sha256sum escapes the file name.
const verifyUploadScript = `set -e
destination=$1
want=$2
shift 2
for part do
	cat -- "$part" >> "$destination"
	rm -f -- "$part"
done
got=$(sha256sum < "$destination")
got=${got%% *}
if [ "$got" != "$want" ]; then
	echo "uploaded $destination has sha256 $got, want $want" >&2
	exit 1
fi`

// uploadInParts streams reader to destination, a path below home, sending at
// most partBytes per request. The first part goes straight to destination and
// later parts land beside it; verifyUploadScript, run from home, appends them
// and checks the whole file against the digest of what was sent.
//
// Every part is sent from a rewindable section, so the HTTP/2 transport can
// resend it after the proxy resets the stream (a PROTOCOL_ERROR from the
// peer). A body that cannot be rewound made that reset fail the whole review:
// eight AnySandbox runtime uploads on 2026-12-15 alone.
func uploadInParts(ctx context.Context, envd *e2b.Envd, home, destination string, reader io.Reader, partBytes int64) error {
	prefix, relative, ok := pathBelow(home, destination)
	if !ok {
		return fmt.Errorf("upload destination %q must be below %s", destination, home)
	}
	if partBytes <= 0 {
		return fmt.Errorf("upload part size %d is not positive", partBytes)
	}
	source, err := newUploadParts(reader, partBytes)
	if err != nil {
		return fmt.Errorf("read upload source: %w", err)
	}
	digest := sha256.New()
	var parts []string
	// The first part is always sent, even empty, so destination exists.
	for index, more := 0, true; more; index++ {
		var section *io.SectionReader
		section, more, err = source.next()
		if err != nil {
			return fmt.Errorf("read upload source: %w", err)
		}
		if _, err := io.Copy(digest, io.NewSectionReader(section, 0, section.Size())); err != nil {
			return fmt.Errorf("read upload source: %w", err)
		}
		if index == 0 {
			if err := uploadPart(ctx, envd, destination, section, uploadPartTimeout); err != nil {
				return err
			}
			continue
		}
		part := fmt.Sprintf("%s.part-%04d", destination, index)
		if err := uploadPart(ctx, envd, part, section, uploadPartTimeout); err != nil {
			return fmt.Errorf("upload part %d: %w", index, err)
		}
		parts = append(parts, strings.TrimPrefix(part, prefix))
	}
	// The lookahead reads the source outside any request, so a cancellation
	// that arrived while it waited is honored here, not lost.
	if err := ctx.Err(); err != nil {
		return err
	}
	args := append([]string{"-c", verifyUploadScript, "gitmoot-upload", relative, hex.EncodeToString(digest.Sum(nil))}, parts...)
	if result, err := runEnvd(ctx, envd, e2b.StartRequest{Name: "sh", Args: args, Dir: path.Clean(home), MaxOutputBytes: 1024}); err != nil {
		if detail := strings.TrimSpace(result.Stderr); detail != "" {
			return fmt.Errorf("verify upload of %d part(s): %s: %w", len(parts)+1, detail, err)
		}
		return fmt.Errorf("verify upload of %d part(s): %w", len(parts)+1, err)
	}
	return nil
}

// streamUploadPartBytes caps a part read from a source that cannot be cut in
// place. Such a part is held in memory so it can be resent, and never written
// to host scratch: a workspace upload must not need host disk (#2458).
const streamUploadPartBytes = 8 << 20

// uploadParts cuts an upload into sections of at most partBytes that can each
// be read again, so Envd.Upload can resend one. next returns the next section
// and whether data remains after it; the first call always returns a section,
// empty for an empty source.
type uploadParts interface {
	next() (*io.SectionReader, bool, error)
}

// newUploadParts cuts a seekable source with ReadAt (a file, a bytes or
// strings reader) in place from its current offset, and reads any other
// source, or one whose size cannot be found, into memory part by part.
func newUploadParts(reader io.Reader, partBytes int64) (uploadParts, error) {
	if seeker, ok := reader.(interface {
		io.ReaderAt
		io.Seeker
	}); ok {
		if pos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
			end, err := seeker.Seek(0, io.SeekEnd)
			if err == nil {
				return &inPlaceParts{at: seeker, pos: pos, end: end, partBytes: partBytes}, nil
			}
			// Put the offset back so the stream path reads from it.
			if _, err := seeker.Seek(pos, io.SeekStart); err != nil {
				return nil, err
			}
		}
	}
	return &bufferedParts{stream: bufio.NewReader(reader), partBytes: min(partBytes, streamUploadPartBytes)}, nil
}

// inPlaceParts are sections of the source itself.
type inPlaceParts struct {
	at                  io.ReaderAt
	pos, end, partBytes int64
}

func (s *inPlaceParts) next() (*io.SectionReader, bool, error) {
	n := min(s.partBytes, s.end-s.pos)
	section := io.NewSectionReader(s.at, s.pos, n)
	s.pos += n
	return section, s.pos < s.end, nil
}

// bufferedParts reads each part into one buffer reused for every part, so a
// returned section is valid only until the following call.
type bufferedParts struct {
	stream    *bufio.Reader
	partBytes int64
	buffer    []byte
}

func (s *bufferedParts) next() (*io.SectionReader, bool, error) {
	if s.buffer == nil {
		s.buffer = make([]byte, s.partBytes)
	}
	n, err := io.ReadFull(s.stream, s.buffer)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, false, err
	}
	more := true
	if _, err := s.stream.Peek(1); errors.Is(err, io.EOF) {
		more = false
	} else if err != nil {
		return nil, false, err
	}
	return io.NewSectionReader(bytes.NewReader(s.buffer[:n]), 0, int64(n)), more, nil
}

// pathBelow reports destination relative to home when destination is strictly
// below it, with the slash-terminated prefix it removed. A root home is "/".
func pathBelow(home, destination string) (prefix, relative string, ok bool) {
	prefix = path.Clean(home)
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	relative, ok = strings.CutPrefix(destination, prefix)
	return prefix, relative, ok && relative != ""
}

// writeWorkspaceArchive packs ONLY the history repository's object store and
// shallow boundary, plus the host's uncommitted changes. Nothing else from
// the history repository is a candidate, so no config can ride along.
func writeWorkspaceArchive(destination io.Writer, history string, inputPatch []byte) error {
	gzipWriter := gzip.NewWriter(destination)
	tarWriter := tar.NewWriter(gzipWriter)
	writeFile := func(name, filePath string, info os.FileInfo) error {
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = name
		header.Uid, header.Gid = 0, 0
		header.Uname, header.Gname = "", ""
		if err := tarWriter.WriteHeader(header); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		file, err := os.Open(filePath)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tarWriter, file)
		closeErr := file.Close()
		return errors.Join(copyErr, closeErr)
	}
	objects := filepath.Join(history, "objects")
	walkErr := filepath.Walk(objects, func(filePath string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("history object store entry %s is not a regular file", filePath)
		}
		relative, err := filepath.Rel(history, filePath)
		if err != nil {
			return err
		}
		return writeFile(filepath.ToSlash(relative), filePath, info)
	})
	if walkErr == nil {
		shallow := filepath.Join(history, "shallow")
		switch info, err := os.Stat(shallow); {
		case err == nil:
			walkErr = writeFile("shallow", shallow, info)
		case !os.IsNotExist(err):
			walkErr = err
		}
	}
	if walkErr == nil {
		walkErr = tarWriter.WriteHeader(&tar.Header{Name: "changes.patch", Mode: 0o600, Size: int64(len(inputPatch))})
		if walkErr == nil && len(inputPatch) > 0 {
			_, walkErr = tarWriter.Write(inputPatch)
		}
	}
	return errors.Join(walkErr, tarWriter.Close(), gzipWriter.Close())
}

func hostGitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	output, err := hostGitBytes(ctx, dir, args...)
	return string(output), err
}

func hostGitBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

func hostBootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func processPIDNamespace() string {
	identity, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(identity)
}

func processStartTime(pid int) string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return ""
	}
	closeParen := strings.LastIndexByte(string(data), ')')
	if closeParen < 0 || closeParen+2 >= len(data) {
		return ""
	}
	fields := strings.Fields(string(data[closeParen+2:]))
	if len(fields) <= 19 {
		return ""
	}
	return fields[19]
}

func processOwnerAlive(pid int, bootID, startTime string) bool {
	if pid <= 0 {
		return false
	}
	currentBoot := hostBootID()
	if strings.TrimSpace(bootID) != "" && currentBoot != "" && strings.TrimSpace(bootID) != currentBoot {
		return false
	}
	if strings.TrimSpace(startTime) != "" {
		return processStartTime(pid) == strings.TrimSpace(startTime)
	}
	return syscall.Kill(pid, 0) == nil
}
