package execbackend

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

// ExecutionBackend is the job-scoped lifecycle contract decided in #1535.
// One instance is provisioned for one job run and remains attached across all
// Mailbox delivery/repair turns. SyncIn transports checkout state but never
// credentials; Exec must stream while it runs; Cancel and Destroy are
// idempotent.
type ExecutionBackend interface {
	Name() Backend
	Provision(context.Context, JobScope) (*Instance, error)
	// Attach deliberately has zero non-test callers; #1539 owns the durable
	// instance ledger and the first production wiring.
	Attach(context.Context, string) (*Instance, error)
	SyncIn(context.Context, *Instance, Materials) error
	Exec(context.Context, *Instance, Command) (Stream, error)
	Cancel(context.Context, *Instance) error
	Destroy(context.Context, *Instance) error
}

// Reaper is the optional provider recovery contract. It reconciles durable
// instances whose owning daemon process is no longer alive.
type Reaper interface {
	Reap(context.Context) ([]string, error)
}

// ProviderInstance is the durable identity exposed by a provider inventory.
// It intentionally omits credentials and data-plane details: recovery only
// needs enough information to match one live allocation to its ledger row.
type ProviderInstance struct {
	ID                  string
	JobID               string
	Attempt             int
	LifecycleGeneration int64
	DaemonFencingToken  string
	BootID              string
	// Reapable means the provider could establish that the original owner is
	// gone. It is not permission to delete: the local durable ledger must also
	// match this complete identity before provider deletion.
	Reapable bool
}

// ReapReport keeps the inventory that a reaper inspected beside the subset it
// destroyed. InventoryObserved means the provider returned a valid inventory;
// InventoryComplete additionally means its contract proves that inventory is
// exhaustive. Recovery may always use positive observations, but may infer
// absence only from a complete inventory.
type ReapReport struct {
	InventoryObserved bool
	InventoryComplete bool
	Inventory         []ProviderInstance
	Destroyed         []string
}

// InventoryReaper is implemented by providers whose account observations can
// be reconciled against the durable execution-attempt ledger.
type InventoryReaper interface {
	ReapInventory(context.Context) (ReapReport, error)
}

// ObservedInstanceDestroyer deletes a positively observed, ledger-owned
// instance. A nil error means the provider confirmed destruction.
type ObservedInstanceDestroyer interface {
	DestroyObserved(context.Context, ProviderInstance) error
}

// ProviderTTLEnforcer is implemented by a backend whose provider itself kills
// every instance it creates at a deadline fixed when the instance is created,
// and never extends it past the ledger's ttl_expires_at. ProviderTTLGrace bounds
// how long after ttl_expires_at such an instance can still exist. Recovery may
// use that bound to settle an instance whose teardown already began once a
// valid inventory no longer lists it, even when the inventory is not
// exhaustive. That conclusion rests on the provider's own timeout and needs no
// per-instance response, which an access failure could make ambiguous.
type ProviderTTLEnforcer interface {
	ProviderTTLGrace() time.Duration
}

type JobScope struct {
	JobID string
	// Attempt is one provider allocation within a lifecycle generation. Zero is
	// accepted as the legacy/default spelling of the first attempt.
	Attempt             int
	LifecycleGeneration int64
	DaemonFencingToken  string
	TTL                 time.Duration
}

// Materials stage source into an execution instance. RemoteReview carries only
// an ephemeral repository-read broker identity, never an upstream credential.
type Materials struct {
	SourceWorktree string
	// DiffBaseHEAD optionally names the ancestor of SourceWorktree's HEAD that
	// a review diffs against. A copying backend ships the exact HEAD commit
	// and its history back to this commit, so the instance's HEAD is the
	// reviewed commit and the base is a local commit, without copying the host
	// repository's .git directory.
	DiffBaseHEAD string
	RemoteReview *RemoteReviewSource
	// MergedTree, when set, is the whole source: two host-built parentless
	// commits (#2861). It excludes SourceWorktree and RemoteReview.
	MergedTree *MergedTreeSource
}

// RemoteReviewSource replaces host checkout/history preparation for E2B reviews.
// BaseRef is the authenticated PR target branch; its current tip and merge base
// are resolved inside the instance. DiffBase, when set, is a frozen review base
// or previously reviewed head. MergedSHA is supplied only for a merged PR.
type RemoteReviewSource struct {
	Head      string
	BaseRef   string
	MergedSHA string
	DiffBase  string
	Access    CredentialMaterial
}

const ReviewSourceMaterialDir = "/home/user/.gitmoot-source"

const (
	CredentialMaterialDir           = "/home/user/.gitmoot/credential-gateway"
	CredentialCACertificatePath     = CredentialMaterialDir + "/ca.pem"
	CredentialClientCertificatePath = CredentialMaterialDir + "/client.pem"
	CredentialClientPrivateKeyPath  = CredentialMaterialDir + "/client-key.pem"
	CredentialClientConfigPath      = CredentialMaterialDir + "/client.conf"
	RuntimeMaterialDir              = "/home/user/.gitmoot/runtime"
	RuntimeOmpExecutablePath        = RuntimeMaterialDir + "/bin/omp"
	RuntimeAttachmentDir            = RuntimeMaterialDir + "/attachments"
)

