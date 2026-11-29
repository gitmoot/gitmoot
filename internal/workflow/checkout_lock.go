package workflow

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
)

const (
	checkoutMutationLockTTL       = 30 * time.Minute
	checkoutMutationWaitTimeout   = 2 * time.Minute
	checkoutMutationWaitBackoff   = 100 * time.Millisecond
	checkoutMutationBusyMessage   = "This checkout is already being mutated by another Gitmoot task. Run tasks sequentially or enable per-task worktrees for parallel implementation."
	checkoutMutationLockKeyPrefix = "checkout-mutation:"
)

// AcquireCheckoutMutationLock is the EXPORTED seam for out-of-package callers (the
// CLI hard-verifier sandbox provisioner, #474/#617) to serialize a shared-checkout
// operation on the SAME resource key every in-package worktree/checkout mutation uses
// (AllocateTaskWorktree, AllocateReadOnlyDelegationWorktree, the merge gate). It waits
// up to the standard budget for a concurrent holder, then returns a release the caller
// MUST call to drop the lock. An empty checkoutPath is a no-op that returns a no-op
// release (nothing to serialize). Callers hold it only around the short shared-repo
// op (e.g. a local clone that reads the base .git) and release it before any long,
// self-contained work, so the leg never stalls a real job for more than that op.
func AcquireCheckoutMutationLock(ctx context.Context, store *db.Store, checkoutPath string, ownerID string, now time.Time) (func(context.Context) error, error) {
	release, _, err := acquireCheckoutMutationLockWithWait(ctx, store, checkoutPath, ownerID, now)
	return release, err
}

func acquireCheckoutMutationLock(ctx context.Context, store *db.Store, checkoutPath string, ownerID string, now time.Time) (func(context.Context) error, string, error) {
	key, err := checkoutMutationLockKey(checkoutPath)
	if err != nil {
		return nil, "", err
	}
	if key == "" {
		return func(context.Context) error { return nil }, "", nil
	}
	ownerID = strings.TrimSpace(ownerID)
	if ownerID == "" {
		return nil, key, errors.New("checkout mutation lock owner is required")
	}
	ctx, releaseLifecycle, err := store.AcquireJobLifecycle(ctx)
	if err != nil {
		return nil, key, err
	}
	transferred := false
	defer func() {
		if !transferred {
			releaseLifecycle()
		}
	}()
	token, err := newCheckoutMutationOwnerToken()
	if err != nil {
		return nil, key, err
	}
	acquired, err := tryAcquireCheckoutMutationLock(ctx, store, key, ownerID, token, now)
	if err != nil {
		return nil, key, err
	}
	if !acquired {
		reclaimed, err := reclaimDeadCheckoutMutationLock(ctx, store, key)
		if err != nil {
			return nil, key, err
		}
		if reclaimed {
			acquired, err = tryAcquireCheckoutMutationLock(ctx, store, key, ownerID, token, now)
			if err != nil {
				return nil, key, err
			}
		}
	}
	if !acquired {
		return nil, key, BlockedError{Reason: checkoutMutationBusyMessage}
	}
	transferred = true
	return func(releaseCtx context.Context) error {
		defer releaseLifecycle()
		_, err := store.ReleaseResourceLock(releaseCtx, key, ownerID, token)
		return err
	}, key, nil
}

// tryAcquireCheckoutMutationLock inserts the lock row stamped with this process's
// pid, pid namespace, hostname and boot id, so a waiter can tell a holder that
// died mid-hold (a killed `review request` during worktree allocation, #2700)
// from a live one.
func tryAcquireCheckoutMutationLock(ctx context.Context, store *db.Store, key string, ownerID string, token string, now time.Time) (bool, error) {
	hostname, _ := os.Hostname()
	return store.AcquireResourceLock(ctx, db.ResourceLock{
		ResourceKey:       key,
		OwnerJobID:        ownerID,
		OwnerToken:        token,
		OwnerPID:          int64(os.Getpid()),
		OwnerHostname:     strings.TrimSpace(hostname),
		OwnerBootID:       db.BootID(),
		OwnerPIDNamespace: currentPIDNamespace(),
		ExpiresAt:         now.UTC().Add(checkoutMutationLockTTL).Format(time.RFC3339Nano),
	}, now.UTC())
}

