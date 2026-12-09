package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const e2bAttemptProvider = "e2b"

type ledgeredExecutionBackend struct {
	inner           execbackend.ExecutionBackend
	inventoryReaper execbackend.InventoryReaper
	store           *db.Store
	provider        string
	fencingToken    string
	bootID          string
	stdout          io.Writer
	now             func() time.Time
	// cost is the compute-dollar admission policy (#1540). Its zero value denies,
	// so a backend constructed without one cannot provision cloud compute.
	cost db.ExecBackendCostCap
	// perHourUSD prices a sandbox-hour for cost_actual_usd (#2316); zero
	// records no actual cost.
	perHourUSD float64
	// capacity, set only for sandboxd, replaces cost on every provision with
	// the policy derived from the gateway's reported capacity (sandboxd #30).
	capacity *sandboxdCapacitySource
	// capQueue orders this provider's capacity waiters (#3079). Every
	// dollar-capped provision reserves through it.
	capQueue *remoteCapQueue

	mu      sync.Mutex
	attempt map[string]db.ExecBackendAttemptKey
}

func newLedgeredExecutionBackend(store *db.Store, inner execbackend.ExecutionBackend, provider, fencingToken, bootID string, stdout io.Writer, cost db.ExecBackendCostCap) (*ledgeredExecutionBackend, error) {
	if store == nil {
		return nil, errors.New("execution backend attempt ledger store is required")
	}
	if inner == nil {
		return nil, errors.New("execution backend attempt ledger provider is required")
	}
	inventoryReaper, ok := inner.(execbackend.InventoryReaper)
	if !ok {
		return nil, fmt.Errorf("execution backend %q does not expose provider inventory", inner.Name())
	}
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return nil, errors.New("execution backend attempt ledger provider name is required")
	}
	fencingToken = strings.TrimSpace(fencingToken)
	if fencingToken == "" {
		return nil, errors.New("execution backend attempt ledger fencing token is required")
	}
	bootID = strings.TrimSpace(bootID)
	if bootID == "" {
		return nil, errors.New("execution backend attempt ledger boot id is required")
	}
	return &ledgeredExecutionBackend{
		inner:           inner,
		inventoryReaper: inventoryReaper,
		store:           store,
		provider:        provider,
		fencingToken:    fencingToken,
		bootID:          bootID,
		stdout:          stdout,
		cost:            cost,
		now:             time.Now,
		attempt:         make(map[string]db.ExecBackendAttemptKey),
		capQueue:        remoteCapWaiters,
	}, nil
}

func (b *ledgeredExecutionBackend) Name() execbackend.Backend { return b.inner.Name() }