// CredentialMaterial contains only an ephemeral broker identity and client
// configuration. Provider credentials are forbidden here: they remain in the
// host-side resolver and never enter an execution instance.
type CredentialMaterial struct {
	CACertificate     []byte
	ClientCertificate []byte
	ClientPrivateKey  []byte
	ClientConfig      []byte
}

// CredentialMaterialInstaller is the optional data-plane capability for
// installing a job-scoped broker identity after provider provisioning.
type CredentialMaterialInstaller interface {
	InstallCredentialMaterial(context.Context, *Instance, CredentialMaterial) error
}

// InstanceFileInstaller is the optional data-plane capability for installing a
// runtime executable or attachment inside one execution instance. The returned
// path is the path visible to the runtime; remote backends normally return
// destination, while local backends map it into instance-owned storage.
// Implementations must confine destination to RuntimeMaterialDir.
type InstanceFileInstaller interface {
	InstallInstanceFile(context.Context, *Instance, string, io.Reader, os.FileMode) (string, error)
}

type Instance struct {
	ID                  string
	JobID               string
	LifecycleGeneration int64
	Workspace           string
	BaseHEAD            string

	root string
}

// Command describes one streaming command inside an instance. Dir must be the
// instance workspace or one of its descendants. Env entries are appended to
// the inherited environment. Output receives stdout/stderr live while Result
// retains them independently.
//
// LaunchDir, when set, is the directory the command starts in instead of Dir,
// which must then be empty. It is the one exception to the workspace rule and
// exists for a no-execution seat (#2364, #2563): omp must start in an empty,
// job-private directory outside the checkout so it never loads the
// checkout's .env. The local backend accepts only an existing empty directory
// owned by the daemon user with mode 0700 that is not a symlink, neither lies
// inside the workspace nor contains it, and sits in a daemon-owned parent no
// other user can write. A backend that cannot honour a LaunchDir refuses the
// command.
type Command struct {
	Dir            string
	LaunchDir      string
	Env            []string
	BaseEnv        []string
	ScratchDirs    []string
	MaxOutputBytes int
	Name           string
	Args           []string
	// Output, when set, receives a live view of the command's output. A remote
	// backend that had to reconnect may leave a hole in it; ExecResult is the
	// command's output.
	Output  io.Writer
	OnStart func(pid int)
}

type ExecResult struct {
	Command string
	Args    []string
	Stdout  string
	Stderr  string
}

type Stream interface {
	Wait() (ExecResult, error)
}

const (
	localMetadataName  = "instance.json"
	localWorkspaceName = "workspace"
)

type localInstanceMetadata struct {
	Version             int    `json:"version"`
	ID                  string `json:"id"`
	JobID               string `json:"job_id"`
	LifecycleGeneration int64  `json:"lifecycle_generation"`
	OwnerPID            int    `json:"owner_pid"`
	OwnerBootID         string `json:"owner_boot_id,omitempty"`
	OwnerStartTime      string `json:"owner_start_time,omitempty"`
	BaseHEAD            string `json:"base_head,omitempty"`
	State               string `json:"state"`
}

// LocalIdentity is the explicitly configured operating-system identity used by
// local-backend agent commands. UID and GID must both be non-zero; Gitmoot never
// guesses an account on the host.
type LocalIdentity struct {
	UID uint32
	GID uint32
}

// LocalBackend executes a job in an independent detached clone on the same
// filesystem as its host checkout. Each instance owns its Git metadata, refs,
// config, and objects, and has no remote back to the host repository.
type LocalBackend struct {
	root     string
	identity *LocalIdentity
	chown    func(string, int, int) error

	mu     sync.Mutex
	active map[string]map[*localExec]struct{}

	// afterWorkspaceCreated is a test-only crash seam. It fires after the clone
	// exists but before SyncIn marks the instance running.
	afterWorkspaceCreated func(*Instance)
}

func NewLocalBackend(root string, identity *LocalIdentity) (*LocalBackend, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, errors.New("local execution-backend root is required")
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve local execution-backend root: %w", err)
	}
	absolute = filepath.Clean(absolute)
	if filepath.Dir(absolute) == absolute {
		return nil, fmt.Errorf("local execution-backend root must not be a filesystem root: %q", absolute)
	}
	if identity != nil {
		if identity.UID == 0 || identity.UID == ^uint32(0) {
			return nil, fmt.Errorf("local execution-backend uid must be a non-root usable uid, got %d", identity.UID)
		}
		if identity.GID == 0 || identity.GID == ^uint32(0) {
			return nil, fmt.Errorf("local execution-backend gid must be a non-root usable gid, got %d", identity.GID)
		}
		identity = &LocalIdentity{UID: identity.UID, GID: identity.GID}
	}
	return &LocalBackend{root: absolute, identity: identity, chown: os.Chown, active: make(map[string]map[*localExec]struct{})}, nil
}

func (b *LocalBackend) Name() Backend { return Local }