// reclaimDeadCheckoutMutationLock deletes the checkout-mutation lock on key when
// its holder is provably dead, and reports whether it did (#2700). A holder that
// dies between acquire and release leaves a row nothing can release, which
// otherwise blocks every worktree allocation on that checkout for the full TTL.
//
// The row must record a pid, a boot id and our hostname (a container shares the
// kernel's boot id but not its hostname), and we must know our own boot id. Then
// the holder is dead when either:
//   - its boot id differs: the host rebooted, so it and any child are gone; or
//   - it is our boot and our pid namespace, its pid is gone, and no process of
//     our user has its cwd in the checkout. The last check covers a `git` child
//     the holder started, which outlives a SIGKILLed parent and may still be
//     writing.
//
// Anything else waits on the lease as before: an unstamped legacy row, another
// hostname or pid namespace, a process table we cannot fully read for our user,
// a reused pid (reads as live), and any of our processes working in the
// checkout. The facts come from one row
// read, and the delete is conditional on that row's owner token, so a row
// replaced in between is never removed.
func reclaimDeadCheckoutMutationLock(ctx context.Context, store *db.Store, key string) (bool, error) {
	bootID := db.BootID()
	hostname, _ := os.Hostname()
	hostname = strings.TrimSpace(hostname)
	if bootID == "" || hostname == "" {
		return false, nil
	}
	lock, err := store.GetResourceLockOwner(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	ownerBootID := strings.TrimSpace(lock.OwnerBootID)
	if lock.OwnerPID <= 0 || ownerBootID == "" || strings.TrimSpace(lock.OwnerHostname) != hostname {
		return false, nil
	}
	if ownerBootID == bootID {
		namespace := currentPIDNamespace()
		if namespace == "" || strings.TrimSpace(lock.OwnerPIDNamespace) != namespace || defaultOwnerPIDLive(lock.OwnerPID) {
			return false, nil
		}
		if live, known := checkoutHasSameUserProcess(strings.TrimPrefix(key, checkoutMutationLockKeyPrefix), "/proc"); live || !known {
			return false, nil
		}
	}
	return store.ReleaseResourceLock(ctx, key, lock.OwnerJobID, lock.OwnerToken)
}

// currentPIDNamespace is this process's pid namespace identity, or "" when it
// cannot be read (non-Linux).
func currentPIDNamespace() string {
	namespace, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(namespace)
}

// checkoutHasSameUserProcess reports whether a process of our uid has its cwd in
// checkout, and whether that is known. A dead holder's `git` child runs as the
// same user as every gitmoot process, so only those matter: another user's
// unreadable cwd is skipped, while an unreadable one of our own uid (a sandbox
// hiding it, for example) makes the answer unknown.
func checkoutHasSameUserProcess(checkout string, procRoot string) (live bool, known bool) {
	abs, ok := worktreeLivenessTarget(checkout)
	if !ok {
		return false, false
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return false, false
	}
	self, uid := os.Getpid(), uint32(os.Getuid())
	known = true
	for _, entry := range entries {
		name := entry.Name()
		if !procPIDEntry(name, self) {
			continue
		}
		cwd, err := os.Readlink(filepath.Join(procRoot, name, "cwd"))
		if err == nil {
			if cwdWithin(normalizeProcCWD(cwd), abs) {
				return true, true
			}
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		info, statErr := os.Stat(filepath.Join(procRoot, name))
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			known = false
			continue
		}
		if stat, isStat := info.Sys().(*syscall.Stat_t); !isStat || stat.Uid == uid {
			known = false
		}
	}
	return false, known
}

func acquireCheckoutMutationLockWithWait(ctx context.Context, store *db.Store, checkoutPath string, ownerID string, now time.Time) (func(context.Context) error, string, error) {
	return acquireCheckoutMutationLockWithWaitBudget(ctx, store, checkoutPath, ownerID, now, checkoutMutationWaitTimeout, checkoutMutationWaitBackoff)
}

func acquireCheckoutMutationLockWithWaitBudget(ctx context.Context, store *db.Store, checkoutPath string, ownerID string, now time.Time, waitBudget time.Duration, backoff time.Duration) (func(context.Context) error, string, error) {
	release, key, err := acquireCheckoutMutationLock(ctx, store, checkoutPath, ownerID, now)
	if err == nil {
		return release, key, nil
	}
	var blocked BlockedError
	if !errors.As(err, &blocked) || waitBudget <= 0 {
		return nil, key, err
	}
	if backoff <= 0 {
		backoff = checkoutMutationWaitBackoff
	}
	deadline := now.UTC().Add(waitBudget)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, key, checkoutMutationWaitExpired(waitBudget)
		}
		sleepFor := backoff
		if remaining < sleepFor {
			sleepFor = remaining
		}
		timer := time.NewTimer(sleepFor)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return nil, key, ctx.Err()
		case <-timer.C:
		}
		release, key, err = acquireCheckoutMutationLock(ctx, store, checkoutPath, ownerID, time.Now().UTC())
		if err == nil {
			return release, key, nil
		}
		if !errors.As(err, &blocked) {
			return nil, key, err
		}
	}
}

func checkoutMutationWaitExpired(waitBudget time.Duration) BlockedError {
	return BlockedError{Reason: fmt.Sprintf("%s Waited up to %s for the checkout mutation lock.", checkoutMutationBusyMessage, waitBudget.Round(time.Second))}
}

// CheckoutMutationLockContention reports whether err is the self-healing
// checkout-mutation-lock block: another worker holds the shared .git for a short
// op (a detached `git worktree add`, the merge gate) and releases it, so a waiter
// that spent its budget succeeds on a later attempt. It is deliberately narrow —
// the BlockedError TYPE and the mutation-busy reason together — so a caller that
// HOLDS a job on it cannot also hold one on an unrelated block. The daemon's
// pre-flight uses it to defer a read-only worktree allocation for re-dispatch
// rather than terminally failing the job; every other allocation failure (a
// missing commit object, an unwritable path) is not this error and stays terminal.
func CheckoutMutationLockContention(err error) bool {
	var blocked BlockedError
	if !errors.As(err, &blocked) {
		return false
	}
	return strings.Contains(blocked.Reason, checkoutMutationBusyMessage)
}

func checkoutMutationLockKey(checkoutPath string) (string, error) {
	checkoutPath = strings.TrimSpace(checkoutPath)
	if checkoutPath == "" {
		return "", nil
	}
	absolute, err := filepath.Abs(checkoutPath)
	if err != nil {
		return "", fmt.Errorf("normalize checkout path: %w", err)
	}
	return checkoutMutationLockKeyPrefix + filepath.Clean(absolute), nil
}

func newCheckoutMutationOwnerToken() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", fmt.Errorf("generate checkout mutation lock owner token: %w", err)
	}
	return hex.EncodeToString(bytes[:]), nil
}