func (b *ledgeredExecutionBackend) Provision(ctx context.Context, scope execbackend.JobScope) (*execbackend.Instance, error) {
	attempt := scope.Attempt
	if attempt == 0 {
		attempt = 1
	}
	key := db.ExecBackendAttemptKey{
		JobID:               strings.TrimSpace(scope.JobID),
		Attempt:             attempt,
		LifecycleGeneration: scope.LifecycleGeneration,
	}
	scope.Attempt = attempt
	scope.DaemonFencingToken = b.fencingToken
	cost := b.cost
	template := ""
	if b.capacity != nil {
		// Read immediately before the guarded INSERT, so the read and the
		// reservation are one decision per provision. A refusal here writes no
		// row.
		policy, refusal := b.capacity.policy(ctx)
		if refusal != nil {
			return nil, fmt.Errorf("reserve execution backend attempt: %w", refusal)
		}
		cost, template = policy, b.capacity.template
	}
	reserve := func(headroom int) error {
		return b.store.ReserveExecBackendAttempt(ctx, db.ExecBackendAttemptReservation{
			ExecBackendAttemptKey: key,
			Provider:              b.provider,
			DaemonFencingToken:    b.fencingToken,
			BootID:                b.bootID,
			TTLExpiresAt:          b.now().UTC().Add(scope.TTL),
			// The WORST-CASE cost of this attempt, reserved before the provider is
			// called. It is deliberately not an estimate refined later: the whole
			// point of reserving before provisioning is that parallel legs contend
			// on a bound that is already pessimistic.
			CostReservedUSD: cost.PerAttemptUSD,
			Template:        template,
			Headroom:        headroom,
		}, cost)
	}
	var reserveErr error
	if b.capacity == nil && b.capQueue != nil {
		// A dollar-capped provider's slots fit any of its waiters, so the
		// older ones are served first (#3079). sandboxd's per-template
		// capacity does not, and keeps first-come admission.
		reserveErr = b.capQueue.reserve(b.provider, key.JobID, b.now(), remoteReviewCapWaitLiveWindow(), func(id string) bool {
			return remoteCapWaiterCompetes(ctx, b.store, id, b.provider)
		}, reserve)
	} else {
		reserveErr = reserve(0)
	}
	if reserveErr != nil {
		return nil, fmt.Errorf("reserve execution backend attempt: %w", reserveErr)
	}
	changed, err := b.store.MarkExecBackendAttemptProvisioning(ctx, key)
	if err != nil || !changed {
		return nil, errors.Join(errors.New("mark execution backend attempt provisioning"), err)
	}

	instance, err := b.inner.Provision(ctx, scope)
	if err != nil {
		// A PROVIDER REFUSAL IS PROOF OF NON-ALLOCATION, so release the
		// reservation immediately. Holding it strands the money and the
		// concurrency slot: measured here, an HTTP 400 left $1.00 reserved in
		// "provisioning" and, with cost_max_concurrent = 1, refused every later
		// remote job for the four hours until the row's TTL expired. One bad
		// request should not take the backend offline for an afternoon.
		//
		// Only for errors that PROVE nothing was created - see
		// e2b.RequestRefusedError, which deliberately excludes 5xx and 429.
		// ONLY A CREATE REFUSAL PROVES THE CREATE ALLOCATED NOTHING. Provision's
		// envd-failure path deletes the sandbox it just made, so a refusal-class
		// error from that CLEANUP Delete would otherwise release the reservation
		// while the sandbox may still exist and bill - the double-run hazard, let
		// in through the very mechanism added to stop a leak. Round 1 review of
		// #2226 found this shape.
		var refused *e2b.RequestRefusedError
		if errors.As(err, &refused) && refused.Operation == e2b.OperationCreate {
			if b.capacity != nil && refused.StatusCode == 409 {
				// The report said there was room and sandboxd said there was
				// not: the next provision must read capacity afresh.
				b.capacity.invalidate()
			}
			if _, failErr := b.store.MarkExecBackendAttemptFailed(context.WithoutCancel(ctx), key); failErr != nil {
				return instance, errors.Join(err, fmt.Errorf("release refused execution backend reservation: %w", failErr))
			}
			return instance, err
		}
		// Anything else is genuinely ambiguous: a transport failure is not proof
		// that the provider did not allocate. Keep the metadata-keyed row
		// recoverable until a complete inventory can either attach its sandbox ID
		// or mark it orphaned.
		return instance, err
	}
	if instance == nil || strings.TrimSpace(instance.ID) == "" {
		return nil, errors.New("execution backend provision returned an empty instance")
	}
	b.mu.Lock()
	b.attempt[instance.ID] = key
	b.mu.Unlock()
	changed, err = b.store.MarkExecBackendAttemptRunning(context.WithoutCancel(ctx), key, instance.ID)
	if err != nil || !changed {
		return instance, errors.Join(errors.New("mark execution backend attempt running"), err)
	}
	return instance, nil
}

func (b *ledgeredExecutionBackend) Attach(ctx context.Context, id string) (*execbackend.Instance, error) {
	return b.inner.Attach(ctx, id)
}

func (b *ledgeredExecutionBackend) SyncIn(ctx context.Context, instance *execbackend.Instance, materials execbackend.Materials) error {
	return b.inner.SyncIn(ctx, instance, materials)
}

func (b *ledgeredExecutionBackend) InstallCredentialMaterial(ctx context.Context, instance *execbackend.Instance, material execbackend.CredentialMaterial) error {
	installer, ok := b.inner.(execbackend.CredentialMaterialInstaller)
	if !ok {
		return fmt.Errorf("execution backend %q cannot install credential gateway material", b.inner.Name())
	}
	return installer.InstallCredentialMaterial(ctx, instance, material)
}