func (b *LocalBackend) Provision(_ context.Context, scope JobScope) (*Instance, error) {
	if b == nil {
		return nil, errors.New("local execution backend is nil")
	}
	if strings.TrimSpace(scope.JobID) == "" {
		return nil, errors.New("local execution backend job id is required")
	}
	if err := os.MkdirAll(b.root, 0o700); err != nil {
		return nil, fmt.Errorf("create local execution-backend root: %w", err)
	}
	id, err := localInstanceID()
	if err != nil {
		return nil, err
	}
	instanceRoot := filepath.Join(b.root, id)
	if err := os.Mkdir(instanceRoot, 0o700); err != nil {
		return nil, fmt.Errorf("reserve local execution instance %q: %w", id, err)
	}
	instance := &Instance{
		ID:                  id,
		JobID:               strings.TrimSpace(scope.JobID),
		LifecycleGeneration: scope.LifecycleGeneration,
		Workspace:           filepath.Join(instanceRoot, localWorkspaceName),
		root:                instanceRoot,
	}
	meta := metadataForInstance(instance, "provisioning")
	if err := writeLocalMetadata(instanceRoot, meta); err != nil {
		_ = os.Remove(instanceRoot)
		return nil, err
	}
	return instance, nil
}

func (b *LocalBackend) Attach(_ context.Context, id string) (*Instance, error) {
	instanceRoot, err := b.instanceRoot(id)
	if err != nil {
		return nil, err
	}
	meta, err := readLocalMetadata(instanceRoot)
	if err != nil {
		return nil, fmt.Errorf("attach local execution instance %q: %w", id, err)
	}
	if meta.ID != strings.TrimSpace(id) {
		return nil, fmt.Errorf("attach local execution instance %q: metadata id is %q", id, meta.ID)
	}
	return instanceFromMetadata(instanceRoot, meta), nil
}

func (b *LocalBackend) SyncIn(ctx context.Context, instance *Instance, materials Materials) error {
	if err := b.validateInstance(instance); err != nil {
		return err
	}
	source := strings.TrimSpace(materials.SourceWorktree)
	if source == "" {
		return errors.New("local execution backend source worktree is required")
	}
	absolute, err := filepath.Abs(source)
	if err != nil {
		return fmt.Errorf("resolve local execution backend source worktree: %w", err)
	}
	source = filepath.Clean(absolute)
	base, err := localGitOutput(ctx, source, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("read local execution backend base HEAD: %w", err)
	}
	base = strings.TrimSpace(base)
	instance.BaseHEAD = base
	if err := writeLocalMetadata(instance.root, metadataForInstance(instance, "syncing")); err != nil {
		return err
	}
	if err := cloneLocalWorkspace(ctx, source, instance.Workspace, base); err != nil {
		return err
	}
	if b.afterWorkspaceCreated != nil {
		b.afterWorkspaceCreated(instance)
	}
	changes, err := BuildChangeSet(ctx, source, base)
	if err != nil {
		return fmt.Errorf("capture local execution sync input: %w", err)
	}
	if err := ImportChangeSet(ctx, instance.Workspace, changes); err != nil {
		return fmt.Errorf("materialize local execution sync input: %w", err)
	}
	if err := b.handoffWorkspace(instance); err != nil {
		return err
	}
	return writeLocalMetadata(instance.root, metadataForInstance(instance, "running"))
}

func (b *LocalBackend) InstallInstanceFile(ctx context.Context, instance *Instance, destination string, reader io.Reader, mode os.FileMode) (string, error) {
	if err := b.validateInstance(instance); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if reader == nil {
		return "", errors.New("local runtime file reader is required")
	}
	if mode != 0o600 && mode != 0o700 {
		return "", fmt.Errorf("local runtime file %q has unsupported mode %04o", destination, mode)
	}
	clean := path.Clean(strings.TrimSpace(destination))
	prefix := RuntimeMaterialDir + "/"
	if !strings.HasPrefix(clean, prefix) {
		return "", fmt.Errorf("runtime file destination %q is outside %s", destination, RuntimeMaterialDir)
	}
	relative := strings.TrimPrefix(clean, prefix)
	runtimeRoot := filepath.Join(instance.root, "runtime")
	target := filepath.Join(runtimeRoot, filepath.FromSlash(relative))
	if filepath.Clean(target) == runtimeRoot || !strings.HasPrefix(filepath.Clean(target), runtimeRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("runtime file destination %q escapes instance storage", destination)
	}
	parent := filepath.Dir(target)
	if err := b.ensureLocalRuntimeDir(runtimeRoot, parent); err != nil {
		return "", err
	}
	temporary, err := os.CreateTemp(parent, ".runtime-*")
	if err != nil {
		return "", fmt.Errorf("create local runtime file: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if _, err := io.Copy(temporary, reader); err != nil {
		temporary.Close()
		return "", fmt.Errorf("write local runtime file: %w", err)
	}
	if err := temporary.Chmod(mode.Perm()); err != nil {
		temporary.Close()
		return "", fmt.Errorf("set local runtime file mode: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return "", fmt.Errorf("close local runtime file: %w", err)
	}
	if err := os.Rename(temporaryName, target); err != nil {
		return "", fmt.Errorf("install local runtime file: %w", err)
	}
	if b.identity != nil {
		if err := os.Lchown(target, int(b.identity.UID), int(b.identity.GID)); err != nil {
			_ = os.Remove(target)
			return "", fmt.Errorf("hand off local runtime file: %w", err)
		}
	}
	return target, nil
}

func (b *LocalBackend) ensureLocalRuntimeDir(runtimeRoot, parent string) error {
	relative, err := filepath.Rel(runtimeRoot, parent)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("local runtime directory %q escapes runtime root", parent)
	}
	directories := []string{runtimeRoot}
	if relative != "." {
		current := runtimeRoot
		for _, component := range strings.Split(relative, string(os.PathSeparator)) {
			current = filepath.Join(current, component)
			directories = append(directories, current)
		}
	}
	for _, directory := range directories {
		info, statErr := os.Lstat(directory)
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			if err := os.Mkdir(directory, 0o700); err != nil {
				return fmt.Errorf("create local runtime directory %q: %w", directory, err)
			}
			info, statErr = os.Lstat(directory)
			if statErr != nil {
				return fmt.Errorf("inspect local runtime directory %q: %w", directory, statErr)
			}
		case statErr != nil:
			return fmt.Errorf("inspect local runtime directory %q: %w", directory, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("local runtime path %q is not a real directory", directory)
		}
		if b.identity != nil {
			if err := os.Lchown(directory, -1, int(b.identity.GID)); err != nil {
				return fmt.Errorf("assign local runtime directory %q to gid %d: %w", directory, b.identity.GID, err)
			}
			if err := os.Chmod(directory, 0o710); err != nil {
				return fmt.Errorf("make local runtime directory %q traversable for gid %d: %w", directory, b.identity.GID, err)
			}
		}
	}
	return nil
}

func (b *LocalBackend) Exec(ctx context.Context, instance *Instance, command Command) (Stream, error) {
	if err := b.validateInstance(instance); err != nil {
		return nil, err
	}
	if strings.TrimSpace(command.Name) == "" {
		return nil, errors.New("local execution backend command is required")
	}
	var dir string
	var err error
	if command.LaunchDir != "" {
		dir, err = b.localLaunchDir(instance.Workspace, command)
	} else {
		dir, err = localCommandDir(instance.Workspace, command.Dir)
	}
	if err != nil {
		return nil, err
	}
	execCtx, cancel := context.WithCancel(ctx)
	running := &localExec{cancel: cancel, done: make(chan struct{})}
	b.register(instance.ID, running)
	stream := &localStream{result: make(chan localExecResult, 1)}
	go func() {
		defer close(running.done)
		defer b.unregister(instance.ID, running)
		defer cancel()
		credential := b.credential()
		var runner localCommandRunner = subprocess.GroupRunner{MaxOutputBytes: command.MaxOutputBytes, Credential: credential}
		if command.BaseEnv != nil {
			runner = subprocess.CuratedGroupRunner{
				BaseEnv:        command.BaseEnv,
				ScratchDirs:    command.ScratchDirs,
				MaxOutputBytes: command.MaxOutputBytes,
				Credential:     credential,
			}
		}
		var result subprocess.Result
		var runErr error
		// The runner calls onStart only after cmd.Start succeeds, so this records
		// stage provenance without inferring it from the shared fork/exec errno.
		started := false
		onStart := func(pid int) {
			started = true
			if command.OnStart != nil {
				command.OnStart(pid)
			}
		}
		if command.Output != nil {
			result, runErr = runner.RunEnvStreamWithPID(execCtx, dir, command.Env, command.Output, onStart, command.Name, command.Args...)
		} else {
			result, runErr = runner.RunEnvWithPID(execCtx, dir, command.Env, onStart, command.Name, command.Args...)
		}
		runErr = frameLocalExecError(b.identity, started, runErr)
		stream.result <- localExecResult{result: ExecResult{
			Command: result.Command,
			Args:    result.Args,
			Stdout:  result.Stdout,
			Stderr:  result.Stderr,
		}, err: runErr}
	}()
	return stream, nil
}

func frameLocalExecError(identity *LocalIdentity, started bool, err error) error {
	if err == nil || identity == nil || started {
		return err
	}
	return fmt.Errorf("start local backend command with configured identity uid %d gid %d: %w", identity.UID, identity.GID, err)
}

func (b *LocalBackend) credential() *syscall.Credential {
	if b == nil || b.identity == nil {
		return nil
	}
	// An empty Groups slice makes the kernel clear supplementary groups before
	// setgid/setuid. Retaining the daemon's root groups would defeat the drop.
	return &syscall.Credential{Uid: b.identity.UID, Gid: b.identity.GID, Groups: []uint32{}}
}

func (b *LocalBackend) handoffWorkspace(instance *Instance) error {
	if b.identity == nil {
		return nil
	}
	// Keep backend and instance roots owned by the daemon, assign their group to
	// the configured execution gid, and grant traverse to that group. The
	// operator-managed parent of b.root must already be traversable by the same
	// group; local_gid must be dedicated when unrelated local users must not
	// share access.
	if err := b.chown(b.root, -1, int(b.identity.GID)); err != nil {
		return fmt.Errorf("assign local execution-backend root to gid %d: %w", b.identity.GID, err)
	}
	if err := os.Chmod(b.root, 0o710); err != nil {
		return fmt.Errorf("make local execution-backend root traversable for gid %d: %w", b.identity.GID, err)
	}
	if err := b.chown(instance.root, -1, int(b.identity.GID)); err != nil {
		return fmt.Errorf("assign local execution instance %q to gid %d: %w", instance.ID, b.identity.GID, err)
	}
	if err := os.Chmod(instance.root, 0o710); err != nil {
		return fmt.Errorf("make local execution instance %q traversable for gid %d: %w", instance.ID, b.identity.GID, err)
	}
	if err := chownLocalWorkspace(instance.Workspace, b.identity.UID, b.identity.GID); err != nil {
		return fmt.Errorf("hand local execution workspace to uid %d gid %d: %w", b.identity.UID, b.identity.GID, err)
	}
	return nil
}

func chownLocalWorkspace(workspace string, uid, gid uint32) error {
	return filepath.WalkDir(workspace, func(path string, _ os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		return os.Lchown(path, int(uid), int(gid))
	})
}

func (b *LocalBackend) Cancel(ctx context.Context, instance *Instance) error {
	if err := b.validateInstance(instance); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	b.mu.Lock()
	runs := make([]*localExec, 0, len(b.active[instance.ID]))
	for run := range b.active[instance.ID] {
		runs = append(runs, run)
	}
	b.mu.Unlock()
	for _, run := range runs {
		run.cancel()
	}
	for _, run := range runs {
		select {
		case <-run.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return b.Destroy(ctx, instance)
}

func (b *LocalBackend) Destroy(_ context.Context, instance *Instance) error {
	if instance == nil {
		return nil
	}
	instanceRoot, err := b.instanceRoot(instance.ID)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(instanceRoot); err != nil {
		return fmt.Errorf("remove local execution instance %q: %w", instance.ID, err)
	}
	return nil
}

// Reap destroys independently owned instances whose recorded owner process is
// no longer the same live daemon process.
func (b *LocalBackend) Reap(ctx context.Context) ([]string, error) {
	entries, err := os.ReadDir(b.root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan local execution-backend root: %w", err)
	}
	var reaped []string
	var reapErrs []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		root := filepath.Join(b.root, entry.Name())
		meta, err := readLocalMetadata(root)
		if err != nil {
			continue
		}
		if localOwnerAlive(meta.OwnerPID, meta.OwnerBootID, meta.OwnerStartTime) {
			continue
		}
		// A remote workspace (#2678) outlives the CLI process that opened it;
		// the workspaces table owns its teardown.
		if strings.HasPrefix(meta.JobID, WorkspaceJobIDPrefix) {
			continue
		}
		id := entry.Name()
		if err := b.Destroy(ctx, &Instance{ID: id}); err != nil {
			reapErrs = append(reapErrs, fmt.Errorf("reap local execution instance %q: %w", id, err))
			continue
		}
		reaped = append(reaped, id)
	}
	return reaped, errors.Join(reapErrs...)
}

func (b *LocalBackend) validateInstance(instance *Instance) error {
	if instance == nil {
		return errors.New("local execution instance is required")
	}
	root, err := b.instanceRoot(instance.ID)
	if err != nil {
		return err
	}
	if filepath.Clean(instance.root) != root || filepath.Clean(instance.Workspace) != filepath.Join(root, localWorkspaceName) {
		return fmt.Errorf("local execution instance %q is outside backend root", instance.ID)
	}
	return nil
}

func (b *LocalBackend) instanceRoot(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || filepath.Base(id) != id || id == "." || id == ".." {
		return "", fmt.Errorf("invalid local execution instance id %q", id)
	}
	root := filepath.Join(b.root, id)
	if filepath.Dir(root) != b.root {
		return "", fmt.Errorf("local execution instance %q escapes backend root", id)
	}
	return root, nil
}

func (b *LocalBackend) register(id string, running *localExec) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active[id] == nil {
		b.active[id] = make(map[*localExec]struct{})
	}
	b.active[id][running] = struct{}{}
}

func (b *LocalBackend) unregister(id string, running *localExec) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.active[id], running)
	if len(b.active[id]) == 0 {
		delete(b.active, id)
	}
}