func (b *ledgeredExecutionBackend) InstallInstanceFile(ctx context.Context, instance *execbackend.Instance, destination string, reader io.Reader, mode os.FileMode) (string, error) {
	installer, ok := b.inner.(execbackend.InstanceFileInstaller)
	if !ok {
		return "", fmt.Errorf("execution backend %q cannot install runtime files", b.inner.Name())
	}
	return installer.InstallInstanceFile(ctx, instance, destination, reader, mode)
}

func (b *ledgeredExecutionBackend) Exec(ctx context.Context, instance *execbackend.Instance, command execbackend.Command) (execbackend.Stream, error) {
	return b.inner.Exec(ctx, instance, command)
}

func (b *ledgeredExecutionBackend) Cancel(ctx context.Context, instance *execbackend.Instance) error {
	return b.teardown(ctx, instance, b.inner.Cancel)
}

func (b *ledgeredExecutionBackend) Destroy(ctx context.Context, instance *execbackend.Instance) error {
	return b.teardown(ctx, instance, b.inner.Destroy)
}

func (b *ledgeredExecutionBackend) teardown(ctx context.Context, instance *execbackend.Instance, destroy func(context.Context, *execbackend.Instance) error) error {
	key, tracked := b.keyFor(instance)
	var ledgerErrs []error
	if tracked {
		// While this delete is in flight the reaper must not send its own: the
		// loser would see a 404, which proves nothing (#3079).
		execBackendTeardowns.add(key)
		defer execBackendTeardowns.remove(key)
		if _, err := b.store.MarkExecBackendAttemptCollecting(context.WithoutCancel(ctx), key); err != nil {
			ledgerErrs = append(ledgerErrs, fmt.Errorf("mark execution backend attempt collecting for teardown: %w", err))
		}
		changed, err := b.store.MarkExecBackendAttemptDestroying(context.WithoutCancel(ctx), key)
		if err != nil {
			ledgerErrs = append(ledgerErrs, fmt.Errorf("mark execution backend attempt destroying: %w", err))
		} else if !changed {
			ledgerErrs = append(ledgerErrs, errors.New("mark execution backend attempt destroying changed no row"))
		}
	}

	providerErr := destroy(ctx, instance)
	if providerErr == nil && tracked {
		persistCtx := context.WithoutCancel(ctx)
		changed, err := b.store.MarkExecBackendAttemptDestroyed(persistCtx, key, b.actualCostUSD(persistCtx, key))
		if err == nil && !changed {
			// A reconcile pass may settle this exact attempt between the
			// provider's delete and this write (settleUnobservedTeardown). The
			// row already records the outcome this teardown achieved.
			current, getErr := b.store.GetExecBackendAttempt(persistCtx, key)
			changed = getErr == nil && current.State == db.ExecBackendAttemptStateDestroyed
		}
		if err != nil {
			ledgerErrs = append(ledgerErrs, fmt.Errorf("mark execution backend attempt destroyed: %w", err))
		} else if !changed {
			ledgerErrs = append(ledgerErrs, errors.New("mark execution backend attempt destroyed changed no row"))
		} else {
			b.mu.Lock()
			delete(b.attempt, instance.ID)
			b.mu.Unlock()
		}
	}
	return errors.Join(append([]error{providerErr}, ledgerErrs...)...)
}

// setPerHourUSD prices a sandbox-hour for cost_actual_usd (#2316).
func (b *ledgeredExecutionBackend) setPerHourUSD(rate float64) { b.perHourUSD = rate }

// actualCostUSD is the compute cost of an attempt this teardown destroyed: its
// lifetime, from the reservation row's created_at (just before the provider
// create) to now, at the provider's configured cost_per_hour_usd (#2316). The
// E2B API reports no per-sandbox cost, so this is the only measure available.
// Nil when no rate is configured or the reservation time is unreadable, which
// leaves cost_actual_usd NULL (unknown) rather than a fictitious 0.
func (b *ledgeredExecutionBackend) actualCostUSD(ctx context.Context, key db.ExecBackendAttemptKey) *float64 {
	if b.perHourUSD <= 0 {
		return nil
	}
	attempt, err := b.store.GetExecBackendAttempt(ctx, key)
	if err != nil {
		return nil
	}
	created, ok := parseLockStatusTime(attempt.CreatedAt)
	if !ok {
		return nil
	}
	cost := sandboxHoursCostUSD(b.now().UTC().Sub(created), b.perHourUSD)
	return &cost
}