type localExec struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type localExecResult struct {
	result ExecResult
	err    error
}

type localCommandRunner interface {
	subprocess.EnvPIDRunner
	subprocess.EnvPIDStreamRunner
}

type localStream struct {
	result chan localExecResult
}

func (s *localStream) Wait() (ExecResult, error) {
	result := <-s.result
	return result.result, result.err
}

func localCommandDir(workspace, dir string) (string, error) {
	workspace = filepath.Clean(workspace)
	if strings.TrimSpace(dir) == "" {
		return workspace, nil
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve local execution command directory: %w", err)
	}
	absolute = filepath.Clean(absolute)
	rel, err := filepath.Rel(workspace, absolute)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("local execution command directory %q escapes workspace %q", dir, workspace)
	}
	return absolute, nil
}

// localLaunchDir validates Command.LaunchDir and returns the resolved directory
// the command starts in. Only an empty directory the daemon user owns with
// mode 0700, not a symlink itself and disjoint from the workspace, qualifies,
// and its parent must be a real directory the daemon user owns that no other
// user can write: nothing but the daemon may then fill or swap the launch dir
// between this check and the command's chdir. Keeping the parent out of every
// path a sandboxed seat may write is the caller's half of that property; the
// backend does not know the seat's grants. Every ordinary command still goes
// through localCommandDir.
func (b *LocalBackend) localLaunchDir(workspace string, command Command) (string, error) {
	launchDir := command.LaunchDir
	if strings.TrimSpace(command.Dir) != "" {
		return "", fmt.Errorf("local execution command names both directory %q and launch dir %q", command.Dir, launchDir)
	}
	if b.identity != nil {
		// The command would run as the configured uid, which cannot enter a
		// 0700 directory the daemon user owns.
		return "", fmt.Errorf("local execution launch dir %q is not supported with a configured execution identity", launchDir)
	}
	if !filepath.IsAbs(launchDir) {
		return "", fmt.Errorf("local execution launch dir %q must be absolute", launchDir)
	}
	clean := filepath.Clean(launchDir)
	info, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("inspect local execution launch dir: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("local execution launch dir %q is a symlink", launchDir)
	}
	if info.Mode() != os.ModeDir|0o700 {
		return "", fmt.Errorf("local execution launch dir %q must be a directory with mode 0700, got %s", launchDir, info.Mode())
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Geteuid() {
		return "", fmt.Errorf("local execution launch dir %q is not owned by the daemon user", launchDir)
	}
	parent := filepath.Dir(clean)
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return "", fmt.Errorf("inspect local execution launch dir parent: %w", err)
	}
	if !parentInfo.IsDir() {
		return "", fmt.Errorf("local execution launch dir parent %q is not a directory", parent)
	}
	if stat, ok := parentInfo.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Geteuid() {
		return "", fmt.Errorf("local execution launch dir parent %q is not owned by the daemon user", parent)
	}
	if parentInfo.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("local execution launch dir parent %q is writable by users other than the daemon user (mode %s)", parent, parentInfo.Mode().Perm())
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("resolve local execution launch dir: %w", err)
	}
	cleanWorkspace := filepath.Clean(workspace)
	resolvedWorkspace, err := filepath.EvalSymlinks(cleanWorkspace)
	if err != nil {
		return "", fmt.Errorf("resolve local execution workspace: %w", err)
	}
	if localPathWithin(cleanWorkspace, clean) || localPathWithin(clean, cleanWorkspace) ||
		localPathWithin(resolvedWorkspace, resolved) || localPathWithin(resolved, resolvedWorkspace) {
		return "", fmt.Errorf("local execution launch dir %q must lie outside workspace %q", launchDir, workspace)
	}
	dir, err := os.Open(resolved)
	if err != nil {
		return "", fmt.Errorf("open local execution launch dir: %w", err)
	}
	defer dir.Close()
	opened, err := dir.Stat()
	if err != nil {
		return "", fmt.Errorf("inspect opened local execution launch dir: %w", err)
	}
	if !os.SameFile(info, opened) {
		return "", fmt.Errorf("local execution launch dir %q changed while it was validated", launchDir)
	}
	names, err := dir.Readdirnames(1)
	if len(names) > 0 {
		return "", fmt.Errorf("local execution launch dir %q is not empty", launchDir)
	}
	if !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read local execution launch dir: %w", err)
	}
	return resolved, nil
}

// localPathWithin reports whether path is root or one of its descendants.
func localPathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func localInstanceID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate local execution instance id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func metadataForInstance(instance *Instance, state string) localInstanceMetadata {
	return localInstanceMetadata{
		Version:             1,
		ID:                  instance.ID,
		JobID:               instance.JobID,
		LifecycleGeneration: instance.LifecycleGeneration,
		OwnerPID:            os.Getpid(),
		OwnerBootID:         localBootID(),
		OwnerStartTime:      localProcessStartTime(os.Getpid()),
		BaseHEAD:            instance.BaseHEAD,
		State:               state,
	}
}

func instanceFromMetadata(root string, meta localInstanceMetadata) *Instance {
	return &Instance{
		ID:                  meta.ID,
		JobID:               meta.JobID,
		LifecycleGeneration: meta.LifecycleGeneration,
		Workspace:           filepath.Join(root, localWorkspaceName),
		BaseHEAD:            meta.BaseHEAD,
		root:                root,
	}
}

func writeLocalMetadata(root string, meta localInstanceMetadata) error {
	temporary, err := os.CreateTemp(root, ".instance-*.json")
	if err != nil {
		return fmt.Errorf("create local execution metadata: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("protect local execution metadata: %w", err)
	}
	encoder := json.NewEncoder(temporary)
	if err := encoder.Encode(meta); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("encode local execution metadata: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close local execution metadata: %w", err)
	}
	if err := os.Rename(temporaryName, filepath.Join(root, localMetadataName)); err != nil {
		return fmt.Errorf("publish local execution metadata: %w", err)
	}
	return nil
}