// sandboxHoursCostUSD prices a sandbox lifetime at a provider's configured
// cost_per_hour_usd. The provider APIs report no per-sandbox cost, so job
// attempts (#2316) and remote workspaces (#2678) both bill by this measure.
func sandboxHoursCostUSD(lifetime time.Duration, perHourUSD float64) float64 {
	if lifetime < 0 || perHourUSD <= 0 {
		return 0
	}
	return lifetime.Hours() * perHourUSD
}

func (b *ledgeredExecutionBackend) Reap(ctx context.Context) ([]string, error) {
	report, err := b.ReapInventory(ctx)
	return report.Destroyed, err
}

func (b *ledgeredExecutionBackend) ReapInventory(ctx context.Context) (execbackend.ReapReport, error) {
	report, reapErr := b.inventoryReaper.ReapInventory(ctx)
	// An inconclusive List is not evidence that every active ledger row is
	// orphaned. Preserve all rows and retry recovery when inventory is observed.
	if !report.InventoryObserved {
		if reapErr == nil {
			reapErr = errors.New("execution backend provider inventory was not observed")
		}
		return report, reapErr
	}
	reconcileErr := b.reconcileInventory(ctx, &report)
	return report, errors.Join(reapErr, reconcileErr)
}

func (b *ledgeredExecutionBackend) reconcileInventory(ctx context.Context, report *execbackend.ReapReport) error {
	// A cancelled worker must not discard a provider-confirmed destroy, but
	// provider calls still obey the reaper's timeout.
	persistCtx := context.WithoutCancel(ctx)
	attempts, err := b.store.ListRecoverableExecBackendAttempts(persistCtx, b.provider)
	if err != nil {
		return fmt.Errorf("list execution backend attempts for recovery: %w", err)
	}
	byKey := make(map[db.ExecBackendAttemptKey]*db.ExecBackendAttempt, len(attempts))
	for i := range attempts {
		attempt := &attempts[i]
		byKey[attempt.ExecBackendAttemptKey] = attempt
	}

	observed := make(map[string]struct{}, len(report.Inventory))
	matched := make(map[db.ExecBackendAttemptKey]struct{}, len(report.Inventory))
	destroyed := make(map[string]struct{}, len(report.Destroyed))
	retriedTeardown := make(map[db.ExecBackendAttemptKey]struct{})
	for _, id := range report.Destroyed {
		destroyed[strings.TrimSpace(id)] = struct{}{}
	}
	var reconcileErrs []error
	for _, instance := range report.Inventory {
		id := strings.TrimSpace(instance.ID)
		if id == "" {
			continue
		}
		observed[id] = struct{}{}
		// A remote workspace is ledgered in the workspaces table and renewed and
		// destroyed by the workspace sweep, never by an attempt row (#2678).
		if strings.HasPrefix(instance.JobID, execbackend.WorkspaceJobIDPrefix) {
			continue
		}
		key := db.ExecBackendAttemptKey{JobID: instance.JobID, Attempt: instance.Attempt, LifecycleGeneration: instance.LifecycleGeneration}
		attempt := byKey[key]
		// Provider inventory is account-wide. Even a matching sandbox ID is
		// insufficient authority without the exact durable allocation identity.
		if attempt == nil || attempt.DaemonFencingToken != instance.DaemonFencingToken ||
			attempt.BootID != instance.BootID || (attempt.SandboxID != nil && *attempt.SandboxID != id) {
			writeLine(b.stdout, "execution backend recovery: provider sandbox %s has no matching ledger row", id)
			continue
		}
		// The exact identity matched: the provider holds this attempt's
		// sandbox. Recorded before the handle is persisted, so a failed
		// attachment stays retryable and is never read as absence (#3063).
		matched[key] = struct{}{}
		if attempt.SandboxID == nil {
			if attempt.State == db.ExecBackendAttemptStateReserved {
				if changed, markErr := b.store.MarkExecBackendAttemptProvisioning(persistCtx, key); markErr != nil || !changed {
					reconcileErrs = append(reconcileErrs, errors.Join(fmt.Errorf("recover execution backend attempt %+v to provisioning", key), markErr))
					continue
				}
			}
			if changed, markErr := b.store.MarkExecBackendAttemptRunning(persistCtx, key, id); markErr != nil || !changed {
				reconcileErrs = append(reconcileErrs, errors.Join(fmt.Errorf("recover execution backend attempt %+v sandbox %q", key, id), markErr))
				continue
			}
			attempt.SandboxID = &id
			attempt.State = db.ExecBackendAttemptStateRunning
		}
		// A destroying attempt of this process whose delete is not in flight
		// had its teardown fail (a provider 502/503). Its owner decided the
		// teardown and its exact identity matched, so the delete is retried
		// even though the owner (this daemon) is alive; before, the row held
		// a cap slot until its TTL ran out (#3079). The reaper takes the
		// teardown marker first and then re-reads the row, so an owner that
		// finished its delete after this pass listed the attempts is seen as
		// destroyed and not sent a second, inconclusive DELETE.
		if attempt.State == db.ExecBackendAttemptStateDestroying && attempt.DaemonFencingToken == b.fencingToken && execBackendTeardowns.tryAdd(key) {
			defer execBackendTeardowns.remove(key)
			current, getErr := b.store.GetExecBackendAttempt(persistCtx, key)
			if getErr != nil {
				reconcileErrs = append(reconcileErrs, fmt.Errorf("re-read execution backend attempt %+v before retrying its teardown: %w", key, getErr))
				continue
			}
			if current.State != db.ExecBackendAttemptStateDestroying || current.DaemonFencingToken != b.fencingToken {
				continue
			}
			instance.Reapable = true
			retriedTeardown[key] = struct{}{}
		}
		if !instance.Reapable {
			continue
		}
		if _, alreadyDestroyed := destroyed[id]; alreadyDestroyed {
			continue
		}
		destroyer, ok := b.inner.(execbackend.ObservedInstanceDestroyer)
		if !ok {
			reconcileErrs = append(reconcileErrs, fmt.Errorf("execution backend %q cannot destroy observed sandbox %s", b.inner.Name(), id))
			continue
		}
		if err := destroyer.DestroyObserved(ctx, instance); err != nil {
			reconcileErrs = append(reconcileErrs, err)
			continue
		}
		report.Destroyed = append(report.Destroyed, id)
		destroyed[id] = struct{}{}
	}

	for i := range attempts {
		attempt := &attempts[i]
		key := attempt.ExecBackendAttemptKey
		if attempt.SandboxID == nil {
			if _, ok := matched[key]; ok {
				continue
			}
			writeLine(b.stdout, "execution backend recovery: ledger attempt %s/%d/%d was not observed in provider inventory", key.JobID, key.LifecycleGeneration, key.Attempt)
			// A create that failed or never answered leaves its attempt with
			// no handle (#3063). Nothing can name it to the provider, so the
			// provider's own timeout is the only proof that whatever it made
			// is gone, exactly as for a handled attempt.
			if !report.InventoryComplete && (attempt.State == db.ExecBackendAttemptStateReserved || execBackendAttemptStateLive(attempt.State)) {
				if settleErr := b.settleExpiredAbandonedAttempt(persistCtx, attempt); settleErr != nil {
					reconcileErrs = append(reconcileErrs, settleErr)
				}
				continue
			}
			if report.InventoryComplete {
				if changed, markErr := b.store.MarkExecBackendAttemptOrphaned(persistCtx, key); markErr != nil || !changed {
					reconcileErrs = append(reconcileErrs, errors.Join(fmt.Errorf("mark execution backend attempt %+v orphaned", key), markErr))
				}
			}
			continue
		}
		id := *attempt.SandboxID
		if _, ok := matched[key]; ok {
			if _, gone := destroyed[id]; gone {
				// Only a provider-confirmed deletion of this exact allocation
				// releases its reservation. A retried teardown of this
				// process's own attempt records its runtime cost, as the
				// owner's teardown would have; other reaps report none.
				var actual *float64
				if _, retried := retriedTeardown[key]; retried {
					actual = b.actualCostUSD(persistCtx, key)
				}
				if changed, markErr := b.store.MarkExecBackendAttemptReconciledDestroyed(persistCtx, key, actual); markErr != nil || !changed {
					reconcileErrs = append(reconcileErrs, errors.Join(fmt.Errorf("mark reaped execution backend attempt %+v destroyed", key), markErr))
				}
			}
			continue
		}
		if _, ok := observed[id]; !ok {
			writeLine(b.stdout, "execution backend recovery: ledger sandbox %s was not observed in provider inventory", id)
			if attempt.State == db.ExecBackendAttemptStateDestroying {
				if settleErr := b.settleUnobservedTeardown(persistCtx, report, attempt, id); settleErr != nil {
					reconcileErrs = append(reconcileErrs, settleErr)
				}
				continue
			}
			if !report.InventoryComplete && execBackendAttemptStateLive(attempt.State) {
				if settleErr := b.settleExpiredAbandonedAttempt(persistCtx, attempt); settleErr != nil {
					reconcileErrs = append(reconcileErrs, settleErr)
				}
				continue
			}
			if report.InventoryComplete {
				if changed, markErr := b.store.MarkExecBackendAttemptOrphaned(persistCtx, key); markErr != nil || !changed {
					reconcileErrs = append(reconcileErrs, errors.Join(fmt.Errorf("mark execution backend attempt %+v orphaned", key), markErr))
				}
			}
		}
	}
	return errors.Join(reconcileErrs...)
}