func readLocalMetadata(root string) (localInstanceMetadata, error) {
	data, err := os.ReadFile(filepath.Join(root, localMetadataName))
	if err != nil {
		return localInstanceMetadata{}, err
	}
	var meta localInstanceMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return localInstanceMetadata{}, err
	}
	if meta.Version != 1 || strings.TrimSpace(meta.ID) == "" {
		return localInstanceMetadata{}, fmt.Errorf("unsupported local execution metadata version %d", meta.Version)
	}
	return meta, nil
}

func cloneLocalWorkspace(ctx context.Context, source, workspace, base string) error {
	if output, err := localGitCombined(ctx, source, "clone", "--no-local", "--no-checkout", "--", source, workspace); err != nil {
		return fmt.Errorf("clone independent local execution workspace: %w: %s", err, strings.TrimSpace(output))
	}
	if output, err := localGitCombined(ctx, workspace, "checkout", "--detach", "--force", base); err != nil {
		return fmt.Errorf("detach local execution workspace at %s: %w: %s", base, err, strings.TrimSpace(output))
	}
	if output, err := localGitCombined(ctx, workspace, "remote", "remove", "origin"); err != nil {
		return fmt.Errorf("sever local execution workspace origin: %w: %s", err, strings.TrimSpace(output))
	}
	return nil
}

func localGitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	output, err := localGitCombined(ctx, dir, args...)
	return output, err
}