// settleUnobservedTeardown releases a `destroying` attempt whose sandbox can no
// longer exist (#2282). Teardown had already begun, so the job no longer uses
// the sandbox, and `orphaned` - a billing state nothing leaves - would hold a
// cap slot forever for a sandbox that is gone.
//
// A complete inventory proves absence by itself. A non-exhaustive one (E2B has
// no all-state total) cannot, and neither can a per-ID 404, which E2B also
// returns for a live sandbox the key cannot access. Such a provider settles
// only on its own timeout: once the attempt is past ttl_expires_at plus the
// provider's enforcement grace, the provider has killed the sandbox whatever
// any request can see. The write admits only `destroying` and the exact (job,
// generation, attempt) key, so a live re-provision of the same job, which is a
// different attempt with its own sandbox, is never settled.
func (b *ledgeredExecutionBackend) settleUnobservedTeardown(ctx context.Context, report *execbackend.ReapReport, attempt *db.ExecBackendAttempt, sandboxID string) error {
	key := attempt.ExecBackendAttemptKey
	evidence := "absent from a complete provider inventory"
	if !report.InventoryComplete {
		enforcer, ok := b.inner.(execbackend.ProviderTTLEnforcer)
		if !ok {
			return nil
		}
		ttlExpiresAt, err := time.Parse(time.RFC3339Nano, attempt.TTLExpiresAt)
		if err != nil {
			return fmt.Errorf("parse ttl_expires_at of execution backend attempt %+v: %w", key, err)
		}
		killedBy := ttlExpiresAt.Add(enforcer.ProviderTTLGrace())
		if !b.now().After(killedBy) {
			return nil
		}
		evidence = fmt.Sprintf("absent from provider inventory and past its provider-enforced timeout (ttl_expires_at %s + %s grace)",
			ttlExpiresAt.UTC().Format(time.RFC3339), enforcer.ProviderTTLGrace())
	}
	changed, err := b.store.MarkExecBackendAttemptDestroyed(ctx, key, nil)
	if err != nil || !changed {
		return errors.Join(fmt.Errorf("mark execution backend attempt %+v destroyed after confirmed teardown", key), err)
	}
	b.mu.Lock()
	if b.attempt[sandboxID] == key {
		delete(b.attempt, sandboxID)
	}
	b.mu.Unlock()
	message := fmt.Sprintf("execution backend sandbox %s (generation %d, attempt %d) settled destroyed: %s; its cost reservation is released",
		sandboxID, key.LifecycleGeneration, key.Attempt, evidence)
	writeLine(b.stdout, "execution backend recovery: %s", message)
	if err := b.store.AddJobEvent(ctx, db.JobEvent{JobID: key.JobID, Kind: "execbackend_destroy_confirmed", Message: message}); err != nil {
		return fmt.Errorf("record confirmed teardown of execution backend attempt %+v: %w", key, err)
	}
	return nil
}