func localGitCombined(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func localBootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func localProcessStartTime(pid int) string {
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

func localOwnerAlive(pid int, bootID, startTime string) bool {
	if pid <= 0 {
		return false
	}
	currentBoot := localBootID()
	if strings.TrimSpace(bootID) != "" && currentBoot != "" && strings.TrimSpace(bootID) != currentBoot {
		return false
	}
	if strings.TrimSpace(startTime) != "" {
		return localProcessStartTime(pid) == strings.TrimSpace(startTime)
	}
	return syscall.Kill(pid, 0) == nil
}

// InstanceRunner adapts ExecutionBackend.Exec to the subprocess runner
// capabilities runtime adapters already consume. All Run variants stream when
// requested and preserve PID callbacks; LookPath is host-equivalent for the
// same-filesystem local provider.
type InstanceRunner struct {
	Backend        ExecutionBackend
	Instance       *Instance
	BaseEnv        []string
	ScratchDirs    []string
	MaxOutputBytes int
	// LaunchDir opts one directory outside the workspace in as a start
	// directory (see Command.LaunchDir). A command whose dir is exactly
	// LaunchDir is sent as Command.LaunchDir; every other dir keeps the
	// backend's workspace check.
	LaunchDir string
	// Lifetime, when positive, is the provider's fixed lifetime for Instance,
	// counted from Started, which must not be later than the provider's create
	// call. A command that fails once that lifetime has run out is reported as a
	// SandboxLifetimeExceededError. Zero means the instance has no fixed
	// lifetime.
	Lifetime time.Duration
	Started  time.Time
}

// sandboxLifetimeSlack is how far before the end of a fixed sandbox lifetime a
// failure already counts as the provider retiring the sandbox. Started is taken
// before the provider's create call, so the measured run time is never shorter
// than the sandbox's real age; the slack only absorbs a provider that reaps a
// little before the exact second.
const sandboxLifetimeSlack = time.Minute

// SandboxLifetimeExceededError reports a command that failed because the
// provider retired its sandbox at the end of a fixed lifetime the run did not
// fit in. It is not a transport fault: a fresh sandbox has the same lifetime,
// so the same run would die the same way.
type SandboxLifetimeExceededError struct {
	InstanceID string
	Lifetime   time.Duration
	Ran        time.Duration
	Err        error
}

func (e *SandboxLifetimeExceededError) Error() string {
	return fmt.Sprintf("sandbox_ttl_exceeded: the run exceeded the provider's %s sandbox limit: sandbox %s was retired %s after it was requested, and a retry would hit the same limit: %v",
		formatSandboxLifetime(e.Lifetime), e.InstanceID, e.Ran.Round(time.Second), e.Err)
}

func (e *SandboxLifetimeExceededError) Unwrap() error { return e.Err }

// CommandLostOutput is the CommandLostError reason for a command that ended but
// whose output the provider lost and the backend could not read back (#3262).
const CommandLostOutput = "output_lost"

// CommandLostError reports that the backend lost the requested command or its
// output. Either the command never reported its end (#3132, #3141): its
// provider dropped the command's own stream beyond recovery, or retired the
// sandbox under it. Or it ended and its output is incomplete
// (CommandLostOutput). A backend never sets it for a helper it ran for its own
// use, so a caller's retry policy reads this marker rather than the shape of
// the error chain. Reason is the classification; Err keeps every detail.
type CommandLostError struct {
	Reason string
	Err    error
}

func (e *CommandLostError) Error() string { return e.Err.Error() }
func (e *CommandLostError) Unwrap() error { return e.Err }

// formatSandboxLifetime renders whole hours as "1h" rather than Go's "1h0m0s".
func formatSandboxLifetime(d time.Duration) string {
	if d > 0 && d%time.Hour == 0 {
		return strconv.FormatInt(int64(d/time.Hour), 10) + "h"
	}
	return d.String()
}

func (r InstanceRunner) run(ctx context.Context, dir string, env []string, out io.Writer, onPID subprocess.PIDCallback, command string, args ...string) (subprocess.Result, error) {
	if r.Backend == nil || r.Instance == nil {
		return subprocess.Result{}, errors.New("execution-backend instance runner is not attached")
	}
	execCommand := Command{
		Dir:            dir,
		Env:            env,
		BaseEnv:        r.BaseEnv,
		ScratchDirs:    r.ScratchDirs,
		MaxOutputBytes: r.MaxOutputBytes,
		Name:           command,
		Args:           args,
		Output:         out,
		OnStart:        onPID,
	}
	if r.LaunchDir != "" && dir != "" && filepath.Clean(dir) == filepath.Clean(r.LaunchDir) {
		execCommand.Dir, execCommand.LaunchDir = "", dir
	}
	stream, err := r.Backend.Exec(ctx, r.Instance, execCommand)
	if err != nil {
		return subprocess.Result{}, r.lifetimeError(ctx, err)
	}
	result, err := stream.Wait()
	return subprocess.Result{Command: result.Command, Args: result.Args, Stdout: result.Stdout, Stderr: result.Stderr}, r.lifetimeError(ctx, err)
}

// lifetimeError reclassifies a failure that happened once the instance's fixed
// lifetime had run out. A process that reported its own exit status was not
// cut off, and a cancelled or expired caller context explains the failure on
// its own, so neither is reclassified.
func (r InstanceRunner) lifetimeError(ctx context.Context, err error) error {
	if err == nil || r.Lifetime <= 0 || r.Started.IsZero() || ctx.Err() != nil {
		return err
	}
	var exited interface{ ExitCode() int }
	if errors.As(err, &exited) {
		return err
	}
	ran := time.Since(r.Started)
	if ran < r.Lifetime-sandboxLifetimeSlack {
		return err
	}
	return &SandboxLifetimeExceededError{InstanceID: r.Instance.ID, Lifetime: r.Lifetime, Ran: ran, Err: err}
}

func (r InstanceRunner) Run(ctx context.Context, dir string, command string, args ...string) (subprocess.Result, error) {
	return r.run(ctx, dir, nil, nil, nil, command, args...)
}

func (r InstanceRunner) RunEnv(ctx context.Context, dir string, env []string, command string, args ...string) (subprocess.Result, error) {
	return r.run(ctx, dir, env, nil, nil, command, args...)
}

func (r InstanceRunner) RunWithPID(ctx context.Context, dir string, onPID subprocess.PIDCallback, command string, args ...string) (subprocess.Result, error) {
	return r.run(ctx, dir, nil, nil, onPID, command, args...)
}

func (r InstanceRunner) RunEnvWithPID(ctx context.Context, dir string, env []string, onPID subprocess.PIDCallback, command string, args ...string) (subprocess.Result, error) {
	return r.run(ctx, dir, env, nil, onPID, command, args...)
}

func (r InstanceRunner) RunStream(ctx context.Context, dir string, out io.Writer, command string, args ...string) (subprocess.Result, error) {
	return r.run(ctx, dir, nil, out, nil, command, args...)
}

func (r InstanceRunner) RunEnvStream(ctx context.Context, dir string, env []string, out io.Writer, command string, args ...string) (subprocess.Result, error) {
	return r.run(ctx, dir, env, out, nil, command, args...)
}

func (r InstanceRunner) RunStreamWithPID(ctx context.Context, dir string, out io.Writer, onPID subprocess.PIDCallback, command string, args ...string) (subprocess.Result, error) {
	return r.run(ctx, dir, nil, out, onPID, command, args...)
}

func (r InstanceRunner) RunEnvStreamWithPID(ctx context.Context, dir string, env []string, out io.Writer, onPID subprocess.PIDCallback, command string, args ...string) (subprocess.Result, error) {
	return r.run(ctx, dir, env, out, onPID, command, args...)
}

func (InstanceRunner) LookPath(file string) (string, error) { return exec.LookPath(file) }

// StageAttachment places a large runtime prompt inside the execution instance.
// The sandbox teardown owns cleanup; content-addressed names avoid collisions
// across mailbox repair turns in the same instance.
func (r InstanceRunner) StageAttachment(ctx context.Context, name string, content []byte) (string, func(), error) {
	installer, ok := r.Backend.(InstanceFileInstaller)
	if !ok {
		return "", func() {}, errors.New("execution backend cannot stage runtime attachments")
	}
	name = path.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == ".." || name == "/" {
		return "", func() {}, errors.New("runtime attachment name is required")
	}
	sum := sha256.Sum256(content)
	destination := path.Join(RuntimeAttachmentDir, hex.EncodeToString(sum[:]), name)
	installed, err := installer.InstallInstanceFile(ctx, r.Instance, destination, bytes.NewReader(content), 0o600)
	if err != nil {
		return "", func() {}, err
	}
	return installed, func() {}, nil
}

var (
	_ ExecutionBackend              = (*LocalBackend)(nil)
	_ Reaper                        = (*LocalBackend)(nil)
	_ subprocess.EnvPIDStreamRunner = InstanceRunner{}
)