func execBackendAttemptStateLive(state string) bool {
	switch state {
	case db.ExecBackendAttemptStateProvisioning, db.ExecBackendAttemptStateRunning, db.ExecBackendAttemptStateCollecting:
		return true
	}
	return false
}

// settleExpiredAbandonedAttempt releases a provisioning/running/collecting
// attempt whose provider destroy never ran (#2365): e.g. a daemon restart or a
// failure path that settled the JOB but never reached Destroy, so the row
// stayed `running` - a billing state - and held a cost/concurrency cap slot
// forever. E2B's list is never complete, so the only proof of absence is the
// provider's own timeout, exactly as for an unobserved teardown (#2282).
//
// Three conditions, all required: the sandbox is absent from the provider list
// (checked by the caller); the attempt is past ttl_expires_at plus the
// provider's enforcement grace, so the provider has killed it; and the owning
// job exists and is final, so nothing will use or tear down this sandbox. A
// running job, a missing job row or an unparseable TTL keeps the reservation.
// The write is keyed to the exact (job, generation, attempt), so a live
// re-provision of the same job is never touched. A per-ID 404 is not consulted.
// An attempt with no sandbox id is one whose create never returned a handle
// (#3063).
func (b *ledgeredExecutionBackend) settleExpiredAbandonedAttempt(ctx context.Context, attempt *db.ExecBackendAttempt) error {
	key := attempt.ExecBackendAttemptKey
	enforcer, ok := b.inner.(execbackend.ProviderTTLEnforcer)
	if !ok {
		return nil
	}
	ttlExpiresAt, err := time.Parse(time.RFC3339Nano, attempt.TTLExpiresAt)
	if err != nil {
		return fmt.Errorf("parse ttl_expires_at of execution backend attempt %+v: %w", key, err)
	}
	killedBy := ttlExpiresAt.Add(enforcer.ProviderTTLGrace())
	if !b.now().After(killedBy) {
		return nil
	}
	job, err := b.store.GetJob(ctx, key.JobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("read owner of execution backend attempt %+v: %w", key, err)
	}
	if !workflow.IsFinalJobState(job.State) {
		return nil
	}
	changed, err := b.store.MarkExecBackendAttemptReconciledDestroyed(ctx, key, nil)
	if err != nil || !changed {
		return errors.Join(fmt.Errorf("settle expired execution backend attempt %+v", key), err)
	}
	subject := "attempt without a sandbox handle"
	if attempt.SandboxID != nil {
		sandboxID := *attempt.SandboxID
		subject = "sandbox " + sandboxID
		b.mu.Lock()
		if b.attempt[sandboxID] == key {
			delete(b.attempt, sandboxID)
		}
		b.mu.Unlock()
	}
	message := fmt.Sprintf("execution backend %s (generation %d, attempt %d) settled destroyed: attempt was %s with job %s %s, absent from provider inventory and past its provider-enforced timeout (ttl_expires_at %s + %s grace); its cost reservation is released",
		subject, key.LifecycleGeneration, key.Attempt, attempt.State, key.JobID, job.State, ttlExpiresAt.UTC().Format(time.RFC3339), enforcer.ProviderTTLGrace())
	writeLine(b.stdout, "execution backend recovery: %s", message)
	if err := b.store.AddJobEvent(ctx, db.JobEvent{JobID: key.JobID, Kind: "execbackend_expired_attempt_settled", Message: message}); err != nil {
		return fmt.Errorf("record settled expired execution backend attempt %+v: %w", key, err)
	}
	return nil
}

func (b *ledgeredExecutionBackend) keyFor(instance *execbackend.Instance) (db.ExecBackendAttemptKey, bool) {
	if instance == nil {
		return db.ExecBackendAttemptKey{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	key, ok := b.attempt[instance.ID]
	return key, ok
}
